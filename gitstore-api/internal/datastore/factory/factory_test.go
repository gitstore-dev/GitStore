// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package factory_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/factory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestNewDatastore_SimpleProviderReturnsDatastore(t *testing.T) {
	cfg := config.DatastoreConfig{Provider: "simple"}
	ds, err := factory.NewDatastore(cfg, zap.NewNop())
	require.NoError(t, err)
	require.NotNil(t, ds)
	ds.Close() //nolint:errcheck
}

func TestNewDatastore_UnknownProviderReturnsError(t *testing.T) {
	cfg := config.DatastoreConfig{Provider: "postgres"}
	ds, err := factory.NewDatastore(cfg, zap.NewNop())
	require.Error(t, err)
	assert.Nil(t, ds)
	assert.Contains(t, err.Error(), "postgres")
	assert.Contains(t, err.Error(), "simple")
	assert.Contains(t, err.Error(), "scylla")
	assert.Contains(t, err.Error(), "provider")
}

func TestNewDatastore_MemdbProviderIsInvalid(t *testing.T) {
	cfg := config.DatastoreConfig{Provider: "memdb"}
	ds, err := factory.NewDatastore(cfg, zap.NewNop())
	require.Error(t, err)
	assert.Nil(t, ds)
	assert.Contains(t, err.Error(), "memdb")
}

func TestNewDatastore_EmptyProviderReturnsError(t *testing.T) {
	cfg := config.DatastoreConfig{Provider: ""}
	ds, err := factory.NewDatastore(cfg, zap.NewNop())
	require.Error(t, err)
	assert.Nil(t, ds)
}
