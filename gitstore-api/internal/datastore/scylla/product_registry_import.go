// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

var productRegistryImportKey = productRegistryKey{productRegistryProgress, "retained-import"}

type productRegistryImportPhase int

const (
	productRegistryImportAuthority productRegistryImportPhase = iota + 1
	productRegistryImportNames
	productRegistryImportUIDs
	productRegistryVerifyAuthority
	productRegistryVerifyNames
	productRegistryVerifyUIDs
	productRegistryCountAuthority
	productRegistryCountNames
	productRegistryCountUIDs
	productRegistryCountListing
	productRegistryImportComplete
)

const productRegistryListingRevision = 1

type productRegistryImportProgress struct {
	Phase           productRegistryImportPhase `json:"phase"`
	Cursor          []byte                     `json:"cursor,omitempty"`
	After           string                     `json:"after,omitempty"`
	Source          [3]int64                   `json:"source"`
	Target          [3]int64                   `json:"target"`
	ListingRevision int                        `json:"listing_revision,omitempty"`
	ListingCount    int64                      `json:"listing_count,omitempty"`
}

func validateProductRegistryImportProgress(p productRegistryImportProgress) error {
	if p.Phase < productRegistryImportAuthority || p.Phase > productRegistryImportComplete ||
		(p.Phase < productRegistryCountAuthority && p.After != "") ||
		(p.Phase >= productRegistryCountAuthority && len(p.Cursor) != 0) ||
		(p.Phase == productRegistryImportComplete && p.After != "") ||
		len(p.Cursor) > productListingProjectionMaxCursor || p.ListingRevision < 0 ||
		p.ListingRevision > productRegistryListingRevision || p.ListingCount < 0 ||
		p.ListingCount > p.Target[0] {
		return datastore.ErrRepairRequired
	}
	for i := range p.Source {
		if p.Source[i] < 0 || p.Target[i] < 0 || p.Target[i] > p.Source[i] {
			return datastore.ErrRepairRequired
		}
		if p.Phase == productRegistryImportComplete && p.Source[i] != p.Target[i] {
			return datastore.ErrRepairRequired
		}
	}
	if p.Phase == productRegistryImportComplete &&
		(p.ListingRevision != productRegistryListingRevision || p.ListingCount != p.Target[0]) {
		return datastore.ErrRepairRequired
	}
	return nil
}

type productRegistryImportedClaim struct {
	NamespaceUID      gocql.UUID `json:"namespace_uid"`
	UID               gocql.UUID `json:"uid"`
	Name              string     `json:"name"`
	CreationTimestamp time.Time  `json:"creation_timestamp"`
	Generation        int64      `json:"generation"`
	Operation         string     `json:"operation"`
	State             string     `json:"state"`
	LeaseEpoch        *int64     `json:"lease_epoch"`
	LeaseOwner        *string    `json:"lease_owner"`
	BirthIdentity     *string    `json:"birth_identity,omitempty"`
	BirthVersion      *string    `json:"birth_version,omitempty"`
	DeleteSettled     bool       `json:"delete_settled,omitempty"`
}

func validateProductRegistryImportedClaim(c productRegistryImportedClaim) error {
	if c.NamespaceUID == (gocql.UUID{}) || c.UID == (gocql.UUID{}) || c.Name == "" ||
		c.CreationTimestamp.IsZero() || c.Generation < 1 || c.Operation == "" ||
		(c.State != "LIVE" && c.State != "RELEASED") || (c.DeleteSettled && c.State != "RELEASED") ||
		(c.BirthIdentity == nil) != (c.BirthVersion == nil) ||
		(c.LeaseEpoch == nil) != (c.LeaseOwner == nil) ||
		(c.LeaseEpoch != nil && (*c.LeaseEpoch < 1 || *c.LeaseOwner == "")) {
		return datastore.ErrRepairRequired
	}
	return nil
}

type productRegistryImportRecord struct {
	key       productRegistryKey
	payload   []byte
	tombstone bool
	row       *productRow
	claim     *productRegistryImportedClaim
}

type productRegistryImportStore interface {
	load(context.Context) (productRegistryImportProgress, int64, error)
	source(context.Context, productRegistryImportPhase, []byte) (*productRegistryImportRecord, []byte, error)
	checkRecord(context.Context, productRegistryFence, productRegistryImportRecord) error
	checkFence(context.Context, productRegistryFence) error
	count(context.Context, productRegistryFence, string, string) (string, bool, bool, error)
	save(context.Context, productRegistryFence, productRegistryImportProgress, int64, *productRegistryImportRecord) error
}

