// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestProductVariantNativeOrdinaryCreateClosesOwnedOperation(t *testing.T) {
	cfg := newIsolatedTestKeyspace(t)
	first := openTestStore(t, cfg, 0)
	session := newRawSessionForKeyspace(t, cfg.Keyspace)
	// This fresh tablet keyspace has never accepted a ProductVariant write.
	for _, table := range []string{"namespace_catalog_fences_by_uid", "product_variants_by_key", "product_variants_by_uid",
		"product_variant_names_by_key", "product_variant_skus_by_key", "translation_target_mutations_by_namespace",
		"translation_index_heads_by_shard", "translation_index_reservations_by_token", "translation_target_maintenance_by_segment"} {
		var actual string
		require.NoError(t, session.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
			cfg.Keyspace, table+"$paxos").WithContext(t.Context()).Scan(&actual), "migration must prepare %s before the first create", table)
	}
	var actual string
	require.ErrorIs(t, session.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
		cfg.Keyspace, "service_accounts_by_cluster_uid$paxos").WithContext(t.Context()).Scan(&actual), gocql.ErrNotFound)
	ensureCategoryTaxonomyLocatorTestReadiness(t, first)
	ensureProductVariantProjectionTestReadiness(t, first)
	namespace := &datastore.Namespace{
		UID: newID(), Name: "owned-create-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), ResourceVersion: "1",
	}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	variant := newProductVariant(namespace.Name, "owned", "sku-owned", "parent")
	variant.Generation, variant.ResourceVersion = 1, "1"
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	require.Empty(t, variant.MutationIntent)

	uid := mustTranslationUUID(t, variant.UID)
	var got gocql.UUID
	require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_uid WHERE uid=?`, uid).
		Consistency(gocql.Serial).Scan(&got))
	require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		variant.Namespace, variant.CreationTimestamp, uid).Consistency(gocql.Serial).Scan(&got))
	for _, claim := range []struct{ table, column, value string }{
		{"product_variant_names_by_key", "name", variant.Name},
		{"product_variant_skus_by_key", "sku", variant.SKU},
	} {
		require.NoError(t, session.Query("SELECT uid FROM "+claim.table+" WHERE namespace=? AND "+claim.column+"=?",
			namespace.UID, claim.value).Consistency(gocql.Serial).Scan(&got), claim.table)
		require.Equal(t, uid, got, claim.table)
	}
	requireProductVariantNamespaceReleased(t, first, session, namespace.UID)
}

// requireProductVariantNamespaceReleased asserts no owned or ownerless
// Namespace catalog operation remains.
func requireProductVariantNamespaceReleased(t *testing.T, store datastore.Datastore, session *gocql.Session, namespaceUID string) {
	t.Helper()
	owner, err := store.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespaceUID)
	require.NoError(t, err)
	if owner != nil {
		require.Equal(t, datastore.ProductVariantNamespaceClosed, owner.Phase)
	}
	var pending int64
	err = session.Query(`SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?`,
		mustTranslationUUID(t, namespaceUID)).Consistency(gocql.Serial).Scan(&pending)
	require.True(t, errors.Is(err, gocql.ErrNotFound) || err == nil && pending == 0, "pending=%d err=%v", pending, err)
}

func TestProductVariantNativeUIDBirthReceipt(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	namespace := &datastore.Namespace{
		UID: newID(), Name: "variant-birth-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}

	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	readReceipt := func(v *datastore.ProductVariant) (*bool, string, time.Time, error) {
		var retired *bool
		var name string
		var created time.Time
		err := session.Query(`SELECT retired,namespace,creation_timestamp FROM translation_target_tombstones_by_uid
			WHERE kind='ProductVariant' AND uid=?`, mustTranslationUUID(t, v.UID)).
			Consistency(gocql.Serial).Scan(&retired, &name, &created)
		return retired, name, created, err
	}
	checkReceipt := func(v *datastore.ProductVariant, retired bool) {
		t.Helper()
		got, name, created, err := readReceipt(v)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, retired, *got)
		require.Equal(t, v.Namespace, name)
		require.True(t, created.Equal(v.CreationTimestamp))
	}

	t.Run("committed and retired", func(t *testing.T) {
		v := newProductVariant(namespace.Name, "normal", "", "")
		v.Generation, v.ResourceVersion = 1, "1"
		require.NoError(t, first.CreateProductVariant(t.Context(), v))
		checkReceipt(v, false)
		require.NoError(t, scylla.CheckProductVariantBirthForTest(t.Context(), first, v))
		otherBirth := *v
		otherBirth.CreationTimestamp = otherBirth.CreationTimestamp.Add(time.Millisecond)
		require.ErrorIs(t, scylla.PublishProductVariantBirthForTest(t.Context(), second, &otherBirth), datastore.ErrConflict)
		checkReceipt(v, false)
		require.ErrorIs(t, second.DeleteProductVariantWithResourceVersion(t.Context(), v.UID, "2"), datastore.ErrConflict)
		checkReceipt(v, false)
		require.NoError(t, second.DeleteProductVariant(t.Context(), v.UID))
		checkReceipt(v, true)
		require.ErrorIs(t, scylla.PublishProductVariantBirthForTest(t.Context(), first, v), datastore.ErrConflict)
		checkReceipt(v, true)
		replacement := *v
		replacement.UID = newID()
		replacement.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
		require.NoError(t, second.CreateProductVariant(t.Context(), &replacement))
		checkReceipt(&replacement, false)
		checkReceipt(v, true)
		old := *v
		old.Name = "reuse-retired-uid"
		require.Error(t, first.CreateProductVariant(t.Context(), &old))
		checkReceipt(v, true)
		checkReceipt(&replacement, false)
	})

	t.Run("recover committed source", func(t *testing.T) {
		v := newProductVariant(namespace.Name, "interrupted", "", "")
		v.Generation, v.ResourceVersion = 1, "1"
		// The source CAS commits and the writer then fails: its own owned
		// recovery proves the commit, so the create reports success.
		restore := scylla.FailMutationAfterForTest(first, "publish-owned-variant-initial-source")
		err := first.CreateProductVariant(t.Context(), v)
		restore()
		require.NoError(t, err)
		require.Empty(t, v.MutationIntent)
		checkReceipt(v, false)
		require.NoError(t, scylla.CheckProductVariantBirthForTest(t.Context(), second, v))
		got, err := second.GetProductVariant(t.Context(), v.UID)
		require.NoError(t, err)
		require.Equal(t, v.Name, got.Name)
		requireProductVariantNamespaceReleased(t, second, session, namespace.UID)
		require.NoError(t, second.DeleteProductVariant(t.Context(), v.UID))
		checkReceipt(v, true)
	})

	t.Run("compensation retires accepted UID", func(t *testing.T) {
		v := newProductVariant(namespace.Name, "rollback", "", "")
		v.Generation, v.ResourceVersion = 1, "1"
		// Failing before the source CAS aborts the operation.
		restore := scylla.FailMutationBeforeForTest(first, "publish-owned-variant-initial-source")
		err := first.CreateProductVariant(t.Context(), v)
		restore()
		require.Error(t, err)
		require.NotErrorIs(t, err, datastore.ErrRepairRequired)
		_, err = second.GetProductVariant(t.Context(), v.UID)
		require.ErrorIs(t, err, datastore.ErrNotFound)
		_, err = second.GetProductVariantByName(t.Context(), namespace.Name, v.Name)
		require.ErrorIs(t, err, datastore.ErrNotFound)
		requireProductVariantNamespaceReleased(t, second, session, namespace.UID)
		if retired, _, _, err := readReceipt(v); err == nil {
			require.NotNil(t, retired)
			require.True(t, *retired, "an aborted create never leaves a live UID receipt")
		} else {
			require.ErrorIs(t, err, gocql.ErrNotFound)
		}
		replacement := *v
		replacement.UID = newID()
		require.NoError(t, second.CreateProductVariant(t.Context(), &replacement))
		checkReceipt(&replacement, false)
	})

	t.Run("concurrent recovery before publication", func(t *testing.T) {
		v := newProductVariant(namespace.Name, "delayed", "", "")
		v.Generation, v.ResourceVersion = 1, "1"
		abortedUID := v.UID
		ops := second.(datastore.ProductVariantNamespaceStore)
		discovery := second.(datastore.ProductVariantNamespaceDiscoveryStore)
		// Another replica recovers the in-flight operation before the writer
		// publishes; the sealed attempt is retried with a new incarnation.
		restore := scylla.RunMutationBeforeForTest(first, "publish-owned-variant-initial-source", func() {
			owner, err := discovery.GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
			require.NoError(t, err)
			require.NotNil(t, owner)
			require.NoError(t, ops.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
		})
		err := first.CreateProductVariant(t.Context(), v)
		restore()
		require.NoError(t, err)
		require.NotEqual(t, abortedUID, v.UID)
		_, err = second.GetProductVariant(t.Context(), abortedUID)
		require.ErrorIs(t, err, datastore.ErrNotFound)
		requireProductVariantNamespaceReleased(t, second, session, namespace.UID)
		checkReceipt(v, false)
		got, err := second.GetProductVariantByName(t.Context(), namespace.Name, v.Name)
		require.NoError(t, err)
		require.Equal(t, v.UID, got.UID)
	})
}

// TestProductVariantNativeCrashRecoveryClosesOwnedOperation kills a writer
// process right after each owned commit point and proves that owned recovery
// from another process completes the operation and releases the Namespace.
func TestProductVariantNativeCrashRecoveryClosesOwnedOperation(t *testing.T) {
	if os.Getenv("GITSTORE_TEST_VARIANT_CRASH_CHILD") == "1" {
		var v datastore.ProductVariant
		require.NoError(t, json.Unmarshal([]byte(os.Getenv("GITSTORE_TEST_VARIANT_CRASH_VALUE")), &v))
		cfg := testScyllaConfigForKeyspace(os.Getenv("GITSTORE_TEST_VARIANT_CRASH_KEYSPACE"))
		cfg.AutoMigrate = false
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		op := os.Getenv("GITSTORE_TEST_VARIANT_CRASH_OP")
		_ = scylla.RunMutationAfterForTest(store, productVariantCrashPoints[op], func() { os.Exit(73) })
		switch op {
		case "create":
			err = store.CreateProductVariant(t.Context(), &v)
		case "update":
			err = store.UpdateProductVariant(t.Context(), &v, "1")
		case "status":
			observed := int64(1)
			_, err = store.(datastore.ProductVariantLifecycleStore).UpdateProductVariantStatus(
				t.Context(), v.Namespace, v.Name, v.UID,
				datastore.ProductVariantStatusPatch{ResourceVersion: "1", ObservedGeneration: &observed})
		case "attach":
			parent, readErr := store.GetProductByName(t.Context(), v.Namespace, v.ProductRefName)
			require.NoError(t, readErr)
			_, err = store.(datastore.ProductVariantLifecycleStore).UpdateProductVariantStatus(
				t.Context(), v.Namespace, v.Name, v.UID, datastore.ProductVariantStatusPatch{
					ResourceVersion: "1",
					Parent:          &datastore.ProductVariantParentObservation{Name: parent.Name, UID: parent.UID, ResourceVersion: parent.ResourceVersion},
					Conditions: []catalog.Condition{
						{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: 1},
						{Type: catalog.ConditionOptionsAccepted, Status: catalog.ConditionTrue, ObservedGeneration: 1},
					},
				})
		case "remove":
			err = store.DeleteProductVariant(t.Context(), v.UID)
		}
		t.Fatalf("%s returned before crash hook: %v", op, err)
	}
	for _, op := range []string{"create", "update", "status", "attach", "remove"} {
		t.Run(op, func(t *testing.T) {
			first := newTestStore(t)
			session := newRawSession(t)
			namespace := &datastore.Namespace{
				UID: newID(), Name: "variant-crash-" + newID(), Tier: datastore.NamespaceTierOrganization,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			v := newProductVariant(namespace.Name, "crash", "", "")
			v.Generation, v.ResourceVersion = 1, "1"
			child := v
			var parent *datastore.Product
			if op == "attach" {
				parent = newProduct(namespace.Name, "parent")
				parent.ResourceVersion, parent.Generation = "1", 1
				parent.Spec = json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`)
				require.NoError(t, first.CreateProduct(t.Context(), parent))
				v.ProductRefName = parent.Name
				v.Spec = json.RawMessage(`{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`)
			}
			if op != "create" {
				require.NoError(t, first.CreateProductVariant(t.Context(), v))
			}
			if op == "update" {
				candidate := *v
				candidate.SKU, candidate.ResourceVersion, candidate.Generation = "sku-crash", "2", v.Generation+1
				candidate.Spec = nil
				child = testutil.ProductVariantSource(&candidate)
			}
			raw, err := json.Marshal(child)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProductVariantNativeCrashRecoveryClosesOwnedOperation$")
			cmd.Env = append(os.Environ(),
				"GITSTORE_TEST_VARIANT_CRASH_CHILD=1",
				"GITSTORE_TEST_VARIANT_CRASH_OP="+op,
				"GITSTORE_TEST_VARIANT_CRASH_KEYSPACE="+scyllaKeyspace,
				"GITSTORE_TEST_VARIANT_CRASH_VALUE="+string(raw))
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "child output: %s", output)
			require.Equal(t, 73, exitErr.ExitCode(), "child output: %s", output)

			second := newTestStore(t)
			owner, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
			require.NoError(t, err)
			require.NotNil(t, owner, "the crashed writer leaves its owned operation")
			if op == "attach" {
				require.Equal(t, datastore.ProductVariantMutationAttach, owner.Kind)
				_, err := second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, datastore.ProductStatusPatch{
					ResourceVersion: parent.ResourceVersion,
					Conditions: []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse,
						ObservedGeneration: 1, Reason: "Revalidating"}},
				})
				require.NoError(t, err)
			}
			require.NoError(t, second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
				t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
			requireProductVariantNamespaceReleased(t, second, session, namespace.UID)

			switch op {
			case "create":
				require.NoError(t, scylla.CheckProductVariantBirthForTest(t.Context(), second, v))
				got, err := second.GetProductVariant(t.Context(), v.UID)
				require.NoError(t, err)
				require.Empty(t, got.MutationIntent)
				require.NoError(t, second.DeleteProductVariant(t.Context(), v.UID))
			case "update":
				got, err := second.GetProductVariantBySKU(t.Context(), namespace.Name, "sku-crash")
				require.NoError(t, err)
				require.Equal(t, v.UID, got.UID)
				require.Equal(t, "2", got.ResourceVersion)
				require.Empty(t, got.MutationIntent)
				require.NoError(t, second.DeleteProductVariant(t.Context(), v.UID))
			case "status", "attach":
				got, err := second.GetProductVariant(t.Context(), v.UID)
				require.NoError(t, err)
				require.Equal(t, "2", got.ResourceVersion)
				require.Empty(t, got.MutationIntent)
				if op == "attach" {
					bound, err := datastore.ProductVariantBoundProductUID(got.OwnerReferences)
					require.NoError(t, err)
					require.Equal(t, parent.UID, bound)
				}
				require.NoError(t, second.DeleteProductVariant(t.Context(), v.UID))
			case "remove":
				_, err := second.GetProductVariant(t.Context(), v.UID)
				require.ErrorIs(t, err, datastore.ErrNotFound)
				successor := newProductVariant(namespace.Name, v.Name, "", "")
				require.NoError(t, second.CreateProductVariant(t.Context(), successor), "the released name is re-takeable")
			}
			requireProductVariantNamespaceReleased(t, second, session, namespace.UID)
		})
	}
}

