// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationRecoveryUsesProductIntent(t *testing.T) {
	for _, mode := range []string{"target", "clock"} {
		t.Run(mode, func(t *testing.T) {
			testProductTranslationRecoveryUsesProductIntent(t, mode)
		})
	}
}

func TestProductTranslationClockRecoveryFencesNonparentWriter(t *testing.T) {
	for _, operation := range []string{"create", "update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			first, second, _ := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "clock-recovery-" + uuid.NewString()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			product := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "product", APIVersion: "catalog.gitstore.dev/v1beta1",
				Kind: "Product", ResourceVersion: "1", Generation: 1,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Before"}`),
			}
			if operation != "create" {
				require.NoError(t, first.CreateProduct(ctx, product))
			}
			paused, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(resume) }) }
			defer release()
			restore := scylla.RunMutationBeforeForTest(first, "commit-target-source", func() {
				close(paused)
				<-resume
			})
			defer restore()
			done := make(chan error, 1)
			go func() {
				switch operation {
				case "create":
					done <- first.CreateProduct(ctx, product)
				case "update":
					product.ResourceVersion = "2"
					product.Generation++
					product.Spec = json.RawMessage(`{"title":"After"}`)
					done <- first.UpdateProduct(ctx, product, "1")
				case "delete":
					done <- first.DeleteProduct(ctx, product.UID)
				}
			}()
			select {
			case <-paused:
			case err := <-done:
				t.Fatalf("writer did not reach source CAS: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("writer did not reach source CAS")
			}
			recovery := second.(interface {
				RecoverTranslationTargetMutation(context.Context, string) error
			})
			require.NoError(t, recovery.RecoverTranslationTargetMutation(ctx, namespace.UID))
			release()
			require.Error(t, <-done)
			current, err := second.GetProduct(ctx, product.UID)
			if operation == "create" {
				require.ErrorIs(t, err, datastore.ErrNotFound)
			} else {
				require.NoError(t, err)
				require.Equal(t, "1", current.ResourceVersion)
				require.JSONEq(t, `{"title":"Before"}`, string(current.Spec))
			}
		})
	}
}

func TestProductTranslationRecoveryDoesNotGuessUnownedTarget(t *testing.T) {
	first, second, product, key := parentLifecycleFixture(t)
	ctx := t.Context()
	target := datastore.TranslationTargetKey{
		NamespaceUID: key.NamespaceUID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	}
	fences := first.(datastore.TranslationTargetWriteFenceStore)
	before, err := fences.GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	source, err := json.Marshal(product.TranslationTargetSource)
	require.NoError(t, err)
	sourceIdentity := string(source)
	proof, err := json.Marshal(struct {
		Namespace        string  `json:"namespace"`
		PreviousIdentity *string `json:"previousIdentity"`
	}{Namespace: product.Namespace, PreviousIdentity: &sourceIdentity})
	require.NoError(t, err)
	pending, err := fences.BeginTranslationTargetWrite(ctx, target, datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), PreviousUID: product.UID, NextUID: product.UID,
		ExpectedResourceVersion: "1", SourceDigest: before.Evidence.ContentDigest,
		SourceProof: string(proof), CreationTimestamp: product.CreationTimestamp,
	}, before.Token)
	require.NoError(t, err)
	recovery := second.(interface {
		RecoverTranslationTargetWrite(context.Context, datastore.TranslationTargetKey) error
	})
	require.ErrorIs(t, recovery.RecoverTranslationTargetWrite(ctx, target), datastore.ErrProjectionNotReady)
	after, err := fences.GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, pending.Token, after.Token)
	require.Equal(t, datastore.TranslationTargetUpdating, after.Phase)
}

