// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productVariantViewColumn struct {
	name, cqlType, order string
}

type productVariantProjectionView struct {
	base, view string
	partition  productVariantViewColumn
	clustering []productVariantViewColumn
	regular    []productVariantViewColumn
}

func productVariantListingView(view, bucket string) productVariantProjectionView {
	return productVariantProjectionView{
		base: "product_variants_by_key", view: view,
		partition: productVariantViewColumn{bucket, "text", ""},
		clustering: []productVariantViewColumn{
			{"creation_timestamp", "timestamp", "desc"}, {"uid", "uuid", "desc"}, {"namespace", "text", "desc"},
		},
	}
}

// This is the current runtime contract, independent of migration history.
var productVariantProjectionViews = [...]productVariantProjectionView{
	productVariantListingView("product_variants_by_namespace_v2", "namespace_bucket"),
	productVariantListingView("product_variants_by_global", "global_bucket"),
	productVariantListingView("product_variants_by_parent_name", "parent_name_bucket"),
	productVariantListingView("product_variants_by_product_uid", "parent_uid_bucket"),
	productVariantListingView("product_variants_by_pending", "pending_bucket"),
	{
		base: "product_variant_names_by_key", view: "product_variant_names_by_bucket",
		partition:  productVariantViewColumn{"claim_bucket", "text", ""},
		clustering: []productVariantViewColumn{{"namespace", "text", "asc"}, {"name", "text", "asc"}},
	},
	{
		base: "product_variant_skus_by_key", view: "product_variant_skus_by_bucket",
		partition:  productVariantViewColumn{"claim_bucket", "text", ""},
		clustering: []productVariantViewColumn{{"namespace", "text", "asc"}, {"sku", "text", "asc"}},
	},
	{
		base: "product_variant_combinations_by_key", view: "product_variant_combinations_by_bucket",
		partition: productVariantViewColumn{"claim_bucket", "text", ""},
		clustering: []productVariantViewColumn{
			{"namespace_uid", "uuid", "asc"}, {"product_uid", "uuid", "asc"}, {"combination_hash", "text", "asc"},
		},
	},
	{
		base: "product_variant_relation_heads_by_product", view: "product_variant_relation_heads_by_pending",
		partition:  productVariantViewColumn{"pending_bucket", "text", ""},
		clustering: []productVariantViewColumn{{"product_uid", "uuid", "asc"}, {"namespace_uid", "uuid", "asc"}},
		regular:    []productVariantViewColumn{{"epoch", "bigint", ""}, {"operation_id", "text", ""}},
	},
}

type productVariantProjectionColumn struct {
	Kind, Type, Order string
	Position          int
}

type productVariantProjectionViewDefinition struct {
	Columns map[string]productVariantProjectionColumn
	Where   []string
}

func (d productVariantProjectionViewDefinition) matches(condition string, columns map[string]productVariantProjectionColumn) bool {
	predicates, valid := productVariantProjectionPredicates(condition)
	return valid && slices.Equal(d.Where, predicates) && maps.Equal(d.Columns, columns)
}

func productVariantProjectionPredicates(clause string) ([]string, bool) {
	if len(clause) > 4096 {
		return nil, false
	}
	words := strings.Fields(strings.NewReplacer(`"`, "", "(", "", ")", "").Replace(clause))
	var columns []string
	for len(words) >= 4 {
		if !strings.EqualFold(words[1], "IS") || !strings.EqualFold(words[2], "NOT") || !strings.EqualFold(words[3], "NULL") ||
			slices.Contains(columns, words[0]) {
			return nil, false
		}
		columns = append(columns, words[0])
		words = words[4:]
		if len(words) == 0 {
			slices.Sort(columns)
			return columns, true
		}
		if !strings.EqualFold(words[0], "AND") {
			return nil, false
		}
		words = words[1:]
	}
	return nil, false
}

func (view productVariantProjectionView) definition() productVariantProjectionViewDefinition {
	definition := productVariantProjectionViewDefinition{
		Columns: map[string]productVariantProjectionColumn{
			view.partition.name: {Kind: "partition_key", Type: view.partition.cqlType, Order: "none", Position: 0},
		},
		Where: []string{view.partition.name},
	}
	for position, column := range view.clustering {
		definition.Columns[column.name] = productVariantProjectionColumn{
			Kind: "clustering", Type: column.cqlType, Order: column.order, Position: position,
		}
		definition.Where = append(definition.Where, column.name)
	}
	for _, column := range view.regular {
		definition.Columns[column.name] = productVariantProjectionColumn{
			Kind: "regular", Type: column.cqlType, Order: "none", Position: -1,
		}
	}
	slices.Sort(definition.Where)
	return definition
}

