// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
)

func (s *scyllaDatastore) ReadTranslationTargetNamespaceMetadata(ctx context.Context, name string) (*datastore.TranslationTargetNamespaceMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name == "" || len(name) > 253 {
		return nil, datastore.ErrInvalidArgument
	}
	var uid gocql.UUID
	err := s.session.Session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", name).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&uid)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if uid == (gocql.UUID{}) {
		return nil, datastore.ErrRepairRequired
	}
	result := &datastore.TranslationTargetNamespaceMetadata{UID: uid.String()}
	var owner datastore.Namespace
	var deletion *time.Time
	var committed *bool
	err = s.session.Session.Query(
		"SELECT name,resource_version,creation_actor,annotations,deletion_timestamp,watch_committed FROM namespaces_by_uid WHERE uid=?", uid,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(
		&result.Name, &result.ResourceVersion, &owner.CreationActor, &owner.Annotations, &deletion, &committed)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrRepairRequired
	}
	if err != nil {
		return nil, err
	}
	if result.Name != name || committed == nil || !*committed {
		return nil, datastore.ErrRepairRequired
	}
	result.OwnerSub, result.Active = owner.EffectiveOwnerSub(), deletion == nil
	return result, nil
}

func (s *scyllaDatastore) ReadTargetEvidence(ctx context.Context, target datastore.TranslationTargetKey) (*catalog.TranslationTargetEvidence, error) {
	return datastore.ReadTranslationTargetEvidence(ctx, target, s.GetTranslationTargetFence, s.ReadTranslationTargetMetadata)
}

func (s *scyllaDatastore) ReadTranslationTargetMetadata(ctx context.Context, fence *datastore.TranslationTargetFence) (*datastore.TranslationTargetMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if datastore.ValidateTranslationTargetFence(fence) != nil || fence.Phase != datastore.TranslationTargetStable ||
		fence.Evidence == nil || fence.CreationTimestamp.IsZero() {
		return nil, datastore.ErrInvalidArgument
	}
	if fence.Target.Kind == "Product" {
		return s.readProductTranslationTargetMetadata(ctx, fence)
	}
	table := authoritativeTable(fence.Target.Kind)
	if fence.Target.Kind == "ProductVariant" {
		var err error
		table, err = s.translationTargetAuditTable(ctx, fence.Target.Kind, fence.Evidence.Namespace,
			fence.CreationTimestamp, mustParseUUID(fence.Evidence.UID))
		if err != nil {
			return nil, err
		}
		if err := s.checkTranslationTargetUID(ctx, fence.Target.Kind, mustParseUUID(fence.Evidence.UID)); err != nil {
			if errors.Is(err, datastore.ErrAlreadyExists) {
				return nil, datastore.ErrConflict
			}
			return nil, err
		}
		if table == "product_variants_by_key" {
			return s.readNativeVariantTranslationTargetMetadata(ctx, fence)
		}
	}
	evidence := catalog.TranslationTargetEvidence{Namespace: fence.Evidence.Namespace, UID: fence.Evidence.UID}
	var identity *string
	var spec, body string
	var retired *bool
	var deletion *time.Time
	owner := datastore.Product{}
	columns := "name,api_version,kind,generation,resource_version,revision"
	if fence.Target.Kind == "Product" || fence.Target.Kind == "ProductVariant" {
		columns += ",spec,body"
	}
	columns += ",translation_source_identity,translation_retired,deletion_timestamp,creation_actor,annotations"
	query := s.session.Session.Query("SELECT "+columns+" FROM "+table+
		" WHERE namespace=? AND creation_timestamp=? AND uid=?",
		evidence.Namespace, fence.CreationTimestamp, mustParseUUID(evidence.UID))
	query = query.WithContext(ctx).Consistency(gocql.Serial)
	var err error
	if fence.Target.Kind == "Product" || fence.Target.Kind == "ProductVariant" {
		err = query.Scan(
			&evidence.Name, &evidence.APIVersion, &evidence.Kind, &evidence.Generation, &evidence.ResourceVersion,
			&evidence.Revision, &spec, &body, &identity, &retired, &deletion, &owner.CreationActor, &owner.Annotations,
		)
	} else {
		err = query.Scan(
			&evidence.Name, &evidence.APIVersion, &evidence.Kind, &evidence.Generation, &evidence.ResourceVersion,
			&evidence.Revision, &identity, &retired, &deletion, &owner.CreationActor, &owner.Annotations,
		)
	}
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var source translationTargetSourceRecord
	if identity == nil || len(*identity) > 512 || json.Unmarshal([]byte(*identity), &source) != nil || source.Invalidated {
		return nil, datastore.ErrRepairRequired
	}
	evidence.ContentDigest = source.ContentDigest
	materialVerified := false
	if fence.Target.Kind == "Product" || fence.Target.Kind == "ProductVariant" {
		digest, err := translation.TargetContentDigestStringSpec(ctx, evidence.APIVersion, evidence.Kind, spec, body)
		if err != nil {
			return nil, err
		}
		if digest != source.ContentDigest {
			return nil, datastore.ErrRepairRequired
		}
		materialVerified = fence.Target.Kind == "Product"
	}
	if fence.Target.Kind == "ProductVariant" {
		current, err := s.translationTargetAuditTable(ctx, fence.Target.Kind, evidence.Namespace,
			fence.CreationTimestamp, mustParseUUID(evidence.UID))
		if err != nil {
			return nil, err
		}
		if current != table {
			return nil, datastore.ErrRepairRequired
		}
		if err := s.checkTranslationTargetUID(ctx, fence.Target.Kind, mustParseUUID(evidence.UID)); err != nil {
			if errors.Is(err, datastore.ErrAlreadyExists) {
				return nil, datastore.ErrConflict
			}
			return nil, err
		}
	}
	return &datastore.TranslationTargetMetadata{
		Evidence: evidence, SourceIdentity: source.TranslationTargetSourceIdentity,
		CreationTimestamp: fence.CreationTimestamp, Active: deletion == nil && retired == nil,
		OwnerSub: owner.EffectiveOwnerSub(), MaterialContentVerified: materialVerified,
	}, nil
}

