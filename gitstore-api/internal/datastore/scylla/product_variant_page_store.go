// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

var _ datastore.ProductVariantPageStore = (*scyllaDatastore)(nil)

// Variant pages read the authoritative legacy tables through bounded keyset
// selects; they never hydrate a whole family. The migration's shadow views are
// not populated by the relaxed-fence design and are not read here.

const (
	variantKindMetadata   = "metadata"
	variantKindParentName = "parent-name"
	variantKindProductUID = "product-uid"
)

func (s *scyllaDatastore) variantPageScope(ctx context.Context, namespace, parent, kind string) (datastore.ProductVariantCursorScope, error) {
	namespaceRow, err := s.GetNamespaceByName(ctx, namespace)
	if err != nil {
		return datastore.ProductVariantCursorScope{}, err
	}
	return datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceRow.UID, Kind: kind, Parent: parent}, nil
}

// keysetPage converts a scoped variant cursor request into the keyset form the
// shared selector understands, rejecting cursors from another scope.
func keysetPage(page datastore.PageParams, scope datastore.ProductVariantCursorScope) (datastore.PageParams, error) {
	page, err := page.BoundedProductVariantPage()
	if err != nil {
		return page, err
	}
	for _, cursor := range []*string{&page.After, &page.Before} {
		if *cursor == "" {
			continue
		}
		position, err := datastore.DecodeProductVariantCursor(scope, *cursor)
		if err != nil {
			return page, err
		}
		*cursor = encodeKeysetCursor(position.CreatedAt, position.ID)
	}
	return page, nil
}

func variantItemCursor(scope datastore.ProductVariantCursorScope, variant *datastore.ProductVariant) string {
	return datastore.EncodeProductVariantCursor(scope, datastore.PageCursor{CreatedAt: variant.CreationTimestamp, ID: variant.UID})
}

// variantRows returns one bounded page of variants for the scope.
func (s *scyllaDatastore) variantRows(ctx context.Context, scope datastore.ProductVariantCursorScope, page datastore.PageParams) ([]*datastore.ProductVariant, datastore.PageResult[datastore.ProductVariant], error) {
	var empty datastore.PageResult[datastore.ProductVariant]
	if err := ctx.Err(); err != nil {
		return nil, empty, err
	}
	keyset, err := keysetPage(page, scope)
	if err != nil {
		return nil, empty, err
	}
	limit := keyset.Limit()
	if scope.Kind == variantKindMetadata {
		pq := buildPaginatedSelect(s.productVariantByNamespaceTable, keyset, "namespace", scope.Namespace, productClusterKeys, nil, nil)
		var rows []productVariantRow
		if err := s.session.Query(pq.Stmt, nil).WithContext(ctx).Bind(pq.Args...).SelectRelease(&rows); err != nil {
			return nil, empty, fmt.Errorf("scylla: list product_variant pages: %w", err)
		}
		if keyset.Last > 0 {
			reverseRows(rows)
		}
		items := make([]*datastore.ProductVariant, len(rows))
		for i := range rows {
			if err := s.checkTranslationTargetPageUID(ctx, "ProductVariant", rows[i].UID, rows[i].TranslationRetired); err != nil {
				return nil, empty, err
			}
			items[i] = fromProductVariantRow(&rows[i])
		}
		result := buildPageResult(items, limit, keyset)
		return result.Items, *result, nil
	}

	// Parent-name and Product-UID pages share the product-ref projection.
	parentName, boundUID := scope.Parent, ""
	if scope.Kind == variantKindProductUID {
		boundUID = scope.Parent
		product, err := s.GetProduct(ctx, boundUID)
		if err != nil {
			if errors.Is(err, datastore.ErrNotFound) {
				return nil, datastore.PageResult[datastore.ProductVariant]{Items: []*datastore.ProductVariant{}}, nil
			}
			return nil, empty, err
		}
		if product.Namespace != scope.Namespace {
			return nil, datastore.PageResult[datastore.ProductVariant]{Items: []*datastore.ProductVariant{}}, nil
		}
		parentName = product.Name
	}
	pq := buildPaginatedSelect(s.productVariantByProductRefTable, keyset, "namespace", scope.Namespace, productClusterKeys,
		[]string{"product_ref_name = ?"}, []any{parentName})
	var refRows []productVariantProductRefRow
	if err := s.session.Query(pq.Stmt, nil).WithContext(ctx).Bind(pq.Args...).SelectRelease(&refRows); err != nil {
		return nil, empty, fmt.Errorf("scylla: list product_variants by parent: %w", err)
	}
	if keyset.Last > 0 {
		reverseRows(refRows)
	}
	refs := make([]*productVariantProductRefRow, len(refRows))
	for i := range refRows {
		refs[i] = &refRows[i]
	}
	trimmed := buildPageResult(refs, limit, keyset)
	items := make([]*datastore.ProductVariant, 0, len(trimmed.Items))
	for _, ref := range trimmed.Items {
		variant, err := s.getProductVariantByKey(ctx, ref.Namespace, ref.CreationTimestamp, ref.UID)
		if err != nil {
			if errors.Is(err, datastore.ErrNotFound) {
				s.reportFinding(ctx, datastore.ProjectionFinding{
					ResourceKind: "ProductVariant", ResourceUID: ref.UID.String(), Projection: "product_variants_by_product_ref",
					LookupKey: scope.Namespace + "/" + parentName, Operation: "list_variant_page", Type: datastore.FindingDangling,
				})
				continue
			}
			return nil, empty, err
		}
		if variant.ProductRefName != parentName {
			s.reportFinding(ctx, datastore.ProjectionFinding{
				ResourceKind: "ProductVariant", ResourceUID: ref.UID.String(), Projection: "product_variants_by_product_ref",
				LookupKey: scope.Namespace + "/" + parentName, Operation: "list_variant_page", Type: datastore.FindingStale,
			})
			continue
		}
		if boundUID != "" {
			bound, err := datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
			if err != nil {
				return nil, empty, fmt.Errorf("variant owner references: %w", err)
			}
			if bound != boundUID {
				continue
			}
		}
		items = append(items, variant)
	}
	return items, datastore.PageResult[datastore.ProductVariant]{Items: items, HasNext: trimmed.HasNext, HasPrevious: trimmed.HasPrevious}, nil
}

