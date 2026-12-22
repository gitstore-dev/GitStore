// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestGenerateProductPendingIntentReceiptSmallFixture(t *testing.T) {
	namespaceUID := gocql.MustRandomUUID().String()
	container := productPendingContainerReceipt{
		ContainerID: "container-id", ContainerName: "owned-scylla", OwnershipLabel: "dev.gitstore.test_owner",
		Owner: "owned-project", Role: "scylla", VerifiedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	receipt, err := generateProductPendingIntentReceipt(
		context.Background(), 3, 2, 2, namespaceUID, "owned_test", container,
		func(_ context.Context, _, _ int) (productPendingIntent, error) {
			return productPendingIntent{UID: gocql.MustRandomUUID().String(), OperationID: gocql.MustRandomUUID().String()}, nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, productPendingIntentReceiptSchema, receipt.Schema)
	require.Equal(t, namespaceUID, receipt.NamespaceUID)
	require.Equal(t, "owned_test", receipt.Keyspace)
	require.Equal(t, productPendingIntentFaultPoint, receipt.FaultPoint)
	require.Equal(t, 3, receipt.Count)
	require.Len(t, receipt.Intents, 3)
	require.Equal(t, container, receipt.ContainerReceipt)
	require.NotEmpty(t, receipt.StartedAt)
	require.NotEmpty(t, receipt.CompletedAt)
	for i := 1; i < len(receipt.Intents); i++ {
		require.Less(t, receipt.Intents[i-1].UID, receipt.Intents[i].UID)
	}
}

func TestGenerateProductPendingIntentReceiptRejectsUnboundedOrDuplicateIntents(t *testing.T) {
	container := productPendingContainerReceipt{
		ContainerID: "container-id", ContainerName: "owned-scylla", OwnershipLabel: "dev.gitstore.test_owner",
		Owner: "owned-project", Role: "scylla", VerifiedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	uid, operationID := gocql.MustRandomUUID().String(), gocql.MustRandomUUID().String()
	producer := func(_ context.Context, _, _ int) (productPendingIntent, error) {
		return productPendingIntent{UID: uid, OperationID: operationID}, nil
	}
	_, err := generateProductPendingIntentReceipt(context.Background(), 2, 1, 1,
		gocql.MustRandomUUID().String(), "owned_test", container, producer)
	require.ErrorContains(t, err, "duplicate Product UID")
	_, err = generateProductPendingIntentReceipt(context.Background(), 2, productPendingIntentPageMax+1, 1,
		gocql.MustRandomUUID().String(), "owned_test", container, producer)
	require.ErrorContains(t, err, "bounds")
}
