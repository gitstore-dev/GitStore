// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/listwatch"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func TestProductLiveAuthorityT011Bridge(t *testing.T) {
	apiURL := strings.TrimSpace(os.Getenv("GITSTORE_T011_API_URL"))
	triggerURL := strings.TrimSpace(os.Getenv("GITSTORE_T011_TRIGGER_URL"))
	namespace := strings.TrimSpace(os.Getenv("GITSTORE_T011_NAMESPACE"))
	checkpointRoot := strings.TrimSpace(os.Getenv("GITSTORE_T011_CHECKPOINT_ROOT"))
	token := strings.TrimSpace(os.Getenv("GITSTORE_T011_TOKEN"))
	if apiURL == "" || triggerURL == "" || namespace == "" || checkpointRoot == "" || token == "" {
		t.Skip("set the GITSTORE_T011_* variables from the isolated API bridge harness")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	client := graphqlclient.New(apiURL, graphqlclient.NewStaticToken(token))
	watcher := listwatch.NewProductListWatcher(client)
	products := make([]categorytaxonomy.Product, 0, 251)
	cursor, err := watcher.ListPages(ctx, func(page []categorytaxonomy.Product) error {
		products = append(products, page...)
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, cursor)
	require.Len(t, products, 251, "authority-backed Product pages must enumerate the complete two-page fixture")
	seen := make(map[string]struct{}, len(products))
	for _, product := range products {
		require.Equal(t, namespace, product.Namespace)
		require.NotEmpty(t, product.UID)
		if _, exists := seen[product.Name]; exists {
			t.Fatalf("Product %q appeared more than once", product.Name)
		}
		seen[product.Name] = struct{}{}
	}

	recovery, err := watcher.WatchRecovery(ctx, cursor)
	require.NoError(t, err)
	defer recovery.Stop()
	replayName := fmt.Sprintf("t011-replay-%d", time.Now().UnixNano())
	triggerBody, err := json.Marshal(map[string]string{"name": replayName})
	require.NoError(t, err)
	triggerRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, triggerURL, bytes.NewReader(triggerBody))
	require.NoError(t, err)
	triggerRequest.Header.Set("Content-Type", "application/json")
	triggerResponse, err := http.DefaultClient.Do(triggerRequest)
	require.NoError(t, err)
	require.NoError(t, triggerResponse.Body.Close())
	require.Equal(t, http.StatusNoContent, triggerResponse.StatusCode)
	replayResourceVersion := ""
	require.Eventually(t, func() bool {
		select {
		case event, ok := <-recovery.Events():
			if ok && event.Type == listwatch.Added && event.Object.Namespace == namespace && event.Object.Name == replayName {
				replayResourceVersion = event.ResourceVersion
				return true
			}
		default:
		}
		return false
	}, 15*time.Second, 20*time.Millisecond, "authority CDC event must replay through GraphQL and the controller watcher")
	requireT011CursorAfter(t, replayResourceVersion, cursor)

	target, err := url.Parse(apiURL)
	require.NoError(t, err)
	target.Path, target.RawPath, target.RawQuery = "", "", ""
	proxyURL, blocked, release, failPage := newProductListFailureProxy(t, target)
	defer proxyURL.Close()

	checkpointDir, err := os.MkdirTemp(checkpointRoot, "product-checkpoint-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(checkpointDir)) })
	store, err := checkpoint.OpenDiskStore(checkpointDir, "Product")
	require.NoError(t, err)
	defer store.Close()
	old := categorytaxonomy.Product{UID: "previous", Namespace: namespace, Name: "previous", ResourceVersion: "1"}
	oldKey := types.WorkItemKey{Kind: "Product", Namespace: namespace, Name: old.Name}
	oldValue, err := json.Marshal(old)
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, store.PutSnapshotPage(ctx, generation, []checkpoint.DiskItem{{Key: oldKey, Version: "1", Value: oldValue}}))
	cursorParts := strings.Split(cursor, ":")
	require.Len(t, cursorParts, 3)
	expiredEpoch := "00000000-0000-4000-8000-000000000001"
	if expiredEpoch == cursorParts[1] {
		expiredEpoch = "00000000-0000-4000-8000-000000000002"
	}
	expiredCursor := fmt.Sprintf("rwv1:%s:0", expiredEpoch)
	require.NoError(t, store.FinishSnapshot(ctx, generation, expiredCursor))
	_, initialCheckpointCursor, err := store.Active(ctx)
	require.NoError(t, err)
	require.Equal(t, expiredCursor, initialCheckpointCursor)

	expiredWatcher, err := listwatch.NewProductListWatcher(
		graphqlclient.New(proxyURL.URL+"/admin/graphql", graphqlclient.NewStaticToken(token)),
	).Watch(ctx, expiredCursor)
	require.NoError(t, err)
	defer expiredWatcher.Stop()
	require.ErrorIs(t, waitForT011WatcherError(t, expiredWatcher), listwatch.ErrWatchExpired,
		"the live authority API must reject the exact checkpoint cursor as expired")

	runner := &listwatch.Runner[categorytaxonomy.Product]{
		Kind: "Product", Disk: store, Cache: cache.New[categorytaxonomy.Product](),
		ListWatcher: listwatch.NewProductListWatcher(graphqlclient.New(proxyURL.URL+"/admin/graphql", graphqlclient.NewStaticToken(token))),
		KeyFunc: func(product categorytaxonomy.Product) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Product", Namespace: product.Namespace, Name: product.Name}
		},
		RevisionFunc:         func(product categorytaxonomy.Product) string { return product.ResourceVersion },
		WaitForWatchBookmark: true,
		MaxBackoff:           10 * time.Millisecond,
	}
	failPage.Store(true)
	runnerDone := make(chan error, 1)
	go func() { runnerDone <- runner.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-runnerDone:
		case <-time.After(5 * time.Second):
			t.Error("disk-backed Product runner did not stop")
		}
	}()

	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatalf("relist did not reach the injected second page: %v", ctx.Err())
	case <-time.After(30 * time.Second):
		t.Fatal("relist did not reach the injected second page")
	}
	_, checkpointCursor, err := store.Active(context.Background())
	require.NoError(t, err)
	require.Equal(t, expiredCursor, checkpointCursor, "partial relist must not advance the active cursor")
	rows, _, err := store.DataPage(context.Background(), "", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1, "partial relist must not replace the active snapshot")
	require.Equal(t, oldKey, rows[0].Key)
	close(release)

	require.Eventually(t, func() bool {
		_, currentCursor, activeErr := store.Active(context.Background())
		return activeErr == nil && currentCursor != expiredCursor && !runner.Cache.RecoveryState().Recovering
	}, 30*time.Second, 20*time.Millisecond, "runner must recover by completing a fresh authority relist")
	_, checkpointCursor, err = store.Active(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, expiredCursor, checkpointCursor)
	var allRows []checkpoint.DiskItem
	after := ""
	for {
		page, next, pageErr := store.DataPage(context.Background(), after, 100)
		require.NoError(t, pageErr)
		allRows = append(allRows, page...)
		if len(page) == 0 || len(page) < 100 {
			break
		}
		after = next
	}
	rows = allRows
	require.Len(t, rows, 252)
	for _, row := range rows {
		require.NotEqual(t, old.Name, row.Key.Name)
	}
}

