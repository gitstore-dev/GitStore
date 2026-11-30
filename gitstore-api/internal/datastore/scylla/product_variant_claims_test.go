// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeClaimGrantCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, sku := range []bool{false, true} {
		for _, markOwned := range []bool{false, true} {
			t.Run(fmt.Sprintf("sku=%t/markOwned=%t", sku, markOwned), func(t *testing.T) {
				scope, value := uuid.NewString(), "claim-"+uuid.NewString()
				owner := scylla.ProductVariantClaimOwnerForTest{
					VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
					OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
				}
				grant := scylla.ReserveProductVariantClaimForTest
				if markOwned {
					require.NoError(t, grant(t.Context(), first, scope, value, sku, owner))
					grant = scylla.MarkProductVariantClaimOwnedForTest
				}
				before, beforeErr := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, scope, value, sku)
				if markOwned {
					require.NoError(t, beforeErr)
				} else {
					require.ErrorIs(t, beforeErr, datastore.ErrNotFound)
				}
				publish := func() (bool, error) {
					err := grant(t.Context(), second, scope, value, sku, owner)
					return err == nil, err
				}
				requireProductVariantRetainedCASAdmission(t, first, session, publish)
				held, heldErr := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), second, scope, value, sku)
				require.ErrorIs(t, heldErr, beforeErr)
				require.Equal(t, before, held, "COPY cannot insert or acquire claim ownership")
				applied, err := publish()
				require.NoError(t, err)
				require.True(t, applied)
				after, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, scope, value, sku)
				require.NoError(t, err)
				require.Equal(t, owner.VariantUID, after.VariantUID)
				require.Equal(t, owner.CreationTimestamp, after.CreationTimestamp)
				require.Equal(t, owner.OperationID, after.OperationID)
				require.Equal(t, owner.WriteFence, after.WriteFence)
				require.Equal(t, markOwned, after.Owned)
				require.False(t, after.Closed)
				require.NoError(t, grant(t.Context(), first, scope, value, sku, owner))
				retried, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, scope, value, sku)
				require.NoError(t, err)
				require.Equal(t, after, retried)
			})
		}
	}
}

func TestProductVariantNativeClaimReleaseCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, sku := range []bool{false, true} {
		for _, owned := range []bool{false, true} {
			t.Run(fmt.Sprintf("sku=%t/owned=%t", sku, owned), func(t *testing.T) {
				scope, value := uuid.NewString(), "claim-"+uuid.NewString()
				owner := scylla.ProductVariantClaimOwnerForTest{
					VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
					OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
				}
				require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, scope, value, sku, owner))
				if owned {
					table, column := "product_variant_names_by_key", "name"
					if sku {
						table, column = "product_variant_skus_by_key", "sku"
					}
					require.NoError(t, session.Query("UPDATE "+table+" SET operation_id=? WHERE namespace=? AND "+column+"=?",
						"pv-claim-owned/v1/"+owner.OperationID, scope, value).Exec())
					owner.Owned = true
				}
				before, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, scope, value, sku)
				require.NoError(t, err)
				release := func() (bool, error) {
					return scylla.CompareProductVariantClaimReleaseForTest(t.Context(), second, scope, value, sku, owner)
				}
				requireProductVariantRetainedCASAdmission(t, first, session, release)
				held, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), second, scope, value, sku)
				require.NoError(t, err)
				require.Equal(t, before, held, "COPY cannot delete a claim or mint its owned closure")
				applied, err := release()
				require.NoError(t, err)
				require.True(t, applied)
				after, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, scope, value, sku)
				if owned {
					require.NoError(t, err)
					require.True(t, after.Closed)
					require.Equal(t, before.VariantUID, after.VariantUID)
					require.Equal(t, before.CreationTimestamp, after.CreationTimestamp)
					require.Equal(t, before.OperationID, after.OperationID)
					require.Equal(t, before.WriteFence, after.WriteFence)
					require.Equal(t, before.DiscoveryBucket, after.DiscoveryBucket)
				} else {
					require.ErrorIs(t, err, datastore.ErrNotFound)
				}
				applied, err = scylla.CompareProductVariantClaimReleaseForTest(t.Context(), first, scope, value, sku, owner)
				require.NoError(t, err)
				require.True(t, applied, "independent retry recognizes a completed release")
			})
		}
	}
}

func TestProductVariantNativeRetainedSKUClaimCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	closer := first.(interface {
		CloseProductVariantUnstartedSKUClaim(context.Context, datastore.ProductVariantSKUClaimEvidence) (bool, error)
	})
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%t", closed), func(t *testing.T) {
			before := datastore.ProductVariantSKUClaimEvidence{
				NamespaceUID: uuid.NewString(), SKU: "  Exact-SKU  ", VariantUID: uuid.NewString(),
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
				OperationID:       uuid.NewString(), WriteFence: uuid.NewString(),
			}
			applied, err := closer.CloseProductVariantUnstartedSKUClaim(t.Context(), before)
			require.NoError(t, err)
			require.True(t, applied)
			permission := before
			permission.VariantUID, permission.OperationID, permission.WriteFence = uuid.NewString(), uuid.NewString(), uuid.NewString()
			old, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, before.NamespaceUID, before.SKU, true)
			require.NoError(t, err)
			publish := func() (bool, error) {
				err := scylla.ReplaceProductVariantRetainedSKUClaimForTest(t.Context(), second, permission, before, closed)
				return err == nil, err
			}
			requireProductVariantRetainedCASAdmission(t, first, session, publish)
			held, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), second, before.NamespaceUID, before.SKU, true)
			require.NoError(t, err)
			require.Equal(t, old, held, "COPY cannot consume the previous retained slot permission")
			applied, err = publish()
			require.NoError(t, err)
			require.True(t, applied)
			after, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, before.NamespaceUID, before.SKU, true)
			require.NoError(t, err)
			require.Equal(t, permission.VariantUID, after.VariantUID)
			require.Equal(t, permission.CreationTimestamp, after.CreationTimestamp)
			require.Equal(t, permission.OperationID, after.OperationID)
			require.Equal(t, permission.WriteFence, after.WriteFence)
			require.True(t, after.Owned)
			require.Equal(t, closed, after.Closed)
			require.NoError(t, scylla.ReplaceProductVariantRetainedSKUClaimForTest(t.Context(), first, permission, before, closed))
			retried, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, before.NamespaceUID, before.SKU, true)
			require.NoError(t, err)
			require.Equal(t, after, retried)
		})
	}
}

