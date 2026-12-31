// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
	"github.com/stretchr/testify/require"
)

type repairCDCSourceTestRow struct {
	operation scyllacdc.OperationType
	values    map[string]interface{}
}

func TestRepairCDCSourceDetectsLiveGenerationTopologyChanges(t *testing.T) {
	gen := time.Now().UTC()
	for _, test := range []struct {
		name   string
		actual []string
		gap    bool
	}{
		{name: "reordered", actual: []string{"b", "a"}},
		{name: "missing", actual: []string{"a"}, gap: true},
		{name: "added", actual: []string{"a", "b", "c"}, gap: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			guard := &repairCDCProgressGuard{
				generation: gen, streams: []string{"a", "b"},
				inventory: func(context.Context, time.Time) ([]string, error) { return test.actual, nil },
			}
			err := guard.checkTopology(context.Background())
			if test.gap {
				require.ErrorIs(t, err, ErrRepairCDCGap)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRepairCDCSourceSurfacesTopologyReadFailureButIgnoresFinishedGeneration(t *testing.T) {
	gen := time.Now().UTC()
	sentinel := errors.New("topology unavailable")
	guard := &repairCDCProgressGuard{
		generation: gen, streams: []string{"a"},
		inventory: func(context.Context, time.Time) ([]string, error) { return nil, sentinel },
	}
	require.ErrorIs(t, guard.checkTopology(context.Background()), sentinel)
	guard.inventory = func(context.Context, time.Time) ([]string, error) {
		guard.mu.Lock()
		guard.generation = gen.Add(time.Second)
		guard.mu.Unlock()
		return nil, sentinel
	}
	require.NoError(t, guard.checkTopology(context.Background()))
}

func (r repairCDCSourceTestRow) GetOperation() scyllacdc.OperationType { return r.operation }
func (r repairCDCSourceTestRow) GetValue(name string) (interface{}, bool) {
	value, found := r.values[name]
	return value, found
}

func TestRepairCDCSourceKeysFullImagesDeltasAndPartitionDeletes(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	uid, err := gocql.RandomUUID()
	require.NoError(t, err)
	namespace := "shop"
	values := map[string]interface{}{"namespace": &namespace, "creation_timestamp": &at, "uid": &uid}
	for _, operation := range []scyllacdc.OperationType{
		scyllacdc.Insert, scyllacdc.Update, scyllacdc.RowDelete, scyllacdc.PartitionDelete,
	} {
		t.Run(operation.String(), func(t *testing.T) {
			// A partition deletion has no non-key envelope, but still repairs it.
			keys, err := repairCDCKeys([]repairCDCRow{repairCDCSourceTestRow{operation, values}})
			require.NoError(t, err)
			require.Equal(t, []RepairCDCChange{{
				Namespace: namespace, CreationTimestamp: at, UID: uid.String(),
			}}, keys)
		})
	}
	next, err := gocql.RandomUUID()
	require.NoError(t, err)
	keys, err := repairCDCKeys([]repairCDCRow{
		repairCDCSourceTestRow{scyllacdc.PreImage, values},
		repairCDCSourceTestRow{scyllacdc.PartitionDelete, values},
		repairCDCSourceTestRow{scyllacdc.PostImage, map[string]interface{}{
			"namespace": namespace, "creation_timestamp": at, "uid": next.String(),
		}},
	})
	require.NoError(t, err)
	require.Len(t, keys, 2)
	require.Equal(t, uid.String(), keys[0].UID)
	require.Equal(t, next.String(), keys[1].UID)
}

func TestRepairCDCSourceRejectsIncompleteOrUnsupportedFrames(t *testing.T) {
	at := time.Now()
	uid, err := gocql.RandomUUID()
	require.NoError(t, err)
	valid := map[string]interface{}{"namespace": "shop", "creation_timestamp": at, "uid": uid}
	for _, missing := range []string{"namespace", "creation_timestamp", "uid"} {
		values := make(map[string]interface{})
		for name, value := range valid {
			if name != missing {
				values[name] = value
			}
		}
		_, err := repairCDCKeys([]repairCDCRow{repairCDCSourceTestRow{scyllacdc.PartitionDelete, values}})
		require.ErrorContains(t, err, "complete partition key")
	}
	_, err = repairCDCKeys([]repairCDCRow{repairCDCSourceTestRow{scyllacdc.RangeDeleteStartInclusive, valid}})
	require.ErrorContains(t, err, "unsupported")
	_, err = repairCDCKeys(nil)
	require.Error(t, err)
	_, err = repairCDCKeys(make([]repairCDCRow, repairCDCFrameLimit+1))
	require.Error(t, err)
	_, err = repairCDCDecode(scyllacdc.Change{Delta: []*scyllacdc.ChangeRow{nil}})
	require.ErrorContains(t, err, "nil")
	_, err = repairCDCDecode(scyllacdc.Change{})
	require.Error(t, err)
}

type repairCDCSourceTestProgress struct {
	scyllacdc.ProgressManagerWithStartTime
	generation time.Time
	start      time.Time
	position   scyllacdc.Progress
	retention  func(time.Time) error
	save       func(scyllacdc.Progress) error
}

func (p *repairCDCSourceTestProgress) CheckRetention(_ context.Context, position time.Time) error {
	if p.retention != nil {
		return p.retention(position)
	}
	return nil
}
func (p *repairCDCSourceTestProgress) GetCurrentGeneration(context.Context) (time.Time, error) {
	return p.generation, nil
}
func (p *repairCDCSourceTestProgress) StartGeneration(_ context.Context, generation time.Time) error {
	p.generation = generation
	return nil
}
func (p *repairCDCSourceTestProgress) GetApplicationReadStartTime(context.Context) (time.Time, error) {
	return p.start, nil
}
func (p *repairCDCSourceTestProgress) GetProgress(context.Context, time.Time, string, scyllacdc.StreamID) (scyllacdc.Progress, error) {
	return p.position, nil
}
func (p *repairCDCSourceTestProgress) SaveProgress(_ context.Context, _ time.Time, _ string, _ scyllacdc.StreamID, progress scyllacdc.Progress) error {
	if p.save != nil {
		return p.save(progress)
	}
	return nil
}

type repairCDCSourceTestSink struct {
	apply      func(context.Context, RepairCDCChange) error
	invalidate func(context.Context, string, string) error
}

func (s repairCDCSourceTestSink) ApplyRepairChange(ctx context.Context, change RepairCDCChange) error {
	return s.apply(ctx, change)
}
func (s repairCDCSourceTestSink) InvalidateRepairCoverage(ctx context.Context, family, reason string) error {
	return s.invalidate(ctx, family, reason)
}

type repairCDCSourceTestReporter func(context.Context, scyllacdc.Progress) error

func (f repairCDCSourceTestReporter) MarkProgress(ctx context.Context, progress scyllacdc.Progress) error {
	return f(ctx, progress)
}

func TestRepairCDCSourceEffectsPrecedeCheckpointAndFailuresDoNotAdvance(t *testing.T) {
	position := gocql.MinTimeUUID(time.Now())
	for _, failure := range []string{"", "effect", "retention", "checkpoint"} {
		t.Run(failure, func(t *testing.T) {
			var events []string
			problem := errors.New(failure)
			progress := &repairCDCSourceTestProgress{retention: func(time.Time) error {
				events = append(events, "retention")
				if failure == "retention" {
					return problem
				}
				return nil
			}}
			consumer := &repairCDCConsumer{
				slots: make(chan struct{}, 8), progress: progress, stream: "01",
				table: "shop." + repairCDCTable, generation: time.Now(),
				sink: repairCDCSourceTestSink{apply: func(ctx context.Context, change RepairCDCChange) error {
					_, deadline := ctx.Deadline()
					require.True(t, deadline)
					require.Equal(t, repairCDCFamily, change.Family)
					require.Equal(t, position, change.Position)
					events = append(events, "effect")
					if failure == "effect" {
						return problem
					}
					return nil
				}},
				reporter: repairCDCSourceTestReporter(func(_ context.Context, got scyllacdc.Progress) error {
					require.Equal(t, position, got.LastProcessedRecordTime)
					events = append(events, "checkpoint")
					if failure == "checkpoint" {
						return problem
					}
					return nil
				}),
			}
			err := consumer.apply(context.Background(), position, []RepairCDCChange{{UID: "key"}})
			if failure == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, problem)
			}
			switch failure {
			case "effect":
				require.Equal(t, []string{"retention", "effect"}, events)
			case "retention":
				require.Equal(t, []string{"retention"}, events)
			default:
				require.Equal(t, []string{"retention", "effect", "checkpoint"}, events)
			}
		})
	}
}

func TestRepairCDCSourceQueryCompletedCheckpointsOnlyQueriedEnd(t *testing.T) {
	queriedEnd := gocql.MinTimeUUID(time.Now().Add(-time.Minute))
	consumer := &repairCDCConsumer{
		slots: make(chan struct{}, 8), progress: &repairCDCSourceTestProgress{},
		sink: repairCDCSourceTestSink{apply: func(context.Context, RepairCDCChange) error {
			t.Fatal("empty completion must not create an effect")
			return nil
		}},
		reporter: repairCDCSourceTestReporter(func(_ context.Context, progress scyllacdc.Progress) error {
			require.Equal(t, queriedEnd, progress.LastProcessedRecordTime)
			return nil
		}),
	}
	require.NoError(t, consumer.Empty(context.Background(), queriedEnd))
	require.NoError(t, consumer.QueryCompleted(context.Background(), queriedEnd))
	require.Error(t, consumer.QueryCompleted(context.Background(), gocql.UUID{}))
}

type repairCDCSourceTestObserver struct {
	repairCDCSourceTestSink
	completed func(gocql.UUID) error
}

func (o repairCDCSourceTestObserver) OnRepairCDCQueryCompleted(_ context.Context, _ time.Time, _, _ string, end gocql.UUID) error {
	return o.completed(end)
}

func TestRepairCDCSourceCatchUpNotificationRequiresDurableCheckpoint(t *testing.T) {
	position := gocql.MinTimeUUID(time.Now())
	problem := errors.New("checkpoint failed")
	for _, failed := range []bool{false, true} {
		var events []string
		consumer := &repairCDCConsumer{
			slots: make(chan struct{}, repairCDCConcurrency), progress: &repairCDCSourceTestProgress{},
			sink: repairCDCSourceTestObserver{completed: func(end gocql.UUID) error {
				require.Equal(t, position, end)
				events = append(events, "completed")
				return nil
			}},
			reporter: repairCDCSourceTestReporter(func(context.Context, scyllacdc.Progress) error {
				events = append(events, "checkpoint")
				if failed {
					return problem
				}
				return nil
			}),
		}
		err := consumer.QueryCompleted(context.Background(), position)
		if failed {
			require.ErrorIs(t, err, problem)
			require.Equal(t, []string{"checkpoint"}, events)
		} else {
			require.NoError(t, err)
			require.Equal(t, []string{"checkpoint", "completed"}, events)
		}
	}
}

func TestRepairCDCSourceInvalidChangeCannotAdvance(t *testing.T) {
	consumer := &repairCDCConsumer{
		stream: "01",
		reporter: repairCDCSourceTestReporter(func(context.Context, scyllacdc.Progress) error {
			t.Fatal("invalid frame must not advance progress")
			return nil
		}),
	}
	require.Error(t, consumer.Consume(context.Background(), scyllacdc.Change{
		StreamID: scyllacdc.StreamID{1}, Time: gocql.MinTimeUUID(time.Now()),
	}))
	require.Error(t, consumer.Consume(context.Background(), scyllacdc.Change{
		StreamID: scyllacdc.StreamID{2}, Time: gocql.MinTimeUUID(time.Now()),
	}))
}

func TestRepairCDCSourceBoundedDeliveryAndCanceledBackpressure(t *testing.T) {
	slots := make(chan struct{}, repairCDCConcurrency)
	for i := 0; i < cap(slots); i++ {
		slots <- struct{}{}
	}
	consumer := &repairCDCConsumer{slots: slots}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, consumer.apply(ctx, gocql.MinTimeUUID(time.Now()), nil), context.Canceled)
	require.Len(t, slots, repairCDCConcurrency)
}

func TestRepairCDCSourceGenerationGapAndLiveStall(t *testing.T) {
	generation := time.Now().Add(-time.Hour).UTC()
	problem := errors.New("retention safety margin reached")
	progress := &repairCDCSourceTestProgress{generation: generation}
	guard := &repairCDCProgressGuard{RepairCDCProgressManager: progress, positions: make(map[string]time.Time)}
	require.ErrorContains(t, guard.StartGeneration(context.Background(), generation.Add(time.Minute)), "metadata gap")
	require.Equal(t, generation, progress.generation)
	require.NoError(t, guard.StartGeneration(context.Background(), generation))
	old := time.Now().Add(-30 * time.Minute)
	fresh := time.Now()
	guard.observe("table", scyllacdc.StreamID{1}, fresh)
	guard.observe("table", scyllacdc.StreamID{2}, old)
	progress.retention = func(position time.Time) error {
		require.Equal(t, old, position)
		return problem
	}
	require.ErrorIs(t, guard.checkStalled(context.Background()), problem)
}

func TestRepairCDCSourceMissingGenerationInventoryCannotAdvance(t *testing.T) {
	generation := time.Now().UTC()
	progress := &repairCDCSourceTestProgress{generation: generation}
	guard := &repairCDCProgressGuard{
		RepairCDCProgressManager: progress,
		inventory: func(context.Context, time.Time) ([]string, error) {
			return nil, nil
		},
	}
	require.ErrorContains(t, guard.StartGeneration(context.Background(), generation), "no streams")
	require.False(t, guard.first)
	require.Zero(t, guard.generation)
	guard.readStart = generation.Add(-time.Minute)
	progress.generation = time.Time{}
	require.ErrorContains(t, guard.StartGeneration(context.Background(), generation), "metadata gap")
	require.Zero(t, progress.generation)
}

func TestRepairCDCSourceGenerationTransitionsInvalidateUnprovedCoverage(t *testing.T) {
	generation := time.Now().UTC()
	progress := &repairCDCSourceTestProgress{generation: generation}
	problem := errors.New("coverage invalidation failed")
	invalidations := 0
	guard := &repairCDCProgressGuard{
		RepairCDCProgressManager: progress,
		invalidate: func(_ context.Context, reason string) error {
			require.Contains(t, reason, "authoritative reconciliation required")
			invalidations++
			return problem
		},
	}
	require.NoError(t, guard.StartGeneration(context.Background(), generation))
	require.Zero(t, invalidations)
	require.ErrorIs(t, guard.StartGeneration(context.Background(), generation.Add(time.Minute)), problem)
	require.Equal(t, 1, invalidations)
	require.Equal(t, generation, progress.generation)
}

func TestRepairCDCSourceRetainedStreamPositionNotOldGeneration(t *testing.T) {
	generation := time.Now().Add(-24 * time.Hour)
	position := gocql.MinTimeUUID(time.Now().Add(-time.Minute))
	progress := &repairCDCSourceTestProgress{
		position: scyllacdc.Progress{LastProcessedRecordTime: position},
		retention: func(at time.Time) error {
			require.Equal(t, position.Time(), at)
			return nil
		},
	}
	guard := &repairCDCProgressGuard{
		RepairCDCProgressManager: progress, readStart: generation.Add(-time.Hour),
		positions: make(map[string]time.Time),
	}
	_, err := guard.GetProgress(context.Background(), generation, "table", scyllacdc.StreamID{1})
	require.NoError(t, err)
}

func TestRepairCDCSourceReaderFailuresAreVisibleAndCoverageInvalidationErrorsSurvive(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	logger := repairCDCLogger{cancel}
	logger.Printf("error while sending a query (will retry): %s", "unavailable")
	require.ErrorContains(t, context.Cause(ctx), "unavailable")
	first, second := errors.New("source failure"), errors.New("coverage store unavailable")
	sink := repairCDCSourceTestSink{invalidate: func(ctx context.Context, family, reason string) error {
		require.Equal(t, repairCDCFamily, family)
		require.Equal(t, first.Error(), reason)
		_, deadline := ctx.Deadline()
		require.True(t, deadline)
		return second
	}}
	err := repairCDCInvalidate(context.Background(), sink, first)
	require.ErrorIs(t, err, first)
	require.ErrorIs(t, err, second)
}

func TestRepairCDCSourceMetadataRequiresFullImagesAndPositiveTTL(t *testing.T) {
	encode := func(options map[string]string) []byte {
		var buffer bytes.Buffer
		require.NoError(t, binary.Write(&buffer, binary.LittleEndian, uint32(len(options))))
		for key, value := range options {
			for _, item := range []string{key, value} {
				require.NoError(t, binary.Write(&buffer, binary.LittleEndian, uint32(len(item))))
				buffer.WriteString(item)
			}
		}
		return buffer.Bytes()
	}
	for _, invalid := range []string{"", "enabled", "preimage", "postimage", "ttl", "overflow"} {
		t.Run(fmt.Sprintf("invalid_%s", invalid), func(t *testing.T) {
			options := map[string]string{"enabled": "true", "preimage": "full", "postimage": "true", "ttl": "1209600"}
			switch invalid {
			case "enabled", "postimage":
				options[invalid] = "false"
			case "preimage":
				options[invalid] = "true"
			case "ttl":
				options[invalid] = "0"
			case "overflow":
				options["ttl"] = "9223372036854775807"
			}
			retention, err := repairCDCRetention(encode(options))
			if invalid == "" {
				require.NoError(t, err)
				require.Equal(t, 14*24*time.Hour, retention)
			} else {
				require.Error(t, err)
			}
		})
	}
	_, err := repairCDCRetention(nil)
	require.Error(t, err)
	_, err = repairCDCRetention([]byte{255, 255, 255, 255})
	require.Error(t, err)
}

func TestRepairCDCSourceParallelEffectsUseSharedLimit(t *testing.T) {
	slots := make(chan struct{}, repairCDCConcurrency)
	var mu sync.Mutex
	active, maximum := 0, 0
	entered, release := make(chan struct{}, repairCDCConcurrency), make(chan struct{})
	sink := repairCDCSourceTestSink{apply: func(context.Context, RepairCDCChange) error {
		mu.Lock()
		active++
		if active > maximum {
			maximum = active
		}
		mu.Unlock()
		entered <- struct{}{}
		<-release
		mu.Lock()
		active--
		mu.Unlock()
		return nil
	}}
	var workers sync.WaitGroup
	results := make(chan error, repairCDCConcurrency+1)
	for i := 0; i <= repairCDCConcurrency; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			consumer := repairCDCConsumer{
				slots: slots, sink: sink, progress: &repairCDCSourceTestProgress{},
				reporter: repairCDCSourceTestReporter(func(context.Context, scyllacdc.Progress) error { return nil }),
			}
			results <- consumer.apply(context.Background(), gocql.MinTimeUUID(time.Now()), []RepairCDCChange{{}})
		}()
	}
	for i := 0; i < repairCDCConcurrency; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent effects did not start")
		}
	}
	close(release)
	workers.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	require.Equal(t, repairCDCConcurrency, maximum)
}