func (view productVariantProjectionView) statement() string {
	columns := []string{view.partition.name}
	predicates := []string{view.partition.name + " IS NOT NULL"}
	keys, ordering := make([]string, 0, len(view.clustering)), make([]string, 0, len(view.clustering))
	for _, column := range view.clustering {
		columns = append(columns, column.name)
		predicates = append(predicates, column.name+" IS NOT NULL")
		keys = append(keys, column.name)
		ordering = append(ordering, column.name+" "+strings.ToUpper(column.order))
	}
	for _, column := range view.regular {
		columns = append(columns, column.name)
	}
	return fmt.Sprintf("CREATE MATERIALIZED VIEW IF NOT EXISTS %s AS SELECT %s FROM %s WHERE %s "+
		"PRIMARY KEY ((%s), %s) WITH CLUSTERING ORDER BY (%s) AND synchronous_updates = true",
		view.view, strings.Join(columns, ", "), view.base, strings.Join(predicates, " AND "),
		view.partition.name, strings.Join(keys, ", "), strings.Join(ordering, ", "))
}

func (s *scyllaDatastore) checkProductVariantProjectionViewShapes(ctx context.Context, views []string, conditions map[string]string) error {
	definitions := make(map[string]productVariantProjectionViewDefinition, len(productVariantProjectionViews))
	for _, view := range productVariantProjectionViews {
		definitions[view.view] = view.definition()
	}
	limit := 1
	args := []any{s.keyspace}
	for _, view := range views {
		definition, known := definitions[view]
		if !known {
			return datastore.ErrRepairRequired
		}
		limit += len(definition.Columns)
		args = append(args, view)
	}
	if limit > 256 {
		return datastore.ErrRepairRequired
	}
	iter := s.session.Session.Query(`SELECT table_name,column_name,kind,type,clustering_order,position
		FROM system_schema.columns WHERE keyspace_name=? AND table_name IN (`+
		strings.TrimSuffix(strings.Repeat("?,", len(views)), ",")+`) LIMIT `+strconv.Itoa(limit), args...).
		WithContext(ctx).Consistency(gocql.One).PageSize(limit).PageState(nil).Iter()
	found := make(map[string]map[string]productVariantProjectionColumn)
	var view, name string
	var column productVariantProjectionColumn
	var position *int
	invalid := false
	for iter.Scan(&view, &name, &column.Kind, &column.Type, &column.Order, &position) {
		if position == nil {
			invalid = true
			continue
		}
		column.Position = *position
		column.Order = strings.ToLower(column.Order)
		if found[view] == nil {
			found[view] = make(map[string]productVariantProjectionColumn)
		}
		if _, duplicate := found[view][name]; duplicate {
			invalid = true
		}
		if _, exists := conditions[view]; !exists {
			invalid = true
		}
		found[view][name] = column
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if invalid {
		return datastore.ErrProjectionNotReady
	}
	for view, condition := range conditions {
		if !definitions[view].matches(condition, found[view]) {
			return fmt.Errorf("managed view %s has an unsupported layout: %w", view, datastore.ErrProjectionNotReady)
		}
	}
	return nil
}

type productVariantProjectionMissingView struct {
	Base, View, BaseID string
}

func (e *productVariantProjectionMissingView) Error() string {
	return "ProductVariant managed view " + e.View + ": " + datastore.ErrProjectionNotReady.Error()
}

func (e *productVariantProjectionMissingView) Unwrap() error {
	return datastore.ErrProjectionNotReady
}

func productVariantProjectionViewStatement(view string) (string, error) {
	for _, projection := range productVariantProjectionViews {
		if projection.view == view {
			return projection.statement(), nil
		}
	}
	return "", datastore.ErrRepairRequired
}

func (s *scyllaDatastore) restoreProductVariantProjectionView(ctx context.Context, previous *string, generation *productVariantProjectionControl,
	missing *productVariantProjectionMissingView) error {
	known := false
	for _, schema := range generation.Schemas {
		if schema.View == missing.View && schema.Base == missing.Base && schema.BaseID == missing.BaseID {
			known = true
			break
		}
	}
	if !known || previous == nil {
		return datastore.ErrRepairRequired
	}
	statement, err := productVariantProjectionViewStatement(missing.View)
	if err != nil {
		return err
	}
	const step = "rebuild-variant-projection-view"
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	checkBase := func() error {
		var id gocql.UUID
		err := s.session.Session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
			s.keyspace, missing.Base).WithContext(ctx).Consistency(gocql.One).Scan(&id)
		if errors.Is(err, gocql.ErrNotFound) || err == nil && id.String() != missing.BaseID {
			return datastore.ErrRepairRequired
		}
		return err
	}
	if err := checkBase(); err != nil {
		return err
	}
	var occupied gocql.UUID
	err = s.session.Session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
		s.keyspace, missing.View).WithContext(ctx).Consistency(gocql.One).Scan(&occupied)
	if err == nil {
		return datastore.ErrRepairRequired
	}
	if !errors.Is(err, gocql.ErrNotFound) {
		return err
	}
	current, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	if current == nil || *current != *previous {
		return datastore.ErrConflict
	}
	// Only the allowlisted CREATE VIEW is replayed, never source DDL or the migration ledger.
	if err := s.session.Session.Query(statement).WithContext(ctx).Exec(); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject(step, failureAfter); err != nil {
		return err
	}
	return checkBase()
}
