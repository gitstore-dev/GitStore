// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type ProductVariantRetainedCopyForTest struct {
	frame *productVariantRetainedSourceCopy
}

type ProductVariantRetainedIdentityForTest struct {
	frame *productVariantRetainedIdentityEvidence
}

type ProductVariantRetainedLifecycleForTest struct {
	frame *productVariantRetainedLifecycleEvidence
}

func BeginProductVariantRetainedQuiescenceForTest(ctx context.Context, store datastore.Datastore, raw string) error {
	return store.(*scyllaDatastore).beginProductVariantRetainedQuiescence(ctx, raw)
}

func StageProductVariantRetainedClaimsForTest(ctx context.Context, store datastore.Datastore,
	namespaceUID, namespace string, birth time.Time, uid string) error {
	return store.(*scyllaDatastore).stageProductVariantRetainedClaims(ctx, namespaceUID,
		productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: birth, UID: uid})
}

func PrepareProductVariantRetainedLifecycleForTest(ctx context.Context, store datastore.Datastore,
	namespace string, birth time.Time, uid string) (*ProductVariantRetainedLifecycleForTest, error) {
	frame, err := store.(*scyllaDatastore).prepareProductVariantRetainedLifecycle(ctx,
		productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: birth, UID: uid})
	if err != nil {
		return nil, err
	}
	return &ProductVariantRetainedLifecycleForTest{frame: frame}, nil
}

func CheckProductVariantRetainedLifecycleForTest(ctx context.Context, store datastore.Datastore,
	frame *ProductVariantRetainedLifecycleForTest) error {
	if frame == nil {
		return store.(*scyllaDatastore).verifyProductVariantRetainedLifecycle(ctx, nil)
	}
	return store.(*scyllaDatastore).verifyProductVariantRetainedLifecycle(ctx, frame.frame)
}

func PrepareProductVariantRetainedIdentityForTest(ctx context.Context, store datastore.Datastore,
	namespace string, birth time.Time, uid string) (*ProductVariantRetainedIdentityForTest, error) {
	frame, err := store.(*scyllaDatastore).prepareProductVariantRetainedIdentity(ctx,
		productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: birth, UID: uid})
	if err != nil {
		return nil, err
	}
	return &ProductVariantRetainedIdentityForTest{frame: frame}, nil
}

func CheckProductVariantRetainedIdentityForTest(ctx context.Context, store datastore.Datastore,
	frame *ProductVariantRetainedIdentityForTest) error {
	if frame == nil {
		return store.(*scyllaDatastore).verifyProductVariantRetainedIdentity(ctx, nil)
	}
	return store.(*scyllaDatastore).verifyProductVariantRetainedIdentity(ctx, frame.frame)
}

func RecoverProductVariantRetainedCopyTurnForTest(ctx context.Context, store datastore.Datastore) error {
	return store.(*scyllaDatastore).recoverProductVariantRetainedCopyTurn(ctx)
}

func RecoverProductVariantRetainedIdentityTurnForTest(ctx context.Context, store datastore.Datastore) error {
	return store.(*scyllaDatastore).recoverProductVariantRetainedIdentityTurn(ctx)
}

func RecoverProductVariantRetainedLifecycleTurnForTest(ctx context.Context, store datastore.Datastore) error {
	return store.(*scyllaDatastore).recoverProductVariantRetainedLifecycleTurn(ctx)
}

func PrepareProductVariantRetainedCopyForTest(ctx context.Context, store datastore.Datastore,
	namespace string, birth time.Time, uid string) (*ProductVariantRetainedCopyForTest, error) {
	frame, err := store.(*scyllaDatastore).prepareProductVariantRetainedSourceCopy(ctx, productVariantProjectionCandidate{
		Namespace: namespace, CreationTimestamp: birth, UID: uid,
	})
	if err != nil {
		return nil, err
	}
	return &ProductVariantRetainedCopyForTest{frame: frame}, nil
}

func CompareProductVariantRetainedCopyForTest(ctx context.Context, store datastore.Datastore,
	copy *ProductVariantRetainedCopyForTest) (bool, error) {
	if copy == nil {
		return store.(*scyllaDatastore).compareProductVariantRetainedSourceCopy(ctx, nil)
	}
	return store.(*scyllaDatastore).compareProductVariantRetainedSourceCopy(ctx, copy.frame)
}

