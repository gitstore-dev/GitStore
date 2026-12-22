// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"encoding/json"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func RecoverProductVariantParentMaintenanceForTest(ctx context.Context, store datastore.Datastore) error {
	return store.(*scyllaDatastore).recoverProductVariantParentMaintenanceTurn(ctx)
}

func CompareProductVariantRelationHeadForTest(ctx context.Context, store datastore.Datastore, previous, next *datastore.ProductVariantRelationHead) error {
	return store.(*scyllaDatastore).compareProductVariantRelationHead(ctx, previous, next)
}

func ReadProductVariantRelationHeadForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey) (*datastore.ProductVariantRelationHead, error) {
	head, _, err := store.(*scyllaDatastore).readProductVariantRelationHead(ctx, key)
	return head, err
}

func RecoverUnstartedProductParentIntentForTest(
	ctx context.Context,
	store datastore.Datastore,
	previous, next *datastore.Product,
	frozen *datastore.ProductVariantRelationHead,
) error {
	native := store.(*scyllaDatastore)
	namespaceUID, err := gocql.ParseUUID(previous.NamespaceUID)
	if err != nil {
		return err
	}
	productUID, err := gocql.ParseUUID(previous.UID)
	if err != nil {
		return err
	}
	operationID, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(productMutationPayload{
		Previous: toProductRow(previous), Next: toProductRow(next), ParentRelation: frozen,
	})
	if err != nil {
		return err
	}
	intent := productMutationIntent{
		QueueShard: productNamespaceShard(previous.UID), ProductShard: productNamespaceShard(previous.UID),
		OperationID: operationID.String(), NamespaceUID: namespaceUID, ProductUID: productUID,
		CreationTimestamp: previous.CreationTimestamp, Operation: "update-status",
		ExpectedResourceVersion: previous.ResourceVersion, TargetResourceVersion: next.ResourceVersion,
		Payload: string(payload),
	}
	ensureLease := func() error { return ctx.Err() }
	if err := native.fenceProductParentRelation(ctx, intent, frozen, ensureLease); err != nil {
		return err
	}
	return native.recoverProductParentRelation(ctx, intent, frozen, false, ensureLease)
}

func PrepareProductVariantParentStatusForTest(ctx context.Context, store datastore.Datastore, previous, candidate *datastore.Product) error {
	_, err := store.(*scyllaDatastore).prepareProductVariantParentStatus(ctx, previous, candidate)
	return err
}

func UpdateProductParentStatusWithIntentForTest(ctx context.Context, store datastore.Datastore, namespace, name string, patch datastore.ProductStatusPatch) (*datastore.Product, error) {
	native := store.(*scyllaDatastore)
	product, err := native.GetProductByName(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	head, err := native.productVariantParentHead(ctx, namespace, product.UID, product.NamespaceUID)
	if err != nil {
		return nil, err
	}
	if head == nil {
		return nil, datastore.ErrNotFound
	}
	return native.updateProductStatus(ctx, product, patch, head)
}

func DeleteProductParentWithIntentForTest(ctx context.Context, store datastore.Datastore, uid string) error {
	native := store.(*scyllaDatastore)
	product, err := native.GetProduct(ctx, uid)
	if err != nil {
		return err
	}
	return native.deleteProductFencedWithParent(ctx, product, product.ResourceVersion, true)
}

func UpdateProductParentWithIntentForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product, expected string) error {
	return store.(*scyllaDatastore).updateProductWithParent(ctx, product, expected, true)
}

func BindProductVariantRelationSourceForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) error {
	return store.(*scyllaDatastore).bindProductVariantRelationSource(ctx, key, epoch, operationID)
}

func FinishProductVariantRelationSourceForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey, epoch uint64, operationID string, committed bool) error {
	return store.(*scyllaDatastore).finishProductVariantRelationSource(ctx, key, epoch, operationID, committed)
}

func PendingProductVariantRelationShardForTest(key datastore.ProductVariantRelationKey) int {
	return pendingProductVariantRelationShard(key)
}

func SettleBoundProductVariantRelationForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) (bool, error) {
	return store.(*scyllaDatastore).settleBoundProductVariantRelation(ctx, key, epoch, operationID)
}

func ReadProductVariantRelationParentOptionsForTest(ctx context.Context, store datastore.Datastore, namespace, name string, key datastore.ProductVariantRelationKey, expectedVersion string) (*productVariantParentOptionSnapshot, error) {
	return store.(*scyllaDatastore).readProductVariantRelationParentOptions(ctx, namespace, name, key, expectedVersion)
}

func ReadProductVariantRelationParentForTest(ctx context.Context, store datastore.Datastore, namespace, name string, key datastore.ProductVariantRelationKey, expectedVersion string, allowTerminating bool) (*datastore.Product, error) {
	return store.(*scyllaDatastore).readProductVariantRelationParent(ctx, namespace, name, key, expectedVersion, allowTerminating)
}

