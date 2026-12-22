// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
)

type ProductMutationClaimForTest struct {
	intent productMutationIntent
}

type ProductListingCASForTest struct {
	row      *productRow
	previous *productListingFence
	exists   bool
	next     productListingFence
}

type ProductNameCASForTest struct {
	row      *productRow
	previous productNameSnapshot
	next     productNameFence
}

type ProductRegistryCreateForTest struct {
	intent productMutationIntent
	row    productRow
}

type ProductRegistryMutationForTest struct {
	intent productMutationIntent
	row    *productRow
}

func CaptureProductRegistryListingRepairForTest(ctx context.Context, store datastore.Datastore, key string) (func() error, error) {
	s := store.(*scyllaDatastore)
	fence, err := s.readProductRegistryFence(ctx)
	if err != nil {
		return nil, err
	}
	authorityKey := productRegistryKey{productRegistryAuthority, key}
	authority, err := s.readProductRegistryEntry(ctx, authorityKey)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	return func() error {
		return repairProductRegistryListing(ctx, fence, authorityKey, authority, s.executeProductRegistryBatch)
	}, nil
}

func SeedProductRegistryListingForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) error {
	operation, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	row := toProductRow(product)
	return createProductRegistryAuthority(ctx, scyllaProductRegistryRecoveryStore{store.(*scyllaDatastore)},
		productRegistryImportedAuthority{productRow: *row}, operation.String())
}

func DeleteProductRegistryListingForTest(ctx context.Context, store datastore.Datastore, uid string) error {
	id, err := gocql.ParseUUID(uid)
	if err != nil {
		return err
	}
	key, err := productRegistryUIDKey(id)
	if err != nil {
		return err
	}
	registry := scyllaProductRegistryRecoveryStore{store.(*scyllaDatastore)}
	snapshot, err := readProductRegistrySnapshot(ctx, registry, key)
	if err != nil {
		return err
	}
	operation, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	return mutateProductRegistryAuthority(ctx, registry, id, snapshot, nil, snapshot.image.ResourceVersion, operation.String())
}

func CaptureProductRegistryListingUpdateForTest(ctx context.Context, store datastore.Datastore, uid string) (func() error, error) {
	id, err := gocql.ParseUUID(uid)
	if err != nil {
		return nil, err
	}
	key, err := productRegistryUIDKey(id)
	if err != nil {
		return nil, err
	}
	registry := scyllaProductRegistryRecoveryStore{store.(*scyllaDatastore)}
	snapshot, err := readProductRegistrySnapshot(ctx, registry, key)
	if err != nil {
		return nil, err
	}
	operation, err := gocql.RandomUUID()
	if err != nil {
		return nil, err
	}
	next := snapshot.image
	next.ResourceVersion = "2"
	return func() error {
		return mutateProductRegistryAuthority(ctx, registry, id, snapshot, &next, snapshot.image.ResourceVersion, operation.String())
	}, nil
}

func ReadProductRegistryListingShardForTest(ctx context.Context, store datastore.Datastore, namespace string, shard int8, after *datastore.PageCursor, limit int) ([]*datastore.PageCursor, error) {
	return ReadProductRegistryListingShardDirectionForTest(ctx, store, namespace, shard, after, false, limit)
}

func ReadProductRegistryListingShardDirectionForTest(ctx context.Context, store datastore.Datastore, namespace string, shard int8, after *datastore.PageCursor, backward bool, limit int) ([]*datastore.PageCursor, error) {
	namespaceUID, err := gocql.ParseUUID(namespace)
	if err != nil {
		return nil, err
	}
	var position *categoryProductRow
	if after != nil {
		uid, err := gocql.ParseUUID(after.ID)
		if err != nil {
			return nil, err
		}
		position = &categoryProductRow{CreationTimestamp: after.CreatedAt, ProductUID: uid}
	}
	rows, err := store.(*scyllaDatastore).readProductRegistryListingShard(ctx, namespaceUID, shard, productListingBounds{}, position, backward, limit)
	if err != nil {
		return nil, err
	}
	result := make([]*datastore.PageCursor, 0, len(rows))
	for _, row := range rows {
		result = append(result, &datastore.PageCursor{CreatedAt: row.CreationTimestamp, ID: row.ProductUID.String()})
	}
	return result, nil
}

func ProductRegistryTombstoneForTest(product *datastore.Product) (string, []byte, error) {
	row := toProductRow(product)
	key, err := productRegistryAuthorityKey(row.NamespaceUID, row.UID, row.CreationTimestamp)
	if err != nil {
		return "", nil, err
	}
	payload, err := json.Marshal(productRegistryImportedAuthority{productRow: *row})
	return key.Key, payload, err
}

func SeedInterruptedProductRegistryMutationForTest(
	ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string,
) (ProductRegistryMutationForTest, error) {
	return seedInterruptedProductRegistryMutationForTest(ctx, store, product, operation, true)
}

func SeedInterruptedProductParentStatusForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) (ProductRegistryMutationForTest, error) {
	s := store.(*scyllaDatastore)
	head := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: product.NamespaceUID, ProductUID: product.UID},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: product.ResourceVersion,
	}
	if err := s.compareProductVariantRelationHead(ctx, nil, head); err != nil {
		return ProductRegistryMutationForTest{}, fmt.Errorf("seed stable parent relation head: %w", err)
	}
	mutation, err := seedInterruptedProductRegistryMutationForTest(ctx, store, product, "update-status", true)
	if err != nil {
		return mutation, fmt.Errorf("seed interrupted status mutation: %w", err)
	}
	payload, err := decodeProductIntentPayload(mutation.intent)
	if err != nil || payload.Previous == nil || payload.Next == nil {
		return mutation, datastore.ErrRepairRequired
	}
	payload.ParentRelation = head
	raw, err := json.Marshal(payload)
	if err != nil {
		return mutation, err
	}
	applied, err := s.session.Session.Query(
		"UPDATE "+productMutationIntentTable+" SET intent_payload=? WHERE queue_shard=? AND operation_id=? IF phase='PREPARED' AND lease_epoch=0",
		string(raw), mutation.intent.QueueShard, mutation.intent.OperationID,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	if err != nil || !applied {
		return mutation, fmt.Errorf("persist frozen parent relation in intent: %w", errors.Join(datastore.ErrConflict, err))
	}
	mutation.intent.Payload = string(raw)
	previous := payload.Previous
	applied, err = s.session.Session.Query(
		"UPDATE products_by_namespace_uid_shard SET mutation_operation_id='' "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? IF mutation_operation_id=?",
		previous.NamespaceUID, previous.Shard, previous.CreationTimestamp, previous.UID, mutation.intent.OperationID,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	if err != nil || !applied {
		return mutation, fmt.Errorf("clear seeded Product row marker for parent preparation: %w", errors.Join(datastore.ErrConflict, err))
	}
	ctx = productIntentContext(withProductParentRelationPreimage(ctx, head), mutation.intent)
	if _, err := s.prepareProductVariantParentStatus(ctx, fromProductRow(payload.Previous), fromProductRow(payload.Next)); err != nil {
		return mutation, fmt.Errorf("prepare seeded parent status relation: %w", err)
	}
	row, err := s.readProductCanonicalRow(ctx, previous.Namespace, previous.NamespaceUID, previous.CreationTimestamp, previous.UID)
	if err != nil {
		return mutation, fmt.Errorf("read canonical Product after parent reservation: %w", err)
	}
	if err := s.markProductMutationPending(ctx, row, mutation.intent.OperationID); err != nil {
		return mutation, fmt.Errorf("mark canonical Product pending: %w", err)
	}
	if err := InstallLiveProductCanonicalFenceForTest(ctx, store, mutation); err != nil {
		return mutation, fmt.Errorf("install live canonical Product fence: %w", err)
	}
	return mutation, nil
}

func seedInterruptedProductRegistryMutationForTest(
	ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, registry bool, beforeClaims ...bool,
) (ProductRegistryMutationForTest, error) {
	s := store.(*scyllaDatastore)
	id, err := seedInterruptedProductDeleteForTest(ctx, store, product, operation != "delete", false,
		len(beforeClaims) > 0 && beforeClaims[0])
	if err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	rows, err := s.readProductMutationIntentPage(ctx, productNamespaceShard(product.UID), id, 1, true)
	if err != nil || len(rows) != 1 {
		return ProductRegistryMutationForTest{}, errors.Join(datastore.ErrRepairRequired, err)
	}
	intent := rows[0]
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Previous == nil {
		return ProductRegistryMutationForTest{}, datastore.ErrRepairRequired
	}
	if registry {
		birth, err := gocql.RandomUUID()
		if err != nil {
			return ProductRegistryMutationForTest{}, err
		}
		if err := createProductRegistryAuthority(ctx, scyllaProductRegistryRecoveryStore{store: s},
			productRegistryImportedAuthority{productRow: *payload.Previous}, birth.String()); err != nil {
			return ProductRegistryMutationForTest{}, err
		}
	}
	var next *productRow
	switch operation {
	case "delete":
	case "update", "update-status":
		copy := *payload.Previous
		copy.ResourceVersion, copy.MutationOperationID = "2", id
		if operation == "update" {
			copy.Body = "updated"
			if err := bindProductTranslationMutation(&copy); err != nil {
				return ProductRegistryMutationForTest{}, err
			}
		} else {
			copy.Status = "{}"
			payload.ParentClock = nil
		}
		next, payload.Next = &copy, &copy
		raw, err := json.Marshal(payload)
		if err != nil {
			return ProductRegistryMutationForTest{}, err
		}
		markerKey, err := productNamespaceMutationMarkerKey(intent.NamespaceUID, intent.OperationID)
		if err != nil {
			return ProductRegistryMutationForTest{}, err
		}
		batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.SetConsistency(gocql.Quorum)
		batch.SerialConsistency(gocql.Serial)
		batch.Query(
			"UPDATE "+productMutationIntentTable+" SET operation=?,target_resource_version=?,intent_payload=? "+
				"WHERE queue_shard=? AND operation_id=? IF operation='delete' AND phase='PREPARED' AND lease_epoch=0",
			operation, copy.ResourceVersion, string(raw), intent.QueueShard, id,
		)
		batch.Query(
			"UPDATE "+productMutationIntentTable+" SET target_resource_version=? WHERE queue_shard=? AND operation_id=? "+
				"IF namespace_uid=? AND product_shard=? AND product_uid=? AND creation_timestamp=? "+
				"AND operation='namespace-mutation-marker' AND expected_resource_version=? AND target_resource_version=? "+
				"AND name_claim_generation=? AND uid_claim_generation=? AND phase=?",
			copy.ResourceVersion, intent.QueueShard, markerKey, intent.NamespaceUID, intent.ProductShard,
			intent.ProductUID, intent.CreationTimestamp, intent.ExpectedResourceVersion, intent.TargetResourceVersion,
			intent.NameClaimGeneration, intent.UIDClaimGeneration, productNamespaceMutationMarkerPhase,
		)
		applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil || !applied {
			return ProductRegistryMutationForTest{}, fmt.Errorf("rewrite covered Product intent and marker: %w", errors.Join(datastore.ErrConflict, err))
		}
		intent.Operation, intent.TargetResourceVersion, intent.Payload = operation, copy.ResourceVersion, string(raw)
	default:
		return ProductRegistryMutationForTest{}, datastore.ErrInvalidArgument
	}
	return ProductRegistryMutationForTest{intent: intent, row: next}, nil
}

func SeedInterruptedProductRegistryTargetUpdateForTest(
	ctx context.Context, store datastore.Datastore, product *datastore.Product,
) (ProductRegistryMutationForTest, error) {
	return seedInterruptedProductRegistryTargetUpdateForTest(ctx, store, product, true)
}

func SeedRetainedProductRegistryTargetUpdateForTest(
	ctx context.Context, store datastore.Datastore, product *datastore.Product,
) (ProductRegistryMutationForTest, error) {
	return seedInterruptedProductRegistryTargetUpdateForTest(ctx, store, product, false)
}

func seedInterruptedProductRegistryTargetUpdateForTest(
	ctx context.Context, store datastore.Datastore, product *datastore.Product, registryPresent bool,
) (ProductRegistryMutationForTest, error) {
	mutation, err := seedInterruptedProductRegistryMutationForTest(ctx, store, product, "update", registryPresent)
	if err != nil {
		return mutation, err
	}
	s := store.(*scyllaDatastore)
	payload, err := decodeProductIntentPayload(mutation.intent)
	if err != nil {
		return mutation, err
	}
	previous := payload.Previous
	digest, err := translation.TargetContentDigestStringSpec(ctx, previous.APIVersion, previous.Kind, previous.Spec, previous.Body)
	if err != nil {
		return mutation, err
	}
	token, err := gocql.RandomUUID()
	if err != nil {
		return mutation, err
	}
	source := translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
		NamespaceUID: previous.NamespaceUID.String(), WriteToken: token.String(), ContentDigest: digest,
	}}
	raw, err := json.Marshal(source)
	if err != nil {
		return mutation, err
	}
	previous.TranslationSourceIdentity = string(raw)
	target := datastore.TranslationTargetKey{
		NamespaceUID: previous.NamespaceUID.String(), APIVersion: previous.APIVersion, Kind: previous.Kind, Name: previous.Name,
	}
	targetKey, err := datastore.TranslationTargetFenceID(target)
	if err != nil {
		return mutation, err
	}
	evidence, err := json.Marshal(catalog.TranslationTargetEvidence{
		APIVersion: previous.APIVersion, Kind: previous.Kind, Namespace: previous.Namespace, Name: previous.Name,
		UID: previous.UID.String(), Generation: previous.Generation, ResourceVersion: previous.ResourceVersion,
		Revision: previous.Revision, ContentDigest: digest,
	})
	if err != nil {
		return mutation, err
	}
	if err := s.session.Session.Query(
		"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence,target_creation_timestamp) VALUES (?,?,?,?,?,?,'STABLE',?,?)",
		previous.NamespaceUID, target.APIVersion, target.Kind, targetKey, target.Name, token.String(), string(evidence), previous.CreationTimestamp,
	).WithContext(ctx).Exec(); err != nil {
		return mutation, err
	}
	for _, query := range []struct {
		cql  string
		args []any
	}{
		{"UPDATE products_by_namespace_uid_shard SET translation_source_identity=? WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
			[]any{previous.TranslationSourceIdentity, previous.NamespaceUID, previous.Shard, previous.CreationTimestamp, previous.UID}},
		{"UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
			[]any{previous.TranslationSourceIdentity, previous.Namespace, previous.CreationTimestamp, previous.UID}},
	} {
		if err := s.session.Session.Query(query.cql, query.args...).WithContext(ctx).Exec(); err != nil {
			return mutation, err
		}
	}
	if registryPresent {
		registry := scyllaProductRegistryRecoveryStore{store: s}
		key, err := productRegistryUIDKey(previous.UID)
		if err != nil {
			return mutation, err
		}
		snapshot, err := readProductRegistrySnapshot(ctx, registry, key)
		if err != nil {
			return mutation, err
		}
		image := snapshot.image
		image.TranslationSourceIdentity = previous.TranslationSourceIdentity
		change, err := productRegistryNextChange(snapshot.authority, image, false)
		if err != nil {
			return mutation, err
		}
		if err := registry.write(ctx, snapshot.fence, []productRegistryChange{change}); err != nil {
			return mutation, err
		}
	}
	next := *previous
	next.Body, next.ResourceVersion, next.MutationOperationID = "updated", "2", mutation.intent.OperationID
	digest, err = translation.TargetContentDigestStringSpec(ctx, next.APIVersion, next.Kind, next.Spec, next.Body)
	if err != nil {
		return mutation, err
	}
	source.WriteToken, source.ContentDigest, source.MutationID = "", digest, mutation.intent.OperationID
	raw, err = json.Marshal(source)
	if err != nil {
		return mutation, err
	}
	next.TranslationSourceIdentity = string(raw)
	grant, err := s.prepareProductTranslationTargetGrant(ctx, previous, &next)
	if err != nil {
		return mutation, err
	}
	payload.Next, payload.TargetGrant = &next, grant
	raw, err = json.Marshal(payload)
	if err != nil {
		return mutation, err
	}
	applied, err := s.session.Session.Query(
		"UPDATE "+productMutationIntentTable+" SET intent_payload=? WHERE queue_shard=? AND operation_id=? IF operation='update' AND phase='PREPARED' AND lease_epoch=0",
		string(raw), mutation.intent.QueueShard, mutation.intent.OperationID,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	if err != nil || !applied {
		return mutation, errors.Join(datastore.ErrConflict, err)
	}
	mutation.intent.Payload = string(raw)
	source.WriteToken, source.Invalidated = grant.Future.Token, grant.Intent.Invalidating
	raw, err = json.Marshal(source)
	if err != nil {
		return mutation, err
	}
	committed := next
	committed.TranslationSourceIdentity = string(raw)
	mutation.row = &committed
	if err := InstallLiveProductCanonicalFenceForTest(ctx, store, mutation); err != nil {
		return mutation, err
	}
	return mutation, nil
}

