// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const (
	productRegistryTable      = "product_registry_by_key"
	productRegistryID         = "global"
	productRegistryGuardKind  = "G"
	productRegistryAuthority  = "A"
	productRegistryListing    = "L"
	productRegistryName       = "N"
	productRegistryUID        = "U"
	productRegistryProgress   = "P"
	productRegistryRecovering = "RECOVERING"
	productRegistryActive     = "ACTIVE"
	productRegistryCleaning   = "CLEANING"
	productRegistryMaxChanges = 8
)

type productRegistryFence struct {
	Generation int64
	Owner      gocql.UUID
	Phase      string
}

func validateProductRegistryFence(f productRegistryFence) error {
	if f.Generation < 1 ||
		(f.Phase == productRegistryActive && f.Owner != (gocql.UUID{})) ||
		(f.Phase == productRegistryCleaning && f.Owner != (gocql.UUID{})) ||
		(f.Phase == productRegistryRecovering && f.Owner == (gocql.UUID{})) ||
		(f.Phase != productRegistryActive && f.Phase != productRegistryRecovering && f.Phase != productRegistryCleaning) {
		return datastore.ErrRepairRequired
	}
	return nil
}

type productRegistryKey struct {
	Kind string
	Key  string
}

type productRegistryEntry struct {
	Key       productRegistryKey
	Version   int64
	Payload   []byte
	Tombstone bool
}

// An absent preimage is represented by a zero version. Authority and claim
// deletions write tombstones; live listing entries are removed separately.
type productRegistryChange struct {
	Entry           productRegistryEntry
	Expected        int64
	ExpectedPayload []byte
}

type productRegistryStatement struct {
	CQL  string
	Args []any
}

type productRegistryExecutor func(context.Context, []productRegistryStatement) (bool, error)

func productRegistryAuthorityKey(namespaceUID, uid gocql.UUID, created time.Time) (productRegistryKey, error) {
	if namespaceUID == (gocql.UUID{}) || uid == (gocql.UUID{}) || created.IsZero() ||
		!created.Equal(created.UTC().Truncate(time.Millisecond)) {
		return productRegistryKey{}, datastore.ErrInvalidArgument
	}
	// Unsigned lexical order is the inverse of signed timestamp order.
	descTime := ^(uint64(created.UnixMilli()) ^ (uint64(1) << 63))
	return productRegistryKey{productRegistryAuthority,
		fmt.Sprintf("%s/%02d/%016x/%s", namespaceUID.String(), productNamespaceShard(uid.String()), descTime, productRegistryDescendingUUID(uid))}, nil
}

func productRegistryDescendingUUID(uid gocql.UUID) string {
	// Scylla's UUIDType orders by UUID version, then v1 timestamp, then bytes.
	var key [25]byte
	key[0] = uid[6] >> 4
	if key[0] == 1 {
		for i, index := range [...]int{6, 7, 4, 5, 0, 1, 2, 3} {
			key[i+1] = uid[index]
		}
	}
	copy(key[9:], uid[:])
	for i := range key {
		key[i] = ^key[i]
	}
	return hex.EncodeToString(key[:])
}

func productRegistryNameKey(namespaceUID gocql.UUID, name string) (productRegistryKey, error) {
	if namespaceUID == (gocql.UUID{}) || name == "" || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return productRegistryKey{}, datastore.ErrInvalidArgument
	}
	return productRegistryKey{productRegistryName, namespaceUID.String() + "/" + name}, nil
}

func productRegistryUIDKey(uid gocql.UUID) (productRegistryKey, error) {
	if uid == (gocql.UUID{}) {
		return productRegistryKey{}, datastore.ErrInvalidArgument
	}
	return productRegistryKey{productRegistryUID, uid.String()}, nil
}

