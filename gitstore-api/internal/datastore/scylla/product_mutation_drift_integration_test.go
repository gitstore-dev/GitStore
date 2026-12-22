// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

type productDriftAdvancer interface {
	AdvanceProductMutationDrift(context.Context) error
}

type productDriftBatchAdvancer interface {
	AdvanceProductMutationDriftBatch(context.Context, int) error
}

func TestProductDriftBatchStopsAfterOneSweep(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))
	batch := first.(productDriftBatchAdvancer)
	readPhase := func() int {
		t.Helper()
		var data []byte
		require.NoError(t, raw.Query(
			"SELECT paging_state FROM product_listing_projection_states_by_id WHERE id='product-authority-claims-v1'",
		).Scan(&data))
		var progress struct {
			Phase int `json:"phase"`
		}
		require.NoError(t, json.Unmarshal(data, &progress))
		return progress.Phase
	}
	require.NoError(t, batch.AdvanceProductMutationDriftBatch(ctx, 16))
	require.Equal(t, 4, readPhase(), "the batch must stop when a sweep completes")
	require.NoError(t, batch.AdvanceProductMutationDriftBatch(ctx, 16))
	require.Equal(t, 1, readPhase(), "the next turn only starts the next sweep")
}

func TestProductDriftSweepResumesAndDetectsMissingClaim(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "drift-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "drift-product")
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))

	completed := false
	for turn := 0; turn < 128; turn++ {
		store := first
		if turn%2 != 0 {
			store = second
		}
		require.NoError(t, store.(productDriftAdvancer).AdvanceProductMutationDrift(ctx))
		var rawProgress []byte
		require.NoError(t, raw.Query(
			"SELECT paging_state FROM product_listing_projection_states_by_id WHERE id='product-authority-claims-v1'",
		).Scan(&rawProgress))
		var progress struct {
			Phase int `json:"phase"`
		}
		require.NoError(t, json.Unmarshal(rawProgress, &progress))
		if progress.Phase == 4 {
			completed = true
			break
		}
	}
	require.True(t, completed, "bounded turns must durably complete across independent stores")

	require.NoError(t, raw.Query("DELETE FROM product_uid_claims_by_uid WHERE uid=?", mustProductUUID(t, product.UID)).Exec())
	var detected bool
	for turn := 0; turn < 128; turn++ {
		err := second.(productDriftAdvancer).AdvanceProductMutationDrift(ctx)
		if errors.Is(err, datastore.ErrRepairRequired) {
			detected = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, detected, "recurring verification must detect unproven missing claims")
	_, err := first.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}
