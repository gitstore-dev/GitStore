// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestProductVariantNativeLegacyWriteIngressWithoutHandoff(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := "ingress-" + uuid.NewString()
	require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
	}))
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: namespace, Name: "legacy-ingress", ResourceVersion: "1",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Spec: json.RawMessage(`{}`),
	}
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	variant.ResourceVersion = "2"
	require.NoError(t, second.UpdateProductVariant(t.Context(), variant, "1"))
	require.NoError(t, second.DeleteProductVariantWithResourceVersion(t.Context(), variant.UID, "2"))
	variant.UID, variant.Name, variant.ResourceVersion = uuid.NewString(), "unversioned-ingress", "1"
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	require.NoError(t, second.DeleteProductVariant(t.Context(), variant.UID))
}

func TestProductVariantNativeDelayedLegacyWritesRespectBarrier(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace := "delayed-ingress-" + uuid.NewString()
	require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
	}))
	cases := []struct {
		operation, step string
		variant         *datastore.ProductVariant
	}{
		{operation: "create", step: "write-authoritative"},
		{operation: "create", step: "publish-target-source"},
		{operation: "update", step: "update-authoritative"},
		{operation: "delete", step: "delete-authoritative"},
		{operation: "delete", step: "retire-target-source"},
	}
	for i := range cases {
		cases[i].variant = &datastore.ProductVariant{
			UID: uuid.NewString(), Namespace: namespace, Name: "delayed-" + uuid.NewString(),
			CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			UpdateTimestamp:   time.Now().UTC().Truncate(time.Millisecond),
			ResourceVersion:   "1", APIVersion: "catalog.gitstore.dev/v1beta1",
			Kind: "ProductVariant", Generation: 1, Spec: json.RawMessage(`{}`), Body: "{}",
			Status: json.RawMessage(`{}`), OwnerReferences: json.RawMessage(`[]`),
		}
		if cases[i].operation != "create" {
			require.NoError(t, first.CreateProductVariant(t.Context(), cases[i].variant))
		}
	}
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	worker := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	var generation map[string]any
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), &generation))
		return generation["Phase"] == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	barrier := map[string]any{
		"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"], "Coverage": generation["Coverage"],
		"Epoch": uuid.NewString(), "Phase": "QUIESCING",
	}
	for _, table := range []string{"product_variants_by_namespace", "product_variants_by_key"} {
		var id, version gocql.UUID
		require.NoError(t, session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
			generation["Keyspace"], table).Scan(&id))
		require.NoError(t, session.Query(`SELECT version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name=?`,
			generation["Keyspace"], table).Scan(&version))
		prefix := "Source"
		if table == "product_variants_by_key" {
			prefix = "Target"
		}
		barrier[prefix+"ID"], barrier[prefix+"Version"] = id.String(), version.String()
	}
	raw, err := json.Marshal(barrier)
	require.NoError(t, err)
	for _, test := range cases {
		t.Run(test.operation+" "+test.step, func(t *testing.T) {
			variant := test.variant
			read := func() (string, error) {
				var source string
				err := session.Query(`SELECT JSON * FROM product_variants_by_namespace
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					variant.Namespace, variant.CreationTimestamp, gocql.UUID(uuid.MustParse(variant.UID))).Scan(&source)
				return source, err
			}
			var before string
			if test.operation != "create" {
				before, err = read()
				require.NoError(t, err)
			}
			t.Cleanup(func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			})
			intercepted := false
			restore := scylla.RunMutationBeforeForTest(second, test.step, func() {
				intercepted = true
				require.NoError(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), first, string(raw)))
			})
			defer restore()
			switch test.operation {
			case "create":
				err = second.CreateProductVariant(t.Context(), variant)
			case "update":
				variant.ResourceVersion = "2"
				err = second.UpdateProductVariant(t.Context(), variant, "1")
			case "delete":
				err = second.DeleteProductVariantWithResourceVersion(t.Context(), variant.UID, "1")
			}
			require.True(t, intercepted, "the writer already passed ingress before the barrier appeared")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			current, readErr := read()
			if test.operation == "create" {
				require.ErrorIs(t, readErr, gocql.ErrNotFound)
				_, err := first.GetProductVariant(t.Context(), variant.UID)
				require.ErrorIs(t, err, datastore.ErrNotFound, "failed preparation retains existing UID compensation")
				_, err = first.GetProductVariantByName(t.Context(), variant.Namespace, variant.Name)
				require.ErrorIs(t, err, datastore.ErrNotFound)
			} else {
				require.NoError(t, readErr)
				require.Equal(t, before, current, "a delayed writer cannot change retained authority")
				var owner gocql.UUID
				require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_name WHERE namespace=? AND name=?`,
					variant.Namespace, variant.Name).Scan(&owner))
				require.Equal(t, gocql.UUID(uuid.MustParse(variant.UID)), owner, "held authority retains its name locator")
			}
		})
	}
}

