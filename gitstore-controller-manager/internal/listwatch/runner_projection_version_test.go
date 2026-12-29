// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"go.uber.org/zap"
)

type projectionVersionListWatcher struct {
	items       []projectionVersionItem
	listCalls   int
	watchCursor chan string
}

type projectionVersionItem struct {
	Name, UID, Version string
}

func (w *projectionVersionListWatcher) List(context.Context) (ListResponse[projectionVersionItem], error) {
	panic("disk runner must use paged listing")
}

func (w *projectionVersionListWatcher) ListPages(_ context.Context, visit func([]projectionVersionItem) error) (string, error) {
	w.listCalls++
	if err := visit(w.items); err != nil {
		return "", err
	}
	return "journal@opaque", nil
}

func (w *projectionVersionListWatcher) Watch(_ context.Context, cursor string) (Watcher[projectionVersionItem], error) {
	w.watchCursor <- cursor
	return &projectionVersionWatcher{events: make(chan WatchEvent[projectionVersionItem])}, nil
}

type projectionVersionWatcher struct {
	events chan WatchEvent[projectionVersionItem]
}

func (w *projectionVersionWatcher) Events() <-chan WatchEvent[projectionVersionItem] { return w.events }
func (w *projectionVersionWatcher) Err() error                                       { return nil }
func (w *projectionVersionWatcher) Stop()                                            { close(w.events) }

func TestDiskProjectionVersionRelistsOpaqueIDsAndRebuildsIndexes(t *testing.T) {
	ctx := t.Context()
	store, err := checkpoint.OpenDiskStore(t.TempDir(), "Translation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	key := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "fr"}
	old := projectionVersionItem{Name: key.Name, UID: "raw-source-uid", Version: "7"}
	oldValue, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := store.BeginSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutSnapshotPage(ctx, generation, []checkpoint.DiskItem{{
		Key: key, Version: old.Version, Value: oldValue, Indexes: []string{"translation/uid/raw-source-uid"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishSnapshot(ctx, generation, "journal@raw"); err != nil {
		t.Fatal(err)
	}
	oldWork, err := store.Pending(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, work := range oldWork {
		if _, err := store.Acknowledge(ctx, work.Key, work.Token); err != nil {
			t.Fatal(err)
		}
	}

	next := projectionVersionItem{Name: key.Name, UID: "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDAw", Version: "7"}
	watcher := &projectionVersionListWatcher{
		items: []projectionVersionItem{next}, watchCursor: make(chan string, 1),
	}
	changes := 0
	runner := &Runner[projectionVersionItem]{
		Kind: "Translation", ListWatcher: watcher, Disk: store, Cache: cache.New[projectionVersionItem](),
		DiskProjectionVersion: "opaque-graph-identities-v1",
		KeyFunc:               func(projectionVersionItem) types.WorkItemKey { return key },
		RevisionFunc:          func(item projectionVersionItem) string { return item.Version },
		DiskIndexes:           func(item projectionVersionItem) []string { return []string{"translation/uid/" + item.UID} },
		BeforeDiskChange: func(_ context.Context, previous, current *projectionVersionItem) error {
			if previous == nil || current == nil || previous.UID != old.UID || current.UID != next.UID {
				return errors.New("relist missed old-to-opaque projection change")
			}
			changes++
			return nil
		},
		Log: zap.NewNop(),
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runner.runDisk(runCtx) }()
	if cursor := <-watcher.watchCursor; cursor != "journal@opaque" {
		t.Fatalf("watch resumed at %q, want relist cursor", cursor)
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("runner shutdown error = %v, want context cancellation", err)
	}
	if watcher.listCalls != 1 || changes != 1 {
		t.Fatalf("snapshot calls=%d projection changes=%d, want one each", watcher.listCalls, changes)
	}
	item, found, _, err := store.Read(ctx, key)
	if err != nil || !found {
		t.Fatalf("read updated projection: found=%t err=%v", found, err)
	}
	var persisted projectionVersionItem
	if err := json.Unmarshal(item.Value, &persisted); err != nil || persisted.UID != next.UID {
		t.Fatalf("persisted projection=%+v err=%v", persisted, err)
	}
	oldCount, err := store.IndexCount(ctx, "translation/uid/raw-source-uid")
	if err != nil || oldCount != 0 {
		t.Fatalf("stale raw UID index count=%d err=%v", oldCount, err)
	}
	newCount, err := store.IndexCount(ctx, "translation/uid/"+next.UID)
	if err != nil || newCount != 1 {
		t.Fatalf("opaque UID index count=%d err=%v", newCount, err)
	}
	if count := store.Counts().Pending; count == 0 {
		t.Fatal("snapshot did not preserve work to reconcile the refreshed projection")
	}
	version, err := store.ReadHint(ctx, "list-projection-version")
	if err != nil || string(version) != runner.DiskProjectionVersion {
		t.Fatalf("snapshot version marker=%q err=%v", version, err)
	}

	unchangedWatcher := &projectionVersionListWatcher{
		items:       []projectionVersionItem{{Name: key.Name, UID: "unexpected", Version: "7"}},
		watchCursor: make(chan string, 1),
	}
	unchanged := &Runner[projectionVersionItem]{
		Kind: "Translation", ListWatcher: unchangedWatcher, Disk: store, Cache: cache.New[projectionVersionItem](),
		DiskProjectionVersion: runner.DiskProjectionVersion,
		KeyFunc:               func(projectionVersionItem) types.WorkItemKey { return key },
		RevisionFunc:          func(item projectionVersionItem) string { return item.Version },
		DiskIndexes:           func(item projectionVersionItem) []string { return []string{"translation/uid/" + item.UID} },
		Log:                   zap.NewNop(),
	}
	runCtx, cancel = context.WithCancel(ctx)
	done = make(chan error, 1)
	go func() { done <- unchanged.runDisk(runCtx) }()
	if cursor := <-unchangedWatcher.watchCursor; cursor != "journal@opaque" {
		t.Fatalf("checkpoint resume cursor=%q, want committed cursor", cursor)
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("resumed runner shutdown error = %v, want context cancellation", err)
	}
	if unchangedWatcher.listCalls != 0 {
		t.Fatalf("projection-version match performed %d relists, want none", unchangedWatcher.listCalls)
	}
}
