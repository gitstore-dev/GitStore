// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const (
	productNamespaceMutationMarkerPrefix   = "~namespace-mutation/"
	productNamespaceMutationCoveragePrefix = "~namespace-coverage/"
	productNamespaceMutationMarkerPhase    = "PENDING"
)

type productNamespaceMutationCoverageEvidence struct {
	generation gocql.UUID
	revision   int64
}

type productMutationIntentMarkerPairStatus uint8

const (
	productMutationIntentMarkerPairAbsent productMutationIntentMarkerPairStatus = iota
	productMutationIntentMarkerPairIntentOnly
	productMutationIntentMarkerPairComplete
)

func productNamespaceMutationMarkerRecoveryDecision(
	status productMutationIntentMarkerPairStatus,
) (recover, backfill bool, err error) {
	switch status {
	case productMutationIntentMarkerPairAbsent:
		return false, false, nil
	case productMutationIntentMarkerPairIntentOnly:
		return true, true, nil
	case productMutationIntentMarkerPairComplete:
		return true, false, nil
	default:
		return false, false, datastore.ErrRepairRequired
	}
}

func productNamespaceMutationCoverageKey(namespaceUID gocql.UUID) (string, error) {
	if namespaceUID == (gocql.UUID{}) {
		return "", datastore.ErrInvalidArgument
	}
	return productNamespaceMutationCoveragePrefix + namespaceUID.String(), nil
}

func productNamespaceMutationMarkerKey(namespaceUID gocql.UUID, operationID string) (string, error) {
	operation, err := gocql.ParseUUID(operationID)
	if namespaceUID == (gocql.UUID{}) || err != nil || operation == (gocql.UUID{}) || operation.String() != operationID {
		return "", datastore.ErrInvalidArgument
	}
	return productNamespaceMutationMarkerPrefix + namespaceUID.String() + "/" + operationID, nil
}

func parseProductNamespaceMutationMarkerKey(key string) (gocql.UUID, string, error) {
	if !strings.HasPrefix(key, productNamespaceMutationMarkerPrefix) {
		return gocql.UUID{}, "", datastore.ErrRepairRequired
	}
	parts := strings.Split(strings.TrimPrefix(key, productNamespaceMutationMarkerPrefix), "/")
	if len(parts) != 2 {
		return gocql.UUID{}, "", datastore.ErrRepairRequired
	}
	namespace, err := gocql.ParseUUID(parts[0])
	if err != nil || namespace == (gocql.UUID{}) || namespace.String() != parts[0] {
		return gocql.UUID{}, "", datastore.ErrRepairRequired
	}
	operation, err := gocql.ParseUUID(parts[1])
	if err != nil || operation == (gocql.UUID{}) || operation.String() != parts[1] {
		return gocql.UUID{}, "", datastore.ErrRepairRequired
	}
	return namespace, parts[1], nil
}

