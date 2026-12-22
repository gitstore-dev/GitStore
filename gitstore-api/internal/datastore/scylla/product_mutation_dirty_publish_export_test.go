// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func InsertProductDirtyIntentForTest(ctx context.Context, backend datastore.Datastore, namespaceUID, productUID gocql.UUID, operationID string) (bool, error) {
	created := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	row := &productRow{NamespaceUID: namespaceUID, UID: productUID, Namespace: "shop", Name: "example", CreationTimestamp: created}
	payload, err := json.Marshal(productMutationPayload{Next: row})
	if err != nil {
		return false, err
	}
	shard := productNamespaceShard(productUID.String())
	intent := productMutationIntent{
		QueueShard: shard, ProductShard: shard, OperationID: operationID,
		NamespaceUID: namespaceUID, ProductUID: productUID, CreationTimestamp: created,
		Operation: "create", Phase: "PREPARED", NextAttemptAt: created, Payload: string(payload),
	}
	return backend.(*scyllaDatastore).insertProductMutationIntentCovered(ctx, intent)
}

// RemoveProductDirtyIntentForTest retires a synthetic intent that has never
// acquired claims or published any sink writes.
func RemoveProductDirtyIntentForTest(ctx context.Context, backend datastore.Datastore, shard int8, operation string) error {
	s := backend.(*scyllaDatastore)
	rows, err := s.readProductMutationIntentPage(ctx, shard, operation, 1, true)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return datastore.ErrNotFound
	}
	applied, err := s.deleteProductMutationIntentWithNamespaceMarker(ctx, rows[0],
		"IF phase='PREPARED' AND lease_epoch=0 AND lease_owner=null")
	if err != nil || !applied {
		return errors.Join(datastore.ErrConflict, err)
	}
	return nil
}

func EnableProductDirtyWriterForTest(ctx context.Context, backend datastore.Datastore, shard int8) (bool, error) {
	s := backend.(*scyllaDatastore)
	generation, revision, err := s.productCoverageRevision(ctx, shard)
	if err != nil {
		return false, err
	}
	return s.session.Query("UPDATE "+productMutationIntentTable+
		" SET coverage_revision=?,dirty_enabled=true,dirty_retired_revision=? "+
		"WHERE queue_shard=? AND operation_id='' IF coverage_generation=? AND coverage_revision=? AND dirty_enabled=null AND dirty_retired_revision=null", nil).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(revision+1, revision+1, shard, generation, revision).ExecCASRelease()
}

func VerifyProductCoverageShardForTest(ctx context.Context, backend datastore.Datastore, shard int8) error {
	return backend.(*scyllaDatastore).verifyProductMutationCoverageShard(ctx, shard)
}
