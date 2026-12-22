// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productDirtyReader interface {
	authority(context.Context, gocql.UUID, gocql.UUID, time.Time) (*productRow, error)
	claims(context.Context, *productRow) (productClaim, productClaim, error)
}

type scyllaProductDirtyReader struct{ store *scyllaDatastore }

func (s scyllaProductDirtyReader) authority(ctx context.Context, namespace, uid gocql.UUID, created time.Time) (*productRow, error) {
	var row productRow
	err := s.store.session.Query(
		"SELECT "+productAuthorityColumns+" FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).
		Bind(namespace, productNamespaceShard(uid.String()), created, uid).GetRelease(&row)
	if errors.Is(err, gocql.ErrNotFound) || err == nil && row.UID == (gocql.UUID{}) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.NamespaceUID != namespace || row.UID != uid || !scyllaTimestampEqual(row.CreationTimestamp, created) {
		return nil, datastore.ErrRepairRequired
	}
	return &row, nil
}

func (s scyllaProductDirtyReader) claims(ctx context.Context, row *productRow) (productClaim, productClaim, error) {
	return s.store.readProductClaims(ctx, row)
}

// The caller must fence the entire observation against concurrent writes and
// retain the dirty record until its durable replay cursor advances.
func verifyProductDirtyRecord(ctx context.Context, reader productDirtyReader, record productDirtyRecord) error {
	if err := validateProductDirtyRecord(record); err != nil {
		return err
	}
	if record.Kind == productDirtyNamespaceLifecycle {
		// Current coverage can only be published after the gate is idle and
		// its queue has drained.
		return nil
	}
	namespace, _ := gocql.ParseUUID(record.NamespaceUID)
	uid, _ := gocql.ParseUUID(record.ProductUID)
	validateOwner := func(namespace, uid gocql.UUID, created time.Time, name string) error {
		row, err := reader.authority(ctx, namespace, uid, created)
		if err != nil {
			return err
		}
		if row == nil || name != "" && row.Name != name {
			return datastore.ErrRepairRequired
		}
		nameClaim, uidClaim, err := reader.claims(ctx, row)
		if err != nil {
			return err
		}
		return validateProductDriftAuthority(*row, nameClaim, uidClaim)
	}
	row, err := reader.authority(ctx, namespace, uid, record.Created)
	if err != nil {
		return err
	}
	if row != nil {
		if err := validateOwner(namespace, uid, record.Created, row.Name); err != nil {
			return err
		}
	}
	for _, name := range record.Names {
		nameClaim, uidClaim, err := reader.claims(ctx, &productRow{NamespaceUID: namespace, UID: uid, Name: name})
		if err != nil {
			return err
		}
		if nameClaim.Found {
			if nameClaim.NamespaceUID != namespace || nameClaim.OwnerUID == (gocql.UUID{}) ||
				nameClaim.CreationTimestamp.IsZero() || nameClaim.Generation < 1 || nameClaim.OperationID == "" {
				return datastore.ErrRepairRequired
			}
			switch nameClaim.State {
			case "LIVE":
				if err := validateOwner(namespace, nameClaim.OwnerUID, nameClaim.CreationTimestamp, name); err != nil {
					return err
				}
			case "RELEASED":
			default:
				return datastore.ErrProjectionNotReady
			}
		}
		if uidClaim.Found {
			if uidClaim.NamespaceUID == (gocql.UUID{}) || uidClaim.Name == "" ||
				uidClaim.CreationTimestamp.IsZero() || uidClaim.Generation < 1 || uidClaim.OperationID == "" {
				return datastore.ErrRepairRequired
			}
			switch uidClaim.State {
			case "LIVE":
				if err := validateOwner(uidClaim.NamespaceUID, uid, uidClaim.CreationTimestamp, uidClaim.Name); err != nil {
					return err
				}
			case "RELEASED":
			default:
				return datastore.ErrProjectionNotReady
			}
		}
	}
	return nil
}
