// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productRegistryMutationDecision struct {
	Committed bool
	Before    *productRow
	After     *productRow
}

type productRegistryMutationStore interface {
	productRegistryAuthorityStore
	productRegistryCreateDecisionStore
}

type productRegistryAbortSettlementStore interface {
	productRegistryMutationStore
	writeAbortSettlement(context.Context, productRegistryFence, []productRegistryChange) error
}

func commitProductRegistryMutation(
	ctx context.Context, store productRegistryMutationStore, intent productMutationIntent, row *productRow,
) error {
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Previous == nil {
		return datastore.ErrRepairRequired
	}
	var nextRow *productRow
	if intent.Operation != "delete" {
		nextRow, err = productRegistryMutationExpectedAfter(ctx, intent, payload)
		if err != nil || row == nil || row.MutationOperationID != intent.OperationID ||
			nextRow.MutationOperationID != intent.OperationID || !productRegistryCreateProjectionMatches(nextRow, row, intent.OperationID) {
			return datastore.ErrRepairRequired
		}
	} else if row != nil || payload.Next != nil {
		return datastore.ErrRepairRequired
	}
	fence, err := store.fence(ctx)
	if err != nil {
		return err
	}
	if validateProductRegistryFence(fence) != nil || fence.Phase != productRegistryActive {
		return datastore.ErrProjectionNotReady
	}
	event, err := productRegistryMutationChange(intent.OperationID, intent.Operation, nil, nil)
	if err != nil {
		return err
	}
	resolve := func() (bool, error) {
		entry, err := productRegistryReadOptional(ctx, store, event.Entry.Key)
		if err != nil || entry.Version == 0 {
			return false, err
		}
		decision, err := resolveProductRegistryMutation(ctx, store, intent, payload)
		if err != nil {
			return false, err
		}
		if !decision.Committed {
			return false, datastore.ErrConflict
		}
		return true, nil
	}
	if recorded, err := resolve(); err != nil || recorded {
		return err
	}
	key, err := productRegistryUIDKey(intent.ProductUID)
	if err != nil {
		return err
	}
	snapshot, err := readProductRegistrySnapshot(ctx, store, key)
	if err != nil {
		if recorded, checkErr := resolve(); checkErr != nil || recorded {
			return checkErr
		}
		return err
	}
	if !productRegistryMutationImageClean(&snapshot.image) ||
		!productRegistryCreateProjectionMatches(&snapshot.image.productRow, payload.Previous, intent.OperationID) {
		if recorded, checkErr := resolve(); checkErr != nil || recorded {
			return checkErr
		}
		return datastore.ErrConflict
	}
	var next *productRegistryImportedAuthority
	if nextRow != nil {
		image := snapshot.image
		image.productRow = *row
		next = &image
	}
	return mutateProductRegistryAuthority(ctx, store, intent.ProductUID, snapshot, next, intent.ExpectedResourceVersion, intent.OperationID, intent.Operation == "translation-backfill")
}

func productRegistryMutationExpectedAfter(ctx context.Context, intent productMutationIntent, payload productMutationPayload) (*productRow, error) {
	if payload.Previous == nil || payload.Next == nil ||
		(intent.Operation != "update" && intent.Operation != "update-status" && intent.Operation != "translation-backfill") {
		return nil, datastore.ErrRepairRequired
	}
	next := *payload.Next
	if intent.Operation == "translation-backfill" {
		if payload.TargetGrant != nil || payload.BirthGrant != nil ||
			validateProductTranslationBackfillGrant(ctx, payload.Previous, payload.Next, intent.OperationID, payload.BackfillGrant) != nil {
			return nil, datastore.ErrRepairRequired
		}
		return &next, nil
	}
	if payload.TargetGrant != nil {
		if err := validateProductTranslationTargetGrantPayload(ctx, intent, payload); err != nil {
			return nil, err
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(next.TranslationSourceIdentity), &source) != nil {
			return nil, datastore.ErrRepairRequired
		}
		source.WriteToken = payload.TargetGrant.Future.Token
		source.Invalidated = payload.TargetGrant.Intent.Invalidating
		raw, err := json.Marshal(source)
		if err != nil {
			return nil, err
		}
		next.TranslationSourceIdentity = string(raw)
	}
	return &next, nil
}

