// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gocql/gocql"
)

// First SERIAL/LWT uses on the native catalog path have 2s read or 5s
// reservation budgets. Other callers use the driver budget or retry in
// background turns; see the source-audited inventory test.
var paxosTables = [...]string{
	"namespace_catalog_fences_by_uid",
	"namespaces_by_name",
	"namespaces_by_uid",
	"owner_reference_dependents",
	"product_variant_combinations_by_key",
	"product_variant_names_by_key",
	"product_variant_relation_heads_by_product",
	"product_variant_skus_by_key",
	"product_variants_by_key",
	"product_variants_by_uid",
	"products_by_identity",
	"products_by_key",
	"products_by_uid",
	"repositories_by_uid",
	"resources_by_repository",
	"translation_index_heads_by_shard",
	"translation_index_reservations_by_token",
	"translation_target_fences_by_name",
	"translation_target_maintenance_by_segment",
	"translation_target_mutations_by_namespace",
	"translation_target_tombstones_by_uid",
	"translation_target_write_intents_by_id",
}

type paxosPartitionKey struct {
	name, cqlType string
	position      int
}

func preparePaxos(ctx context.Context, session *gocql.Session, keyspace string, tables []string) error {
	ctx, cancel := context.WithTimeout(ctx, schemaReadyTimeout)
	defer cancel()

	keys := make(map[string][]paxosPartitionKey, len(tables))
	iter := session.Query(`SELECT table_name,column_name,kind,position,type FROM system_schema.columns WHERE keyspace_name=?`, keyspace).
		WithContext(ctx).Iter()
	var table, column, kind, cqlType string
	var position int
	for iter.Scan(&table, &column, &kind, &position, &cqlType) {
		if kind == "partition_key" && slices.Contains(tables, table) {
			keys[table] = append(keys[table], paxosPartitionKey{column, cqlType, position})
		}
	}
	if err := iter.Close(); err != nil {
		return fmt.Errorf("read transaction table partition keys: %w", err)
	}
	for _, table := range tables {
		stmt, args, err := paxosProbe(table, keys[table])
		if err == nil {
			// On tablet-backed tables the first SERIAL read initializes Paxos.
			// A client timeout can leave that server-side work in progress.
			err = retryPaxosProbe(ctx, func(attempt context.Context) error {
				return session.Query(stmt, args...).WithContext(attempt).Consistency(gocql.Serial).
					RetryPolicy(&gocql.SimpleRetryPolicy{}).MapScan(make(map[string]any))
			})
		}
		if err != nil {
			return fmt.Errorf("prepare Scylla transaction state for %s: %w", table, err)
		}
	}
	return nil
}

func paxosProbe(table string, key []paxosPartitionKey) (string, []any, error) {
	if len(key) == 0 {
		return "", nil, errors.New("partition key metadata missing")
	}
	slices.SortFunc(key, func(a, b paxosPartitionKey) int { return a.position - b.position })
	id := gocql.TimeUUID()
	predicates := make([]string, len(key))
	values := make([]any, len(key))
	for i, col := range key {
		if col.position != i {
			return "", nil, errors.New("partition key metadata has unexpected positions")
		}
		predicates[i] = quotePaxosIdentifier(col.name) + "=?"
		switch col.cqlType {
		case "text", "varchar", "ascii":
			values[i] = id.String()
		case "uuid", "timeuuid":
			values[i] = id
		case "timestamp":
			values[i] = time.Now().UTC()
		case "bigint":
			values[i] = int64(0)
		case "int":
			values[i] = int32(0)
		case "smallint":
			values[i] = int16(0)
		case "tinyint":
			values[i] = int8(0)
		case "boolean":
			values[i] = false
		case "blob":
			values[i] = id[:]
		default:
			return "", nil, fmt.Errorf("unsupported partition key type %s for %s", col.cqlType, col.name)
		}
	}
	return "SELECT " + quotePaxosIdentifier(key[0].name) + " FROM " + quotePaxosIdentifier(table) +
		" WHERE " + strings.Join(predicates, " AND ") + " LIMIT 1", values, nil
}

func quotePaxosIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func retryPaxosProbe(ctx context.Context, probe func(context.Context) error) error {
	delay := schemaRetryBase
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		err := probe(attempt)
		cancel()
		if err == nil || errors.Is(err, gocql.ErrNotFound) {
			return nil
		}
		if !retryablePaxosProbeError(err) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w after transient probe error: %v", ctx.Err(), err)
		case <-timer.C:
		}
		delay = min(2*delay, schemaRetryMaxDelay)
	}
	return ctx.Err()
}

func retryablePaxosProbeError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, gocql.ErrTimeoutNoResponse) || isTransientSchemaError(err) {
		return true
	}
	var requestErr gocql.RequestError
	if !errors.As(err, &requestErr) {
		return false
	}
	switch requestErr.Code() {
	case gocql.ErrCodeReadTimeout, gocql.ErrCodeWriteTimeout, gocql.ErrCodeUnavailable, gocql.ErrCodeOverloaded:
		return true
	case gocql.ErrCodeServer:
		msg := strings.ToLower(requestErr.Message())
		return strings.Contains(msg, "raft") && strings.Contains(msg, "timed out")
	default:
		return false
	}
}
