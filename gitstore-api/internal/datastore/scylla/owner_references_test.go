// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOwnerReferenceDependentSchemaIsScopePartitioned(t *testing.T) {
	assert.Equal(t, "owner_reference_dependents", ownerReferenceDependentsTable)
	// The migration's partition key is deliberately namespace/repository/owner/
	// blocking. The remaining fields form the ordered Product keyset.
	row := ownerReferenceDependentRow{
		Namespace: "acme", RepositoryID: "repo-1", OwnerUID: "owner",
		BlockOwnerDeletion: false, DependentKind: "Product", DependentUID: "product-2",
	}
	assert.Equal(t, "acme", row.Namespace)
	assert.Equal(t, "repo-1", row.RepositoryID)
	assert.Equal(t, "Product", row.DependentKind)
}

func TestDecodeOwnerReferencesSupportsLegacyAndAdditiveRecords(t *testing.T) {
	references, err := decodeOwnerReferences(nil)
	require.NoError(t, err)
	assert.Nil(t, references)

	raw, err := json.Marshal([]catalog.OwnerReference{{UID: "owner", Kind: "CategoryTaxonomy"}})
	require.NoError(t, err)
	references, err = decodeOwnerReferences(raw)
	require.NoError(t, err)
	require.Len(t, references, 1)
	assert.False(t, references[0].BlockOwnerDeletion, "legacy omitted flag defaults to non-blocking")
	assert.Equal(t, datastore.MaxOwnerDependentPageSize, datastore.DefaultPageSize)
}

func TestOwnerReferenceProjectionFailureIsRetriedAsRollForwardRecovery(t *testing.T) {
	injector := newTestFailureInjector()
	injector.fail("converge-owner-references", failureBefore)
	executor := newMutationExecutor(injector)
	authoritative, projection := "old", "old"
	err := executor.executeUpdate(context.Background(), "2",
		mutationAction{
			Step: datastore.MutationStep{Action: "update-authoritative"},
			Apply: func(context.Context) error {
				authoritative = "new"
				return nil
			},
		},
		mutationAction{
			Step: datastore.MutationStep{
				ResourceKind: "Product", Projection: ownerReferenceDependentsTable, Action: "converge-owner-references",
			},
			Apply: func(context.Context) error {
				if projection == "new" {
					return errors.New("projection unexpectedly written twice")
				}
				projection = "new"
				return nil
			},
		},
	)
	require.NoError(t, err)
	assert.Equal(t, "new", authoritative)
	assert.Equal(t, "new", projection)
}

func TestProductOwnerReferenceDeleteRetiresGuardWithRow(t *testing.T) {
	intent := productMutationIntent{
		Operation: "update", OperationID: "update-operation",
		UIDClaimGeneration: 3, NamespaceUID: gocql.UUID{1},
	}
	row := ownerReferenceDependentRow{
		Namespace: "shop", RepositoryID: "repo", OwnerUID: "owner",
		DependentKind: "Product", DependentUID: "old-product",
	}
	deleteStatement := "DELETE FROM owner_reference_dependents WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? AND dependent_kind=? AND dependent_uid=?"
	deleteArgs := []any{row.Namespace, row.RepositoryID, row.OwnerUID, false, row.DependentKind, row.DependentUID}
	insertStatement := "INSERT INTO owner_reference_dependents (namespace,repository_id,owner_uid,block_owner_deletion,dependent_kind,dependent_uid) VALUES (?,?,?,?,?,?)"
	insertArgs := deleteArgs
	retired, live := false, false
	var pendingQuery string
	var pendingValues []any
	execute := func(query string, values []any) (bool, error) {
		require.True(t, strings.HasPrefix(query, "BEGIN BATCH "))
		require.True(t, strings.HasSuffix(query, "; APPLY BATCH"))
		switch {
		case strings.Contains(query, "SET product_projection_retired=true"):
			require.Contains(t, query, "AND product_namespace_uid=? AND product_projection_retired=?; "+deleteStatement)
			require.Equal(t, []any{row.Namespace, row.RepositoryID, row.OwnerUID, false, "Product:" + row.DependentUID,
				intent.UIDClaimGeneration, intent.OperationID, intent.LeaseEpoch, "", intent.NamespaceUID}, values[:10])
			require.Equal(t, deleteArgs, values[11:])
			if values[10] != retired {
				return false, nil
			}
			if values[10] == false && pendingQuery == "" {
				pendingQuery = query
				pendingValues = append([]any(nil), values...)
			}
			retired, live = true, false
		default:
			require.Contains(t, query, "AND product_projection_retired=false; "+insertStatement)
			require.Equal(t, insertArgs, values[11:])
			if retired {
				return false, nil
			}
			live = true
		}
		return true, nil
	}

	require.NoError(t, executeProductOwnerReferenceMutation(intent, row, insertStatement, insertArgs, execute))
	require.NoError(t, executeProductOwnerReferenceMutation(intent, row, deleteStatement, deleteArgs, execute))
	require.True(t, retired)
	require.False(t, live)
	applied, err := execute(pendingQuery, pendingValues)
	require.NoError(t, err)
	require.False(t, applied, "a delayed original delete must not pass the retired guard")
	require.ErrorIs(t, executeProductOwnerReferenceMutation(intent, row, insertStatement, insertArgs, execute), datastore.ErrConflict)

	// A repeated delete repairs an already-retired guard if a retained row exists.
	live = true
	require.NoError(t, executeProductOwnerReferenceMutation(intent, row, deleteStatement, deleteArgs, execute))
	require.False(t, live)
}

