// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productRegistrySourceRow struct {
	namespace     gocql.UUID
	shard         int8
	uid           *gocql.UUID
	created       *time.Time
	name          *string
	generation    *int64
	operation     *string
	state         *string
	leaseEpoch    *int64
	leaseOwner    *string
	birthIdentity *string
	birthVersion  *string
}

type productRegistryImportedAuthority struct {
	productRow
	RetirementIdentity       *string `db:"product_retirement_identity" json:"retirement_identity"`
	RetirementOperation      *string `db:"product_retirement_operation" json:"retirement_operation"`
	RetirementNameGeneration *int64  `db:"product_retirement_name_generation" json:"retirement_name_generation"`
	RetirementUIDGeneration  *int64  `db:"product_retirement_uid_generation" json:"retirement_uid_generation"`
	RetirementEpoch          *int64  `db:"product_retirement_epoch" json:"retirement_epoch"`
	RetirementOwner          *string `db:"product_retirement_owner" json:"retirement_owner"`
}

func (s scyllaProductRegistryImportStore) source(ctx context.Context, phase productRegistryImportPhase, cursor []byte) (*productRegistryImportRecord, []byte, error) {
	kind, _, err := productRegistryImportKind(phase)
	if err != nil || phase >= productRegistryCountAuthority {
		return nil, nil, datastore.ErrRepairRequired
	}
	var statement string
	switch kind {
	case productRegistryAuthority:
		statement = "SELECT namespace_uid,shard,creation_timestamp,uid FROM products_by_namespace_uid_shard"
	case productRegistryName:
		statement = "SELECT namespace_uid,claim_shard,normalized_name,owner_uid,creation_timestamp,generation,operation_id,state,lease_epoch,lease_owner FROM product_name_claims_by_key"
	case productRegistryUID:
		statement = "SELECT namespace_uid,uid,name,creation_timestamp,generation,operation_id,state,lease_epoch,lease_owner,birth_projection_identity,birth_projection_version FROM product_uid_claims_by_uid"
	}
	iter := s.store.session.Session.Query(statement).WithContext(ctx).Consistency(gocql.Quorum).
		PageSize(1).PageState(cursor).Prefetch(0).Iter()
	rows, next, err := readProductListingServerPage(func() (productRegistrySourceRow, bool) {
		var row productRegistrySourceRow
		var found bool
		switch kind {
		case productRegistryAuthority:
			found = iter.Scan(&row.namespace, &row.shard, &row.created, &row.uid)
		case productRegistryName:
			found = iter.Scan(&row.namespace, &row.shard, &row.name, &row.uid, &row.created,
				&row.generation, &row.operation, &row.state, &row.leaseEpoch, &row.leaseOwner)
		case productRegistryUID:
			found = iter.Scan(&row.namespace, &row.uid, &row.name, &row.created, &row.generation,
				&row.operation, &row.state, &row.leaseEpoch, &row.leaseOwner, &row.birthIdentity, &row.birthVersion)
		}
		return row, found
	}, iter.NumRows, iter.PageState, iter.Close, 1)
	if err != nil || len(rows) == 0 {
		return nil, next, err
	}
	raw := rows[0]
	if kind == productRegistryAuthority && raw.created == nil && raw.uid == nil {
		return nil, next, nil
	}
	if raw.namespace == (gocql.UUID{}) || raw.uid == nil || *raw.uid == (gocql.UUID{}) ||
		raw.created == nil || raw.created.IsZero() {
		return nil, nil, datastore.ErrRepairRequired
	}
	if kind == productRegistryAuthority {
		if raw.shard != productNamespaceShard(raw.uid.String()) {
			return nil, nil, datastore.ErrRepairRequired
		}
		var image productRegistryImportedAuthority
		err := s.store.session.Query(
			"SELECT "+productAuthorityColumns+",product_retirement_identity,product_retirement_operation,"+
				"product_retirement_name_generation,product_retirement_uid_generation,product_retirement_epoch,product_retirement_owner "+
				"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?", nil,
		).WithContext(ctx).Consistency(gocql.Serial).
			Bind(raw.namespace, raw.shard, *raw.created, *raw.uid).GetRelease(&image)
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, nil, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, nil, err
		}
		row := image.productRow
		if row.NamespaceUID != raw.namespace || row.UID != *raw.uid || row.Shard != raw.shard ||
			!scyllaTimestampEqual(row.CreationTimestamp, *raw.created) ||
			row.Namespace == "" || row.Name == "" || row.ResourceVersion == "" ||
			row.NamespaceState != "ACTIVE" || row.FenceGeneration < 1 ||
			row.MutationOperationID != "" || row.TranslationRetired != nil {
			return nil, nil, datastore.ErrRepairRequired
		}
		key, err := productRegistryAuthorityKey(row.NamespaceUID, row.UID, row.CreationTimestamp)
		if err != nil {
			return nil, nil, datastore.ErrRepairRequired
		}
		row = normalizeProductRegistryRow(row)
		image.productRow = row
		payload, err := json.Marshal(image)
		if err != nil {
			return nil, nil, err
		}
		return &productRegistryImportRecord{key: key, payload: payload, row: &row}, next, nil
	}
	record, err := readStableProductRegistrySourceClaim(ctx, kind, raw, s.readSourceClaim)
	if err != nil {
		return nil, nil, err
	}
	return record, next, nil
}

