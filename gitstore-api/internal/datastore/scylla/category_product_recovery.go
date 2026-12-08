// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const (
	categoryProductRecoveryTable      = "category_product_index_recovery_by_id"
	categoryProductRecoveryGlobalID   = "global"
	categoryProductRecoveryPageLimit  = 64
	categoryProductRecoveryStateTries = 8
	categoryProductPhasePrepare       = "prepare"
	categoryProductPhaseNamespaces    = "namespaces"
	categoryProductPhaseForward       = "forward"
	categoryProductPhaseReverse       = "reverse"
	categoryProductPhaseReady         = "ready"
	categoryProductPhaseIdle          = "idle"
	categoryProductNamespaceProducts  = "products"
	categoryProductNamespaceComplete  = "complete"
)

type categoryProductRecoveryState struct {
	ID           string
	Namespace    string
	NamespaceUID gocql.UUID
	Epoch        string
	Revision     string
	Phase        string
	Page         []byte
	Ready        bool
}

func categoryProductEpochArg(epoch string) any {
	if epoch == "" {
		return nil
	}
	return epoch
}

func categoryProductEpochValue(epoch *string) string {
	if epoch == nil {
		return ""
	}
	return *epoch
}

type categoryProductRecoveryNamespaceRow struct {
	UID  gocql.UUID `db:"uid"`
	Name string     `db:"name"`
}

type categoryProductAuthorityCursor struct {
	Shard int    `json:"shard"`
	Page  []byte `json:"page,omitempty"`
}

