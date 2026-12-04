// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeHeadPermissionClosure(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	type permissionStore interface {
		CloseProductVariantUnstartedRelation(context.Context, *datastore.ProductVariantRelationHead) (*datastore.ProductVariantRelationHead, error)
	}
	closerA, supported := first.(permissionStore)
	require.True(t, supported, "upstream recovery must be able to revoke a frozen, unstarted head grant")
	closerB, supported := second.(permissionStore)
	require.True(t, supported)
	for _, state := range []string{"close first", "terminating close", "grant first", "race", "later head", "metadata drift", "epoch exhausted"} {
		t.Run(state, func(t *testing.T) {
			initial := &datastore.ProductVariantRelationHead{
				Key:   datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
				Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
			}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, initial))
			before := *initial
			before.Epoch, before.BlockingCount = 2, 3
			before.CoverageEpoch, before.CoveragePhase = uuid.NewString(), datastore.ProductVariantRelationServing
			if state == "terminating close" {
				before.Phase = datastore.ProductVariantRelationTerminating
			}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, initial, &before))
			persisted, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
			require.NoError(t, err)
			before = *persisted
			pending := before
			mutationKind := datastore.ProductVariantMutationUpdate
			if before.Phase == datastore.ProductVariantRelationTerminating {
				mutationKind = datastore.ProductVariantMutationStatus
			}
			require.NoError(t, datastore.ReserveProductVariantRelation(&pending, before.Key, before.Epoch, datastore.ProductVariantRelationIntent{
				ParentResourceVersion: before.ResourceVersion,
				Mutation: datastore.ProductVariantMutationIntent{
					OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{
						Namespace: "shop", Name: "variant", UID: uuid.NewString(),
					},
					Kind: mutationKind, ExpectedResourceVersion: "1", NextResourceVersion: "2",
					ParentUID: before.Key.ProductUID, ParentEpoch: before.Epoch + 1,
					CandidateDigest: strings.Repeat("a", 64),
				},
			}))
			switch state {
			case "grant first":
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, &before, &pending))
				closed, err := closerB.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.Nil(t, closed)
				closed, err = closerA.CloseProductVariantUnstartedRelation(t.Context(), &pending)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument)
				require.Nil(t, closed, "started authority is not an unstarted permission")
				retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
				require.NoError(t, err)
				require.Equal(t, &pending, retained)
			case "race":
				start := make(chan struct{})
				closed := make(chan error, 1)
				granted := make(chan error, 1)
				go func() {
					<-start
					_, err := closerA.CloseProductVariantUnstartedRelation(t.Context(), &before)
					closed <- err
				}()
				go func() {
					<-start
					granted <- scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, &before, &pending)
				}()
				close(start)
				closeErr, grantErr := <-closed, <-granted
				require.NotEqual(t, closeErr == nil, grantErr == nil, "head grant and permission closure cannot both win")
				if closeErr != nil {
					require.ErrorIs(t, closeErr, datastore.ErrConflict)
				}
				if grantErr != nil {
					require.ErrorIs(t, grantErr, datastore.ErrConflict)
				}
			case "epoch exhausted":
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET epoch=?
					WHERE namespace_uid=? AND product_uid=?`, int64(math.MaxInt64),
					mustTranslationUUID(t, before.Key.NamespaceUID), mustTranslationUUID(t, before.Key.ProductUID)).Exec())
				before.Epoch = math.MaxInt64
				retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
				require.NoError(t, err)
				require.Equal(t, &before, retained)
				closed, err := closerA.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.Nil(t, closed)
			case "metadata drift":
				for _, field := range []string{"blockers", "parent version", "coverage"} {
					changed := before
					switch field {
					case "blockers":
						changed.BlockingCount++
					case "parent version":
						changed.ResourceVersion = "other"
					case "coverage":
						changed.CoverageEpoch = uuid.NewString()
					}
					closed, err := closerB.CloseProductVariantUnstartedRelation(t.Context(), &changed)
					require.ErrorIs(t, err, datastore.ErrConflict, field)
					require.Nil(t, closed)
				}
				retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
				require.NoError(t, err)
				require.Equal(t, &before, retained, "mismatched permission metadata cannot rewrite head authority")
			default:
				expected := before
				expected.Epoch++
				closed, err := closerA.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.NoError(t, err)
				require.Equal(t, &expected, closed, "closure only advances epoch; blockers, phase, parent version and coverage survive")
				retried, err := closerB.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.NoError(t, err)
				require.Equal(t, closed, retried, "a fresh actor recognizes only the exact revoked head preimage")
				require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, &before, &pending),
					datastore.ErrConflict, "a frozen old head grant cannot be installed after upstream permission closure")
				if state == "later head" {
					later := *closed
					later.Epoch++
					later.ResourceVersion = "8"
					require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, closed, &later))
					retried, err = closerB.CloseProductVariantUnstartedRelation(t.Context(), &before)
					require.ErrorIs(t, err, datastore.ErrConflict)
					require.Nil(t, retried, "retry cannot adopt later authority as its own closure")
				}
			}
		})
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	closed, err := closerA.CloseProductVariantUnstartedRelation(canceled, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, closed)
}

func TestProductVariantNativeHeadCompareAndSwap(t *testing.T) {
	first, second := newTestStores(t)
	stable := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, stable))
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, nil, stable),
		"lost initialization acknowledgement must be idempotent")
	type result struct {
		head *datastore.ProductVariantRelationHead
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wait sync.WaitGroup
	for _, store := range []datastore.Datastore{first, second} {
		wait.Go(func() {
			pending := *stable
			intent := datastore.ProductVariantRelationIntent{
				ParentResourceVersion: stable.ResourceVersion,
				Mutation: datastore.ProductVariantMutationIntent{
					OperationID: uuid.NewString(),
					Identity:    datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: uuid.NewString()},
					Kind:        datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "1", NextResourceVersion: "2",
					ParentUID: stable.Key.ProductUID, ParentEpoch: stable.Epoch + 1,
					CandidateDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
			}
			err := datastore.ReserveProductVariantRelation(&pending, stable.Key, stable.Epoch, intent)
			if err == nil {
				<-start
				err = scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, stable, &pending)
			}
			results <- result{head: &pending, err: err}
		})
	}
	close(start)
	wait.Wait()
	close(results)
	var winner *datastore.ProductVariantRelationHead
	for result := range results {
		if result.err == nil {
			require.Nil(t, winner)
			winner = result.head
		} else {
			require.ErrorIs(t, result.err, datastore.ErrConflict)
		}
	}
	require.NotNil(t, winner)
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, stable, winner),
		"an exact pending reservation retry must inspect retained authority")
	binding, err := datastore.DecodeProductVariantRelationIntent(winner, winner.Key, winner.Epoch, winner.OperationID)
	require.NoError(t, err)
	binding.VariantWriteFence = uuid.NewString()
	bound := *winner
	bound.Intent, err = json.Marshal(binding)
	require.NoError(t, err)
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, winner, &bound))
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, winner, &bound),
		"an exact token binding retry is idempotent")
	substituted := bound
	binding.VariantWriteFence = uuid.NewString()
	substituted.Intent, err = json.Marshal(binding)
	require.NoError(t, err)
	require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, &bound, &substituted), datastore.ErrInvalidArgument,
		"same-epoch storage cannot replace a bound authoritative token")
	winner = &bound
	advanced := *stable
	advanced.Epoch = winner.Epoch + 1
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, winner, &advanced))
	require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, stable, winner), datastore.ErrConflict,
		"a delayed actor cannot resurrect an old pending epoch")
	replacement := *stable
	replacement.Key.ProductUID = uuid.NewString()
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, nil, &replacement))
	require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, winner, &replacement), datastore.ErrInvalidArgument)
}

func TestProductVariantNativeHeadRetainsMalformedState(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	for _, state := range []string{"empty nullable fields", "zero epoch", "dangling operation", "invalid pending bucket"} {
		t.Run(state, func(t *testing.T) {
			key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
			epoch, operation := int64(1), ""
			switch state {
			case "zero epoch":
				epoch = 0
			case "dangling operation":
				operation = uuid.NewString()
			}
			require.NoError(t, session.Query(`INSERT INTO product_variant_relation_heads_by_product
				(namespace_uid,product_uid,epoch,phase,blocking_count,operation_id,intent,resource_version,coverage_epoch,coverage_phase)
				VALUES (?,?,?,?,?,?,?,?,?,?)`, gocql.UUID(uuid.MustParse(key.NamespaceUID)), gocql.UUID(uuid.MustParse(key.ProductUID)),
				epoch, "STABLE", int64(0), operation, "", "1", "", "").Exec())
			if state == "invalid pending bucket" {
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket=?
					WHERE namespace_uid=? AND product_uid=?`, "", gocql.UUID(uuid.MustParse(key.NamespaceUID)),
					gocql.UUID(uuid.MustParse(key.ProductUID))).Exec())
			}
			head := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1",
			}
			if state == "empty nullable fields" {
				next := *head
				next.Epoch, next.ResourceVersion = 2, "2"
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &next))
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &next))
			} else {
				require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, nil, head), datastore.ErrRepairRequired)
				var retainedEpoch int64
				var retainedOperation, version string
				require.NoError(t, session.Query(`SELECT epoch,operation_id,resource_version FROM product_variant_relation_heads_by_product
					WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(key.NamespaceUID)), gocql.UUID(uuid.MustParse(key.ProductUID))).
					Scan(&retainedEpoch, &retainedOperation, &version))
				require.Equal(t, epoch, retainedEpoch)
				require.Equal(t, operation, retainedOperation)
				require.Equal(t, "1", version)
			}
		})
	}
}

func TestProductVariantNativeHeadCurrentParentOptions(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	authored := `{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`
	for _, state := range []string{"healthy", "no axes", "legacy flat", "mixed", "unsupported", "invalid title", "malformed spec",
		"missing spec", "stale version", "terminating", "retired"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "options-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			source := authored
			var wantError error
			switch state {
			case "no axes":
				source = `{"title":"Parent","options":[]}`
			case "legacy flat":
				source, wantError = `{"options":[{"name":"color","title":"Color","values":["black"]}]}`, datastore.ErrRepairRequired
			case "mixed":
				source, wantError = `{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[]},"name":"color"}]}`, datastore.ErrRepairRequired
			case "unsupported":
				source, wantError = `{"options":[{"key":"color","definitionRef":{"name":"color"}}]}`, datastore.ErrRepairRequired
			case "invalid title":
				source, wantError = `{"options":[{"key":"color","inline":{"title":" ","dataType":"Choice","values":[]}}]}`, datastore.ErrRepairRequired
			case "malformed spec":
				source, wantError = `{`, datastore.ErrRepairRequired
			}
			parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(source)}
			if state == "malformed spec" {
				parent.Spec = json.RawMessage(authored)
			}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			column, value := "", any(nil)
			switch state {
			case "malformed spec":
				column, value = "spec", source
			case "missing spec":
				column, wantError = "spec", datastore.ErrProjectionNotReady
			case "stale version":
				column, value, wantError = "resource_version", "8", datastore.ErrConflict
			case "terminating":
				column, value, wantError = "deletion_timestamp", parent.CreationTimestamp.Add(time.Second), datastore.ErrConflict
			case "retired":
				column, value, wantError = "translation_retired", true, datastore.ErrProjectionNotReady
			}
			if column != "" {
				applied, err := session.Query(`UPDATE products_by_key SET `+column+`=?
					WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
					value, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID)), "7").
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			actual, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), second, parent.Namespace, parent.Name, key, "7")
			if wantError != nil {
				require.ErrorIs(t, err, wantError)
				require.Nil(t, actual)
				return
			}
			require.NoError(t, err)
			require.Equal(t, parent.UID, actual.Parent.UID)
			require.Equal(t, "7", actual.Parent.ResourceVersion)
			require.Equal(t, namespace.UID, actual.Parent.TranslationTargetSource.NamespaceUID)
			require.Empty(t, actual.Parent.Spec)
			require.Empty(t, actual.Parent.Body)
			require.Empty(t, actual.Parent.Status)
			if state == "no axes" {
				require.Empty(t, actual.Options)
				return
			}
			require.Equal(t, []catalog.ProductOptionKeySet{{OptionKey: "color", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"black"}}}, actual.Options)
			change := func(spec, from, to string) {
				applied, err := session.Query(`UPDATE products_by_key SET spec=?,resource_version=?
					WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
					spec, to, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID)), from).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			change(`{"options":[{"key":"color","inline":{"title":"Renamed","dataType":"Choice","values":[{"key":"black","title":"Renamed"}]}}]}`, "7", "8")
			stale, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), first, parent.Namespace, parent.Name, key, "7")
			require.ErrorIs(t, err, datastore.ErrConflict)
			require.Nil(t, stale)
			renamed, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), first, parent.Namespace, parent.Name, key, "8")
			require.NoError(t, err)
			require.Equal(t, actual.CompatibilityHash, renamed.CompatibilityHash, "titles do not change key compatibility")
			require.Equal(t, "8", renamed.Parent.ResourceVersion, "compatibility equality does not certify old material")
			change(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"white","title":"White"}]}}]}`, "8", "9")
			removed, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), second, parent.Namespace, parent.Name, key, "9")
			require.NoError(t, err)
			require.NotEqual(t, actual.CompatibilityHash, removed.CompatibilityHash)
			_, _, err = catalog.ResolveProductVariantOptionKeys(removed.Options, []catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
			require.Error(t, err)
			change(authored, "9", "10")
			restored, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), first, parent.Namespace, parent.Name, key, "10")
			require.NoError(t, err)
			require.Equal(t, actual.CompatibilityHash, restored.CompatibilityHash)
			require.Equal(t, "10", restored.Parent.ResourceVersion)
		})
	}
}

