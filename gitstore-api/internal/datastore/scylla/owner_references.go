// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const ownerReferenceDependentsTable = "owner_reference_dependents"

type ownerReferenceDependentRow struct {
	Namespace          string `db:"namespace"`
	RepositoryID       string `db:"repository_id"`
	OwnerUID           string `db:"owner_uid"`
	BlockOwnerDeletion bool   `db:"block_owner_deletion"`
	DependentKind      string `db:"dependent_kind"`
	DependentUID       string `db:"dependent_uid"`
	Name               string `db:"name"`
	ResourceVersion    string `db:"resource_version"`
}

func decodeOwnerReferences(raw json.RawMessage) ([]catalog.OwnerReference, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var references []catalog.OwnerReference
	if err := json.Unmarshal(raw, &references); err != nil {
		return nil, fmt.Errorf("scylla: decode owner references: %w", err)
	}
	return references, nil
}

func (s *scyllaDatastore) syncOwnerReferenceDependents(
	ctx context.Context,
	namespace, repositoryID, dependentKind, dependentUID, name, resourceVersion string,
	previous, current json.RawMessage,
) error {
	if dependentKind == "Product" {
		row := ownerReferenceDependentRow{Namespace: namespace, RepositoryID: repositoryID, DependentKind: dependentKind,
			DependentUID: dependentUID, Name: name, ResourceVersion: resourceVersion}
		intent, err := s.productDependentIntent(ctx, row)
		if err != nil {
			return err
		}
		if _, captured := ctx.Value(productMutationFenceKey{}).(productMutationIntent); !captured {
			payload, err := decodeProductIntentPayload(intent)
			if err != nil {
				return err
			}
			var oldRefs, newRefs json.RawMessage
			if payload.Previous != nil {
				oldRefs = fromProductRow(payload.Previous).OwnerReferences
			}
			if payload.Next != nil {
				newRefs = fromProductRow(payload.Next).OwnerReferences
			}
			if !ownerReferencePayloadEqual(previous, oldRefs) || !ownerReferencePayloadEqual(current, newRefs) {
				return datastore.ErrConflict
			}
		}
		ctx = productIntentContext(ctx, intent)
	}
	previousRefs, err := decodeOwnerReferences(previous)
	if err != nil {
		return err
	}
	currentRefs, err := decodeOwnerReferences(current)
	if err != nil {
		return err
	}
	previousRepositoryID := repositoryID
	if intent, captured := ctx.Value(productMutationFenceKey{}).(productMutationIntent); captured && dependentKind == "Product" {
		payload, err := decodeProductIntentPayload(intent)
		if err != nil {
			return err
		}
		if payload.Previous != nil {
			previousRepositoryID = payload.Previous.RepositoryIDString()
		}
	}
	if dependentKind == "Product" {
		oldRows := productOwnerReferenceRows(namespace, previousRepositoryID, dependentUID, name, resourceVersion, previousRefs)
		newRows := productOwnerReferenceRows(namespace, repositoryID, dependentUID, name, resourceVersion, currentRefs)
		return syncProductOwnerReferenceRows(oldRows, newRows,
			func(row ownerReferenceDependentRow) error {
				return s.deleteOwnerReferenceDependent(ctx, row.Namespace, row.RepositoryID, row.OwnerUID,
					row.BlockOwnerDeletion, row.DependentKind, row.DependentUID)
			},
			func(row ownerReferenceDependentRow) error {
				return s.upsertOwnerReferenceDependent(ctx, row)
			})
	}
	for _, ref := range previousRefs {
		if ref.UID == "" {
			continue
		}
		ownerRepositoryID := ref.RepositoryID
		if ownerRepositoryID == "" {
			ownerRepositoryID = previousRepositoryID
		}
		if err := s.deleteOwnerReferenceDependent(ctx, namespace, ownerRepositoryID, ref.UID, ref.BlockOwnerDeletion, dependentKind, dependentUID); err != nil {
			return err
		}
	}
	for _, ref := range currentRefs {
		if ref.UID == "" {
			continue
		}
		ownerRepositoryID := ref.RepositoryID
		if ownerRepositoryID == "" {
			ownerRepositoryID = repositoryID
		}
		if err := s.upsertOwnerReferenceDependent(ctx, ownerReferenceDependentRow{
			Namespace: namespace, RepositoryID: ownerRepositoryID, OwnerUID: ref.UID,
			BlockOwnerDeletion: ref.BlockOwnerDeletion, DependentKind: dependentKind,
			DependentUID: dependentUID, Name: name, ResourceVersion: resourceVersion,
		}); err != nil {
			return err
		}
	}
	return nil
}

