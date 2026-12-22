// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func ProductPartitionAuthorityCASForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product,
	namespaceUID string, generation int64, operationID, operation, expected string) error {
	s := store.(*scyllaDatastore)
	row := toProductRow(product)
	row.NamespaceUID = mustParseUUID(namespaceUID)
	row.FenceGeneration, row.MutationOperationID = generation, operationID
	switch operation {
	case "create":
		applied, err := s.insertProductNamespaceUIDAuthority(ctx, row, row.NamespaceUID)
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		return nil
	case "status":
		return s.updateProductNamespaceUIDAuthorityStatus(ctx, row, row.NamespaceUID, expected)
	case "delete":
		return s.deleteProductNamespaceUIDAuthority(ctx, row, row.NamespaceUID, expected)
	default:
		return datastore.ErrInvalidArgument
	}
}
