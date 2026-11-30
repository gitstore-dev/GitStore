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

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeProjectionRemovedParentMetadata(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	parent, head := nativeProductVariantParentRemovalFixture(t, first)
	pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
	require.NoError(t, err)
	applied, err := scylla.CompareProductVariantParentRemovalForTest(t.Context(), second, pending, parent)
	require.NoError(t, err)
	require.True(t, applied)
	removed, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationRemoved, removed.Phase)
	require.NoError(t, raw.Query(`UPDATE products_by_key SET spec='{',status='{',body='opaque retirement payload'
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
		gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	metadata, outcome, err := scylla.ReadProductVariantProjectionHeadParentForTest(t.Context(), second, removed)
	require.NoError(t, err)
	require.Equal(t, "RETIRED_MATCH", outcome, "a retained retired parent needs distinct metadata qualification")
	require.NotNil(t, metadata)
	require.Equal(t, parent.UID, metadata.UID)
	require.Equal(t, parent.Name, metadata.Name)
	require.Equal(t, parent.ResourceVersion, metadata.ResourceVersion)
	require.Empty(t, metadata.Spec)
	require.Empty(t, metadata.Body)
	require.Empty(t, metadata.Status)
	require.NoError(t, raw.Query(`DELETE FROM products_by_uid WHERE uid=?`, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	require.NoError(t, raw.Query(`DELETE FROM products_by_identity WHERE namespace=? AND name=?`, parent.Namespace, parent.Name).Exec())
	replacement := uuid.New()
	require.NoError(t, raw.Query(`INSERT INTO products_by_identity(namespace,name,uid,creation_timestamp) VALUES (?,?,?,?)`,
		parent.Namespace, parent.Name, gocql.UUID(replacement), time.Now().UTC().Truncate(time.Millisecond)).Exec())
	proof, outcome, err := scylla.CheckProductVariantProjectionHeadParentForTest(t.Context(), second, removed.Key)
	require.NoError(t, err)
	require.Equal(t, "PARENT_MATCH", outcome)
	require.NotNil(t, proof)
	require.True(t, proof.Retired, "retired correspondence cannot masquerade as a current live parent")
	require.Equal(t, parent.UID, proof.Source.UID, "foreign name ownership cannot replace the retired identity")
	require.NotEqual(t, replacement.String(), proof.Source.UID)
	require.Len(t, proof.MetadataDigest, 64)
	sourceImage := func() string {
		t.Helper()
		var image string
		require.NoError(t, raw.Query(`SELECT JSON name,api_version,kind,resource_version,spec,body,status,
			translation_source_identity,translation_retired,deletion_timestamp,repository_id,finalizers FROM products_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
			gocql.UUID(uuid.MustParse(parent.UID))).Scan(&image))
		return image
	}
	accepted := sourceImage()
	setSource := func(column string, value any) {
		t.Helper()
		require.NoError(t, raw.Query(`UPDATE products_by_key SET `+column+`=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, value, parent.Namespace, parent.CreationTimestamp,
			gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	}
	setReceipt := func(column string, value any) {
		t.Helper()
		require.NoError(t, raw.Query(`UPDATE translation_target_tombstones_by_uid SET `+column+`=?
			WHERE kind='Product' AND uid=?`, value, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	}
	var frozen string
	require.NoError(t, raw.Query(`SELECT translation_source_identity FROM products_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
		gocql.UUID(uuid.MustParse(parent.UID))).Scan(&frozen))
	for _, fault := range []struct {
		name, outcome string
		change, reset func()
	}{
		{"unretired receipt", "PARENT_UNVERIFIED", func() { setReceipt("retired", false) }, func() { setReceipt("retired", true) }},
		{"foreign receipt Namespace", "PARENT_MISSING", func() { setReceipt("namespace", "foreign") }, func() { setReceipt("namespace", parent.Namespace) }},
		{"foreign receipt birth", "PARENT_MISSING", func() { setReceipt("creation_timestamp", parent.CreationTimestamp.Add(time.Second)) }, func() { setReceipt("creation_timestamp", parent.CreationTimestamp) }},
		{"live source", "PARENT_UNVERIFIED", func() { setSource("translation_retired", false) }, func() { setSource("translation_retired", true) }},
		{"foreign incarnation", "PARENT_UNVERIFIED", func() { setSource("translation_source_identity", `{"NamespaceUID":"`+uuid.NewString()+`"}`) }, func() { setSource("translation_source_identity", frozen) }},
		{"changed source version", "PARENT_UNVERIFIED", func() { setSource("resource_version", "8") }, func() { setSource("resource_version", parent.ResourceVersion) }},
		{"active source", "PARENT_UNVERIFIED", func() { setSource("deletion_timestamp", nil) }, func() { setSource("deletion_timestamp", parent.DeletionTimestamp) }},
		{"unfinished finalizers", "PARENT_UNVERIFIED", func() { setSource("finalizers", []string{"test/foreign"}) }, func() { setSource("finalizers", parent.Finalizers) }},
	} {
		t.Run(fault.name, func(t *testing.T) {
			fault.change()
			metadata, outcome, err := scylla.ReadProductVariantProjectionHeadParentForTest(t.Context(), second, removed)
			fault.reset()
			require.NoError(t, err)
			require.Equal(t, fault.outcome, outcome)
			require.Nil(t, metadata)
		})
	}
	for _, fault := range []struct {
		name          string
		change, reset func()
	}{
		{"captured source retirement", func() { setSource("translation_retired", false) }, func() { setSource("translation_retired", true) }},
		{"captured permanent retirement", func() { setReceipt("retired", false) }, func() { setReceipt("retired", true) }},
	} {
		t.Run(fault.name, func(t *testing.T) {
			captured := false
			restore := scylla.RunMutationBeforeForTest(second, "verify-variant-head-parent-owner", func() {
				captured = true
				fault.change()
			})
			proof, outcome, err := scylla.CheckProductVariantProjectionHeadParentForTest(t.Context(), second, removed.Key)
			restore()
			fault.reset()
			require.NoError(t, err)
			require.True(t, captured)
			require.Equal(t, "PARENT_UNVERIFIED", outcome)
			require.Nil(t, proof)
		})
	}
	require.Equal(t, accepted, sourceImage(), "retired qualification must preserve the retained opaque envelope")
	t.Run("removed head count keeps historical parent scope", func(t *testing.T) {
		root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
		worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		read := func(scope string, result any) string {
			t.Helper()
			var encoded string
			require.NoError(t, raw.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&encoded))
			require.NoError(t, json.Unmarshal([]byte(encoded), result))
			return encoded
		}
		write := func(scope, before string, result any) {
			t.Helper()
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			applied, err := raw.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
				WHERE scope=? AND namespace_uid=? IF cursor=?`, string(encoded), scope, root, before).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
			require.True(t, applied)
		}
		require.Eventually(t, func() bool {
			err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
			var control struct{ Phase string }
			read("ProductVariantProjection", &control)
			return control.Phase == "VERIFYING"
		}, 30*time.Second, 100*time.Millisecond)
		require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		var token int64
		require.NoError(t, raw.Query(`SELECT token(namespace_uid,product_uid) FROM product_variant_relation_heads_by_product
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(removed.Key.NamespaceUID)),
			gocql.UUID(uuid.MustParse(parent.UID))).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		countScope := fmt.Sprintf("ProductVariantProjectionClaims/12/%02d", shard)
		step := func() error {
			t.Helper()
			var anchor map[string]any
			before := read("ProductVariantProjectionClaims", &anchor)
			anchor["Family"], anchor["Shard"] = 12, shard
			write("ProductVariantProjectionClaims", before, anchor)
			return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		}
		require.NoError(t, step())
		var lane map[string]any
		read(countScope, &lane)
		claim := lane["Claim"]
		require.NotNil(t, claim)
		var observation struct {
			Outcome  string
			Children *struct {
				Parent          struct{ Retired, SourceAbsent bool }
				Phase           datastore.ProductVariantRelationPhase
				Count, Expected int64
				Shard           int
			}
		}
		wait := func(expected string) {
			t.Helper()
			for range 12 {
				require.NoError(t, step())
				read(countScope+"/verification", &observation)
				if observation.Outcome == expected {
					return
				}
			}
			require.Equal(t, expected, observation.Outcome)
		}
		restart := func() {
			t.Helper()
			before := read(countScope, &lane)
			lane["Claim"] = claim
			write(countScope, before, lane)
			var retry map[string]any
			before = read(countScope+"/verification", &retry)
			if retry["Outcome"] == "CHILDREN_UNVERIFIED" {
				checked, err := time.Parse(time.RFC3339Nano, retry["CheckedAt"].(string))
				require.NoError(t, err)
				next, err := time.Parse(time.RFC3339Nano, retry["NextAttempt"].(string))
				require.NoError(t, err)
				past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
				retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(next.Sub(checked))
				write(countScope+"/verification", before, retry)
			}
		}
		wait("CHILDREN_MATCH")
		require.True(t, observation.Children.Parent.Retired)
		require.Equal(t, datastore.ProductVariantRelationRemoved, observation.Children.Phase)
		require.Zero(t, observation.Children.Count)
		require.Zero(t, observation.Children.Expected)
		require.Equal(t, 64, observation.Children.Shard)
		restart()
		restore := scylla.FailMutationAfterForTest(second, "advance-variant-claim-projection-verification")
		err := step()
		restore()
		require.ErrorContains(t, err, "injected failure")
		worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		wait("CHILDREN_MATCH")
		require.True(t, observation.Children.Parent.Retired, "actor replacement must retain historical scope")
		child := uuid.New()
		birth := time.Now().UTC().Truncate(time.Millisecond)
		namespaceUID := removed.Key.NamespaceUID
		bucket := func(kind, target string) string {
			return scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
				Kind: kind, Namespace: parent.Namespace, NamespaceUID: namespaceUID, Parent: target,
			}, gocql.UUID(child))
		}
		owners := []catalog.OwnerReference{{
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", UID: parent.UID, Name: parent.Name, BlockOwnerDeletion: true,
		}}
		ownerJSON, err := json.Marshal(owners)
		require.NoError(t, err)
		spec, err := json.Marshal(map[string]any{"productRef": map[string]string{"name": parent.Name}})
		require.NoError(t, err)
		require.NoError(t, raw.Query(`INSERT INTO product_variants_by_key
			(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
			translation_source_identity,translation_retired,write_fence,namespace_bucket,global_bucket,parent_name_bucket,parent_uid_bucket,
			spec,body,kind,api_version,owner_references) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			parent.Namespace, gocql.UUID(uuid.MustParse(namespaceUID)), birth, gocql.UUID(child), "removed-parent-child", "1", int64(1),
			parent.Name, `{"NamespaceUID":"`+namespaceUID+`","WriteToken":"frozen"}`, false, uuid.NewString(),
			bucket("metadata", ""), scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(child)),
			bucket("parent-name", parent.Name), bucket("product-uid", parent.UID), string(spec), "accepted child",
			"ProductVariant", "catalog.gitstore.dev/v1beta1", string(ownerJSON)).Exec())
		require.NoError(t, raw.Query(`INSERT INTO product_variants_by_uid(uid,namespace,creation_timestamp) VALUES (?,?,?)`,
			gocql.UUID(child), parent.Namespace, birth).Exec())
		require.NoError(t, raw.Query(`INSERT INTO translation_target_tombstones_by_uid(kind,uid,namespace,creation_timestamp,retired)
			VALUES ('ProductVariant',?,?,?,false)`, gocql.UUID(child), parent.Namespace, birth).Exec())
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, "removed-parent-child", false,
			scylla.ProductVariantClaimOwnerForTest{
				VariantUID: child.String(), CreationTimestamp: birth, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}))
		restart()
		wait("CHILDREN_UNVERIFIED")
		require.Nil(t, observation.Children, "removed head zero cannot hide a live blocking owner")
		owners[0].BlockOwnerDeletion = false
		ownerJSON, err = json.Marshal(owners)
		require.NoError(t, err)
		require.NoError(t, raw.Query(`UPDATE product_variants_by_key SET owner_references=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, string(ownerJSON), parent.Namespace, birth, gocql.UUID(child)).Exec())
		restart()
		wait("CHILDREN_MATCH")
		require.True(t, observation.Children.Parent.Retired)
		require.Zero(t, observation.Children.Count)
		owners[0].BlockOwnerDeletion = true
		ownerJSON, err = json.Marshal(owners)
		require.NoError(t, err)
		require.NoError(t, raw.Query(`UPDATE product_variants_by_key
			SET owner_references=?,translation_retired=true,deletion_timestamp=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, string(ownerJSON), time.Now().UTC().Truncate(time.Millisecond),
			parent.Namespace, birth, gocql.UUID(child)).Exec())
		restart()
		wait("CHILDREN_UNVERIFIED")
		require.NoError(t, raw.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(child)).Exec())
		restart()
		wait("CHILDREN_UNVERIFIED")
		require.NoError(t, raw.Query(`DELETE FROM product_variant_names_by_key
			WHERE namespace=? AND name='removed-parent-child'`, namespaceUID).Exec())
		restart()
		restore = scylla.FailMutationAfterForTest(first, "advance-variant-claim-projection-verification")
		err = step()
		restore()
		require.ErrorContains(t, err, "injected failure")
		worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		wait("CHILDREN_MATCH")
		require.True(t, observation.Children.Parent.Retired)
		require.Zero(t, observation.Children.Count, "a fully proved retired source is not a live blocking owner")
		require.Equal(t, accepted, sourceImage())
		require.NoError(t, raw.Query(`DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		restart()
		wait("CHILDREN_MATCH")
		require.True(t, observation.Children.Parent.Retired)
		require.True(t, observation.Children.Parent.SourceAbsent, "cleaned sources require distinct closed authority")
		require.Zero(t, observation.Children.Count)
	})
}

