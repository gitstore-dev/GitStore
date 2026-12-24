// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"fmt"
	"sort"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

type collectionMembershipRecord struct {
	evaluation datastore.CollectionMembershipEvaluation
	products   []string // sorted, unique
}

var _ datastore.CollectionMembershipStore = (*memdbDatastore)(nil)

func (m *memdbDatastore) PublishCollectionMembership(_ context.Context, input datastore.CollectionMembershipInput) (datastore.CollectionMembershipEvaluation, error) {
	if input.ID == "" || input.CollectionUID == "" || input.Generation < 0 {
		return datastore.CollectionMembershipEvaluation{}, fmt.Errorf("%w: evaluation id, collection uid and generation are required", datastore.ErrInvalidArgument)
	}
	// Serialise with Collection writes so a delete cannot interleave between
	// the existence check and the publication.
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(false)
	raw, _ := txn.First("collection", "id", input.CollectionUID)
	txn.Abort()
	if raw == nil {
		return datastore.CollectionMembershipEvaluation{}, fmt.Errorf("%w: collection uid %s", datastore.ErrNotFound, input.CollectionUID)
	}
	if input.Generation > raw.(*datastore.Collection).Generation {
		return datastore.CollectionMembershipEvaluation{}, fmt.Errorf("%w: evaluated generation %d is ahead of the collection", datastore.ErrInvalidArgument, input.Generation)
	}
	products := uniqueSorted(input.ProductUIDs)

	m.collectionMembershipMu.Lock()
	defer m.collectionMembershipMu.Unlock()
	if current, ok := m.collectionMembership[input.CollectionUID]; ok {
		published := current.evaluation
		if published.ID == input.ID && published.Generation == input.Generation && published.ProductWatermark == input.ProductWatermark {
			return published, nil
		}
		if input.Generation < published.Generation ||
			(input.Generation == published.Generation && input.ProductWatermark <= published.ProductWatermark) {
			return datastore.CollectionMembershipEvaluation{}, fmt.Errorf("%w: have generation %d watermark %d", datastore.ErrStaleEvaluation, published.Generation, published.ProductWatermark)
		}
	}
	evaluation := datastore.CollectionMembershipEvaluation{
		ID: input.ID, CollectionUID: input.CollectionUID, Generation: input.Generation,
		ProductWatermark: input.ProductWatermark, MemberCount: int64(len(products)), CompletedAt: input.CompletedAt,
	}
	m.collectionMembership[input.CollectionUID] = collectionMembershipRecord{evaluation: evaluation, products: products}
	return evaluation, nil
}

func (m *memdbDatastore) GetCollectionMembership(_ context.Context, collectionUID string) (*datastore.CollectionMembership, error) {
	txn := m.db.Txn(false)
	raw, _ := txn.First("collection", "id", collectionUID)
	txn.Abort()
	m.collectionMembershipMu.RLock()
	record, ok := m.collectionMembership[collectionUID]
	m.collectionMembershipMu.RUnlock()
	if raw == nil || !ok {
		return nil, fmt.Errorf("%w: collection membership %s", datastore.ErrNotFound, collectionUID)
	}
	freshness := datastore.CollectionMembershipCurrent
	if record.evaluation.Generation != raw.(*datastore.Collection).Generation {
		freshness = datastore.CollectionMembershipStale
	}
	return &datastore.CollectionMembership{Evaluation: record.evaluation, Freshness: freshness}, nil
}

func (m *memdbDatastore) ListCollectionMembershipProductUIDs(_ context.Context, collectionUID, evaluationID string) ([]string, error) {
	m.collectionMembershipMu.RLock()
	defer m.collectionMembershipMu.RUnlock()
	record, ok := m.collectionMembership[collectionUID]
	if !ok || record.evaluation.ID != evaluationID {
		return nil, fmt.Errorf("%w: collection membership evaluation %s", datastore.ErrNotFound, evaluationID)
	}
	return append([]string(nil), record.products...), nil
}

func (m *memdbDatastore) dropCollectionMembership(collectionUID string) {
	m.collectionMembershipMu.Lock()
	delete(m.collectionMembership, collectionUID)
	m.collectionMembershipMu.Unlock()
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