func validateProductNamespaceMutationMarker(marker, intent productMutationIntent) error {
	namespace, operationID, err := parseProductNamespaceMutationMarkerKey(marker.OperationID)
	if err != nil || marker.QueueShard != intent.QueueShard || marker.NamespaceUID != namespace ||
		namespace != intent.NamespaceUID || operationID != intent.OperationID ||
		marker.ProductShard != intent.ProductShard || marker.ProductUID != intent.ProductUID ||
		!scyllaTimestampEqual(marker.CreationTimestamp, intent.CreationTimestamp) ||
		marker.Operation != "namespace-mutation-marker" || marker.Phase != productNamespaceMutationMarkerPhase ||
		marker.NameClaimGeneration != intent.NameClaimGeneration || marker.UIDClaimGeneration != intent.UIDClaimGeneration ||
		marker.ExpectedResourceVersion != intent.ExpectedResourceVersion ||
		marker.TargetResourceVersion != intent.TargetResourceVersion {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) ensureProductNamespaceMutationCoverageRow(
	ctx context.Context, shard int8, namespaceUID gocql.UUID,
) (productNamespaceMutationCoverageEvidence, error) {
	if shard < 0 || int(shard) >= productNamespaceShardCount || namespaceUID == (gocql.UUID{}) {
		return productNamespaceMutationCoverageEvidence{}, datastore.ErrInvalidArgument
	}
	key, err := productNamespaceMutationCoverageKey(namespaceUID)
	if err != nil {
		return productNamespaceMutationCoverageEvidence{}, err
	}
	for range productCoverageCASAttempts {
		var rowNamespace *gocql.UUID
		var generation *gocql.UUID
		var revision *int64
		err := s.session.Session.Query(
			"SELECT namespace_uid,coverage_generation,coverage_revision FROM "+productMutationIntentTable+
				" WHERE queue_shard=? AND operation_id=?", shard, key,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&rowNamespace, &generation, &revision)
		if errors.Is(err, gocql.ErrNotFound) {
			id, idErr := gocql.RandomUUID()
			if idErr != nil {
				return productNamespaceMutationCoverageEvidence{}, idErr
			}
			_, insertErr := s.session.Query(
				"INSERT INTO "+productMutationIntentTable+
					" (queue_shard,operation_id,namespace_uid,coverage_generation,coverage_revision) VALUES (?,?,?,?,0) IF NOT EXISTS",
				nil,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(shard, key, namespaceUID, id).ExecCASRelease()
			if insertErr != nil {
				return productNamespaceMutationCoverageEvidence{}, insertErr
			}
			continue
		}
		if err != nil {
			return productNamespaceMutationCoverageEvidence{}, err
		}
		if rowNamespace == nil || *rowNamespace != namespaceUID || generation == nil ||
			*generation == (gocql.UUID{}) || revision == nil || *revision < 0 {
			return productNamespaceMutationCoverageEvidence{}, datastore.ErrRepairRequired
		}
		return productNamespaceMutationCoverageEvidence{generation: *generation, revision: *revision}, nil
	}
	return productNamespaceMutationCoverageEvidence{}, datastore.ErrConflict
}

func (s *scyllaDatastore) ensureProductNamespaceMutationMarker(
	ctx context.Context, intent productMutationIntent,
) (bool, error) {
	key, err := productNamespaceMutationMarkerKey(intent.NamespaceUID, intent.OperationID)
	if err != nil || intent.QueueShard < 0 || int(intent.QueueShard) >= productNamespaceShardCount {
		return false, datastore.ErrRepairRequired
	}
	if intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.QueueShard != productNamespaceShard(intent.ProductUID.String()) ||
		intent.ProductShard != intent.QueueShard {
		return false, datastore.ErrRepairRequired
	}
	for range productCoverageCASAttempts {
		status, current, err := s.readProductMutationIntentMarkerPairStatus(ctx, intent, key)
		if err != nil {
			return false, err
		}
		recover, backfill, err := productNamespaceMutationMarkerRecoveryDecision(status)
		if err != nil || !recover || !backfill {
			return recover, err
		}
		intent = current
		evidence, err := s.ensureProductNamespaceMutationCoverageRow(ctx, intent.QueueShard, intent.NamespaceUID)
		if err != nil {
			return false, err
		}
		coverageStatement, coverageArgs, err := productNamespaceMutationCoverageUpdateStatement(
			intent.QueueShard, intent.NamespaceUID, evidence)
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
		batch.Query(coverageStatement, coverageArgs...)
		// Backfill an already-published intent only if the exact operation is
		// still present in the same partition. This prevents a concurrent
		// terminal worker from deleting the intent and then being followed by
		// an orphan marker.
		batch.Query("UPDATE "+productMutationIntentTable+" SET attempt=? "+
			"WHERE queue_shard=? AND operation_id=? IF namespace_uid=? AND product_shard=? AND product_uid=? "+
			"AND creation_timestamp=? AND operation=? AND phase=? AND attempt=? "+
			"AND expected_resource_version=? AND target_resource_version=? "+
			"AND name_claim_generation=? AND uid_claim_generation=?",
			intent.Attempt, intent.QueueShard, intent.OperationID, intent.NamespaceUID, intent.ProductShard,
			intent.ProductUID, intent.CreationTimestamp, intent.Operation, intent.Phase, intent.Attempt,
			intent.ExpectedResourceVersion, intent.TargetResourceVersion, intent.NameClaimGeneration,
			intent.UIDClaimGeneration)
		batch.Query(markerStatement, markerArgs...)
		applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil {
			return false, err
		}
		if applied {
			return true, nil
		}
		status, current, err = s.readProductMutationIntentMarkerPairStatus(ctx, intent, key)
		if err != nil {
			return false, err
		}
		recover, backfill, err = productNamespaceMutationMarkerRecoveryDecision(status)
		if err != nil || !recover || !backfill {
			return recover, err
		}
		intent = current
	}
	return false, datastore.ErrConflict
}

// CheckProductNamespaceMutationCoverage remains fail-closed until existing
// intents have a complete backfill barrier and namespace-scoped drift is
// certified. Marker absence alone is not coverage evidence.
func (s *scyllaDatastore) CheckProductNamespaceMutationCoverage(_ context.Context, namespaceUID gocql.UUID) error {
	if namespaceUID == (gocql.UUID{}) {
		return datastore.ErrInvalidArgument
	}
	return datastore.ErrProjectionNotReady
}

type productRegistryNamespaceListingSnapshot struct {
	registry                        productRegistryFence
	importRevision, barrierRevision int64
	namespaceBirth                  int64
	fences                          productNamespaceFenceSnapshot
	mutations                       [productNamespaceShardCount]productNamespaceMutationCoverageEvidence
}

func (before productRegistryNamespaceListingSnapshot) checkUnchanged(after productRegistryNamespaceListingSnapshot) error {
	if before != after {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func productRegistryListingBaseline(importEntry, barrierEntry productRegistryEntry) error {
	var progress productRegistryImportProgress
	var barrier productRegistrySourceBarrier
	if importEntry.Key != productRegistryImportKey || importEntry.Version < 1 || importEntry.Tombstone ||
		json.Unmarshal(importEntry.Payload, &progress) != nil || validateProductRegistryImportProgress(progress) != nil ||
		progress.Phase != productRegistryImportComplete ||
		barrierEntry.Key != productRegistrySourceBarrierKey || barrierEntry.Version < 1 || barrierEntry.Tombstone ||
		json.Unmarshal(barrierEntry.Payload, &barrier) != nil || validateProductRegistrySourceBarrier(barrier) != nil ||
		!barrier.Acquired || barrier.Grant == nil ||
		barrier.Staged != productNamespaceShardCount || barrier.Drained != productNamespaceShardCount ||
		barrier.Verified != productNamespaceShardCount ||
		(barrier.Cleanup && barrier.Closed != productRegistryCleanupVerified) {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func productRegistryListingCatalogReady(catalog namespaceCatalogFence) error {
	if catalog.Pending != 0 && catalog.OwnerOperation != nil &&
		strings.HasPrefix(*catalog.OwnerOperation, namespaceRetirementPrefix) {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func productRegistryListingNamespaceBirth(parent *datastore.Namespace, name string, uid gocql.UUID) (int64, error) {
	if parent == nil || parent.UID != uid.String() || parent.Name != name ||
		parent.DeletionTimestamp != nil {
		return 0, datastore.ErrProjectionNotReady
	}
	return parent.CreationTimestamp.UnixMilli(), nil
}

// ACTIVE retains the completed import/source-barrier baseline. Current writers
// publish namespace markers before side effects; local revisions detect a
// publish-and-retire race across the page without consulting global dirty state.
func (s *scyllaDatastore) productRegistryNamespaceListingSnapshot(
	ctx context.Context, namespace string, namespaceUID gocql.UUID,
) (productRegistryNamespaceListingSnapshot, error) {
	var snapshot productRegistryNamespaceListingSnapshot
	if namespace == "" || namespaceUID == (gocql.UUID{}) {
		return snapshot, datastore.ErrInvalidArgument
	}
	fence, err := s.readProductRegistryFence(ctx)
	if err != nil || fence.Phase != productRegistryActive {
		return snapshot, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	snapshot.registry = fence
	importEntry, err := s.readProductRegistryEntry(ctx, productRegistryImportKey)
	if err != nil {
		return snapshot, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	barrierEntry, err := s.readProductRegistryEntry(ctx, productRegistrySourceBarrierKey)
	if err != nil {
		return snapshot, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	if err := productRegistryListingBaseline(importEntry, barrierEntry); err != nil {
		return snapshot, err
	}
	var barrier productRegistrySourceBarrier
	if err := json.Unmarshal(barrierEntry.Payload, &barrier); err != nil {
		return snapshot, datastore.ErrRepairRequired
	}
	if barrier.Cleanup {
		if err := (scyllaProductRegistryCleanupStore{store: s}).confirmReleased(ctx, *barrier.Grant); err != nil {
			return snapshot, err
		}
	}
	snapshot.importRevision, snapshot.barrierRevision = importEntry.Version, barrierEntry.Version
	current, err := s.getNamespaceUIDByName(ctx, namespace)
	if err != nil {
		return snapshot, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	parent, err := s.GetNamespace(ctx, namespaceUID.String())
	if err != nil || current != namespaceUID {
		return snapshot, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	snapshot.namespaceBirth, err = productRegistryListingNamespaceBirth(parent, namespace, namespaceUID)
	if err != nil {
		return snapshot, err
	}
	catalog, err := s.loadNamespaceCatalogFence(ctx, namespaceUID)
	if err != nil {
		return snapshot, err
	}
	if err := productRegistryListingCatalogReady(catalog); err != nil {
		return snapshot, err
	}
	snapshot.fences, err = s.productNamespaceFenceSnapshot(ctx, namespaceUID)
	if err != nil {
		return snapshot, err
	}
	snapshot.mutations, err = collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (productNamespaceMutationCoverageEvidence, error) {
		evidence, err := s.ensureProductNamespaceMutationCoverageRow(ctx, int8(shard), namespaceUID)
		if err != nil {
			return evidence, err
		}
		for _, prefix := range []string{productNamespaceMutationMarkerPrefix, productNamespaceCoveragePrefix} {
			lower := prefix + namespaceUID.String() + "/"
			var operation string
			err := s.session.Session.Query("SELECT operation_id FROM "+productMutationIntentTable+
				" WHERE queue_shard=? AND operation_id>? AND operation_id<? LIMIT 1",
				int8(shard), lower, lower+"~").WithContext(ctx).Consistency(gocql.Serial).Scan(&operation)
			if err == nil {
				return evidence, datastore.ErrProjectionNotReady
			}
			if !errors.Is(err, gocql.ErrNotFound) {
				return evidence, err
			}
		}
		return evidence, nil
	})
	return snapshot, err
}

func (s *scyllaDatastore) deleteProductMutationIntentWithNamespaceMarker(
	ctx context.Context, intent productMutationIntent, condition string, conditionArgs ...any,
) (bool, error) {
	if intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.QueueShard != productNamespaceShard(intent.ProductUID.String()) ||
		condition == "" || !strings.HasPrefix(condition, "IF ") {
		return false, datastore.ErrRepairRequired
	}
	markerKey, err := productNamespaceMutationMarkerKey(intent.NamespaceUID, intent.OperationID)
	if err != nil {
		return false, datastore.ErrRepairRequired
	}
	coverageKey, err := productNamespaceMutationCoverageKey(intent.NamespaceUID)
	if err != nil {
		return false, err
	}
	for range productCoverageCASAttempts {
		present, err := s.productMutationIntentMarkerPairPresent(ctx, intent, markerKey)
		if err != nil {
			return false, err
		}
		if !present {
			return true, nil
		}
		evidence, err := s.ensureProductNamespaceMutationCoverageRow(ctx, intent.QueueShard, intent.NamespaceUID)
		if err != nil {
			return false, err
		}
		if evidence.revision == math.MaxInt64 {
			return false, datastore.ErrRepairRequired
		}
		batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.SetConsistency(gocql.Quorum)
		batch.SerialConsistency(gocql.Serial)
		batch.Query("UPDATE "+productMutationIntentTable+
			" SET coverage_revision=? WHERE queue_shard=? AND operation_id=? "+
			"IF namespace_uid=? AND coverage_generation=? AND coverage_revision=?",
			evidence.revision+1, intent.QueueShard, coverageKey, intent.NamespaceUID,
			evidence.generation, evidence.revision)
		args := append([]any{intent.QueueShard, intent.OperationID}, conditionArgs...)
		batch.Query("DELETE FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id=? "+condition, args...)
		batch.Query("DELETE FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id=? "+
			"IF namespace_uid=? AND product_shard=? AND product_uid=? AND creation_timestamp=? "+
			"AND name_claim_generation=? AND uid_claim_generation=? AND expected_resource_version=? "+
			"AND target_resource_version=? AND operation='namespace-mutation-marker' AND phase=?",
			intent.QueueShard, markerKey, intent.NamespaceUID, intent.ProductShard, intent.ProductUID,
			intent.CreationTimestamp, intent.NameClaimGeneration, intent.UIDClaimGeneration,
			intent.ExpectedResourceVersion, intent.TargetResourceVersion, productNamespaceMutationMarkerPhase)
		applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil || applied {
			return applied, err
		}
	}
	return false, datastore.ErrConflict
}

func (s *scyllaDatastore) productMutationIntentMarkerPairPresent(
	ctx context.Context, expected productMutationIntent, markerKey string,
) (bool, error) {
	status, _, err := s.readProductMutationIntentMarkerPairStatus(ctx, expected, markerKey)
	if err != nil {
		return false, err
	}
	return productMutationIntentMarkerPairPresentFromStatus(status)
}

func (s *scyllaDatastore) readProductMutationIntentMarkerPairStatus(
	ctx context.Context, expected productMutationIntent, markerKey string,
) (productMutationIntentMarkerPairStatus, productMutationIntent, error) {
	expectedMarkerKey, err := productNamespaceMutationMarkerKey(expected.NamespaceUID, expected.OperationID)
	if err != nil || markerKey != expectedMarkerKey {
		return productMutationIntentMarkerPairAbsent, productMutationIntent{}, datastore.ErrRepairRequired
	}
	var rows []productMutationIntent
	iter := s.session.Session.Query(
		"SELECT queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
			"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,phase,attempt,intent_payload FROM "+
			productMutationIntentTable+" WHERE queue_shard=? AND operation_id IN (?,?)",
		expected.QueueShard, expected.OperationID, markerKey,
	).WithContext(ctx).Consistency(gocql.Serial).Iter()
	for {
		var row productMutationIntent
		if !iter.Scan(
			&row.QueueShard, &row.OperationID, &row.NamespaceUID, &row.ProductShard, &row.ProductUID,
			&row.CreationTimestamp, &row.Operation, &row.ExpectedResourceVersion, &row.TargetResourceVersion,
			&row.NameClaimGeneration, &row.UIDClaimGeneration, &row.Phase, &row.Attempt, &row.Payload,
		) {
			break
		}
		rows = append(rows, row)
	}
	if err := iter.Close(); err != nil {
		return productMutationIntentMarkerPairAbsent, productMutationIntent{}, err
	}
	return productMutationIntentMarkerPairState(expected, markerKey, rows)
}

func productMutationIntentMarkerPairState(
	expected productMutationIntent, markerKey string, rows []productMutationIntent,
) (productMutationIntentMarkerPairStatus, productMutationIntent, error) {
	if len(rows) == 0 {
		return productMutationIntentMarkerPairAbsent, productMutationIntent{}, nil
	}
	if len(rows) != 2 {
		if len(rows) == 1 && rows[0].OperationID == expected.OperationID &&
			sameProductMutationIntentIdentity(rows[0], expected) {
			return productMutationIntentMarkerPairIntentOnly, rows[0], nil
		}
		return productMutationIntentMarkerPairAbsent, productMutationIntent{}, datastore.ErrRepairRequired
	}
	var intent, marker *productMutationIntent
	for index := range rows {
		switch rows[index].OperationID {
		case expected.OperationID:
			intent = &rows[index]
		case markerKey:
			marker = &rows[index]
		default:
			return productMutationIntentMarkerPairAbsent, productMutationIntent{}, datastore.ErrRepairRequired
		}
	}
	if intent == nil || marker == nil || !sameProductMutationIntentIdentity(*intent, expected) ||
		validateProductNamespaceMutationMarker(*marker, *intent) != nil {
		return productMutationIntentMarkerPairAbsent, productMutationIntent{}, datastore.ErrRepairRequired
	}
	return productMutationIntentMarkerPairComplete, *intent, nil
}

func sameProductMutationIntentIdentity(left, right productMutationIntent) bool {
	return left.QueueShard == right.QueueShard && left.OperationID == right.OperationID &&
		left.NamespaceUID == right.NamespaceUID && left.ProductShard == right.ProductShard &&
		left.ProductUID == right.ProductUID && scyllaTimestampEqual(left.CreationTimestamp, right.CreationTimestamp) &&
		left.Operation == right.Operation && left.ExpectedResourceVersion == right.ExpectedResourceVersion &&
		left.TargetResourceVersion == right.TargetResourceVersion &&
		left.NameClaimGeneration == right.NameClaimGeneration && left.UIDClaimGeneration == right.UIDClaimGeneration &&
		left.Payload == right.Payload
}

func productMutationIntentMarkerPairPresentFromStatus(status productMutationIntentMarkerPairStatus) (bool, error) {
	switch status {
	case productMutationIntentMarkerPairAbsent:
		return false, nil
	case productMutationIntentMarkerPairComplete:
		return true, nil
	default:
		return false, datastore.ErrRepairRequired
	}
}

func productNamespaceMutationMarkerInsertStatement(intent productMutationIntent) (string, []any, error) {
	if intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.QueueShard != productNamespaceShard(intent.ProductUID.String()) ||
		intent.ProductShard != intent.QueueShard {
		return "", nil, datastore.ErrInvalidArgument
	}
	key, err := productNamespaceMutationMarkerKey(intent.NamespaceUID, intent.OperationID)
	if err != nil {
		return "", nil, err
	}
	return "INSERT INTO " + productMutationIntentTable +
			" (queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation," +
			"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,phase) " +
			"VALUES (?,?,?,?,?,?,?,?,?,?,?,'PENDING') IF NOT EXISTS",
		[]any{intent.QueueShard, key, intent.NamespaceUID, intent.ProductShard, intent.ProductUID,
			intent.CreationTimestamp, "namespace-mutation-marker", intent.ExpectedResourceVersion,
			intent.TargetResourceVersion, intent.NameClaimGeneration, intent.UIDClaimGeneration}, nil
}

func productNamespaceMutationCoverageUpdateStatement(
	shard int8, namespaceUID gocql.UUID, before productNamespaceMutationCoverageEvidence,
) (string, []any, error) {
	if before.generation == (gocql.UUID{}) || before.revision < 0 || before.revision == math.MaxInt64 {
		return "", nil, datastore.ErrRepairRequired
	}
	key, err := productNamespaceMutationCoverageKey(namespaceUID)
	if err != nil {
		return "", nil, err
	}
	return "UPDATE " + productMutationIntentTable +
			" SET coverage_revision=? WHERE queue_shard=? AND operation_id=? " +
			"IF namespace_uid=? AND coverage_generation=? AND coverage_revision=?",
		[]any{before.revision + 1, shard, key, namespaceUID, before.generation, before.revision}, nil
}