// productVariantCrashPoints is the owned commit point of each one-shot write.
var productVariantCrashPoints = map[string]string{
	"create": "publish-owned-variant-initial-source",
	"update": "publish-owned-variant-source",
	"status": "publish-owned-variant-source",
	"attach": "settle-owned-variant-attached-parent",
	"remove": "publish-owned-variant-retirement",
}

func TestProductVariantNativeUnstartedClaimClosures(t *testing.T) {
	store := newTestStore(t)
	namespaceUID := newID()
	v := newProductVariant("claim-fixture", "name", "", "")
	operation, fence := newID(), newID()
	for _, sku := range []bool{false, true} {
		value := "name"
		if sku {
			value = "sku"
		}
		t.Run(value, func(t *testing.T) {
			applied, err := scylla.CloseInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, v, operation, fence)
			require.NoError(t, err)
			require.True(t, applied)
			applied, err = scylla.CloseInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, v, operation, fence)
			require.NoError(t, err)
			require.False(t, applied)
			require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, v, operation, fence), datastore.ErrConflict)
			other := *v
			other.UID = newID()
			require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, &other, newID(), newID()), datastore.ErrProjectionNotReady)
			pendingValue := value + "-pending"
			require.NoError(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, pendingValue, sku, v, operation, fence))
			owner := scylla.ProductVariantClaimOwnerForTest{VariantUID: v.UID, CreationTimestamp: v.CreationTimestamp, OperationID: operation, WriteFence: fence}
			closed, err := scylla.CompareProductVariantClaimReleaseForTest(t.Context(), store, namespaceUID, pendingValue, sku, owner)
			require.NoError(t, err)
			require.True(t, closed)
			require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, pendingValue, sku, v, operation, fence), datastore.ErrConflict)
		})
	}
}

