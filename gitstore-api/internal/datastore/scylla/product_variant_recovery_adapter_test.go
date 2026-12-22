// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/google/uuid"
)

func TestProductVariantRepairBatchStopsAtCandidateOrBudget(t *testing.T) {
	for _, tt := range []struct {
		name        string
		limit       int
		candidateAt int
		doneAt      int
		wantCalls   int
	}{
		{name: "bounded empty probes", limit: 3, wantCalls: 3},
		{name: "candidate", limit: 10, candidateAt: 4, wantCalls: 4},
		{name: "end of direction", limit: 10, doneAt: 5, wantCalls: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			candidate, cursor, err := discoverProductVariantRepairBatch(t.Context(), productVariantRepairCursor{}, tt.limit,
				func(_ context.Context, cursor productVariantRepairCursor) (*productVariantRepairCandidate, productVariantRepairCursor, error) {
					calls++
					cursor.Shard++
					cursor.Done = calls == tt.doneAt
					if calls == tt.candidateAt {
						return &productVariantRepairCandidate{}, cursor, nil
					}
					return nil, cursor, nil
				})
			if err != nil || calls != tt.wantCalls || cursor.Shard != tt.wantCalls {
				t.Fatalf("calls=%d cursor=%+v err=%v", calls, cursor, err)
			}
			if (candidate != nil) != (tt.candidateAt != 0) || cursor.Done != (tt.doneAt != 0) {
				t.Fatalf("candidate=%+v cursor=%+v", candidate, cursor)
			}
		})
	}
}

func TestProductVariantRepairBatchPropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	_, _, err := discoverProductVariantRepairBatch(ctx, productVariantRepairCursor{}, 3,
		func(_ context.Context, cursor productVariantRepairCursor) (*productVariantRepairCandidate, productVariantRepairCursor, error) {
			calls++
			cancel()
			cursor.Shard++
			return nil, cursor, nil
		})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestProductVariantRepairCursorCompletesEachDirection(t *testing.T) {
	control := &productVariantProjectionControl{
		Generation: uuid.NewString(), Coverage: uuid.NewString(), Phase: "VERIFYING",
	}

	tests := []struct {
		name      string
		direction string
		cursor    productVariantRepairCursor
	}{
		{
			name: "forward", direction: "forward",
			cursor: productVariantRepairCursor{
				Version: 1, Generation: control.Generation, Coverage: control.Coverage, Shard: 64, Done: true,
			},
		},
		{
			name: "reverse", direction: "reverse",
			cursor: productVariantRepairCursor{
				Version: 1, Generation: control.Generation, Coverage: control.Coverage,
				View: len(productVariantProjectionReverseViews), Done: true,
			},
		},
		{
			name: "claims", direction: "claims",
			cursor: productVariantRepairCursor{
				Version: 1, Generation: control.Generation, Coverage: control.Coverage,
				Family: len(productVariantClaimProjectionFamilies), Done: true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := encodeProductVariantRepairCursor(tt.cursor)
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeProductVariantRepairCursor(raw, tt.direction, control)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.cursor) {
				t.Fatalf("cursor round trip mismatch: got %+v, want %+v", got, tt.cursor)
			}
		})
	}
}

func TestProductVariantRepairCursorRestartsOnAuthorityGenerationChange(t *testing.T) {
	control := &productVariantProjectionControl{
		Generation: uuid.NewString(), Coverage: uuid.NewString(), Phase: "VERIFYING",
	}
	old := productVariantRepairCursor{
		Version: 1, Generation: uuid.NewString(), Coverage: uuid.NewString(),
		Shard: 27, Paging: []byte("old-page-state"),
	}
	raw, err := encodeProductVariantRepairCursor(old)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeProductVariantRepairCursor(raw, "forward", control)
	if err != nil {
		t.Fatal(err)
	}
	want := initialProductVariantRepairCursor("forward", control)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stale cursor was not reset: got %+v, want %+v", got, want)
	}
}

func TestProductVariantRepairCursorRejectsInvalidDirectionState(t *testing.T) {
	control := &productVariantProjectionControl{
		Generation: uuid.NewString(), Coverage: uuid.NewString(), Phase: "VERIFYING",
	}
	cursor := initialProductVariantRepairCursor("forward", control)
	cursor.View = 1
	raw, err := encodeProductVariantRepairCursor(cursor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeProductVariantRepairCursor(raw, "forward", control); err == nil {
		t.Fatal("expected invalid direction state to be rejected")
	}
}

func TestProductVariantRepairAdapterUsesPrivateFeedCheckpointFamily(t *testing.T) {
	adapters := (&scyllaDatastore{}).RepairAdapters()
	if len(adapters) != 1 || adapters[0].Name() != repairCDCFamily {
		t.Fatalf("ProductVariant adapter must share the private feed family: %#v", adapters)
	}
}

func TestProductVariantRepairLaneCoverageRejectsStaleGeneration(t *testing.T) {
	control := &productVariantProjectionControl{Generation: uuid.NewString(), Coverage: uuid.NewString()}
	cursor := productVariantRepairCursor{Version: 1, Generation: control.Generation, Coverage: control.Coverage, Shard: 64, Done: true}
	raw, err := encodeProductVariantRepairCursor(cursor)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyProductVariantRepairLaneCursor(raw, "forward", control); err != nil {
		t.Fatal(err)
	}
	changed := *control
	changed.Generation = uuid.NewString()
	if err := verifyProductVariantRepairLaneCursor(raw, "forward", &changed); !errors.Is(err, repair.ErrCoverageChanged) {
		t.Fatalf("expected generation change, got %v", err)
	}
	if err := verifyProductVariantRepairLaneCursor("invalid", "forward", control); !errors.Is(err, datastore.ErrProjectionNotReady) {
		t.Fatalf("expected invalid cursor to remain unready, got %v", err)
	}
}
