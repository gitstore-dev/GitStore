// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"fmt"
	"github.com/gitstore-dev/gitstore/api/internal/query"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"slices"
	"strings"
	"testing"
	"time"
)

type discoveryIndexFixture struct {
	partitions      map[string][]AdmissionReportIndexEntry
	calls, examined int
}

func (*discoveryIndexFixture) AdmissionReportCursorKey(context.Context) ([]byte, error) {
	return nil, nil
}
func (f *discoveryIndexFixture) ReadAdmissionReportIndex(_ context.Context, partition, position string, backward bool, limit int) ([]AdmissionReportIndexEntry, error) {
	f.calls++
	rows := slices.Clone(f.partitions[partition])
	slices.SortFunc(rows, func(a, b AdmissionReportIndexEntry) int {
		n := strings.Compare(b.Order, a.Order)
		if backward {
			return -n
		}
		return n
	})
	rows = slices.DeleteFunc(rows, func(e AdmissionReportIndexEntry) bool {
		return position != "" && ((!backward && e.Order >= position) || (backward && e.Order <= position))
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	f.examined += len(rows)
	return rows, nil
}
func TestAdmissionDiscoveryMergeNeverSkipsUnreadShardKeys(t *testing.T) {
	now := time.Now().UTC().Truncate(24 * time.Hour)
	scope := AdmissionDiscoveryScope(uuid.NewString(), query.Plan{})
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprint(backward), func(t *testing.T) {
			f := &discoveryIndexFixture{partitions: map[string][]AdmissionReportIndexEntry{}}
			for shard := 0; shard < AdmissionDiscoveryShards; shard++ {
				partition := AdmissionDiscoveryPartition(scope, now, shard)
				for n := 0; n < 150; n++ {
					uid := uuid.NewString()
					at := now.Add(time.Duration(n*4+shard) * time.Second)
					f.partitions[partition] = append(f.partitions[partition], AdmissionReportIndexEntry{Partition: partition, Order: at.Format(admissionReportOrderLayout) + "/" + uid, UID: uid})
				}
			}
			seen := map[string]bool{}
			position := ""
			for page := 0; page < 20; page++ {
				f.calls, f.examined = 0, 0
				rows, done, err := ReadAdmissionDiscoveryDay(t.Context(), f, scope, now, position, backward)
				require.NoError(t, err)
				require.LessOrEqual(t, f.calls, 4)
				require.LessOrEqual(t, f.examined, 256)
				for _, row := range rows {
					require.False(t, seen[row.UID])
					seen[row.UID] = true
					if position != "" {
						if backward {
							require.Greater(t, row.Order, position)
						} else {
							require.Less(t, row.Order, position)
						}
					}
					position = row.Order
				}
				if done {
					break
				}
				require.NotEmpty(t, rows, "nonterminal page must advance")
			}
			require.Len(t, seen, 600)
		})
	}
}