func TestProductVariantNativeCooperatingProductStatus(t *testing.T) {
	first, second := newTestStores(t)
	for _, state := range []string{"unconverted", "stable", "pending variant"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-status-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`)}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable,
				BlockingCount: 1, ResourceVersion: "7", CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing}
			if state != "unconverted" {
				initial := *head
				initial.BlockingCount, initial.CoverageEpoch, initial.CoveragePhase = 0, "", ""
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, &initial))
				head.Epoch = 2
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, &initial, head))
			}
			if state == "pending variant" {
				pending := *head
				mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(),
					Identity: datastore.ProductVariantIdentity{Namespace: namespace.Name, Name: "variant", UID: uuid.NewString()},
					Kind:     datastore.ProductVariantMutationStatus, ExpectedResourceVersion: "7", NextResourceVersion: "8",
					ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: strings.Repeat("a", 64)}
				require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, head.Epoch, datastore.ProductVariantRelationIntent{
					Mutation: mutation, ParentResourceVersion: "7",
				}))
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, head, &pending))
				head = &pending
			}
			actual, err := second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, datastore.ProductStatusPatch{
				ResourceVersion: "7", Conditions: []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse,
					ObservedGeneration: 3, Reason: "Revalidating"}},
			})
			if state == "pending variant" {
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.Nil(t, actual)
				retained, err := first.GetProduct(t.Context(), parent.UID)
				require.NoError(t, err)
				require.Equal(t, "7", retained.ResourceVersion, "pending child work must fence the parent source CAS")
			} else {
				require.NoError(t, err)
				require.Equal(t, "8", actual.ResourceVersion)
				require.Equal(t, int64(3), actual.Generation)
			}
			if state != "unconverted" {
				saved, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
				require.NoError(t, err)
				if state == "stable" {
					require.Equal(t, "8", saved.ResourceVersion)
					require.Greater(t, saved.Epoch, head.Epoch)
					require.Equal(t, datastore.ProductVariantRelationStable, saved.Phase)
					require.Empty(t, saved.Intent)
				} else {
					require.Equal(t, head, saved)
				}
				require.Equal(t, int64(1), saved.BlockingCount)
			}
		})
	}
}

func nativeProductVariantParentMaintenanceCursor(t *testing.T, session *gocql.Session, key datastore.ProductVariantRelationKey) {
	t.Helper()
	cursor, err := json.Marshal(struct{ Version, Shard int }{
		Version: 1, Shard: scylla.PendingProductVariantRelationShardForTest(key),
	})
	require.NoError(t, err)
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
		(scope,namespace_uid,cursor) VALUES ('VariantParentMutations',?,?)`, root, string(cursor)).Exec())
}

