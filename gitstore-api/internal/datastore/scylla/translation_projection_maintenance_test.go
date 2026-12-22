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

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestTranslationProjectionMaintenanceDiscoversSourceAfterNamespaceLoss(t *testing.T) {
	first, raw, open := newRestartableNamespaceProjectionStore(t)
	second := open()
	source := newTranslationCreationSource(t, first)
	require.NoError(t, first.(datastore.TranslationStore).CreateTranslation(t.Context(), source))
	var intent string
	require.NoError(t, raw.Query(
		"SELECT maintenance_intent FROM translations_by_key WHERE namespace_uid=? AND creation_timestamp=? AND uid=?",
		mustTranslationUUID(t, source.NamespaceID), source.CreationTimestamp, mustTranslationUUID(t, source.UID),
	).Scan(&intent))
	var placements []datastore.TranslationIndexReservation
	require.NoError(t, json.Unmarshal([]byte(intent), &placements))
	anchor := placements[0]
	require.Equal(t, datastore.TranslationNamespaceIndex, anchor.Index.Kind)
	query, args := translationPublishedCellQuery(t, anchor.Index, anchor.Entry)
	require.NoError(t, raw.Query("DELETE"+query[strings.Index(query, " FROM "):], args...).Exec())
	require.NoError(t, raw.Query("DELETE FROM namespaces_by_uid WHERE uid=?", mustTranslationUUID(t, source.NamespaceID)).Exec())

	worker := first.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	replacement := second.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	_, err := worker.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	_, err = worker.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	var phase string
	require.NoError(t, raw.Query("SELECT phase FROM translation_index_repair_discovery_by_id WHERE id='sweep'").Scan(&phase))
	require.Equal(t, "sources", phase)

	_, err = replacement.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	var found gocql.UUID
	var retired bool
	require.NoError(t, raw.Query(query, args...).Scan(&found, &retired))
	require.Equal(t, anchor.Token, found.String())
	require.False(t, retired)
	progress, err := second.(datastore.TranslationAuditRepairStore).GetTranslationAuditProgress(t.Context(), source.NamespaceID)
	require.NoError(t, err)
	require.NotEqual(t, "Scanned", progress.Phase, "one turn is not a completeness certificate")
}

func TestTranslationProjectionMaintenancePersistsDiscoveryAcrossReplicas(t *testing.T) {
	first, raw, open := newRestartableNamespaceProjectionStore(t)
	second := open()
	namespaces := createNamespaceProjectionFixtures(t, first, 6)
	worker := first.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	replacement := second.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	auditor := first.(datastore.TranslationAuditRepairStore)
	_, err := worker.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	_, err = worker.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	count := func() int {
		found := 0
		for _, namespace := range namespaces {
			_, err := auditor.GetTranslationAuditProgress(t.Context(), namespace.UID)
			if err == nil {
				found++
			} else {
				require.ErrorIs(t, err, datastore.ErrNotFound)
			}
		}
		return found
	}
	require.Equal(t, 4, count())
	var page []byte
	require.NoError(t, raw.Query("SELECT paging_state FROM translation_index_repair_discovery_by_id WHERE id='sweep'").Scan(&page))
	require.NotEmpty(t, page)
	_, err = replacement.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	require.Equal(t, 6, count())

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, w := range []datastore.TranslationProjectionMaintenanceStore{worker, replacement} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := w.MaintainTranslationProjections(t.Context())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "unexpected concurrent turn error: %v", err)
	}
}

