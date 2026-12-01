// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"strings"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/lifecycle"
	"github.com/gitstore-dev/gitstore/lifecycle/productvariant"
)

// CheckProductVariantSKUTransition evaluates the SKU machine for a candidate
// publication. ownerUID reports the variant currently holding the candidate SKU
// in the namespace, or "" when it is free; it is consulted only after the
// transition itself is allowed, so a forbidden reassignment never performs a
// lookup. Backends supply their own lookup and keep claim publication separate.
func CheckProductVariantSKUTransition(current, candidate *ProductVariant, ownerUID func() (string, error)) error {
	if err := ValidateCatalogUpdateVersion(current.ResourceVersion, current.ResourceVersion, candidate.ResourceVersion); err != nil {
		return err
	}
	state, event := productvariant.Unassigned, productvariant.WithoutSKU
	if current.SKU != "" {
		state, event = productvariant.Assigned, productvariant.KeepSKU
		if candidate.SKU == "" {
			event = productvariant.ClearSKU
		} else if candidate.SKU != current.SKU {
			event = productvariant.ReplaceSKU
		}
	} else if candidate.SKU != "" {
		event = productvariant.AssignSKU
	}
	evidence := lifecycle.Evidence{
		productvariant.LiveIncarnation: lifecycle.Allowed, productvariant.VersionCurrent: lifecycle.Allowed,
		productvariant.SKUUnchanged: lifecycle.Allowed,
	}
	if current.DeletionTimestamp != nil {
		evidence[productvariant.LiveIncarnation] = lifecycle.Denied
	}
	decision := productvariant.SKU().Evaluate(state, event, evidence)
	if decision.Outcome() == lifecycle.Denied {
		return ErrConflict
	}
	if decision.Outcome() == lifecycle.Unevaluable && decision.Guard() != productvariant.NamespaceClaimAvailable {
		return ErrProjectionNotReady
	}
	if candidate.SKU == "" {
		return nil
	}
	owner, err := ownerUID()
	if err != nil {
		return err
	}
	if owner != "" && owner != current.UID {
		return ErrAlreadyExists
	}
	evidence[productvariant.NamespaceClaimAvailable] = lifecycle.Allowed
	if productvariant.SKU().Evaluate(state, event, evidence).Outcome() != lifecycle.Allowed {
		return ErrProjectionNotReady
	}
	return nil
}

// ParseProductVariantSKUClaimKey returns the SKU of a declared "sku:" claim key.
func ParseProductVariantSKUClaimKey(key string) (string, bool) {
	value, found := strings.CutPrefix(key, "sku:")
	if !found || strings.TrimSpace(value) == "" || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", false
	}
	return value, true
}