func TestProductVariantNativeProjectionCleanedRemovedParent(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	parent, head := nativeProductVariantParentRemovalFixture(t, first)
	pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
	require.NoError(t, err)
	applied, err := scylla.CompareProductVariantParentRemovalForTest(t.Context(), second, pending, parent)
	require.NoError(t, err)
	require.True(t, applied)
	removed, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.NotEmpty(t, removed.Intent, "retirement must preserve frozen identity before source cleanup")
	require.Empty(t, removed.OperationID, "retained closed authority is not a pending operation")
	var frozen string
	require.NoError(t, raw.Query(`SELECT translation_source_identity FROM products_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
		gocql.UUID(uuid.MustParse(parent.UID))).Scan(&frozen))
	require.NoError(t, raw.Query(`DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	require.NoError(t, raw.Query(`DELETE FROM products_by_uid WHERE uid=?`, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	require.NoError(t, raw.Query(`DELETE FROM products_by_identity WHERE namespace=? AND name=?`, parent.Namespace, parent.Name).Exec())
	proof, outcome, err := scylla.CheckProductVariantProjectionHeadParentForTest(t.Context(), second, head.Key)
	require.NoError(t, err)
	require.Equal(t, "PARENT_MATCH", outcome, "exact closed removal authority must survive source cleanup")
	require.NotNil(t, proof)
	require.True(t, proof.Retired)
	require.True(t, proof.SourceAbsent)
	require.Equal(t, parent.UID, proof.Source.UID)
	require.Equal(t, parent.Namespace, proof.Source.Namespace)
	require.Equal(t, parent.CreationTimestamp, proof.Source.CreationTimestamp)
	require.Equal(t, parent.Name, proof.Name)
	require.Equal(t, parent.ResourceVersion, proof.ResourceVersion)
	setReceipt := func(column string, value any) {
		t.Helper()
		require.NoError(t, raw.Query(`UPDATE translation_target_tombstones_by_uid SET `+column+`=?
			WHERE kind='Product' AND uid=?`, value, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	}
	setIntent := func(value any) {
		t.Helper()
		require.NoError(t, raw.Query(`UPDATE product_variant_relation_heads_by_product SET intent=?
			WHERE namespace_uid=? AND product_uid=?`, value, gocql.UUID(uuid.MustParse(head.Key.NamespaceUID)),
			gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	}
	for _, fault := range []struct {
		name, outcome string
		change, reset func()
	}{
		{"foreign receipt Namespace", "PARENT_UNVERIFIED", func() { setReceipt("namespace", "foreign") }, func() { setReceipt("namespace", parent.Namespace) }},
		{"foreign receipt birth", "PARENT_UNVERIFIED", func() { setReceipt("creation_timestamp", parent.CreationTimestamp.Add(time.Second)) }, func() { setReceipt("creation_timestamp", parent.CreationTimestamp) }},
		{"live receipt", "PARENT_UNVERIFIED", func() { setReceipt("retired", false) }, func() { setReceipt("retired", true) }},
		{"legacy missing closed evidence", "PARENT_MISSING", func() { setIntent(nil) }, func() { setIntent(string(removed.Intent)) }},
		{"malformed closed evidence", "OWNER_INVALID", func() { setIntent(`{"Version":1}`) }, func() { setIntent(string(removed.Intent)) }},
	} {
		t.Run(fault.name, func(t *testing.T) {
			fault.change()
			proof, outcome, err := scylla.CheckProductVariantProjectionHeadParentForTest(t.Context(), second, head.Key)
			fault.reset()
			require.NoError(t, err)
			require.Equal(t, fault.outcome, outcome)
			require.Nil(t, proof)
		})
	}
	var changed map[string]any
	require.NoError(t, json.Unmarshal(removed.Intent, &changed))
	changed["Removal"].(map[string]any)["Name"] = "foreign"
	changedIntent, err := json.Marshal(changed)
	require.NoError(t, err)
	for _, fault := range []struct {
		name, outcome string
		change, reset func()
	}{
		{"captured receipt", "PARENT_UNVERIFIED", func() { setReceipt("namespace", "foreign") }, func() { setReceipt("namespace", parent.Namespace) }},
		{"captured closed head", "OWNER_CHANGED", func() { setIntent(string(changedIntent)) }, func() { setIntent(string(removed.Intent)) }},
		{"reappearing source", "PARENT_UNVERIFIED", func() {
			require.NoError(t, raw.Query(`INSERT INTO products_by_key
				(namespace,creation_timestamp,uid,name,kind,api_version,resource_version,translation_source_identity,translation_retired,deletion_timestamp)
				VALUES (?,?,?,?,?,?,?,?,true,?)`, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID)),
				parent.Name, "Product", "catalog.gitstore.dev/v1beta1", parent.ResourceVersion, frozen, parent.DeletionTimestamp).Exec())
		}, func() {
			require.NoError(t, raw.Query(`DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		}},
	} {
		t.Run(fault.name, func(t *testing.T) {
			captured := false
			restore := scylla.RunMutationBeforeForTest(second, "verify-variant-head-parent-owner", func() {
				captured = true
				fault.change()
			})
			proof, outcome, err := scylla.CheckProductVariantProjectionHeadParentForTest(t.Context(), second, head.Key)
			restore()
			fault.reset()
			require.NoError(t, err)
			require.True(t, captured)
			require.Equal(t, fault.outcome, outcome)
			require.Nil(t, proof)
		})
	}
	proof, outcome, err = scylla.CheckProductVariantProjectionHeadParentForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, "PARENT_MATCH", outcome)
	require.True(t, proof.SourceAbsent)
	actual, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, removed, actual, "closed qualification must not rewrite retirement authority")
}

func TestProductVariantNativeProjectionHeadInventory(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	ns := &datastore.Namespace{UID: uuid.NewString(), Name: "head-inventory-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), ns))
	namespace := ns.UID
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: ns.Name, Name: "parent", ResourceVersion: "7", Generation: 3,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
	}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	var heads []*datastore.ProductVariantRelationHead
	var pendingBucket string
	for i := range 3 {
		key := datastore.ProductVariantRelationKey{NamespaceUID: namespace, ProductUID: uuid.NewString()}
		if i == 0 {
			key.ProductUID = parent.UID
		}
		if i == 2 {
			for scylla.PendingProductVariantRelationShardForTest(key) != scylla.PendingProductVariantRelationShardForTest(heads[1].Key) {
				key.ProductUID = uuid.NewString()
			}
		}
		stable := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
		require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, stable))
		if i == 0 {
			heads = append(heads, stable)
			continue
		}
		pending := *stable
		require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, stable.Epoch, datastore.ProductVariantRelationIntent{
			ParentResourceVersion: "7",
			Mutation: datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
				Identity:                datastore.ProductVariantIdentity{Namespace: "unpublished", Name: "variant", UID: uuid.NewString()},
				ExpectedResourceVersion: "1", NextResourceVersion: "2", ParentUID: key.ProductUID, ParentEpoch: 2,
				CandidateDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
		}))
		require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, stable, &pending))
		heads = append(heads, &pending)
		pendingBucket = fmt.Sprintf("pv-relation-pending-v1/%02d", scylla.PendingProductVariantRelationShardForTest(key))
	}
	snapshot := func(head *datastore.ProductVariantRelationHead) string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT JSON * FROM product_variant_relation_heads_by_product
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(head.Key.ProductUID))).Scan(&raw))
		return raw
	}
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjectionClaims"
	type key struct{ NamespaceUID, ProductUID, Value, Bucket string }
	type checkpoint struct {
		Version                        int
		Keyspace, Generation, Coverage string
		Family, Shard                  int
		Cursor                         []byte
		Claim                          *key
		Exhausted                      bool
		LastScan                       time.Time
	}
	read := func(scope string, result any) string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), result))
		return raw
	}
	replace := func(scope, before string, after any) {
		t.Helper()
		raw, err := json.Marshal(after)
		require.NoError(t, err)
		applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=? IF cursor=?`, string(raw), scope, root, before).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
	}
	run := func() {
		t.Helper()
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
	}
	var control struct{ Phase string }
	require.Eventually(t, func() bool {
		run()
		read("ProductVariantProjection", &control)
		return control.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	run()
	images := make(map[string]string)
	ranges := make(map[int][]string)
	for _, head := range heads {
		images[head.Key.ProductUID] = snapshot(head)
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid) FROM product_variant_relation_heads_by_product
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(head.Key.ProductUID))).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		ranges[shard] = append(ranges[shard], head.Key.ProductUID)
	}
	t.Run("head parent correspondence is separately qualified", func(t *testing.T) {
		parentImage := func() string {
			t.Helper()
			var raw string
			require.NoError(t, session.Query(`SELECT JSON name,api_version,kind,resource_version,spec,body,status,
				translation_source_identity,translation_retired,deletion_timestamp,repository_id FROM products_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Scan(&raw))
			return raw
		}
		accepted := parentImage()
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid) FROM product_variant_relation_heads_by_product
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(parent.UID))).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		laneScope := fmt.Sprintf("%s/11/%02d", scope, shard)
		worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		defer func() {
			worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		}()
		step := func() error {
			t.Helper()
			var anchor checkpoint
			before := read(scope, &anchor)
			anchor.Family, anchor.Shard = 11, shard
			replace(scope, before, anchor)
			return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		}
		require.NoError(t, step())
		var lane checkpoint
		read(laneScope, &lane)
		require.NotNil(t, lane.Claim)
		if lane.Claim.ProductUID != parent.UID {
			before := read(laneScope, &lane)
			lane.Claim = &key{NamespaceUID: namespace, ProductUID: parent.UID}
			replace(laneScope, before, lane)
		}
		require.NoError(t, step())
		type observation struct {
			Outcome, OwnerDigest string
			Parent               *struct {
				Source struct {
					Namespace         string
					CreationTimestamp time.Time
					UID               string
				}
				Name, ResourceVersion, MetadataDigest string
			}
		}
		var observed observation
		read(laneScope+"/verification", &observed)
		require.Equal(t, "PARENT_MATCH", observed.Outcome)
		require.NotNil(t, observed.Parent)
		require.Equal(t, parent.UID, observed.Parent.Source.UID)
		require.Equal(t, parent.Namespace, observed.Parent.Source.Namespace)
		require.Equal(t, parent.CreationTimestamp, observed.Parent.Source.CreationTimestamp)
		require.Equal(t, parent.Name, observed.Parent.Name)
		require.Equal(t, "7", observed.Parent.ResourceVersion)
		require.Len(t, observed.Parent.MetadataDigest, 64)
		rewind := func() {
			t.Helper()
			var current checkpoint
			before := read(laneScope, &current)
			current.Claim = lane.Claim
			replace(laneScope, before, current)
		}
		due := func() {
			t.Helper()
			var retry map[string]any
			before := read(laneScope+"/verification", &retry)
			checked, err := time.Parse(time.RFC3339Nano, retry["CheckedAt"].(string))
			require.NoError(t, err)
			next, err := time.Parse(time.RFC3339Nano, retry["NextAttempt"].(string))
			require.NoError(t, err)
			past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
			retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(next.Sub(checked))
			replace(laneScope+"/verification", before, retry)
		}
		rewind()
		restore := scylla.FailMutationAfterForTest(second, "advance-variant-claim-projection-verification")
		err := step()
		restore()
		require.ErrorContains(t, err, "injected failure")
		worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=?
			WHERE namespace=? AND name=?`, gocql.UUID(uuid.New()), parent.Namespace, parent.Name).Exec())
		err = step()
		require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=?
			WHERE namespace=? AND name=?`, gocql.UUID(uuid.MustParse(parent.UID)), parent.Namespace, parent.Name).Exec())
		require.NoError(t, err)
		read(laneScope+"/verification", &observed)
		require.Equal(t, "PARENT_UNVERIFIED", observed.Outcome)
		require.Nil(t, observed.Parent)
		due()
		require.NoError(t, step())
		read(laneScope+"/verification", &observed)
		require.Equal(t, "PARENT_MATCH", observed.Outcome, "restored parent proof must requalify before testing another race")
		for _, fault := range []struct {
			name, outcome, stage string
			write                func(bool)
		}{
			{"captured parent version", "PARENT_UNVERIFIED", "verify-variant-head-parent-owner", func(corrupt bool) {
				version := "7"
				if corrupt {
					version = "8"
				}
				require.NoError(t, session.Query(`UPDATE products_by_key SET resource_version=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					version, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			}},
			{"captured parent metadata", "PARENT_UNVERIFIED", "verify-variant-head-parent-owner", func(corrupt bool) {
				var repository any
				if corrupt {
					repository = gocql.UUID(uuid.New())
				}
				require.NoError(t, session.Query(`UPDATE products_by_key SET repository_id=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					repository, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			}},
			{"captured name owner", "PARENT_UNVERIFIED", "verify-variant-head-parent-owner", func(corrupt bool) {
				owner := gocql.UUID(uuid.MustParse(parent.UID))
				if corrupt {
					owner = gocql.UUID(uuid.New())
				}
				require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=?
					WHERE namespace=? AND name=?`, owner, parent.Namespace, parent.Name).Exec())
			}},
			{"captured head", "OWNER_CHANGED", "verify-variant-head-parent-owner", func(corrupt bool) {
				var coverage any
				if corrupt {
					coverage = uuid.NewString()
				}
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET coverage_epoch=?
					WHERE namespace_uid=? AND product_uid=?`, coverage, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			}},
			{"late captured head", "OWNER_CHANGED", "verify-variant-head-parent-current", func(corrupt bool) {
				epoch := int64(1)
				if corrupt {
					epoch++
				}
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET epoch=?
					WHERE namespace_uid=? AND product_uid=?`, epoch, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			}},
			{"late future head intent", "OWNER_CHANGED", "verify-variant-head-parent-current", func(corrupt bool) {
				var intent any
				if corrupt {
					intent = `{"version":99,"future":true}`
				}
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET intent=?
					WHERE namespace_uid=? AND product_uid=?`, intent, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			}},
		} {
			t.Run(fault.name, func(t *testing.T) {
				rewind()
				captured := false
				restore := scylla.RunMutationBeforeForTest(first, fault.stage, func() {
					captured = true
					fault.write(true)
				})
				err := step()
				restore()
				fault.write(false)
				require.NoError(t, err)
				require.True(t, captured, "the race must occur after initial parent qualification")
				read(laneScope+"/verification", &observed)
				require.Equal(t, fault.outcome, observed.Outcome)
				require.Nil(t, observed.Parent)
				require.Empty(t, observed.OwnerDigest)
				var held checkpoint
				read(laneScope, &held)
				require.NotNil(t, held.Claim, "a changed head cannot consume its parent candidate")
				due()
				require.NoError(t, step())
				read(laneScope+"/verification", &observed)
				require.Equal(t, "PARENT_MATCH", observed.Outcome)
			})
		}
		rewind()
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET phase='TERMINATING'
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		require.NoError(t, step())
		read(laneScope+"/verification", &observed)
		require.Equal(t, "PARENT_UNVERIFIED", observed.Outcome, "a terminating head cannot certify a live parent")
		require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			parent.CreationTimestamp.Add(time.Second), parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		due()
		require.NoError(t, step())
		read(laneScope+"/verification", &observed)
		require.Equal(t, "PARENT_MATCH", observed.Outcome, "matching terminating metadata is correspondence, not deletion permission")
		require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET phase='STABLE'
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		require.Equal(t, accepted, parentImage(), "parent correspondence cannot rewrite the accepted Product envelope")
	})
	t.Run("bound name contributors require matching child head evidence", func(t *testing.T) {
		child := uuid.New()
		birth := time.Now().UTC().Truncate(time.Millisecond)
		fence := uuid.NewString()
		metadata := datastore.ProductVariantCursorScope{Kind: "metadata", Namespace: ns.Name, NamespaceUID: ns.UID}
		namespaceBucket := scylla.VariantDiscoveryBucketForTest(metadata, gocql.UUID(child))
		globalBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(child))
		metadata.Kind, metadata.Parent = "parent-name", parent.Name
		parentNameBucket := scylla.VariantDiscoveryBucketForTest(metadata, gocql.UUID(child))
		metadata.Kind, metadata.Parent = "product-uid", parent.UID
		parentUIDBucket := scylla.VariantDiscoveryBucketForTest(metadata, gocql.UUID(child))
		owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","uid":"` + parent.UID + `","name":"parent","blockOwnerDeletion":true}]`
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
			(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
			translation_source_identity,translation_retired,write_fence,namespace_bucket,global_bucket,parent_name_bucket,parent_uid_bucket,
			spec,body,kind,api_version,owner_references) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ns.Name, gocql.UUID(uuid.MustParse(ns.UID)), birth, gocql.UUID(child), "bound-child", "7", int64(3), parent.Name,
			`{"NamespaceUID":"`+ns.UID+`","WriteToken":"frozen"}`, false, fence,
			namespaceBucket, globalBucket, parentNameBucket, parentUIDBucket, `{"productRef":{"name":"parent"}}`,
			"accepted child", "ProductVariant", "catalog.gitstore.dev/v1beta1", owners).Exec())
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp)
			VALUES (?,?,?)`, gocql.UUID(child), ns.Name, birth).Exec())
		require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
			(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`,
			gocql.UUID(child), ns.Name, birth).Exec())
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, ns.UID, "bound-child", false,
			scylla.ProductVariantClaimOwnerForTest{
				VariantUID: child.String(), CreationTimestamp: birth, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}))
		defer func() {
			require.NoError(t, session.Query(`DELETE FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				ns.Name, birth, gocql.UUID(child)).Exec())
			require.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(child)).Exec())
			require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name='bound-child'`, ns.UID).Exec())
			require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(child)).Exec())
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET blocking_count=0,coverage_epoch=null
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		}()
		sourceImage := func() string {
			t.Helper()
			var raw string
			require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, ns.Name, birth, gocql.UUID(child)).Scan(&raw))
			return raw
		}
		accepted := sourceImage()
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace,name) FROM product_variant_names_by_key
			WHERE namespace=? AND name='bound-child'`, ns.UID).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		laneScope := fmt.Sprintf("%s/8/%02d", scope, shard)
		step := func() {
			t.Helper()
			var anchor checkpoint
			before := read(scope, &anchor)
			anchor.Family, anchor.Shard = 8, shard
			replace(scope, before, anchor)
			require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		}
		step()
		var lane checkpoint
		read(laneScope, &lane)
		require.NotNil(t, lane.Claim)
		require.Equal(t, "bound-child", lane.Claim.Value)
		step()
		var observation struct {
			Outcome     string
			Contributor *struct {
				Bound bool
				Child *struct {
					Key           datastore.ProductVariantRelationKey
					Epoch         uint64
					Blocking      bool
					BlockingCount int64
					HeadDigest    string
				}
			}
		}
		read(laneScope+"/verification", &observation)
		require.Equal(t, "CHILD_UNVERIFIED", observation.Outcome, "a blocking source cannot qualify against a zero-count head")
		require.Nil(t, observation.Contributor)
		due := func() {
			t.Helper()
			var retry map[string]any
			before := read(laneScope+"/verification", &retry)
			checked, err := time.Parse(time.RFC3339Nano, retry["CheckedAt"].(string))
			require.NoError(t, err)
			next, err := time.Parse(time.RFC3339Nano, retry["NextAttempt"].(string))
			require.NoError(t, err)
			past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
			retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(next.Sub(checked))
			replace(laneScope+"/verification", before, retry)
		}
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET blocking_count=1
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		due()
		step()
		read(laneScope+"/verification", &observation)
		require.Equal(t, "CONTRIBUTOR_MATCH", observation.Outcome)
		require.NotNil(t, observation.Contributor)
		require.True(t, observation.Contributor.Bound)
		require.NotNil(t, observation.Contributor.Child)
		require.Equal(t, heads[0].Key, observation.Contributor.Child.Key)
		require.Equal(t, uint64(1), observation.Contributor.Child.Epoch)
		require.True(t, observation.Contributor.Child.Blocking)
		require.Equal(t, int64(1), observation.Contributor.Child.BlockingCount)
		require.Len(t, observation.Contributor.Child.HeadDigest, 64)
		rewind := func() {
			t.Helper()
			var current checkpoint
			before := read(laneScope, &current)
			current.Claim = lane.Claim
			replace(laneScope, before, current)
		}
		headCoverage := func(value any) {
			t.Helper()
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET coverage_epoch=?
				WHERE namespace_uid=? AND product_uid=?`, value,
				gocql.UUID(uuid.MustParse(ns.UID)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		}
		parentVersion := func(value string) {
			t.Helper()
			require.NoError(t, session.Query(`UPDATE products_by_key SET resource_version=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, value,
				parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		}
		childVersion := func(value string) {
			t.Helper()
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, value, ns.Name, birth, gocql.UUID(child)).Exec())
		}
		for _, fault := range []struct {
			name, outcome string
			change, reset func()
		}{
			{"captured head", "CHILD_UNVERIFIED", func() { headCoverage(uuid.NewString()) }, func() { headCoverage(nil) }},
			{"captured parent", "CHILD_UNVERIFIED", func() { parentVersion("8") }, func() { parentVersion("7") }},
			{"final source", "SOURCE_UNVERIFIED", func() { childVersion("8") }, func() { childVersion("7") }},
		} {
			t.Run(fault.name, func(t *testing.T) {
				rewind()
				captured := false
				restore := scylla.RunMutationBeforeForTest(second, "verify-variant-contributor-owner", func() {
					captured = true
					fault.change()
				})
				step()
				restore()
				fault.reset()
				require.True(t, captured)
				read(laneScope+"/verification", &observation)
				require.Equal(t, fault.outcome, observation.Outcome)
				require.Nil(t, observation.Contributor)
				due()
				step()
				read(laneScope+"/verification", &observation)
				require.Equal(t, "CONTRIBUTOR_MATCH", observation.Outcome, "retry must requalify restored authority")
			})
		}
		t.Run("head count requires complete bounded child correspondence", func(t *testing.T) {
			var token int64
			require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid) FROM product_variant_relation_heads_by_product
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)),
				gocql.UUID(uuid.MustParse(parent.UID))).Scan(&token))
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			countScope := fmt.Sprintf("%s/12/%02d", scope, shard)
			step := func() error {
				t.Helper()
				var anchor checkpoint
				before := read(scope, &anchor)
				anchor.Family, anchor.Shard = 12, shard
				replace(scope, before, anchor)
				return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			}
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET blocking_count=2
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)),
				gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			require.NoError(t, step())
			var countLane checkpoint
			before := read(countScope, &countLane)
			countLane.Claim = &key{NamespaceUID: ns.UID, ProductUID: parent.UID}
			replace(countScope, before, countLane)
			var observation struct {
				Outcome  string
				Children *struct {
					Count, Expected int64
					Shard           int
					Pending         *struct{ UID string }
				}
			}
			for range 8 {
				require.NoError(t, step())
				var raw string
				err := session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, countScope+"/verification", root).Scan(&raw)
				if err != nil {
					require.ErrorIs(t, err, gocql.ErrNotFound)
					continue
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &observation))
				if observation.Outcome == "CHILDREN_UNVERIFIED" {
					break
				}
			}
			require.Equal(t, "CHILDREN_UNVERIFIED", observation.Outcome, "one child cannot certify a two-blocker head")
			require.Nil(t, observation.Children)
			waitPending := func() {
				t.Helper()
				for range 8 {
					require.NoError(t, step())
					read(countScope+"/verification", &observation)
					if observation.Children != nil && observation.Children.Pending != nil {
						return
					}
				}
				t.Fatal("count traversal did not persist its thin source")
			}
			waitOutcome := func(expected string) {
				t.Helper()
				for range 12 {
					require.NoError(t, step())
					read(countScope+"/verification", &observation)
					if observation.Outcome == expected {
						return
					}
				}
				require.Equal(t, expected, observation.Outcome)
			}
			due := func() {
				t.Helper()
				var retry map[string]any
				before := read(countScope+"/verification", &retry)
				checked, err := time.Parse(time.RFC3339Nano, retry["CheckedAt"].(string))
				require.NoError(t, err)
				next, err := time.Parse(time.RFC3339Nano, retry["NextAttempt"].(string))
				require.NoError(t, err)
				past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
				retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(next.Sub(checked))
				replace(countScope+"/verification", before, retry)
			}
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET blocking_count=1
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)),
				gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			due()
			require.NoError(t, step())
			waitPending()
			require.Equal(t, "COUNTING", observation.Outcome)
			require.NotNil(t, observation.Children)
			require.NotNil(t, observation.Children.Pending, "thin source discovery must be durable before qualification")
			require.Equal(t, child.String(), observation.Children.Pending.UID)
			require.Zero(t, observation.Children.Count)
			restore := scylla.FailMutationAfterForTest(second, "advance-variant-claim-projection-verification")
			err := step()
			restore()
			require.ErrorContains(t, err, "injected failure")
			read(countScope+"/verification", &observation)
			require.Equal(t, int64(1), observation.Children.Count)
			require.Nil(t, observation.Children.Pending)
			worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			defer func() {
				worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			}()
			waitOutcome("CHILDREN_MATCH")
			require.Equal(t, "CHILDREN_MATCH", observation.Outcome)
			require.Equal(t, int64(1), observation.Children.Count, "a lost fold acknowledgement cannot double-count a child")
			require.Equal(t, int64(1), observation.Children.Expected)
			require.Equal(t, 64, observation.Children.Shard)
			rewind := func() {
				t.Helper()
				var current checkpoint
				before := read(countScope, &current)
				current.Claim = countLane.Claim
				replace(countScope, before, current)
			}
			rewind()
			require.NoError(t, step())
			waitPending()
			require.NoError(t, step())
			for range 8 {
				restore = scylla.FailMutationAfterForTest(first, "advance-variant-claim-projection-verification")
				err = step()
				restore()
				require.ErrorContains(t, err, "injected failure")
				read(countScope+"/verification", &observation)
				if observation.Outcome == "CHILDREN_MATCH" {
					break
				}
			}
			require.Equal(t, "CHILDREN_MATCH", observation.Outcome)
			foreignOwner := uuid.New()
			require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?,claim_bucket=?
				WHERE namespace=? AND name='bound-child'`, gocql.UUID(foreignOwner),
				scylla.ProductVariantClaimBucketForTest(foreignOwner), ns.UID).Exec())
			worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			waitOutcome("CHILDREN_UNVERIFIED")
			require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?,claim_bucket=?
				WHERE namespace=? AND name='bound-child'`, gocql.UUID(child),
				scylla.ProductVariantClaimBucketForTest(child), ns.UID).Exec())
			read(countScope+"/verification", &observation)
			require.Equal(t, "CHILDREN_UNVERIFIED", observation.Outcome, "an interrupted match must requalify current source claims")
			due()
			waitOutcome("CHILDREN_MATCH")
			require.Equal(t, "CHILDREN_MATCH", observation.Outcome)
			rewind()
			require.NoError(t, step())
			waitPending()
			restore = scylla.RunMutationBeforeForTest(second, "verify-variant-head-children-source", func() {
				headCoverage(uuid.NewString())
			})
			require.NoError(t, step())
			restore()
			headCoverage(nil)
			read(countScope+"/verification", &observation)
			require.Equal(t, "CHILDREN_UNVERIFIED", observation.Outcome, "a captured head change invalidates the fold")
			require.Nil(t, observation.Children)
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET blocking_count=0
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)),
				gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			due()
			waitOutcome("CHILDREN_UNVERIFIED")
			require.Equal(t, "CHILDREN_UNVERIFIED", observation.Outcome, "a zero-count head cannot hide its live blocking child")
			var nonblocking []catalog.OwnerReference
			require.NoError(t, json.Unmarshal([]byte(owners), &nonblocking))
			nonblocking[0].BlockOwnerDeletion = false
			rawOwners, err := json.Marshal(nonblocking)
			require.NoError(t, err)
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, string(rawOwners), ns.Name, birth, gocql.UUID(child)).Exec())
			due()
			waitOutcome("CHILDREN_MATCH")
			require.Zero(t, observation.Children.Count)
			require.Zero(t, observation.Children.Expected)
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, owners, ns.Name, birth, gocql.UUID(child)).Exec())
			childScope := datastore.ProductVariantCursorScope{
				Kind: "product-uid", Namespace: ns.Name, NamespaceUID: ns.UID, Parent: parent.UID,
			}
			sibling := uuid.New()
			for scylla.VariantDiscoveryBucketForTest(childScope, gocql.UUID(sibling)) != parentUIDBucket {
				sibling = uuid.New()
			}
			var siblingRow map[string]any
			require.NoError(t, json.Unmarshal([]byte(accepted), &siblingRow))
			siblingRow["uid"], siblingRow["name"], siblingRow["write_fence"] = sibling.String(), "bound-sibling", uuid.NewString()
			metadata := datastore.ProductVariantCursorScope{Kind: "metadata", Namespace: ns.Name, NamespaceUID: ns.UID}
			siblingRow["namespace_bucket"] = scylla.VariantDiscoveryBucketForTest(metadata, gocql.UUID(sibling))
			siblingRow["global_bucket"] = scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(sibling))
			metadata.Kind, metadata.Parent = "parent-name", parent.Name
			siblingRow["parent_name_bucket"] = scylla.VariantDiscoveryBucketForTest(metadata, gocql.UUID(sibling))
			siblingRow["parent_uid_bucket"] = parentUIDBucket
			rawSibling, err := json.Marshal(siblingRow)
			require.NoError(t, err)
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key JSON ?`, string(rawSibling)).Exec())
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp)
				VALUES (?,?,?)`, gocql.UUID(sibling), ns.Name, birth).Exec())
			require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
				(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`,
				gocql.UUID(sibling), ns.Name, birth).Exec())
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, ns.UID, "bound-sibling", false,
				scylla.ProductVariantClaimOwnerForTest{
					VariantUID: sibling.String(), CreationTimestamp: birth, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
				}))
			defer func() {
				require.NoError(t, session.Query(`DELETE FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					ns.Name, birth, gocql.UUID(sibling)).Exec())
				require.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(sibling)).Exec())
				require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name='bound-sibling'`, ns.UID).Exec())
				require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(sibling)).Exec())
			}()
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET blocking_count=2
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)),
				gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			rewind()
			waitOutcome("CHILDREN_MATCH")
			require.Equal(t, int64(2), observation.Children.Count, "same-bucket equal-birth children require exact keyset continuation")
			require.Equal(t, int64(2), observation.Children.Expected)
			require.Equal(t, accepted, sourceImage())
		})
		var nonblocking []catalog.OwnerReference
		require.NoError(t, json.Unmarshal([]byte(owners), &nonblocking))
		nonblocking[0].BlockOwnerDeletion = false
		rawOwners, err := json.Marshal(nonblocking)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, string(rawOwners), ns.Name, birth, gocql.UUID(child)).Exec())
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET blocking_count=0
			WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(ns.UID)), gocql.UUID(uuid.MustParse(parent.UID))).Exec())
		rewind()
		step()
		read(laneScope+"/verification", &observation)
		require.Equal(t, "CONTRIBUTOR_MATCH", observation.Outcome)
		require.NotNil(t, observation.Contributor)
		require.True(t, observation.Contributor.Bound)
		require.NotNil(t, observation.Contributor.Child)
		require.False(t, observation.Contributor.Child.Blocking)
		require.Zero(t, observation.Contributor.Child.BlockingCount)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, owners, ns.Name, birth, gocql.UUID(child)).Exec())
		require.Equal(t, accepted, sourceImage(), "child correspondence cannot rewrite accepted Variant authority")
	})
	for _, family := range []int{6, 7} {
		var shard int
		expected := []string{heads[1].Key.ProductUID, heads[2].Key.ProductUID}
		if family == 6 {
			for candidate, entries := range ranges {
				for _, uid := range entries {
					if uid == heads[0].Key.ProductUID {
						shard, expected = candidate, entries
					}
				}
			}
		} else {
			var token int64
			require.NoError(t, session.Query(`SELECT token(pending_bucket) FROM product_variant_relation_heads_by_pending
				WHERE pending_bucket=? LIMIT 1`, pendingBucket).Scan(&token))
			shard = int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		}
		laneScope := fmt.Sprintf("%s/%d/%02d", scope, family, shard)
		step := func() error {
			t.Helper()
			var anchor checkpoint
			before := read(scope, &anchor)
			anchor.Family, anchor.Shard = family, shard
			replace(scope, before, anchor)
			return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		}
		turn := func() {
			t.Helper()
			err := step()
			require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		}
		var seen []string
		for index := range expected {
			turn()
			var lane checkpoint
			read(laneScope, &lane)
			require.NotNil(t, lane.Claim, "head discovery must persist its thin key before reading intent authority")
			require.Equal(t, namespace, lane.Claim.NamespaceUID)
			require.Empty(t, lane.Claim.Value, "heads cannot borrow a name, SKU or canonical hash key")
			if lane.Claim.ProductUID == heads[0].Key.ProductUID {
				require.Empty(t, lane.Claim.Bucket, "quiescent heads have no pending-view route")
			} else {
				require.Equal(t, pendingBucket, lane.Claim.Bucket)
			}
			seen = append(seen, lane.Claim.ProductUID)
			if family == 6 && index == 0 {
				restore := scylla.FailMutationAfterForTest(second, "advance-variant-claim-projection-verification")
				err := step()
				restore()
				require.ErrorContains(t, err, "injected failure")
				var matched struct{ Outcome, OwnerDigest string }
				read(laneScope+"/verification", &matched)
				require.Equal(t, "ENTRY_MATCH", matched.Outcome)
				worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET coverage_epoch=?
					WHERE namespace_uid=? AND product_uid=?`, uuid.NewString(),
					gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(lane.Claim.ProductUID))).Exec())
				restore = scylla.RunMutationBeforeForTest(first, "verify-variant-claim-projection-owner", func() {
					require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET resource_version='8'
						WHERE namespace_uid=? AND product_uid=?`,
						gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(lane.Claim.ProductUID))).Exec())
				})
				turn()
				restore()
				var retry map[string]any
				before := read(laneScope+"/verification", &retry)
				require.Equal(t, "OWNER_CHANGED", retry["Outcome"])
				var retained checkpoint
				read(laneScope, &retained)
				require.NotNil(t, retained.Claim, "a changed head cannot consume discovered work")
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET resource_version='7'
					WHERE namespace_uid=? AND product_uid=?`,
					gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(lane.Claim.ProductUID))).Exec())
				past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
				retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(time.Second)
				replace(laneScope+"/verification", before, retry)
				turn()
				var current struct{ Outcome, OwnerDigest string }
				read(laneScope+"/verification", &current)
				require.NotEqual(t, matched.OwnerDigest, current.OwnerDigest, "replacement actors fingerprint current nullable coverage, not saved matches")
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET coverage_epoch=null
					WHERE namespace_uid=? AND product_uid=?`,
					gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(lane.Claim.ProductUID))).Exec())
			} else {
				turn()
			}
			var observation struct{ Outcome, OwnerDigest string }
			read(laneScope+"/verification", &observation)
			require.Equal(t, "ENTRY_MATCH", observation.Outcome)
			require.Len(t, observation.OwnerDigest, 64)
			read(laneScope, &lane)
			require.Nil(t, lane.Claim)
		}
		require.ElementsMatch(t, expected, seen, "opaque continuation preserves every same-range or same-bucket head")
	}
	t.Run("retained head discovery is repaired without changing authority", func(t *testing.T) {
		for _, head := range []*datastore.ProductVariantRelationHead{heads[1], heads[0]} {
			var token int64
			values := []any{gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(head.Key.ProductUID))}
			require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid)
				FROM product_variant_relation_heads_by_product WHERE namespace_uid=? AND product_uid=?`, values...).Scan(&token))
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			laneScope := fmt.Sprintf("%s/6/%02d", scope, shard)
			turn := func() error {
				var anchor checkpoint
				before := read(scope, &anchor)
				anchor.Family, anchor.Shard = 6, shard
				replace(scope, before, anchor)
				return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			}
			reset := func() {
				var anchor checkpoint
				read(scope, &anchor)
				anchor.Family, anchor.Shard, anchor.Cursor = 6, shard, nil
				anchor.Claim = &key{NamespaceUID: namespace, ProductUID: head.Key.ProductUID}
				anchor.Exhausted, anchor.LastScan = true, time.Time{}
				raw, err := json.Marshal(anchor)
				require.NoError(t, err)
				require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
					(scope,namespace_uid,cursor) VALUES (?,?,?)`, laneScope, root, string(raw)).Exec())
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Exec())
			}
			expire := func() {
				var result map[string]any
				before := read(laneScope+"/verification", &result)
				checked, err := time.Parse(time.RFC3339Nano, result["CheckedAt"].(string))
				require.NoError(t, err)
				next, err := time.Parse(time.RFC3339Nano, result["NextAttempt"].(string))
				require.NoError(t, err)
				past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
				result["CheckedAt"], result["NextAttempt"] = past, past.Add(next.Sub(checked))
				replace(laneScope+"/verification", before, result)
			}
			writeHead := func(column string, value any) {
				require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variant_relation_heads_by_product SET %s=?
					WHERE namespace_uid=? AND product_uid=?`, column), append([]any{value}, values...)...).Exec())
			}
			for _, bucket := range []any{nil, "unexpected-retained-route"} {
				if head.Phase == datastore.ProductVariantRelationStable && bucket == nil {
					continue
				}
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket=?
					WHERE namespace_uid=? AND product_uid=?`, append([]any{bucket}, values...)...).Exec())
				reset()
				require.NoError(t, turn())
				var result map[string]any
				read(laneScope+"/verification", &result)
				require.Equal(t, "OWNER_CHANGED", result["Outcome"], "route repair requires a fresh head/view interval")
				var pending checkpoint
				read(laneScope, &pending)
				require.NotNil(t, pending.Claim)
				require.Equal(t, images[head.Key.ProductUID], snapshot(head), "derived repair preserves the complete head authority")
				expire()
				worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, turn())
				read(laneScope+"/verification", &result)
				require.Equal(t, "ENTRY_MATCH", result["Outcome"])
				read(laneScope, &pending)
				require.Nil(t, pending.Claim)
			}
			if head.Phase != datastore.ProductVariantRelationStable {
				continue
			}
			for _, fault := range []struct {
				column       string
				value, valid any
			}{
				{"epoch", int64(head.Epoch + 1), int64(head.Epoch)},
				{"phase", "TERMINATING", string(head.Phase)},
				{"blocking_count", int64(1), int64(0)},
				{"operation_id", "", nil},
				{"intent", "", nil},
				{"resource_version", "8", head.ResourceVersion},
				{"coverage_epoch", "", nil},
				{"coverage_phase", "", nil},
				{"pending_bucket", "changed-route", "unexpected-retained-route"},
			} {
				t.Run("late "+fault.column, func(t *testing.T) {
					worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					writeHead("pending_bucket", "unexpected-retained-route")
					reset()
					var changed string
					restore := scylla.RunMutationBeforeForTest(first, "refresh-variant-head-discovery", func() {
						writeHead(fault.column, fault.value)
						changed = snapshot(head)
					})
					err := turn()
					restore()
					require.NoError(t, err)
					require.NotEmpty(t, changed)
					require.Equal(t, changed, snapshot(head), "repair must compare raw nullable head cells, not normalized values")
					var pending checkpoint
					read(laneScope, &pending)
					require.NotNil(t, pending.Claim)
					writeHead(fault.column, fault.valid)
					writeHead("pending_bucket", nil)
				})
			}
			for _, after := range []bool{false, true} {
				t.Run(fmt.Sprintf("interruption after=%t", after), func(t *testing.T) {
					worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					writeHead("pending_bucket", "unexpected-retained-route")
					reset()
					restore := scylla.FailMutationBeforeForTest(first, "refresh-variant-head-discovery")
					if after {
						restore()
						restore = scylla.FailMutationAfterForTest(first, "refresh-variant-head-discovery")
					}
					err := turn()
					restore()
					require.ErrorContains(t, err, "injected failure")
					var pending checkpoint
					read(laneScope, &pending)
					require.NotNil(t, pending.Claim)
					expire()
					worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					require.NoError(t, turn())
					if !after {
						expire()
						require.NoError(t, turn())
					}
					var result struct{ Outcome string }
					read(laneScope+"/verification", &result)
					require.Equal(t, "ENTRY_MATCH", result.Outcome)
					require.Equal(t, images[head.Key.ProductUID], snapshot(head))
					read(laneScope, &pending)
					require.Nil(t, pending.Claim)
				})
			}
			t.Run("late generation", func(t *testing.T) {
				worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				writeHead("pending_bucket", "unexpected-retained-route")
				reset()
				var control map[string]any
				original := read("ProductVariantProjection", &control)
				restore := scylla.RunMutationBeforeForTest(first, "refresh-variant-head-discovery", func() {
					control["Generation"] = uuid.NewString()
					replace("ProductVariantProjection", original, control)
				})
				err := turn()
				restore()
				require.ErrorIs(t, err, datastore.ErrConflict)
				var bucket string
				require.NoError(t, session.Query(`SELECT pending_bucket FROM product_variant_relation_heads_by_product
					WHERE namespace_uid=? AND product_uid=?`, values...).Scan(&bucket))
				require.Equal(t, "unexpected-retained-route", bucket)
				current := read("ProductVariantProjection", &control)
				require.NoError(t, json.Unmarshal([]byte(original), &control))
				replace("ProductVariantProjection", current, control)
				writeHead("pending_bucket", nil)
			})
			t.Run("future head remains held", func(t *testing.T) {
				writeHead("pending_bucket", "unexpected-retained-route")
				writeHead("phase", "FUTURE")
				unknown := snapshot(head)
				reset()
				require.NoError(t, turn())
				var result struct{ Outcome string }
				read(laneScope+"/verification", &result)
				require.Equal(t, "OWNER_INVALID", result.Outcome)
				require.Equal(t, unknown, snapshot(head))
				writeHead("phase", string(head.Phase))
				writeHead("pending_bucket", nil)
			})
		}
	})
	t.Run("projected epoch and operation must match captured authority", func(t *testing.T) {
		var token int64
		require.NoError(t, session.Query(`SELECT token(pending_bucket) FROM product_variant_relation_heads_by_pending
			WHERE pending_bucket=? LIMIT 1`, pendingBucket).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		laneScope := fmt.Sprintf("%s/7/%02d", scope, shard)
		var lane checkpoint
		before := read(laneScope, &lane)
		lane.Claim = &key{NamespaceUID: namespace, ProductUID: heads[1].Key.ProductUID, Bucket: pendingBucket}
		replace(laneScope, before, lane)
		turn := func() {
			t.Helper()
			var anchor checkpoint
			before := read(scope, &anchor)
			anchor.Family, anchor.Shard = 7, shard
			replace(scope, before, anchor)
			run()
		}
		original := heads[1]
		advanced := *original
		intent, err := datastore.DecodeProductVariantRelationIntent(original, original.Key, original.Epoch, original.OperationID)
		require.NoError(t, err)
		advanced.Epoch++
		advanced.OperationID = uuid.NewString()
		intent.Mutation.ParentEpoch, intent.Mutation.OperationID = advanced.Epoch, advanced.OperationID
		advanced.Intent, err = json.Marshal(intent)
		require.NoError(t, err)
		write := func(head *datastore.ProductVariantRelationHead) {
			t.Helper()
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET epoch=?,operation_id=?,intent=?
				WHERE namespace_uid=? AND product_uid=?`, int64(head.Epoch), head.OperationID, string(head.Intent),
				gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(head.Key.ProductUID))).Exec())
		}
		captured := false
		restore := scylla.RunMutationBeforeForTest(first, "verify-variant-head-projection-view", func() {
			captured = true
			write(&advanced)
			_, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, advanced.Key)
			require.NoError(t, err, "the newer head is valid authority, not malformed input")
		})
		turn()
		restore()
		write(original)
		require.True(t, captured, "the newer head must win the snapshot-to-view-check gap")
		var observation map[string]any
		before = read(laneScope+"/verification", &observation)
		require.Equal(t, "VIEW_UNEXPECTED", observation["Outcome"], "a thin key alone cannot qualify stale projected epoch/operation metadata")
		read(laneScope, &lane)
		require.NotNil(t, lane.Claim)
		past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
		observation["CheckedAt"], observation["NextAttempt"] = past, past.Add(time.Second)
		replace(laneScope+"/verification", before, observation)
		turn()
		read(laneScope+"/verification", &observation)
		require.Equal(t, "ENTRY_MATCH", observation["Outcome"])
	})
	t.Run("unexpected pending bucket remains protected", func(t *testing.T) {
		var canonicalToken, token int64
		require.NoError(t, session.Query(`SELECT token(pending_bucket) FROM product_variant_relation_heads_by_pending
			WHERE pending_bucket=? LIMIT 1`, pendingBucket).Scan(&canonicalToken))
		canonicalShard := int((uint64(canonicalToken) ^ (uint64(1) << 63)) >> 58)
		var bucket string
		var shard int
		for {
			bucket = "unexpected/" + uuid.NewString()
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket=?
				WHERE namespace_uid=? AND product_uid=?`, bucket,
				gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(heads[1].Key.ProductUID))).Exec())
			require.NoError(t, session.Query(`SELECT token(pending_bucket) FROM product_variant_relation_heads_by_pending
				WHERE pending_bucket=? LIMIT 1`, bucket).Scan(&token))
			shard = int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			if shard != canonicalShard {
				break
			}
		}
		turn := func() {
			t.Helper()
			var anchor checkpoint
			before := read(scope, &anchor)
			anchor.Family, anchor.Shard = 7, shard
			replace(scope, before, anchor)
			err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired), "%v", err)
		}
		laneScope := fmt.Sprintf("%s/7/%02d", scope, shard)
		turn()
		var lane checkpoint
		read(laneScope, &lane)
		require.Equal(t, &key{NamespaceUID: namespace, ProductUID: heads[1].Key.ProductUID, Bucket: bucket}, lane.Claim)
		turn()
		var observation map[string]any
		before := read(laneScope+"/verification", &observation)
		require.Equal(t, "OWNER_INVALID", observation["Outcome"])
		read(laneScope, &lane)
		require.NotNil(t, lane.Claim)
		var actual string
		require.NoError(t, session.Query(`SELECT pending_bucket FROM product_variant_relation_heads_by_product
			WHERE namespace_uid=? AND product_uid=?`,
			gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(heads[1].Key.ProductUID))).Scan(&actual))
		require.Equal(t, bucket, actual)
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket=?
			WHERE namespace_uid=? AND product_uid=?`, pendingBucket,
			gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(heads[1].Key.ProductUID))).Exec())
		past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
		observation["CheckedAt"], observation["NextAttempt"] = past, past.Add(time.Second)
		replace(laneScope+"/verification", before, observation)
		turn()
		read(laneScope+"/verification", &observation)
		require.Equal(t, "ENTRY_GONE", observation["Outcome"])
		require.Empty(t, observation["OwnerDigest"], "old-key absence has no head fingerprint or lifecycle meaning")
		read(laneScope, &lane)
		require.Nil(t, lane.Claim)
	})
	for _, head := range heads {
		require.Equal(t, images[head.Key.ProductUID], snapshot(head), "physical inventory cannot modify head/intent/count/coverage authority")
	}
	read("ProductVariantProjection", &control)
	require.Equal(t, "VERIFYING", control.Phase, "physical head observations do not qualify parent, count, intent completion or serving coverage")
}

func TestProductVariantNativeLegacyCombinationBucketRecovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	namespace, product := uuid.NewString(), uuid.NewString()
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "red"}})
	require.NoError(t, err)
	require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespace, product, canonical, owner))
	values := []any{gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), canonical.Hash}
	grant := func() string {
		var image string
		require.NoError(t, session.Query(`SELECT JSON canonical_bytes,variant_uid,creation_timestamp,operation_id,write_fence
			FROM product_variant_combinations_by_key WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, values...).Scan(&image))
		return image
	}
	accepted := grant()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjectionClaims"
	read := func(scope string) map[string]any {
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Consistency(gocql.Serial).Scan(&raw))
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		return result
	}
	write := func(scope string, value map[string]any) {
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
			(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
	}
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		return read("ProductVariantProjection")["Phase"] == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	var token int64
	require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid,combination_hash)
		FROM product_variant_combinations_by_key WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, values...).Scan(&token))
	shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
	laneScope := fmt.Sprintf("%s/4/%02d", scope, shard)
	turn := func() error {
		anchor := read(scope)
		anchor["Family"], anchor["Shard"] = 4, shard
		write(scope, anchor)
		return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	reset := func() {
		anchor := read(scope)
		lane := map[string]any{
			"Version": 1, "Keyspace": anchor["Keyspace"], "Generation": anchor["Generation"], "Coverage": anchor["Coverage"],
			"Family": 4, "Shard": shard, "Exhausted": true,
			"Claim": map[string]any{"NamespaceUID": namespace, "ProductUID": product, "Value": canonical.Hash},
		}
		write(laneScope, lane)
		require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Exec())
	}
	writeGrant := func(column string, value any) {
		require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variant_combinations_by_key SET %s=?
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, column), append([]any{value}, values...)...).Exec())
	}
	expire := func() {
		result := read(laneScope + "/verification")
		checked, err := time.Parse(time.RFC3339Nano, result["CheckedAt"].(string))
		require.NoError(t, err)
		next, err := time.Parse(time.RFC3339Nano, result["NextAttempt"].(string))
		require.NoError(t, err)
		past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
		result["CheckedAt"], result["NextAttempt"] = past, past.Add(next.Sub(checked))
		write(laneScope+"/verification", result)
	}
	for _, bucket := range []any{nil, "wrong-retained-bucket"} {
		require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET claim_bucket=?
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, append([]any{bucket}, values...)...).Exec())
		reset()
		require.NoError(t, turn())
		result := read(laneScope + "/verification")
		require.Equal(t, "OWNER_CHANGED", result["Outcome"], "derived repair must require a fresh correspondence interval")
		require.NotNil(t, read(laneScope)["Claim"], "repair alone cannot consume accepted discovery work")
		claim, err := scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespace, product, canonical.Hash)
		require.NoError(t, err)
		require.Equal(t, scylla.ProductVariantClaimBucketForTest(uuid.MustParse(owner.VariantUID)), *claim.Owner.DiscoveryBucket)
		require.Equal(t, accepted, grant(), "only the derived bucket may change")
		expire()
		worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		require.NoError(t, turn())
		require.Equal(t, "ENTRY_MATCH", read(laneScope + "/verification")["Outcome"])
		require.Nil(t, read(laneScope)["Claim"])
		require.Equal(t, accepted, grant())
	}
	for _, fault := range []struct {
		column       string
		value, valid any
	}{
		{"variant_uid", gocql.UUID(uuid.New()), gocql.UUID(uuid.MustParse(owner.VariantUID))},
		{"creation_timestamp", owner.CreationTimestamp.Add(time.Second), owner.CreationTimestamp},
		{"operation_id", uuid.NewString(), owner.OperationID},
		{"write_fence", uuid.NewString(), owner.WriteFence},
		{"canonical_bytes", []byte("changed"), canonical.Bytes},
	} {
		t.Run("late "+fault.column, func(t *testing.T) {
			worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			writeGrant("claim_bucket", nil)
			reset()
			var changed string
			restore := scylla.RunMutationBeforeForTest(first, "refresh-variant-combination-bucket", func() {
				writeGrant(fault.column, fault.value)
				changed = grant()
			})
			err := turn()
			restore()
			require.NoError(t, err)
			require.NotEmpty(t, changed)
			require.Equal(t, changed, grant(), "captured repair cannot replace changed grant authority")
			var bucket *string
			require.NoError(t, session.Query(`SELECT claim_bucket FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, values...).Scan(&bucket))
			require.Nil(t, bucket, "a late grant change must defeat the bucket CAS")
			require.NotNil(t, read(laneScope)["Claim"])
			writeGrant(fault.column, fault.valid)
		})
	}
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprintf("interruption after=%t", after), func(t *testing.T) {
			worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			writeGrant("claim_bucket", nil)
			reset()
			restore := scylla.FailMutationBeforeForTest(first, "refresh-variant-combination-bucket")
			if after {
				restore()
				restore = scylla.FailMutationAfterForTest(first, "refresh-variant-combination-bucket")
			}
			err := turn()
			restore()
			require.ErrorContains(t, err, "injected failure")
			require.Equal(t, accepted, grant())
			require.NotNil(t, read(laneScope)["Claim"])
			expire()
			worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			require.NoError(t, turn())
			if !after {
				require.Equal(t, "OWNER_CHANGED", read(laneScope + "/verification")["Outcome"])
				expire()
				require.NoError(t, turn())
			}
			require.Equal(t, "ENTRY_MATCH", read(laneScope + "/verification")["Outcome"])
			require.Nil(t, read(laneScope)["Claim"])
			require.Equal(t, accepted, grant())
		})
	}
	t.Run("late generation stays held", func(t *testing.T) {
		worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		writeGrant("claim_bucket", nil)
		reset()
		control := read("ProductVariantProjection")
		restore := scylla.RunMutationBeforeForTest(first, "refresh-variant-combination-bucket", func() {
			replacement := read("ProductVariantProjection")
			replacement["Generation"] = uuid.NewString()
			write("ProductVariantProjection", replacement)
		})
		err := turn()
		restore()
		require.ErrorIs(t, err, datastore.ErrConflict)
		var bucket *string
		require.NoError(t, session.Query(`SELECT claim_bucket FROM product_variant_combinations_by_key
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, values...).Scan(&bucket))
		require.Nil(t, bucket)
		require.Equal(t, accepted, grant())
		require.NotNil(t, read(laneScope)["Claim"])
		write("ProductVariantProjection", control)
	})
	t.Run("unknown owned closure stays held", func(t *testing.T) {
		writeGrant("claim_bucket", nil)
		writeGrant("operation_id", "pv-claim-closed/v1/"+owner.OperationID)
		negative := grant()
		reset()
		require.NoError(t, turn())
		require.Equal(t, "OWNER_INVALID", read(laneScope + "/verification")["Outcome"])
		require.Equal(t, negative, grant(), "derived repair cannot upgrade malformed owned closure authority")
		require.NotNil(t, read(laneScope)["Claim"])
		writeGrant("operation_id", owner.OperationID)
	})
}