func productRegistryImportKind(phase productRegistryImportPhase) (string, int, error) {
	switch phase {
	case productRegistryImportAuthority, productRegistryVerifyAuthority, productRegistryCountAuthority:
		return productRegistryAuthority, 0, nil
	case productRegistryImportNames, productRegistryVerifyNames, productRegistryCountNames:
		return productRegistryName, 1, nil
	case productRegistryImportUIDs, productRegistryVerifyUIDs, productRegistryCountUIDs:
		return productRegistryUID, 2, nil
	default:
		return "", 0, datastore.ErrRepairRequired
	}
}

// Each copied row and its next paging state share the registry CAS batch.
// Source verification and a separate target count detect missing or extra rows.
func advanceProductRegistryImport(ctx context.Context, fence productRegistryFence, store productRegistryImportStore) (bool, error) {
	if validateProductRegistryFence(fence) != nil || fence.Phase != productRegistryRecovering || store == nil {
		return false, datastore.ErrConflict
	}
	progress, revision, err := store.load(ctx)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, store.save(ctx, fence, productRegistryImportProgress{Phase: productRegistryImportAuthority,
			ListingRevision: productRegistryListingRevision}, 0, nil)
	}
	if err != nil {
		return false, err
	}
	if revision < 1 || validateProductRegistryImportProgress(progress) != nil {
		return false, datastore.ErrRepairRequired
	}
	if progress.ListingRevision == 0 {
		return false, store.save(ctx, fence, productRegistryImportProgress{Phase: productRegistryImportAuthority,
			ListingRevision: productRegistryListingRevision}, revision, nil)
	}
	if progress.Phase == productRegistryImportComplete {
		if err := store.checkFence(ctx, fence); err != nil {
			return false, err
		}
		return true, nil
	}
	if progress.Phase == productRegistryCountListing {
		next, found, include, err := store.count(ctx, fence, productRegistryListing, progress.After)
		if err != nil {
			return false, err
		}
		if found {
			if !include || next <= progress.After || progress.ListingCount >= progress.Target[0] {
				return false, datastore.ErrRepairRequired
			}
			progress.ListingCount++
			progress.After = next
		} else {
			if progress.ListingCount != progress.Target[0] {
				return false, datastore.ErrRepairRequired
			}
			progress.After = ""
			progress.Phase = productRegistryImportComplete
		}
		return false, store.save(ctx, fence, progress, revision, nil)
	}
	kind, index, err := productRegistryImportKind(progress.Phase)
	if err != nil {
		return false, err
	}
	if progress.Phase < productRegistryCountAuthority {
		record, next, err := store.source(ctx, progress.Phase, progress.Cursor)
		if err != nil {
			return false, err
		}
		if len(next) != 0 && bytes.Equal(next, progress.Cursor) {
			return false, datastore.ErrRepairRequired
		}
		if record != nil {
			if record.key.Kind != kind {
				return false, datastore.ErrRepairRequired
			}
			if progress.Phase >= productRegistryVerifyAuthority {
				if err := store.checkRecord(ctx, fence, *record); err != nil {
					return false, err
				}
				if progress.Source[index] == math.MaxInt64 {
					return false, datastore.ErrRepairRequired
				}
				progress.Source[index]++
				record = nil
			}
		}
		progress.Cursor = next
		if len(next) == 0 {
			progress.Phase++
		}
		return false, store.save(ctx, fence, progress, revision, record)
	}
	next, found, include, err := store.count(ctx, fence, kind, progress.After)
	if err != nil {
		return false, err
	}
	if found {
		if next <= progress.After || (include && progress.Target[index] == math.MaxInt64) {
			return false, datastore.ErrRepairRequired
		}
		if include {
			progress.Target[index]++
		}
		if progress.Target[index] > progress.Source[index] {
			return false, datastore.ErrRepairRequired
		}
		progress.After = next
	} else {
		if progress.Target[index] != progress.Source[index] {
			return false, datastore.ErrRepairRequired
		}
		progress.After = ""
		progress.Phase++
	}
	return false, store.save(ctx, fence, progress, revision, nil)
}

type scyllaProductRegistryImportStore struct{ store *scyllaDatastore }

