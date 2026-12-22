// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestTranslationRecoveryRejectsLegacyMaterialDrift(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	fences := first.(datastore.TranslationTargetWriteFenceStore)
	recovery := second.(interface {
		RecoverTranslationTargetWrite(context.Context, datastore.TranslationTargetKey) error
	})
	for _, stage := range []string{"before-source", "canceled", "committed", "creation"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			namespace := &datastore.Namespace{
				UID: newID(), Name: "recovery-material-" + newID(), Tier: datastore.NamespaceTierOrganization,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			}

			require.NoError(t, first.CreateNamespace(ctx, namespace))
			product := newProduct(namespace.Name, "product")
			product.Generation, product.ResourceVersion, product.Body = 1, "1", "original"
			key := datastore.TranslationTargetKey{
				NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
			}
			if stage == "creation" {
				restore := scylla.FailMutationBeforeForTest(first, "stabilize-target-source")
				err := first.CreateProduct(ctx, product)
				restore()
				require.Error(t, err)
			} else {
				require.NoError(t, first.CreateProduct(ctx, product))
				stable, err := fences.GetTranslationTargetFence(ctx, key)
				require.NoError(t, err)
				var previous string
				require.NoError(t, raw.Query(
					"SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
					product.Namespace, product.CreationTimestamp, mustTranslationUUID(t, product.UID),
				).Consistency(gocql.Serial).Scan(&previous))
				proof, err := json.Marshal(struct {
					Namespace        string
					PreviousIdentity *string
				}{product.Namespace, &previous})
				require.NoError(t, err)
				desired, err := translation.TargetContentDigest(ctx, product.APIVersion, product.Kind, product.Spec, "desired")
				require.NoError(t, err)
				pending, err := fences.BeginTranslationTargetWrite(ctx, key, datastore.TranslationTargetWriteIntent{
					ID: newID(), PreviousUID: product.UID, NextUID: product.UID, ExpectedResourceVersion: "1",
					SourceDigest: desired, CreationTimestamp: product.CreationTimestamp, SourceProof: string(proof),
				}, stable.Token)
				require.NoError(t, err)
				switch stage {
				case "canceled":
					restore := scylla.FailMutationBeforeForTest(second, "publish-target-abort")
					err := recovery.RecoverTranslationTargetWrite(ctx, key)
					restore()
					require.Error(t, err)
				case "committed":
					identity, err := json.Marshal(datastore.TranslationTargetSourceIdentity{
						NamespaceUID: namespace.UID, WriteToken: pending.Token, ContentDigest: desired,
					})
					require.NoError(t, err)
					require.NoError(t, raw.Query(
						"UPDATE products_by_key SET body=?,resource_version='2',translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
						"desired", string(identity), product.Namespace, product.CreationTimestamp, mustTranslationUUID(t, product.UID),
					).Exec())
				}
			}
			pending, err := fences.GetTranslationTargetFence(ctx, key)
			require.NoError(t, err)
			require.Equal(t, datastore.TranslationTargetUpdating, pending.Phase)
			// A legacy material writer advances the source version without changing
			// its cached digest or participating in the name fence.
			require.NoError(t, raw.Query(
				"UPDATE products_by_key SET body=?,resource_version='3' WHERE namespace=? AND creation_timestamp=? AND uid=?",
				"legacy change", product.Namespace, product.CreationTimestamp, mustTranslationUUID(t, product.UID),
			).Exec())
			for range 2 {
				require.ErrorIs(t, recovery.RecoverTranslationTargetWrite(ctx, key), datastore.ErrRepairRequired)
				unchanged, err := fences.GetTranslationTargetFence(ctx, key)
				require.NoError(t, err)
				require.Equal(t, pending, unchanged)
			}
			body := "original"
			if stage == "committed" {
				body = "desired"
			}
			require.NoError(t, raw.Query(
				"UPDATE products_by_key SET body=?,resource_version='4' WHERE namespace=? AND creation_timestamp=? AND uid=?",
				body, product.Namespace, product.CreationTimestamp, mustTranslationUUID(t, product.UID),
			).Exec())
			require.NoError(t, recovery.RecoverTranslationTargetWrite(ctx, key))
			stable, err := fences.GetTranslationTargetFence(ctx, key)
			require.NoError(t, err)
			require.Equal(t, datastore.TranslationTargetStable, stable.Phase)
			require.Equal(t, "4", stable.Evidence.ResourceVersion)
			require.NoError(t, recovery.RecoverTranslationTargetWrite(ctx, key))
		})
	}
}