func TestProductVariantNativeFrozenInitialClaimsRecovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{
		UID: newID(), Name: "variant-frozen-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	variant := newProductVariant(namespace.Name, "frozen", "sku-frozen", "")
	variant.Generation, variant.ResourceVersion = 7, "42"
	variant.Labels = map[string]string{"version": "original"}
	variant.Body = "ordinary full envelope"
	variant.Status = json.RawMessage(`{"ready":false}`)
	variant.OwnerReferences = json.RawMessage(`[{"uid":"other"}]`)
	request := datastore.ProductVariantNamespaceRequest{
		Identity:          datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
		CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
		OperationID: newID(), Kind: datastore.ProductVariantMutationCreate,
	}
	ops := first.(datastore.ProductVariantNamespaceStore)
	owner, err := ops.ReserveProductVariantNamespaceOperation(t.Context(), request)
	require.NoError(t, err)
	claims := first.(datastore.ProductVariantNamespaceInitialClaimsStore)
	frozen, err := claims.FreezeProductVariantNamespaceInitialClaims(t.Context(), *owner, variant)
	require.NoError(t, err)
	variant.Labels["version"] = "modified"
	require.Equal(t, "original", frozen.InitialCreate.Candidate.Labels["version"])
	reloaded, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.Equal(t, "original", reloaded.InitialCreate.Candidate.Labels["version"])
	require.Equal(t, int64(7), reloaded.InitialCreate.Candidate.Generation)
	require.Equal(t, "42", reloaded.InitialCreate.Candidate.ResourceVersion)
	require.JSONEq(t, `{"ready":false}`, string(reloaded.InitialCreate.Candidate.Status))
	require.JSONEq(t, `[{"uid":"other"}]`, string(reloaded.InitialCreate.Candidate.OwnerReferences))
	require.NoError(t, second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
		t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
	for _, entry := range []struct {
		value string
		sku   bool
	}{{variant.Name, false}, {variant.SKU, true}} {
		var operation string
		table, column := "product_variant_names_by_key", "name"
		if entry.sku {
			table, column = "product_variant_skus_by_key", "sku"
		}
		require.NoError(t, session.Query("SELECT operation_id FROM "+table+" WHERE namespace=? AND "+column+"=?",
			namespace.UID, entry.value).Consistency(gocql.Serial).Scan(&operation))
		require.Equal(t, "pv-claim-closed/v1/"+owner.OperationID, operation)
		require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), first, namespace.UID, entry.value,
			entry.sku, variant, owner.OperationID, owner.ReservationWriteFence), datastore.ErrConflict)
	}
	_, err = claims.FreezeProductVariantNamespaceInitialClaims(t.Context(), *owner, variant)
	require.ErrorIs(t, err, datastore.ErrConflict)
	var pending int64
	require.NoError(t, session.Query(`SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?`,
		mustTranslationUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&pending))
	require.Zero(t, pending)
}