func SnapshotProductVariantNamespaceDependentForTest(ctx context.Context, store datastore.Datastore, epoch int64, source datastore.ProductVariant, reference catalog.OwnerReference, retired bool) func() error {
	return func() error {
		return store.(*scyllaDatastore).writeProductVariantNamespaceDependent(ctx, epoch, &source, reference, retired)
	}
}

func SnapshotProductVariantLegacyDependentForTest(ctx context.Context, store datastore.Datastore, source datastore.ProductVariant, reference catalog.OwnerReference, retired bool) func() error {
	repository := reference.RepositoryID
	if repository == "" {
		repository = source.RepositoryID
	}
	row := ownerReferenceDependentRow{
		Namespace: source.Namespace, RepositoryID: repository, OwnerUID: reference.UID,
		BlockOwnerDeletion: reference.BlockOwnerDeletion, DependentKind: source.Kind, DependentUID: source.UID,
		Name: source.Name, ResourceVersion: source.ResourceVersion,
	}
	return func() error {
		native := store.(*scyllaDatastore)
		if retired {
			return native.deleteOwnerReferenceDependent(ctx, row.Namespace, row.RepositoryID, row.OwnerUID,
				row.BlockOwnerDeletion, row.DependentKind, row.DependentUID)
		}
		return native.upsertOwnerReferenceDependent(ctx, row)
	}
}

func SnapshotProductVariantNamespaceRepositoryMembershipForTest(ctx context.Context, store datastore.Datastore, epoch int64, source datastore.ProductVariant, retired bool) func() error {
	return func() error {
		return store.(*scyllaDatastore).writeProductVariantNamespaceRepositoryMembership(ctx, epoch, &source, retired)
	}
}

func SnapshotProductVariantRepositoryRepairForTest(ctx context.Context, store datastore.Datastore, source datastore.ProductVariant, action RepairActionType) func() (bool, error) {
	record := ProjectionRecord{
		Table: repositoryResourcesTable, Kind: "ProductVariant", RepositoryID: source.RepositoryID, UID: source.UID,
		Namespace: source.Namespace, Name: source.Name, CreationTimestamp: source.CreationTimestamp,
		Shard: categoryProductShard(source.UID),
	}
	repair := &scyllaProjectionRepairStore{session: store.(*scyllaDatastore).session}
	return func() (bool, error) {
		switch action {
		case RepairInsert:
			return repair.insertProjection(ctx, record)
		case RepairUpdate:
			after := record
			after.Name = "stale-repair"
			return repair.updateProjection(ctx, record, after)
		default:
			return repair.deleteProjection(ctx, record)
		}
	}
}

func ProductVariantRepositoryProjectionAuditForTest(ctx context.Context, store datastore.Datastore) (ProjectionSnapshot, error) {
	return (&scyllaProjectionRepairStore{session: store.(*scyllaDatastore).session}).Snapshot(ctx)
}

func SnapshotProductVariantSourceClockForTest(ctx context.Context, store datastore.Datastore, namespace string) (datastore.ProductVariantSourceClockPermission, func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	clock, err := native.readTranslationTargetMutationClock(ctx, namespace)
	if err != nil {
		return datastore.ProductVariantSourceClockPermission{}, nil, err
	}
	if clock.Owner != "" {
		return datastore.ProductVariantSourceClockPermission{}, nil, datastore.ErrConflict
	}
	permission := datastore.ProductVariantSourceClockPermission{
		Namespace: namespace, Epoch: clock.Epoch, CoverageEpoch: clock.CoverageEpoch, RevocationEpoch: uuid.NewString(),
	}
	mutation := translationTargetMutation{
		Namespace: namespace, Kind: "ProductVariant", Name: "variant", APIVersion: "catalog.gitstore.dev/v1beta1",
		UID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), NextIdentity: `{}`, Creating: true,
	}
	raw, err := json.Marshal(mutation)
	if err != nil {
		return permission, nil, err
	}
	if _, err := decodeTranslationTargetMutation(namespace, string(raw)); err != nil {
		return permission, nil, err
	}
	epoch := uuid.NewString()
	return permission, func() (bool, error) {
		return native.translationIndexCAS(ctx,
			"UPDATE "+translationTargetMutationClockTable+" SET translation_epoch=?,translation_owner=? WHERE namespace=? IF translation_epoch=? AND translation_owner=''",
			epoch, string(raw), namespace, clock.Epoch)
	}, nil
}

