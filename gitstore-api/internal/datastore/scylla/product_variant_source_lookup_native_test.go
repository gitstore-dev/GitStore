// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeSourceClaimLookupIncarnationIsolation(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespace := "lookup-" + uuid.NewString()
	for _, sku := range []bool{false, true} {
		t.Run(map[bool]string{false: "name", true: "sku"}[sku], func(t *testing.T) {
			for range 2 {
				namespaceUID, uid := uuid.NewString(), uuid.New()
				created := time.Now().UTC().Truncate(time.Millisecond)
				proof := `{"NamespaceUID":"` + namespaceUID + `","WriteToken":"original"}`
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
					(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,product_ref_name,sku,spec,translation_source_identity)
					VALUES (?,?,?,?,?,?,?,?,?,?)`, namespace, gocql.UUID(uuid.MustParse(namespaceUID)), created, gocql.UUID(uid),
					"ExactName", "7", "not-created-yet", "ExactSKU",
					`{"sku":"ExactSKU","productRef":{"name":"not-created-yet"}}`, proof).Exec())
				value := "ExactName"
				if sku {
					value = "ExactSKU"
				}
				owner := scylla.ProductVariantClaimOwnerForTest{
					VariantUID: uid.String(), CreationTimestamp: created, OperationID: uuid.NewString(), WriteFence: "reservation-token",
				}
				require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), store, namespaceUID, value, sku, owner))
				found, err := scylla.ReadProductVariantSourceByClaimForTest(t.Context(), store, namespace, namespaceUID, value, sku)
				require.NoError(t, err)
				require.Equal(t, uid.String(), found.UID)
				require.Equal(t, namespaceUID, found.TranslationTargetSource.NamespaceUID)
				require.Equal(t, "7", found.ResourceVersion)
				_, err = scylla.ReadProductVariantSourceByClaimForTest(t.Context(), store, namespace, uuid.NewString(), value, sku)
				require.ErrorIs(t, err, datastore.ErrNotFound)
				_, err = scylla.ReadProductVariantSourceByClaimForTest(t.Context(), store, namespace+"-wrong", namespaceUID, value, sku)
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				_, err = scylla.ReadProductVariantSourceByClaimForTest(t.Context(), store, namespace, namespaceUID, "exact"+value[5:], sku)
				require.ErrorIs(t, err, datastore.ErrNotFound, "lookup keys are exact, not case-folded")
			}
		})
	}
}

func TestProductVariantNativeSourceClaimLookupRetainsUnprovedClaim(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	for _, state := range []string{"dangling", "malformed", "wrong incarnation", "wrong indexed name", "wrong indexed sku", "retired"} {
		t.Run(state, func(t *testing.T) {
			namespaceUID, uid := uuid.New(), uuid.New()
			created := time.Now().UTC().Truncate(time.Millisecond)
			operation, fence := uuid.NewString(), "reservation-token"
			name, skuValue := "blue", "ExactSKU"
			sku := state == "wrong indexed sku"
			if state != "dangling" && state != "malformed" {
				sourceScope, sourceName, sourceSKU := namespaceUID, name, skuValue
				switch state {
				case "wrong incarnation":
					sourceScope = uuid.New()
				case "wrong indexed name":
					sourceName = "another"
				case "wrong indexed sku":
					sourceSKU = "another"
				}
				proof := `{"NamespaceUID":"` + sourceScope.String() + `","WriteToken":"original"}`
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
					(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,product_ref_name,sku,spec,translation_source_identity,translation_retired)
					VALUES (?,?,?,?,?,?,?,?,?,?,?)`, "shop", gocql.UUID(sourceScope), created, gocql.UUID(uid),
					sourceName, "7", "parent", sourceSKU,
					`{"sku":"`+sourceSKU+`","productRef":{"name":"parent"}}`, proof, state == "retired").Exec())
			}
			if state == "malformed" {
				operation = ""
			}
			table, column, value := "product_variant_names_by_key", "name", name
			if sku {
				table, column, value = "product_variant_skus_by_key", "sku", skuValue
			}
			require.NoError(t, session.Query(`INSERT INTO `+table+` (namespace,`+column+`,uid,creation_timestamp,operation_id,write_fence)
				VALUES (?,?,?,?,?,?)`, namespaceUID.String(), value, gocql.UUID(uid), created, operation, fence).Exec())
			_, err := scylla.ReadProductVariantSourceByClaimForTest(t.Context(), store, "shop", namespaceUID.String(), value, sku)
			expected := datastore.ErrRepairRequired
			if state == "dangling" || state == "retired" {
				expected = datastore.ErrProjectionNotReady
			}
			require.ErrorIs(t, err, expected)
			var retained gocql.UUID
			require.NoError(t, session.Query(`SELECT uid FROM `+table+` WHERE namespace=? AND `+column+`=?`,
				namespaceUID.String(), value).Scan(&retained))
			require.Equal(t, gocql.UUID(uid), retained, "lookup must not compensate by deleting an uncertain reservation")
		})
	}
}
