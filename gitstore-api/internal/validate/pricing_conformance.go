// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// The pricing profile fingerprints observed dependency behaviour, not module
// versions, so a security or maintenance bump leaves stored pricing evidence
// valid unless it changes what pricing validation accepts. These corpora must
// exercise every acceptance boundary the profile delegates to cel-go and
// shopspring/decimal.

type pricingExpressionConformanceCase struct {
	source string
	accept bool
}

type pricingAmountConformanceCase struct {
	amount    string
	canonical string // empty when the amount is rejected
}

func pricingExpressionConformanceCorpus() []pricingExpressionConformanceCase {
	nested := strings.Repeat("(", pricingASTDepth+8) + "true" + strings.Repeat(")", pricingASTDepth+8)
	wide := strings.TrimSuffix(strings.Repeat(`region.code == "US" || `, 80), " || ")
	return []pricingExpressionConformanceCase{
		{`true`, true},
		{`false`, true},
		{`region.code == "US"`, true},
		{`region.code != "US"`, true},
		{`region.code == "US" || region.code == "CA"`, true},
		{`!(region.code == "US") && (true || false)`, true},
		{`"US" == region.code`, true},
		{`region.code == "\u00e9\U0001F600"`, true},
		{`42`, false},
		{`"true"`, false},
		{`1.5 == 1.5`, false},
		{`region.code == 1`, false},
		{`region.code`, false},
		{`region`, false},
		{`region["code"] == "US"`, false},
		{`region.typo == "US"`, false},
		{`has(region.code)`, false},
		{`size(region.code) > 0`, false},
		{`region.code.startsWith("U")`, false},
		{`region.code in ["US"]`, false},
		{`["US"].exists(c, c == region.code)`, false},
		{`customer.group == "vip"`, false},
		{`cart.total > 10`, false},
		{`true ? true : false`, false},
		{`b"US" == b"US"`, false},
		{`null == null`, false},
		{`{"a": true}["a"]`, false},
		{`region.code == "US" &&`, false},
		{nested, false},
		{wide, false},
		{strings.Repeat(" ", pricingExpressionBytes) + "true", false},
	}
}

func pricingAmountConformanceCorpus() []pricingAmountConformanceCase {
	return []pricingAmountConformanceCase{
		{"0", "0"},
		{"-0", "0"},
		{"+1", "1"},
		{"-1.5", "-1.5"},
		{"00012.34000000", "12.34"},
		{"9007199254740993.00000001", "9007199254740993.00000001"},
		{strings.Repeat("9", 26) + "." + strings.Repeat("9", 8), strings.Repeat("9", 26) + "." + strings.Repeat("9", 8)},
		{"-" + strings.Repeat("1", 34), "-" + strings.Repeat("1", 34)},
		{"0.00000001", "0.00000001"},
		{"1e2", ""},
		{"1.", ""},
		{".5", ""},
		{"0.000000001", ""},
		{strings.Repeat("1", 35), ""},
		{"1,5", ""},
		{" 1", ""},
		{"", ""},
	}
}

func pricingExpressionConformanceDigest() string {
	hash := sha256.New()
	_, _ = hash.Write([]byte("pricing-expression-conformance-v1\x00"))
	compiler, err := newPricingCELCompiler()
	if err != nil {
		_, _ = hash.Write([]byte("unavailable"))
		return hex.EncodeToString(hash.Sum(nil))
	}
	for _, c := range pricingExpressionConformanceCorpus() {
		_, _ = hash.Write([]byte(c.source + "\x00" + pricingExpressionOutcome(compiler, c.source) + "\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func pricingExpressionOutcome(compiler pricingCELCompiler, source string) string {
	cost, err := compiler.compile(source)
	switch {
	case errors.Is(err, ErrPricingValidatorUnavailable):
		return "unavailable"
	case err != nil:
		return "reject"
	default:
		return "accept:" + strconv.FormatUint(cost, 10)
	}
}

func pricingAmountConformanceDigest() string {
	hash := sha256.New()
	_, _ = hash.Write([]byte("pricing-amount-conformance-v1\x00"))
	for _, c := range pricingAmountConformanceCorpus() {
		_, _ = hash.Write([]byte(c.amount + "\x00" + pricingAmountOutcome(c.amount) + "\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func pricingAmountOutcome(amount string) string {
	parsed, err := ParsePricingAmount(amount)
	if err != nil {
		return ""
	}
	return parsed.String()
}
