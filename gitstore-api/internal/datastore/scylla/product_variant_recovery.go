// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productVariantProjectionScope = "ProductVariantProjection"

var productVariantProjectionViews = [...]struct{ base, view string }{
	{"product_variants_by_key", "product_variants_by_namespace_v2"},
	{"product_variants_by_key", "product_variants_by_global"},
	{"product_variants_by_key", "product_variants_by_parent_name"},
	{"product_variants_by_key", "product_variants_by_product_uid"},
	{"product_variants_by_key", "product_variants_by_pending"},
	{"product_variant_names_by_key", "product_variant_names_by_bucket"},
	{"product_variant_skus_by_key", "product_variant_skus_by_bucket"},
	{"product_variant_combinations_by_key", "product_variant_combinations_by_bucket"},
	{"product_variant_relation_heads_by_product", "product_variant_relation_heads_by_pending"},
}

type productVariantProjectionSchema struct {
	Base, View                       string
	BaseID, BaseVersion, ID, Version string
}

type productVariantProjectionControl struct {
	Version                        int
	Keyspace, Generation, Coverage string
	Phase                          string
	Schemas                        []productVariantProjectionSchema
	Hosts                          []string
	BuildIndex                     int
	CheckedAt                      time.Time
}

func decodeProductVariantProjectionControl(raw, keyspace string) (*productVariantProjectionControl, error) {
	var control productVariantProjectionControl
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 64<<10 || !json.Valid([]byte(raw)) || decoder.Decode(&control) != nil ||
		control.Version != 1 || control.Keyspace != keyspace ||
		(control.Phase != "BUILDING" && control.Phase != "VERIFYING") ||
		len(control.Schemas) != len(productVariantProjectionViews) ||
		len(control.Hosts) == 0 || len(control.Hosts) > 250 ||
		control.BuildIndex < 0 || control.BuildIndex > len(control.Schemas) ||
		(control.Phase == "VERIFYING" && (control.BuildIndex != len(control.Schemas) || control.CheckedAt.IsZero())) ||
		(control.Phase == "BUILDING" && (control.BuildIndex == len(control.Schemas) || !control.CheckedAt.IsZero())) {
		return nil, datastore.ErrRepairRequired
	}
	validUUID := func(value string) bool {
		id, err := uuid.Parse(value)
		return err == nil && id != uuid.Nil && id.String() == value
	}
	if !validUUID(control.Generation) || !validUUID(control.Coverage) || control.Generation == control.Coverage {
		return nil, datastore.ErrRepairRequired
	}
	for i, host := range control.Hosts {
		if !validUUID(host) || i > 0 && control.Hosts[i-1] >= host {
			return nil, datastore.ErrRepairRequired
		}
	}
	for i, schema := range control.Schemas {
		expected := productVariantProjectionViews[i]
		if schema.Base != expected.base || schema.View != expected.view ||
			!validUUID(schema.BaseID) || !validUUID(schema.BaseVersion) ||
			!validUUID(schema.ID) || !validUUID(schema.Version) || schema.ID == schema.BaseID {
			return nil, datastore.ErrRepairRequired
		}
		for _, previous := range control.Schemas[:i] {
			if previous.ID == schema.ID || previous.ID == schema.BaseID || previous.BaseID == schema.ID ||
				previous.Base != schema.Base && previous.BaseID == schema.BaseID ||
				previous.Base == schema.Base && (previous.BaseID != schema.BaseID || previous.BaseVersion != schema.BaseVersion) {
				return nil, datastore.ErrRepairRequired
			}
		}
	}
	return &control, nil
}

func productVariantSynchronousView(extensions map[string][]byte) bool {
	// Scylla table tags use little-endian lengths, not CQL collection encoding.
	raw := extensions["scylla_tags"]
	read := func() (uint32, bool) {
		if len(raw) < 4 {
			return 0, false
		}
		value := binary.LittleEndian.Uint32(raw[:4])
		raw = raw[4:]
		return value, true
	}
	readString := func() (string, bool) {
		size, ok := read()
		if !ok || uint64(size) > uint64(len(raw)) {
			return "", false
		}
		value := string(raw[:size])
		raw = raw[size:]
		return value, true
	}
	count, ok := read()
	if !ok || count > 64 || len(raw) > 64<<10 {
		return false
	}
	tags := make(map[string]string, count)
	for range count {
		key, keyOK := readString()
		value, valueOK := readString()
		if !keyOK || !valueOK {
			return false
		}
		if _, exists := tags[key]; exists {
			return false
		}
		tags[key] = value
	}
	return len(raw) == 0 && tags["system:synchronous_view_updates"] == "true"
}