type repairCDCSourceColumnsRow struct {
	repairCDCSourceTestRow
}

func (r repairCDCSourceColumnsRow) GetRawMapData() map[string]interface{} { return r.values }

func TestRepairCDCSourceIgnoresOnlyBookkeepingToggles(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	uid, err := gocql.RandomUUID()
	require.NoError(t, err)
	namespace, bucket, yes := "shop", "b1", true
	delta := func(operation scyllacdc.OperationType, extra map[string]interface{}) repairCDCRow {
		values := map[string]interface{}{
			"namespace": &namespace, "creation_timestamp": &at, "uid": &uid,
			"cdc$time": uid, "cdc$operation": int8(operation), "cdc$deleted_namespace_bucket": (*bool)(nil),
			"namespace_bucket": (*string)(nil), "resource_version": (*string)(nil),
			"labels": map[string]string(nil), "finalizers": []string(nil), "cdc$deleted_elements_labels": map[string]struct{}(nil),
		}
		for name, value := range extra {
			values[name] = value
		}
		return repairCDCSourceColumnsRow{repairCDCSourceTestRow{operation, values}}
	}
	for _, test := range []struct {
		name   string
		rows   []repairCDCRow
		ignore bool
	}{
		{"restore", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{"namespace_bucket": &bucket})}, true},
		{"null", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{"cdc$deleted_namespace_bucket": &yes})}, true},
		{"all buckets", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{
			"namespace_bucket": &bucket, "global_bucket": &bucket, "parent_name_bucket": &bucket,
			"parent_uid_bucket": &bucket, "pending_bucket": (*string)(nil), "cdc$deleted_pending_bucket": &yes})}, true},
		{"reserve", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{
			"write_fence": &bucket, "mutation_intent": &bucket, "pending_bucket": &bucket})}, true},
		{"settle", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{
			"write_fence": &bucket, "cdc$deleted_mutation_intent": &yes, "cdc$deleted_pending_bucket": &yes})}, true},
		{"fence and status", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{
			"write_fence": &bucket, "status": &bucket})}, false},
		{"bucket and version", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{
			"namespace_bucket": &bucket, "resource_version": &bucket})}, false},
		{"other column nulled", []repairCDCRow{delta(scyllacdc.Update, map[string]interface{}{
			"cdc$deleted_status": &yes})}, false},
		{"insert", []repairCDCRow{delta(scyllacdc.Insert, map[string]interface{}{"namespace_bucket": &bucket})}, false},
		{"row delete", []repairCDCRow{delta(scyllacdc.RowDelete, nil)}, false},
		{"no changed column", []repairCDCRow{delta(scyllacdc.Update, nil)}, false},
		{"one non-bucket row", []repairCDCRow{
			delta(scyllacdc.Update, map[string]interface{}{"namespace_bucket": &bucket}),
			delta(scyllacdc.Update, map[string]interface{}{"resource_version": &bucket})}, false},
		{"columns unknown", []repairCDCRow{repairCDCSourceTestRow{scyllacdc.Update, map[string]interface{}{
			"namespace": namespace, "creation_timestamp": at, "uid": uid.String()}}}, false},
		{"no delta", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.ignore, repairCDCBookkeepingOnlyDelta(test.rows))
		})
	}
}
