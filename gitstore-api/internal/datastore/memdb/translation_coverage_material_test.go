// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTranslationCoverageRequiresObservedMaterial(t *testing.T) {
	store, namespace := newTranslationSourceFixture(t)
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Namespace, Name: "material",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		Generation: 1, ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		Spec: json.RawMessage(`{"title":"original"}`), Body: "original",
	}
	require.NoError(t, store.CreateProduct(t.Context(), product))
	hint := datastore.TranslationTargetSourceAuditHint{
		Target: datastore.TranslationTargetKey{
			NamespaceUID: namespace.NamespaceID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
		},
		Namespace: product.Namespace, UID: product.UID, CreationTimestamp: product.CreationTimestamp,
		ResourceVersion: product.ResourceVersion,
	}
	require.NoError(t, store.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
	epoch, err := store.ReadTranslationTargetCoverageEpoch(t.Context(), namespace.NamespaceID)
	require.NoError(t, err)
	var progress datastore.TranslationAuditProgress
	for range 20 {
		progress, err = store.RepairTranslationTargetAuditTurn(t.Context(), namespace.NamespaceID, 256)
		require.NoError(t, err)
		if progress.Phase == "Verified" {
			break
		}
	}
	require.Equal(t, "Verified", progress.Phase)

	// Simulate an unfenced direct write retaining the old identity and epoch.
	writeBody := func(body string) {
		txn := store.db.Txn(true)
		defer txn.Abort()
		raw, err := txn.First("product", "id", product.UID)
		require.NoError(t, err)
		updated := *raw.(*datastore.Product)
		updated.Body = body
		require.NoError(t, txn.Insert("product", &updated))
		txn.Commit()
	}
	writeBody("legacy change")
	unchanged, err := store.ReadTranslationTargetCoverageEpoch(t.Context(), namespace.NamespaceID)
	require.NoError(t, err)
	require.Equal(t, epoch, unchanged)
	_, err = datastore.ReadTranslationTargetAuditCoverage(t.Context(), store, namespace.NamespaceID)
	require.NoError(t, err, "participating-writer epochs do not detect direct writes")
	missing := hint.Target
	missing.Name = "missing"
	require.ErrorIs(t, datastore.ReadTranslationTargetAbsence(t.Context(), missing, store, store.GetTranslationTargetFence), datastore.ErrRepairRequired)
	require.ErrorIs(t, store.VerifyTranslationTargetSourceCoverage(t.Context(), hint), datastore.ErrRepairRequired)
	evidence, err := store.ReadTargetEvidence(t.Context(), hint.Target)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, evidence, "stale source identity must not prove changed Product material")

	current := datastore.TranslationAuditProgress{
		NamespaceUID: namespace.NamespaceID, RunID: uuid.NewString(), ResourceVersion: "1",
		Phase: "Verifying", DescriptorDigest: store.TranslationTargetCoverageVerificationDigest(), TargetMutationEpoch: epoch,
	}
	next, err := datastore.PlanTranslationTargetAuditTurn(t.Context(), store, namespace.NamespaceID, current, 256)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Empty(t, next)
	writeBody("original")
	evidence, err = store.ReadTargetEvidence(t.Context(), hint.Target)
	require.NoError(t, err)
	require.Equal(t, product.UID, evidence.UID)
	next, err = datastore.PlanTranslationTargetAuditTurn(t.Context(), store, namespace.NamespaceID, current, 256)
	require.NoError(t, err)
	require.NotEmpty(t, next.ResourceVersion)
}

func TestTranslationCoverageRejectsOldVerificationPolicyAndZeroToken(t *testing.T) {
	store, namespace := newTranslationSourceFixture(t)
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Namespace, Name: "material",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Body: "original",
	}
	require.NoError(t, store.CreateProduct(t.Context(), product))
	epoch, err := store.ReadTranslationTargetCoverageEpoch(t.Context(), namespace.NamespaceID)
	require.NoError(t, err)
	old := datastore.TranslationAuditProgress{
		NamespaceUID: namespace.NamespaceID, RunID: uuid.NewString(), ResourceVersion: "1",
		Phase: "Verified", DescriptorDigest: translation.CapabilityDigest(), TargetMutationEpoch: epoch,
	}
	txn := store.db.Txn(true)
	require.NoError(t, txn.Insert("translation_target_audit", &old))
	txn.Commit()
	_, err = datastore.ReadTranslationTargetAuditCoverage(t.Context(), store, namespace.NamespaceID)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	next, err := datastore.PlanTranslationTargetAuditTurn(t.Context(), store, namespace.NamespaceID, old, 256)
	require.NoError(t, err)
	require.NotEqual(t, old.RunID, next.RunID)
	require.Equal(t, store.TranslationTargetCoverageVerificationDigest(), next.DescriptorDigest)

	txn = store.db.Txn(true)
	raw, err := txn.First("product", "id", product.UID)
	require.NoError(t, err)
	updated := *raw.(*datastore.Product)
	updated.TranslationTargetSource.WriteToken = uuid.Nil.String()
	require.NoError(t, txn.Insert("product", &updated))
	txn.Commit()
	hint := datastore.TranslationTargetSourceAuditHint{
		Target: datastore.TranslationTargetKey{
			NamespaceUID: namespace.NamespaceID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
		},
		Namespace: product.Namespace, UID: product.UID, CreationTimestamp: product.CreationTimestamp,
		ResourceVersion: product.ResourceVersion,
	}
	require.ErrorIs(t, store.VerifyTranslationTargetSourceCoverage(t.Context(), hint), datastore.ErrRepairRequired)
}
