// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/query"
)

const AdmissionDiscoveryShardRows = 64
const AdmissionDiscoveryShards = 4
const admissionReportOrderLayout = "2006-01-02T15:04:05.000000000Z"

// Discovery indexes contain immutable hints only. Point reads, expiry and
// current disclosure remain authoritative. Maintenance is optional for local
// backends whose indexes commit in the same in-process transaction.
type AdmissionReportDiscoveryCapable interface {
	AdmissionReportDiscovery() AdmissionReportDiscoveryStore
}
type AdmissionReportDiscoveryStore interface {
	ReadAdmissionReportIndex(context.Context, string, string, bool, int) ([]AdmissionReportIndexEntry, error)
	AdmissionReportCursorKey(context.Context) ([]byte, error)
}
type AdmissionReportMaintenanceCapable interface {
	MaintainAdmissionReportDiscovery(context.Context) (bool, error)
}
type AdmissionReportIndexEntry struct{ Partition, Order, UID string }

func AdmissionReportOrder(r *AdmissionReport) string {
	return r.CreationTimestamp.UTC().Format(admissionReportOrderLayout) + "/" + r.UID
}
func AdmissionDiscoveryScope(namespaceUID string, plan query.Plan) string {
	scope := "namespace/" + namespaceUID
	if plan.RepositoryUID != "" {
		scope = "revision/" + namespaceUID + "/" + plan.RepositoryUID + "/" + plan.RevisionField + "/" + plan.Revision
	}
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:])
}
func AdmissionDiscoveryPartition(scope string, day time.Time, shard int) string {
	return fmt.Sprintf("%s/%s/%d", scope, day.UTC().Format("2006-01-02"), shard)
}
func AdmissionReportIndexEntries(r *AdmissionReport) []AdmissionReportIndexEntry {
	plans := []query.Plan{{}}
	if r.Spec.Target.Commit != "" {
		plans = append(plans, query.Plan{RepositoryUID: r.Spec.RepositoryRef.UID, RevisionField: "spec.target.commit", Revision: r.Spec.Target.Commit})
	}
	if r.Spec.Target.PreviousCommit != "" {
		plans = append(plans, query.Plan{RepositoryUID: r.Spec.RepositoryRef.UID, RevisionField: "spec.target.previousCommit", Revision: r.Spec.Target.PreviousCommit})
	}
	shard := int(sha256.Sum256([]byte(r.UID))[0]) % AdmissionDiscoveryShards
	out := make([]AdmissionReportIndexEntry, 0, 3)
	for _, plan := range plans {
		out = append(out, AdmissionReportIndexEntry{Partition: AdmissionDiscoveryPartition(AdmissionDiscoveryScope(r.Spec.RepositoryRef.NamespaceUID, plan), r.CreationTimestamp, shard), Order: AdmissionReportOrder(r), UID: r.UID})
	}
	return out
}
func AdmissionReportMatches(r *AdmissionReport, nsUID string, plan query.Plan, low, high time.Time) bool {
	if r == nil || r.Spec.RepositoryRef.NamespaceUID != nsUID || r.CreationTimestamp.Before(low) || r.CreationTimestamp.After(high) {
		return false
	}
	if plan.RepositoryUID == "" {
		return true
	}
	revision := r.Spec.Target.Commit
	if plan.RevisionField == "spec.target.previousCommit" {
		revision = r.Spec.Target.PreviousCommit
	}
	return r.Spec.RepositoryRef.UID == plan.RepositoryUID && revision == plan.Revision && (plan.Ref == "" || r.Spec.Target.Ref == plan.Ref)
}

// ReadAdmissionDiscoveryDay merges at most four fixed-size index partitions.
// A full shard defines a conservative cutoff: never emit below an unread key
// in that shard. Callers may return a short/empty page with continuation.
func ReadAdmissionDiscoveryDay(ctx context.Context, store AdmissionReportDiscoveryStore, scope string, day time.Time, position string, backward bool) ([]AdmissionReportIndexEntry, bool, error) {
	var all []AdmissionReportIndexEntry
	cutoff := ""
	for shard := 0; shard < AdmissionDiscoveryShards; shard++ {
		rows, err := store.ReadAdmissionReportIndex(ctx, AdmissionDiscoveryPartition(scope, day, shard), position, backward, AdmissionDiscoveryShardRows)
		if err != nil {
			return nil, false, err
		}
		if len(rows) > AdmissionDiscoveryShardRows {
			return nil, false, ErrInvalidArgument
		}
		previous := position
		for _, row := range rows {
			if row.Partition != AdmissionDiscoveryPartition(scope, day, shard) || ValidateAdmissionReportUID(row.UID) != nil || !strings.HasSuffix(row.Order, "/"+row.UID) || len(row.Order) != len(admissionReportOrderLayout)+37 {
				return nil, false, ErrInvalidArgument
			}
			if previous != "" && ((!backward && row.Order >= previous) || (backward && row.Order <= previous)) {
				return nil, false, ErrInvalidArgument
			}
			previous = row.Order
		}
		if len(rows) == AdmissionDiscoveryShardRows {
			tail := rows[len(rows)-1].Order
			if cutoff == "" || (!backward && tail > cutoff) || (backward && tail < cutoff) {
				cutoff = tail
			}
		}
		all = append(all, rows...)
	}
	slices.SortFunc(all, func(a, b AdmissionReportIndexEntry) int {
		n := strings.Compare(b.Order, a.Order)
		if backward {
			return -n
		}
		return n
	})
	all = slices.CompactFunc(all, func(a, b AdmissionReportIndexEntry) bool { return a.Order == b.Order })
	if cutoff != "" {
		all = slices.DeleteFunc(all, func(row AdmissionReportIndexEntry) bool {
			return (!backward && row.Order < cutoff) || (backward && row.Order > cutoff)
		})
	}
	return all, cutoff == "", nil
}
