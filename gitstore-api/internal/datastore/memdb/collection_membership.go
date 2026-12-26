// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"sort"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// collectionMembershipVersion is one row of the membership table. A zero
// expires is permanent; a removed row expires like its TTL in Scylla.
type collectionMembershipVersion struct {
	datastore.CollectionMembershipVersion
	expires time.Time
}

// collectionMembershipRows holds one Collection's rows by Product UID.
type collectionMembershipRows map[string][]collectionMembershipVersion

var _ datastore.CollectionMembershipStore = (*memdbDatastore)(nil)
var _ datastore.CollectionMembershipCapable = (*memdbDatastore)(nil)

func (m *memdbDatastore) CollectionMembership() datastore.CollectionMembershipStore { return m }

func (m *memdbDatastore) membershipNowLocked() time.Time {
	if m.membershipNow != nil {
		return m.membershipNow()
	}
	return time.Now()
}

// live returns the unexpired versions of one Product, dropping expired rows
// the way TTL removes them.
func (m *memdbDatastore) liveMembershipVersions(rows collectionMembershipRows, productUID string, now time.Time) []collectionMembershipVersion {
	kept := rows[productUID][:0]
	for _, v := range rows[productUID] {
		if v.expires.IsZero() || now.Before(v.expires) {
			kept = append(kept, v)
		}
	}
	if len(kept) == 0 {
		delete(rows, productUID)
		return nil
	}
	rows[productUID] = kept
	return kept
}

func plainVersions(versions []collectionMembershipVersion) []datastore.CollectionMembershipVersion {
	out := make([]datastore.CollectionMembershipVersion, len(versions))
	for i, v := range versions {
		out[i] = v.CollectionMembershipVersion
	}
	return out
}

func (m *memdbDatastore) ApplyCollectionMembership(_ context.Context, batch datastore.CollectionMembershipBatch) (int, error) {
	add, remove, err := datastore.ValidateCollectionMembershipBatch(batch)
	if err != nil {
		return 0, err
	}
	m.collectionMembershipMu.Lock()
	defer m.collectionMembershipMu.Unlock()
	rows := m.collectionMembership[batch.CollectionUID]
	if rows == nil {
		rows = collectionMembershipRows{}
		m.collectionMembership[batch.CollectionUID] = rows
	}
	now := m.membershipNowLocked()
	written := 0
	for _, uid := range add {
		versions := m.liveMembershipVersions(rows, uid, now)
		if datastore.PlanCollectionMembershipAdd(plainVersions(versions), batch.Evaluation) {
			rows[uid] = append(rows[uid], collectionMembershipVersion{CollectionMembershipVersion: datastore.CollectionMembershipVersion{Since: batch.Evaluation}})
			written++
		}
	}
	for _, uid := range remove {
		versions := m.liveMembershipVersions(rows, uid, now)
		since, ok := datastore.PlanCollectionMembershipRemove(plainVersions(versions), batch.Evaluation)
		if !ok {
			continue
		}
		for i := range versions {
			if versions[i].Since == since && versions[i].Until == 0 {
				versions[i].Until = batch.Evaluation
				versions[i].expires = now.Add(datastore.CollectionMembershipRetention)
			}
		}
		written++
	}
	return written, nil
}

func (m *memdbDatastore) ListCollectionMembership(_ context.Context, collectionUID string, evaluation int64, after string, limit int) (datastore.CollectionMembershipPage, error) {
	if err := datastore.ValidateCollectionMembershipRead(collectionUID, evaluation, limit); err != nil {
		return datastore.CollectionMembershipPage{}, err
	}
	m.collectionMembershipMu.Lock()
	defer m.collectionMembershipMu.Unlock()
	rows := m.collectionMembership[collectionUID]
	now := m.membershipNowLocked()
	var members []string
	for uid := range rows {
		if after != "" && !datastore.CollectionMembershipBefore(after, uid) {
			continue
		}
		for _, v := range m.liveMembershipVersions(rows, uid, now) {
			if v.Visible(evaluation) {
				members = append(members, uid)
				break
			}
		}
	}
	sort.Slice(members, func(i, j int) bool { return datastore.CollectionMembershipBefore(members[i], members[j]) })
	page := datastore.CollectionMembershipPage{ProductUIDs: members}
	if len(members) > limit {
		page.ProductUIDs = members[:limit]
		page.Next = members[limit-1]
	}
	return page, nil
}

func (m *memdbDatastore) ListCollectionMembershipBefore(_ context.Context, collectionUID string, evaluation int64, before string, limit int) (datastore.CollectionMembershipPage, error) {
	if err := datastore.ValidateCollectionMembershipRead(collectionUID, evaluation, limit); err != nil {
		return datastore.CollectionMembershipPage{}, err
	}
	m.collectionMembershipMu.Lock()
	defer m.collectionMembershipMu.Unlock()
	rows := m.collectionMembership[collectionUID]
	now := m.membershipNowLocked()
	var members []string
	for uid := range rows {
		if before != "" && !datastore.CollectionMembershipBefore(uid, before) {
			continue
		}
		for _, v := range m.liveMembershipVersions(rows, uid, now) {
			if v.Visible(evaluation) {
				members = append(members, uid)
				break
			}
		}
	}
	sort.Slice(members, func(i, j int) bool { return datastore.CollectionMembershipBefore(members[i], members[j]) })
	page := datastore.CollectionMembershipPage{ProductUIDs: members}
	if len(members) > limit {
		page.ProductUIDs = members[len(members)-limit:]
		page.Next = page.ProductUIDs[0]
	}
	return page, nil
}

func (m *memdbDatastore) DeleteCollectionMembership(_ context.Context, collectionUID string) error {
	m.collectionMembershipMu.Lock()
	delete(m.collectionMembership, collectionUID)
	m.collectionMembershipMu.Unlock()
	return nil
}
