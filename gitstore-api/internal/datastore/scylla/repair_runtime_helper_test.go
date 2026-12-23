// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const productVariantRepairFamily = "ProductVariant"

var (
	testRepairRuntimesMu sync.Mutex
	testRepairRuntimes   = map[string]*testutil.RepairRuntime{}
)

// startTestRepairRuntime starts, once per keyspace, the repair runtime on a
// dedicated store and waits for real coverage. It lives for the test process,
// serving guarded ProductVariant discovery reads on shared-keyspace stores.
func startTestRepairRuntime(t *testing.T, cfg config.ScyllaConfig) *testutil.RepairRuntime {
	t.Helper()
	testRepairRuntimesMu.Lock()
	defer testRepairRuntimesMu.Unlock()
	if runtime := testRepairRuntimes[cfg.Keyspace]; runtime != nil {
		return runtime
	}
	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	runtime := testutil.StartRepairRuntime(t, store, productVariantRepairFamily)
	testRepairRuntimes[cfg.Keyspace] = runtime
	return runtime
}