func (s scyllaProductRegistryImportStore) checkFence(ctx context.Context, fence productRegistryFence) error {
	return (scyllaProductRegistrySourceBarrierStore{store: s.store}).check(ctx, fence)
}

func (s scyllaProductRegistryImportStore) load(ctx context.Context) (productRegistryImportProgress, int64, error) {
	entry, err := s.store.readProductRegistryEntry(ctx, productRegistryImportKey)
	if err != nil {
		return productRegistryImportProgress{}, 0, err
	}
	var progress productRegistryImportProgress
	if entry.Tombstone || json.Unmarshal(entry.Payload, &progress) != nil || validateProductRegistryImportProgress(progress) != nil {
		return progress, 0, datastore.ErrRepairRequired
	}
	return progress, entry.Version, nil
}

func (s scyllaProductRegistryImportStore) count(ctx context.Context, fence productRegistryFence, kind, after string) (string, bool, bool, error) {
	var key string
	var tombstone bool
	var version int64
	var payload []byte
	statement := "SELECT entry_key,version,payload,tombstone FROM " + productRegistryTable + " WHERE registry_id=? AND entry_kind=?"
	args := []any{productRegistryID, kind}
	if after != "" {
		statement += " AND entry_key>?"
		args = append(args, after)
	}
	err := s.store.session.Session.Query(statement+" LIMIT 1", args...).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&key, &version, &payload, &tombstone)
	if errors.Is(err, gocql.ErrNotFound) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	if key <= after || (kind != productRegistryListing && version < 1) {
		return "", false, false, datastore.ErrRepairRequired
	}
	if kind == productRegistryListing {
		authority, err := s.store.readProductRegistryEntry(ctx, productRegistryKey{productRegistryAuthority, key})
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return "", false, false, err
		}
		if errors.Is(err, datastore.ErrNotFound) || version < 1 || tombstone || authority.Tombstone || authority.Version != version || !bytes.Equal(authority.Payload, payload) {
			if err := repairProductRegistryListing(ctx, fence, productRegistryKey{productRegistryAuthority, key}, authority, s.store.executeProductRegistryBatch); err != nil {
				return "", false, false, err
			}
			return "", false, false, datastore.ErrConflict
		}
	}
	return key, true, kind != productRegistryAuthority || !tombstone, nil
}

func (s scyllaProductRegistryImportStore) save(ctx context.Context, fence productRegistryFence, progress productRegistryImportProgress, revision int64, record *productRegistryImportRecord) error {
	changes, err := prepareProductRegistryImportChanges(ctx, scyllaProductRegistryRecoveryStore{store: s.store}, progress, revision, record)
	if err != nil {
		return err
	}
	err = s.store.recoverProductRegistry(ctx, fence, changes)
	if !errors.Is(err, datastore.ErrConflict) || record == nil {
		return err
	}
	if (record.key.Kind == productRegistryName || record.key.Kind == productRegistryUID) &&
		len(changes) > 1 && changes[len(changes)-1].Expected > 0 {
		return err
	}
	_, currentRevision, readErr := s.load(ctx)
	if readErr != nil || currentRevision != revision {
		return errors.Join(err, readErr)
	}
	currentFence, readErr := s.store.readProductRegistryFence(ctx)
	if readErr != nil || currentFence != fence {
		return errors.Join(err, readErr)
	}
	_, readErr = s.store.readProductRegistryEntry(ctx, record.key)
	if readErr == nil {
		return datastore.ErrRepairRequired
	}
	if errors.Is(readErr, datastore.ErrNotFound) {
		return err
	}
	return errors.Join(err, readErr)
}

func prepareProductRegistryImportChanges(ctx context.Context, registry productRegistryAuthorityStore, progress productRegistryImportProgress, revision int64, record *productRegistryImportRecord) ([]productRegistryChange, error) {
	if revision < 0 || revision == math.MaxInt64 || validateProductRegistryImportProgress(progress) != nil {
		return nil, datastore.ErrRepairRequired
	}
	raw, err := json.Marshal(progress)
	if err != nil {
		return nil, err
	}
	changes := []productRegistryChange{{Expected: revision, Entry: productRegistryEntry{
		Key: productRegistryImportKey, Version: revision + 1, Payload: raw,
	}}}
	if record != nil {
		existing, err := productRegistryReadOptional(ctx, registry, record.key)
		if err != nil {
			return nil, err
		}
		if existing.Version == math.MaxInt64 {
			return nil, datastore.ErrRepairRequired
		}
		payload := record.payload
		if existing.Version != 0 {
			var proof []productRegistryChange
			payload, proof, _, err = prepareProductRegistryRetainedClaim(ctx, registry, existing, *record)
			if err != nil {
				return nil, err
			}
			changes = append(changes, proof...)
		}
		changes = append(changes, productRegistryChange{Expected: existing.Version, Entry: productRegistryEntry{
			Key: record.key, Version: existing.Version + 1, Payload: payload, Tombstone: record.tombstone,
		}})
	}
	return changes, nil
}

