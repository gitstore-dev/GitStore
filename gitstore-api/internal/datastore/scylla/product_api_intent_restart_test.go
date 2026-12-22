// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/app"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestProductAutomaticAdmissionLifecycleAndRestartRecovery(t *testing.T) {
	writer, _, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "automatic-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "automatic-product")
	product.Generation = 1

	startWorker := func(store datastore.Datastore) func() {
		workerCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			app.RunProductMutationRecoveryForTest(workerCtx, store.(productMutationIntentRecoverer), zap.NewNop())
		}()
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Error("Product recovery worker did not stop")
			}
		}
		t.Cleanup(stop)
		return stop
	}
	waitProduct := func(uid, version string, missing bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			check, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			got, err := writer.GetProduct(check, uid)
			if missing {
				return errors.Is(err, datastore.ErrNotFound)
			}
			return err == nil && got.ResourceVersion == version
		}, 5*time.Minute, time.Second)
	}

	// No registry, coverage, or dirty-certificate state is seeded by the test.
	stop := startWorker(open())
	waitProduct(product.UID, "", true)
	stop()
	require.NoError(t, writer.CreateProduct(ctx, product))
	got, err := writer.GetProduct(ctx, product.UID)
	require.NoError(t, err, "a completed write must not wait for a worker tick")
	require.Equal(t, "1", got.ResourceVersion)

	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"source":"updated"}`
	paused, resume := make(chan struct{}), make(chan struct{})
	updateDone := make(chan error, 1)
	updateFinished := make(chan struct{})
	restoreOverlap := scylla.RunMutationBeforeForTest(writer, "update-authoritative", func() {
		close(paused)
		<-resume
	})
	go func() {
		defer close(updateFinished)
		updateDone <- writer.UpdateProduct(ctx, &updated, product.ResourceVersion)
	}()
	defer func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
		<-updateFinished
		restoreOverlap()
	}()
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("update did not reach its authority write")
	}
	_, err = writer.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "active managed work remains unavailable")
	close(resume)
	require.NoError(t, <-updateDone)
	restoreOverlap()
	got, err = writer.GetProduct(ctx, product.UID)
	require.NoError(t, err, "overlap must not require another worker sweep after the update completes")
	require.Equal(t, "2", got.ResourceVersion)

	interrupted := updated
	interrupted.ResourceVersion, interrupted.Generation, interrupted.Body = "3", 3, `{"source":"recovered"}`
	restore := scylla.FailMutationAfterForTest(writer, "update-authoritative")
	err = writer.UpdateProduct(ctx, &interrupted, updated.ResourceVersion)
	restore()
	require.ErrorContains(t, err, "injected failure")

	startWorker(open())
	waitProduct(product.UID, "3", false)
	got, err = writer.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, interrupted.Body, got.Body)
	require.NoError(t, writer.DeleteProduct(ctx, product.UID))
	waitProduct(product.UID, "", true)
}

func TestProductAPIUpdateIntentPersistsAuthorityAndClaimsAcrossRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "api-intent-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, ns))
	namespaceUID := mustProductUUID(t, ns.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)
	product := newProduct(ns.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))

	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"source":"committed"}`
	restore := scylla.FailMutationAfterForTest(writer, "update-authoritative")
	err := writer.UpdateProduct(ctx, &updated, product.ResourceVersion)
	restore()
	require.Error(t, err)

	uid := mustProductUUID(t, product.UID)
	shard := productNamespaceShardForTest(product.UID)
	var operationID, version, marker string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID))
	require.NoError(t, raw.Query("SELECT resource_version,mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, shard, product.CreationTimestamp, uid).Scan(&version, &marker))
	require.Equal(t, "2", version)
	require.Equal(t, operationID, marker)
	require.NoError(t, writer.Close())

	restarted := open()
	processed, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	got, err := restarted.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, updated.ResourceVersion, got.ResourceVersion)
	require.Equal(t, updated.Body, got.Body)
	require.NoError(t, raw.Query("SELECT resource_version,mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, shard, product.CreationTimestamp, uid).Scan(&version, &marker))
	require.Equal(t, "2", version)
	require.Empty(t, marker)

	var nameGeneration, uidGeneration int64
	var nameOperation, uidOperation, nameState, uidState string
	var owner, claimNamespace gocql.UUID
	require.NoError(t, raw.Query("SELECT generation,operation_id,state,owner_uid FROM product_name_claims_by_key WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Scan(&nameGeneration, &nameOperation, &nameState, &owner))
	require.NoError(t, raw.Query("SELECT generation,operation_id,state,namespace_uid FROM product_uid_claims_by_uid WHERE uid=?", uid).
		Scan(&uidGeneration, &uidOperation, &uidState, &claimNamespace))
	require.Equal(t, int64(2), nameGeneration)
	require.Equal(t, nameGeneration, uidGeneration)
	require.Equal(t, operationID, nameOperation)
	require.Equal(t, operationID, uidOperation)
	require.Equal(t, "LIVE", nameState)
	require.Equal(t, nameState, uidState)
	require.Equal(t, uid, owner)
	require.Equal(t, namespaceUID, claimNamespace)
}