func TestProductVariantNativeParentStatusInterleaving(t *testing.T) {
	first, second := newTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-interleave-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`)}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	patch := datastore.ProductStatusPatch{ResourceVersion: "7", Conditions: []catalog.Condition{
		{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, ObservedGeneration: 3, Reason: "Revalidating"},
	}}
	restore := scylla.RunMutationBeforeForTest(first, "commit-target-source", func() {
		actual, err := second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
		assert.ErrorIs(t, err, datastore.ErrConflict)
		assert.Nil(t, actual)
		pending, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
		if !assert.NoError(t, err) {
			return
		}
		candidate := *pending
		mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(),
			Identity: datastore.ProductVariantIdentity{Namespace: namespace.Name, Name: "variant", UID: uuid.NewString()},
			Kind:     datastore.ProductVariantMutationStatus, ExpectedResourceVersion: "7", NextResourceVersion: "8",
			ParentUID: parent.UID, ParentEpoch: candidate.Epoch + 1, CandidateDigest: strings.Repeat("a", 64)}
		assert.ErrorIs(t, datastore.ReserveProductVariantRelation(&candidate, key, pending.Epoch,
			datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "7"}), datastore.ErrConflict)
	})
	actual, err := first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	restore()
	require.NoError(t, err)
	require.Equal(t, "8", actual.ResourceVersion)
	actual.Spec = json.RawMessage(`{"title":"Not yet guarded"}`)
	actual.ResourceVersion = "9"
	require.ErrorIs(t, second.UpdateProduct(t.Context(), actual, "8"), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, second.DeleteProductWithResourceVersion(t.Context(), actual.UID, "8"), datastore.ErrProjectionNotReady)
}

func TestProductVariantNativeParentStatusOwnerReferences(t *testing.T) {
	first, second := newTestStores(t)
	raw := newRawSession(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-owners-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	ownerUID := uuid.NewString()
	references, err := json.Marshal([]catalog.OwnerReference{{APIVersion: "storage.gitstore.dev/v1beta1",
		Kind: "Repository", Name: "repository", UID: ownerUID, BlockOwnerDeletion: true}})
	require.NoError(t, err)
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
		OwnerReferences: references}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	_, err = first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name,
		datastore.ProductStatusPatch{ResourceVersion: "7", OwnerReferences: json.RawMessage(`[]`)})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "membership changes must wait for their cooperating adapter")
	patch := datastore.ProductStatusPatch{ResourceVersion: "7"}
	actual, err := first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	require.NoError(t, err)
	require.Equal(t, "8", actual.ResourceVersion)
	late, err := scylla.SnapshotProductVariantParentOwnerReferencesForTest(t.Context(), second, parent.UID)
	require.NoError(t, err)
	patch.ResourceVersion = "8"
	_, err = second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	require.NoError(t, err)
	require.NoError(t, late())
	var version string
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM owner_reference_dependents WHERE namespace=? AND repository_id='' AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?",
		namespace.Name, ownerUID, parent.UID,
	).Consistency(gocql.Serial).Scan(&version))
	require.Equal(t, "9", version, "a captured old publisher must not regress newer owner metadata")
	require.NoError(t, raw.Query(
		"UPDATE owner_reference_dependents SET resource_version=null,name=null WHERE namespace=? AND repository_id='' AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?",
		namespace.Name, ownerUID, parent.UID,
	).Exec())
	patch.ResourceVersion = "9"
	_, err = first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	require.NoError(t, err, "nullable derived metadata must converge without manual repair")
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM owner_reference_dependents WHERE namespace=? AND repository_id='' AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?",
		namespace.Name, ownerUID, parent.UID,
	).Consistency(gocql.Serial).Scan(&version))
	require.Equal(t, "10", version)
}

func TestProductVariantNativeParentStatusChangedSource(t *testing.T) {
	first, second := newTestStores(t)
	raw := newRawSession(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-corrupt-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`)}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	restore := scylla.RunMutationBeforeForTest(first, "commit-target-source", func() {
		assert.NoError(t, raw.Query(
			"UPDATE products_by_key SET spec=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
			`{"title":"Unversioned authority change"}`, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID)),
		).Exec())
	})
	actual, err := first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, datastore.ProductStatusPatch{ResourceVersion: "7"})
	restore()
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, actual)
	pending, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_STATUS"), pending.Phase,
		"candidate DTOs are not authoritative completion proof")
	_, err = scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, pending.Epoch, pending.OperationID)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
	require.NoError(t, err)
	require.Equal(t, pending, retained, "an authoritative conflict must not be guessed away")
}

