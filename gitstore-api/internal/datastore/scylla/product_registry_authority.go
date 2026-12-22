// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

// Registry mutations also record their before and after images in the same
// partition. Projection and watch publication must consume this record before
// the registry can become the production authority.
type productRegistryMutationRecord struct {
	Operation string                            `json:"operation"`
	Kind      string                            `json:"kind"`
	Before    *productRegistryImportedAuthority `json:"before,omitempty"`
	After     *productRegistryImportedAuthority `json:"after,omitempty"`
}

func normalizeProductRegistryRow(row productRow) productRow {
	if len(row.Labels) == 0 {
		row.Labels = nil
	}
	if len(row.Annotations) == 0 {
		row.Annotations = nil
	}
	return row
}

func normalizeProductRegistryImage(image productRegistryImportedAuthority) productRegistryImportedAuthority {
	image.productRow = normalizeProductRegistryRow(image.productRow)
	return image
}

func normalizeProductRegistryRecord(record productRegistryMutationRecord) productRegistryMutationRecord {
	if record.Before != nil {
		image := normalizeProductRegistryImage(*record.Before)
		record.Before = &image
	}
	if record.After != nil {
		image := normalizeProductRegistryImage(*record.After)
		record.After = &image
	}
	return record
}

func productRegistryMutationPayloadEqual(left, right []byte) bool {
	if bytes.Equal(left, right) {
		return true
	}
	canonical := func(raw []byte) ([]byte, bool) {
		var record productRegistryMutationRecord
		if json.Unmarshal(raw, &record) != nil {
			return nil, false
		}
		original, err := json.Marshal(record)
		if err != nil || !bytes.Equal(original, raw) {
			return nil, false
		}
		normalized, err := json.Marshal(normalizeProductRegistryRecord(record))
		return normalized, err == nil
	}
	a, ok := canonical(left)
	if !ok {
		return false
	}
	b, ok := canonical(right)
	return ok && bytes.Equal(a, b)
}

type productRegistryAuthorityStore interface {
	fence(context.Context) (productRegistryFence, error)
	read(context.Context, productRegistryKey) (productRegistryEntry, error)
	write(context.Context, productRegistryFence, []productRegistryChange) error
}

type scyllaProductRegistryAuthorityStore struct{ store *scyllaDatastore }

func (s scyllaProductRegistryAuthorityStore) fence(ctx context.Context) (productRegistryFence, error) {
	if err := requireProductDirtyCertificateAdmission(s.store.productAlphaEnabled); err != nil {
		return productRegistryFence{}, err
	}
	return s.store.readProductRegistryFence(ctx)
}

func (s scyllaProductRegistryAuthorityStore) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	return s.store.readProductRegistryEntry(ctx, key)
}

func (s scyllaProductRegistryAuthorityStore) write(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	return s.store.writeProductRegistry(ctx, fence, changes)
}

func (s scyllaProductRegistryAuthorityStore) abortCreate(context.Context, productRegistryChange) error {
	return datastore.ErrConflict
}

type productRegistrySnapshot struct {
	fence     productRegistryFence
	authority productRegistryEntry
	name      productRegistryEntry
	uid       productRegistryEntry
	image     productRegistryImportedAuthority
	nameClaim productRegistryImportedClaim
	uidClaim  productRegistryImportedClaim
}

func productRegistryReadOptional(ctx context.Context, store productRegistryAuthorityStore, key productRegistryKey) (productRegistryEntry, error) {
	entry, err := store.read(ctx, key)
	if errors.Is(err, datastore.ErrNotFound) {
		return productRegistryEntry{Key: key}, nil
	}
	if err != nil {
		return productRegistryEntry{}, err
	}
	if entry.Key != key || entry.Version < 1 {
		return productRegistryEntry{}, datastore.ErrRepairRequired
	}
	return entry, nil
}

func productRegistryDecodeClaim(entry productRegistryEntry) (productRegistryImportedClaim, error) {
	var claim productRegistryImportedClaim
	if entry.Version < 1 || json.Unmarshal(entry.Payload, &claim) != nil ||
		validateProductRegistryImportedClaim(claim) != nil || entry.Tombstone != (claim.State == "RELEASED") {
		return claim, datastore.ErrRepairRequired
	}
	var key productRegistryKey
	var err error
	switch entry.Key.Kind {
	case productRegistryName:
		key, err = productRegistryNameKey(claim.NamespaceUID, claim.Name)
	case productRegistryUID:
		key, err = productRegistryUIDKey(claim.UID)
	default:
		return claim, datastore.ErrRepairRequired
	}
	if err != nil || key != entry.Key {
		return claim, datastore.ErrRepairRequired
	}
	return claim, nil
}

