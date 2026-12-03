// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	gomemdb "github.com/hashicorp/go-memdb"
)

type variantOrderIndex struct{ kind string }

func variantIndexScope(kind, namespace, parent string) string {
	return kind + "\x00" + namespace + "\x00" + parent
}

func variantBoundProductUID(variant *datastore.ProductVariant) (string, error) {
	return datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
}

func (index variantOrderIndex) FromObject(raw interface{}) (bool, []byte, error) {
	variant := raw.(*datastore.ProductVariant)
	namespace, parent := variant.Namespace, ""
	switch index.kind {
	case "global":
		namespace = ""
	case "parent-name":
		parent = variant.ProductRefName
	case "product-uid":
		var err error
		parent, err = variantBoundProductUID(variant)
		if err != nil || parent == "" {
			return false, nil, err
		}
	}
	return true, namespaceOrderKey(variantIndexScope(index.kind, namespace, parent), variant.CreationTimestamp, variant.UID), nil
}

func (variantOrderIndex) FromArgs(args ...interface{}) ([]byte, error) {
	if len(args) != 1 {
		return nil, datastore.ErrInvalidArgument
	}
	value, ok := args[0].(string)
	if !ok {
		return nil, datastore.ErrInvalidArgument
	}
	return []byte(value), nil
}

func variantPagePosition(page datastore.PageParams, scope datastore.ProductVariantCursorScope, legacy bool) (*datastore.PageCursor, error) {
	encoded := page.After
	if page.Last > 0 {
		encoded = page.Before
	}
	if encoded == "" {
		return nil, nil
	}
	if legacy {
		if len(encoded) > 2048 {
			return nil, datastore.ErrInvalidArgument
		}
		cursor, err := decodeCursor(encoded)
		if err != nil || uuid.Validate(cursor.ID) != nil {
			return nil, datastore.ErrInvalidArgument
		}
		return cursor, nil
	}
	cursor, err := datastore.DecodeProductVariantCursor(scope, encoded)
	return &cursor, err
}

func readVariantPageSegment(ctx context.Context, txn *gomemdb.Txn, index, scope string, position *datastore.PageCursor, backward bool, limit int) ([]*datastore.ProductVariant, error) {
	prefix := scope + "\x00"
	start := prefix
	if backward {
		start += "\xff"
	}
	if position != nil {
		start = string(namespaceOrderKey(scope, position.CreatedAt, position.ID))
	}
	var iterator gomemdb.ResultIterator
	var err error
	if backward {
		iterator, err = txn.ReverseLowerBound("product_variant", index, start)
	} else {
		iterator, err = txn.LowerBound("product_variant", index, start)
	}
	if err != nil {
		return nil, err
	}
	var result []*datastore.ProductVariant
	indexer := variantOrderIndex{kind: strings.ReplaceAll(strings.TrimSuffix(index, "_order"), "_", "-")}
	for raw := iterator.Next(); raw != nil && len(result) < limit; raw = iterator.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		variant := raw.(*datastore.ProductVariant)
		_, key, err := indexer.FromObject(variant)
		if err != nil {
			return nil, err
		}
		if !bytes.HasPrefix(key, []byte(prefix)) {
			break
		}
		if position != nil && variant.UID == position.ID && variant.CreationTimestamp.Equal(position.CreatedAt) {
			continue
		}
		result = append(result, variant)
	}
	return result, nil
}

func variantPageRows(ctx context.Context, txn *gomemdb.Txn, namespace, parent, kind string, page datastore.PageParams, legacy bool) ([]*datastore.ProductVariant, datastore.PageResult[datastore.ProductVariant], datastore.ProductVariantCursorScope, error) {
	var empty datastore.PageResult[datastore.ProductVariant]
	scope := datastore.ProductVariantCursorScope{Namespace: namespace, Kind: kind, Parent: parent}
	page, err := page.BoundedProductVariantPage()
	if err != nil || strings.ContainsRune(namespace, 0) || strings.ContainsRune(parent, 0) {
		return nil, empty, scope, datastore.ErrInvalidArgument
	}
	if !legacy && namespace != "" {
		raw, err := txn.First("namespaces", "name", namespace)
		if err != nil || raw == nil {
			return nil, empty, scope, notFoundOrErr(err)
		}
		scope.NamespaceUID = raw.(*datastore.Namespace).UID
	}
	position, err := variantPagePosition(page, scope, legacy)
	if err != nil {
		return nil, empty, scope, err
	}
	indexKind := kind
	if kind == "metadata" {
		indexKind = "namespace"
	}
	if namespace == "" {
		indexKind = "global"
	}
	index := strings.ReplaceAll(indexKind, "-", "_") + "_order"
	indexScope := variantIndexScope(indexKind, namespace, parent)
	rows, err := readVariantPageSegment(ctx, txn, index, indexScope, position, page.Last > 0, page.Limit()+1)
	if err != nil {
		return nil, empty, scope, err
	}
	if !legacy {
		for _, row := range rows {
			namespaceUID := scope.NamespaceUID
			if namespace == "" {
				raw, err := txn.First("namespaces", "name", row.Namespace)
				if err != nil || raw == nil {
					return nil, empty, scope, datastore.ErrRepairRequired
				}
				namespaceUID = raw.(*datastore.Namespace).UID
			}
			if row.TranslationTargetSource.NamespaceUID != namespaceUID {
				return nil, empty, scope, datastore.ErrRepairRequired
			}
		}
	}
	result := datastore.PageResult[datastore.ProductVariant]{Items: []*datastore.ProductVariant{}}
	extra := len(rows) > page.Limit()
	if extra {
		rows = rows[:page.Limit()]
	}
	if page.Last > 0 {
		result.HasPrevious = extra
		slices.Reverse(rows)
	} else {
		result.HasNext = extra
	}
	probe := position
	if len(rows) > 0 {
		row := rows[0]
		if page.Last > 0 {
			row = rows[len(rows)-1]
		}
		probe = &datastore.PageCursor{CreatedAt: row.CreationTimestamp, ID: row.UID}
	}
	if probe != nil {
		opposite, err := readVariantPageSegment(ctx, txn, index, indexScope, probe, page.Last == 0, 1)
		if err != nil {
			return nil, empty, scope, err
		}
		if page.Last > 0 {
			result.HasNext = len(opposite) > 0
		} else {
			result.HasPrevious = len(opposite) > 0
		}
	}
	return rows, result, scope, nil
}

