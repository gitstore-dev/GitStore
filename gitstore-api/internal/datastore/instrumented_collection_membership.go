// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"time"
)

func (d *InstrumentedDatastore) CollectionMembership() CollectionMembershipStore {
	capable, ok := d.next.(CollectionMembershipCapable)
	if !ok {
		return nil
	}
	next := capable.CollectionMembership()
	if next == nil {
		return nil
	}
	return &instrumentedCollectionMembership{next: next, parent: d}
}

type instrumentedCollectionMembership struct {
	next   CollectionMembershipStore
	parent *InstrumentedDatastore
}

func (s *instrumentedCollectionMembership) ApplyCollectionMembership(ctx context.Context, batch CollectionMembershipBatch) (int, error) {
	start := time.Now()
	written, err := s.next.ApplyCollectionMembership(ctx, batch)
	s.parent.observe("ApplyCollectionMembership", start, err)
	return written, err
}

func (s *instrumentedCollectionMembership) ListCollectionMembership(ctx context.Context, collectionUID string, evaluation int64, after string, limit int) (CollectionMembershipPage, error) {
	start := time.Now()
	page, err := s.next.ListCollectionMembership(ctx, collectionUID, evaluation, after, limit)
	s.parent.observe("ListCollectionMembership", start, err)
	return page, err
}

func (s *instrumentedCollectionMembership) ListCollectionMembershipBefore(ctx context.Context, collectionUID string, evaluation int64, before string, limit int) (CollectionMembershipPage, error) {
	start := time.Now()
	page, err := s.next.ListCollectionMembershipBefore(ctx, collectionUID, evaluation, before, limit)
	s.parent.observe("ListCollectionMembershipBefore", start, err)
	return page, err
}

func (s *instrumentedCollectionMembership) RollbackCollectionMembership(ctx context.Context, collectionUID string, published, attempt int64, after string) (CollectionMembershipRollbackStep, error) {
	start := time.Now()
	step, err := s.next.RollbackCollectionMembership(ctx, collectionUID, published, attempt, after)
	s.parent.observe("RollbackCollectionMembership", start, err)
	return step, err
}

func (s *instrumentedCollectionMembership) DeleteCollectionMembership(ctx context.Context, collectionUID string) error {
	start := time.Now()
	err := s.next.DeleteCollectionMembership(ctx, collectionUID)
	s.parent.observe("DeleteCollectionMembership", start, err)
	return err
}