func (s *scyllaDatastore) variantPage(ctx context.Context, namespace, parent, kind string, page datastore.PageParams) (*datastore.ProductVariantPage, error) {
	scope, err := s.variantPageScope(ctx, namespace, parent, kind)
	if err != nil {
		return nil, err
	}
	rows, result, err := s.variantRows(ctx, scope, page)
	if err != nil {
		return nil, err
	}
	output := &datastore.ProductVariantPage{PageResult: result, ItemCursors: make(map[string]string, len(rows))}
	output.Items = rows
	for _, row := range rows {
		output.ItemCursors[row.UID] = variantItemCursor(scope, row)
	}
	setVariantPageCursors(&output.NextCursor, &output.PreviousCursor, result, rows, output.ItemCursors)
	return output, nil
}

func setVariantPageCursors(next, previous *string, result datastore.PageResult[datastore.ProductVariant], rows []*datastore.ProductVariant, cursors map[string]string) {
	if len(rows) == 0 {
		return
	}
	if result.HasNext {
		*next = cursors[rows[len(rows)-1].UID]
	}
	if result.HasPrevious {
		*previous = cursors[rows[0].UID]
	}
}

func (s *scyllaDatastore) ListProductVariantsByParentName(ctx context.Context, namespace, parentName string, page datastore.PageParams) (*datastore.ProductVariantPage, error) {
	if namespace == "" || parentName == "" {
		return nil, datastore.ErrInvalidArgument
	}
	return s.variantPage(ctx, namespace, parentName, variantKindParentName, page)
}

func (s *scyllaDatastore) ListProductVariantsByProductUID(ctx context.Context, namespace, productUID string, page datastore.PageParams) (*datastore.ProductVariantPage, error) {
	if namespace == "" || uuid.Validate(productUID) != nil {
		return nil, datastore.ErrInvalidArgument
	}
	return s.variantPage(ctx, namespace, productUID, variantKindProductUID, page)
}

// ListProductVariantMetadata pages one namespace. A cross-namespace listing is
// not served by this backend yet.
func (s *scyllaDatastore) ListProductVariantMetadata(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
	if namespace == "" {
		return nil, fmt.Errorf("%w: cross-namespace ProductVariant metadata pages are not supported by this backend", datastore.ErrProjectionNotReady)
	}
	scope, err := s.variantPageScope(ctx, namespace, "", variantKindMetadata)
	if err != nil {
		return nil, err
	}
	rows, result, err := s.variantRows(ctx, scope, page)
	if err != nil {
		return nil, err
	}
	output := &datastore.ProductVariantMetadataPage{
		PageResult:  datastore.PageResult[datastore.ProductVariantMetadata]{Items: []*datastore.ProductVariantMetadata{}, HasNext: result.HasNext, HasPrevious: result.HasPrevious},
		ItemCursors: make(map[string]string, len(rows)),
	}
	for _, row := range rows {
		parentUID, err := datastore.ProductVariantBoundProductUID(row.OwnerReferences)
		if err != nil {
			return nil, fmt.Errorf("variant metadata: %w", err)
		}
		var deleted = row.DeletionTimestamp
		if deleted != nil {
			copied := *deleted
			deleted = &copied
		}
		output.Items = append(output.Items, &datastore.ProductVariantMetadata{
			UID: row.UID, Namespace: row.Namespace, Name: row.Name, RepositoryID: row.RepositoryID,
			ResourceVersion: row.ResourceVersion, Generation: row.Generation, CreationTimestamp: row.CreationTimestamp,
			DeletionTimestamp: deleted, ProductRefName: row.ProductRefName, ResolvedProductUID: parentUID,
		})
		output.ItemCursors[row.UID] = variantItemCursor(scope, row)
	}
	if len(rows) > 0 {
		if result.HasNext {
			output.NextCursor = output.ItemCursors[rows[len(rows)-1].UID]
		}
		if result.HasPrevious {
			output.PreviousCursor = output.ItemCursors[rows[0].UID]
		}
	}
	return output, nil
}