func TestProductVariantNativeDelayedInitialClaimAfterRecovery(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{
		UID: newID(), Name: "variant-late-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	variant := newProductVariant(namespace.Name, "late", "sku-late", "")
	variant.Generation, variant.ResourceVersion = 7, "42"
	variant.Status = json.RawMessage(`{"ready":false}`)
	variant.OwnerReferences = json.RawMessage(`[{"uid":"other"}]`)
	identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID}
	ops := first.(datastore.ProductVariantNamespaceStore)
	owner, err := ops.ReserveProductVariantNamespaceOperation(t.Context(), datastore.ProductVariantNamespaceRequest{
		Identity: identity, CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
		OperationID: newID(), Kind: datastore.ProductVariantMutationCreate,
	})
	require.NoError(t, err)
	claims := first.(datastore.ProductVariantNamespaceInitialClaimsStore)
	owner, err = claims.FreezeProductVariantNamespaceInitialClaims(t.Context(), *owner, variant)
	require.NoError(t, err)
	digest, err := datastore.ProductVariantMutationDigest(owner.InitialCreate.Candidate)
	require.NoError(t, err)
	owner, err = first.(datastore.ProductVariantNamespaceMutationStore).FreezeProductVariantNamespaceMutation(t.Context(), *owner,
		datastore.ProductVariantMutationIntent{OperationID: owner.OperationID, Identity: identity,
			Kind: datastore.ProductVariantMutationCreate, NextResourceVersion: variant.ResourceVersion, CandidateDigest: digest})
	require.NoError(t, err)
	owner, err = first.(datastore.ProductVariantNamespaceSourceClockStore).FreezeProductVariantNamespaceSourceClock(t.Context(), *owner)
	require.NoError(t, err)
	owner, err = first.(datastore.ProductVariantNamespaceTargetStore).FreezeProductVariantNamespaceTarget(t.Context(), *owner)
	require.NoError(t, err)
	owner, err = first.(datastore.ProductVariantNamespaceTargetWriteStore).FreezeProductVariantNamespaceTargetWrite(t.Context(), *owner,
		datastore.TranslationTargetWriteIntent{ID: owner.OperationID, NextUID: variant.UID,
			SourceDigest: strings.Repeat("b", 64), CreationTimestamp: variant.CreationTimestamp})
	require.NoError(t, err)
	owner, err = ops.AdvanceProductVariantNamespaceOperation(t.Context(), *owner)
	require.NoError(t, err)
	restore := scylla.RunMutationBeforeForTest(first, "grant-owned-variant-initial-claim", func() {
		require.NoError(t, second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
			t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
	})
	err = claims.ReserveProductVariantNamespaceInitialClaims(t.Context(), *owner)
	restore()
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.ErrorIs(t, claims.ReserveProductVariantNamespaceInitialClaims(t.Context(), *owner), datastore.ErrConflict)
	closed, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantNamespaceClosed, closed.Phase)
	successor := *variant
	successor.UID = newID()
	next, err := second.(datastore.ProductVariantNamespaceStore).ReserveProductVariantNamespaceOperation(t.Context(),
		datastore.ProductVariantNamespaceRequest{
			Identity:          datastore.ProductVariantIdentity{Namespace: successor.Namespace, Name: successor.Name, UID: successor.UID},
			CreationTimestamp: successor.CreationTimestamp, ResourceVersion: successor.ResourceVersion,
			OperationID: newID(), Kind: datastore.ProductVariantMutationCreate,
		})
	require.NoError(t, err)
	next, err = second.(datastore.ProductVariantNamespaceInitialClaimsStore).FreezeProductVariantNamespaceInitialClaims(t.Context(), *next, &successor)
	require.NoError(t, err)
	require.Equal(t, variant.UID, next.InitialCreate.NameBefore.VariantUID)
	require.Equal(t, variant.UID, next.InitialCreate.SKUBefore.VariantUID)
	require.NoError(t, second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
		t.Context(), namespace.UID, next.Epoch, next.OperationID))
	require.ErrorIs(t, claims.ReserveProductVariantNamespaceInitialClaims(t.Context(), *owner), datastore.ErrConflict)
	require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), first, namespace.UID, variant.Name, false,
		variant, owner.OperationID, owner.ReservationWriteFence), datastore.ErrProjectionNotReady)
}