func productRegistryDecodeAuthority(entry productRegistryEntry) (productRegistryImportedAuthority, error) {
	var image productRegistryImportedAuthority
	if entry.Version < 1 || json.Unmarshal(entry.Payload, &image) != nil {
		return image, datastore.ErrRepairRequired
	}
	image = normalizeProductRegistryImage(image)
	row := image.productRow
	key, err := productRegistryAuthorityKey(row.NamespaceUID, row.UID, row.CreationTimestamp)
	if err != nil || key != entry.Key || row.Shard != productNamespaceShard(row.UID.String()) ||
		row.Namespace == "" || row.Name == "" || row.ResourceVersion == "" {
		return image, datastore.ErrRepairRequired
	}
	return image, nil
}

func productRegistryFenceUnchanged(ctx context.Context, store productRegistryAuthorityStore, before productRegistryFence) error {
	after, err := store.fence(ctx)
	if err != nil {
		return err
	}
	if after != before {
		return datastore.ErrConflict
	}
	return nil
}

// The three version rechecks share an overlapping interval. Since every
// registry mutation advances all three versions atomically, the returned
// authority and claims existed together at some point in that interval.
func readProductRegistrySnapshot(ctx context.Context, store productRegistryAuthorityStore, key productRegistryKey) (productRegistrySnapshot, error) {
	return readProductRegistrySnapshotForSettlement(ctx, store, key, false)
}

func readProductRegistrySnapshotForSettlement(ctx context.Context, store productRegistryAuthorityStore, key productRegistryKey, recovery bool) (productRegistrySnapshot, error) {
	var result productRegistrySnapshot
	fence, err := store.fence(ctx)
	if err != nil {
		return result, err
	}
	if validateProductRegistryFence(fence) != nil || (!recovery && fence.Phase != productRegistryActive) {
		return result, datastore.ErrProjectionNotReady
	}
	first, err := productRegistryReadOptional(ctx, store, key)
	if err != nil {
		return result, err
	}
	if first.Version == 0 {
		if err := productRegistryFenceUnchanged(ctx, store, fence); err != nil {
			return result, err
		}
		return result, datastore.ErrNotFound
	}
	claim, err := productRegistryDecodeClaim(first)
	if err != nil {
		return result, err
	}
	if first.Tombstone {
		if err := productRegistryFenceUnchanged(ctx, store, fence); err != nil {
			return result, err
		}
		return result, datastore.ErrNotFound
	}
	nameKey, err := productRegistryNameKey(claim.NamespaceUID, claim.Name)
	if err != nil {
		return result, datastore.ErrRepairRequired
	}
	uidKey, err := productRegistryUIDKey(claim.UID)
	if err != nil {
		return result, datastore.ErrRepairRequired
	}
	authorityKey, err := productRegistryAuthorityKey(claim.NamespaceUID, claim.UID, claim.CreationTimestamp)
	if err != nil {
		return result, datastore.ErrRepairRequired
	}
	if key != nameKey && key != uidKey {
		return result, datastore.ErrRepairRequired
	}
	name, err := productRegistryReadOptional(ctx, store, nameKey)
	if err != nil {
		return result, err
	}
	uid, err := productRegistryReadOptional(ctx, store, uidKey)
	if err != nil {
		return result, err
	}
	authority, err := productRegistryReadOptional(ctx, store, authorityKey)
	if err != nil {
		return result, err
	}
	nameClaim, err := productRegistryDecodeClaim(name)
	if err != nil {
		return result, err
	}
	uidClaim, err := productRegistryDecodeClaim(uid)
	if err != nil {
		return result, err
	}
	image, err := productRegistryDecodeAuthority(authority)
	if err != nil {
		return result, err
	}
	for _, current := range []productRegistryImportedClaim{nameClaim, uidClaim} {
		if current.State != "LIVE" || current.NamespaceUID != claim.NamespaceUID || current.UID != claim.UID ||
			current.Name != claim.Name || !scyllaTimestampEqual(current.CreationTimestamp, claim.CreationTimestamp) {
			return result, datastore.ErrProjectionNotReady
		}
	}
	if authority.Tombstone || image.NamespaceUID != claim.NamespaceUID || image.UID != claim.UID ||
		image.Name != claim.Name || !scyllaTimestampEqual(image.CreationTimestamp, claim.CreationTimestamp) {
		return result, datastore.ErrProjectionNotReady
	}
	for _, entry := range []productRegistryEntry{first, name, uid, authority} {
		again, err := productRegistryReadOptional(ctx, store, entry.Key)
		if err != nil {
			return result, err
		}
		if again.Version != entry.Version {
			return result, datastore.ErrConflict
		}
	}
	if err := productRegistryFenceUnchanged(ctx, store, fence); err != nil {
		return result, err
	}
	return productRegistrySnapshot{fence: fence, authority: authority, name: name, uid: uid,
		image: image, nameClaim: nameClaim, uidClaim: uidClaim}, nil
}