func ExerciseTranslationTargetSourceGrantForTest(ctx context.Context, store datastore.Datastore, namespace, kind string) error {
	native := store.(*scyllaDatastore)
	mutation := translationTargetMutation{
		Namespace: namespace, Kind: kind, Name: "source-grant", APIVersion: "catalog.gitstore.dev/v1beta1",
		UID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), NextIdentity: `{}`, Creating: true,
	}
	clock, err := native.reserveTranslationTargetMutation(ctx, mutation)
	if err != nil {
		return err
	}
	return native.releaseTranslationTargetMutation(ctx, namespace, clock)
}

func ProductVariantKeyspaceForTest(store datastore.Datastore) string {
	return store.(*scyllaDatastore).keyspace
}

func SnapshotProductVariantNamespaceSourceClockForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation) (func() error, error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceSourceClock(ctx, operation)
}

func SnapshotProductVariantNamespaceTargetGrantForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation) (func() (*datastore.TranslationTargetFence, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceTarget(ctx, operation)
}

func SnapshotProductVariantNamespaceTargetPendingForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation) (func() error, error) {
	if _, err := encodeNamespaceCatalogOwner(operation); err != nil {
		return nil, err
	}
	if operation.TargetPermission == nil || operation.TargetWritePermission == nil {
		return nil, datastore.ErrInvalidArgument
	}
	future := datastore.CloneTranslationTargetFence(operation.TargetWritePermission)
	expected := ""
	if operation.TargetPermission.Before != nil {
		expected = operation.TargetPermission.Before.Token
	}
	return func() error {
		_, err := store.(*scyllaDatastore).prepareTranslationTargetPendingToken(ctx, future, expected, false)
		return err
	}, nil
}

func ReadTranslationIndexCellForTest(ctx context.Context, store datastore.Datastore, placement datastore.TranslationIndexReservation) (*datastore.TranslationIndexCell, error) {
	return store.(*scyllaDatastore).getTranslationIndexCell(ctx, translationCellKey(placement), placement.Entry.TranslationUID)
}

func SnapshotTranslationIndexPublicationForTest(ctx context.Context, store datastore.Datastore, placement datastore.TranslationIndexReservation) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	key := translationCellKey(placement)
	current, err := native.getTranslationIndexCell(ctx, key, placement.Entry.TranslationUID)
	if err != nil {
		return nil, err
	}
	next, err := datastore.PlanTranslationIndexCell(current, placement, false)
	if err != nil {
		return nil, err
	}
	if next == nil {
		return nil, datastore.ErrConflict
	}
	return func() (bool, error) { return native.putTranslationIndexCell(ctx, key, current, next) }, nil
}

func SnapshotProductVariantTranslationTargetGrantForTest(ctx context.Context, store datastore.Datastore, target datastore.TranslationTargetKey) (datastore.ProductVariantTranslationTargetPermission, func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	before, err := native.GetTranslationTargetFence(ctx, target)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return datastore.ProductVariantTranslationTargetPermission{}, nil, err
	}
	permission := datastore.ProductVariantTranslationTargetPermission{
		Target: target, Before: datastore.CloneTranslationTargetFence(before), RevocationToken: uuid.NewString(),
	}
	intent := datastore.TranslationTargetWriteIntent{ID: uuid.NewString(), NextUID: uuid.NewString(), SourceDigest: "next"}
	expected := ""
	if before != nil {
		expected = before.Token
		if before.Evidence != nil {
			intent.PreviousUID, intent.NextUID = before.Evidence.UID, before.Evidence.UID
			intent.ExpectedResourceVersion = before.Evidence.ResourceVersion
			intent.CreationTimestamp = before.CreationTimestamp
		}
	}
	next, err := datastore.PlanTranslationTargetWrite(before, target, intent, expected)
	if err != nil {
		return permission, nil, err
	}
	next, err = native.prepareTranslationTargetPending(ctx, next, expected)
	if err != nil {
		return permission, nil, err
	}
	raw, err := json.Marshal(next.Intent)
	if err != nil {
		return permission, nil, err
	}
	key, err := datastore.TranslationTargetFenceID(target)
	if err != nil {
		return permission, nil, err
	}
	token, encoded := next.Token, string(raw)
	return permission, func() (bool, error) {
		if before == nil {
			return native.translationIndexCAS(ctx,
				"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence,write_intent) VALUES (?,?,?,?,?,?,'UPDATING','null',?) IF NOT EXISTS",
				mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, token, encoded)
		}
		return native.translationIndexCAS(ctx,
			"UPDATE translation_target_fences_by_name SET fence_token=?,phase='UPDATING',write_intent=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF phase='STABLE' AND fence_token=?",
			token, encoded, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, expected)
	}, nil
}

