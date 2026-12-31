// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"time"
	"unicode/utf8"
)

// ProductVariantPricingDigest binds admitted content, not monetary validity or
// eligibility. Optional objects stay distinct; nil and empty lists coincide.
func ProductVariantPricingDigest(pricing *PricingDefinition) (string, error) {
	e := pricingContentEncoder{hash: sha256.New(), field: "spec.pricing"}
	_, _ = e.hash.Write([]byte("product-variant-pricing-v1\x00"))
	e.present(pricing != nil)
	if pricing != nil {
		e.present(pricing.PriceSet != nil)
		if set := pricing.PriceSet; set != nil {
			e.field = "spec.pricing.priceSet.name"
			e.text(set.Name)
			if e.err != nil {
				return "", e.err
			}
			e.number(uint64(len(set.Prices)))
			for i := range set.Prices {
				e.field = fmt.Sprintf("spec.pricing.priceSet.prices[%d]", i)
				price := &set.Prices[i]
				e.text(price.Name, price.CurrencyCode, price.Amount)
				e.number(uint64(int64(price.Priority)))
				e.timestamp(price.ValidFromTime)
				e.timestamp(price.ValidUntilTime)
				e.present(price.Quantity != nil)
				if quantity := price.Quantity; quantity != nil {
					e.number(uint64(int64(quantity.Min)))
					e.present(quantity.Max != nil)
					if quantity.Max != nil {
						e.number(uint64(int64(*quantity.Max)))
					}
				}
				e.present(price.Strategy != nil)
				if price.Strategy != nil {
					e.text(price.Strategy.Type)
				}
				e.present(price.Eligibility != nil)
				if eligibility := price.Eligibility; eligibility != nil && e.err == nil {
					e.text(eligibility.Operator)
					e.number(uint64(len(eligibility.Constraints)))
					for j := range eligibility.Constraints {
						e.field = fmt.Sprintf("spec.pricing.priceSet.prices[%d].eligibility.constraints[%d]", i, j)
						constraint := &eligibility.Constraints[j]
						e.text(constraint.Name, constraint.Expression)
						if e.err != nil {
							return "", e.err
						}
					}
				}
				if e.err != nil {
					return "", e.err
				}
			}
		}
	}
	if e.err != nil {
		return "", e.err
	}
	return hex.EncodeToString(e.hash.Sum(nil)), nil
}

// The v1 encoding is domain-separated, with one-byte presence flags,
// big-endian uint64 lengths/integers and exact UTF-8 bytes in model list order.
// Signed integers use their two's-complement uint64 representation.
type pricingContentEncoder struct {
	hash  hash.Hash
	field string
	err   error
}

func (e *pricingContentEncoder) present(present bool) {
	var value [1]byte
	if present {
		value[0] = 1
	}
	_, _ = e.hash.Write(value[:])
}

func (e *pricingContentEncoder) number(number uint64) {
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], number)
	_, _ = e.hash.Write(encoded[:])
}

func (e *pricingContentEncoder) text(values ...string) {
	for _, value := range values {
		if e.err != nil {
			return
		}
		if !utf8.ValidString(value) {
			e.err = fmt.Errorf("%s: pricing content is not valid UTF-8", e.field)
			return
		}
		e.number(uint64(len(value)))
		_, _ = e.hash.Write([]byte(value))
	}
}

func (e *pricingContentEncoder) timestamp(value *time.Time) {
	e.present(value != nil)
	if value == nil || e.err != nil {
		return
	}
	if _, err := value.MarshalText(); err != nil {
		e.err = fmt.Errorf("%s: invalid pricing timestamp: %w", e.field, err)
		return
	}
	// Bind the exact instant independently of offset spelling or monotonic data.
	e.number(uint64(value.Unix()))
	e.number(uint64(value.Nanosecond()))
}
