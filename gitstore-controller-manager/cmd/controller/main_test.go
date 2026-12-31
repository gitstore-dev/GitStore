// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/config"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/listwatch"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/manager"
	namespacecontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/namespace"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/productvariant"
	rbaccontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/rbac"
	repositorycontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/repository"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/secret"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	translationcontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/translation"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/gitstore-dev/gitstore/secretmaterial"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"go.uber.org/zap"
)

func TestRBACNativeProcess(t *testing.T) {
	path := os.Getenv("GITSTORE_RBAC_NATIVE_TEST_CONFIG")
	if path == "" {
		t.Skip("owned native RBAC process fixture not selected")
	}
	require.Equal(t, "1", os.Getenv("GITSTORE_RBAC_NATIVE_TEST_OWNED"), "explicit ownership acknowledgement is required")
	args := os.Args
	os.Args = []string{"owned-rbac-controller", "--config-file", path}
	defer func() { os.Args = args }()
	run(true)
	if receipt := os.Getenv("GITSTORE_RBAC_NATIVE_TEST_CHECKPOINT_RECEIPT"); receipt != "" {
		dir := os.Getenv("GITSTORE_CONTROLLER__CHECKPOINT__DIR")
		require.True(t, filepath.IsAbs(dir))
		db, err := leveldb.OpenFile(filepath.Join(dir, "Namespace.disk"), &opt.Options{ReadOnly: true})
		require.NoError(t, err, "inspect only after the process has closed its checkpoint writer")
		defer func() { require.NoError(t, db.Close()) }()
		schema, err := db.Get([]byte("schema"), nil)
		require.NoError(t, err)
		require.Equal(t, "gitstore-checkpoint", string(schema))
		state := make(map[string]any)
		for _, key := range []string{"active", "generation", "staging"} {
			value, err := db.Get([]byte(key), nil)
			if errors.Is(err, leveldb.ErrNotFound) {
				state[key] = uint64(0)
				continue
			}
			require.NoError(t, err)
			require.Len(t, value, 8)
			state[key] = binary.BigEndian.Uint64(value)
		}
		cursor, err := db.Get([]byte("cursor"), nil)
		require.NoError(t, err)
		state["hasCursor"] = len(cursor) > 0
		data, err := json.Marshal(state)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(receipt, data, 0600))
	}
}

func TestRBACPrimaryGroupPersistsWorkAcrossIndependentReplicaReplacement(t *testing.T) {
	for replica := range 2 {
		t.Run(fmt.Sprintf("replica-%d", replica), func(t *testing.T) {
			dir := t.TempDir()
			cfg := &config.Config{Controller: config.ControllerConfig{Checkpoint: config.CheckpointConfig{Dir: dir}}}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			mgr := manager.New()
			var runners sync.WaitGroup
			client := graphqlclient.New("http://unused.invalid/admin/graphql", graphqlclient.NewStaticToken("enrolled"))
			closeStores, err := registerDiskControllersWithRBAC(ctx, &runners, mgr, cfg, zap.NewNop(), client, true)
			require.NoError(t, err)
			runners.Wait()
			for _, kind := range []string{"Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding", rbaccontroller.NamespaceCleanupWorkKind} {
				namespace := ""
				if kind == "Role" || kind == "RoleBinding" {
					namespace = "shop"
				}
				key := types.WorkItemKey{Kind: kind, Namespace: namespace, Name: "pending"}
				require.True(t, mgr.KindStats()[kind].Registered)
				require.NoError(t, mgr.Enqueue(key))
			}
			require.NoError(t, closeStores())
			for _, kind := range []string{"Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding", rbaccontroller.NamespaceCleanupWorkKind} {
				store, err := checkpoint.OpenDiskStore(dir, kind)
				require.NoError(t, err)
				work, err := store.Pending(t.Context(), "", 10)
				require.NoError(t, err)
				require.Len(t, work, 1)
				require.Equal(t, kind, work[0].Key.Kind)
				if kind == rbaccontroller.NamespaceCleanupWorkKind {
					progressed, err := store.ProcessFanout(t.Context())
					require.NoError(t, err, "an idle work-only poller must not require a resource snapshot")
					require.False(t, progressed)
				}
				require.NoError(t, store.Close())
			}
		})
	}
}

func TestRBACRoleLifecycleNotifiesDependentsAcrossCheckpointReplacement(t *testing.T) {
	for _, kind := range []string{"Role", "ClusterRole"} {
		for _, change := range []string{"status", "generation", "terminating", "replacement"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				for _, delivery := range []string{"watch", "relist"} {
					t.Logf("delivery=%s", delivery)
					ctx, dir := t.Context(), t.TempDir()
					runner := newRBACDiskRunner(kind, nil, nil, &config.Config{}, zap.NewNop())
					resource := rbaccontroller.Resource{Kind: kind, Metadata: rbaccontroller.Metadata{
						UID: "original-role", Name: "reader", ResourceVersion: "1", Generation: 1,
					}}
					if kind == "Role" {
						resource.Metadata.Namespace = "shop"
					}
					item := func(resource rbaccontroller.Resource) checkpoint.DiskItem {
						data, err := json.Marshal(resource)
						require.NoError(t, err)
						result := checkpoint.DiskItem{Key: resource.Key(), Version: resource.Metadata.ResourceVersion,
							Value: data, Indexes: runner.DiskIndexes(resource), Related: runner.DiskRelated(resource)}
						if runner.DiskRelatedVersion != nil {
							result.RelatedVersion = runner.DiskRelatedVersion(resource)
						}
						return result
					}
					store, err := checkpoint.OpenDiskStore(dir, kind)
					require.NoError(t, err)
					generation, err := store.BeginSnapshot(ctx)
					require.NoError(t, err)
					require.NoError(t, store.PutSnapshotPage(ctx, generation, []checkpoint.DiskItem{item(resource)}))
					require.NoError(t, store.FinishSnapshot(ctx, generation, "rwv1:test:1"))
					related, err := store.RelatedPending(ctx, "", 10)
					require.NoError(t, err)
					require.Len(t, related, 1)
					acknowledged, err := store.AcknowledgeRelated(ctx, related[0].Key, related[0].Token)
					require.NoError(t, err)
					require.True(t, acknowledged)
					require.NoError(t, store.Close())
					store, err = checkpoint.OpenDiskStore(dir, kind)
					require.NoError(t, err)
					t.Cleanup(func() { _ = store.Close() })
					resource.Metadata.ResourceVersion = "2"
					switch change {
					case "status":
						resource.Status.ObservedGeneration = 1
					case "generation":
						resource.Metadata.Generation = 2
					case "terminating":
						now := time.Now().UTC()
						resource.Metadata.DeletionTimestamp = &now
					case "replacement":
						resource.Metadata.UID = "replacement-role"
					}
					if delivery == "relist" {
						generation, err = store.BeginSnapshot(ctx)
						require.NoError(t, err)
						require.NoError(t, store.PutSnapshotPage(ctx, generation, []checkpoint.DiskItem{item(resource)}))
						require.NoError(t, store.FinishSnapshot(ctx, generation, "rwv1:test:2"))
					} else {
						require.NoError(t, store.Apply(ctx, item(resource), false, true, "rwv1:test:2"))
					}
					require.NoError(t, store.Close())
					store, err = checkpoint.OpenDiskStore(dir, kind)
					require.NoError(t, err)
					related, err = store.RelatedPending(ctx, "", 10)
					require.NoError(t, err)
					if delivery == "watch" && (change == "status" || change == "generation") {
						require.Empty(t, related, "unchanged role identity/lifecycle must not fan out")
					} else {
						require.Len(t, related, 1, "lifecycle changes and cold relists must preserve dependent work")
						require.Equal(t, types.WorkItemKey{Kind: "RBACRoleChanged",
							Namespace: resource.Metadata.Namespace, Name: kind + "/" + resource.Metadata.Name}, related[0].Key)
					}
					require.NoError(t, store.Close())
				}
			})
		}
	}
}