func nativeProductVariantParentUpdateFixture(t *testing.T, store datastore.Datastore, customize ...func(*datastore.Product)) (*datastore.Product, *datastore.ProductVariantRelationHead, *datastore.Product) {
	t.Helper()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-update-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
		Body: "Original", Status: json.RawMessage(`{"conditions":[]}`)}
	for _, customize := range customize {
		customize(parent)
	}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	parent, err := store.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	head := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, nil, head))
	serving := *head
	serving.Epoch, serving.BlockingCount = 2, 1
	serving.CoverageEpoch, serving.CoveragePhase = uuid.NewString(), datastore.ProductVariantRelationServing
	if parent.DeletionTimestamp != nil {
		serving.Phase = datastore.ProductVariantRelationTerminating
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &serving))
	saved, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), store, head.Key)
	require.NoError(t, err)
	candidate := *parent
	candidate.ResourceVersion, candidate.Generation = "8", 4
	candidate.Spec, candidate.Body = json.RawMessage(`{"title":"Changed parent"}`), "Changed"
	candidate.Labels = map[string]string{"app": "catalog"}
	return parent, saved, &candidate
}

func nativeProductVariantParentTerminationCandidate(parent *datastore.Product) *datastore.Product {
	candidate := *parent
	when := time.Now().UTC().Truncate(time.Millisecond)
	candidate.DeletionTimestamp, candidate.UpdateTimestamp, candidate.UpdateActor = &when, when, "deletion"
	candidate.Finalizers = append(append([]string(nil), parent.Finalizers...), "catalog.gitstore.dev/product-finalizer")
	datastore.AdvanceProductSystemVersion(&candidate)
	return &candidate
}

