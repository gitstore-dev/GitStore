// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func olderProductBirthVersion(birth, current string) bool {
	a, aOK := positiveProductVersionDigits(birth)
	b, bOK := positiveProductVersionDigits(current)
	return aOK && bOK && (len(a) < len(b) || len(a) == len(b) && a < b)
}

type productBirthProjectionProof struct {
	namespaceUID gocql.UUID
	name         string
	created      time.Time
	generation   int64
	operation    string
	state        string
	identity     *string
	version      *string
}

func (proof productBirthProjectionProof) authorizes(current, actual *productRow, intent productMutationIntent) bool {
	return current != nil && actual != nil &&
		proof.namespaceUID == current.NamespaceUID && proof.name == current.Name &&
		scyllaTimestampEqual(proof.created, current.CreationTimestamp) &&
		proof.generation == intent.UIDClaimGeneration && proof.operation == intent.OperationID && proof.state == "CLAIMED" &&
		proof.identity != nil && *proof.identity != "" && proof.version != nil &&
		olderProductBirthVersion(*proof.version, current.ResourceVersion) &&
		actual.NamespaceUID == current.NamespaceUID && actual.Namespace == current.Namespace &&
		actual.Name == current.Name && actual.APIVersion == current.APIVersion && actual.Kind == current.Kind &&
		actual.UID == current.UID && scyllaTimestampEqual(actual.CreationTimestamp, current.CreationTimestamp) &&
		actual.ResourceVersion == *proof.version && actual.TranslationSourceIdentity == *proof.identity && actual.TranslationRetired == nil
}

func (s *scyllaDatastore) convergeProductBirthProjection(
	ctx context.Context, current *productRow, intent productMutationIntent, ensureLease func() error,
) error {
	var proof productBirthProjectionProof
	err := s.session.Session.Query(
		"SELECT namespace_uid,name,creation_timestamp,generation,operation_id,state,birth_projection_identity,birth_projection_version "+
			"FROM product_uid_claims_by_uid WHERE uid=?", current.UID,
	).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&proof.namespaceUID, &proof.name, &proof.created, &proof.generation, &proof.operation, &proof.state, &proof.identity, &proof.version)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	actual, err := s.readProductLegacyProjection(ctx, current)
	if err != nil {
		return err
	}
	if !proof.authorizes(current, actual, intent) {
		return datastore.ErrConflict
	}
	if err := ensureLease(); err != nil {
		return err
	}
	const statement = "UPDATE products_by_key SET name=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?," +
		"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?," +
		"repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,translation_source_identity=?,translation_retired=? " +
		"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND namespace_uid=? " +
		"AND name=? AND api_version=? AND kind=? AND translation_source_identity=? AND translation_retired=null " +
		"AND product_retirement_identity=null AND product_retirement_operation=null " +
		"AND product_retirement_name_generation=null AND product_retirement_uid_generation=null " +
		"AND product_retirement_epoch=null AND product_retirement_owner=null AND product_canonical_fence=null"
	applied, err := s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(current.Name, current.APIVersion, current.Kind, current.Generation, current.ResourceVersion, current.Revision,
			current.CreationActor, current.UpdateTimestamp, current.UpdateActor, current.Labels, current.Annotations,
			current.OwnerReferences, current.Finalizers, current.DeletionTimestamp, current.RepositoryID,
			current.SourcePath, current.GitCommitSHA, current.GitRef, current.Spec, current.Body, current.Status,
			current.TranslationSourceIdentity, current.TranslationRetired, current.Namespace, current.CreationTimestamp,
			current.UID, *proof.version, current.NamespaceUID, current.Name, current.APIVersion, current.Kind, *proof.identity).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	actual, err = s.readProductLegacyProjection(ctx, current)
	if err != nil {
		return err
	}
	if !productLegacyProjectionEqual(actual, current) {
		return datastore.ErrConflict
	}
	return ensureLease()
}
