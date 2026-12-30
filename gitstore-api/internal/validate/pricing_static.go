// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
)

const (
	PricingStaticProfile = "pricing-static-v1"
	// PricingCandidateVariantLimit bounds collection before compiler admission.
	PricingCandidateVariantLimit = pricingVariantsPerCandidate

	pricingExpressionBytes         = 4096
	pricingASTDepth                = 32
	pricingASTNodes                = 256
	pricingConstraintsPerPrice     = 16
	pricingPricesPerVariant        = 64
	pricingExpressionsPerVariant   = 128
	pricingBytesPerVariant         = 256 * 1024
	pricingVariantsPerCandidate    = 64
	pricingPricesPerCandidate      = 1024
	pricingExpressionsPerCandidate = 2048
	pricingBytesPerCandidate       = 2 * 1024 * 1024
	pricingCostPerExpression       = 1000
	pricingCostPerCandidate        = 100000
	pricingCompileWorkers          = 8
	pricingWaitingCandidates       = 32
	pricingValidationDeadline      = 2 * time.Second
)

var (
	ErrPricingValidatorUnavailable = errors.New("pricing validator unavailable")
	ErrPricingBackpressure         = errors.New("pricing validator capacity exhausted")
	processPricingCompileGate      = newPricingCompileGate()
)

type PricingFieldError struct {
	Field  string
	Reason string
}

func (e *PricingFieldError) Error() string { return e.Field + ": " + e.Reason }

type PricingValidationResult struct {
	CheckedExpressions          int
	CheckedExpressionsByVariant []int
	EstimatedMaximumCost        uint64
	CompileDurations            []time.Duration
}

type PricingStaticValidator interface {
	Validate(context.Context, []catalog.ProductVariantSpec) (PricingValidationResult, error)
}

type pricingStaticCompiler interface {
	compile(string) (uint64, error)
}

type PricingValidator struct {
	compiler pricingStaticCompiler
	gate     *pricingCompileGate
}

func NewPricingValidator() (*PricingValidator, error) {
	compiler, err := newPricingCELCompiler()
	if err != nil {
		return nil, err
	}
	return &PricingValidator{compiler: compiler, gate: processPricingCompileGate}, nil
}

func newPricingCELCompiler() (pricingCELCompiler, error) {
	env, err := cel.NewEnv(
		cel.ClearMacros(),
		cel.Variable("region", cel.MapType(cel.StringType, cel.StringType)),
		cel.ParserRecursionLimit(pricingASTDepth),
		cel.ParserExpressionSizeLimit(pricingExpressionBytes),
	)
	if err != nil {
		return pricingCELCompiler{}, fmt.Errorf("%w: %v", ErrPricingValidatorUnavailable, err)
	}
	return pricingCELCompiler{env: env}, nil
}