func TestProductVariantNativeProjectionClaimInventory(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	namespace := uuid.NewString()
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	for _, sku := range []bool{false, true} {
		for _, value := range []string{"first", "second"} {
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespace, value, sku, owner))
		}
	}
	product := uuid.NewString()
	var combinations []*catalog.CanonicalProductVariantOptions
	for i, value := range []string{"red", "blue"} {
		canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: value}})
		require.NoError(t, err)
		combinations = append(combinations, canonical)
		if i == 0 {
			require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespace, product, canonical, owner))
		} else {
			applied, err := scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), first, datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: namespace, ProductUID: product, VariantUID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp,
				OperationID: owner.OperationID, WriteFence: owner.WriteFence, Hash: canonical.Hash, CanonicalBytes: canonical.Bytes,
			})
			require.NoError(t, err)
			require.True(t, applied)
		}
	}
	negativeSnapshot := func() string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT JSON * FROM product_variant_combinations_by_key
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
			gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), combinations[1].Hash).Scan(&raw))
		return raw
	}
	negativeBefore := negativeSnapshot()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjectionClaims"
	type key struct {
		NamespaceUID, Value, Bucket string
		ProductUID                  string `json:",omitempty"`
	}
	type checkpoint struct {
		Version                        int
		Keyspace, Generation, Coverage string
		Shard, Family                  int
		Cursor                         []byte
		Claim                          *key
		Exhausted                      bool
		LastScan                       time.Time
	}
	read := func(scope string, result any) string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), result))
		return raw
	}
	replace := func(scope, before string, after any) {
		t.Helper()
		raw, err := json.Marshal(after)
		require.NoError(t, err)
		applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=? IF cursor=?`, string(raw), scope, root, before).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
	}
	var control struct{ Phase string }
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		read("ProductVariantProjection", &control)
		return control.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	var anchor checkpoint
	read(scope, &anchor)
	var expectedBucket string
	require.NoError(t, session.Query(`SELECT claim_bucket FROM product_variant_names_by_key
		WHERE namespace=? AND name='first'`, namespace).Scan(&expectedBucket))
	for family, layout := range []struct {
		table, column, tokens string
		reverse, combination  bool
	}{
		{"product_variant_names_by_key", "name", "namespace,name", false, false},
		{"product_variant_skus_by_key", "sku", "namespace,sku", false, false},
		{"product_variant_names_by_bucket", "name", "claim_bucket", true, false},
		{"product_variant_skus_by_bucket", "sku", "claim_bucket", true, false},
		{"product_variant_combinations_by_key", "combination_hash", "namespace_uid,product_uid,combination_hash", false, true},
		{"product_variant_combinations_by_bucket", "combination_hash", "claim_bucket", true, true},
	} {
		t.Run(layout.table, func(t *testing.T) {
			var token int64
			if layout.combination && !layout.reverse {
				require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid,combination_hash)
					FROM product_variant_combinations_by_key WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
					gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), combinations[0].Hash).Scan(&token))
			} else if !layout.reverse {
				require.NoError(t, session.Query(fmt.Sprintf(`SELECT token(%s) FROM %s WHERE namespace=? AND %s='first'`,
					layout.tokens, layout.table, layout.column), namespace).Scan(&token))
			} else {
				require.NoError(t, session.Query(fmt.Sprintf(`SELECT token(claim_bucket) FROM %s WHERE claim_bucket=? LIMIT 1`,
					layout.table), expectedBucket).Scan(&token))
			}
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			laneScope := fmt.Sprintf("%s/%d/%02d", scope, family, shard)
			turn := func() error {
				t.Helper()
				before := read(scope, &anchor)
				anchor.Family, anchor.Shard = family, shard
				replace(scope, before, anchor)
				return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			}
			var seen []string
			count := 1
			if layout.reverse {
				count = 2
			}
			for range count {
				if layout.combination && !layout.reverse {
					for _, canonical := range combinations {
						require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET canonical_bytes=?
							WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, []byte("damaged"),
							gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), canonical.Hash).Exec())
					}
				}
				require.NoError(t, turn())
				var lane checkpoint
				read(laneScope, &lane)
				require.NotNil(t, lane.Claim, "thin discovery must persist its key before reading claim ownership")
				require.Equal(t, namespace, lane.Claim.NamespaceUID)
				require.Equal(t, expectedBucket, lane.Claim.Bucket)
				if layout.combination {
					require.Equal(t, product, lane.Claim.ProductUID)
				}
				seen = append(seen, lane.Claim.Value)
				var observation struct {
					Outcome, OwnerDigest   string
					CheckedAt, NextAttempt time.Time
				}
				if family == 0 {
					restore := scylla.FailMutationBeforeForTest(second, "verify-variant-claim-projection-view")
					err := turn()
					restore()
					require.ErrorContains(t, err, "injected failure")
					var scheduled checkpoint
					read(scope, &scheduled)
					require.Equal(t, (shard+1)%64, scheduled.Shard,
						"a persisted read failure must not monopolize every claim family")
					var failedRead map[string]any
					before := read(laneScope+"/verification", &failedRead)
					require.Equal(t, "READ_FAILED", failedRead["Outcome"])
					past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
					failedRead["CheckedAt"], failedRead["NextAttempt"] = past, past.Add(time.Second)
					replace(laneScope+"/verification", before, failedRead)
					restore = scylla.FailMutationAfterForTest(second, "advance-variant-claim-projection-verification")
					err = turn()
					restore()
					require.ErrorContains(t, err, "injected failure")
					read(laneScope+"/verification", &observation)
					require.Equal(t, "ENTRY_MATCH", observation.Outcome)
					priorDigest := observation.OwnerDigest
					worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET write_fence=?
						WHERE namespace=? AND name=?`, uuid.NewString(), namespace, lane.Claim.Value).Exec())
					restore = scylla.RunMutationBeforeForTest(first, "verify-variant-claim-projection-owner", func() {
						require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET write_fence=?
							WHERE namespace=? AND name=?`, uuid.NewString(), namespace, lane.Claim.Value).Exec())
					})
					require.NoError(t, turn())
					restore()
					var retry map[string]any
					before = read(laneScope+"/verification", &retry)
					require.Equal(t, "OWNER_CHANGED", retry["Outcome"])
					var pending checkpoint
					read(laneScope, &pending)
					require.NotNil(t, pending.Claim, "a captured owner change cannot consume pending work")
					past = time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
					retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(time.Second)
					replace(laneScope+"/verification", before, retry)
					require.NoError(t, turn())
					read(laneScope+"/verification", &observation)
					require.NotEqual(t, priorDigest, observation.OwnerDigest, "a replacement actor must recheck the owner, not consume a saved match")
				} else if layout.combination && !layout.reverse {
					worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					require.NoError(t, turn())
					var retry map[string]any
					before := read(laneScope+"/verification", &retry)
					require.Equal(t, "OWNER_INVALID", retry["Outcome"], "malformed canonical authority must remain discoverable")
					var pending checkpoint
					read(laneScope, &pending)
					require.NotNil(t, pending.Claim)
					for _, canonical := range combinations {
						require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET canonical_bytes=?
							WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, canonical.Bytes,
							gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), canonical.Hash).Exec())
					}
					past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
					retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(time.Second)
					replace(laneScope+"/verification", before, retry)
					restore := scylla.RunMutationBeforeForTest(first, "verify-variant-claim-projection-owner", func() {
						require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET canonical_bytes=?
							WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, []byte("damaged"),
							gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), lane.Claim.Value).Exec())
					})
					require.NoError(t, turn())
					restore()
					before = read(laneScope+"/verification", &retry)
					require.Equal(t, "OWNER_CHANGED", retry["Outcome"], "canonical bytes are part of the complete slot snapshot")
					require.Equal(t, float64(2), retry["Attempts"])
					read(laneScope, &pending)
					require.NotNil(t, pending.Claim)
					for _, canonical := range combinations {
						if canonical.Hash == lane.Claim.Value {
							require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET canonical_bytes=?
								WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, canonical.Bytes,
								gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), canonical.Hash).Exec())
						}
					}
					past = time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
					retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(2*time.Second)
					replace(laneScope+"/verification", before, retry)
					require.NoError(t, turn())
				} else {
					require.NoError(t, turn())
				}
				read(laneScope+"/verification", &observation)
				require.Equal(t, "ENTRY_MATCH", observation.Outcome)
				require.Len(t, observation.OwnerDigest, 64)
				read(laneScope, &lane)
				require.Nil(t, lane.Claim)
			}
			if family < 2 {
				rewind := func() {
					var lane checkpoint
					before := read(laneScope, &lane)
					lane.Claim = &key{NamespaceUID: namespace, Value: seen[0]}
					lane.Cursor, lane.LastScan, lane.Exhausted = nil, time.Time{}, true
					replace(laneScope, before, lane)
					require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
						WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Exec())
				}
				writeGrant := func(column string, value any) {
					require.NoError(t, session.Query(fmt.Sprintf(`UPDATE %s SET %s=?
						WHERE namespace=? AND %s=?`, layout.table, column, layout.column), value, namespace, seen[0]).Exec())
				}
				grant := func() string {
					var image string
					require.NoError(t, session.Query(fmt.Sprintf(`SELECT JSON uid,creation_timestamp,operation_id,write_fence
						FROM %s WHERE namespace=? AND %s=?`, layout.table, layout.column), namespace, seen[0]).Scan(&image))
					return image
				}
				expire := func() {
					var result map[string]any
					before := read(laneScope+"/verification", &result)
					checked, err := time.Parse(time.RFC3339Nano, result["CheckedAt"].(string))
					require.NoError(t, err)
					next, err := time.Parse(time.RFC3339Nano, result["NextAttempt"].(string))
					require.NoError(t, err)
					past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
					result["CheckedAt"], result["NextAttempt"] = past, past.Add(next.Sub(checked))
					replace(laneScope+"/verification", before, result)
				}
				for _, bucket := range []any{nil, "wrong-retained-bucket"} {
					writeGrant("claim_bucket", bucket)
					accepted := grant()
					rewind()
					require.NoError(t, turn())
					var observation struct{ Outcome string }
					read(laneScope+"/verification", &observation)
					require.Equal(t, "OWNER_CHANGED", observation.Outcome, "legacy derived repair must precede fresh proof")
					require.Equal(t, accepted, grant())
					var actual string
					require.NoError(t, session.Query(fmt.Sprintf(`SELECT claim_bucket FROM %s
						WHERE namespace=? AND %s=?`, layout.table, layout.column), namespace, seen[0]).Scan(&actual))
					require.Equal(t, expectedBucket, actual)
					var pending checkpoint
					read(laneScope, &pending)
					require.NotNil(t, pending.Claim)
					expire()
					worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					require.NoError(t, turn())
					read(laneScope+"/verification", &observation)
					require.Equal(t, "ENTRY_MATCH", observation.Outcome)
					read(laneScope, &pending)
					require.Nil(t, pending.Claim)
				}
				var id gocql.UUID
				var birth time.Time
				var operation, fence string
				require.NoError(t, session.Query(fmt.Sprintf(`SELECT uid,creation_timestamp,operation_id,write_fence
					FROM %s WHERE namespace=? AND %s=?`, layout.table, layout.column), namespace, seen[0]).
					Scan(&id, &birth, &operation, &fence))
				for _, fault := range []struct {
					column       string
					value, valid any
				}{
					{"uid", gocql.UUID(uuid.New()), id},
					{"creation_timestamp", birth.Add(time.Second), birth},
					{"operation_id", uuid.NewString(), operation},
					{"write_fence", uuid.NewString(), fence},
				} {
					t.Run("late "+fault.column, func(t *testing.T) {
						worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
						writeGrant("claim_bucket", nil)
						rewind()
						var changed string
						restore := scylla.RunMutationBeforeForTest(first, "refresh-variant-claim-bucket", func() {
							writeGrant(fault.column, fault.value)
							changed = grant()
						})
						err := turn()
						restore()
						require.NoError(t, err)
						require.NotEmpty(t, changed)
						require.Equal(t, changed, grant())
						var bucket *string
						require.NoError(t, session.Query(fmt.Sprintf(`SELECT claim_bucket FROM %s
							WHERE namespace=? AND %s=?`, layout.table, layout.column), namespace, seen[0]).Scan(&bucket))
						require.Nil(t, bucket, "changed authority must defeat the captured bucket CAS")
						var pending checkpoint
						read(laneScope, &pending)
						require.NotNil(t, pending.Claim)
						writeGrant(fault.column, fault.valid)
						writeGrant("claim_bucket", expectedBucket)
					})
				}
				for _, after := range []bool{false, true} {
					t.Run(fmt.Sprintf("interruption after=%t", after), func(t *testing.T) {
						worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
						writeGrant("claim_bucket", nil)
						accepted := grant()
						rewind()
						restore := scylla.FailMutationBeforeForTest(first, "refresh-variant-claim-bucket")
						if after {
							restore()
							restore = scylla.FailMutationAfterForTest(first, "refresh-variant-claim-bucket")
						}
						err := turn()
						restore()
						require.ErrorContains(t, err, "injected failure")
						require.Equal(t, accepted, grant())
						var pending checkpoint
						read(laneScope, &pending)
						require.NotNil(t, pending.Claim)
						expire()
						worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
						require.NoError(t, turn())
						if !after {
							expire()
							require.NoError(t, turn())
						}
						var observation struct{ Outcome string }
						read(laneScope+"/verification", &observation)
						require.Equal(t, "ENTRY_MATCH", observation.Outcome)
						read(laneScope, &pending)
						require.Nil(t, pending.Claim)
						require.Equal(t, accepted, grant())
					})
				}
				t.Run("malformed owned closure", func(t *testing.T) {
					writeGrant("claim_bucket", nil)
					writeGrant("operation_id", "pv-claim-closed/v1/"+operation)
					accepted := grant()
					rewind()
					require.NoError(t, turn())
					var observation struct{ Outcome string }
					read(laneScope+"/verification", &observation)
					require.Equal(t, "OWNER_INVALID", observation.Outcome)
					require.Equal(t, accepted, grant())
					writeGrant("operation_id", operation)
					writeGrant("claim_bucket", expectedBucket)
				})
			}
			if layout.reverse {
				expected := []string{"first", "second"}
				if layout.combination {
					expected = []string{combinations[0].Hash, combinations[1].Hash}
				}
				require.ElementsMatch(t, expected, seen, "opaque continuation must retain both same-bucket keys, including closed slots")
			}
		})
	}
	t.Run("misrouted inventory remains discoverable", func(t *testing.T) {
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespace, "misrouted", false, owner))
		var expectedToken, token int64
		require.NoError(t, session.Query(`SELECT token(claim_bucket) FROM product_variant_names_by_bucket
			WHERE claim_bucket=? LIMIT 1`, expectedBucket).Scan(&expectedToken))
		expectedShard := int((uint64(expectedToken) ^ (uint64(1) << 63)) >> 58)
		var bucket string
		var shard int
		for {
			bucket = "unexpected/" + uuid.NewString()
			require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET claim_bucket=?
				WHERE namespace=? AND name='misrouted'`, bucket, namespace).Exec())
			require.NoError(t, session.Query(`SELECT token(claim_bucket) FROM product_variant_names_by_bucket
				WHERE claim_bucket=? LIMIT 1`, bucket).Scan(&token))
			shard = int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			if shard != expectedShard {
				break
			}
		}
		laneScope := fmt.Sprintf("%s/2/%02d", scope, shard)
		turn := func() error {
			t.Helper()
			before := read(scope, &anchor)
			anchor.Family, anchor.Shard = 2, shard
			replace(scope, before, anchor)
			return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		}
		require.NoError(t, turn())
		var lane checkpoint
		read(laneScope, &lane)
		require.Equal(t, &key{NamespaceUID: namespace, Value: "misrouted", Bucket: bucket}, lane.Claim,
			"token traversal must discover unexpected bucket prefixes rather than enumerating only expected buckets")
		require.NoError(t, turn())
		var observation map[string]any
		before := read(laneScope+"/verification", &observation)
		require.Equal(t, "BUCKET_MISMATCH", observation["Outcome"])
		read(laneScope, &lane)
		require.NotNil(t, lane.Claim)
		require.NoError(t, turn())
		require.Equal(t, before, read(laneScope+"/verification", &observation), "not-yet-due retries cannot spin")
		var actual string
		require.NoError(t, session.Query(`SELECT claim_bucket FROM product_variant_names_by_key
			WHERE namespace=? AND name='misrouted'`, namespace).Scan(&actual))
		require.Equal(t, bucket, actual, "verification cannot repair or clear unqualified claim authority")
		require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET claim_bucket=?
			WHERE namespace=? AND name='misrouted'`, expectedBucket, namespace).Exec())
		before = read(laneScope+"/verification", &observation)
		past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
		observation["CheckedAt"], observation["NextAttempt"] = past, past.Add(time.Second)
		replace(laneScope+"/verification", before, observation)
		require.NoError(t, turn())
		read(laneScope+"/verification", &observation)
		require.Equal(t, "ENTRY_GONE", observation["Outcome"])
		require.Empty(t, observation["OwnerDigest"], "old-key absence cannot certify an owner")
		read(laneScope, &lane)
		require.Nil(t, lane.Claim)
	})
	t.Run("closed permissions without source contributors", func(t *testing.T) {
		const sku = "never-assigned"
		applied, err := first.(datastore.ProductVariantSKUClaimClosureStore).CloseProductVariantUnstartedSKUClaim(
			t.Context(), datastore.ProductVariantSKUClaimEvidence{
				NamespaceUID: namespace, VariantUID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp,
				OperationID: owner.OperationID, WriteFence: owner.WriteFence, SKU: sku,
			})
		require.NoError(t, err)
		require.True(t, applied)
		var closedOperation string
		require.NoError(t, session.Query(`SELECT operation_id FROM product_variant_skus_by_key
			WHERE namespace=? AND sku=?`, namespace, sku).Scan(&closedOperation))
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespace, "canceled-name", false, owner))
		require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET operation_id=?
			WHERE namespace=? AND name='canceled-name'`, closedOperation, namespace).Exec())
		permissionActor := first
		observe := func(family int, value string, reset bool) (map[string]any, string, error) {
			t.Helper()
			var token int64
			claim := &key{NamespaceUID: namespace, Value: value, Bucket: expectedBucket}
			switch family {
			case 8, 9:
				table, column := "product_variant_names_by_key", "name"
				if family == 9 {
					table, column = "product_variant_skus_by_key", "sku"
				}
				require.NoError(t, session.Query(fmt.Sprintf(`SELECT token(namespace,%s) FROM %s WHERE namespace=? AND %s=?`,
					column, table, column), namespace, value).Scan(&token))
			case 10:
				claim.ProductUID = product
				require.NoError(t, session.Query(`SELECT token(namespace_uid,product_uid,combination_hash)
					FROM product_variant_combinations_by_key WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
					gocql.UUID(uuid.MustParse(namespace)), gocql.UUID(uuid.MustParse(product)), value).Scan(&token))
			}
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			laneScope := fmt.Sprintf("%s/%d/%02d", scope, family, shard)
			before := read(scope, &anchor)
			anchor.Family, anchor.Shard = family, shard
			replace(scope, before, anchor)
			lane := anchor
			lane.Claim = claim
			raw, err := json.Marshal(lane)
			require.NoError(t, err)
			require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
				(scope,namespace_uid,cursor) VALUES (?,?,?)`, laneScope, root, string(raw)).Exec())
			if reset {
				require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Exec())
			}
			actor := permissionActor.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			workErr := actor.RecoverTranslationTargetMaintenanceTurn(t.Context())
			var observation map[string]any
			read(laneScope+"/verification", &observation)
			return observation, laneScope, workErr
		}
		for _, test := range []struct {
			family int
			value  string
		}{{8, "canceled-name"}, {9, sku}, {10, combinations[1].Hash}} {
			observation, laneScope, err := observe(test.family, test.value, true)
			require.NoError(t, err)
			require.Equal(t, "CLOSED_PERMISSION", observation["Outcome"])
			require.NotEmpty(t, observation["OwnerDigest"])
			require.Nil(t, observation["Contributor"], "negative permission is not a source contributor")
			proof := observation["ClosedPermission"].(map[string]any)
			require.Equal(t, owner.VariantUID, proof["UID"])
			require.Equal(t, owner.OperationID, proof["OperationID"])
			require.NotEmpty(t, proof["WriteFenceDigest"], "do not duplicate the opaque permission into control records")
			var lane checkpoint
			read(laneScope, &lane)
			require.Nil(t, lane.Claim, "a known closed permission must not permanently pin contributor discovery")
		}
		restore := scylla.FailMutationAfterForTest(first, "advance-variant-claim-projection-verification")
		observation, _, err := observe(9, sku, true)
		restore()
		require.Error(t, err)
		require.Equal(t, "CLOSED_PERMISSION", observation["Outcome"])
		require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET operation_id=?
			WHERE namespace=? AND sku=?`, owner.OperationID, namespace, sku).Exec())
		observation, _, err = observe(9, sku, false)
		require.NoError(t, err)
		require.Equal(t, "SOURCE_MISSING", observation["Outcome"], "a saved negative observation is not a lease")
		require.Nil(t, observation["ClosedPermission"])
		require.Empty(t, observation["OwnerDigest"])
		require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET operation_id=?
			WHERE namespace=? AND sku=?`, closedOperation, namespace, sku).Exec())
		restore = scylla.RunMutationBeforeForTest(first, "verify-variant-closed-permission-owner", func() {
			require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET write_fence=?
				WHERE namespace=? AND sku=?`, uuid.NewString(), namespace, sku).Exec())
		})
		observation, _, err = observe(9, sku, true)
		restore()
		require.NoError(t, err)
		require.Equal(t, "OWNER_CHANGED", observation["Outcome"])
		require.Nil(t, observation["ClosedPermission"])
		require.Empty(t, observation["OwnerDigest"])
		require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET write_fence=?
			WHERE namespace=? AND sku=?`, owner.WriteFence, namespace, sku).Exec())
		require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET operation_id=?
			WHERE namespace=? AND sku=?`, "pv-claim-closed/v2/"+owner.OperationID, namespace, sku).Exec())
		observation, _, err = observe(9, sku, true)
		require.NoError(t, err)
		require.Equal(t, "OWNER_INVALID", observation["Outcome"], "unknown closure formats are not negative permission")
		require.Nil(t, observation["ClosedPermission"])
		require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET operation_id=?
			WHERE namespace=? AND sku=?`, closedOperation, namespace, sku).Exec())
		restore = scylla.FailMutationAfterForTest(first, "advance-variant-claim-projection-verification")
		_, laneScope, err := observe(9, sku, true)
		restore()
		require.Error(t, err)
		original := read(laneScope+"/verification", &observation)
		future := strings.Replace(original, `"ClosedPermission":{`, `"ClosedPermission":{"Future":true,`, 1)
		require.NotEqual(t, original, future)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=?`, future, laneScope+"/verification", root).Exec())
		permissionActor = second
		_, _, err = observe(9, sku, false)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
		require.Equal(t, future, read(laneScope+"/verification", &observation), "replacement actors must preserve unknown negative proof")
		var lane checkpoint
		read(laneScope, &lane)
		require.NotNil(t, lane.Claim, "unknown proof cannot consume the discovered permission")
		require.Equal(t, negativeBefore, negativeSnapshot(), "negative observation cannot rewrite retained permission authority")
	})
	t.Run("changed generation cannot consume observed work", func(t *testing.T) {
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace,name) FROM product_variant_names_by_key
			WHERE namespace=? AND name='first'`, namespace).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		laneScope := fmt.Sprintf("%s/0/%02d", scope, shard)
		var lane checkpoint
		before := read(laneScope, &lane)
		lane.Claim = &key{NamespaceUID: namespace, Value: "first", Bucket: expectedBucket}
		replace(laneScope, before, lane)
		before = read(scope, &anchor)
		anchor.Family, anchor.Shard = 0, shard
		replace(scope, before, anchor)
		restore := scylla.RunMutationBeforeForTest(first, "advance-variant-claim-projection-verification", func() {
			var generation map[string]any
			before := read("ProductVariantProjection", &generation)
			generation["Coverage"] = uuid.NewString()
			replace("ProductVariantProjection", before, generation)
		})
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		restore()
		require.ErrorIs(t, err, datastore.ErrConflict)
		read(laneScope, &lane)
		require.NotNil(t, lane.Claim, "a saved old-generation observation cannot consume the lane")
		require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		var current checkpoint
		read(scope, &current)
		require.NotEqual(t, anchor.Coverage, current.Coverage, "the new generation starts fresh discovery")
	})
	read("ProductVariantProjection", &control)
	require.Equal(t, "VERIFYING", control.Phase, "physical claim/view observations are not source correspondence or serving coverage")
	require.Equal(t, negativeBefore, negativeSnapshot(), "physical observations preserve the complete retained negative slot")
}

