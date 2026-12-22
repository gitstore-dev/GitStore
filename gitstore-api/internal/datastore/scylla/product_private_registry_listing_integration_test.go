// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func privateRegistryListingStores(t *testing.T) (datastore.Datastore, datastore.Datastore, datastore.Datastore, *gocql.Session) {
	t.Helper()
	writer, raw, open := restartableProductStores(t)
	recovery, reader := open(), open()
	advancer := writer.(interface {
		AdvanceProductRegistryRecovery(context.Context, int) (bool, error)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	done := false
	for range 100 {
		var err error
		done, err = advancer.AdvanceProductRegistryRecovery(ctx, 64)
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done, "real import, source barrier and cleanup must complete")
	return writer, recovery, reader, raw
}

func privateListingNamespace(
	t *testing.T, writer, recovery datastore.Datastore, raw *gocql.Session, count int, name string,
	names ...string,
) (*datastore.Namespace, []*datastore.Product) {
	t.Helper()
	if name == "" {
		name = "private-listing-" + newID()
	}
	namespace := &datastore.Namespace{UID: newID(), Name: name, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	require.NoError(t, writer.CreateNamespace(t.Context(), namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	var products []*datastore.Product
	for i := range count {
		productName := "product-" + newID()
		if i < len(names) {
			productName = names[i]
		}
		product := newProduct(namespace.Name, productName)
		product.NamespaceUID, product.Generation = namespace.UID, 1
		seedAndRecoverProductCreate(t, writer, recovery, raw, product)
		products = append(products, product)
	}
	return namespace, products
}

func privateListingPage(t *testing.T, reader datastore.Datastore, namespace *datastore.Namespace) *datastore.PageResult[datastore.Product] {
	t.Helper()
	require.NoError(t, scylla.CheckPrivateProductRegistryListingSnapshotForTest(t.Context(), reader, namespace))
	page, err := scylla.ListProductRegistryNamespaceForTest(t.Context(), reader, namespace.Name,
		datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err, "stable private listing must succeed; closed admission is not a substitute for proof")
	return page
}

func assertFullPrivateListing(t *testing.T, reader datastore.Datastore, namespace *datastore.Namespace, products []*datastore.Product) {
	t.Helper()
	var expected []*datastore.Product
	for _, product := range products {
		current, err := scylla.ReadProductRegistryPointForTest(t.Context(), reader, product, false)
		require.NoError(t, err)
		expected = append(expected, current)
	}
	page := privateListingPage(t, reader, namespace)
	require.ElementsMatch(t, expected, page.Items, "all full authoritative envelopes must be returned")
	require.False(t, page.HasNext)
	require.False(t, page.HasPrevious)
}

func pausePrivateListing(
	t *testing.T, reader datastore.Datastore, namespace *datastore.Namespace, after bool,
) (func(), <-chan error) {
	t.Helper()
	ready, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var reached sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	hook := func() {
		reached.Do(func() {
			close(ready)
			<-release
		})
	}
	install := scylla.RunMutationBeforeForTest
	if after {
		install = scylla.RunMutationAfterForTest
	}
	restore := install(reader, "list-product-registry-authority", hook)
	result := make(chan error, 1)
	done := make(chan struct{})
	t.Cleanup(func() {
		unblock()
		<-done
		restore()
	})
	go func() {
		defer close(done)
		page, err := scylla.ListProductRegistryNamespaceForTest(t.Context(), reader, namespace.Name,
			datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
		if page != nil {
			err = errors.New("raced listing returned a partial or stale page")
		}
		result <- err
	}()
	select {
	case <-ready:
	case err := <-result:
		t.Fatalf("private listing failed before reaching its snapshot boundary: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("private listing did not reach its snapshot boundary")
	}
	return unblock, result
}

func recoverPrivateProductOperation(t *testing.T, recovery datastore.Datastore, raw *gocql.Session, product *datastore.Product, operation string) {
	t.Helper()
	for range 128 {
		_, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(t.Context(), 64)
		require.NoError(t, err)
		var phase string
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), operation).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) {
			return
		}
		require.NoError(t, err)
	}
	t.Fatal("production-shaped committed intent did not settle")
}

func TestProductPrivateRegistryListingRejectsMarkerRaces(t *testing.T) {
	writer, recovery, reader, raw := privateRegistryListingStores(t)
	for _, after := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending-publication", true: "settled-marker-ABA"}[after], func(t *testing.T) {
			namespace, products := privateListingNamespace(t, writer, recovery, raw, 2, "")
			assertFullPrivateListing(t, reader, namespace, products)
			unblock, result := pausePrivateListing(t, reader, namespace, after)
			product := newProduct(namespace.Name, "new-product-"+newID())
			product.NamespaceUID, product.Generation = namespace.UID, 1
			operation, err := scylla.SeedInterruptedProductCreateForTest(t.Context(), writer, product)
			require.NoError(t, err)
			create, err := scylla.CaptureProductRegistryCreateForTest(t.Context(), writer, product, operation)
			require.NoError(t, err)
			delayed, err := scylla.CaptureProductCanonicalCASForTest(t.Context(), writer, product)
			require.NoError(t, err)
			if !after {
				unblock()
				require.ErrorIs(t, <-result, datastore.ErrProjectionNotReady)
			}
			_, err = scylla.CommitProductRegistryBirthForTest(t.Context(), writer, create)
			require.NoError(t, err)
			recoverPrivateProductOperation(t, recovery, raw, product, operation)
			if after {
				unblock()
				require.ErrorIs(t, <-result, datastore.ErrProjectionNotReady, "completed marker ABA must invalidate the already hydrated page")
			}
			applied, err := scylla.ApplyProductCanonicalCASForTest(t.Context(), writer, delayed)
			require.NoError(t, err)
			require.False(t, applied, "retired markers must not leave the captured old sink writer valid")
			assertFullPrivateListing(t, reader, namespace, append(products, product))
			_, err = reader.ListProducts(t.Context(), namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "private qualification must not open the public gate")
		})
	}
	t.Run("unrelated-pending-intent", func(t *testing.T) {
		healthy, products := privateListingNamespace(t, writer, recovery, raw, 2, "")
		blocked, _ := privateListingNamespace(t, writer, recovery, raw, 0, "")
		orphan := newProduct(blocked.Name, "pending-"+newID())
		orphan.NamespaceUID, orphan.Generation = blocked.UID, 1
		_, err := scylla.SeedInterruptedProductCreateForTest(t.Context(), writer, orphan)
		require.NoError(t, err)
		assertFullPrivateListing(t, reader, healthy, products)
		page, err := scylla.ListProductRegistryNamespaceForTest(t.Context(), reader, blocked.Name,
			datastore.PageParams{First: 10, NamespaceUID: blocked.UID})
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Nil(t, page)
	})
}