func prepareProductRegistryRetainedClaim(ctx context.Context, store productRegistryAuthorityStore,
	existing productRegistryEntry, record productRegistryImportRecord,
) ([]byte, []productRegistryChange, bool, error) {
	payload, proof, err := productRegistryRestoreSettledClaim(ctx, store, existing)
	if err != nil {
		return nil, nil, false, err
	}
	restored := existing
	restored.Payload = payload
	matches := productRegistryImportedEntryMatches(restored, record)
	if !matches {
		additional, err := reconcileProductRegistryImportedClaim(ctx, store, restored, record)
		if err != nil {
			return nil, nil, false, err
		}
		for _, change := range additional {
			if len(proof) > 0 && proof[0].Entry.Key == change.Entry.Key {
				if proof[0].Expected != change.Expected || !bytes.Equal(proof[0].Entry.Payload, change.Entry.Payload) {
					return nil, nil, false, datastore.ErrConflict
				}
				continue
			}
			proof = append(proof, change)
		}
	} else if record.key.Kind == productRegistryUID {
		payload, err = productRegistryImportMergedPayload(restored, record)
		if err != nil {
			return nil, nil, false, err
		}
	}
	return payload, proof, matches, nil
}

// A later aborted create can release a physical claim without replacing the
// prior registry tombstone. Import runs behind the drained source barrier;
// immutable abort records fence delayed registry creates. A released
// claim can retain its final recovery lease: the intent has drained and the
// lease remains part of the physical claim's CAS fence, not a live holder.
func reconcileProductRegistryImportedClaim(ctx context.Context, store productRegistryAuthorityStore,
	existing productRegistryEntry, record productRegistryImportRecord,
) ([]productRegistryChange, error) {
	if existing.Key != record.key ||
		(record.key.Kind != productRegistryName && record.key.Kind != productRegistryUID) ||
		!existing.Tombstone || !record.tombstone {
		return nil, datastore.ErrRepairRequired
	}
	old, err := productRegistryDecodeClaim(existing)
	if err != nil {
		return nil, err
	}
	source, err := productRegistryDecodeClaim(productRegistryEntry{
		Key: record.key, Version: 1, Payload: record.payload, Tombstone: true,
	})
	if err != nil {
		return nil, err
	}
	if source.DeleteSettled ||
		(record.key.Kind == productRegistryName && (old.NamespaceUID != source.NamespaceUID || old.Name != source.Name)) ||
		old.Operation == source.Operation {
		return nil, datastore.ErrRepairRequired
	}
	aborted, err := productRegistryCreateWasAborted(ctx, store, source)
	if err != nil {
		return nil, err
	}
	if !aborted {
		return nil, datastore.ErrRepairRequired
	}
	if !old.DeleteSettled {
		aborted, err := productRegistryCreateWasAborted(ctx, store, old)
		if err != nil {
			return nil, err
		}
		if !aborted {
			return nil, datastore.ErrRepairRequired
		}
		return nil, nil
	}
	if record.key.Kind == productRegistryUID {
		return nil, nil
	}
	peer, found, err := productRegistrySettledDeletePeer(ctx, store, record.key.Kind, old)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, datastore.ErrRepairRequired
	}
	return []productRegistryChange{peer}, nil
}

func productRegistryImportMergedPayload(existing productRegistryEntry, record productRegistryImportRecord) ([]byte, error) {
	if !productRegistryImportedEntryMatches(existing, record) {
		return nil, datastore.ErrRepairRequired
	}
	if existing.Key.Kind != productRegistryUID {
		return existing.Payload, nil
	}
	current, err := productRegistryDecodeClaim(existing)
	if err != nil {
		return nil, err
	}
	source, err := productRegistryDecodeClaim(productRegistryEntry{
		Key: record.key, Version: 1, Payload: record.payload, Tombstone: record.tombstone,
	})
	if err != nil {
		return nil, err
	}
	if current.BirthIdentity != nil || source.BirthIdentity == nil {
		return existing.Payload, nil
	}
	current.BirthIdentity, current.BirthVersion = source.BirthIdentity, source.BirthVersion
	return json.Marshal(current)
}

