// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type scyllaProductCanonicalFenceStore struct{ store *scyllaDatastore }

func (s scyllaProductCanonicalFenceStore) read(ctx context.Context, row *productRow) (productNameSnapshot, error) {
	var result productNameSnapshot
	var name, retirement *string
	var namespaceUID *gocql.UUID
	var retired *bool
	err := s.store.session.Session.Query(
		"SELECT namespace_uid,name,translation_retired,product_retirement_operation,product_canonical_fence "+
			"FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		row.Namespace, row.CreationTimestamp, row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&namespaceUID, &name, &retired, &retirement, &result.Raw)
	if errors.Is(err, gocql.ErrNotFound) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.Exists, result.Created = true, row.CreationTimestamp
	if result.Raw != nil || (name != nil && *name == row.Name &&
		(namespaceUID == nil || *namespaceUID == row.NamespaceUID) && retired == nil && retirement == nil) {
		result.UID = row.UID
	}
	if result.Raw != nil {
		fence, err := decodeProductNameFence(*result.Raw)
		if err != nil {
			return result, err
		}
		result.Fence = &fence
	}
	return result, nil
}

func (s scyllaProductCanonicalFenceStore) compareAndSwap(ctx context.Context, row *productRow, before productNameSnapshot, next productNameFence, _ gocql.UUID, _ time.Time) (bool, error) {
	raw, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	statement := "INSERT INTO products_by_key (namespace,creation_timestamp,uid,product_canonical_fence) VALUES (?,?,?,?) IF NOT EXISTS"
	args := []any{row.Namespace, row.CreationTimestamp, row.UID, string(raw)}
	if before.Exists {
		statement = "UPDATE products_by_key SET product_canonical_fence=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF product_canonical_fence=?"
		var old any
		if before.Raw != nil {
			old = *before.Raw
		}
		args = []any{string(raw), row.Namespace, row.CreationTimestamp, row.UID, old}
	}
	return s.store.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
		SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
}

func prepareProductCanonicalFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return prepareProductProjectionFence(ctx, store, productUIDFenceIntent(intent), row, true)
}

func rejectProductCanonicalFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return rejectProductProjectionFence(ctx, store, productUIDFenceIntent(intent), row, true)
}

func retireProductCanonicalFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	_, err := changeProductNameFence(ctx, store, productUIDFenceIntent(intent), row, productListingRetired)
	return err
}

func releaseDeletedProductClaims(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow, release func() error) error {
	if intent.Operation != "delete" || release == nil {
		return datastore.ErrRepairRequired
	}
	if err := retireProductCanonicalFence(ctx, store, intent, row); err != nil {
		return err
	}
	return release()
}

func verifyProductCanonicalFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return verifyProductNameFence(ctx, store, productUIDFenceIntent(intent), row)
}

func productCanonicalWriteFence(ctx context.Context, store productNameFenceStore, row *productRow) (string, error) {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok {
		return "", datastore.ErrProjectionNotReady
	}
	intent = productUIDFenceIntent(intent)
	if err := validateProductNameIntent(intent, row); err != nil {
		return "", err
	}
	snapshot, err := store.read(ctx, row)
	if err != nil {
		return "", err
	}
	if snapshot.Fence == nil || snapshot.Raw == nil || snapshot.UID != row.UID ||
		!scyllaTimestampEqual(snapshot.Created, row.CreationTimestamp) {
		return "", datastore.ErrConflict
	}
	fence := snapshot.Fence
	if fence.NamespaceUID != row.NamespaceUID.String() || fence.Generation != intent.NameClaimGeneration ||
		fence.Operation != intent.OperationID || fence.Epoch != intent.LeaseEpoch ||
		fence.LeaseOwner != productIntentLeaseOwner(intent) || fence.Rejected[intent.OperationID].Generation != 0 ||
		(fence.State != productListingLive && fence.State != productListingReserved &&
			(intent.Operation != "delete" || fence.State != productListingRetired)) {
		return "", datastore.ErrConflict
	}
	return *snapshot.Raw, nil
}