func TestTranslationBackfillRecoveryRejectsLegacyMaterialDrift(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "backfill-material-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product")
	require.NoError(t, first.CreateProduct(ctx, product))
	product.Generation, product.ResourceVersion, product.Body = 1, "1", "original"
	require.NoError(t, first.UpdateProduct(ctx, product, ""))
	key := datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
	}
	hint := datastore.TranslationTargetSourceAuditHint{
		Target: key, Namespace: namespace.Name, UID: product.UID,
		CreationTimestamp: product.CreationTimestamp, ResourceVersion: product.ResourceVersion,
	}
	restore := scylla.FailMutationBeforeForTest(first, "release-target-source")
	err := first.(datastore.TranslationTargetSourceAuditStore).RecoverTranslationTargetSourceAudit(ctx, hint)
	restore()
	require.Error(t, err)
	require.NoError(t, second.(interface {
		RecoverTranslationTargetMutation(context.Context, string) error
	}).RecoverTranslationTargetMutation(ctx, namespace.UID))
	fences := first.(datastore.TranslationTargetWriteFenceStore)
	pending, err := fences.GetTranslationTargetFence(ctx, key)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetUpdating, pending.Phase)
	require.True(t, pending.Intent.Backfilling)
	require.NoError(t, raw.Query(
		"UPDATE products_by_key SET body=?,resource_version='2' WHERE namespace=? AND creation_timestamp=? AND uid=?",
		"legacy change", product.Namespace, product.CreationTimestamp, mustTranslationUUID(t, product.UID),
	).Exec())
	recovery := second.(interface {
		RecoverTranslationTargetWrite(context.Context, datastore.TranslationTargetKey) error
	})
	require.ErrorIs(t, recovery.RecoverTranslationTargetWrite(ctx, key), datastore.ErrRepairRequired)
	unchanged, err := fences.GetTranslationTargetFence(ctx, key)
	require.NoError(t, err)
	require.Equal(t, pending, unchanged)
	require.NoError(t, raw.Query(
		"UPDATE products_by_key SET body=?,resource_version='3' WHERE namespace=? AND creation_timestamp=? AND uid=?",
		"original", product.Namespace, product.CreationTimestamp, mustTranslationUUID(t, product.UID),
	).Exec())
	require.NoError(t, recovery.RecoverTranslationTargetWrite(ctx, key))
	stable, err := fences.GetTranslationTargetFence(ctx, key)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, stable.Phase)
	require.Equal(t, "3", stable.Evidence.ResourceVersion)
}

func TestTranslationProductStatusAdvanceRefreshesPositiveTargetEvidence(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "status-material-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product")
	product.Generation, product.ResourceVersion, product.Body = 1, "1", "original"
	require.NoError(t, first.CreateProduct(ctx, product))
	key := datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
	}
	reader := second.(datastore.TranslationTargetFenceStore)
	before, err := reader.ReadTargetEvidence(ctx, key)
	require.NoError(t, err)
	updated, err := first.UpdateProductStatus(ctx, namespace.Name, product.Name, datastore.ProductStatusPatch{ResourceVersion: "1"})
	require.NoError(t, err)
	require.Equal(t, "2", updated.ResourceVersion)
	evidence, err := reader.ReadTargetEvidence(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "2", evidence.ResourceVersion)
	before.ResourceVersion = "2"
	require.Equal(t, before, evidence, "status-only advancement preserves all material evidence")
	repeated, err := reader.ReadTargetEvidence(ctx, key)
	require.NoError(t, err)
	require.Equal(t, evidence, repeated)
}
