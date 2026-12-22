// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
	"github.com/stretchr/testify/require"
)

func TestCategoryTaxonomyCDCRejectsIdentitylessImages(t *testing.T) {
	source, ok := catalogCDCSources["CategoryTaxonomy"]
	require.True(t, ok)
	require.Equal(t, "category_taxonomies_by_namespace", source.table)

	consumer := &catalogCDCConsumer{
		kind:    "CategoryTaxonomy",
		payload: source.payload,
	}

	for _, change := range []scyllacdc.Change{
		{PreImage: []*scyllacdc.ChangeRow{nil}},
		{PostImage: []*scyllacdc.ChangeRow{nil}},
		{PostImage: []*scyllacdc.ChangeRow{{}}},
	} {
		changes, err := consumer.changes(change)
		require.ErrorIs(t, err, datastore.ErrNamespaceWatchDiscontinuity)
		require.Empty(t, changes, "identity-less frames must not publish a partial event")
		require.ErrorIs(t, consumer.Consume(t.Context(), change), datastore.ErrNamespaceWatchDiscontinuity,
			"invalid images must fail before touching the nil sequencer or reporter")
	}
}

func TestCategoryCDCIdentityRequiresCreationTimestamp(t *testing.T) {
	image := &productRow{UID: gocql.UUID{1}, Namespace: "shop", Name: "category"}
	require.False(t, catalogCDCImageHasIdentity(image, false, "CategoryTaxonomy"))
	require.True(t, catalogCDCImageHasIdentity(image, false, "Collection"), "other kinds retain their existing identity contract")
	image.CreationTimestamp = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	require.True(t, catalogCDCImageHasIdentity(image, false, "CategoryTaxonomy"))
}

func TestProductCDCUsesCompleteAuthoritativeKey(t *testing.T) {
	source, ok := catalogCDCSources["Product"]
	require.True(t, ok)
	require.Equal(t, "products_by_namespace_uid_shard", source.table)
	require.NotNil(t, source.payload)

	image := &productRow{
		UID: gocql.UUID{1}, Namespace: "shop", Name: "product",
		NamespaceUID: gocql.UUID{2}, Shard: productNamespaceShard(gocql.UUID{1}.String()),
	}
	require.False(t, catalogCDCImageHasIdentity(image, false, "Product"),
		"creation_timestamp is part of the authoritative Product key")
	image.CreationTimestamp = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	require.True(t, catalogCDCImageHasIdentity(image, false, "Product"))

	withoutNamespaceUID := *image
	withoutNamespaceUID.NamespaceUID = gocql.UUID{}
	require.False(t, catalogCDCImageHasIdentity(&withoutNamespaceUID, false, "Product"),
		"the authoritative Product image must prove its Namespace incarnation")
	wrongShard := *image
	wrongShard.Shard = (wrongShard.Shard + 1) % productNamespaceShardCount
	require.False(t, catalogCDCImageHasIdentity(&wrongShard, false, "Product"),
		"the authoritative Product image must match its deterministic shard")

	product := fromProductRow(image)
	require.Equal(t, image.NamespaceUID.String(), product.NamespaceUID)

	before := *image
	after := *image
	after.NamespaceUID = gocql.UUID{3}
	require.False(t, catalogCDCSameImmutableKey("Product", false, &before, &after),
		"pre/post images from different Namespace incarnations cannot be paired")
	after = before
	after.Shard = (after.Shard + 1) % productNamespaceShardCount
	require.False(t, catalogCDCSameImmutableKey("Product", false, &before, &after),
		"pre/post images from different Product authority shards cannot be paired")
}

func TestProductCDCRecognizesNamespaceFenceImages(t *testing.T) {
	image := &productRow{
		NamespaceUID: gocql.UUID{2}, Shard: 17, NamespaceState: "ACTIVE",
	}
	require.True(t, catalogCDCProductFenceOnlyImage(image))
	image.UID = gocql.UUID{1}
	image.Shard = productNamespaceShard(image.UID.String())
	image.Namespace = "shop"
	image.Name = "resource rows must not be discarded as fence changes"
	require.False(t, catalogCDCProductFenceOnlyImage(image))
	image.CreationTimestamp = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	require.True(t, catalogCDCImageHasIdentity(image, false, "Product"))
}

func TestProductCDCRejectsUnprovenDeltaBeforeAcknowledgement(t *testing.T) {
	ready := false
	consumer := &catalogCDCConsumer{kind: "Product", payload: catalogCDCSources["Product"].payload,
		onReady: func() { ready = true }}
	for _, row := range []*scyllacdc.ChangeRow{nil, {}} {
		change := scyllacdc.Change{Delta: []*scyllacdc.ChangeRow{row}}
		changes, err := consumer.changes(change)
		require.ErrorIs(t, err, datastore.ErrNamespaceWatchDiscontinuity)
		require.Empty(t, changes)
		require.ErrorIs(t, consumer.Consume(context.Background(), change), datastore.ErrNamespaceWatchDiscontinuity)
		require.False(t, ready)
	}
}

func TestProductCDCStaticDeltaIdentity(t *testing.T) {
	static := &productRow{NamespaceUID: gocql.UUID{2}, Shard: 17}
	require.True(t, catalogCDCProductStaticDeltaIdentity(scyllacdc.Update, static))
	require.True(t, catalogCDCProductStaticDeltaIdentity(scyllacdc.Insert, static))
	require.False(t, catalogCDCProductStaticDeltaIdentity(scyllacdc.PartitionDelete, static))
	require.False(t, catalogCDCProductStaticDeltaIdentity(scyllacdc.Update, nil))
	resource := *static
	resource.UID = gocql.UUID{1}
	require.False(t, catalogCDCProductStaticDeltaIdentity(scyllacdc.Update, &resource))
	resource = *static
	resource.CreationTimestamp = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	require.False(t, catalogCDCProductStaticDeltaIdentity(scyllacdc.Update, &resource))
}

func TestCategoryTaxonomyCDCRejectsDeltaOnlyBeforeAcknowledgement(t *testing.T) {
	source := catalogCDCSources["CategoryTaxonomy"]
	ready := false
	consumer := &catalogCDCConsumer{kind: "CategoryTaxonomy", payload: source.payload,
		onReady: func() { ready = true }}
	// Nil sequencer and reporter prove failure occurs before either publication
	// or acknowledgement. A quiet completed query uses Empty instead.
	err := consumer.Consume(context.Background(), scyllacdc.Change{Delta: []*scyllacdc.ChangeRow{{}}})
	require.ErrorIs(t, err, datastore.ErrNamespaceWatchDiscontinuity)
	require.False(t, ready)
}

func TestCategoryTaxonomyCDCRejectsOversizedFrames(t *testing.T) {
	consumer := &catalogCDCConsumer{kind: "CategoryTaxonomy", payload: catalogCDCSources["CategoryTaxonomy"].payload}
	for _, change := range []scyllacdc.Change{
		{PreImage: make([]*scyllacdc.ChangeRow, catalogCDCMaxRowsPerChange+1)},
		{PostImage: make([]*scyllacdc.ChangeRow, catalogCDCMaxRowsPerChange+1)},
	} {
		changes, err := consumer.changes(change)
		require.ErrorIs(t, err, datastore.ErrNamespaceWatchDiscontinuity)
		require.Empty(t, changes)
	}
}