func productRegistryNextChange(entry productRegistryEntry, payload any, tombstone bool) (productRegistryChange, error) {
	if entry.Version == math.MaxInt64 {
		return productRegistryChange{}, datastore.ErrRepairRequired
	}
	switch value := payload.(type) {
	case productRegistryImportedAuthority:
		payload = normalizeProductRegistryImage(value)
	case productRegistryMutationRecord:
		payload = normalizeProductRegistryRecord(value)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return productRegistryChange{}, err
	}
	change := productRegistryChange{Expected: entry.Version, Entry: productRegistryEntry{
		Key: entry.Key, Version: entry.Version + 1, Payload: raw, Tombstone: tombstone,
	}}
	if entry.Key.Kind == productRegistryProgress && strings.HasPrefix(entry.Key.Key, productRegistryListingCheckpointPrefix) {
		change.ExpectedPayload = append([]byte(nil), entry.Payload...)
	}
	return change, nil
}

func productRegistryMutationChange(operation, kind string, before, after *productRegistryImportedAuthority) (productRegistryChange, error) {
	id, err := gocql.ParseUUID(operation)
	if err != nil || id == (gocql.UUID{}) || id.String() != operation {
		return productRegistryChange{}, datastore.ErrInvalidArgument
	}
	entry := productRegistryEntry{Key: productRegistryKey{productRegistryProgress, "mutation/" + operation}}
	return productRegistryNextChange(entry, productRegistryMutationRecord{Operation: operation, Kind: kind, Before: before, After: after}, false)
}

func productRegistryMutationRecorded(ctx context.Context, store productRegistryAuthorityStore, event productRegistryChange) (bool, error) {
	record, err := productRegistryReadOptional(ctx, store, event.Entry.Key)
	if err != nil {
		return false, err
	}
	if record.Version == 0 {
		return false, nil
	}
	if record.Version != 1 || record.Tombstone || !productRegistryMutationPayloadEqual(record.Payload, event.Entry.Payload) {
		return false, datastore.ErrConflict
	}
	return true, nil
}

// A retry may no longer have its original snapshot, so identify the requested
// mutation independently of the current authority image.
func productRegistryResolveMutation(ctx context.Context, store productRegistryAuthorityStore, uid gocql.UUID, next *productRegistryImportedAuthority, expected, operation string) (bool, error) {
	kind := "delete"
	if next != nil {
		kind = "update"
		if next.UID != uid {
			return false, datastore.ErrConflict
		}
	}
	if uid == (gocql.UUID{}) {
		return false, datastore.ErrInvalidArgument
	}
	key, err := productRegistryMutationChange(operation, kind, nil, next)
	if err != nil {
		return false, err
	}
	entry, err := productRegistryReadOptional(ctx, store, key.Entry.Key)
	if err != nil || entry.Version == 0 {
		return false, err
	}
	var record productRegistryMutationRecord
	if entry.Version != 1 || entry.Tombstone || json.Unmarshal(entry.Payload, &record) != nil ||
		record.Operation != operation || record.Kind != kind || record.Before == nil ||
		record.Before.UID != uid || record.Before.ResourceVersion != expected {
		return false, datastore.ErrConflict
	}
	wanted, err := productRegistryMutationChange(operation, kind, record.Before, next)
	if err != nil {
		return false, err
	}
	if !productRegistryMutationPayloadEqual(entry.Payload, wanted.Entry.Payload) {
		return false, datastore.ErrConflict
	}
	return true, nil
}

func productRegistryRecordedOrError(ctx context.Context, store productRegistryAuthorityStore, event productRegistryChange, fallback error) error {
	recorded, err := productRegistryMutationRecorded(ctx, store, event)
	if err != nil {
		return err
	}
	if recorded {
		return nil
	}
	return fallback
}

