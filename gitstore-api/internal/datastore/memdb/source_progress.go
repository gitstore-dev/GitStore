// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
)

func (m *memdbDatastore) CatalogCDCKinds() []string {
	return []string{"RBAC", "ServiceAccount"}
}

func (m *memdbDatastore) RunNamespaceCDC(ctx context.Context, _ *watchjournal.Materializer, lease datastore.ResourceWatchLease,
	_, _ time.Duration, ready func()) error {
	return m.runInlineSourceProgress(ctx, "Namespace", lease, ready)
}

func (m *memdbDatastore) RunRepositoryCDC(ctx context.Context, _ *watchjournal.Materializer, lease datastore.ResourceWatchLease,
	_, _ time.Duration, ready func()) error {
	return m.runInlineSourceProgress(ctx, "Repository", lease, ready)
}

func (m *memdbDatastore) RunCatalogCDC(ctx context.Context, kind string, _ *watchjournal.Materializer, lease datastore.ResourceWatchLease,
	_, _ time.Duration, ready func()) error {
	if kind != "RBAC" && kind != "ServiceAccount" {
		return datastore.ErrInvalidArgument
	}
	return m.runInlineSourceProgress(ctx, kind, lease, ready)
}

// memdb publishes mutations inline. These workers prove completed source/event
// publication, not CDC replay, and must never append duplicate resource events.
func (m *memdbDatastore) runInlineSourceProgress(ctx context.Context, source string, lease datastore.ResourceWatchLease, ready func()) error {
	if err := m.publishInlineSourceProgress(ctx, source, lease); err != nil {
		return err
	}
	ready()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := m.publishInlineSourceProgress(ctx, source, lease); err != nil {
				return err
			}
		}
	}
}

func (m *memdbDatastore) publishInlineSourceProgress(ctx context.Context, source string, lease datastore.ResourceWatchLease) error {
	// Namespace/Repository/ServiceAccount release their mutation lock only after
	// journal publication. RBAC commits its primary rows under namespaceWatchMu.
	switch source {
	case "Namespace":
		m.namespaceMutationMu.Lock()
		defer m.namespaceMutationMu.Unlock()
	case "Repository":
		m.repositoryMutationMu.Lock()
		defer m.repositoryMutationMu.Unlock()
	case "ServiceAccount":
		m.serviceAccountMutationMu.Lock()
		defer m.serviceAccountMutationMu.Unlock()
	case "RBAC":
	default:
		return datastore.ErrInvalidArgument
	}
	m.namespaceWatchMu.Lock()
	defer m.namespaceWatchMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now().UTC()
	if !m.validLeaseLocked(lease, now) {
		return datastore.ErrStaleWatchLease
	}
	m.namespaceWatchProgress[watchjournal.SourceReadFrontierKey(source)] = datastore.ResourceCDCProgress{
		Source: source, StreamID: watchjournal.SourceReadFrontier,
		Position: []byte(m.namespaceWatchEpoch), UpdatedAt: now,
	}
	return nil
}
