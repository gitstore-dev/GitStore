// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productListingProjectionPageSize = 16
const productListingProjectionMaxCursor = 32 << 10
const productListingProjectionRowTimeout = 150 * time.Millisecond
const productListingProjectionRecoveryTimeout = 250 * time.Millisecond
const productListingProjectionRetryPageSize = 4

type productListingProgress struct {
	version string
	page    []byte
}

type productListingSweepStore interface {
	loadProductListingProgress(context.Context) (productListingProgress, bool, error)
	readProductListingPage(context.Context, []byte) ([]AuthoritativeResource, []byte, error)
	repairProductListing(context.Context, AuthoritativeResource) (bool, error)
	deferProductListing(context.Context, AuthoritativeResource) error
	revisitProductListings(context.Context) error
	recoverProductListings(context.Context) error
	advanceProductListingProgress(context.Context, productListingProgress, []byte) (bool, error)
}

func (s *scyllaDatastore) ProductProjectionMaintenanceStore() datastore.ProductProjectionMaintenanceStore {
	// New Product authority binds the Namespace UID; legacy rows may not.
	// Global UID uniqueness and bounded, positively consistent shard absence
	// are not proved, and the static-gate conditional batch is unqualified.
	// Durable operation scaffolding is not production convergence.
	return nil
}

func (s *scyllaDatastore) MaintainProductListingProjection(ctx context.Context) (bool, error) {
	return false, datastore.ErrRepairRequired
}

// Conflicts are reported, and absent authority or namespaces are skipped, without
// preventing other resources from being scanned. Failed candidates are durable
// before cursor advancement; completing a sweep is not certification.
func maintainProductListingPage(ctx context.Context, store productListingSweepStore) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	conflicts := errors.Join(store.recoverProductListings(ctx), store.revisitProductListings(ctx))
	progress, exists, err := store.loadProductListingProgress(ctx)
	if err != nil || !exists {
		return false, errors.Join(conflicts, err)
	}
	id, err := uuid.Parse(progress.version)
	if err != nil || id.String() != progress.version || len(progress.page) > productListingProjectionMaxCursor {
		return false, datastore.ErrRepairRequired
	}
	rows, next, err := store.readProductListingPage(ctx, progress.page)
	if err != nil {
		return false, err
	}
	if len(rows) > productListingProjectionPageSize || len(next) > productListingProjectionMaxCursor {
		return false, datastore.ErrRepairRequired
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return false, errors.Join(conflicts, err)
		}
		turn, cancel := context.WithTimeout(ctx, productListingProjectionRowTimeout)
		_, err := store.repairProductListing(turn, row)
		cancel()
		if err == nil {
			continue
		}
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		err = fmt.Errorf("repair Product listing %s/%s: %w", row.Namespace, row.UID, err)
		// Use the job context, not the expired row context, to persist the retry.
		if deferredErr := store.deferProductListing(ctx, row); deferredErr != nil {
			return false, errors.Join(conflicts, err, deferredErr)
		}
		conflicts = errors.Join(conflicts, err)
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Join(conflicts, err)
	}
	applied, err := store.advanceProductListingProgress(ctx, progress, next)
	if err != nil {
		return false, errors.Join(conflicts, err)
	}
	return applied && len(next) == 0, conflicts
}

func (s *scyllaProductListingSweep) deferProductListing(ctx context.Context, row AuthoritativeResource) error {
	_, err := s.store.session.Session.Query(
		"INSERT INTO product_listing_deferred_by_job (job,namespace,creation_timestamp,uid,name,resource_version)"+
			" VALUES ('retry',?,?,?,?,?) IF NOT EXISTS",
		row.Namespace, row.CreationTimestamp, mustRepairUUID(row.UID), row.Name, row.ResourceVersion,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).MapScanCAS(map[string]any{})
	return err
}

func (s *scyllaProductListingSweep) loadRetryProgress(ctx context.Context, job string) (productListingProgress, error) {
	var p productListingProgress
	err := s.store.session.Session.Query("SELECT version,paging_state FROM product_listing_projection_states_by_id WHERE id=?", job).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&p.version, &p.page)
	if errors.Is(err, gocql.ErrNotFound) {
		_, err = s.store.session.Session.Query(
			"INSERT INTO product_listing_projection_states_by_id (id,version) VALUES (?,?) IF NOT EXISTS", job, uuid.NewString(),
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err == nil {
			return s.loadRetryProgress(ctx, job)
		}
	}
	id, parseErr := uuid.Parse(p.version)
	if err == nil && (parseErr != nil || id.String() != p.version || len(p.page) > productListingProjectionMaxCursor) {
		err = datastore.ErrRepairRequired
	}
	return p, err
}

