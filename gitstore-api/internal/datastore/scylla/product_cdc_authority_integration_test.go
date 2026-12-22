// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/stretchr/testify/require"
)

func TestProductCDCPublishesAuthoritativeImagesAndDeletePreimage(t *testing.T) {
	store, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "product-cdc-" + newID()}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	lease, acquired, err := journal.AcquireLease(ctx, "product-authority-cdc", time.Now().UTC(), 30*time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, journal.ReleaseLease(context.Background(), lease)) })

	materializer := watchjournal.NewMaterializer(journal, watchjournal.MaterializerConfig{
		EventTTL: 7 * 24 * time.Hour,
		LabelExtractor: func(payload json.RawMessage) map[string]string {
			var product datastore.Product
			if json.Unmarshal(payload, &product) != nil {
				return nil
			}
			return product.Labels
		},
	})
	runCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		errCh <- store.(catalogCDCTestRunner).RunCatalogCDC(
			runCtx, "Product", materializer, lease, 14*24*time.Hour, 500*time.Millisecond,
			func() {
				select {
				case <-ready:
				default:
					close(ready)
				}
			},
		)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Error("Product CDC reader did not stop")
		}
	})
	select {
	case <-ready:
	case runErr := <-errCh:
		require.NoError(t, runErr)
	case <-time.After(15 * time.Second):
		t.Fatal("Product CDC reader did not become ready")
	}

	bounds, err := journal.Bounds(ctx)
	require.NoError(t, err)
	cursor := datastore.ResourceWatchCursor{Epoch: bounds.Epoch, Sequence: bounds.HighWater}
	var product *datastore.Product
	readEvent := func(wantType datastore.ResourceWatchEventType, wantVersion string) datastore.ResourceWatchEvent {
		t.Helper()
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			events, readErr := journal.ReadAfter(ctx, cursor, 256)
			require.NoError(t, readErr)
			for _, event := range events {
				cursor.Sequence = event.Sequence
				if event.Kind != "Product" || event.Name != product.Name || event.Type != wantType {
					continue
				}
				var observed datastore.Product
				require.NoError(t, json.Unmarshal(event.Payload, &observed))
				if observed.ResourceVersion == wantVersion {
					return event
				}
			}
			select {
			case runErr := <-errCh:
				require.NoError(t, runErr)
			case <-time.After(100 * time.Millisecond):
			}
		}
		t.Fatalf("Product CDC did not publish %s image at resource version %s", wantType, wantVersion)
		return datastore.ResourceWatchEvent{}
	}

	product = newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	product.Labels = map[string]string{"phase": "before"}
	require.NoError(t, store.CreateProduct(ctx, product))
	added := readEvent(datastore.ResourceWatchAdded, "1")
	var created datastore.Product
	require.NoError(t, json.Unmarshal(added.Payload, &created))
	require.Equal(t, product.UID, created.UID)

	sameVersionChange := *product
	sameVersionChange.Body = `{"source":"same-version-must-conflict"}`
	require.ErrorIs(t, store.UpdateProduct(ctx, &sameVersionChange, product.ResourceVersion), datastore.ErrConflict,
		"committed Product payload changes must advance resourceVersion")

	updated := *product
	updated.ResourceVersion = "2"
	updated.Generation = 2
	updated.Body = `{"source":"authoritative-cdc"}`
	updated.Labels = map[string]string{"phase": "after"}
	require.NoError(t, store.UpdateProduct(ctx, &updated, product.ResourceVersion))

	modified := readEvent(datastore.ResourceWatchModified, "2")
	var after datastore.Product
	require.NoError(t, json.Unmarshal(modified.Payload, &after))
	require.Equal(t, updated.Body, after.Body)
	require.Equal(t, map[string]string{"phase": "after"}, modified.SelectorLabels)
	require.Equal(t, map[string]string{"phase": "before"}, modified.PreviousSelectorLabels)
	require.NoError(t, store.DeleteProduct(ctx, product.UID))
	deleted := datastore.ResourceWatchEvent{}
	deleteDeadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deleteDeadline) && deleted.Sequence == 0 {
		events, readErr := journal.ReadAfter(ctx, cursor, 256)
		require.NoError(t, readErr)
		for _, event := range events {
			cursor.Sequence = event.Sequence
			if event.Kind == "Product" && event.Name == product.Name &&
				event.Type == datastore.ResourceWatchDeleted {
				deleted = event
				break
			}
		}
		if deleted.Sequence == 0 {
			select {
			case runErr := <-errCh:
				require.NoError(t, runErr)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	require.NotZero(t, deleted.Sequence, "authoritative delete preimage must reach the durable journal")
	require.Equal(t, product.Namespace, deleted.Namespace)
	require.Equal(t, product.Name, deleted.Name)
	require.Empty(t, deleted.Payload, "DELETED Product events expose the contract's null resource payload")
	require.Equal(t, map[string]string{"phase": "after"}, deleted.SelectorLabels,
		"delete selector labels must come from the full preimage")
	require.Empty(t, deleted.PreviousSelectorLabels,
		"DELETED carries only its last-known selector labels, not a second prior-label snapshot")
}