func TestTranslationProjectionMaintenanceGatesTargetsWithoutFleetCompatibility(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	namespace := createNamespaceProjectionFixtures(t, first, 1)[0]
	target := newProduct(namespace.Name, "target")
	target.Kind, target.APIVersion = "File", "storage.gitstore.dev/v1beta1"
	target.Generation, target.ResourceVersion = 0, ""
	require.NoError(t, writeNativeTranslationTarget(t.Context(), first, target, true, ""))
	target.Generation, target.ResourceVersion, target.Body = 1, "1", "retained target body"
	require.NoError(t, writeNativeTranslationTarget(t.Context(), first, target, false, ""))
	before, err := first.GetFile(t.Context(), target.UID)
	require.NoError(t, err)
	uid := mustTranslationUUID(t, namespace.UID)
	require.NoError(t, raw.Query("UPDATE namespaces_by_uid SET watch_committed=false WHERE uid=?", uid).Exec())
	worker := first.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	replacement := second.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	auditor := second.(datastore.TranslationTargetAuditStore)
	_, err = worker.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	_, err = worker.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	_, err = auditor.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, raw.Query("UPDATE namespaces_by_uid SET watch_committed=true WHERE uid=?", uid).Exec())
	// Committing a namespace does not establish writer compatibility.
	for turn := 0; turn < 30; turn++ {
		current := worker
		if turn%2 != 0 {
			current = replacement
		}
		_, err := current.MaintainTranslationProjections(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "unexpected maintenance error: %v", err)
	}
	_, err = auditor.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	_, err = first.(datastore.TranslationAuditRepairStore).GetTranslationAuditProgress(t.Context(), namespace.UID)
	require.NoError(t, err, "index maintenance must continue while target work is gated")

	// Seed retained Verified progress through the explicit audit API while the
	// fixture is quiescent. It is not proof that the fleet is compatible.
	var verified datastore.TranslationAuditProgress
	for turn := 0; turn < 200; turn++ {
		verified, err = auditor.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 8)
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "target audit: %v", err)
		if err == nil && verified.Phase == "Verified" {
			break
		}
	}
	require.Equal(t, "Verified", verified.Phase)
	epoch, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, namespace.UID)
	require.NoError(t, err)

	// Simulate an old writer bypassing the coverage epoch and target protocol.
	require.NoError(t, raw.Query(
		"UPDATE files_by_namespace SET body=?,resource_version=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		"legacy writer", "2", target.Namespace, target.CreationTimestamp, mustTranslationUUID(t, target.UID),
	).Exec())
	for turn := 0; turn < 30; turn++ {
		_, err = replacement.MaintainTranslationProjections(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "unexpected maintenance error: %v", err)
	}
	retained, err := auditor.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.Equal(t, verified, retained, "saved Verified progress must not activate target maintenance")
	unchangedEpoch, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, namespace.UID)
	require.NoError(t, err)
	require.Equal(t, epoch, unchangedEpoch, "legacy writes can bypass the epoch")
	after, err := second.GetFile(t.Context(), target.UID)
	require.NoError(t, err)
	require.Equal(t, "legacy writer", after.Body)
	require.Equal(t, "2", after.ResourceVersion)
	require.NotEqual(t, before.ResourceVersion, after.ResourceVersion)
}

func TestTranslationProjectionMaintenanceResumesInterruptedCreation(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	source := newTranslationCreationSource(t, first)
	store := first.(datastore.TranslationStore)
	require.NoError(t, store.CreateTranslation(t.Context(), source))
	require.NoError(t, raw.Query(
		"UPDATE translations_by_key SET phase='Creating',coordination_version='1' WHERE namespace_uid=? AND creation_timestamp=? AND uid=?",
		mustTranslationUUID(t, source.NamespaceID), source.CreationTimestamp, mustTranslationUUID(t, source.UID),
	).Exec())
	worker := second.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	_, err := worker.MaintainTranslationProjections(t.Context())
	require.NoError(t, err)
	_, err = worker.MaintainTranslationProjections(t.Context())
	require.ErrorIs(t, err, datastore.ErrConflict)
	for turn := 0; turn < 30; turn++ {
		_, err = first.(datastore.TranslationSourceAuditStore).GetTranslationSourceAuditWatermark(t.Context(), source.UID)
		if err == nil {
			break
		}
		_, err = worker.MaintainTranslationProjections(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "unexpected recovery error: %v", err)
	}
	_, err = first.(datastore.TranslationSourceAuditStore).GetTranslationSourceAuditWatermark(t.Context(), source.UID)
	require.NoError(t, err)
	recovered, err := store.GetTranslation(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, recovered)
	err = first.(translationCreationStore).RecoverTranslationCreation(t.Context(), source.UID)
	require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "unexpected delayed recovery error: %v", err)
	recovered, err = second.(datastore.TranslationStore).GetTranslation(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, recovered)
}

func TestTranslationProjectionMaintenanceReportsMissingAuthorityWithoutStoppingOtherNamespaces(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	bad := newTranslationCreationSource(t, first)
	good := newTranslationCreationSource(t, first)
	store := first.(datastore.TranslationStore)
	require.NoError(t, store.CreateTranslation(t.Context(), bad))
	require.NoError(t, store.CreateTranslation(t.Context(), good))
	require.NoError(t, raw.Query("DELETE FROM namespaces_by_uid WHERE uid=?", mustTranslationUUID(t, bad.NamespaceID)).Exec())
	require.NoError(t, raw.Query("DELETE FROM translations_by_key WHERE namespace_uid=? AND creation_timestamp=? AND uid=?",
		mustTranslationUUID(t, bad.NamespaceID), bad.CreationTimestamp, mustTranslationUUID(t, bad.UID)).Exec())
	worker := first.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	replacement := second.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore()
	seenFailure := false
	for turn := 0; turn < 200; turn++ {
		current := worker
		if turn%2 != 0 {
			current = replacement
		}
		_, err := current.MaintainTranslationProjections(t.Context())
		if errors.Is(err, datastore.ErrRepairRequired) {
			seenFailure = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, seenFailure, "missing source authority must be reported, not inferred")
	progress, err := second.(datastore.TranslationAuditRepairStore).GetTranslationAuditProgress(t.Context(), good.NamespaceID)
	require.NoError(t, err)
	require.NotEmpty(t, progress.RunID, "another namespace must still make progress")
	var retained bool
	require.NoError(t, raw.Query("SELECT retired FROM translations_by_uid WHERE uid=?", mustTranslationUUID(t, bad.UID)).Scan(&retained))
	require.False(t, retained, "repair must not retire unproven authority")
}
