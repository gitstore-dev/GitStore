// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func ExportApplyCategoryAncestorRepairInsert(ctx context.Context, store datastore.Datastore, action RepairAction, afterGuard func() error) (bool, error) {
	native, ok := store.(*scyllaDatastore)
	if !ok {
		return false, errors.New("category ancestor repair test requires a Scylla datastore")
	}
	repair := &scyllaProjectionRepairStore{session: native.session}
	resource, err := repair.LookupResource(ctx, action)
	if err != nil {
		return false, err
	}
	if resource == nil || resource.ResourceVersion != action.ExpectedResourceVersion {
		return false, errors.New("category ancestor repair test guard failed")
	}
	if err := afterGuard(); err != nil {
		return false, err
	}
	return repair.ApplyAction(ctx, action)
}

func ExportFenceCategoryAncestorRows(ctx context.Context, store datastore.Datastore, category *datastore.CategoryTaxonomy, rows []datastore.CategoryAncestorRow) error {
	native, ok := store.(*scyllaDatastore)
	if !ok {
		return errors.New("category ancestor repair test requires a Scylla datastore")
	}
	return native.fenceCategoryAncestorRows(ctx, category, rows)
}

func ExportUpsertCategoryAncestorRow(ctx context.Context, store datastore.Datastore, category *datastore.CategoryTaxonomy, row datastore.CategoryAncestorRow) error {
	native, ok := store.(*scyllaDatastore)
	if !ok {
		return errors.New("category ancestor repair test requires a Scylla datastore")
	}
	uid, err := gocql.ParseUUID(category.UID)
	if err != nil {
		return err
	}
	return native.upsertCategoryAncestorRow(ctx, category.Namespace, row.Ancestor, row.Depth, category.Name, uid, category.ResourceVersion)
}