func productRegistryWriteMutation(ctx context.Context, store productRegistryAuthorityStore, fence productRegistryFence, changes []productRegistryChange, event productRegistryChange) error {
	err := store.write(ctx, fence, append(changes, event))
	if err == nil {
		return nil
	}
	recorded, checkErr := productRegistryMutationRecorded(ctx, store, event)
	if checkErr == nil && recorded {
		return nil
	}
	if errors.Is(checkErr, datastore.ErrConflict) {
		return checkErr
	}
	return err
}

func productRegistryClaimFor(row productRow, operation string) productRegistryImportedClaim {
	return productRegistryImportedClaim{NamespaceUID: row.NamespaceUID, UID: row.UID, Name: row.Name,
		CreationTimestamp: row.CreationTimestamp, Generation: 1, Operation: operation, State: "LIVE"}
}

// An imported released claim can also be the result of an aborted create.
// The source barrier drains its intent before the registry becomes active;
// the permanent abort record fences any delayed registry create.
func productRegistryCreateWasAborted(ctx context.Context, store productRegistryAuthorityStore, claim productRegistryImportedClaim) (bool, error) {
	abort, err := productRegistryMutationChange(claim.Operation, "abort-create", nil, nil)
	if err != nil {
		return false, datastore.ErrRepairRequired
	}
	entry, err := productRegistryReadOptional(ctx, store, abort.Entry.Key)
	if err != nil || entry.Version == 0 {
		return false, err
	}
	if productRegistryUnboundCreateAbort(entry, claim.Operation) {
		return true, nil
	}
	var record productRegistryCreateAbortRecord
	if entry.Version != 1 || !entry.Tombstone || json.Unmarshal(entry.Payload, &record) != nil ||
		record.Operation != claim.Operation || record.Kind != "abort-create" ||
		record.Identity.NamespaceUID != claim.NamespaceUID || record.Identity.UID != claim.UID ||
		record.Identity.Name != claim.Name || !scyllaTimestampEqual(record.Identity.CreationTimestamp, claim.CreationTimestamp) {
		return false, nil
	}
	return true, nil
}

func createProductRegistryAuthority(ctx context.Context, store productRegistryAuthorityStore, image productRegistryImportedAuthority, operation string) error {
	row := image.productRow
	authorityKey, err := productRegistryAuthorityKey(row.NamespaceUID, row.UID, row.CreationTimestamp)
	if err != nil || row.Namespace == "" || row.Name == "" || row.ResourceVersion == "" ||
		row.Shard != productNamespaceShard(row.UID.String()) {
		return datastore.ErrInvalidArgument
	}
	nameKey, err := productRegistryNameKey(row.NamespaceUID, row.Name)
	if err != nil {
		return err
	}
	uidKey, err := productRegistryUIDKey(row.UID)
	if err != nil {
		return err
	}
	event, err := productRegistryMutationChange(operation, "create", nil, &image)
	if err != nil {
		return err
	}
	fence, err := store.fence(ctx)
	if err != nil {
		return err
	}
	if validateProductRegistryFence(fence) != nil || fence.Phase != productRegistryActive {
		return datastore.ErrProjectionNotReady
	}
	recorded, err := productRegistryMutationRecorded(ctx, store, event)
	if err != nil {
		return err
	}
	if recorded {
		return nil
	}
	authority, err := productRegistryReadOptional(ctx, store, authorityKey)
	if err != nil {
		return err
	}
	name, err := productRegistryReadOptional(ctx, store, nameKey)
	if err != nil {
		return err
	}
	uid, err := productRegistryReadOptional(ctx, store, uidKey)
	if err != nil {
		return err
	}
	// UID reuse also needs a proof that every old dependent sink is retired.
	if authority.Version != 0 || uid.Version != 0 {
		return productRegistryRecordedOrError(ctx, store, event, datastore.ErrAlreadyExists)
	}
	nameClaim := productRegistryClaimFor(row, operation)
	var retiredUIDChange *productRegistryChange
	if name.Version != 0 {
		previous, err := productRegistryDecodeClaim(name)
		if err != nil {
			return err
		}
		if !name.Tombstone {
			return productRegistryRecordedOrError(ctx, store, event, datastore.ErrAlreadyExists)
		}
		if !previous.DeleteSettled {
			aborted, err := productRegistryCreateWasAborted(ctx, store, previous)
			if err != nil {
				return err
			}
			if !aborted {
				return productRegistryRecordedOrError(ctx, store, event, datastore.ErrProjectionNotReady)
			}
		} else {
			previousUIDKey, err := productRegistryUIDKey(previous.UID)
			if err != nil {
				return err
			}
			previousUID, err := productRegistryReadOptional(ctx, store, previousUIDKey)
			if err != nil {
				return err
			}
			previousUIDClaim, err := productRegistryDecodeClaim(previousUID)
			if err != nil {
				return err
			}
			if !previousUID.Tombstone || !previousUIDClaim.DeleteSettled ||
				previousUIDClaim.Operation != previous.Operation || previousUIDClaim.NamespaceUID != previous.NamespaceUID ||
				previousUIDClaim.UID != previous.UID || previousUIDClaim.Name != previous.Name ||
				!scyllaTimestampEqual(previousUIDClaim.CreationTimestamp, previous.CreationTimestamp) {
				return datastore.ErrRepairRequired
			}
			change, err := productRegistryNextChange(previousUID, previousUIDClaim, true)
			if err != nil {
				return err
			}
			retiredUIDChange = &change
		}
		if previous.Generation == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		nameClaim.Generation = previous.Generation + 1
	}
	changes := make([]productRegistryChange, 0, 4)
	for _, item := range []struct {
		entry productRegistryEntry
		value any
	}{{authority, image}, {name, nameClaim}, {uid, productRegistryClaimFor(row, operation)}} {
		change, err := productRegistryNextChange(item.entry, item.value, false)
		if err != nil {
			return err
		}
		changes = append(changes, change)
	}
	if retiredUIDChange != nil {
		changes = append(changes, *retiredUIDChange)
	}
	return productRegistryWriteMutation(ctx, store, fence, changes, event)
}

