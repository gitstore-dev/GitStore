// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// A settled peer is a durable receipt for the same delete. Settlement writes
// both receipts atomically, after dependent sinks have retired.
func productRegistrySettledDeletePeer(ctx context.Context, store productRegistryAuthorityStore,
	kind string, claim productRegistryImportedClaim,
) (productRegistryChange, bool, error) {
	var key productRegistryKey
	var err error
	switch kind {
	case productRegistryName:
		key, err = productRegistryUIDKey(claim.UID)
	case productRegistryUID:
		key, err = productRegistryNameKey(claim.NamespaceUID, claim.Name)
	default:
		return productRegistryChange{}, false, datastore.ErrRepairRequired
	}
	if err != nil {
		return productRegistryChange{}, false, datastore.ErrRepairRequired
	}
	peer, err := productRegistryReadOptional(ctx, store, key)
	if err != nil {
		return productRegistryChange{}, false, err
	}
	if peer.Version == 0 {
		return productRegistryChange{}, false, nil
	}
	receipt, err := productRegistryDecodeClaim(peer)
	if err != nil {
		return productRegistryChange{}, false, err
	}
	if !peer.Tombstone || !receipt.DeleteSettled ||
		receipt.NamespaceUID != claim.NamespaceUID || receipt.UID != claim.UID ||
		receipt.Name != claim.Name || receipt.Operation != claim.Operation ||
		!scyllaTimestampEqual(receipt.CreationTimestamp, claim.CreationTimestamp) {
		return productRegistryChange{}, false, nil
	}
	change, err := productRegistryNextChange(peer, receipt, true)
	if err != nil {
		return productRegistryChange{}, false, err
	}
	return change, true, nil
}

func productRegistryRestoreSettledClaim(ctx context.Context, store productRegistryAuthorityStore,
	entry productRegistryEntry,
) ([]byte, []productRegistryChange, error) {
	if !entry.Tombstone || (entry.Key.Kind != productRegistryName && entry.Key.Kind != productRegistryUID) {
		return entry.Payload, nil, nil
	}
	claim, err := productRegistryDecodeClaim(entry)
	if err != nil {
		return nil, nil, err
	}
	if claim.DeleteSettled {
		return entry.Payload, nil, nil
	}
	peer, found, err := productRegistrySettledDeletePeer(ctx, store, entry.Key.Kind, claim)
	if err != nil || !found {
		return entry.Payload, nil, err
	}
	claim.DeleteSettled = true
	change, err := productRegistryNextChange(entry, claim, true)
	if err != nil {
		return nil, nil, err
	}
	return change.Entry.Payload, []productRegistryChange{peer}, nil
}

type productRegistryDeleteSettlementStore interface {
	productRegistryAuthorityStore
	writeAbortSettlement(context.Context, productRegistryFence, []productRegistryChange) error
}

// The caller must have retired all dependent sinks and released both intent
// claims. The registry tombstones make the evidence atomic with name reuse.
func settleProductRegistryDelete(ctx context.Context, store productRegistryDeleteSettlementStore, intent productMutationIntent, row *productRow) error {
	if store == nil || intent.Operation != "delete" || row == nil ||
		intent.ProductUID != row.UID || intent.NamespaceUID != row.NamespaceUID ||
		!scyllaTimestampEqual(intent.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	fence, err := store.fence(ctx)
	if err != nil {
		return err
	}
	uidKey, err := productRegistryUIDKey(row.UID)
	if err != nil {
		return err
	}
	uid, err := productRegistryReadOptional(ctx, store, uidKey)
	if err != nil {
		return err
	}
	uidClaim, err := productRegistryDecodeClaim(uid)
	if err != nil {
		return err
	}
	matches := func(claim productRegistryImportedClaim) bool {
		return claim.State == "RELEASED" && claim.Operation == intent.OperationID &&
			claim.NamespaceUID == row.NamespaceUID && claim.UID == row.UID && claim.Name == row.Name &&
			scyllaTimestampEqual(claim.CreationTimestamp, row.CreationTimestamp)
	}
	if !uid.Tombstone || !matches(uidClaim) {
		return datastore.ErrConflict
	}
	if uidClaim.DeleteSettled {
		return nil
	}
	nameKey, err := productRegistryNameKey(row.NamespaceUID, row.Name)
	if err != nil {
		return err
	}
	name, err := productRegistryReadOptional(ctx, store, nameKey)
	if err != nil {
		return err
	}
	nameClaim, err := productRegistryDecodeClaim(name)
	if err != nil {
		return err
	}
	if !name.Tombstone || !matches(nameClaim) {
		return datastore.ErrConflict
	}
	// A settled name is itself a receipt for this delete; retain and fence it
	// while restoring an unsettled UID before the intent can be drained.
	nameClaim.DeleteSettled, uidClaim.DeleteSettled = true, true
	nameChange, err := productRegistryNextChange(name, nameClaim, true)
	if err != nil {
		return err
	}
	uidChange, err := productRegistryNextChange(uid, uidClaim, true)
	if err != nil {
		return err
	}
	return store.writeAbortSettlement(ctx, fence, []productRegistryChange{nameChange, uidChange})
}