func CommitProductRegistryMutationForTest(ctx context.Context, store datastore.Datastore, mutation ProductRegistryMutationForTest) error {
	return commitProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{store: store.(*scyllaDatastore)}, mutation.intent, mutation.row)
}

func SnapshotProductParentStatusWriteForTest(ctx context.Context, store datastore.Datastore, mutation ProductRegistryMutationForTest) (func() error, error) {
	s := store.(*scyllaDatastore)
	if mutation.row == nil || mutation.intent.Operation != "update-status" {
		return nil, datastore.ErrInvalidArgument
	}
	row, err := s.readProductCanonicalRow(ctx, mutation.row.Namespace, mutation.intent.NamespaceUID,
		mutation.intent.CreationTimestamp, mutation.intent.ProductUID)
	if err != nil {
		return nil, err
	}
	next := *mutation.row
	next.FenceGeneration = row.FenceGeneration
	return func() error {
		return s.updateProductNamespaceUIDAuthorityStatus(productIntentContext(ctx, mutation.intent), &next,
			mutation.intent.NamespaceUID, mutation.intent.ExpectedResourceVersion)
	}, nil
}

func ResolveProductRegistryMutationForTest(ctx context.Context, store datastore.Datastore, mutation ProductRegistryMutationForTest) (bool, error) {
	payload, err := decodeProductIntentPayload(mutation.intent)
	if err != nil {
		return false, err
	}
	decision, err := resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{store: store.(*scyllaDatastore)}, mutation.intent, payload)
	return decision.Committed, err
}

func ReadProductRegistryRecoveryIdentityForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) (string, error) {
	uid, err := gocql.ParseUUID(product.UID)
	if err != nil {
		return "", err
	}
	key, err := productRegistryUIDKey(uid)
	if err != nil {
		return "", err
	}
	snapshot, err := readProductRegistrySnapshotForSettlement(ctx, scyllaProductRegistryRecoveryStore{store.(*scyllaDatastore)}, key, true)
	return snapshot.image.TranslationSourceIdentity, err
}

func StageProductRegistrySourceBarrierForTest(ctx context.Context, store datastore.Datastore) error {
	s := store.(*scyllaDatastore)
	fence, err := s.readProductRegistryFence(ctx)
	if err != nil {
		return err
	}
	barrier := scyllaProductRegistrySourceBarrierStore{store: s}
	for range productNamespaceShardCount + 8 {
		state, _, err := barrier.load(ctx)
		if err == nil && state.Staged == productNamespaceShardCount {
			return nil
		}
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return err
		}
		if _, err := advanceProductRegistrySourceBarrier(ctx, fence, barrier); err != nil {
			return err
		}
	}
	return datastore.ErrProjectionNotReady
}

func AdvanceProductRegistryCleanupForTest(ctx context.Context, store datastore.Datastore) (bool, error) {
	return advanceProductRegistryCleanup(ctx, scyllaProductRegistryCleanupStore{store: store.(*scyllaDatastore)})
}

func RestartProductRegistryImportForTest(ctx context.Context, store datastore.Datastore, owner gocql.UUID) error {
	s := store.(*scyllaDatastore)
	fence, err := s.readProductRegistryFence(ctx)
	if err != nil {
		return err
	}
	return restartProductRegistryImport(ctx, fence, owner,
		scyllaProductRegistryRecoveryStore{store: s}, s.executeProductRegistryBatch)
}

