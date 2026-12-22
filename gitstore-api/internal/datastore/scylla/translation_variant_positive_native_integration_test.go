// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTranslationNativeVariantPositiveEvidenceFailsClosed(t *testing.T) {
	for _, change := range []string{
		"material", "malformed-spec", "status-version", "source-token", "source-namespace", "source-intent", "retired",
		"deleting", "tombstone", "legacy-coexistence", "deleted", "replaced", "target-fence",
	} {
		t.Run(change, func(t *testing.T) {
			writer, reader, raw := newIsolatedTestStores(t)
			ns := nativeAuditNamespace(t, writer)
			variant := seedNativeAuditVariant(t, writer, raw, ns, "positive")
			fences := reader.(datastore.TranslationTargetFenceStore)
			metadata := reader.(datastore.TranslationTargetMetadataStore)
			head, err := fences.GetTranslationTargetFence(t.Context(), variant.key)
			require.NoError(t, err)
			point, err := metadata.ReadTranslationTargetMetadata(t.Context(), head)
			require.NoError(t, err)
			require.True(t, point.Active)
			require.False(t, point.MaterialContentVerified)
			require.Equal(t, *head.Evidence, point.Evidence)
			before, err := fences.ReadTargetEvidence(t.Context(), variant.key)
			require.NoError(t, err)
			require.Equal(t, *head.Evidence, *before)

			uid := mustTranslationUUID(t, variant.uid)
			switch change {
			case "material":
				err = raw.Query(`UPDATE product_variants_by_key SET body=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"changed", ns.Name, variant.created, uid).Exec()
			case "malformed-spec":
				err = raw.Query(`UPDATE product_variants_by_key SET spec=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"{", ns.Name, variant.created, uid).Exec()
			case "status-version":
				err = raw.Query(`UPDATE product_variants_by_key SET status=?,resource_version=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					`{"ready":true}`, "2", ns.Name, variant.created, uid).Exec()
			case "source-token":
				identity, marshalErr := json.Marshal(datastore.TranslationTargetSourceIdentity{
					NamespaceUID: ns.UID, WriteToken: uuid.NewString(), ContentDigest: head.Evidence.ContentDigest,
				})
				require.NoError(t, marshalErr)
				err = raw.Query(`UPDATE product_variants_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					string(identity), ns.Name, variant.created, uid).Exec()
			case "source-namespace":
				err = raw.Query(`UPDATE product_variants_by_key SET namespace_uid=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					mustTranslationUUID(t, uuid.NewString()), ns.Name, variant.created, uid).Exec()
			case "source-intent":
				err = raw.Query(`UPDATE product_variants_by_key SET mutation_intent=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					`{}`, ns.Name, variant.created, uid).Exec()
			case "retired":
				err = raw.Query(`UPDATE product_variants_by_key SET translation_retired=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					true, ns.Name, variant.created, uid).Exec()
			case "deleting":
				err = raw.Query(`UPDATE product_variants_by_key SET deletion_timestamp=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					variant.created, ns.Name, variant.created, uid).Exec()
			case "tombstone":
				err = raw.Query(`INSERT INTO translation_target_tombstones_by_uid (kind,uid,retired,namespace,creation_timestamp) VALUES (?,?,?,?,?)`,
					"ProductVariant", uid, false, ns.Name, variant.created).Exec()
			case "legacy-coexistence":
				err = raw.Query(`INSERT INTO product_variants_by_namespace (namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)`,
					ns.Name, variant.created, uid, variant.key.Name).Exec()
			case "deleted", "replaced":
				err = raw.Query(`DELETE FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					ns.Name, variant.created, uid).Exec()
				require.NoError(t, err)
				if change == "replaced" {
					err = raw.Query(`INSERT INTO product_variants_by_key (namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)`,
						ns.Name, variant.created, mustTranslationUUID(t, uuid.NewString()), variant.key.Name).Exec()
				}
			case "target-fence":
				_, err = writer.(datastore.TranslationTargetWriteFenceStore).BeginTranslationTargetWrite(t.Context(), variant.key,
					datastore.TranslationTargetWriteIntent{ID: uuid.NewString(), PreviousUID: variant.uid, NextUID: variant.uid,
						ExpectedResourceVersion: "1", SourceDigest: head.Evidence.ContentDigest, CreationTimestamp: variant.created}, head.Token)
			}
			require.NoError(t, err)
			after, err := fences.ReadTargetEvidence(t.Context(), variant.key)
			require.Error(t, err)
			require.Nil(t, after)
			if change == "deleting" {
				point, err = metadata.ReadTranslationTargetMetadata(t.Context(), head)
				require.NoError(t, err)
				require.False(t, point.Active)
			} else if change != "target-fence" {
				point, err = metadata.ReadTranslationTargetMetadata(t.Context(), head)
				require.Error(t, err)
				require.Nil(t, point)
			}
		})
	}
}

func TestTranslationLegacyVariantPositiveEvidenceRejectsNativeCoexistence(t *testing.T) {
	writer, reader, raw := newIsolatedTestStores(t)
	ns := nativeAuditNamespace(t, writer)
	variant := newProduct(ns.Name, "legacy-positive")
	variant.Kind, variant.Generation, variant.ResourceVersion = "ProductVariant", 1, "1"
	require.NoError(t, writeNativeTranslationTarget(t.Context(), writer, variant, true, ""))
	key := datastore.TranslationTargetKey{
		NamespaceUID: ns.UID, APIVersion: variant.APIVersion, Kind: variant.Kind, Name: variant.Name,
	}
	fences := reader.(datastore.TranslationTargetFenceStore)
	_, err := fences.ReadTargetEvidence(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, raw.Query(`UPDATE product_variants_by_namespace SET body=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		"uncovered", ns.Name, variant.CreationTimestamp, mustTranslationUUID(t, variant.UID)).Exec())
	evidence, err := fences.ReadTargetEvidence(t.Context(), key)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, evidence)
	require.NoError(t, raw.Query(`UPDATE product_variants_by_namespace SET body=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		variant.Body, ns.Name, variant.CreationTimestamp, mustTranslationUUID(t, variant.UID)).Exec())
	_, err = fences.ReadTargetEvidence(t.Context(), key)
	require.NoError(t, err)
	require.NoError(t, raw.Query(`INSERT INTO product_variants_by_key (namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)`,
		ns.Name, variant.CreationTimestamp, mustTranslationUUID(t, variant.UID), variant.Name).Exec())
	evidence, err = fences.ReadTargetEvidence(t.Context(), key)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, evidence)
}