func TestProductOwnerReferenceMoveKeepsSharedPhysicalKeysOnRetry(t *testing.T) {
	refs := []catalog.OwnerReference{
		{UID: "category", RepositoryID: "shared-repository"},
		{UID: "repository-owner"},
		{UID: "blocked", RepositoryID: "shared-repository", BlockOwnerDeletion: true},
	}
	previous := productOwnerReferenceRows("shop", "old-repository", "product", "name", "2", refs)
	current := productOwnerReferenceRows("shop", "new-repository", "product", "name", "2", refs)
	live := make(map[productOwnerReferenceKey]ownerReferenceDependentRow)
	for _, row := range previous {
		live[productOwnerReferenceRowKey(row)] = row
	}
	var removed []productOwnerReferenceKey
	remove := func(row ownerReferenceDependentRow) error {
		key := productOwnerReferenceRowKey(row)
		removed = append(removed, key)
		delete(live, key)
		return nil
	}
	upsert := func(row ownerReferenceDependentRow) error {
		live[productOwnerReferenceRowKey(row)] = row
		return nil
	}

	for range 2 {
		require.NoError(t, syncProductOwnerReferenceRows(previous, current, remove, upsert))
	}
	require.Equal(t, []productOwnerReferenceKey{
		productOwnerReferenceRowKey(previous[1]), productOwnerReferenceRowKey(previous[1]),
	}, removed)
	require.Len(t, live, len(current))
	for _, row := range current {
		require.Equal(t, row, live[productOwnerReferenceRowKey(row)])
	}
	require.NotContains(t, live, productOwnerReferenceRowKey(previous[1]))
}

func TestProductOwnerReferenceUpdateNeverDeletesRetainedRow(t *testing.T) {
	refs := []catalog.OwnerReference{{UID: "category"}}
	previous := productOwnerReferenceRows("shop", "repo", "product", "name", "1", refs)
	current := productOwnerReferenceRows("shop", "repo", "product", "name", "2", refs)
	var deletes int
	var written ownerReferenceDependentRow
	for range 2 {
		require.NoError(t, syncProductOwnerReferenceRows(previous, current,
			func(ownerReferenceDependentRow) error { deletes++; return nil },
			func(row ownerReferenceDependentRow) error { written = row; return nil }))
	}
	require.Zero(t, deletes, "a delayed delete cannot erase a retained key if no delete was issued")
	require.Equal(t, "2", written.ResourceVersion)
}

func TestProductOwnerReferenceRecoveryReopensOnlyRetainedKeyAtNewEpoch(t *testing.T) {
	oldRepository, newRepository := gocql.UUID{1}, gocql.UUID{2}
	productUID := gocql.UUID{3}
	refs, err := json.Marshal([]catalog.OwnerReference{
		{UID: "category", RepositoryID: "shared"},
		{UID: "repository-owner"},
	})
	require.NoError(t, err)
	previous := &productRow{Namespace: "shop", UID: productUID, RepositoryID: &oldRepository, OwnerReferences: string(refs)}
	next := &productRow{Namespace: "shop", UID: productUID, RepositoryID: &newRepository, OwnerReferences: string(refs)}
	retained, err := productRetainedDependentFenceRows(productMutationPayload{Previous: previous, Next: next})
	require.NoError(t, err)
	require.Len(t, retained, 1)
	shared := productOwnerReferenceKey{"shop", "shared", "category", productUID.String(), false}
	require.True(t, retained[shared])

	generation, oldEpoch, retired := int64(3), int64(1), true
	operation := "update-operation"
	intent := productMutationIntent{
		Operation: "update", OperationID: operation, UIDClaimGeneration: generation, LeaseEpoch: 2,
	}
	require.False(t, productDependentKeepRetired(intent, &generation, &operation, &oldEpoch, &retired, retained[shared]))
	require.True(t, productDependentKeepRetired(intent, &generation, &operation, &oldEpoch, &retired, false))
	intent.LeaseEpoch = oldEpoch
	require.True(t, productDependentKeepRetired(intent, &generation, &operation, &oldEpoch, &retired, true))
	intent.LeaseEpoch++
	intent.Operation = "delete"
	require.True(t, productDependentKeepRetired(intent, &generation, &operation, &oldEpoch, &retired, true))
}