type productOwnerReferenceKey struct {
	namespace, repository, owner, dependent string
	blocking                                bool
}

func productOwnerReferenceRowKey(row ownerReferenceDependentRow) productOwnerReferenceKey {
	return productOwnerReferenceKey{row.Namespace, row.RepositoryID, row.OwnerUID, row.DependentUID, row.BlockOwnerDeletion}
}

func productOwnerReferenceRows(namespace, repository, uid, name, version string, refs []catalog.OwnerReference) []ownerReferenceDependentRow {
	var rows []ownerReferenceDependentRow
	seen := make(map[productOwnerReferenceKey]bool)
	for _, ref := range refs {
		if ref.UID == "" {
			continue
		}
		ownerRepository := ref.RepositoryID
		if ownerRepository == "" {
			ownerRepository = repository
		}
		row := ownerReferenceDependentRow{
			Namespace: namespace, RepositoryID: ownerRepository, OwnerUID: ref.UID,
			BlockOwnerDeletion: ref.BlockOwnerDeletion, DependentKind: "Product",
			DependentUID: uid, Name: name, ResourceVersion: version,
		}
		key := productOwnerReferenceRowKey(row)
		if !seen[key] {
			seen[key] = true
			rows = append(rows, row)
		}
	}
	return rows
}

func syncProductOwnerReferenceRows(
	previous, current []ownerReferenceDependentRow,
	remove, upsert func(ownerReferenceDependentRow) error,
) error {
	retained := make(map[productOwnerReferenceKey]bool, len(current))
	for _, row := range current {
		retained[productOwnerReferenceRowKey(row)] = true
	}
	for _, row := range previous {
		if !retained[productOwnerReferenceRowKey(row)] {
			if err := remove(row); err != nil {
				return err
			}
		}
	}
	for _, row := range current {
		if err := upsert(row); err != nil {
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) upsertOwnerReferenceDependent(ctx context.Context, row ownerReferenceDependentRow) error {
	const stmt = `INSERT INTO owner_reference_dependents
		(namespace, repository_id, owner_uid, block_owner_deletion, dependent_kind, dependent_uid, name, resource_version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	if err := s.writeLegacyOwnerReferenceDependent(ctx, row, stmt, []any{
		row.Namespace, row.RepositoryID, row.OwnerUID, row.BlockOwnerDeletion,
		row.DependentKind, row.DependentUID, row.Name, row.ResourceVersion,
	}); err != nil {
		return fmt.Errorf("scylla: upsert owner reference dependent: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) deleteOwnerReferenceDependent(
	ctx context.Context,
	namespace, repositoryID, ownerUID string,
	blockOwnerDeletion bool,
	dependentKind, dependentUID string,
) error {
	const stmt = `DELETE FROM owner_reference_dependents
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=?
		AND dependent_kind=? AND dependent_uid=?`
	row := ownerReferenceDependentRow{
		Namespace: namespace, RepositoryID: repositoryID, OwnerUID: ownerUID,
		BlockOwnerDeletion: blockOwnerDeletion, DependentKind: dependentKind, DependentUID: dependentUID,
	}
	if err := s.writeLegacyOwnerReferenceDependent(ctx, row, stmt, []any{
		namespace, repositoryID, ownerUID, blockOwnerDeletion, dependentKind, dependentUID,
	}); err != nil {
		return fmt.Errorf("scylla: delete owner reference dependent: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) writeLegacyOwnerReferenceDependent(ctx context.Context, row ownerReferenceDependentRow, statement string, args []any) error {
	if row.DependentKind == "Product" {
		return s.writeProductOwnerReferenceDependent(ctx, row, statement, args)
	}
	if row.DependentKind != "ProductVariant" {
		return s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecRelease()
	}
	guard := `UPDATE owner_reference_dependents SET translation_coordination_version=null
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=?
		AND dependent_kind='' AND dependent_uid=?
		IF translation_coordination_version=null AND translation_projection_retired=null`
	values := []any{row.Namespace, row.RepositoryID, row.OwnerUID, row.BlockOwnerDeletion, "ProductVariant:" + row.DependentUID}
	values = append(values, args...)
	applied, err := s.session.Query("BEGIN BATCH "+guard+"; "+statement+"; APPLY BATCH", nil).
		WithContext(ctx).Bind(values...).ExecCASRelease()
	if err == nil && !applied {
		return datastore.ErrConflict
	}
	return err
}

func (s *scyllaDatastore) HasBlockingOwnerDependents(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID string) (bool, error) {
	const stmt = `SELECT dependent_uid FROM owner_reference_dependents
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? AND dependent_kind > '' LIMIT 1`
	var row struct {
		DependentUID string `db:"dependent_uid"`
	}
	if err := s.session.Query(stmt, nil).WithContext(ctx).Bind(
		scope.Namespace, scope.RepositoryID, ownerUID, true,
	).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("scylla: check blocking owner dependents: %w", err)
	}
	return true, nil
}

func (s *scyllaDatastore) ListBlockingOwnerDependents(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID, after string, limit int) (datastore.OwnerDependentPage, error) {
	if limit <= 0 {
		limit = datastore.DefaultPageSize
	}
	if limit > datastore.MaxOwnerDependentPageSize {
		limit = datastore.MaxOwnerDependentPageSize
	}
	var rows []ownerReferenceDependentRow
	for _, kind := range []string{"CategoryTaxonomy", "Collection", "File", "Product", "ProductVariant", "Translation"} {
		stmt := `SELECT dependent_uid, dependent_kind, name, resource_version
			FROM owner_reference_dependents
			WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=?
			AND dependent_kind=?`
		args := []any{scope.Namespace, scope.RepositoryID, ownerUID, true, kind}
		if after != "" {
			stmt += " AND dependent_uid > ?"
			args = append(args, after)
		}
		stmt += " LIMIT ?"
		args = append(args, limit+1)
		var kindRows []ownerReferenceDependentRow
		if err := s.session.Query(stmt, nil).WithContext(ctx).Bind(args...).SelectRelease(&kindRows); err != nil {
			return datastore.OwnerDependentPage{}, fmt.Errorf("scylla: list blocking owner dependents: %w", err)
		}
		rows = append(rows, kindRows...)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].DependentUID == rows[j].DependentUID {
			return rows[i].DependentKind < rows[j].DependentKind
		}
		return rows[i].DependentUID < rows[j].DependentUID
	})
	page := datastore.OwnerDependentPage{Items: make([]datastore.OwnerDependent, 0, len(rows))}
	if len(rows) > limit {
		page.NextCursor = rows[limit-1].DependentUID
		rows = rows[:limit]
	}
	for _, row := range rows {
		page.Items = append(page.Items, datastore.OwnerDependent{DependentUID: row.DependentUID, DependentKind: row.DependentKind, Name: row.Name, ResourceVersion: row.ResourceVersion})
	}
	return page, nil
}

func (s *scyllaDatastore) ListNonBlockingProductOwnerDependents(
	ctx context.Context,
	scope datastore.OwnerReferenceScope,
	ownerUID, after string,
	limit int,
) (datastore.OwnerDependentPage, error) {
	if limit <= 0 {
		limit = datastore.DefaultPageSize
	}
	if limit > datastore.MaxOwnerDependentPageSize {
		limit = datastore.MaxOwnerDependentPageSize
	}
	const base = `SELECT dependent_uid, dependent_kind, name, resource_version
		FROM owner_reference_dependents
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=?
		AND dependent_kind=?`
	args := []any{scope.Namespace, scope.RepositoryID, ownerUID, false, "Product"}
	stmt := base
	if after != "" {
		stmt += " AND dependent_uid > ?"
		args = append(args, after)
	}
	stmt += " LIMIT ?"
	args = append(args, limit+1)
	var rows []ownerReferenceDependentRow
	if err := s.session.Query(stmt, nil).WithContext(ctx).Bind(args...).SelectRelease(&rows); err != nil {
		return datastore.OwnerDependentPage{}, fmt.Errorf("scylla: list non-blocking Product owner dependents: %w", err)
	}
	page := datastore.OwnerDependentPage{Items: make([]datastore.OwnerDependent, 0, len(rows))}
	for _, row := range rows {
		page.Items = append(page.Items, datastore.OwnerDependent{
			DependentUID: row.DependentUID, DependentKind: row.DependentKind,
			Name: row.Name, ResourceVersion: row.ResourceVersion,
		})
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = page.Items[len(page.Items)-1].DependentUID
	}
	return page, nil
}

func (s *scyllaDatastore) MarkCategoryTaxonomyDeletion(
	ctx context.Context,
	namespace, name, expectedResourceVersion string,
	at time.Time,
) (*datastore.CategoryTaxonomy, error) {
	category, err := s.GetCategoryTaxonomyByName(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	if category.DeletionTimestamp != nil {
		return category, nil
	}
	if category.ResourceVersion != expectedResourceVersion {
		return nil, datastore.ErrConflict
	}
	category.DeletionTimestamp = &at
	if !containsFinalizer(category.Finalizers, datastore.CategoryTaxonomyForegroundDeletionFinalizer) {
		category.Finalizers = append(category.Finalizers, datastore.CategoryTaxonomyForegroundDeletionFinalizer)
	}
	if err := datastore.MarkCategoryTaxonomyTerminating(category, at); err != nil {
		return nil, err
	}
	category.UpdateTimestamp = at
	category.UpdateActor = "deletion"
	datastore.AdvanceCategoryTaxonomySystemVersion(category)
	if err := s.updateCategoryTaxonomyAuthoritative(ctx, toCategoryTaxonomyRow(category), expectedResourceVersion); err != nil {
		return nil, fmt.Errorf("scylla: mark category taxonomy deletion: %w", err)
	}
	return category, nil
}

func (s *scyllaDatastore) CompleteCategoryTaxonomyDeletion(
	ctx context.Context,
	namespace, name, expectedResourceVersion, expectedUID string,
) (*datastore.CategoryTaxonomy, error) {
	category, err := s.GetCategoryTaxonomyByName(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	if expectedUID == "" || category.UID != expectedUID || category.ResourceVersion != expectedResourceVersion {
		return nil, datastore.ErrConflict
	}
	if category.DeletionTimestamp == nil || !containsFinalizer(category.Finalizers, datastore.CategoryTaxonomyForegroundDeletionFinalizer) {
		return nil, fmt.Errorf("%w: category taxonomy is not terminating", datastore.ErrInvalidArgument)
	}
	// deleteCategoryTaxonomyWithResourceVersion executes reverse projections
	// before the authoritative CAS and compensates them on a pre-commit
	// failure, so retrying converges a partially failed projection.
	if err := s.deleteCategoryTaxonomyWithResourceVersion(ctx, category, expectedResourceVersion); err != nil {
		return nil, err
	}
	return category, nil
}

// MarkProductTerminating performs the Product foreground-deletion transition
// with an authoritative-row resourceVersion compare-and-swap.
func (s *scyllaDatastore) MarkProductTerminating(
	ctx context.Context,
	uid, expectedResourceVersion, finalizer string,
	at time.Time,
) (*datastore.Product, error) {
	product, err := s.GetProduct(ctx, uid)
	if err != nil {
		return nil, err
	}
	if product.ResourceVersion != expectedResourceVersion {
		return nil, datastore.ErrConflict
	}
	if product.DeletionTimestamp != nil {
		return product, nil
	}
	when := at.UTC()
	product.DeletionTimestamp = &when
	if finalizer != "" && !containsFinalizer(product.Finalizers, finalizer) {
		product.Finalizers = append(product.Finalizers, finalizer)
	}
	product.UpdateTimestamp = when
	product.UpdateActor = "deletion"
	datastore.AdvanceProductSystemVersion(product)
	if err := s.UpdateProduct(ctx, product, expectedResourceVersion); err != nil {
		return nil, err
	}
	return product, nil
}

// CompleteProductDeletion removes an already-terminating Product using the
// same expected-version conditional delete as other Product lifecycle writes.
func (s *scyllaDatastore) CompleteProductDeletion(ctx context.Context, uid, expectedResourceVersion string) error {
	product, err := s.GetProduct(ctx, uid)
	if err != nil {
		return err
	}
	if product.ResourceVersion != expectedResourceVersion {
		return datastore.ErrConflict
	}
	if product.DeletionTimestamp == nil {
		return fmt.Errorf("%w: product is not terminating", datastore.ErrInvalidArgument)
	}
	// Final removal always rechecks blocking dependents against the durable
	// reverse index, regardless of what the caller verified earlier.
	blocked, err := s.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{Namespace: product.Namespace, RepositoryID: product.RepositoryID}, product.UID)
	if err != nil {
		return err
	}
	if blocked {
		return fmt.Errorf("%w: product has blocking dependents", datastore.ErrConflict)
	}
	return s.DeleteProductWithResourceVersion(ctx, uid, expectedResourceVersion)
}

func containsFinalizer(finalizers []string, finalizer string) bool {
	for _, current := range finalizers {
		if current == finalizer {
			return true
		}
	}
	return false
}