type ownerCatchupSource struct {
	pages [][]namespacecontroller.Namespace
	lists atomic.Int64
}

func (*ownerCatchupSource) List(context.Context) (listwatch.ListResponse[namespacecontroller.Namespace], error) {
	return listwatch.ListResponse[namespacecontroller.Namespace]{}, errors.New("owner catch-up must use streaming pages")
}

func (s *ownerCatchupSource) ListPages(_ context.Context, visit func([]namespacecontroller.Namespace) error) (string, error) {
	s.lists.Add(1)
	for _, page := range s.pages {
		if err := visit(page); err != nil {
			return "", err
		}
	}
	return "rwv1:test:1", nil
}

type ownerCatchupWatch struct {
	events chan listwatch.WatchEvent[namespacecontroller.Namespace]
}

func (w *ownerCatchupWatch) Events() <-chan listwatch.WatchEvent[namespacecontroller.Namespace] {
	return w.events
}
func (*ownerCatchupWatch) Err() error { return nil }
func (*ownerCatchupWatch) Stop()      {}

func (*ownerCatchupSource) Watch(context.Context, string) (listwatch.Watcher[namespacecontroller.Namespace], error) {
	watch := &ownerCatchupWatch{events: make(chan listwatch.WatchEvent[namespacecontroller.Namespace], 1)}
	watch.events <- listwatch.WatchEvent[namespacecontroller.Namespace]{Type: listwatch.ReplayComplete, ResourceVersion: "rwv1:test:2"}
	return watch, nil
}

func TestExistingUSERNamespaceCatchupPagesAndPendingWorkSurviveReplacement(t *testing.T) {
	for range 2 {
		root := t.TempDir()
		source := &ownerCatchupSource{pages: [][]namespacecontroller.Namespace{
			{{UID: "namespace-alice", Name: "alice", Tier: "USER", OwnerKind: "USER", OwnerSubject: "staff-subject-alice", ResourceVersion: "1"}},
			{{UID: "namespace-bob", Name: "bob", Tier: "USER", OwnerKind: "USER", OwnerSubject: "staff-subject-bob", ResourceVersion: "1"}},
		}}
		for range 2 {
			store, err := checkpoint.OpenDiskStore(root, "Namespace")
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			runner := newDiskRunner("Namespace", source, store, &config.Config{}, zap.NewNop(),
				func(namespace namespacecontroller.Namespace) types.WorkItemKey {
					return types.WorkItemKey{Kind: "Namespace", Name: namespace.Name}
				}, func(namespace namespacecontroller.Namespace) string { return namespace.ResourceVersion })
			done := make(chan error, 1)
			go func() { defer close(done); done <- runner.Run(ctx) }()
			t.Cleanup(func() { cancel(); <-done; _ = store.Close() })
			require.Eventually(t, func() bool {
				return runner.Cache.HasSynced() && !runner.Cache.RecoveryState().Recovering
			}, 5*time.Second, time.Millisecond)
			work, err := store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Len(t, work, 2, "cold migration work cannot disappear before owner provisioning succeeds")
			for _, pending := range work {
				namespace, found, err := runner.Lookup(t.Context(), pending.Key)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, "USER", namespace.Tier)
				require.Equal(t, "staff-subject-"+namespace.Name, namespace.OwnerSubject,
					"persist the immutable subject, never replace it with a username")
			}
			require.EqualValues(t, 1, source.lists.Load(), "replacement resumes durable work without another full list")
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("catch-up runner did not stop before replacement")
			}
			require.NoError(t, store.Close())
		}
	}
}

func TestTranslationSourceIndexesUseOnlyMatchingPrivateBinding(t *testing.T) {
	const (
		translationID          = "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDAw"
		replacementTranslation = "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDA2"
		namespaceID            = "Z2lkOi8vR2l0U3RvcmUvTmFtZXNwYWNlLzEyM2U0NTY3LWU4OWItMTJkMy1hNDU2LTQyNjYxNDE3NDAwMQ=="
		targetID               = "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDI="
	)
	for _, scenario := range []string{"matching", "source-replaced", "source-updated", "not-found", "unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			source := translationcontroller.Resource{
				Metadata: translationcontroller.Metadata{UID: translationID, Namespace: "shop", Name: "fr", ResourceVersion: "1", Generation: 1},
				Spec:     json.RawMessage(`{"targetRef":{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"laptop"}}`),
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "unavailable" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				if scenario == "not-found" {
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"errors": []any{
						map[string]any{"message": "binding not found", "extensions": map[string]any{"code": "NOT_FOUND"}},
					}}))
					return
				}
				binding := map[string]any{"translationID": source.Metadata.UID, "sourceVersion": "1",
					"bindingVersion": "1", "referenceEpoch": "epoch", "namespaceUID": namespaceID, "boundUID": targetID}
				if scenario == "source-replaced" {
					binding["translationID"] = replacementTranslation
				}
				if scenario == "source-updated" {
					binding["sourceVersion"] = "2"
				}
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"translationBinding": binding}}))
			}))
			defer server.Close()
			client := translationcontroller.NewGraphQLClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("enrolled")))
			raw, err := json.Marshal(source)
			require.NoError(t, err)
			item := checkpoint.DiskItem{Key: types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "fr"}, Version: "1", Value: raw}
			err = prepareTranslationSource(client, zap.NewNop())(t.Context(), source, &item)
			require.NoError(t, err)
			store, err := checkpoint.OpenDiskStore(t.TempDir(), "Translation")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			generation, err := store.BeginSnapshot(t.Context())
			require.NoError(t, err)
			require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{item}))
			require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal@one"))
			work, err := store.Pending(t.Context(), "", 256)
			require.NoError(t, err)
			require.Len(t, work, 1)
			_, err = store.Acknowledge(t.Context(), item.Key, work[0].Token)
			require.NoError(t, err)
			target := translationcontroller.TargetObservation{
				Target: translationcontroller.DependencyTarget{NamespaceUID: namespaceID, APIVersion: "catalog.gitstore.dev/v1beta1",
					Kind: "Product", Name: "laptop", UID: targetID},
				ResourceVersion: "1", Generation: 1, ContentDigest: "material",
			}
			require.NoError(t, translationcontroller.QueueTargetChange(t.Context(), store, nil, &target))
			for range 8 {
				progress, err := store.ProcessFanout(t.Context())
				require.NoError(t, err)
				if !progress {
					break
				}
			}
			if scenario == "matching" {
				require.EqualValues(t, 1, store.Counts().Pending)
			} else {
				require.Zero(t, store.Counts().Pending, "stale or absent bindings cannot supply mismatched opaque identity")
				require.NoError(t, translationcontroller.QueueNamespaceChange(t.Context(), store, "shop"))
				for range 8 {
					progress, err := store.ProcessFanout(t.Context())
					require.NoError(t, err)
					if !progress {
						break
					}
				}
				require.EqualValues(t, 1, store.Counts().Pending, "unproved binding identity retains conservative namespace invalidation")
			}
		})
	}
}

type staticPagedList[T any] struct {
	items      []T
	cursor     string
	calls      atomic.Int32
	watchCalls chan struct{}
}

func (l *staticPagedList[T]) ListPages(_ context.Context, visit func([]T) error) (string, error) {
	l.calls.Add(1)
	return l.cursor, visit(l.items)
}

func (l *staticPagedList[T]) List(context.Context) (listwatch.ListResponse[T], error) {
	return listwatch.ListResponse[T]{Items: l.items, ResourceVersion: l.cursor}, nil
}

