// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/require"
)

type pricingCompileFunc func(string) (uint64, error)

func (f pricingCompileFunc) compile(source string) (uint64, error) { return f(source) }

func pricingStaticSpecs(count int, expression string) []catalog.ProductVariantSpec {
	specs := make([]catalog.ProductVariantSpec, 0)
	for count > 0 {
		set := &catalog.PriceSet{}
		for i := 0; i < 8 && count > 0; i++ {
			eligibility := &catalog.EligibilityDefinition{}
			for j := 0; j < 16 && count > 0; j++ {
				eligibility.Constraints = append(eligibility.Constraints, catalog.PriceRuleConstraint{Expression: expression})
				count--
			}
			set.Prices = append(set.Prices, catalog.PriceTemplate{Eligibility: eligibility})
		}
		specs = append(specs, catalog.ProductVariantSpec{Pricing: &catalog.PricingDefinition{PriceSet: set}})
	}
	return specs
}

func TestPricingStaticProfile(t *testing.T) {
	v, err := NewPricingValidator()
	require.NoError(t, err)
	for _, source := range []string{
		"true", "false", "!false", "(true && false) || !false",
		`region.code == "US"`, `region.code != 'CA'`,
		`"US" == region.code`, `"US" != "CA"`,
		`region.code == "US" || region.code == "CA"`,
		`!(region.code == "US") && true`,
	} {
		t.Run(source, func(t *testing.T) {
			result, err := v.Validate(context.Background(), pricingStaticSpecs(1, source))
			require.NoError(t, err)
			require.Equal(t, 1, result.CheckedExpressions)
			require.Len(t, result.CompileDurations, 1)
		})
	}
	for _, source := range []string{
		"", `"true"`, "42", "1.5", "null", "b'abc'", "dyn(true)",
		`customer.group == "vip"`, `customer.segment == "vip"`, `cart.total > 10`,
		`region.typo == "US"`, `region["code"] == "US"`, `region == region`,
		`region.code.startsWith("U")`, `size(region.code) > 0`,
		`string(region.code) == "US"`, `has(region.code)`,
		`[true].all(x, x)`, `[true][0]`, `{"ok": true}.ok`,
		`true == false`, `region.code in ["US"]`, `true ? true : false`,
		`timestamp("2026-01-01T00:00:00Z") == timestamp("2026-01-01T00:00:00Z")`,
		`region.code == region.code`, `region.code ==`, `1 + 1 == 2`,
		strings.Repeat("(", 64) + "true" + strings.Repeat(")", 64),
	} {
		t.Run("reject/"+source, func(t *testing.T) {
			result, err := v.Validate(context.Background(), pricingStaticSpecs(1, source))
			var field *PricingFieldError
			require.ErrorAs(t, err, &field)
			require.Equal(t, "variants[0].spec.pricing.priceSet.prices[0].eligibility.constraints[0].expression", field.Field)
			require.Zero(t, result.CheckedExpressions)
			require.False(t, errors.Is(err, ErrPricingValidatorUnavailable))
		})
	}
}

func TestPricingStaticASTBounds(t *testing.T) {
	env, err := cel.NewEnv()
	require.NoError(t, err)
	for _, tc := range []struct {
		nodes int
		valid bool
	}{{256, true}, {257, false}} {
		source := strings.Repeat("true && ", 127) + "true"
		if tc.nodes == 256 {
			source = "!" + source
		} else {
			source += " && true"
		}
		checked, issues := env.Compile(source)
		require.Nil(t, issues.Err())
		err := validatePricingAST(checked.NativeRep())
		require.Equal(t, tc.valid, err == nil, "nodes=%d: %v", tc.nodes, err)
	}
	for _, depth := range []int{32, 33} {
		source := "true"
		for i := 1; i < depth; i++ {
			source = "true && (" + source + ")"
		}
		checked, issues := env.Compile(source)
		require.Nil(t, issues.Err())
		err := validatePricingAST(checked.NativeRep())
		require.Equal(t, depth == 32, err == nil, "depth=%d: %v", depth, err)
	}
}

