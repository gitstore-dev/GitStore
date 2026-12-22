// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func ListProductRegistryNamespaceForTest(
	ctx context.Context, backend datastore.Datastore, namespace string, page datastore.PageParams,
) (*datastore.PageResult[datastore.Product], error) {
	page, err := page.BoundedProductPage()
	if err != nil {
		return nil, err
	}
	return backend.(*scyllaDatastore).listProductsByNamespaceUID(ctx, namespace, page)
}

func CheckPrivateProductRegistryListingSnapshotForTest(
	ctx context.Context, backend datastore.Datastore, namespace *datastore.Namespace,
) error {
	s := backend.(*scyllaDatastore)
	uid, err := gocql.ParseUUID(namespace.UID)
	if err != nil {
		return err
	}
	snapshot, err := s.productRegistryNamespaceListingSnapshot(ctx, namespace.Name, uid)
	if err == nil {
		return nil
	}
	imported, importErr := s.readProductRegistryEntry(ctx, productRegistryImportKey)
	barrier, barrierErr := s.readProductRegistryEntry(ctx, productRegistrySourceBarrierKey)
	parent, parentErr := s.GetNamespace(ctx, namespace.UID)
	return fmt.Errorf("private registry=%+v import-revision=%d barrier-revision=%d birth=%d parent=(%+v,%v) import=(%s,%v) barrier=(%s,%v): %w",
		snapshot.registry, snapshot.importRevision, snapshot.barrierRevision, snapshot.namespaceBirth, parent, parentErr,
		imported.Payload, importErr, barrier.Payload, barrierErr, err)
}

// Seed an already-admitted delete from its actual live preimage. Only the public
// admission check is bypassed; publication, claims, sinks and target CAS are real.
func SeedCommittedPrivateProductDeleteForTest(
	ctx context.Context, backend datastore.Datastore, product *datastore.Product,
) (string, error) {
	s := backend.(*scyllaDatastore)
	namespace, err := gocql.ParseUUID(product.NamespaceUID)
	if err != nil {
		return "", err
	}
	uid, err := gocql.ParseUUID(product.UID)
	if err != nil {
		return "", err
	}
	row, err := s.readProductCanonicalRow(ctx, product.Namespace, namespace, product.CreationTimestamp, uid)
	if err != nil {
		return "", err
	}
	if row.ResourceVersion != product.ResourceVersion || row.MutationOperationID != "" || row.TranslationRetired != nil {
		return "", datastore.ErrConflict
	}
	row.FenceGeneration, row.NamespaceState, row.LifecycleOperationID = 0, "", ""
	generation, err := s.requireActiveProductNamespaceShard(ctx, namespace, row.Shard)
	if err != nil {
		return "", err
	}
	name, uidClaim, err := s.readProductClaims(ctx, row)
	if err != nil {
		return "", err
	}
	nameGeneration, err := nextProductClaimGeneration(name, row, false, true)
	if err != nil {
		return "", err
	}
	uidGeneration, err := nextProductClaimGeneration(uidClaim, row, false, false)
	if err != nil {
		return "", err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
	if err != nil {
		return "", err
	}
	parent, err := planProductMutationParentClock(clock)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(productMutationPayload{
		Previous: row, AuthorityGrant: &generation, ParentClock: parent,
		NameClaimBefore: &name, UIDClaimBefore: &uidClaim,
	})
	if err != nil {
		return "", err
	}
	id, err := gocql.RandomUUID()
	if err != nil {
		return "", err
	}
	intent := productMutationIntent{
		QueueShard: row.Shard, ProductShard: row.Shard, OperationID: id.String(),
		NamespaceUID: namespace, ProductUID: uid, CreationTimestamp: row.CreationTimestamp,
		Operation: "delete", ExpectedResourceVersion: row.ResourceVersion,
		NameClaimGeneration: nameGeneration, UIDClaimGeneration: uidGeneration,
		Phase: "PREPARED", NextAttemptAt: time.Now().UTC(), Payload: string(raw),
	}
	applied, err := s.insertProductMutationIntentCovered(ctx, intent)
	if err != nil || !applied {
		return "", errors.Join(datastore.ErrConflict, err)
	}
	if err := s.acquireProductIntentClaims(ctx, intent, row, name, uidClaim); err != nil {
		return "", err
	}
	for _, prepare := range []func() error{
		func() error { return prepareProductNameFence(ctx, scyllaProductNameFenceStore{s}, intent, row) },
		func() error { return prepareProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, intent, row) },
		func() error {
			return prepareProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row)
		},
		func() error { return s.prepareProductListingFence(ctx, intent, row) },
		func() error {
			return s.prepareProductDependentFences(ctx, intent, productMutationPayload{Previous: row})
		},
		func() error {
			return s.prepareProductTranslationRetirementFences(productIntentContext(ctx, intent), intent)
		},
	} {
		if err := prepare(); err != nil {
			return "", err
		}
	}
	ctx = productIntentContext(ctx, intent)
	row.MutationOperationID = intent.OperationID
	if err := s.reserveProductAuthorityFence(ctx, row, intent.OperationID); err != nil {
		return "", err
	}
	if err := s.markProductMutationPending(ctx, row, intent.OperationID); err != nil {
		return "", err
	}
	mutation, err := productRetirementClockMutation(intent, row)
	if err != nil {
		return "", err
	}
	_, err = s.executeTranslationTargetCAS(ctx, mutation, func() (bool, error) {
		if err := commitProductRegistryMutation(ctx, scyllaProductRegistryAuthorityStore{s}, intent, nil); err != nil {
			return false, err
		}
		if err := s.deleteProductNamespaceUIDAuthority(ctx, row, namespace, row.ResourceVersion); err != nil {
			return true, err
		}
		return true, s.retireTranslationTargetAuthoritative(ctx, "Product", row.Namespace, row.CreationTimestamp,
			row.UID.String(), row.ResourceVersion, nil)
	})
	return intent.OperationID, err
}
