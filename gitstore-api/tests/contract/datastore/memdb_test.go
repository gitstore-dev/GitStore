// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build memdb

// Wires the contract suite against the memdb backend.

package datastore_contract_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
)

func newMemdbDatastore(t *testing.T) datastore.Datastore {
	t.Helper()
	store, err := memdb.New()
	if err != nil {
		t.Fatalf("failed to create memdb datastore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestContractMemdb(t *testing.T) {
	RunContractSuite(t, newMemdbDatastore(t))
}

func TestPaginationMemdb(t *testing.T) {
	RunPaginationSuite(t, newMemdbDatastore(t))
}

func TestProductVariantSKUMemdb(t *testing.T) {
	RunProductVariantSKUContract(t, newMemdbDatastore(t))
}

func TestProductVariantMutationSKUMemdb(t *testing.T) {
	RunProductVariantMutationSKUContract(t, newMemdbDatastore(t))
}

func TestProductVariantClaimRaceMemdb(t *testing.T) {
	RunProductVariantClaimRaceContract(t, newMemdbDatastore(t))
}

func TestProductVariantParentResolutionMemdb(t *testing.T) {
	RunProductVariantParentResolutionContract(t, newMemdbDatastore(t))
}

func TestProductVariantStatusMemdb(t *testing.T) {
	RunProductVariantStatusContract(t, newMemdbDatastore(t))
}

func TestProductVariantPagesMemdb(t *testing.T) {
	RunProductVariantPagesContract(t, newMemdbDatastore(t))
}

func TestCollectionMembershipMemdb(t *testing.T) {
	RunCollectionMembershipContract(t, newMemdbDatastore(t))
}