func TestPricingStaticPreflightLimits(t *testing.T) {
	long := `"` + strings.Repeat("a", 2045) + `"=="` + strings.Repeat("b", 2045) + `"`
	prices := func(variants, count int) []catalog.ProductVariantSpec {
		specs := make([]catalog.ProductVariantSpec, variants)
		for i := range specs {
			specs[i].Pricing = &catalog.PricingDefinition{PriceSet: &catalog.PriceSet{Prices: make([]catalog.PriceTemplate, count)}}
		}
		return specs
	}
	type testCase struct {
		name  string
		specs []catalog.ProductVariantSpec
		valid bool
	}
	candidateBytesAt := make([]catalog.ProductVariantSpec, 0, 8)
	for range 8 {
		candidateBytesAt = append(candidateBytesAt, pricingStaticSpecs(64, long)...)
	}
	resourceBytesOver := pricingStaticSpecs(64, long)
	resourceBytesOver[0].Pricing.PriceSet.Prices = append(resourceBytesOver[0].Pricing.PriceSet.Prices,
		catalog.PriceTemplate{Eligibility: &catalog.EligibilityDefinition{Constraints: []catalog.PriceRuleConstraint{{Expression: "t"}}}})
	cases := []testCase{
		{"variants-at", make([]catalog.ProductVariantSpec, 64), true},
		{"variants-over", make([]catalog.ProductVariantSpec, 65), false},
		{"resource-prices-at", prices(1, 64), true},
		{"resource-prices-over", prices(1, 65), false},
		{"candidate-prices-at", prices(16, 64), true},
		{"candidate-prices-over", append(prices(16, 64), prices(1, 1)...), false},
		{"constraints-at", pricingStaticSpecs(16, "true"), true},
		{"resource-expressions-at", pricingStaticSpecs(128, "true"), true},
		{"candidate-expressions-at", pricingStaticSpecs(2048, "true"), true},
		{"candidate-expressions-over", pricingStaticSpecs(2049, "true"), false},
		{"expression-bytes-at", pricingStaticSpecs(1, long), true},
		{"expression-bytes-over", pricingStaticSpecs(1, long+" "), false},
		{"expression-byte-not-rune-limit", pricingStaticSpecs(1, `"`+strings.Repeat("\u00e9", 2048)+`"`), false},
		{"invalid-utf8", pricingStaticSpecs(1, "\"\xff\"==\"x\""), false},
		{"resource-bytes-at", pricingStaticSpecs(64, long), true},
		{"resource-bytes-over", resourceBytesOver, false},
		{"candidate-bytes-at", candidateBytesAt, true},
	}
	constraintsOver := pricingStaticSpecs(16, "true")
	constraintsOver[0].Pricing.PriceSet.Prices[0].Eligibility.Constraints = append(
		constraintsOver[0].Pricing.PriceSet.Prices[0].Eligibility.Constraints, catalog.PriceRuleConstraint{Expression: "true"})
	cases = append(cases, testCase{"constraints-over", constraintsOver, false})
	resourceExpressionsOver := pricingStaticSpecs(128, "true")
	resourceExpressionsOver[0].Pricing.PriceSet.Prices = append(resourceExpressionsOver[0].Pricing.PriceSet.Prices,
		catalog.PriceTemplate{Eligibility: &catalog.EligibilityDefinition{Constraints: []catalog.PriceRuleConstraint{{Expression: "true"}}}})
	cases = append(cases, testCase{"resource-expressions-over", resourceExpressionsOver, false})
	candidateBytesOver := append(candidateBytesAt, pricingStaticSpecs(1, "t")...)
	cases = append(cases, testCase{"candidate-bytes-over", candidateBytesOver, false})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			v := &PricingValidator{gate: newPricingCompileGate(), compiler: pricingCompileFunc(func(string) (uint64, error) {
				calls++
				return 0, nil
			})}
			_, err := v.Validate(context.Background(), tc.specs)
			if tc.valid {
				require.NoError(t, err)
			} else {
				var field *PricingFieldError
				require.ErrorAs(t, err, &field)
				require.Zero(t, calls, "oversized candidates must be rejected before any compile")
			}
		})
	}
}

func TestPricingStaticAvailabilityAndCosts(t *testing.T) {
	var missing *PricingValidator
	for _, specs := range [][]catalog.ProductVariantSpec{
		nil, {{}}, {{Pricing: &catalog.PricingDefinition{}}},
		{{Pricing: &catalog.PricingDefinition{PriceSet: &catalog.PriceSet{Prices: []catalog.PriceTemplate{{}, {Eligibility: &catalog.EligibilityDefinition{}}}}}}},
	} {
		result, err := missing.Validate(context.Background(), specs)
		require.NoError(t, err)
		require.Zero(t, result.CheckedExpressions)
		require.Empty(t, result.CompileDurations)
	}
	_, err := missing.Validate(context.Background(), pricingStaticSpecs(1, "true"))
	require.ErrorIs(t, err, ErrPricingValidatorUnavailable)
	for _, tc := range []struct {
		count int
		cost  uint64
		valid bool
	}{{1, 1000, true}, {1, 1001, false}, {1, ^uint64(0), false}, {100, 1000, true}, {101, 1000, false}} {
		calls := 0
		v := &PricingValidator{gate: newPricingCompileGate(), compiler: pricingCompileFunc(func(string) (uint64, error) {
			calls++
			if tc.count == 101 && calls == 101 {
				return 1, nil
			}
			return tc.cost, nil
		})}
		result, err := v.Validate(context.Background(), pricingStaticSpecs(tc.count, "true"))
		if tc.valid {
			require.NoError(t, err)
			require.Equal(t, tc.count, result.CheckedExpressions)
			require.Equal(t, uint64(tc.count)*tc.cost, result.EstimatedMaximumCost)
		} else {
			var field *PricingFieldError
			require.ErrorAs(t, err, &field)
		}
	}
	v := &PricingValidator{gate: newPricingCompileGate(), compiler: pricingCompileFunc(func(string) (uint64, error) {
		return 0, ErrPricingValidatorUnavailable
	})}
	_, err = v.Validate(context.Background(), pricingStaticSpecs(1, "true"))
	require.ErrorIs(t, err, ErrPricingValidatorUnavailable)
	var field *PricingFieldError
	require.False(t, errors.As(err, &field))
	calls := 0
	v.compiler = pricingCompileFunc(func(string) (uint64, error) {
		calls++
		return 0, nil
	})
	for range 2 {
		result, err := v.Validate(context.Background(), pricingStaticSpecs(2, "true"))
		require.NoError(t, err)
		require.Equal(t, 2, result.CheckedExpressions)
	}
	require.Equal(t, 4, calls, "identical expressions and repeated candidates must not use a result cache")
}