func (s scyllaProductRegistryImportStore) checkRecord(ctx context.Context, fence productRegistryFence, record productRegistryImportRecord) error {
	entry, err := s.store.readProductRegistryEntry(ctx, record.key)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	payload, proof, matches, err := prepareProductRegistryRetainedClaim(ctx, scyllaProductRegistryRecoveryStore{store: s.store}, entry, record)
	if err != nil {
		return err
	}
	if !matches || !bytes.Equal(payload, entry.Payload) || len(proof) != 0 {
		if entry.Version == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		updated := entry
		updated.Version++
		updated.Payload = payload
		changes := []productRegistryChange{{Expected: entry.Version, Entry: updated}}
		if err := s.store.recoverProductRegistry(ctx, fence, append(changes, proof...)); err != nil {
			return err
		}
		if matches {
			return datastore.ErrConflict
		}
		return nil
	}
	if record.row != nil {
		if !record.tombstone {
			listing, err := s.store.readProductRegistryEntry(ctx, productRegistryKey{productRegistryListing, record.key.Key})
			if err != nil && !errors.Is(err, datastore.ErrNotFound) && !errors.Is(err, datastore.ErrRepairRequired) {
				return err
			}
			if err != nil || listing.Tombstone || listing.Version != entry.Version || !bytes.Equal(listing.Payload, entry.Payload) {
				if err := repairProductRegistryListing(ctx, fence, record.key, entry, s.store.executeProductRegistryBatch); err != nil {
					return err
				}
				return datastore.ErrConflict
			}
		}
		return s.checkAuthorityClaims(ctx, record.row)
	}

	if record.claim != nil && !record.tombstone {
		return s.checkClaimAuthority(ctx, *record.claim)
	}
	return nil
}

func productRegistryImportedEntryMatches(entry productRegistryEntry, record productRegistryImportRecord) bool {
	if entry.Key != record.key || entry.Version < 1 || entry.Tombstone != record.tombstone {
		return false
	}
	if bytes.Equal(entry.Payload, record.payload) {
		return true
	}
	source := productRegistryEntry{Key: record.key, Version: 1, Payload: record.payload, Tombstone: record.tombstone}
	switch record.key.Kind {
	case productRegistryAuthority:
		current, err := productRegistryDecodeAuthority(entry)
		if err != nil {
			return false
		}
		imported, err := productRegistryDecodeAuthority(source)
		if err != nil {
			return false
		}
		return reflect.DeepEqual(current.RetirementIdentity, imported.RetirementIdentity) &&
			reflect.DeepEqual(current.RetirementOperation, imported.RetirementOperation) &&
			reflect.DeepEqual(current.RetirementNameGeneration, imported.RetirementNameGeneration) &&
			reflect.DeepEqual(current.RetirementUIDGeneration, imported.RetirementUIDGeneration) &&
			reflect.DeepEqual(current.RetirementEpoch, imported.RetirementEpoch) &&
			reflect.DeepEqual(current.RetirementOwner, imported.RetirementOwner) &&
			productRegistryCreateProjectionMatches(&current.productRow, &imported.productRow, current.MutationOperationID)
	case productRegistryName, productRegistryUID:
		current, err := productRegistryDecodeClaim(entry)
		if err != nil {
			return false
		}
		imported, err := productRegistryDecodeClaim(source)
		// Claim generations and recovery leases fence their own tables; registry
		// entries use their independent CAS versions and retain their payload.
		// Registry-created UID claims omit the physical projection's birth proof;
		// when the registry does carry one, it must still match the source.
		birthMatches := current.BirthIdentity == nil && current.BirthVersion == nil ||
			reflect.DeepEqual(current.BirthIdentity, imported.BirthIdentity) &&
				reflect.DeepEqual(current.BirthVersion, imported.BirthVersion)
		return err == nil && current.NamespaceUID == imported.NamespaceUID && current.UID == imported.UID &&
			current.Name == imported.Name && scyllaTimestampEqual(current.CreationTimestamp, imported.CreationTimestamp) &&
			current.State == imported.State && (current.State != "RELEASED" || current.Operation == imported.Operation) && birthMatches
	default:
		return false
	}
}