func TestProductVariantNativeUnstartedSKUClaimClosure(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	type closureStore interface {
		CloseProductVariantUnstartedSKUClaim(context.Context, datastore.ProductVariantSKUClaimEvidence) (bool, error)
	}
	closeFirst, ok := first.(closureStore)
	require.True(t, ok, "native storage must fence a paused absent-slot SKU INSERT before upstream release")
	closeSecond, ok := second.(closureStore)
	require.True(t, ok)
	for _, state := range []string{"close first", "retained COPY", "grant first", "race", "foreign owner", "wrong birth", "wrong operation", "wrong token",
		"cancelled", "unknown marker", "malformed marker", "missing bucket", "wrong bucket",
		"unknown owned marker", "malformed owned marker", "missing owned bucket", "wrong owned bucket"} {
		t.Run(state, func(t *testing.T) {
			evidence := datastore.ProductVariantSKUClaimEvidence{
				NamespaceUID: uuid.NewString(), SKU: "  Exact-SKU  ", VariantUID: uuid.NewString(),
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
				OperationID:       uuid.NewString(), WriteFence: uuid.NewString(),
			}
			owner := scylla.ProductVariantClaimOwnerForTest{
				VariantUID: evidence.VariantUID, CreationTimestamp: evidence.CreationTimestamp,
				OperationID: evidence.OperationID, WriteFence: evidence.WriteFence,
			}
			if state == "retained COPY" {
				requireProductVariantRetainedCASAdmission(t, first, session, func() (bool, error) {
					return closeSecond.CloseProductVariantUnstartedSKUClaim(t.Context(), evidence)
				})
				_, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, evidence.NamespaceUID, evidence.SKU, true)
				require.ErrorIs(t, err, datastore.ErrNotFound, "COPY cannot mint an absent-slot cancellation seal")
			}
			if state == "cancelled" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				applied, err := closeFirst.CloseProductVariantUnstartedSKUClaim(ctx, evidence)
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, applied)
				require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, evidence.NamespaceUID, evidence.SKU, true, owner))
				return
			}
			if state == "grant first" || state == "foreign owner" {
				granted := owner
				if state == "foreign owner" {
					granted.VariantUID = uuid.NewString()
				}
				require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, evidence.NamespaceUID, evidence.SKU, true, granted))
				applied, err := closeSecond.CloseProductVariantUnstartedSKUClaim(t.Context(), evidence)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.False(t, applied)
				current, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), second, evidence.NamespaceUID, evidence.SKU, true)
				require.NoError(t, err)
				require.Equal(t, granted.VariantUID, current.VariantUID)
				require.Equal(t, granted.OperationID, current.OperationID)
				return
			}
			if state == "race" {
				start := make(chan struct{})
				var applied bool
				var closeErr, grantErr error
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					applied, closeErr = closeFirst.CloseProductVariantUnstartedSKUClaim(t.Context(), evidence)
				}()
				go func() {
					defer wg.Done()
					<-start
					grantErr = scylla.ReserveProductVariantClaimForTest(t.Context(), second, evidence.NamespaceUID, evidence.SKU, true, owner)
				}()
				close(start)
				wg.Wait()
				if applied {
					require.NoError(t, closeErr)
					require.ErrorIs(t, grantErr, datastore.ErrConflict)
				} else {
					require.ErrorIs(t, closeErr, datastore.ErrConflict)
					require.NoError(t, grantErr)
					return
				}
			} else {
				applied, err := closeFirst.CloseProductVariantUnstartedSKUClaim(t.Context(), evidence)
				require.NoError(t, err)
				require.True(t, applied)
			}
			if state == "unknown marker" || state == "malformed marker" || state == "missing bucket" || state == "wrong bucket" ||
				state == "unknown owned marker" || state == "malformed owned marker" || state == "missing owned bucket" || state == "wrong owned bucket" {
				if state == "unknown marker" || state == "malformed marker" || state == "unknown owned marker" || state == "malformed owned marker" {
					marker := "pv-claim-closed/v9/" + owner.OperationID
					if state == "malformed marker" {
						marker = "pv-claim-closed/v1/not-a-uuid"
					}
					if state == "unknown owned marker" {
						marker = "pv-claim-owned/v9/" + owner.OperationID
					}
					if state == "malformed owned marker" {
						marker = "pv-claim-owned/v1/not-a-uuid"
					}
					require.NoError(t, session.Query("UPDATE product_variant_skus_by_key SET operation_id=? WHERE namespace=? AND sku=?",
						marker, evidence.NamespaceUID, evidence.SKU).Exec())
					var actual string
					require.NoError(t, session.Query("SELECT operation_id FROM product_variant_skus_by_key WHERE namespace=? AND sku=?",
						evidence.NamespaceUID, evidence.SKU).Consistency(gocql.Serial).Scan(&actual))
					require.Equal(t, marker, actual)
				} else {
					if state == "missing owned bucket" || state == "wrong owned bucket" {
						require.NoError(t, session.Query("UPDATE product_variant_skus_by_key SET operation_id=? WHERE namespace=? AND sku=?",
							"pv-claim-owned/v1/"+owner.OperationID, evidence.NamespaceUID, evidence.SKU).Exec())
					}
					var bucket *string
					if state == "wrong bucket" || state == "wrong owned bucket" {
						wrong := "pv-claim-v1/64"
						bucket = &wrong
					}
					require.NoError(t, session.Query("UPDATE product_variant_skus_by_key SET claim_bucket=? WHERE namespace=? AND sku=?",
						bucket, evidence.NamespaceUID, evidence.SKU).Exec())
					var actual *string
					require.NoError(t, session.Query("SELECT claim_bucket FROM product_variant_skus_by_key WHERE namespace=? AND sku=?",
						evidence.NamespaceUID, evidence.SKU).Consistency(gocql.Serial).Scan(&actual))
					require.Equal(t, bucket, actual)
				}
				applied, err := closeSecond.CloseProductVariantUnstartedSKUClaim(t.Context(), evidence)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.False(t, applied)
				require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), second, evidence.NamespaceUID, evidence.SKU, true, owner),
					datastore.ErrRepairRequired)
				return
			}
			if state == "wrong birth" || state == "wrong operation" || state == "wrong token" {
				changed := evidence
				switch state {
				case "wrong birth":
					changed.CreationTimestamp = changed.CreationTimestamp.Add(time.Second)
				case "wrong operation":
					changed.OperationID = uuid.NewString()
				case "wrong token":
					changed.WriteFence = uuid.NewString()
				}
				applied, err := closeSecond.CloseProductVariantUnstartedSKUClaim(t.Context(), changed)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.False(t, applied)
			}
			applied, err := closeSecond.CloseProductVariantUnstartedSKUClaim(t.Context(), evidence)
			require.NoError(t, err)
			require.False(t, applied, "a fresh actor must recognize only the exact retained closure")
			require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), second, evidence.NamespaceUID, evidence.SKU, true, owner),
				datastore.ErrConflict, "a paused absent-slot INSERT must not resurrect after closure")
			current, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), second, evidence.NamespaceUID, evidence.SKU, true)
			require.NoError(t, err)
			require.True(t, current.Closed)
			require.Equal(t, owner.OperationID, current.OperationID)
			positive, err := scylla.ReadProductVariantSKUClaimEvidenceForTest(t.Context(), second, evidence.NamespaceUID, evidence.SKU)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.Nil(t, positive, "a closed permission is not positive publication evidence")
			released, err := scylla.CompareProductVariantClaimReleaseForTest(t.Context(), second, evidence.NamespaceUID, evidence.SKU, true, owner)
			require.NoError(t, err)
			require.True(t, released)
			require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, evidence.NamespaceUID, evidence.SKU, true, owner),
				datastore.ErrConflict, "known release must retain the absent-slot fence")
			replacement := owner
			replacement.VariantUID = uuid.NewString()
			require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, evidence.NamespaceUID, evidence.SKU, true, replacement),
				datastore.ErrProjectionNotReady, "fresh authority cannot adopt an unfrozen retained slot")
			uid := uuid.MustParse(owner.VariantUID)
			page, err := scylla.ReadProductVariantClaimPageForTest(t.Context(), second, true, int(crc32.ChecksumIEEE(uid[:])%64), nil, 250)
			require.NoError(t, err)
			found := false
			for _, item := range page.Items {
				if item.NamespaceUID == evidence.NamespaceUID && item.Value == evidence.SKU {
					require.True(t, item.Owner.Closed)
					found = true
				}
			}
			require.True(t, found, "retained closure must remain discoverable without a source")
			candidate := &datastore.ProductVariant{
				UID: evidence.VariantUID, Namespace: "unstarted-" + uuid.NewString(), Name: "variant",
				CreationTimestamp: evidence.CreationTimestamp,
				APIVersion:        "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Generation: 1, ResourceVersion: "1",
				ProductRefName: "future", SKU: evidence.SKU, Spec: json.RawMessage(`{"sku":"  Exact-SKU  ","productRef":{"name":"future"}}`), Body: "accepted body",
				TranslationTargetSource: datastore.TranslationTargetSourceIdentity{NamespaceUID: evidence.NamespaceUID, WriteToken: owner.WriteFence, ContentDigest: "initial-proof"},
			}
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, evidence.NamespaceUID, candidate.Name, false, owner))
			_, err = scylla.SnapshotProductVariantInitialSourceForTest(t.Context(), first, candidate, owner)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "initial publication must not qualify the decoded closure as a live claim")
		})
	}
}