type categoryProductRecoveryForwardRow struct {
	Namespace         string     `db:"namespace"`
	CategoryUID       string     `db:"category_uid"`
	Shard             int8       `db:"shard"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	ProductUID        gocql.UUID `db:"product_uid"`
	ResourceVersion   string     `db:"resource_version"`
	RecoveryEpoch     *string    `db:"recovery_epoch"`
}

type categoryProductRecoveryReverseRow struct {
	Namespace       string     `db:"namespace"`
	ProductUID      gocql.UUID `db:"product_uid"`
	CategoryUID     string     `db:"category_uid"`
	Shard           int8       `db:"shard"`
	ResourceVersion string     `db:"resource_version"`
	RecoveryEpoch   *string    `db:"recovery_epoch"`
}

func (s *scyllaDatastore) CategoryProductProjectionMaintenanceStore() datastore.CategoryProductProjectionMaintenanceStore {
	return s
}

func (s *scyllaDatastore) BeginCategoryProductRead(ctx context.Context, namespace string) (string, error) {
	namespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if err != nil {
		return "", err
	}
	state, found, err := s.loadCategoryProductNamespaceState(ctx, namespace)
	if err != nil {
		return "", err
	}
	global, globalFound, err := s.loadCategoryProductRecoveryState(ctx, categoryProductRecoveryGlobalID)
	if err != nil {
		return "", err
	}
	if !found || !globalFound || global.Phase != categoryProductPhaseIdle ||
		state.NamespaceUID != namespaceUID || state.Epoch != global.Epoch ||
		state.Phase != categoryProductNamespaceComplete || len(state.Page) != 0 || !state.Ready {
		return "", datastore.ErrProjectionNotReady
	}
	return state.Epoch, nil
}

func (s *scyllaDatastore) ValidateCategoryProductRead(ctx context.Context, namespace, epoch string) error {
	if epoch == "" {
		return datastore.ErrInvalidArgument
	}
	current, err := s.BeginCategoryProductRead(ctx, namespace)
	if err != nil {
		return err
	}
	if current != epoch {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) MaintainCategoryProductIndex(
	ctx context.Context,
	pageSize int,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	if pageSize < 1 || pageSize > categoryProductRecoveryPageLimit {
		return datastore.CategoryProductProjectionMaintenanceResult{}, datastore.ErrInvalidArgument
	}
	state, err := s.ensureCategoryProductGlobalState(ctx)
	if err != nil {
		return datastore.CategoryProductProjectionMaintenanceResult{}, err
	}
	switch state.Phase {
	case categoryProductPhasePrepare, categoryProductPhaseIdle:
		return s.startCategoryProductSweep(ctx, state)
	case categoryProductPhaseNamespaces:
		return s.maintainCategoryProductNamespacePage(ctx, state, pageSize)
	case categoryProductPhaseForward:
		return s.maintainCategoryProductForwardPage(ctx, state, pageSize)
	case categoryProductPhaseReverse:
		return s.maintainCategoryProductReversePage(ctx, state, pageSize)
	case categoryProductPhaseReady:
		return s.maintainCategoryProductReadyPage(ctx, state, pageSize)
	default:
		return datastore.CategoryProductProjectionMaintenanceResult{}, datastore.ErrRepairRequired
	}
}

func (s *scyllaDatastore) startCategoryProductSweep(
	ctx context.Context,
	state categoryProductRecoveryState,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	applied, err := s.session.Session.Query(
		"UPDATE "+categoryProductRecoveryTable+" SET epoch=?,revision=?,phase=?,paging_state=null,ready=false WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), uuid.NewString(), categoryProductPhaseNamespaces, state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return datastore.CategoryProductProjectionMaintenanceResult{}, err
	}
	if !applied {
		return datastore.CategoryProductProjectionMaintenanceResult{}, datastore.ErrConflict
	}
	if err := s.writeCategoryProductLegacyReady(ctx, false); err != nil {
		return datastore.CategoryProductProjectionMaintenanceResult{}, err
	}
	return datastore.CategoryProductProjectionMaintenanceResult{ProgressSaved: true}, nil
}

func categoryProductNamespaceStateID(namespace string) string {
	return "namespace:" + namespace
}

func (s *scyllaDatastore) loadCategoryProductRecoveryState(
	ctx context.Context,
	id string,
) (categoryProductRecoveryState, bool, error) {
	var state categoryProductRecoveryState
	var namespace *string
	var namespaceUID *gocql.UUID
	var ready *bool
	err := s.session.Session.Query(
		"SELECT namespace,namespace_uid,epoch,revision,phase,paging_state,ready FROM "+categoryProductRecoveryTable+" WHERE id=?",
		id,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(
		&namespace, &namespaceUID, &state.Epoch, &state.Revision, &state.Phase, &state.Page, &ready,
	)
	if errors.Is(err, gocql.ErrNotFound) {
		return categoryProductRecoveryState{}, false, nil
	}
	if err != nil {
		return categoryProductRecoveryState{}, false, err
	}
	state.ID = id
	if namespace != nil {
		state.Namespace = *namespace
	}
	if namespaceUID != nil {
		state.NamespaceUID = *namespaceUID
	}
	if ready != nil {
		state.Ready = *ready
	}
	if state.Epoch == "" || state.Revision == "" || state.Phase == "" {
		return categoryProductRecoveryState{}, false, datastore.ErrRepairRequired
	}
	return state, true, nil
}

func (s *scyllaDatastore) loadCategoryProductNamespaceState(
	ctx context.Context,
	namespace string,
) (categoryProductRecoveryState, bool, error) {
	state, found, err := s.loadCategoryProductRecoveryState(ctx, categoryProductNamespaceStateID(namespace))
	if err == nil && found && (state.Namespace != namespace ||
		(state.Phase != categoryProductNamespaceProducts && state.Phase != categoryProductNamespaceComplete)) {
		return categoryProductRecoveryState{}, false, datastore.ErrRepairRequired
	}
	return state, found, err
}

func (s *scyllaDatastore) ensureCategoryProductGlobalState(ctx context.Context) (categoryProductRecoveryState, error) {
	for range categoryProductRecoveryStateTries {
		state, found, err := s.loadCategoryProductRecoveryState(ctx, categoryProductRecoveryGlobalID)
		if err != nil {
			return categoryProductRecoveryState{}, err
		}
		if found {
			return state, nil
		}
		epoch, revision := uuid.NewString(), uuid.NewString()
		_, err = s.session.Session.Query(
			"INSERT INTO "+categoryProductRecoveryTable+" (id,epoch,revision,phase,paging_state,ready) VALUES (?,?,?,'prepare',null,false) IF NOT EXISTS",
			categoryProductRecoveryGlobalID, epoch, revision,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return categoryProductRecoveryState{}, err
		}
	}
	return categoryProductRecoveryState{}, datastore.ErrConflict
}

func (s *scyllaDatastore) ensureCategoryProductNamespaceState(
	ctx context.Context,
	namespace string,
	namespaceUID gocql.UUID,
	epoch string,
) (categoryProductRecoveryState, error) {
	for range categoryProductRecoveryStateTries {
		state, found, err := s.loadCategoryProductNamespaceState(ctx, namespace)
		if err != nil {
			return categoryProductRecoveryState{}, err
		}
		if !found {
			revision := uuid.NewString()
			applied, err := s.session.Session.Query(
				"INSERT INTO "+categoryProductRecoveryTable+" (id,namespace,namespace_uid,epoch,revision,phase,paging_state,ready) VALUES (?,?,?,?,?,'products',null,false) IF NOT EXISTS",
				categoryProductNamespaceStateID(namespace), namespace, namespaceUID, epoch, revision,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			if err != nil {
				return categoryProductRecoveryState{}, err
			}
			if applied {
				return categoryProductRecoveryState{
					ID: categoryProductNamespaceStateID(namespace), Namespace: namespace, NamespaceUID: namespaceUID,
					Epoch: epoch, Revision: revision, Phase: categoryProductNamespaceProducts,
				}, nil
			}
			continue
		}
		if state.NamespaceUID == namespaceUID && state.Epoch == epoch {
			return state, nil
		}
		revision := uuid.NewString()
		applied, err := s.session.Session.Query(
			"UPDATE "+categoryProductRecoveryTable+" SET namespace=?,namespace_uid=?,epoch=?,revision=?,phase='products',paging_state=null,ready=false WHERE id=? IF revision=?",
			namespace, namespaceUID, epoch, revision, state.ID, state.Revision,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return categoryProductRecoveryState{}, err
		}
		if applied {
			return categoryProductRecoveryState{
				ID: state.ID, Namespace: namespace, NamespaceUID: namespaceUID,
				Epoch: epoch, Revision: revision, Phase: categoryProductNamespaceProducts,
			}, nil
		}
	}
	return categoryProductRecoveryState{}, datastore.ErrConflict
}

func (s *scyllaDatastore) invalidateCategoryProductNamespaceState(ctx context.Context, namespace string) error {
	namespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for range categoryProductRecoveryStateTries {
		state, err := s.ensureCategoryProductNamespaceState(ctx, namespace, namespaceUID, uuid.NewString())
		if err != nil {
			return err
		}
		revision := uuid.NewString()
		applied, err := s.session.Session.Query(
			"UPDATE "+categoryProductRecoveryTable+" SET epoch=?,revision=?,phase='products',paging_state=null,ready=false WHERE id=? IF revision=?",
			uuid.NewString(), revision, state.ID, state.Revision,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) categoryProductWriteEpoch(ctx context.Context, namespace string) (string, error) {
	namespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if errors.Is(err, datastore.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	state, found, err := s.loadCategoryProductNamespaceState(ctx, namespace)
	if err != nil || !found {
		return "", err
	}
	global, globalFound, err := s.loadCategoryProductRecoveryState(ctx, categoryProductRecoveryGlobalID)
	if err != nil || !globalFound {
		return "", err
	}
	if state.NamespaceUID != namespaceUID || state.Epoch != global.Epoch ||
		(state.Phase != categoryProductNamespaceProducts && state.Phase != categoryProductNamespaceComplete) {
		return "", nil
	}
	return state.Epoch, nil
}

func (s *scyllaDatastore) maintainCategoryProductNamespacePage(
	ctx context.Context,
	global categoryProductRecoveryState,
	pageSize int,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	var result datastore.CategoryProductProjectionMaintenanceResult
	iter := s.session.Session.Query("SELECT uid,name FROM namespaces_by_uid").
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	namespaces := make([]categoryProductRecoveryNamespaceRow, 0, pageSize)
	var row categoryProductRecoveryNamespaceRow
	for range pageSize {
		if !iter.Scan(&row.UID, &row.Name) {
			break
		}
		namespaces = append(namespaces, row)
		row = categoryProductRecoveryNamespaceRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryProductGlobalState(ctx, global)
		}
		return result, err
	}
	for _, namespace := range namespaces {
		if namespace.Name == "" || namespace.UID == (gocql.UUID{}) {
			return result, datastore.ErrRepairRequired
		}
		state, err := s.ensureCategoryProductNamespaceState(ctx, namespace.Name, namespace.UID, global.Epoch)
		if err != nil {
			return result, err
		}
		if state.Phase == categoryProductNamespaceComplete && len(state.Page) == 0 {
			continue
		}
		pageResult, err := s.maintainCategoryProductAuthorityPage(ctx, state, pageSize)
		result.Scanned += pageResult.Scanned
		result.Repaired += pageResult.Repaired
		result.Conflicts += pageResult.Conflicts
		if err != nil {
			return result, err
		}
		return result, nil
	}
	phase := categoryProductPhaseNamespaces
	if len(next) == 0 {
		phase = categoryProductPhaseForward
	}
	applied, err := s.saveCategoryProductGlobalProgress(ctx, global, phase, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	return result, nil
}

func (s *scyllaDatastore) maintainCategoryProductAuthorityPage(
	ctx context.Context,
	state categoryProductRecoveryState,
	pageSize int,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	var result datastore.CategoryProductProjectionMaintenanceResult
	cursor, err := decodeCategoryProductAuthorityCursor(state.Page)
	if err != nil {
		return result, err
	}
	for cursor.Shard < productNamespaceShardCount {
		// Product authority is keyed by its full resource identity; use the thin
		// namespace listing to discover keys, then hydrate each from authority.
		iter := s.session.Session.Query(
			"SELECT creation_timestamp,uid FROM "+productsByNamespaceShard+" WHERE namespace=? AND shard=?",
			state.Namespace, int8(cursor.Shard),
		).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(cursor.Page).Prefetch(0).Iter()
		rows := make([]categoryProductRow, 0, pageSize)
		var row categoryProductRow
		for range pageSize {
			if !iter.Scan(&row.CreationTimestamp, &row.ProductUID) {
				break
			}
			rows = append(rows, row)
			row = categoryProductRow{}
		}
		next := append([]byte(nil), iter.PageState()...)
		err := iter.Close()
		if err != nil {
			if categoryAncestorInvalidPagingState(err) {
				return result, s.resetCategoryProductNamespaceState(ctx, state)
			}
			return result, err
		}
		for _, listing := range rows {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if listing.ProductUID == (gocql.UUID{}) || listing.CreationTimestamp.IsZero() {
				return result, datastore.ErrRepairRequired
			}
			result.Scanned++
			product, err := s.getProductByKey(ctx, state.Namespace, listing.CreationTimestamp, listing.ProductUID)
			if errors.Is(err, datastore.ErrNotFound) {
				continue
			}
			if err != nil {
				return result, err
			}
			categoryUIDs, err := s.categoryProductUIDsForProduct(ctx, product)
			if err != nil {
				if errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrRepairRequired) {
					result.Conflicts++
				}
				return result, err
			}
			if err := s.replaceCategoryProductMembership(ctx, product, categoryUIDs, state.Epoch); err != nil {
				if errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrRepairRequired) {
					result.Conflicts++
				}
				return result, err
			}
			if err := s.verifyCategoryProductMembership(ctx, product, categoryUIDs, state.Epoch); err != nil {
				if errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrRepairRequired) {
					result.Conflicts++
				}
				return result, err
			}
			result.Repaired++
		}
		if len(next) == 0 {
			cursor.Shard++
			cursor.Page = nil
		} else {
			cursor.Page = next
		}
		progress, err := encodeCategoryProductAuthorityCursor(cursor)
		if err != nil {
			return result, err
		}
		if len(rows) > 0 || len(next) > 0 || cursor.Shard == productNamespaceShardCount {
			applied, err := s.saveCategoryProductNamespaceProgress(ctx, state, progress)
			if err != nil {
				return result, err
			}
			if !applied {
				return result, datastore.ErrConflict
			}
			result.ProgressSaved = true
			return result, nil
		}
	}
	applied, err := s.saveCategoryProductNamespaceProgress(ctx, state, nil)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	return result, nil
}

func decodeCategoryProductAuthorityCursor(progress []byte) (categoryProductAuthorityCursor, error) {
	if len(progress) == 0 {
		return categoryProductAuthorityCursor{}, nil
	}
	var cursor categoryProductAuthorityCursor
	if err := json.Unmarshal(progress, &cursor); err != nil ||
		cursor.Shard < 0 || cursor.Shard > productNamespaceShardCount {
		return categoryProductAuthorityCursor{}, fmt.Errorf("%w: invalid category product recovery cursor", datastore.ErrRepairRequired)
	}
	return cursor, nil
}

func encodeCategoryProductAuthorityCursor(cursor categoryProductAuthorityCursor) ([]byte, error) {
	if cursor.Shard < 0 || cursor.Shard > productNamespaceShardCount {
		return nil, fmt.Errorf("%w: invalid category product recovery shard", datastore.ErrRepairRequired)
	}
	if cursor.Shard == productNamespaceShardCount {
		return nil, nil
	}
	progress, err := json.Marshal(cursor)
	if err != nil {
		return nil, fmt.Errorf("scylla: encode category product recovery cursor: %w", err)
	}
	return progress, nil
}

func (s *scyllaDatastore) categoryProductUIDsForProduct(
	ctx context.Context,
	product *datastore.Product,
) ([]string, error) {
	var status catalog.ProductStatus
	if len(bytes.TrimSpace(product.Status)) > 0 && !bytes.Equal(bytes.TrimSpace(product.Status), []byte("null")) {
		if err := json.Unmarshal(product.Status, &status); err != nil {
			return nil, fmt.Errorf("scylla: decode product status during category recovery: %w", err)
		}
	}
	if status.Resolved == nil || status.Resolved.Category == nil {
		return nil, nil
	}
	resolved := status.Resolved.Category
	category, err := s.GetCategoryTaxonomyByName(ctx, product.Namespace, resolved.Name)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, datastore.ErrConflict
	}
	if err != nil {
		return nil, err
	}
	expectedPath, err := datastore.CategoryResolvedPath(string(category.Status))
	if err != nil {
		return nil, err
	}
	if len(expectedPath) == 0 {
		expectedPath = []string{category.Name}
	}
	actualPath := resolved.Path
	if len(actualPath) == 0 {
		actualPath = []string{resolved.Name}
	}
	if !slices.Equal(actualPath, expectedPath) {
		return nil, datastore.ErrConflict
	}
	uids := make([]string, 0, len(actualPath))
	for _, name := range actualPath {
		ancestor, err := s.GetCategoryTaxonomyByName(ctx, product.Namespace, name)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrConflict
		}
		if err != nil {
			return nil, err
		}
		uids = append(uids, ancestor.UID)
	}
	return uids, nil
}

func (s *scyllaDatastore) verifyCategoryProductMembership(
	ctx context.Context,
	product *datastore.Product,
	categoryUIDs []string,
	epoch string,
) error {
	uid := mustParseUUID(product.UID)
	shard := categoryProductShard(product.UID)
	for _, categoryUID := range categoryUIDs {
		var reverse struct {
			ResourceVersion string  `db:"resource_version"`
			RecoveryEpoch   *string `db:"recovery_epoch"`
		}
		if err := s.session.Session.Query(
			"SELECT resource_version,recovery_epoch FROM "+categoryProductsByProductTable+" WHERE namespace=? AND product_uid=? AND category_uid=?",
			product.Namespace, uid, categoryUID,
		).WithContext(ctx).Consistency(gocql.Quorum).Scan(&reverse.ResourceVersion, &reverse.RecoveryEpoch); err != nil {
			if errors.Is(err, gocql.ErrNotFound) {
				return datastore.ErrRepairRequired
			}
			return err
		}
		if reverse.ResourceVersion != product.ResourceVersion || categoryProductEpochValue(reverse.RecoveryEpoch) != epoch {
			return datastore.ErrRepairRequired
		}
		var forward struct {
			ResourceVersion string  `db:"resource_version"`
			RecoveryEpoch   *string `db:"recovery_epoch"`
		}
		if err := s.session.Session.Query(
			"SELECT resource_version,recovery_epoch FROM "+categoryProductsByCategoryTable+" WHERE namespace=? AND category_uid=? AND shard=? AND creation_timestamp=? AND product_uid=?",
			product.Namespace, categoryUID, shard, product.CreationTimestamp, uid,
		).WithContext(ctx).Consistency(gocql.Quorum).Scan(&forward.ResourceVersion, &forward.RecoveryEpoch); err != nil {
			if errors.Is(err, gocql.ErrNotFound) {
				return datastore.ErrRepairRequired
			}
			return err
		}
		if forward.ResourceVersion != product.ResourceVersion || categoryProductEpochValue(forward.RecoveryEpoch) != epoch {
			return datastore.ErrRepairRequired
		}
	}
	return nil
}

func productCategoryPath(status json.RawMessage) ([]string, error) {
	if len(bytes.TrimSpace(status)) == 0 || bytes.Equal(bytes.TrimSpace(status), []byte("null")) {
		return nil, nil
	}
	var decoded catalog.ProductStatus
	if err := json.Unmarshal(status, &decoded); err != nil {
		return nil, err
	}
	if decoded.Resolved == nil || decoded.Resolved.Category == nil {
		return nil, nil
	}
	path := decoded.Resolved.Category.Path
	if len(path) == 0 {
		path = []string{decoded.Resolved.Category.Name}
	}
	return path, nil
}

func (s *scyllaDatastore) maintainCategoryProductForwardPage(
	ctx context.Context,
	global categoryProductRecoveryState,
	pageSize int,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	var result datastore.CategoryProductProjectionMaintenanceResult
	iter := s.session.Session.Query(
		"SELECT namespace,category_uid,shard,creation_timestamp,product_uid,resource_version,recovery_epoch FROM " + categoryProductsByCategoryTable,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	rows := make([]categoryProductRecoveryForwardRow, 0, pageSize)
	var row categoryProductRecoveryForwardRow
	for range pageSize {
		if !iter.Scan(&row.Namespace, &row.CategoryUID, &row.Shard, &row.CreationTimestamp, &row.ProductUID, &row.ResourceVersion, &row.RecoveryEpoch) {
			break
		}
		rows = append(rows, row)
		row = categoryProductRecoveryForwardRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryProductGlobalState(ctx, global)
		}
		return result, err
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Scanned++
		if row.Namespace == "" || row.CategoryUID == "" || row.ProductUID == (gocql.UUID{}) ||
			row.CreationTimestamp.IsZero() || row.ResourceVersion == "" {
			return result, datastore.ErrRepairRequired
		}
		if categoryProductEpochValue(row.RecoveryEpoch) == global.Epoch {
			continue
		}
		ready, err := s.categoryProductNamespaceCovered(ctx, row.Namespace, global.Epoch)
		if err != nil {
			return result, err
		}
		if !ready {
			return s.restartCategoryProductNamespaceScan(ctx, global)
		}
		applied, err := s.session.Session.Query(
			"DELETE FROM "+categoryProductsByCategoryTable+" WHERE namespace=? AND category_uid=? AND shard=? AND creation_timestamp=? AND product_uid=? IF resource_version=?",
			row.Namespace, row.CategoryUID, row.Shard, row.CreationTimestamp, row.ProductUID, row.ResourceVersion,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return result, err
		}
		if applied {
			result.Repaired++
		}
	}
	phase := categoryProductPhaseForward
	if len(next) == 0 {
		phase = categoryProductPhaseReverse
	}
	applied, err := s.saveCategoryProductGlobalProgress(ctx, global, phase, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	return result, nil
}

func (s *scyllaDatastore) maintainCategoryProductReversePage(
	ctx context.Context,
	global categoryProductRecoveryState,
	pageSize int,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	var result datastore.CategoryProductProjectionMaintenanceResult
	iter := s.session.Session.Query(
		"SELECT namespace,product_uid,category_uid,shard,resource_version,recovery_epoch FROM " + categoryProductsByProductTable,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	rows := make([]categoryProductRecoveryReverseRow, 0, pageSize)
	var row categoryProductRecoveryReverseRow
	for range pageSize {
		if !iter.Scan(&row.Namespace, &row.ProductUID, &row.CategoryUID, &row.Shard, &row.ResourceVersion, &row.RecoveryEpoch) {
			break
		}
		rows = append(rows, row)
		row = categoryProductRecoveryReverseRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryProductGlobalState(ctx, global)
		}
		return result, err
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Scanned++
		if row.Namespace == "" || row.ProductUID == (gocql.UUID{}) || row.CategoryUID == "" || row.ResourceVersion == "" {
			return result, datastore.ErrRepairRequired
		}
		if categoryProductEpochValue(row.RecoveryEpoch) == global.Epoch {
			continue
		}
		ready, err := s.categoryProductNamespaceCovered(ctx, row.Namespace, global.Epoch)
		if err != nil {
			return result, err
		}
		if !ready {
			return s.restartCategoryProductNamespaceScan(ctx, global)
		}
		applied, err := s.session.Session.Query(
			"DELETE FROM "+categoryProductsByProductTable+" WHERE namespace=? AND product_uid=? AND category_uid=? IF resource_version=?",
			row.Namespace, row.ProductUID, row.CategoryUID, row.ResourceVersion,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return result, err
		}
		if applied {
			result.Repaired++
		}
	}
	phase := categoryProductPhaseReverse
	if len(next) == 0 {
		phase = categoryProductPhaseReady
	}
	applied, err := s.saveCategoryProductGlobalProgress(ctx, global, phase, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	return result, nil
}

func (s *scyllaDatastore) categoryProductNamespaceCovered(
	ctx context.Context,
	namespace, epoch string,
) (bool, error) {
	namespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if errors.Is(err, datastore.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	state, found, err := s.loadCategoryProductNamespaceState(ctx, namespace)
	if err != nil {
		return false, err
	}
	return found && state.NamespaceUID == namespaceUID && state.Epoch == epoch &&
		state.Phase == categoryProductNamespaceComplete && len(state.Page) == 0, nil
}

func (s *scyllaDatastore) restartCategoryProductNamespaceScan(
	ctx context.Context,
	global categoryProductRecoveryState,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	applied, err := s.saveCategoryProductGlobalProgress(ctx, global, categoryProductPhaseNamespaces, nil)
	if err != nil {
		return datastore.CategoryProductProjectionMaintenanceResult{}, err
	}
	if !applied {
		return datastore.CategoryProductProjectionMaintenanceResult{}, datastore.ErrConflict
	}
	return datastore.CategoryProductProjectionMaintenanceResult{ProgressSaved: true}, nil
}

func (s *scyllaDatastore) maintainCategoryProductReadyPage(
	ctx context.Context,
	global categoryProductRecoveryState,
	pageSize int,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	var result datastore.CategoryProductProjectionMaintenanceResult
	iter := s.session.Session.Query("SELECT uid,name FROM namespaces_by_uid").
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	namespaces := make([]categoryProductRecoveryNamespaceRow, 0, pageSize)
	var row categoryProductRecoveryNamespaceRow
	for range pageSize {
		if !iter.Scan(&row.UID, &row.Name) {
			break
		}
		namespaces = append(namespaces, row)
		row = categoryProductRecoveryNamespaceRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryProductGlobalState(ctx, global)
		}
		return result, err
	}
	for _, namespace := range namespaces {
		state, found, err := s.loadCategoryProductNamespaceState(ctx, namespace.Name)
		if err != nil {
			return result, err
		}
		if !found || state.NamespaceUID != namespace.UID || state.Epoch != global.Epoch ||
			state.Phase != categoryProductNamespaceComplete || len(state.Page) != 0 {
			return s.restartCategoryProductNamespaceScan(ctx, global)
		}
		applied, err := s.session.Session.Query(
			"UPDATE "+categoryProductRecoveryTable+" SET revision=?,ready=true WHERE id=? IF revision=? AND epoch=? AND namespace_uid=?",
			uuid.NewString(), state.ID, state.Revision, global.Epoch, namespace.UID,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return result, err
		}
		if !applied {
			return result, datastore.ErrConflict
		}
		result.Scanned++
	}
	phase := categoryProductPhaseReady
	if len(next) == 0 {
		phase = categoryProductPhaseIdle
	}
	applied, err := s.saveCategoryProductGlobalProgress(ctx, global, phase, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	if phase == categoryProductPhaseIdle {
		if err := s.writeCategoryProductLegacyReady(ctx, true); err != nil {
			return result, err
		}
		result.SweepDone = true
	}
	result.ProgressSaved = true
	return result, nil
}

func (s *scyllaDatastore) saveCategoryProductGlobalProgress(
	ctx context.Context,
	state categoryProductRecoveryState,
	phase string,
	page []byte,
) (bool, error) {
	return s.session.Session.Query(
		"UPDATE "+categoryProductRecoveryTable+" SET revision=?,phase=?,paging_state=? WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), phase, page, state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

func (s *scyllaDatastore) saveCategoryProductNamespaceProgress(
	ctx context.Context,
	state categoryProductRecoveryState,
	page []byte,
) (bool, error) {
	phase := categoryProductNamespaceProducts
	if len(page) == 0 {
		phase = categoryProductNamespaceComplete
	}
	return s.session.Session.Query(
		"UPDATE "+categoryProductRecoveryTable+" SET revision=?,phase=?,paging_state=?,ready=false WHERE id=? IF revision=? AND epoch=? AND namespace_uid=?",
		uuid.NewString(), phase, page, state.ID, state.Revision, state.Epoch, state.NamespaceUID,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

func (s *scyllaDatastore) resetCategoryProductNamespaceState(
	ctx context.Context,
	state categoryProductRecoveryState,
) error {
	_, err := s.session.Session.Query(
		"UPDATE "+categoryProductRecoveryTable+" SET revision=?,phase='products',paging_state=null,ready=false WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) resetCategoryProductGlobalState(
	ctx context.Context,
	state categoryProductRecoveryState,
) error {
	_, err := s.session.Session.Query(
		"UPDATE "+categoryProductRecoveryTable+" SET epoch=?,revision=?,phase=?,paging_state=null,ready=false WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), uuid.NewString(), categoryProductPhasePrepare, state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) writeCategoryProductLegacyReady(ctx context.Context, ready bool) error {
	return s.session.Session.Query(
		"UPDATE category_product_projection_state SET ready=? WHERE projection='category-products'",
		ready,
	).WithContext(ctx).Consistency(gocql.Quorum).Exec()
}

var (
	_ datastore.CategoryProductProjectionMaintenanceCapable = (*scyllaDatastore)(nil)
	_ datastore.CategoryProductIndexReadiness               = (*scyllaDatastore)(nil)
)
