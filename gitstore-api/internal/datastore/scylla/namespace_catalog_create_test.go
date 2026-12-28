// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func TestOwnedProductVariantCreateRequiresPositiveVerifier(t *testing.T) {
	store := &scyllaDatastore{}
	err := store.createProductVariantWithNamespaceCatalogOperation(context.Background(), &datastore.ProductVariant{}, nil)
	if !errors.Is(err, datastore.ErrProjectionNotReady) {
		t.Fatalf("incomplete CREATE protocol reached storage without a verifier: %v", err)
	}
}
