// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"

	"github.com/gocql/gocql"
)

func (s *scyllaDatastore) legacyProductVariantWrite(ctx context.Context, write func(context.Context) error) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	return write(ctx)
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