func ReadProductVariantSourceForTest(ctx context.Context, store datastore.Datastore, namespace string, created time.Time, uid string) (*datastore.ProductVariant, error) {
	row, err := store.(*scyllaDatastore).readProductVariantSource(ctx, namespace, created, uid)
	if err != nil {
		return nil, err
	}

	return row.source()
}

func ReleaseProductVariantUIDReservationForTest(ctx context.Context, store datastore.Datastore, before ProjectionRecord) error {
	return store.(*scyllaDatastore).releaseUID(ctx, "product_variants_by_uid", before.Namespace, mustParseUUID(before.UID), before.CreationTimestamp)
}

func RepairProductVariantUIDReservationForTest(ctx context.Context, store datastore.Datastore, after ProjectionRecord) error {
	return store.(*scyllaDatastore).reserveUID(ctx, "ProductVariant", "product_variants_by_uid", after.Namespace, mustParseUUID(after.UID), after.CreationTimestamp)
}

func ReadGenericProjectionSnapshotForTest(ctx context.Context, store datastore.Datastore) (ProjectionSnapshot, error) {
	repair := scyllaProjectionRepairStore{session: store.(*scyllaDatastore).session}
	return repair.Snapshot(ctx)
}

func CompleteNamespaceCatalogRepairForTest(ctx context.Context, store datastore.Datastore, fence NamespaceRepositoryFenceRepair) error {
	repair := scyllaProjectionRepairStore{session: store.(*scyllaDatastore).session}
	return repair.CompleteRepositoryRepairs(ctx, []NamespaceRepositoryFenceRepair{fence})
}

func RepairProductVariantUIDProjectionForTest(ctx context.Context, store datastore.Datastore, before ProjectionRecord, after *ProjectionRecord) (bool, error) {
	repair := scyllaProjectionRepairStore{session: store.(*scyllaDatastore).session}
	if after == nil {
		return repair.deleteProjection(ctx, before)
	}
	return repair.updateProjection(ctx, before, *after)
}

func ReadProductVariantSourceForIdentityForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity) (*datastore.ProductVariant, error) {
	return store.(*scyllaDatastore).readProductVariantSourceForIdentity(ctx, identity)
}

func SnapshotProductVariantSourceDiscoveryClearForTest(ctx context.Context, store datastore.Datastore, namespace string, created time.Time, uid string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	var row productVariantSourceRow
	err := native.session.Query(`SELECT * FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`, nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(namespace, created, mustParseUUID(uid)).GetRelease(&row)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		err := native.compareProductVariantSourceDiscovery(ctx, &row, productVariantSourceDiscovery{}, "repair-variant-projection-retired", nil)
		return err == nil, err
	}, nil
}

func SnapshotProductVariantInitialSourceForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, owner ProductVariantClaimOwnerForTest) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.prepareProductVariantInitialSource(ctx, candidate, owner)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantInitialSource(ctx, row)
	}, nil
}

func SnapshotProductVariantInitialSourceWithTranslationForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, owner ProductVariantClaimOwnerForTest) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	frame, err := native.prepareProductVariantInitialSource(ctx, candidate, owner)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantInitialSourceWithTranslation(ctx, frame)
	}, nil
}

func SnapshotProductVariantNamespaceInitialSourceForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation, candidate *datastore.ProductVariant) (func() (bool, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceInitialSource(ctx, operation, candidate)
}

func SealProductVariantInitialSourceForTest(ctx context.Context, store datastore.Datastore, namespace, namespaceUID, name string, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).sealProductVariantInitialSource(ctx, namespace, namespaceUID, name, owner)
}

