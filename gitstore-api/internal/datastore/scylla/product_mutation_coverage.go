// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const productCoverageCASAttempts = 8
const productCoverageTurnCursor = int8(65)
const productCoverageReadConcurrency = 8
const productCoverageIntentScanLimit = 256

var errProductCoveragePending = errors.New("Product coverage has managed revisions to verify")

type productCoverageEvidence struct {
	generation gocql.UUID
	revision   int64
}

type productCoverageSnapshot [productNamespaceShardCount]productCoverageEvidence

type productNamespaceFenceSnapshot [productNamespaceShardCount]int64

func collectProductCoverageShards[T any](ctx context.Context, read func(context.Context, int) (T, error)) ([productNamespaceShardCount]T, error) {
	var snapshot [productNamespaceShardCount]T
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var workers sync.WaitGroup
	var failureMu sync.Mutex
	var firstErr error
	for range productCoverageReadConcurrency {
		workers.Go(func() {
			for shard := range jobs {
				value, err := read(workCtx, shard)
				if err != nil {
					failureMu.Lock()
					// Cancellation in one worker must not hide another worker's failure.
					if firstErr == nil || firstErr == errProductCoveragePending && err != errProductCoveragePending ||
						productDirtyRequestCanceled(firstErr) && !productDirtyRequestCanceled(err) {
						firstErr = err
					}
					failureMu.Unlock()
					if err != errProductCoveragePending {
						cancel()
						return
					}
					continue
				}
				snapshot[shard] = value
			}
		})
	}
send:
	for shard := range snapshot {
		select {
		case <-workCtx.Done():
			break send
		case jobs <- shard:
		}
	}
	close(jobs)
	workers.Wait()
	if firstErr != nil {
		return [productNamespaceShardCount]T{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return [productNamespaceShardCount]T{}, err
	}
	return snapshot, nil
}

func (before productNamespaceFenceSnapshot) checkUnchanged(after productNamespaceFenceSnapshot) error {
	if before != after {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) productNamespaceFenceSnapshot(ctx context.Context, namespaceUID gocql.UUID) (productNamespaceFenceSnapshot, error) {
	snapshot, err := collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (int64, error) {
		return s.requireActiveProductNamespaceShard(ctx, namespaceUID, int8(shard))
	})
	return productNamespaceFenceSnapshot(snapshot), err
}

func productCoverageEvidenceFromRow(generation *gocql.UUID, revision, verified *int64) (productCoverageEvidence, error) {
	if generation == nil || *generation == (gocql.UUID{}) || revision == nil ||
		*revision < 0 || verified == nil || *verified != *revision {
		return productCoverageEvidence{}, datastore.ErrProjectionNotReady
	}
	return productCoverageEvidence{generation: *generation, revision: *revision}, nil
}

func (before productCoverageSnapshot) checkUnchanged(after productCoverageSnapshot) error {
	if before != after {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func productCoverageTurn(cursor string, count int) (int, string, error) {
	if count < 1 || count > productNamespaceShardCount {
		return 0, "", datastore.ErrInvalidArgument
	}
	start := 0
	if cursor != "" {
		var err error
		start, err = strconv.Atoi(cursor)
		if err != nil || start < 0 || start >= productNamespaceShardCount || strconv.Itoa(start) != cursor {
			return 0, "", datastore.ErrRepairRequired
		}
	}
	return start, strconv.Itoa((start + count) % productNamespaceShardCount), nil
}

// AdvanceProductMutationCoverage performs a bounded shared round-robin turn.
// The durable cursor is reserved before work, so an interrupted turn is
// retried on the next revolution instead of being mistaken for coverage.
func (s *scyllaDatastore) AdvanceProductMutationCoverage(ctx context.Context, count int) error {
	return s.advanceProductMutationCoverage(ctx, count)
}

// Global dirty coverage is no longer produced. Namespace-local evidence is
// required before Product admission can be enabled.
func (s *scyllaDatastore) AdvanceProductMutationDirtyCoverage(_ context.Context, count int) error {
	_, _, err := productCoverageTurn("", count)
	return err
}

func (s *scyllaDatastore) advanceProductMutationCoverage(ctx context.Context, count int) error {
	for range productCoverageCASAttempts {
		cursor, revision, err := s.readProductMutationCursor(ctx, productCoverageTurnCursor)
		if err != nil {
			return err
		}
		start, next, err := productCoverageTurn(cursor, count)
		if err != nil {
			return err
		}
		applied, err := s.advanceProductMutationCursor(ctx, productCoverageTurnCursor, cursor, revision, next)
		if err != nil {
			return err
		}
		if !applied {
			continue
		}
		var failures []error
		for offset := 0; offset < count; offset++ {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(failures, err)...)
			}
			shard := int8((start + offset) % productNamespaceShardCount)
			err := s.verifyProductMutationCoverageShard(ctx, shard)
			if err != nil && !errors.Is(err, datastore.ErrProjectionNotReady) {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	return datastore.ErrConflict
}

// The empty operation ID is reserved for metadata in each intent partition.
// A generation prevents an old conditional writer from succeeding after a
// missing metadata row is recreated with revision zero.
func (s *scyllaDatastore) productCoverageRevision(ctx context.Context, shard int8) (gocql.UUID, int64, error) {
	if shard < 0 || int(shard) >= productNamespaceShardCount {
		return gocql.UUID{}, 0, datastore.ErrInvalidArgument
	}
	for range productCoverageCASAttempts {
		var generation *gocql.UUID
		var revision *int64
		err := s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision FROM "+productMutationIntentTable+
				" WHERE queue_shard=? AND operation_id=''", shard,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &revision)
		if errors.Is(err, gocql.ErrNotFound) {
			id, idErr := gocql.RandomUUID()
			if idErr != nil {
				return gocql.UUID{}, 0, idErr
			}
			_, insertErr := s.session.Query(
				"INSERT INTO "+productMutationIntentTable+
					" (queue_shard,operation_id,coverage_generation,coverage_revision) VALUES (?,'',?,0) IF NOT EXISTS", nil,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(shard, id).ExecCASRelease()
			if insertErr != nil {
				return gocql.UUID{}, 0, insertErr
			}
			continue
		}
		if err != nil {
			return gocql.UUID{}, 0, err
		}
		if generation == nil || *generation == (gocql.UUID{}) || revision == nil || *revision < 0 {
			return gocql.UUID{}, 0, datastore.ErrRepairRequired
		}
		return *generation, *revision, nil
	}
	return gocql.UUID{}, 0, datastore.ErrConflict
}

func productDirtyCoverageState(generation *gocql.UUID, revision *int64, enabled *bool, retired *int64) (bool, error) {
	if generation == nil || *generation == (gocql.UUID{}) || revision == nil || *revision < 0 ||
		(enabled == nil || !*enabled) && retired != nil ||
		enabled != nil && *enabled && (retired == nil || *retired < 0 || *retired > *revision) ||
		*revision == math.MaxInt64 {
		return false, datastore.ErrRepairRequired
	}
	return enabled != nil && *enabled, nil
}

// insertProductMutationIntentCovered invalidates prior evidence atomically
// with intent insertion, before any mutation side effect can be attempted.
func (s *scyllaDatastore) insertProductMutationIntentCovered(ctx context.Context, intent productMutationIntent) (bool, error) {
	id, err := gocql.ParseUUID(intent.OperationID)
	if err != nil || id == (gocql.UUID{}) || id.String() != intent.OperationID ||
		intent.QueueShard < 0 || int(intent.QueueShard) >= productNamespaceShardCount {
		return false, datastore.ErrInvalidArgument
	}
	for range productCoverageCASAttempts {
		var generation *gocql.UUID
		var revision *int64
		var enabled *bool
		var retired *int64
		var gate productLifecycleShardGate
		err := s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision,"+
				"lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
				productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", intent.QueueShard,
		).WithContext(ctx).Consistency(gocql.Serial).
			Scan(&generation, &revision, &enabled, &retired, &gate.Generation, &gate.Epoch, &gate.Operation)
		if errors.Is(err, gocql.ErrNotFound) {
			if _, _, err := s.productCoverageRevision(ctx, intent.QueueShard); err != nil {
				return false, err
			}
			continue
		}
		if err != nil {
			return false, err
		}
		_, err = productDirtyCoverageState(generation, revision, enabled, retired)
		if err != nil {
			return false, err
		}
		if intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
			intent.QueueShard != productNamespaceShard(intent.ProductUID.String()) ||
			intent.ProductShard != intent.QueueShard {
			return false, datastore.ErrRepairRequired
		}
		if err := productLifecycleShardGateAdmission(ctx, gate, intent.NamespaceUID, s.readProductNamespaceLifecycleGateOwner); err != nil {
			return false, err
		}
		namespaceCoverage, err := s.ensureProductNamespaceMutationCoverageRow(ctx, intent.QueueShard, intent.NamespaceUID)
		if err != nil {
			return false, err
		}
		namespaceCoverageStatement, namespaceCoverageArgs, err := productNamespaceMutationCoverageUpdateStatement(
			intent.QueueShard, intent.NamespaceUID, namespaceCoverage)
		if err != nil {
			return false, err
		}
		markerStatement, markerArgs, err := productNamespaceMutationMarkerInsertStatement(intent)
		if err != nil {
			return false, err
		}
		batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.SetConsistency(gocql.Quorum)
		batch.SerialConsistency(gocql.Serial)
		batch.Query("UPDATE "+productMutationIntentTable+
			" SET coverage_revision=? WHERE queue_shard=? AND operation_id='' "+
			"IF coverage_generation=? AND coverage_revision=? AND dirty_enabled=? AND dirty_retired_revision=? "+
			"AND lifecycle_gate_generation=? AND lifecycle_gate_epoch=? AND lifecycle_gate_operation=?",
			*revision+1, intent.QueueShard, *generation, *revision, enabled, retired,
			gate.Generation, gate.Epoch, gate.Operation)
		batch.Query(namespaceCoverageStatement, namespaceCoverageArgs...)
		batch.Query("INSERT INTO "+productMutationIntentTable+
			" (queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
			"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,phase,"+
			"attempt,next_attempt_at,lease_epoch,last_error_class,intent_payload,coverage_generation,coverage_revision) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?, ?,0,?,0,'',?,?,?) IF NOT EXISTS",
			intent.QueueShard, intent.OperationID, intent.NamespaceUID, intent.ProductShard, intent.ProductUID,
			intent.CreationTimestamp, intent.Operation, intent.ExpectedResourceVersion, intent.TargetResourceVersion,
			intent.NameClaimGeneration, intent.UIDClaimGeneration, intent.Phase, intent.NextAttemptAt, intent.Payload,
			*generation, *revision+1)
		batch.Query(markerStatement, markerArgs...)
		if err := s.mutations.injector.Inject("product-intent-coverage-insert", failureBefore); err != nil {
			return false, err
		}
		applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil || applied {
			return applied, err
		}
	}
	return false, nil
}

type productCoverageIntentEvidence struct {
	operation    string
	kind         *string
	namespace    *gocql.UUID
	product      *gocql.UUID
	shard        int8
	productShard *int8
	created      *time.Time
	generation   *gocql.UUID
	revision     *int64
}

var errProductCoverageIntentRetired = errors.New("Product coverage intent retired")

func productCoverageIntentsTracked(
	ctx context.Context, entries []productCoverageIntentEvidence, before productCoverageEvidence,
	verified *int64, dirty bool, retired *int64,
	read func(context.Context, productCoverageIntentEvidence) (productDirtyRecord, string, error),
) (bool, error) {
	if len(entries) > productCoverageIntentScanLimit || !dirty || retired == nil || *retired < 0 {
		return false, nil
	}
	for _, entry := range entries {
		if entry.namespace == nil || *entry.namespace == (gocql.UUID{}) ||
			entry.productShard == nil || *entry.productShard != entry.shard || entry.kind == nil ||
			entry.generation == nil || *entry.generation != before.generation ||
			entry.revision == nil || *entry.revision <= *retired || *entry.revision > before.revision ||
			verified != nil && *verified >= 0 && *entry.revision <= *verified {
			return false, nil
		}
		namespace, operation, blocker, keyErr := parseProductNamespaceCoverageBlockerKey(entry.operation)
		if keyErr != nil {
			return false, nil
		}
		if blocker {
			if namespace != *entry.namespace || *entry.kind != "namespace-lifecycle" ||
				entry.product != nil || entry.created != nil {
				return false, nil
			}
		} else {
			id, err := gocql.ParseUUID(entry.operation)
			if err != nil || id == (gocql.UUID{}) || id.String() != entry.operation ||
				entry.product == nil || *entry.product == (gocql.UUID{}) ||
				entry.created == nil || entry.created.IsZero() {
				return false, nil
			}
		}
		record, payload, err := read(ctx, entry)
		if errors.Is(err, errProductCoverageIntentRetired) {
			continue
		}
		if errors.Is(err, gocql.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var expected productDirtyRecord
		if blocker {
			expected = productDirtyRecord{NamespaceUID: namespace.String(), OperationID: operation,
				Kind: productDirtyNamespaceLifecycle}
		} else {
			expected, err = productDirtyRecordFromIntent(productMutationIntent{
				QueueShard: entry.shard, ProductShard: *entry.productShard, OperationID: entry.operation,
				Operation: *entry.kind, NamespaceUID: *entry.namespace, ProductUID: *entry.product,
				CreationTimestamp: *entry.created, Payload: payload,
			})
		}
		if err != nil {
			return false, nil
		}
		want, wantErr := encodeProductDirtyRecord(expected)
		got, gotErr := encodeProductDirtyRecord(record)
		if wantErr != nil || gotErr != nil || string(want) != string(got) {
			return false, nil
		}
	}
	return true, nil
}

func (s *scyllaDatastore) productCoverageIntents(
	ctx context.Context, shard int8,
) ([]productCoverageIntentEvidence, error) {
	iter := s.session.Session.Query(
		"SELECT operation_id,operation,namespace_uid,product_uid,product_shard,creation_timestamp,"+
			"coverage_generation,coverage_revision FROM "+
			productMutationIntentTable+" WHERE queue_shard=? AND operation_id > '' AND operation_id < '~' LIMIT ?",
		shard, productCoverageIntentScanLimit+1,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(productCoverageIntentScanLimit + 1).Iter()
	var entries []productCoverageIntentEvidence
	for {
		entry := productCoverageIntentEvidence{shard: shard}
		if !iter.Scan(&entry.operation, &entry.kind, &entry.namespace, &entry.product, &entry.productShard,
			&entry.created, &entry.generation, &entry.revision) {
			break
		}
		entries = append(entries, entry)
	}
	return entries, iter.Close()
}

func (s *scyllaDatastore) productCoverageDirtyRecord(
	ctx context.Context, shard int8, entry productCoverageIntentEvidence,
) (productDirtyRecord, string, error) {
	var generation *gocql.UUID
	var revision *int64
	var intentPayload *string
	err := s.session.Session.Query("SELECT coverage_generation,coverage_revision,intent_payload FROM "+productMutationIntentTable+
		" WHERE queue_shard=? AND operation_id=?", shard, entry.operation).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&generation, &revision, &intentPayload)
	if errors.Is(err, gocql.ErrNotFound) {
		return productDirtyRecord{}, "", errProductCoverageIntentRetired
	}
	if err != nil {
		return productDirtyRecord{}, "", err
	}
	if generation == nil || *generation != *entry.generation || revision == nil ||
		*revision != *entry.revision {
		return productDirtyRecord{}, "", datastore.ErrRepairRequired
	}
	payload := ""
	if intentPayload != nil {
		payload = *intentPayload
	}
	key, err := productDirtyLogKey(*entry.generation, *entry.revision)
	if err != nil {
		return productDirtyRecord{}, "", err
	}
	var logPayload string
	err = s.session.Session.Query("SELECT intent_payload FROM "+productMutationIntentTable+
		" WHERE queue_shard=? AND operation_id=?", shard, key).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&logPayload)
	if errors.Is(err, gocql.ErrNotFound) {
		var operation string
		checkErr := s.session.Session.Query("SELECT operation_id FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id=?", shard, entry.operation).
			WithContext(ctx).Consistency(gocql.Quorum).Scan(&operation)
		if errors.Is(checkErr, gocql.ErrNotFound) {
			return productDirtyRecord{}, "", errProductCoverageIntentRetired
		}
		if checkErr != nil {
			return productDirtyRecord{}, "", checkErr
		}
	}
	if err != nil {
		return productDirtyRecord{}, "", err
	}
	record, err := decodeProductDirtyRecord([]byte(logPayload))
	if err != nil {
		return productDirtyRecord{}, "", err
	}
	return record, payload, nil
}

func startProductCoverageWithdrawal(
	ctx context.Context, before productCoverageEvidence,
	mark func(context.Context, int64, int64) (bool, error),
	finish func(context.Context, int64, int64) error,
) error {
	if before.generation == (gocql.UUID{}) || before.revision < 0 || before.revision >= math.MaxInt64-1 {
		return datastore.ErrRepairRequired
	}
	next := before.revision + 1
	marker := -next
	applied, err := mark(ctx, next, marker)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrProjectionNotReady
	}
	return finish(ctx, next, marker)
}

// A negative verified revision is a durable withdrawal marker. Its absolute
// value is the revision allocated when it was published, preventing an old
// helper from clearing a later withdrawal after an ABA race.
func finishProductCoverageWithdrawal(
	ctx context.Context, marker int64,
	invalidate func(context.Context) error,
	clear func(context.Context, int64) (bool, error),
) error {
	if marker >= 0 {
		return datastore.ErrRepairRequired
	}
	if err := invalidate(ctx); err != nil {
		return err
	}
	_, err := clear(ctx, marker)
	if err != nil {
		return err
	}
	return datastore.ErrProjectionNotReady
}

func (s *scyllaDatastore) finishProductCoverageWithdrawal(
	ctx context.Context, shard int8, generation gocql.UUID, revision, marker int64,
) error {
	if marker >= 0 || marker == math.MinInt64 || -marker > revision {
		return datastore.ErrRepairRequired
	}
	return finishProductCoverageWithdrawal(ctx, marker,
		func(ctx context.Context) error {
			return invalidateProductDirtyRound(ctx, scyllaProductDirtyRoundStore{store: s})
		},
		func(ctx context.Context, marker int64) (bool, error) {
			return s.session.Query("UPDATE "+productMutationIntentTable+
				" SET coverage_verified_revision=null WHERE queue_shard=? AND operation_id='' "+
				"IF coverage_generation=? AND coverage_verified_revision=?", nil).
				WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(shard, generation, marker).ExecCASRelease()
		})
}

// verifyProductMutationCoverageShard proves the partition contains no
// intents, including leased or deferred work. The conditional proof is
// invalidated by every concurrently inserted intent.
func (s *scyllaDatastore) verifyProductMutationCoverageShard(ctx context.Context, shard int8) error {
	_, _, err := s.productCoverageRevision(ctx, shard)
	if err != nil {
		return err
	}
	var generation *gocql.UUID
	var revision, verified *int64
	var enabled *bool
	var retired *int64
	var gate productLifecycleShardGate
	err = s.session.Session.Query(
		"SELECT coverage_generation,coverage_revision,coverage_verified_revision,dirty_enabled,dirty_retired_revision,"+
			"lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
			productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", shard,
	).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&generation, &revision, &verified, &enabled, &retired, &gate.Generation, &gate.Epoch, &gate.Operation)
	if err != nil {
		return err
	}
	if generation == nil || *generation == (gocql.UUID{}) || revision == nil || *revision < 0 {
		return datastore.ErrRepairRequired
	}
	if verified != nil && *verified < 0 {
		return s.finishProductCoverageWithdrawal(ctx, shard, *generation, *revision, *verified)
	}
	if err := productLifecycleShardGateIdle(gate); err != nil {
		if errors.Is(err, datastore.ErrProjectionNotReady) {
			_, withdrawErr := s.session.Query("UPDATE "+productMutationIntentTable+
				" SET coverage_verified_revision=null WHERE queue_shard=? AND operation_id='' "+
				"IF coverage_generation=? AND coverage_revision=? AND lifecycle_gate_generation=? "+
				"AND lifecycle_gate_epoch=? AND lifecycle_gate_operation=?", nil).
				WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(shard, *generation, *revision, gate.Generation, gate.Epoch, gate.Operation).ExecCASRelease()
			if withdrawErr != nil {
				return withdrawErr
			}
		}
		return err
	}
	if err := s.mutations.injector.Inject("verify-product-coverage-intent", failureBefore); err != nil {
		return err
	}
	entries, err := s.productCoverageIntents(ctx, shard)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("verify-product-coverage-after-scan", failureBefore); err != nil {
		return err
	}
	if len(entries) != 0 {
		tracked, err := productCoverageIntentsTracked(ctx, entries,
			productCoverageEvidence{generation: *generation, revision: *revision}, verified,
			enabled != nil && *enabled, retired,
			func(ctx context.Context, entry productCoverageIntentEvidence) (productDirtyRecord, string, error) {
				return s.productCoverageDirtyRecord(ctx, shard, entry)
			})
		if err != nil {
			return err
		}
		if tracked {
			return datastore.ErrProjectionNotReady
		}
		if s.productAlphaEnabled {
			return startProductCoverageWithdrawal(ctx,
				productCoverageEvidence{generation: *generation, revision: *revision},
				func(ctx context.Context, next, marker int64) (bool, error) {
					return s.session.Query("UPDATE "+productMutationIntentTable+
						" SET coverage_revision=?,coverage_verified_revision=? WHERE queue_shard=? AND operation_id='' "+
						"IF coverage_generation=? AND coverage_revision=? AND coverage_verified_revision=?", nil).
						WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
						Bind(next, marker, shard, *generation, *revision, verified).ExecCASRelease()
				},
				func(ctx context.Context, next, marker int64) error {
					return s.finishProductCoverageWithdrawal(ctx, shard, *generation, next, marker)
				})
		}
		_, withdrawErr := s.session.Query(
			"UPDATE "+productMutationIntentTable+
				" SET coverage_verified_revision=null WHERE queue_shard=? AND operation_id='' "+
				"IF coverage_generation=? AND coverage_revision=?", nil,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(shard, *generation, *revision).ExecCASRelease()
		if withdrawErr != nil {
			return withdrawErr
		}
		return datastore.ErrProjectionNotReady
	}
	applied, err := s.session.Query(
		"UPDATE "+productMutationIntentTable+
			" SET coverage_verified_revision=? WHERE queue_shard=? AND operation_id='' "+
			"IF coverage_generation=? AND coverage_revision=? AND lifecycle_gate_generation=? "+
			"AND lifecycle_gate_epoch=? AND lifecycle_gate_operation=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(*revision, shard, *generation, *revision, gate.Generation, gate.Epoch, gate.Operation).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) readProductCoverageSnapshot(ctx context.Context) (productCoverageSnapshot, error) {
	snapshot, err := collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (productCoverageEvidence, error) {
		var generation *gocql.UUID
		var revision, verified *int64
		var gate productLifecycleShardGate
		err := s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,coverage_verified_revision,"+
				"lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+productMutationIntentTable+
				" WHERE queue_shard=? AND operation_id=''", int8(shard),
		).WithContext(ctx).Consistency(gocql.Serial).
			Scan(&generation, &revision, &verified, &gate.Generation, &gate.Epoch, &gate.Operation)
		if err != nil {
			return productCoverageEvidence{}, fmt.Errorf("%w: read Product recovery coverage: %v", datastore.ErrProjectionNotReady, err)
		}
		if err := productLifecycleShardGateIdle(gate); err != nil {
			return productCoverageEvidence{}, err
		}
		return productCoverageEvidenceFromRow(generation, revision, verified)
	})
	return productCoverageSnapshot(snapshot), err
}

func (s *scyllaDatastore) productListingCoverageSnapshot(_ context.Context) (productCoverageSnapshot, error) {
	return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
}

// New operations require current evidence. Continuations of a published
// intent instead use their intent and sink fences: publishing the intent
// itself advances coverage and invalidates the previously read certificate.
func (s *scyllaDatastore) requireProductDirtyAdmission(ctx context.Context) error {
	_, err := s.productListingCoverageSnapshot(ctx)
	return err
}
