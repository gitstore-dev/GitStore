// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductRegistryListingBaselineRequiresCompletedSourceBarrier(t *testing.T) {
	namespace := gocql.TimeUUID()
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: gocql.TimeUUID(), Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	completed := productRegistrySourceBarrier{Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true,
		Staged: productNamespaceShardCount, Drained: productNamespaceShardCount, Verified: productNamespaceShardCount}
	progress, err := json.Marshal(productRegistryImportProgress{Phase: productRegistryImportComplete, ListingRevision: productRegistryListingRevision})
	require.NoError(t, err)
	importEntry := productRegistryEntry{Key: productRegistryImportKey, Version: 2, Payload: progress}
	for name, change := range map[string]func(*productRegistrySourceBarrier){
		"complete":           func(*productRegistrySourceBarrier) {},
		"not acquired":       func(b *productRegistrySourceBarrier) { b.Acquired = false },
		"missing grant":      func(b *productRegistrySourceBarrier) { b.Grant = nil },
		"not drained":        func(b *productRegistrySourceBarrier) { b.Drained-- },
		"not verified":       func(b *productRegistrySourceBarrier) { b.Verified-- },
		"unfinished cleanup": func(b *productRegistrySourceBarrier) { b.Cleanup = true },
		"released cleanup": func(b *productRegistrySourceBarrier) {
			b.Cleanup, b.Closed = true, productRegistryCleanupVerified
		},
	} {
		t.Run(name, func(t *testing.T) {
			barrier := completed
			change(&barrier)
			raw, err := json.Marshal(barrier)
			require.NoError(t, err)
			entry := productRegistryEntry{Key: productRegistrySourceBarrierKey, Version: 2, Payload: raw}
			if name == "complete" || name == "released cleanup" {
				require.NoError(t, productRegistryListingBaseline(importEntry, entry))
				entry.Tombstone = true
			}
			require.ErrorIs(t, productRegistryListingBaseline(importEntry, entry), datastore.ErrProjectionNotReady)
		})
	}
	raw, err := json.Marshal(completed)
	require.NoError(t, err)
	barrierEntry := productRegistryEntry{Key: productRegistrySourceBarrierKey, Version: 2, Payload: raw}
	for _, phase := range []productRegistryImportPhase{productRegistryImportUIDs, productRegistryVerifyAuthority} {
		raw, err := json.Marshal(productRegistryImportProgress{Phase: phase, ListingRevision: productRegistryListingRevision})
		require.NoError(t, err)
		importEntry.Payload = raw
		require.ErrorIs(t, productRegistryListingBaseline(importEntry, barrierEntry), datastore.ErrProjectionNotReady)
	}
}

func TestProductRegistryNamespaceListingRejectsChangesAcrossPage(t *testing.T) {
	before := productRegistryNamespaceListingSnapshot{registry: productRegistryFence{Generation: 1, Phase: productRegistryActive},
		importRevision: 2, barrierRevision: 2, namespaceBirth: 1}
	before.mutations[0] = productNamespaceMutationCoverageEvidence{generation: gocql.TimeUUID(), revision: 2}
	before.fences[0] = 1
	require.NoError(t, before.checkUnchanged(before))
	for name, change := range map[string]func(*productRegistryNamespaceListingSnapshot){
		"completed intent ABA": func(s *productRegistryNamespaceListingSnapshot) { s.mutations[0].revision += 2 },
		"coverage recreation":  func(s *productRegistryNamespaceListingSnapshot) { s.mutations[0].generation = gocql.TimeUUID() },
		"namespace reborn":     func(s *productRegistryNamespaceListingSnapshot) { s.namespaceBirth++ },
		"shard retirement":     func(s *productRegistryNamespaceListingSnapshot) { s.fences[0]++ },
		"registry restart":     func(s *productRegistryNamespaceListingSnapshot) { s.registry.Generation++ },
		"import restart":       func(s *productRegistryNamespaceListingSnapshot) { s.importRevision++ },
		"baseline withdrawn":   func(s *productRegistryNamespaceListingSnapshot) { s.barrierRevision++ },
	} {
		t.Run(name, func(t *testing.T) {
			after := before
			change(&after)
			require.ErrorIs(t, before.checkUnchanged(after), datastore.ErrProjectionNotReady)
		})
	}
}