func SnapshotProductVariantParentReadForTest(ctx context.Context, store datastore.Datastore, request datastore.ProductVariantParentReadRequest) (func() (datastore.ProductVariantParentReadResult, error), error) {
	native := store.(*scyllaDatastore)
	frame, err := native.readProductVariantParentReadFrame(ctx, request)
	if err != nil {
		return nil, err
	}
	return func() (datastore.ProductVariantParentReadResult, error) {
		return native.verifyProductVariantParentReadFrame(ctx, request, frame)
	}, nil
}

func SnapshotProductVariantParentPageReadForTest(ctx context.Context, store datastore.Datastore, requests []datastore.ProductVariantParentReadRequest) (func() ([]datastore.ProductVariantParentReadResult, error), error) {
	native := store.(*scyllaDatastore)
	frame, err := native.prepareProductVariantParentPageRead(ctx, requests)
	if err != nil {
		return nil, err
	}
	return func() ([]datastore.ProductVariantParentReadResult, error) {
		return native.verifyProductVariantParentPageRead(ctx, requests, frame)
	}, nil
}

func ReadProductVariantSourceByClaimForTest(ctx context.Context, store datastore.Datastore, namespace, namespaceUID, value string, sku bool) (*datastore.ProductVariant, error) {
	return store.(*scyllaDatastore).readProductVariantSourceByClaim(ctx, namespace, namespaceUID, value, sku)
}

func ReserveProductVariantSourceForTest(ctx context.Context, store datastore.Datastore, namespace string, created time.Time, uid string, intent datastore.ProductVariantMutationIntent) (*datastore.ProductVariant, error) {
	return store.(*scyllaDatastore).reserveProductVariantSource(ctx, namespace, created, uid, intent)
}

func SnapshotProductVariantNamespaceSourceReservationForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantMutationIntent) (func() (*datastore.ProductVariant, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceSourceReservation(ctx, operation, intent)
}

func SnapshotProductVariantNamespaceRelationReservationForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantRelationIntent) (func() (*datastore.ProductVariantRelationHead, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceRelationReservation(ctx, operation, intent)
}

func CloseProductVariantSourceForTest(ctx context.Context, store datastore.Datastore, namespace string, created time.Time, uid string, identity datastore.ProductVariantIdentity, expectedVersion, fence string, committed bool) error {
	return store.(*scyllaDatastore).closeProductVariantSource(ctx, namespace, created, uid, identity, expectedVersion, fence, committed)
}

func SnapshotProductVariantSourcePublicationForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, expectedVersion, fence string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantSourcePublication(ctx, row, candidate, expectedVersion, fence)
	}, nil
}

func SnapshotProductVariantSourcePublicationWithTranslationForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, expectedVersion, fence string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantSourcePublicationWithTranslation(ctx, row, candidate, expectedVersion, fence)
	}, nil
}

func SnapshotProductVariantSourceFirstCombinationForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, expectedVersion, fence string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantSourceFirstCombination(ctx, row, candidate, expectedVersion, fence)
	}, nil
}

func SnapshotProductVariantSourceFirstSKUForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, expectedVersion, fence string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if err != nil {
		return nil, err
	}

	return func() (bool, error) {
		return native.compareProductVariantSourceFirstSKU(ctx, row, candidate, expectedVersion, fence)
	}, nil
}

func SnapshotProductVariantSourceReplacementCombinationForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, expectedVersion, fence string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantSourceCombination(ctx, row, candidate, expectedVersion, fence, true)
	}, nil
}

func SnapshotProductVariantParentStatusNoopForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch, capture bool) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	if !capture {
		return func() (bool, error) {
			return native.productVariantParentStatusNoop(ctx, identity, patch)
		}, nil
	}
	frame, request, err := native.prepareProductVariantParentStatusNoop(ctx, identity, patch)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		if frame == nil {
			return false, nil
		}
		result, err := native.verifyProductVariantParentReadFrame(ctx, request, frame)
		return err == nil && result.Current && !result.Terminating, err
	}, nil
}

func SettleUnattachedProductVariantSKUForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	return store.(*scyllaDatastore).settleUnattachedProductVariantSKU(ctx, identity, operationID)
}

func SettleUnattachedProductVariantTerminationForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	return store.(*scyllaDatastore).settleUnattachedProductVariantTermination(ctx, identity, operationID)
}

func SettleUnattachedProductVariantStatusForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	return store.(*scyllaDatastore).settleUnattachedProductVariantStatus(ctx, identity, operationID)
}

func SettleUnattachedProductVariantUpdateForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	return store.(*scyllaDatastore).settleUnattachedProductVariantUpdate(ctx, identity, operationID)
}

func SnapshotProductVariantSourceClosureForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, pinFinalizers bool) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return nil, err
	}
	next, err := row.source()
	if err != nil {
		return nil, err
	}
	if err := datastore.CloseProductVariantMutation(next, identity, next.ResourceVersion, next.WriteFence, uuid.NewString(), true); err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantSourceClosure(ctx, row, next, pinFinalizers)
	}, nil
}

func ReconcileFencedProductVariantSKUClaimForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).reconcileFencedProductVariantSKUClaim(ctx, namespaceUID, value, owner)
}

func SnapshotProductVariantSourceAttachmentForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, parent *datastore.Product, expectedVersion, fence string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantSourceAttachment(ctx, row, candidate, parent, expectedVersion, fence)
	}, nil
}

func SnapshotProductVariantSourceCombinationAttachmentForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, expectedVersion, fence string) (func() (bool, error), error) {
	return SnapshotProductVariantSourceOptionAttachmentForTest(ctx, store, candidate, expectedVersion, fence, true)
}

func SnapshotProductVariantSourceOptionAttachmentForTest(ctx context.Context, store datastore.Datastore, candidate *datastore.ProductVariant, expectedVersion, fence string, withCombination bool) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return native.compareProductVariantSourceOptionAttachment(ctx, row, candidate, expectedVersion, fence, withCombination)
	}, nil
}

func SnapshotProductVariantSourceRetirementForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, expectedVersion, fence string, guardTranslation bool) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		if guardTranslation {
			return native.compareProductVariantSourceRetirementWithTranslation(ctx, row, identity, expectedVersion, fence)
		}
		return native.compareProductVariantSourceRetirement(ctx, row, identity, expectedVersion, fence)
	}, nil
}

func SnapshotProductVariantSourceTerminationForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, expectedVersion, fence string, at time.Time, guardTranslation bool) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		if guardTranslation {
			return native.compareProductVariantSourceTerminationWithTranslation(ctx, row, identity, expectedVersion, fence, at)
		}
		return native.compareProductVariantSourceTermination(ctx, row, identity, expectedVersion, fence, at)
	}, nil
}

func SnapshotProductVariantSourceStatusForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch, fence string, guardTranslation bool) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		if guardTranslation {
			return native.compareProductVariantSourceStatusWithTranslation(ctx, row, identity, patch, fence)
		}
		return native.compareProductVariantSourceStatus(ctx, row, identity, patch, fence)
	}, nil
}

func PublishProductVariantUIDRetirementForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, expectedVersion string) error {
	return store.(*scyllaDatastore).publishProductVariantUIDRetirement(ctx, identity, expectedVersion)
}

func SeedProductVariantRepositoryMembershipForTest(ctx context.Context, store datastore.Datastore, source *datastore.ProductVariant) (int8, error) {
	record := &ProjectionRecord{Kind: "ProductVariant", RepositoryID: source.RepositoryID,
		UID: source.UID, Namespace: source.Namespace, Name: source.Name, CreationTimestamp: source.CreationTimestamp,
		Shard: categoryProductShard(source.UID)}
	return record.Shard, store.(*scyllaDatastore).writeCatalogRepositoryIndex(ctx, record)
}

func ProductVariantRepositoryMembershipShardForTest(uid string) int8 {
	return categoryProductShard(uid)
}

func SnapshotProductVariantSourceReservationForTest(ctx context.Context, store datastore.Datastore, namespace string, created time.Time, uid string, intent datastore.ProductVariantMutationIntent) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSource(ctx, namespace, created, uid)
	if err != nil {
		return nil, err
	}
	next, err := row.source()
	if err != nil {
		return nil, err
	}
	if err := datastore.ReserveProductVariantMutation(next, intent, uuid.NewString()); err != nil {
		return nil, err
	}
	bucket := variantPendingBucket(row.NamespaceUID, row.UID)
	return func() (bool, error) {
		return native.compareProductVariantSourceToken(ctx, row, next, &bucket)
	}, nil
}

func SnapshotProductVariantUnstartedSourceClosureForTest(ctx context.Context, store datastore.Datastore, closure datastore.ProductVariantUnstartedMutationClosure) (func() (bool, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantUnstartedSourceClosure(ctx, closure)
}
