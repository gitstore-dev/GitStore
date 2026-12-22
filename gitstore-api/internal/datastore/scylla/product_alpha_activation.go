// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gocql/gocql"
)

const (
	// Keep the persisted mode string stable for markers from earlier alpha
	// builds; it no longer requires the configured keyspace to be empty.
	productAlphaCoordinatedMode = "coordinated-fresh"
	productAlphaActivationID    = "product-alpha-activation-v1"
	productAlphaProtocol        = "category-product-fences-v2"
	productAlphaMaxTables       = 256
)

var productAlphaKeyspaceName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

type productAlphaMarker struct {
	Mode     string `json:"mode"`
	Active   string `json:"active"`
	// Retained is legacy marker metadata; current activation writes it empty
	// and does not select or inspect another keyspace.
	Retained string `json:"retained"`
	Protocol string `json:"protocol"`
}

type productAlphaActivationStore interface {
	read(context.Context) ([]byte, bool, error)
	insert(context.Context, []byte) (bool, error)
	validateSchema(context.Context) error
}

func validateProductAlphaActivation(cfg config.ScyllaConfig) error {
	if !productAlphaKeyspaceName.MatchString(cfg.Keyspace) {
		return errors.New("scylla: invalid Product activation keyspace")
	}
	return nil
}

func decodeProductAlphaMarker(raw []byte) (productAlphaMarker, error) {
	var marker productAlphaMarker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return productAlphaMarker{}, err
	}
	canonical, err := json.Marshal(marker)
	if err != nil {
		return productAlphaMarker{}, err
	}
	if !bytes.Equal(raw, canonical) {
		return productAlphaMarker{}, errors.New("non-canonical Product activation marker")
	}
	return marker, nil
}

func productAlphaMarkerMatches(raw []byte, expected productAlphaMarker) bool {
	marker, err := decodeProductAlphaMarker(raw)
	return err == nil &&
		marker.Mode == expected.Mode &&
		marker.Active == expected.Active &&
		marker.Protocol == expected.Protocol
}

// preflight is read-only and runs before migrations. An unmarked keyspace is
// allowed to continue through the normal migration checksum and schema checks;
// existing rows are preserved and do not count as activation proof.
func preflightProductAlphaActivation(ctx context.Context, store interface {
	read(context.Context) ([]byte, bool, error)
}, cfg config.ScyllaConfig) error {
	if err := validateProductAlphaActivation(cfg); err != nil {
		return err
	}
	marker, exists, err := store.read(ctx)
	if err != nil || !exists {
		return err
	}
	expected := productAlphaMarker{
		Mode: productAlphaCoordinatedMode, Active: cfg.Keyspace, Protocol: productAlphaProtocol,
	}
	if !productAlphaMarkerMatches(marker, expected) {
		return errors.New("scylla: incompatible Product activation mode or keyspace")
	}
	return nil
}

// The marker records the automatically selected keyspace and protocol only.
// It is not a data-readiness certificate: Product reads and mutations remain
// closed until their identity, coverage, and freshness proofs are established.
func coordinateProductAlphaActivation(ctx context.Context, store productAlphaActivationStore, cfg config.ScyllaConfig) error {
	if err := validateProductAlphaActivation(cfg); err != nil {
		return err
	}
	if err := store.validateSchema(ctx); err != nil {
		return err
	}
	expected, err := json.Marshal(productAlphaMarker{
		Mode: productAlphaCoordinatedMode, Active: cfg.Keyspace, Protocol: productAlphaProtocol,
	})
	if err != nil {
		return err
	}
	check := func() (bool, error) {
		marker, exists, err := store.read(ctx)
		if err != nil || !exists {
			return false, err
		}
		if !productAlphaMarkerMatches(marker, productAlphaMarker{
			Mode: productAlphaCoordinatedMode, Active: cfg.Keyspace, Protocol: productAlphaProtocol,
		}) {
			return false, errors.New("scylla: incompatible Product activation mode or keyspace")
		}
		return true, nil
	}
	exists, err := check()
	if err != nil || exists {
		return err
	}
	applied, err := store.insert(ctx, expected)
	if err != nil {
		exists, readErr := check()
		if readErr == nil && exists {
			return nil
		}
		return errors.Join(err, readErr)
	}
	if applied {
		return nil
	}
	exists, err = check()
	if err != nil {
		return err
	}
	if !exists {
		return errors.New("scylla: Product activation marker is unavailable")
	}
	return nil
}