func TestProductPrivateRegistryListingRejectsNamespaceLifecycleRaces(t *testing.T) {
	writer, recovery, reader, raw := privateRegistryListingStores(t)
	t.Run("retirement-abort-refences-hydrated-page", func(t *testing.T) {
		namespace, products := privateListingNamespace(t, writer, recovery, raw, 2, "")
		assertFullPrivateListing(t, reader, namespace, products)
		unblock, result := pausePrivateListing(t, reader, namespace, true)
		require.ErrorIs(t, writer.DeleteNamespace(t.Context(), namespace.UID), datastore.ErrNamespaceNotEmpty)
		unblock()
		require.ErrorIs(t, <-result, datastore.ErrProjectionNotReady)
		for range 2 {
			_, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(t.Context(), 64)
			require.NoError(t, err)
		}
		assertFullPrivateListing(t, reader, namespace, products)
	})
	t.Run("retirement-and-recreation", func(t *testing.T) {
		old, products := privateListingNamespace(t, writer, recovery, raw, 2, "")
		assertFullPrivateListing(t, reader, old, products)
		delayed, err := scylla.CaptureProductCanonicalCASForTest(t.Context(), writer, products[0])
		require.NoError(t, err)
		delayedName, err := scylla.CaptureProductNameCASForTest(t.Context(), writer, products[0])
		require.NoError(t, err)
		unblock, result := pausePrivateListing(t, reader, old, true)
		for _, product := range products {
			operation, err := scylla.SeedCommittedPrivateProductDeleteForTest(t.Context(), writer, product)
			require.NoError(t, err)
			recoverPrivateProductOperation(t, recovery, raw, product, operation)
		}
		require.NoError(t, writer.DeleteNamespace(t.Context(), old.UID))
		replacement, current := privateListingNamespace(t, writer, recovery, raw, 2, old.Name, products[0].Name, products[1].Name)
		require.NotEqual(t, old.UID, replacement.UID)
		unblock()
		require.ErrorIs(t, <-result, datastore.ErrProjectionNotReady, "a completed old-incarnation page must never escape")
		applied, err := scylla.ApplyProductCanonicalCASForTest(t.Context(), writer, delayed)
		require.NoError(t, err)
		require.False(t, applied)
		applied, err = scylla.ApplyProductNameCASForTest(t.Context(), writer, delayedName)
		require.NoError(t, err)
		require.False(t, applied, "an old-incarnation name writer must not overwrite the reused physical name key")
		assertFullPrivateListing(t, reader, replacement, current)
		page, err := scylla.ListProductRegistryNamespaceForTest(t.Context(), reader, old.Name,
			datastore.PageParams{First: 10, NamespaceUID: old.UID})
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Nil(t, page)
		var retained int64
		prefix := old.UID + "/"
		require.NoError(t, raw.Query("SELECT COUNT(*) FROM product_registry_by_key "+
			"WHERE registry_id='global' AND entry_kind='A' AND entry_key>? AND entry_key<?", prefix, prefix+"~").Scan(&retained))
		require.EqualValues(t, len(products), retained, "retirement must preserve old registry authority tombstones")
	})
}

