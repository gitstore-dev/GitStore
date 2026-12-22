// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type scyllaProductRegistryRecoveryStore struct{ store *scyllaDatastore }

type productRegistryCreateDecisionStore interface {
	fence(context.Context) (productRegistryFence, error)
	read(context.Context, productRegistryKey) (productRegistryEntry, error)
	abortCreate(context.Context, productRegistryChange) error
}

type productRegistryCreateAbortIdentity struct {
	NamespaceUID      gocql.UUID `json:"namespace_uid"`
	UID               gocql.UUID `json:"uid"`
	Name              string     `json:"name"`
	CreationTimestamp time.Time  `json:"creation_timestamp"`
}

type productRegistryCreateAbortRecord struct {
	Operation string                             `json:"operation"`
	Kind      string                             `json:"kind"`
	Identity  productRegistryCreateAbortIdentity `json:"identity"`
}

func productRegistryCreateAbortChange(operation string, row *productRow) (productRegistryChange, error) {
	change, err := productRegistryMutationChange(operation, "abort-create", nil, nil)
	if err != nil {
		return change, err
	}
	if row == nil || row.NamespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) ||
		row.Name == "" || row.CreationTimestamp.IsZero() {
		return change, datastore.ErrRepairRequired
	}
	change.Entry.Payload, err = json.Marshal(productRegistryCreateAbortRecord{
		Operation: operation, Kind: "abort-create", Identity: productRegistryCreateAbortIdentity{
			NamespaceUID: row.NamespaceUID, UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp,
		},
	})
	change.Entry.Tombstone = true
	return change, err
}

// Older abort decisions do not carry an identity. Their immutable mutation key
// still excludes every registry create with that operation, irrespective of
// identity; the caller must obtain the claim or frozen intent separately.
func productRegistryUnboundCreateAbort(entry productRegistryEntry, operation string) bool {
	legacy, err := productRegistryMutationChange(operation, "abort-create", nil, nil)
	return err == nil && entry.Key == legacy.Entry.Key && entry.Version == 1 && entry.Tombstone &&
		bytes.Equal(entry.Payload, legacy.Entry.Payload)
}

func (s scyllaProductRegistryRecoveryStore) fence(ctx context.Context) (productRegistryFence, error) {
	return s.store.readProductRegistryFence(ctx)
}

func (s scyllaProductRegistryRecoveryStore) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	return s.store.readProductRegistryEntry(ctx, key)
}

func (s scyllaProductRegistryRecoveryStore) write(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	if fence.Phase != productRegistryActive {
		return datastore.ErrConflict
	}
	return applyProductRegistryChanges(ctx, fence, changes, s.store.executeProductRegistryBatch)
}

func (s scyllaProductRegistryRecoveryStore) writeAbortSettlement(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	return applyProductRegistryChanges(ctx, fence, changes, s.store.executeProductRegistryBatch)
}

func (s scyllaProductRegistryRecoveryStore) abortCreate(ctx context.Context, change productRegistryChange) error {
	return insertProductRegistryCreateAbort(ctx, change, s.store.executeProductRegistryBatch)
}

