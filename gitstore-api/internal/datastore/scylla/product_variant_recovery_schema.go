// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/gocql/gocql"
)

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

var productVariantProjectionViewDefinitions = sync.OnceValues(func() (map[string]productVariantProjectionViewDefinition, error) {
	raw, err := migrations.Files.ReadFile("017_product_variant_lifecycle.cql")
	if err != nil {
		return nil, err
	}
	// Only the fixed embedded grammar is accepted, not arbitrary operator DDL.
	viewPattern := regexp.MustCompile(`(?s)\bSELECT\s+(.+?)\s+FROM\s+([a-z_]+)\s+WHERE\s+(.+?)\s+PRIMARY KEY \(\(([a-z_]+)\),\s*([^)]+)\)\s+WITH CLUSTERING ORDER BY \(([^)]+)\)\s+AND synchronous_updates = true$`)
	columnPattern := regexp.MustCompile(`(?m)^\s+([a-z_]+) (text|uuid|timestamp|bigint),$`)
	definitions := make(map[string]productVariantProjectionViewDefinition)
	for _, projection := range productVariantProjectionViews {
		statement, err := productVariantProjectionViewStatement(projection.view)
		if err != nil {
			return nil, err
		}
		parts := viewPattern.FindStringSubmatch(statement)
		if len(parts) != 7 || parts[2] != projection.base {
			return nil, datastore.ErrRepairRequired
		}
		var source string
		for _, statement := range strings.Split(string(raw), ";") {
			statement = strings.TrimSpace(statement)
			if strings.HasPrefix(statement, "CREATE TABLE IF NOT EXISTS "+projection.base+" (") {
				if source != "" {
					return nil, datastore.ErrRepairRequired
				}
				source, _, _ = strings.Cut(statement, "PRIMARY KEY")
			}
		}
		types := make(map[string]string)
		for _, column := range columnPattern.FindAllStringSubmatch(source, -1) {
			types[column[1]] = column[2]
		}
		definition := productVariantProjectionViewDefinition{Columns: make(map[string]productVariantProjectionColumn)}
		for _, name := range strings.Split(parts[1], ",") {
			name = strings.TrimSpace(name)
			if types[name] == "" {
				return nil, datastore.ErrRepairRequired
			}
			if _, duplicate := definition.Columns[name]; duplicate {
				return nil, datastore.ErrRepairRequired
			}
			definition.Columns[name] = productVariantProjectionColumn{Kind: "regular", Type: types[name], Order: "none", Position: -1}
		}
		keys := append([]string{parts[4]}, strings.Split(parts[5], ",")...)
		orders := strings.Split(parts[6], ",")
		if len(orders) != len(keys)-1 {
			return nil, datastore.ErrRepairRequired
		}
		for index, name := range keys {
			name = strings.TrimSpace(name)
			column, exists := definition.Columns[name]
			if !exists || column.Kind != "regular" {
				return nil, datastore.ErrRepairRequired
			}
			column.Kind, column.Position = "partition_key", 0
			if index > 0 {
				order := strings.Fields(orders[index-1])
				if len(order) != 2 || order[0] != name || order[1] != "ASC" && order[1] != "DESC" {
					return nil, datastore.ErrRepairRequired
				}
				column.Kind, column.Position, column.Order = "clustering", index-1, strings.ToLower(order[1])
			}
			definition.Columns[name] = column
		}
		var valid bool
		if definition.Where, valid = productVariantProjectionPredicates(parts[3]); !valid {
			return nil, datastore.ErrRepairRequired
		}
		definitions[projection.view] = definition
	}
	return definitions, nil
})

func (s *scyllaDatastore) checkProductVariantProjectionViewShapes(ctx context.Context, views []string, conditions map[string]string) error {
	definitions, err := productVariantProjectionViewDefinitions()
	if err != nil {
		return err
	}
	limit := 1
	args := []any{s.keyspace}
	for _, view := range views {
		limit += len(definitions[view].Columns)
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
	allowed := false
	for _, projection := range productVariantProjectionViews {
		if projection.view == view {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", datastore.ErrRepairRequired
	}
	raw, err := migrations.Files.ReadFile("017_product_variant_lifecycle.cql")
	if err != nil {
		return "", err
	}
	var result string
	for _, statement := range strings.Split(string(raw), ";") {
		statement = strings.TrimSpace(statement)
		words := strings.Fields(statement)
		if len(words) >= 8 && strings.Join(words[:6], " ") == "CREATE MATERIALIZED VIEW IF NOT EXISTS" &&
			words[6] == view && words[7] == "AS" {
			if result != "" {
				return "", datastore.ErrRepairRequired
			}
			result = statement
		}
	}
	if result == "" {
		return "", datastore.ErrRepairRequired
	}
	return result, nil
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
