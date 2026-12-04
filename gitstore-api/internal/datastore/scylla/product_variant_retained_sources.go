// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"time"

	"github.com/gocql/gocql"
)

const productVariantRetainedCopyScope = "ProductVariantRetainedCopy"

func (s *scyllaDatastore) legacyProductVariantWrite(ctx context.Context, write func(context.Context) error) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	return write(ctx)
}

var productVariantRetainedCopyNativeColumns = [...]string{
	"namespace_uid", "write_fence", "mutation_intent", "combination_hash", "namespace_bucket",
	"global_bucket", "parent_name_bucket", "parent_uid_bucket", "pending_bucket",
}

type productVariantRetainedCopyControl struct {
	Version                               int
	Keyspace, Generation, Coverage, Epoch string
	Phase, DrainDigest                    string
	QuiescedAt, DrainedAt                 time.Time
	SourceID, SourceVersion               string
	TargetID, TargetVersion               string
}

type productVariantRetainedSourceCopy struct {
	Control    productVariantRetainedCopyControl
	ControlRaw string
	Generation *productVariantProjectionControl
	Source     productVariantProjectionCandidate
	Original   map[string]any
	Shadow     map[string]any
	UID        *productVariantProjectionUIDSnapshot
	Payload    string
}

func (s *scyllaDatastore) readProductVariantRetainedTableIdentity(ctx context.Context, table string) (gocql.UUID, gocql.UUID, error) {
	var id, version gocql.UUID
	if err := s.session.Session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
		s.keyspace, table).WithContext(ctx).Consistency(gocql.One).Scan(&id); err != nil {
		return id, version, err
	}
	err := s.session.Session.Query(`SELECT version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name=?`,
		s.keyspace, table).WithContext(ctx).Consistency(gocql.One).Scan(&version)
	return id, version, err
}

const productVariantRetainedCopyTraversalScope = "ProductVariantRetainedCopyTraversal"
const productVariantRetainedIdentityTraversalScope = "ProductVariantRetainedIdentityTraversal"
const productVariantRetainedLifecycleTraversalScope = "ProductVariantRetainedLifecycleTraversal"
const productVariantRetainedClaimsTraversalScope = "ProductVariantRetainedClaimsTraversal"
const productVariantRetainedClockDrainScope = "ProductVariantRetainedClockDrain"

type productVariantRetainedCopyCheckpoint struct {
	productVariantProjectionForwardCheckpoint
	WindowDigest string
}

type productVariantRetainedClockCheckpoint struct {
	productVariantRetainedCopyCheckpoint
	productVariantRetainedScanObservation
	ClockID, ClockVersion string
	Namespace             string `json:",omitempty"`
}

type productVariantRetainedScanObservation struct {
	ObservationVersion int
	Observations       uint64
	ObservationDigest  string
	ScanStartedAt      time.Time
}

type productVariantRetainedLookupEvidence struct {
	Table, Column, Value string
	ID, Version          gocql.UUID
	Row                  map[string]any
}

type productVariantRetainedIdentityEvidence struct {
	Copy    *productVariantRetainedSourceCopy
	Lookups []productVariantRetainedLookupEvidence
}

type productVariantRetainedReceiptEvidence struct {
	ID, Version gocql.UUID
	Row         map[string]any
}

type productVariantRetainedClaimProof struct {
	Copy  *productVariantRetainedSourceCopy
	Check func(context.Context) error
}

type productVariantRetainedLifecycleEvidence struct {
	Copy    *productVariantRetainedSourceCopy
	Receipt productVariantRetainedReceiptEvidence
}

const productVariantRetainedScheduleScope = "ProductVariantRetainedCopySchedule"

type productVariantRetainedScheduleCheckpoint struct {
	Version, Next                  int
	Keyspace, Generation, Coverage string
	WindowDigest                   string
}

const productVariantRetainedCDCObservationScope = "ProductVariantRetainedCDCObservation"

type productVariantRetainedCDCObservation struct {
	Version                               int
	Keyspace, Generation, Coverage        string
	WindowDigest, SourceID, SourceVersion string
	Epoch                                 string
	ReadThrough                           time.Time
}