// Validate checks a complete candidate before compilation. A result is suitable
// for positive evidence only when the returned error is nil.
func (v *PricingValidator) Validate(ctx context.Context, specs []catalog.ProductVariantSpec) (PricingValidationResult, error) {
	ctx, cancel := context.WithTimeout(ctx, pricingValidationDeadline)
	defer cancel()
	var result PricingValidationResult
	if err := ctx.Err(); err != nil {
		return result, err
	}
	expressions, err := pricingPreflight(specs)
	if err != nil {
		return result, err
	}
	result.CheckedExpressionsByVariant = make([]int, len(specs))
	if len(expressions) == 0 {
		return result, ctx.Err()
	}
	if v == nil || v.compiler == nil || v.gate == nil {
		return result, ErrPricingValidatorUnavailable
	}
	release, err := v.gate.acquire(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	for _, expression := range expressions {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		start := time.Now()
		cost, err := v.compiler.compile(expression.source)
		result.CompileDurations = append(result.CompileDurations, time.Since(start))
		// CEL compilation is bounded by the profile, but is not preemptible.
		if contextErr := ctx.Err(); contextErr != nil {
			return result, contextErr
		}
		if err != nil {
			if errors.Is(err, ErrPricingValidatorUnavailable) {
				return result, err
			}
			return result, &PricingFieldError{Field: expression.field, Reason: err.Error()}
		}
		if cost > pricingCostPerExpression {
			return result, &PricingFieldError{Field: expression.field, Reason: "estimated maximum cost must be known and at most 1000"}
		}
		if result.EstimatedMaximumCost+cost > pricingCostPerCandidate {
			return result, &PricingFieldError{Field: expression.field, Reason: "candidate estimated maximum cost exceeds 100000"}
		}
		result.EstimatedMaximumCost += cost
		result.CheckedExpressions++
		result.CheckedExpressionsByVariant[expression.variantIndex]++
	}
	return result, ctx.Err()
}

type pricingExpression struct {
	field        string
	source       string
	variantIndex int
}

func pricingPreflight(specs []catalog.ProductVariantSpec) ([]pricingExpression, error) {
	if len(specs) > pricingVariantsPerCandidate {
		return nil, &PricingFieldError{Field: "variants", Reason: "candidate contains more than 64 changed variants"}
	}
	var expressions []pricingExpression
	totalPrices, totalBytes := 0, 0
	for variantIndex := range specs {
		pricing := specs[variantIndex].Pricing
		if pricing == nil || pricing.PriceSet == nil {
			continue
		}
		field := fmt.Sprintf("variants[%d].spec.pricing.priceSet.prices", variantIndex)
		prices := pricing.PriceSet.Prices
		totalPrices += len(prices)
		if len(prices) > pricingPricesPerVariant || totalPrices > pricingPricesPerCandidate {
			return nil, &PricingFieldError{Field: field, Reason: "price count exceeds 64 per variant or 1024 per candidate"}
		}
		variantExpressions, variantBytes := 0, 0
		for priceIndex := range prices {
			eligibility := prices[priceIndex].Eligibility
			if eligibility == nil {
				continue
			}
			field := fmt.Sprintf("%s[%d].eligibility.constraints", field, priceIndex)
			if len(eligibility.Constraints) > pricingConstraintsPerPrice {
				return nil, &PricingFieldError{Field: field, Reason: "price contains more than 16 constraints"}
			}
			for constraintIndex := range eligibility.Constraints {
				source := eligibility.Constraints[constraintIndex].Expression
				field := fmt.Sprintf("%s[%d].expression", field, constraintIndex)
				if len(source) > pricingExpressionBytes || !utf8.ValidString(source) {
					return nil, &PricingFieldError{Field: field, Reason: "expression must be valid UTF-8 of at most 4096 bytes"}
				}
				variantExpressions++
				variantBytes += len(source)
				totalBytes += len(source)
				if variantExpressions > pricingExpressionsPerVariant || len(expressions) >= pricingExpressionsPerCandidate {
					return nil, &PricingFieldError{Field: field, Reason: "expression count exceeds 128 per variant or 2048 per candidate"}
				}
				if variantBytes > pricingBytesPerVariant || totalBytes > pricingBytesPerCandidate {
					return nil, &PricingFieldError{Field: field, Reason: "expression bytes exceed 256 KiB per variant or 2 MiB per candidate"}
				}
				expressions = append(expressions, pricingExpression{field: field, source: source, variantIndex: variantIndex})
			}
		}
	}
	return expressions, nil
}

type pricingCELCompiler struct{ env *cel.Env }

func (c pricingCELCompiler) compile(source string) (uint64, error) {
	checked, issues := c.env.Compile(source)
	if issues.Err() != nil {
		return 0, errors.New("expression must compile and type-check under pricing-static-v1")
	}
	if !checked.OutputType().IsExactType(cel.BoolType) {
		return 0, errors.New("expression must have Boolean result type")
	}
	if err := validatePricingAST(checked.NativeRep()); err != nil {
		return 0, err
	}
	cost, err := c.env.EstimateCost(checked, pricingUnknownSizes{})
	if err != nil {
		return 0, fmt.Errorf("%w: static cost estimation failed", ErrPricingValidatorUnavailable)
	}
	return cost.Max, nil
}

// Unknown input sizes stay unknown; literal comparisons can still have a finite
// bound, but comparing two unbounded input strings cannot invent one.
type pricingUnknownSizes struct{}

func (pricingUnknownSizes) EstimateSize(checker.AstNode) *checker.SizeEstimate { return nil }
func (pricingUnknownSizes) EstimateCallCost(string, string, *checker.AstNode, []checker.AstNode) *checker.CallEstimate {
	return nil
}

func validatePricingAST(checked *ast.AST) error {
	nodes := 0
	var visit func(ast.Expr, int, bool) error
	visit = func(expr ast.Expr, depth int, regionRoot bool) error {
		nodes++
		if depth > pricingASTDepth || nodes > pricingASTNodes {
			return errors.New("expression exceeds AST depth 32 or 256 nodes")
		}
		switch expr.Kind() {
		case ast.LiteralKind:
			if typ := expr.AsLiteral().Type(); typ != types.BoolType && typ != types.StringType {
				return errors.New("only Boolean and string literals are permitted")
			}
		case ast.IdentKind:
			if !regionRoot || expr.AsIdent() != "region" {
				return errors.New("only the region.code path is permitted")
			}
		case ast.SelectKind:
			selectExpr := expr.AsSelect()
			if selectExpr.IsTestOnly() || selectExpr.FieldName() != "code" ||
				selectExpr.Operand().Kind() != ast.IdentKind || selectExpr.Operand().AsIdent() != "region" {
				return errors.New("only the region.code path is permitted")
			}
			return visit(selectExpr.Operand(), depth+1, true)
		case ast.CallKind:
			call := expr.AsCall()
			args := call.Args()
			typ := cel.BoolType
			allowed := !call.IsMemberFunction()
			switch call.FunctionName() {
			case operators.LogicalNot:
				allowed = allowed && len(args) == 1
			case operators.LogicalAnd, operators.LogicalOr:
				allowed = allowed && len(args) >= 2
			case operators.Equals, operators.NotEquals:
				allowed = allowed && len(args) == 2
				typ = cel.StringType
			default:
				allowed = false
			}
			if !allowed {
				return errors.New("expression uses a forbidden function or operator")
			}
			for _, arg := range args {
				if !checked.GetType(arg.ID()).IsExactType(typ) {
					return errors.New("logical operators require Boolean operands; equality requires string operands")
				}
				if err := visit(arg, depth+1, false); err != nil {
					return err
				}
			}
		default:
			return errors.New("expression uses a forbidden AST construct")
		}
		return nil
	}
	return visit(checked.Expr(), 1, false)
}

type pricingCompileGate struct {
	active  chan struct{}
	waiting chan struct{}
}

func newPricingCompileGate() *pricingCompileGate {
	return &pricingCompileGate{active: make(chan struct{}, pricingCompileWorkers), waiting: make(chan struct{}, pricingWaitingCandidates)}
}

func (g *pricingCompileGate) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case g.active <- struct{}{}:
		return func() { <-g.active }, nil
	default:
	}
	select {
	case g.waiting <- struct{}{}:
		defer func() { <-g.waiting }()
	default:
		return nil, ErrPricingBackpressure
	}
	select {
	case g.active <- struct{}{}:
		return func() { <-g.active }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
