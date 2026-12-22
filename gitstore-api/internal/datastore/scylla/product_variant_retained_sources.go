// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"

	"github.com/gocql/gocql"
)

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
