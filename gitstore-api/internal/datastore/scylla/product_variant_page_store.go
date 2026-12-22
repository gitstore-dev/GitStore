// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/google/uuid"
)

var _ datastore.ProductVariantPageStore = (*scyllaDatastore)(nil)
var _ repair.CoverageGuardProvider = (*scyllaDatastore)(nil)

type productVariantCoverageGuard struct {
	guard repair.CoverageGuard
}

func (s *scyllaDatastore) SetRepairCoverageGuard(guard repair.CoverageGuard) {
	if guard == nil {
		s.variantCoverageGuard.Store(nil)
		return
	}
	s.variantCoverageGuard.Store(&productVariantCoverageGuard{guard: guard})
}

func withProductVariantCoverage[T any](ctx context.Context, load func() *productVariantCoverageGuard,
	current func(context.Context) (*productVariantProjectionControl, error),
	check func(context.Context, *productVariantProjectionControl) error, read func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	guard := load()
	if guard == nil || guard.guard == nil {
		return zero, datastore.ErrProjectionNotReady
	}
	token, err := guard.guard.CaptureCoverage(ctx, productVariantRepairFamily)
	if err != nil {
		return zero, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	generation, err := current(ctx)
	if err != nil {
		return zero, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	if generation == nil || token.Epoch != generation.Generation+"/"+generation.Coverage {
		return zero, datastore.ErrProjectionNotReady
	}
	if err := check(ctx, generation); err != nil {
		return zero, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	value, err := read()
	if err != nil {
		return zero, err
	}
	if load() != guard {
		return zero, datastore.ErrProjectionNotReady
	}
	if err := check(ctx, generation); err != nil {
		return zero, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	if err := guard.guard.CheckCoverage(ctx, productVariantRepairFamily, token); err != nil {
		return zero, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	if err := check(ctx, generation); err != nil {
		return zero, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	if load() != guard {
		return zero, datastore.ErrProjectionNotReady
	}
	return value, nil
}

func (s *scyllaDatastore) productVariantCoverageRead(ctx context.Context, read func() error) error {
	_, err := withProductVariantCoverage(ctx, s.variantCoverageGuard.Load,
		(&productVariantRepairAdapter{store: s}).currentGeneration, s.checkProductVariantReadControl,
		func() (struct{}, error) { return struct{}{}, read() })
	return err
}

func (s *scyllaDatastore) checkProductVariantReadControl(ctx context.Context, generation *productVariantProjectionControl) error {
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return err
	}
	schemas, err := s.readProductVariantProjectionSchemas(ctx)
	if err != nil {
		return err
	}
	hosts, err := s.readProductVariantProjectionHosts(ctx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(schemas, generation.Schemas) || !slices.Equal(hosts, generation.Hosts) {
		return datastore.ErrProjectionNotReady
	}
	return s.checkProductVariantProjectionGeneration(ctx, generation)
}

func (s *scyllaDatastore) readGuardedProductVariantMetadataPage(ctx context.Context, scope datastore.ProductVariantCursorScope,
	page datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
	var result *datastore.ProductVariantMetadataPage
	err := s.productVariantCoverageRead(ctx, func() error {
		var err error
		result, err = s.readProductVariantMetadataPage(ctx, scope, page)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func checkNamespaceVariantChildren(ctx context.Context, scope datastore.ProductVariantCursorScope,
	raw, guarded func(context.Context, datastore.ProductVariantCursorScope, datastore.PageParams) (*datastore.ProductVariantMetadataPage, error)) error {
	// A verified positive blocks deletion; only guarded discovery proves absence.
	for _, read := range []func(context.Context, datastore.ProductVariantCursorScope, datastore.PageParams) (*datastore.ProductVariantMetadataPage, error){raw, guarded} {
		variants, err := read(ctx, scope, datastore.PageParams{First: 1})
		if errors.Is(err, datastore.ErrRepairRequired) {
			return fmt.Errorf("%w: native Variant child discovery: %v", datastore.ErrProjectionNotReady, err)
		}
		if err != nil {
			return err
		}
		if variants == nil {
			return datastore.ErrProjectionNotReady
		}
		if len(variants.Items) > 0 {
			return datastore.ErrNamespaceNotEmpty
		}
	}
	return nil
}

// Variant pages use the materialized discovery views to find bounded candidate
// keys, then confirm each candidate against the authoritative resource row.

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

func variantItemCursor(scope datastore.ProductVariantCursorScope, variant *datastore.ProductVariant) string {
	return datastore.EncodeProductVariantCursor(scope, datastore.PageCursor{CreatedAt: variant.CreationTimestamp, ID: variant.UID})
}

// variantRows returns one bounded page of variants for the scope. Discovery
// membership is checked from authority before returning any page or cursor.
func (s *scyllaDatastore) variantRows(ctx context.Context, scope datastore.ProductVariantCursorScope, page datastore.PageParams) ([]*datastore.ProductVariant, datastore.PageResult[datastore.ProductVariant], error) {
	var empty datastore.PageResult[datastore.ProductVariant]
	if err := ctx.Err(); err != nil {
		return nil, empty, err
	}
	var items []*datastore.ProductVariant
	var result datastore.PageResult[datastore.ProductVariant]
	err := s.productVariantCoverageRead(ctx, func() error {
		var err error
		items, result, err = s.readVariantRows(ctx, scope, page)
		return err
	})
	if err != nil {
		return nil, empty, err
	}
	return items, result, nil
}

func (s *scyllaDatastore) readVariantRows(ctx context.Context, scope datastore.ProductVariantCursorScope, page datastore.PageParams) ([]*datastore.ProductVariant, datastore.PageResult[datastore.ProductVariant], error) {
	var empty datastore.PageResult[datastore.ProductVariant]
	discovered, err := s.readProductVariantMetadataPage(ctx, scope, page)
	if err != nil {
		return nil, empty, err
	}
	items := make([]*datastore.ProductVariant, 0, len(discovered.Items))
	for _, metadata := range discovered.Items {
		variant, err := s.GetProductVariant(ctx, metadata.UID)
		if err != nil {
			if errors.Is(err, datastore.ErrNotFound) {
				return nil, empty, datastore.ErrProjectionNotReady
			}
			return nil, empty, err
		}
		if err := validateProductVariantPageItem(scope, metadata, variant); err != nil {
			return nil, empty, err
		}
		items = append(items, variant)
	}
	return items, datastore.PageResult[datastore.ProductVariant]{
		Items: items, HasNext: discovered.HasNext, HasPrevious: discovered.HasPrevious,
	}, nil
}

func validateProductVariantPageItem(scope datastore.ProductVariantCursorScope, metadata *datastore.ProductVariantMetadata, variant *datastore.ProductVariant) error {
	if metadata == nil || variant == nil || variant.Namespace != metadata.Namespace || variant.UID != metadata.UID ||
		!variant.CreationTimestamp.Equal(metadata.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	if variant.Name != metadata.Name || variant.RepositoryID != metadata.RepositoryID ||
		variant.ResourceVersion != metadata.ResourceVersion || variant.Generation != metadata.Generation ||
		variant.ProductRefName != metadata.ProductRefName || !sameProductVariantPageTimestamp(variant.DeletionTimestamp, metadata.DeletionTimestamp) {
		return datastore.ErrProjectionNotReady
	}
	boundUID, err := datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
	if err != nil {
		return err
	}
	if boundUID != metadata.ResolvedProductUID ||
		(scope.Kind == variantKindParentName && variant.ProductRefName != scope.Parent) ||
		(scope.Kind == variantKindProductUID && boundUID != scope.Parent) {
		return datastore.ErrRepairRequired
	}
	return nil
}

func sameProductVariantPageTimestamp(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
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

// ListProductVariantMetadata pages one namespace, or all namespaces when the
// namespace argument is empty.
func (s *scyllaDatastore) ListProductVariantMetadata(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
	scope := datastore.ProductVariantCursorScope{Kind: variantKindMetadata}
	if namespace != "" {
		var err error
		scope, err = s.variantPageScope(ctx, namespace, "", variantKindMetadata)
		if err != nil {
			return nil, err
		}
	}
	return s.readGuardedProductVariantMetadataPage(ctx, scope, page)
}
