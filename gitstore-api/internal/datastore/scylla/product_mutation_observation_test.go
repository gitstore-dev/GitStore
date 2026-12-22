// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductMutationSampleExcludesBlockersAndReportsKnownAges(t *testing.T) {
	now := time.Unix(1000, 0)
	written := now.Add(-time.Minute).UnixMicro()
	attempt := 2
	class := "conflict"
	var sample datastore.ProductMutationRecoverySample
	observeProductMutationSample(now, "!namespace/blocker", &attempt, &class, &written, &sample)
	observeProductMutationSample(now, gocql.TimeUUID().String(), &attempt, &class, &written, &sample)
	observeProductMutationSample(now, gocql.TimeUUID().String(), nil, nil, nil, &sample)
	require.EqualValues(t, 2, sample.Pending)
	require.EqualValues(t, 1, sample.Retried)
	require.EqualValues(t, 1, sample.Conflicts)
	require.EqualValues(t, 1, sample.Aged)
	require.Equal(t, 60.0, sample.OldestAge)
}
