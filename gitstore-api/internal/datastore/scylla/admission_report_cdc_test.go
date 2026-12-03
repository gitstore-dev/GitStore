// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestAdmissionReportCDCRejectsUnprovenFrames(t *testing.T) {
	source := catalogCDCSources["AdmissionReport"]
	require.Equal(t, "admission_reports_by_uid", source.table)
	for _, change := range []scyllacdc.Change{
		{Delta: []*scyllacdc.ChangeRow{{}}},
		{PostImage: []*scyllacdc.ChangeRow{nil}},
		{PostImage: []*scyllacdc.ChangeRow{{}}},
		{PostImage: make([]*scyllacdc.ChangeRow, catalogCDCMaxRowsPerChange+1)},
	} {
		changes, err := source.changes("stream", change)
		require.ErrorIs(t, err, datastore.ErrNamespaceWatchDiscontinuity)
		require.Empty(t, changes)
	}
}