func (s *scyllaDatastore) readProductTranslationTargetMetadata(ctx context.Context, fence *datastore.TranslationTargetFence) (*datastore.TranslationTargetMetadata, error) {
	namespace := fence.Evidence.Namespace
	if err := s.requireProductTranslationTargetNamespace(ctx, namespace, fence.Target.NamespaceUID); err != nil {
		return nil, err
	}
	namespaceUID, err := gocql.ParseUUID(fence.Target.NamespaceUID)
	if err != nil {
		return nil, datastore.ErrRepairRequired
	}
	uid, err := gocql.ParseUUID(fence.Evidence.UID)
	if err != nil {
		return nil, datastore.ErrRepairRequired
	}
	row, err := s.readProductCanonicalRow(ctx, namespace, namespaceUID, fence.CreationTimestamp, uid)
	if err != nil {
		return nil, err
	}
	metadata, err := productTranslationTargetMetadata(ctx, fence, row)
	if err != nil {
		return nil, err
	}
	if err := s.checkProductTranslationTargetRetirement(ctx, fence, uid); err != nil {
		return nil, err
	}
	if err := s.requireProductTranslationTargetNamespace(ctx, namespace, fence.Target.NamespaceUID); err != nil {
		return nil, err
	}
	return metadata, nil
}

func (s *scyllaDatastore) checkProductTranslationTargetRetirement(ctx context.Context, fence *datastore.TranslationTargetFence, uid gocql.UUID) error {
	var retired *bool
	var namespace string
	var created time.Time
	err := s.session.Session.Query(
		"SELECT retired,namespace,creation_timestamp FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&retired, &namespace, &created)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if retired == nil || namespace != fence.Evidence.Namespace || !created.Equal(fence.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	if *retired {
		return datastore.ErrNotFound
	}
	return nil
}