func (s scyllaProductRegistryImportStore) readSourceClaim(ctx context.Context, kind string, discovered productRegistrySourceRow) (productRegistrySourceRow, error) {
	var row productRegistrySourceRow
	if kind == productRegistryName && discovered.name != nil {
		err := s.store.session.Session.Query(
			"SELECT namespace_uid,claim_shard,normalized_name,owner_uid,creation_timestamp,generation,operation_id,state,lease_epoch,lease_owner "+
				"FROM product_name_claims_by_key WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
			discovered.namespace, discovered.shard, *discovered.name,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&row.namespace, &row.shard, &row.name, &row.uid,
			&row.created, &row.generation, &row.operation, &row.state, &row.leaseEpoch, &row.leaseOwner)
		return row, err
	}
	if kind == productRegistryUID && discovered.uid != nil {
		err := s.store.session.Session.Query(
			"SELECT namespace_uid,uid,name,creation_timestamp,generation,operation_id,state,lease_epoch,lease_owner,birth_projection_identity,birth_projection_version "+
				"FROM product_uid_claims_by_uid WHERE uid=?", *discovered.uid,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&row.namespace, &row.uid, &row.name, &row.created,
			&row.generation, &row.operation, &row.state, &row.leaseEpoch, &row.leaseOwner, &row.birthIdentity, &row.birthVersion)
		return row, err
	}
	return row, datastore.ErrRepairRequired
}

func readStableProductRegistrySourceClaim(ctx context.Context, kind string, discovered productRegistrySourceRow,
	read func(context.Context, string, productRegistrySourceRow) (productRegistrySourceRow, error),
) (*productRegistryImportRecord, error) {
	observed, err := productRegistryImportClaimRecord(kind, discovered)
	if err != nil {
		return nil, err
	}
	// The SERIAL point read resolves pending claim CAS operations. The
	// source barrier must still exclude later writes and undiscovered rows.
	current, err := read(ctx, kind, discovered)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, err
	}
	confirmed, err := productRegistryImportClaimRecord(kind, current)
	if err != nil {
		return nil, err
	}
	if observed.key != confirmed.key || observed.tombstone != confirmed.tombstone ||
		!bytes.Equal(observed.payload, confirmed.payload) {
		return nil, datastore.ErrProjectionNotReady
	}
	return confirmed, nil
}

func productRegistryImportClaimRecord(kind string, raw productRegistrySourceRow) (*productRegistryImportRecord, error) {
	if (kind != productRegistryName && kind != productRegistryUID) ||
		raw.namespace == (gocql.UUID{}) || raw.uid == nil || *raw.uid == (gocql.UUID{}) ||
		raw.created == nil || raw.created.IsZero() ||
		raw.name == nil || raw.generation == nil || raw.operation == nil || raw.state == nil ||
		(kind == productRegistryName && raw.shard != productNamespaceShard(*raw.name)) {
		return nil, datastore.ErrRepairRequired
	}
	claim := productRegistryImportedClaim{
		NamespaceUID: raw.namespace, UID: *raw.uid, Name: *raw.name, CreationTimestamp: *raw.created,
		Generation: *raw.generation, Operation: *raw.operation, State: *raw.state,
		LeaseEpoch: raw.leaseEpoch, LeaseOwner: raw.leaseOwner, BirthIdentity: raw.birthIdentity, BirthVersion: raw.birthVersion,
	}
	if err := validateProductRegistryImportedClaim(claim); err != nil {
		return nil, err
	}
	var key productRegistryKey
	var err error
	if kind == productRegistryName {
		key, err = productRegistryNameKey(claim.NamespaceUID, claim.Name)
	} else {
		key, err = productRegistryUIDKey(claim.UID)
	}
	if err != nil {
		return nil, datastore.ErrRepairRequired
	}
	payload, err := json.Marshal(claim)
	if err != nil {
		return nil, err
	}
	return &productRegistryImportRecord{key: key, payload: payload, tombstone: claim.State == "RELEASED", claim: &claim}, nil
}

func (s scyllaProductRegistryImportStore) readClaim(ctx context.Context, key productRegistryKey) (productRegistryImportedClaim, error) {
	var claim productRegistryImportedClaim
	entry, err := s.store.readProductRegistryEntry(ctx, key)
	if errors.Is(err, datastore.ErrNotFound) {
		return claim, datastore.ErrRepairRequired
	}
	if err != nil {
		return claim, err
	}
	if json.Unmarshal(entry.Payload, &claim) != nil || validateProductRegistryImportedClaim(claim) != nil ||
		entry.Tombstone != (claim.State == "RELEASED") {
		return claim, datastore.ErrRepairRequired
	}
	return claim, nil
}

func (s scyllaProductRegistryImportStore) checkAuthorityClaims(ctx context.Context, row *productRow) error {
	nameKey, err := productRegistryNameKey(row.NamespaceUID, row.Name)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	uidKey, err := productRegistryUIDKey(row.UID)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	name, err := s.readClaim(ctx, nameKey)
	if err != nil {
		return err
	}
	uid, err := s.readClaim(ctx, uidKey)
	if err != nil {
		return err
	}
	for _, claim := range []productRegistryImportedClaim{name, uid} {
		if claim.State != "LIVE" || claim.NamespaceUID != row.NamespaceUID || claim.UID != row.UID ||
			claim.Name != row.Name || !scyllaTimestampEqual(claim.CreationTimestamp, row.CreationTimestamp) {
			return datastore.ErrRepairRequired
		}
	}
	return nil
}

func (s scyllaProductRegistryImportStore) checkClaimAuthority(ctx context.Context, claim productRegistryImportedClaim) error {
	key, err := productRegistryAuthorityKey(claim.NamespaceUID, claim.UID, claim.CreationTimestamp)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	entry, err := s.store.readProductRegistryEntry(ctx, key)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	var row productRow
	if entry.Tombstone || json.Unmarshal(entry.Payload, &row) != nil || row.NamespaceUID != claim.NamespaceUID ||
		row.UID != claim.UID || row.Name != claim.Name || !scyllaTimestampEqual(row.CreationTimestamp, claim.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	return nil
}
