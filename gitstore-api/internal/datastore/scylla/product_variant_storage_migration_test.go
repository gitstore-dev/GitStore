// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"crypto/sha256"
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

func TestProductVariantNativeRetainedSourceCopy(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace, uid := "retained-copy-"+uuid.NewString(), uuid.New()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	spec := `{"productRef":{"name":"legacy"},"options":[{"option":"Color","value":"Blue"}],"price":{"amount":"unparseable"}}`
	status := `{"foreign":{"integer":9007199254740993}}`
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
		(namespace,creation_timestamp,uid,name,generation,resource_version,spec,body,status,sku,labels,annotations,
		creation_actor,source_path,git_commit_sha,git_ref,finalizers)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace, birth, gocql.UUID(uid), "retained",
		int64(9007199254740993), "7", spec, "accepted retained body", status, " Retained SKU ",
		map[string]string{"legacy": "label"}, map[string]string{"foreign": "annotation"},
		"legacy actor", "catalog/legacy.yaml", "legacy commit", "refs/heads/retained", []string{"legacy/finalizer"}).Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp) VALUES (?,?,?)`, gocql.UUID(uid), namespace, birth).Exec())
	prepare := func() *scylla.ProductVariantRetainedCopyForTest {
		t.Helper()
		frame, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.NoError(t, err)
		return frame
	}
	snapshot := func(table string) string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT JSON * FROM `+table+
			` WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&raw))
		return raw
	}
	original := snapshot("product_variants_by_namespace")
	frame, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Nil(t, frame, "there is no automatic maintenance-window or drain attestation")
	require.ErrorIs(t, scylla.RecoverProductVariantRetainedCopyTurnForTest(t.Context(), first), datastore.ErrProjectionNotReady)
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	worker := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	var generation map[string]any
	var generationRaw string
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&generationRaw))
		require.NoError(t, json.Unmarshal([]byte(generationRaw), &generation))
		return generation["Phase"] == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	schema := func(table string) (string, string) {
		t.Helper()
		var id, version gocql.UUID
		require.NoError(t, session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
			generation["Keyspace"], table).Scan(&id))
		require.NoError(t, session.Query(`SELECT version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name=?`,
			generation["Keyspace"], table).Scan(&version))
		return id.String(), version.String()
	}
	sourceID, sourceVersion := schema("product_variants_by_namespace")
	targetID, targetVersion := schema("product_variants_by_key")
	now := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Second)
	window := map[string]any{
		"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"], "Coverage": generation["Coverage"],
		"Epoch": uuid.NewString(), "Phase": "COPYING", "DrainDigest": strings.Repeat("a", 64),
		"QuiescedAt": now.Add(-time.Second), "DrainedAt": now,
		"SourceID": sourceID, "SourceVersion": sourceVersion, "TargetID": targetID, "TargetVersion": targetVersion,
	}
	writeWindow := func() {
		t.Helper()
		raw, err := json.Marshal(window)
		require.NoError(t, err)
		require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
			(scope,namespace_uid,cursor) VALUES ('ProductVariantRetainedCopy',?,?)`, root, string(raw)).Exec())
	}
	resetTarget := func() {
		t.Helper()
		require.NoError(t, session.Query(`DELETE FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
	}
	t.Run("explicit barrier establishment is fenced and resumable", func(t *testing.T) {
		barrier := make(map[string]any, len(window))
		for key, value := range window {
			barrier[key] = value
		}
		barrier["Phase"], barrier["QuiescedAt"], barrier["DrainedAt"], barrier["DrainDigest"] = "QUIESCING", time.Time{}, time.Time{}, ""
		request, err := json.Marshal(barrier)
		require.NoError(t, err)
		reset := func() {
			t.Helper()
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
		}
		defer reset()
		read := func() (string, int64, error) {
			var raw string
			var timestamp int64
			err := session.Query(`SELECT cursor,writetime(cursor) FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&raw, &timestamp)
			return raw, timestamp, err
		}
		require.NoError(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), first, string(request)))
		stored, timestamp, err := read()
		require.NoError(t, err)
		require.JSONEq(t, string(request), stored)
		indented, err := json.MarshalIndent(barrier, "", "  ")
		require.NoError(t, err)
		require.NoError(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), second, string(indented)))
		retried, retriedAt, err := read()
		require.NoError(t, err)
		require.Equal(t, stored, retried)
		require.Equal(t, timestamp, retriedAt, "same-operation retry does not rewrite the barrier")
		require.ErrorIs(t, second.DeleteProductVariant(t.Context(), uid.String()), datastore.ErrProjectionNotReady)
		for _, position := range []string{"before", "after"} {
			t.Run("lost establishment acknowledgement "+position, func(t *testing.T) {
				reset()
				restore := scylla.FailMutationBeforeForTest(second, "begin-retained-variant-quiescence")
				if position == "after" {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "begin-retained-variant-quiescence")
				}
				defer restore()
				require.Error(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), second, string(request)))
				if position == "before" {
					_, _, err := read()
					require.ErrorIs(t, err, gocql.ErrNotFound)
				} else {
					stored, timestamp, err = read()
					require.NoError(t, err)
					require.JSONEq(t, string(request), stored)
					require.ErrorIs(t, first.DeleteProductVariant(t.Context(), uid.String()), datastore.ErrProjectionNotReady)
				}
				restore()
				require.NoError(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), first, string(request)))
				if position == "after" {
					retried, retriedAt, err := read()
					require.NoError(t, err)
					require.Equal(t, stored, retried)
					require.Equal(t, timestamp, retriedAt)
				}
			})
		}
		t.Run("competing handoff remains protected", func(t *testing.T) {
			reset()
			restore := scylla.RunMutationBeforeForTest(second, "begin-retained-variant-quiescence", writeWindow)
			defer restore()
			require.ErrorIs(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), second, string(request)), datastore.ErrConflict)
			stored, timestamp, err := read()
			require.NoError(t, err)
			restore()
			require.ErrorIs(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), first, string(request)), datastore.ErrConflict)
			retried, retriedAt, err := read()
			require.NoError(t, err)
			require.Equal(t, stored, retried)
			require.Equal(t, timestamp, retriedAt)
		})
		t.Run("target schema mismatch cannot establish barrier", func(t *testing.T) {
			reset()
			barrier["TargetVersion"] = uuid.NewString()
			mismatched, err := json.Marshal(barrier)
			require.NoError(t, err)
			require.ErrorIs(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), first, string(mismatched)), datastore.ErrConflict)
			_, _, err = read()
			require.ErrorIs(t, err, gocql.ErrNotFound)
		})
		t.Run("generation change before establishment remains held", func(t *testing.T) {
			reset()
			var originalGeneration string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&originalGeneration))
			var changed map[string]any
			require.NoError(t, json.Unmarshal([]byte(originalGeneration), &changed))
			changed["Coverage"] = uuid.NewString()
			changedRaw, err := json.Marshal(changed)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantProjection' AND namespace_uid=?`, originalGeneration, root).Exec())
			}()
			restore := scylla.RunMutationBeforeForTest(second, "begin-retained-variant-quiescence", func() {
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
					WHERE scope='ProductVariantProjection' AND namespace_uid=?`, string(changedRaw), root).Exec())
			})
			defer restore()
			require.ErrorIs(t, scylla.BeginProductVariantRetainedQuiescenceForTest(t.Context(), second, string(request)), datastore.ErrConflict)
			_, _, err = read()
			require.ErrorIs(t, err, gocql.ErrNotFound)
		})
		require.Equal(t, original, snapshot("product_variants_by_namespace"))
	})
	writeWindow()
	t.Run("closed copy holds source grants before clock initialization", func(t *testing.T) {
		grantNamespace := "copy-source-grant-" + uuid.NewString()
		grant := func(kind string) error {
			return scylla.ExerciseTranslationTargetSourceGrantForTest(t.Context(), second, grantNamespace, kind)
		}
		readClock := func() ([3]string, error) {
			var clock [3]string
			err := session.Query(`SELECT translation_epoch,translation_owner,translation_coverage_epoch
				FROM translation_target_mutations_by_namespace WHERE namespace=?`, grantNamespace).
				Consistency(gocql.Serial).Scan(&clock[0], &clock[1], &clock[2])
			return clock, err
		}
		quiesced, drained, digest := window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"]
		defer func() {
			window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "COPYING", quiesced, drained, digest
			writeWindow()
		}()
		require.ErrorIs(t, grant("ProductVariant"), datastore.ErrProjectionNotReady)
		_, err := readClock()
		require.ErrorIs(t, err, gocql.ErrNotFound, "closed COPY must not initialize a new source clock")
		window["Phase"] = "FUTURE"
		writeWindow()
		require.ErrorIs(t, grant("ProductVariant"), datastore.ErrRepairRequired)
		_, err = readClock()
		require.ErrorIs(t, err, gocql.ErrNotFound)
		window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "QUIESCING", time.Time{}, time.Time{}, ""
		writeWindow()
		require.NoError(t, grant("ProductVariant"), "quiescing can settle existing source workflows")
		quiet, err := readClock()
		require.NoError(t, err)
		require.Empty(t, quiet[1])
		for _, phase := range []string{"COPYING", "FUTURE"} {
			window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "QUIESCING", time.Time{}, time.Time{}, ""
			writeWindow()
			called := false
			restore := scylla.RunMutationBeforeForTest(second, "reserve-target-source", func() {
				called = true
				window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = phase, quiesced, drained, digest
				writeWindow()
			})
			expected := datastore.ErrProjectionNotReady
			if phase == "FUTURE" {
				expected = datastore.ErrRepairRequired
			}
			err := grant("ProductVariant")
			restore()
			require.True(t, called)
			require.ErrorIs(t, err, expected)
			held, err := readClock()
			require.NoError(t, err)
			require.Equal(t, quiet, held, "late handoff changes cannot mint clock ownership")
		}
		window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "COPYING", quiesced, drained, digest
		writeWindow()
		require.ErrorIs(t, grant("ProductVariant"), datastore.ErrProjectionNotReady)
		held, err := readClock()
		require.NoError(t, err)
		require.Equal(t, quiet, held, "COPY cannot advance idle clock authority")
		require.NoError(t, grant("Collection"), "other Kinds retain their existing grant behavior")
		require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
		require.NoError(t, grant("ProductVariant"), "ordinary grants remain available without a handoff")
	})
	t.Run("closed copy holds private source recovery but quiescing permits settlement", func(t *testing.T) {
		fences := first.(datastore.TranslationTargetWriteFenceStore)
		recovery := second.(interface {
			RecoverTranslationTargetWrite(context.Context, datastore.TranslationTargetKey) error
		})
		key := datastore.TranslationTargetKey{
			NamespaceUID: uuid.NewString(), APIVersion: "catalog.gitstore.dev/v1beta1",
			Kind: "ProductVariant", Name: "missing-source",
		}
		recoveryUID := uuid.NewString()
		proof, err := json.Marshal(map[string]any{"Namespace": namespace})
		require.NoError(t, err)
		intent := datastore.TranslationTargetWriteIntent{
			ID: uuid.NewString(), NextUID: recoveryUID, CreationTimestamp: birth,
			SourceDigest: strings.Repeat("b", 64), SourceProof: string(proof),
		}
		pending, err := fences.BeginTranslationTargetWrite(t.Context(), key, intent, "")
		require.NoError(t, err)
		quiesced, drained, digest := window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"]
		defer func() {
			window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "COPYING", quiesced, drained, digest
			writeWindow()
		}()
		require.ErrorIs(t, recovery.RecoverTranslationTargetWrite(t.Context(), key), datastore.ErrProjectionNotReady)
		held, err := fences.GetTranslationTargetFence(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, pending, held, "copying cannot consume pending source recovery")
		var retired bool
		require.ErrorIs(t, session.Query(`SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`,
			key.Kind, gocql.UUID(uuid.MustParse(recoveryUID))).Scan(&retired), gocql.ErrNotFound,
			"copying cannot mint cancellation or retirement authority")
		window["Phase"] = "ACTIVE"
		writeWindow()
		require.ErrorIs(t, recovery.RecoverTranslationTargetWrite(t.Context(), key), datastore.ErrRepairRequired)
		window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "QUIESCING", time.Time{}, time.Time{}, ""
		writeWindow()
		require.NoError(t, recovery.RecoverTranslationTargetWrite(t.Context(), key),
			"admitted source work can settle before the copy window closes")
		settled, err := fences.GetTranslationTargetFence(t.Context(), key)
		require.NoError(t, err)
		require.Equal(t, datastore.TranslationTargetStable, settled.Phase)
		require.NoError(t, session.Query(`SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`,
			key.Kind, gocql.UUID(uuid.MustParse(recoveryUID))).Scan(&retired))
		require.True(t, retired)
		window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "COPYING", quiesced, drained, digest
		writeWindow()
		require.NoError(t, recovery.RecoverTranslationTargetWrite(t.Context(), key), "stable target recovery remains a no-op")
		other := key
		other.Kind = "Collection"
		intent.ID, intent.NextUID = uuid.NewString(), uuid.NewString()
		_, err = fences.BeginTranslationTargetWrite(t.Context(), other, intent, "")
		require.NoError(t, err)
		require.NoError(t, recovery.RecoverTranslationTargetWrite(t.Context(), other), "other Kinds are not held by Variant copy")
		require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
		key.Name = "missing-source-without-handoff"
		intent.ID, intent.NextUID = uuid.NewString(), uuid.NewString()
		_, err = fences.BeginTranslationTargetWrite(t.Context(), key, intent, "")
		require.NoError(t, err)
		require.NoError(t, recovery.RecoverTranslationTargetWrite(t.Context(), key), "missing handoffs preserve ordinary recovery")
		require.Equal(t, original, snapshot("product_variants_by_namespace"))
	})
	t.Run("quiescing barrier blocks ingress without attesting drain", func(t *testing.T) {
		captured := prepare()
		quiesced, drained, digest := window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"]
		defer func() {
			window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "COPYING", quiesced, drained, digest
			writeWindow()
		}()
		window["Phase"], window["QuiescedAt"], window["DrainedAt"], window["DrainDigest"] = "QUIESCING", time.Time{}, time.Time{}, ""
		writeWindow()
		require.ErrorIs(t, second.DeleteProductVariant(t.Context(), uid.String()), datastore.ErrProjectionNotReady)
		frame, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Nil(t, frame)
		applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, captured)
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.False(t, applied, "a barrier revokes the previously captured copy window")
		require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrProjectionNotReady)
		for _, scope := range []string{"ProductVariantRetainedCopySchedule", "ProductVariantRetainedCopyTraversal",
			"ProductVariantRetainedIdentityTraversal", "ProductVariantRetainedLifecycleTraversal", "ProductVariantRetainedClaimsTraversal"} {
			var raw string
			require.ErrorIs(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw), gocql.ErrNotFound,
				"an ingress barrier cannot initialize retained work")
		}
		require.Equal(t, original, snapshot("product_variants_by_namespace"))
	})
	t.Run("closed handoff refuses legacy authoring ingress", func(t *testing.T) {
		current, err := first.GetProductVariant(t.Context(), uid.String())
		require.NoError(t, err)
		update := *current
		update.ResourceVersion = "8"
		candidate := &datastore.ProductVariant{
			UID: uuid.NewString(), Namespace: namespace, Name: "new-retained", ResourceVersion: "1",
		}
		for name, write := range map[string]func() error{
			"create": func() error { return second.CreateProductVariant(t.Context(), candidate) },
			"update": func() error { return second.UpdateProductVariant(t.Context(), &update, "7") },
			"delete": func() error { return second.DeleteProductVariant(t.Context(), uid.String()) },
			"delete with version": func() error {
				return second.DeleteProductVariantWithResourceVersion(t.Context(), uid.String(), "7")
			},
		} {
			t.Run(name, func(t *testing.T) {
				require.ErrorIs(t, write(), datastore.ErrProjectionNotReady)
				require.Equal(t, original, snapshot("product_variants_by_namespace"))
			})
		}
		require.True(t, candidate.CreationTimestamp.IsZero(), "blocked ingress never starts source preparation")
		window["Phase"] = "ACTIVE"
		writeWindow()
		require.ErrorIs(t, second.DeleteProductVariant(t.Context(), uid.String()), datastore.ErrRepairRequired)
		window["Phase"] = "COPYING"
		writeWindow()
	})
	t.Run("opaque envelope and independent actor resume", func(t *testing.T) {
		frame := prepare()
		applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
		require.NoError(t, err)
		require.True(t, applied)
		var copied, expected map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(snapshot("product_variants_by_key")), &copied))
		require.NoError(t, json.Unmarshal([]byte(original), &expected))
		for _, column := range []string{"namespace_uid", "mutation_intent", "combination_hash", "namespace_bucket",
			"global_bucket", "parent_name_bucket", "parent_uid_bucket", "pending_bucket"} {
			require.Equal(t, json.RawMessage("null"), copied[column], column)
			delete(copied, column)
		}
		var fence string
		require.NoError(t, json.Unmarshal(copied["write_fence"], &fence))
		require.NotEmpty(t, fence)
		delete(copied, "write_fence")
		require.Equal(t, expected, copied, "accepted text, large integers, nulls, origin and metadata remain exact")
		before := snapshot("product_variants_by_key")
		var timestamp, resumed int64
		require.NoError(t, session.Query(`SELECT writetime(resource_version) FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&timestamp))
		frame = prepare()
		applied, err = scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
		require.NoError(t, err)
		require.False(t, applied)
		require.Equal(t, before, snapshot("product_variants_by_key"))
		require.NoError(t, session.Query(`SELECT writetime(resource_version) FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&resumed))
		require.Equal(t, timestamp, resumed, "resume does not rewrite a copied row")
		retained, err := first.GetProductVariant(t.Context(), uid.String())
		require.NoError(t, err)
		require.Equal(t, spec, string(retained.Spec))
		require.Equal(t, status, string(retained.Status))
		require.Equal(t, " Retained SKU ", retained.SKU)
		require.Equal(t, original, snapshot("product_variants_by_namespace"))
		var token int64
		require.NoError(t, session.Query(`SELECT token(uid) FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		lane := fmt.Sprintf("ProductVariantProjectionClaims/13/%02d", shard)
		work := map[string]any{
			"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
			"Coverage": generation["Coverage"], "Family": 13, "Shard": shard,
		}
		for _, scope := range []string{"ProductVariantProjectionClaims", lane} {
			if scope == lane {
				work["Claim"] = map[string]any{"UID": uid.String()}
			}
			raw, err := json.Marshal(work)
			require.NoError(t, err)
			require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
				(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
		}
		require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, lane+"/verification", root).Scan(&raw))
		var observation struct {
			Outcome, OwnerDigest string
			UID                  json.RawMessage
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &observation))
		require.Equal(t, "SOURCE_UNVERIFIED", observation.Outcome, "a copied envelope cannot certify native UID correspondence")
		require.Empty(t, observation.OwnerDigest)
		require.True(t, len(observation.UID) == 0 || string(observation.UID) == "null")
	})
	t.Run("same epoch refreshes an unreadied shadow without normalization", func(t *testing.T) {
		frame, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.NoError(t, err)
		_, err = scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			require.NoError(t, session.Query(`UPDATE product_variants_by_namespace
				SET body=?,resource_version=?,generation=?,status=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				"accepted retained body", "7", int64(9007199254740993), status, namespace, birth, gocql.UUID(uid)).Exec())
			frame, err := scylla.PrepareProductVariantRetainedCopyForTest(ctx, first, namespace, birth, uid.String())
			require.NoError(t, err)
			_, err = scylla.CompareProductVariantRetainedCopyForTest(ctx, first, frame)
			require.NoError(t, err)
		})
		before := snapshot("product_variants_by_key")
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace
			SET body=?,resource_version=?,generation=?,status=null WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			"new accepted retained body", "8", int64(9007199254740994), namespace, birth, gocql.UUID(uid)).Exec())
		frame, err = scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.NoError(t, err)
		concurrent, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), second, namespace, birth, uid.String())
		require.NoError(t, err)
		applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
		require.NoError(t, err)
		require.True(t, applied)
		var timestamp, resumed int64
		require.NoError(t, session.Query(`SELECT writetime(body) FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&timestamp))
		applied, err = scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, concurrent)
		require.NoError(t, err)
		require.False(t, applied, "another actor's identical refresh is already complete")
		require.NoError(t, session.Query(`SELECT writetime(body) FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&resumed))
		require.Equal(t, timestamp, resumed)
		var old, refreshed, accepted map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(before), &old))
		require.NoError(t, json.Unmarshal([]byte(snapshot("product_variants_by_key")), &refreshed))
		require.NoError(t, json.Unmarshal([]byte(snapshot("product_variants_by_namespace")), &accepted))
		require.Equal(t, old["write_fence"], refreshed["write_fence"], "refresh retains copy ownership")
		for column, value := range accepted {
			require.Equal(t, value, refreshed[column], column)
		}
		require.Equal(t, json.RawMessage("null"), refreshed["status"])
		require.Equal(t, json.RawMessage("null"), refreshed["namespace_uid"], "refresh does not activate native authority")
		frame, err = scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.NoError(t, err)
		applied, err = scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
		require.False(t, applied, "an unchanged refreshed source remains idempotent")
	})
	t.Run("refresh compares every captured shadow cell", func(t *testing.T) {
		changes := map[string]string{
			"name": `"changed"`, "api_version": `"changed"`, "kind": `"changed"`,
			"generation": `9007199254740992`, "resource_version": `"changed"`, "revision": `"changed"`,
			"creation_actor": `"changed"`, "update_timestamp": `"2026-01-01 00:00:00.000Z"`, "update_actor": `"changed"`,
			"labels": `{"changed":"value"}`, "annotations": `{"changed":"value"}`, "owner_references": `"changed"`,
			"finalizers": `["changed"]`, "deletion_timestamp": `"2026-01-01 00:00:00.000Z"`,
			"repository_id": `"` + uuid.NewString() + `"`, "source_path": `"changed"`,
			"git_commit_sha": `"changed"`, "git_ref": `"changed"`, "spec": `"changed"`, "body": `"changed"`,
			"status": `""`, "sku": `"changed"`, "product_ref_name": `"changed"`,
			"translation_source_identity": `"changed"`, "translation_retired": `true`,
			"namespace_uid": `"` + uuid.NewString() + `"`, "write_fence": `"` + uuid.NewString() + `"`,
			"mutation_intent": `""`, "combination_hash": `"changed"`, "namespace_bucket": `"changed"`,
			"global_bucket": `"changed"`, "parent_name_bucket": `"changed"`, "parent_uid_bucket": `"changed"`,
			"pending_bucket": `"changed"`,
		}
		for column, value := range changes {
			t.Run(column, func(t *testing.T) {
				resetTarget()
				frame := prepare()
				_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
				require.NoError(t, err)
				if column == "status" {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET status=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				}
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "new accepted body", namespace, birth, gocql.UUID(uid)).Exec())
				frame = prepare()
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET `+column+`=fromJson(?)
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, value, namespace, birth, gocql.UUID(uid)).Exec())
				changed := snapshot("product_variants_by_key")
				applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
				require.False(t, applied)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.Equal(t, changed, snapshot("product_variants_by_key"), "a changed preimage cannot be overwritten")
				if column == "namespace_uid" || column == "write_fence" || column == "mutation_intent" ||
					column == "combination_hash" || strings.HasSuffix(column, "_bucket") {
					_, err = scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
					require.ErrorIs(t, err, datastore.ErrConflict, "fresh preparation cannot adopt native or foreign authority")
				}
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
			})
		}
		resetTarget()
		frame := prepare()
		_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
	})
	t.Run("refresh interruption preserves resumable ownership", func(t *testing.T) {
		for _, stage := range []string{"before", "after"} {
			t.Run(stage, func(t *testing.T) {
				resetTarget()
				frame := prepare()
				_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "refreshed retained body", namespace, birth, gocql.UUID(uid)).Exec())
				frame = prepare()
				restore := scylla.FailMutationBeforeForTest(second, "copy-retained-variant-source")
				if stage == "after" {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "copy-retained-variant-source")
				}
				_, err = scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
				require.Error(t, err)
				restore()
				var timestamp, resumed int64
				require.NoError(t, session.Query(`SELECT writetime(body) FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&timestamp))
				frame = prepare()
				applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
				require.NoError(t, err)
				require.Equal(t, stage == "before", applied)
				require.NoError(t, session.Query(`SELECT writetime(body) FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&resumed))
				if stage == "after" {
					require.Equal(t, timestamp, resumed, "lost acknowledgement does not cause a duplicate refresh")
				}
				retained, err := first.GetProductVariant(t.Context(), uid.String())
				require.NoError(t, err)
				require.Equal(t, "refreshed retained body", retained.Body, "the old API still serves original authority")
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
			})
		}
		frame := prepare()
		_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
	})
	t.Run("bounded traversal resumes physical sources without UID invention", func(t *testing.T) {
		orphan, orphanBirth := uuid.New(), birth.Add(-time.Millisecond)
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
			(namespace,creation_timestamp,uid,name,body,resource_version,spec)
			VALUES (?,?,?,?,?,?,?)`, namespace, orphanBirth, gocql.UUID(orphan), "orphan", "retained orphan body", "2", spec).Exec())
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace) FROM product_variants_by_namespace
			WHERE namespace=? LIMIT 1`, namespace).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		scope := "ProductVariantRetainedCopyTraversal"
		lane := fmt.Sprintf("%s/%02d", scope, shard)
		digest := func() string {
			raw, err := json.Marshal(window)
			require.NoError(t, err)
			return fmt.Sprintf("%x", sha256.Sum256(raw))
		}
		checkpoint := func() map[string]any {
			return map[string]any{"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
				"Coverage": generation["Coverage"], "Shard": shard, "WindowDigest": digest()}
		}
		write := func(scope string, work map[string]any) {
			raw, err := json.Marshal(work)
			require.NoError(t, err)
			require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
				(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
		}
		turn := func(actor datastore.Datastore) error {
			write(scope, checkpoint())
			return scylla.RecoverProductVariantRetainedCopyTurnForTest(t.Context(), actor)
		}
		read := func(scope string) (string, map[string]any) {
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
			var work map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &work))
			return raw, work
		}
		require.NoError(t, turn(first))
		_, work := read(lane)
		require.Equal(t, uid.String(), work["Pending"].(map[string]any)["UID"])
		require.NoError(t, turn(second))
		_, work = read(lane)
		require.Nil(t, work["Pending"])
		require.NotNil(t, work["Cursor"], "a physical second row requires another bounded page")
		require.NoError(t, turn(first))
		pending, work := read(lane)
		require.Equal(t, orphan.String(), work["Pending"].(map[string]any)["UID"])
		require.Error(t, turn(second), "a missing ordinary UID locator is held, not synthesized")
		_, scheduled := read(scope)
		require.Equal(t, float64((shard+1)%64), scheduled["Shard"], "a held source does not monopolize the scheduler")
		held, _ := read(lane)
		require.Equal(t, pending, held)
		var body string
		require.ErrorIs(t, session.Query(`SELECT body FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, orphanBirth, gocql.UUID(orphan)).Scan(&body), gocql.ErrNotFound)
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
			(uid,namespace,creation_timestamp) VALUES (?,?,?)`, gocql.UUID(orphan), namespace, orphanBirth).Exec())
		require.NoError(t, turn(second))
		_, work = read(lane)
		require.Nil(t, work["Pending"])
		if work["Exhausted"] != true {
			require.NoError(t, turn(first), "Scylla may require a final empty physical page")
			_, work = read(lane)
			require.Nil(t, work["Pending"])
		}
		require.Equal(t, true, work["Exhausted"], "exhaustion is only traversal progress")
		require.NoError(t, session.Query(`SELECT body FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, orphanBirth, gocql.UUID(orphan)).Scan(&body))
		require.Equal(t, "retained orphan body", body)
		var namespaceUID *gocql.UUID
		require.NoError(t, session.Query(`SELECT namespace_uid FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, orphanBirth, gocql.UUID(orphan)).Scan(&namespaceUID))
		require.Nil(t, namespaceUID, "traversal cannot activate native authority")
		write(scope, checkpoint())
		window["DrainDigest"] = strings.Repeat("b", 64)
		writeWindow()
		require.NoError(t, scylla.RecoverProductVariantRetainedCopyTurnForTest(t.Context(), first))
		_, work = read(scope)
		require.Equal(t, digest(), work["WindowDigest"])
		require.Equal(t, float64(0), work["Shard"], "a new handoff restarts scheduling")
		require.NoError(t, turn(second))
		_, work = read(lane)
		require.Equal(t, uid.String(), work["Pending"].(map[string]any)["UID"], "old-window exhaustion cannot skip retained sources")
		window["DrainDigest"] = strings.Repeat("a", 64)
		writeWindow()
		work = checkpoint()
		work["Cursor"] = []byte{1, 2, 3}
		write(lane, work)
		require.ErrorIs(t, turn(first), datastore.ErrRepairRequired)
		_, work = read(lane)
		require.Nil(t, work["Cursor"], "invalid physical paging state restarts bounded discovery")
		for _, stage := range []string{"before", "after"} {
			t.Run("lost traversal acknowledgement "+stage, func(t *testing.T) {
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "traversal "+stage, namespace, birth, gocql.UUID(uid)).Exec())
				work := checkpoint()
				work["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": birth, "UID": uid.String()}
				work["Exhausted"], work["LastScan"] = true, time.Now().UTC().Truncate(time.Millisecond)
				write(lane, work)
				restore := scylla.FailMutationBeforeForTest(second, "advance-retained-variant-copy-lane")
				if stage == "after" {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "advance-retained-variant-copy-lane")
				}
				require.Error(t, turn(second))
				restore()
				var timestamp, resumed int64
				require.NoError(t, session.Query(`SELECT writetime(body) FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&timestamp))
				require.NoError(t, turn(first))
				_, work = read(lane)
				require.Nil(t, work["Pending"])
				require.NoError(t, session.Query(`SELECT writetime(body) FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&resumed))
				require.Equal(t, timestamp, resumed, "resuming persisted progress never duplicates the completed copy")
			})
		}
		work = checkpoint()
		work["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": birth, "UID": uid.String()}
		write(lane, work)
		pending, _ = read(lane)
		restore := scylla.RunMutationBeforeForTest(second, "advance-retained-variant-copy-lane", func() {
			window["Phase"] = "ACTIVE"
			writeWindow()
		})
		require.ErrorIs(t, turn(second), datastore.ErrConflict)
		restore()
		held, _ = read(lane)
		require.Equal(t, pending, held, "late handoff drift cannot consume persisted source work")
		window["Phase"] = "COPYING"
		writeWindow()
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
		frame := prepare()
		_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
	})
	t.Run("automatic maintenance schedules retained traversal without activating authority", func(t *testing.T) {
		scope := "ProductVariantRetainedCopySchedule"
		require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Exec())
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace) FROM product_variants_by_namespace
			WHERE namespace=? LIMIT 1`, namespace).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		raw, err := json.Marshal(window)
		require.NoError(t, err)
		digest := fmt.Sprintf("%x", sha256.Sum256(raw))
		checkpoint := func() map[string]any {
			return map[string]any{"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
				"Coverage": generation["Coverage"], "Shard": shard, "WindowDigest": digest}
		}
		write := func(scope string, value map[string]any) string {
			t.Helper()
			raw, err := json.Marshal(value)
			require.NoError(t, err)
			require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
				(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
			return string(raw)
		}
		read := func(scope string) map[string]any {
			t.Helper()
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
			var value map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &value))
			return value
		}
		require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		require.Equal(t, float64(0), read(scope)["Next"], "the public worker initializes durable retained scheduling")
		work := checkpoint()
		work["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": birth, "UID": uid.String()}
		lane := fmt.Sprintf("ProductVariantRetainedCopyTraversal/%02d", shard)
		write("ProductVariantRetainedCopyTraversal", checkpoint())
		write(lane, work)
		require.NoError(t, second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().
			RecoverTranslationTargetMaintenanceTurn(t.Context()))
		require.Equal(t, float64(1), read(scope)["Next"])
		require.Nil(t, read(lane)["Pending"])
		var namespaceUID *gocql.UUID
		require.NoError(t, session.Query(`SELECT namespace_uid FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&namespaceUID))
		require.Nil(t, namespaceUID, "automatic copying does not adopt or activate native authority")
		for _, stage := range []string{"before", "after"} {
			t.Run("lost scheduling acknowledgement "+stage, func(t *testing.T) {
				schedule := read(scope)
				schedule["Next"] = 0
				write(scope, schedule)
				pending := write(lane, work)
				restore := scylla.FailMutationBeforeForTest(second, "schedule-retained-variant-traversal")
				if stage == "after" {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "schedule-retained-variant-traversal")
				}
				defer restore()
				require.Error(t, second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().
					RecoverTranslationTargetMaintenanceTurn(t.Context()))
				expected := float64(0)
				if stage == "after" {
					expected = 1
				}
				require.Equal(t, expected, read(scope)["Next"])
				var held string
				require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, lane, root).Scan(&held))
				require.Equal(t, pending, held, "a scheduling response cannot acknowledge retained source work")
				restore()
				for range 4 {
					write("ProductVariantRetainedCopyTraversal", checkpoint())
					_ = worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
					if read(lane)["Pending"] == nil {
						break
					}
				}
				require.Nil(t, read(lane)["Pending"], "an independent actor returns to the unacknowledged lane")
			})
		}
		missing := uuid.NewString()
		work["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": birth, "UID": missing}
		pending := write(lane, work)
		for _, next := range []int{2, 3, 0, 1} {
			write("ProductVariantRetainedCopyTraversal", checkpoint())
			err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			if next == 1 {
				require.Error(t, err, "missing identity retains source work")
			}
			require.Equal(t, float64(next), read(scope)["Next"], "held work cannot monopolize retained scheduling")
		}
		var held string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, lane, root).Scan(&held))
		require.Equal(t, pending, held)
		window["DrainDigest"] = strings.Repeat("b", 64)
		writeWindow()
		require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		require.Equal(t, float64(0), read(scope)["Next"], "a changed handoff restarts scheduling without consuming old work")
		require.NotEqual(t, digest, read(scope)["WindowDigest"])
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, lane, root).Scan(&held))
		require.Equal(t, pending, held)
		window["DrainDigest"] = strings.Repeat("a", 64)
		writeWindow()
		schedule := read(scope)
		schedule["Next"] = 4
		invalid := write(scope, schedule)
		require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&held))
		require.Equal(t, invalid, held, "unknown scheduler positions are not reset")
	})
	t.Run("retained identity correspondence is not ownership adoption", func(t *testing.T) {
		frame := prepare()
		_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
		prepareIdentity := func() (*scylla.ProductVariantRetainedIdentityForTest, error) {
			return scylla.PrepareProductVariantRetainedIdentityForTest(t.Context(), first, namespace, birth, uid.String())
		}
		_, err = prepareIdentity()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "missing name lookups cannot be invented")
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_name
			(namespace,name,uid,creation_timestamp) VALUES (?,?,?,?)`, namespace, "retained", gocql.UUID(uid), birth).Exec())
		_, err = prepareIdentity()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "a nonempty opaque SKU still needs its exact legacy locator")
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_sku
			(namespace,sku,uid,creation_timestamp) VALUES (?,?,?,?)`, namespace, " Retained SKU ", gocql.UUID(uid), birth).Exec())
		evidence, err := prepareIdentity()
		require.NoError(t, err)
		before := snapshot("product_variants_by_key")
		require.NoError(t, scylla.CheckProductVariantRetainedIdentityForTest(t.Context(), second, evidence))
		require.Equal(t, before, snapshot("product_variants_by_key"), "correspondence never adopts or rewrites the shadow")
		var namespaceUID *gocql.UUID
		require.NoError(t, session.Query(`SELECT namespace_uid FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&namespaceUID))
		require.Nil(t, namespaceUID)
		t.Run("durable read-only audit", func(t *testing.T) {
			const audit = "ProductVariantRetainedIdentityTraversal"
			var token int64
			require.NoError(t, session.Query(`SELECT token(namespace) FROM product_variants_by_namespace
				WHERE namespace=? LIMIT 1`, namespace).Scan(&token))
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			lane := fmt.Sprintf("%s/%02d", audit, shard)
			checkpoint := func() map[string]any {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				return map[string]any{"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
					"Coverage": generation["Coverage"], "Shard": shard, "WindowDigest": fmt.Sprintf("%x", sha256.Sum256(raw))}
			}
			write := func(scope string, work map[string]any) {
				raw, err := json.Marshal(work)
				require.NoError(t, err)
				require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
					(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
			}
			read := func() (string, map[string]any) {
				var raw string
				require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, lane, root).Scan(&raw))
				var work map[string]any
				require.NoError(t, json.Unmarshal([]byte(raw), &work))
				return raw, work
			}
			turn := func(actor datastore.Datastore) error {
				write(audit, checkpoint())
				return scylla.RecoverProductVariantRetainedIdentityTurnForTest(t.Context(), actor)
			}
			pending := func() {
				work := checkpoint()
				work["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": birth, "UID": uid.String()}
				work["Exhausted"], work["LastScan"] = true, time.Now().UTC().Truncate(time.Millisecond)
				write(lane, work)
			}
			require.NoError(t, turn(first))
			_, work := read()
			require.Equal(t, uid.String(), work["Pending"].(map[string]any)["UID"])
			require.NoError(t, turn(second))
			_, work = read()
			require.Nil(t, work["Pending"])
			pending()
			previous, _ := read()
			resetTarget()
			require.ErrorIs(t, turn(second), datastore.ErrProjectionNotReady)
			held, _ := read()
			require.Equal(t, previous, held, "identity auditing cannot initialize a missing copy")
			var missing string
			require.ErrorIs(t, session.Query(`SELECT body FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&missing), gocql.ErrNotFound)
			copy := prepare()
			_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, copy)
			require.NoError(t, err)
			require.NoError(t, turn(first))
			for _, stage := range []string{"before", "after"} {
				pending()
				restore := scylla.FailMutationBeforeForTest(second, "advance-retained-variant-identity-lane")
				if stage == "after" {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "advance-retained-variant-identity-lane")
				}
				require.Error(t, turn(second))
				restore()
				require.NoError(t, turn(first))
				_, work = read()
				require.Nil(t, work["Pending"])
				require.Equal(t, before, snapshot("product_variants_by_key"))
			}
			for _, late := range []bool{false, true} {
				pending()
				previous, _ := read()
				change := func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_name SET uid=? WHERE namespace=? AND name=?`,
						gocql.UUID(uuid.New()), namespace, "retained").Exec())
				}
				restore := func() {}
				if late {
					restore = scylla.RunMutationBeforeForTest(second, "advance-retained-variant-identity-lane", change)
				} else {
					change()
				}
				require.ErrorIs(t, turn(second), datastore.ErrConflict)
				restore()
				held, _ := read()
				require.Equal(t, previous, held, "even drift after point verification cannot consume the source")
				require.NoError(t, session.Query(`UPDATE product_variants_by_name SET uid=? WHERE namespace=? AND name=?`,
					gocql.UUID(uid), namespace, "retained").Exec())
				require.NoError(t, turn(first))
			}
			require.Equal(t, before, snapshot("product_variants_by_key"), "identity audits never write native source cells")
		})
		for _, change := range []string{"source", "UID", "shadow", "window", "name owner", "name birth", "SKU owner", "SKU birth", "name missing", "schema"} {
			t.Run(change, func(t *testing.T) {
				evidence, err := prepareIdentity()
				require.NoError(t, err)
				restore := scylla.RunMutationBeforeForTest(second, "verify-retained-variant-identity", func() {
					switch change {
					case "source":
						require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, "late accepted body", namespace, birth, gocql.UUID(uid)).Exec())
					case "UID":
						require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`,
							uuid.NewString(), gocql.UUID(uid)).Exec())
					case "shadow":
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET status=null
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					case "window":
						window["DrainDigest"] = strings.Repeat("c", 64)
						writeWindow()
					case "name owner":
						require.NoError(t, session.Query(`UPDATE product_variants_by_name SET uid=? WHERE namespace=? AND name=?`,
							gocql.UUID(uuid.New()), namespace, "retained").Exec())
					case "name birth":
						require.NoError(t, session.Query(`UPDATE product_variants_by_name SET creation_timestamp=? WHERE namespace=? AND name=?`,
							birth.Add(time.Millisecond), namespace, "retained").Exec())
					case "SKU owner":
						require.NoError(t, session.Query(`UPDATE product_variants_by_sku SET uid=? WHERE namespace=? AND sku=?`,
							gocql.UUID(uuid.New()), namespace, " Retained SKU ").Exec())
					case "SKU birth":
						require.NoError(t, session.Query(`UPDATE product_variants_by_sku SET creation_timestamp=? WHERE namespace=? AND sku=?`,
							birth.Add(time.Millisecond), namespace, " Retained SKU ").Exec())
					case "name missing":
						require.NoError(t, session.Query(`DELETE FROM product_variants_by_name WHERE namespace=? AND name=?`,
							namespace, "retained").Exec())
					case "schema":
						require.NoError(t, session.Query(`ALTER TABLE product_variants_by_name WITH comment='retained identity frame drift'`).Exec())
					}
				})
				require.ErrorIs(t, scylla.CheckProductVariantRetainedIdentityForTest(t.Context(), second, evidence), datastore.ErrConflict)
				restore()
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=null WHERE uid=?`, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET status=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, status, namespace, birth, gocql.UUID(uid)).Exec())
				window["DrainDigest"] = strings.Repeat("a", 64)
				writeWindow()
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_name
					(namespace,name,uid,creation_timestamp) VALUES (?,?,?,?)`, namespace, "retained", gocql.UUID(uid), birth).Exec())
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_sku
					(namespace,sku,uid,creation_timestamp) VALUES (?,?,?,?)`, namespace, " Retained SKU ", gocql.UUID(uid), birth).Exec())
			})
		}
		for _, sku := range []any{nil, ""} {
			require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET sku=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, sku, namespace, birth, gocql.UUID(uid)).Exec())
			frame := prepare()
			_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
			require.NoError(t, err)
			evidence, err := prepareIdentity()
			require.NoError(t, err)
			require.NoError(t, scylla.CheckProductVariantRetainedIdentityForTest(t.Context(), second, evidence))
			var owner gocql.UUID
			require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_sku WHERE namespace=? AND sku=?`,
				namespace, " Retained SKU ").Scan(&owner))
			require.Equal(t, gocql.UUID(uid), owner, "optional-SKU correspondence cannot authorize old locator deletion")
		}
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET sku=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, " Retained SKU ", namespace, birth, gocql.UUID(uid)).Exec())
		frame = prepare()
		_, err = scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
		require.NoError(t, session.Query(`ALTER TABLE product_variants_by_name ADD future_owner text`).Exec())
		_, err = prepareIdentity()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "unknown locator columns remain held even when null")
		require.NoError(t, session.Query(`ALTER TABLE product_variants_by_name DROP future_owner`).Exec())
	})
	t.Run("staged retained claims preserve provisional ownership and partial work", func(t *testing.T) {
		namespaceUID := uuid.NewString()
		require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
			UID: namespaceUID, Name: namespace, ResourceVersion: "1",
		}))
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_name
			(namespace,name,creation_timestamp,uid) VALUES (?,?,?,?)`, namespace, "retained", birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_sku
			(namespace,sku,creation_timestamp,uid) VALUES (?,?,?,?)`, namespace, " Retained SKU ", birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace
			SET kind='ProductVariant',api_version='catalog.gitstore.dev/v1beta1',translation_retired=false
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
			(kind,uid,retired,namespace,creation_timestamp) VALUES ('ProductVariant',?,false,?,?)`,
			gocql.UUID(uid), namespace, birth).Exec())
		refresh := func(ctx context.Context) {
			t.Helper()
			frame, err := scylla.PrepareProductVariantRetainedCopyForTest(ctx, first, namespace, birth, uid.String())
			require.NoError(t, err)
			_, err = scylla.CompareProductVariantRetainedCopyForTest(ctx, first, frame)
			require.NoError(t, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			require.NoError(t, session.Query(`UPDATE product_variants_by_namespace
				SET kind=null,api_version=null,translation_retired=null,sku=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, " Retained SKU ", namespace, birth, gocql.UUID(uid)).Exec())
			require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			refresh(ctx)
		})
		refresh(t.Context())
		stage := func(actor datastore.Datastore) error {
			return scylla.StageProductVariantRetainedClaimsForTest(t.Context(), actor, namespaceUID, namespace, birth, uid.String())
		}
		claim := func(sku bool) (gocql.UUID, string, int64, error) {
			table, column, value := "product_variant_names_by_key", "name", "retained"
			if sku {
				table, column, value = "product_variant_skus_by_key", "sku", " Retained SKU "
			}
			var owner gocql.UUID
			var operation string
			var timestamp int64
			err := session.Query(`SELECT uid,operation_id,writetime(operation_id) FROM `+table+
				` WHERE namespace=? AND `+column+`=?`, namespaceUID, value).Scan(&owner, &operation, &timestamp)
			return owner, operation, timestamp, err
		}
		reset := func() {
			t.Helper()
			require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name=?`,
				namespaceUID, "retained").Exec())
			require.NoError(t, session.Query(`DELETE FROM product_variant_skus_by_key WHERE namespace=? AND sku=?`,
				namespaceUID, " Retained SKU ").Exec())
		}
		before, shadow := snapshot("product_variants_by_namespace"), snapshot("product_variants_by_key")
		require.NoError(t, stage(first))
		nameUID, operation, timestamp, err := claim(false)
		require.NoError(t, err)
		require.Equal(t, gocql.UUID(uid), nameUID)
		require.NotEmpty(t, operation)
		require.NotContains(t, operation, "pv-claim-owned/", "staging is not ownership adoption")
		skuUID, skuOperation, _, err := claim(true)
		require.NoError(t, err)
		require.Equal(t, nameUID, skuUID)
		require.Equal(t, operation, skuOperation)
		require.NoError(t, stage(second))
		_, retried, retriedAt, err := claim(false)
		require.NoError(t, err)
		require.Equal(t, operation, retried)
		require.Equal(t, timestamp, retriedAt)
		require.Equal(t, before, snapshot("product_variants_by_namespace"))
		require.Equal(t, shadow, snapshot("product_variants_by_key"))
		t.Run("actual maintenance stages retained claims and consumes qualified work", func(t *testing.T) {
			reset()
			var token int64
			require.NoError(t, session.Query(`SELECT token(namespace) FROM product_variants_by_namespace
				WHERE namespace=? LIMIT 1`, namespace).Scan(&token))
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			raw, err := json.Marshal(window)
			require.NoError(t, err)
			digest := fmt.Sprintf("%x", sha256.Sum256(raw))
			checkpoint := func() map[string]any {
				return map[string]any{"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
					"Coverage": generation["Coverage"], "Shard": shard, "WindowDigest": digest}
			}
			write := func(scope string, value map[string]any) {
				t.Helper()
				raw, err := json.Marshal(value)
				require.NoError(t, err)
				require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
					(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
			}
			scope := "ProductVariantRetainedClaimsTraversal"
			lane := fmt.Sprintf("%s/%02d", scope, shard)
			pending := func() {
				t.Helper()
				work := checkpoint()
				work["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": birth, "UID": uid.String()}
				write(lane, work)
			}
			turn := func(actor datastore.Datastore) error {
				write(scope, checkpoint())
				write("ProductVariantRetainedCopySchedule", map[string]any{
					"Version": 2, "Next": 3, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
					"Coverage": generation["Coverage"], "WindowDigest": digest,
				})
				return actor.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().
					RecoverTranslationTargetMaintenanceTurn(t.Context())
			}
			read := func() (string, map[string]any) {
				t.Helper()
				var cursor string
				require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, lane, root).Scan(&cursor))
				var work map[string]any
				require.NoError(t, json.Unmarshal([]byte(cursor), &work))
				return cursor, work
			}
			write(lane, checkpoint())
			require.NoError(t, turn(first))
			_, discovered := read()
			require.Equal(t, uid.String(), discovered["Pending"].(map[string]any)["UID"])
			for _, sku := range []bool{false, true} {
				_, _, _, err := claim(sku)
				require.ErrorIs(t, err, gocql.ErrNotFound, "discovery persists the source before reserving claims")
			}
			pending()
			require.NoError(t, turn(second))
			_, _, _, err = claim(false)
			require.NoError(t, err)
			_, _, _, err = claim(true)
			require.NoError(t, err)
			_, work := read()
			require.Nil(t, work["Pending"], "only requalified provisional claims acknowledge staged source work")
			require.Equal(t, before, snapshot("product_variants_by_namespace"))
			require.Equal(t, shadow, snapshot("product_variants_by_key"))
			for _, position := range []string{"before", "after"} {
				t.Run("lost lane acknowledgement "+position, func(t *testing.T) {
					reset()
					pending()
					previous, _ := read()
					restore := scylla.FailMutationBeforeForTest(second, "advance-retained-variant-claims-lane")
					if position == "after" {
						restore()
						restore = scylla.FailMutationAfterForTest(second, "advance-retained-variant-claims-lane")
					}
					defer restore()
					require.Error(t, turn(second))
					_, operation, timestamp, err := claim(false)
					require.NoError(t, err, "accepted staging survives lost cursor responses")
					current, work := read()
					if position == "before" {
						require.Equal(t, previous, current)
					} else {
						require.Nil(t, work["Pending"])
					}
					restore()
					pending()
					require.NoError(t, turn(first))
					_, retried, retriedAt, err := claim(false)
					require.NoError(t, err)
					require.Equal(t, operation, retried)
					require.Equal(t, timestamp, retriedAt)
				})
			}
			t.Run("changed claim before acknowledgement retains pending work", func(t *testing.T) {
				reset()
				pending()
				previous, _ := read()
				restore := scylla.RunMutationBeforeForTest(second, "advance-retained-variant-claims-lane", func() {
					require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET operation_id='foreign'
						WHERE namespace=? AND sku=?`, namespaceUID, " Retained SKU ").Exec())
				})
				defer restore()
				require.ErrorIs(t, turn(second), datastore.ErrConflict)
				current, _ := read()
				require.Equal(t, previous, current)
				_, operation, _, err := claim(true)
				require.NoError(t, err)
				require.Equal(t, "foreign", operation)
				restore()
				require.Error(t, turn(first), "independent recovery cannot overwrite a conflicting owner")
				current, _ = read()
				require.Equal(t, previous, current)
			})
			t.Run("explicitly retired source audits without reusable claims", func(t *testing.T) {
				reset()
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=true
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
				reusedUID := gocql.UUID(uuid.New())
				require.NoError(t, session.Query(`UPDATE product_variants_by_name SET uid=?
					WHERE namespace=? AND name=?`, reusedUID, namespace, "retained").Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_sku SET uid=?
					WHERE namespace=? AND sku=?`, reusedUID, namespace, " Retained SKU ").Exec())
				refresh(t.Context())
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=false
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					require.NoError(t, session.Query(`UPDATE product_variants_by_name SET uid=?
						WHERE namespace=? AND name=?`, gocql.UUID(uid), namespace, "retained").Exec())
					require.NoError(t, session.Query(`UPDATE product_variants_by_sku SET uid=?
						WHERE namespace=? AND sku=?`, gocql.UUID(uid), namespace, " Retained SKU ").Exec())
					refresh(ctx)
				})
				pending()
				require.NoError(t, turn(second))
				_, work := read()
				require.Nil(t, work["Pending"])
				for _, sku := range []bool{false, true} {
					_, _, _, err := claim(sku)
					require.ErrorIs(t, err, gocql.ErrNotFound)
				}
			})
		})
		for _, column := range []string{"name", "sku"} {
			for _, position := range []string{"before", "after"} {
				t.Run(column+" "+position, func(t *testing.T) {
					reset()
					step := "stage-retained-variant-" + column
					restore := scylla.FailMutationBeforeForTest(second, step)
					if position == "after" {
						restore()
						restore = scylla.FailMutationAfterForTest(second, step)
					}
					defer restore()
					require.Error(t, stage(second))
					_, partial, partialAt, nameErr := claim(false)
					if column == "name" && position == "before" {
						require.ErrorIs(t, nameErr, gocql.ErrNotFound)
					} else {
						require.NoError(t, nameErr, "accepted partial reservations are retained")
					}
					restore()
					require.NoError(t, stage(first))
					_, completed, completedAt, err := claim(false)
					require.NoError(t, err)
					if nameErr == nil {
						require.Equal(t, partial, completed)
						require.Equal(t, partialAt, completedAt)
					}
					_, _, _, err = claim(true)
					require.NoError(t, err)
				})
			}
		}
		for _, sku := range []bool{false, true} {
			t.Run(fmt.Sprintf("collision sku=%t", sku), func(t *testing.T) {
				reset()
				value := "retained"
				if sku {
					value = " Retained SKU "
				}
				foreign := scylla.ProductVariantClaimOwnerForTest{
					VariantUID: uuid.NewString(), CreationTimestamp: birth, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
				}
				table, column := "product_variant_names_by_key", "name"
				if sku {
					table, column = "product_variant_skus_by_key", "sku"
				}
				require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), second, namespaceUID, value, sku, foreign),
					datastore.ErrProjectionNotReady, "native grants remain excluded while retained staging is admitted")
				require.NoError(t, session.Query("INSERT INTO "+table+" (namespace,"+column+",uid,creation_timestamp,operation_id,write_fence,claim_bucket) VALUES (?,?,?,?,?,?,?)",
					namespaceUID, value, gocql.UUID(uuid.MustParse(foreign.VariantUID)), foreign.CreationTimestamp, foreign.OperationID,
					foreign.WriteFence, scylla.ProductVariantClaimBucketForTest(uuid.MustParse(foreign.VariantUID))).Exec())
				captured, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, namespaceUID, value, sku)
				require.NoError(t, err)
				require.ErrorIs(t, stage(first), datastore.ErrAlreadyExists)
				current, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), second, namespaceUID, value, sku)
				require.NoError(t, err)
				require.Equal(t, captured, current, "conversion never chooses or overwrites a conflicting owner")
			})
		}
		for _, value := range []any{nil, ""} {
			t.Run(fmt.Sprintf("optional SKU %v", value), func(t *testing.T) {
				reset()
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET sku=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, value, namespace, birth, gocql.UUID(uid)).Exec())
				refresh(t.Context())
				require.NoError(t, stage(first))
				_, _, _, err := claim(true)
				require.ErrorIs(t, err, gocql.ErrNotFound)
				var owner gocql.UUID
				require.ErrorIs(t, session.Query(`SELECT uid FROM product_variant_skus_by_key WHERE namespace=? AND sku=''`,
					namespaceUID).Scan(&owner), gocql.ErrNotFound)
				require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_sku WHERE namespace=? AND sku=?`,
					namespace, " Retained SKU ").Scan(&owner))
				require.Equal(t, gocql.UUID(uid), owner, "absence does not delete a retained legacy locator")
			})
		}
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET sku=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, " Retained SKU ", namespace, birth, gocql.UUID(uid)).Exec())
		refresh(t.Context())
		for _, change := range []string{"source", "locator", "receipt", "Namespace", "window", "target schema"} {
			t.Run("captured "+change, func(t *testing.T) {
				reset()
				step := "stage-retained-variant-sku"
				if change == "source" {
					step = "stage-retained-variant-name"
				}
				restore := scylla.RunMutationBeforeForTest(second, step, func() {
					switch change {
					case "source":
						require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body='drift'
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					case "locator":
						require.NoError(t, session.Query(`UPDATE product_variants_by_sku SET uid=?
							WHERE namespace=? AND sku=?`, gocql.UUID(uuid.New()), namespace, " Retained SKU ").Exec())
					case "receipt":
						require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
							WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					case "Namespace":
						require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET resource_version='changed'
							WHERE uid=?`, gocql.UUID(uuid.MustParse(namespaceUID))).Exec())
					case "window":
						window["DrainDigest"] = strings.Repeat("c", 64)
						writeWindow()
					case "target schema":
						require.NoError(t, session.Query(`ALTER TABLE product_variant_skus_by_key WITH comment='retained staging drift'`).Exec())
					}
				})
				require.ErrorIs(t, stage(second), datastore.ErrConflict)
				restore()
				_, _, _, err := claim(true)
				require.ErrorIs(t, err, gocql.ErrNotFound, "stale evidence cannot reserve the next key")
				_, partial, timestamp, nameErr := claim(false)
				if change == "source" {
					require.ErrorIs(t, nameErr, gocql.ErrNotFound)
				} else {
					require.NoError(t, nameErr, "accepted earlier keys remain reserved")
				}
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_sku SET uid=?
					WHERE namespace=? AND sku=?`, gocql.UUID(uid), namespace, " Retained SKU ").Exec())
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET resource_version='1' WHERE uid=?`,
					gocql.UUID(uuid.MustParse(namespaceUID))).Exec())
				window["DrainDigest"] = strings.Repeat("a", 64)
				writeWindow()
				require.NoError(t, stage(first))
				if nameErr == nil {
					_, operation, resumed, err := claim(false)
					require.NoError(t, err)
					require.Equal(t, partial, operation)
					require.Equal(t, timestamp, resumed)
				}
			})
		}
		for _, condition := range []string{"unknown state", "retired", "missing receipt", "uncommitted Namespace", "unavailable Repository"} {
			t.Run(condition, func(t *testing.T) {
				reset()
				switch condition {
				case "unknown state":
					require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					refresh(t.Context())
				case "retired":
					require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=true
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					refresh(t.Context())
				case "missing receipt":
					require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
				case "uncommitted Namespace":
					require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET watch_committed=false WHERE uid=?`,
						gocql.UUID(uuid.MustParse(namespaceUID))).Exec())
				case "unavailable Repository":
					require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET repository_id=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, gocql.UUID(uuid.New()), namespace, birth, gocql.UUID(uid)).Exec())
					refresh(t.Context())
				}
				require.Error(t, stage(second))
				_, _, _, err := claim(false)
				require.ErrorIs(t, err, gocql.ErrNotFound, "unqualified lifecycle/domain evidence cannot reserve names")
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=false,repository_id=null
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
					(kind,uid,retired,namespace,creation_timestamp) VALUES ('ProductVariant',?,false,?,?)`,
					gocql.UUID(uid), namespace, birth).Exec())
				require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET watch_committed=true WHERE uid=?`,
					gocql.UUID(uuid.MustParse(namespaceUID))).Exec())
				refresh(t.Context())
			})
		}
		t.Run("a matching stale Namespace name is not its current incarnation", func(t *testing.T) {
			reset()
			foreign := uuid.New()
			require.NoError(t, session.Query(`INSERT INTO namespaces_by_uid
				(uid,name,resource_version,watch_committed) VALUES (?,?,'1',true)`, gocql.UUID(foreign), namespace).Exec())
			require.ErrorIs(t, scylla.StageProductVariantRetainedClaimsForTest(t.Context(), second,
				foreign.String(), namespace, birth, uid.String()), datastore.ErrConflict)
			_, _, _, err := claim(false)
			require.ErrorIs(t, err, gocql.ErrNotFound)
		})
		t.Run("unknown target authority columns remain held", func(t *testing.T) {
			reset()
			require.NoError(t, session.Query(`ALTER TABLE product_variant_skus_by_key ADD future_owner text`).Exec())
			require.ErrorIs(t, stage(second), datastore.ErrRepairRequired)
			_, _, _, err := claim(false)
			require.ErrorIs(t, err, gocql.ErrNotFound, "all target schemas qualify before the first reservation")
			require.NoError(t, session.Query(`ALTER TABLE product_variant_skus_by_key DROP future_owner`).Exec())
		})
	})
	t.Run("retained lifecycle requires an exact explicit UID receipt", func(t *testing.T) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			require.NoError(t, session.Query(`UPDATE product_variants_by_namespace
				SET kind=null,api_version=null,translation_retired=null,status=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, status, namespace, birth, gocql.UUID(uid)).Exec())
			require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			window["DrainDigest"] = strings.Repeat("a", 64)
			writeWindow()
			frame, err := scylla.PrepareProductVariantRetainedCopyForTest(ctx, first, namespace, birth, uid.String())
			require.NoError(t, err)
			_, err = scylla.CompareProductVariantRetainedCopyForTest(ctx, first, frame)
			require.NoError(t, err)
		})
		copy := func() {
			frame := prepare()
			_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
			require.NoError(t, err)
		}
		prepareLifecycle := func() (*scylla.ProductVariantRetainedLifecycleForTest, error) {
			return scylla.PrepareProductVariantRetainedLifecycleForTest(t.Context(), first, namespace, birth, uid.String())
		}
		copy()
		_, err := prepareLifecycle()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "unknown source disposition is never treated as live")
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace
			SET kind='ProductVariant',api_version='catalog.gitstore.dev/v1beta1',translation_retired=false
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		copy()
		_, err = prepareLifecycle()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "an absent UID receipt cannot be synthesized")
		require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
			(kind,uid,namespace,creation_timestamp) VALUES ('ProductVariant',?,?,?)`,
			gocql.UUID(uid), namespace, birth).Exec())
		_, err = prepareLifecycle()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "null receipt state cannot certify either disposition")
		for _, retired := range []bool{false, true} {
			t.Run(fmt.Sprintf("retired=%t", retired), func(t *testing.T) {
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, retired, namespace, birth, gocql.UUID(uid)).Exec())
				copy()
				require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
					(kind,uid,retired,namespace,creation_timestamp) VALUES ('ProductVariant',?,?,?,?)`,
					gocql.UUID(uid), retired, namespace, birth).Exec())
				evidence, err := prepareLifecycle()
				require.NoError(t, err)
				before := snapshot("product_variants_by_key")
				var timestamp, checked int64
				require.NoError(t, session.Query(`SELECT writetime(retired) FROM translation_target_tombstones_by_uid
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&timestamp))
				require.NoError(t, scylla.CheckProductVariantRetainedLifecycleForTest(t.Context(), second, evidence))
				require.NoError(t, session.Query(`SELECT writetime(retired) FROM translation_target_tombstones_by_uid
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&checked))
				require.Equal(t, timestamp, checked)
				require.Equal(t, before, snapshot("product_variants_by_key"))
				for _, change := range []string{"receipt namespace", "receipt birth", "receipt state", "receipt gone", "source state", "shadow", "window", "schema"} {
					t.Run(change, func(t *testing.T) {
						evidence, err := prepareLifecycle()
						require.NoError(t, err)
						restore := scylla.RunMutationBeforeForTest(second, "verify-retained-variant-lifecycle", func() {
							switch change {
							case "receipt namespace":
								require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET namespace=?
									WHERE kind='ProductVariant' AND uid=?`, "foreign", gocql.UUID(uid)).Exec())
							case "receipt birth":
								require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET creation_timestamp=?
									WHERE kind='ProductVariant' AND uid=?`, birth.Add(time.Millisecond), gocql.UUID(uid)).Exec())
							case "receipt state":
								require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=?
									WHERE kind='ProductVariant' AND uid=?`, !retired, gocql.UUID(uid)).Exec())
							case "receipt gone":
								require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
									WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
							case "source state":
								require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=?
									WHERE namespace=? AND creation_timestamp=? AND uid=?`, !retired, namespace, birth, gocql.UUID(uid)).Exec())
							case "shadow":
								require.NoError(t, session.Query(`UPDATE product_variants_by_key SET status=null
									WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
							case "window":
								window["DrainDigest"] = strings.Repeat("d", 64)
								writeWindow()
							case "schema":
								require.NoError(t, session.Query(`ALTER TABLE translation_target_tombstones_by_uid
									WITH comment='retained lifecycle `+fmt.Sprint(retired)+` schema drift'`).Exec())
							}
						})
						require.ErrorIs(t, scylla.CheckProductVariantRetainedLifecycleForTest(t.Context(), second, evidence), datastore.ErrConflict)
						restore()
						require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET translation_retired=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, retired, namespace, birth, gocql.UUID(uid)).Exec())
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET status=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, status, namespace, birth, gocql.UUID(uid)).Exec())
						require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
							(kind,uid,retired,namespace,creation_timestamp) VALUES ('ProductVariant',?,?,?,?)`,
							gocql.UUID(uid), retired, namespace, birth).Exec())
						window["DrainDigest"] = strings.Repeat("a", 64)
						writeWindow()
					})
				}
			})
		}
		t.Run("durable read-only lifecycle audit", func(t *testing.T) {
			const audit = "ProductVariantRetainedLifecycleTraversal"
			var token int64
			require.NoError(t, session.Query(`SELECT token(namespace) FROM product_variants_by_namespace
				WHERE namespace=? LIMIT 1`, namespace).Scan(&token))
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			lane := fmt.Sprintf("%s/%02d", audit, shard)
			checkpoint := func() map[string]any {
				raw, err := json.Marshal(window)
				require.NoError(t, err)
				return map[string]any{"Version": 1, "Keyspace": generation["Keyspace"], "Generation": generation["Generation"],
					"Coverage": generation["Coverage"], "Shard": shard, "WindowDigest": fmt.Sprintf("%x", sha256.Sum256(raw))}
			}
			write := func(scope string, work map[string]any) {
				raw, err := json.Marshal(work)
				require.NoError(t, err)
				require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
					(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
			}
			read := func() (string, map[string]any) {
				var raw string
				require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, lane, root).Scan(&raw))
				var work map[string]any
				require.NoError(t, json.Unmarshal([]byte(raw), &work))
				return raw, work
			}
			turn := func(actor datastore.Datastore) error {
				write(audit, checkpoint())
				return scylla.RecoverProductVariantRetainedLifecycleTurnForTest(t.Context(), actor)
			}
			pending := func() {
				work := checkpoint()
				work["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": birth, "UID": uid.String()}
				work["Exhausted"], work["LastScan"] = true, time.Now().UTC().Truncate(time.Millisecond)
				write(lane, work)
			}
			var receiptBefore, receiptAfter string
			require.NoError(t, session.Query(`SELECT JSON * FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&receiptBefore))
			var receiptTime, checkedTime int64
			require.NoError(t, session.Query(`SELECT writetime(retired) FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&receiptTime))
			before := snapshot("product_variants_by_key")
			require.NoError(t, turn(first))
			_, work := read()
			require.Equal(t, uid.String(), work["Pending"].(map[string]any)["UID"])
			require.NoError(t, turn(second))
			_, work = read()
			require.Nil(t, work["Pending"])
			for _, stage := range []string{"before", "after"} {
				pending()
				restore := scylla.FailMutationBeforeForTest(second, "advance-retained-variant-lifecycle-lane")
				if stage == "after" {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "advance-retained-variant-lifecycle-lane")
				}
				require.Error(t, turn(second))
				restore()
				require.NoError(t, turn(first))
				_, work = read()
				require.Nil(t, work["Pending"])
			}
			require.NoError(t, session.Query(`SELECT writetime(retired) FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&checkedTime))
			require.Equal(t, receiptTime, checkedTime, "fresh actors and lost cursor acknowledgements never rewrite the receipt")
			for _, change := range []string{"missing receipt", "late receipt"} {
				pending()
				previous, _ := read()
				restore := func() {}
				if change == "missing receipt" {
					require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					require.ErrorIs(t, turn(second), datastore.ErrRepairRequired)
				} else {
					restore = scylla.RunMutationBeforeForTest(second, "advance-retained-variant-lifecycle-lane", func() {
						require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
							WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					})
					require.ErrorIs(t, turn(second), datastore.ErrConflict)
				}
				restore()
				held, _ := read()
				require.Equal(t, previous, held, "missing evidence or drift after point verification cannot consume pending work")
				require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
					(kind,uid,retired,namespace,creation_timestamp) VALUES ('ProductVariant',?,true,?,?)`,
					gocql.UUID(uid), namespace, birth).Exec())
				require.NoError(t, turn(first))
			}
			require.NoError(t, session.Query(`SELECT JSON * FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&receiptAfter))
			require.Equal(t, receiptBefore, receiptAfter)
			require.Equal(t, before, snapshot("product_variants_by_key"), "lifecycle audit cannot adopt or rewrite source authority")
		})
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid
			SET namespace=null,creation_timestamp=null WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		_, err = prepareLifecycle()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "a permanent UID marker without birth/Namespace correspondence remains held")
		require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
			(kind,uid,retired,namespace,creation_timestamp) VALUES ('ProductVariant',?,true,?,?)`,
			gocql.UUID(uid), namespace, birth).Exec())
		require.NoError(t, session.Query(`ALTER TABLE translation_target_tombstones_by_uid ADD future_lifecycle text`).Exec())
		_, err = prepareLifecycle()
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "unknown receipt cells cannot be silently ignored")
		require.NoError(t, session.Query(`ALTER TABLE translation_target_tombstones_by_uid DROP future_lifecycle`).Exec())
	})
	t.Run("a different copy epoch cannot adopt a shadow", func(t *testing.T) {
		before := snapshot("product_variants_by_key")
		epoch := window["Epoch"]
		window["Epoch"] = uuid.NewString()
		writeWindow()
		_, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.Equal(t, before, snapshot("product_variants_by_key"))
		window["Epoch"] = epoch
		writeWindow()
	})
	for _, stage := range []string{"before", "after"} {
		t.Run("interruption "+stage, func(t *testing.T) {
			resetTarget()
			frame := prepare()
			restore := scylla.FailMutationBeforeForTest(second, "copy-retained-variant-source")
			if stage == "after" {
				restore()
				restore = scylla.FailMutationAfterForTest(second, "copy-retained-variant-source")
			}
			_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
			require.Error(t, err)
			restore()
			frame = prepare()
			applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
			require.NoError(t, err)
			require.Equal(t, stage == "before", applied)
			require.Equal(t, original, snapshot("product_variants_by_namespace"))
		})
	}
	for _, mode := range []string{"initialize", "refresh"} {
		for _, change := range []string{"source", "window", "UID", "generation", "schema"} {
			t.Run(mode+" post-CAS "+change+" change preserves unfinished copy", func(t *testing.T) {
				resetTarget()
				if mode == "refresh" {
					frame := prepare()
					_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
					require.NoError(t, err)
					require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "pre-refresh accepted body", namespace, birth, gocql.UUID(uid)).Exec())
				}
				frame := prepare()
				restore := scylla.RunMutationAfterForTest(second, "copy-retained-variant-source", func() {
					switch change {
					case "source":
						require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, "post-copy accepted body", namespace, birth, gocql.UUID(uid)).Exec())
					case "window":
						window["Phase"] = "ACTIVE"
						writeWindow()
					case "UID":
						require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`,
							uuid.NewString(), gocql.UUID(uid)).Exec())
					case "generation":
						generation["Coverage"] = uuid.NewString()
						raw, err := json.Marshal(generation)
						require.NoError(t, err)
						require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
						WHERE scope='ProductVariantProjection' AND namespace_uid=?`, string(raw), root).Exec())
					case "schema":
						require.NoError(t, session.Query(`ALTER TABLE product_variants_by_key
						WITH comment='post-`+mode+` schema fence'`).Exec())
					}
				})
				applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
				require.True(t, applied)
				require.ErrorIs(t, err, datastore.ErrConflict)
				restore()
				expectedBody := "accepted retained body"
				if mode == "refresh" {
					expectedBody = "pre-refresh accepted body"
				}
				require.Contains(t, snapshot("product_variants_by_key"), expectedBody)
				var namespaceUID *gocql.UUID
				require.NoError(t, session.Query(`SELECT namespace_uid FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&namespaceUID))
				require.Nil(t, namespaceUID, "an interrupted copy is not activated")
				if change == "source" {
					require.Contains(t, snapshot("product_variants_by_namespace"), "post-copy accepted body")
				}
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=null WHERE uid=?`, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
				WHERE scope='ProductVariantProjection' AND namespace_uid=?`, generationRaw, root).Exec())
				if change == "schema" {
					targetID, targetVersion = schema("product_variants_by_key")
					window["TargetVersion"] = targetVersion
				}
				window["Phase"] = "COPYING"
				writeWindow()
				frame = prepare()
				applied, err = scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
				require.NoError(t, err)
				require.Equal(t, mode == "refresh", applied, "resume only rewrites a shadow when its captured original differs")
			})
		}
	}
	for _, mode := range []string{"initialize", "refresh"} {
		for _, change := range []string{"source", "UID", "window", "generation", "schema", "foreign target"} {
			t.Run(mode+" captured late "+change, func(t *testing.T) {
				resetTarget()
				var before string
				if mode == "refresh" {
					frame := prepare()
					_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
					require.NoError(t, err)
					before = snapshot("product_variants_by_key")
					require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, "pre-refresh accepted body", namespace, birth, gocql.UUID(uid)).Exec())
				}
				frame := prepare()
				restore := scylla.RunMutationBeforeForTest(second, "copy-retained-variant-source", func() {
					switch change {
					case "source":
						require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, "late accepted body", namespace, birth, gocql.UUID(uid)).Exec())
					case "UID":
						require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`,
							uuid.NewString(), gocql.UUID(uid)).Exec())
					case "window":
						window["Phase"] = "ACTIVE"
						writeWindow()
					case "generation":
						generation["Coverage"] = uuid.NewString()
						raw, err := json.Marshal(generation)
						require.NoError(t, err)
						require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
						WHERE scope='ProductVariantProjection' AND namespace_uid=?`, string(raw), root).Exec())
					case "schema":
						require.NoError(t, session.Query(`ALTER TABLE product_variants_by_namespace
						WITH comment='retained source `+mode+` schema fence'`).Exec())
					case "foreign target":
						require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
						(namespace,creation_timestamp,uid,body,write_fence) VALUES (?,?,?,?,?)`,
							namespace, birth, gocql.UUID(uid), "foreign accepted shadow", uuid.NewString()).Exec())
					}
				})
				_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
				require.ErrorIs(t, err, datastore.ErrConflict)
				restore()
				if change == "foreign target" {
					require.Contains(t, snapshot("product_variants_by_key"), "foreign accepted shadow")
					_, err = scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
					require.ErrorIs(t, err, datastore.ErrConflict)
				} else if mode == "refresh" {
					require.Equal(t, before, snapshot("product_variants_by_key"), "an invalidated frame cannot refresh the old shadow")
				} else {
					var value string
					require.ErrorIs(t, session.Query(`SELECT body FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&value), gocql.ErrNotFound)
				}
				require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=null WHERE uid=?`, gocql.UUID(uid)).Exec())
				if change == "schema" {
					sourceID, sourceVersion = schema("product_variants_by_namespace")
				}
				window["Phase"], window["SourceVersion"] = "COPYING", sourceVersion
				writeWindow()
				require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
				WHERE scope='ProductVariantProjection' AND namespace_uid=?`, generationRaw, root).Exec())
				require.Equal(t, original, snapshot("product_variants_by_namespace"), fmt.Sprintf("restore after %s", change))
			})
		}
	}
	t.Run("refresh cannot recreate a disappeared shadow", func(t *testing.T) {
		resetTarget()
		frame := prepare()
		_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, "new retained body", namespace, birth, gocql.UUID(uid)).Exec())
		frame = prepare()
		resetTarget()
		applied, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), second, frame)
		require.False(t, applied)
		require.ErrorIs(t, err, datastore.ErrConflict)
		var value string
		require.ErrorIs(t, session.Query(`SELECT body FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&value), gocql.ErrNotFound)
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
	})
	t.Run("unknown shadow columns cannot be adopted by refresh", func(t *testing.T) {
		resetTarget()
		frame := prepare()
		_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
		require.NoError(t, session.Query(`ALTER TABLE product_variants_by_key ADD future_authority text`).Exec())
		targetID, targetVersion = schema("product_variants_by_key")
		window["TargetVersion"] = targetVersion
		writeWindow()
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, "new retained body", namespace, birth, gocql.UUID(uid)).Exec())
		before := snapshot("product_variants_by_key")
		_, err = scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.ErrorIs(t, err, datastore.ErrConflict, "even null unknown columns prevent adoption")
		require.Equal(t, before, snapshot("product_variants_by_key"))
		require.NoError(t, session.Query(`ALTER TABLE product_variants_by_key DROP future_authority`).Exec())
		targetID, targetVersion = schema("product_variants_by_key")
		window["TargetVersion"] = targetVersion
		writeWindow()
		require.NoError(t, session.Query(`UPDATE product_variants_by_namespace SET body=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, "accepted retained body", namespace, birth, gocql.UUID(uid)).Exec())
	})
	t.Run("unknown UID allocation columns cannot authorize a retained copy", func(t *testing.T) {
		frame := prepare()
		_, err := scylla.CompareProductVariantRetainedCopyForTest(t.Context(), first, frame)
		require.NoError(t, err)
		require.NoError(t, session.Query(`ALTER TABLE product_variants_by_uid ADD future_allocation_authority text`).Exec())
		t.Cleanup(func() {
			require.NoError(t, session.Query(`ALTER TABLE product_variants_by_uid DROP future_allocation_authority`).Exec())
		})
		for _, value := range []any{nil, "opaque allocation authority"} {
			require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET future_allocation_authority=? WHERE uid=?`,
				value, gocql.UUID(uid)).Exec())
			before := snapshot("product_variants_by_key")
			_, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Equal(t, before, snapshot("product_variants_by_key"))
		}
	})
	t.Run("unknown allocation and future source columns stay held", func(t *testing.T) {
		resetTarget()
		require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`,
			uuid.NewString(), gocql.UUID(uid)).Exec())
		_, err := scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
		require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=null WHERE uid=?`, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`ALTER TABLE product_variants_by_namespace ADD future_authority text`).Exec())
		sourceID, sourceVersion = schema("product_variants_by_namespace")
		window["SourceVersion"] = sourceVersion
		writeWindow()
		_, err = scylla.PrepareProductVariantRetainedCopyForTest(t.Context(), first, namespace, birth, uid.String())
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "unknown accepted columns cannot be silently omitted")
		var value string
		require.ErrorIs(t, session.Query(`SELECT body FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&value), gocql.ErrNotFound)
	})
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
		migrationSetThrough(t, "015_translation.cql")))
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
	require.Contains(t, after, "016_product_variant_lifecycle.cql")
	require.Contains(t, after, "017_namespace_catalog_ownership.cql")
	require.Contains(t, after, "018_product_variant_write_fence.cql")
	require.Len(t, after, len(before)+3, "lifecycle, ownership and write-fence DDL append without rewriting applied history")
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
