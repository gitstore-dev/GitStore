// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productRepositoryRepairRegistry struct{ store *scyllaDatastore }

func (s productRepositoryRepairRegistry) fence(ctx context.Context) (productRegistryFence, error) {
	fence, err := s.store.readProductRegistryFence(ctx)
	if errors.Is(err, datastore.ErrNotFound) {
		return productRegistryFence{}, datastore.ErrProjectionNotReady
	}
	return fence, err
}

func (s productRepositoryRepairRegistry) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	return s.store.readProductRegistryEntry(ctx, key)
}

func (s productRepositoryRepairRegistry) write(context.Context, productRegistryFence, []productRegistryChange) error {
	return datastore.ErrRepairRequired
}

func (s *scyllaProjectionRepairStore) lookupProductRepositoryAuthority(ctx context.Context, uid string) (*AuthoritativeResource, error) {
	id, err := gocql.ParseUUID(uid)
	if err != nil || id == (gocql.UUID{}) || id.String() != uid {
		return nil, datastore.ErrRepairRequired
	}
	key, err := productRegistryUIDKey(id)
	if err != nil {
		return nil, err
	}
	registry := productRepositoryRepairRegistry{store: &scyllaDatastore{session: s.session}}
	snapshot, err := readProductRegistrySnapshot(ctx, registry, key)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row := snapshot.image.productRow
	resource := &AuthoritativeResource{
		Kind: "Product", UID: row.UID.String(), Namespace: row.Namespace, Name: row.Name,
		CreationTimestamp: row.CreationTimestamp, ResourceVersion: row.ResourceVersion,
	}
	if row.RepositoryID != nil {
		resource.RepositoryID = row.RepositoryID.String()
	}
	return resource, nil
}

type productRepositoryRepairOps struct {
	read      func(context.Context, ProjectionRecord) (*string, error)
	authority func(context.Context, string) (*AuthoritativeResource, error)
	apply     func(context.Context, RepairAction, *string) (bool, error)
}

// LIVE can be prepublication, so deletion requires terminal RETIRED. Inserting
// or updating LIVE is safe only for the immutable identity in registry
// authority. A missing marker is guarded as null: current Product writers
// reserve a non-null marker before changing authority or publishing a row.
func repairProductRepository(ctx context.Context, action RepairAction, ops productRepositoryRepairOps) (bool, error) {
	row := action.After
	if action.Type == RepairDelete {
		row = action.Before
	}
	if (action.Type != RepairInsert && action.Type != RepairUpdate && action.Type != RepairDelete) ||
		action.Kind != "Product" || row == nil ||
		row.Table != repositoryResourcesTable || row.Kind != "Product" || row.UID != action.UID ||
		row.Shard != categoryProductShard(row.UID) || ops.read == nil || ops.authority == nil || ops.apply == nil {
		return false, datastore.ErrRepairRequired
	}
	if action.Type == RepairUpdate && (action.Before == nil || action.Before.Key() != row.Key()) {
		return false, datastore.ErrRepairRequired
	}
	marker, err := ops.read(ctx, *row)
	if err != nil {
		return false, err
	}
	if marker != nil {
		fence, err := decodeProductRepositoryFence(*marker)
		if err != nil {
			return false, err
		}
		if (action.Type == RepairDelete && fence.State != productRepositoryRetired) ||
			(action.Type != RepairDelete && fence.State != productRepositoryLive) {
			return false, datastore.ErrProjectionNotReady
		}
	}
	current, err := ops.authority(ctx, row.UID)
	if err != nil {
		return false, err
	}
	if action.Type == RepairDelete {
		if !repairDeleteResourceMatches(action, current) ||
			(current != nil && current.RepositoryID == row.RepositoryID) {
			return false, datastore.ErrConflict
		}
	} else {
		if current == nil || action.RequireAbsentResource || action.ExpectedResourceVersion == "" ||
			current.ResourceVersion != action.ExpectedResourceVersion || current.UID != row.UID ||
			current.RepositoryID != row.RepositoryID || current.Namespace != row.Namespace ||
			current.Name != row.Name || !scyllaTimestampEqual(current.CreationTimestamp, row.CreationTimestamp) {
			return false, datastore.ErrConflict
		}
	}
	return ops.apply(ctx, action, marker)
}