func FinishProductRegistryImportForTest(ctx context.Context, store datastore.Datastore) error {
	s := store.(*scyllaDatastore)
	fence, err := s.readProductRegistryFence(ctx)
	if err != nil {
		return err
	}
	barrier := scyllaProductRegistrySourceBarrierStore{store: s}
	importer := scyllaProductRegistryImportStore{store: s}
	for range 512 {
		ready, err := advanceProductRegistrySourceBarrier(ctx, fence, barrier)
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		done, err := advanceProductRegistryImport(ctx, fence, importer)
		if err != nil || done {
			return err
		}
	}
	return datastore.ErrProjectionNotReady
}

func PublishProductRegistryImportForTest(ctx context.Context, store datastore.Datastore) error {
	s := store.(*scyllaDatastore)
	fence, err := s.readProductRegistryFence(ctx)
	if err != nil {
		return err
	}
	return publishProductRegistryImport(ctx, fence, scyllaProductRegistryRecoveryStore{store: s},
		scyllaProductRegistrySourceBarrierStore{store: s}, s.executeProductRegistryBatch)
}

func ProductRegistryImportGrantReleasedForTest(ctx context.Context, store datastore.Datastore) (bool, error) {
	s := store.(*scyllaDatastore)
	state, _, err := (scyllaProductRegistrySourceBarrierStore{store: s}).load(ctx)
	if err != nil || state.Grant == nil {
		return false, errors.Join(err, datastore.ErrRepairRequired)
	}
	return s.productNamespaceLifecycleGateReleased(ctx, *state.Grant)
}

func ProductRegistryMutationOperationForTest(mutation ProductRegistryMutationForTest) string {
	return mutation.intent.OperationID
}

func ReadProductRegistryPointForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, byName bool) (*datastore.Product, error) {
	s := store.(*scyllaDatastore)
	uid, err := gocql.ParseUUID(product.UID)
	if err != nil {
		return nil, err
	}
	key, err := productRegistryUIDKey(uid)
	if byName {
		namespace, parseErr := gocql.ParseUUID(product.NamespaceUID)
		if parseErr != nil {
			return nil, parseErr
		}
		key, err = productRegistryNameKey(namespace, product.Name)
	}
	if err != nil {
		return nil, err
	}
	return s.getProductByRegistryKey(ctx, scyllaProductRegistryRecoveryStore{s}, key)
}

func InstallLiveProductCanonicalFenceForTest(ctx context.Context, store datastore.Datastore, mutation ProductRegistryMutationForTest) error {
	s := store.(*scyllaDatastore)
	payload, err := decodeProductIntentPayload(mutation.intent)
	if err != nil || payload.Previous == nil {
		return datastore.ErrRepairRequired
	}
	row := payload.Previous
	return s.session.Session.Query(
		"UPDATE products_by_key SET generation=?,revision=?,creation_actor=?,update_timestamp=?,update_actor=?,"+
			"labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?,repository_id=?,"+
			"source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=? "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=?",
		row.Generation, row.Revision, row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels,
		row.Annotations, row.OwnerReferences, row.Finalizers, row.DeletionTimestamp, row.RepositoryID,
		row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status,
		row.Namespace, row.CreationTimestamp, row.UID,
	).WithContext(ctx).Exec()
}

func productRegistryCreateIntentForTest(ctx context.Context, s *scyllaDatastore, product *datastore.Product, operation string) (productMutationIntent, *productRow, error) {
	var intent productMutationIntent
	err := s.session.Query(
		"SELECT queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
			"target_resource_version,name_claim_generation,uid_claim_generation,lease_epoch,lease_owner,lease_expires_at,intent_payload FROM "+
			productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?", nil,
	).WithContext(ctx).Consistency(gocql.Serial).
		Bind(productNamespaceShard(product.UID), operation).GetRelease(&intent)
	if err != nil {
		return intent, nil, err
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return intent, nil, err
	}
	return intent, payload.Next, nil
}

func CaptureProductRegistryCreateForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string) (ProductRegistryCreateForTest, error) {
	s := store.(*scyllaDatastore)
	intent, row, err := productRegistryCreateIntentForTest(ctx, s, product, operation)
	if err != nil {
		return ProductRegistryCreateForTest{}, err
	}
	if row == nil {
		return ProductRegistryCreateForTest{}, datastore.ErrRepairRequired
	}
	return ProductRegistryCreateForTest{intent: intent, row: *row}, nil
}

func ProjectProductCanonicalForTest(ctx context.Context, store datastore.Datastore, create ProductRegistryCreateForTest) error {
	s := store.(*scyllaDatastore)
	payload, err := decodeProductIntentPayload(create.intent)
	if err != nil || payload.Next == nil {
		return datastore.ErrRepairRequired
	}
	row := *payload.Next
	if payload.BirthGrant != nil {
		if err := validateProductTranslationBirthGrantPayload(ctx, create.intent, payload); err != nil {
			return err
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil {
			return datastore.ErrRepairRequired
		}
		source.WriteToken = payload.BirthGrant.Future.Token
		raw, err := json.Marshal(source)
		if err != nil {
			return err
		}
		row.TranslationSourceIdentity = string(raw)
	}
	return s.projectProductCanonicalRow(productIntentContext(ctx, create.intent), &row)
}

func PrepareProductCanonicalForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation, epoch int64, owner string) error {
	row, intent := productNameIntentForTest(product, operation, generation, epoch, owner)
	intent.Operation = "create"
	return prepareProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{store.(*scyllaDatastore)}, intent, row)
}

func RejectProductCanonicalForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation int64) error {
	row, intent := productNameIntentForTest(product, operation, generation, 0, "")
	intent.Operation = "create"
	return rejectProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{store.(*scyllaDatastore)}, intent, row)
}

func CaptureProductCanonicalCASForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) (ProductNameCASForTest, error) {
	row := toProductRow(product)
	snapshot, err := (scyllaProductCanonicalFenceStore{store.(*scyllaDatastore)}).read(ctx, row)
	if err != nil {
		return ProductNameCASForTest{}, err
	}
	if snapshot.Fence == nil {
		return ProductNameCASForTest{}, datastore.ErrConflict
	}
	next := *snapshot.Fence
	next.State = productListingLive
	return ProductNameCASForTest{row, snapshot, next}, nil
}

func ApplyProductCanonicalCASForTest(ctx context.Context, store datastore.Datastore, snapshot ProductNameCASForTest) (bool, error) {
	return (scyllaProductCanonicalFenceStore{store.(*scyllaDatastore)}).compareAndSwap(
		ctx, snapshot.row, snapshot.previous, snapshot.next, snapshot.row.UID, snapshot.row.CreationTimestamp)
}

