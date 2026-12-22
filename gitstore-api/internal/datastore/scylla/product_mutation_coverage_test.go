// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductCoverageEvidenceRequiresCurrentRevision(t *testing.T) {
	generation := gocql.TimeUUID()
	revision := int64(4)
	verified := revision
	evidence, err := productCoverageEvidenceFromRow(&generation, &revision, &verified)
	require.NoError(t, err)
	require.Equal(t, generation, evidence.generation)
	require.Equal(t, revision, evidence.revision)

	stale := revision - 1
	_, err = productCoverageEvidenceFromRow(&generation, &revision, &stale)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = productCoverageEvidenceFromRow(&generation, &revision, nil)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	zero := gocql.UUID{}
	_, err = productCoverageEvidenceFromRow(&zero, &revision, &verified)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	negative := int64(-1)
	_, err = productCoverageEvidenceFromRow(&generation, &negative, &negative)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductDirtyCoverageStateRejectsUnsafeState(t *testing.T) {
	generation := gocql.TimeUUID()
	revision := int64(4)
	enabled := true
	disabled := false
	retired := int64(3)
	dirty, err := productDirtyCoverageState(&generation, &revision, nil, nil)
	require.NoError(t, err)
	require.False(t, dirty)
	dirty, err = productDirtyCoverageState(&generation, &revision, &disabled, nil)
	require.NoError(t, err)
	require.False(t, dirty)
	dirty, err = productDirtyCoverageState(&generation, &revision, &enabled, &retired)
	require.NoError(t, err)
	require.True(t, dirty)
	for _, invalid := range []struct {
		enabled *bool
		retired *int64
	}{
		{nil, &retired}, {&disabled, &retired}, {&enabled, nil},
		{&enabled, new(int64(-1))}, {&enabled, new(int64(5))},
	} {
		_, err := productDirtyCoverageState(&generation, &revision, invalid.enabled, invalid.retired)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

func TestProductCoverageSnapshotBoundsConcurrentReads(t *testing.T) {
	var active, maxActive atomic.Int32
	snapshot, err := collectProductCoverageShards(t.Context(), func(_ context.Context, shard int) (int, error) {
		current := active.Add(1)
		for old := maxActive.Load(); current > old && !maxActive.CompareAndSwap(old, current); old = maxActive.Load() {
		}
		time.Sleep(time.Millisecond)
		active.Add(-1)
		return shard, nil
	})
	require.NoError(t, err)
	require.LessOrEqual(t, maxActive.Load(), int32(productCoverageReadConcurrency))
	for shard, value := range snapshot {
		require.Equal(t, shard, value)
	}
	failure := errors.New("unavailable")
	_, err = collectProductCoverageShards(t.Context(), func(_ context.Context, shard int) (int, error) {
		if shard == 2 {
			return 0, failure
		}
		return shard, nil
	})
	require.ErrorIs(t, err, failure)
}

func TestUnexpectedProductIntentWithdrawalFencesStaleWork(t *testing.T) {
	before := productCoverageEvidence{generation: gocql.TimeUUID(), revision: 7}
	finished := false
	err := startProductCoverageWithdrawal(t.Context(), before,
		func(context.Context, int64, int64) (bool, error) { return false, nil },
		func(context.Context, int64, int64) error { finished = true; return nil })
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.False(t, finished, "a stale revision must not withdraw a managed write")

	var marker int64
	withdrawErr := errors.New("round unavailable")
	clear := func(_ context.Context, expected int64) (bool, error) {
		if marker != expected {
			return false, nil
		}
		marker = 0
		return true, nil
	}
	err = startProductCoverageWithdrawal(t.Context(), before,
		func(_ context.Context, revision, value int64) (bool, error) {
			require.EqualValues(t, 8, revision)
			marker = value
			return true, nil
		},
		func(ctx context.Context, _ int64, value int64) error {
			return finishProductCoverageWithdrawal(ctx, value, func(context.Context) error { return withdrawErr }, clear)
		})
	require.ErrorIs(t, err, withdrawErr)
	require.EqualValues(t, -8, marker, "a failed withdrawal must remain recoverable")
	revision := int64(8)
	_, err = productCoverageEvidenceFromRow(&before.generation, &revision, &marker)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)

	err = finishProductCoverageWithdrawal(t.Context(), marker, func(context.Context) error { return nil }, clear)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Zero(t, marker)
	marker = -9
	err = finishProductCoverageWithdrawal(t.Context(), -8, func(context.Context) error { return nil }, clear)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.EqualValues(t, -9, marker, "an older helper must not clear a newer withdrawal")
}

func TestManagedIntentDoesNotMaskUntrackedIntent(t *testing.T) {
	generation, namespace, product := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	operation := gocql.TimeUUID().String()
	kind := "create"
	shard := productNamespaceShard(product.String())
	payloadBytes, err := json.Marshal(productMutationPayload{Next: &productRow{
		NamespaceUID: namespace, UID: product, CreationTimestamp: created, Name: "product",
	}})
	require.NoError(t, err)
	payload := string(payloadBytes)
	published, verified, retired := int64(8), int64(7), int64(7)
	before := productCoverageEvidence{generation: generation, revision: published}
	managed := productCoverageIntentEvidence{
		operation: operation, kind: &kind, namespace: &namespace, product: &product, created: &created,
		shard: shard, productShard: &shard,
		generation: &generation, revision: &published,
	}
	untracked := productCoverageIntentEvidence{operation: gocql.TimeUUID().String()}
	record := productDirtyRecord{
		NamespaceUID: namespace.String(), ProductUID: product.String(),
		OperationID: operation, Created: created, Names: []string{"product"},
	}
	read := func(_ context.Context, entry productCoverageIntentEvidence) (productDirtyRecord, string, error) {
		require.Equal(t, published, *entry.revision)
		return record, payload, nil
	}
	tracked, err := productCoverageIntentsTracked(t.Context(), []productCoverageIntentEvidence{managed},
		before, &verified, true, &retired, read)
	require.NoError(t, err)
	require.True(t, tracked)
	for _, entries := range [][]productCoverageIntentEvidence{
		{managed, untracked}, {untracked, managed},
	} {
		tracked, err = productCoverageIntentsTracked(t.Context(), entries,
			before, &verified, true, &retired, read)
		require.NoError(t, err)
		require.False(t, tracked, "an unexplained intent must withdraw even after a managed revision")
	}
	marked, invalidated := false, false
	err = startProductCoverageWithdrawal(t.Context(), before,
		func(_ context.Context, revision, marker int64) (bool, error) {
			marked = revision == 9 && marker == -9
			return marked, nil
		},
		func(context.Context, int64, int64) error {
			invalidated = marked
			return datastore.ErrProjectionNotReady
		})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.True(t, invalidated)
	tracked, err = productCoverageIntentsTracked(t.Context(), []productCoverageIntentEvidence{managed},
		before, &verified, true, &retired,
		func(context.Context, productCoverageIntentEvidence) (productDirtyRecord, string, error) {
			return productDirtyRecord{}, "", gocql.ErrNotFound
		})
	require.NoError(t, err)
	require.False(t, tracked, "a publication stamp without its dirty record is not proof")
	tracked, err = productCoverageIntentsTracked(t.Context(), []productCoverageIntentEvidence{managed},
		before, &verified, true, &retired,
		func(context.Context, productCoverageIntentEvidence) (productDirtyRecord, string, error) {
			return productDirtyRecord{}, "", errProductCoverageIntentRetired
		})
	require.NoError(t, err)
	require.True(t, tracked, "a normally retired intent must not withdraw the round")
	tooMany := make([]productCoverageIntentEvidence, productCoverageIntentScanLimit+1)
	tracked, err = productCoverageIntentsTracked(t.Context(), tooMany, before, &verified, true, &retired, read)
	require.NoError(t, err)
	require.False(t, tracked, "an incomplete bounded queue scan cannot certify every intent")
	other := record
	other.OperationID = gocql.TimeUUID().String()
	tracked, err = productCoverageIntentsTracked(t.Context(), []productCoverageIntentEvidence{managed},
		before, &verified, true, &retired,
		func(context.Context, productCoverageIntentEvidence) (productDirtyRecord, string, error) {
			return other, payload, nil
		})
	require.NoError(t, err)
	require.False(t, tracked, "an unrelated dirty record cannot prove publication")
}

func TestProductCoverageRecognizesTrackedNamespaceBlocker(t *testing.T) {
	generation, namespace := gocql.TimeUUID(), gocql.TimeUUID()
	operation, kind := gocql.TimeUUID().String(), "namespace-lifecycle"
	shard, published, verified, retired := int8(3), int64(8), int64(7), int64(7)
	entry := productCoverageIntentEvidence{
		operation: productNamespaceCoveragePrefix + namespace.String() + "/" + operation,
		kind:      &kind, namespace: &namespace, shard: shard, productShard: &shard,
		generation: &generation, revision: &published,
	}
	record := productDirtyRecord{NamespaceUID: namespace.String(), OperationID: operation,
		Kind: productDirtyNamespaceLifecycle}
	read := func(context.Context, productCoverageIntentEvidence) (productDirtyRecord, string, error) {
		return record, "", nil
	}
	tracked, err := productCoverageIntentsTracked(t.Context(), []productCoverageIntentEvidence{entry},
		productCoverageEvidence{generation: generation, revision: published}, &verified, true, &retired, read)
	require.NoError(t, err)
	require.True(t, tracked)
	record.OperationID = gocql.TimeUUID().String()
	tracked, err = productCoverageIntentsTracked(t.Context(), []productCoverageIntentEvidence{entry},
		productCoverageEvidence{generation: generation, revision: published}, &verified, true, &retired, read)
	require.NoError(t, err)
	require.False(t, tracked, "a different lifecycle record cannot prove publication")
}

func TestProductCoveragePendingDoesNotHideShardFailure(t *testing.T) {
	var readCount atomic.Int32
	_, err := collectProductCoverageShards(t.Context(), func(_ context.Context, shard int) (int, error) {
		readCount.Add(1)
		if shard == 0 {
			return 0, errProductCoveragePending
		}
		return shard, nil
	})
	require.ErrorIs(t, err, errProductCoveragePending)
	require.Equal(t, int32(productNamespaceShardCount), readCount.Load())

	failure := errors.New("shard read failed")
	_, err = collectProductCoverageShards(t.Context(), func(_ context.Context, shard int) (int, error) {
		switch shard {
		case 0:
			return 0, errProductCoveragePending
		case 1:
			return 0, failure
		default:
			return shard, nil
		}
	})
	require.ErrorIs(t, err, failure)
}

func TestProductCoverageSnapshotDetectsReverificationAndReplacement(t *testing.T) {
	var before productCoverageSnapshot
	for shard := range before {
		before[shard] = productCoverageEvidence{generation: gocql.TimeUUID(), revision: 1}
	}
	after := before
	require.NoError(t, before.checkUnchanged(after))

	after[10].revision++
	require.ErrorIs(t, before.checkUnchanged(after), datastore.ErrProjectionNotReady)
	after = before
	after[12].generation = gocql.TimeUUID()
	require.ErrorIs(t, before.checkUnchanged(after), datastore.ErrProjectionNotReady)
}

func TestProductNamespaceFenceSnapshotRejectsChangedGeneration(t *testing.T) {
	var before productNamespaceFenceSnapshot
	for shard := range before {
		before[shard] = 1
	}
	after := before
	require.NoError(t, before.checkUnchanged(after))
	after[10]++
	require.ErrorIs(t, before.checkUnchanged(after), datastore.ErrProjectionNotReady)
}

func TestProductCoverageDoesNotBypassActivationProof(t *testing.T) {
	_, err := (&scyllaDatastore{}).productListingCoverageSnapshot(t.Context())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = (&scyllaDatastore{productAlphaEnabled: true}).productListingCoverageSnapshot(t.Context())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductCoverageTurnBoundsAndCursor(t *testing.T) {
	start, next, err := productCoverageTurn("62", 4)
	require.NoError(t, err)
	require.Equal(t, 62, start)
	require.Equal(t, "2", next)
	for _, cursor := range []string{"-1", "64", "01", "corrupt"} {
		_, _, err := productCoverageTurn(cursor, 4)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	for _, count := range []int{0, productNamespaceShardCount + 1} {
		_, _, err := productCoverageTurn("", count)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}