func (m *memdbDatastore) variantPage(ctx context.Context, namespace, parent, kind string, page datastore.PageParams, legacy bool) (*datastore.ProductVariantPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	rows, result, scope, err := variantPageRows(ctx, txn, namespace, parent, kind, page, legacy)
	if err != nil {
		return nil, err
	}
	output := &datastore.ProductVariantPage{PageResult: result, ItemCursors: make(map[string]string, len(rows))}
	for _, row := range rows {
		output.Items = append(output.Items, cloneProductVariant(row))
		output.ItemCursors[row.UID] = datastore.EncodeProductVariantCursor(scope, datastore.PageCursor{CreatedAt: row.CreationTimestamp, ID: row.UID})
	}
	if len(output.Items) > 0 {
		if output.HasNext {
			output.NextCursor = output.ItemCursors[output.Items[len(output.Items)-1].UID]
		}
		if output.HasPrevious {
			output.PreviousCursor = output.ItemCursors[output.Items[0].UID]
		}
	}
	return output, nil
}

func (m *memdbDatastore) ListProductVariantsByParentName(ctx context.Context, namespace, parentName string, page datastore.PageParams) (*datastore.ProductVariantPage, error) {
	if namespace == "" || parentName == "" {
		return nil, datastore.ErrInvalidArgument
	}
	return m.variantPage(ctx, namespace, parentName, "parent-name", page, false)
}

func (m *memdbDatastore) ListProductVariantsByProductUID(ctx context.Context, namespace, productUID string, page datastore.PageParams) (*datastore.ProductVariantPage, error) {
	if namespace == "" || uuid.Validate(productUID) != nil {
		return nil, datastore.ErrInvalidArgument
	}
	return m.variantPage(ctx, namespace, productUID, "product-uid", page, false)
}

func (m *memdbDatastore) ListProductVariantMetadata(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	rows, result, scope, err := variantPageRows(ctx, txn, namespace, "", "metadata", page, false)
	if err != nil {
		return nil, err
	}
	output := &datastore.ProductVariantMetadataPage{
		PageResult:  datastore.PageResult[datastore.ProductVariantMetadata]{Items: []*datastore.ProductVariantMetadata{}, HasNext: result.HasNext, HasPrevious: result.HasPrevious},
		ItemCursors: make(map[string]string, len(rows)),
	}
	for _, row := range rows {
		parentUID, err := variantBoundProductUID(row)
		if err != nil {
			return nil, fmt.Errorf("variant metadata: %w", err)
		}
		output.Items = append(output.Items, &datastore.ProductVariantMetadata{
			UID: row.UID, Namespace: row.Namespace, Name: row.Name, RepositoryID: row.RepositoryID,
			ResourceVersion: row.ResourceVersion, Generation: row.Generation, CreationTimestamp: row.CreationTimestamp,
			DeletionTimestamp: cloneTimePointer(row.DeletionTimestamp), ProductRefName: row.ProductRefName, ResolvedProductUID: parentUID,
		})
		output.ItemCursors[row.UID] = datastore.EncodeProductVariantCursor(scope, datastore.PageCursor{CreatedAt: row.CreationTimestamp, ID: row.UID})
	}
	if len(output.Items) > 0 {
		if output.HasNext {
			output.NextCursor = output.ItemCursors[output.Items[len(output.Items)-1].UID]
		}
		if output.HasPrevious {
			output.PreviousCursor = output.ItemCursors[output.Items[0].UID]
		}
	}
	return output, nil
}

var _ datastore.ProductVariantPageStore = (*memdbDatastore)(nil)