func TestProductVariantNativeProjectionReverseVerification(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	namespace, namespaceUID, uid := "reverse-"+uuid.NewString(), uuid.New(), uuid.New()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	global := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(uid))
	seed := func(id uuid.UUID, created time.Time) {
		t.Helper()
		ns := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Kind: "metadata", Namespace: namespace, NamespaceUID: namespaceUID.String(),
		}, gocql.UUID(id))
		parent := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Kind: "parent-name", Namespace: namespace, NamespaceUID: namespaceUID.String(), Parent: "later",
		}, gocql.UUID(id))
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
			(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
			translation_source_identity,translation_retired,write_fence,namespace_bucket,global_bucket,parent_name_bucket,spec,body,kind,api_version)
			VALUES (?,?,?,?,?,'7',3,'later',?,false,?,?,?,?,?,'accepted','ProductVariant','catalog.gitstore.dev/v1beta1')`,
			namespace, gocql.UUID(namespaceUID), created, gocql.UUID(id), "variant-"+id.String(),
			`{"NamespaceUID":"`+namespaceUID.String()+`","WriteToken":"frozen"}`, uuid.NewString(),
			ns, global, parent, `{"productRef":{"name":"later"}}`).Exec())
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
			gocql.UUID(id), namespace, created).Exec())
		require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
			(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`, gocql.UUID(id), namespace, created).Exec())
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant-"+id.String(), false,
			scylla.ProductVariantClaimOwnerForTest{
				VariantUID: id.String(), CreationTimestamp: created, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}))
	}
	seed(uid, birth)
	other := uuid.New()
	for scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(other)) != global {
		other = uuid.New()
	}
	seed(other, birth.Add(time.Millisecond))
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjectionReverse"
	type candidate struct {
		Namespace         string
		CreationTimestamp time.Time
		UID, Bucket       string
	}
	type checkpoint struct {
		Version                        int
		Keyspace, Generation, Coverage string
		Shard                          int
		View                           string
		Cursor                         []byte
		Pending                        *candidate
		Exhausted                      bool
		LastScan                       time.Time
	}
	read := func(scope string, result any) string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), result))
		return raw
	}
	replace := func(scope, before string, after any) {
		t.Helper()
		raw, err := json.Marshal(after)
		require.NoError(t, err)
		applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=? IF cursor=?`, string(raw), scope, root, before).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
	}
	var control struct{ Phase string }
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		read("ProductVariantProjection", &control)
		return control.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	var anchor checkpoint
	read(scope, &anchor)
	var token int64
	require.NoError(t, session.Query(`SELECT token(global_bucket) FROM product_variants_by_global
		WHERE global_bucket=? LIMIT 1`, global).Scan(&token))
	shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
	view := "product_variants_by_global"
	laneScope := fmt.Sprintf("%s/%s/%02d", scope, view, shard)
	turn := func() error {
		t.Helper()
		before := read(scope, &anchor)
		anchor.View, anchor.Shard = view, shard
		replace(scope, before, anchor)
		return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	var seen []string
	for range 2 {
		require.NoError(t, turn())
		var lane checkpoint
		read(laneScope, &lane)
		require.NotNil(t, lane.Pending, "a turn discovers only one thin key, not a hydrated family")
		require.Equal(t, global, lane.Pending.Bucket)
		seen = append(seen, lane.Pending.UID)
		discovered := lane
		var observation struct {
			Outcome, ResourceVersion, WriteFence string
			Attempts                             int
			CheckedAt, NextAttempt               time.Time
		}
		verifyScope := laneScope + "/verification"
		sourceImage := func() string {
			t.Helper()
			var raw string
			require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, lane.Pending.Namespace,
				lane.Pending.CreationTimestamp, gocql.UUID(uuid.MustParse(lane.Pending.UID))).Scan(&raw))
			return raw
		}
		image := sourceImage()
		if len(seen) == 1 {
			restore := scylla.FailMutationAfterForTest(second, "advance-variant-projection-reverse-verification")
			err := turn()
			restore()
			require.ErrorContains(t, err, "injected failure")
			read(verifyScope, &observation)
			require.Equal(t, "MATCH", observation.Outcome)
			read(laneScope, &lane)
			require.Equal(t, discovered.Pending, lane.Pending, "a lost acknowledgement cannot discard unconsumed work")
			worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uuid.MustParse(lane.Pending.UID))).Exec())
			require.NoError(t, turn())
			read(verifyScope, &observation)
			require.Equal(t, "UID_UNVERIFIED", observation.Outcome, "replacement actors must recheck, not trust a saved MATCH")
			read(laneScope, &lane)
			require.Equal(t, discovered.Pending, lane.Pending)
			saved := read(verifyScope, &observation)
			require.NoError(t, turn())
			require.Equal(t, saved, read(verifyScope, &observation), "not-yet-due retries cannot spin or consume the candidate")
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uuid.MustParse(lane.Pending.UID))).Exec())
			// A persisted retry can be made due without sleeping through its delay.
			var retry map[string]any
			before := read(verifyScope, &retry)
			now := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
			retry["CheckedAt"], retry["NextAttempt"] = now, now.Add(time.Second)
			replace(verifyScope, before, retry)
		}
		require.NoError(t, turn())
		read(verifyScope, &observation)
		require.Equal(t, "MATCH", observation.Outcome)
		require.Equal(t, "7", observation.ResourceVersion)
		require.NotEmpty(t, observation.WriteFence)
		require.Equal(t, image, sourceImage(), "reverse observations cannot rewrite accepted authority")
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
	}
	require.ElementsMatch(t, []string{uid.String(), other.String()}, seen, "opaque continuation must not skip the second key")

	for _, projection := range []struct{ view, column, kind, parent, outcome string }{
		{"product_variants_by_namespace_v2", "namespace_bucket", "metadata", "", "MATCH"},
		{"product_variants_by_parent_name", "parent_name_bucket", "parent-name", "later", "MATCH"},
		{"product_variants_by_product_uid", "parent_uid_bucket", "product-uid", uuid.NewString(), "BUCKET_MISMATCH"},
		{"product_variants_by_pending", "pending_bucket", "pending", "", "SOURCE_INVALID"},
	} {
		t.Run(projection.view, func(t *testing.T) {
			bucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
				Kind: projection.kind, Namespace: namespace, NamespaceUID: namespaceUID.String(), Parent: projection.parent,
			}, gocql.UUID(uid))
			if projection.outcome != "MATCH" {
				require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, projection.column), bucket, namespace, birth, gocql.UUID(uid)).Exec())
				defer func() {
					require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, projection.column), namespace, birth, gocql.UUID(uid)).Exec())
				}()
			}
			require.NoError(t, session.Query(fmt.Sprintf(`SELECT token(%s) FROM %s WHERE %s=? LIMIT 1`,
				projection.column, projection.view, projection.column), bucket).Scan(&token))
			view, shard = projection.view, int((uint64(token)^(uint64(1)<<63))>>58)
			laneScope = fmt.Sprintf("%s/%s/%02d", scope, view, shard)
			require.NoError(t, turn())
			var lane checkpoint
			read(laneScope, &lane)
			require.NotNil(t, lane.Pending)
			require.NoError(t, turn())
			var observation struct{ Outcome string }
			read(laneScope+"/verification", &observation)
			require.Equal(t, projection.outcome, observation.Outcome)
			read(laneScope, &lane)
			if projection.outcome == "MATCH" {
				require.Nil(t, lane.Pending)
			} else {
				require.NotNil(t, lane.Pending, "uncertain source or binding evidence remains durable work")
			}
		})
	}

	t.Run("disappeared view key", func(t *testing.T) {
		view = "product_variants_by_global"
		require.NoError(t, session.Query(`SELECT token(global_bucket) FROM product_variants_by_global
			WHERE global_bucket=? LIMIT 1`, global).Scan(&token))
		shard = int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		laneScope = fmt.Sprintf("%s/%s/%02d", scope, view, shard)
		var lane checkpoint
		before := read(laneScope, &lane)
		lane.Pending = &candidate{Namespace: namespace, CreationTimestamp: birth, UID: uid.String(), Bucket: global}
		replace(laneScope, before, lane)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET global_bucket=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, turn())
		var observation struct {
			Outcome, ResourceVersion, WriteFence string
		}
		read(laneScope+"/verification", &observation)
		require.Equal(t, "VIEW_GONE", observation.Outcome)
		require.Empty(t, observation.ResourceVersion, "a removed view key is not source or serving evidence")
		require.Empty(t, observation.WriteFence)
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
	})

	resetGlobal := func() {
		t.Helper()
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET global_bucket=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, global, namespace, birth, gocql.UUID(uid)).Exec())
		var lane checkpoint
		before := read(laneScope, &lane)
		lane.Pending = &candidate{Namespace: namespace, CreationTimestamp: birth, UID: uid.String(), Bucket: global}
		replace(laneScope, before, lane)
	}
	t.Run("captured peer consumption", func(t *testing.T) {
		resetGlobal()
		peer := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		restore := scylla.RunMutationBeforeForTest(first, "advance-variant-projection-reverse-verification", func() {
			require.NoError(t, peer.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		})
		err := turn()
		restore()
		require.ErrorIs(t, err, datastore.ErrConflict)
		var lane checkpoint
		read(laneScope, &lane)
		require.Nil(t, lane.Pending, "a stale actor cannot undo a peer's consumed observation")
		var observation struct{ Outcome string }
		read(laneScope+"/verification", &observation)
		require.Equal(t, "MATCH", observation.Outcome)
	})
	t.Run("retired wrong bucket refresh", func(t *testing.T) {
		previousView, previousShard, previousLane := view, shard, laneScope
		nsBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Kind: "metadata", Namespace: namespace, NamespaceUID: namespaceUID.String(),
		}, gocql.UUID(uid))
		parentBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Kind: "parent-name", Namespace: namespace, NamespaceUID: namespaceUID.String(), Parent: "later",
		}, gocql.UUID(uid))
		require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name=?`,
			namespaceUID.String(), "variant-"+uid.String()).Exec())
		require.NoError(t, session.Query(`UPDATE product_variants_by_key
			SET translation_retired=true,deletion_timestamp=?,finalizers=?,
			namespace_bucket=null,global_bucket=null,parent_name_bucket=null,parent_uid_bucket=null,pending_bucket=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, birth.Add(time.Second),
			[]string{datastore.ProductVariantForegroundDeletionFinalizer}, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		defer func() {
			require.NoError(t, session.Query(`UPDATE product_variants_by_key
				SET translation_retired=false,deletion_timestamp=null,finalizers=null,
				namespace_bucket=?,global_bucket=?,parent_name_bucket=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				nsBucket, global, parentBucket, namespace, birth, gocql.UUID(uid)).Exec())
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant-"+uid.String(), false,
				scylla.ProductVariantClaimOwnerForTest{
					VariantUID: uid.String(), CreationTimestamp: birth, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
				}))
			view, shard, laneScope = previousView, previousShard, previousLane
		}()
		sourceImage := func() string {
			t.Helper()
			var raw string
			require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&raw))
			return raw
		}
		retained := sourceImage()
		authorityImage := func() map[string]any {
			t.Helper()
			var image map[string]any
			require.NoError(t, json.Unmarshal([]byte(sourceImage()), &image))
			for _, column := range []string{"namespace_bucket", "global_bucket", "parent_name_bucket", "parent_uid_bucket", "pending_bucket"} {
				delete(image, column)
			}
			return image
		}
		retainedAuthority := authorityImage()
		for _, projection := range []struct{ view, column, mode string }{
			{"product_variants_by_global", "global_bucket", "normal"},
			{"product_variants_by_namespace_v2", "namespace_bucket", "normal"},
			{"product_variants_by_parent_name", "parent_name_bucket", "normal"},
			{"product_variants_by_product_uid", "parent_uid_bucket", "normal"},
			{"product_variants_by_pending", "pending_bucket", "normal"},
			{"product_variants_by_global", "global_bucket", "lost acknowledgement"},
			{"product_variants_by_pending", "pending_bucket", "future intent"},
			{"product_variants_by_global", "global_bucket", "changed receipt"},
		} {
			t.Run(projection.column+" "+projection.mode, func(t *testing.T) {
				setBucket := func(value any) {
					t.Helper()
					require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, projection.column),
						value, namespace, birth, gocql.UUID(uid)).Exec())
				}
				wrong := "retired-wrong-" + projection.column + "-" + projection.mode
				keyPresent := func() error {
					t.Helper()
					var found gocql.UUID
					return session.Query(fmt.Sprintf(`SELECT uid FROM %s
						WHERE %s=? AND creation_timestamp=? AND uid=? AND namespace=?`, projection.view, projection.column),
						wrong, birth, gocql.UUID(uid), namespace).Scan(&found)
				}
				setBucket(wrong)
				require.NoError(t, session.Query(fmt.Sprintf(`SELECT token(%s) FROM %s
					WHERE %s=? LIMIT 1`, projection.column, projection.view, projection.column), wrong).Scan(&token))
				view, shard = projection.view, int((uint64(token)^(uint64(1)<<63))>>58)
				laneScope = fmt.Sprintf("%s/%s/%02d", scope, view, shard)
				require.NoError(t, turn())
				var lane checkpoint
				before := read(laneScope, &lane)
				pending := &candidate{Namespace: namespace, CreationTimestamp: birth, UID: uid.String(), Bucket: wrong}
				lane.Pending = pending
				replace(laneScope, before, lane)
				setBucket(nil)

				var restores []func()
				if projection.mode == "lost acknowledgement" {
					restores = append(restores, scylla.FailMutationAfterForTest(first, "refresh-variant-projection-retired"))
				}
				captured := 0
				restores = append(restores, scylla.RunMutationBeforeForTest(first, "verify-variant-projection-reverse-view", func() {
					setBucket(wrong)
				}))
				restores = append(restores, scylla.RunMutationBeforeForTest(first, "verify-variant-projection-reverse-view-result", func() {
					require.NoError(t, keyPresent())
					setBucket(nil)
					require.Equal(t, retained, sourceImage())
					captured++
					restores = append(restores, scylla.RunMutationBeforeForTest(first, "verify-variant-projection-reverse-view", func() {
						setBucket(wrong)
					}))
					restores = append(restores, scylla.RunMutationBeforeForTest(first, "verify-variant-projection-reverse-view-result", func() {
						require.NoError(t, keyPresent())
						setBucket(nil)
						require.Equal(t, retained, sourceImage())
						captured++
					}))
				}))
				var protected string
				const future = `{"version":99,"future":"retired reverse work"}`
				restores = append(restores, scylla.RunMutationBeforeForTest(first, "refresh-variant-projection-retired-opened", func() {
					require.NoError(t, keyPresent(), "refresh must publish the exact discovered wrong key before closing it")
					require.Equal(t, retainedAuthority, authorityImage())
					if projection.mode == "future intent" {
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, future, namespace, birth, gocql.UUID(uid)).Exec())
					}
					if projection.mode == "changed receipt" {
						require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
							WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					}
					protected = sourceImage()
				}))
				err := turn()
				for index := len(restores) - 1; index >= 0; index-- {
					restores[index]()
				}
				require.Equal(t, 2, captured, "both actual reverse reads must precede restoration of closed authority")
				var observation struct{ Outcome, ResourceVersion, WriteFence string }
				read(laneScope+"/verification", &observation)
				require.Empty(t, observation.ResourceVersion)
				require.Empty(t, observation.WriteFence)
				if projection.mode != "normal" {
					if projection.mode == "lost acknowledgement" {
						require.ErrorContains(t, err, "injected failure")
						require.Equal(t, "READ_FAILED", observation.Outcome)
						require.Equal(t, retainedAuthority, authorityImage())
					} else {
						require.NoError(t, err)
						require.NotEmpty(t, protected)
						require.Equal(t, protected, sourceImage())
						if projection.mode == "future intent" {
							require.Equal(t, "SOURCE_CHANGED", observation.Outcome)
							var intent string
							require.NoError(t, session.Query(`SELECT mutation_intent FROM product_variants_by_key
								WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&intent))
							require.Equal(t, future, intent)
							require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=null
								WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
						} else {
							require.Equal(t, "VIEW_UNEXPECTED", observation.Outcome)
							require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
								WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
						}
					}
					require.NoError(t, keyPresent())
					read(laneScope, &lane)
					require.Equal(t, pending, lane.Pending)
					var retry map[string]any
					before := read(laneScope+"/verification", &retry)
					now := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
					retry["CheckedAt"], retry["NextAttempt"] = now, now.Add(time.Second)
					replace(laneScope+"/verification", before, retry)
					previousWorker := worker
					worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					require.NoError(t, turn())
					worker = previousWorker
					read(laneScope+"/verification", &observation)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, "VIEW_GONE", observation.Outcome, "a qualified retired wrong key must not remain held forever")
				require.ErrorIs(t, keyPresent(), gocql.ErrNotFound)
				read(laneScope, &lane)
				require.Nil(t, lane.Pending)
				require.Equal(t, retained, sourceImage())
			})
		}
	})
	t.Run("live wrong bucket refresh", func(t *testing.T) {
		previousView, previousShard, previousLane := view, shard, laneScope
		defer func() { view, shard, laneScope = previousView, previousShard, previousLane }()
		require.NoError(t, session.Query(`INSERT INTO namespaces_by_name (name,uid) VALUES (?,?)`,
			namespace, gocql.UUID(namespaceUID)).Exec())
		require.NoError(t, session.Query(`INSERT INTO namespaces_by_uid (uid,name,watch_committed) VALUES (?,?,true)`,
			gocql.UUID(namespaceUID), namespace).Exec())
		require.NoError(t, session.Query(`INSERT INTO namespace_catalog_fences_by_uid (uid,epoch,pending) VALUES (?,0,0)`,
			gocql.UUID(namespaceUID)).Exec())
		sourceImage := func() string {
			t.Helper()
			var raw string
			require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&raw))
			return raw
		}
		retained := sourceImage()
		for _, projection := range []struct{ view, column, mode string }{
			{"product_variants_by_global", "global_bucket", "normal"},
			{"product_variants_by_namespace_v2", "namespace_bucket", "normal"},
			{"product_variants_by_parent_name", "parent_name_bucket", "normal"},
			{"product_variants_by_product_uid", "parent_uid_bucket", "normal"},
			{"product_variants_by_global", "global_bucket", "lost acknowledgement"},
			{"product_variants_by_global", "global_bucket", "future intent"},
			{"product_variants_by_global", "global_bucket", "namespace work"},
			{"product_variants_by_global", "global_bucket", "changed receipt"},
			{"product_variants_by_pending", "pending_bucket", "held"},
		} {
			t.Run(projection.column+" "+projection.mode, func(t *testing.T) {
				var expected *string
				require.NoError(t, session.Query(fmt.Sprintf(`SELECT %s FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, projection.column),
					namespace, birth, gocql.UUID(uid)).Scan(&expected))
				setBucket := func(value any) {
					t.Helper()
					require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, projection.column),
						value, namespace, birth, gocql.UUID(uid)).Exec())
				}
				wrong := "live-wrong-" + projection.column + "-" + projection.mode
				keyPresent := func() error {
					var found gocql.UUID
					return session.Query(fmt.Sprintf(`SELECT uid FROM %s
						WHERE %s=? AND creation_timestamp=? AND uid=? AND namespace=?`, projection.view, projection.column),
						wrong, birth, gocql.UUID(uid), namespace).Scan(&found)
				}
				setBucket(wrong)
				require.NoError(t, session.Query(fmt.Sprintf(`SELECT token(%s) FROM %s WHERE %s=? LIMIT 1`,
					projection.column, projection.view, projection.column), wrong).Scan(&token))
				view, shard = projection.view, int((uint64(token)^(uint64(1)<<63))>>58)
				laneScope = fmt.Sprintf("%s/%s/%02d", scope, view, shard)
				require.NoError(t, turn())
				var lane checkpoint
				before := read(laneScope, &lane)
				pending := &candidate{Namespace: namespace, CreationTimestamp: birth, UID: uid.String(), Bucket: wrong}
				lane.Pending = pending
				replace(laneScope, before, lane)
				setBucket(expected)
				var restores []func()
				if projection.mode == "lost acknowledgement" {
					restores = append(restores, scylla.FailMutationAfterForTest(first, "repair-variant-projection-live"))
				}
				captured := 0
				var capture func()
				capture = func() {
					restores = append(restores, scylla.RunMutationBeforeForTest(first, "verify-variant-projection-reverse-view", func() {
						setBucket(wrong)
					}))
					restores = append(restores, scylla.RunMutationBeforeForTest(first, "verify-variant-projection-reverse-view-result", func() {
						require.NoError(t, keyPresent())
						setBucket(expected)
						require.Equal(t, retained, sourceImage())
						captured++
						if captured < 2 {
							capture()
						}
					}))
				}
				capture()
				var protected string
				restores = append(restores, scylla.RunMutationBeforeForTest(first, "refresh-variant-projection-live-opened", func() {
					require.NoError(t, keyPresent(), "live refresh must publish the exact wrong key before restoring discovery")
					switch projection.mode {
					case "future intent":
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`,
							`{"version":99,"future":"live reverse work"}`, namespace, birth, gocql.UUID(uid)).Exec())
					case "namespace work":
						require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=1 WHERE uid=?`,
							gocql.UUID(namespaceUID)).Exec())
					case "changed receipt":
						require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
							WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					}
					protected = sourceImage()
				}))
				err := turn()
				for index := len(restores) - 1; index >= 0; index-- {
					restores[index]()
				}
				require.Equal(t, 2, captured)
				var observation struct{ Outcome, ResourceVersion, WriteFence string }
				read(laneScope+"/verification", &observation)
				require.Empty(t, observation.ResourceVersion)
				require.Empty(t, observation.WriteFence)
				if projection.mode == "held" {
					require.NoError(t, err)
					require.Equal(t, "VIEW_UNEXPECTED", observation.Outcome)
					require.Empty(t, protected, "live pending orphans must never be pulsed")
					require.Equal(t, retained, sourceImage())
					return
				}
				if projection.mode != "normal" {
					if projection.mode == "lost acknowledgement" {
						require.ErrorContains(t, err, "injected failure")
						require.Equal(t, "READ_FAILED", observation.Outcome)
					} else {
						require.NoError(t, err)
						require.Equal(t, protected, sourceImage(), "blocked closure must preserve captured authority and drift")
						if projection.mode == "future intent" {
							require.Equal(t, "SOURCE_CHANGED", observation.Outcome)
						} else {
							require.Equal(t, "VIEW_UNEXPECTED", observation.Outcome)
						}
					}
					require.NoError(t, keyPresent())
					read(laneScope, &lane)
					require.Equal(t, pending, lane.Pending)
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=0 WHERE uid=?`,
						gocql.UUID(namespaceUID)).Exec())
					require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
					var retry map[string]any
					before := read(laneScope+"/verification", &retry)
					now := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
					retry["CheckedAt"], retry["NextAttempt"] = now, now.Add(time.Second)
					replace(laneScope+"/verification", before, retry)
					previousWorker := worker
					worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					require.NoError(t, turn())
					worker = previousWorker
					read(laneScope+"/verification", &observation)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, "VIEW_GONE", observation.Outcome)
				require.ErrorIs(t, keyPresent(), gocql.ErrNotFound)
				read(laneScope, &lane)
				require.Nil(t, lane.Pending)
				require.Equal(t, retained, sourceImage())
			})
		}
	})
	t.Run("captured generation", func(t *testing.T) {
		resetGlobal()
		var generation map[string]any
		original := read("ProductVariantProjection", &generation)
		beforeObservation := read(laneScope+"/verification", &map[string]any{})
		restore := scylla.RunMutationBeforeForTest(first, "verify-variant-projection-reverse-view", func() {
			generation["Coverage"] = uuid.NewString()
			replace("ProductVariantProjection", original, generation)
		})
		err := turn()
		restore()
		require.ErrorIs(t, err, datastore.ErrConflict)
		var lane checkpoint
		read(laneScope, &lane)
		require.NotNil(t, lane.Pending, "a stale generation cannot consume discovered work")
		require.Equal(t, beforeObservation, read(laneScope+"/verification", &map[string]any{}))
	})
}

func TestProductVariantNativeProjectionUIDInventory(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	var generation struct{ Keyspace, Generation, Coverage, Phase string }
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), &generation))
		return generation.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	write := func(scope string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
			(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
	}
	for _, mode := range []string{"allocation", "receipt", "other kind"} {
		t.Run(mode, func(t *testing.T) {
			uid, birth := gocql.UUID(uuid.MustParse(uuid.NewString())), time.Now().UTC().Truncate(time.Millisecond)
			namespace, kind, family := "unpublished-"+uuid.NewString(), "", 13
			t.Cleanup(func() {
				assert.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, uid).Exec())
				assert.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`, kind, uid).Exec())
			})
			var token int64
			if mode == "allocation" {
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp,
					namespace_uid,initial_name,initial_operation_id,initial_write_fence) VALUES (?,?,?,?,?,?,?)`,
					uid, namespace, birth, gocql.UUID(uuid.MustParse(uuid.NewString())), "unpublished", uuid.NewString(), uuid.NewString()).Exec())
				require.NoError(t, session.Query(`SELECT token(uid) FROM product_variants_by_uid WHERE uid=?`, uid).Scan(&token))
			} else {
				kind, family = "ProductVariant", 14
				if mode == "other kind" {
					kind = "Product"
					require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
						(kind,uid) VALUES (?,?)`, kind, uid).Exec())
				} else {
					require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
						(kind,uid,namespace,creation_timestamp,retired) VALUES (?,?,?,?,?)`, kind, uid, namespace, birth, false).Exec())
				}
				require.NoError(t, session.Query(`SELECT token(kind,uid) FROM translation_target_tombstones_by_uid
					WHERE kind=? AND uid=?`, kind, uid).Scan(&token))
			}
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			snapshot := func() string {
				t.Helper()
				var raw string
				if family == 13 {
					require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_uid WHERE uid=?`, uid).Scan(&raw))
				} else {
					require.NoError(t, session.Query(`SELECT JSON * FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`, kind, uid).Scan(&raw))
				}
				return raw
			}
			before := snapshot()
			const scope = "ProductVariantProjectionClaims"
			laneScope := fmt.Sprintf("%s/%d/%02d", scope, family, shard)
			checkpoint := map[string]any{
				"Version": 1, "Keyspace": generation.Keyspace, "Generation": generation.Generation,
				"Coverage": generation.Coverage, "Family": family, "Shard": shard,
			}
			read := func(scope string, result any) {
				t.Helper()
				var raw string
				require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
				require.NoError(t, json.Unmarshal([]byte(raw), result))
			}
			write(scope, checkpoint)
			require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			var discovered struct{ Claim struct{ UID, Kind string } }
			read(laneScope, &discovered)
			require.Equal(t, uid.String(), discovered.Claim.UID, "discovery must not require a live source or name claim")
			require.Equal(t, kind, discovered.Claim.Kind)
			write(scope, checkpoint)
			require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			var observation struct {
				Outcome, OwnerDigest string
				UID                  json.RawMessage
			}
			read(laneScope+"/verification", &observation)
			expected := "SOURCE_MISSING"
			if mode == "other kind" {
				expected = "ENTRY_OUT_OF_SCOPE"
			}
			require.Equal(t, expected, observation.Outcome)
			require.Empty(t, observation.OwnerDigest)
			require.True(t, len(observation.UID) == 0 || string(observation.UID) == "null")
			var pending struct{ Claim json.RawMessage }
			read(laneScope, &pending)
			if mode == "other kind" {
				require.Equal(t, "null", string(pending.Claim), "other kinds must not block this Kind's bounded inventory")
			} else {
				require.NotEqual(t, "null", string(pending.Claim), "absence must not release permanent UID authority")
				write(scope, checkpoint)
				replacement := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, replacement.RecoverTranslationTargetMaintenanceTurn(t.Context()))
				read(laneScope, &pending)
				require.NotEqual(t, "null", string(pending.Claim))
			}
			require.Equal(t, before, snapshot(), "inventory must preserve permanent authority and other Kinds")
		})
	}
}