func (l *staticPagedList[T]) Watch(ctx context.Context, _ string) (listwatch.Watcher[T], error) {
	if l.watchCalls != nil {
		select {
		case l.watchCalls <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

type bindingValidationStub struct {
	client              *translationcontroller.GraphQLClient
	namespaceUID        string
	blockedName         string
	validationAvailable *atomic.Bool
}

func (s bindingValidationStub) ValidationSnapshot(ctx context.Context, key types.WorkItemKey, sourceID, sourceVersion string) (*translationcontroller.ValidationSnapshot, error) {
	if key.Name == s.blockedName && (s.validationAvailable == nil || !s.validationAvailable.Load()) {
		return nil, errors.New("validation snapshot is temporarily inconsistent")
	}
	binding, err := s.client.GetBinding(ctx, key.Namespace, key.Name)
	if err != nil {
		return nil, err
	}
	return &translationcontroller.ValidationSnapshot{
		SourceID: sourceID, SourceVersion: sourceVersion, SourceDigest: "source-digest",
		NamespaceUID: s.namespaceUID, Binding: binding,
	}, nil
}

func (bindingValidationStub) BindTarget(context.Context, string, string, *translationcontroller.BindingState, string) (*translationcontroller.BindingState, error) {
	return nil, errors.New("unexpected target binding mutation")
}

type noopTranslationStatusClient struct{}

func (noopTranslationStatusClient) Apply(context.Context, types.WorkItemKey, *status.StatusPatch) error {
	return nil
}

func runRunnerToWatch(t *testing.T, run func(context.Context) error, watchCalls <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	select {
	case <-watchCalls:
		cancel()
	case err := <-done:
		cancel()
		require.FailNow(t, "runner exited before opening watch", "error: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		require.FailNow(t, "runner did not finish its staged snapshot")
	}
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "runner did not stop after cancellation")
	}
}

func TestTranslationSnapshotIsolatesBindingErrorsAndRefreshesUIDIndexesOnRetry(t *testing.T) {
	const (
		opaqueTranslationID = "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDA2"
		opaqueHealthyID     = "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDA3"
		opaqueInvalidID     = "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDA4"
		opaqueQuarantineID  = "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDA5"
		opaqueNamespaceID   = "Z2lkOi8vR2l0U3RvcmUvTmFtZXNwYWNlLzEyM2U0NTY3LWU4OWItMTJkMy1hNDU2LTQyNjYxNDE3NDAwMQ=="
		opaqueProductID     = "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDI="
		opaquePhoneID       = "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDM="
		opaqueOldBoundID    = "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMTA="
		opaqueNewBoundID    = "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMTE="
	)
	const rawTranslationID, rawNamespaceID, rawProductID = "legacy-translation-uid", "legacy-namespace-uid", "legacy-product-uid"

	sourceStore, err := checkpoint.OpenDiskStore(t.TempDir(), "Translation")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sourceStore.Close()) })
	failedSource := translationcontroller.Resource{
		Metadata: translationcontroller.Metadata{UID: opaqueTranslationID, Namespace: "shop", Name: "fr", ResourceVersion: "2", Generation: 1},
		Spec:     json.RawMessage(`{"targetRef":{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"laptop"}}`),
	}
	healthySource := translationcontroller.Resource{
		Metadata: translationcontroller.Metadata{UID: opaqueHealthyID, Namespace: "shop", Name: "de", ResourceVersion: "2", Generation: 1},
		Spec:     json.RawMessage(`{"targetRef":{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"phone"}}`),
	}
	invalidSource := translationcontroller.Resource{
		Metadata: translationcontroller.Metadata{UID: opaqueInvalidID, Namespace: "shop", Name: "broken", ResourceVersion: "2", Generation: 1},
		Spec:     json.RawMessage(`{"targetRef":{}}`),
	}
	quarantinedSource := translationcontroller.Resource{
		Metadata: translationcontroller.Metadata{UID: opaqueQuarantineID, Namespace: "shop", Name: "stale-binding", ResourceVersion: "2", Generation: 1},
		Spec:     json.RawMessage(`{"targetRef":{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"tablet"}}`),
	}
	oldSource := failedSource
	oldSource.Metadata.UID, oldSource.Metadata.ResourceVersion = rawTranslationID, "1"
	oldBoundUID := rawProductID
	oldBinding := &translationcontroller.BindingState{
		TranslationID: rawTranslationID, SourceVersion: "1", BindingVersion: "1", ReferenceEpoch: "old",
		NamespaceUID: rawNamespaceID, BoundUID: &oldBoundUID,
	}
	oldIndexes, err := translationcontroller.SourceDependencyIndexes(oldSource, oldBinding)
	require.NoError(t, err)
	oldValue, err := json.Marshal(oldSource)
	require.NoError(t, err)
	generation, err := sourceStore.BeginSnapshot(t.Context())
	require.NoError(t, err)
	sourceKey := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "fr"}
	require.NoError(t, sourceStore.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{
		{Key: sourceKey, Version: "1", Value: oldValue, Indexes: oldIndexes},
	}))
	require.NoError(t, sourceStore.FinishSnapshot(t.Context(), generation, "legacy-raw-id-cursor"))

	var bindingCalls atomic.Int32
	var failedBindingCalls atomic.Int32
	var repairedBindingCalls atomic.Int32
	var healthyBindingCalls atomic.Int32
	var repaired atomic.Bool
	var quarantineRepaired atomic.Bool
	bindingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Variables struct {
				Name string `json:"name"`
			} `json:"variables"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		bindingCalls.Add(1)
		if request.Variables.Name == failedSource.Metadata.Name && !repaired.Load() {
			failedBindingCalls.Add(1)
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"errors": []any{
				map[string]any{"message": "repair required", "extensions": map[string]any{
					"code": "TRANSLATION_UNAVAILABLE", "retryable": true,
				}},
			}}))
			return
		}
		source, targetUID := failedSource, opaqueProductID
		switch request.Variables.Name {
		case healthySource.Metadata.Name:
			source, targetUID = healthySource, opaquePhoneID
			healthyBindingCalls.Add(1)
		case invalidSource.Metadata.Name:
			source = invalidSource
			repairedBindingCalls.Add(1)
		case quarantinedSource.Metadata.Name:
			source, targetUID = quarantinedSource, opaqueOldBoundID
			if quarantineRepaired.Load() {
				targetUID = opaqueNewBoundID
			}
			repairedBindingCalls.Add(1)
		default:
			repairedBindingCalls.Add(1)
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"translationBinding": map[string]any{
				"translationID": source.Metadata.UID, "sourceVersion": source.Metadata.ResourceVersion, "bindingVersion": "2",
				"referenceEpoch": "new", "namespaceUID": opaqueNamespaceID, "boundUID": targetUID,
			},
		}}))
	}))
	defer bindingServer.Close()
	bindingClient := translationcontroller.NewGraphQLClient(graphqlclient.New(bindingServer.URL, graphqlclient.NewStaticToken("enrolled")))
	sourcePages := &staticPagedList[translationcontroller.Resource]{
		items: []translationcontroller.Resource{failedSource, healthySource, invalidSource, quarantinedSource}, cursor: "opaque-source-cursor", watchCalls: make(chan struct{}, 4),
	}
	sourceCache := cache.New[translationcontroller.Resource]()
	sourceRunner := &listwatch.Runner[translationcontroller.Resource]{
		Kind: "Translation", ListWatcher: sourcePages, Cache: sourceCache, Disk: sourceStore,
		DiskProjectionVersion: "opaque-graph-identities-v1", MaxBackoff: time.Second,
		RequeueUnchanged: true,
		KeyFunc: func(resource translationcontroller.Resource) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Translation", Namespace: resource.Metadata.Namespace, Name: resource.Metadata.Name}
		},
		RevisionFunc:    func(resource translationcontroller.Resource) string { return resource.Metadata.ResourceVersion },
		PrepareDiskItem: prepareTranslationSource(bindingClient, zap.NewNop()),
	}

	runRunnerToWatch(t, sourceRunner.Run, sourcePages.watchCalls)
	sourceCache.EndRecovery()
	require.EqualValues(t, 1, sourcePages.calls.Load(), "the persistent per-source binding error must not restart the whole list")
	require.EqualValues(t, 1, failedBindingCalls.Load())
	require.EqualValues(t, 1, healthyBindingCalls.Load(), "the unaffected source still gets its authoritative UID indexes")
	_, cursor, err := sourceStore.Active(t.Context())
	require.NoError(t, err)
	require.Equal(t, "opaque-source-cursor", cursor)
	failedKey := sourceKey
	healthyKey := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "de"}
	failedItem, found, _, err := sourceStore.Read(t.Context(), failedKey)
	require.NoError(t, err)
	require.True(t, found)
	healthyItem, found, _, err := sourceStore.Read(t.Context(), healthyKey)
	require.NoError(t, err)
	require.True(t, found)
	invalidKey := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "broken"}
	invalidItem, found, _, err := sourceStore.Read(t.Context(), invalidKey)
	require.NoError(t, err)
	require.True(t, found)
	quarantinedKey := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "stale-binding"}
	quarantinedItem, found, _, err := sourceStore.Read(t.Context(), quarantinedKey)
	require.NoError(t, err)
	require.True(t, found)
	fallbackIndexes, err := translationcontroller.SourceDependencyIndexes(failedSource, nil)
	require.NoError(t, err)
	healthyTargetUID := opaquePhoneID
	healthyIndexes, err := translationcontroller.SourceDependencyIndexes(healthySource, &translationcontroller.BindingState{
		TranslationID: opaqueHealthyID, SourceVersion: "2", BindingVersion: "2", ReferenceEpoch: "new",
		NamespaceUID: opaqueNamespaceID, BoundUID: &healthyTargetUID,
	})
	require.NoError(t, err)
	require.Equal(t, fallbackIndexes, failedItem.Indexes)
	require.Equal(t, healthyIndexes, healthyItem.Indexes)
	namespaceIndex, err := translationcontroller.NamespaceDependencyIndex("shop")
	require.NoError(t, err)
	require.Equal(t, []string{namespaceIndex}, invalidItem.Indexes, "an invalid dependency projection falls back safely without blocking the staged list")
	oldQuarantineUID := opaqueOldBoundID
	quarantinedOldIndexes, err := translationcontroller.SourceDependencyIndexes(quarantinedSource, &translationcontroller.BindingState{
		TranslationID: opaqueQuarantineID, SourceVersion: "2", BindingVersion: "2", ReferenceEpoch: "new",
		NamespaceUID: opaqueNamespaceID, BoundUID: &oldQuarantineUID,
	})
	require.NoError(t, err)
	require.Equal(t, quarantinedOldIndexes, quarantinedItem.Indexes)
	newQuarantineUID := opaqueNewBoundID
	quarantinedNewIndexes, err := translationcontroller.SourceDependencyIndexes(quarantinedSource, &translationcontroller.BindingState{
		TranslationID: opaqueQuarantineID, SourceVersion: "2", BindingVersion: "2", ReferenceEpoch: "new",
		NamespaceUID: opaqueNamespaceID, BoundUID: &newQuarantineUID,
	})
	require.NoError(t, err)
	repairedTargetUID := opaqueProductID
	repairedIndexes, err := translationcontroller.SourceDependencyIndexes(failedSource, &translationcontroller.BindingState{
		TranslationID: opaqueTranslationID, SourceVersion: "2", BindingVersion: "2", ReferenceEpoch: "new",
		NamespaceUID: opaqueNamespaceID, BoundUID: &repairedTargetUID,
	})
	require.NoError(t, err)
	staleIndexes := oldIndexes[2:]
	for _, staleIndex := range staleIndexes {
		staleCount, err := sourceStore.IndexCount(t.Context(), staleIndex)
		require.NoError(t, err)
		require.Zero(t, staleCount, "staged publication must remove the old raw namespace/UID membership")
	}
	pending, err := sourceStore.Pending(t.Context(), "", 64)
	require.NoError(t, err)
	require.Len(t, pending, 4, "all Translation items converge to reconciliation after staged publication")

	reconciler := translationcontroller.NewReconcilerWithLookup(sourceRunner.Lookup,
		bindingValidationStub{
			client: bindingClient, namespaceUID: opaqueNamespaceID,
			blockedName: quarantinedSource.Metadata.Name, validationAvailable: &quarantineRepaired,
		}, noopTranslationStatusClient{}).
		WithIndexRefresher(func(ctx context.Context, source translationcontroller.Resource, binding *translationcontroller.BindingState) error {
			return refreshTranslationSourceIndexes(ctx, sourceStore, source, binding, zap.NewNop())
		})
	mgr := manager.New()
	require.NoError(t, mgr.Register(manager.ReconcilerRegistration{
		Kind: "Translation", Reconciler: reconciler, Cache: sourceCache, Disk: sourceStore,
		InitialInterval: 10 * time.Millisecond, MaxInterval: 50 * time.Millisecond, MaxAttempts: 2,
		ResyncInterval: 200 * time.Millisecond, RequeueQuarantinedOnResync: true,
	}))
	ctx, cancel := context.WithCancel(t.Context())
	managerDone := make(chan error, 1)
	go func() { managerDone <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-managerDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "manager did not stop after cancellation")
		}
	}()
	require.Eventually(t, func() bool {
		return mgr.IsQuarantined(quarantinedKey)
	}, 5*time.Second, 10*time.Millisecond, "a generic Translation failure reaches durable quarantine")
	quarantineRepaired.Store(true)
	require.Eventually(t, func() bool {
		count, countErr := sourceStore.IndexCount(t.Context(), quarantinedNewIndexes[len(quarantinedNewIndexes)-1])
		return countErr == nil && count == 1 && !mgr.IsQuarantined(quarantinedKey)
	}, 5*time.Second, 20*time.Millisecond, "wildcard resync retries after binding repair without source or target changes")
	quarantinedOldIndex := quarantinedOldIndexes[len(quarantinedOldIndexes)-1]
	count, err := sourceStore.IndexCount(t.Context(), quarantinedOldIndex)
	require.NoError(t, err)
	require.Zero(t, count, "repair replaces the quarantined Translation's prior UID index")
	initialFailedCalls := failedBindingCalls.Load()
	require.Eventually(t, func() bool {
		return failedBindingCalls.Load() > initialFailedCalls
	}, 5*time.Second, 10*time.Millisecond, "manager attempts the unavailable binding without quarantining it")
	repaired.Store(true)
	require.Eventually(t, func() bool {
		count, countErr := sourceStore.IndexCount(t.Context(), repairedIndexes[len(repairedIndexes)-1])
		return countErr == nil && count == 1
	}, 5*time.Second, 20*time.Millisecond, "the persisted retry recovers after binding repair without a source or target edit")
	require.False(t, mgr.IsQuarantined(failedKey), "recoverable API unavailability must not quarantine Translation work")
	require.False(t, mgr.IsQuarantined(invalidKey), "an invalid source must not poison unrelated Translation work")
	require.False(t, mgr.IsQuarantined(quarantinedKey), "the repaired Translation remains recovered")
	failedItem, found, _, err = sourceStore.Read(t.Context(), failedKey)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, repairedIndexes, failedItem.Indexes)
	for _, staleIndex := range staleIndexes {
		staleCount, err := sourceStore.IndexCount(t.Context(), staleIndex)
		require.NoError(t, err)
		require.Zero(t, staleCount, "repair replaces rather than retaining stale namespace/UID membership")
	}
	healthyUIDIndex := healthyIndexes[len(healthyIndexes)-1]
	count, err = sourceStore.IndexCount(t.Context(), healthyUIDIndex)
	require.NoError(t, err)
	require.EqualValues(t, 1, count, "the unaffected source retains its correct UID index")
	repairedUIDIndex := repairedIndexes[len(repairedIndexes)-1]
	count, err = sourceStore.IndexCount(t.Context(), repairedUIDIndex)
	require.NoError(t, err)
	require.EqualValues(t, 1, count, "the repaired source receives its current opaque UID index")
	require.GreaterOrEqual(t, repairedBindingCalls.Load(), int32(3), "repaired bindings are fetched during automatic reconciliation")
}

type targetProofStub struct{ version string }

func TestVariantParentHookComposesAndUsesOpaqueProductIdentity(t *testing.T) {
	store, err := checkpoint.OpenDiskStore(t.TempDir(), "ProductVariant")
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	source := productvariant.Variant{ID: "opaque-variant", Namespace: "shop", Name: "blue",
		ResourceVersion: "7", ProductRefName: "shirt", BoundProductID: "opaque-product"}
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: source.Namespace, Name: source.Name}
	item := checkpoint.DiskItem{Key: key, Version: "7", Value: json.RawMessage(`{"id":"opaque-variant"}`)}
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{item}))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "variant-journal"))
	dependencies := productvariant.NewDependencies(store)
	require.NoError(t, dependencies.Record(t.Context(), source))
	item, found, token, err := store.Read(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	// Isolate UID discovery so authored-name discovery cannot hide a raw/root ID mix-up.
	applied, err := store.CompareIndexes(t.Context(), generation, item, item.Indexes[1:])
	require.NoError(t, err)
	require.True(t, applied)
	acknowledged, err := store.Acknowledge(t.Context(), key, token)
	require.NoError(t, err)
	require.True(t, acknowledged)
	previousFailure := errors.New("Translation handoff unavailable")
	product := &listwatch.Runner[categorytaxonomy.Product]{
		BeforeDiskChange: func(context.Context, *categorytaxonomy.Product, *categorytaxonomy.Product) error {
			return previousFailure
		},
	}
	wireVariantParentChanges(dependencies, product)
	parent := categorytaxonomy.Product{ID: "opaque-product", UID: "raw-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9"}
	require.ErrorIs(t, product.BeforeDiskChange(t.Context(), nil, &parent), previousFailure)
	progress, err := store.ProcessFanout(t.Context())
	require.NoError(t, err)
	require.False(t, progress, "an earlier hook failure must leave publication retryable")
	previousFailure = nil
	replacement := parent
	replacement.ID, replacement.UID = "replacement-product", "raw-replacement"
	require.NoError(t, product.BeforeDiskChange(t.Context(), &parent, &replacement))
	for range 10 {
		progress, err = store.ProcessFanout(t.Context())
		require.NoError(t, err)
		if !progress {
			break
		}
	}
	pending, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "same-name replacement must retain the outgoing opaque UID family")
	require.Equal(t, key, pending[0].Key)
	require.NoError(t, store.Close())
	require.Error(t, product.BeforeDiskChange(t.Context(), nil, &replacement), "failed persistence must prevent Product publication")
}

func (s *targetProofStub) ObserveTarget(_ context.Context, namespace, apiVersion, kind, name string) (*translationcontroller.TargetObservation, error) {
	targetUIDs := map[string]string{
		"Product":          "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDI=",
		"ProductVariant":   "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdFZhcmlhbnQvMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDA0",
		"CategoryTaxonomy": "Z2lkOi8vR2l0U3RvcmUvQ2F0ZWdvcnkvMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDEx",
		"Collection":       "Z2lkOi8vR2l0U3RvcmUvQ29sbGVjdGlvbi8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDg=",
		"File":             "Z2lkOi8vR2l0U3RvcmUvRmlsZS8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDk=",
	}
	uid := targetUIDs[kind]
	if uid == "" {
		return nil, fmt.Errorf("unsupported target kind %q", kind)
	}
	return &translationcontroller.TargetObservation{
		Target:          translationcontroller.DependencyTarget{NamespaceUID: "Z2lkOi8vR2l0U3RvcmUvTmFtZXNwYWNlLzEyM2U0NTY3LWU4OWItMTJkMy1hNDU2LTQyNjYxNDE3NDAwMQ==", APIVersion: apiVersion, Kind: kind, Name: name, UID: uid},
		ResourceVersion: s.version, Generation: 1, ContentDigest: "material",
	}, nil
}

func TestAllFiveTranslationTargetHooksAndNamespaceLifetimeUseDurableIndexes(t *testing.T) {
	store, err := checkpoint.OpenDiskStore(t.TempDir(), "Translation")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	kinds := []string{"Product", "ProductVariant", "CategoryTaxonomy", "Collection", "File"}
	sourceIDs := map[string]string{
		"Product":          "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTcwMDA4",
		"ProductVariant":   "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTcwMDA5",
		"CategoryTaxonomy": "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTcwMDEw",
		"Collection":       "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTcwMDEx",
		"File":             "Z2lkOi8vR2l0U3RvcmUvVHJhbnNsYXRpb24vMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTcwMDEy",
	}
	targetIDs := map[string]string{
		"Product":          "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDI=",
		"ProductVariant":   "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdFZhcmlhbnQvMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDA0",
		"CategoryTaxonomy": "Z2lkOi8vR2l0U3RvcmUvQ2F0ZWdvcnkvMTIzZTQ1NjctZTg5Yi0xMmQzLWE0NTYtNDI2NjE0MTc0MDEx",
		"Collection":       "Z2lkOi8vR2l0U3RvcmUvQ29sbGVjdGlvbi8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDg=",
		"File":             "Z2lkOi8vR2l0U3RvcmUvRmlsZS8xMjNlNDU2Ny1lODliLTEyZDMtYTQ1Ni00MjY2MTQxNzQwMDk=",
	}
	var items []checkpoint.DiskItem
	for _, kind := range kinds {
		apiVersion := "catalog.gitstore.dev/v1beta1"
		if kind == "File" {
			apiVersion = "storage.gitstore.dev/v1beta1"
		}
		source := translationcontroller.Resource{
			Metadata: translationcontroller.Metadata{UID: sourceIDs[kind], Namespace: "shop", Name: kind, ResourceVersion: "1", Generation: 1},
			Spec:     json.RawMessage(fmt.Sprintf(`{"targetRef":{"apiVersion":%q,"kind":%q,"name":"target"}}`, apiVersion, kind)),
		}
		uid := targetIDs[kind]
		indexes, err := translationcontroller.SourceDependencyIndexes(source, &translationcontroller.BindingState{
			TranslationID: source.Metadata.UID, SourceVersion: "1", BindingVersion: "1", ReferenceEpoch: "epoch",
			NamespaceUID: "Z2lkOi8vR2l0U3RvcmUvTmFtZXNwYWNlLzEyM2U0NTY3LWU4OWItMTJkMy1hNDU2LTQyNjYxNDE3NDAwMQ==", BoundUID: &uid,
		})
		require.NoError(t, err)
		raw, err := json.Marshal(source)
		require.NoError(t, err)
		items = append(items, checkpoint.DiskItem{
			Key: types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: kind}, Version: "1", Value: raw, Indexes: indexes,
		})
	}
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, items))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "translation-journal@one"))
	clear := func() {
		t.Helper()
		work, err := store.Pending(t.Context(), "", 256)
		require.NoError(t, err)
		for _, pending := range work {
			ok, err := store.Acknowledge(t.Context(), pending.Key, pending.Token)
			require.NoError(t, err)
			require.True(t, ok)
		}
	}
	drain := func() {
		t.Helper()
		for range 64 {
			progress, err := store.ProcessFanout(t.Context())
			require.NoError(t, err)
			if !progress {
				return
			}
		}
		t.Fatal("target handoff did not finish its bounded tasks")
	}
	clear()
	ns := &listwatch.Runner[namespacecontroller.Namespace]{}
	product := &listwatch.Runner[categorytaxonomy.Product]{}
	category := &listwatch.Runner[categorytaxonomy.CategoryTaxonomy]{}
	var targets []*listwatch.Runner[listwatch.TargetMetadataResource]
	for _, kind := range []string{"ProductVariant", "Collection", "File"} {
		targets = append(targets, &listwatch.Runner[listwatch.TargetMetadataResource]{Kind: kind})
	}
	proof := &targetProofStub{version: "1"}
	wireTranslationTargetHandoffs(translationcontroller.NewTargetHandoff(store, proof), store, ns, product, category, targets)
	productBefore := categorytaxonomy.Product{Namespace: "shop", Name: "target", UID: "opaque-product-id", ResourceVersion: "1"}
	categoryBefore := categorytaxonomy.CategoryTaxonomy{Namespace: "shop", Name: "target", UID: "opaque-category-id", ResourceVersion: "1"}
	require.NoError(t, product.BeforeDiskChange(t.Context(), nil, &productBefore))
	drain()
	work, err := store.Pending(t.Context(), "", 256)
	require.NoError(t, err)
	require.Len(t, work, 1)
	require.Equal(t, "Product", work[0].Key.Name)
	clear()
	require.NoError(t, category.BeforeDiskChange(t.Context(), nil, &categoryBefore))
	drain()
	work, err = store.Pending(t.Context(), "", 256)
	require.NoError(t, err)
	require.Len(t, work, 1)
	require.Equal(t, "CategoryTaxonomy", work[0].Key.Name)
	clear()
	for _, runner := range targets {
		target := listwatch.TargetMetadataResource{Kind: runner.Kind,
			Metadata: translationcontroller.Metadata{Namespace: "shop", Name: "target", UID: "opaque-" + runner.Kind, ResourceVersion: "1"}}
		require.NoError(t, runner.BeforeDiskChange(t.Context(), nil, &target))
		drain()
		work, err := store.Pending(t.Context(), "", 256)
		require.NoError(t, err)
		require.Len(t, work, 1)
		require.Equal(t, runner.Kind, work[0].Key.Name)
		clear()
		proof.version = "2"
		next := target
		next.Metadata.ResourceVersion = "2"
		require.NoError(t, runner.BeforeDiskChange(t.Context(), &target, &next))
		drain()
		require.Zero(t, store.Counts().Pending, "a status-only target event must not invalidate an unpinned source")
		proof.version = "1"
	}
	before := namespacecontroller.Namespace{UID: "old-namespace", Name: "shop"}
	after := namespacecontroller.Namespace{UID: "new-namespace", Name: "shop"}
	require.NoError(t, ns.BeforeDiskChange(t.Context(), &before, &after))
	drain()
	require.EqualValues(t, len(kinds), store.Counts().Pending, "namespace recreation must include old-incarnation dependencies")
	_, cursor, err := store.Active(t.Context())
	require.NoError(t, err)
	require.Equal(t, "translation-journal@one", cursor)
}

func TestTranslationRegistrationRejectsIncompatibleConfigurationBeforeDiskEffects(t *testing.T) {
	for _, activation := range []config.TranslationConfig{
		{DescriptorDigest: "unsupported"},
	} {
		dir := filepath.Join(t.TempDir(), "checkpoints")
		cfg := &config.Config{Controller: config.ControllerConfig{
			Checkpoint: config.CheckpointConfig{Dir: dir}, Translation: activation,
		}}
		mgr := manager.New()
		var runners sync.WaitGroup
		closeStores, err := registerDiskControllersWithRBAC(t.Context(), &runners, mgr, cfg, zap.NewNop(), nil, false)
		require.ErrorContains(t, err, "controller.translation")
		require.Nil(t, closeStores)
		require.Empty(t, mgr.KindStats())
		_, err = os.Stat(dir)
		require.ErrorIs(t, err, os.ErrNotExist, "invalid configuration must not create checkpoint state")
	}
}

func TestTranslationRegistrationSchedulesRetainedDescriptorRevalidation(t *testing.T) {
	for _, partialSweep := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial-sweep=%t", partialSweep), func(t *testing.T) {
			dir := t.TempDir()
			store, err := checkpoint.OpenDiskStore(dir, "Translation", checkpoint.WithPendingAge())
			require.NoError(t, err)
			t.Cleanup(func() {
				if store != nil {
					require.NoError(t, store.Close())
				}
			})
			generation, err := store.BeginSnapshot(t.Context())
			require.NoError(t, err)
			var items []checkpoint.DiskItem
			for _, name := range []string{"ready", "retry", "quarantined"} {
				key := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: name}
				source := translationcontroller.Resource{
					Metadata: translationcontroller.Metadata{UID: name + "-uid", Namespace: key.Namespace,
						Name: key.Name, ResourceVersion: "4", Generation: 1},
					Spec: json.RawMessage(`{"locale":"fr","targetRef":{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"tee"},"patches":[{"fieldPath":"spec.options{size}.title","translation":"Taille"}]}`),
				}
				raw, err := json.Marshal(source)
				require.NoError(t, err)
				items = append(items, checkpoint.DiskItem{Key: key, Version: "4", Value: raw})
			}
			require.NoError(t, store.PutSnapshotPage(t.Context(), generation, items))
			require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal@retained"))
			retained := make(map[string]checkpoint.DiskSchedule)
			for _, item := range items {
				schedule, err := store.WorkSchedule(t.Context(), item.Key)
				require.NoError(t, err)
				if item.Key.Name == "ready" {
					acknowledged, err := store.Acknowledge(t.Context(), item.Key, schedule.Token)
					require.NoError(t, err)
					require.True(t, acknowledged)
					continue
				}
				failure := ""
				if item.Key.Name == "quarantined" {
					failure = "retained authorization failure"
				}
				deferred, err := store.DeferWork(t.Context(), item.Key, schedule.Token, time.Hour, failure, 2)
				require.NoError(t, err)
				require.True(t, deferred)
				retained[item.Key.Name], err = store.WorkSchedule(t.Context(), item.Key)
				require.NoError(t, err)
			}
			if partialSweep {
				require.NoError(t, store.RequestFanout(t.Context(), "*"))
				progressed, err := store.ProcessFanout(t.Context())
				require.NoError(t, err)
				require.True(t, progressed)
				schedule, err := store.WorkSchedule(t.Context(), items[0].Key)
				require.NoError(t, err)
				acknowledged, err := store.Acknowledge(t.Context(), items[0].Key, schedule.Token)
				require.NoError(t, err)
				require.True(t, acknowledged, "the previous binary completed the page before replacement")
			}
			require.NoError(t, store.Close())
			store = nil

			cfg := &config.Config{Controller: config.ControllerConfig{
				Checkpoint:  config.CheckpointConfig{Dir: dir},
				Translation: config.TranslationConfig{DescriptorDigest: translation.CapabilityDigest()},
			}}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			mgr := manager.New()
			var runners sync.WaitGroup
			client := graphqlclient.New("http://unused.invalid/admin/graphql", graphqlclient.NewStaticToken("enrolled"))
			closeStores, err := registerDiskControllersWithRBAC(ctx, &runners, mgr, cfg, zap.NewNop(), client, false)
			require.NoError(t, err)
			require.NoError(t, closeStores())

			store, err = checkpoint.OpenDiskStore(dir, "Translation", checkpoint.WithPendingAge())
			require.NoError(t, err)
			for range 4 {
				progressed, err := store.ProcessFanout(t.Context())
				require.NoError(t, err)
				if !progressed {
					break
				}
			}
			for _, item := range items {
				schedule, err := store.WorkSchedule(t.Context(), item.Key)
				require.NoError(t, err)
				if item.Key.Name == "ready" {
					require.NotZero(t, schedule.Token, "descriptor activation must revisit completed sources without events or periodic resync")
				} else {
					require.Equal(t, retained[item.Key.Name], schedule, "startup must preserve retry and quarantine obligations")
				}
			}
			_, cursor, err := store.Active(t.Context())
			require.NoError(t, err)
			require.Equal(t, "journal@retained", cursor)
		})
	}
}

func TestTranslationRegistrationUsesConfiguredCapabilityAndIndependentDiskState(t *testing.T) {
	for range 1 {
		for replica := range 2 {
			t.Run(fmt.Sprintf("replica=%d", replica), func(t *testing.T) {
				dir := t.TempDir()
				cfg := &config.Config{Controller: config.ControllerConfig{Checkpoint: config.CheckpointConfig{Dir: dir}}}
				cfg.Controller.Translation = config.TranslationConfig{DescriptorDigest: translation.CapabilityDigest()}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				mgr := manager.New()
				var runners sync.WaitGroup
				client := graphqlclient.New("http://unused.invalid/admin/graphql", graphqlclient.NewStaticToken("enrolled"))
				closeStores, err := registerDiskControllersWithRBAC(ctx, &runners, mgr, cfg, zap.NewNop(), client, false)
				require.NoError(t, err)
				runners.Wait()
				for _, kind := range []string{"Translation", "ProductVariant", "Collection", "File"} {
					require.True(t, mgr.KindStats()[kind].Registered)
				}
				key := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "pending"}
				require.NoError(t, mgr.Enqueue(key))
				require.NoError(t, closeStores())
				store, err := checkpoint.OpenDiskStore(dir, "Translation")
				require.NoError(t, err)
				work, err := store.Pending(t.Context(), "", 10)
				require.NoError(t, err)
				require.Len(t, work, 1)
				require.Equal(t, key, work[0].Key)
				require.False(t, store.Stats().OldestPending.IsZero(), "Translation registration must retain pending age")
				require.Zero(t, store.Stats().PendingWithoutTimestamp)
				second, err := checkpoint.OpenDiskStore(dir, "Translation")
				require.Error(t, err, "replicas must never overlap writable checkpoint ownership")
				require.Nil(t, second)
				require.NoError(t, store.Close())
			})
		}
	}
}

func TestVariantRegistrationRetainsSweepRetryAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{Controller: config.ControllerConfig{Checkpoint: config.CheckpointConfig{Dir: dir}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := graphqlclient.New("http://unused.invalid/admin/graphql", graphqlclient.NewStaticToken("enrolled"))
	register := func() {
		t.Helper()
		mgr := manager.New()
		var runners sync.WaitGroup
		closeStores, err := registerDiskControllersWithFeatures(ctx, &runners, mgr, cfg, zap.NewNop(), client, false)
		require.NoError(t, err)
		require.True(t, mgr.KindStats()["ProductVariant"].Registered)
		require.NoError(t, closeStores())
	}
	register()
	store, err := checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	key := productvariant.PricingSweepWorkKey()
	schedule, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.NotZero(t, schedule.Token, "startup must durably schedule the bounded pricing sweep")
	updated, err := store.DeferWork(t.Context(), key, schedule.Token, time.Hour, "", 2)
	require.NoError(t, err)
	require.True(t, updated)
	schedule, err = store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	register()
	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	defer store.Close()
	resumed, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, schedule, resumed, "registration reset an existing sweep obligation or deadline")
}

func TestProductionRegistrationUsesDiskForEveryKind(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{Controller: config.ControllerConfig{Checkpoint: config.CheckpointConfig{Dir: dir}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	mgr := manager.New()
	var runners sync.WaitGroup
	client := graphqlclient.New("http://unused.invalid/admin/graphql", graphqlclient.NewStaticToken("test"))
	closeStores, err := registerDiskControllers(ctx, &runners, mgr, cfg, zap.NewNop(), client)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closeStores() })
	runners.Wait()
	keys := []types.WorkItemKey{
		{Kind: "Namespace", Name: "probe"},
		{Kind: "Repository", Namespace: "shop", Name: "probe"},
		{Kind: "CategoryTaxonomy", Namespace: "shop", Name: "probe"},
		{Kind: "Product", Namespace: "shop", Name: "probe"},
	}
	for _, key := range keys {
		require.NoError(t, mgr.Enqueue(key))
		require.True(t, mgr.KindStats()[key.Kind].Registered)
	}
	require.NoError(t, closeStores())
	for _, key := range keys {
		store, err := checkpoint.OpenDiskStore(dir, key.Kind)
		require.NoError(t, err)
		pending, err := store.Pending(t.Context(), "", 1)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		require.Equal(t, key, pending[0].Key, "production registration did not persist its work")
		require.NoError(t, store.Close())
	}
}

func TestPoisonRequeueSupportsClusterScopedDiskKeys(t *testing.T) {
	store, err := checkpoint.OpenDiskStore(t.TempDir(), "Namespace")
	require.NoError(t, err)
	defer store.Close()
	key := types.WorkItemKey{Kind: "Namespace", Name: "example"}
	require.NoError(t, store.Enqueue(t.Context(), key))
	pending, err := store.Pending(t.Context(), "", 1)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	ok, err := store.DeferWork(t.Context(), key, pending[0].Token, 0, "test failure", 1)
	require.NoError(t, err)
	require.True(t, ok)
	mgr := manager.New()
	require.NoError(t, mgr.Register(manager.ReconcilerRegistration{
		Kind: "Namespace", Disk: store,
		Cache: cache.New[string](),
		Reconciler: namespacecontroller.NewReconcilerWithLookup(
			func(context.Context, types.WorkItemKey) (namespacecontroller.Namespace, bool, error) {
				return namespacecontroller.Namespace{}, false, nil
			}, nil, nil, nil),
	}))
	response := httptest.NewRecorder()
	buildMux(mgr).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/controller/v1/poison/Namespace/example/requeue", nil))
	require.Equal(t, http.StatusNoContent, response.Code)
	require.False(t, mgr.IsQuarantined(key))
}

func TestParseConfigFile(t *testing.T) {
	paths, err := parseConfigFiles([]string{"--config-file", "/config/shared.toml"})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != "/config/shared.toml" {
		t.Fatalf("paths = %v", paths)
	}
}

func TestParseConfigFilesRepeated(t *testing.T) {
	paths, err := parseConfigFiles([]string{
		"--config-file", "/config/shared.toml",
		"--config-file", "/config/overlay.toml",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/config/shared.toml", "/config/overlay.toml"}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("paths = %v", paths)
	}
}

func TestBuildCredentialSourceUsesResolvedServiceAccountKey(t *testing.T) {
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	ref := secret.Ref{Kind: "SecretRef", Name: "controller-manager"}
	provider := secret.BootstrapProviderConfig{Type: secret.ProviderEnvironment, EnvVariable: "TEST_CONTROLLER_SIGNING_RECORD"}
	record, err := json.Marshal(map[string]any{
		"format": "serviceaccount-signing-key/v1",
		"values": map[string]string{
			"privateKey": base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
			"keyID":      base64.StdEncoding.EncodeToString([]byte("key-1")),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(provider.EnvVariable, string(record))

	source, err := buildCredentialSource(context.Background(), &config.Config{
		Controller: config.ControllerConfig{
			ApiURI: "http://api.example.test/admin/graphql",
			ServiceAccount: config.ServiceAccountConfig{
				Name:   "gitstore-controller-manager",
				UID:    "sa-uid-1",
				KeyRef: ref,
			},
			SecretProviders: config.SecretProvidersConfig{Bootstrap: provider},
		},
	}, zap.NewNop())
	if err != nil {
		t.Fatalf("buildCredentialSource() error: %v", err)
	}
	if _, ok := source.(*graphqlclient.ServiceAccountSource); !ok {
		t.Errorf("source = %T, want *graphqlclient.ServiceAccountSource", source)
	}
	if readiness := credentialReadiness(source); readiness == nil || readiness.Ready() {
		t.Error("dynamic source must begin not ready before acquiring a token")
	}
}

func TestBuildCredentialSourceRejectsMissingCredentialConfiguration(t *testing.T) {
	if _, err := buildCredentialSource(context.Background(), &config.Config{}, zap.NewNop()); err == nil {
		t.Fatal("buildCredentialSource() error = nil")
	}
}

func TestBuildCredentialSourceFailsClosedOnInvalidRecords(t *testing.T) {
	record := func(format string, values map[string]string) []byte {
		t.Helper()
		encoded := make(map[string]string, len(values))
		for name, value := range values {
			encoded[name] = base64.StdEncoding.EncodeToString([]byte(value))
		}
		data, err := json.Marshal(map[string]any{"format": format, "values": encoded})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"absent", nil, secretmaterial.ErrNotFound},
		{"missing-id", record("serviceaccount-signing-key/v1", map[string]string{"privateKey": "MUST-NOT-LEAK"}), secretmaterial.ErrMissingKey},
		{"malformed-key", record("serviceaccount-signing-key/v1", map[string]string{"privateKey": "MUST-NOT-LEAK", "keyID": "id"}), secretmaterial.ErrInvalidRef},
		{"oversized-key", record("serviceaccount-signing-key/v1", map[string]string{"privateKey": strings.Repeat("x", secretmaterial.MaxItemBytes+1), "keyID": "id"}), secretmaterial.ErrValueTooLarge},
		{"runtime-record", record("secret-record/v1", map[string]string{"privateKey": "MUST-NOT-LEAK", "keyID": "id"}), secretmaterial.ErrUnsupportedType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.data != nil {
				if err := os.WriteFile(filepath.Join(root, "controller.json"), tc.data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config.Config{Controller: config.ControllerConfig{
				ApiURI: "http://must-not-call.invalid",
				ServiceAccount: config.ServiceAccountConfig{
					Name: "manager", UID: "uid",
					KeyRef: secret.Ref{Kind: "SecretRef", Name: "controller"},
				},
				SecretProviders: config.SecretProvidersConfig{Bootstrap: secret.BootstrapProviderConfig{
					Type: "file", BasePath: root,
				}},
			}}
			source, err := buildCredentialSource(context.Background(), cfg, zap.NewNop())
			if source != nil || !errors.Is(err, tc.want) {
				t.Fatalf("invalid bootstrap produced a source or wrong classification: %v", err)
			}
			if strings.Contains(err.Error(), "MUST-NOT-LEAK") {
				t.Fatal("bootstrap diagnostic leaked private material")
			}
		})
	}
}

type repositoryRegistrationWatch struct {
	events chan listwatch.WatchEvent[repositorycontroller.Repository]
	once   sync.Once
}

func (w *repositoryRegistrationWatch) Events() <-chan listwatch.WatchEvent[repositorycontroller.Repository] {
	return w.events
}
func (w *repositoryRegistrationWatch) Err() error { return nil }
func (w *repositoryRegistrationWatch) Stop() {
	w.once.Do(func() { close(w.events) })
}

type repositoryRegistrationListWatcher struct {
	item repositorycontroller.Repository
}

func (w *repositoryRegistrationListWatcher) List(context.Context) (listwatch.ListResponse[repositorycontroller.Repository], error) {
	return listwatch.ListResponse[repositorycontroller.Repository]{
		Items:           []repositorycontroller.Repository{w.item},
		ResourceVersion: "rwv1:test:1",
	}, nil
}

func (w *repositoryRegistrationListWatcher) Watch(ctx context.Context, _ string) (listwatch.Watcher[repositorycontroller.Repository], error) {
	watch := &repositoryRegistrationWatch{events: make(chan listwatch.WatchEvent[repositorycontroller.Repository], 1)}
	watch.events <- listwatch.WatchEvent[repositorycontroller.Repository]{Type: listwatch.ReplayComplete, ResourceVersion: "rwv1:test:2"}
	go func() {
		<-ctx.Done()
		watch.Stop()
	}()
	return watch, nil
}

// TestRegisterRepositoryAcrossTwoControllerManagers exercises the production
// registration boundary twice: two independent managers, runners, caches,
// queues, and checkpoint stores consume the same Repository snapshot and call
// the shared idempotent API provisioning/status contracts. This is deliberately
// stronger than calling GraphQLStorageClient twice in isolation.
func TestRegisterRepositoryAcrossTwoControllerManagers(t *testing.T) {
	var provisionCalls atomic.Int64
	var statusCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer controller-token" {
			http.Error(w, "missing controller authorization", http.StatusUnauthorized)
			return
		}
		var request struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(request.Query, "provisionRepositoryStorage"):
			provisionCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":{"provisionRepositoryStorage":{"repository":{"metadata":{"namespace":"acme","name":"catalog"}}}}}`))
		case strings.Contains(request.Query, "updateRepositoryStatus"):
			statusCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":{"updateRepositoryStatus":{"repository":{"metadata":{"resourceVersion":"2"}}}}}`))
		default:
			http.Error(w, "unexpected GraphQL operation", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	item := repositorycontroller.Repository{
		UID: "repository-1", Namespace: "acme", Name: "catalog", StorageClass: "standard",
		Generation: 1, ResourceVersion: "1",
		Status: status.ResourceStatus{Conditions: []*status.Condition{{
			Type: "AdmissionAccepted", Status: "TRUE", ObservedGeneration: 1,
		}}},
	}
	cfg := &config.Config{Controller: config.ControllerConfig{
		Reconcile:  config.ReconcileConfig{MaxAttempts: 1, StallThreshold: time.Minute},
		Checkpoint: config.CheckpointConfig{FlushIntervalEvents: 1},
		Watch:      config.WatchConfig{MaxBackoff: time.Millisecond},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 2)
	// runners is waited on before the test returns so each Runner's final
	// checkpoint flush finishes before t.TempDir cleanup removes its directory.
	var runners sync.WaitGroup
	var checkpointRoots []string
	for replica := 0; replica < 2; replica++ {
		mgr := manager.New().WithLogger(zap.NewNop())
		root := t.TempDir()
		checkpointRoots = append(checkpointRoots, root)
		store, err := checkpoint.NewFilesystemStore(root)
		if err != nil {
			t.Fatalf("replica %d checkpoint store: %v", replica, err)
		}
		client := graphqlclient.New(server.URL, graphqlclient.NewStaticToken("controller-token"))
		if _, err := registerRepository(
			ctx, &runners, mgr, store, cfg, zap.NewNop(), client,
			&repositoryRegistrationListWatcher{item: item},
			repositorycontroller.NewGraphQLStorageClient(client),
		); err != nil {
			t.Fatalf("replica %d register Repository: %v", replica, err)
		}
		if stat := mgr.KindStats()["Repository"]; !stat.Registered {
			t.Fatalf("replica %d Repository registration missing", replica)
		}
		go func() { done <- mgr.Start(ctx) }()
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (provisionCalls.Load() < 2 || statusCalls.Load() < 2) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := provisionCalls.Load(); got != 2 {
		t.Fatalf("provision calls = %d, want one from each registered controller manager", got)
	}
	if got := statusCalls.Load(); got != 2 {
		t.Fatalf("status calls = %d, want one from each registered controller manager", got)
	}

	cancel()
	for replica := 0; replica < 2; replica++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("replica %d manager shutdown: %v", replica, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("replica %d manager did not stop", replica)
		}
	}
	runners.Wait()
	for _, root := range checkpointRoots {
		replacement, err := checkpoint.NewFilesystemStore(root)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := replacement.Load(context.Background(), "Repository")
		if err != nil {
			t.Fatalf("final checkpoint not available to replacement: %v", err)
		}
		var restored []repositorycontroller.Repository
		if err := json.Unmarshal(rec.Snapshot, &restored); err != nil {
			t.Fatal(err)
		}
		if rec.ResourceVersion != "rwv1:test:2" || len(restored) != 1 || restored[0].UID != item.UID {
			t.Fatal("shutdown flush did not retain the replacement snapshot and cursor")
		}
	}
}
