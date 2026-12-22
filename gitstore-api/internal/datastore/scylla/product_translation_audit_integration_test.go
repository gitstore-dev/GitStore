// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationAuditUsesNamespaceAuthority(t *testing.T) {
	writer, reader, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := nativeAuditNamespace(t, writer)
	product := newProduct(namespace.Name, "audit-product-"+newID())
	product.Generation, product.ResourceVersion = 1, "1"
	require.NoError(t, writer.CreateProduct(ctx, product))
	var sameShard *datastore.Product
	for range 4096 {
		candidate := newProduct(namespace.Name, "audit-collision-"+newID())
		if productNamespaceShardForTest(candidate.UID) == productNamespaceShardForTest(product.UID) {
			sameShard = candidate
			break
		}
	}
	require.NotNil(t, sameShard)
	sameShard.Generation, sameShard.ResourceVersion = 1, "1"
	require.NoError(t, writer.CreateProduct(ctx, sameShard))
	require.NoError(t, raw.Query(
		"DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO translation_target_tombstones_by_uid (kind,uid,retired,namespace,creation_timestamp) VALUES (?,?,false,?,?)",
		"Product", mustProductUUID(t, product.UID), product.Namespace, product.CreationTimestamp,
	).Exec())
	ghostUID := newID()
	require.NoError(t, raw.Query(
		"INSERT INTO products_by_key (namespace,creation_timestamp,uid,name,api_version,resource_version) VALUES (?,?,?,?,?,?)",
		product.Namespace, product.CreationTimestamp.Add(time.Second), mustProductUUID(t, ghostUID),
		"stale-projection", product.APIVersion, product.ResourceVersion,
	).Exec())

	auditor := reader.(datastore.TranslationTargetAuditStore)
	legacy, err := datastore.EncodeTranslationTargetSourceAuditCursor(namespace.UID, "scylla", 0, []byte("legacy-projection-state"))
	require.NoError(t, err)
	_, err = auditor.ListTranslationTargetSourceAudit(ctx, namespace.UID, legacy, 1)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	hints := nativeAuditHints(t, auditor, namespace)
	hint, found := hints[product.UID]
	require.True(t, found, "a missing Product projection must not hide an authority row")
	require.Contains(t, hints, sameShard.UID, "pagination must retain another Product in the same shard")
	require.NotContains(t, hints, ghostUID, "a stale projection is not a Product authority")
	require.Equal(t, product.Name, hint.Target.Name)
	require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(ctx, hint))
	require.NoError(t, auditor.RecoverTranslationTargetSourceAudit(ctx, hint))
	require.NoError(t, raw.Query("UPDATE namespaces_by_name SET uid=? WHERE name=?",
		mustProductUUID(t, newID()), namespace.Name).Exec())
	_, err = auditor.ListTranslationTargetSourceAudit(ctx, namespace.UID, "", 1)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, auditor.VerifyTranslationTargetSourceCoverage(ctx, hint), datastore.ErrRepairRequired)
	_, err = auditor.RepairTranslationTargetAuditTurn(ctx, namespace.UID, 1)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.NoError(t, raw.Query("UPDATE namespaces_by_name SET uid=? WHERE name=?",
		mustProductUUID(t, namespace.UID), namespace.Name).Exec())

	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, raw.Query(
		"UPDATE products_by_namespace_uid_shard SET translation_source_identity=null "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Exec())
	require.ErrorIs(t, auditor.VerifyTranslationTargetSourceCoverage(ctx, hint), datastore.ErrRepairRequired)
	require.ErrorIs(t, auditor.RecoverTranslationTargetSourceAudit(ctx, hint), datastore.ErrRepairRequired)
}

func TestProductTranslationAuditRecoversPendingAuthorityWithoutClockOwner(t *testing.T) {
	writer, reader, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := nativeAuditNamespace(t, writer)
	product := newProduct(namespace.Name, "pending-audit-"+newID())
	product.Generation, product.ResourceVersion = 1, "1"
	require.NoError(t, writer.CreateProduct(ctx, product))
	update := *product
	update.Generation, update.ResourceVersion, update.Body = 2, "2", `{"value":"changed"}`
	restore := scylla.FailMutationBeforeForTest(writer, "reserve-target-source")
	err := writer.UpdateProduct(ctx, &update, product.ResourceVersion)
	restore()
	require.Error(t, err)
	_, err = reader.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)

	auditor := reader.(datastore.TranslationTargetAuditStore)
	recovered := false
	for range 256 {
		_, err := auditor.RepairTranslationTargetAuditTurn(ctx, namespace.UID, 256)
		if err != nil {
			require.True(t, errors.Is(err, datastore.ErrConflict), "unexpected audit error: %v", err)
		}
		current, err := reader.GetProduct(ctx, product.UID)
		if err == nil {
			require.Equal(t, product.ResourceVersion, current.ResourceVersion)
			recovered = true
			break
		}
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	}
	require.True(t, recovered, "audit repair must dispatch the durable pending Product intent")
}

func TestProductTranslationAuditRestartsProjectionCoverage(t *testing.T) {
	writer, reader, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := nativeAuditNamespace(t, writer)
	auditor := reader.(datastore.TranslationTargetAuditStore)
	epoch, err := auditor.ReadTranslationTargetCoverageEpoch(ctx, namespace.UID)
	require.NoError(t, err)
	old := sha256.Sum256([]byte("gitstore-scylla-target-coverage-material/v3\n" + translation.CapabilityDigest()))
	progress := datastore.TranslationAuditProgress{
		NamespaceUID: namespace.UID, RunID: newID(), ResourceVersion: "1", Phase: "Verified",
		TargetMutationEpoch: epoch, DescriptorDigest: hex.EncodeToString(old[:]),
	}
	encoded, err := json.Marshal(progress)
	require.NoError(t, err)
	require.NoError(t, raw.Query(
		"INSERT INTO translation_target_audits_by_namespace_uid (namespace_uid,progress) VALUES (?,?)",
		mustProductUUID(t, namespace.UID), string(encoded),
	).Exec())
	_, err = datastore.ReadTranslationTargetAuditCoverage(ctx, auditor, namespace.UID)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	next, err := auditor.RepairTranslationTargetAuditTurn(ctx, namespace.UID, 1)
	require.NoError(t, err)
	require.Equal(t, "Repairing", next.Phase)
	require.NotEqual(t, progress.RunID, next.RunID)
	require.NotEqual(t, progress.DescriptorDigest, next.DescriptorDigest)
	_, err = datastore.ReadTranslationTargetAuditCoverage(ctx, auditor, namespace.UID)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}