func productTranslationTargetMetadata(ctx context.Context, fence *datastore.TranslationTargetFence, row *productRow) (*datastore.TranslationTargetMetadata, error) {
	if row == nil || fence == nil || fence.Evidence == nil ||
		row.NamespaceUID.String() != fence.Target.NamespaceUID || row.Shard != productNamespaceShard(row.UID.String()) ||
		row.Namespace != fence.Evidence.Namespace || row.UID.String() != fence.Evidence.UID ||
		row.Name != fence.Target.Name || row.APIVersion != fence.Target.APIVersion || row.Kind != fence.Target.Kind ||
		!row.CreationTimestamp.Equal(fence.CreationTimestamp) || row.NamespaceState != "ACTIVE" ||
		row.FenceGeneration < 1 || row.MutationOperationID != "" {
		return nil, datastore.ErrProjectionNotReady
	}
	if row.TranslationRetired != nil {
		if !*row.TranslationRetired {
			return nil, datastore.ErrRepairRequired
		}
		return nil, datastore.ErrNotFound
	}
	var source translationTargetSourceRecord
	if len(row.TranslationSourceIdentity) == 0 || len(row.TranslationSourceIdentity) > 512 ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil || source.Invalidated ||
		source.NamespaceUID != fence.Target.NamespaceUID {
		return nil, datastore.ErrRepairRequired
	}
	digest, err := translation.TargetContentDigestStringSpec(ctx, row.APIVersion, row.Kind, row.Spec, row.Body)
	if err != nil {
		return nil, err
	}
	if digest != source.ContentDigest {
		return nil, datastore.ErrRepairRequired
	}
	owner := datastore.Product{CreationActor: row.CreationActor, Annotations: row.Annotations}
	return &datastore.TranslationTargetMetadata{
		Evidence: catalog.TranslationTargetEvidence{
			Namespace: row.Namespace, UID: row.UID.String(), Name: row.Name, APIVersion: row.APIVersion,
			Kind: row.Kind, Generation: row.Generation, ResourceVersion: row.ResourceVersion,
			Revision: row.Revision, ContentDigest: digest,
		},
		SourceIdentity: source.TranslationTargetSourceIdentity, CreationTimestamp: row.CreationTimestamp,
		Active: row.DeletionTimestamp == nil, OwnerSub: owner.EffectiveOwnerSub(), MaterialContentVerified: true,
	}, nil
}

func (s *scyllaDatastore) readNativeVariantTranslationTargetMetadata(ctx context.Context, fence *datastore.TranslationTargetFence) (*datastore.TranslationTargetMetadata, error) {
	row, err := s.readProductVariantSource(ctx, fence.Evidence.Namespace, fence.CreationTimestamp, fence.Evidence.UID)
	if err != nil {
		return nil, err
	}
	if row.NamespaceUID.String() != fence.Target.NamespaceUID || row.Name != fence.Target.Name ||
		row.APIVersion != fence.Target.APIVersion || row.Kind != fence.Target.Kind ||
		row.MutationIntent != nil || row.PendingBucket != nil || row.TranslationRetired != nil {
		return nil, datastore.ErrRepairRequired
	}
	var source translationTargetSourceRecord
	if len(row.TranslationSourceIdentity) > 512 ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil || source.Invalidated ||
		source.NamespaceUID != fence.Target.NamespaceUID || source.WriteToken != fence.Token ||
		source.ContentDigest != fence.Evidence.ContentDigest {
		return nil, datastore.ErrRepairRequired
	}
	digest, err := translation.TargetContentDigestStringSpec(ctx, row.APIVersion, row.Kind, row.Spec, row.Body)
	if err != nil {
		return nil, err
	}
	if digest != source.ContentDigest {
		return nil, datastore.ErrRepairRequired
	}
	evidence := catalog.TranslationTargetEvidence{
		Namespace: row.Namespace, UID: row.UID.String(), Name: row.Name, APIVersion: row.APIVersion,
		Kind: row.Kind, Generation: row.Generation, ResourceVersion: row.ResourceVersion,
		Revision: row.Revision, ContentDigest: digest,
	}
	if evidence != *fence.Evidence || !row.CreationTimestamp.Equal(fence.CreationTimestamp) {
		return nil, datastore.ErrRepairRequired
	}
	table, err := s.translationTargetAuditTable(ctx, fence.Target.Kind, fence.Evidence.Namespace,
		fence.CreationTimestamp, mustParseUUID(fence.Evidence.UID))
	if err != nil {
		return nil, err
	}
	if table != "product_variants_by_key" {
		return nil, datastore.ErrRepairRequired
	}
	if err := s.checkTranslationTargetUID(ctx, fence.Target.Kind, mustParseUUID(fence.Evidence.UID)); err != nil {
		if errors.Is(err, datastore.ErrAlreadyExists) {
			return nil, datastore.ErrConflict
		}
		return nil, err
	}
	owner := datastore.Product{CreationActor: row.CreationActor, Annotations: row.Annotations}
	return &datastore.TranslationTargetMetadata{
		Evidence:       evidence,
		SourceIdentity: source.TranslationTargetSourceIdentity, CreationTimestamp: row.CreationTimestamp,
		Active: row.DeletionTimestamp == nil, OwnerSub: owner.EffectiveOwnerSub(),
	}, nil
}

var _ datastore.TranslationTargetMetadataStore = (*scyllaDatastore)(nil)
var _ datastore.TranslationTargetFenceStore = (*scyllaDatastore)(nil)