func TestPricingStaticCompileGate(t *testing.T) {
	first, err := NewPricingValidator()
	require.NoError(t, err)
	second, err := NewPricingValidator()
	require.NoError(t, err)
	started, release := make(chan struct{}, 40), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var active, maximum atomic.Int32
	compiler := pricingCompileFunc(func(string) (uint64, error) {
		n := active.Add(1)
		for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
		}
		started <- struct{}{}
		<-release
		active.Add(-1)
		return 0, nil
	})
	first.compiler, second.compiler = compiler, compiler
	done := make(chan error, 40)
	for range 40 {
		go func() {
			_, err := first.Validate(context.Background(), pricingStaticSpecs(1, "true"))
			done <- err
		}()
	}
	for range 8 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("workers did not start")
		}
	}
	require.Eventually(t, func() bool { return len(first.gate.waiting) == 32 }, time.Second, time.Millisecond)
	_, err = second.Validate(context.Background(), nil)
	require.NoError(t, err, "no-work validation must not need a compiler slot")
	_, err = second.Validate(context.Background(), pricingStaticSpecs(1, "true"))
	require.ErrorIs(t, err, ErrPricingBackpressure)
	close(release)
	for range 40 {
		require.NoError(t, <-done)
	}
	require.EqualValues(t, 8, maximum.Load())
	require.Empty(t, first.gate.active)
	require.Empty(t, first.gate.waiting)
	_, err = second.Validate(context.Background(), pricingStaticSpecs(1, "true"))
	require.NoError(t, err)
}

func TestPricingStaticCancellation(t *testing.T) {
	gate := newPricingCompileGate()
	for range 8 {
		gate.active <- struct{}{}
	}
	v := &PricingValidator{gate: gate, compiler: pricingCompileFunc(func(string) (uint64, error) {
		t.Error("canceled waiting candidate must not compile")
		return 0, nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := v.Validate(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	_, err = v.Validate(ctx, pricingStaticSpecs(1, "true"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = v.Validate(context.Background(), pricingStaticSpecs(1, "true"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, gate.waiting)

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	v = &PricingValidator{gate: newPricingCompileGate(), compiler: pricingCompileFunc(func(string) (uint64, error) {
		close(started)
		<-release
		return 0, nil
	})}
	done := make(chan error, 1)
	go func() {
		_, err := v.Validate(ctx, pricingStaticSpecs(2, "true"))
		done <- err
	}()
	<-started
	cancel()
	select {
	case <-done:
		t.Fatal("validation falsely claimed to preempt an in-flight compile")
	default:
	}
	close(release)
	require.ErrorIs(t, <-done, context.Canceled)
	require.Empty(t, v.gate.active)
}

func TestPricingStaticBoundedRealCompilation(t *testing.T) {
	v, err := NewPricingValidator()
	require.NoError(t, err)
	long := `"` + strings.Repeat("a", 2045) + `"=="` + strings.Repeat("b", 2045) + `"`
	dense := "!" + strings.Repeat("true && ", 127) + "true"
	dense += strings.Repeat(" ", 4096-len(dense))
	for _, source := range []string{long, dense} {
		result, err := v.Validate(context.Background(), pricingStaticSpecs(64, source))
		require.NoError(t, err)
		require.Equal(t, 64, result.CheckedExpressions)
		require.Len(t, result.CompileDurations, 64)
		for _, duration := range result.CompileDurations {
			require.Positive(t, duration)
			t.Logf("bounded 4096-byte expression compile/check/cost duration: %s", duration)
		}
	}
}
