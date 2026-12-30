// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCategoryAncestorRecoveryResumesAndReverifiesCoverage(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, cfg.Keyspace) })

	openStore := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		ensureCategoryTaxonomyLocatorTestReadiness(t, store)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)
	store := openStore()
	namespace := "ancestor-recovery-" + uuid.NewString()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}))

	root := newCategoryTaxonomy(namespace, "root-"+uuid.NewString()[:8])
	root.Status = json.RawMessage(fmt.Sprintf(`{"resolved":{"path":[%q]}}`, root.Name))
	root.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	child := newCategoryTaxonomy(namespace, "child-"+uuid.NewString()[:8])
	child.Status = json.RawMessage(fmt.Sprintf(`{"resolved":{"path":[%q,%q]}}`, root.Name, child.Name))
	child.CreationTimestamp = root.CreationTimestamp.Add(time.Millisecond)
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), root))
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), child))

	readiness := store.(datastore.CategoryAncestorIndexReadiness)
	_, err := readiness.BeginCategoryAncestorRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)

	maintenance := store.(datastore.CategoryAncestorProjectionMaintenanceCapable).CategoryAncestorProjectionMaintenanceStore()
	_, err = maintenance.MaintainCategoryAncestorIndex(t.Context(), 1)
	require.NoError(t, err)
	_, err = maintenance.MaintainCategoryAncestorIndex(t.Context(), 1)
	require.NoError(t, err)
	var progress []byte
	var phase string
	var ready bool
	require.NoError(t, raw.Query(
		"SELECT paging_state,phase,ready FROM category_ancestor_index_recovery_by_id WHERE id=?",
		"namespace:"+namespace,
	).WithContext(t.Context()).Scan(&progress, &phase, &ready))
	require.NotEmpty(t, progress, "category authority paging state must be durable")
	require.Equal(t, "authority", phase)
	require.False(t, ready)

	require.NoError(t, store.Close())
	store = openStore()
	readiness = store.(datastore.CategoryAncestorIndexReadiness)
	_, err = readiness.BeginCategoryAncestorRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	maintenance = store.(datastore.CategoryAncestorProjectionMaintenanceCapable).CategoryAncestorProjectionMaintenanceStore()
	runCategoryAncestorRecoveryUntilSweepDone(t, maintenance)

	index := store.(datastore.CategoryAncestorIndex)
	page, err := index.ListCategoryDescendants(t.Context(), datastore.CategoryDescendantQuery{
		Namespace: namespace, Ancestor: root.Name, IncludeSelf: true,
		Page: datastore.PageParams{First: 10},
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)

	uid, err := gocql.ParseUUID(child.UID)
	require.NoError(t, err)
	require.NoError(t, raw.Query(
		"DELETE FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?",
		namespace, root.Name, int8(1), child.Name,
	).WithContext(t.Context()).Exec())
	staleAncestor := "stale-" + uuid.NewString()[:8]
	require.NoError(t, raw.Query(
		"INSERT INTO category_ancestor_index (namespace,ancestor,depth,descendant,descendant_uid,resource_version) VALUES (?,?,?,?,?,?)",
		namespace, staleAncestor, int8(1), child.Name, uid, child.ResourceVersion,
	).WithContext(t.Context()).Exec())
	var staleUID gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT descendant_uid FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?",
		namespace, staleAncestor, int8(1), child.Name,
	).WithContext(t.Context()).Scan(&staleUID))
	require.Equal(t, uid, staleUID)

	_, err = maintenance.MaintainCategoryAncestorIndex(t.Context(), 1)
	require.NoError(t, err)
	_, err = readiness.BeginCategoryAncestorRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a new verification cycle must fail closed")
	runCategoryAncestorRecoveryUntilSweepDone(t, maintenance)

	page, err = index.ListCategoryDescendants(t.Context(), datastore.CategoryDescendantQuery{
		Namespace: namespace, Ancestor: root.Name, IncludeSelf: true,
		Page: datastore.PageParams{First: 10},
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	var restoredUID gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT descendant_uid FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?",
		namespace, root.Name, int8(1), child.Name,
	).WithContext(t.Context()).Scan(&restoredUID))
	require.Equal(t, uid, restoredUID)
	err = raw.Query(
		"SELECT descendant_uid FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?",
		namespace, staleAncestor, int8(1), child.Name,
	).WithContext(t.Context()).Scan(&staleUID)
	require.ErrorIs(t, err, gocql.ErrNotFound)
}

