// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

// Only an inert key-and-name fragment may be filled; every other cell is
// checked atomically so concurrent accepted data or retirement evidence wins.
func (s *scyllaDatastore) fillProductLegacyFragment(ctx context.Context, row *productRow) error {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok || intent.Operation != "create" || intent.OperationID == "" ||
		intent.OperationID != row.MutationOperationID || intent.NamespaceUID != row.NamespaceUID ||
		intent.ProductUID != row.UID || intent.TargetResourceVersion != row.ResourceVersion ||
		!scyllaTimestampEqual(intent.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrConflict
	}
	authority, err := s.readProductCanonicalRow(ctx, row.Namespace, row.NamespaceUID, row.CreationTimestamp, row.UID)
	if err != nil {
		return err
	}
	if authority.TranslationRetired != nil || authority.MutationOperationID != intent.OperationID ||
		!sameProductRecoveryAuthority(authority, row) {
		return datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("fill-product-legacy-fragment", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Query(
		"UPDATE products_by_key SET namespace_uid=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?,"+
			"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,"+
			"deletion_timestamp=?,repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,"+
			"translation_retired=?,translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=? "+
			"IF name=? AND namespace_uid=null AND api_version=null AND kind=null AND generation=null AND resource_version=null "+
			"AND revision=null AND creation_actor=null AND update_timestamp=null AND update_actor=null "+
			"AND labels=null AND annotations=null AND owner_references=null AND finalizers=null AND deletion_timestamp=null "+
			"AND repository_id=null AND source_path=null AND git_commit_sha=null AND git_ref=null AND spec=null AND body=null "+
			"AND status=null AND translation_retired=null AND translation_source_identity=null "+
			"AND product_retirement_identity=null AND product_retirement_operation=null "+
			"AND product_retirement_name_generation=null AND product_retirement_uid_generation=null "+
			"AND product_retirement_epoch=null AND product_retirement_owner=null AND product_canonical_fence=null", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(row.NamespaceUID, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
			row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations, row.OwnerReferences,
			row.Finalizers, row.DeletionTimestamp, row.RepositoryID, row.SourcePath, row.GitCommitSHA, row.GitRef,
			row.Spec, row.Body, row.Status, row.TranslationRetired, row.TranslationSourceIdentity,
			row.Namespace, row.CreationTimestamp, row.UID, row.Name).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("fill-product-legacy-fragment", failureAfter); err != nil {
		return err
	}
	actual, err := s.readProductLegacyProjection(ctx, row)
	if err != nil {
		return err
	}
	if !productLegacyProjectionEqual(actual, row) {
		return datastore.ErrConflict
	}
	return nil
}