func productRegistryMutationImageClean(image *productRegistryImportedAuthority) bool {
	return image != nil && image.RetirementIdentity == nil && image.RetirementOperation == nil &&
		image.RetirementNameGeneration == nil && image.RetirementUIDGeneration == nil &&
		image.RetirementEpoch == nil && image.RetirementOwner == nil
}

func settleAbortedProductRegistryTarget(
	ctx context.Context, store productRegistryAbortSettlementStore, barrier productRegistrySourceBarrierStore, intent productMutationIntent,
	payload productMutationPayload, current *productRow, ensureLease func() error,
) error {
	if intent.Operation != "update" || payload.TargetGrant == nil || payload.Previous == nil || current == nil || ensureLease == nil ||
		validateProductTranslationTargetGrantPayload(ctx, intent, payload) != nil {
		return datastore.ErrRepairRequired
	}
	var before, canceled translationTargetSourceRecord
	if json.Unmarshal([]byte(payload.Previous.TranslationSourceIdentity), &before) != nil ||
		json.Unmarshal([]byte(current.TranslationSourceIdentity), &canceled) != nil ||
		!canceled.Canceled || canceled.MutationID != intent.OperationID ||
		(canceled.WriteToken != payload.TargetGrant.Future.Token && canceled.WriteToken != payload.TargetGrant.RevocationToken) {
		return datastore.ErrRepairRequired
	}
	before.WriteToken, before.Canceled, before.MutationID = canceled.WriteToken, true, intent.OperationID
	if !reflect.DeepEqual(before, canceled) {
		return datastore.ErrRepairRequired
	}
	decision, err := resolveProductRegistryMutation(ctx, store, intent, payload)
	if err != nil {
		return err
	}
	if decision.Committed {
		return datastore.ErrConflict
	}
	after := *payload.Previous
	after.TranslationSourceIdentity = current.TranslationSourceIdentity
	if !productRegistryCreateProjectionMatches(&after, current, intent.OperationID) {
		return datastore.ErrConflict
	}
	key, err := productRegistryUIDKey(intent.ProductUID)
	if err != nil {
		return err
	}
	snapshot, err := readProductRegistrySnapshotForSettlement(ctx, store, key, true)
	if err != nil {
		if barrier != nil && (errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired)) {
			return settleUnimportedProductRegistryTarget(ctx, store, barrier, intent, payload.Previous, &after, ensureLease)
		}
		return err
	}
	if !productRegistryMutationImageClean(&snapshot.image) {
		return datastore.ErrRepairRequired
	}
	if productRegistryCreateProjectionMatches(&snapshot.image.productRow, &after, intent.OperationID) {
		return nil
	}
	if !productRegistryCreateProjectionMatches(&snapshot.image.productRow, payload.Previous, intent.OperationID) {
		return datastore.ErrConflict
	}
	image := snapshot.image
	image.TranslationSourceIdentity = current.TranslationSourceIdentity
	changes := make([]productRegistryChange, 0, 3)
	for _, item := range []struct {
		entry productRegistryEntry
		value any
	}{{snapshot.authority, image}, {snapshot.name, snapshot.nameClaim}, {snapshot.uid, snapshot.uidClaim}} {
		change, err := productRegistryNextChange(item.entry, item.value, false)
		if err != nil {
			return err
		}
		changes = append(changes, change)
	}
	if err := ensureLease(); err != nil {
		return err
	}
	// Target-fence CAS chooses exactly one token for this frozen grant. The
	// registry fence and all three entry versions then fence delayed settlers
	// against cleanup transitions and later Product mutations.
	if err := store.writeAbortSettlement(ctx, snapshot.fence, changes); err != nil {
		latest, readErr := readProductRegistrySnapshotForSettlement(ctx, store, key, true)
		if readErr == nil && productRegistryCreateProjectionMatches(&latest.image.productRow, &after, intent.OperationID) {
			return nil
		}
		return errors.Join(err, readErr)
	}
	return nil
}