func TestCategoryAncestorRecoveryAfterCategoryUpdateChangesStatus(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, cfg.Keyspace) })
	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ensureCategoryTaxonomyLocatorTestReadiness(t, store)
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)
	namespace := "ancestor-update-" + uuid.NewString()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}))
	category := newCategoryTaxonomy(namespace, "child")
	category.Status = json.RawMessage(`{"resolved":{"path":["old","child"]}}`)
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), category))
	maintenance := store.(datastore.CategoryAncestorProjectionMaintenanceCapable).CategoryAncestorProjectionMaintenanceStore()
	readiness := store.(datastore.CategoryAncestorIndexReadiness)
	index := store.(datastore.CategoryAncestorIndex)
	recoverUntilReady := func() {
		t.Helper()
		for range 128 {
			_, err := readiness.BeginCategoryAncestorRead(t.Context(), namespace)
			if err == nil {
				return
			}
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			_, err = maintenance.MaintainCategoryAncestorIndex(t.Context(), 1)
			require.NoError(t, err)
		}
		t.Fatal("category ancestor recovery did not become ready")
	}
	recoverUntilReady()

	for _, step := range []struct {
		status      string
		oldAncestor string
		newAncestor string
	}{
		{`{"resolved":{"path":["new","child"]}}`, "old", "new"},
		{`{"conditions":[]}`, "new", ""},
	} {
		epoch, err := readiness.BeginCategoryAncestorRead(t.Context(), namespace)
		require.NoError(t, err)
		page, err := index.ListCategoryDescendants(t.Context(), datastore.CategoryDescendantQuery{
			Namespace: namespace, Ancestor: step.oldAncestor, Page: datastore.PageParams{First: 10},
		})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, category.UID, page.Items[0].UID)
		current, err := store.GetCategoryTaxonomy(t.Context(), category.UID)
		require.NoError(t, err)
		expected := current.ResourceVersion
		datastore.AdvanceCategoryTaxonomySystemVersion(current)
		current.Status = json.RawMessage(step.status)
		require.NoError(t, store.UpdateCategoryTaxonomy(t.Context(), current, expected))
		_, err = readiness.BeginCategoryAncestorRead(t.Context(), namespace)
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.ErrorIs(t, readiness.ValidateCategoryAncestorRead(t.Context(), namespace, epoch), datastore.ErrProjectionNotReady)

		var uid gocql.UUID
		err = raw.Query("SELECT descendant_uid FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?",
			namespace, step.oldAncestor, int8(1), category.Name).WithContext(t.Context()).Scan(&uid)
		require.ErrorIs(t, err, gocql.ErrNotFound)
		if step.newAncestor != "" {
			require.NoError(t, raw.Query("SELECT descendant_uid FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?",
				namespace, step.newAncestor, int8(1), category.Name).WithContext(t.Context()).Scan(&uid))
			require.Equal(t, category.UID, uid.String())
		}
		recoverUntilReady()
		_, err = readiness.BeginCategoryAncestorRead(t.Context(), namespace)
		require.NoError(t, err)
		require.ErrorIs(t, readiness.ValidateCategoryAncestorRead(t.Context(), namespace, epoch), datastore.ErrConflict)
	}
}