// This insert deliberately does not require the registry guard: it shares the
// create batch's mutation key and remains valid even before registry activation.
func insertProductRegistryCreateAbort(ctx context.Context, change productRegistryChange, execute productRegistryExecutor) error {
	if err := validateProductRegistryChange(change); err != nil {
		return err
	}
	if change.Expected != 0 || !change.Entry.Tombstone || change.Entry.Key.Kind != productRegistryProgress || execute == nil {
		return datastore.ErrInvalidArgument
	}
	entry := change.Entry
	applied, err := execute(ctx, []productRegistryStatement{{
		CQL: "INSERT INTO " + productRegistryTable +
			" (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?) IF NOT EXISTS",
		Args: []any{productRegistryID, entry.Key.Kind, entry.Key.Key, entry.Version, entry.Payload, entry.Tombstone},
	}})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

// resolveProductRegistryCreate serializes rejection against the create batch
// using its mutation-record key. A rejected slot is permanent: a delayed create
// cannot subsequently insert its record and authority.
func resolveProductRegistryCreate(
	ctx context.Context,
	store productRegistryCreateDecisionStore,
	intent productMutationIntent,
	next *productRow,
) (*productRow, error) {
	if intent.Operation != "create" || next == nil || next.MutationOperationID != intent.OperationID {
		return nil, datastore.ErrRepairRequired
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Next == nil || payload.Next.MutationOperationID != intent.OperationID ||
		intent.NamespaceUID != next.NamespaceUID || intent.ProductUID != next.UID ||
		!scyllaTimestampEqual(intent.CreationTimestamp, next.CreationTimestamp) ||
		payload.Next.NamespaceUID != next.NamespaceUID || payload.Next.UID != next.UID || payload.Next.Name != next.Name ||
		!scyllaTimestampEqual(payload.Next.CreationTimestamp, next.CreationTimestamp) {
		return nil, datastore.ErrRepairRequired
	}
	aborted, err := productRegistryCreateAbortChange(intent.OperationID, next)
	if err != nil {
		return nil, err
	}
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
	decide := func(entry productRegistryEntry) (*productRow, error) {
		row, err := validateProductRegistryCreateDecision(ctx, entry, aborted, intent, next)
		if err != nil || row == nil {
			return row, err
		}
		fence, err := store.fence(ctx)
		if err != nil {
			return nil, err
		}
		// Cleanup changes the fence, not immutable committed decision records.
		if validateProductRegistryFence(fence) != nil {
			return nil, datastore.ErrProjectionNotReady
		}
		return row, nil
	}
	entry, err := read()
	if err != nil {
		return nil, err
	}
	if entry.Version == 0 {
		err = store.abortCreate(ctx, aborted)
		if err != nil {
			entry, readErr := read()
			if readErr != nil || entry.Version == 0 {
				return nil, errors.Join(err, readErr)
			}
			return decide(entry)
		}
		return nil, nil
	}
	return decide(entry)
}

func cleanupRejectedProductCreateClaims(ctx context.Context, store productRegistryCreateDecisionStore,
	intent productMutationIntent, next *productRow, cleanup func() error,
) error {
	committed, err := resolveProductRegistryCreate(ctx, store, intent, next)
	if err != nil {
		return err
	}
	if committed != nil {
		return datastore.ErrConflict
	}
	return cleanup()
}

func validateProductRegistryCreateDecision(ctx context.Context, entry productRegistryEntry, aborted productRegistryChange, intent productMutationIntent, next *productRow) (*productRow, error) {
	if entry.Version != 1 {
		return nil, datastore.ErrRepairRequired
	}
	if entry.Tombstone {
		if !reflect.DeepEqual(entry.Payload, aborted.Entry.Payload) &&
			!productRegistryUnboundCreateAbort(entry, intent.OperationID) {
			return nil, datastore.ErrRepairRequired
		}
		return nil, nil
	}
	var record productRegistryMutationRecord
	if json.Unmarshal(entry.Payload, &record) != nil || record.Operation != intent.OperationID ||
		record.Kind != "create" || record.Before != nil || record.After == nil ||
		record.After.RetirementIdentity != nil || record.After.RetirementOperation != nil ||
		record.After.RetirementNameGeneration != nil || record.After.RetirementUIDGeneration != nil ||
		record.After.RetirementEpoch != nil || record.After.RetirementOwner != nil {
		return nil, datastore.ErrRepairRequired
	}
	row := record.After.productRow
	expected := *next
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Next == nil || !reflect.DeepEqual(payload.Next, next) {
		return nil, datastore.ErrRepairRequired
	}
	if payload.BirthGrant != nil {
		if err := validateProductTranslationBirthGrantPayload(ctx, intent, payload); err != nil {
			return nil, err
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(expected.TranslationSourceIdentity), &source) != nil {
			return nil, datastore.ErrRepairRequired
		}
		source.WriteToken = payload.BirthGrant.Future.Token
		raw, err := json.Marshal(source)
		if err != nil {
			return nil, datastore.ErrRepairRequired
		}
		expected.TranslationSourceIdentity = string(raw)
	}
	comparison := normalizeProductRegistryRow(row)
	expected = normalizeProductRegistryRow(expected)
	comparison.FenceGeneration = expected.FenceGeneration
	if !reflect.DeepEqual(comparison, expected) || row.NamespaceUID != intent.NamespaceUID ||
		row.UID != intent.ProductUID || !scyllaTimestampEqual(row.CreationTimestamp, intent.CreationTimestamp) ||
		row.ResourceVersion != intent.TargetResourceVersion {
		return nil, datastore.ErrRepairRequired
	}
	return &row, nil
}

func productRegistryCreateProjectionMatches(authority, projection *productRow, operation string) bool {
	if authority == nil || projection == nil ||
		(projection.MutationOperationID != "" && projection.MutationOperationID != operation) {
		return false
	}
	normalizedAuthority := normalizeProductRegistryRow(*authority)
	normalized := normalizeProductRegistryRow(*projection)
	normalized.NamespaceState = authority.NamespaceState
	normalized.FenceGeneration = authority.FenceGeneration
	normalized.LifecycleOperationID = authority.LifecycleOperationID
	normalized.MutationOperationID = authority.MutationOperationID
	return reflect.DeepEqual(normalizedAuthority, normalized)
}