func TestProductVariantNativeClaimDiscoveryWithoutSource(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespaceUID, uid := uuid.NewString(), uuid.New()
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uid.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	bucket := fmt.Sprintf("pv-claim-v1/%02d", crc32.ChecksumIEEE(uid[:])%64)
	for _, sku := range []bool{false, true} {
		table, view, column := "product_variant_names_by_key", "product_variant_names_by_bucket", "name"
		if sku {
			table, view, column = "product_variant_skus_by_key", "product_variant_skus_by_bucket", "sku"
		}
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), store, namespaceUID, "claim-only", sku, owner))
		rows, err := session.Query("SELECT namespace,"+column+" FROM "+view+" WHERE claim_bucket=?", bucket).Iter().SliceMap()
		require.NoError(t, err)
		require.Contains(t, rows, map[string]any{"namespace": namespaceUID, column: "claim-only"})
		var namespace string
		require.ErrorIs(t, session.Query("SELECT namespace FROM product_variants_by_uid WHERE uid=?", gocql.UUID(uid)).
			Scan(&namespace), gocql.ErrNotFound, "claim discovery must not require a UID locator or source")
		applied, err := session.Query("DELETE FROM "+table+" WHERE namespace=? AND "+column+"=? IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=?",
			namespaceUID, "claim-only", gocql.UUID(uid), owner.CreationTimestamp, owner.OperationID, owner.WriteFence).
			SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		require.True(t, applied)
		rows, err = session.Query("SELECT namespace,"+column+" FROM "+view+" WHERE claim_bucket=?", bucket).Iter().SliceMap()
		require.NoError(t, err)
		require.NotContains(t, rows, map[string]any{"namespace": namespaceUID, column: "claim-only"},
			"test-owned exact claim deletion must synchronously remove discovery")
	}
}