func validateProductRegistryChange(change productRegistryChange) error {
	if change.Entry.Key.Kind != productRegistryAuthority && change.Entry.Key.Kind != productRegistryName &&
		change.Entry.Key.Kind != productRegistryUID && change.Entry.Key.Kind != productRegistryProgress {
		return datastore.ErrInvalidArgument
	}
	if change.Entry.Key.Key == "" || change.Expected < 0 || change.Expected == math.MaxInt64 ||
		change.Entry.Version != change.Expected+1 {
		return datastore.ErrInvalidArgument
	}
	if change.Expected > 0 && change.Entry.Key.Kind == productRegistryProgress &&
		strings.HasPrefix(change.Entry.Key.Key, productRegistryListingCheckpointPrefix) && len(change.ExpectedPayload) == 0 {
		return datastore.ErrInvalidArgument
	}
	return nil
}

func productRegistryGuardStatement(f productRegistryFence) productRegistryStatement {
	return productRegistryStatement{
		CQL: "UPDATE " + productRegistryTable + " SET fence_generation=? WHERE registry_id=? AND entry_kind=? AND entry_key=? " +
			"IF fence_generation=? AND fence_owner=? AND fence_phase=?",
		Args: []any{f.Generation, productRegistryID, productRegistryGuardKind, "", f.Generation, f.Owner, f.Phase},
	}
}

func productRegistryChangeStatement(change productRegistryChange) productRegistryStatement {
	entry := change.Entry
	ttl := ""
	if entry.Key.Kind == productRegistryProgress && strings.HasPrefix(entry.Key.Key, productRegistryListingCheckpointPrefix) {
		ttl = fmt.Sprintf(" USING TTL %d", productRegistryListingCheckpointTTL)
	}
	if change.Expected == 0 {
		return productRegistryStatement{
			CQL: "INSERT INTO " + productRegistryTable +
				" (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?) IF NOT EXISTS" + ttl,
			Args: []any{productRegistryID, entry.Key.Kind, entry.Key.Key, entry.Version, entry.Payload, entry.Tombstone},
		}
	}
	statement := productRegistryStatement{
		CQL: "UPDATE " + productRegistryTable + ttl + " SET version=?,payload=?,tombstone=? " +
			"WHERE registry_id=? AND entry_kind=? AND entry_key=? IF version=?",
		Args: []any{entry.Version, entry.Payload, entry.Tombstone, productRegistryID, entry.Key.Kind, entry.Key.Key, change.Expected},
	}
	if ttl != "" {
		// Expired checkpoints can restart versions. Fence the observed proof too,
		// so a recreated checkpoint with newer progress cannot suffer version ABA.
		statement.CQL += " AND payload=?"
		statement.Args = append(statement.Args, change.ExpectedPayload)
	}
	return statement
}