// The canceled source and immutable abort decision are the handoff to the
// importer. Import cannot begin until the queued intent drains. In CLEANING
// the registry fence excludes import; in RECOVERING the source barrier must
// already be staged. Registry CAS fences delayed writes across either phase.
func settleUnimportedProductRegistryTarget(
	ctx context.Context, store productRegistryAbortSettlementStore, barrier productRegistrySourceBarrierStore,
	intent productMutationIntent, before, after *productRow, ensureLease func() error,
) error {
	fence, err := store.fence(ctx)
	if err != nil {
		return err
	}
	if validateProductRegistryFence(fence) != nil ||
		(fence.Phase != productRegistryRecovering && fence.Phase != productRegistryCleaning) {
		return datastore.ErrProjectionNotReady
	}
	if fence.Phase == productRegistryRecovering {
		state, revision, err := barrier.load(ctx)
		if err != nil {
			return err
		}
		if revision < 1 || validateProductRegistrySourceBarrier(state) != nil || state.Cleanup ||
			!state.Acquired || state.Grant == nil || state.Staged != productNamespaceShardCount {
			return datastore.ErrProjectionNotReady
		}
		if err := barrier.verifyHeld(ctx, *state.Grant); err != nil {
			return err
		}
		if err := barrier.shardClosed(ctx, *state.Grant, intent.ProductShard); err != nil {
			return err
		}
	}
	authorityKey, err := productRegistryAuthorityKey(before.NamespaceUID, before.UID, before.CreationTimestamp)
	if err != nil {
		return err
	}
	nameKey, err := productRegistryNameKey(before.NamespaceUID, before.Name)
	if err != nil {
		return err
	}
	uidKey, err := productRegistryUIDKey(before.UID)
	if err != nil {
		return err
	}
	entries := make([]productRegistryEntry, 0, 3)
	for _, key := range []productRegistryKey{authorityKey, nameKey, uidKey} {
		entry, err := productRegistryReadOptional(ctx, store, key)
		if err != nil {
			return err
		}
		entries = append(entries, entry)
	}
	for _, entry := range entries[1:] {
		if entry.Version == 0 {
			continue
		}
		claim, err := productRegistryDecodeClaim(entry)
		if err != nil || entry.Tombstone || claim.State != "LIVE" || claim.NamespaceUID != before.NamespaceUID ||
			claim.UID != before.UID || claim.Name != before.Name ||
			!scyllaTimestampEqual(claim.CreationTimestamp, before.CreationTimestamp) {
			return datastore.ErrRepairRequired
		}
	}
	var changes []productRegistryChange
	if authority := entries[0]; authority.Version != 0 {
		image, err := productRegistryDecodeAuthority(authority)
		if err != nil || authority.Tombstone || !productRegistryMutationImageClean(&image) {
			return datastore.ErrRepairRequired
		}
		if !productRegistryCreateProjectionMatches(&image.productRow, after, intent.OperationID) {
			if !productRegistryCreateProjectionMatches(&image.productRow, before, intent.OperationID) {
				return datastore.ErrConflict
			}
			image.TranslationSourceIdentity = after.TranslationSourceIdentity
			change, err := productRegistryNextChange(authority, image, false)
			if err != nil {
				return err
			}
			changes = append(changes, change)
			for _, entry := range entries[1:] {
				if entry.Version == 0 {
					continue
				}
				if entry.Version == math.MaxInt64 {
					return datastore.ErrRepairRequired
				}
				updated := entry
				updated.Version++
				changes = append(changes, productRegistryChange{Entry: updated, Expected: entry.Version})
			}
		}
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if len(changes) != 0 {
		return store.writeAbortSettlement(ctx, fence, changes)
	}
	if fence.Phase == productRegistryRecovering {
		if err := barrier.check(ctx, fence); err != nil {
			return err
		}
	}
	return productRegistryFenceUnchanged(ctx, store, fence)
}

// The abort marker and the mutation record share a registry key, so their
// conditional inserts serialize even when recovery loses its acknowledgement.
func resolveProductRegistryMutation(
	ctx context.Context, store productRegistryCreateDecisionStore, intent productMutationIntent, payload productMutationPayload,
) (productRegistryMutationDecision, error) {
	var decision productRegistryMutationDecision
	frozen, err := decodeProductIntentPayload(intent)
	if err != nil || !reflect.DeepEqual(frozen, payload) ||
		payload.Previous == nil || (intent.Operation != "update" && intent.Operation != "update-status" && intent.Operation != "delete" && intent.Operation != "translation-backfill") ||
		intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.CreationTimestamp.IsZero() || intent.ExpectedResourceVersion == "" ||
		payload.Previous.NamespaceUID != intent.NamespaceUID || payload.Previous.UID != intent.ProductUID ||
		payload.Previous.Namespace == "" || payload.Previous.Name == "" ||
		payload.Previous.Shard != productNamespaceShard(intent.ProductUID.String()) ||
		!scyllaTimestampEqual(payload.Previous.CreationTimestamp, intent.CreationTimestamp) ||
		payload.Previous.ResourceVersion != intent.ExpectedResourceVersion {
		return decision, datastore.ErrRepairRequired
	}
	var expectedAfter *productRow
	if intent.Operation == "delete" {
		if payload.Next != nil || intent.TargetResourceVersion != "" {
			return decision, datastore.ErrRepairRequired
		}
	} else {
		var err error
		expectedAfter, err = productRegistryMutationExpectedAfter(ctx, intent, payload)
		if err != nil || expectedAfter == nil || expectedAfter.NamespaceUID != intent.NamespaceUID ||
			expectedAfter.UID != intent.ProductUID || !scyllaTimestampEqual(expectedAfter.CreationTimestamp, intent.CreationTimestamp) ||
			expectedAfter.Namespace != payload.Previous.Namespace || expectedAfter.Name != payload.Previous.Name ||
			expectedAfter.Shard != payload.Previous.Shard || expectedAfter.ResourceVersion != intent.TargetResourceVersion ||
			expectedAfter.MutationOperationID != intent.OperationID {
			return decision, datastore.ErrRepairRequired
		}
		if intent.Operation == "translation-backfill" {
			if intent.TargetResourceVersion != intent.ExpectedResourceVersion {
				return decision, datastore.ErrRepairRequired
			}
		} else if datastore.ValidateCatalogUpdateVersion(intent.ExpectedResourceVersion, intent.ExpectedResourceVersion, intent.TargetResourceVersion) != nil {
			return decision, datastore.ErrRepairRequired
		}
	}
	aborted, err := productRegistryMutationChange(intent.OperationID, "abort-"+intent.Operation, nil, nil)
	if err != nil {
		return decision, err
	}
	aborted.Entry.Tombstone = true
	read := func() (productRegistryEntry, error) {
		entry, err := store.read(ctx, aborted.Entry.Key)
		if errors.Is(err, datastore.ErrNotFound) {
			return productRegistryEntry{Key: aborted.Entry.Key}, nil
		}
		if err != nil {
			return productRegistryEntry{}, err
		}
		if entry.Key != aborted.Entry.Key || entry.Version < 1 {
			return productRegistryEntry{}, datastore.ErrRepairRequired
		}
		return entry, nil
	}
	entry, err := read()
	if err != nil {
		return decision, err
	}
	if entry.Version == 0 {
		if err = store.abortCreate(ctx, aborted); err == nil {
			return decision, nil
		}
		var readErr error
		entry, readErr = read()
		if readErr != nil || entry.Version == 0 {
			return decision, errors.Join(err, readErr)
		}
	}
	if entry.Version != 1 {
		return decision, datastore.ErrRepairRequired
	}
	if entry.Tombstone {
		if !reflect.DeepEqual(entry.Payload, aborted.Entry.Payload) {
			return decision, datastore.ErrRepairRequired
		}
		return decision, nil
	}
	var record productRegistryMutationRecord
	kind := "update"
	if intent.Operation == "delete" {
		kind = "delete"
	}
	if json.Unmarshal(entry.Payload, &record) != nil || record.Operation != intent.OperationID || record.Kind != kind ||
		!productRegistryMutationImageClean(record.Before) ||
		!productRegistryCreateProjectionMatches(&record.Before.productRow, payload.Previous, intent.OperationID) {
		return decision, datastore.ErrRepairRequired
	}
	if expectedAfter == nil {
		if record.After != nil {
			return decision, datastore.ErrRepairRequired
		}
	} else if !productRegistryMutationImageClean(record.After) ||
		!productRegistryCreateProjectionMatches(&record.After.productRow, expectedAfter, intent.OperationID) {
		return decision, datastore.ErrRepairRequired
	}
	fence, err := store.fence(ctx)
	if err != nil {
		return decision, err
	}
	// Cleanup changes the fence, not immutable committed decision records.
	if validateProductRegistryFence(fence) != nil {
		return decision, datastore.ErrProjectionNotReady
	}
	decision.Committed, decision.Before = true, &record.Before.productRow
	if record.After != nil {
		decision.After = &record.After.productRow
	}
	return decision, nil
}
