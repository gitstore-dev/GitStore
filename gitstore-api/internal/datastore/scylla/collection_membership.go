// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const (
	collectionMembersTable = "collection_members_by_collection"
	// A removed row is rewritten whole with a TTL: an UPDATE of until alone
	// would leave the row liveness of the original INSERT, so the row would
	// outlive its until cell and read as an open member again.
	insertCollectionMemberOpenCQL   = "INSERT INTO " + collectionMembersTable + " (collection_uid,bucket,product_uid,since) VALUES (?,?,?,?)"
	insertCollectionMemberClosedCQL = "INSERT INTO " + collectionMembersTable + " (collection_uid,bucket,product_uid,since,until) VALUES (?,?,?,?,?) USING TTL ?"
)

var _ datastore.CollectionMembershipStore = (*scyllaDatastore)(nil)
var _ datastore.CollectionMembershipCapable = (*scyllaDatastore)(nil)

func (s *scyllaDatastore) CollectionMembership() datastore.CollectionMembershipStore { return s }

type collectionMemberRow struct {
	ProductUID string `db:"product_uid"`
	Since      int64  `db:"since"`
	Until      *int64 `db:"until"`
}

func (r collectionMemberRow) version() datastore.CollectionMembershipVersion {
	v := datastore.CollectionMembershipVersion{Since: r.Since}
	if r.Until != nil {
		v.Until = *r.Until
	}
	return v
}

// ApplyCollectionMembership reads the live versions of each changed Product
// in its own partition, so a replay or a late attempt writes nothing, and then
// writes only the rows that change.
func (s *scyllaDatastore) ApplyCollectionMembership(ctx context.Context, batch datastore.CollectionMembershipBatch) (int, error) {
	add, remove, err := datastore.ValidateCollectionMembershipBatch(batch)
	if err != nil {
		return 0, err
	}
	written := 0
	for _, uid := range add {
		bucket := int16(datastore.CollectionMembershipBucket(uid))
		rows, err := s.collectionMemberVersions(ctx, batch.CollectionUID, bucket, uid)
		if err != nil {
			return written, err
		}
		if !datastore.PlanCollectionMembershipAdd(plainMemberVersions(rows), batch.Evaluation) {
			continue
		}
		if err := s.session.Query(insertCollectionMemberOpenCQL, nil).WithContext(ctx).Consistency(gocql.Quorum).
			Bind(batch.CollectionUID, bucket, uid, batch.Evaluation).ExecRelease(); err != nil {
			return written, fmt.Errorf("scylla: add collection member: %w", err)
		}
		written++
	}
	for _, uid := range remove {
		bucket := int16(datastore.CollectionMembershipBucket(uid))
		rows, err := s.collectionMemberVersions(ctx, batch.CollectionUID, bucket, uid)
		if err != nil {
			return written, err
		}
		since, ok := datastore.PlanCollectionMembershipRemove(plainMemberVersions(rows), batch.Evaluation)
		if !ok {
			continue
		}
		ttl := int(datastore.CollectionMembershipRetention.Seconds())
		if err := s.session.Query(insertCollectionMemberClosedCQL, nil).WithContext(ctx).Consistency(gocql.Quorum).
			Bind(batch.CollectionUID, bucket, uid, since, batch.Evaluation, ttl).ExecRelease(); err != nil {
			return written, fmt.Errorf("scylla: remove collection member: %w", err)
		}
		written++
	}
	return written, nil
}

func (s *scyllaDatastore) collectionMemberVersions(ctx context.Context, collectionUID string, bucket int16, productUID string) ([]collectionMemberRow, error) {
	var rows []collectionMemberRow
	err := s.session.Query("SELECT product_uid, since, until FROM "+collectionMembersTable+" WHERE collection_uid=? AND bucket=? AND product_uid=?", nil).
		WithContext(ctx).Consistency(gocql.Quorum).Bind(collectionUID, bucket, productUID).SelectRelease(&rows)
	if err != nil {
		return nil, fmt.Errorf("scylla: read collection member versions: %w", err)
	}
	return rows, nil
}

func plainMemberVersions(rows []collectionMemberRow) []datastore.CollectionMembershipVersion {
	out := make([]datastore.CollectionMembershipVersion, len(rows))
	for i, row := range rows {
		out[i] = row.version()
	}
	return out
}