func applyProductRegistryChanges(ctx context.Context, fence productRegistryFence, changes []productRegistryChange, execute productRegistryExecutor) error {
	if err := validateProductRegistryFence(fence); err != nil {
		return err
	}
	if len(changes) == 0 || len(changes) > productRegistryMaxChanges || execute == nil {
		return datastore.ErrInvalidArgument
	}
	statements := []productRegistryStatement{productRegistryGuardStatement(fence)}
	seen := make(map[productRegistryKey]struct{}, len(changes))
	for _, change := range changes {
		if err := validateProductRegistryChange(change); err != nil {
			return err
		}
		if _, exists := seen[change.Entry.Key]; exists {
			return datastore.ErrInvalidArgument
		}
		seen[change.Entry.Key] = struct{}{}
		entry := change.Entry
		statements = append(statements, productRegistryChangeStatement(change))
		if entry.Key.Kind == productRegistryAuthority {
			if entry.Tombstone {
				statements = append(statements, productRegistryStatement{
					CQL:  "DELETE FROM " + productRegistryTable + " WHERE registry_id=? AND entry_kind=? AND entry_key=?",
					Args: []any{productRegistryID, productRegistryListing, entry.Key.Key},
				})
			} else {
				statements = append(statements, productRegistryStatement{
					CQL: "INSERT INTO " + productRegistryTable +
						" (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
					Args: []any{productRegistryID, productRegistryListing, entry.Key.Key, entry.Version, entry.Payload, false},
				})
			}
		}
	}
	applied, err := execute(ctx, statements)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

// Repair only the derived row, conditional on the exact authority version and
// registry fence. A null version guards the absence of an authority row.
func repairProductRegistryListing(ctx context.Context, fence productRegistryFence, key productRegistryKey, authority productRegistryEntry, execute productRegistryExecutor) error {
	return repairProductRegistryListingWithProgress(ctx, fence, key, authority, nil, execute)
}

func repairProductRegistryListingWithProgress(ctx context.Context, fence productRegistryFence, key productRegistryKey, authority productRegistryEntry, progress *productRegistryChange, execute productRegistryExecutor) error {
	if validateProductRegistryFence(fence) != nil || (fence.Phase != productRegistryRecovering && fence.Phase != productRegistryActive) ||
		key.Kind != productRegistryAuthority || key.Key == "" || execute == nil ||
		authority.Version < 0 || (authority.Version != 0 && authority.Key != key) ||
		(progress != nil && (progress.Entry.Key.Kind != productRegistryProgress || validateProductRegistryChange(*progress) != nil)) {
		return datastore.ErrInvalidArgument
	}
	var version any
	if authority.Version != 0 {
		version = authority.Version
		if !authority.Tombstone {
			if _, err := productRegistryDecodeAuthority(authority); err != nil {
				return datastore.ErrRepairRequired
			}
		}
	}
	statements := []productRegistryStatement{
		productRegistryGuardStatement(fence),
		{
			CQL:  "UPDATE " + productRegistryTable + " SET version=? WHERE registry_id=? AND entry_kind=? AND entry_key=? IF version=?",
			Args: []any{version, productRegistryID, key.Kind, key.Key, version},
		},
	}
	if authority.Version == 0 || authority.Tombstone {
		statements = append(statements, productRegistryStatement{
			CQL:  "DELETE FROM " + productRegistryTable + " WHERE registry_id=? AND entry_kind=? AND entry_key=?",
			Args: []any{productRegistryID, productRegistryListing, key.Key},
		})
	} else {
		statements = append(statements, productRegistryStatement{
			CQL: "INSERT INTO " + productRegistryTable +
				" (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
			Args: []any{productRegistryID, productRegistryListing, key.Key, authority.Version, authority.Payload, false},
		})
	}
	if progress != nil {
		statements = append(statements, productRegistryChangeStatement(*progress))
	}
	applied, err := execute(ctx, statements)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func advanceProductRegistryFence(ctx context.Context, previous, next productRegistryFence, execute productRegistryExecutor) error {
	if err := validateProductRegistryFence(previous); err != nil {
		return err
	}
	if err := validateProductRegistryFence(next); err != nil {
		return err
	}
	takeover := previous.Phase != productRegistryCleaning && next.Phase == productRegistryRecovering && previous.Generation < math.MaxInt64 &&
		next.Generation == previous.Generation+1 && next.Owner != previous.Owner
	if !takeover || execute == nil {
		return datastore.ErrInvalidArgument
	}
	statement := productRegistryStatement{
		CQL: "UPDATE " + productRegistryTable + " SET fence_generation=?,fence_owner=?,fence_phase=? " +
			"WHERE registry_id=? AND entry_kind=? AND entry_key=? IF fence_generation=? AND fence_owner=? AND fence_phase=?",
		Args: []any{next.Generation, next.Owner, next.Phase, productRegistryID, productRegistryGuardKind, "",
			previous.Generation, previous.Owner, previous.Phase},
	}
	applied, err := execute(ctx, []productRegistryStatement{statement})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) executeProductRegistryBatch(ctx context.Context, statements []productRegistryStatement) (bool, error) {
	batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.DefaultTimestamp(false)
	batch.SetConsistency(gocql.Quorum)
	batch.SerialConsistency(gocql.Serial)
	for _, statement := range statements {
		batch.Query(statement.CQL, statement.Args...)
	}
	applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
	if iter != nil {
		err = errors.Join(err, iter.Close())
	}
	return applied, err
}

// Accepted mutation continuations use their intent and sink fences.
func (s *scyllaDatastore) writeProductRegistry(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	if err := requireProductDirtyCertificateAdmission(s.productAlphaEnabled); err != nil {
		return err
	}
	if fence.Phase != productRegistryActive {
		return datastore.ErrConflict
	}
	return applyProductRegistryChanges(ctx, fence, changes, s.executeProductRegistryBatch)
}

func (s *scyllaDatastore) recoverProductRegistry(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	if fence.Phase != productRegistryRecovering {
		return datastore.ErrConflict
	}
	return applyProductRegistryChanges(ctx, fence, changes, s.executeProductRegistryBatch)
}

func (s *scyllaDatastore) readProductRegistryFence(ctx context.Context) (productRegistryFence, error) {
	var fence productRegistryFence
	err := s.session.Session.Query("SELECT fence_generation,fence_owner,fence_phase FROM "+productRegistryTable+
		" WHERE registry_id=? AND entry_kind=? AND entry_key=?", productRegistryID, productRegistryGuardKind, "").
		WithContext(ctx).Consistency(gocql.Serial).Scan(&fence.Generation, &fence.Owner, &fence.Phase)
	if errors.Is(err, gocql.ErrNotFound) {
		return productRegistryFence{}, datastore.ErrNotFound
	}
	if err != nil {
		return productRegistryFence{}, err
	}
	return fence, validateProductRegistryFence(fence)
}

func (s *scyllaDatastore) initializeProductRegistry(ctx context.Context, owner gocql.UUID) (bool, error) {
	if owner == (gocql.UUID{}) {
		return false, datastore.ErrInvalidArgument
	}
	return s.executeProductRegistryBatch(ctx, []productRegistryStatement{{
		CQL: "INSERT INTO " + productRegistryTable +
			" (registry_id,entry_kind,entry_key,fence_generation,fence_owner,fence_phase,version) VALUES (?,?,?,?,?,?,?) IF NOT EXISTS",
		Args: []any{productRegistryID, productRegistryGuardKind, "", int64(1), owner, productRegistryRecovering, int64(1)},
	}})
}

func (s *scyllaDatastore) readProductRegistryEntry(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	var entry productRegistryEntry
	entry.Key = key
	err := s.session.Session.Query("SELECT version,payload,tombstone FROM "+productRegistryTable+
		" WHERE registry_id=? AND entry_kind=? AND entry_key=?", productRegistryID, key.Kind, key.Key).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&entry.Version, &entry.Payload, &entry.Tombstone)
	if errors.Is(err, gocql.ErrNotFound) {
		return productRegistryEntry{}, datastore.ErrNotFound
	}
	if err != nil {
		return productRegistryEntry{}, err
	}
	if entry.Version < 1 {
		return productRegistryEntry{}, datastore.ErrRepairRequired
	}
	return entry, nil
}

// The caller supplies exclusive bounds so shard scans can resume without
// depending on opaque driver paging state.
func (s *scyllaDatastore) readProductRegistryPage(ctx context.Context, kind, after, before string, limit int) ([]productRegistryEntry, error) {
	if (kind != productRegistryAuthority && kind != productRegistryName && kind != productRegistryUID &&
		kind != productRegistryProgress) || after >= before || limit < 1 || limit > 256 {
		return nil, datastore.ErrInvalidArgument
	}
	iter := s.session.Session.Query("SELECT entry_key,version,payload,tombstone FROM "+productRegistryTable+
		" WHERE registry_id=? AND entry_kind=? AND entry_key>? AND entry_key<? LIMIT ?",
		productRegistryID, kind, after, before, limit).
		WithContext(ctx).Consistency(gocql.Quorum).Iter()
	var entries []productRegistryEntry
	for {
		entry := productRegistryEntry{Key: productRegistryKey{Kind: kind}}
		if !iter.Scan(&entry.Key.Key, &entry.Version, &entry.Payload, &entry.Tombstone) {
			break
		}
		if entry.Key.Key == "" || entry.Version < 1 {
			return nil, errors.Join(datastore.ErrRepairRequired, iter.Close())
		}
		entries = append(entries, entry)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return entries, nil
}