func TestProductVariantNativeFrozenInitialSourcePublication(t *testing.T) {
	for _, mode := range []string{"committed", "paged-owners", "delayed-after-recovery", "conflicting-claim", "conflicting-envelope"} {
		t.Run(mode, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{
				UID: newID(), Name: "variant-source-" + newID(), Tier: datastore.NamespaceTierOrganization,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), ResourceVersion: "1",
			}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			if mode == "committed" || mode == "paged-owners" {
				var generationErr error
				require.Eventually(t, func() bool {
					var ready bool
					ready, generationErr = scylla.AdvanceProductVariantProjectionGenerationForTest(t.Context(), first)
					return ready
				}, 45*time.Second, 200*time.Millisecond, "view build observation: %v", generationErr)
			}
			variant := newProductVariant(namespace.Name, "full", "sku-full", "shirt")
			variant.Generation, variant.ResourceVersion = 7, "42"
			variant.Spec = json.RawMessage(`{"sku":"sku-full","productRef":{"name":"shirt"}}`)
			variant.Status = json.RawMessage(`{"ready":false}`)
			variant.Body = "original body"
			variant.OwnerReferences = json.RawMessage(`[{"uid":"` + newID() + `","kind":"Category","blockOwnerDeletion":true}]`)
			if mode == "paged-owners" {
				references := make([]map[string]any, 17)
				for i := range references {
					references[i] = map[string]any{"uid": newID(), "kind": "Category", "blockOwnerDeletion": true}
				}
				raw, err := json.Marshal(references)
				require.NoError(t, err)
				variant.OwnerReferences = raw
			}
			identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID}
			ops := first.(datastore.ProductVariantNamespaceStore)
			owner, err := ops.ReserveProductVariantNamespaceOperation(t.Context(), datastore.ProductVariantNamespaceRequest{
				Identity: identity, CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
				OperationID: newID(), Kind: datastore.ProductVariantMutationCreate,
			})
			require.NoError(t, err)
			claims := first.(datastore.ProductVariantNamespaceInitialClaimsStore)
			owner, err = claims.FreezeProductVariantNamespaceInitialClaims(t.Context(), *owner, variant)
			require.NoError(t, err)
			digest, err := datastore.ProductVariantMutationDigest(owner.InitialCreate.Candidate)
			require.NoError(t, err)
			contentDigest, err := translation.TargetContentDigestStringSpec(t.Context(), variant.APIVersion, variant.Kind, string(variant.Spec), variant.Body)
			require.NoError(t, err)
			owner, err = first.(datastore.ProductVariantNamespaceMutationStore).FreezeProductVariantNamespaceMutation(t.Context(), *owner,
				datastore.ProductVariantMutationIntent{OperationID: owner.OperationID, Identity: identity,
					Kind: datastore.ProductVariantMutationCreate, NextResourceVersion: variant.ResourceVersion, CandidateDigest: digest})
			require.NoError(t, err)
			clock := first.(datastore.ProductVariantNamespaceSourceClockStore)
			owner, err = clock.FreezeProductVariantNamespaceSourceClock(t.Context(), *owner)
			require.NoError(t, err)
			owner, err = first.(datastore.ProductVariantNamespaceTargetStore).FreezeProductVariantNamespaceTarget(t.Context(), *owner)
			require.NoError(t, err)
			target := first.(datastore.ProductVariantNamespaceTargetWriteStore)
			owner, err = target.FreezeProductVariantNamespaceTargetWrite(t.Context(), *owner,
				datastore.TranslationTargetWriteIntent{ID: owner.OperationID, NextUID: variant.UID,
					SourceDigest: contentDigest, CreationTimestamp: variant.CreationTimestamp})
			require.NoError(t, err)
			owner, err = ops.AdvanceProductVariantNamespaceOperation(t.Context(), *owner)
			require.NoError(t, err)
			require.NoError(t, claims.ReserveProductVariantNamespaceInitialClaims(t.Context(), *owner))
			delayedClock, err := scylla.PrepareProductVariantNamespaceSourceClockForTest(t.Context(), first, *owner)
			require.NoError(t, err)
			require.NoError(t, clock.ReserveProductVariantNamespaceSourceClock(t.Context(), *owner))
			delayedTarget, err := scylla.PrepareProductVariantNamespaceTargetForTest(t.Context(), first, *owner)
			require.NoError(t, err)
			_, err = target.ReserveProductVariantNamespaceTarget(t.Context(), *owner)
			require.NoError(t, err)
			sourceWriter := first.(datastore.ProductVariantNamespaceInitialSourceStore)
			if mode == "delayed-after-recovery" {
				restore := scylla.RunMutationBeforeForTest(first, "publish-owned-variant-initial-source", func() {
					require.NoError(t, second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
						t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
				})
				err := sourceWriter.PublishProductVariantNamespaceInitialSource(t.Context(), *owner)
				restore()
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.ErrorIs(t, sourceWriter.PublishProductVariantNamespaceInitialSource(t.Context(), *owner), datastore.ErrConflict)
				var retired bool
				require.NoError(t, session.Query(`SELECT translation_retired FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, variant.Namespace, variant.CreationTimestamp,
					mustTranslationUUID(t, variant.UID)).Consistency(gocql.Serial).Scan(&retired))
				require.True(t, retired, "recovery must retain the source seal")
				return
			}
			require.NoError(t, sourceWriter.PublishProductVariantNamespaceInitialSource(t.Context(), *owner))
			require.NoError(t, sourceWriter.PublishProductVariantNamespaceInitialSource(t.Context(), *owner))
			var body, status, version, references string
			var generation int64
			require.NoError(t, session.Query(`SELECT body,status,resource_version,generation,owner_references FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, variant.Namespace, variant.CreationTimestamp,
				mustTranslationUUID(t, variant.UID)).Consistency(gocql.Serial).Scan(&body, &status, &version, &generation, &references))
			require.Equal(t, variant.Body, body)
			require.JSONEq(t, string(variant.Status), status)
			require.Equal(t, variant.ResourceVersion, version)
			require.Equal(t, variant.Generation, generation)
			require.JSONEq(t, string(variant.OwnerReferences), references)
			recovery := second.(datastore.ProductVariantNamespaceStore)
			if mode == "conflicting-envelope" {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET body=? WHERE namespace=?
					AND creation_timestamp=? AND uid=?`, "changed", variant.Namespace, variant.CreationTimestamp,
					mustTranslationUUID(t, variant.UID)).Exec())
				err := recovery.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				require.ErrorIs(t, err, datastore.ErrConflict)
				recovering, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantNamespaceRecovering, recovering.Phase)
				require.NoError(t, session.Query(`SELECT body FROM product_variants_by_key WHERE namespace=?
					AND creation_timestamp=? AND uid=?`, variant.Namespace, variant.CreationTimestamp,
					mustTranslationUUID(t, variant.UID)).Consistency(gocql.Serial).Scan(&body))
				require.Equal(t, "changed", body)
				return
			}
			if mode == "conflicting-claim" {
				otherFence := newID()
				require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET write_fence=?
					WHERE namespace=? AND name=?`, otherFence, namespace.UID, variant.Name).Exec())
				err := recovery.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				require.ErrorIs(t, err, datastore.ErrConflict)
				recovering, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantNamespaceRecovering, recovering.Phase)
				var currentFence string
				require.NoError(t, session.Query(`SELECT write_fence FROM product_variant_names_by_key
					WHERE namespace=? AND name=?`, namespace.UID, variant.Name).Consistency(gocql.Serial).Scan(&currentFence))
				require.Equal(t, otherFence, currentFence)
				return
			}
			if mode == "paged-owners" {
				restore := scylla.FailMutationAfterForTest(second, "advance-owned-variant-owner-publication")
				err := recovery.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				restore()
				require.ErrorContains(t, err, "injected failure")
				progress, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantNamespaceRecovering, progress.Phase)
				require.NotNil(t, progress.OwnerPublication)
				require.Equal(t, 16, progress.OwnerPublication.Next)
				var attempts int
				for ; attempts < 10; attempts++ {
					err = recovery.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
					if err == nil {
						break
					}
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				}
				require.NoError(t, err)
				require.Less(t, attempts, 10)
				closed, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantNamespaceClosed, closed.Phase)
				require.Equal(t, 17, closed.OwnerPublication.Next)
				require.Equal(t, 17, closed.OwnerPublication.Verified)
				return
			}
			for _, step := range []string{"close-owned-variant-initial-source", "publish-owned-status-target",
				"close-owned-target-pending", "retire-owned-target-discovery", "own-variant-initial-claim",
				"publish-owned-variant-initial-uid", "publish-owned-variant-owner-reference", "close-owned-variant-initial-clock"} {
				restore := scylla.FailMutationAfterForTest(second, step)
				err = recovery.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				restore()
				require.ErrorContains(t, err, "injected failure", "step %s", step)
				recovering, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantNamespaceRecovering, recovering.Phase)
				require.ErrorIs(t, sourceWriter.PublishProductVariantNamespaceInitialSource(t.Context(), *owner), datastore.ErrConflict)
			}
			restore := scylla.FailMutationAfterForTest(second, "release-owned-variant-initial-namespace")
			err = recovery.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
			restore()
			require.ErrorContains(t, err, "injected failure")
			require.NoError(t, recovery.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
			closed, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantNamespaceClosed, closed.Phase)
			require.ErrorIs(t, delayedClock(), datastore.ErrConflict)
			_, err = delayedTarget()
			require.ErrorIs(t, err, datastore.ErrConflict)
			require.ErrorIs(t, claims.ReserveProductVariantNamespaceInitialClaims(t.Context(), *owner), datastore.ErrConflict)
		})
	}
}