func (s *scyllaProjectionRepairStore) repairProductRepository(ctx context.Context, action RepairAction) (bool, error) {
	if action.RequireRetiredTargetUID {
		if _, err := s.LookupResource(ctx, action); err != nil {
			return false, err
		}
	}
	ops := productRepositoryRepairOps{
		read: func(ctx context.Context, row ProjectionRecord) (*string, error) {
			repo, err := gocql.ParseUUID(row.RepositoryID)
			if err != nil || repo == (gocql.UUID{}) || repo.String() != row.RepositoryID {
				return nil, datastore.ErrRepairRequired
			}
			uid, err := gocql.ParseUUID(row.UID)
			if err != nil || uid == (gocql.UUID{}) || uid.String() != row.UID {
				return nil, datastore.ErrRepairRequired
			}
			var marker *string
			err = s.session.Session.Query("SELECT product_membership_fence FROM "+repositoryResourcesTable+
				" WHERE repository_id=? AND shard=? AND kind='' AND uid=?", repo, row.Shard, uid).
				WithContext(ctx).Consistency(gocql.Serial).Scan(&marker)
			if errors.Is(err, gocql.ErrNotFound) {
				return nil, nil
			}
			return marker, err
		},
		authority: s.lookupProductRepositoryAuthority,
		apply: func(ctx context.Context, action RepairAction, marker *string) (bool, error) {
			row := action.After
			if action.Type == RepairDelete {
				row = action.Before
			}
			repo, uid := mustRepairUUID(row.RepositoryID), mustRepairUUID(row.UID)
			guard := "UPDATE " + repositoryResourcesTable +
				" SET product_membership_fence=? WHERE repository_id=? AND shard=? AND kind='' AND uid=? IF product_membership_fence=?"
			var markerValue any
			if marker != nil {
				markerValue = *marker
			}
			args := []any{markerValue, repo, row.Shard, uid, markerValue}
			var statement string
			switch action.Type {
			case RepairInsert:
				statement = "INSERT INTO " + repositoryResourcesTable +
					" (repository_id,shard,kind,uid,namespace,name,creation_timestamp) VALUES (?,?,'Product',?,?,?,?) IF NOT EXISTS"
				args = append(args, repo, row.Shard, uid, row.Namespace, row.Name, row.CreationTimestamp)
			case RepairUpdate:
				statement = "UPDATE " + repositoryResourcesTable +
					" SET namespace=?,name=?,creation_timestamp=? WHERE repository_id=? AND shard=? AND kind='Product' AND uid=? IF namespace=? AND name=? AND creation_timestamp=?"
				before := action.Before
				args = append(args, row.Namespace, row.Name, row.CreationTimestamp, repo, row.Shard, uid,
					before.Namespace, before.Name, before.CreationTimestamp)
			case RepairDelete:
				statement = "DELETE FROM " + repositoryResourcesTable +
					" WHERE repository_id=? AND shard=? AND kind='Product' AND uid=? IF namespace=? AND name=? AND creation_timestamp=?"
				args = append(args, repo, row.Shard, uid, row.Namespace, row.Name, row.CreationTimestamp)
			}
			applied, err := s.session.Query("BEGIN BATCH "+guard+"; "+statement+"; APPLY BATCH", nil).
				WithContext(ctx).Bind(args...).ExecCASRelease()
			if err != nil {
				return false, fmt.Errorf("repair Product repository projection: %w", err)
			}
			return applied, nil
		},
	}
	return repairProductRepository(ctx, action, ops)
}