func TestProductVariantNativeProjectionUIDCorrespondence(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	namespace, namespaceUID, uid := "uid-proof-"+uuid.NewString(), uuid.New(), uuid.New()
	birth, fence, version := time.Now().UTC().Truncate(time.Millisecond), uuid.NewString(), "7"
	require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{UID: namespaceUID.String(), Name: namespace, ResourceVersion: "1"}))
	scope := datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceUID.String(), Kind: "metadata"}
	namespaceBucket := scylla.VariantDiscoveryBucketForTest(scope, gocql.UUID(uid))
	globalBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(uid))
	scope.Kind, scope.Parent = "parent-name", "not-created-yet"
	parentBucket := scylla.VariantDiscoveryBucketForTest(scope, gocql.UUID(uid))
	frozen := `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"frozen"}`
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
		(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
		translation_source_identity,translation_retired,write_fence,namespace_bucket,global_bucket,parent_name_bucket,spec,body,kind,api_version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace, gocql.UUID(namespaceUID), birth, gocql.UUID(uid), "variant", "7", int64(3),
		"not-created-yet", frozen, false, fence, namespaceBucket, globalBucket, parentBucket,
		`{"productRef":{"name":"not-created-yet"}}`, "accepted source", "ProductVariant", "catalog.gitstore.dev/v1beta1").Exec())
	operation, initialFence := uuid.NewString(), uuid.NewString()
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
		VALUES (?,?,?,?,?,?,?)`, gocql.UUID(uid), namespace, birth, gocql.UUID(namespaceUID), "variant", operation, initialFence).Exec())
	require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
		(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`, gocql.UUID(uid), namespace, birth).Exec())
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uid.String(), CreationTimestamp: birth, OperationID: operation, WriteFence: initialFence,
	}
	require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, owner))
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	var generation struct{ Keyspace, Generation, Coverage, Phase string }
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), &generation))
		return generation.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	write := func(scope string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
			(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
	}
	domainDiscovered := false
	namespaceHeld := false
	observe := func(t *testing.T, family int, reset bool, lostResponse ...bool) (string, string) {
		t.Helper()
		var token int64
		kind := ""
		if family == 16 {
			require.NoError(t, session.Query(`SELECT token(namespace) FROM product_variants_by_namespace
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&token))
		} else if family != 14 {
			require.NoError(t, session.Query(`SELECT token(uid) FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Scan(&token))
		} else {
			kind = "ProductVariant"
			require.NoError(t, session.Query(`SELECT token(kind,uid) FROM translation_target_tombstones_by_uid
				WHERE kind=? AND uid=?`, kind, gocql.UUID(uid)).Scan(&token))
		}
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		const scope = "ProductVariantProjectionClaims"
		laneScope := fmt.Sprintf("%s/%d/%02d", scope, family, shard)
		checkpoint := map[string]any{
			"Version": 1, "Keyspace": generation.Keyspace, "Generation": generation.Generation,
			"Coverage": generation.Coverage, "Family": family, "Shard": shard,
		}
		write(scope, checkpoint)
		if family == 15 && !domainDiscovered {
			write(laneScope, checkpoint)
			require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			var discovered struct{ Claim *struct{ UID string } }
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, laneScope, root).Scan(&raw))
			require.NoError(t, json.Unmarshal([]byte(raw), &discovered))
			require.NotNil(t, discovered.Claim, "the real token-page reader must discover domain UID work")
			require.Equal(t, uid.String(), discovered.Claim.UID)
			domainDiscovered = true
			write(scope, checkpoint)
		}
		checkpoint["Claim"] = map[string]any{"UID": uid.String(), "Kind": kind}
		if family == 16 {
			checkpoint["Claim"] = map[string]any{"UID": uid.String(), "Namespace": namespace, "CreationTimestamp": birth}
		}
		write(laneScope, checkpoint)
		if reset {
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Exec())
		}
		replacement := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		err := replacement.RecoverTranslationTargetMaintenanceTurn(t.Context())
		if len(lostResponse) != 0 && lostResponse[0] {
			require.Error(t, err)
		} else if namespaceHeld && errors.Is(err, datastore.ErrRepairRequired) {
			require.ErrorContains(t, err, fmt.Sprintf("owned Namespace %s recovery held", namespaceUID))
		} else {
			require.NoError(t, err)
		}
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Scan(&raw))
		var result struct {
			Outcome, OwnerDigest string
			UID                  *struct{ State, ResourceVersion, WriteFence string }
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		state := ""
		if result.UID != nil {
			state = result.UID.State
			require.Equal(t, version, result.UID.ResourceVersion)
			require.Equal(t, fence, result.UID.WriteFence)
			require.NotEmpty(t, result.OwnerDigest)
		} else {
			require.Empty(t, result.OwnerDigest)
		}
		return result.Outcome, state
	}
	t.Run("receipt proof requires matching allocation ownership", func(t *testing.T) {
		for _, change := range []struct {
			name, column string
			value        any
		}{
			{"foreign incarnation", "namespace_uid", gocql.UUID(uuid.New())},
			{"foreign name", "initial_name", "foreign"},
			{"partial header", "initial_operation_id", nil},
			{"invalid operation", "initial_operation_id", "not-an-operation"},
			{"invalid fence", "initial_write_fence", "not-a-fence"},
		} {
			t.Run(change.name, func(t *testing.T) {
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET `+change.column+`=? WHERE uid=?`,
					change.value, gocql.UUID(uid)).Exec())
				t.Cleanup(func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_uid
						SET namespace_uid=?,initial_name=?,initial_operation_id=?,initial_write_fence=? WHERE uid=?`,
						gocql.UUID(namespaceUID), "variant", operation, initialFence, gocql.UUID(uid)).Exec())
				})
				outcome, state := observe(t, 14, true)
				require.Equal(t, "SOURCE_UNVERIFIED", outcome)
				require.Empty(t, state)
			})
		}
		t.Run("late incarnation", func(t *testing.T) {
			restore := scylla.RunMutationBeforeForTest(first, "verify-variant-uid-projection-owner", func() {
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET namespace_uid=? WHERE uid=?`,
					gocql.UUID(uuid.New()), gocql.UUID(uid)).Exec())
			})
			t.Cleanup(func() {
				restore()
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET namespace_uid=? WHERE uid=?`,
					gocql.UUID(namespaceUID), gocql.UUID(uid)).Exec())
			})
			outcome, state := observe(t, 14, true)
			require.Equal(t, "SOURCE_UNVERIFIED", outcome)
			require.Empty(t, state)
		})
	})
	t.Run("retained original must match the shadow envelope", func(t *testing.T) {
		var raw string
		require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&raw))
		var envelope map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(raw), &envelope))
		for _, column := range []string{"namespace_uid", "write_fence", "mutation_intent", "combination_hash",
			"namespace_bucket", "global_bucket", "parent_name_bucket", "parent_uid_bucket", "pending_bucket"} {
			delete(envelope, column)
		}
		original, err := json.Marshal(envelope)
		require.NoError(t, err)
		seed := func() {
			t.Helper()
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace JSON ?`, string(original)).Exec())
		}
		remove := func() {
			t.Helper()
			require.NoError(t, session.Query(`DELETE FROM product_variants_by_namespace
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		}
		set := func(table, column string, value any) {
			t.Helper()
			require.NoError(t, session.Query(fmt.Sprintf(`UPDATE %s SET %s=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, table, column),
				value, namespace, birth, gocql.UUID(uid)).Exec())
		}
		t.Cleanup(func() {
			remove()
			set("product_variants_by_key", "generation", int64(3))
			set("product_variants_by_key", "status", nil)
		})
		seed()
		for _, family := range []int{13, 14, 16} {
			t.Run(fmt.Sprintf("family %d", family), func(t *testing.T) {
				outcome, state := observe(t, family, true)
				require.Equal(t, "UID_MATCH", outcome)
				require.Equal(t, "MATCH", state)
				set("product_variants_by_namespace", "body", "retained accepted content")
				outcome, state = observe(t, family, true)
				require.Equal(t, "SOURCE_MISMATCH", outcome)
				require.Empty(t, state)
				var shadow string
				require.NoError(t, session.Query(`SELECT body FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&shadow))
				require.Equal(t, "accepted source", shadow, "verification must not rewrite either primary")
				set("product_variants_by_namespace", "body", "accepted source")
			})
		}
		t.Run("unknown UID owner columns stay held", func(t *testing.T) {
			for _, owner := range []struct {
				table        string
				families     []int
				counterparts []int
				key          string
			}{
				{"product_variants_by_uid", []int{13, 16}, []int{14}, "uid=?"},
				{"translation_target_tombstones_by_uid", []int{14}, []int{13, 16}, "kind='ProductVariant' AND uid=?"},
			} {
				t.Run(owner.table, func(t *testing.T) {
					require.NoError(t, session.Query(`ALTER TABLE `+owner.table+` ADD future_owner_authority text`).Exec())
					t.Cleanup(func() {
						require.NoError(t, session.Query(`ALTER TABLE `+owner.table+` DROP future_owner_authority`).Exec())
					})
					for _, value := range []any{nil, "opaque owner authority"} {
						require.NoError(t, session.Query(`UPDATE `+owner.table+` SET future_owner_authority=? WHERE `+owner.key,
							value, gocql.UUID(uid)).Exec())
						for _, family := range owner.families {
							outcome, state := observe(t, family, true)
							require.Equal(t, "OWNER_INVALID", outcome)
							require.Empty(t, state)
						}
						for _, family := range owner.counterparts {
							outcome, state := observe(t, family, true)
							require.Equal(t, "SOURCE_UNVERIFIED", outcome, "counterpart readers must reject the same unknown authority")
							require.Empty(t, state)
						}
					}
				})
				t.Run("late "+owner.table, func(t *testing.T) {
					column := "late_owner_authority"
					restore := scylla.RunMutationBeforeForTest(first, "verify-variant-uid-projection-owner", func() {
						require.NoError(t, session.Query(`ALTER TABLE `+owner.table+` ADD `+column+` text`).Exec())
					})
					t.Cleanup(func() {
						restore()
						require.NoError(t, session.Query(`ALTER TABLE `+owner.table+` DROP `+column).Exec())
					})
					outcome, state := observe(t, owner.families[0], true)
					require.Equal(t, "OWNER_CHANGED", outcome)
					require.Empty(t, state)
				})
				for _, family := range owner.counterparts {
					t.Run(fmt.Sprintf("late counterpart %s/%d", owner.table, family), func(t *testing.T) {
						column := fmt.Sprintf("late_counterpart_owner_%d", family)
						restore := scylla.RunMutationBeforeForTest(first, "verify-variant-uid-projection-owner", func() {
							require.NoError(t, session.Query(`ALTER TABLE `+owner.table+` ADD `+column+` text`).Exec())
						})
						t.Cleanup(func() {
							restore()
							require.NoError(t, session.Query(`ALTER TABLE `+owner.table+` DROP `+column).Exec())
						})
						outcome, state := observe(t, family, true)
						require.Equal(t, "SOURCE_UNVERIFIED", outcome)
						require.Empty(t, state)
					})
				}
			}
		})
		t.Run("unknown retained cells cannot be omitted from correspondence", func(t *testing.T) {
			for _, table := range []string{"product_variants_by_namespace", "product_variants_by_key"} {
				t.Run(table, func(t *testing.T) {
					require.NoError(t, session.Query(`ALTER TABLE `+table+` ADD future_retained_authority text`).Exec())
					t.Cleanup(func() {
						require.NoError(t, session.Query(`ALTER TABLE `+table+` DROP future_retained_authority`).Exec())
					})
					for _, value := range []any{nil, "opaque retained authority"} {
						set(table, "future_retained_authority", value)
						var before string
						require.NoError(t, session.Query(`SELECT JSON * FROM `+table+
							` WHERE namespace=? AND creation_timestamp=? AND uid=?`,
							namespace, birth, gocql.UUID(uid)).Scan(&before))
						for _, family := range []int{13, 14, 16} {
							outcome, state := observe(t, family, true)
							require.Equal(t, "SOURCE_MISMATCH", outcome, "unknown cells, including nulls, cannot be dropped from the proof")
							require.Empty(t, state)
						}
						var after string
						require.NoError(t, session.Query(`SELECT JSON * FROM `+table+
							` WHERE namespace=? AND creation_timestamp=? AND uid=?`,
							namespace, birth, gocql.UUID(uid)).Scan(&after))
						require.Equal(t, before, after)
					}
				})
				t.Run("late "+table, func(t *testing.T) {
					for _, family := range []int{13, 14, 16} {
						t.Run(fmt.Sprintf("family %d", family), func(t *testing.T) {
							column := fmt.Sprintf("future_retained_authority_%d", family)
							added := false
							restore := scylla.RunMutationBeforeForTest(first, "verify-variant-uid-projection-owner", func() {
								if !added {
									require.NoError(t, session.Query(`ALTER TABLE `+table+` ADD `+column+` text`).Exec())
									added = true
								}
							})
							t.Cleanup(func() {
								restore()
								if added {
									require.NoError(t, session.Query(`ALTER TABLE `+table+` DROP `+column).Exec())
								}
							})
							outcome, state := observe(t, family, true)
							require.True(t, added, "the mutation must occur after the initial correspondence snapshot")
							require.Equal(t, "SOURCE_UNVERIFIED", outcome)
							require.Empty(t, state)
						})
					}
				})
			}
		})
		t.Run("independent primary paging discovers missing UID authority", func(t *testing.T) {
			seed()
			var token int64
			require.NoError(t, session.Query(`SELECT token(namespace) FROM product_variants_by_namespace
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&token))
			shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			lane := fmt.Sprintf("ProductVariantProjectionClaims/16/%02d", shard)
			checkpoint := map[string]any{
				"Version": 1, "Keyspace": generation.Keyspace, "Generation": generation.Generation,
				"Coverage": generation.Coverage, "Family": 16, "Shard": shard,
			}
			orphanUID, orphanBirth := uuid.New(), birth.Add(-time.Millisecond)
			envelope["uid"], err = json.Marshal(orphanUID.String())
			require.NoError(t, err)
			envelope["creation_timestamp"], err = json.Marshal(orphanBirth.UnixMilli())
			require.NoError(t, err)
			orphan, err := json.Marshal(envelope)
			require.NoError(t, err)
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace JSON ?`, string(orphan)).Exec())
			var before string
			require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_namespace
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, orphanBirth, gocql.UUID(orphanUID)).Scan(&before))
			t.Cleanup(func() {
				require.NoError(t, session.Query(`DELETE FROM product_variants_by_namespace
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, orphanBirth, gocql.UUID(orphanUID)).Exec())
			})
			write(lane, checkpoint)
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, lane+"/verification", root).Exec())
			read := func() (string, []byte) {
				t.Helper()
				var raw string
				require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, lane, root).Scan(&raw))
				var work struct {
					Claim *struct {
						UID, Namespace    string
						CreationTimestamp time.Time
					}
					Cursor []byte
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &work))
				if work.Claim == nil {
					return "", work.Cursor
				}
				require.Equal(t, namespace, work.Claim.Namespace)
				return work.Claim.UID, work.Cursor
			}
			turn := func() {
				t.Helper()
				write("ProductVariantProjectionClaims", checkpoint)
				require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			}
			turn()
			found, cursor := read()
			require.Equal(t, uid.String(), found)
			require.NotEmpty(t, cursor, "the persisted page must retain the second clustering row")
			turn()
			found, cursor = read()
			require.Empty(t, found, "positive correspondence consumes only the current original")
			require.NotEmpty(t, cursor)
			turn()
			found, _ = read()
			require.Equal(t, orphanUID.String(), found, "primary discovery must not join through UID locators")
			turn()
			found, _ = read()
			require.Equal(t, orphanUID.String(), found, "missing UID authority remains held")
			var raw string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, lane+"/verification", root).Scan(&raw))
			var result struct {
				Outcome, OwnerDigest string
				UID                  json.RawMessage
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &result))
			require.Equal(t, "SOURCE_UNVERIFIED", result.Outcome)
			require.Empty(t, result.OwnerDigest)
			require.True(t, len(result.UID) == 0 || string(result.UID) == "null")
			replacement := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			write("ProductVariantProjectionClaims", checkpoint)
			require.NoError(t, replacement.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			found, _ = read()
			require.Equal(t, orphanUID.String(), found, "fresh actors retain unfinished original authority")
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
				(uid,namespace,creation_timestamp) VALUES (?,?,?)`, gocql.UUID(orphanUID), namespace, orphanBirth).Exec())
			require.Eventually(t, func() bool {
				write("ProductVariantProjectionClaims", checkpoint)
				require.NoError(t, replacement.RecoverTranslationTargetMaintenanceTurn(t.Context()))
				var raw string
				require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, lane+"/verification", root).Scan(&raw))
				var result struct{ Outcome string }
				require.NoError(t, json.Unmarshal([]byte(raw), &result))
				return result.Outcome == "SOURCE_MISSING"
			}, 3*time.Second, 100*time.Millisecond, "restored locators must not silently certify absent native authority")
			found, _ = read()
			require.Equal(t, orphanUID.String(), found)
			var preserved string
			require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_namespace
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, orphanBirth, gocql.UUID(orphanUID)).Scan(&preserved))
			require.JSONEq(t, before, preserved, "inventory must preserve accepted retained content")
		})
		t.Run("retained primary capture remains unfinished on late change and failure", func(t *testing.T) {
			t.Cleanup(func() { set("product_variants_by_namespace", "annotations", nil) })
			scylla.RunMutationBeforeForTest(first, "verify-variant-retained-source-owner", func() {
				set("product_variants_by_namespace", "annotations", map[string]string{"accepted": "late"})
			})
			outcome, state := observe(t, 16, true)
			require.Equal(t, "SOURCE_UNVERIFIED", outcome)
			require.Empty(t, state)
			set("product_variants_by_namespace", "annotations", nil)
			scylla.FailMutationBeforeForTest(first, "verify-variant-retained-source-owner")
			outcome, state = observe(t, 16, true, true)
			require.Equal(t, "READ_FAILED", outcome)
			require.Empty(t, state)
			outcome, state = observe(t, 16, true)
			require.Equal(t, "UID_MATCH", outcome)
			require.Equal(t, "MATCH", state)
			restore := scylla.FailMutationAfterForTest(first, "advance-variant-claim-projection-verification")
			outcome, state = observe(t, 16, true, true)
			require.Equal(t, "UID_MATCH", outcome)
			require.Equal(t, "MATCH", state)
			restore()
			outcome, state = observe(t, 16, false)
			require.Equal(t, "UID_MATCH", outcome, "a fresh actor must recover persisted correspondence after acknowledgement loss")
			require.Equal(t, "MATCH", state)
		})
		t.Run("nullable and opaque status", func(t *testing.T) {
			set("product_variants_by_key", "status", "")
			outcome, _ := observe(t, 13, true)
			require.Equal(t, "SOURCE_MISMATCH", outcome, "null and empty storage cells are distinct")
			set("product_variants_by_namespace", "status", "")
			outcome, _ = observe(t, 13, true)
			require.Equal(t, "UID_MATCH", outcome)
			foreign := `{"foreign":{"integer":9007199254740993,"format":"retained"}}`
			for _, table := range []string{"product_variants_by_namespace", "product_variants_by_key"} {
				set(table, "status", foreign)
			}
			outcome, _ = observe(t, 13, true)
			require.Equal(t, "UID_MATCH", outcome, "matching foreign status remains opaque")
			set("product_variants_by_namespace", "status", `{"foreign": {"integer":9007199254740993,"format":"retained"}}`)
			outcome, _ = observe(t, 13, true)
			require.Equal(t, "SOURCE_MISMATCH", outcome, "accepted JSON text must not be reserialized")
			for _, table := range []string{"product_variants_by_namespace", "product_variants_by_key"} {
				set(table, "status", nil)
			}
		})
		t.Run("large integers remain exact", func(t *testing.T) {
			set("product_variants_by_key", "generation", int64(9007199254740993))
			set("product_variants_by_namespace", "generation", int64(9007199254740992))
			outcome, _ := observe(t, 13, true)
			require.Equal(t, "SOURCE_MISMATCH", outcome, "adjacent integers must not collapse through float64")
			set("product_variants_by_namespace", "generation", int64(9007199254740993))
			outcome, _ = observe(t, 13, true)
			require.Equal(t, "UID_MATCH", outcome)
			for _, table := range []string{"product_variants_by_namespace", "product_variants_by_key"} {
				set(table, "generation", int64(3))
			}
		})
		for _, mode := range []string{"changed", "disappeared", "appeared"} {
			t.Run("late original "+mode, func(t *testing.T) {
				if mode == "appeared" {
					remove()
				} else {
					seed()
				}
				scylla.RunMutationBeforeForTest(first, "verify-variant-uid-projection-owner", func() {
					switch mode {
					case "changed":
						set("product_variants_by_namespace", "body", "late accepted content")
					case "disappeared":
						remove()
					case "appeared":
						seed()
					}
				})
				outcome, state := observe(t, 13, true)
				require.Equal(t, "SOURCE_UNVERIFIED", outcome)
				require.Empty(t, state)
				seed()
				outcome, _ = observe(t, 13, true)
				require.Equal(t, "UID_MATCH", outcome, "a fresh actor must reprove retained correspondence")
			})
		}
	})
	t.Run("independent live domain evidence", func(t *testing.T) {
		require.NoError(t, session.Query(`DELETE FROM namespace_catalog_fences_by_uid WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
		outcome, _ := observe(t, 15, true)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome, "source/UID point correspondence does not prove Namespace ownership")
		require.NoError(t, session.Query(`INSERT INTO namespace_catalog_fences_by_uid (uid,epoch,pending) VALUES (?,5,0)`,
			gocql.UUID(namespaceUID)).Exec())
		outcome, state := observe(t, 15, true)
		require.Equal(t, "DOMAIN_MATCH", outcome)
		require.Equal(t, "MATCH", state)
		t.Run("late source work", func(t *testing.T) {
			changedFrozen := `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"changed-frozen"}`
			for _, change := range []struct {
				column string
				value  any
			}{
				{"mutation_intent", `{"version":99,"future":"domain source work"}`},
				{"pending_bucket", "future-pending-domain"},
				{"translation_retired", true},
				{"translation_retired", nil},
				{"kind", "FutureVariant"},
				{"kind", nil},
				{"api_version", "catalog.gitstore.dev/v99"},
				{"api_version", nil},
				{"translation_source_identity", `{`},
				{"translation_source_identity", `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"frozen","Canceled":true}`},
				{"translation_source_identity", `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"frozen","Invalidated":true}`},
				{"translation_source_identity", `{"NamespaceUID":"` + uuid.NewString() + `","WriteToken":"frozen"}`},
				{"translation_source_identity", `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":""}`},
				{"translation_source_identity", changedFrozen},
			} {
				t.Run(change.column, func(t *testing.T) {
					set := func(value any) {
						t.Helper()
						require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, change.column),
							value, namespace, birth, gocql.UUID(uid)).Exec())
					}
					clear := func() {
						switch change.column {
						case "translation_retired":
							set(false)
						case "kind":
							set("ProductVariant")
						case "api_version":
							set("catalog.gitstore.dev/v1beta1")
						case "translation_source_identity":
							set(frozen)
						default:
							set(nil)
						}
					}
					defer clear()
					mutated := false
					restore := scylla.RunMutationBeforeForTest(first, "verify-variant-projection-domain-current", func() {
						set(change.value)
						mutated = true
					})
					defer restore()
					outcome, state := observe(t, 15, true)
					restore()
					require.True(t, mutated)
					var raw string
					require.NoError(t, session.Query(fmt.Sprintf(`SELECT JSON %s FROM product_variants_by_key
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, change.column),
						namespace, birth, gocql.UUID(uid)).Scan(&raw))
					var actual map[string]any
					require.NoError(t, json.Unmarshal([]byte(raw), &actual))
					require.Equal(t, change.value, actual[change.column], "qualification must preserve late source work")
					clear()
					expected := "DOMAIN_UNVERIFIED"
					if change.column == "translation_source_identity" && change.value == changedFrozen {
						expected = "DOMAIN_CHANGED"
					}
					require.Equal(t, expected, outcome)
					require.Empty(t, state, "late source work cannot retain positive domain or source proof")
					outcome, state = observe(t, 15, true)
					require.Equal(t, "DOMAIN_MATCH", outcome)
					require.Equal(t, "MATCH", state)
				})
			}
		})
		t.Run("late UID evidence", func(t *testing.T) {
			for _, change := range []struct {
				name    string
				mutate  func() error
				restore func() error
			}{
				{"retired acceptance", func() error {
					return session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec()
				}, func() error {
					return session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec()
				}},
				{"missing acceptance", func() error {
					return session.Query(`DELETE FROM translation_target_tombstones_by_uid
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec()
				}, func() error {
					return session.Query(`INSERT INTO translation_target_tombstones_by_uid
						(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`,
						gocql.UUID(uid), namespace, birth).Exec()
				}},
				{"changed allocation", func() error {
					return session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`,
						uuid.NewString(), gocql.UUID(uid)).Exec()
				}, func() error {
					return session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`,
						initialFence, gocql.UUID(uid)).Exec()
				}},
				{"missing allocation", func() error {
					return session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Exec()
				}, func() error {
					return session.Query(`INSERT INTO product_variants_by_uid
						(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
						VALUES (?,?,?,?,?,?,?)`, gocql.UUID(uid), namespace, birth, gocql.UUID(namespaceUID),
						"variant", operation, initialFence).Exec()
				}},
			} {
				t.Run(change.name, func(t *testing.T) {
					defer func() { require.NoError(t, change.restore()) }()
					restore := scylla.RunMutationBeforeForTest(first, "verify-variant-projection-domain-current", func() {
						require.NoError(t, change.mutate())
					})
					defer restore()
					outcome, state := observe(t, 15, true)
					require.Equal(t, "SOURCE_UNVERIFIED", outcome)
					require.Empty(t, state, "late UID drift cannot retain positive source/domain evidence")
				})
			}
		})
		restore := scylla.FailMutationAfterForTest(first, "advance-variant-claim-projection-verification")
		observe(t, 15, true, true)
		restore()
		require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=1 WHERE uid=?`,
			gocql.UUID(namespaceUID)).Exec())
		namespaceHeld = true
		outcome, state = observe(t, 15, false)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome, "a saved domain match is not a lease")
		require.Empty(t, state)
		outcome, state = observe(t, 13, true)
		require.Equal(t, "UID_MATCH", outcome, "local UID correspondence remains independently meaningful")
		require.Equal(t, "MATCH", state)
		require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=0 WHERE uid=?`,
			gocql.UUID(namespaceUID)).Exec())
		namespaceHeld = false
		restore = scylla.RunMutationBeforeForTest(first, "verify-variant-projection-domain", func() {
			require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET epoch=6 WHERE uid=?`,
				gocql.UUID(namespaceUID)).Exec())
		})
		outcome, _ = observe(t, 15, true)
		restore()
		require.Equal(t, "DOMAIN_CHANGED", outcome)
		outcome, state = observe(t, 15, true)
		require.Equal(t, "DOMAIN_MATCH", outcome)
		require.Equal(t, "MATCH", state)
		restore = scylla.RunMutationBeforeForTest(first, "verify-variant-projection-domain", func() {
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version='8'
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		})
		outcome, _ = observe(t, 15, true)
		restore()
		require.Equal(t, "SOURCE_UNVERIFIED", outcome)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, version, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET watch_committed=false WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome)
		require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET watch_committed=true WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
		require.NoError(t, session.Query(`UPDATE namespaces_by_name SET uid=? WHERE name=?`, gocql.UUID(uuid.New()), namespace).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome)
		require.NoError(t, session.Query(`UPDATE namespaces_by_name SET uid=? WHERE name=?`, gocql.UUID(namespaceUID), namespace).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_MATCH", outcome)
		require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET deletion_timestamp=? WHERE uid=?`,
			birth, gocql.UUID(namespaceUID)).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_MATCH", outcome, "retained domain correspondence is not permission for new writes")
		require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET deletion_timestamp=null WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
		repository := uuid.New()
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, gocql.UUID(repository), namespace, birth, gocql.UUID(uid)).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome, "a missing Repository cannot supply ownership evidence")
		require.NoError(t, session.Query(`INSERT INTO repositories_by_uid (uid,namespace,resource_version) VALUES (?,?,'1')`,
			gocql.UUID(repository), namespace).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome, "metadata alone cannot replace native membership permission")
		source := datastore.ProductVariant{
			UID: uid.String(), Namespace: namespace, Name: "variant", CreationTimestamp: birth, RepositoryID: repository.String(),
		}
		require.NoError(t, scylla.SnapshotProductVariantNamespaceRepositoryMembershipForTest(t.Context(), first, 4, source, false)())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_MATCH", outcome)
		require.NoError(t, scylla.SnapshotProductVariantNamespaceRepositoryMembershipForTest(t.Context(), first, 5, source, true)())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome, "closed membership is not live ownership")
		require.NoError(t, scylla.SnapshotProductVariantNamespaceRepositoryMembershipForTest(t.Context(), first, 6, source, false)())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_MATCH", outcome)
		restore = scylla.RunMutationBeforeForTest(first, "verify-variant-projection-domain", func() {
			require.NoError(t, scylla.SnapshotProductVariantNamespaceRepositoryMembershipForTest(t.Context(), second, 7, source, false)())
		})
		outcome, _ = observe(t, 15, true)
		restore()
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome, "membership cannot exceed the observed Namespace epoch")
		require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET epoch=8 WHERE uid=?`,
			gocql.UUID(namespaceUID)).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_MATCH", outcome)
		require.NoError(t, session.Query(`UPDATE repositories_by_uid SET namespace='foreign' WHERE uid=?`, gocql.UUID(repository)).Exec())
		outcome, _ = observe(t, 15, true)
		require.Equal(t, "DOMAIN_UNVERIFIED", outcome)
		require.NoError(t, session.Query(`UPDATE repositories_by_uid SET namespace=? WHERE uid=?`, namespace, gocql.UUID(repository)).Exec())
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
	})
	for _, family := range []int{13, 14} {
		t.Run(fmt.Sprintf("live/%d", family), func(t *testing.T) {
			outcome, state := observe(t, family, true)
			require.Equal(t, "UID_MATCH", outcome)
			require.Equal(t, "MATCH", state)
		})
	}
	t.Run("lost observation acknowledgement", func(t *testing.T) {
		restore := scylla.FailMutationAfterForTest(first, "advance-variant-claim-projection-verification")
		outcome, state := observe(t, 13, true, true)
		restore()
		require.Equal(t, "UID_MATCH", outcome, "the fenced observation committed even though acknowledgement was lost")
		require.Equal(t, "MATCH", state)
		outcome, state = observe(t, 13, false)
		require.Equal(t, "UID_MATCH", outcome)
		require.Equal(t, "MATCH", state)
	})
	t.Run("unknown UID proof stays protected", func(t *testing.T) {
		var token int64
		require.NoError(t, session.Query(`SELECT token(uid) FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		const scope = "ProductVariantProjectionClaims"
		laneScope := fmt.Sprintf("%s/13/%02d", scope, shard)
		var original string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Scan(&original))
		var prior struct{ Work map[string]any }
		require.NoError(t, json.Unmarshal([]byte(original), &prior))
		write(laneScope, prior.Work)
		delete(prior.Work, "Claim")
		write(scope, prior.Work)
		future := strings.Replace(original, `"UID":{`, `"UID":{"Future":true,`, 1)
		require.NotEqual(t, original, future)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=?`, future, laneScope+"/verification", root).Exec())
		defer func() {
			assert.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
				WHERE scope=? AND namespace_uid=?`, original, laneScope+"/verification", root).Exec())
		}()
		require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
		var retained string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Scan(&retained))
		require.Equal(t, future, retained, "a future proof must not be overwritten or consumed")
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, laneScope, root).Scan(&retained))
		var lane struct{ Claim json.RawMessage }
		require.NoError(t, json.Unmarshal([]byte(retained), &lane))
		require.NotEqual(t, "null", string(lane.Claim))
	})
	t.Run("saved proof is not a lease", func(t *testing.T) {
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		for _, family := range []int{13, 14} {
			outcome, state := observe(t, family, false)
			require.Equal(t, "SOURCE_UNVERIFIED", outcome)
			require.Empty(t, state)
		}
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
	})
	t.Run("partial allocation", func(t *testing.T) {
		require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_operation_id=null WHERE uid=?`, gocql.UUID(uid)).Exec())
		outcome, state := observe(t, 13, true)
		require.Equal(t, "OWNER_INVALID", outcome)
		require.Empty(t, state)
		require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_operation_id=? WHERE uid=?`, operation, gocql.UUID(uid)).Exec())
	})
	t.Run("foreign allocation", func(t *testing.T) {
		t.Cleanup(func() {
			require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET namespace_uid=? WHERE uid=?`,
				gocql.UUID(namespaceUID), gocql.UUID(uid)).Exec())
		})
		require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET namespace_uid=? WHERE uid=?`,
			gocql.UUID(uuid.MustParse(uuid.NewString())), gocql.UUID(uid)).Exec())
		outcome, state := observe(t, 13, true)
		require.Equal(t, "SOURCE_UNVERIFIED", outcome, "allocation scope now fails the source UID guard before positive source qualification")
		require.Empty(t, state)
	})
	t.Run("source drift is not repair permission", func(t *testing.T) {
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_bucket=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		for _, family := range []int{13, 14} {
			outcome, state := observe(t, family, true)
			require.Equal(t, "SOURCE_UNVERIFIED", outcome)
			require.Empty(t, state)
		}
		var bucket *string
		require.NoError(t, session.Query(`SELECT namespace_bucket FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&bucket))
		require.Nil(t, bucket, "independent UID inventory must not repair or adopt source drift")
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_bucket=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespaceBucket, namespace, birth, gocql.UUID(uid)).Exec())
	})
	t.Run("retired correspondence", func(t *testing.T) {
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name='variant'`, namespaceUID.String()).Exec())
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET translation_retired=true,deletion_timestamp=?,
			namespace_bucket=null,global_bucket=null,parent_name_bucket=null WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			birth, namespace, birth, gocql.UUID(uid)).Exec())
		for _, family := range []int{13, 14} {
			outcome, state := observe(t, family, true)
			require.Equal(t, "UID_MATCH", outcome)
			require.Equal(t, "RETIRED_MATCH", state)
		}
		outcome, state := observe(t, 15, true)
		require.Equal(t, "DOMAIN_NOT_LIVE", outcome)
		require.Equal(t, "RETIRED_MATCH", state)
	})
	t.Run("canceled allocation", func(t *testing.T) {
		canceled := scylla.ProductVariantClaimOwnerForTest{
			VariantUID: uuid.NewString(), CreationTimestamp: birth, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
		}
		uid = uuid.MustParse(canceled.VariantUID)
		identity := datastore.ProductVariantIdentity{Namespace: namespace, Name: "never-published", UID: canceled.VariantUID}
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), identity.Name, false, canceled))
		sealed, err := scylla.SealProductVariantInitialSourceForTest(t.Context(), first, namespace, namespaceUID.String(), identity.Name, canceled)
		require.NoError(t, err)
		require.True(t, sealed)
		released, err := scylla.ReleaseCancelledProductVariantInitialClaimForTest(t.Context(), first, identity, namespaceUID.String(), identity.Name, false, canceled)
		require.NoError(t, err)
		require.True(t, released)
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
			(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
			VALUES (?,?,?,?,?,?,?)`, gocql.UUID(uid), namespace, birth, gocql.UUID(namespaceUID), identity.Name, canceled.OperationID, canceled.WriteFence).Exec())
		require.NoError(t, session.Query(`SELECT resource_version,write_fence FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&version, &fence))
		outcome, state := observe(t, 13, true)
		require.Equal(t, "UID_MATCH", outcome)
		require.Equal(t, "CANCELED_MATCH", state)
		outcome, state = observe(t, 15, true)
		require.Equal(t, "DOMAIN_NOT_LIVE", outcome)
		require.Equal(t, "CANCELED_MATCH", state)
		for _, mode := range []string{"changed allocation", "late acceptance receipt", "changed source"} {
			t.Run(mode, func(t *testing.T) {
				expected := "SOURCE_UNVERIFIED"
				if mode == "changed allocation" {
					expected = "OWNER_CHANGED"
				}
				restore := scylla.RunMutationBeforeForTest(first, "verify-variant-uid-projection-owner", func() {
					switch mode {
					case "changed allocation":
						require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_operation_id=? WHERE uid=?`, uuid.NewString(), gocql.UUID(uid)).Exec())
					case "late acceptance receipt":
						require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
							(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`, gocql.UUID(uid), namespace, birth).Exec())
					case "changed source":
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, uuid.NewString(), namespace, birth, gocql.UUID(uid)).Exec())
					}
				})
				defer restore()
				outcome, state := observe(t, 13, true)
				require.Equal(t, expected, outcome)
				require.Empty(t, state)
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_operation_id=? WHERE uid=?`, canceled.OperationID, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, version, namespace, birth, gocql.UUID(uid)).Exec())
			})
		}
		outcome, state = observe(t, 13, true)
		require.Equal(t, "UID_MATCH", outcome, "restored authority must converge without replacing the allocation")
		require.Equal(t, "CANCELED_MATCH", state)
	})
}

func TestProductVariantNativeProjectionCanceledSource(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace, namespaceUID := "canceled-"+uuid.NewString(), uuid.NewString()
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	identity := datastore.ProductVariantIdentity{Namespace: namespace, Name: "never-published", UID: owner.VariantUID}
	require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, identity.Name, false, owner))
	sealed, err := scylla.SealProductVariantInitialSourceForTest(t.Context(), first, namespace, namespaceUID, identity.Name, owner)
	require.NoError(t, err)
	require.True(t, sealed)
	released, err := scylla.ReleaseCancelledProductVariantInitialClaimForTest(t.Context(), first, identity, namespaceUID, identity.Name, false, owner)
	require.NoError(t, err)
	require.True(t, released)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	var generation struct{ Keyspace, Generation, Coverage, Phase string }
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), &generation))
		return generation.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	var token int64
	args := []any{namespace, owner.CreationTimestamp, gocql.UUID(uuid.MustParse(owner.VariantUID))}
	require.NoError(t, session.Query(`SELECT token(namespace,creation_timestamp,uid) FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, args...).Scan(&token))
	shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
	const scope = "ProductVariantProjectionForward"
	laneScope := fmt.Sprintf("%s/%02d", scope, shard)
	checkpoint := map[string]any{
		"Version": 1, "Keyspace": generation.Keyspace, "Generation": generation.Generation,
		"Coverage": generation.Coverage, "Shard": shard,
	}
	write := func(t *testing.T, scope string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
			(scope,namespace_uid,cursor) VALUES (?,?,?)`, scope, root, string(raw)).Exec())
	}
	type observation struct{ Outcome, ResourceVersion, WriteFence string }
	observe := func(t *testing.T, reset bool) observation {
		t.Helper()
		delete(checkpoint, "Pending")
		write(t, scope, checkpoint)
		checkpoint["Pending"] = map[string]any{"Namespace": namespace, "CreationTimestamp": owner.CreationTimestamp, "UID": owner.VariantUID}
		write(t, laneScope, checkpoint)
		if reset {
			require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Exec())
		}
		require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Scan(&raw))
		var result observation
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		return result
	}
	result := observe(t, true)
	require.Equal(t, "CANCELED_MATCH", result.Outcome, "a closed unpublished creation is negative authority, not a malformed resource")
	var raw string
	var version, fence, proof string
	require.NoError(t, session.Query(`SELECT resource_version,write_fence,translation_source_identity FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, args...).Scan(&version, &fence, &proof))
	require.Equal(t, version, result.ResourceVersion)
	require.Equal(t, fence, result.WriteFence)
	require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope=? AND namespace_uid=?`, laneScope, root).Scan(&raw))
	var saved struct{ Pending json.RawMessage }
	require.NoError(t, json.Unmarshal([]byte(raw), &saved))
	require.True(t, len(saved.Pending) == 0 || string(saved.Pending) == "null", "negative source proof must let bounded forward discovery progress")
	for _, mode := range []string{"native allocation", "legacy allocation", "foreign allocation", "live receipt", "retired receipt", "unknown marker", "changed seal", "late accepted receipt", "late allocation", "late name claim"} {
		t.Run(mode, func(t *testing.T) {
			uid := gocql.UUID(uuid.MustParse(owner.VariantUID))
			t.Cleanup(func() {
				assert.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, uid).Exec())
				assert.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid WHERE kind='ProductVariant' AND uid=?`, uid).Exec())
				assert.NoError(t, session.Query(`UPDATE product_variants_by_key SET write_fence=?,translation_source_identity=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, append([]any{fence, proof}, args...)...).Exec())
			})
			expected := "UID_UNVERIFIED"
			switch mode {
			case "native allocation", "foreign allocation":
				scopeUID := namespaceUID
				if mode == "foreign allocation" {
					scopeUID = uuid.NewString()
				} else {
					expected = "CANCELED_MATCH"
				}
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
					(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
					VALUES (?,?,?,?,?,?,?)`, uid, namespace, owner.CreationTimestamp, gocql.UUID(uuid.MustParse(scopeUID)),
					identity.Name, owner.OperationID, owner.WriteFence).Exec())
			case "legacy allocation":
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp)
					VALUES (?,?,?)`, uid, namespace, owner.CreationTimestamp).Exec())
			case "live receipt", "retired receipt":
				require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
					(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,?)`,
					uid, namespace, owner.CreationTimestamp, mode == "retired receipt").Exec())
			case "unknown marker":
				expected = "SOURCE_INVALID"
				unknown := strings.TrimSuffix(proof, "}") + `,"Unknown":true}`
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET translation_source_identity=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, append([]any{unknown}, args...)...).Exec())
			case "changed seal", "late accepted receipt", "late allocation", "late name claim":
				if mode == "changed seal" || mode == "late allocation" {
					expected = "SOURCE_CHANGED"
				} else if mode == "late name claim" {
					expected = "CLAIM_UNRELEASED"
					t.Cleanup(func() {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						_, err := scylla.ReleaseCancelledProductVariantInitialClaimForTest(ctx, first, identity, namespaceUID, identity.Name, false, owner)
						assert.NoError(t, err)
					})
				}
				restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-cancellation", func() {
					if mode == "changed seal" {
						next := uuid.NewString()
						nextProof := strings.Replace(proof, fence, next, 1)
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET write_fence=?,translation_source_identity=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, append([]any{next, nextProof}, args...)...).Exec())
					} else if mode == "late accepted receipt" {
						require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
							(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`,
							uid, namespace, owner.CreationTimestamp).Exec())
					} else if mode == "late allocation" {
						require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
							(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
							VALUES (?,?,?,?,?,?,?)`, uid, namespace, owner.CreationTimestamp, gocql.UUID(uuid.MustParse(namespaceUID)),
							identity.Name, owner.OperationID, owner.WriteFence).Exec())
					} else {
						require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, identity.Name, false, owner))
					}
				})
				defer restore()
			}
			result := observe(t, true)
			require.Equal(t, expected, result.Outcome)
			if expected != "CANCELED_MATCH" {
				require.Empty(t, result.ResourceVersion)
				require.Empty(t, result.WriteFence)
			}
			if mode == "late name claim" {
				var retained gocql.UUID
				require.NoError(t, session.Query(`SELECT uid FROM product_variant_names_by_key
					WHERE namespace=? AND name=?`, namespaceUID, identity.Name).Scan(&retained))
				require.Equal(t, uid, retained, "negative qualification must not release claim authority")
			}
		})
	}
	t.Run("saved cancellation is not a lease", func(t *testing.T) {
		require.Equal(t, "CANCELED_MATCH", observe(t, true).Outcome)
		uid := gocql.UUID(uuid.MustParse(owner.VariantUID))
		require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
			(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`,
			uid, namespace, owner.CreationTimestamp).Exec())
		t.Cleanup(func() {
			assert.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid
				WHERE kind='ProductVariant' AND uid=?`, uid).Exec())
		})
		worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		result := observe(t, false)
		require.Equal(t, "UID_UNVERIFIED", result.Outcome, "replacement actors must requalify saved negative observations")
		require.Empty(t, result.ResourceVersion)
		require.Empty(t, result.WriteFence)
	})
	delete(checkpoint, "Pending")
	other := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	require.Eventually(t, func() bool {
		write(t, scope, checkpoint)
		require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, laneScope+"/verification", root).Scan(&raw))
		var resumed observation
		require.NoError(t, json.Unmarshal([]byte(raw), &resumed))
		return resumed.Outcome == "CANCELED_MATCH"
	}, 5*time.Second, 20*time.Millisecond, "another actor must decode and repeat the negative proof after restoration")
}