func TestProductVariantNativeCancelledInitialClaimClosure(t *testing.T) {
	store := newTestStore(t)
	namespaceUID := newID()
	for _, sku := range []bool{false, true} {
		name := "cancel-name"
		value := name
		if sku {
			name, value = "cancel-sku-name", "cancel-sku"
		}

		t.Run(value, func(t *testing.T) {
			v := newProductVariant("claim-fixture", name, "", "")
			owner := scylla.ProductVariantClaimOwnerForTest{
				VariantUID: v.UID, CreationTimestamp: v.CreationTimestamp, OperationID: newID(), WriteFence: newID(),
			}
			require.NoError(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, name, false, v, owner.OperationID, owner.WriteFence))
			if sku {
				require.NoError(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, true, v, owner.OperationID, owner.WriteFence))
			}
			sealed, err := scylla.SealProductVariantInitialSourceForTest(t.Context(), store, v.Namespace, namespaceUID, name, owner)
			require.NoError(t, err)
			require.True(t, sealed)
			identity := datastore.ProductVariantIdentity{Namespace: v.Namespace, Name: name, UID: v.UID}
			closed, err := scylla.ReleaseCancelledProductVariantInitialClaimForTest(t.Context(), store, identity, namespaceUID, value, sku, owner)
			require.NoError(t, err)
			require.True(t, closed)
			closed, err = scylla.ReleaseCancelledProductVariantInitialClaimForTest(t.Context(), store, identity, namespaceUID, value, sku, owner)
			require.NoError(t, err)
			require.True(t, closed)
			current, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), store, namespaceUID, value, sku)
			require.NoError(t, err)
			require.True(t, current.Closed)
			require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, v, owner.OperationID, owner.WriteFence), datastore.ErrConflict)
			require.ErrorIs(t, scylla.MarkProductVariantClaimOwnedForTest(t.Context(), store, namespaceUID, value, sku, owner), datastore.ErrConflict)
		})
	}
}

