// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func TestRepairMissingProductListingSafety(t *testing.T) {
	const bound = "22222222-2222-2222-2222-222222222222"
	expected := AuthoritativeResource{Kind: "Product", UID: "11111111-1111-1111-1111-111111111111",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	wrongShard := int((productNamespaceShard(expected.UID) + 1) % productNamespaceShardCount)
	tests := []struct {
		name       string
		binding    string
		currentUID string
		version    string
		conflict   int
		proofErr   error
		shardErr   error
		insertErr  error
		wantErr    error
		wantChecks int
		wantWrites int
	}{
		{name: "bound and absent", binding: bound, currentUID: bound, conflict: -1, wantChecks: 64, wantWrites: 1},
		{name: "namespace recreated", binding: bound, currentUID: "33333333-3333-3333-3333-333333333333", conflict: -1, wantErr: datastore.ErrConflict},
		{name: "legacy unbound", currentUID: bound, conflict: -1, wantErr: datastore.ErrConflict},
		{name: "authority changed", binding: bound, currentUID: bound, version: "8", conflict: -1, wantErr: datastore.ErrConflict},
		{name: "uid uniqueness unproved", binding: bound, currentUID: bound, conflict: -1, proofErr: datastore.ErrRepairRequired, wantErr: datastore.ErrConflict},
		{name: "shard absence unproved", binding: bound, currentUID: bound, conflict: -1, shardErr: errors.New("timeout"), wantChecks: 1, wantErr: datastore.ErrConflict},
		{name: "wrong shard duplicate", binding: bound, currentUID: bound, conflict: wrongShard, wantChecks: wrongShard + 1, wantErr: datastore.ErrConflict},
		{name: "uncertain insert", binding: bound, currentUID: bound, conflict: -1, insertErr: errors.New("timeout"), wantChecks: 64, wantWrites: 1, wantErr: datastore.ErrRepairRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inFence, checks, writes := false, 0, 0
			ops := productListingRepairOps{
				fence: func(_ context.Context, namespace, uid string, run func() error) error {
					if namespace != expected.Namespace || uid != bound || tt.currentUID != uid {
						return datastore.ErrConflict
					}
					inFence = true
					defer func() { inFence = false }()
					return run()
				},
				lookup: func(_ context.Context, action RepairAction) (*AuthoritativeResource, error) {
					if !inFence || action.ResourceNamespace != expected.Namespace || !action.ResourceCreationTimestamp.Equal(expected.CreationTimestamp) {
						t.Fatal("lookup outside exact-identity fence")
					}
					current := expected
					if tt.version != "" {
						current.ResourceVersion = tt.version
					}
					return &current, nil
				},
				binding: func(context.Context, AuthoritativeResource) (string, error) {
					if !inFence {
						t.Fatal("binding read outside fence")
					}
					return tt.binding, nil
				},
				proveUniqueAuthority: func(context.Context, AuthoritativeResource, string) error {
					if !inFence {
						t.Fatal("proof outside fence")
					}
					return tt.proofErr
				},
				shardHasUID: func(_ context.Context, namespace string, shard int8, uid string) (bool, error) {
					if !inFence || namespace != expected.Namespace || uid != expected.UID || int(shard) != checks {
						t.Fatal("shard query outside fence or missing UID constraint")
					}
					checks++
					return int(shard) == tt.conflict, tt.shardErr
				},
				insert: func(_ context.Context, row ProjectionRecord) (bool, error) {
					if !inFence || !row.Equal(productListingProjection(expected)) {
						t.Fatal("insert outside fence or wrong identity")
					}
					writes++
					return tt.insertErr == nil, tt.insertErr
				},
			}
			applied, err := repairMissingProductListing(t.Context(), expected, bound, ops)
			if !errors.Is(err, tt.wantErr) || checks != tt.wantChecks || writes != tt.wantWrites ||
				applied != (tt.wantWrites == 1 && tt.wantErr == nil) {
				t.Fatalf("applied=%v checks=%d writes=%d error=%v", applied, checks, writes, err)
			}
		})
	}
}

func TestProductListingProductionRepairRemainsDisabled(t *testing.T) {
	// Nil sessions make any accidental database access fail immediately.
	store := &scyllaDatastore{}
	if store.ProductProjectionMaintenanceStore() != nil {
		t.Fatal("Product listing maintenance must not be exposed before safety is proved")
	}
	done, err := store.MaintainProductListingProjection(t.Context())
	if done || !errors.Is(err, datastore.ErrRepairRequired) {
		t.Fatalf("maintenance done=%v error=%v", done, err)
	}
	resource := AuthoritativeResource{
		Kind: "Product", UID: "11111111-1111-1111-1111-111111111111",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	applied, err := (&scyllaProjectionRepairStore{}).RepairMissingProductListing(t.Context(), resource)
	if applied || !errors.Is(err, datastore.ErrRepairRequired) {
		t.Fatalf("applied=%v error=%v", applied, err)
	}
}

func TestRepairMissingProductListingRejectsUnboundInput(t *testing.T) {
	applied, err := repairMissingProductListing(t.Context(), AuthoritativeResource{Kind: "Product"}, "", productListingRepairOps{})
	if applied || !errors.Is(err, datastore.ErrRepairRequired) {
		t.Fatalf("applied=%v error=%v", applied, err)
	}
}
