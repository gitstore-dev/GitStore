// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductCursorKeyStableAcrossReplicas(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	providers := make([]datastore.ProductCursorKeyProvider, 2)
	for i, store := range []datastore.Datastore{first, second} {
		provider, ok := store.(datastore.ProductCursorKeyProvider)
		require.True(t, ok, "replica %d must provide Product cursor keys", i)
		providers[i] = provider
	}

	const callsPerReplica = 8
	type keyResult struct {
		key []byte
		err error
	}
	var results [2][callsPerReplica]keyResult
	start := make(chan struct{})
	var workers sync.WaitGroup
	ctx := t.Context()
	for replica, provider := range providers {
		for call := range callsPerReplica {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-start
				results[replica][call].key, results[replica][call].err = provider.ProductCursorKey(ctx)
			}()
		}
	}
	close(start)
	workers.Wait()

	for replica, calls := range results {
		for call, result := range calls {
			require.NoError(t, result.err, "replica %d call %d", replica, call)
			require.Len(t, result.key, 32, "replica %d call %d", replica, call)
			require.Equal(t, results[0][0].key, result.key, "replica %d call %d", replica, call)
		}
	}

	firstCodec, err := datastore.NewProductCursorCodec(results[0][0].key)
	require.NoError(t, err)
	secondCodec, err := datastore.NewProductCursorCodec(results[1][0].key)
	require.NoError(t, err)
	positions := []datastore.ProductShardPosition{{
		Shard:             0,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		UID:               uuid.NewString(),
	}}
	namespaceUID := uuid.NewString()
	scope := datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     namespaceUID,
	}
	cursor, err := firstCodec.Encode(scope, positions)
	require.NoError(t, err)
	decoded, err := secondCodec.Decode(cursor, scope)
	require.NoError(t, err)
	require.Equal(t, positions, decoded)

	for replica, store := range []datastore.Datastore{first, second} {
		discovery, ok := store.(datastore.AdmissionReportDiscoveryCapable)
		require.True(t, ok, "replica %d must provide admission discovery", replica)
		admissionKey, err := discovery.AdmissionReportDiscovery().AdmissionReportCursorKey(ctx)
		require.NoError(t, err)
		require.Len(t, admissionKey, 32)
		require.NotEqual(t, results[replica][0].key, admissionKey,
			"Product and admission report cursors must use distinct datastore keys")
	}
}