func requireT011CursorAfter(t *testing.T, current, previous string) {
	t.Helper()
	parse := func(raw string) (string, uint64) {
		t.Helper()
		parts := strings.Split(raw, ":")
		require.Len(t, parts, 3)
		require.Equal(t, "rwv1", parts[0])
		sequence, err := strconv.ParseUint(parts[2], 36, 64)
		require.NoError(t, err)
		return parts[1], sequence
	}
	currentEpoch, currentSequence := parse(current)
	previousEpoch, previousSequence := parse(previous)
	require.Equal(t, previousEpoch, currentEpoch, "replayed event must stay in the bootstrap journal epoch")
	require.Greater(t, currentSequence, previousSequence, "replayed event cursor must be after the captured bootstrap cursor")
}

func waitForT011WatcherError(
	t *testing.T,
	watcher listwatch.Watcher[categorytaxonomy.Product],
) error {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-watcher.Events():
			if !ok {
				return watcher.Err()
			}
		case <-timer.C:
			t.Fatal("expired-cursor watch did not terminate")
			return nil
		}
	}
}

func newProductListFailureProxy(t *testing.T, target *url.URL) (*httptest.Server, <-chan struct{}, chan<- struct{}, *atomic.Bool) {
	t.Helper()
	blocked := make(chan struct{})
	release := make(chan struct{})
	failPage := &atomic.Bool{}
	upstream := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			var request struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error(err)
				return
			}
			after, _ := request.Variables["after"].(string)
			if strings.Contains(request.Query, "products(") && after != "" && failPage.CompareAndSwap(true, false) {
				close(blocked)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": "injected incomplete authority page"}}})
				return
			}
		}
		upstream.ServeHTTP(w, r)
	}))
	return proxy, blocked, release, failPage
}
