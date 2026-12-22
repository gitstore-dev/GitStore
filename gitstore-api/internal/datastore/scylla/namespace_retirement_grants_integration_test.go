// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestNamespaceRetirementTakeoverFencesDelayedStageGrant(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	restore := scylla.RunMutationBeforeForTest(writer, "namespace-retirement-grant", func() {
		close(paused)
		<-resume
	})
	defer restore()
	done := make(chan error, 1)
	go func() { done <- writer.DeleteNamespace(t.Context(), namespace.UID) }()
	select {
	case <-paused:
	case <-time.After(60 * time.Second):
		t.Fatal("retirement did not publish its first shard grant")
	}

	recovery := open()
	recoverAutomaticNamespaceSweep(t, recovery)
	_, err := recovery.GetNamespace(t.Context(), namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	release()
	require.Error(t, <-done, "a revoked worker cannot finish its delayed stage")
	for shard := int8(0); shard < 64; shard++ {
		var state string
		require.NoError(t, raw.Query(
			"SELECT namespace_state FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			mustProductUUID(t, namespace.UID), shard,
		).Consistency(gocql.Serial).Scan(&state))
		require.Equal(t, "RETIRED", state)
	}
}

func TestNamespaceRetirementResumesClosedOwner(t *testing.T) {
	for _, action := range []string{"namespace-retirement-closing", "namespace-retirement-closed", "namespace-retirement-closure-recorded"} {
		t.Run(action, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			namespace := newRetirementRaceNamespace(t, writer)
			restore := scylla.FailMutationBeforeForTest(writer, action)
			require.Error(t, writer.DeleteNamespace(t.Context(), namespace.UID))
			restore()
			uid := mustProductUUID(t, namespace.UID)
			var pending int64
			var owner string
			require.NoError(t, raw.Query(
				"SELECT pending,owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", uid,
			).Consistency(gocql.Serial).Scan(&pending, &owner))
			require.EqualValues(t, 1, pending)
			var operation struct {
				ID    string `json:"id"`
				Phase string `json:"phase"`
				Token string `json:"token"`
			}
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(owner, "namespace-retirement-v1:")), &operation))
			if action == "namespace-retirement-closing" {
				require.Equal(t, "CLOSING", operation.Phase)
			} else {
				require.Equal(t, "CLOSED", operation.Phase)
			}
			var found string
			err := raw.Query(
				"SELECT operation_id FROM namespace_retirement_closures_by_operation WHERE namespace_uid=? AND operation_id=?",
				uid, operation.ID,
			).Consistency(gocql.Serial).Scan(&found)
			if action != "namespace-retirement-closure-recorded" {
				require.True(t, errors.Is(err, gocql.ErrNotFound))
			} else {
				require.NoError(t, err)
			}

			recovery := open()
			recoverAutomaticNamespaceSweep(t, recovery)
			var cleared *string
			require.NoError(t, raw.Query(
				"SELECT pending,owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", uid,
			).Consistency(gocql.Serial).Scan(&pending, &cleared))
			require.Zero(t, pending)
			require.Nil(t, cleared)
			require.NoError(t, raw.Query(
				"SELECT operation_id FROM namespace_retirement_closures_by_operation WHERE namespace_uid=? AND operation_id=?",
				uid, operation.ID,
			).Consistency(gocql.Serial).Scan(&found))
			key := "!namespace/" + namespace.UID + "/" + operation.ID
			require.NoError(t, raw.Query(
				"DELETE FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", int8(3), key,
			).Exec())
			applied, err := scylla.InsertProductNamespaceCoverageBlockerForTest(
				t.Context(), recovery, uid, operation.ID, operation.Token, 1, 3, 1,
			)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.False(t, applied, "new blockers require a lifecycle grant")
			require.NoError(t, raw.Query(
				"INSERT INTO product_mutation_intents_by_shard "+
					"(queue_shard,operation_id,namespace_uid,product_shard,authority_fence_generation,operation,phase,lease_epoch,lease_owner) "+
					"VALUES (?,?,?, ?,1,'namespace-lifecycle','PREPARED',1,?)",
				int8(3), key, uid, int8(3), operation.Token,
			).Exec())
			for attempt := 0; attempt < 6; attempt++ {
				_, err = recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(t.Context(), 64)
				require.NoError(t, err)
				err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
					int8(3), key).Consistency(gocql.Quorum).Scan(&found)
				if errors.Is(err, gocql.ErrNotFound) {
					break
				}
				require.NoError(t, err)
			}
			require.ErrorIs(t, err, gocql.ErrNotFound, "retained blocker must drain against the actual closure tombstone")
		})
	}
}

func TestNamespaceRetirementAbortFencesDelayedStageGrant(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	restore := scylla.RunMutationBeforeForTest(writer, "namespace-retirement-grant", func() {
		close(paused)
		<-resume
	})
	defer restore()
	done := make(chan error, 1)
	go func() { done <- writer.DeleteNamespace(t.Context(), namespace.UID) }()
	select {
	case <-paused:
	case <-time.After(60 * time.Second):
		t.Fatal("retirement did not publish its first shard grant")
	}
	creator := open()
	product := newRetirementRaceProduct(namespace.Name)
	for productNamespaceShardForTest(product.UID) != 0 {
		product = newRetirementRaceProduct(namespace.Name)
	}
	require.NoError(t, creator.CreateProduct(t.Context(), product))
	recovery := open()
	recoverAutomaticNamespaceSweep(t, recovery)
	release()
	require.Error(t, <-done, "a revoked worker cannot finish its delayed stage")
	got, err := recovery.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, product.UID, got.UID)
	var state string
	require.NoError(t, raw.Query(
		"SELECT namespace_state FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
		mustProductUUID(t, namespace.UID), int8(0),
	).Consistency(gocql.Serial).Scan(&state))
	require.Equal(t, "ACTIVE", state)
}
