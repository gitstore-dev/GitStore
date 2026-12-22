// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func productListingProjection(resource AuthoritativeResource) ProjectionRecord {
	return ProjectionRecord{
		Table: productsByNamespaceShard, UID: resource.UID, Namespace: resource.Namespace,
		Name: resource.Name, CreationTimestamp: resource.CreationTimestamp,
		Shard: productNamespaceShard(resource.UID),
	}
}

func validProductListingAuthority(resource AuthoritativeResource) bool {
	uid, err := gocql.ParseUUID(resource.UID)
	return err == nil && uid != (gocql.UUID{}) && uid.String() == resource.UID && resource.Kind == "Product" &&
		resource.Namespace != "" && resource.Name != "" && resource.ResourceVersion != "" &&
		!resource.CreationTimestamp.IsZero()
}

// productListingRepairOps is the integration seam for a recoverable repair.
// proveUniqueAuthority must use non-rebuildable UID reservation authority.
// shardHasUID must positively establish absence without a partition scan.
// All callbacks except fence execute while the namespace writer fence is held.
type productListingRepairOps struct {
	fence                func(context.Context, string, string, func() error) error
	lookup               func(context.Context, RepairAction) (*AuthoritativeResource, error)
	binding              func(context.Context, AuthoritativeResource) (string, error)
	proveUniqueAuthority func(context.Context, AuthoritativeResource, string) error
	shardHasUID          func(context.Context, string, int8, string) (bool, error)
	insert               func(context.Context, ProjectionRecord) (bool, error)
}

func repairMissingProductListing(ctx context.Context, expected AuthoritativeResource, namespaceUID string, ops productListingRepairOps) (bool, error) {
	uid, err := gocql.ParseUUID(namespaceUID)
	if !validProductListingAuthority(expected) || err != nil || uid == (gocql.UUID{}) || uid.String() != namespaceUID {
		return false, datastore.ErrRepairRequired
	}
	if ops.fence == nil || ops.lookup == nil || ops.binding == nil || ops.proveUniqueAuthority == nil || ops.shardHasUID == nil || ops.insert == nil {
		return false, datastore.ErrRepairRequired
	}
	row := productListingProjection(expected)
	action := insertAction(expected, row)
	var applied bool
	err = ops.fence(ctx, expected.Namespace, namespaceUID, func() error {
		current, err := ops.lookup(ctx, action)
		if err != nil {
			return fmt.Errorf("%w: Product authority lookup failed: %v", datastore.ErrConflict, err)
		}
		if current == nil || !validProductListingAuthority(*current) ||
			current.UID != expected.UID || current.Namespace != expected.Namespace ||
			current.Name != expected.Name || current.ResourceVersion != expected.ResourceVersion ||
			!current.CreationTimestamp.Equal(expected.CreationTimestamp) {
			return datastore.ErrConflict
		}
		bound, err := ops.binding(ctx, *current)
		if err != nil {
			return fmt.Errorf("%w: Product namespace binding is unproved: %v", datastore.ErrConflict, err)
		}
		if bound != namespaceUID {
			return datastore.ErrConflict
		}
		if err := ops.proveUniqueAuthority(ctx, *current, namespaceUID); err != nil {
			return fmt.Errorf("%w: Product authority uniqueness is unproved: %v", datastore.ErrConflict, err)
		}
		for shard := int8(0); shard < productNamespaceShardCount; shard++ {
			exists, err := ops.shardHasUID(ctx, current.Namespace, shard, current.UID)
			if err != nil {
				return fmt.Errorf("%w: Product listing absence is unproved: %v", datastore.ErrConflict, err)
			}
			if exists {
				return datastore.ErrConflict
			}
		}
		applied, err = ops.insert(ctx, row)
		if err != nil {
			return fmt.Errorf("%w: Product listing insert outcome is uncertain: %v", datastore.ErrRepairRequired, err)
		}
		return nil
	})
	return applied, err
}

func (s *scyllaProjectionRepairStore) RepairMissingProductListing(ctx context.Context, resource AuthoritativeResource) (bool, error) {
	// New Products bind the Namespace UID; unbound legacy rows remain unsafe.
	// No global UID uniqueness reservation or positively consistent bounded
	// shard-absence proof exists, and the static-gate conditional batch is not
	// qualified. Do not reserve a fence or mutate a static-only listing row.
	return false, datastore.ErrRepairRequired
}