func (s *scyllaDatastore) projectFencedProductCanonicalRow(ctx context.Context, intent productMutationIntent, row *productRow) error {
	store := scyllaProductCanonicalFenceStore{s}
	snapshot, err := store.read(ctx, row)
	if err != nil {
		return err
	}
	if snapshot.Fence == nil || snapshot.Raw == nil {
		return datastore.ErrConflict
	}
	fence := *snapshot.Fence
	if fence.NamespaceUID != row.NamespaceUID.String() || fence.Generation != intent.UIDClaimGeneration ||
		fence.Operation != intent.OperationID || fence.Epoch != intent.LeaseEpoch ||
		fence.LeaseOwner != productIntentLeaseOwner(intent) || fence.Rejected[intent.OperationID].Generation != 0 ||
		(fence.State != productListingReserved && fence.State != productListingLive) {
		return datastore.ErrConflict
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return err
	}
	var committed *productRow
	switch intent.Operation {
	case "create":
		committed, err = resolveProductRegistryCreate(ctx, scyllaProductRegistryRecoveryStore{s}, intent, payload.Next)
	case "update", "update-status", "translation-backfill":
		var decision productRegistryMutationDecision
		decision, err = resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{s}, intent, payload)
		if decision.Committed {
			committed = decision.After
		}
	default:
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	if committed == nil || !productRegistryCreateProjectionMatches(committed, row, intent.OperationID) {
		return datastore.ErrConflict
	}
	var name *string
	err = s.session.Session.Query("SELECT name FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		row.Namespace, row.CreationTimestamp, row.UID).WithContext(ctx).Consistency(gocql.Serial).Scan(&name)
	if err != nil {
		return err
	}
	var expectedName any
	if name != nil {
		if *name != row.Name {
			return datastore.ErrConflict
		}
		expectedName = *name
		actual, err := s.readProductLegacyProjection(ctx, row)
		if err != nil {
			return err
		}
		if productLegacyProjectionEqual(actual, row) {
			return verifyProductCanonicalFence(ctx, store, intent, row)
		}
	}
	fence.State = productListingLive
	next, err := json.Marshal(fence)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("project-product-canonical-fenced", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Query(
		"UPDATE products_by_key SET name=?,namespace_uid=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?,"+
			"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,"+
			"deletion_timestamp=?,repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,"+
			"translation_retired=?,translation_source_identity=?,product_canonical_fence=? WHERE namespace=? AND creation_timestamp=? AND uid=? "+
			"IF name=? AND namespace_uid=null AND api_version=null AND kind=null AND generation=null AND resource_version=null "+
			"AND revision=null AND creation_actor=null AND update_timestamp=null AND update_actor=null "+
			"AND labels=null AND annotations=null AND owner_references=null AND finalizers=null AND deletion_timestamp=null "+
			"AND repository_id=null AND source_path=null AND git_commit_sha=null AND git_ref=null AND spec=null AND body=null "+
			"AND status=null AND translation_retired=null AND translation_source_identity=null "+
			"AND product_retirement_identity=null AND product_retirement_operation=null "+
			"AND product_retirement_name_generation=null AND product_retirement_uid_generation=null "+
			"AND product_retirement_epoch=null AND product_retirement_owner=null AND product_canonical_fence=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(row.Name, row.NamespaceUID, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
			row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations, row.OwnerReferences,
			row.Finalizers, row.DeletionTimestamp, row.RepositoryID, row.SourcePath, row.GitCommitSHA, row.GitRef,
			row.Spec, row.Body, row.Status, row.TranslationRetired, row.TranslationSourceIdentity, string(next),
			row.Namespace, row.CreationTimestamp, row.UID, expectedName, *snapshot.Raw).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return s.mutations.injector.Inject("project-product-canonical-fenced", failureAfter)
}
