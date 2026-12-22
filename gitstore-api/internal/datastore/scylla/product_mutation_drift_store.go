// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const (
	productDriftJob      = "product-authority-claims-v1"
	productDriftPageSize = 32
)

type scyllaProductDriftStore struct{ store *scyllaDatastore }

func (s scyllaProductDriftStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	return s.store.readProductCoverageSnapshot(ctx)
}

func (s scyllaProductDriftStore) load(ctx context.Context) (productDriftProgress, error) {
	for range productCoverageCASAttempts {
		var version string
		var raw []byte
		err := s.store.session.Session.Query(
			"SELECT version,paging_state FROM product_listing_projection_states_by_id WHERE id=?", productDriftJob,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &raw)
		if errors.Is(err, gocql.ErrNotFound) {
			_, err = s.store.session.Query(
				"INSERT INTO product_listing_projection_states_by_id (id,version) VALUES (?,?) IF NOT EXISTS", nil,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(productDriftJob, uuid.NewString()).ExecCASRelease()
			if err != nil {
				return productDriftProgress{}, err
			}
			continue
		}
		if err != nil {
			return productDriftProgress{}, err
		}
		id, err := uuid.Parse(version)
		if err != nil || id.String() != version {
			return productDriftProgress{}, datastore.ErrRepairRequired
		}
		progress, err := decodeProductDriftProgress(raw)
		progress.version = version
		return progress, err
	}
	return productDriftProgress{}, datastore.ErrConflict
}

func (s scyllaProductDriftStore) save(ctx context.Context, old, next productDriftProgress) (bool, error) {
	raw, err := encodeProductDriftProgress(next)
	if err != nil {
		return false, err
	}
	return s.store.session.Query(
		"UPDATE product_listing_projection_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(uuid.NewString(), raw, productDriftJob, old.version).ExecCASRelease()
}

type productDriftRecord struct {
	row        productRow
	claimState string
	generation int64
	operation  string
	static     bool
	malformed  bool
}

func (s scyllaProductDriftStore) scan(ctx context.Context, progress productDriftProgress) ([]byte, error) {
	var query string
	switch progress.phase {
	case productDriftAuthority:
		query = "SELECT namespace_uid,shard,creation_timestamp,uid,namespace,name,resource_version,mutation_operation_id,translation_retired,namespace_state,fence_generation FROM products_by_namespace_uid_shard"
	case productDriftNames:
		query = "SELECT namespace_uid,claim_shard,normalized_name,owner_uid,creation_timestamp,generation,operation_id,state FROM product_name_claims_by_key"
	case productDriftUIDs:
		query = "SELECT namespace_uid,uid,name,creation_timestamp,generation,operation_id,state FROM product_uid_claims_by_uid"
	default:
		return nil, datastore.ErrRepairRequired
	}
	iter := s.store.session.Session.Query(query).WithContext(ctx).Consistency(gocql.Quorum).
		PageSize(productDriftPageSize).PageState(progress.cursor).Prefetch(0).Iter()
	rows, next, err := readProductListingServerPage(func() (productDriftRecord, bool) {
		var record productDriftRecord
		var created *time.Time
		var uid *gocql.UUID
		var found bool
		switch progress.phase {
		case productDriftAuthority:
			found = iter.Scan(&record.row.NamespaceUID, &record.row.Shard, &created, &uid,
				&record.row.Namespace, &record.row.Name, &record.row.ResourceVersion,
				&record.row.MutationOperationID, &record.row.TranslationRetired,
				&record.row.NamespaceState, &record.row.FenceGeneration)
			record.static = created == nil && uid == nil
		case productDriftNames:
			found = iter.Scan(&record.row.NamespaceUID, &record.row.Shard, &record.row.Name, &uid,
				&created, &record.generation, &record.operation, &record.claimState)
			record.malformed = record.row.Shard != productNamespaceShard(record.row.Name)
		case productDriftUIDs:
			found = iter.Scan(&record.row.NamespaceUID, &uid, &record.row.Name, &created,
				&record.generation, &record.operation, &record.claimState)
		}
		if uid != nil {
			record.row.UID = *uid
		}
		if created != nil {
			record.row.CreationTimestamp = *created
		}
		record.malformed = record.malformed || !record.static && (created == nil || uid == nil)
		return record, found
	}, iter.NumRows, iter.PageState, iter.Close, productDriftPageSize)
	if err != nil {
		return nil, err
	}
	for _, record := range rows {
		if record.static {
			continue
		}
		if record.malformed {
			return nil, datastore.ErrRepairRequired
		}
		if progress.phase != productDriftAuthority {
			if record.row.NamespaceUID == (gocql.UUID{}) || record.row.UID == (gocql.UUID{}) ||
				record.row.Name == "" || record.row.CreationTimestamp.IsZero() ||
				record.generation < 1 || record.operation == "" {
				return nil, datastore.ErrRepairRequired
			}
			if record.claimState == "RELEASED" {
				continue
			}
			if record.claimState != "LIVE" {
				return nil, datastore.ErrRepairRequired
			}
			record.row.Shard = productNamespaceShard(record.row.UID.String())
			var authority productRow
			err := s.store.session.Query(
				"SELECT "+productAuthorityColumns+" FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?", nil,
			).WithContext(ctx).Consistency(gocql.Quorum).Bind(
				record.row.NamespaceUID, record.row.Shard, record.row.CreationTimestamp, record.row.UID,
			).GetRelease(&authority)
			if errors.Is(err, gocql.ErrNotFound) {
				return nil, datastore.ErrRepairRequired
			}
			if err != nil {
				return nil, err
			}
			if authority.Name != record.row.Name {
				return nil, datastore.ErrRepairRequired
			}
			record.row = authority
		}
		name, uid, err := s.store.readProductClaims(ctx, &record.row)
		if err != nil {
			return nil, err
		}
		if err := validateProductDriftAuthority(record.row, name, uid); err != nil {
			return nil, err
		}
	}
	return next, nil
}

// AdvanceProductMutationDrift records one bounded verification page. Its
// completion is not activation evidence without lifecycle and writer fences.
func (s *scyllaDatastore) AdvanceProductMutationDrift(ctx context.Context) error {
	_, err := s.advanceProductMutationDriftPage(ctx)
	return err
}

func (s *scyllaDatastore) advanceProductMutationDriftPage(ctx context.Context) (bool, error) {
	done, _, err := s.advanceProductMutationDriftPageProgress(ctx)
	return done, err
}

func (s *scyllaDatastore) advanceProductMutationDriftPageProgress(ctx context.Context) (bool, bool, error) {
	done, progressed, err := advanceProductDriftPageProgress(ctx, scyllaProductDriftStore{store: s})
	if s.productAlphaEnabled && errors.Is(err, datastore.ErrRepairRequired) {
		withdrawErr := invalidateProductDirtyRound(ctx, scyllaProductDirtyRoundStore{store: s})
		return false, false, errors.Join(err, withdrawErr)
	}
	return done, progressed, err
}

// AdvanceProductMutationDriftBatch spends at most limit pages and stops at a
// completed sweep rather than repeatedly rescanning a small catalogue.
func (s *scyllaDatastore) AdvanceProductMutationDriftBatch(ctx context.Context, limit int) error {
	_, err := s.AdvanceProductMutationDriftBatchProgress(ctx, limit)
	return err
}

func (s *scyllaDatastore) AdvanceProductMutationDriftBatchProgress(ctx context.Context, limit int) (bool, error) {
	return advanceProductDriftBatch(ctx, limit, s.advanceProductMutationDriftPageProgress)
}