func CommitProductRegistryCreateForTest(ctx context.Context, store datastore.Datastore, create ProductRegistryCreateForTest) error {
	s := store.(*scyllaDatastore)
	payload, err := decodeProductIntentPayload(create.intent)
	if err != nil || payload.Next == nil {
		return datastore.ErrRepairRequired
	}
	row := *payload.Next
	if payload.BirthGrant != nil {
		if err := validateProductTranslationBirthGrantPayload(ctx, create.intent, payload); err != nil {
			return err
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil {
			return datastore.ErrRepairRequired
		}
		source.WriteToken = payload.BirthGrant.Future.Token
		raw, err := json.Marshal(source)
		if err != nil {
			return err
		}
		row.TranslationSourceIdentity = string(raw)
	}
	// Exercise a previously admitted writer without opening Product admission.
	return createProductRegistryAuthority(ctx, scyllaProductRegistryRecoveryStore{store: s},
		productRegistryImportedAuthority{productRow: row}, create.intent.OperationID)
}

func CommitProductRegistryBirthForTest(ctx context.Context, store datastore.Datastore, create ProductRegistryCreateForTest) (string, error) {
	s := store.(*scyllaDatastore)
	payload, err := decodeProductIntentPayload(create.intent)
	if err != nil || payload.BirthGrant == nil || payload.BirthGrant.Future == nil {
		return "", datastore.ErrRepairRequired
	}
	row := create.row
	pending, err := s.beginFrozenProductTranslationBirth(ctx, create.intent, payload, &row)
	if err != nil {
		return "", err
	}
	ctx = productIntentContext(ctx, create.intent)
	interrupted := errors.New("test interruption after registry commit")
	_, err = s.executeTranslationTargetCAS(ctx, translationTargetRowMutation(&row, nil, true, pending), func() (bool, error) {
		if err := createProductRegistryAuthority(ctx, scyllaProductRegistryRecoveryStore{store: s},
			productRegistryImportedAuthority{productRow: row}, create.intent.OperationID); err != nil {
			return false, err
		}
		return true, interrupted
	})
	if !errors.Is(err, interrupted) {
		return "", errors.Join(datastore.ErrConflict, err)
	}
	return pending.Token, nil
}

func ResolveProductRegistryCreateForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string) (bool, error) {
	s := store.(*scyllaDatastore)
	intent, row, err := productRegistryCreateIntentForTest(ctx, s, product, operation)
	if err != nil {
		return false, err
	}
	committed, err := resolveProductRegistryCreate(ctx, scyllaProductRegistryRecoveryStore{store: s}, intent, row)
	return committed != nil, err
}

func RollbackProductCreateForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string) error {
	s := store.(*scyllaDatastore)
	intent, row, err := productRegistryCreateIntentForTest(ctx, s, product, operation)
	if err != nil {
		return err
	}
	return s.rollbackProductCreateIntent(ctx, intent, row)
}

func PrepareProductUIDForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation, epoch int64, owner string) error {
	row, intent := productNameIntentForTest(product, operation, generation, epoch, owner)
	intent.Operation = "create"
	return prepareProductUIDFence(ctx, scyllaProductUIDFenceStore{store.(*scyllaDatastore)}, intent, row)
}

func ChangeProductUIDForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation, epoch int64, owner string, live bool) error {
	row, intent := productNameIntentForTest(product, operation, generation, epoch, owner)
	intent.Operation = "create"
	state := productListingRetired
	if live {
		state = productListingLive
	}
	_, err := changeProductUIDFence(ctx, scyllaProductUIDFenceStore{store.(*scyllaDatastore)}, intent, row, state)
	return err
}

func RejectProductUIDForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation int64) error {
	row, intent := productNameIntentForTest(product, operation, generation, 0, "")
	intent.Operation = "create"
	return rejectProductUIDFence(ctx, scyllaProductUIDFenceStore{store.(*scyllaDatastore)}, intent, row)
}

func CaptureProductUIDCASForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) (ProductNameCASForTest, error) {
	row := toProductRow(product)
	snapshot, err := (scyllaProductUIDFenceStore{store.(*scyllaDatastore)}).read(ctx, row)
	if err != nil {
		return ProductNameCASForTest{}, err
	}
	if snapshot.Fence == nil {
		return ProductNameCASForTest{}, datastore.ErrConflict
	}
	next := *snapshot.Fence
	next.State = productListingLive
	return ProductNameCASForTest{row, snapshot, next}, nil
}

func ApplyProductUIDCASForTest(ctx context.Context, store datastore.Datastore, snapshot ProductNameCASForTest) (bool, error) {
	return (scyllaProductUIDFenceStore{store.(*scyllaDatastore)}).compareAndSwap(
		ctx, snapshot.row, snapshot.previous, snapshot.next, snapshot.row.UID, snapshot.row.CreationTimestamp)
}

func productNameIntentForTest(product *datastore.Product, operation string, generation, epoch int64, owner string) (*productRow, productMutationIntent) {
	row, intent := productListingIntentForTest(product, operation, generation)
	intent.NameClaimGeneration, intent.LeaseEpoch = generation, epoch
	if owner != "" {
		intent.LeaseOwner = &owner
	}
	return row, intent
}

func PrepareProductNameForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation, epoch int64, owner string) error {
	row, intent := productNameIntentForTest(product, operation, generation, epoch, owner)
	return prepareProductNameFence(ctx, scyllaProductNameFenceStore{store.(*scyllaDatastore)}, intent, row)
}

func ChangeProductNameForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation, epoch int64, owner string, live bool) error {
	row, intent := productNameIntentForTest(product, operation, generation, epoch, owner)
	state := productListingRetired
	if live {
		state = productListingLive
	}
	_, err := changeProductNameFence(ctx, scyllaProductNameFenceStore{store.(*scyllaDatastore)}, intent, row, state)
	return err
}

func RejectProductNameForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation int64) error {
	row, intent := productNameIntentForTest(product, operation, generation, 0, "")
	return rejectProductNameFence(ctx, scyllaProductNameFenceStore{store.(*scyllaDatastore)}, intent, row)
}

func CaptureProductNameCASForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) (ProductNameCASForTest, error) {
	row := toProductRow(product)
	snapshot, err := (scyllaProductNameFenceStore{store.(*scyllaDatastore)}).read(ctx, row)
	if err != nil {
		return ProductNameCASForTest{}, err
	}
	if snapshot.Fence == nil {
		return ProductNameCASForTest{}, datastore.ErrConflict
	}
	next := *snapshot.Fence
	next.State = productListingLive
	return ProductNameCASForTest{row, snapshot, next}, nil
}

func ApplyProductNameCASForTest(ctx context.Context, store datastore.Datastore, snapshot ProductNameCASForTest) (bool, error) {
	return (scyllaProductNameFenceStore{store.(*scyllaDatastore)}).compareAndSwap(
		ctx, snapshot.row, snapshot.previous, snapshot.next, snapshot.row.UID, snapshot.row.CreationTimestamp)
}