func TestCategoryAncestorReadFailsWhenCategoryChangesDuringQuery(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, cfg.Keyspace) })
	writer, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	ensureCategoryTaxonomyLocatorTestReadiness(t, writer)

	namespace := "ancestor-race-" + uuid.NewString()[:8]
	require.NoError(t, writer.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}))
	category := newCategoryTaxonomy(namespace, "child")
	category.Status = json.RawMessage(`{"resolved":{"path":["old","child"]}}`)
	require.NoError(t, writer.CreateCategoryTaxonomy(t.Context(), category))
	maintenance := writer.(datastore.CategoryAncestorProjectionMaintenanceCapable).CategoryAncestorProjectionMaintenanceStore()
	runCategoryAncestorRecoveryUntilSweepDone(t, maintenance)

	address, paused, release := pauseCategoryAncestorQuery(t)
	cfg.Hosts = []string{address.String()}
	advertised, _, _ := strings.Cut(cfg.AddressTranslations[0], "=")
	cfg.AddressTranslations = []string{advertised + "=" + address.String()}
	reader, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	ensureCategoryTaxonomyLocatorTestReadiness(t, reader)

	type result struct {
		page *datastore.PageResult[datastore.CategoryDescendant]
		err  error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	go func() {
		page, err := reader.(datastore.CategoryAncestorIndex).ListCategoryDescendants(ctx, datastore.CategoryDescendantQuery{
			Namespace: namespace, Ancestor: "old", Page: datastore.PageParams{First: 10},
		})
		done <- result{page, err}
	}()
	select {
	case <-paused:
	case r := <-done:
		t.Fatalf("read completed before its index query was paused: %v", r.err)
	case <-ctx.Done():
		t.Fatal("index query was not observed by the proxy")
	}

	current, err := writer.GetCategoryTaxonomy(t.Context(), category.UID)
	require.NoError(t, err)
	expected := current.ResourceVersion
	datastore.AdvanceCategoryTaxonomySystemVersion(current)
	current.Status = json.RawMessage(`{"resolved":{"path":["new","child"]}}`)
	require.NoError(t, writer.UpdateCategoryTaxonomy(t.Context(), current, expected))
	release()
	select {
	case r := <-done:
		require.ErrorIs(t, r.err, datastore.ErrProjectionNotReady)
		require.Nil(t, r.page)
	case <-ctx.Done():
		t.Fatal("read did not finish after releasing the index query")
	}
}

// pauseCategoryAncestorQuery pauses the native PREPARE after the read's initial
// readiness check, without adding a test hook to the production datastore.
func pauseCategoryAncestorQuery(t *testing.T) (*net.TCPAddr, <-chan struct{}, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	paused := make(chan struct{})
	resume := make(chan struct{})
	var pauseOnce, resumeOnce sync.Once
	release := func() { resumeOnce.Do(func() { close(resume) }) }
	accepted := make(chan struct{})
	var workers sync.WaitGroup
	go func() {
		defer close(accepted)
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer client.Close()
				upstream, err := net.DialTimeout("tcp", scyllaAddr, 5*time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				go func() {
					_, _ = io.Copy(client, upstream)
					_ = client.Close()
				}()
				for {
					var header [9]byte
					if _, err := io.ReadFull(client, header[:]); err != nil {
						return
					}
					length := binary.BigEndian.Uint32(header[5:])
					if length > 16<<20 {
						return
					}
					body := make([]byte, length)
					if _, err := io.ReadFull(client, body); err != nil {
						return
					}
					if header[4] == 0x09 && bytes.Contains(body, []byte("SELECT depth, descendant, descendant_uid FROM category_ancestor_index")) {
						pauseOnce.Do(func() {
							close(paused)
							<-resume
						})
					}
					if _, err := upstream.Write(append(header[:], body...)); err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		release()
		_ = listener.Close()
		<-accepted
		stopped := make(chan struct{})
		go func() { workers.Wait(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("CQL query proxy did not stop")
		}
	})
	return listener.Addr().(*net.TCPAddr), paused, release
}

func runCategoryAncestorRecoveryUntilSweepDone(
	t *testing.T,
	maintenance datastore.CategoryAncestorProjectionMaintenanceStore,
) {
	t.Helper()
	// The index pass and the ready pass each report SweepDone; namespaces are
	// readable only after the second.
	sweeps := 0
	for range 64 {
		result, err := maintenance.MaintainCategoryAncestorIndex(t.Context(), 1)
		require.NoError(t, err)
		if result.SweepDone {
			sweeps++
			if sweeps == 2 {
				return
			}
		}
	}
	t.Fatal("category ancestor recovery did not complete within the bounded fixture turns")
}
