// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package testutil

import (
	"encoding/json"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// ProductVariantSource completes a test ProductVariant into a valid admitted
// create candidate, as catalog admission would: a positive generation and
// resource version, a parent productRef, and a spec whose sku/productRef match
// the indexed columns. An empty SKU stays unassigned (#500) and is omitted from
// the spec. Explicit fields, including authored spec keys, are preserved; the
// same pointer is returned.
func ProductVariantSource(v *datastore.ProductVariant) *datastore.ProductVariant {
	if v.ProductRefName == "" {
		v.ProductRefName = "parent"
	}
	if v.Generation < 1 {
		v.Generation = 1
	}
	if v.ResourceVersion == "" {
		v.ResourceVersion = "1"
	}
	if v.APIVersion == "" {
		v.APIVersion = "catalog.gitstore.dev/v1beta1"
	}
	if v.Kind == "" {
		v.Kind = "ProductVariant"
	}
	source := map[string]any{}
	if len(v.Spec) != 0 {
		if err := json.Unmarshal(v.Spec, &source); err != nil {
			panic(err)
		}
	}
	if _, ok := source["title"]; !ok {
		source["title"] = v.Name
	}
	if _, ok := source["productRef"]; !ok { // keep deliberately mismatched authored sources
		source["productRef"] = map[string]string{"name": v.ProductRefName}
	}
	if _, ok := source["sku"]; !ok && v.SKU != "" {
		source["sku"] = v.SKU
	}
	spec, err := json.Marshal(source)
	if err != nil {
		panic(err)
	}
	v.Spec = spec
	return v
}