type scyllaProductAlphaActivationStore struct{ store *scyllaDatastore }

type scyllaProductAlphaPreflightStore struct {
	scyllaProductAlphaActivationStore
}

func (s scyllaProductAlphaPreflightStore) read(ctx context.Context) ([]byte, bool, error) {
	var table string
	err := s.store.session.Session.Query(
		"SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
		s.store.keyspace, "product_listing_projection_states_by_id",
	).WithContext(ctx).Consistency(gocql.One).Scan(&table)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return s.scyllaProductAlphaActivationStore.read(ctx)
}

func (s scyllaProductAlphaActivationStore) validateSchema(ctx context.Context) error {
	return validateProductAlphaRequiredSchema(func(table, column string) (productAlphaSchemaColumn, error) {
		var actual productAlphaSchemaColumn
		err := s.store.session.Session.Query(
			"SELECT kind,type,position,clustering_order FROM system_schema.columns WHERE keyspace_name=? AND table_name=? AND column_name=?",
			s.store.keyspace, table, column,
		).WithContext(ctx).Consistency(gocql.One).Scan(&actual.kind, &actual.columnType, &actual.position, &actual.order)
		return actual, err
	}, func(table string) (int, error) {
		var ttl int
		err := s.store.session.Session.Query(
			"SELECT default_time_to_live FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
			s.store.keyspace, table,
		).WithContext(ctx).Consistency(gocql.One).Scan(&ttl)
		return ttl, err
	}, func(table string) (int, int, error) {
		iter := s.store.session.Session.Query(
			"SELECT kind FROM system_schema.columns WHERE keyspace_name=? AND table_name=?",
			s.store.keyspace, table,
		).WithContext(ctx).Consistency(gocql.One).Iter()
		var kind string
		partition, clustering, count := 0, 0, 0
		for iter.Scan(&kind) {
			count++
			if count > productAlphaMaxTables {
				_ = iter.Close()
				return 0, 0, errors.New("too many schema columns")
			}
			switch kind {
			case "partition_key":
				partition++
			case "clustering":
				clustering++
			}
		}
		return partition, clustering, iter.Close()
	})
}

type productAlphaSchemaColumn struct {
	kind, columnType string
	position         int
	order            string
}