func productListingIntentForTest(product *datastore.Product, operation string, generation int64) (*productRow, productMutationIntent) {
	row := toProductRow(product)
	return row, productMutationIntent{
		OperationID: operation, NamespaceUID: row.NamespaceUID, ProductUID: row.UID,
		CreationTimestamp: row.CreationTimestamp, UIDClaimGeneration: generation,
	}
}

func PrepareProductListingForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation int64) error {
	row, intent := productListingIntentForTest(product, operation, generation)
	return store.(*scyllaDatastore).prepareProductListingFence(ctx, intent, row)
}

func RejectProductListingForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation int64) error {
	row, intent := productListingIntentForTest(product, operation, generation)
	return releaseRejectedProductListingFence(ctx, scyllaProductListingFenceStore{store.(*scyllaDatastore)}, intent, row)
}

func CaptureProductListingCASForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string, generation int64) (ProductListingCASForTest, error) {
	row, intent := productListingIntentForTest(product, operation, generation)
	next, err := productListingFenceForIntent(intent, row)
	if err != nil {
		return ProductListingCASForTest{}, err
	}
	previous, exists, err := (scyllaProductListingFenceStore{store.(*scyllaDatastore)}).read(ctx, row)
	if err != nil {
		return ProductListingCASForTest{}, err
	}
	if previous != nil {
		next.State = previous.State
		rejections, err := productListingRejections(*previous)
		if err != nil {
			return ProductListingCASForTest{}, err
		}
		for operation, rejectedGeneration := range rejections {
			if rejectedGeneration < generation {
				delete(rejections, operation)
			}
		}
		next.Rejected, err = encodeProductListingRejections(rejections)
		if err != nil {
			return ProductListingCASForTest{}, err
		}
	} else if exists {
		next.State = productListingLive
	}
	return ProductListingCASForTest{row, previous, exists, next}, nil
}

func ApplyProductListingCASForTest(ctx context.Context, store datastore.Datastore, snapshot ProductListingCASForTest) (bool, error) {
	return (scyllaProductListingFenceStore{store.(*scyllaDatastore)}).compareAndSwap(ctx, snapshot.row, snapshot.previous, snapshot.exists, snapshot.next)
}

// SeedInterruptedProductCreateForTest constructs an admitted, uncommitted
// create without changing the public admission gate.
func SeedInterruptedProductCreateForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) (string, error) {
	return seedInterruptedProductCreateForTest(ctx, store, product, false)
}

func seedInterruptedProductCreateForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, beforeClaims bool) (string, error) {
	s := store.(*scyllaDatastore)
	row := toProductRow(product)
	if err := s.freezeTranslationTargetBirth(ctx, row); err != nil {
		return "", err
	}
	if _, err := s.prepareTranslationTargetSourceIdentity(ctx, row, true); err != nil {
		return "", err
	}
	id, err := gocql.RandomUUID()
	if err != nil {
		return "", err
	}
	row.MutationOperationID = id.String()
	if err := bindProductTranslationMutation(row); err != nil {
		return "", err
	}
	generation, err := s.requireActiveProductNamespaceShard(ctx, row.NamespaceUID, productNamespaceShard(row.UID.String()))
	if err != nil {
		return "", err
	}
	nameClaim, uidClaim, err := s.readProductClaims(ctx, row)
	if err != nil {
		return "", err
	}
	nameGeneration, err := nextProductClaimGeneration(nameClaim, row, true, true)
	if err != nil {
		return "", err
	}
	uidGeneration, err := nextProductClaimGeneration(uidClaim, row, true, false)
	if err != nil {
		return "", err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
	if err != nil {
		return "", err
	}
	if clock.Owner != "" {
		return "", datastore.ErrConflict
	}
	birth, err := s.prepareProductTranslationBirthGrant(ctx, row)
	if err != nil {
		return "", err
	}
	payload := productMutationPayload{
		Next: row, AuthorityGrant: &generation, ParentClock: &productParentClockGrant{Epoch: clock.Epoch},
		NameClaimBefore: &nameClaim, UIDClaimBefore: &uidClaim, BirthGrant: birth,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	intent := productMutationIntent{
		QueueShard: productNamespaceShard(row.UID.String()), ProductShard: productNamespaceShard(row.UID.String()),
		OperationID: id.String(), NamespaceUID: row.NamespaceUID, ProductUID: row.UID,
		CreationTimestamp: row.CreationTimestamp, Operation: "create", TargetResourceVersion: row.ResourceVersion,
		Phase: "PREPARED", NameClaimGeneration: nameGeneration, UIDClaimGeneration: uidGeneration,
		NextAttemptAt: time.Now().UTC(), Payload: string(raw),
	}
	applied, err := s.insertProductMutationIntentCovered(ctx, intent)
	if err != nil || !applied {
		return "", errors.Join(datastore.ErrConflict, err)
	}
	if beforeClaims {
		return intent.OperationID, nil
	}
	if err := s.acquireProductIntentClaims(ctx, intent, row, nameClaim, uidClaim); err != nil {
		return "", err
	}
	if err := prepareProductNameFence(ctx, scyllaProductNameFenceStore{s}, intent, row); err != nil {
		return "", err
	}
	if err := prepareProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, intent, row); err != nil {
		return "", err
	}
	if err := prepareProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row); err != nil {
		return "", err
	}
	if err := s.prepareProductListingFence(ctx, intent, row); err != nil {
		return "", err
	}
	if err := s.prepareProductDependentFences(ctx, intent, payload); err != nil {
		return "", err
	}
	if err := s.prepareProductTranslationRetirementFences(ctx, intent); err != nil {
		return "", err
	}
	ctx = productIntentContext(ctx, intent)
	if err := s.reserveProductAuthorityFence(ctx, row, intent.OperationID); err != nil {
		return "", err
	}
	if _, err := changeProductNameFence(ctx, scyllaProductNameFenceStore{s}, intent, row, productListingLive); err != nil {
		return "", err
	}
	if _, err := changeProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, intent, row, productListingLive); err != nil {
		return "", err
	}
	if _, err := s.changeProductListing(ctx, row, productListingLive); err != nil {
		return "", err
	}
	return intent.OperationID, nil
}

// SeedInterruptedProductDeleteForTest seeds an admitted delete directly; it
// does not change the public readiness gate.
func SeedInterruptedProductDeleteForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, skipRetirement ...bool) (string, error) {
	return seedInterruptedProductDeleteForTest(ctx, store, product, len(skipRetirement) > 0 && skipRetirement[0], false)
}

// SeedProductRetirementPreparationForTest stops at the original writer's
// durable boundary immediately before retirement fence preparation.
func SeedProductRetirementPreparationForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) (string, error) {
	return seedInterruptedProductDeleteForTest(ctx, store, product, false, true)
}

func seedInterruptedProductDeleteForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, skipRetirement, stopBeforeRetirement bool, beforeClaims ...bool) (string, error) {
	s := store.(*scyllaDatastore)
	row := toProductRow(product)
	birth, err := gocql.RandomUUID()
	if err != nil {
		return "", err
	}
	identity, err := json.Marshal(translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{NamespaceUID: row.NamespaceUID.String()},
		MutationID:                      birth.String(),
	})
	if err != nil {
		return "", err
	}
	row.TranslationSourceIdentity = string(identity)
	args := productAuthorityInsertArgs(row)
	statement := "INSERT INTO products_by_namespace_uid_shard (" + productAuthorityResourceColumns + ") VALUES (" +
		strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")"
	if err := s.session.Session.Query(statement, args...).WithContext(ctx).Exec(); err != nil {
		return "", fmt.Errorf("seed Product authority: %w", err)
	}
	if err := s.session.Session.Query(
		"INSERT INTO products_by_key (namespace,creation_timestamp,uid,namespace_uid,name,api_version,kind,resource_version,translation_source_identity) "+
			"VALUES (?,?,?,?,?,?,?,?,?)",
		row.Namespace, row.CreationTimestamp, row.UID, row.NamespaceUID, row.Name, row.APIVersion,
		row.Kind, row.ResourceVersion, row.TranslationSourceIdentity,
	).WithContext(ctx).Exec(); err != nil {
		return "", fmt.Errorf("seed Product source projection: %w", err)
	}
	dependents, err := productDependentFenceRows(productMutationPayload{Previous: row})
	if err != nil {
		return "", err
	}
	for _, dependent := range dependents {
		if err := s.session.Session.Query(
			"INSERT INTO owner_reference_dependents (namespace,repository_id,owner_uid,block_owner_deletion,dependent_kind,dependent_uid,name,resource_version) "+
				"VALUES (?,?,?,?,?,?,?,?)",
			dependent.Namespace, dependent.RepositoryID, dependent.OwnerUID, dependent.BlockOwnerDeletion,
			dependent.DependentKind, dependent.DependentUID, row.Name, row.ResourceVersion,
		).WithContext(ctx).Exec(); err != nil {
			return "", fmt.Errorf("seed Product dependent projection: %w", err)
		}
	}
	if err := s.session.Session.Query(
		"INSERT INTO product_name_claims_by_key (namespace_uid,claim_shard,normalized_name,owner_uid,creation_timestamp,generation,operation_id,state) VALUES (?,?,?,?,?,1,?,'LIVE')",
		row.NamespaceUID, productNamespaceShard(row.Name), row.Name, row.UID, row.CreationTimestamp, birth.String(),
	).WithContext(ctx).Exec(); err != nil {
		return "", fmt.Errorf("seed Product name claim: %w", err)
	}
	if err := s.session.Session.Query(
		"INSERT INTO product_uid_claims_by_uid "+
			"(uid,namespace_uid,name,creation_timestamp,generation,operation_id,state,birth_projection_identity,birth_projection_version) "+
			"VALUES (?,?,?,?,1,?,'LIVE',?,?)",
		row.UID, row.NamespaceUID, row.Name, row.CreationTimestamp, birth.String(),
		row.TranslationSourceIdentity, row.ResourceVersion,
	).WithContext(ctx).Exec(); err != nil {
		return "", fmt.Errorf("seed Product UID claim: %w", err)
	}
	nameClaim, uidClaim, err := s.readProductClaims(ctx, row)
	if err != nil {
		return "", err
	}
	generation, err := s.requireActiveProductNamespaceShard(ctx, row.NamespaceUID, row.Shard)
	if err != nil {
		return "", err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
	if err != nil {
		return "", err
	}
	if clock.Owner != "" {
		return "", datastore.ErrConflict
	}
	id, err := gocql.RandomUUID()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(productMutationPayload{
		Previous: row, AuthorityGrant: &generation, ParentClock: &productParentClockGrant{Epoch: clock.Epoch},
		NameClaimBefore: &nameClaim, UIDClaimBefore: &uidClaim,
	})
	if err != nil {
		return "", err
	}
	intent := productMutationIntent{
		QueueShard: row.Shard, ProductShard: row.Shard, OperationID: id.String(),
		NamespaceUID: row.NamespaceUID, ProductUID: row.UID, CreationTimestamp: row.CreationTimestamp,
		Operation: "delete", ExpectedResourceVersion: row.ResourceVersion, Phase: "PREPARED",
		NameClaimGeneration: 2, UIDClaimGeneration: 2, NextAttemptAt: time.Now().UTC(), Payload: string(payload),
	}
	applied, err := s.insertProductMutationIntentCovered(ctx, intent)
	if err != nil {
		return "", fmt.Errorf("seed Product delete intent: %w", err)
	}
	if !applied {
		return "", datastore.ErrConflict
	}
	if len(beforeClaims) > 0 && beforeClaims[0] {
		if err := seedLiveProductClaimProjectionsForTest(ctx, s, row, birth.String()); err != nil {
			return "", err
		}
		return intent.OperationID, nil
	}
	if err := s.acquireProductIntentClaims(ctx, intent, row, nameClaim, uidClaim); err != nil {
		return "", fmt.Errorf("prepare Product claims: %w", err)
	}
	if stopBeforeRetirement {
		if err := seedLiveProductClaimProjectionsForTest(ctx, s, row, birth.String()); err != nil {
			return "", err
		}
		if err := prepareProductNameFence(ctx, scyllaProductNameFenceStore{s}, intent, row); err != nil {
			return "", fmt.Errorf("prepare Product name fence: %w", err)
		}
		if err := prepareProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, intent, row); err != nil {
			return "", fmt.Errorf("prepare Product UID fence: %w", err)
		}
		if err := prepareProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row); err != nil {
			return "", fmt.Errorf("prepare Product canonical fence: %w", err)
		}
		if err := s.prepareProductListingFence(ctx, intent, row); err != nil {
			return "", fmt.Errorf("prepare Product listing fence: %w", err)
		}
		if err := s.prepareProductDependentFences(ctx, intent, productMutationPayload{Previous: row}); err != nil {
			return "", fmt.Errorf("prepare Product dependent fences: %w", err)
		}
		return intent.OperationID, nil
	}
	if err := s.prepareProductDependentFences(ctx, intent, productMutationPayload{Previous: row}); err != nil {
		return "", fmt.Errorf("prepare Product dependent fences: %w", err)
	}
	if err := prepareProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row); err != nil {
		return "", fmt.Errorf("prepare Product canonical fence: %w", err)
	}
	if !skipRetirement {
		if err := s.prepareProductTranslationRetirementFences(productIntentContext(ctx, intent), intent); err != nil {
			return "", fmt.Errorf("prepare Product retirement fences: %w", err)
		}
	}
	ctx = productIntentContext(ctx, intent)
	if err := s.reserveProductAuthorityFence(ctx, row, intent.OperationID); err != nil {
		return "", fmt.Errorf("reserve Product authority: %w", err)
	}
	if err := s.markProductMutationPending(ctx, row, intent.OperationID); err != nil {
		return "", fmt.Errorf("mark Product delete pending: %w", err)
	}
	return intent.OperationID, nil
}