// ListCollectionMembership walks the buckets from the cursor's bucket in
// order, reading each partition at most once per page, and stops after limit
// members (one more is read to know whether the traversal continues).
func (s *scyllaDatastore) ListCollectionMembership(ctx context.Context, collectionUID string, evaluation int64, after string, limit int) (datastore.CollectionMembershipPage, error) {
	if err := datastore.ValidateCollectionMembershipRead(collectionUID, evaluation, limit); err != nil {
		return datastore.CollectionMembershipPage{}, err
	}
	first := 0
	if after != "" {
		first = datastore.CollectionMembershipBucket(after)
	}
	var members []string
	for bucket := first; bucket < datastore.CollectionMembershipBuckets && len(members) <= limit; bucket++ {
		statement := "SELECT product_uid, since, until FROM " + collectionMembersTable + " WHERE collection_uid=? AND bucket=?"
		args := []any{collectionUID, int16(bucket)}
		if bucket == first && after != "" {
			statement += " AND product_uid>?"
			args = append(args, after)
		}
		// Every row in the partition is read in clustering order; a
		// Product's versions are adjacent and at most one is visible.
		iter := s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit + 1).Bind(args...).Iter()
		var row collectionMemberRow
		var lastAdded string
		for iter.Scan(&row.ProductUID, &row.Since, &row.Until) {
			if row.version().Visible(evaluation) && row.ProductUID != lastAdded {
				members = append(members, row.ProductUID)
				lastAdded = row.ProductUID
				if len(members) > limit {
					break
				}
			}
		}
		if err := iter.Close(); err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return datastore.CollectionMembershipPage{}, fmt.Errorf("scylla: list collection members: %w", err)
		}
	}
	page := datastore.CollectionMembershipPage{ProductUIDs: members}
	if len(members) > limit {
		page.ProductUIDs = members[:limit]
		page.Next = members[limit-1]
	}
	return page, nil
}

// ListCollectionMembershipBefore reads backwards: buckets descend from the
// cursor's bucket and each partition is read in reverse clustering order, so a
// page costs the same bounded partition reads as a forward page.
func (s *scyllaDatastore) ListCollectionMembershipBefore(ctx context.Context, collectionUID string, evaluation int64, before string, limit int) (datastore.CollectionMembershipPage, error) {
	if err := datastore.ValidateCollectionMembershipRead(collectionUID, evaluation, limit); err != nil {
		return datastore.CollectionMembershipPage{}, err
	}
	first := datastore.CollectionMembershipBuckets - 1
	if before != "" {
		first = datastore.CollectionMembershipBucket(before)
	}
	var members []string // descending while collecting
	for bucket := first; bucket >= 0 && len(members) <= limit; bucket-- {
		statement := "SELECT product_uid, since, until FROM " + collectionMembersTable + " WHERE collection_uid=? AND bucket=?"
		args := []any{collectionUID, int16(bucket)}
		if bucket == first && before != "" {
			statement += " AND product_uid<?"
			args = append(args, before)
		}
		statement += " ORDER BY product_uid DESC, since DESC"
		iter := s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit + 1).Bind(args...).Iter()
		var row collectionMemberRow
		var lastAdded string
		for iter.Scan(&row.ProductUID, &row.Since, &row.Until) {
			if row.version().Visible(evaluation) && row.ProductUID != lastAdded {
				members = append(members, row.ProductUID)
				lastAdded = row.ProductUID
				if len(members) > limit {
					break
				}
			}
		}
		if err := iter.Close(); err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return datastore.CollectionMembershipPage{}, fmt.Errorf("scylla: list collection members backwards: %w", err)
		}
	}
	hasEarlier := len(members) > limit
	if hasEarlier {
		members = members[:limit]
	}
	slices.Reverse(members)
	page := datastore.CollectionMembershipPage{ProductUIDs: members}
	if hasEarlier {
		page.Next = members[0]
	}
	return page, nil
}

// DeleteCollectionMembership removes every bucket partition of the Collection.
func (s *scyllaDatastore) DeleteCollectionMembership(ctx context.Context, collectionUID string) error {
	if collectionUID == "" {
		return fmt.Errorf("%w: collection uid is required", datastore.ErrInvalidArgument)
	}
	for bucket := range datastore.CollectionMembershipBuckets {
		if err := s.session.Query("DELETE FROM "+collectionMembersTable+" WHERE collection_uid=? AND bucket=?", nil).
			WithContext(ctx).Consistency(gocql.Quorum).Bind(collectionUID, int16(bucket)).ExecRelease(); err != nil {
			return fmt.Errorf("scylla: delete collection members: %w", err)
		}
	}
	return nil
}
