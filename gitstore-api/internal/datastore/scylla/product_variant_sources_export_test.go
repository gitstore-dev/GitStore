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
	"github.com/scylladb/gocqlx/v3"
)

func CheckProductVariantProjectionSchemasForTest(ctx context.Context, session *gocql.Session, keyspace string) error {
	store := &scyllaDatastore{session: gocqlx.NewSession(session), keyspace: keyspace}
	_, err := store.readProductVariantProjectionSchemas(ctx)
	return err
}

func ProductVariantProjectionViewStatementsForTest() (map[string]string, error) {
	statements := make(map[string]string, len(productVariantProjectionViews))
	for _, view := range productVariantProjectionViews {
		statement, err := productVariantProjectionViewStatement(view.view)
		if err != nil {
			return nil, err
		}
		statements[view.view] = statement
	}
	return statements, nil
}

func RestoreProductVariantProjectionViewForTest(ctx context.Context, session *gocql.Session, keyspace, view string) error {
	store := &scyllaDatastore{
		session: gocqlx.NewSession(session), keyspace: keyspace, mutations: newMutationExecutor(nil),
	}
	_, err := store.readProductVariantProjectionSchemas(ctx)
	var missing *productVariantProjectionMissingView
	if !errors.As(err, &missing) {
		if err != nil {
			return err
		}
		return errors.New("expected a missing ProductVariant view")
	}
	if missing.View != view {
		return errors.New("expected the requested ProductVariant view to be missing")
	}
	prior, err := store.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	cursor := "view-contract:" + view
	if err := store.advanceTranslationTargetMaintenanceCursor(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, prior, cursor); err != nil {
		return err
	}
	generation := &productVariantProjectionControl{Schemas: []productVariantProjectionSchema{{
		Base: missing.Base, View: missing.View, BaseID: missing.BaseID,
	}}}
	return store.restoreProductVariantProjectionView(ctx, &cursor, generation, missing)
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
		return native.upsertOwnerReferenceDependent(ctx, row, false)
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

func SnapshotProductVariantNamespaceSourceReservationForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantMutationIntent) (func() (*datastore.ProductVariant, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceSourceReservation(ctx, operation, intent)
}

func SnapshotProductVariantNamespaceRelationReservationForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantRelationIntent) (func() (*datastore.ProductVariantRelationHead, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceRelationReservation(ctx, operation, intent)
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

// RepairProductVariantSourceDiscoveryForTest rewrites the five discovery buckets
// to their expected values through the production guarded CAS, as automatic
// repair does after a bucket toggle. It never touches a view.
func RepairProductVariantSourceDiscoveryForTest(ctx context.Context, store datastore.Datastore, namespace string, created time.Time, uid string) error {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSourceAuthority(ctx, namespace, created, uid)
	if err != nil {
		return err
	}
	source, err := row.source()
	if err != nil {
		return err
	}
	parentUID, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return err
	}
	return native.repairProductVariantProjectionLive(ctx, row, source,
		productVariantExpectedSourceDiscovery(row, source.ProductRefName, parentUID), func() error { return nil })
}

// CheckProductVariantProjectionEntriesForTest runs the forward source check and
// every reverse view check for one variant, returning each outcome by view.
func CheckProductVariantProjectionEntriesForTest(ctx context.Context, store datastore.Datastore, namespace string, created time.Time, uid string) (map[string]string, error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSourceAuthority(ctx, namespace, created, uid)
	if err != nil {
		return nil, err
	}
	outcomes := map[string]string{}
	_, outcomes["forward"], err = native.qualifyProductVariantProjectionSource(ctx, nil,
		productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: created, UID: uid}, false)
	if err != nil {
		return nil, err
	}
	buckets := map[string]*string{
		"namespace_bucket": row.NamespaceBucket, "global_bucket": row.GlobalBucket,
		"parent_name_bucket": row.ParentNameBucket, "parent_uid_bucket": row.ParentUIDBucket,
	}
	for _, view := range productVariantProjectionViews {
		column := productVariantProjectionReverseColumn(view.view)
		if column == "" || column == "pending_bucket" || buckets[column] == nil {
			continue
		}
		_, outcomes[view.view], err = native.checkProductVariantProjectionReverseEntry(ctx, nil, view.view,
			productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: created, UID: uid, Bucket: *buckets[column]})
		if err != nil {
			return nil, err
		}
	}
	return outcomes, nil
}

// CheckProductVariantProjectionReverseEntryForTest classifies one view entry
// against authority, as the reverse scan does.
func CheckProductVariantProjectionReverseEntryForTest(ctx context.Context, store datastore.Datastore, view, namespace string, created time.Time, uid, bucket string) (string, error) {
	_, outcome, err := store.(*scyllaDatastore).checkProductVariantProjectionReverseEntry(ctx, nil, view,
		productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: created, UID: uid, Bucket: bucket})
	return outcome, err
}