func seedLiveProductClaimProjectionsForTest(ctx context.Context, s *scyllaDatastore, row *productRow, birth string) error {
	liveFence, err := json.Marshal(productNameFence{
		Version: 1, NamespaceUID: row.NamespaceUID.String(), Generation: 1,
		Operation: birth, State: productListingLive,
	})
	if err != nil {
		return err
	}
	for _, query := range []struct {
		statement string
		args      []any
	}{
		{"INSERT INTO products_by_identity (namespace,name,uid,creation_timestamp,product_name_fence) VALUES (?,?,?,?,?)",
			[]any{row.Namespace, row.Name, row.UID, row.CreationTimestamp, string(liveFence)}},
		{"INSERT INTO products_by_uid (uid,namespace,creation_timestamp,product_uid_fence) VALUES (?,?,?,?)",
			[]any{row.UID, row.Namespace, row.CreationTimestamp, string(liveFence)}},
		{"INSERT INTO products_by_namespace_shard (namespace,shard,creation_timestamp,uid,product_claim_generation,product_operation_id,product_lease_epoch,product_lease_owner,product_namespace_uid,product_projection_state) VALUES (?,?,?,?,?,?,?,?,?,?)",
			[]any{row.Namespace, row.Shard, row.CreationTimestamp, row.UID, int64(1), birth, int64(0), "", row.NamespaceUID, productListingLive}},
		{"UPDATE products_by_key SET product_canonical_fence=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
			[]any{string(liveFence), row.Namespace, row.CreationTimestamp, row.UID}},
	} {
		if err := s.session.Session.Query(query.statement, query.args...).WithContext(ctx).Exec(); err != nil {
			return fmt.Errorf("seed live Product projections: %w", err)
		}
	}
	return nil
}

// SeedProductClaimAcquisitionForTest persists the original claim preimages
// without opening Product admission or issuing either claim CAS.
func SeedProductClaimAcquisitionForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, operation string) (string, error) {
	switch operation {
	case "create":
		return seedInterruptedProductCreateForTest(ctx, store, product, true)
	case "update":
		mutation, err := seedInterruptedProductRegistryMutationForTest(ctx, store, product, operation, true, true)
		return mutation.intent.OperationID, err
	default:
		return "", datastore.ErrInvalidArgument
	}
}

func AcquireProductIntentClaimsForTest(ctx context.Context, store datastore.Datastore, shard int8, operation string) error {
	s := store.(*scyllaDatastore)
	rows, err := s.readProductMutationIntentPage(ctx, shard, operation, 1, true)
	if err != nil || len(rows) != 1 {
		return errors.Join(datastore.ErrRepairRequired, err)
	}
	intent := rows[0]
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.NameClaimBefore == nil || payload.UIDClaimBefore == nil {
		return errors.Join(datastore.ErrRepairRequired, err)
	}
	row := payload.Next
	if row == nil {
		row = payload.Previous
	}
	if row == nil {
		return datastore.ErrRepairRequired
	}
	return s.acquireProductIntentClaims(ctx, intent, row, *payload.NameClaimBefore, *payload.UIDClaimBefore)
}

func PrepareProductRetirementForTest(ctx context.Context, store datastore.Datastore, snapshot ProductMutationClaimForTest) error {
	return store.(*scyllaDatastore).prepareProductTranslationRetirementFences(productIntentContext(ctx, snapshot.intent), snapshot.intent)
}

func ProductMutationClaimSnapshotForTest(ctx context.Context, store datastore.Datastore, shard int8, operationID string) (ProductMutationClaimForTest, error) {
	rows, err := store.(*scyllaDatastore).readProductMutationIntentPage(ctx, shard, "", 256)
	if err != nil {
		return ProductMutationClaimForTest{}, err
	}
	for _, row := range rows {
		if row.OperationID == operationID {
			return ProductMutationClaimForTest{intent: row}, nil
		}
	}
	return ProductMutationClaimForTest{}, datastore.ErrNotFound
}

func ClaimProductMutationForTest(ctx context.Context, store datastore.Datastore, snapshot ProductMutationClaimForTest) (ProductMutationClaimForTest, bool, error) {
	claimed, ok, err := store.(*scyllaDatastore).claimProductMutationIntent(ctx, snapshot.intent, time.Now().UTC())
	return ProductMutationClaimForTest{intent: claimed}, ok, err
}

func RenewProductMutationClaimForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) error {
	return store.(*scyllaDatastore).renewProductMutationIntentLease(ctx, &claim.intent)
}

func FinishProductMutationClaimForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) error {
	return store.(*scyllaDatastore).finishProductMutationIntent(ctx, claim.intent)
}

func RecoverProductMutationClaimForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) error {
	return store.(*scyllaDatastore).recoverProductMutationIntent(ctx, &claim.intent)
}

// These simulate sink requests delayed after the worker's last lease check.
func DelayedProductSourceRetirementForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) error {
	payload, err := decodeProductIntentPayload(claim.intent)
	if err != nil || payload.Previous == nil {
		return datastore.ErrRepairRequired
	}
	applied, err := store.(*scyllaDatastore).markProductProjectionRetired(productIntentContext(ctx, claim.intent), payload.Previous)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func DelayedProductUIDRetirementForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) error {
	return store.(*scyllaDatastore).retireTranslationTargetUID(
		productIntentContext(ctx, claim.intent), "Product", claim.intent.ProductUID.String(),
	)
}

func DelayedProductDependentDeleteForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) error {
	payload, err := decodeProductIntentPayload(claim.intent)
	if err != nil {
		return err
	}
	rows, err := productDependentFenceRows(payload)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return datastore.ErrRepairRequired
	}
	row := rows[0]
	return store.(*scyllaDatastore).deleteOwnerReferenceDependent(
		productIntentContext(ctx, claim.intent), row.Namespace, row.RepositoryID, row.OwnerUID,
		row.BlockOwnerDeletion, row.DependentKind, row.DependentUID,
	)
}

func RecordProductMutationFailureForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) error {
	return store.(*scyllaDatastore).recordProductMutationFailure(ctx, claim.intent, datastore.ErrConflict)
}

func ReleaseProductMutationQueueForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest) (bool, error) {
	s := store.(*scyllaDatastore)
	return releaseProductMutationQueue(claim.intent, func(statement string, args []any) (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
			SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	})
}

func ClaimProductMutationQueueForTest(ctx context.Context, store datastore.Datastore, claim ProductMutationClaimForTest,
	owner string, epoch int64, expiry time.Time,
) (bool, error) {
	s := store.(*scyllaDatastore)
	next := claim.intent
	next.LeaseOwner, next.LeaseEpoch, next.LeaseExpiresAt = &owner, epoch, &expiry
	return claimProductMutationQueue(claim.intent, next, func(statement string, args []any) (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
			SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	})
}