func TestProductVariantNativeProjectionForwardVerification(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	namespace, namespaceUID, uid := "verify-"+uuid.NewString(), uuid.New(), uuid.New()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	fence := uuid.NewString()
	scope := datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceUID.String(), Kind: "metadata"}
	namespaceBucket := scylla.VariantDiscoveryBucketForTest(scope, gocql.UUID(uid))
	globalBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(uid))
	scope.Kind, scope.Parent = "parent-name", "not-created-yet"
	parentBucket := scylla.VariantDiscoveryBucketForTest(scope, gocql.UUID(uid))
	frozenIdentity := `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"frozen"}`
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
		(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
		translation_source_identity,translation_retired,write_fence,namespace_bucket,global_bucket,parent_name_bucket,spec,body,kind,api_version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace, gocql.UUID(namespaceUID), birth, gocql.UUID(uid), "variant", "7", int64(3),
		"not-created-yet", frozenIdentity, false, fence,
		namespaceBucket, globalBucket, parentBucket, `{"productRef":{"name":"not-created-yet"}}`, "accepted source",
		"ProductVariant", "catalog.gitstore.dev/v1beta1").Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
		gocql.UUID(uid), namespace, birth).Exec())
	require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
		(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,false)`, gocql.UUID(uid), namespace, birth).Exec())
	claimOwner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uid.String(), CreationTimestamp: birth, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, claimOwner))
	_, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, namespace, birth, uid.String())
	require.NoError(t, err, "the source fixture must satisfy existing private native source validation")
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scopeName = "ProductVariantProjectionForward"
	type candidate struct {
		Namespace         string
		CreationTimestamp time.Time
		UID               string
	}
	type checkpoint struct {
		Version                        int
		Keyspace, Generation, Coverage string
		Shard                          int
		Cursor                         []byte
		Pending                        *candidate
		Exhausted                      bool
		LastScan                       time.Time
	}
	var generation struct{ Phase string }
	require.Eventually(t, func() bool {
		err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), &generation))
		return generation.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	var token int64
	require.NoError(t, session.Query(`SELECT token(namespace,creation_timestamp,uid) FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&token))
	shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
	laneScope := fmt.Sprintf("%s/%02d", scopeName, shard)
	verificationScope := laneScope + "/verification"
	read := func(scope string, result any) string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&raw))
		require.NoError(t, json.Unmarshal([]byte(raw), result))
		return raw
	}
	replace := func(scope, before string, after any) {
		t.Helper()
		raw, err := json.Marshal(after)
		require.NoError(t, err)
		applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=? IF cursor=?`, string(raw), scope, root, before).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
	}
	turn := func() error {
		t.Helper()
		var anchor checkpoint
		before := read(scopeName, &anchor)
		anchor.Shard = shard
		replace(scopeName, before, anchor)
		return worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	require.NoError(t, turn())
	var lane checkpoint
	read(laneScope, &lane)
	require.NotNil(t, lane.Pending)
	savedCandidate := *lane.Pending
	discovered := lane
	sourceImage := func() string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT JSON * FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&raw))
		return raw
	}
	beforeSource := sourceImage()
	require.NoError(t, turn())
	read(laneScope, &lane)
	require.Nil(t, lane.Pending, "a positively checked source and its thin discovery keys must not park forever")
	type verification struct {
		Version                        int
		Keyspace, Generation, Coverage string
		Shard                          int
		Pending                        candidate
		Attempts                       int
		Outcome                        string
		CheckedAt, NextAttempt         time.Time
		ResourceVersion, WriteFence    string
	}
	var result verification
	read(verificationScope, &result)
	require.Equal(t, "MATCH", result.Outcome)
	require.Equal(t, "7", result.ResourceVersion)
	require.Equal(t, fence, result.WriteFence)
	require.Equal(t, savedCandidate, result.Pending)
	require.Equal(t, beforeSource, sourceImage(), "verification must never rewrite accepted authority")
	if lane.Exhausted {
		require.Equal(t, result.CheckedAt, lane.LastScan, "the pass delay starts after completing its last candidate")
	}
	expire := func() {
		t.Helper()
		before := read(verificationScope, &result)
		if result.Outcome != "MATCH" && result.Outcome != "RETIRED_MATCH" {
			delay := time.Second << (result.Attempts - 1)
			if result.Attempts >= 7 {
				delay = time.Minute
			}
			result.CheckedAt = time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
			result.NextAttempt = result.CheckedAt.Add(delay)
			replace(verificationScope, before, result)
		}
	}
	reset := func() {
		t.Helper()
		before := read(laneScope, &lane)
		replace(laneScope, before, discovered)
		expire()
	}
	t.Run("claim contributors require current exact source evidence", func(t *testing.T) {
		const inventoryScope = "ProductVariantProjectionClaims"
		type claimKey struct{ NamespaceUID, Value, Bucket string }
		type inventoryCheckpoint struct {
			Version                        int
			Keyspace, Generation, Coverage string
			Family, Shard                  int
			Cursor                         []byte
			Claim                          *claimKey
			Exhausted                      bool
			LastScan                       time.Time
		}
		var anchor inventoryCheckpoint
		read(inventoryScope, &anchor)
		originalAnchor := anchor
		defer func() {
			before := read(inventoryScope, &anchor)
			replace(inventoryScope, before, originalAnchor)
		}()
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace,name) FROM product_variant_names_by_key
			WHERE namespace=? AND name='variant'`, namespaceUID.String()).Scan(&token))
		claimShard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		activeShard := claimShard
		actor := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		claimTurn := func() error {
			t.Helper()
			before := read(inventoryScope, &anchor)
			anchor.Family, anchor.Shard = 8, activeShard
			replace(inventoryScope, before, anchor)
			return actor.RecoverTranslationTargetMaintenanceTurn(t.Context())
		}
		claimScope := fmt.Sprintf("%s/8/%02d", inventoryScope, claimShard)
		require.NoError(t, claimTurn())
		var discovered inventoryCheckpoint
		read(claimScope, &discovered)
		require.NotNil(t, discovered.Claim)
		require.Equal(t, "variant", discovered.Claim.Value)
		require.NoError(t, claimTurn())
		type contributorObservation struct {
			Outcome, OwnerDigest string
			Contributor          *struct {
				Source                      candidate
				ResourceVersion, WriteFence string
				Retired                     bool
			}
		}
		var observed contributorObservation
		read(claimScope+"/verification", &observed)
		require.Equal(t, "CONTRIBUTOR_MATCH", observed.Outcome)
		require.NotNil(t, observed.Contributor)
		require.Equal(t, savedCandidate, observed.Contributor.Source)
		require.Equal(t, "7", observed.Contributor.ResourceVersion)
		require.Equal(t, fence, observed.Contributor.WriteFence)
		rewind := func() {
			t.Helper()
			var current inventoryCheckpoint
			before := read(claimScope, &current)
			current.Claim = discovered.Claim
			replace(claimScope, before, current)
		}
		due := func() {
			t.Helper()
			var retry map[string]any
			before := read(claimScope+"/verification", &retry)
			checked, err := time.Parse(time.RFC3339Nano, retry["CheckedAt"].(string))
			require.NoError(t, err)
			next, err := time.Parse(time.RFC3339Nano, retry["NextAttempt"].(string))
			require.NoError(t, err)
			past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
			retry["CheckedAt"], retry["NextAttempt"] = past, past.Add(next.Sub(checked))
			replace(claimScope+"/verification", before, retry)
		}
		rewind()
		restore := scylla.FailMutationAfterForTest(second, "advance-variant-claim-projection-verification")
		err := claimTurn()
		restore()
		require.ErrorContains(t, err, "injected failure")
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		actor = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		require.NoError(t, claimTurn())
		read(claimScope+"/verification", &observed)
		require.Equal(t, "SOURCE_UNVERIFIED", observed.Outcome)
		require.Nil(t, observed.Contributor)
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		due()
		require.NoError(t, claimTurn())
		rewind()
		restore = scylla.RunMutationBeforeForTest(first, "verify-variant-contributor-owner", func() {
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		})
		err = claimTurn()
		restore()
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		read(claimScope+"/verification", &observed)
		require.Equal(t, "SOURCE_UNVERIFIED", observed.Outcome, "final UID/source qualification must follow the reverse owner proof")
		require.Nil(t, observed.Contributor)
		due()
		require.NoError(t, claimTurn())
		for _, fault := range []struct {
			name, outcome string
			write         func(bool)
		}{
			{"captured source version", "SOURCE_UNVERIFIED", func(corrupt bool) {
				version := "7"
				if corrupt {
					version = "8"
				}
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, version, namespace, birth, gocql.UUID(uid)).Exec())
			}},
			{"captured claim owner", "OWNER_CHANGED", func(corrupt bool) {
				currentFence := claimOwner.WriteFence
				if corrupt {
					currentFence = uuid.NewString()
				}
				require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET write_fence=?
					WHERE namespace=? AND name='variant'`, currentFence, namespaceUID.String()).Exec())
			}},
		} {
			t.Run(fault.name, func(t *testing.T) {
				rewind()
				restore := scylla.RunMutationBeforeForTest(first, "verify-variant-contributor-owner", func() { fault.write(true) })
				err := claimTurn()
				restore()
				fault.write(false)
				require.NoError(t, err)
				read(claimScope+"/verification", &observed)
				require.Equal(t, fault.outcome, observed.Outcome)
				require.Nil(t, observed.Contributor)
				due()
				require.NoError(t, claimTurn())
			})
		}
		for {
			alias := "unassigned-" + uuid.NewString()
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), alias, false, claimOwner))
			require.NoError(t, session.Query(`SELECT token(namespace,name) FROM product_variant_names_by_key
				WHERE namespace=? AND name=?`, namespaceUID.String(), alias).Scan(&token))
			activeShard = int((uint64(token) ^ (uint64(1) << 63)) >> 58)
			if activeShard == claimShard {
				require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name=?`, namespaceUID.String(), alias).Exec())
				continue
			}
			require.NoError(t, claimTurn())
			require.NoError(t, claimTurn())
			aliasScope := fmt.Sprintf("%s/8/%02d", inventoryScope, activeShard)
			read(aliasScope+"/verification", &observed)
			require.Equal(t, "SOURCE_MISMATCH", observed.Outcome, "same UID/birth is insufficient when the source does not assign this key")
			require.Nil(t, observed.Contributor)
			require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name=?`, namespaceUID.String(), alias).Exec())
			break
		}
		require.Equal(t, beforeSource, sourceImage(), "contributor qualification preserves accepted source")
	})
	checkContributor := func(family int, value, parent, outcome string, retired bool) {
		t.Helper()
		const inventoryScope = "ProductVariantProjectionClaims"
		var anchor map[string]any
		read(inventoryScope, &anchor)
		original := make(map[string]any, len(anchor))
		for key, value := range anchor {
			original[key] = value
		}
		defer func() {
			before := read(inventoryScope, &anchor)
			replace(inventoryScope, before, original)
		}()
		var token int64
		query := session.Query(`SELECT token(namespace,sku) FROM product_variant_skus_by_key
			WHERE namespace=? AND sku=?`, namespaceUID.String(), value)
		if family == 10 {
			query = session.Query(`SELECT token(namespace_uid,product_uid,combination_hash)
				FROM product_variant_combinations_by_key WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
				gocql.UUID(namespaceUID), gocql.UUID(uuid.MustParse(parent)), value)
		}
		require.NoError(t, query.Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		scope := fmt.Sprintf("%s/%d/%02d", inventoryScope, family, shard)
		var prior string
		err := session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&prior)
		if err == nil {
			var lane map[string]any
			require.NoError(t, json.Unmarshal([]byte(prior), &lane))
			lane["Claim"], lane["Cursor"], lane["Exhausted"], lane["LastScan"] = nil, nil, false, time.Time{}
			replace(scope, prior, lane)
		} else {
			require.ErrorIs(t, err, gocql.ErrNotFound)
		}
		err = session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope+"/verification", root).Scan(&prior)
		if err == nil {
			var observation map[string]any
			require.NoError(t, json.Unmarshal([]byte(prior), &observation))
			if attempts := observation["Attempts"].(float64); attempts > 0 {
				checked, err := time.Parse(time.RFC3339Nano, observation["CheckedAt"].(string))
				require.NoError(t, err)
				next, err := time.Parse(time.RFC3339Nano, observation["NextAttempt"].(string))
				require.NoError(t, err)
				past := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
				observation["CheckedAt"], observation["NextAttempt"] = past, past.Add(next.Sub(checked))
				replace(scope+"/verification", prior, observation)
			}
		} else {
			require.ErrorIs(t, err, gocql.ErrNotFound)
		}
		for range 2 {
			before := read(inventoryScope, &anchor)
			anchor["Family"], anchor["Shard"] = family, shard
			replace(inventoryScope, before, anchor)
			require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		}
		var observed struct {
			Outcome     string
			Contributor *struct {
				Source                      candidate
				ResourceVersion, WriteFence string
				Retired                     bool
			}
		}
		read(scope+"/verification", &observed)
		require.Equal(t, outcome, observed.Outcome)
		if outcome == "CONTRIBUTOR_MATCH" {
			require.NotNil(t, observed.Contributor)
			require.Equal(t, savedCandidate, observed.Contributor.Source)
			require.Equal(t, "7", observed.Contributor.ResourceVersion)
			require.Equal(t, fence, observed.Contributor.WriteFence)
			require.Equal(t, retired, observed.Contributor.Retired)
		} else {
			require.Nil(t, observed.Contributor)
		}
	}
	t.Run("source match requires its assigned name claim", func(t *testing.T) {
		require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key
			WHERE namespace=? AND name='variant'`, namespaceUID.String()).Exec())
		defer func() {
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, claimOwner))
			reset()
			require.NoError(t, turn())
		}()
		reset()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_MISSING", result.Outcome)
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending, "thin source views cannot substitute for authoritative claim ownership")
	})
	t.Run("claim owner and actual view correspondence", func(t *testing.T) {
		current, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, namespaceUID.String(), "variant", false)
		require.NoError(t, err)
		bucket := *current.DiscoveryBucket
		for _, fault := range []struct {
			column       string
			value, valid any
		}{
			{"uid", gocql.UUID(uuid.New()), gocql.UUID(uid)},
			{"creation_timestamp", birth.Add(time.Second), birth},
			{"claim_bucket", "foreign", bucket},
			{"claim_bucket", nil, bucket},
			{"write_fence", nil, claimOwner.WriteFence},
		} {
			t.Run(fault.column+fmt.Sprint(fault.value), func(t *testing.T) {
				write := func(value any) {
					t.Helper()
					require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variant_names_by_key SET %s=?
						WHERE namespace=? AND name='variant'`, fault.column), value, namespaceUID.String()).Exec())
				}
				write(fault.value)
				reset()
				image := sourceImage()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "CLAIM_MISMATCH", result.Outcome)
				require.Equal(t, image, sourceImage())
				write(fault.valid)
				expire()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "MATCH", result.Outcome)
			})
		}
		reset()
		restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-claim-view", func() {
			require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET claim_bucket=null
				WHERE namespace=? AND name='variant'`, namespaceUID.String()).Exec())
		})
		err = turn()
		restore()
		require.NoError(t, err)
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_VIEW_MISSING", result.Outcome, "a saved owner cannot replace an actual thin-key check")
		require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET claim_bucket=?
			WHERE namespace=? AND name='variant'`, bucket, namespaceUID.String()).Exec())
		expire()
		require.NoError(t, turn())
	})
	t.Run("assigned SKU and changed claim observations", func(t *testing.T) {
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET sku='assigned',
			spec='{"productRef":{"name":"not-created-yet"},"sku":"assigned"}'
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		defer func() {
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET sku=null,
				spec='{"productRef":{"name":"not-created-yet"}}'
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			require.NoError(t, session.Query(`DELETE FROM product_variant_skus_by_key
				WHERE namespace=? AND sku='assigned'`, namespaceUID.String()).Exec())
			reset()
			require.NoError(t, turn())
		}()
		reset()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_MISSING", result.Outcome)
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "assigned", true, claimOwner))
		expire()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome)
		checkContributor(9, "assigned", "", "CONTRIBUTOR_MATCH", false)
		foreign := gocql.UUID(uuid.New())
		require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET uid=?
			WHERE namespace=? AND sku='assigned'`, foreign, namespaceUID.String()).Exec())
		reset()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_MISMATCH", result.Outcome)
		var actual gocql.UUID
		require.NoError(t, session.Query(`SELECT uid FROM product_variant_skus_by_key
			WHERE namespace=? AND sku='assigned'`, namespaceUID.String()).Scan(&actual))
		require.Equal(t, foreign, actual, "verification cannot clear a foreign claim winner")
		require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET uid=?
			WHERE namespace=? AND sku='assigned'`, gocql.UUID(uid), namespaceUID.String()).Exec())
		reset()
		restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-claims", func() {
			require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET write_fence=?
				WHERE namespace=? AND sku='assigned'`, uuid.NewString(), namespaceUID.String()).Exec())
		})
		err := turn()
		restore()
		require.NoError(t, err)
		read(verificationScope, &result)
		require.Equal(t, "SOURCE_CHANGED", result.Outcome)
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending)
		expire()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome, "a later stable claim fence can be requalified without rewriting source")
		reset()
		restore = scylla.RunMutationBeforeForTest(second, "verify-variant-projection-claims", func() {
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		})
		err = turn()
		restore()
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		require.NoError(t, err)
		read(verificationScope, &result)
		require.Equal(t, "UID_UNVERIFIED", result.Outcome, "UID qualification must bracket the complete claim proof")
		expire()
		require.NoError(t, turn())
	})
	t.Run("assigned combination requires its claim", func(t *testing.T) {
		parent := uuid.NewString()
		canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "red"}})
		require.NoError(t, err)
		bucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Kind: "product-uid", Namespace: namespace, NamespaceUID: namespaceUID.String(), Parent: parent,
		}, gocql.UUID(uid))
		owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","uid":"` + parent + `","name":"not-created-yet"}]`
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?,parent_uid_bucket=?,combination_hash=?,
			spec='{"productRef":{"name":"not-created-yet"},"selectedOptions":[{"optionKey":"color","valueKey":"red"}]}'
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, owners, bucket, canonical.Hash, namespace, birth, gocql.UUID(uid)).Exec())
		defer func() {
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=null,parent_uid_bucket=null,combination_hash=null,
				spec='{"productRef":{"name":"not-created-yet"}}',translation_retired=false,deletion_timestamp=null,finalizers=null,
				namespace_bucket=?,global_bucket=?,parent_name_bucket=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				namespaceBucket, globalBucket, parentBucket, namespace, birth, gocql.UUID(uid)).Exec())
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, claimOwner))
			require.NoError(t, session.Query(`DELETE FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
				gocql.UUID(namespaceUID), gocql.UUID(uuid.MustParse(parent)), canonical.Hash).Exec())
			reset()
			require.NoError(t, turn())
		}()
		reset()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_MISSING", result.Outcome)
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending)
		require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespaceUID.String(), parent, canonical, claimOwner))
		expire()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome)
		checkContributor(10, canonical.Hash, parent, "CONTRIBUTOR_MATCH", false)
		claim, err := scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespaceUID.String(), parent, canonical.Hash)
		require.NoError(t, err)
		claimBucket := *claim.Owner.DiscoveryBucket
		write := func(column string, value any) {
			t.Helper()
			require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variant_combinations_by_key SET %s=?
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, column), value,
				gocql.UUID(namespaceUID), gocql.UUID(uuid.MustParse(parent)), canonical.Hash).Exec())
		}
		for _, fault := range []struct {
			column       string
			value, valid any
		}{
			{"variant_uid", gocql.UUID(uuid.New()), gocql.UUID(uid)},
			{"creation_timestamp", birth.Add(time.Second), birth},
			{"canonical_bytes", []byte("corrupt"), canonical.Bytes},
			{"operation_id", "pv-claim-closed/v1/" + claimOwner.OperationID, claimOwner.OperationID},
		} {
			t.Run(fault.column, func(t *testing.T) {
				write(fault.column, fault.value)
				reset()
				image := sourceImage()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "CLAIM_MISMATCH", result.Outcome)
				require.Equal(t, image, sourceImage())
				write(fault.column, fault.valid)
				expire()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "MATCH", result.Outcome)
			})
		}
		reset()
		restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-combination-view", func() {
			write("claim_bucket", nil)
		})
		err = turn()
		restore()
		require.NoError(t, err)
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_VIEW_MISSING", result.Outcome)
		write("claim_bucket", claimBucket)
		reset()
		restore = scylla.RunMutationBeforeForTest(second, "verify-variant-projection-claims", func() {
			write("write_fence", uuid.NewString())
		})
		err = turn()
		restore()
		require.NoError(t, err)
		read(verificationScope, &result)
		require.Equal(t, "SOURCE_CHANGED", result.Outcome)
		expire()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome)

		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET translation_retired=true,
			deletion_timestamp=?,finalizers=?,namespace_bucket=null,global_bucket=null,parent_name_bucket=null,
			parent_uid_bucket=null,pending_bucket=null WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			birth.Add(time.Second), []string{datastore.ProductVariantForegroundDeletionFinalizer}, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key
			WHERE namespace=? AND name='variant'`, namespaceUID.String()).Exec())
		retained := sourceImage()
		reset()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_MISMATCH", result.Outcome, "a retired source cannot certify its old positive combination")
		checkContributor(10, canonical.Hash, parent, "SOURCE_UNVERIFIED", true)
		write("operation_id", "pv-claim-closed/v1/"+claimOwner.OperationID)
		expire()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "RETIRED_MATCH", result.Outcome, "the exact owned negative permission closes the old claim")
		require.Equal(t, retained, sourceImage())
		checkContributor(10, canonical.Hash, parent, "CONTRIBUTOR_MATCH", true)
		require.NoError(t, session.Query(`DELETE FROM product_variant_combinations_by_key
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
			gocql.UUID(namespaceUID), gocql.UUID(uuid.MustParse(parent)), canonical.Hash).Exec())
		reset()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "CLAIM_MISSING", result.Outcome, "retirement cannot manufacture a missing negative permission")
		replacement := scylla.ProductVariantClaimOwnerForTest{
			VariantUID: uuid.NewString(), CreationTimestamp: birth.Add(time.Second), OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
		}
		require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespaceUID.String(), parent, canonical, replacement))
		expire()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "RETIRED_MATCH", result.Outcome, "a stable replacement claimant is not owned by the retired source")
		actual, err := scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespaceUID.String(), parent, canonical.Hash)
		require.NoError(t, err)
		require.Equal(t, replacement.VariantUID, actual.Owner.VariantUID)
		require.Equal(t, retained, sourceImage(), "verification cannot rewrite or purge the retained accepted source")
		checkContributor(10, canonical.Hash, parent, "SOURCE_MISSING", false)
	})
	for _, fault := range []struct {
		name, column string
		valid, value any
	}{
		{"missing kind", "kind", "ProductVariant", nil},
		{"foreign kind", "kind", "ProductVariant", "Product"},
		{"missing API version", "api_version", "catalog.gitstore.dev/v1beta1", nil},
		{"unsupported API version", "api_version", "catalog.gitstore.dev/v1beta1", "catalog.gitstore.dev/v999"},
		{"unknown retirement", "translation_retired", false, nil},
		{"missing source token", "translation_source_identity", frozenIdentity,
			`{"NamespaceUID":"` + namespaceUID.String() + `"}`},
		{"canceled live source", "translation_source_identity", frozenIdentity,
			`{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"frozen","Canceled":true}`},
		{"invalidated live source", "translation_source_identity", frozenIdentity,
			`{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"frozen","Invalidated":true}`},
	} {
		t.Run(fault.name, func(t *testing.T) {
			write := func(value any) {
				t.Helper()
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET `+fault.column+`=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, value, namespace, birth, gocql.UUID(uid)).Exec())
			}
			defer func() {
				write(fault.valid)
				reset()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "MATCH", result.Outcome)
			}()
			write(fault.value)
			before := sourceImage()
			reset()
			require.NoError(t, turn())
			read(verificationScope, &result)
			require.Equal(t, "SOURCE_INVALID", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			require.Equal(t, before, sourceImage(), "verification must retain incompatible authority without rewriting it")
		})
	}
	for _, after := range []bool{false, true} {
		reset()
		prior := read(verificationScope, &result)
		restore := scylla.FailMutationBeforeForTest(second, "advance-variant-projection-forward-verification")
		if after {
			restore()
			restore = scylla.FailMutationAfterForTest(second, "advance-variant-projection-forward-verification")
		}
		err := turn()
		restore()
		require.ErrorContains(t, err, "injected failure")
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending, "a candidate stays durable until its observation is saved and acknowledged")
		current := read(verificationScope, &result)
		if !after {
			require.Equal(t, prior, current)
		}
		require.NoError(t, turn())
		read(laneScope, &lane)
		require.Nil(t, lane.Pending, "a lost verification acknowledgement must be safely rechecked")
	}
	for _, after := range []bool{false, true} {
		reset()
		restore := scylla.FailMutationBeforeForTest(second, "advance-variant-projection-forward-lane")
		if after {
			restore()
			restore = scylla.FailMutationAfterForTest(second, "advance-variant-projection-forward-lane")
		}
		err := turn()
		restore()
		require.ErrorContains(t, err, "injected failure")
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome)
		read(laneScope, &lane)
		if after {
			require.Nil(t, lane.Pending, "a lost consumption acknowledgement cannot recreate completed work")
		} else {
			require.Equal(t, &savedCandidate, lane.Pending)
			require.NoError(t, turn())
			read(laneScope, &lane)
			require.Nil(t, lane.Pending)
		}
	}
	t.Run("protected retry and eventual recovery", func(t *testing.T) {
		reset()
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_bucket=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		heldSource := sourceImage()
		for attempt := 1; attempt <= 8; attempt++ {
			expire()
			require.NoError(t, turn())
			read(verificationScope, &result)
			require.Equal(t, "BUCKET_MISMATCH", result.Outcome)
			require.Equal(t, min(attempt, 7), result.Attempts)
			require.Empty(t, result.ResourceVersion)
			require.Empty(t, result.WriteFence)
			delay := time.Second << (result.Attempts - 1)
			if result.Attempts >= 7 {
				delay = time.Minute
			}
			require.Equal(t, delay, result.NextAttempt.Sub(result.CheckedAt))
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
		}
		held := read(verificationScope, &result)
		restore := scylla.FailMutationBeforeForTest(second, "verify-variant-projection-forward-source")
		err := turn()
		restore()
		require.NoError(t, err, "persisted backoff must not retry storage early")
		require.Equal(t, held, read(verificationScope, &result))
		require.Equal(t, heldSource, sourceImage(), "a discrepancy cannot authorize rewriting source or lifecycle authority")
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_bucket=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespaceBucket, namespace, birth, gocql.UUID(uid)).Exec())
		expire()
		require.NoError(t, turn())
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome)
		require.Zero(t, result.Attempts)
	})
	t.Run("retry clock regression", func(t *testing.T) {
		reset()
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_bucket=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, turn())
		before := read(verificationScope, &result)
		result.CheckedAt = time.Now().UTC().Truncate(time.Millisecond).Add(30 * time.Second)
		result.NextAttempt = result.CheckedAt.Add(time.Second)
		replace(verificationScope, before, result)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_bucket=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespaceBucket, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, turn())
		read(laneScope, &lane)
		require.Nil(t, lane.Pending, "a backwards clock cannot extend a saved retry delay")
	})
	t.Run("unknown retry evidence", func(t *testing.T) {
		reset()
		before := read(verificationScope, &result)
		foreign := result
		foreign.Version = 99
		replace(verificationScope, before, foreign)
		var ignored map[string]any
		unknown := read(verificationScope, &ignored)
		require.ErrorIs(t, turn(), datastore.ErrRepairRequired)
		require.Equal(t, unknown, read(verificationScope, &ignored))
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending)
		replace(verificationScope, unknown, result)
	})
	t.Run("actual missing view key", func(t *testing.T) {
		reset()
		restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-view", func() {
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET global_bucket=null
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		})
		err := turn()
		restore()
		require.NoError(t, err)
		read(verificationScope, &result)
		require.Equal(t, "VIEW_MISSING", result.Outcome, "check the actual thin view rather than just its base bucket")
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET global_bucket=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, globalBucket, namespace, birth, gocql.UUID(uid)).Exec())
		expire()
		require.NoError(t, turn())
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
	})
	t.Run("durable failed read", func(t *testing.T) {
		reset()
		restore := scylla.FailMutationBeforeForTest(second, "verify-variant-projection-forward-source")
		err := turn()
		restore()
		require.ErrorContains(t, err, "injected failure")
		read(verificationScope, &result)
		require.Equal(t, "READ_FAILED", result.Outcome)
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending)
		expire()
		require.NoError(t, turn())
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
	})
	t.Run("captured verification actors", func(t *testing.T) {
		reset()
		restore := scylla.RunMutationBeforeForTest(second, "advance-variant-projection-forward-verification", func() {
			other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		})
		err := turn()
		restore()
		require.ErrorIs(t, err, datastore.ErrConflict)
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
	})
	t.Run("contention cannot hide failed verification", func(t *testing.T) {
		reset()
		restoreFailure := scylla.FailMutationBeforeForTest(second, "verify-variant-projection-forward-source")
		restoreRace := scylla.RunMutationBeforeForTest(second, "advance-variant-projection-forward-verification", func() {
			other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		})
		err := turn()
		restoreRace()
		restoreFailure()
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.ErrorContains(t, err, "injected failure", "a competing positive observation cannot mask the failed reader")
		read(laneScope, &lane)
		require.Nil(t, lane.Pending, "the failed observer cannot overwrite the winning actor's progress")
	})
	t.Run("source changes during verification", func(t *testing.T) {
		reset()
		changedFence := uuid.NewString()
		restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-source", func() {
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version='8',write_fence=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, changedFence, namespace, birth, gocql.UUID(uid)).Exec())
		})
		err := turn()
		restore()
		require.NoError(t, err)
		read(verificationScope, &result)
		require.Equal(t, "SOURCE_CHANGED", result.Outcome)
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending)
		expire()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome)
		require.Equal(t, "8", result.ResourceVersion)
		require.Equal(t, changedFence, result.WriteFence)
	})
	t.Run("old generation retry is not current work", func(t *testing.T) {
		reset()
		before := read(verificationScope, &result)
		currentGeneration := result.Generation
		result.Generation, result.Outcome, result.Attempts = uuid.NewString(), "BUCKET_MISMATCH", 7
		result.ResourceVersion, result.WriteFence = "", ""
		result.CheckedAt = time.Now().UTC().Truncate(time.Millisecond)
		result.NextAttempt = result.CheckedAt.Add(time.Minute)
		replace(verificationScope, before, result)
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, currentGeneration, result.Generation)
		require.Equal(t, "MATCH", result.Outcome, "an older generation's retry neither delays nor certifies the current generation")
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
	})
	t.Run("live source discovery repair", func(t *testing.T) {
		require.NoError(t, session.Query(`UPDATE product_variants_by_key
			SET api_version='catalog.gitstore.dev/v1beta1',kind='ProductVariant'
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`INSERT INTO namespaces_by_name (name,uid) VALUES (?,?)`,
			namespace, gocql.UUID(namespaceUID)).Exec())
		require.NoError(t, session.Query(`INSERT INTO namespaces_by_uid (uid,name,watch_committed) VALUES (?,?,true)`,
			gocql.UUID(namespaceUID), namespace).Exec())
		require.NoError(t, session.Query(`INSERT INTO namespace_catalog_fences_by_uid (uid,epoch,pending) VALUES (?,0,0)`,
			gocql.UUID(namespaceUID)).Exec())
		owner := claimOwner
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, owner))
		authorityImage := func() map[string]any {
			t.Helper()
			var image map[string]any
			require.NoError(t, json.Unmarshal([]byte(sourceImage()), &image))
			for _, column := range []string{"namespace_bucket", "global_bucket", "parent_name_bucket", "parent_uid_bucket"} {
				delete(image, column)
			}
			return image
		}
		before := authorityImage()
		reset()
		require.NoError(t, session.Query(`UPDATE product_variants_by_key
			SET namespace_bucket=null,global_bucket='wrong',parent_name_bucket=null,parent_uid_bucket='stale-binding'
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		staleKeys := []struct{ table, column, bucket string }{
			{"product_variants_by_global", "global_bucket", "wrong"},
			{"product_variants_by_product_uid", "parent_uid_bucket", "stale-binding"},
		}
		staleKey := func(table, column, bucket string) error {
			var found gocql.UUID
			return session.Query(fmt.Sprintf(`SELECT uid FROM %s
				WHERE %s=? AND creation_timestamp=? AND uid=? AND namespace=?`, table, column),
				bucket, birth, gocql.UUID(uid), namespace).Scan(&found)
		}
		for _, key := range staleKeys {
			require.NoError(t, staleKey(key.table, key.column, key.bucket), "the fault must create an actual stale thin key")
		}
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome, "verified unbound discovery drift must converge through the ordinary worker")
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
		require.Equal(t, before, authorityImage(), "repair changes only derived buckets, not accepted source or lifecycle authority")
		var actualNamespace, actualGlobal, actualParent string
		var actualUID *string
		require.NoError(t, session.Query(`SELECT namespace_bucket,global_bucket,parent_name_bucket,parent_uid_bucket
			FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			namespace, birth, gocql.UUID(uid)).Scan(&actualNamespace, &actualGlobal, &actualParent, &actualUID))
		require.Equal(t, namespaceBucket, actualNamespace)
		require.Equal(t, globalBucket, actualGlobal)
		require.Equal(t, parentBucket, actualParent)
		require.Nil(t, actualUID, "unbound repair must remove stale derived binding discovery without inventing a binding")
		for _, key := range staleKeys {
			require.ErrorIs(t, staleKey(key.table, key.column, key.bucket), gocql.ErrNotFound,
				"repair must remove actual stale keys as well as publish the expected thin keys")
		}
		drift := func(t *testing.T) {
			t.Helper()
			reset()
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_bucket=null
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		}
		held := func(t *testing.T, outcome, image string) {
			t.Helper()
			read(verificationScope, &result)
			require.Equal(t, outcome, result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			require.Equal(t, image, sourceImage(), "failed proof or captured CAS cannot alter source discovery")
		}
		recover := func(t *testing.T) {
			t.Helper()
			before := authorityImage()
			expire()
			require.NoError(t, turn())
			read(verificationScope, &result)
			require.Equal(t, "MATCH", result.Outcome)
			read(laneScope, &lane)
			require.Nil(t, lane.Pending)
			require.Equal(t, before, authorityImage())
		}
		captureMissingRead := func(t *testing.T) func() {
			t.Helper()
			missed := false
			restoreMiss := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-view", func() {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET global_bucket=null
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			})
			restoreResult := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-view-result", func() {
				require.ErrorIs(t, staleKey("product_variants_by_global", "global_bucket", globalBucket), gocql.ErrNotFound)
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET global_bucket=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, globalBucket, namespace, birth, gocql.UUID(uid)).Exec())
				missed = true
			})
			return func() {
				restoreResult()
				restoreMiss()
				require.True(t, missed, "the native missing read must precede restoration of the matching bucket")
			}
		}
		t.Run("refresh missing thin keys with matching source buckets", func(t *testing.T) {
			reset()
			image := sourceImage()
			restoreRead := captureMissingRead(t)
			refreshed := false
			restoreRefresh := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
				refreshed = true
				require.Equal(t, image, sourceImage(), "the refresh must begin from matching source buckets")
			})
			cleared := false
			restoreCleared := scylla.RunMutationBeforeForTest(second, "refresh-variant-projection-view-cleared", func() {
				cleared = true
				for _, view := range []struct{ table, column, bucket string }{
					{"product_variants_by_global", "global_bucket", globalBucket},
					{"product_variants_by_namespace_v2", "namespace_bucket", namespaceBucket},
					{"product_variants_by_parent_name", "parent_name_bucket", parentBucket},
				} {
					require.ErrorIs(t, staleKey(view.table, view.column, view.bucket), gocql.ErrNotFound,
						"the refresh must drive actual synchronous view deletion before restoring keys")
				}
				require.Equal(t, before, authorityImage())
			})
			err := turn()
			restoreCleared()
			restoreRefresh()
			restoreRead()
			require.NoError(t, err)
			read(verificationScope, &result)
			require.Equal(t, "MATCH", result.Outcome, "a missing thin read with unchanged authority must not remain held forever")
			require.True(t, refreshed)
			require.True(t, cleared)
			require.Equal(t, image, sourceImage(), "refresh cannot change any accepted source or lifecycle value")
			read(laneScope, &lane)
			require.Nil(t, lane.Pending)
		})
		t.Run("lost refresh clear acknowledgement resumes on another actor", func(t *testing.T) {
			reset()
			restoreFailure := scylla.FailMutationAfterForTest(second, "repair-variant-projection-live")
			restoreRead := captureMissingRead(t)
			err := turn()
			restoreRead()
			restoreFailure()
			require.ErrorContains(t, err, "injected failure")
			require.Equal(t, before, authorityImage())
			require.ErrorIs(t, staleKey("product_variants_by_global", "global_bucket", globalBucket), gocql.ErrNotFound)
			held(t, "READ_FAILED", sourceImage())
			previous := worker
			worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			defer func() { worker = previous }()
			recover(t)
			require.NoError(t, staleKey("product_variants_by_global", "global_bucket", globalBucket))
		})
		t.Run("future source intent between refresh steps stays protected", func(t *testing.T) {
			reset()
			restoreRead := captureMissingRead(t)
			const future = `{"version":99,"future":"retained refresh work"}`
			var captured string
			restoreFuture := scylla.RunMutationBeforeForTest(second, "refresh-variant-projection-view-cleared", func() {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, future, namespace, birth, gocql.UUID(uid)).Exec())
				captured = sourceImage()
			})
			err := turn()
			restoreFuture()
			restoreRead()
			require.NoError(t, err)
			require.NotEmpty(t, captured)
			held(t, "SOURCE_CHANGED", captured)
			var intent string
			require.NoError(t, session.Query(`SELECT mutation_intent FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&intent))
			require.Equal(t, future, intent)
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=null
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			recover(t)
		})
		t.Run("new Namespace work prevents refresh restoration", func(t *testing.T) {
			reset()
			restoreRead := captureMissingRead(t)
			var captured string
			restorePending := scylla.RunMutationBeforeForTest(second, "refresh-variant-projection-view-cleared", func() {
				require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=1
					WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
				captured = sourceImage()
			})
			err := turn()
			restorePending()
			restoreRead()
			require.NoError(t, err)
			require.NotEmpty(t, captured)
			held(t, "VIEW_MISSING", captured)
			require.Equal(t, before, authorityImage())
			require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=0
				WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
			recover(t)
		})
		t.Run("protected domain and claim ownership", func(t *testing.T) {
			for _, fault := range []struct {
				name, outcome   string
				prepare, repair func()
			}{
				{"pending Namespace", "BUCKET_MISMATCH", func() {
					require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=1 WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
				}, func() {
					require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET pending=0 WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
				}},
				{"wrong Namespace incarnation", "BUCKET_MISMATCH", func() {
					require.NoError(t, session.Query(`UPDATE namespaces_by_name SET uid=? WHERE name=?`, gocql.UUID(uuid.New()), namespace).Exec())
				}, func() {
					require.NoError(t, session.Query(`UPDATE namespaces_by_name SET uid=? WHERE name=?`, gocql.UUID(namespaceUID), namespace).Exec())
				}},
				{"missing name claim", "BUCKET_MISMATCH", func() {
					require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name='variant'`, namespaceUID.String()).Exec())
				}, func() {
					require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, owner))
				}},
				{"foreign name owner", "BUCKET_MISMATCH", func() {
					originalBucket := scylla.ProductVariantClaimBucketForTest(uid)
					foreignOwner := uuid.New()
					for scylla.ProductVariantClaimBucketForTest(foreignOwner) == originalBucket {
						foreignOwner = uuid.New()
					}
					require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?,claim_bucket=?
						WHERE namespace=? AND name='variant'`, gocql.UUID(foreignOwner),
						scylla.ProductVariantClaimBucketForTest(foreignOwner), namespaceUID.String()).Exec())
					var claims map[string]any
					before := read("VariantInitialClaims", &claims)
					var claimShard int
					_, err := fmt.Sscanf(originalBucket, "pv-claim-v1/%d", &claimShard)
					require.NoError(t, err)
					claims["SKU"], claims["Shard"], claims["After"] = false, claimShard, nil
					replace("VariantInitialClaims", before, claims)
				}, func() {
					require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?,claim_bucket=?
						WHERE namespace=? AND name='variant'`, gocql.UUID(uid),
						scylla.ProductVariantClaimBucketForTest(uid), namespaceUID.String()).Exec())
				}},
				{"unknown source retirement", "SOURCE_INVALID", func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET translation_retired=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				}, func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET translation_retired=false
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				}},
				{"wrong source Kind", "SOURCE_INVALID", func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET kind='Product'
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				}, func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET kind='ProductVariant'
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				}},
				{"unproved Repository-owned source", "BUCKET_MISMATCH", func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, gocql.UUID(uuid.New()), namespace, birth, gocql.UUID(uid)).Exec())
				}, func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				}},
			} {
				t.Run(fault.name, func(t *testing.T) {
					drift(t)
					fault.prepare()
					defer fault.repair()
					image := sourceImage()
					require.NoError(t, turn())
					held(t, fault.outcome, image)
					fault.repair()
					recover(t)
				})
			}
		})
		t.Run("interrupted repair", func(t *testing.T) {
			for _, after := range []bool{false, true} {
				drift(t)
				image := sourceImage()
				restore := scylla.FailMutationBeforeForTest(second, "repair-variant-projection-live")
				if after {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "repair-variant-projection-live")
				}
				err := turn()
				restore()
				require.ErrorContains(t, err, "injected failure")
				if after {
					require.NotEqual(t, image, sourceImage(), "a lost acknowledgement retains the actual applied derived repair")
					image = sourceImage()
				}
				held(t, "READ_FAILED", image)
				recover(t)
			}
		})
		t.Run("captured claim and Namespace proof", func(t *testing.T) {
			for _, claim := range []bool{false, true} {
				drift(t)
				image := sourceImage()
				restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
					if claim {
						require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET write_fence=?
							WHERE namespace=? AND name='variant'`, uuid.NewString(), namespaceUID.String()).Exec())
					} else {
						require.NoError(t, session.Query(`UPDATE namespace_catalog_fences_by_uid SET epoch=1 WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
					}
				})
				err := turn()
				restore()
				require.NoError(t, err)
				held(t, "SOURCE_CHANGED", image)
				recover(t)
			}
		})
		t.Run("captured UID receipt", func(t *testing.T) {
			drift(t)
			image := sourceImage()
			restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			})
			err := turn()
			restore()
			require.NoError(t, err)
			held(t, "BUCKET_MISMATCH", image)
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			recover(t)
		})
		t.Run("captured source CAS", func(t *testing.T) {
			for _, column := range []string{"status", "sku", "kind", "write_fence"} {
				t.Run(column, func(t *testing.T) {
					drift(t)
					var changedImage string
					restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
						value := `{"concurrent":true}`
						if column == "write_fence" {
							value = uuid.NewString()
						}
						require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, column), value, namespace, birth, gocql.UUID(uid)).Exec())
						changedImage = sourceImage()
					})
					err := turn()
					restore()
					require.NoError(t, err)
					held(t, "SOURCE_CHANGED", changedImage)
					if column == "kind" {
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET kind='ProductVariant'
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					} else if column != "write_fence" {
						require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=null
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, column), namespace, birth, gocql.UUID(uid)).Exec())
					}
					recover(t)
				})
			}
		})
		t.Run("captured repair actors", func(t *testing.T) {
			drift(t)
			before := authorityImage()
			restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
				other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			})
			err := turn()
			restore()
			require.ErrorIs(t, err, datastore.ErrConflict)
			read(verificationScope, &result)
			require.Equal(t, "MATCH", result.Outcome)
			read(laneScope, &lane)
			require.Nil(t, lane.Pending, "the losing repair actor cannot overwrite the winning actor's observation or consumption")
			require.Equal(t, before, authorityImage())
		})
		t.Run("optional SKU and retained closed claims", func(t *testing.T) {
			drift(t)
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET sku='assigned',
				spec='{"productRef":{"name":"not-created-yet"},"sku":"assigned"}',resource_version='9',write_fence=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, uuid.NewString(), namespace, birth, gocql.UUID(uid)).Exec())
			image := sourceImage()
			require.NoError(t, turn())
			held(t, "BUCKET_MISMATCH", image)
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "assigned", true, owner))
			defer func() {
				require.NoError(t, session.Query(`DELETE FROM product_variant_skus_by_key WHERE namespace=? AND sku='assigned'`, namespaceUID.String()).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET sku=null,
					spec='{"productRef":{"name":"not-created-yet"}}'
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			}()
			recover(t)
			drift(t)
			require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET creation_timestamp=?
				WHERE namespace=? AND sku='assigned'`, birth.Add(time.Second), namespaceUID.String()).Exec())
			image = sourceImage()
			require.NoError(t, turn())
			held(t, "BUCKET_MISMATCH", image)
			require.NoError(t, session.Query(`UPDATE product_variant_skus_by_key SET creation_timestamp=?,operation_id=?
				WHERE namespace=? AND sku='assigned'`, birth, "pv-claim-closed/v1/"+owner.OperationID, namespaceUID.String()).Exec())
			require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET operation_id=?
				WHERE namespace=? AND name='variant'`, "pv-claim-closed/v1/"+owner.OperationID, namespaceUID.String()).Exec())
			claim, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, namespaceUID.String(), "assigned", true)
			require.NoError(t, err)
			require.True(t, claim.Closed)
			recover(t)
		})
		t.Run("Repository-owned unbound repair", func(t *testing.T) {
			repositoryUID := gocql.UUID(uuid.New())
			seedRepository := func() {
				require.NoError(t, session.Query(`INSERT INTO repositories_by_uid
					(uid,namespace,name,resource_version) VALUES (?,?,?,'1')`, repositoryUID, namespace, "source").Exec())
			}
			seedRepository()
			require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET resource_version='1' WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, repositoryUID, namespace, birth, gocql.UUID(uid)).Exec())
			defer func() {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=null
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			}()
			drift(t)
			recover(t)
			update := func(t *testing.T, table, column string, value any) {
				t.Helper()
				id := repositoryUID
				if table == "namespaces_by_uid" {
					id = gocql.UUID(namespaceUID)
				}
				require.NoError(t, session.Query(fmt.Sprintf(`UPDATE %s SET %s=? WHERE uid=?`, table, column), value, id).Exec())
			}
			t.Run("unproved current domain", func(t *testing.T) {
				for _, fault := range []struct {
					table, column, outcome string
					value, restore         any
				}{
					{"repositories_by_uid", "namespace", "BUCKET_MISMATCH", "other-namespace", namespace},
					{"repositories_by_uid", "resource_version", "BUCKET_MISMATCH", nil, "1"},
					{"repositories_by_uid", "status", "BUCKET_MISMATCH", "{", nil},
					{"repositories_by_uid", "status", "SOURCE_CHANGED", `{"deletionIntent":{}}`, nil},
					{"repositories_by_uid", "deletion_timestamp", "SOURCE_CHANGED", birth, nil},
					{"namespaces_by_uid", "resource_version", "BUCKET_MISMATCH", nil, "1"},
					{"namespaces_by_uid", "status", "BUCKET_MISMATCH", "{", nil},
					{"namespaces_by_uid", "status", "SOURCE_CHANGED", `{"deletionIntent":{}}`, nil},
					{"namespaces_by_uid", "deletion_timestamp", "SOURCE_CHANGED", birth, nil},
					{"namespaces_by_uid", "watch_committed", "BUCKET_MISMATCH", false, true},
				} {
					t.Run(fault.table+"/"+fault.column+"/"+fault.outcome, func(t *testing.T) {
						drift(t)
						update(t, fault.table, fault.column, fault.value)
						image := sourceImage()
						err := turn()
						update(t, fault.table, fault.column, fault.restore)
						require.NoError(t, err)
						held(t, fault.outcome, image)
						recover(t)
					})
				}
				t.Run("missing Repository", func(t *testing.T) {
					drift(t)
					require.NoError(t, session.Query(`DELETE FROM repositories_by_uid WHERE uid=?`, repositoryUID).Exec())
					image := sourceImage()
					err := turn()
					seedRepository()
					require.NoError(t, err)
					held(t, "BUCKET_MISMATCH", image)
					recover(t)
				})
			})
			t.Run("captured domain proof", func(t *testing.T) {
				for _, table := range []string{"repositories_by_uid", "namespaces_by_uid"} {
					for _, column := range []string{"resource_version", "status"} {
						t.Run(table+"/"+column, func(t *testing.T) {
							drift(t)
							image := sourceImage()
							restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
								value := "2"
								if column == "status" {
									value = `{"concurrent":true}`
								}
								update(t, table, column, value)
							})
							err := turn()
							restore()
							require.NoError(t, err)
							held(t, "SOURCE_CHANGED", image)
							recover(t)
						})
					}
				}
			})
			t.Run("captured source Repository", func(t *testing.T) {
				drift(t)
				var changedImage string
				restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, gocql.UUID(uuid.New()), namespace, birth, gocql.UUID(uid)).Exec())
					changedImage = sourceImage()
				})
				err := turn()
				restore()
				require.NoError(t, err)
				held(t, "SOURCE_CHANGED", changedImage)
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, repositoryUID, namespace, birth, gocql.UUID(uid)).Exec())
				recover(t)
			})
		})
		t.Run("accepted bound discovery repair", func(t *testing.T) {
			parentUID := uuid.NewString()
			owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","uid":"` + parentUID + `","name":"not-created-yet"}]`
			bucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
				Kind: "product-uid", Namespace: namespace, NamespaceUID: namespaceUID.String(), Parent: parentUID,
			}, gocql.UUID(uid))
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, owners, namespace, birth, gocql.UUID(uid)).Exec())
			defer func() {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=null,parent_uid_bucket=null
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			}()
			drift(t)
			require.NoError(t, session.Query(`UPDATE product_variants_by_key
				SET global_bucket='wrong',parent_name_bucket=null,parent_uid_bucket='stale-binding'
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			for _, key := range staleKeys {
				require.NoError(t, staleKey(key.table, key.column, key.bucket))
			}
			recover(t)
			var actual string
			require.NoError(t, session.Query(`SELECT parent_uid_bucket FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&actual))
			require.Equal(t, bucket, actual)
			for _, key := range staleKeys {
				require.ErrorIs(t, staleKey(key.table, key.column, key.bucket), gocql.ErrNotFound)
			}
			t.Run("unproved bound ownership", func(t *testing.T) {
				drift(t)
				require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?
					WHERE namespace=? AND name='variant'`, gocql.UUID(uuid.New()), namespaceUID.String()).Exec())
				image := sourceImage()
				err := turn()
				require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?
					WHERE namespace=? AND name='variant'`, gocql.UUID(uid), namespaceUID.String()).Exec())
				require.NoError(t, err)
				held(t, "BUCKET_MISMATCH", image)
				recover(t)
			})
			t.Run("Repository-owned bound source", func(t *testing.T) {
				repositoryUID := gocql.UUID(uuid.New())
				require.NoError(t, session.Query(`INSERT INTO repositories_by_uid
					(uid,namespace,name,resource_version) VALUES (?,?,?,'1')`, repositoryUID, namespace, "bound-source").Exec())
				require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET resource_version='3' WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, repositoryUID, namespace, birth, gocql.UUID(uid)).Exec())
				defer func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
				}()
				drift(t)
				recover(t)
				drift(t)
				require.NoError(t, session.Query(`UPDATE repositories_by_uid SET status='{"deletionIntent":{}}'
					WHERE uid=?`, repositoryUID).Exec())
				image := sourceImage()
				err := turn()
				require.NoError(t, session.Query(`UPDATE repositories_by_uid SET status=null WHERE uid=?`, repositoryUID).Exec())
				require.NoError(t, err)
				held(t, "SOURCE_CHANGED", image)
				recover(t)
			})
			t.Run("captured accepted binding", func(t *testing.T) {
				drift(t)
				var changedImage string
				restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=null
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					changedImage = sourceImage()
				})
				err := turn()
				restore()
				require.NoError(t, err)
				held(t, "SOURCE_CHANGED", changedImage)
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, owners, namespace, birth, gocql.UUID(uid)).Exec())
				recover(t)
			})
		})
		t.Run("live terminating discovery repair", func(t *testing.T) {
			for _, repositoryBound := range []bool{false, true} {
				name := "API-owned unbound"
				if repositoryBound {
					name = "Repository-owned bound"
				}
				t.Run(name, func(t *testing.T) {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET deletion_timestamp=?,finalizers=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?`, birth.Add(time.Second),
						[]string{datastore.ProductVariantForegroundDeletionFinalizer, "example.com/retained"}, namespace, birth, gocql.UUID(uid)).Exec())
					defer func() {
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET deletion_timestamp=null,
							finalizers=null,repository_id=null,owner_references=null,parent_uid_bucket=null
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
					}()
					if repositoryBound {
						repositoryUID := gocql.UUID(uuid.New())
						require.NoError(t, session.Query(`INSERT INTO repositories_by_uid
							(uid,namespace,name,resource_version) VALUES (?,?,?,'1')`, repositoryUID, namespace, "terminating-source").Exec())
						require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET resource_version='4'
							WHERE uid=?`, gocql.UUID(namespaceUID)).Exec())
						owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","uid":"` + uuid.NewString() + `","name":"not-created-yet"}]`
						require.NoError(t, session.Query(`UPDATE product_variants_by_key SET repository_id=?,owner_references=?
							WHERE namespace=? AND creation_timestamp=? AND uid=?`, repositoryUID, owners, namespace, birth, gocql.UUID(uid)).Exec())
					}
					drift(t)
					recover(t)
					t.Run("captured finalizer and deletion", func(t *testing.T) {
						for _, finalizer := range []bool{false, true} {
							drift(t)
							var changedImage string
							restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-live", func() {
								if finalizer {
									require.NoError(t, session.Query(`UPDATE product_variants_by_key SET finalizers=?
										WHERE namespace=? AND creation_timestamp=? AND uid=?`,
										[]string{datastore.ProductVariantForegroundDeletionFinalizer, "example.com/retained", "example.com/added"},
										namespace, birth, gocql.UUID(uid)).Exec())
								} else {
									require.NoError(t, session.Query(`UPDATE product_variants_by_key SET deletion_timestamp=?
										WHERE namespace=? AND creation_timestamp=? AND uid=?`, birth.Add(2*time.Second), namespace, birth, gocql.UUID(uid)).Exec())
								}
								changedImage = sourceImage()
							})
							err := turn()
							restore()
							require.NoError(t, err)
							held(t, "SOURCE_CHANGED", changedImage)
							recover(t)
						}
					})
				})
			}
		})
	})
	t.Run("bound source requires resolved UID discovery", func(t *testing.T) {
		reset()
		parentUID := uuid.NewString()
		boundScope := datastore.ProductVariantCursorScope{
			Kind: "product-uid", Namespace: namespace, NamespaceUID: namespaceUID.String(), Parent: parentUID,
		}
		bucket := scylla.VariantDiscoveryBucketForTest(boundScope, gocql.UUID(uid))
		owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","uid":"` + parentUID + `","name":"not-created-yet"}]`
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, owners, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "MATCH", result.Outcome)
		var actual string
		require.NoError(t, session.Query(`SELECT parent_uid_bucket FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&actual))
		require.Equal(t, bucket, actual, "current Namespace/name proof permits repairing the accepted bound discovery")
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=null,parent_uid_bucket=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
	})
	t.Run("missing UID authority", func(t *testing.T) {
		reset()
		require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "UID_UNVERIFIED", result.Outcome)
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending)
		var retired bool
		require.ErrorIs(t, session.Query(`SELECT retired FROM translation_target_tombstones_by_uid
			WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Scan(&retired), gocql.ErrNotFound,
			"source discovery cannot manufacture UID authority")
	})
	t.Run("missing source", func(t *testing.T) {
		expire()
		require.NoError(t, session.Query(`DELETE FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "SOURCE_MISSING", result.Outcome)
		read(laneScope, &lane)
		require.Equal(t, &savedCandidate, lane.Pending, "absence is not retirement or permission to forget an unresolved source")
	})
	t.Run("retained retired source", func(t *testing.T) {
		reset()
		require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name='variant'`,
			namespaceUID.String()).Exec())
		retiredFence := uuid.NewString()
		deleting := birth.Add(time.Second)
		parentUID := uuid.NewString()
		owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","uid":"` + parentUID + `","name":"not-created-yet"}]`
		productBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Kind: "product-uid", Namespace: namespace, NamespaceUID: namespaceUID.String(), Parent: parentUID,
		}, gocql.UUID(uid))
		pendingBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Kind: "pending", Namespace: namespace, NamespaceUID: namespaceUID.String(),
		}, gocql.UUID(uid))
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
			(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
			translation_source_identity,translation_retired,write_fence,deletion_timestamp,finalizers,owner_references,spec,body)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace, gocql.UUID(namespaceUID), birth, gocql.UUID(uid), "variant", "8", int64(3),
			"not-created-yet", `{"NamespaceUID":"`+namespaceUID.String()+`","WriteToken":"frozen"}`, true, retiredFence,
			deleting, []string{datastore.ProductVariantForegroundDeletionFinalizer}, owners, `{"productRef":{"name":"not-created-yet"}}`, "accepted retired source").Exec())
		require.NoError(t, session.Query(`UPDATE product_variants_by_key
			SET api_version='catalog.gitstore.dev/v1beta1',kind='ProductVariant',
			namespace_bucket=null,global_bucket=null,parent_name_bucket=null,parent_uid_bucket=null,pending_bucket=null
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
		require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
			(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,true)`, gocql.UUID(uid), namespace, birth).Exec())
		retained := sourceImage()
		require.NoError(t, turn())
		read(verificationScope, &result)
		require.Equal(t, "RETIRED_MATCH", result.Outcome, "positive permanent retirement and closed thin keys must not park a retained tombstone forever")
		require.Equal(t, "8", result.ResourceVersion)
		require.Equal(t, retiredFence, result.WriteFence)
		read(laneScope, &lane)
		require.Nil(t, lane.Pending)
		require.Equal(t, retained, sourceImage(), "retirement verification preserves the complete accepted tombstone")
		t.Run("retired claimant must release its name", func(t *testing.T) {
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, claimOwner))
			defer func() {
				require.NoError(t, session.Query(`DELETE FROM product_variant_names_by_key WHERE namespace=? AND name='variant'`,
					namespaceUID.String()).Exec())
				reset()
				require.NoError(t, turn())
			}()
			for _, operation := range []string{claimOwner.OperationID, "pv-claim-closed/v1/" + claimOwner.OperationID} {
				require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET operation_id=?
					WHERE namespace=? AND name='variant'`, operation, namespaceUID.String()).Exec())
				reset()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "CLAIM_UNRELEASED", result.Outcome)
				read(laneScope, &lane)
				require.Equal(t, &savedCandidate, lane.Pending)
				require.Equal(t, retained, sourceImage())
			}
		})
		setSource := func(column string, value any) {
			t.Helper()
			require.NoError(t, session.Query(fmt.Sprintf(`UPDATE product_variants_by_key SET %s=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, column), value, namespace, birth, gocql.UUID(uid)).Exec())
		}
		restoreReceipt := func() {
			t.Helper()
			require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
				(kind,uid,namespace,creation_timestamp,retired) VALUES ('ProductVariant',?,?,?,true)`, gocql.UUID(uid), namespace, birth).Exec())
		}
		captureUnexpectedRead := func(t *testing.T) func() {
			t.Helper()
			captured := false
			restorePresent := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-view", func() {
				setSource("global_bucket", globalBucket)
			})
			restoreResult := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-view-result", func() {
				var found gocql.UUID
				require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_global
					WHERE global_bucket=? AND creation_timestamp=? AND uid=? AND namespace=?`,
					globalBucket, birth, gocql.UUID(uid), namespace).Scan(&found))
				require.Equal(t, gocql.UUID(uid), found)
				setSource("global_bucket", nil)
				require.Equal(t, retained, sourceImage())
				captured = true
			})
			return func() {
				restoreResult()
				restorePresent()
				require.True(t, captured, "the native present read must precede restoration of closed source buckets")
			}
		}
		authorityImage := func() map[string]any {
			t.Helper()
			var image map[string]any
			require.NoError(t, json.Unmarshal([]byte(sourceImage()), &image))
			for _, column := range []string{"namespace_bucket", "global_bucket", "parent_name_bucket", "parent_uid_bucket", "pending_bucket"} {
				delete(image, column)
			}
			return image
		}
		retainedAuthority := authorityImage()
		recoverRefresh := func(t *testing.T) {
			t.Helper()
			expire()
			require.NoError(t, turn())
			read(verificationScope, &result)
			require.Equal(t, "RETIRED_MATCH", result.Outcome)
			read(laneScope, &lane)
			require.Nil(t, lane.Pending)
			require.Equal(t, retained, sourceImage())
		}
		t.Run("refresh unexpected thin keys with closed source buckets", func(t *testing.T) {
			reset()
			restoreRead := captureUnexpectedRead(t)
			opened := false
			restoreOpened := scylla.RunMutationBeforeForTest(second, "refresh-variant-projection-retired-opened", func() {
				opened = true
				require.Equal(t, retainedAuthority, authorityImage())
				for _, view := range []struct{ table, column, bucket string }{
					{"product_variants_by_global", "global_bucket", globalBucket},
					{"product_variants_by_namespace_v2", "namespace_bucket", namespaceBucket},
					{"product_variants_by_parent_name", "parent_name_bucket", parentBucket},
					{"product_variants_by_product_uid", "parent_uid_bucket", productBucket},
					{"product_variants_by_pending", "pending_bucket", pendingBucket},
				} {
					var found gocql.UUID
					require.NoError(t, session.Query(fmt.Sprintf(`SELECT uid FROM %s
						WHERE %s=? AND creation_timestamp=? AND uid=? AND namespace=?`, view.table, view.column),
						view.bucket, birth, gocql.UUID(uid), namespace).Scan(&found),
						"the retired refresh must drive actual view creation before closing discovery")
					require.Equal(t, gocql.UUID(uid), found)
				}
			})
			err := turn()
			restoreOpened()
			restoreRead()
			require.NoError(t, err)
			read(verificationScope, &result)
			require.Equal(t, "RETIRED_MATCH", result.Outcome, "an orphan thin read with unchanged retirement must not remain held forever")
			require.True(t, opened)
			require.Equal(t, retained, sourceImage(), "refresh cannot change accepted retirement, binding or lifecycle authority")
			read(laneScope, &lane)
			require.Nil(t, lane.Pending)
		})
		t.Run("lost refresh open acknowledgement resumes on another actor", func(t *testing.T) {
			reset()
			restoreFailure := scylla.FailMutationAfterForTest(second, "refresh-variant-projection-retired")
			restoreRead := captureUnexpectedRead(t)
			err := turn()
			restoreRead()
			restoreFailure()
			require.ErrorContains(t, err, "injected failure")
			require.Equal(t, retainedAuthority, authorityImage())
			var found gocql.UUID
			require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_global
				WHERE global_bucket=? AND creation_timestamp=? AND uid=? AND namespace=?`,
				globalBucket, birth, gocql.UUID(uid), namespace).Scan(&found))
			read(verificationScope, &result)
			require.Equal(t, "READ_FAILED", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			previous := worker
			worker = first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			defer func() { worker = previous }()
			recoverRefresh(t)
		})
		t.Run("future source intent between refresh steps stays protected", func(t *testing.T) {
			reset()
			restoreRead := captureUnexpectedRead(t)
			const future = `{"version":99,"future":"retained retired refresh work"}`
			var captured string
			restoreFuture := scylla.RunMutationBeforeForTest(second, "refresh-variant-projection-retired-opened", func() {
				setSource("mutation_intent", future)
				captured = sourceImage()
			})
			err := turn()
			restoreFuture()
			restoreRead()
			require.NoError(t, err)
			require.NotEmpty(t, captured)
			read(verificationScope, &result)
			require.Equal(t, "SOURCE_CHANGED", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			require.Equal(t, captured, sourceImage())
			var intent string
			require.NoError(t, session.Query(`SELECT mutation_intent FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Scan(&intent))
			require.Equal(t, future, intent)
			setSource("mutation_intent", nil)
			recoverRefresh(t)
		})
		t.Run("changed permanent receipt prevents refresh closure", func(t *testing.T) {
			reset()
			restoreRead := captureUnexpectedRead(t)
			var captured string
			restoreReceiptChange := scylla.RunMutationBeforeForTest(second, "refresh-variant-projection-retired-opened", func() {
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
				captured = sourceImage()
			})
			err := turn()
			restoreReceiptChange()
			restoreRead()
			require.NoError(t, err)
			require.NotEmpty(t, captured)
			read(verificationScope, &result)
			require.Equal(t, "VIEW_UNEXPECTED", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			require.Equal(t, captured, sourceImage())
			require.Equal(t, retainedAuthority, authorityImage())
			restoreReceipt()
			recoverRefresh(t)
		})
		for _, fault := range []struct {
			name, column  string
			value, before any
		}{
			{"missing termination", "deletion_timestamp", nil, deleting},
			{"foreign finalizer", "finalizers", []string{"foreign/cleanup"}, []string{datastore.ProductVariantForegroundDeletionFinalizer}},
			{"open mutation", "mutation_intent", `{"unknown":true}`, nil},
			{"unfenced retirement", "write_fence", nil, retiredFence},
		} {
			t.Run(fault.name, func(t *testing.T) {
				reset()
				setSource("namespace_bucket", namespaceBucket)
				setSource(fault.column, fault.value)
				protected := sourceImage()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "SOURCE_INVALID", result.Outcome)
				read(laneScope, &lane)
				require.Equal(t, &savedCandidate, lane.Pending)
				require.Equal(t, protected, sourceImage())
				setSource(fault.column, fault.before)
				expire()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "RETIRED_MATCH", result.Outcome)
				require.Equal(t, retained, sourceImage())
			})
		}
		t.Run("protected retired repair", func(t *testing.T) {
			reopen := func(t *testing.T) {
				t.Helper()
				reset()
				require.NoError(t, session.Query(`UPDATE product_variants_by_key
					SET namespace_bucket='drift',global_bucket='drift',parent_name_bucket='drift',
					parent_uid_bucket='drift',pending_bucket='drift'
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			}
			held := func(t *testing.T, outcome, image string) {
				t.Helper()
				read(verificationScope, &result)
				require.Equal(t, outcome, result.Outcome)
				read(laneScope, &lane)
				require.Equal(t, &savedCandidate, lane.Pending)
				require.Equal(t, image, sourceImage())
			}
			recover := func(t *testing.T) {
				t.Helper()
				expire()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "RETIRED_MATCH", result.Outcome)
				read(laneScope, &lane)
				require.Nil(t, lane.Pending)
				require.Equal(t, retained, sourceImage())
			}
			t.Run("interruption", func(t *testing.T) {
				for _, after := range []bool{false, true} {
					reopen(t)
					image := sourceImage()
					restore := scylla.FailMutationBeforeForTest(second, "repair-variant-projection-retired")
					if after {
						restore()
						restore = scylla.FailMutationAfterForTest(second, "repair-variant-projection-retired")
					}
					err := turn()
					restore()
					require.ErrorContains(t, err, "injected failure")
					if after {
						image = retained
					}
					held(t, "READ_FAILED", image)
					recover(t)
				}
			})
			t.Run("captured source authority", func(t *testing.T) {
				for _, fault := range []struct {
					column        string
					value, before any
				}{
					{"finalizers", []string{"foreign/cleanup"}, []string{datastore.ProductVariantForegroundDeletionFinalizer}},
					{"mutation_intent", `{"unknown":true}`, nil},
					{"write_fence", uuid.NewString(), retiredFence},
				} {
					reopen(t)
					var image string
					restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-retired", func() {
						setSource(fault.column, fault.value)
						image = sourceImage()
					})
					err := turn()
					restore()
					require.NoError(t, err)
					held(t, "SOURCE_CHANGED", image)
					setSource(fault.column, fault.before)
					recover(t)
				}
			})
			t.Run("captured permanent receipt", func(t *testing.T) {
				reopen(t)
				image := sourceImage()
				restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-retired", func() {
					require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
						WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
				})
				err := turn()
				restore()
				require.NoError(t, err)
				held(t, "BUCKET_MISMATCH", image)
				restoreReceipt()
				recover(t)
			})
			t.Run("reused name belongs to its new owner", func(t *testing.T) {
				owner := scylla.ProductVariantClaimOwnerForTest{
					VariantUID: uuid.NewString(), CreationTimestamp: birth.Add(time.Second),
					OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
				}
				require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "variant", false, owner))
				claimImage := func() string {
					t.Helper()
					var raw string
					require.NoError(t, session.Query(`SELECT JSON * FROM product_variant_names_by_key
						WHERE namespace=? AND name='variant'`, namespaceUID.String()).Scan(&raw))
					return raw
				}
				before := claimImage()
				reopen(t)
				recover(t)
				require.Equal(t, before, claimImage(), "retired discovery cleanup neither acquires nor releases a reused name")
			})
			t.Run("captured repair actors", func(t *testing.T) {
				reopen(t)
				restore := scylla.RunMutationBeforeForTest(second, "repair-variant-projection-retired", func() {
					other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
					require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
				})
				err := turn()
				restore()
				require.ErrorIs(t, err, datastore.ErrConflict)
				read(verificationScope, &result)
				require.Equal(t, "RETIRED_MATCH", result.Outcome)
				read(laneScope, &lane)
				require.Nil(t, lane.Pending)
				require.Equal(t, retained, sourceImage())
			})
		})
		for _, projection := range []struct{ column, bucket string }{
			{"namespace_bucket", namespaceBucket}, {"global_bucket", globalBucket},
			{"parent_name_bucket", parentBucket}, {"parent_uid_bucket", productBucket}, {"pending_bucket", pendingBucket},
		} {
			t.Run("repair reopened "+projection.column, func(t *testing.T) {
				reset()
				setSource(projection.column, projection.bucket)
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "RETIRED_MATCH", result.Outcome, "permanent retirement must automatically close derived discovery drift")
				read(laneScope, &lane)
				require.Nil(t, lane.Pending)
				require.Equal(t, retained, sourceImage(), "only derived discovery may change; preserve the complete retained envelope and binding")
			})
		}
		for _, fault := range []struct {
			name  string
			query string
			value any
		}{
			{"missing permanent receipt", `DELETE FROM translation_target_tombstones_by_uid WHERE kind='ProductVariant' AND uid=?`, nil},
			{"live receipt", `UPDATE translation_target_tombstones_by_uid SET retired=? WHERE kind='ProductVariant' AND uid=?`, false},
			{"unknown receipt state", `UPDATE translation_target_tombstones_by_uid SET retired=? WHERE kind='ProductVariant' AND uid=?`, nil},
			{"foreign receipt Namespace", `UPDATE translation_target_tombstones_by_uid SET namespace=? WHERE kind='ProductVariant' AND uid=?`, "foreign"},
			{"foreign receipt birth", `UPDATE translation_target_tombstones_by_uid SET creation_timestamp=? WHERE kind='ProductVariant' AND uid=?`, birth.Add(time.Millisecond)},
		} {
			t.Run(fault.name, func(t *testing.T) {
				reset()
				setSource("namespace_bucket", namespaceBucket)
				protected := sourceImage()
				args := []any{fault.value, gocql.UUID(uid)}
				if fault.name == "missing permanent receipt" {
					args = args[1:]
				}
				require.NoError(t, session.Query(fault.query, args...).Exec())
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "UID_UNVERIFIED", result.Outcome)
				read(laneScope, &lane)
				require.Equal(t, &savedCandidate, lane.Pending)
				require.Equal(t, protected, sourceImage(), "unproved permanent UID retirement cannot authorize derived repair")
				restoreReceipt()
				expire()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "RETIRED_MATCH", result.Outcome)
				require.Equal(t, retained, sourceImage())
			})
		}
		for _, projection := range []struct{ column, bucket string }{
			{"namespace_bucket", namespaceBucket}, {"global_bucket", globalBucket},
			{"parent_name_bucket", parentBucket}, {"parent_uid_bucket", productBucket}, {"pending_bucket", pendingBucket},
		} {
			t.Run("late "+projection.column, func(t *testing.T) {
				reset()
				var protected string
				restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-view", func() {
					setSource(projection.column, projection.bucket)
					protected = sourceImage()
				})
				err := turn()
				restore()
				require.NoError(t, err)
				read(verificationScope, &result)
				require.Equal(t, "SOURCE_CHANGED", result.Outcome, "the actual thin key requires refresh, but captured bucket changes must block its CAS")
				read(laneScope, &lane)
				require.Equal(t, &savedCandidate, lane.Pending)
				require.Equal(t, protected, sourceImage())
				expire()
				require.NoError(t, turn())
				read(verificationScope, &result)
				require.Equal(t, "RETIRED_MATCH", result.Outcome)
				require.Equal(t, retained, sourceImage(), "late detected drift must converge without an external source repair")
			})
		}
		t.Run("recheck permanent receipt", func(t *testing.T) {
			reset()
			restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-view", func() {
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
					WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			})
			err := turn()
			restore()
			require.NoError(t, err)
			read(verificationScope, &result)
			require.Equal(t, "UID_UNVERIFIED", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			restoreReceipt()
			expire()
			require.NoError(t, turn())
		})
		for _, fault := range []struct {
			name, column  string
			value, before any
		}{
			{"late foreign finalizer", "finalizers", []string{"foreign/cleanup"}, []string{datastore.ProductVariantForegroundDeletionFinalizer}},
			{"late missing termination", "deletion_timestamp", nil, deleting},
			{"late changed owner", "owner_references", "[]", owners},
			{"late source fence", "write_fence", uuid.NewString(), retiredFence},
		} {
			t.Run(fault.name, func(t *testing.T) {
				reset()
				var protected string
				restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-source", func() {
					setSource(fault.column, fault.value)
					protected = sourceImage()
				})
				err := turn()
				restore()
				require.NoError(t, err)
				read(verificationScope, &result)
				require.Equal(t, "SOURCE_CHANGED", result.Outcome)
				read(laneScope, &lane)
				require.Equal(t, &savedCandidate, lane.Pending)
				require.Equal(t, protected, sourceImage())
				setSource(fault.column, fault.before)
				expire()
				require.NoError(t, turn())
			})
		}
		t.Run("saved retirement is not a lease", func(t *testing.T) {
			reset()
			restore := scylla.FailMutationAfterForTest(second, "advance-variant-projection-forward-verification")
			err := turn()
			restore()
			require.ErrorContains(t, err, "injected failure")
			read(verificationScope, &result)
			require.Equal(t, "RETIRED_MATCH", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=false
				WHERE kind='ProductVariant' AND uid=?`, gocql.UUID(uid)).Exec())
			require.NoError(t, turn())
			read(verificationScope, &result)
			require.Equal(t, "UID_UNVERIFIED", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
			restoreReceipt()
			expire()
			require.NoError(t, turn())
		})
		t.Run("lost source is not proved by UID retirement", func(t *testing.T) {
			reset()
			restore := scylla.RunMutationBeforeForTest(second, "verify-variant-projection-forward-source", func() {
				require.NoError(t, session.Query(`DELETE FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, gocql.UUID(uid)).Exec())
			})
			err := turn()
			restore()
			require.NoError(t, err)
			read(verificationScope, &result)
			require.Equal(t, "SOURCE_CHANGED", result.Outcome)
			expire()
			require.NoError(t, turn())
			read(verificationScope, &result)
			require.Equal(t, "SOURCE_MISSING", result.Outcome)
			read(laneScope, &lane)
			require.Equal(t, &savedCandidate, lane.Pending)
		})
	})
}

func TestProductVariantNativeProjectionForwardDiscovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	workers := []datastore.TranslationTargetMaintenanceStore{
		first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
		second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
	}
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjectionForward"
	type candidate struct {
		Namespace         string
		CreationTimestamp time.Time
		UID               string
	}
	expected := make(map[int]map[string]candidate)
	for range 65 {
		item := candidate{"unverified", time.Now().UTC().Truncate(time.Millisecond), uuid.NewString()}
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
			(namespace,creation_timestamp,uid,body) VALUES (?,?,?,?)`,
			item.Namespace, item.CreationTimestamp, mustTranslationUUID(t, item.UID), "not a verified resource").Exec())
		var token int64
		require.NoError(t, session.Query(`SELECT token(namespace,creation_timestamp,uid) FROM product_variants_by_key
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, item.Namespace, item.CreationTimestamp, mustTranslationUUID(t, item.UID)).Scan(&token))
		shard := int((uint64(token) ^ (uint64(1) << 63)) >> 58)
		if expected[shard] == nil {
			expected[shard] = make(map[string]candidate)
		}
		expected[shard][item.UID] = item
	}
	var generation struct {
		Generation, Coverage, Keyspace, Phase string
	}
	require.Eventually(t, func() bool {
		err := workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		var raw string
		err = session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&raw)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal([]byte(raw), &generation))
		return generation.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	var anchorRaw string
	require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&anchorRaw),
		"automatic verification must durably discover native authority without a catalog-sized memory index")
	type checkpoint struct {
		Version                        int
		Keyspace, Generation, Coverage string
		Shard                          int
		Cursor                         []byte
		Pending                        *candidate
		Exhausted                      bool
		LastScan                       time.Time
	}
	var anchor checkpoint
	require.NoError(t, json.Unmarshal([]byte(anchorRaw), &anchor))
	shard := 0
	for index := range expected {
		shard = index
		break
	}
	anchor.Shard = shard
	encoded, err := json.Marshal(anchor)
	require.NoError(t, err)
	applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
		WHERE scope=? AND namespace_uid=? IF cursor=?`, string(encoded), scope, root, anchorRaw).MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied)
	moveAnchor := func(shard int) {
		t.Helper()
		var before string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&before))
		var next checkpoint
		require.NoError(t, json.Unmarshal([]byte(before), &next))
		next.Shard = shard
		after, err := json.Marshal(next)
		require.NoError(t, err)
		applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=? IF cursor=?`, string(after), scope, root, before).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
	}
	readLane := func(shard int) (string, checkpoint, error) {
		t.Helper()
		var raw string
		err := session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, fmt.Sprintf("%s/%02d", scope, shard), root).Scan(&raw)
		var lane checkpoint
		if err == nil {
			require.NoError(t, json.Unmarshal([]byte(raw), &lane))
		}
		return raw, lane, err
	}
	for _, after := range []bool{false, true} {
		restore := scylla.FailMutationBeforeForTest(second, "advance-variant-projection-forward-lane")
		if after {
			restore()
			restore = scylla.FailMutationAfterForTest(second, "advance-variant-projection-forward-lane")
		}
		err := workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
		restore()
		require.ErrorContains(t, err, "injected failure")
		_, lane, err := readLane(shard)
		if !after {
			require.ErrorIs(t, err, gocql.ErrNotFound)
		} else {
			require.NoError(t, err)
			require.NotNil(t, lane.Pending)
			require.Equal(t, expected[shard][lane.Pending.UID], *lane.Pending)
		}
	}
	retainedRaw, _, err := readLane(shard)
	require.NoError(t, err)
	for other := range expected {
		if other == shard {
			continue
		}
		moveAnchor(other)
		restore := scylla.RunMutationBeforeForTest(second, "advance-variant-projection-forward-lane", func() {
			require.NoError(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()))
		})
		err := workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
		restore()
		require.ErrorIs(t, err, datastore.ErrConflict)
		_, lane, err := readLane(other)
		require.NoError(t, err)
		require.NotNil(t, lane.Pending)
		require.Equal(t, expected[other][lane.Pending.UID], *lane.Pending)
		break
	}
	for turn := range 66 {
		require.NoError(t, workers[turn%2].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	}
	for index, candidates := range expected {
		raw, lane, err := readLane(index)
		require.NoError(t, err)
		require.Equal(t, generation.Generation, lane.Generation)
		require.Equal(t, generation.Coverage, lane.Coverage)
		require.NotNil(t, lane.Pending)
		require.Equal(t, candidates[lane.Pending.UID], *lane.Pending)
		if index == shard {
			require.Equal(t, retainedRaw, raw, "discovery cannot overwrite or silently consume unverified work")
		}
	}
	empty := -1
	for index := range 64 {
		if expected[index] == nil {
			empty = index
			break
		}
	}
	require.NotEqual(t, -1, empty)
	emptyRaw, emptyLane, err := readLane(empty)
	require.NoError(t, err)
	emptyLane.Cursor, emptyLane.Exhausted, emptyLane.LastScan = []byte{1, 2, 3}, false, time.Time{}
	badJSON, err := json.Marshal(emptyLane)
	require.NoError(t, err)
	applied, err = session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
		WHERE scope=? AND namespace_uid=? IF cursor=?`, string(badJSON), fmt.Sprintf("%s/%02d", scope, empty), root, emptyRaw).
		MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied)
	moveAnchor(empty)
	require.ErrorIs(t, workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
	_, restarted, err := readLane(empty)
	require.NoError(t, err)
	require.Empty(t, restarted.Cursor, "server-rejected derived paging state restarts without discarding a candidate")
	require.Nil(t, restarted.Pending)
	for turn := range 64 {
		require.NoError(t, workers[turn%2].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	}
	_, rescanned, err := readLane(empty)
	require.NoError(t, err)
	require.True(t, rescanned.Exhausted)
	require.False(t, rescanned.LastScan.IsZero())
	var generationRaw string
	require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&generationRaw))
	var expired map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(generationRaw), &expired))
	expired["CheckedAt"], err = json.Marshal(time.Now().UTC().Add(-2 * time.Minute))
	require.NoError(t, err)
	expiredJSON, err := json.Marshal(expired)
	require.NoError(t, err)
	applied, err = session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
		WHERE scope='ProductVariantProjection' AND namespace_uid=? IF cursor=?`, string(expiredJSON), root, generationRaw).
		MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, session.Query(`ALTER TABLE product_variants_by_key WITH comment='new discovery schema version'`).Exec())
	previousGeneration := generation.Generation
	require.Eventually(t, func() bool {
		err := workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantProjection' AND namespace_uid=?`, root).Scan(&generationRaw))
		require.NoError(t, json.Unmarshal([]byte(generationRaw), &generation))
		return generation.Phase == "VERIFYING" && generation.Generation != previousGeneration
	}, 30*time.Second, 100*time.Millisecond)
	stillPending, _, err := readLane(shard)
	require.NoError(t, err)
	require.Equal(t, retainedRaw, stillPending, "build replacement cannot consume old unverified candidate work")
	for turn := range 66 {
		require.NoError(t, workers[turn%2].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	}
	for index, candidates := range expected {
		_, lane, err := readLane(index)
		require.NoError(t, err)
		require.Equal(t, generation.Generation, lane.Generation)
		require.Equal(t, generation.Coverage, lane.Coverage)
		require.NotNil(t, lane.Pending)
		require.Equal(t, candidates[lane.Pending.UID], *lane.Pending, "a new generation rediscovers source keys rather than reusing old proof")
	}
	var count int
	require.NoError(t, session.Query("SELECT count(*) FROM product_variants_by_key").Scan(&count))
	require.Equal(t, 65, count, "discovery must not repair or compensate candidate authority")
}