func validateProductAlphaRequiredSchema(readColumn func(string, string) (productAlphaSchemaColumn, error), readTTL func(string) (int, error), readKeyCounts func(string) (int, int, error)) error {
	type column struct {
		name, columnType, kind string
		position               int
	}
	const targets = "category_product_targets_by_product"
	const fences = "category_product_fences_by_category"
	const material = "category_product_material_by_product"
	tables := []struct {
		name    string
		columns []column
	}{
		{"product_uid_claims_by_uid", []column{
			{"birth_projection_identity", "text", "regular", 0}, {"birth_projection_version", "text", "regular", 0},
		}},
		{targets, []column{
			{"namespace_uid", "uuid", "partition_key", 0}, {"product_uid", "uuid", "partition_key", 1},
			{"category_uid", "text", "clustering", 0}, {"lifetime", "text", "clustering", 1},
			{"scope_token", "text", "regular", 0}, {"state", "text", "regular", 0},
			{"registration_revision", "text", "regular", 0}, {"claim_generation", "bigint", "regular", 0},
			{"operation_revision", "bigint", "regular", 0},
			{"creation_timestamp", "timestamp", "regular", 0}, {"name", "text", "regular", 0},
			{"cursor_category", "text", "regular", 0}, {"cursor_lifetime", "text", "regular", 0},
			{"shard", "tinyint", "regular", 0}, {"resource_version", "text", "regular", 0},
			{"recovery_epoch", "text", "regular", 0}, {"categories", "set<text>", "regular", 0},
		}},
		{fences, []column{
			{"namespace", "text", "partition_key", 0}, {"category_uid", "text", "partition_key", 1},
			{"shard", "tinyint", "partition_key", 2}, {"row_kind", "text", "clustering", 0},
			{"creation_timestamp", "timestamp", "clustering", 1},
			{"product_uid", "uuid", "clustering", 2}, {"namespace_uid", "uuid", "regular", 0},
			{"scope_token", "text", "clustering", 3}, {"state", "text", "regular", 0},
			{"resource_version", "text", "regular", 0}, {"recovery_epoch", "text", "regular", 0},
			{"revision", "text", "regular", 0},
			{"operation_revision", "bigint", "regular", 0},
		}},
		{material, []column{
			{"namespace_uid", "uuid", "partition_key", 0}, {"product_uid", "uuid", "partition_key", 1},
			{"scope_token", "text", "clustering", 0}, {"category_uid", "text", "clustering", 1},
			{"creation_timestamp", "timestamp", "regular", 0}, {"shard", "tinyint", "regular", 0},
			{"state", "text", "regular", 0},
			{"operation_revision", "bigint", "regular", 0},
			{"resource_version", "text", "regular", 0}, {"recovery_epoch", "text", "regular", 0},
		}},
	}
	for _, table := range tables {
		for _, required := range table.columns {
			actual, err := readColumn(table.name, required.name)
			if err != nil {
				return fmt.Errorf("scylla: incompatible Product activation schema column %s.%s: %w", table.name, required.name, err)
			}
			if actual.kind != required.kind || actual.columnType != required.columnType ||
				(required.kind != "regular" && actual.position != required.position) ||
				(required.kind == "clustering" && !strings.EqualFold(actual.order, "asc")) {
				return fmt.Errorf("scylla: incompatible Product activation schema column %s.%s", table.name, required.name)
			}
		}
		if table.name != targets && table.name != fences && table.name != material {
			continue
		}
		ttl, err := readTTL(table.name)
		if err != nil {
			return fmt.Errorf("scylla: incompatible Product activation schema table %s: %w", table.name, err)
		}
		if ttl != 0 {
			return fmt.Errorf("scylla: Product activation schema table %s has a default TTL", table.name)
		}
		partition, clustering, err := readKeyCounts(table.name)
		if err != nil {
			return fmt.Errorf("scylla: incompatible Product activation schema table %s: %w", table.name, err)
		}
		expectedPartition := 2
		expectedClustering := 2
		if table.name == fences {
			expectedPartition = 3
			expectedClustering = 4
		}
		if partition != expectedPartition || clustering != expectedClustering {
			return fmt.Errorf("scylla: incompatible Product activation schema key for %s", table.name)
		}
	}
	return nil
}

func (s scyllaProductAlphaActivationStore) read(ctx context.Context) ([]byte, bool, error) {
	var marker []byte
	var version *string
	err := s.store.session.Session.Query(
		"SELECT version,paging_state FROM product_listing_projection_states_by_id WHERE id=?", productAlphaActivationID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &marker)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, false, nil
	}
	if err == nil && (version == nil || *version != productAlphaCoordinatedMode) {
		return nil, false, errors.New("scylla: invalid Product activation marker")
	}
	return marker, err == nil, err
}

func (s scyllaProductAlphaActivationStore) insert(ctx context.Context, marker []byte) (bool, error) {
	return s.store.session.Query(
		"INSERT INTO product_listing_projection_states_by_id (id,version,paging_state) VALUES (?,?,?) IF NOT EXISTS", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(productAlphaActivationID, productAlphaCoordinatedMode, marker).ExecCASRelease()
}
