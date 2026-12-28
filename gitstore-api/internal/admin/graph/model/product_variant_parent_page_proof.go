// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package model

import (
	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// ProductVariantParentPageProof belongs to one GraphQL response operation and
// exact source snapshot, never to a subsequent request or a stored resource.
type ProductVariantParentPageProof struct {
	Operation *graphql.OperationContext
	Request   datastore.ProductVariantParentReadRequest
	Result    datastore.ProductVariantParentReadResult
}