func TestProductVariantNativeProjectionMissingViewRecovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	workers := []datastore.TranslationTargetMaintenanceStore{
		first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
		second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
	}
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjection"
	uid, birth := gocql.UUID(uuid.New()), time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
		(namespace,creation_timestamp,uid,name,resource_version,spec,body,namespace_bucket,global_bucket)
		VALUES ('retained-native',?,?,'accepted','7','{}','retained native bytes','retained-namespace','retained-global')`, birth, uid).Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
		(namespace,creation_timestamp,uid,name,resource_version,spec,body)
		VALUES ('retained-legacy',?,?,'accepted','7','{}','retained legacy bytes')`, birth, uid).Exec())
	type schema struct{ Base, View, BaseID, BaseVersion, ID, Version string }
	type control struct {
		Keyspace, Generation, Coverage, Phase string
		Schemas                               []schema
	}
	read := func() (string, control) {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Consistency(gocql.Serial).Scan(&raw))
		var current control
		require.NoError(t, json.Unmarshal([]byte(raw), &current))
		return raw, current
	}
	replace := func(before, after string) {
		t.Helper()
		applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=? IF cursor=?`, after, scope, root, before).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
	}
	run := func(index int) {
		t.Helper()
		err := workers[index].RecoverTranslationTargetMaintenanceTurn(t.Context())
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrConflict), "%v", err)
	}
	var current control
	require.Eventually(t, func() bool {
		run(0)
		_, current = read()
		return current.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	snapshot := func(table, namespace string) string {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT JSON * FROM `+table+`
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, birth, uid).Scan(&raw))
		return raw
	}
	nativeBefore := snapshot("product_variants_by_key", "retained-native")
	legacyBefore := snapshot("product_variants_by_namespace", "retained-legacy")
	for index := range current.Schemas {
		t.Run(current.Schemas[index].View, func(t *testing.T) {
			beforeRaw, before := read()
			view := before.Schemas[index]
			var expired map[string]any
			require.NoError(t, json.Unmarshal([]byte(beforeRaw), &expired))
			expired["CheckedAt"] = time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
			raw, err := json.Marshal(expired)
			require.NoError(t, err)
			expiredRaw := string(raw)
			replace(beforeRaw, expiredRaw)
			require.NoError(t, session.Query(`DROP MATERIALIZED VIEW `+view.View).Exec())
			absent := func() {
				t.Helper()
				var id gocql.UUID
				require.ErrorIs(t, session.Query(`SELECT id FROM system_schema.views WHERE keyspace_name=? AND view_name=?`,
					before.Keyspace, view.View).Scan(&id), gocql.ErrNotFound)
			}
			absent()
			if index == 0 {
				applied, err := session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=? IF cursor=?`, scope, root, expiredRaw).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
				require.ErrorIs(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrProjectionNotReady)
				absent()
				var unproved string
				require.ErrorIs(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
					WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&unproved), gocql.ErrNotFound,
					"missing generation authority cannot be bootstrapped from an incomplete schema")
				applied, err = session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
					(scope,namespace_uid,cursor) VALUES (?,?,?) IF NOT EXISTS`, scope, root, expiredRaw).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
				future := strings.TrimSuffix(expiredRaw, "}") + `,"Future":true}`
				replace(expiredRaw, future)
				require.ErrorIs(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
				absent()
				retained, _ := read()
				require.Equal(t, future, retained)
				replace(future, expiredRaw)
				foreign := uuid.NewString()
				var foreignControl map[string]any
				require.NoError(t, json.Unmarshal([]byte(expiredRaw), &foreignControl))
				for _, item := range foreignControl["Schemas"].([]any) {
					entry := item.(map[string]any)
					if entry["Base"] == view.Base {
						entry["BaseID"] = foreign
					}
				}
				raw, err := json.Marshal(foreignControl)
				require.NoError(t, err)
				replace(expiredRaw, string(raw))
				run(1)
				absent()
				retained, _ = read()
				require.Equal(t, string(raw), retained, "a source-table incarnation mismatch cannot authorize DDL")
				replace(string(raw), expiredRaw)
				restore := scylla.FailMutationAfterForTest(first, "rebuild-variant-projection-view")
				err = workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context())
				restore()
				require.ErrorContains(t, err, "injected failure")
			}
			if index == 1 {
				captured := false
				restore := scylla.RunMutationBeforeForTest(second, "rebuild-variant-projection-view", func() {
					captured = true
					run(0)
					run(0)
				})
				err := workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
				restore()
				require.True(t, captured)
				require.ErrorIs(t, err, datastore.ErrConflict, "a captured old actor cannot rebuild under a replacement generation")
			}
			require.Eventually(t, func() bool {
				run(index % 2)
				_, current = read()
				return current.Phase == "VERIFYING" && current.Generation != before.Generation
			}, 30*time.Second, 100*time.Millisecond, "a lost managed thin view must rebuild without an operator migration")
			require.NotEqual(t, before.Coverage, current.Coverage)
			require.NotEqual(t, view.ID, current.Schemas[index].ID)
			require.Equal(t, view.BaseID, current.Schemas[index].BaseID)
			require.Equal(t, nativeBefore, snapshot("product_variants_by_key", "retained-native"))
			require.Equal(t, legacyBefore, snapshot("product_variants_by_namespace", "retained-legacy"))
			var restored gocql.UUID
			require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_global WHERE global_bucket='retained-global'
				AND creation_timestamp=? AND uid=? AND namespace='retained-native'`, birth, uid).Scan(&restored))
			require.Equal(t, uid, restored)
		})
	}
}