func (s *scyllaProductListingSweep) advanceRetryProgress(ctx context.Context, job string, p productListingProgress, next []byte) error {
	if len(next) > productListingProjectionMaxCursor {
		return datastore.ErrRepairRequired
	}
	_, err := s.store.session.Session.Query(
		"UPDATE product_listing_projection_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?",
		uuid.NewString(), next, job, p.version,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	return err
}

func scanProductListingRetryPage[T any](next func() (T, bool), pageSize int) []T {
	rows := make([]T, 0, pageSize)
	for len(rows) < pageSize {
		row, ok := next()
		if !ok {
			break
		}
		rows = append(rows, row)
	}
	return rows
}

// Callers must set Query.PageState (even to nil), which disables gocql
// auto-paging: the Iter then holds exactly one server page, Scan stops at its
// end instead of fetching another, and PageState resumes after that whole page.
// Scan without lookahead and fail closed unless every row the server returned
// was consumed; otherwise saving PageState would skip the unconsumed rows.
func readProductListingServerPage[T any](
	scan func() (T, bool),
	numRows func() int,
	pageState func() []byte,
	close func() error,
	pageSize int,
) ([]T, []byte, error) {
	rows := scanProductListingRetryPage(scan, pageSize)
	next := append([]byte(nil), pageState()...)
	served := numRows()
	if err := close(); err != nil {
		return nil, nil, err
	}
	if served != len(rows) {
		return nil, nil, fmt.Errorf("%w: product listing page consumed %d of %d server rows",
			datastore.ErrRepairRequired, len(rows), served)
	}
	return rows, next, nil
}

func (s *scyllaProductListingSweep) revisitProductListings(ctx context.Context) error {
	p, err := s.loadRetryProgress(ctx, "deferred")
	if err != nil {
		return err
	}
	iter := s.store.session.Session.Query("SELECT namespace,creation_timestamp,uid,name,resource_version" +
		" FROM product_listing_deferred_by_job WHERE job='retry'").
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(productListingProjectionRetryPageSize).
		PageState(p.page).Prefetch(0).Iter()
	rows, next, err := readProductListingServerPage(func() (AuthoritativeResource, bool) {
		var row AuthoritativeResource
		var uid gocql.UUID
		if !iter.Scan(&row.Namespace, &row.CreationTimestamp, &uid, &row.Name, &row.ResourceVersion) {
			return AuthoritativeResource{}, false
		}
		row.Kind, row.UID = "Product", uid.String()
		return row, true
	}, iter.NumRows, iter.PageState, iter.Close, productListingProjectionRetryPageSize)
	if err != nil {
		return err
	}
	var failures error
	for _, row := range rows {
		turn, cancel := context.WithTimeout(ctx, productListingProjectionRowTimeout)
		// Reload authority rather than treating a stale deferred RV as proof.
		repair := scyllaProjectionRepairStore{session: s.store.session}
		current, rowErr := repair.LookupResource(turn, insertAction(row, productListingProjection(row)))
		if rowErr == nil && current != nil {
			_, rowErr = s.repairProductListing(turn, *current)
		}
		cancel()
		if rowErr != nil && !errors.Is(rowErr, datastore.ErrNotFound) {
			failures = errors.Join(failures, rowErr)
			continue
		}
		_, rowErr = s.store.session.Session.Query("DELETE FROM product_listing_deferred_by_job"+
			" WHERE job='retry' AND namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?",
			row.Namespace, row.CreationTimestamp, mustRepairUUID(row.UID), row.ResourceVersion).
			WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if rowErr != nil {
			// Keep paging: the undeleted candidate is still durable.
			failures = errors.Join(failures, rowErr)
		}
	}
	return errors.Join(failures, s.advanceRetryProgress(ctx, "deferred", p, next))
}

func (s *scyllaProductListingSweep) recoverProductListings(ctx context.Context) error {
	p, err := s.loadRetryProgress(ctx, "operations")
	if err != nil {
		return err
	}
	iter := s.store.session.Session.Query("SELECT operation FROM " + productListingOperationsTable + " WHERE job='repair'").
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(productListingProjectionRetryPageSize).
		PageState(p.page).Prefetch(0).Iter()
	ids, next, err := readProductListingServerPage(func() (string, bool) {
		var id gocql.UUID
		if !iter.Scan(&id) {
			return "", false
		}
		return id.String(), true
	}, iter.NumRows, iter.PageState, iter.Close, productListingProjectionRetryPageSize)
	if err != nil {
		return err
	}
	store := &scyllaProductListingOperationStore{repair: &scyllaProjectionRepairStore{session: s.store.session}}
	var failures error
	for _, id := range ids {
		turn, cancel := context.WithTimeout(ctx, productListingProjectionRecoveryTimeout)
		op, rowErr := store.readOperation(turn, id)
		if rowErr == nil {
			rowErr = recoverProductListingOperation(turn, op, store)
		}
		cancel()
		if !errors.Is(rowErr, gocql.ErrNotFound) {
			failures = errors.Join(failures, rowErr)
		}
	}
	return errors.Join(failures, s.advanceRetryProgress(ctx, "operations", p, next))
}

type scyllaProductListingSweep struct {
	store *scyllaDatastore
}

type productListingColumnPresence bool

func (p *productListingColumnPresence) UnmarshalCQL(_ gocql.TypeInfo, data []byte) error {
	*p = data != nil
	return nil
}

type productListingSweepRow struct {
	resource                  AuthoritativeResource
	uid                       gocql.UUID
	name                      *string
	version                   *string
	fence                     *string
	status                    *string
	repositoryID              *gocql.UUID
	translationRetired        *bool
	translationSourceIdentity *string
	otherPresent              bool
}

func (row productListingSweepRow) markerOnly() bool {
	if row.name != nil || row.version != nil || row.fence == nil || row.otherPresent ||
		row.status != nil || row.repositoryID != nil || row.translationRetired != nil || row.translationSourceIdentity != nil ||
		row.resource.Namespace == "" || row.uid == (gocql.UUID{}) || row.resource.CreationTimestamp.IsZero() {
		return false
	}
	fence, err := decodeProductNameFence(*row.fence)
	if err != nil || fence.PriorLive {
		return false
	}
	if fence.State == "VACANT" {
		return len(fence.Rejected) > 0
	}
	return (fence.State == productListingReserved || fence.State == productListingRetired) &&
		validProductNameUUID(strings.TrimPrefix(fence.Operation, productListingRejected))
}

func filterProductListingSweepPage(rows []productListingSweepRow) []AuthoritativeResource {
	result := make([]AuthoritativeResource, 0, len(rows))
	for _, row := range rows {
		if row.markerOnly() {
			continue
		}
		if row.name != nil {
			row.resource.Name = *row.name
		}
		if row.version != nil {
			row.resource.ResourceVersion = *row.version
		}
		result = append(result, row.resource)
	}
	return result
}

func scanProductListingSweepRow(iter *gocql.Iter) (productListingSweepRow, bool) {
	var row productListingSweepRow
	columns := iter.Columns()
	presence := make([]productListingColumnPresence, len(columns))
	dest := map[string]any{
		"namespace":                   &row.resource.Namespace,
		"creation_timestamp":          &row.resource.CreationTimestamp,
		"uid":                         &row.uid,
		"name":                        &row.name,
		"resource_version":            &row.version,
		"product_canonical_fence":     &row.fence,
		"status":                      &row.status,
		"repository_id":               &row.repositoryID,
		"translation_retired":         &row.translationRetired,
		"translation_source_identity": &row.translationSourceIdentity,
	}
	for i, column := range columns {
		if _, known := dest[column.Name]; !known {
			dest[column.Name] = &presence[i]
		}
	}
	if !iter.MapScan(dest) {
		return productListingSweepRow{}, false
	}
	for _, value := range presence {
		row.otherPresent = row.otherPresent || bool(value)
	}
	row.resource.Kind, row.resource.UID = "Product", row.uid.String()
	return row, true
}

func (s *scyllaProductListingSweep) loadProductListingProgress(ctx context.Context) (productListingProgress, bool, error) {
	var progress productListingProgress
	err := s.store.session.Session.Query(
		"SELECT version,paging_state FROM product_listing_projection_states_by_id WHERE id='sweep'",
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&progress.version, &progress.page)
	if errors.Is(err, gocql.ErrNotFound) {
		_, err = s.store.session.Session.Query(
			"INSERT INTO product_listing_projection_states_by_id (id,version) VALUES ('sweep',?) IF NOT EXISTS",
			uuid.NewString(),
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		return productListingProgress{}, false, err
	}
	return progress, err == nil, err
}

func (s *scyllaProductListingSweep) readProductListingPage(ctx context.Context, page []byte) ([]AuthoritativeResource, []byte, error) {
	iter := s.store.session.Session.Query(
		"SELECT * FROM products_by_key",
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(productListingProjectionPageSize).
		PageState(page).Prefetch(0).Iter()
	rows, next, err := readProductListingServerPage(func() (productListingSweepRow, bool) {
		return scanProductListingSweepRow(iter)
	}, iter.NumRows, iter.PageState, iter.Close, productListingProjectionPageSize)
	if err != nil {
		return nil, nil, err
	}
	return filterProductListingSweepPage(rows), next, nil
}

func (s *scyllaProductListingSweep) repairProductListing(ctx context.Context, row AuthoritativeResource) (bool, error) {
	if !validProductListingAuthority(row) || row.UID == (gocql.UUID{}).String() {
		return false, datastore.ErrRepairRequired
	}
	retired, err := readProductProjectionRetirement(ctx, s.store.session.Session, row.Namespace, row.CreationTimestamp, mustRepairUUID(row.UID))
	if err != nil {
		return false, err
	}
	if retired {
		return false, datastore.ErrNotFound
	}
	repair := scyllaProjectionRepairStore{session: s.store.session}
	return repair.RepairMissingProductListing(ctx, row)
}

func (s *scyllaProductListingSweep) advanceProductListingProgress(ctx context.Context, progress productListingProgress, next []byte) (bool, error) {
	return s.store.session.Session.Query(
		"UPDATE product_listing_projection_states_by_id SET version=?,paging_state=? WHERE id='sweep' IF version=?",
		uuid.NewString(), next, progress.version,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

var _ datastore.ProductProjectionMaintenanceCapable = (*scyllaDatastore)(nil)