func TestProductVariantNativeRetainedClaimGenerations(t *testing.T) {
	store := newTestStore(t)
	namespaceUID := newID()
	for _, sku := range []bool{false, true} {
		value := "generation-name"
		if sku {
			value = "generation-sku"
		}
		t.Run(value, func(t *testing.T) {
			old := newProductVariant("claim-fixture", "old", "", "")
			middle := newProductVariant("claim-fixture", "middle", "", "")
			next := newProductVariant("claim-fixture", "next", "", "")
			oldOwner := scylla.ProductVariantClaimOwnerForTest{VariantUID: old.UID, CreationTimestamp: old.CreationTimestamp, OperationID: newID(), WriteFence: newID()}
			middleOwner := scylla.ProductVariantClaimOwnerForTest{VariantUID: middle.UID, CreationTimestamp: middle.CreationTimestamp, OperationID: newID(), WriteFence: newID()}
			nextOwner := scylla.ProductVariantClaimOwnerForTest{VariantUID: next.UID, CreationTimestamp: next.CreationTimestamp, OperationID: newID(), WriteFence: newID()}
			closed, err := scylla.CloseInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, old, oldOwner.OperationID, oldOwner.WriteFence)
			require.NoError(t, err)
			require.True(t, closed)
			require.NoError(t, scylla.ReplaceRetainedVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, middleOwner, oldOwner, false))
			require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, old, oldOwner.OperationID, oldOwner.WriteFence), datastore.ErrAlreadyExists)
			closed, err = scylla.CompareProductVariantClaimReleaseForTest(t.Context(), store, namespaceUID, value, sku, middleOwner)
			require.NoError(t, err)
			require.True(t, closed)
			require.NoError(t, scylla.ReplaceRetainedVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, nextOwner, middleOwner, false))
			closed, err = scylla.CompareProductVariantClaimReleaseForTest(t.Context(), store, namespaceUID, value, sku, nextOwner)
			require.NoError(t, err)
			require.True(t, closed)
			require.ErrorIs(t, scylla.ReplaceRetainedVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, middleOwner, oldOwner, false), datastore.ErrConflict)
			require.ErrorIs(t, scylla.ReserveInitialVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, old, oldOwner.OperationID, oldOwner.WriteFence), datastore.ErrProjectionNotReady)
		})
	}
}
