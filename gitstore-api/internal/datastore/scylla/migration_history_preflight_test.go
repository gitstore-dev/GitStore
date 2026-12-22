// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"crypto/md5"
	"fmt"
	"testing"
	"time"

	"github.com/scylladb/gocqlx/v3/migrate"
	"github.com/stretchr/testify/require"
	"testing/fstest"
)

func TestMigrationPreflightValidatesEveryAppliedChecksumBeforePendingFiles(t *testing.T) {
	first := []byte("CREATE TABLE existing (id text PRIMARY KEY);")
	secondBefore := []byte("CREATE TABLE changed (id text PRIMARY KEY);")
	secondNow := []byte("CREATE TABLE changed (id text PRIMARY KEY, value text);")
	pending := []byte("CREATE TABLE must_not_be_applied (id text PRIMARY KEY);")
	bundle := fstest.MapFS{
		"001_existing.cql": &fstest.MapFile{Data: first},
		"002_changed.cql":  &fstest.MapFile{Data: secondNow},
		"003_pending.cql":  &fstest.MapFile{Data: pending},
	}
	oldLedger := []migrate.Info{
		{Name: "001_existing.cql", Checksum: fmt.Sprintf("%x", md5.Sum(first)), Done: 1, EndTime: time.Now()},
		{Name: "002_changed.cql", Checksum: fmt.Sprintf("%x", md5.Sum(secondBefore)), Done: 1, EndTime: time.Now()},
	}
	oldChecksum := oldLedger[1].Checksum

	_, err := migrationHistoryRemaining(oldLedger, bundle)

	require.ErrorContains(t, err, "002_changed.cql checksum changed")
	require.Equal(t, oldChecksum, oldLedger[1].Checksum, "preflight validation must not rewrite applied checksums")
}