func mutateProductRegistryAuthority(ctx context.Context, store productRegistryAuthorityStore, uid gocql.UUID, previous productRegistrySnapshot, next *productRegistryImportedAuthority, expected, operation string, backfill ...bool) error {
	if len(backfill) > 1 {
		return datastore.ErrInvalidArgument
	}
	fence, err := store.fence(ctx)
	if err != nil {
		return err
	}
	if validateProductRegistryFence(fence) != nil || fence.Phase != productRegistryActive {
		return datastore.ErrConflict
	}
	recorded, err := productRegistryResolveMutation(ctx, store, uid, next, expected, operation)
	if err != nil || recorded {
		return err
	}
	if previous.authority.Version < 1 || previous.name.Version < 1 || previous.uid.Version < 1 ||
		previous.image.UID != uid || previous.image.ResourceVersion != expected {
		recorded, err := productRegistryResolveMutation(ctx, store, uid, next, expected, operation)
		if err != nil || recorded {
			return err
		}
		return datastore.ErrConflict
	}
	kind := "delete"
	if next != nil {
		kind = "update"
		a, b := previous.image.productRow, next.productRow
		if a.UID != b.UID || a.NamespaceUID != b.NamespaceUID || a.Namespace != b.Namespace ||
			a.Name != b.Name || a.Shard != b.Shard || !scyllaTimestampEqual(a.CreationTimestamp, b.CreationTimestamp) {
			return datastore.ErrConflict
		}
		if len(backfill) == 1 && backfill[0] {
			before := a
			before.TranslationSourceIdentity = b.TranslationSourceIdentity
			before.MutationOperationID = b.MutationOperationID
			if a.ResourceVersion != b.ResourceVersion || !productRegistryCreateProjectionMatches(&before, &b, operation) {
				return datastore.ErrConflict
			}
		} else {
			if err := datastore.ValidateCatalogUpdateVersion(a.ResourceVersion, expected, b.ResourceVersion); err != nil {
				return err
			}
		}
	}
	event, err := productRegistryMutationChange(operation, kind, &previous.image, next)
	if err != nil {
		return err
	}
	nameClaim, uidClaim := previous.nameClaim, previous.uidClaim
	for _, claim := range []*productRegistryImportedClaim{&nameClaim, &uidClaim} {
		if claim.Generation == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		claim.Generation++
		claim.Operation = operation
		claim.LeaseEpoch, claim.LeaseOwner = nil, nil
		if next == nil {
			claim.State = "RELEASED"
		}
	}
	image := previous.image
	if next != nil {
		image = *next
	}
	changes := make([]productRegistryChange, 0, 4)
	for _, item := range []struct {
		entry productRegistryEntry
		value any
	}{{previous.authority, image}, {previous.name, nameClaim}, {previous.uid, uidClaim}} {
		change, err := productRegistryNextChange(item.entry, item.value, next == nil)
		if err != nil {
			return err
		}
		changes = append(changes, change)
	}
	return productRegistryWriteMutation(ctx, store, previous.fence, changes, event)
}