func ReadProductVariantProjectionHeadParentForTest(ctx context.Context, store datastore.Datastore, head *datastore.ProductVariantRelationHead) (*datastore.Product, string, error) {
	return store.(*scyllaDatastore).readProductVariantProjectionHeadParent(ctx, head)
}

func CheckProductVariantProjectionHeadParentForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey) (*productVariantProjectionParent, string, error) {
	native := store.(*scyllaDatastore)
	claim := productVariantClaimProjectionKey{NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID}
	digest, outcome, err := native.checkProductVariantClaimProjectionEntry(ctx, 11, claim)
	if err != nil || outcome != "ENTRY_MATCH" {
		return nil, outcome, err
	}
	return native.checkProductVariantProjectionHeadParent(ctx, 11, claim, digest)
}

func RecoverProductVariantRelationForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) (bool, error) {
	return store.(*scyllaDatastore).recoverProductVariantRelation(ctx, key, epoch, operationID)
}

func SnapshotUnboundProductVariantReservationForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	row, next, err := native.prepareUnboundProductVariantRelation(ctx, key, epoch, operationID)
	if err != nil {
		return nil, err
	}

	if next == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	bucket := variantPendingBucket(row.NamespaceUID, row.UID)
	return func() (bool, error) {
		return native.compareProductVariantSourceToken(ctx, row, next, &bucket)
	}, nil
}

func SnapshotProductVariantParentStatusForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey, patch datastore.ProductStatusPatch) (func() (bool, error), error) {
	native := store.(*scyllaDatastore)
	head, _, err := native.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, err
	}
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return nil, err
	}
	source, err := native.getProductByKey(ctx, intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID))
	if err != nil {
		return nil, err
	}
	if err := datastore.ApplyProductStatusPatch(source, patch); err != nil {
		return nil, err
	}
	digest, err := productVariantParentStatusDigest(source)
	if err != nil || digest != intent.NextDigest {
		return nil, datastore.ErrRepairRequired
	}
	return func() (bool, error) {
		return native.publishProductVariantParentStatus(ctx, intent, source)
	}, nil
}

func SnapshotProductVariantParentOwnerReferencesForTest(ctx context.Context, store datastore.Datastore, uid string) (func() error, error) {
	native := store.(*scyllaDatastore)
	source, err := native.GetProduct(ctx, uid)
	if err != nil {
		return nil, err
	}
	return func() error {
		return native.advanceProductVariantParentOwnerReferences(ctx, source)
	}, nil
}

func RecoverProductVariantParentMutationForTest(ctx context.Context, store datastore.Datastore, head *datastore.ProductVariantRelationHead) (bool, error) {
	return store.(*scyllaDatastore).recoverProductVariantParentMutation(ctx, head)
}

func CleanupRetiredTranslationTargetForTest(ctx context.Context, store datastore.Datastore, row AuthoritativeResource) error {
	native := store.(*scyllaDatastore)
	repair := scyllaProjectionRepairStore{session: native.session, keyspace: native.keyspace}
	return repair.CleanupRetiredTargetRows(ctx, []AuthoritativeResource{row})
}

func PrepareUncheckedProductVariantParentUpdateForTest(ctx context.Context, store datastore.Datastore, previous, candidate *datastore.Product) (*datastore.ProductVariantRelationHead, error) {
	return store.(*scyllaDatastore).prepareProductVariantParentMutation(ctx, previous, candidate, productVariantRelationParentUpdate)
}

func SnapshotProductVariantParentUpdateForTest(ctx context.Context, store datastore.Datastore, head *datastore.ProductVariantRelationHead, candidate *datastore.Product) (func() (bool, error), error) {
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return store.(*scyllaDatastore).publishProductVariantParentUpdate(ctx, intent, candidate)
	}, nil
}

func SnapshotProductVariantParentTerminationForTest(ctx context.Context, store datastore.Datastore, head *datastore.ProductVariantRelationHead, candidate *datastore.Product) (func() (bool, error), error) {
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return store.(*scyllaDatastore).publishProductVariantParentTermination(ctx, intent, candidate)
	}, nil
}

func FinishProductVariantParentRemovalForTest(ctx context.Context, store datastore.Datastore, head *datastore.ProductVariantRelationHead) (bool, error) {
	return store.(*scyllaDatastore).finishProductVariantParentRemoval(ctx, head)
}

func SnapshotProductVariantParentRemovalForTest(ctx context.Context, store datastore.Datastore, head *datastore.ProductVariantRelationHead) (func() (bool, error), error) {
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		return store.(*scyllaDatastore).publishProductVariantParentRemoval(ctx, intent)
	}, nil
}