func nativeProductVariantParentRemovalFixture(t *testing.T, store datastore.Datastore) (*datastore.Product, *datastore.ProductVariantRelationHead) {
	t.Helper()
	source, head, _ := nativeProductVariantParentUpdateFixture(t, store, func(parent *datastore.Product) {
		when := time.Now().UTC().Truncate(time.Millisecond)
		parent.DeletionTimestamp, parent.Finalizers = &when, nil
	})
	empty := *head
	empty.Epoch++
	empty.BlockingCount = 0
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &empty))
	return source, &empty
}

func TestProductVariantNativeHeadCurrentParentMetadata(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	for _, state := range []string{"healthy", "missing UID locator", "missing name locator", "replacement name owner", "wrong source name",
		"wrong source incarnation", "replacement namespace", "uncommitted namespace", "stale version", "retired", "false retirement",
		"retired UID", "missing authority", "terminating"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, store.CreateNamespace(t.Context(), namespace))
			parent := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "7", Generation: 3,
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
			}
			require.NoError(t, store.CreateProduct(t.Context(), parent))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			require.NoError(t, session.Query(`UPDATE products_by_key SET spec=?,body=?,status=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, "{", strings.Repeat("large authored body", 1024), "{",
				parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			var wantError error
			switch state {
			case "missing UID locator":
				require.NoError(t, session.Query(`DELETE FROM products_by_uid WHERE uid=?`, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "missing name locator":
				require.NoError(t, session.Query(`DELETE FROM products_by_identity WHERE namespace=? AND name=?`, parent.Namespace, parent.Name).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "replacement name owner":
				require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
					gocql.UUID(uuid.New()), parent.Namespace, parent.Name).Exec())
				wantError = datastore.ErrRepairRequired
			case "wrong source name":
				require.NoError(t, session.Query(`UPDATE products_by_key SET name=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"another", parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "wrong source incarnation":
				proof := `{"NamespaceUID":"` + uuid.NewString() + `","WriteToken":"wrong"}`
				require.NoError(t, session.Query(`UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					proof, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "replacement namespace":
				replacementUID := uuid.New()
				require.NoError(t, session.Query(`INSERT INTO namespaces_by_uid (uid,name,resource_version,watch_committed) VALUES (?,?,?,?)`,
					gocql.UUID(replacementUID), namespace.Name, "1", true).Exec())
				require.NoError(t, session.Query(`UPDATE namespaces_by_name SET uid=? WHERE name=?`, gocql.UUID(replacementUID), namespace.Name).Exec())
				wantError = datastore.ErrConflict
			case "uncommitted namespace":
				require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET watch_committed=false WHERE uid=?`,
					gocql.UUID(uuid.MustParse(namespace.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "stale version":
				require.NoError(t, session.Query(`UPDATE products_by_key SET resource_version=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"8", parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrConflict
			case "retired":
				require.NoError(t, session.Query(`UPDATE products_by_key SET translation_retired=true WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "false retirement":
				require.NoError(t, session.Query(`UPDATE products_by_key SET translation_retired=false WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "retired UID":
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true WHERE kind=? AND uid=?`,
					"Product", gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "missing authority":
				require.NoError(t, session.Query(`DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "terminating":
				require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.CreationTimestamp.Add(time.Second), parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrConflict
			}
			actual, err := scylla.ReadProductVariantRelationParentForTest(t.Context(), store, parent.Namespace, parent.Name, key, "7", false)
			if wantError != nil {
				require.ErrorIs(t, err, wantError)
				require.Nil(t, actual)
				if state != "terminating" {
					return
				}
				actual, err = scylla.ReadProductVariantRelationParentForTest(t.Context(), store, parent.Namespace, parent.Name, key, "7", true)
				require.NoError(t, err)
				require.NotNil(t, actual.DeletionTimestamp)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, parent.UID, actual.UID)
			require.Equal(t, parent.Name, actual.Name)
			require.Equal(t, namespace.UID, actual.TranslationTargetSource.NamespaceUID)
			require.Equal(t, parent.ResourceVersion, actual.ResourceVersion)
			require.Empty(t, actual.Spec)
			require.Empty(t, actual.Body)
			require.Empty(t, actual.Status)
			for _, terminating := range []bool{false, true} {
				for _, frozenNamespace := range []string{parent.Namespace, "replacement"} {
					head := &datastore.ProductVariantRelationHead{
						Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
					}
					if terminating {
						head.Phase = datastore.ProductVariantRelationTerminating
					}
					require.NoError(t, datastore.ReserveProductVariantRelation(head, key, head.Epoch, datastore.ProductVariantRelationIntent{
						ParentResourceVersion: "7",
						Mutation: datastore.ProductVariantMutationIntent{
							OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationStatus,
							Identity: datastore.ProductVariantIdentity{
								Namespace: frozenNamespace, Name: "variant", UID: uuid.NewString(),
							},
							ExpectedResourceVersion: "1", NextResourceVersion: "2", ParentUID: parent.UID, ParentEpoch: 2,
						},
					}))
					before, err := json.Marshal(head)
					require.NoError(t, err)
					projected, outcome, err := scylla.ReadProductVariantProjectionHeadParentForTest(t.Context(), store, head)
					require.NoError(t, err)
					if frozenNamespace != parent.Namespace || terminating != (actual.DeletionTimestamp != nil) {
						require.Equal(t, "PARENT_UNVERIFIED", outcome)
						require.Nil(t, projected)
					} else {
						require.Equal(t, "MATCH", outcome)
						require.Equal(t, actual, projected)
					}
					after, err := json.Marshal(head)
					require.NoError(t, err)
					require.Equal(t, string(before), string(after), "parent correspondence cannot complete or rewrite the child intent")
				}
			}
		})
	}
}

func nativeVariantMutationFixture(t *testing.T) (datastore.Datastore, datastore.Datastore, datastore.ProductVariantMutationStore, datastore.ProductVariantMutationStore, *datastore.ProductVariant, datastore.ProductVariantMutationIntent) {
	t.Helper()
	first, second := newTestStores(t)
	actorA, ok := first.(datastore.ProductVariantMutationStore)
	require.True(t, ok, "native storage must implement authoritative version/write-fence CAS")
	actorB, ok := second.(datastore.ProductVariantMutationStore)
	require.True(t, ok)
	namespace := "pv-native-" + uuid.NewString()
	require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
	}))
	repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace, Name: "catalog", ResourceVersion: "1"}
	require.NoError(t, first.CreateRepository(t.Context(), repository))
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: namespace, Name: "blue",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		RepositoryID: repository.UID, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		ResourceVersion: "7", Generation: 3, ProductRefName: "not-created-yet",
		Spec: json.RawMessage(`{"productRef":{"name":"not-created-yet"}}`), Body: "original",
	}
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	candidate := *variant
	candidate.ResourceVersion, candidate.Body = "8", "committed"
	digest, err := datastore.ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	intent := datastore.ProductVariantMutationIntent{
		OperationID: uuid.NewString(),
		Identity: datastore.ProductVariantIdentity{
			Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID,
		},
		Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "7", NextResourceVersion: "8",
		CandidateDigest: digest,
	}
	return first, second, actorA, actorB, variant, intent
}

func TestProductVariantNativeOnlyOneReplicaReserves(t *testing.T) {
	_, _, actorA, actorB, _, intent := nativeVariantMutationFixture(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for _, actor := range []datastore.ProductVariantMutationStore{actorA, actorB} {
		wait.Go(func() {
			operation := intent
			operation.OperationID = uuid.NewString()
			<-start
			_, err := actor.BeginProductVariantMutation(t.Context(), operation)
			results <- err
		})
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrConflict)
		}
	}
	assert.Equal(t, 1, successes)
}

func TestProductVariantNativeAbortFencesDelayedReplica(t *testing.T) {
	first, second, actorA, actorB, original, intent := nativeVariantMutationFixture(t)
	reserved, err := actorA.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	ordinary, err := second.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Empty(t, ordinary.WriteFence)
	assert.Empty(t, ordinary.MutationIntent)
	candidate := *original
	candidate.ResourceVersion, candidate.Body = "8", "committed"
	require.ErrorIs(t, second.UpdateProductVariant(t.Context(), &candidate, "7"), datastore.ErrConflict)
	require.NoError(t, actorB.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
	require.ErrorIs(t, actorA.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
	current, err := first.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, original.ResourceVersion, current.ResourceVersion)
	assert.Equal(t, original.Body, current.Body)
	closed, err := actorA.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	assert.Empty(t, closed.MutationIntent)
	assert.NotEqual(t, reserved.WriteFence, closed.WriteFence)
}

func TestProductVariantNativeLostCommitResponseDoesNotPermitCompensation(t *testing.T) {
	_, second, actorA, actorB, original, intent := nativeVariantMutationFixture(t)
	reserved, err := actorA.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	candidate := *original
	candidate.ResourceVersion, candidate.Body = "8", "committed"
	// The second actor has no acknowledgement; it must inspect authority,
	// not interpret that transport uncertainty as permission to abort.
	require.NoError(t, actorA.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
	current, err := second.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, "8", current.ResourceVersion)
	assert.Equal(t, "committed", current.Body)
	assert.Equal(t, original.Generation+1, current.Generation)
	require.ErrorIs(t, actorB.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence), datastore.ErrConflict)
	require.ErrorIs(t, actorB.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
	confirmed, err := second.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, current.ResourceVersion, confirmed.ResourceVersion)
	assert.Equal(t, current.Body, confirmed.Body)
}