func TestProductVariantNativeCancelledInitialClaimRecovery(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	for _, sku := range []bool{false, true} {
		for _, state := range []string{"absent", "live", "cancelled", "wrong namespace", "missing proof", "wrong proof token", "not cancelled", "not invalidated", "unclosed token", "retained material",
			"retained metadata", "retained repository", "retained combination", "replacement", "late claim", "concurrent"} {
			t.Run(fmt.Sprintf("sku=%t/%s", sku, state), func(t *testing.T) {
				identity := datastore.ProductVariantIdentity{Namespace: "cancelled-" + uuid.NewString(), Name: "variant", UID: uuid.NewString()}
				namespaceUID := uuid.NewString()
				owner := scylla.ProductVariantClaimOwnerForTest{VariantUID: identity.UID, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
					OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
				t.Cleanup(func() {
					for _, claim := range []struct {
						value string
						sku   bool
					}{{value: identity.Name}, {value: "  Exact-A  ", sku: true}} {
						if claim.sku && !sku {
							continue
						}
						table, column, fence := "product_variant_names_by_key", "name", owner.WriteFence
						if claim.sku {
							table, column = "product_variant_skus_by_key", "sku"
						}
						if state == "replacement" && claim.sku == sku {
							fence = "replacement-fence"
						}
						_, err := session.Query("DELETE FROM "+table+" WHERE namespace=? AND "+column+"=? IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=?",
							namespaceUID, claim.value, mustTranslationUUID(t, identity.UID), owner.CreationTimestamp, owner.OperationID, fence).
							SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
						require.NoError(t, err)
					}
					require.NoError(t, session.Query(`DELETE FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
						identity.Namespace, owner.CreationTimestamp, mustTranslationUUID(t, identity.UID)).Exec())
				})
				candidate := &datastore.ProductVariant{UID: identity.UID, Namespace: identity.Namespace, Name: identity.Name,
					APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Generation: 1, ResourceVersion: "1",
					CreationTimestamp: owner.CreationTimestamp, ProductRefName: "future",
					Spec: json.RawMessage(`{"productRef":{"name":"future"}}`), Body: "accepted body",
					TranslationTargetSource: datastore.TranslationTargetSourceIdentity{NamespaceUID: namespaceUID, WriteToken: owner.WriteFence, ContentDigest: "initial-proof"}}
				value := identity.Name
				require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, identity.Name, false, owner))
				if sku {
					value, candidate.SKU = "  Exact-A  ", "  Exact-A  "
					candidate.Spec = json.RawMessage(`{"sku":"  Exact-A  ","productRef":{"name":"future"}}`)
					require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, value, true, owner))
				}
				publish, err := scylla.SnapshotProductVariantInitialSourceForTest(t.Context(), first, candidate, owner)
				require.NoError(t, err)
				if state == "live" {
					applied, err := publish()
					require.NoError(t, err)
					require.True(t, applied)
				} else if state != "absent" {
					sealed, err := scylla.SealProductVariantInitialSourceForTest(t.Context(), first, identity.Namespace, namespaceUID, identity.Name, owner)
					require.NoError(t, err)
					require.True(t, sealed)
				}
				key := []any{identity.Namespace, owner.CreationTimestamp, mustTranslationUUID(t, identity.UID)}
				update := func(assignments string, args ...any) {
					require.NoError(t, session.Query(`UPDATE product_variants_by_key SET `+assignments+
						` WHERE namespace=? AND creation_timestamp=? AND uid=?`, append(args, key...)...).Exec())
				}
				switch state {
				case "wrong namespace":
					update("namespace_uid=?", mustTranslationUUID(t, uuid.NewString()))
				case "missing proof":
					update("translation_source_identity=null")
				case "wrong proof token":
					update("translation_source_identity=?", fmt.Sprintf(`{"NamespaceUID":%q,"WriteToken":%q,"Canceled":true,"Invalidated":true}`, namespaceUID, uuid.NewString()))
				case "not cancelled", "not invalidated":
					var token string
					require.NoError(t, session.Query(`SELECT write_fence FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`, key...).Scan(&token))
					update("translation_source_identity=?", fmt.Sprintf(`{"NamespaceUID":%q,"WriteToken":%q,"Canceled":%t,"Invalidated":%t}`,
						namespaceUID, token, state != "not cancelled", state != "not invalidated"))
				case "unclosed token":
					update("write_fence=?,translation_source_identity=?", owner.WriteFence,
						fmt.Sprintf(`{"NamespaceUID":%q,"WriteToken":%q,"Canceled":true,"Invalidated":true}`, namespaceUID, owner.WriteFence))
				case "retained material":
					update("kind=?,spec=?,body=?", candidate.Kind, string(candidate.Spec), candidate.Body)
				case "retained metadata":
					update("revision=?,creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,finalizers=?,deletion_timestamp=?,source_path=?,git_commit_sha=?,git_ref=?",
						"revision", "creator", owner.CreationTimestamp, "updater",
						map[string]string{"label": "retained"}, map[string]string{"annotation": "retained"}, []string{"retained"},
						owner.CreationTimestamp, "variant.md", "commit", "main")
				case "retained repository":
					update("repository_id=?", mustTranslationUUID(t, uuid.NewString()))
				case "retained combination":
					update("combination_hash=?", strings.Repeat("a", 64))
				case "replacement":
					table, column := "product_variant_names_by_key", "name"
					if sku {
						table, column = "product_variant_skus_by_key", "sku"
					}
					require.NoError(t, session.Query("UPDATE "+table+" SET write_fence=? WHERE namespace=? AND "+column+"=?",
						"replacement-fence", namespaceUID, value).Exec())
				}
				recoverClaim := func(store datastore.Datastore) (bool, error) {
					return scylla.ReleaseCancelledProductVariantInitialClaimForTest(t.Context(), store, identity, namespaceUID, value, sku, owner)
				}
				released, err := recoverClaim(second)
				switch state {
				case "absent":
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				case "live", "unclosed token":
					require.ErrorIs(t, err, datastore.ErrConflict)
				case "wrong namespace", "missing proof", "wrong proof token", "not cancelled", "not invalidated", "retained material",
					"retained metadata", "retained repository", "retained combination":
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
				case "replacement":
					require.NoError(t, err)
				default:
					require.NoError(t, err)
					require.True(t, released)
					if state == "late claim" {
						require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, value, sku, owner))
						applied, err := publish()
						require.NoError(t, err)
						require.False(t, applied, "a late old claim cannot reopen a cancellation seal")
					}
					if state == "concurrent" {
						require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, value, sku, owner))
						type result struct {
							released bool
							err      error
						}
						results := make(chan result, 2)
						start := make(chan struct{})
						for _, store := range []datastore.Datastore{first, second} {
							go func() {
								<-start
								released, err := recoverClaim(store)
								results <- result{released: released, err: err}
							}()
						}
						close(start)
						for range 2 {
							result := <-results
							require.NoError(t, result.err)
							require.True(t, result.released)
						}
					}
					released, err = recoverClaim(first)
					require.NoError(t, err)
					require.True(t, released, "recovery is idempotent after release or late reservation")
					_, err = scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, namespaceUID, value, sku)
					require.ErrorIs(t, err, datastore.ErrNotFound)
					return
				}
				require.False(t, released)
				retained, err := scylla.ReadProductVariantClaimOwnerForTest(t.Context(), first, namespaceUID, value, sku)
				require.NoError(t, err)
				if state == "replacement" {
					require.Equal(t, "replacement-fence", retained.WriteFence)
				} else {
					require.Equal(t, owner.WriteFence, retained.WriteFence)
				}
			})
		}
	}
}

func TestProductVariantNativeClaimInventoryPages(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	uid := uuid.New()
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uid.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	shard := int(crc32.ChecksumIEEE(uid[:]) % 64)
	scopes := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}
	for _, sku := range []bool{false, true} {
		table, column := "product_variant_names_by_key", "name"
		if sku {
			table, column = "product_variant_skus_by_key", "sku"
		}
		for _, key := range []struct{ namespace, value string }{{scopes[0], "a"}, {scopes[0], "b"}, {scopes[1], "a"}} {
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), store, key.namespace, key.value, sku, owner))
			t.Cleanup(func() {
				_, err := session.Query("DELETE FROM "+table+" WHERE namespace=? AND "+column+"=? IF uid=? AND creation_timestamp=? AND operation_id=?",
					key.namespace, key.value, gocql.UUID(uid), owner.CreationTimestamp, owner.OperationID).
					SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
			})
		}
		page, err := scylla.ReadProductVariantClaimPageForTest(t.Context(), store, sku, shard, nil, 2)
		require.NoError(t, err)
		require.Len(t, page.Items, 2)
		require.Equal(t, "a", page.Items[0].Value)
		require.Equal(t, "b", page.Items[1].Value)
		require.Equal(t, owner.OperationID, page.Items[0].Owner.OperationID)
		require.NotNil(t, page.Next)
		last, err := scylla.ReadProductVariantClaimPageForTest(t.Context(), store, sku, shard, page.Next, 2)
		require.NoError(t, err)
		require.Len(t, last.Items, 1)
		require.Equal(t, scopes[1], last.Items[0].NamespaceUID)
		require.Nil(t, last.Next)

		update := func(fence, expected string) {
			applied, err := session.Query("UPDATE "+table+" SET write_fence=? WHERE namespace=? AND "+column+"=? IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=?",
				fence, scopes[1], "a", gocql.UUID(uid), owner.CreationTimestamp, owner.OperationID, expected).
				SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
			require.True(t, applied)
		}
		update("", owner.WriteFence)
		broken, err := scylla.ReadProductVariantClaimPageForTest(t.Context(), store, sku, shard, nil, 2)
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "lookahead must be rechecked against current claim authority")
		require.Nil(t, broken, "corrupt lookahead must not return partial items or continuation")
		update(owner.WriteFence, "")

		retainedScope := uuid.NewString()
		require.NoError(t, session.Query("INSERT INTO "+table+" (namespace,"+column+",uid,creation_timestamp,operation_id,write_fence) VALUES (?,?,?,?,?,?)",
			retainedScope, "retained", gocql.UUID(uid), owner.CreationTimestamp, owner.OperationID, owner.WriteFence).Exec())
		require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), store, retainedScope, "retained", sku, owner),
			datastore.ErrProjectionNotReady, "exact legacy owner is not verified discovery coverage")
		var bucket *string
		require.NoError(t, session.Query("SELECT claim_bucket FROM "+table+" WHERE namespace=? AND "+column+"=?", retainedScope, "retained").Scan(&bucket))
		require.Nil(t, bucket, "reservation retry must not silently convert retained claims")
	}
}

func TestProductVariantNativeClaimInventoryCap(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespaceUID, uid := uuid.NewString(), uuid.New()
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uid.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	for i := range 251 {
		value := fmt.Sprintf("%03d", i)
		require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), store, namespaceUID, value, false, owner))
		t.Cleanup(func() {
			_, err := session.Query("DELETE FROM product_variant_names_by_key WHERE namespace=? AND name=? IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=?",
				namespaceUID, value, gocql.UUID(uid), owner.CreationTimestamp, owner.OperationID, owner.WriteFence).
				SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
		})
	}
	shard := int(crc32.ChecksumIEEE(uid[:]) % 64)
	page, err := scylla.ReadProductVariantClaimPageForTest(t.Context(), store, false, shard, nil, 250)
	require.NoError(t, err)
	require.Len(t, page.Items, 250)
	require.Equal(t, "249", page.Items[249].Value)
	require.NotNil(t, page.Next)
	last, err := scylla.ReadProductVariantClaimPageForTest(t.Context(), store, false, shard, page.Next, 250)
	require.NoError(t, err)
	require.Len(t, last.Items, 1)
	require.Equal(t, "250", last.Items[0].Value)
	require.Nil(t, last.Next)
}

func TestProductVariantNativeClaimReservations(t *testing.T) {
	first, second := newTestStores(t)
	namespaceUID := uuid.NewString()
	for _, sku := range []bool{false, true} {
		t.Run(map[bool]string{false: "name", true: "sku"}[sku], func(t *testing.T) {
			owners := []scylla.ProductVariantClaimOwnerForTest{
				{VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), OperationID: uuid.NewString(), WriteFence: uuid.NewString()},
				{VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), OperationID: uuid.NewString(), WriteFence: uuid.NewString()},
			}
			start := make(chan struct{})
			type reservationResult struct {
				index int
				err   error
			}
			results := make(chan reservationResult, 2)
			var wait sync.WaitGroup
			for i, store := range []datastore.Datastore{first, second} {
				wait.Go(func() {
					<-start
					err := scylla.ReserveProductVariantClaimForTest(t.Context(), store, namespaceUID, "exact-value", sku, owners[i])
					results <- reservationResult{index: i, err: err}
				})
			}
			close(start)
			wait.Wait()
			close(results)
			winner := -1
			for result := range results {
				if result.err == nil {
					require.Equal(t, -1, winner)
					winner = result.index
				} else {
					require.ErrorIs(t, result.err, datastore.ErrAlreadyExists)
				}
			}
			require.GreaterOrEqual(t, winner, 0)
			owner := owners[winner]
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), second, namespaceUID, "exact-value", sku, owner),
				"lost reservation acknowledgement must be recoverable by exact ownership")
			for _, changed := range []string{"operation", "token", "creation identity"} {
				t.Run(changed, func(t *testing.T) {
					competing := owner
					switch changed {
					case "operation":
						competing.OperationID = uuid.NewString()
					case "token":
						competing.WriteFence = uuid.NewString()
					case "creation identity":
						competing.CreationTimestamp = competing.CreationTimestamp.Add(time.Millisecond)
					}
					require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), second, namespaceUID, "exact-value", sku, competing), datastore.ErrConflict)
					require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), second, namespaceUID, "exact-value", sku, owner),
						"rejected ownership changes must not disturb the retained reservation")
				})
			}

			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), second, uuid.NewString(), "exact-value", sku, owners[1-winner]),
				"same-name namespace replacement must have independent claims")
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID, "Exact-value", sku, owners[1-winner]),
				"claims preserve exact case-sensitive identity")
		})
	}
}

func TestProductVariantNativeClaimsPreserveUnprovedReservations(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespaceUID, uid := uuid.NewString(), uuid.New()
	for _, sku := range []bool{false, true} {
		table, column := "product_variant_names_by_key", "name"
		if sku {
			table, column = "product_variant_skus_by_key", "sku"
		}
		require.NoError(t, session.Query("INSERT INTO "+table+" (namespace,"+column+",uid) VALUES (?,?,?)",
			namespaceUID, "unproved", gocql.UUID(uid)).Exec())
		owner := scylla.ProductVariantClaimOwnerForTest{
			VariantUID: uid.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
		}
		require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), store, namespaceUID, "unproved", sku, owner), datastore.ErrRepairRequired)
		var retained gocql.UUID
		var operation, fence string
		require.NoError(t, session.Query("SELECT uid,operation_id,write_fence FROM "+table+" WHERE namespace=? AND "+column+"=?",
			namespaceUID, "unproved").Scan(&retained, &operation, &fence))
		require.Equal(t, gocql.UUID(uid), retained)
		require.Empty(t, operation)
		require.Empty(t, fence)
	}
}

func TestProductVariantNativeClaimRetirementRelease(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	for _, sku := range []bool{false, true} {
		t.Run(map[bool]string{false: "name", true: "sku"}[sku], func(t *testing.T) {
			for _, state := range []string{"release", "no SKU", "live source", "missing UID retirement", "pending UID retirement", "wrong UID birth", "stale version",
				"replacement claim", "changed claim token", "changed claim operation", "changed claim birth", "malformed claim"} {
				if state == "no SKU" && !sku {
					continue
				}
				t.Run(state, func(t *testing.T) {
					namespaceUID, uid := uuid.New(), uuid.New()
					created := time.Now().UTC().Truncate(time.Millisecond)
					deleting := created.Add(time.Second)
					identity := datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant-" + uid.String(), UID: uid.String()}
					value := identity.Name
					if sku {
						value = "sku-" + uid.String()
					}
					storedSKU := value
					if state == "no SKU" {
						storedSKU = ""
					}
					var retired *bool
					if state != "live source" {
						flag := true
						retired = &flag
					}
					require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
						(namespace,namespace_uid,creation_timestamp,uid,name,sku,resource_version,translation_source_identity,translation_retired,
						write_fence,deletion_timestamp) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, "shop", gocql.UUID(namespaceUID), created,
						gocql.UUID(uid), identity.Name, storedSKU, "7", `{"NamespaceUID":"`+namespaceUID.String()+`"}`, retired,
						"closed-source-fence", deleting).Exec())
					require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
						gocql.UUID(uid), "shop", created).Exec())
					if state != "missing UID retirement" {
						namespace, permanent := "shop", state != "pending UID retirement"
						if state == "wrong UID birth" {
							namespace = "foreign"
						}
						require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
							(kind,uid,retired,namespace,creation_timestamp) VALUES (?,?,?,?,?)`,
							"ProductVariant", gocql.UUID(uid), permanent, namespace, created).Exec())
					}
					owner := scylla.ProductVariantClaimOwnerForTest{
						VariantUID: uid.String(), CreationTimestamp: created, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
					}
					if state == "no SKU" {
						foreignUID := gocql.UUID(uuid.New())
						require.NoError(t, session.Query(`INSERT INTO product_variant_skus_by_key (namespace,sku,uid) VALUES (?,?,?)`,
							namespaceUID.String(), "", foreignUID).Exec())
						released, err := scylla.ReleaseRetiredProductVariantClaimForTest(t.Context(), second, identity, "7", true, owner)
						require.NoError(t, err)
						require.True(t, released, "an empty SKU has no claim to release")
						var retained gocql.UUID
						require.NoError(t, session.Query(`SELECT uid FROM product_variant_skus_by_key WHERE namespace=? AND sku=?`,
							namespaceUID.String(), "").Scan(&retained))
						require.Equal(t, foreignUID, retained, "do not invent an empty-SKU claim key")
						return
					}
					require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), value, sku, owner))
					table, column := "product_variant_names_by_key", "name"
					if sku {
						table, column = "product_variant_skus_by_key", "sku"
					}
					expectedUID, expectedToken := gocql.UUID(uid), owner.WriteFence
					if state == "replacement claim" || state == "changed claim token" || state == "malformed claim" {
						changedUID, changedToken := gocql.UUID(uid), any(uuid.NewString())
						if state == "replacement claim" {
							changedUID = gocql.UUID(uuid.New())
						} else if state == "malformed claim" {
							changedToken = nil
						}
						applied, err := session.Query("UPDATE "+table+" SET uid=?,write_fence=? WHERE namespace=? AND "+column+"=? IF write_fence=?",
							changedUID, changedToken, namespaceUID.String(), value, owner.WriteFence).
							Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
						require.NoError(t, err)
						require.True(t, applied)
						expectedUID = changedUID
						if changedToken == nil {
							expectedToken = ""
						} else {
							expectedToken = changedToken.(string)
						}
					}
					if state == "changed claim operation" || state == "changed claim birth" {
						changedColumn, changedValue := "operation_id", any(uuid.NewString())
						if state == "changed claim birth" {
							changedColumn, changedValue = "creation_timestamp", created.Add(time.Millisecond)
						}
						applied, err := session.Query("UPDATE "+table+" SET "+changedColumn+"=? WHERE namespace=? AND "+column+"=? IF write_fence=?",
							changedValue, namespaceUID.String(), value, owner.WriteFence).
							Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
						require.NoError(t, err)
						require.True(t, applied)
					}
					replacementScope, replacementUID := uuid.NewString(), uuid.NewString()
					if state == "release" {
						require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, replacementScope, value, sku,
							scylla.ProductVariantClaimOwnerForTest{VariantUID: replacementUID, CreationTimestamp: created,
								OperationID: uuid.NewString(), WriteFence: uuid.NewString()}))
					}
					version := "7"
					if state == "stale version" {
						version = "8"
					}
					released, err := scylla.ReleaseRetiredProductVariantClaimForTest(t.Context(), second, identity, version, sku, owner)
					if state == "release" {
						require.NoError(t, err)
						require.True(t, released)
						released, err = scylla.ReleaseRetiredProductVariantClaimForTest(t.Context(), first, identity, version, sku, owner)
						require.NoError(t, err)
						require.True(t, released, "lost delete acknowledgement must be recoverable")
						require.ErrorIs(t, session.Query("SELECT uid FROM "+table+" WHERE namespace=? AND "+column+"=?",
							namespaceUID.String(), value).Scan(new(gocql.UUID)), gocql.ErrNotFound)
						var retained gocql.UUID
						require.NoError(t, session.Query("SELECT uid FROM "+table+" WHERE namespace=? AND "+column+"=?",
							replacementScope, value).Scan(&retained))
						require.Equal(t, replacementUID, retained.String(), "same-name namespace replacement retains its own claims")
						require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), value, sku,
							scylla.ProductVariantClaimOwnerForTest{VariantUID: uuid.NewString(), CreationTimestamp: created,
								OperationID: uuid.NewString(), WriteFence: uuid.NewString()}))
						released, err = scylla.ReleaseRetiredProductVariantClaimForTest(t.Context(), second, identity, version, sku, owner)
						require.NoError(t, err)
						require.False(t, released, "old retirement cannot delete the replacement winner")
						return
					}
					require.False(t, released)
					switch state {
					case "replacement claim", "changed claim token", "changed claim operation", "changed claim birth":
						require.NoError(t, err)
					case "live source", "missing UID retirement", "pending UID retirement":
						require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					case "stale version":
						require.ErrorIs(t, err, datastore.ErrConflict)
					default:
						require.ErrorIs(t, err, datastore.ErrRepairRequired)
					}
					var savedUID gocql.UUID
					var savedToken string
					require.NoError(t, session.Query("SELECT uid,write_fence FROM "+table+" WHERE namespace=? AND "+column+"=?",
						namespaceUID.String(), value).Scan(&savedUID, &savedToken))
					require.Equal(t, expectedUID, savedUID)
					require.Equal(t, expectedToken, savedToken)
				})
			}
		})
	}
}