func TestProductTranslationClockRejectsUnsupportedUnownedWriter(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := nativeAuditNamespace(t, first)
	product := newProduct(namespace.Name, "unsupported-clock")
	product.Generation, product.ResourceVersion = 1, "1"
	product.Spec = json.RawMessage(`{"title":"Before"}`)
	require.NoError(t, first.CreateProduct(ctx, product))
	before, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)

	var epoch, oldOwner, coverage string
	require.NoError(t, raw.Query(
		"SELECT translation_epoch,translation_owner,translation_coverage_epoch FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name,
	).Scan(&epoch, &oldOwner, &coverage))
	require.Empty(t, oldOwner)
	recovery := second.(interface {
		RecoverTranslationTargetMutation(context.Context, string) error
	})
	for _, operation := range []string{"", uuid.NewString()} {
		identity, err := json.Marshal(map[string]string{"NamespaceUID": namespace.UID, "MutationID": operation})
		require.NoError(t, err)
		owner, err := json.Marshal(map[string]any{
			"NamespaceUID": namespace.UID, "Namespace": namespace.Name,
			"Kind": "Product", "Name": product.Name, "APIVersion": product.APIVersion,
			"UID": product.UID, "CreationTimestamp": product.CreationTimestamp,
			"PreviousIdentity": string(identity), "NextIdentity": string(identity),
		})
		require.NoError(t, err)
		require.NoError(t, raw.Query(
			"UPDATE translation_target_mutations_by_namespace SET translation_owner=? WHERE namespace=?",
			string(owner), namespace.Name,
		).Exec())
		require.ErrorIs(t, recovery.RecoverTranslationTargetMutation(ctx, namespace.UID), datastore.ErrProjectionNotReady)
		var afterEpoch, afterOwner, afterCoverage string
		require.NoError(t, raw.Query(
			"SELECT translation_epoch,translation_owner,translation_coverage_epoch FROM translation_target_mutations_by_namespace WHERE namespace=?",
			namespace.Name,
		).Scan(&afterEpoch, &afterOwner, &afterCoverage))
		require.Equal(t, epoch, afterEpoch)
		require.Equal(t, string(owner), afterOwner)
		require.Equal(t, coverage, afterCoverage)
		after, err := second.GetProduct(ctx, product.UID)
		require.NoError(t, err)
		require.Equal(t, before, after)
		applied, err := raw.Query(
			"UPDATE translation_target_mutations_by_namespace SET translation_owner='' WHERE namespace=? IF translation_epoch=? AND translation_owner=?",
			namespace.Name, epoch, string(owner),
		).MapScanCAS(map[string]interface{}{})
		require.NoError(t, err)
		require.True(t, applied)
	}
	product.ResourceVersion, product.Generation = "2", 2
	product.Spec = json.RawMessage(`{"title":"After"}`)
	restore := scylla.FailMutationAfterForTest(first, "reserve-target-source")
	err = first.UpdateProduct(ctx, product, "1")
	restore()
	require.ErrorContains(t, err, "injected failure")
	require.NoError(t, recovery.RecoverTranslationTargetMutation(ctx, namespace.UID))
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", current.ResourceVersion)
	current.ResourceVersion, current.Generation = "2", 2
	current.Spec = json.RawMessage(`{"title":"Retry"}`)
	require.NoError(t, second.UpdateProduct(ctx, current, "1"))
}

func testProductTranslationRecoveryUsesProductIntent(t *testing.T, mode string) {
	first, second, product, key := parentLifecycleFixture(t)
	ctx := t.Context()
	product.DeletionTimestamp = nil
	product.Generation++
	product.Spec = json.RawMessage(`{"title":"Updated"}`)
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	restore := scylla.RunMutationBeforeForTest(first, "commit-parent-update-authority", func() {
		close(paused)
		<-resume
	})
	defer restore()
	done := make(chan error, 1)
	go func() { done <- first.UpdateProduct(ctx, product, "1") }()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("writer did not reach authority CAS: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach authority CAS")
	}
	target := datastore.TranslationTargetKey{
		NamespaceUID: key.NamespaceUID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	}
	if mode == "target" {
		recovery := second.(interface {
			RecoverTranslationTargetWrite(context.Context, datastore.TranslationTargetKey) error
		})
		require.NoError(t, recovery.RecoverTranslationTargetWrite(ctx, target))
	} else {
		recovery := second.(interface {
			RecoverTranslationTargetMutation(context.Context, string) error
		})
		require.NoError(t, recovery.RecoverTranslationTargetMutation(ctx, key.NamespaceUID))
	}
	release()
	require.Error(t, <-done)
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", current.ResourceVersion)
	require.JSONEq(t, `{"title":"Parent"}`, string(current.Spec))
	head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
	restore()
	current.ResourceVersion = "2"
	current.Generation++
	current.Spec = json.RawMessage(`{"title":"Retry"}`)
	require.NoError(t, second.UpdateProduct(ctx, current, "1"))
}