func (s *scyllaDatastore) readProductVariantProjectionSchemas(ctx context.Context) ([]productVariantProjectionSchema, error) {
	var bases, views []string
	for _, projection := range productVariantProjectionViews {
		if !slices.Contains(bases, projection.base) {
			bases = append(bases, projection.base)
		}
		views = append(views, projection.view)
	}
	query := func(statement string, names []string) *gocql.Iter {
		args := []any{s.keyspace}
		for _, name := range names {
			args = append(args, name)
		}
		return s.session.Session.Query(statement+" IN ("+strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")+")", args...).
			WithContext(ctx).Consistency(gocql.One).PageSize(len(names)).PageState(nil).Iter()
	}
	ids, versions := make(map[string]gocql.UUID), make(map[string]gocql.UUID)
	var name string
	var id gocql.UUID
	iter := query("SELECT table_name,id FROM system_schema.tables WHERE keyspace_name=? AND table_name", bases)
	for iter.Scan(&name, &id) {
		ids[name] = id
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	iter = query("SELECT table_name,version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name",
		append(slices.Clone(bases), views...))
	for iter.Scan(&name, &id) {
		versions[name] = id
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	found := make(map[string]productVariantProjectionSchema)
	var base string
	var baseID gocql.UUID
	var extensions map[string][]byte
	var condition string
	var includeAll *bool
	conditions := make(map[string]string)
	iter = query("SELECT view_name,id,base_table_name,base_table_id,extensions,where_clause,include_all_columns FROM system_schema.views WHERE keyspace_name=? AND view_name", views)
	invalid := false
	for iter.Scan(&name, &id, &base, &baseID, &extensions, &condition, &includeAll) {
		if id == (gocql.UUID{}) || baseID == (gocql.UUID{}) || ids[base] != baseID ||
			versions[name] == (gocql.UUID{}) || versions[base] == (gocql.UUID{}) ||
			!productVariantSynchronousView(extensions) || includeAll == nil || *includeAll {
			invalid = true
		}
		conditions[name] = condition
		found[name] = productVariantProjectionSchema{
			Base: base, View: name, BaseID: baseID.String(), ID: id.String(),
			BaseVersion: versions[base].String(), Version: versions[name].String(),
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if invalid {
		return nil, datastore.ErrProjectionNotReady
	}
	if err := s.checkProductVariantProjectionViewShapes(ctx, views, conditions); err != nil {
		return nil, err
	}
	result := make([]productVariantProjectionSchema, 0, len(views))
	var missing *productVariantProjectionMissingView
	for _, expected := range productVariantProjectionViews {
		schema, exists := found[expected.view]
		if !exists {
			if ids[expected.base] == (gocql.UUID{}) || versions[expected.base] == (gocql.UUID{}) {
				return nil, datastore.ErrProjectionNotReady
			}
			if missing == nil {
				missing = &productVariantProjectionMissingView{
					Base: expected.base, View: expected.view, BaseID: ids[expected.base].String(),
				}
			}
			continue
		}
		if schema.Base != expected.base {
			return nil, datastore.ErrProjectionNotReady
		}
		result = append(result, schema)
	}
	if missing != nil {
		return nil, missing
	}
	return result, nil
}

func (s *scyllaDatastore) readProductVariantProjectionHosts(ctx context.Context) ([]string, error) {
	var local gocql.UUID
	if err := s.session.Session.Query("SELECT host_id FROM system.local").
		WithContext(ctx).Consistency(gocql.One).Scan(&local); err != nil {
		return nil, err
	}
	hosts := []string{local.String()}
	invalid := local == (gocql.UUID{})
	iter := s.session.Session.Query("SELECT host_id FROM system.peers LIMIT 251").
		WithContext(ctx).Consistency(gocql.One).PageSize(251).PageState(nil).Iter()
	var host gocql.UUID
	for iter.Scan(&host) {
		if host == (gocql.UUID{}) || slices.Contains(hosts, host.String()) {
			invalid = true
		}
		hosts = append(hosts, host.String())
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if invalid || len(hosts) > 250 {
		return nil, datastore.ErrProjectionNotReady
	}
	slices.Sort(hosts)
	return hosts, nil
}

func productVariantProjectionBuildComplete(hosts []string, statuses map[string]string) bool {
	if len(hosts) == 0 {
		return false
	}
	for _, host := range hosts {
		if statuses[host] != "SUCCESS" {
			return false
		}
	}
	return true
}

func (s *scyllaDatastore) recoverProductVariantProjectionMaintenanceTurn(ctx context.Context) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer release()
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	var current *productVariantProjectionControl
	if previous != nil {
		current, err = decodeProductVariantProjectionControl(*previous, s.keyspace)
		if err != nil {
			return err
		}
		age := time.Since(current.CheckedAt)
		if current.Phase == "VERIFYING" && age >= 0 && age < time.Minute {
			retained, cancel := context.WithTimeout(ctx, time.Second)
			retainedErr := s.recoverProductVariantRetainedMaintenanceTurn(retained)
			cancel()
			return errors.Join(retainedErr, s.recoverProductVariantProjectionForwardTurn(ctx, current),
				s.recoverProductVariantProjectionReverseTurn(ctx, current),
				s.recoverProductVariantClaimProjectionTurn(ctx, current))
		}
	}
	schemas, err := s.readProductVariantProjectionSchemas(ctx)
	if err != nil {
		var missing *productVariantProjectionMissingView
		if current != nil && errors.As(err, &missing) {
			return errors.Join(datastore.ErrProjectionNotReady, s.restoreProductVariantProjectionView(ctx, previous, current, missing))
		}
		return err
	}
	hosts, err := s.readProductVariantProjectionHosts(ctx)
	if err != nil {
		return err
	}
	if current == nil || !reflect.DeepEqual(current.Schemas, schemas) || !slices.Equal(current.Hosts, hosts) {
		current = &productVariantProjectionControl{
			Version: 1, Keyspace: s.keyspace, Generation: uuid.NewString(), Coverage: uuid.NewString(),
			Phase: "BUILDING", Schemas: schemas, Hosts: hosts,
		}
	} else if current.Phase == "VERIFYING" {
		current.Phase, current.BuildIndex, current.CheckedAt = "BUILDING", 0, time.Time{}
	} else {
		view := current.Schemas[current.BuildIndex].View
		iter := s.session.Session.Query(`SELECT host_id,status FROM system_distributed.view_build_status
			WHERE keyspace_name=? AND view_name=? LIMIT 251`, s.keyspace, view).
			WithContext(ctx).Consistency(gocql.One).PageSize(251).PageState(nil).Iter()
		statuses := make(map[string]string)
		var host gocql.UUID
		var status string
		for iter.Scan(&host, &status) {
			statuses[host.String()] = status
		}
		if err := iter.Close(); err != nil {
			return err
		}
		if len(statuses) > 250 || !productVariantProjectionBuildComplete(current.Hosts, statuses) {
			return datastore.ErrProjectionNotReady
		}
		observedSchemas, err := s.readProductVariantProjectionSchemas(ctx)
		if err != nil {
			return err
		}
		observedHosts, err := s.readProductVariantProjectionHosts(ctx)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(schemas, observedSchemas) || !slices.Equal(hosts, observedHosts) {
			return datastore.ErrConflict
		}
		current.BuildIndex++
		if current.BuildIndex == len(current.Schemas) {
			// Database build completion is not correspondence, conversion or serving coverage.
			current.Phase, current.CheckedAt = "VERIFYING", time.Now().UTC().Truncate(time.Millisecond)
		}
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantProjectionControl(string(raw), s.keyspace); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("advance-variant-projection-generation", failureBefore); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, previous, string(raw)); err != nil {
		return err
	}
	return s.mutations.injector.Inject("advance-variant-projection-generation", failureAfter)
}