func TestProductRegistryListingDoesNotBlockOnUnrelatedCatalogReservation(t *testing.T) {
	require.NoError(t, productRegistryListingCatalogReady(namespaceCatalogFence{Epoch: 7, Pending: 1}))
	productOwner := productCatalogOwnerPrefix + gocql.TimeUUID().String()
	require.NoError(t, productRegistryListingCatalogReady(namespaceCatalogFence{Pending: 1, OwnerOperation: &productOwner}))
	retirementOwner := namespaceRetirementPrefix + "retirement"
	require.ErrorIs(t, productRegistryListingCatalogReady(namespaceCatalogFence{Pending: 1, OwnerOperation: &retirementOwner}),
		datastore.ErrProjectionNotReady)
	require.NoError(t, productRegistryListingCatalogReady(namespaceCatalogFence{Pending: 0, OwnerOperation: &retirementOwner}))
}

func TestProductRegistryListingIdentityIgnoresNamespaceMetadata(t *testing.T) {
	uid := gocql.TimeUUID()
	parent := &datastore.Namespace{UID: uid.String(), Name: "shop", CreationTimestamp: time.UnixMilli(1000), ResourceVersion: "1"}
	birth, err := productRegistryListingNamespaceBirth(parent, "shop", uid)
	require.NoError(t, err)
	parent.ResourceVersion = "2"
	parent.Labels = map[string]string{"owner": "changed"}
	after, err := productRegistryListingNamespaceBirth(parent, "shop", uid)
	require.NoError(t, err)
	require.Equal(t, birth, after)
	parent.CreationTimestamp = time.UnixMilli(2000)
	after, err = productRegistryListingNamespaceBirth(parent, "shop", uid)
	require.NoError(t, err)
	require.NotEqual(t, birth, after)
	parent.CreationTimestamp = time.Time{}
	zeroBirth, err := productRegistryListingNamespaceBirth(parent, "shop", uid)
	require.NoError(t, err)
	require.Equal(t, time.Time{}.UnixMilli(), zeroBirth)
	now := time.Now()
	parent.DeletionTimestamp = &now
	_, err = productRegistryListingNamespaceBirth(parent, "shop", uid)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	parent.DeletionTimestamp = nil
	parent.UID = gocql.TimeUUID().String()
	_, err = productRegistryListingNamespaceBirth(parent, "shop", uid)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductNamespaceMutationMarkerBindsIntentIdentity(t *testing.T) {
	namespace, uid, operation := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	intent := productMutationIntent{
		QueueShard: productNamespaceShard(uid.String()), ProductShard: productNamespaceShard(uid.String()),
		NamespaceUID: namespace, ProductUID: uid, OperationID: operation.String(),
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Operation: "update",
		ExpectedResourceVersion: "before", TargetResourceVersion: "after",
		NameClaimGeneration: 7, UIDClaimGeneration: 9, Phase: "PREPARED",
	}

	key, err := productNamespaceMutationMarkerKey(namespace, operation.String())
	require.NoError(t, err)
	parsedNamespace, parsedOperation, err := parseProductNamespaceMutationMarkerKey(key)
	require.NoError(t, err)
	require.Equal(t, namespace, parsedNamespace)
	require.Equal(t, operation.String(), parsedOperation)

	marker := intent
	marker.OperationID = key
	marker.Operation = "namespace-mutation-marker"
	marker.Phase = productNamespaceMutationMarkerPhase
	require.NoError(t, validateProductNamespaceMutationMarker(marker, intent))

	for name, mutate := range map[string]func(*productMutationIntent){
		"namespace":  func(m *productMutationIntent) { m.NamespaceUID = gocql.TimeUUID() },
		"operation":  func(m *productMutationIntent) { m.OperationID = gocql.TimeUUID().String() },
		"product":    func(m *productMutationIntent) { m.ProductUID = gocql.TimeUUID() },
		"phase":      func(m *productMutationIntent) { m.Phase = "COMPLETE" },
		"generation": func(m *productMutationIntent) { m.NameClaimGeneration++ },
	} {
		t.Run(name, func(t *testing.T) {
			changed := marker
			mutate(&changed)
			require.ErrorIs(t, validateProductNamespaceMutationMarker(changed, intent), datastore.ErrRepairRequired)
		})
	}
}

func TestProductMutationIntentMarkerPairStateHandlesConcurrentRetirement(t *testing.T) {
	namespace, uid, operation := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	intent := productMutationIntent{
		QueueShard: productNamespaceShard(uid.String()), ProductShard: productNamespaceShard(uid.String()),
		NamespaceUID: namespace, ProductUID: uid, OperationID: operation.String(),
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Operation: "delete",
		ExpectedResourceVersion: "before", NameClaimGeneration: 3, UIDClaimGeneration: 5,
		Phase: "COMPLETE",
	}
	markerKey, err := productNamespaceMutationMarkerKey(namespace, operation.String())
	require.NoError(t, err)
	marker := intent
	marker.OperationID = markerKey
	marker.Operation = "namespace-mutation-marker"
	marker.Phase = productNamespaceMutationMarkerPhase

	t.Run("backfill skips pair retired before recheck", func(t *testing.T) {
		observed, current, err := productMutationIntentMarkerPairState(
			intent, markerKey, []productMutationIntent{intent})
		require.NoError(t, err)
		require.Equal(t, productMutationIntentMarkerPairIntentOnly, observed)
		require.Equal(t, intent, current)
		shouldRecover, backfill, err := productNamespaceMutationMarkerRecoveryDecision(observed)
		require.NoError(t, err)
		require.True(t, shouldRecover)
		require.True(t, backfill, "the initial intent-only read needs backfill")

		afterRetirement, _, err := productMutationIntentMarkerPairState(intent, markerKey, nil)
		require.NoError(t, err)
		shouldRecover, backfill, err = productNamespaceMutationMarkerRecoveryDecision(afterRetirement)
		require.NoError(t, err)
		require.False(t, shouldRecover, "a durably absent pair must be skipped by the recovery caller")
		require.False(t, backfill)
	})
	t.Run("complete pair", func(t *testing.T) {
		state, current, err := productMutationIntentMarkerPairState(intent, markerKey,
			[]productMutationIntent{intent, marker})
		require.NoError(t, err)
		require.Equal(t, productMutationIntentMarkerPairComplete, state)
		require.Equal(t, intent, current)
		shouldRecover, backfill, err := productNamespaceMutationMarkerRecoveryDecision(state)
		require.NoError(t, err)
		require.True(t, shouldRecover)
		require.False(t, backfill)
	})
	t.Run("intent without marker retries backfill but is not retirement-safe", func(t *testing.T) {
		state, _, err := productMutationIntentMarkerPairState(intent, markerKey, []productMutationIntent{intent})
		require.NoError(t, err)
		require.Equal(t, productMutationIntentMarkerPairIntentOnly, state)
		present, err := productMutationIntentMarkerPairPresentFromStatus(state)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
		require.False(t, present)
	})
	t.Run("marker without intent is corruption", func(t *testing.T) {
		_, _, err := productMutationIntentMarkerPairState(intent, markerKey, []productMutationIntent{marker})
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	})
	t.Run("recreated operation with a different identity is corruption", func(t *testing.T) {
		recreated := intent
		recreated.TargetResourceVersion = "recreated"
		recreatedMarker := marker
		recreatedMarker.TargetResourceVersion = recreated.TargetResourceVersion
		_, _, err := productMutationIntentMarkerPairState(intent, markerKey,
			[]productMutationIntent{recreated, recreatedMarker})
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	})
}

func TestProductMutationPreclaimFailureIsSuppressedOnlyAfterDurableRetirement(t *testing.T) {
	preclaimConflict := &productMutationPreclaimFailure{cause: datastore.ErrConflict}
	require.NoError(t, productMutationPreclaimFailureAfterPairRead(
		preclaimConflict, productMutationIntentMarkerPairAbsent, nil))
	require.ErrorIs(t, productMutationPreclaimFailureAfterPairRead(
		preclaimConflict, productMutationIntentMarkerPairComplete, nil), datastore.ErrConflict)
	require.ErrorIs(t, productMutationPreclaimFailureAfterPairRead(
		preclaimConflict, productMutationIntentMarkerPairIntentOnly, nil), datastore.ErrConflict)

	readFailure := productMutationPreclaimFailureAfterPairRead(
		preclaimConflict, productMutationIntentMarkerPairAbsent, datastore.ErrRepairRequired)
	require.ErrorIs(t, readFailure, datastore.ErrConflict)
	require.ErrorIs(t, readFailure, datastore.ErrRepairRequired)

	postclaimConflict := productMutationPreclaimFailureAfterPairRead(
		datastore.ErrConflict, productMutationIntentMarkerPairAbsent, nil)
	require.ErrorIs(t, postclaimConflict, datastore.ErrConflict)

	storageErr := errors.New("storage unavailable")
	for name, cause := range map[string]error{
		"corruption":                datastore.ErrRepairRequired,
		"storage":                   storageErr,
		"cancellation":              context.Canceled,
		"deadline":                  context.DeadlineExceeded,
		"conflict and corruption":   errors.Join(datastore.ErrConflict, datastore.ErrRepairRequired),
		"conflict and storage":      errors.Join(datastore.ErrConflict, storageErr),
		"conflict and cancellation": errors.Join(datastore.ErrConflict, context.Canceled),
	} {
		t.Run(name, func(t *testing.T) {
			failure := &productMutationPreclaimFailure{cause: cause}
			require.Same(t, failure, productMutationPreclaimFailureAfterPairRead(
				failure, productMutationIntentMarkerPairAbsent, nil))
		})
	}
	joined := errors.Join(preclaimConflict, context.Canceled)
	require.Equal(t, joined, productMutationPreclaimFailureAfterPairRead(
		joined, productMutationIntentMarkerPairAbsent, nil))
}

func TestProductNamespaceMutationCoverageRevisionIsConditionalAndScoped(t *testing.T) {
	namespace := gocql.TimeUUID()
	shard := int8(3)
	before := productNamespaceMutationCoverageEvidence{generation: gocql.TimeUUID(), revision: 12}

	statement, args, err := productNamespaceMutationCoverageUpdateStatement(shard, namespace, before)
	require.NoError(t, err)
	require.Contains(t, statement, "IF namespace_uid=? AND coverage_generation=? AND coverage_revision=?")
	require.Equal(t, []any{int64(13), shard, productNamespaceMutationCoveragePrefix + namespace.String(),
		namespace, before.generation, int64(12)}, args)
	_, _, err = productNamespaceMutationCoverageUpdateStatement(shard, namespace,
		productNamespaceMutationCoverageEvidence{revision: 0})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	_, _, err = productNamespaceMutationCoverageUpdateStatement(shard, namespace,
		productNamespaceMutationCoverageEvidence{generation: before.generation, revision: int64(^uint64(0) >> 1)})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductNamespaceMutationCoverageFailsClosedUntilCertified(t *testing.T) {
	var store scyllaDatastore
	require.ErrorIs(t,
		store.CheckProductNamespaceMutationCoverage(t.Context(), gocql.UUID{}),
		datastore.ErrInvalidArgument)
	require.ErrorIs(t,
		store.CheckProductNamespaceMutationCoverage(t.Context(), gocql.TimeUUID()),
		datastore.ErrProjectionNotReady)
}

func TestProductNamespaceMutationMarkerKeyRejectsMalformedIdentity(t *testing.T) {
	namespace, operation := gocql.TimeUUID(), gocql.TimeUUID()
	for _, invalid := range []string{
		"operation-id",
		productNamespaceMutationMarkerPrefix + "bad/" + operation.String(),
		productNamespaceMutationMarkerPrefix + namespace.String() + "/bad",
		productNamespaceMutationMarkerPrefix + namespace.String() + "/" + operation.String() + "/extra",
	} {
		_, _, err := parseProductNamespaceMutationMarkerKey(invalid)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}
