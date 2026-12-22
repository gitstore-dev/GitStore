// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductDirtyRecordCapturesBothClaimKeys(t *testing.T) {
	namespace, uid, operation := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	before := &productRow{NamespaceUID: namespace, UID: uid, CreationTimestamp: created, Name: "old"}
	after := &productRow{NamespaceUID: namespace, UID: uid, CreationTimestamp: created, Name: "new"}
	payload, err := json.Marshal(productMutationPayload{Previous: before, Next: after})
	require.NoError(t, err)
	intent := productMutationIntent{
		OperationID: operation.String(), Operation: "update", NamespaceUID: namespace, ProductUID: uid,
		ProductShard: productNamespaceShard(uid.String()), QueueShard: productNamespaceShard(uid.String()),
		CreationTimestamp: created, Payload: string(payload),
	}
	record, err := productDirtyRecordFromIntent(intent)
	require.NoError(t, err)
	require.Equal(t, []string{"new", "old"}, record.Names)
	raw, err := encodeProductDirtyRecord(record)
	require.NoError(t, err)
	decoded, err := decodeProductDirtyRecord(raw)
	require.NoError(t, err)
	require.Equal(t, record, decoded)
	intent.Operation = "translation-backfill"
	after.Name = before.Name
	payload, err = json.Marshal(productMutationPayload{Previous: before, Next: after})
	require.NoError(t, err)
	intent.Payload = string(payload)
	_, err = productDirtyRecordFromIntent(intent)
	require.NoError(t, err)
	after.NamespaceUID = gocql.TimeUUID()
	payload, err = json.Marshal(productMutationPayload{Previous: before, Next: after})
	require.NoError(t, err)
	intent.Payload = string(payload)
	_, err = productDirtyRecordFromIntent(intent)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductDirtyNamespaceLifecycleRecordIsStrict(t *testing.T) {
	namespace, operation := gocql.TimeUUID(), gocql.TimeUUID().String()
	raw, err := encodeProductDirtyNamespaceLifecycle(namespace, operation)
	require.NoError(t, err)
	record, err := decodeProductDirtyRecord(raw)
	require.NoError(t, err)
	require.Equal(t, productDirtyNamespaceLifecycle, record.Kind)
	require.NoError(t, verifyProductDirtyRecord(t.Context(), nil, record))

	for _, invalid := range []productDirtyRecord{
		{Kind: productDirtyNamespaceLifecycle, NamespaceUID: namespace.String(), OperationID: operation, ProductUID: gocql.TimeUUID().String()},
		{Kind: productDirtyNamespaceLifecycle, NamespaceUID: namespace.String(), OperationID: operation, Names: []string{}},
		{Kind: "unknown", NamespaceUID: namespace.String(), OperationID: operation},
	} {
		_, err := encodeProductDirtyRecord(invalid)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	_, err = decodeProductDirtyRecord(append(raw, ' '))
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductDirtyRecordRejectsInvalidKeys(t *testing.T) {
	generation := gocql.TimeUUID()
	first, err := productDirtyLogKey(generation, 1)
	require.NoError(t, err)
	second, err := productDirtyLogKey(generation, 20)
	require.NoError(t, err)
	require.Less(t, first, second)
	parsedGeneration, revision, err := parseProductDirtyLogKey(second)
	require.NoError(t, err)
	require.Equal(t, generation, parsedGeneration)
	require.EqualValues(t, 20, revision)
	for _, invalid := range []string{"", "~drift/", "~drift/not-a-uuid/00000000000000000001", "~drift/00000000-0000-0000-0000-000000000000/00000000000000000001"} {
		_, _, err := parseProductDirtyLogKey(invalid)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}
