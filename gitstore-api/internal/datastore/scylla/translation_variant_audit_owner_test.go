// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestNativeVariantAuditRecoveryRequiresExactFrozenOwner(t *testing.T) {
	created := time.Now().UTC().Truncate(time.Millisecond)
	key := datastore.TranslationTargetKey{NamespaceUID: "namespace-uid", APIVersion: "v1", Kind: "ProductVariant", Name: "variant"}
	hint := datastore.TranslationTargetSourceAuditHint{Target: key, Namespace: "namespace", UID: "variant-uid", CreationTimestamp: created}
	target := &datastore.TranslationTargetFence{
		Target: key, Token: "token", Phase: datastore.TranslationTargetUpdating,
		Intent: &datastore.TranslationTargetWriteIntent{ID: "operation", PreviousUID: hint.UID, NextUID: hint.UID, Backfilling: true},
	}
	owner := datastore.ProductVariantNamespaceOperation{
		Epoch: 7, OperationID: "operation", Phase: datastore.ProductVariantNamespaceCoordinating,
		Source: datastore.ProductVariantUnstartedMutationClosure{
			NamespaceUID: key.NamespaceUID, CreationTimestamp: created,
			Identity: datastore.ProductVariantIdentity{Namespace: hint.Namespace, Name: key.Name, UID: hint.UID},
		},
		TargetPermission:      &datastore.ProductVariantTranslationTargetPermission{Target: key},
		TargetWritePermission: datastore.CloneTranslationTargetFence(target),
	}
	require.True(t, nativeVariantAuditOwnerMatches(hint, target, owner, 7))
	tests := []struct {
		name   string
		change func(*datastore.ProductVariantNamespaceOperation)
		epoch  int64
	}{
		{"stale epoch", func(*datastore.ProductVariantNamespaceOperation) {}, 8},
		{"replacement UID", func(o *datastore.ProductVariantNamespaceOperation) { o.Source.Identity.UID = "replacement" }, 7},
		{"replacement lifetime", func(o *datastore.ProductVariantNamespaceOperation) {
			o.Source.CreationTimestamp = created.Add(time.Millisecond)
		}, 7},
		{"different namespace", func(o *datastore.ProductVariantNamespaceOperation) { o.Source.NamespaceUID = "other" }, 7},
		{"different operation", func(o *datastore.ProductVariantNamespaceOperation) { o.OperationID = "other" }, 7},
		{"closed owner", func(o *datastore.ProductVariantNamespaceOperation) { o.Phase = datastore.ProductVariantNamespaceClosed }, 7},
		{"missing target authority", func(o *datastore.ProductVariantNamespaceOperation) { o.TargetPermission = nil }, 7},
		{"different frozen token", func(o *datastore.ProductVariantNamespaceOperation) { o.TargetWritePermission.Token = "other" }, 7},
		{"different frozen intent", func(o *datastore.ProductVariantNamespaceOperation) {
			o.TargetWritePermission.Intent.SourceDigest = "other"
		}, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			copy := owner
			copy.TargetWritePermission = datastore.CloneTranslationTargetFence(owner.TargetWritePermission)
			tt.change(&copy)
			require.False(t, nativeVariantAuditOwnerMatches(hint, target, copy, tt.epoch))
		})
	}
}
