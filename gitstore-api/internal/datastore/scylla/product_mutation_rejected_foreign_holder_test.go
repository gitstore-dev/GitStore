// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductRecoveryCleansRejectedMutationsWhileAuthorityHeld(t *testing.T) {
	for _, operation := range []string{"update", "status", "delete"} {
		t.Run(operation, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			ctx := t.Context()
			namespace := newRetirementRaceNamespace(t, writer)
			namespaceUID := mustProductUUID(t, namespace.UID)
			product := newRetirementRaceProduct(namespace.Name)
			require.NoError(t, writer.CreateProduct(ctx, product))
			started, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(resume) }) }
			restore := scylla.RunMutationBeforeForTest(writer, "acquire-product-uid-claim", func() {
				close(started)
				<-resume
			})
			done := make(chan error, 1)
			go func() {
				switch operation {
				case "update":
					next := *product
					next.ResourceVersion, next.Generation = "2", 2
					done <- writer.UpdateProduct(ctx, &next, "1")
				case "status":
					generation := int64(1)
					_, err := writer.UpdateProductStatus(ctx, namespace.Name, product.Name,
						datastore.ProductStatusPatch{ResourceVersion: "1", ObservedGeneration: &generation})
					done <- err
				default:
					done <- writer.DeleteProduct(ctx, product.UID)
				}
			}()
			finished := false
			t.Cleanup(func() {
				release()
				if !finished {
					<-done
				}
				restore()
			})
			select {
			case <-started:
			case <-time.After(30 * time.Second):
				t.Fatal("writer did not reach UID claim acquisition")
			}
			winner := newID()
			require.NoError(t, raw.Query("UPDATE product_uid_claims_by_uid SET generation=2,operation_id=?,state='LIVE' WHERE uid=?",
				winner, mustProductUUID(t, product.UID)).Exec())
			shard := productNamespaceShardForTest(product.UID)
			require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id=? WHERE namespace_uid=? AND shard=?",
				winner, namespaceUID, shard).Exec())
			recovery := open().(productMutationIntentRecoverer)
			var processed int
			var err error
			for attempt := 0; attempt < 2 && processed == 0; attempt++ {
				processed, err = recovery.RecoverProductMutationIntents(ctx, 32)
				require.NoError(t, err)
			}
			require.Positive(t, processed)
			var holder, version string
			require.NoError(t, raw.Query("SELECT lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
				namespaceUID, shard).Scan(&holder))
			require.Equal(t, winner, holder)
			require.NoError(t, raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
				namespaceUID, shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&version))
			require.Equal(t, "1", version)
			release()
			select {
			case err := <-done:
				finished = true
				require.Error(t, err)
			case <-time.After(30 * time.Second):
				t.Fatal("delayed writer did not return")
			}
			var phase string
			err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > '' LIMIT 1", shard).Scan(&phase)
			require.ErrorIs(t, err, gocql.ErrNotFound)
		})
	}
}