func TestProductVariantNativeProjectionViewShapeQualification(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	workers := []datastore.TranslationTargetMaintenanceStore{
		first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
		second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
	}
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjection"
	raw, err := migrations.Files.ReadFile("016_product_variant_lifecycle.cql")
	require.NoError(t, err)
	var canonical string
	for _, statement := range strings.Split(string(raw), ";") {
		if strings.HasPrefix(strings.TrimSpace(statement), "CREATE MATERIALIZED VIEW IF NOT EXISTS product_variants_by_global AS") {
			canonical = strings.TrimSpace(statement)
		}
	}
	require.NotEmpty(t, canonical)
	uid, birth := gocql.UUID(uuid.New()), time.Now().UTC().Truncate(time.Millisecond)
	for _, table := range []string{"product_variants_by_key", "product_variants_by_namespace"} {
		require.NoError(t, session.Query(`INSERT INTO `+table+`
			(namespace,creation_timestamp,uid,name,resource_version,spec,body)
			VALUES ('retained-native',?,?,'accepted','7','{}','retained opaque bytes')`, birth, uid).Exec())
	}
	snapshot := func(table string) string {
		t.Helper()
		var value string
		require.NoError(t, session.Query(`SELECT JSON * FROM `+table+`
			WHERE namespace='retained-native' AND creation_timestamp=? AND uid=?`, birth, uid).Scan(&value))
		return value
	}
	nativeBefore, legacyBefore := snapshot("product_variants_by_key"), snapshot("product_variants_by_namespace")
	type control struct {
		Keyspace, Generation, Coverage, Phase string
	}
	read := func() (string, control) {
		t.Helper()
		var value string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Consistency(gocql.Serial).Scan(&value))
		var current control
		require.NoError(t, json.Unmarshal([]byte(value), &current))
		return value, current
	}
	require.NoError(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	columns := "SELECT namespace, creation_timestamp, uid, global_bucket FROM"
	order := "(creation_timestamp DESC, uid DESC, namespace DESC)"
	for index, test := range []struct{ name, statement string }{
		{"extra column", strings.Replace(canonical, columns, "SELECT namespace, creation_timestamp, uid, global_bucket, body FROM", 1)},
		{"include all columns", strings.Replace(canonical, columns, "SELECT * FROM", 1)},
		{"clustering direction", strings.Replace(canonical, order, "(creation_timestamp ASC, uid DESC, namespace DESC)", 1)},
		{"clustering positions", strings.Replace(
			strings.Replace(canonical, "((global_bucket), creation_timestamp, uid, namespace)",
				"((global_bucket), uid, creation_timestamp, namespace)", 1),
			order, "(uid DESC, creation_timestamp DESC, namespace DESC)", 1)},
		{"partition key", strings.Replace(
			strings.Replace(canonical, "((global_bucket), creation_timestamp, uid, namespace)",
				"((namespace), creation_timestamp, uid, global_bucket)", 1),
			order, "(creation_timestamp DESC, uid DESC, global_bucket DESC)", 1)},
		{"restricted domain", strings.Replace(canonical, "namespace IS NOT NULL", "namespace = 'retained-native'", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NotEqual(t, canonical, test.statement)
			beforeRaw, before := read()
			var expired map[string]any
			require.NoError(t, json.Unmarshal([]byte(beforeRaw), &expired))
			if before.Phase == "VERIFYING" {
				expired["CheckedAt"] = time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
			}
			value, err := json.Marshal(expired)
			require.NoError(t, err)
			applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
				WHERE scope=? AND namespace_uid=? IF cursor=?`, string(value), scope, root, beforeRaw).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
			require.True(t, applied)
			beforeRaw = string(value)
			require.NoError(t, session.Query(`DROP MATERIALIZED VIEW product_variants_by_global`).Exec())
			require.NoError(t, session.Query(test.statement).Exec())
			if index == 1 {
				require.NoError(t, session.Query(`DROP MATERIALIZED VIEW product_variant_skus_by_bucket`).Exec())
			}
			var incompatibleID gocql.UUID
			require.NoError(t, session.Query(`SELECT id FROM system_schema.views
				WHERE keyspace_name=? AND view_name='product_variants_by_global'`, before.Keyspace).Scan(&incompatibleID))
			for _, worker := range workers {
				require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrProjectionNotReady,
					"same-name synchronous views with incompatible layouts cannot seed generation/build progress")
				afterRaw, _ := read()
				require.Equal(t, beforeRaw, afterRaw)
				var retainedID gocql.UUID
				require.NoError(t, session.Query(`SELECT id FROM system_schema.views
					WHERE keyspace_name=? AND view_name='product_variants_by_global'`, before.Keyspace).Scan(&retainedID))
				require.Equal(t, incompatibleID, retainedID, "unsupported existing objects are not replaced")
				if index == 1 {
					require.ErrorIs(t, session.Query(`SELECT id FROM system_schema.views
						WHERE keyspace_name=? AND view_name='product_variant_skus_by_bucket'`, before.Keyspace).Scan(&retainedID),
						gocql.ErrNotFound, "other unsupported metadata prevents missing-view DDL")
				}
			}
			require.Equal(t, nativeBefore, snapshot("product_variants_by_key"))
			require.Equal(t, legacyBefore, snapshot("product_variants_by_namespace"))
			require.NoError(t, session.Query(`DROP MATERIALIZED VIEW product_variants_by_global`).Exec())
			require.NoError(t, session.Query(canonical).Exec())
			var current control
			require.Eventually(t, func() bool {
				err := workers[index%2].RecoverTranslationTargetMaintenanceTurn(t.Context())
				require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrConflict), "%v", err)
				_, current = read()
				return current.Phase == "VERIFYING" && current.Generation != before.Generation
			}, 30*time.Second, 100*time.Millisecond)
			require.NotEqual(t, before.Coverage, current.Coverage)
			require.Equal(t, nativeBefore, snapshot("product_variants_by_key"))
			require.Equal(t, legacyBefore, snapshot("product_variants_by_namespace"))
		})
	}
}

func TestProductVariantNativeMaintenanceAdmissionProgress(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	provider, supported := first.(datastore.ProductVariantOperationBudgetProvider)
	require.True(t, supported)
	for range 31 {
		_, release, err := provider.ProductVariantOperationBudget().Begin(t.Context(), 10*time.Second)
		require.NoError(t, err)
		t.Cleanup(release)
	}
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	scopes := []string{"NamespaceCatalog", "VariantInitialClaims", "VariantParentMutations", "ProductVariantProjection", "Discovery"}
	read := func(scope string) (string, error) {
		var cursor string
		err := session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Consistency(gocql.Serial).Scan(&cursor)
		return cursor, err
	}
	_, release, err := provider.ProductVariantOperationBudget().Begin(t.Context(), 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(release)
	require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrProjectionNotReady)
	for _, scope := range scopes {
		_, err := read(scope)
		require.ErrorIs(t, err, gocql.ErrNotFound, "overload must not start discovery for %s", scope)
	}
	release()
	require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()),
		"all serial lanes must reuse the last backend admission")
	before := make(map[string]string)
	for _, scope := range scopes {
		cursor, err := read(scope)
		require.NoError(t, err)
		require.NotEmpty(t, cursor)
		before[scope] = cursor
	}
	_, release, err = provider.ProductVariantOperationBudget().Begin(t.Context(), 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(release)
	require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrProjectionNotReady)
	for _, scope := range scopes {
		cursor, err := read(scope)
		require.NoError(t, err)
		require.Equal(t, before[scope], cursor, "overload must retain accepted %s progress", scope)
	}
	fresh := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	require.NoError(t, fresh.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	for _, scope := range scopes {
		cursor, err := read(scope)
		require.NoError(t, err)
		if scope != "Discovery" {
			require.NotEqual(t, before[scope], cursor, "fresh actor must resume %s despite first actor saturation", scope)
		}
	}
}

func TestProductVariantNativeProjectionRecoveryTurnDeadline(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	worker := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	var cursor string
	read := func() error {
		return session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, "Discovery", root).Consistency(gocql.Serial).Scan(&cursor)
	}
	require.ErrorIs(t, read(), gocql.ErrNotFound)
	ran := false
	restore := scylla.RunMutationBeforeForTest(first, "advance-variant-projection-generation", func() {
		ran = true
		time.Sleep(10*time.Second + 100*time.Millisecond)
	})
	err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
	restore()
	require.True(t, ran)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, read(), gocql.ErrNotFound, "an expired composed turn must not advance another lane")
	worker = second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	require.NoError(t, read())
	require.NotEmpty(t, cursor, "another actor must resume durable discovery with a fresh turn budget")
}

func TestProductVariantNativeProjectionGenerationBootstrap(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	workers := []datastore.TranslationTargetMaintenanceStore{
		first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
		second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore(),
	}
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	const scope = "ProductVariantProjection"
	retainedUID, retainedBirth := gocql.UUID(uuid.New()), time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
		(namespace,creation_timestamp,uid,name,resource_version,spec,body) VALUES (?,?,?,?,?,?,?)`,
		"retained", retainedBirth, retainedUID, "accepted", "7", "{}", "accepted source").Exec())
	type schema struct {
		Base, View                       string
		BaseID, BaseVersion, ID, Version string
	}
	type control struct {
		Version                        int
		Keyspace, Generation, Coverage string
		Phase                          string
		Schemas                        []schema
		Hosts                          []string
		BuildIndex                     int
		CheckedAt                      time.Time
	}
	read := func() (string, control) {
		t.Helper()
		var raw string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Consistency(gocql.Serial).Scan(&raw),
			"the existing automatic worker must persist generation ownership without an operator command")
		var current control
		require.NoError(t, json.Unmarshal([]byte(raw), &current))
		return raw, current
	}
	replace := func(before, after string) {
		t.Helper()
		applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope=? AND namespace_uid=? IF cursor=?`, after, scope, root, before).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
	}
	restore := scylla.RunMutationBeforeForTest(second, "advance-variant-projection-generation", func() {
		require.NoError(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	})
	err := workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
	restore()
	require.ErrorIs(t, err, datastore.ErrConflict, "only one startup actor can establish generation ownership")
	_, initial := read()
	require.Equal(t, "BUILDING", initial.Phase)
	require.Equal(t, 0, initial.BuildIndex)
	require.NotEmpty(t, initial.Generation)
	require.NotEqual(t, initial.Generation, initial.Coverage)
	require.Len(t, initial.Schemas, 9)
	var host gocql.UUID
	require.NoError(t, session.Query("SELECT host_id FROM system.local").Scan(&host))
	require.Contains(t, initial.Hosts, host.String())
	for _, entry := range initial.Schemas {
		var id, baseID gocql.UUID
		require.NoError(t, session.Query(`SELECT id,base_table_id FROM system_schema.views
			WHERE keyspace_name=? AND view_name=?`, initial.Keyspace, entry.View).Scan(&id, &baseID))
		require.Equal(t, id.String(), entry.ID)
		require.Equal(t, baseID.String(), entry.BaseID)
		require.Eventually(t, func() bool {
			var status string
			err := session.Query(`SELECT status FROM system_distributed.view_build_status
				WHERE keyspace_name=? AND view_name=? AND host_id=?`, initial.Keyspace, entry.View, host).
				Consistency(gocql.One).Scan(&status)
			return err == nil && status == "SUCCESS"
		}, 15*time.Second, 100*time.Millisecond)
	}
	for _, after := range []bool{false, true} {
		beforeRaw, before := read()
		restore := scylla.FailMutationBeforeForTest(second, "advance-variant-projection-generation")
		if after {
			restore()
			restore = scylla.FailMutationAfterForTest(second, "advance-variant-projection-generation")
		}
		err := workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
		restore()
		require.ErrorContains(t, err, "injected failure")
		afterRaw, current := read()
		require.Equal(t, before.Generation, current.Generation)
		require.Equal(t, before.Coverage, current.Coverage)
		if after {
			require.Equal(t, before.BuildIndex+1, current.BuildIndex)
		} else {
			require.Equal(t, beforeRaw, afterRaw)
		}
	}
	beforeRaw, before := read()
	restore = scylla.RunMutationBeforeForTest(second, "advance-variant-projection-generation", func() {
		require.NoError(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	})
	err = workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
	restore()
	require.ErrorIs(t, err, datastore.ErrConflict)
	afterRaw, after := read()
	require.NotEqual(t, beforeRaw, afterRaw)
	require.Equal(t, before.Generation, after.Generation)
	require.Equal(t, before.BuildIndex+1, after.BuildIndex, "a captured worker cannot overwrite another actor's build progress")

	restore = scylla.RunMutationBeforeForTest(second, "advance-variant-projection-generation", func() {
		require.NoError(t, session.Query(`ALTER MATERIALIZED VIEW product_variants_by_global WITH comment='changed schema identity'`).Exec())
		require.NoError(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	})
	err = workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
	restore()
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, replacement := read()
	require.NotEqual(t, initial.Generation, replacement.Generation)
	require.NotEqual(t, initial.Coverage, replacement.Coverage)
	require.Equal(t, 0, replacement.BuildIndex, "schema change invalidates every previously observed participant build")
	require.Eventually(t, func() bool {
		for _, worker := range workers {
			err := worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrConflict), "%v", err)
		}
		_, current := read()
		require.Equal(t, replacement.Generation, current.Generation)
		require.Equal(t, replacement.Coverage, current.Coverage)
		return current.Phase == "VERIFYING"
	}, 30*time.Second, 100*time.Millisecond)
	stableRaw, stable := read()
	require.Equal(t, len(stable.Schemas), stable.BuildIndex)
	require.False(t, stable.CheckedAt.IsZero())
	require.NoError(t, workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	stillRaw, _ := read()
	require.Equal(t, stableRaw, stillRaw, "build completion is not serving or retained-data coverage")

	for _, invalid := range []string{
		`{"Version":99}`, `{"Version":1,"Phase":"SERVING"}`,
		stableRaw[:len(stableRaw)-1] + `,"Unknown":true}`,
	} {
		replace(stableRaw, invalid)
		require.ErrorIs(t, workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
		var retained string
		require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope=? AND namespace_uid=?`, scope, root).Scan(&retained))
		require.Equal(t, invalid, retained, "generation authority is not a disposable discovery cursor")
		replace(invalid, stableRaw)
	}
	expired := stable
	expired.CheckedAt = time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
	expiredJSON, err := json.Marshal(expired)
	require.NoError(t, err)
	expiredRaw := string(expiredJSON)
	replace(stableRaw, expiredRaw)
	var ordinaryCursor string
	require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
		WHERE scope='Discovery' AND namespace_uid=?`, root).Scan(&ordinaryCursor))
	applied, err := session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor='broken'
		WHERE scope='Discovery' AND namespace_uid=? IF cursor=?`, root, ordinaryCursor).MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, session.Query(`ALTER MATERIALIZED VIEW product_variants_by_global WITH synchronous_updates=false`).Exec())
	err = workers[1].RecoverTranslationTargetMaintenanceTurn(t.Context())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "projection holds cannot suppress ordinary target maintenance failures")
	stillRaw, _ = read()
	require.Equal(t, expiredRaw, stillRaw, "unsupported view semantics cannot be adopted or treated as build progress")
	applied, err = session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
		WHERE scope='Discovery' AND namespace_uid=? IF cursor='broken'`, ordinaryCursor, root).MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, session.Query(`ALTER MATERIALIZED VIEW product_variants_by_global WITH synchronous_updates=true`).Exec())
	require.NoError(t, workers[0].RecoverTranslationTargetMaintenanceTurn(t.Context()))
	_, resumed := read()
	require.NotEqual(t, stable.Generation, resumed.Generation)
	require.Equal(t, "BUILDING", resumed.Phase)
	require.Equal(t, 0, resumed.BuildIndex)
	var body, version string
	require.NoError(t, session.Query(`SELECT body,resource_version FROM product_variants_by_namespace
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, "retained", retainedBirth, retainedUID).Scan(&body, &version))
	require.Equal(t, "accepted source", body)
	require.Equal(t, "7", version)
	var copied gocql.UUID
	require.ErrorIs(t, session.Query(`SELECT uid FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, "retained", retainedBirth, retainedUID).Scan(&copied), gocql.ErrNotFound,
		"generation bootstrap must not copy, activate or modify retained source authority")
}
