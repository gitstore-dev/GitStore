// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func (s *scyllaDatastore) legacyProductVariantWrite(ctx context.Context, _ func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("scylla: ProductVariant mutation requires owned namespace and claim fencing: %w", datastore.ErrProjectionNotReady)
}

var productVariantRetainedCopyNativeColumns = [...]string{
	"namespace_uid", "write_fence", "mutation_intent", "combination_hash", "namespace_bucket",
	"global_bucket", "parent_name_bucket", "parent_uid_bucket", "pending_bucket",
}

func (s *scyllaDatastore) readProductVariantRetainedTableIdentity(ctx context.Context, table string) (gocql.UUID, gocql.UUID, error) {
	var id, version gocql.UUID
	if err := s.session.Session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
		s.keyspace, table).WithContext(ctx).Consistency(gocql.One).Scan(&id); err != nil {
		return id, version, err
	}
	err := s.session.Session.Query(`SELECT version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name=?`,
		s.keyspace, table).WithContext(ctx).Consistency(gocql.One).Scan(&version)
	return id, version, err
}