func retainedZeroPrivateListingNamespace(
	t *testing.T, reader datastore.Datastore, raw *gocql.Session, namespace *datastore.Namespace,
) *datastore.Namespace {
	t.Helper()
	require.NoError(t, raw.Query("UPDATE namespaces_by_uid SET creation_timestamp=? WHERE uid=?",
		time.Time{}, mustProductUUID(t, namespace.UID)).Exec())
	var stored time.Time
	require.NoError(t, raw.Query("SELECT creation_timestamp FROM namespaces_by_uid WHERE uid=?",
		mustProductUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&stored))
	require.True(t, stored.IsZero(), "the retained zero-birth fault must be visible")
	parent, err := reader.GetNamespace(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.True(t, parent.CreationTimestamp.IsZero(), "reads must not rewrite retained birth metadata")
	return parent
}

func TestProductPrivateRegistryListingAcceptsRetainedZeroNamespaceBirth(t *testing.T) {
	writer, recovery, reader, raw := privateRegistryListingStores(t)
	namespace, products := privateListingNamespace(t, writer, recovery, raw, 2, "")
	assertFullPrivateListing(t, reader, namespace, products)
	namespace = retainedZeroPrivateListingNamespace(t, reader, raw, namespace)
	assertFullPrivateListing(t, reader, namespace, products)
	backward, err := scylla.ListProductRegistryNamespaceForTest(t.Context(), reader, namespace.Name,
		datastore.PageParams{Last: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	forward := privateListingPage(t, reader, namespace)
	require.Equal(t, forward.Items, backward.Items)
	require.False(t, backward.HasNext)
	require.False(t, backward.HasPrevious)
}

func TestProductPrivateRegistryListingRejectsSameUIDNamespaceRecreation(t *testing.T) {
	writer, recovery, reader, raw := privateRegistryListingStores(t)
	old, products := privateListingNamespace(t, writer, recovery, raw, 2, "")
	old = retainedZeroPrivateListingNamespace(t, reader, raw, old)
	assertFullPrivateListing(t, reader, old, products)
	unblock, result := pausePrivateListing(t, reader, old, true)
	for _, product := range products {
		operation, err := scylla.SeedCommittedPrivateProductDeleteForTest(t.Context(), writer, product)
		require.NoError(t, err)
		recoverPrivateProductOperation(t, recovery, raw, product, operation)
	}
	require.NoError(t, writer.DeleteNamespace(t.Context(), old.UID))
	var generations [64]int64
	var operations [64]string
	for shard := range 64 {
		var state string
		require.NoError(t, raw.Query("SELECT namespace_state,fence_generation,lifecycle_operation_id "+
			"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			mustProductUUID(t, old.UID), int8(shard)).Consistency(gocql.Serial).
			Scan(&state, &generations[shard], &operations[shard]))
		require.Equal(t, "RETIRED", state)
		require.Greater(t, generations[shard], int64(1))
		require.NotEmpty(t, operations[shard])
	}
	for range 2 {
		candidate := &datastore.Namespace{UID: old.UID, Name: old.Name, ResourceVersion: "1"}
		require.ErrorIs(t, writer.CreateNamespace(t.Context(), candidate), datastore.ErrProjectionNotReady)
		_, err := reader.GetNamespace(t.Context(), old.UID)
		require.ErrorIs(t, err, datastore.ErrNotFound, "failed recreation must roll back the temporary Namespace")
		var owner gocql.UUID
		require.ErrorIs(t, raw.Query("SELECT uid FROM namespaces_by_name WHERE name=?", old.Name).
			Consistency(gocql.Serial).Scan(&owner), gocql.ErrNotFound)
		for shard := range 64 {
			var state, operation string
			var generation int64
			require.NoError(t, raw.Query("SELECT namespace_state,fence_generation,lifecycle_operation_id "+
				"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
				mustProductUUID(t, old.UID), int8(shard)).Consistency(gocql.Serial).
				Scan(&state, &generation, &operation))
			require.Equal(t, "RETIRED", state)
			require.Equal(t, generations[shard], generation, "failed create must not reset retained generations")
			require.Equal(t, operations[shard], operation)
		}
	}
	replacement, current := privateListingNamespace(t, writer, recovery, raw, 2, old.Name,
		products[0].Name, products[1].Name)
	require.NotEqual(t, old.UID, replacement.UID)
	unblock()
	require.ErrorIs(t, <-result, datastore.ErrProjectionNotReady)
	assertFullPrivateListing(t, reader, replacement, current)
	page, err := scylla.ListProductRegistryNamespaceForTest(t.Context(), reader, old.Name,
		datastore.PageParams{First: 10, NamespaceUID: old.UID})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Nil(t, page)
}

func TestProductPrivateRegistryListingRejectsMissingPhysicalClaims(t *testing.T) {
	writer, recovery, reader, raw := privateRegistryListingStores(t)
	healthy, healthyProducts := privateListingNamespace(t, writer, recovery, raw, 1, "")
	for _, claim := range []string{"uid", "name"} {
		t.Run(claim, func(t *testing.T) {
			namespace, products := privateListingNamespace(t, writer, recovery, raw, 1, "")
			assertFullPrivateListing(t, reader, namespace, products)
			product := products[0]
			var generation int64
			if claim == "uid" {
				require.NoError(t, raw.Query("DELETE FROM product_uid_claims_by_uid WHERE uid=?",
					mustProductUUID(t, product.UID)).Exec())
				require.ErrorIs(t, raw.Query("SELECT generation FROM product_uid_claims_by_uid WHERE uid=?",
					mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&generation), gocql.ErrNotFound)
			} else {
				require.NoError(t, raw.Query("DELETE FROM product_name_claims_by_key "+
					"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
					mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.Name), product.Name).Exec())
				require.ErrorIs(t, raw.Query("SELECT generation FROM product_name_claims_by_key "+
					"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
					mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.Name), product.Name).
					Consistency(gocql.Serial).Scan(&generation), gocql.ErrNotFound)
			}
			page, err := scylla.ListProductRegistryNamespaceForTest(t.Context(), reader, namespace.Name,
				datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "injected post-import claim loss must fail closed")
			require.Nil(t, page)
			assertFullPrivateListing(t, reader, healthy, healthyProducts)
		})
	}
}