func TestProductVariantNativeQuiescenceDiscoversSourceClocks(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	beginQuiescence := prepareProductVariantNativeQuiescence(t, first, session)
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantRetainedClockDrain"
	call := func(store datastore.Datastore) error {
		return store.(datastore.TranslationTargetMaintenanceCapable).
			TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	namespace, uid := "missing-clock-namespace-"+uuid.NewString(), uuid.New()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	owner, err := json.Marshal(map[string]any{
		"Namespace": namespace, "Kind": "ProductVariant", "Name": "unissued",
		"APIVersion": "catalog.gitstore.dev/v1beta1", "UID": uid.String(),
		"CreationTimestamp": birth, "Creating": true, "NextIdentity": "{}",
	})
	require.NoError(t, err)
	require.NoError(t, session.Query(`INSERT INTO translation_target_mutations_by_namespace
		(namespace,translation_epoch,translation_owner,translation_coverage_epoch) VALUES (?,?,?,?)`,
		namespace, uuid.NewString(), string(owner), uuid.Nil.String()).Exec())
	var token int64
	require.NoError(t, session.Query(`SELECT token(namespace) FROM translation_target_mutations_by_namespace WHERE namespace=?`,
		namespace).Scan(&token))
	shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
	read := func(selected string) map[string]any {
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, selected, root).Scan(&raw))
		var work map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &work))
		return work
	}
	write := func(selected string, work map[string]any) {
		raw, err := json.Marshal(work)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=?`, string(raw), selected, root).Exec())
	}
	selectShard := func() {
		anchor := read(scope)
		anchor["Shard"] = shard
		write(scope, anchor)
	}
	readClock := func() [3]string {
		var clock [3]string
		require.NoError(t, session.Query(`SELECT translation_epoch,translation_owner,translation_coverage_epoch
			FROM translation_target_mutations_by_namespace WHERE namespace=?`, namespace).
			Consistency(gocql.Serial).Scan(&clock[0], &clock[1], &clock[2]))
		return clock
	}
	before := readClock()
	beginQuiescence()
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	selectShard()
	restore := scylla.FailMutationAfterForTest(first, "advance-retained-variant-drain-anchor")
	require.Error(t, call(first))
	restore()
	require.NotEqual(t, float64(shard), read(scope)["Shard"], "accepted scheduling survives a lost response before work")
	require.Equal(t, before, readClock())
	selectShard()
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	laneScope := fmt.Sprintf("%s/%02d", scope, shard)
	lane := read(laneScope)
	require.Equal(t, namespace, lane["Namespace"], "physical discovery must precede cancellation without a Namespace row")
	require.Equal(t, float64(1), lane["ObservationVersion"])
	require.Equal(t, float64(0), lane["Observations"], "discovery alone cannot record a quiet clock")
	require.Empty(t, lane["ObservationDigest"])
	require.Equal(t, before, readClock(), "discovery does not revoke source permission")
	var retired bool
	require.ErrorIs(t, session.Query(`SELECT retired FROM translation_target_tombstones_by_uid WHERE kind='ProductVariant' AND uid=?`,
		gocql.UUID(uid)).Scan(&retired), gocql.ErrNotFound)
	selectShard()
	restore = scylla.FailMutationAfterForTest(first, "advance-retained-variant-drain-lane")
	require.Error(t, call(first))
	restore()
	quiet := readClock()
	require.Empty(t, quiet[1], "the existing conditional cancellation protocol settles the admitted clock")
	var retiredAt int64
	require.NoError(t, session.Query(`SELECT retired,writetime(retired) FROM translation_target_tombstones_by_uid
		WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&retired, &retiredAt))
	require.True(t, retired)
	require.Empty(t, read(laneScope)["Namespace"], "accepted cursor consumption survives a lost response")
	observed := read(laneScope)
	require.Equal(t, float64(1), observed["Observations"], "accepted quiet observation survives a lost response")
	require.Len(t, observed["ObservationDigest"], 64)
	require.NotEmpty(t, observed["ScanStartedAt"])
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	var retriedAt int64
	require.NoError(t, session.Query(`SELECT writetime(retired) FROM translation_target_tombstones_by_uid
		WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&retriedAt))
	require.Equal(t, retiredAt, retriedAt, "independent retry does not rewrite accepted cancellation")
	require.Equal(t, observed["Observations"], read(laneScope)["Observations"], "retry cannot count accepted clock consumption twice")
	require.Equal(t, observed["ObservationDigest"], read(laneScope)["ObservationDigest"])
	lane = read(laneScope)
	lane["Namespace"] = namespace
	write(laneScope, lane)
	selectShard()
	restore = scylla.RunMutationBeforeForTest(first, "advance-retained-variant-drain-lane", func() {
		require.NoError(t, session.Query(`UPDATE translation_target_mutations_by_namespace SET translation_owner='{'
			WHERE namespace=?`, namespace).Exec())
	})
	require.ErrorIs(t, call(first), datastore.ErrConflict)
	restore()
	require.Equal(t, namespace, read(laneScope)["Namespace"], "late owner drift retains discovered work")
	require.Equal(t, observed["Observations"], read(laneScope)["Observations"])
	require.Equal(t, observed["ObservationDigest"], read(laneScope)["ObservationDigest"], "late drift must not publish an observation")
	require.NotEqual(t, float64(shard), read(scope)["Shard"], "held work cannot monopolize shard scheduling")
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrRepairRequired)
	require.Equal(t, "{", readClock()[1], "malformed clock ownership remains protected")
	require.NoError(t, session.Query(`UPDATE translation_target_mutations_by_namespace SET translation_owner=''
		WHERE namespace=?`, namespace).Exec())
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.Empty(t, read(laneScope)["Namespace"])
	require.NoError(t, session.Query(`SELECT writetime(retired) FROM translation_target_tombstones_by_uid
		WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&retriedAt))
	require.Equal(t, retiredAt, retriedAt)
	for _, kind := range []string{"Collection", "ProductVariant"} {
		lane = read(laneScope)
		lane["Namespace"] = namespace
		write(laneScope, lane)
		selectShard()
		var heldOwner map[string]any
		require.NoError(t, json.Unmarshal(owner, &heldOwner))
		heldOwner["Kind"] = kind
		expected := datastore.ErrProjectionNotReady
		if kind == "ProductVariant" {
			heldOwner["FuturePermission"] = true
			expected = datastore.ErrRepairRequired
		}
		heldRaw, err := json.Marshal(heldOwner)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_mutations_by_namespace SET translation_owner=?
			WHERE namespace=?`, string(heldRaw), namespace).Exec())
		before := readClock()
		require.ErrorIs(t, call(second), expected)
		require.Equal(t, before, readClock(), "foreign and unknown permission must not be revoked")
		require.Equal(t, namespace, read(laneScope)["Namespace"])
		require.NotEqual(t, float64(shard), read(scope)["Shard"])
	}
	require.NoError(t, session.Query(`UPDATE translation_target_mutations_by_namespace SET translation_owner=''
		WHERE namespace=?`, namespace).Exec())
	legacy := read(laneScope)
	for _, field := range []string{"ObservationVersion", "Observations", "ObservationDigest", "ScanStartedAt"} {
		delete(legacy, field)
	}
	legacy["Namespace"], legacy["Exhausted"], legacy["LastScan"] = "", false, time.Time{}
	legacy["Cursor"] = []byte("pre-observation-page")
	write(laneScope, legacy)
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	restarted := read(laneScope)
	require.Equal(t, float64(1), restarted["ObservationVersion"])
	require.Equal(t, float64(0), restarted["Observations"], "legacy progress must restart rather than impersonate a complete observed scan")
	require.Empty(t, restarted["ObservationDigest"])
	require.Equal(t, namespace, restarted["Namespace"], "legacy paging state must not be reused")
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	restarted = read(laneScope)
	require.Equal(t, float64(1), restarted["Observations"])
	restarted["Cursor"], restarted["Exhausted"], restarted["LastScan"] = []byte("discard-counted-page"), false, time.Time{}
	write(laneScope, restarted)
	selectShard()
	before = readClock()
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	restarted = read(laneScope)
	require.Equal(t, float64(0), restarted["Observations"], "rejected paging state discards the old scan's observations")
	require.Empty(t, restarted["ObservationDigest"])
	require.Empty(t, restarted["Cursor"])
	require.Equal(t, before, readClock())
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	restarted = read(laneScope)
	require.Equal(t, float64(1), restarted["Observations"])
	restarted["ObservationVersion"] = float64(2)
	write(laneScope, restarted)
	selectShard()
	before = readClock()
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	require.Equal(t, restarted, read(laneScope), "future observed progress remains protected")
	require.Equal(t, before, readClock())
	for _, copyScope := range []string{"ProductVariantRetainedCopySchedule", "ProductVariantRetainedCopyTraversal",
		"ProductVariantRetainedIdentityTraversal", "ProductVariantRetainedLifecycleTraversal", "ProductVariantRetainedClaimsTraversal"} {
		var cursor string
		require.ErrorIs(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, copyScope, root).Scan(&cursor), gocql.ErrNotFound)
	}
}

func TestProductVariantNativeQuiescenceDiscoversNamespaceFences(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	beginQuiescence := prepareProductVariantNativeQuiescence(t, first, session)
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantRetainedNamespaceDrain"
	namespaceUID := gocql.UUID(uuid.New())
	require.NoError(t, session.Query(`INSERT INTO namespace_catalog_fences_by_uid
		(uid,epoch,pending) VALUES (?,1,0)`, namespaceUID).Exec())
	var token int64
	require.NoError(t, session.Query(`SELECT token(uid) FROM namespace_catalog_fences_by_uid WHERE uid=?`,
		namespaceUID).Scan(&token))
	shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
	call := func(store datastore.Datastore) error {
		return store.(datastore.TranslationTargetMaintenanceCapable).
			TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	read := func(selected string) map[string]any {
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope=? AND namespace_uid=?`, selected, root).Scan(&raw))
		var work map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &work))
		return work
	}
	write := func(selected string, work map[string]any) {
		raw, err := json.Marshal(work)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
		WHERE scope=? AND namespace_uid=?`, string(raw), selected, root).Exec())
	}
	selectShard := func() {
		anchor := read(scope)
		anchor["Shard"] = shard
		write(scope, anchor)
	}
	beginQuiescence()
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	selectShard()
	restore := scylla.FailMutationAfterForTest(first, "advance-retained-variant-namespace-drain-anchor")
	require.Error(t, call(first))
	restore()
	require.NotEqual(t, float64(shard), read(scope)["Shard"], "accepted Namespace scheduling survives a lost response before work")
	selectShard()
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	laneScope := fmt.Sprintf("%s/%02d", scope, shard)
	lane := read(laneScope)
	require.Equal(t, namespaceUID.String(), lane["NamespaceUID"], "physical discovery must precede recovery without a Namespace resource")
	require.Equal(t, float64(0), lane["Observations"])
	require.Empty(t, lane["ObservationDigest"])
	selectShard()
	restore = scylla.FailMutationAfterForTest(first, "advance-retained-variant-namespace-drain-lane")
	require.Error(t, call(first))
	restore()
	observed := read(laneScope)
	require.Empty(t, observed["NamespaceUID"])
	require.Equal(t, float64(1), observed["Observations"], "quiet fence consumption must survive a lost response")
	require.Len(t, observed["ObservationDigest"], 64)
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.Equal(t, observed["Observations"], read(laneScope)["Observations"], "independent retry cannot count accepted consumption twice")
	require.Equal(t, observed["ObservationDigest"], read(laneScope)["ObservationDigest"])
	lane = read(laneScope)
	lane["NamespaceUID"] = namespaceUID.String()
	write(laneScope, lane)
	selectShard()
	restore = scylla.RunMutationBeforeForTest(first, "advance-retained-variant-namespace-drain-lane", func() {
		require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET epoch=2,pending=1 WHERE uid=?`,
			namespaceUID).Exec())
	})
	require.ErrorIs(t, call(first), datastore.ErrConflict)
	restore()
	require.Equal(t, lane, read(laneScope), "late generic reservation must not publish quiet evidence")
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrRepairRequired, "generic pending ownership must not be released as Variant work")
	var pending int64
	require.NoError(t, session.Query(`SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?`,
		namespaceUID).Scan(&pending))
	require.Equal(t, int64(1), pending)
	require.Equal(t, lane, read(laneScope))
	require.NotEqual(t, float64(shard), read(scope)["Shard"], "held evidence must not monopolize scheduling")
	require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=0,owner_operation='{'
		WHERE uid=?`, namespaceUID).Exec())
	selectShard()
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	require.Equal(t, lane, read(laneScope), "malformed ownership must remain protected")
	require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET owner_operation=null WHERE uid=?`,
		namespaceUID).Exec())
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.Equal(t, float64(2), read(laneScope)["Observations"])
	lane = read(laneScope)
	lane["Cursor"], lane["Exhausted"], lane["LastScan"] = []byte("invalid-namespace-page"), false, time.Time{}
	write(laneScope, lane)
	selectShard()
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	restarted := read(laneScope)
	require.Equal(t, float64(0), restarted["Observations"], "invalid Namespace paging must restart scan evidence")
	require.Empty(t, restarted["ObservationDigest"])
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	lane = read(laneScope)
	require.Equal(t, float64(1), lane["Observations"])
	lane["NamespaceUID"], lane["ObservationVersion"] = namespaceUID.String(), float64(2)
	write(laneScope, lane)
	selectShard()
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	require.Equal(t, lane, read(laneScope), "future Namespace observations must not be reset or consumed")
	lane["ObservationVersion"] = float64(1)
	write(laneScope, lane)
	selectShard()
	restore = scylla.RunMutationBeforeForTest(first, "advance-retained-variant-namespace-drain-lane", func() {
		require.NoError(t, session.Query(`ALTER TABLE namespace_catalog_fences_by_uid ADD retained_census_probe text`).Exec())
	})
	require.ErrorIs(t, call(first), datastore.ErrConflict)
	restore()
	require.Equal(t, lane, read(laneScope), "late Namespace schema change must not qualify old evidence")
	require.NoError(t, session.Query(`SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?`,
		namespaceUID).Scan(&pending))
	require.Zero(t, pending)
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	anchor := read(scope)
	require.NotEqual(t, lane["FenceVersion"], anchor["FenceVersion"], "new schema must restart bound traversal")
	selectShard()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	restarted = read(laneScope)
	require.Equal(t, anchor["FenceVersion"], restarted["FenceVersion"])
	require.Equal(t, float64(0), restarted["Observations"], "new-schema discovery cannot inherit old observations")
	require.Empty(t, restarted["ObservationDigest"])
	var cursor string
	require.ErrorIs(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='ProductVariantRetainedCopySchedule' AND namespace_uid=?`, root).Scan(&cursor), gocql.ErrNotFound)
}

func TestProductVariantNativeQuiescenceDiscoversRelationHeads(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	begin := prepareProductVariantNativeQuiescence(t, first, session)
	parent, original, candidate := nativeProductVariantParentUpdateFixture(t, first)
	pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
	require.NoError(t, err)
	restore := scylla.FailMutationBeforeForTest(first, "finish-parent-update")
	_, err = scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
	restore()
	require.ErrorContains(t, err, "injected failure")
	head := &datastore.ProductVariantRelationHead{Key: datastore.ProductVariantRelationKey{
		NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	shardFor := func(key datastore.ProductVariantRelationKey) int {
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid) FROM product_variant_relation_heads_by_product
			WHERE namespace_uid=? AND product_uid=?`, mustTranslationUUID(t, key.NamespaceUID), mustTranslationUUID(t, key.ProductUID)).Scan(&token))
		return int((uint64(token) ^ (uint64(1) << 63)) >> 58)
	}
	shard, parentShard := shardFor(head.Key), shardFor(original.Key)
	for attempts := 0; shard == parentShard && attempts < 16; attempts++ {
		require.NoError(t, session.Query(`DELETE FROM product_variant_relation_heads_by_product WHERE namespace_uid=? AND product_uid=?`,
			mustTranslationUUID(t, head.Key.NamespaceUID), mustTranslationUUID(t, head.Key.ProductUID)).Exec())
		head.Key.ProductUID = uuid.NewString()
		require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
		shard = shardFor(head.Key)
	}
	require.NotEqual(t, parentShard, shard)
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantRetainedRelationDrain"
	call := func(store datastore.Datastore) error {
		return store.(datastore.TranslationTargetMaintenanceCapable).
			TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	read := func(selected string) map[string]any {
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, selected, root).Scan(&raw))
		var work map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &work))
		return work
	}
	write := func(selected string, work map[string]any) {
		raw, err := json.Marshal(work)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=?`, string(raw), selected, root).Exec())
	}
	selectShard := func(selected int) {
		anchor := read(scope)
		anchor["Shard"] = selected
		write(scope, anchor)
	}
	begin()
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	selectShard(shard)
	restore = scylla.FailMutationAfterForTest(first, "advance-retained-variant-relation-drain-anchor")
	require.Error(t, call(first))
	restore()
	require.NotEqual(t, float64(shard), read(scope)["Shard"], "accepted scheduling survives a lost response before work")
	selectShard(shard)
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	laneScope := fmt.Sprintf("%s/%02d", scope, shard)
	lane := read(laneScope)
	key := map[string]any{"namespaceUID": head.Key.NamespaceUID, "productUID": head.Key.ProductUID}
	require.Equal(t, key, lane["Key"], "physical orphan-head discovery precedes consumption")
	require.Equal(t, float64(0), lane["Observations"])
	selectShard(shard)
	restore = scylla.FailMutationAfterForTest(first, "advance-retained-variant-relation-drain-lane")
	require.Error(t, call(first))
	restore()
	observed := read(laneScope)
	require.Nil(t, observed["Key"])
	require.Equal(t, float64(1), observed["Observations"])
	require.Len(t, observed["ObservationDigest"], 64)
	selectShard(shard)
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.Equal(t, observed["ObservationDigest"], read(laneScope)["ObservationDigest"])
	lane = read(laneScope)
	lane["Key"] = key
	write(laneScope, lane)
	selectShard(shard)
	restore = scylla.RunMutationBeforeForTest(first, "advance-retained-variant-relation-drain-lane", func() {
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET epoch=2
			WHERE namespace_uid=? AND product_uid=?`, mustTranslationUUID(t, head.Key.NamespaceUID), mustTranslationUUID(t, head.Key.ProductUID)).Exec())
	})
	require.ErrorIs(t, call(first), datastore.ErrConflict)
	restore()
	require.Equal(t, lane, read(laneScope), "late head drift cannot publish quiet evidence")
	selectShard(shard)
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	lane = read(laneScope)
	lane["Key"] = key
	write(laneScope, lane)
	require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket='unqualified'
		WHERE namespace_uid=? AND product_uid=?`, mustTranslationUUID(t, head.Key.NamespaceUID), mustTranslationUUID(t, head.Key.ProductUID)).Exec())
	selectShard(shard)
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	require.Equal(t, lane, read(laneScope), "unqualified pending markers cannot count as quiet authority")
	require.NotEqual(t, float64(shard), read(scope)["Shard"], "held authority does not monopolize scheduling")
	require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket=null
		WHERE namespace_uid=? AND product_uid=?`, mustTranslationUUID(t, head.Key.NamespaceUID), mustTranslationUUID(t, head.Key.ProductUID)).Exec())
	selectShard(shard)
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	lane = read(laneScope)
	lane["Key"], lane["ObservationVersion"] = key, float64(2)
	write(laneScope, lane)
	selectShard(shard)
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	require.Equal(t, lane, read(laneScope), "future observations remain protected")
	lane["ObservationVersion"] = float64(1)
	lane["Key"], lane["Cursor"], lane["Exhausted"], lane["LastScan"] = nil, []byte("invalid-relation-page"), false, time.Time{}
	write(laneScope, lane)
	selectShard(shard)
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	restarted := read(laneScope)
	require.Zero(t, restarted["Observations"])
	require.Empty(t, restarted["ObservationDigest"])
	selectShard(parentShard)
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	parentScope := fmt.Sprintf("%s/%02d", scope, parentShard)
	require.Equal(t, map[string]any{"namespaceUID": original.Key.NamespaceUID, "productUID": original.Key.ProductUID}, read(parentScope)["Key"])
	selectShard(parentShard)
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, original.Key)
	require.NoError(t, err)
	require.Empty(t, settled.OperationID)
	require.Equal(t, "8", settled.ResourceVersion)
	require.Equal(t, float64(1), read(parentScope)["Observations"], "physical discovery reuses actual interrupted-parent recovery")
	selectShard(shard)
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	lane = read(laneScope)
	require.Equal(t, key, lane["Key"])
	selectShard(shard)
	restore = scylla.RunMutationBeforeForTest(first, "advance-retained-variant-relation-drain-lane", func() {
		require.NoError(t, session.Query(`ALTER TABLE product_variant_relation_heads_by_product ADD retained_relation_probe text`).Exec())
	})
	require.ErrorIs(t, call(first), datastore.ErrConflict)
	restore()
	require.Equal(t, lane, read(laneScope))
	selectShard(shard)
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.NotEqual(t, lane["HeadVersion"], read(scope)["HeadVersion"])
	selectShard(shard)
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.Equal(t, float64(0), read(laneScope)["Observations"])
	anchorBefore, laneBefore := read(scope), read(laneScope)
	window := read("ProductVariantRetainedCopy")
	now := time.Now().UTC().Truncate(time.Millisecond)
	window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
	window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
	write("ProductVariantRetainedCopy", window)
	require.NoError(t, scylla.RecoverProductVariantParentMaintenanceForTest(t.Context(), second))
	require.Equal(t, anchorBefore, read(scope), "COPY cannot advance retained relation scheduling")
	require.Equal(t, laneBefore, read(laneScope), "COPY cannot consume retained relation evidence")
	window["Version"] = float64(2)
	write("ProductVariantRetainedCopy", window)
	require.ErrorIs(t, scylla.RecoverProductVariantParentMaintenanceForTest(t.Context(), first), datastore.ErrRepairRequired)
	require.Equal(t, anchorBefore, read(scope))
	require.Equal(t, laneBefore, read(laneScope))
	var cursor string
	require.ErrorIs(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='ProductVariantRetainedCopySchedule' AND namespace_uid=?`, root).Scan(&cursor), gocql.ErrNotFound)
}

func TestProductVariantNativeQuiescenceObservesCDCFrontier(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	begin := prepareProductVariantNativeQuiescence(t, first, session)
	journal := first.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	lease, acquired, err := journal.AcquireLease(t.Context(), "retained-cdc", time.Now().UTC(), 5*time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, journal.ReleaseLease(context.WithoutCancel(t.Context()), lease)) })
	bounds, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	var controlRaw string
	begin()
	require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&controlRaw))
	var control map[string]any
	require.NoError(t, json.Unmarshal([]byte(controlRaw), &control))
	position := map[string]any{"Version": 1, "Keyspace": control["Keyspace"], "Table": "product_variants_by_namespace",
		"ID": control["SourceID"], "SchemaVersion": control["SourceVersion"], "Epoch": bounds.Epoch}
	through := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Second)
	publish := func() {
		raw, err := json.Marshal(position)
		require.NoError(t, err)
		require.NoError(t, journal.SaveProgress(t.Context(), lease, datastore.ResourceCDCProgress{
			Source: "ProductVariant", StreamID: "__variant_table_read_frontier__", Position: raw, UpdatedAt: through,
		}))
	}
	const scope = "ProductVariantRetainedCDCObservation"
	call := func(store datastore.Datastore) error {
		return store.(datastore.TranslationTargetMaintenanceCapable).
			TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	read := func() map[string]any {
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
		var work map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &work))
		return work
	}
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	var raw string
	require.ErrorIs(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw), gocql.ErrNotFound, "missing progress cannot create positive evidence")
	publish()
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	initial := read()
	require.Equal(t, bounds.Epoch, initial["Epoch"])
	require.Equal(t, control["SourceVersion"], initial["SourceVersion"])
	require.Equal(t, through.Format(time.RFC3339Nano), initial["ReadThrough"])
	through = through.Add(time.Millisecond)
	publish()
	restore := scylla.FailMutationAfterForTest(first, "advance-retained-variant-cdc-observation")
	require.Error(t, call(first))
	restore()
	accepted := read()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.Equal(t, accepted, read(), "a matched retry does not rewrite accepted CDC evidence")
	through = through.Add(-time.Millisecond)
	publish()
	require.ErrorIs(t, call(first), datastore.ErrProjectionNotReady)
	require.Equal(t, accepted, read(), "published read-time regression cannot replace a newer observation")
	through = through.Add(time.Millisecond)
	future := read()
	future["Version"] = float64(2)
	rawFuture, err := json.Marshal(future)
	require.NoError(t, err)
	require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
		WHERE scope=? AND namespace_uid=?`, string(rawFuture), scope, root).Exec())
	require.ErrorIs(t, call(second), datastore.ErrRepairRequired)
	require.Equal(t, future, read(), "future observation formats cannot be reset")
	rawAccepted, err := json.Marshal(accepted)
	require.NoError(t, err)
	require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
		WHERE scope=? AND namespace_uid=?`, string(rawAccepted), scope, root).Exec())
	position["Version"] = 2
	publish()
	require.ErrorIs(t, call(first), datastore.ErrRepairRequired)
	require.Equal(t, accepted, read(), "future source evidence remains held")
	position["Version"], position["Epoch"] = 1, uuid.NewString()
	publish()
	require.ErrorIs(t, call(second), datastore.ErrProjectionNotReady)
	require.Equal(t, accepted, read())
	position["Epoch"] = bounds.Epoch
	publish()
	restore = scylla.RunMutationBeforeForTest(first, "advance-retained-variant-cdc-observation", func() {
		require.NoError(t, session.Query(`ALTER TABLE product_variants_by_namespace ADD retained_cdc_probe text`).Exec())
	})
	through = through.Add(time.Millisecond)
	publish()
	require.ErrorIs(t, call(first), datastore.ErrConflict)
	restore()
	require.Equal(t, accepted, read(), "late source schema drift cannot publish new window evidence")
}

func TestProductVariantNativeRetainedDomainUpdateAdmission(t *testing.T) {
	for _, kind := range []string{"Namespace", "Repository"} {
		t.Run(kind, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-domain-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace.Name, Name: "catalog", ResourceVersion: "1"}
			require.NoError(t, first.CreateRepository(t.Context(), repository))
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			table, uid, step := "namespaces_by_uid", namespace.UID, "publish-retained-namespace-domain"
			update := func(store datastore.Datastore) error {
				candidate := *namespace
				candidate.ResourceVersion, candidate.Title = "2", "Changed"
				return store.UpdateNamespace(t.Context(), &candidate, "1")
			}
			if kind == "Repository" {
				table, uid, step = "repositories_by_uid", repository.UID, "publish-retained-repository-domain"
				update = func(store datastore.Datastore) error {
					candidate := *repository
					candidate.ResourceVersion, candidate.Body = "2", "Changed"
					return store.UpdateRepository(t.Context(), &candidate, "1")
				}
			}
			readAuthority := func() map[string]any {
				row := make(map[string]any)
				require.NoError(t, session.Query("SELECT * FROM "+table+" WHERE uid=?", mustTranslationUUID(t, uid)).
					Consistency(gocql.Serial).MapScan(row))
				return row
			}
			before := readAuthority()
			begin()
			require.ErrorIs(t, update(first), datastore.ErrProjectionNotReady, "QUIESCING cannot accept a new ownership-domain update")
			require.Equal(t, before, readAuthority())
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			captured := false
			restore := scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				begin()
			})
			err := update(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "late barrier precedes the domain authority CAS")
			require.Equal(t, before, readAuthority())
			collection := &datastore.Collection{UID: uuid.NewString(), Namespace: namespace.Name, Name: "unrelated",
				RepositoryID: repository.UID, ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
			require.NoError(t, second.CreateCollection(t.Context(), collection), "ordinary other-Kind authoring remains available")
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			writeWindow()
			require.ErrorIs(t, update(second), datastore.ErrProjectionNotReady)
			require.Equal(t, before, readAuthority(), "COPY preserves complete domain metadata")
			window["Version"] = float64(2)
			writeWindow()
			require.ErrorIs(t, update(first), datastore.ErrRepairRequired)
			require.Equal(t, before, readAuthority())
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			require.NoError(t, update(second), "absent handoff retains ordinary versioned metadata updates")
			require.Equal(t, "2", readAuthority()["resource_version"])
		})
	}
}

func TestProductVariantNativeRetainedNamespaceDeletionAdmission(t *testing.T) {
	for _, operation := range []string{"mark deletion", "update deletion", "update intent"} {
		t.Run(operation, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-deletion-" + uuid.NewString(),
				ResourceVersion: "1", Status: json.RawMessage(`{"foreign":{"integer":9007199254740993}}`)}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			now := time.Now().UTC().Truncate(time.Millisecond)
			mark := func(store datastore.Datastore) error {
				candidate := *namespace
				candidate.ResourceVersion, candidate.DeletionTimestamp = "2", &now
				if operation == "mark deletion" {
					return store.MarkNamespaceDeletion(t.Context(), &candidate, "1")
				}
				if operation == "update intent" {
					candidate.DeletionTimestamp = nil
					candidate.Status = json.RawMessage(`{"deletionIntent":{"uid":"intent"},"foreign":{"integer":9007199254740993}}`)
				}
				return store.UpdateNamespace(t.Context(), &candidate, "1")
			}
			readAuthority := func() map[string]any {
				row := make(map[string]any)
				require.NoError(t, session.Query("SELECT * FROM namespaces_by_uid WHERE uid=?", mustTranslationUUID(t, namespace.UID)).
					Consistency(gocql.Serial).MapScan(row))
				return row
			}
			before := readAuthority()
			begin()
			require.ErrorIs(t, mark(first), datastore.ErrProjectionNotReady, "QUIESCING cannot start Namespace deletion marking")
			require.Equal(t, before, readAuthority())
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			clearWindow()
			captured := false
			restore := scylla.RunMutationBeforeForTest(first, "publish-retained-namespace-lifecycle", func() {
				captured = true
				begin()
			})
			err := mark(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "late barrier precedes the Namespace lifecycle authority CAS")
			require.Equal(t, before, readAuthority())
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			writeWindow()
			require.ErrorIs(t, mark(second), datastore.ErrProjectionNotReady)
			require.Equal(t, before, readAuthority())
			window["Version"] = float64(2)
			writeWindow()
			require.ErrorIs(t, mark(first), datastore.ErrRepairRequired)
			require.Equal(t, before, readAuthority())
			clearWindow()
			require.NoError(t, mark(second), "ordinary Namespace deletion marking resumes without a handoff")
			require.Equal(t, "2", readAuthority()["resource_version"])
		})
	}
}

func TestProductVariantNativeRetainedDomainCreationAdmission(t *testing.T) {
	for _, kind := range []string{"Namespace", "Repository", "Repository absent Namespace", "Repository active adapter", "Repository reservation boundary"} {
		t.Run(kind, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			parent := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-create-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), parent))
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			birth := time.Now().UTC().Truncate(time.Millisecond)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: parent.Name + "-new", CreationTimestamp: birth, ResourceVersion: "1"}
			repository := &datastore.Repository{UID: uuid.NewString(), Namespace: parent.Name, Name: "new-domain",
				CreationTimestamp: birth, ResourceVersion: "1"}
			if kind == "Repository absent Namespace" {
				repository.Namespace = parent.Name + "-absent"
			}
			table, uid, step := "repositories_by_uid", repository.UID, "create-retained-repository-domain"
			if kind == "Repository reservation boundary" {
				step = "reserve-retained-repository-domain"
			}
			create := func(store datastore.Datastore) error {
				candidate := *repository
				if kind == "Repository active adapter" {
					return store.CreateRepositoryInActiveNamespace(t.Context(), &candidate)
				}
				return store.CreateRepository(t.Context(), &candidate)
			}
			if kind == "Namespace" {
				table, uid, step = "namespaces_by_uid", namespace.UID, "create-retained-namespace-domain"
				create = func(store datastore.Datastore) error {
					candidate := *namespace
					return store.CreateNamespace(t.Context(), &candidate)
				}
			}
			readParent := func() map[string]any {
				row := make(map[string]any)
				require.NoError(t, session.Query("SELECT * FROM namespaces_by_uid WHERE uid=?", mustTranslationUUID(t, parent.UID)).
					Consistency(gocql.Serial).MapScan(row))
				return row
			}
			assertAbsent := func() {
				t.Helper()
				var found gocql.UUID
				require.ErrorIs(t, session.Query("SELECT uid FROM "+table+" WHERE uid=?", mustTranslationUUID(t, uid)).
					Consistency(gocql.Serial).Scan(&found), gocql.ErrNotFound)
				if kind == "Namespace" {
					require.ErrorIs(t, session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", namespace.Name).
						Consistency(gocql.Serial).Scan(&found), gocql.ErrNotFound)
					require.ErrorIs(t, session.Query("SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
						birth.Format("2006-01"), birth, mustTranslationUUID(t, uid)).Scan(&found), gocql.ErrNotFound)
				} else {
					require.ErrorIs(t, session.Query("SELECT repository_id FROM namespace_mappings WHERE namespace=? AND name=?",
						repository.Namespace, repository.Name).Consistency(gocql.Serial).Scan(&found), gocql.ErrNotFound)
					var ready bool
					require.ErrorIs(t, session.Query("SELECT membership_ready FROM repository_catalog_projection_state WHERE repository_id=?",
						mustTranslationUUID(t, uid)).Scan(&ready), gocql.ErrNotFound)
				}
			}
			before := readParent()
			begin()
			require.ErrorIs(t, create(first), datastore.ErrProjectionNotReady, "QUIESCING cannot create new ownership domains")
			assertAbsent()
			require.Equal(t, before, readParent(), "early refusal precedes Namespace reservation")
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			clearWindow()
			captured := false
			restore := scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				var reserved gocql.UUID
				if kind == "Repository reservation boundary" {
					require.Equal(t, before, readParent(), "late barrier precedes the watched Namespace reservation CAS")
				} else if kind == "Namespace" {
					require.NoError(t, session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", namespace.Name).
						Consistency(gocql.Serial).Scan(&reserved))
				} else {
					require.NoError(t, session.Query("SELECT repository_id FROM namespace_mappings WHERE namespace=? AND name=?",
						repository.Namespace, repository.Name).Consistency(gocql.Serial).Scan(&reserved))
				}
				if kind != "Repository reservation boundary" {
					require.Equal(t, mustTranslationUUID(t, uid), reserved, "reservation precedes the initial domain authority CAS")
				}
				begin()
			})
			err := create(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "late retained barrier prevents new domain authority")
			assertAbsent()
			if kind == "Repository" || kind == "Repository active adapter" || kind == "Repository reservation boundary" {
				require.Equal(t, int64(0), readParent()["pending_repository_creations"], "failed creation releases its admitted Namespace reservation")
			}
			if kind == "Repository reservation boundary" {
				require.Equal(t, before, readParent(), "refused reservation preserves complete watched Namespace authority")
			}
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = birth.Add(-2*time.Second), birth.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			writeWindow()
			require.ErrorIs(t, create(second), datastore.ErrProjectionNotReady)
			assertAbsent()
			window["Version"] = float64(2)
			writeWindow()
			require.ErrorIs(t, create(first), datastore.ErrRepairRequired)
			assertAbsent()
			clearWindow()
			captured = false
			restore = scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				writeWindow()
			})
			err = create(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrRepairRequired, "late future control refuses the unissued creation CAS")
			assertAbsent()
			if kind == "Repository" || kind == "Repository active adapter" || kind == "Repository reservation boundary" {
				require.Equal(t, int64(0), readParent()["pending_repository_creations"], "proved pre-CAS refusal releases the admitted Namespace reservation")
			}
			if kind == "Repository reservation boundary" {
				require.Equal(t, before, readParent(), "future control cannot mint Namespace reservation cells")
			}
			clearWindow()
			require.NoError(t, create(second), "ordinary creation resumes with the same UID and path after refusal")
			var found gocql.UUID
			require.NoError(t, session.Query("SELECT uid FROM "+table+" WHERE uid=?", mustTranslationUUID(t, uid)).
				Consistency(gocql.Serial).Scan(&found))
			require.Equal(t, mustTranslationUUID(t, uid), found)
		})
	}
}

func TestProductVariantNativeRetainedRepositoryNamespacePublication(t *testing.T) {
	for _, stage := range []string{"publish", "cleanup"} {
		t.Run(stage, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			source := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-repo-source-" + uuid.NewString()}
			target := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-repo-target-" + uuid.NewString()}
			require.NoError(t, first.CreateNamespace(t.Context(), source))
			require.NoError(t, first.CreateNamespace(t.Context(), target))
			birth := time.Now().UTC().Truncate(time.Millisecond)
			repository := &datastore.Repository{UID: uuid.NewString(), Namespace: source.Name, Name: "moving",
				CreationTimestamp: birth, ResourceVersion: "1"}
			require.NoError(t, first.CreateRepository(t.Context(), repository))
			updated := *repository
			updated.Namespace = target.Name
			datastore.AdvanceRepositorySystemVersion(&updated)
			uid := mustTranslationUUID(t, repository.UID)
			readState := func() []map[string]any {
				rows := make([]map[string]any, 4)
				queries := []*gocql.Query{
					session.Query("SELECT * FROM repositories_by_uid WHERE uid=?", uid),
					session.Query("SELECT * FROM repositories_by_namespace WHERE namespace=? AND bucket=? AND creation_timestamp=? AND uid=?",
						source.Name, birth.Format("2006-01"), birth, uid),
					session.Query("SELECT * FROM repositories_by_namespace WHERE namespace=? AND bucket=? AND creation_timestamp=? AND uid=?",
						target.Name, birth.Format("2006-01"), birth, uid),
					session.Query("SELECT * FROM namespace_catalog_fences_by_uid WHERE uid=?", mustTranslationUUID(t, source.UID)),
				}
				for i, query := range queries {
					row := make(map[string]any)
					err := query.Consistency(gocql.Serial).MapScan(row)
					if !errors.Is(err, gocql.ErrNotFound) {
						require.NoError(t, err)
						rows[i] = row
					}
				}
				return rows
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			before := readState()
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			clearWindow()
			step := stage + "-retained-repository-namespace"
			captured := false
			restore := scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				require.Equal(t, target.Name, readState()[0]["namespace"], "the authority update already committed")
				writeWindow()
			})
			err := first.UpdateRepository(t.Context(), &updated, repository.ResourceVersion)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			held := readState()
			require.Equal(t, target.Name, held[0]["namespace"])
			require.Equal(t, updated.ResourceVersion, held[0]["resource_version"])
			require.Equal(t, before[1], held[1], "COPY preserves the stale source listing pending recovery")
			if stage == "publish" {
				require.Nil(t, held[2])
			} else {
				require.NotNil(t, held[2], "late cleanup refusal preserves committed destination publication")
			}
			require.Equal(t, int64(1), held[3]["pending"], "committed authority retains its catalogue repair fence")
			recoverProjection := func(store datastore.Datastore) error {
				return scylla.SyncRepositoryNamespaceProjectionForTest(t.Context(), store, repository, &updated)
			}
			require.ErrorIs(t, recoverProjection(second), datastore.ErrProjectionNotReady)
			require.Equal(t, held, readState())
			window["Version"] = float64(2)
			writeWindow()
			require.ErrorIs(t, recoverProjection(second), datastore.ErrRepairRequired)
			require.Equal(t, held, readState())
			clearWindow()
			captured = false
			restore = scylla.RunMutationBeforeForTest(second, step, func() {
				captured = true
				writeWindow()
			})
			err = recoverProjection(second)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Equal(t, held, readState())
			clearWindow()
			begin()
			require.NoError(t, recoverProjection(second), "QUIESCING permits admitted Namespace projection recovery")
			settled := readState()
			require.Equal(t, held[0], settled[0], "recovery never rewrites committed Repository authority")
			require.Nil(t, settled[1])
			require.NotNil(t, settled[2])
			require.Equal(t, held[3], settled[3], "projection recovery alone does not qualify generic catalogue owner repair")
			clearWindow()
			returned := updated
			returned.Namespace = source.Name
			datastore.AdvanceRepositorySystemVersion(&returned)
			require.NoError(t, second.UpdateRepository(t.Context(), &returned, updated.ResourceVersion),
				"ordinary absent-handoff Namespace moves still publish and clean up projections")
			ordinary := readState()
			require.Equal(t, source.Name, ordinary[0]["namespace"])
			require.NotNil(t, ordinary[1])
			require.Nil(t, ordinary[2])
		})
	}
}

func TestProductVariantNativeRetainedNamespaceCreatePublication(t *testing.T) {
	for _, stage := range []string{"fence", "listing", "commit"} {
		t.Run(stage, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
				UID: uuid.NewString(), Name: "retained-create-base-" + uuid.NewString(),
			}))
			birth := time.Now().UTC().Truncate(time.Millisecond)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-create-pub-" + uuid.NewString(),
				ResourceVersion: "1", CreationTimestamp: birth}
			uid := mustTranslationUUID(t, namespace.UID)
			readState := func() []map[string]any {
				rows := make([]map[string]any, 4)
				queries := []*gocql.Query{
					session.Query("SELECT * FROM namespaces_by_uid WHERE uid=?", uid),
					session.Query("SELECT * FROM namespaces_by_name WHERE name=?", namespace.Name),
					session.Query("SELECT * FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?", birth.Format("2006-01"), birth, uid),
					session.Query("SELECT * FROM namespace_catalog_fences_by_uid WHERE uid=?", uid),
				}
				for i, query := range queries {
					row := make(map[string]any)
					err := query.Consistency(gocql.Serial).MapScan(row)
					if !errors.Is(err, gocql.ErrNotFound) {
						require.NoError(t, err)
						rows[i] = row
					}
				}
				return rows
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			step := map[string]string{
				"fence":   "initialize-retained-namespace-create-fence",
				"listing": "publish-retained-namespace-create-listing",
				"commit":  "commit-retained-namespace-create",
			}[stage]
			for _, future := range []bool{false, true} {
				clearWindow()
				if future {
					window["Version"] = float64(2)
				}
				captured := false
				var pending []map[string]any
				restore := scylla.RunMutationBeforeForTest(first, step, func() {
					captured = true
					pending = readState()
					require.Equal(t, false, pending[0]["watch_committed"])
					_, err := second.GetNamespace(t.Context(), namespace.UID)
					require.ErrorIs(t, err, datastore.ErrNotFound, "an admitted create is hidden until publication commits")
					writeWindow()
				})
				err := first.CreateNamespace(t.Context(), namespace)
				restore()
				require.True(t, captured)
				if future {
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
				} else {
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				}
				settled := readState()
				for _, row := range settled[:3] {
					require.Nil(t, row, "a refused uncommitted create compensates its owned authority and projections")
				}
				require.Equal(t, pending[3], settled[3], "refusal does not mint or change catalogue state")
			}
			clearWindow()
			captured := false
			restore := scylla.RunMutationBeforeForTest(second, step, func() {
				captured = true
				begin()
			})
			err := second.CreateNamespace(t.Context(), namespace)
			restore()
			require.True(t, captured)
			require.NoError(t, err, "QUIESCING permits completion of already-inserted hidden Namespace authority")
			published := readState()
			require.Equal(t, true, published[0]["watch_committed"])
			require.NotNil(t, published[1])
			require.NotNil(t, published[2])
			accepted, err := first.GetNamespace(t.Context(), namespace.UID)
			require.NoError(t, err)
			require.Equal(t, namespace, accepted)
		})
	}
}

func TestProductVariantNativeRetainedMappingReservationAdmission(t *testing.T) {
	for _, direction := range []string{"forward", "reverse", "reverse owned", "repository"} {
		t.Run(direction, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-mapping-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			mapping := &datastore.NamespaceMapping{Namespace: namespace.Name, Name: "pending", RepositoryID: uuid.NewString()}
			uid := mustTranslationUUID(t, mapping.RepositoryID)
			if direction == "reverse" {
				require.NoError(t, session.Query("INSERT INTO namespace_mappings(namespace,name,repository_id) VALUES (?,?,?)",
					mapping.Namespace, mapping.Name, uid).Exec())
			}
			if direction == "reverse owned" {
				require.NoError(t, session.Query("INSERT INTO namespace_mappings_by_repository(repository_id,namespace,name) VALUES (?,?,?)",
					uid, mapping.Namespace, mapping.Name).Exec())
			}
			if direction == "repository" {
				require.NoError(t, first.CreateRepository(t.Context(), &datastore.Repository{
					UID: mapping.RepositoryID, Namespace: mapping.Namespace, Name: mapping.Name, ResourceVersion: "1",
				}))
				require.NoError(t, session.Query("DELETE FROM namespace_mappings WHERE namespace=? AND name=?", mapping.Namespace, mapping.Name).Exec())
				require.NoError(t, session.Query("DELETE FROM namespace_mappings_by_repository WHERE repository_id=?", uid).Exec())
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			readMapping := func() []map[string]any {
				rows := make([]map[string]any, 2)
				queries := []*gocql.Query{
					session.Query("SELECT namespace,name,repository_id,writetime(repository_id) AS written FROM namespace_mappings WHERE namespace=? AND name=?", mapping.Namespace, mapping.Name),
					session.Query("SELECT repository_id,namespace,name,writetime(namespace) AS written FROM namespace_mappings_by_repository WHERE repository_id=?", uid),
				}
				for i, query := range queries {
					row := make(map[string]any)
					err := query.Consistency(gocql.Serial).MapScan(row)
					if !errors.Is(err, gocql.ErrNotFound) {
						require.NoError(t, err)
						rows[i] = row
					}
				}
				return rows
			}
			before := readMapping()
			create := func(store datastore.Datastore) error {
				candidate := *mapping
				return store.CreateNamespaceMapping(t.Context(), &candidate)
			}
			if direction == "forward" {
				require.ErrorIs(t, create(first), datastore.ErrProjectionNotReady, "QUIESCING excludes an unowned mapping's first reservation")
				require.Equal(t, before, readMapping())
				clearWindow()
				captured := false
				restore := scylla.RunMutationBeforeForTest(first, "reserve-retained-repository-forward", func() {
					captured = true
					begin()
				})
				err := create(first)
				restore()
				require.True(t, captured)
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				require.Equal(t, before, readMapping(), "late QUIESCING excludes a new reservation at its CAS")
			}
			writeWindow()
			require.ErrorIs(t, create(first), datastore.ErrProjectionNotReady, "COPY cannot mint a mapping reservation")
			require.Equal(t, before, readMapping())
			clearWindow()
			captured := false
			casDirection := "forward"
			if direction == "reverse" {
				casDirection = "reverse"
			}
			restore := scylla.RunMutationBeforeForTest(first, "reserve-retained-repository-"+casDirection, func() {
				captured = true
				writeWindow()
			})
			err := create(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "late COPY precedes the mapping reservation CAS")
			require.Equal(t, before, readMapping())
			window["Version"] = float64(2)
			writeWindow()
			require.ErrorIs(t, create(second), datastore.ErrRepairRequired)
			require.Equal(t, before, readMapping())
			clearWindow()
			captured = false
			restore = scylla.RunMutationBeforeForTest(first, "reserve-retained-repository-"+casDirection, func() {
				captured = true
				writeWindow()
			})
			err = create(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Equal(t, before, readMapping(), "late future control holds the reservation")
			clearWindow()
			begin()
			if direction == "forward" {
				require.ErrorIs(t, create(second), datastore.ErrProjectionNotReady)
				require.Equal(t, before, readMapping())
				clearWindow()
				require.NoError(t, create(second), "absent-handoff new mapping creation remains ordinary")
				begin()
			} else {
				require.NoError(t, create(second), "QUIESCING keeps owned mapping reservation recovery available")
			}
			accepted := readMapping()
			require.NotNil(t, accepted[0])
			require.NotNil(t, accepted[1])
			require.NoError(t, create(first))
			require.Equal(t, accepted, readMapping(), "matched QUIESCING retry is read-only")
			window["Version"] = float64(1)
			writeWindow()
			require.NoError(t, create(second))
			require.Equal(t, accepted, readMapping(), "matched COPY retry is read-only")
			window["Version"] = float64(2)
			writeWindow()
			require.NoError(t, create(first))
			require.Equal(t, accepted, readMapping(), "future control cannot turn an exact reservation retry into a write")
		})
	}
}

func TestProductVariantNativeRetainedRenameTargetIngress(t *testing.T) {
	for _, mode := range []string{"orphan", "authoritative"} {
		t.Run(mode, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-rename-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace.Name, Name: "old",
				ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
			if mode == "authoritative" {
				require.NoError(t, first.CreateRepository(t.Context(), repository))
			} else {
				require.NoError(t, first.CreateNamespaceMapping(t.Context(), &datastore.NamespaceMapping{
					Namespace: namespace.Name, Name: "old", RepositoryID: repository.UID,
				}))
			}
			uid := mustTranslationUUID(t, repository.UID)
			readState := func() []map[string]any {
				rows := make([]map[string]any, 4)
				queries := []*gocql.Query{
					session.Query("SELECT * FROM repositories_by_uid WHERE uid=?", uid),
					session.Query("SELECT namespace,name,repository_id,writetime(repository_id) AS written FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, "old"),
					session.Query("SELECT namespace,name,repository_id,writetime(repository_id) AS written FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, "new"),
					session.Query("SELECT repository_id,namespace,name,writetime(name) AS written FROM namespace_mappings_by_repository WHERE repository_id=?", uid),
				}
				for i, query := range queries {
					row := make(map[string]any)
					err := query.Consistency(gocql.Serial).MapScan(row)
					if !errors.Is(err, gocql.ErrNotFound) {
						require.NoError(t, err)
						rows[i] = row
					}
				}
				return rows
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			before := readState()
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			rename := func(store datastore.Datastore) error {
				return store.RenameRepository(t.Context(), namespace.Name, "old", "new")
			}
			reserved := false
			restore := scylla.RunMutationAfterForTest(first, "reserve_target", func() {
				reserved = true
				require.NotNil(t, readState()[2], "the live saga has acquired its target before authority admission")
			})
			err := rename(first)
			restore()
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.False(t, reserved, "QUIESCING must refuse before a new target is acquired")
			require.Equal(t, before, readState())
			clearWindow()
			captured := false
			restore = scylla.RunMutationBeforeForTest(first, "reserve-retained-repository-forward", func() {
				captured = true
				begin()
			})
			err = rename(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.Equal(t, before, readState())
			clearWindow()
			captured = false
			restore = scylla.RunMutationBeforeForTest(first, "reserve-retained-repository-forward", func() {
				captured = true
				writeWindow()
			})
			err = rename(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.Equal(t, before, readState())
			window["Version"] = float64(2)
			writeWindow()
			require.ErrorIs(t, rename(second), datastore.ErrRepairRequired)
			require.Equal(t, before, readState())
			clearWindow()
			captured = false
			restore = scylla.RunMutationBeforeForTest(first, "reserve-retained-repository-forward", func() {
				captured = true
				writeWindow()
			})
			err = rename(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Equal(t, before, readState())
			clearWindow()
			require.NoError(t, rename(second), "absent-handoff rename remains ordinary")
			settled := readState()
			require.Nil(t, settled[1])
			require.NotNil(t, settled[2])
			require.Equal(t, "new", settled[3]["name"])
			begin()
			require.NoError(t, rename(first))
			require.Equal(t, settled, readState(), "QUIESCING permits an exact settled-target retry")
		})
	}
}

func TestProductVariantNativeRetainedMappingRetargetAdmission(t *testing.T) {
	for _, missingTarget := range []bool{false, true} {
		t.Run(map[bool]string{false: "owned target", true: "missing committed target"}[missingTarget], func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-retarget-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace.Name, Name: "old",
				ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
			require.NoError(t, first.CreateRepository(t.Context(), repository))
			restore := scylla.FailMutationBeforeForTest(first, "update_reverse_mapping")
			require.ErrorIs(t, first.RenameRepository(t.Context(), namespace.Name, "old", "new"), datastore.ErrRepairRequired)
			restore()
			uid := mustTranslationUUID(t, repository.UID)
			readState := func() []map[string]any {
				rows := make([]map[string]any, 4)
				queries := []*gocql.Query{
					session.Query("SELECT * FROM repositories_by_uid WHERE uid=?", uid),
					session.Query("SELECT namespace,name,repository_id,writetime(repository_id) AS written FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, "old"),
					session.Query("SELECT namespace,name,repository_id,writetime(repository_id) AS written FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, "new"),
					session.Query("SELECT repository_id,namespace,name,writetime(name) AS written FROM namespace_mappings_by_repository WHERE repository_id=?", uid),
				}
				for i, query := range queries {
					row := make(map[string]any)
					err := query.Consistency(gocql.Serial).MapScan(row)
					if !errors.Is(err, gocql.ErrNotFound) {
						require.NoError(t, err)
						rows[i] = row
					}
				}
				return rows
			}
			before := readState()
			require.Equal(t, "new", before[0]["name"], "the real interrupted saga has committed Repository authority")
			require.Equal(t, "old", before[3]["name"], "reverse publication is still pending")
			require.NotNil(t, before[1])
			require.NotNil(t, before[2])
			if missingTarget {
				require.NoError(t, session.Query("DELETE FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, "new").Exec())
				before = readState()
				require.Nil(t, before[2])
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			rename := func(store datastore.Datastore) error {
				return store.RenameRepository(t.Context(), namespace.Name, "old", "new")
			}
			writeWindow()
			require.ErrorIs(t, rename(second), datastore.ErrProjectionNotReady, "COPY cannot retarget an admitted reverse mapping")
			require.Equal(t, before, readState())
			clearWindow()
			captured := false
			step := "retarget-retained-repository-reverse"
			if missingTarget {
				step = "reserve-retained-repository-forward"
			}
			restore = scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				writeWindow()
			})
			err := rename(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "late COPY precedes reverse retarget CAS")
			require.Equal(t, before, readState())
			window["Version"] = float64(2)
			writeWindow()
			require.ErrorIs(t, rename(second), datastore.ErrRepairRequired)
			require.Equal(t, before, readState())
			clearWindow()
			begin()
			require.NoError(t, rename(second), "QUIESCING resumes the actual admitted rename")
			settled := readState()
			require.Equal(t, before[0], settled[0], "recovery does not rewrite committed authority")
			require.Nil(t, settled[1])
			if missingTarget {
				require.NotNil(t, settled[2], "committed Repository authority permits target repair under QUIESCING")
			} else {
				require.Equal(t, before[2], settled[2])
			}
			require.Equal(t, "new", settled[3]["name"])
			window["Version"] = float64(1)
			writeWindow()
			require.NoError(t, rename(first))
			require.Equal(t, settled, readState(), "matched retarget retry preserves mapping write times")
			window["Version"] = float64(2)
			writeWindow()
			require.NoError(t, rename(second))
			require.Equal(t, settled, readState())
		})
	}
}

func TestProductVariantNativeRetainedMappingCleanupAdmission(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-cleanup-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace.Name, Name: "old",
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	require.NoError(t, first.CreateRepository(t.Context(), repository))
	restore := scylla.FailMutationBeforeForTest(first, "cleanup_old_path")
	require.ErrorIs(t, first.RenameRepository(t.Context(), namespace.Name, "old", "new"), datastore.ErrRepairRequired)
	restore()
	uid := mustTranslationUUID(t, repository.UID)
	readState := func() []map[string]any {
		rows := make([]map[string]any, 4)
		queries := []*gocql.Query{
			session.Query("SELECT * FROM repositories_by_uid WHERE uid=?", uid),
			session.Query("SELECT namespace,name,repository_id,writetime(repository_id) AS written FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, "old"),
			session.Query("SELECT namespace,name,repository_id,writetime(repository_id) AS written FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, "new"),
			session.Query("SELECT repository_id,namespace,name,writetime(name) AS written FROM namespace_mappings_by_repository WHERE repository_id=?", uid),
		}
		for i, query := range queries {
			row := make(map[string]any)
			err := query.Consistency(gocql.Serial).MapScan(row)
			if !errors.Is(err, gocql.ErrNotFound) {
				require.NoError(t, err)
				rows[i] = row
			}
		}
		return rows
	}
	before := readState()
	require.Equal(t, "new", before[0]["name"])
	require.Equal(t, "new", before[3]["name"], "the real interrupted saga committed its reverse mapping")
	require.NotNil(t, before[1], "old path cleanup is pending")
	begin := prepareProductVariantNativeQuiescence(t, first, session)
	begin()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	var raw string
	require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
	var window map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &window))
	now := time.Now().UTC().Truncate(time.Millisecond)
	window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
	window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
	writeWindow := func() {
		raw, err := json.Marshal(window)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
	}
	clearWindow := func() {
		require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
	}
	rename := func(store datastore.Datastore) error {
		return store.RenameRepository(t.Context(), namespace.Name, "old", "new")
	}
	writeWindow()
	require.ErrorIs(t, rename(second), datastore.ErrProjectionNotReady, "COPY cannot consume admitted old-path cleanup")
	require.Equal(t, before, readState())
	require.ErrorIs(t, first.DeleteNamespaceMapping(t.Context(), namespace.Name, "new"), datastore.ErrProjectionNotReady)
	require.Equal(t, before, readState(), "ordinary forward mapping deletion is held too")
	clearWindow()
	captured := false
	restore = scylla.RunMutationBeforeForTest(first, "delete-retained-repository-forward", func() {
		captured = true
		writeWindow()
	})
	err := rename(first)
	restore()
	require.True(t, captured)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "late COPY precedes old-path deletion CAS")
	require.Equal(t, before, readState())
	window["Version"] = float64(2)
	writeWindow()
	require.ErrorIs(t, rename(second), datastore.ErrRepairRequired)
	require.Equal(t, before, readState())
	clearWindow()
	begin()
	require.NoError(t, rename(second), "QUIESCING resumes the actual admitted cleanup")
	settled := readState()
	require.Equal(t, before[0], settled[0])
	require.Nil(t, settled[1])
	require.Equal(t, before[2], settled[2])
	require.Equal(t, before[3], settled[3], "cleanup does not rewrite the committed reverse mapping")
	window["Version"] = float64(1)
	writeWindow()
	require.NoError(t, rename(first))
	require.Equal(t, settled, readState())
	window["Version"] = float64(2)
	writeWindow()
	require.NoError(t, rename(second), "absent old path is a read-only cleanup retry")
	require.Equal(t, settled, readState())
}

func TestProductVariantNativeRetainedReverseDeletionAdmission(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-reverse-delete-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	mapping := &datastore.NamespaceMapping{Namespace: namespace.Name, Name: "pending", RepositoryID: uuid.NewString()}
	require.NoError(t, first.CreateNamespaceMapping(t.Context(), mapping))
	uid := mustTranslationUUID(t, mapping.RepositoryID)
	readState := func() map[string]any {
		row := make(map[string]any)
		err := session.Query("SELECT repository_id,namespace,name,writetime(name) AS written FROM namespace_mappings_by_repository WHERE repository_id=?", uid).
			Consistency(gocql.Serial).MapScan(row)
		if errors.Is(err, gocql.ErrNotFound) {
			return nil
		}
		require.NoError(t, err)
		return row
	}
	before := readState()
	begin := prepareProductVariantNativeQuiescence(t, first, session)
	begin()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	var raw string
	require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
	var window map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &window))
	now := time.Now().UTC().Truncate(time.Millisecond)
	window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
	window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
	writeWindow := func() {
		raw, err := json.Marshal(window)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
	}
	clearWindow := func() {
		require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
	}
	remove := func(store datastore.Datastore) error {
		return scylla.DeleteRepositoryReverseMappingForTest(t.Context(), store, namespace.Name, mapping.Name, mapping.RepositoryID)
	}
	writeWindow()
	require.ErrorIs(t, remove(first), datastore.ErrProjectionNotReady, "COPY cannot delete a reverse mapping")
	require.Equal(t, before, readState())
	clearWindow()
	captured := false
	restore := scylla.RunMutationBeforeForTest(first, "delete-retained-repository-reverse", func() {
		captured = true
		writeWindow()
	})
	err := remove(first)
	restore()
	require.True(t, captured)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Equal(t, before, readState())
	window["Version"] = float64(2)
	writeWindow()
	require.ErrorIs(t, remove(second), datastore.ErrRepairRequired)
	require.Equal(t, before, readState())
	clearWindow()
	begin()
	require.NoError(t, remove(second), "QUIESCING permits admitted reverse deletion")
	require.Nil(t, readState())
	window["Version"] = float64(1)
	writeWindow()
	require.NoError(t, remove(first), "absent reverse mapping is read-only under COPY")
	window["Version"] = float64(2)
	writeWindow()
	require.NoError(t, remove(second), "absent reverse mapping is read-only under future control")
	require.Nil(t, readState())
	clearWindow()
	require.NoError(t, session.Query("INSERT INTO namespace_mappings_by_repository(repository_id,namespace,name) VALUES (?,?,?)",
		uid, namespace.Name, mapping.Name).Exec())
	window["Version"] = float64(1)
	writeWindow()
	require.NoError(t, scylla.ReleaseRepositoryReverseMappingForTest(t.Context(), first, namespace.Name, mapping.Name, mapping.RepositoryID),
		"negative newly-owned reverse compensation remains available under COPY")
	require.Nil(t, readState())
	require.NoError(t, session.Query("INSERT INTO namespace_mappings_by_repository(repository_id,namespace,name) VALUES (?,?,?)",
		uid, "replacement", "foreign").Exec())
	replacement := readState()
	require.ErrorIs(t, scylla.ReleaseRepositoryReverseMappingForTest(t.Context(), second, namespace.Name, mapping.Name, mapping.RepositoryID),
		datastore.ErrRepairRequired)
	require.Equal(t, replacement, readState(), "negative compensation cannot delete a replacement path")
}

func TestProductVariantNativeRetainedRepositoryRemovalAdmission(t *testing.T) {
	for _, operation := range []string{"rollback", "completion", "completion authority"} {
		t.Run(operation, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-remove-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			birth := time.Now().UTC().Truncate(time.Millisecond)
			repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace.Name, Name: "catalog",
				ResourceVersion: "1", CreationTimestamp: birth}
			require.NoError(t, first.CreateRepository(t.Context(), repository))
			step := "delete-retained-repository-domain"
			if operation != "rollback" {
				candidate := *repository
				candidate.ResourceVersion, candidate.DeletionTimestamp = "2", &birth
				require.NoError(t, first.UpdateRepository(t.Context(), &candidate, "1"))
				repository = &candidate
				step = "cleanup-retained-repository-domain"
				if operation == "completion authority" {
					step = "complete-repository-authoritative"
				}
			}
			uid := mustTranslationUUID(t, repository.UID)
			readState := func() []map[string]any {
				rows := make([]map[string]any, 7)
				queries := []*gocql.Query{
					session.Query("SELECT * FROM repositories_by_uid WHERE uid=?", uid),
					session.Query("SELECT * FROM namespace_mappings WHERE namespace=? AND name=?", namespace.Name, repository.Name),
					session.Query("SELECT * FROM namespace_mappings_by_repository WHERE repository_id=?", uid),
					session.Query("SELECT * FROM repositories_by_namespace WHERE namespace=? AND bucket=? AND creation_timestamp=? AND uid=?",
						namespace.Name, birth.Format("2006-01"), birth, uid),
					session.Query("SELECT * FROM repositories_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
						birth.Format("2006-01"), birth, uid),
					session.Query("SELECT * FROM repository_catalog_projection_state WHERE repository_id=?", uid),
					session.Query("SELECT * FROM namespace_catalog_fences_by_uid WHERE uid=?", mustTranslationUUID(t, namespace.UID)),
				}
				for i, query := range queries {
					row := make(map[string]any)
					err := query.Consistency(gocql.Serial).MapScan(row)
					if !errors.Is(err, gocql.ErrNotFound) {
						require.NoError(t, err)
						rows[i] = row
					}
				}
				return rows
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			before := readState()
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			remove := func(store datastore.Datastore) error {
				if operation != "rollback" {
					return store.(datastore.RepositoryDeletionStore).CompleteRepositoryDeletion(t.Context(), repository.UID, "2")
				}
				return store.DeleteRepository(t.Context(), repository.UID)
			}
			writeWindow()
			require.ErrorIs(t, remove(first), datastore.ErrProjectionNotReady)
			require.Equal(t, before, readState(), "COPY removal refusal precedes catalogue reservation and all cleanup")
			clearWindow()
			captured := false
			restore := scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				writeWindow()
			})
			err := remove(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			if operation == "completion authority" {
				require.ErrorIs(t, err, datastore.ErrRepairRequired, "post-cleanup refusal retains uncertain visibility for repair")
				require.Equal(t, before[0], readState()[0], "late COPY cannot delete authority after cleanup")
				require.Equal(t, int64(1), readState()[6]["pending"], "partial cleanup retains its catalogue repair fence")
				return
			}
			require.Equal(t, before[:6], readState()[:6], "late COPY preserves authority, mappings and projections")
			require.Equal(t, int64(0), readState()[6]["pending"])
			if operation == "rollback" {
				clearWindow()
				captured = false
				restore = scylla.RunMutationBeforeForTest(first, "delete-retained-repository-authority", func() {
					captured = true
					require.Nil(t, readState()[3])
					require.Nil(t, readState()[4], "rollback has reached its post-projection authority boundary")
					writeWindow()
				})
				err = remove(first)
				restore()
				require.True(t, captured)
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				require.Equal(t, before[:6], readState()[:6], "authority refusal restores rollback projections")
				require.Equal(t, int64(0), readState()[6]["pending"])
			}
			window["Version"] = float64(2)
			writeWindow()
			held := readState()
			require.ErrorIs(t, remove(second), datastore.ErrRepairRequired)
			require.Equal(t, held, readState())
			clearWindow()
			begin()
			require.NoError(t, remove(second), "QUIESCING settles admitted Repository removal")
			settled := readState()
			require.Nil(t, settled[0])
			require.Nil(t, settled[3])
			require.Nil(t, settled[4])
			if operation == "completion" {
				require.Nil(t, settled[1])
				require.Nil(t, settled[2])
			}
		})
	}
}

func TestProductVariantNativeRetainedNamespaceRemovalAdmission(t *testing.T) {
	for _, operation := range []string{"rollback", "foreground", "rollback authority", "foreground authority"} {
		t.Run(operation, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			birth := time.Now().UTC().Truncate(time.Millisecond)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-ns-remove-" + uuid.NewString(),
				ResourceVersion: "1", CreationTimestamp: birth}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			if strings.HasPrefix(operation, "foreground") {
				candidate := *namespace
				candidate.ResourceVersion, candidate.DeletionTimestamp = "2", &birth
				require.NoError(t, first.MarkNamespaceDeletion(t.Context(), &candidate, "1"))
				namespace = &candidate
			}
			uid := mustTranslationUUID(t, namespace.UID)
			readState := func() []map[string]any {
				rows := make([]map[string]any, 4)
				queries := []*gocql.Query{
					session.Query("SELECT * FROM namespaces_by_uid WHERE uid=?", uid),
					session.Query("SELECT * FROM namespaces_by_name WHERE name=?", namespace.Name),
					session.Query("SELECT * FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?", birth.Format("2006-01"), birth, uid),
					session.Query("SELECT * FROM namespace_catalog_fences_by_uid WHERE uid=?", uid),
				}
				for i, query := range queries {
					rows[i] = make(map[string]any)
					require.NoError(t, query.Consistency(gocql.Serial).MapScan(rows[i]))
				}
				return rows
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			before := readState()
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			remove := func(store datastore.Datastore) error {
				if strings.HasPrefix(operation, "foreground") {
					return store.DeleteNamespaceWithResourceVersion(t.Context(), namespace.UID, "2")
				}
				return store.DeleteNamespace(t.Context(), namespace.UID)
			}
			writeWindow()
			require.ErrorIs(t, remove(first), datastore.ErrProjectionNotReady)
			require.Equal(t, before, readState(), "COPY Namespace removal must not advance catalogue coordination")
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			captured := false
			step := "remove-retained-namespace-domain"
			if strings.HasSuffix(operation, "authority") {
				step = "remove-retained-namespace-authority"
			}
			restore := scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				writeWindow()
			})
			err := remove(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			if strings.HasSuffix(operation, "authority") {
				require.Equal(t, before[:3], readState()[:3], "late authority refusal preserves Namespace and both indexes")
				require.Equal(t, int64(0), readState()[3]["pending"])
			} else {
				require.Equal(t, before, readState(), "late COPY refusal precedes the catalogue reservation")
			}
			window["Version"] = float64(2)
			writeWindow()
			held := readState()
			require.ErrorIs(t, remove(second), datastore.ErrRepairRequired)
			require.Equal(t, held, readState())
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			captured = false
			restore = scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				writeWindow()
			})
			err = remove(first)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Equal(t, held[:3], readState()[:3], "late future refusal preserves authority and both indexes")
			require.Equal(t, int64(0), readState()[3]["pending"], "an unissued authority CAS leaves no repair ownership")
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			begin()
			require.NoError(t, remove(second), "QUIESCING preserves existing empty-child removal")
			_, err = first.GetNamespace(t.Context(), namespace.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestProductVariantNativeRetainedNamespaceIndexCleanupAdmission(t *testing.T) {
	for _, operation := range []string{"rollback listing", "foreground listing", "rollback name", "foreground name"} {
		t.Run(operation, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			birth := time.Now().UTC().Truncate(time.Millisecond)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-ns-clean-" + uuid.NewString(),
				ResourceVersion: "1", CreationTimestamp: birth}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			if strings.HasPrefix(operation, "foreground") {
				candidate := *namespace
				candidate.ResourceVersion, candidate.DeletionTimestamp = "2", &birth
				require.NoError(t, first.MarkNamespaceDeletion(t.Context(), &candidate, "1"))
				namespace = &candidate
			}
			uid := mustTranslationUUID(t, namespace.UID)
			readState := func() []map[string]any {
				rows := make([]map[string]any, 4)
				queries := []*gocql.Query{
					session.Query("SELECT * FROM namespaces_by_uid WHERE uid=?", uid),
					session.Query("SELECT * FROM namespaces_by_name WHERE name=?", namespace.Name),
					session.Query("SELECT * FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?", birth.Format("2006-01"), birth, uid),
					session.Query("SELECT * FROM namespace_catalog_fences_by_uid WHERE uid=?", uid),
				}
				for i, query := range queries {
					rows[i] = make(map[string]any)
					err := query.Consistency(gocql.Serial).MapScan(rows[i])
					if errors.Is(err, gocql.ErrNotFound) {
						rows[i] = nil
					} else {
						require.NoError(t, err)
					}
				}
				return rows
			}
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			before := readState()
			begin()
			root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw))
			var window map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &window))
			now := time.Now().UTC().Truncate(time.Millisecond)
			window["Phase"], window["DrainDigest"] = "COPYING", strings.Repeat("a", 64)
			window["QuiescedAt"], window["DrainedAt"] = now.Add(-2*time.Second), now.Add(-time.Second)
			writeWindow := func() {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
			}
			clearWindow := func() {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
			}
			clearWindow()
			step := "cleanup-retained-namespace-listing"
			if strings.HasSuffix(operation, "name") {
				step = "cleanup-retained-namespace-name"
			}
			captured := false
			restore := scylla.RunMutationBeforeForTest(first, step, func() {
				captured = true
				writeWindow()
			})
			var err error
			if strings.HasPrefix(operation, "foreground") {
				err = first.DeleteNamespaceWithResourceVersion(t.Context(), namespace.UID, "2")
			} else {
				err = first.DeleteNamespace(t.Context(), namespace.UID)
			}
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			var repair *datastore.RepairRequiredError
			require.ErrorAs(t, err, &repair)
			require.ErrorIs(t, repair.Compensation, datastore.ErrProjectionNotReady)
			held := readState()
			require.Nil(t, held[0], "the Namespace authority deletion already committed")
			require.Equal(t, before[1], held[1], "COPY preserves the unreleased Namespace name")
			if strings.HasSuffix(operation, "listing") {
				require.Equal(t, before[2], held[2])
			} else {
				require.Nil(t, held[2], "a late name refusal does not undo committed listing cleanup")
			}
			require.Equal(t, int64(1), held[3]["pending"], "committed deletion retains its repair ownership")
			ready, err := scylla.NamespaceCDCDeletionReadyForTest(t.Context(), second, namespace, true)
			require.False(t, ready)
			require.ErrorAs(t, err, &repair)
			require.ErrorIs(t, repair.Compensation, datastore.ErrProjectionNotReady)
			require.Equal(t, held, readState())
			window["Version"] = float64(2)
			writeWindow()
			ready, err = scylla.NamespaceCDCDeletionReadyForTest(t.Context(), second, namespace, true)
			require.False(t, ready)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.ErrorAs(t, err, &repair)
			require.ErrorIs(t, repair.Compensation, datastore.ErrRepairRequired)
			require.Equal(t, held, readState())
			clearWindow()
			captured = false
			restore = scylla.RunMutationBeforeForTest(second, step, func() {
				captured = true
				writeWindow()
			})
			ready, err = scylla.NamespaceCDCDeletionReadyForTest(t.Context(), second, namespace, true)
			restore()
			require.True(t, captured)
			require.False(t, ready)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.ErrorAs(t, err, &repair)
			require.ErrorIs(t, repair.Compensation, datastore.ErrRepairRequired)
			require.Equal(t, held, readState())
			clearWindow()
			begin()
			ready, err = scylla.NamespaceCDCDeletionReadyForTest(t.Context(), second, namespace, true)
			require.NoError(t, err)
			require.True(t, ready, "QUIESCING resumes existing CDC projection cleanup")
			settled := readState()
			for _, row := range settled[:3] {
				require.Nil(t, row)
			}
			require.Equal(t, held[3], settled[3], "CDC visibility recovery does not certify generic catalogue owner repair")
			clearWindow()
			window["Version"] = float64(1)
			attempt := &datastore.Namespace{UID: uuid.NewString(), Name: "retained-ns-compensate-" + uuid.NewString(),
				CreationTimestamp: birth}
			captured = false
			restore = scylla.RunMutationBeforeForTest(first, "create-retained-namespace-domain", func() {
				captured = true
				writeWindow()
			})
			err = first.CreateNamespace(t.Context(), attempt)
			restore()
			require.True(t, captured)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			_, err = second.GetNamespace(t.Context(), attempt.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			var reserved gocql.UUID
			require.ErrorIs(t, session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", attempt.Name).Scan(&reserved),
				gocql.ErrNotFound, "negative creation compensation remains available under COPY")
		})
	}
}

func prepareProductVariantNativeQuiescence(t *testing.T, store datastore.Datastore, session *gocql.Session) func() {
	t.Helper()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	worker := store.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	var generation map[string]any
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), &generation))
		return generation["Phase"] == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	control := map[string]any{
		"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
		"Coverage": generation["Coverage"], "Epoch": uuid.NewString(), "Phase": "QUIESCING",
	}
	for _, table := range []string{"product_variants_by_namespace", "product_variants_by_key"} {
		var id, version gocql.UUID
		require.NoError(t, session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
			generation["Keyspace"], table).Scan(&id))
		require.NoError(t, session.Query(`SELECT version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name=?`,
			generation["Keyspace"], table).Scan(&version))
		prefix := "Source"
		if table == "product_variants_by_key" {
			prefix = "Target"
		}
		control[prefix+"ID"], control[prefix+"Version"] = id.String(), version.String()
	}
	raw, err := json.Marshal(control)
	require.NoError(t, err)
	return func() {
		t.Helper()
		require.NoError(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), store, string(raw)))
	}
}

func TestProductVariantStorageMigrationRetainsAuthorityAndHistory(t *testing.T) {
	root, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(root.Close)
	keyspace := "gitstore_scylla_test_pv_upgrade_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, root.Query("CREATE KEYSPACE "+keyspace+
		" WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}").Exec())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		assert.NoError(t, root.Query("DROP KEYSPACE "+keyspace).
			WithContext(ctx).SetRequestTimeout(30*time.Second).Exec())
	})
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(),
		migrationSetThrough(t, "017_admission_diagnostics.cql")))
	history := func() map[string]map[string]any {
		rows, err := session.Query("SELECT name,checksum,done,writetime(done) FROM gocqlx_migrate").Iter().SliceMap()
		require.NoError(t, err)
		entries := make(map[string]map[string]any, len(rows))
		for _, row := range rows {
			entries[row["name"].(string)] = row
		}
		return entries
	}
	before := history()
	uid, created := gocql.TimeUUID(), time.Now().UTC().Truncate(time.Millisecond)
	spec := `{"productRef":{"name":"shirt"},"options":[{"option":"Color","value":"Blue"}]}`
	status := `{"foreign":{"count":9007199254740993}}`
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
		(namespace,creation_timestamp,uid,name,generation,resource_version,spec,body,status)
		VALUES (?,?,?,?,?,?,?,?,?)`, "retained", created, uid, "blue", int64(3), "7", spec, "retained body", status).Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp) VALUES (?,?,?)`, uid, "retained", created).Exec())

	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	after := history()
	for name, entry := range before {
		require.Equal(t, entry, after[name], "retained migration history must not change")
	}
	require.Contains(t, after, "018_product_variant_lifecycle.cql")
	require.Len(t, after, embeddedMigrationCount(t), "migrations append without rewriting applied history")
	var retainedNamespaceUID *gocql.UUID
	var retainedName, retainedOperation, retainedFence *string
	require.NoError(t, session.Query(`SELECT namespace_uid,initial_name,initial_operation_id,initial_write_fence
		FROM product_variants_by_uid WHERE uid=?`, uid).Scan(&retainedNamespaceUID, &retainedName, &retainedOperation, &retainedFence))
	require.Nil(t, retainedNamespaceUID)
	require.Nil(t, retainedName)
	require.Nil(t, retainedOperation)
	require.Nil(t, retainedFence, "forward DDL cannot invent ownership for a retained UID locator")
	cfg := testScyllaConfig(t)
	cfg.Keyspace, cfg.AutoMigrate = keyspace, false
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	retained, err := store.GetProductVariant(t.Context(), uid.String())
	require.NoError(t, err)
	assert.Equal(t, spec, string(retained.Spec), "migration must not synthesize keys or rewrite authored source")
	assert.Equal(t, status, string(retained.Status))
	assert.Equal(t, "retained body", retained.Body)
	assert.Equal(t, "7", retained.ResourceVersion)
	assert.Equal(t, int64(3), retained.Generation)
	var copied gocql.UUID
	assert.ErrorIs(t, session.Query("SELECT uid FROM product_variants_by_key LIMIT 1").Scan(&copied), gocql.ErrNotFound,
		"DDL alone must not convert or activate a new authority")
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
		(namespace,creation_timestamp,uid,name,resource_version,spec,body)
		VALUES (?,?,?,?,?,?,?)`, "retained", created, uid, "blue", "999", "{}", "unverified shadow").Exec())
	stillRetained, err := store.GetProductVariant(t.Context(), uid.String())
	require.NoError(t, err)
	assert.Equal(t, "7", stillRetained.ResourceVersion, "shadow existence is not verified cutover")
	assert.Equal(t, "retained body", stillRetained.Body)
	initialUID := gocql.UUID(uuid.New())
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
		VALUES (?,?,?,?,?,?,?)`, initialUID, "initial", created, gocql.UUID(uuid.New()), "candidate", uuid.NewString(), uuid.NewString()).Exec())
	snapshot, err := scylla.ReadGenericProjectionSnapshotForTest(t.Context(), store)
	require.NoError(t, err)
	foundRetained := false
	for _, projection := range snapshot.Projections {
		if projection.Table == "product_variants_by_uid" {
			require.NotEqual(t, initialUID.String(), projection.UID, "allocation ownership cannot be classified as a generic orphan projection")
			foundRetained = foundRetained || projection.UID == uid.String()
		}
	}
	require.True(t, foundRetained, "generic audit must preserve ordinary unowned legacy UID discovery")
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	assert.Equal(t, after, history(), "forward re-entry must preserve all recorded checksums and completion times")

	for _, column := range []string{"namespace", "creation_timestamp", "uid"} {
		var kind string
		require.NoError(t, session.Query("SELECT kind FROM system_schema.columns WHERE keyspace_name=? AND table_name=? AND column_name=?",
			keyspace, "product_variants_by_key", column).Scan(&kind))
		assert.Equal(t, "partition_key", kind, "each resource has its own authority partition")
	}
	for _, view := range []string{
		"product_variants_by_namespace_v2", "product_variants_by_parent_name",
		"product_variants_by_product_uid", "product_variants_by_pending", "product_variants_by_global",
	} {
		var base string
		require.NoError(t, session.Query("SELECT base_table_name FROM system_schema.views WHERE keyspace_name=? AND view_name=?",
			keyspace, view).Scan(&base))
		assert.Equal(t, "product_variants_by_key", base)
	}
	var base string
	require.NoError(t, session.Query("SELECT base_table_name FROM system_schema.views WHERE keyspace_name=? AND view_name=?",
		keyspace, "product_variant_relation_heads_by_pending").Scan(&base))
	assert.Equal(t, "product_variant_relation_heads_by_product", base)
	for view, table := range map[string]string{
		"product_variant_names_by_bucket":        "product_variant_names_by_key",
		"product_variant_skus_by_bucket":         "product_variant_skus_by_key",
		"product_variant_combinations_by_bucket": "product_variant_combinations_by_key",
	} {
		require.NoError(t, session.Query("SELECT base_table_name FROM system_schema.views WHERE keyspace_name=? AND view_name=?",
			keyspace, view).Scan(&base))
		assert.Equal(t, table, base)
	}
}