func TestProductVariantNativeClaimAbortedSKUCompensation(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	for _, state := range []string{"abort", "active", "unfenced", "published", "assigned", "terminating", "missing locator", "wrong birth", "replacement claim"} {
		t.Run(state, func(t *testing.T) {
			namespaceUID, uid := uuid.New(), uuid.New()
			created := time.Now().UTC().Truncate(time.Millisecond)
			identity := datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant-" + uid.String(), UID: uid.String()}
			value := "sku-" + uid.String()
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,product_ref_name,spec,translation_source_identity)
				VALUES (?,?,?,?,?,?,?,?,?)`, "shop", gocql.UUID(namespaceUID), created, gocql.UUID(uid), identity.Name, "7", "parent",
				`{"productRef":{"name":"parent"}}`, `{"NamespaceUID":"`+namespaceUID.String()+`"}`).Exec())
			if state != "missing locator" {
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
					gocql.UUID(uid), "shop", created).Exec())
			}
			source, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
			require.NoError(t, err)
			candidate := *source
			candidate.ResourceVersion, candidate.SKU = "8", value
			candidate.Spec = []byte(`{"sku":"` + value + `","productRef":{"name":"parent"}}`)
			digest, err := datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Identity: identity, Kind: datastore.ProductVariantMutationUpdate,
				ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: digest,
			}
			owner := scylla.ProductVariantClaimOwnerForTest{
				VariantUID: uid.String(), CreationTimestamp: created, OperationID: mutation.OperationID, WriteFence: uuid.NewString(),
			}
			if state != "unfenced" {
				reserved, err := scylla.ReserveProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(), mutation)
				require.NoError(t, err)
				owner.WriteFence = reserved.WriteFence
			}
			if state == "wrong birth" {
				owner.CreationTimestamp = owner.CreationTimestamp.Add(time.Millisecond)
			}
			require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), value, true, owner))
			var delayed func() (bool, error)
			if state == "abort" {
				raw, err := json.Marshal(mutation)
				require.NoError(t, err)
				delayed = func() (bool, error) {
					return session.Query(`UPDATE product_variants_by_key SET sku=?,spec=?,resource_version=?
						WHERE namespace=? AND creation_timestamp=? AND uid=?
						IF resource_version=? AND write_fence=? AND mutation_intent=?`,
						value, string(candidate.Spec), "8", "shop", created, gocql.UUID(uid), "7", owner.WriteFence, string(raw)).
						WithContext(t.Context()).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				}
				released, err := scylla.ReleaseAbortedProductVariantSKUClaimForTest(t.Context(), second, identity, "7", value, owner)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.False(t, released, "active authority must be fenced before compensation")
			}
			if state != "active" && state != "unfenced" {
				require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), second, "shop", created, uid.String(),
					identity, "7", owner.WriteFence, false))
			}
			switch state {
			case "published", "assigned", "terminating":
				column, changed := "resource_version", any("8")
				if state == "assigned" {
					column, changed = "sku", value
				} else if state == "terminating" {
					column, changed = "deletion_timestamp", created.Add(time.Second)
				}
				statement := "UPDATE product_variants_by_key SET " + column + "=?"
				values := []any{changed}
				if state == "assigned" {
					statement += ",spec=?"
					values = append(values, string(candidate.Spec))
				}
				statement += " WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?"
				values = append(values, "shop", created, gocql.UUID(uid), "7")
				applied, err := session.Query(statement, values...).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			case "replacement claim":
				applied, err := session.Query(`UPDATE product_variant_skus_by_key SET uid=? WHERE namespace=? AND sku=? IF uid=?`,
					gocql.UUID(uuid.New()), namespaceUID.String(), value, gocql.UUID(uid)).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			released, err := scylla.ReleaseAbortedProductVariantSKUClaimForTest(t.Context(), first, identity, "7", value, owner)
			if state == "abort" {
				require.NoError(t, err)
				require.True(t, released)
				released, err = scylla.ReleaseAbortedProductVariantSKUClaimForTest(t.Context(), second, identity, "7", value, owner)
				require.NoError(t, err)
				require.True(t, released)
				applied, err := delayed()
				require.NoError(t, err)
				require.False(t, applied, "old writer cannot publish after its provisional claim is released")
				return
			}
			require.False(t, released)
			switch state {
			case "replacement claim":
				require.NoError(t, err)
			case "unfenced":
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			case "missing locator":
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			default:
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
			var retained gocql.UUID
			require.NoError(t, session.Query(`SELECT uid FROM product_variant_skus_by_key WHERE namespace=? AND sku=?`,
				namespaceUID.String(), value).Scan(&retained))
			if state == "replacement claim" {
				require.NotEqual(t, gocql.UUID(uid), retained)
			} else {
				require.Equal(t, gocql.UUID(uid), retained)
			}
		})
	}
}

func TestProductVariantNativeClaimsRejectUnprovedIdentity(t *testing.T) {
	store := newTestStore(t)
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
	}
	for _, invalid := range []string{"namespace name", "nil namespace UID", "empty value", "whitespace SKU", "bad owner", "zero timestamp", "empty operation", "empty token"} {
		t.Run(invalid, func(t *testing.T) {
			namespaceUID, value, candidate := uuid.NewString(), "exact-value", owner
			switch invalid {
			case "namespace name":
				namespaceUID = "shop"
			case "nil namespace UID":
				namespaceUID = uuid.Nil.String()
			case "empty value":
				value = ""
			case "whitespace SKU":
				value = " \t "
			case "bad owner":
				candidate.VariantUID = "bad"
			case "zero timestamp":
				candidate.CreationTimestamp = time.Time{}
			case "empty operation":
				candidate.OperationID = ""
			case "empty token":
				candidate.WriteFence = ""
			}
			require.ErrorIs(t, scylla.ReserveProductVariantClaimForTest(t.Context(), store, namespaceUID, value, true, candidate), datastore.ErrInvalidArgument)
		})
	}
}
