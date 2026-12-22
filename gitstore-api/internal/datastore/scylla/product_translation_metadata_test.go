// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationTargetMetadataRequiresAuthority(t *testing.T) {
	namespace, err := gocql.RandomUUID()
	require.NoError(t, err)
	uid, err := gocql.RandomUUID()
	require.NoError(t, err)
	created := time.Now().UTC().Truncate(time.Millisecond)
	row := productRow{
		NamespaceUID: namespace, Namespace: "shop", UID: uid, Shard: productNamespaceShard(uid.String()),
		CreationTimestamp: created, Name: "product", APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		ResourceVersion: "2", Generation: 1, Spec: `{"name":"product"}`, Body: "body",
		NamespaceState: "ACTIVE", FenceGeneration: 1,
	}
	digest, err := translation.TargetContentDigestStringSpec(t.Context(), row.APIVersion, row.Kind, row.Spec, row.Body)
	require.NoError(t, err)
	identity, err := json.Marshal(translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
		NamespaceUID: namespace.String(), ContentDigest: digest, WriteToken: "token",
	}})
	require.NoError(t, err)
	row.TranslationSourceIdentity = string(identity)
	fence := &datastore.TranslationTargetFence{
		Target:   datastore.TranslationTargetKey{NamespaceUID: namespace.String(), APIVersion: row.APIVersion, Kind: row.Kind, Name: row.Name},
		Evidence: &catalog.TranslationTargetEvidence{Namespace: row.Namespace, UID: uid.String()}, CreationTimestamp: created,
	}
	metadata, err := productTranslationTargetMetadata(t.Context(), fence, &row)
	require.NoError(t, err)
	require.True(t, metadata.MaterialContentVerified)
	require.True(t, metadata.Active)
	require.Equal(t, "2", metadata.Evidence.ResourceVersion)
	require.Equal(t, digest, metadata.Evidence.ContentDigest)

	for _, tc := range []struct {
		name   string
		change func(*productRow)
		want   error
	}{
		{"old namespace", func(r *productRow) { r.NamespaceUID = gocql.UUID{} }, datastore.ErrProjectionNotReady},
		{"wrong shard", func(r *productRow) { r.Shard = (r.Shard + 1) % 64 }, datastore.ErrProjectionNotReady},
		{"retiring namespace", func(r *productRow) { r.NamespaceState = "TERMINATING" }, datastore.ErrProjectionNotReady},
		{"pending mutation", func(r *productRow) { r.MutationOperationID = "pending" }, datastore.ErrProjectionNotReady},
		{"changed material", func(r *productRow) { r.Body = "different" }, datastore.ErrRepairRequired},
		{"foreign source", func(r *productRow) {
			r.TranslationSourceIdentity = `{"NamespaceUID":"00000000-0000-0000-0000-000000000000"}`
		}, datastore.ErrRepairRequired},
		{"retired source", func(r *productRow) { retired := true; r.TranslationRetired = &retired }, datastore.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := row
			tc.change(&changed)
			_, err := productTranslationTargetMetadata(t.Context(), fence, &changed)
			require.ErrorIs(t, err, tc.want)
		})
	}
}
