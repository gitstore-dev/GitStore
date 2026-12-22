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
	OperationRevision int64      `db:"operation_revision"`
	RowKind           string     `db:"row_kind"`
	Revision          string     `db:"revision"`
	Namespace         string     `db:"namespace"`
	NamespaceUID      gocql.UUID `db:"namespace_uid"`
	CategoryUID       string     `db:"category_uid"`
	Shard             int8       `db:"shard"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	ProductUID        gocql.UUID `db:"product_uid"`
	ScopeToken        string     `db:"scope_token"`
	State             string     `db:"state"`
	ResourceVersion   string     `db:"resource_version"`
	RecoveryEpoch     *string    `db:"recovery_epoch"`
}

type categoryProductRecoveryReverseRow struct {
	OperationRevision int64 `db:"operation_revision"`
	NamespaceUID      gocql.UUID
	ProductUID        gocql.UUID
	ScopeToken        string
	CategoryUID       string
	CreationTimestamp time.Time
	Shard             int8
	ResourceVersion   string
	RecoveryEpoch     *string
	State             string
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
		iter := s.session.Session.Query(
			"SELECT creation_timestamp,uid FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			state.NamespaceUID, int8(cursor.Shard),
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
			if product.NamespaceUID != state.NamespaceUID.String() {
				return result, datastore.ErrConflict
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
	namespaceUID, err := gocql.ParseUUID(product.NamespaceUID)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	head, err := s.readCategoryProductHead(ctx, namespaceUID, uid)
	if err != nil {
		return err
	}
	if head.State != "LIVE" || head.ScopeToken == "" || head.Name != product.Name ||
		!scyllaTimestampEqual(head.CreationTimestamp, product.CreationTimestamp) ||
		head.ResourceVersion != product.ResourceVersion || len(head.Categories) != len(categoryUIDs) || head.CursorCategory != "" {
		return datastore.ErrProjectionNotReady
	}
	shard := categoryProductShard(product.UID)
	for _, categoryUID := range categoryUIDs {
		if !slices.Contains(head.Categories, categoryUID) {
			return datastore.ErrProjectionNotReady
		}
		var targetScope, targetState string
		var targetShard int8
		var targetBirth time.Time
		if err := s.session.Session.Query(
			"SELECT scope_token,state,shard,creation_timestamp FROM category_product_targets_by_product WHERE namespace_uid=? AND product_uid=? AND category_uid=? AND lifetime=?",
			namespaceUID, uid, categoryUID, head.ScopeToken,
		).WithContext(ctx).Consistency(gocql.Quorum).Scan(&targetScope, &targetState, &targetShard, &targetBirth); err != nil {
			if errors.Is(err, gocql.ErrNotFound) {
				return datastore.ErrRepairRequired
			}
			return err
		}
		if targetScope != head.ScopeToken || targetState != "REGISTERED" || targetShard != shard ||
			!scyllaTimestampEqual(targetBirth, product.CreationTimestamp) {
			return datastore.ErrRepairRequired
		}
		var forward struct {
			NamespaceUID    gocql.UUID
			ScopeToken      string
			State           string
			ResourceVersion string  `db:"resource_version"`
			RecoveryEpoch   *string `db:"recovery_epoch"`
		}
		if err := s.session.Session.Query(
			"SELECT namespace_uid,scope_token,state,resource_version,recovery_epoch FROM "+categoryProductsByCategoryTable+" WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=? AND creation_timestamp=? AND product_uid=? AND scope_token=?",
			product.Namespace, categoryUID, shard, categoryProductLiveRowKind, product.CreationTimestamp, uid, head.ScopeToken,
		).WithContext(ctx).Consistency(gocql.Quorum).Scan(&forward.NamespaceUID, &forward.ScopeToken, &forward.State, &forward.ResourceVersion, &forward.RecoveryEpoch); err != nil {
			if errors.Is(err, gocql.ErrNotFound) {
				return datastore.ErrRepairRequired
			}
			return err
		}
		if forward.NamespaceUID != namespaceUID || forward.ScopeToken != head.ScopeToken || forward.State != "ACTIVE" ||
			forward.ResourceVersion != product.ResourceVersion || categoryProductEpochValue(forward.RecoveryEpoch) != epoch {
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

func categoryProductReverseNonmembership(head categoryProductHead, product *datastore.Product, categoryUID string, categoryUIDs []string) (bool, error) {
	if head.ResourceVersion == "" || head.ResourceVersion != product.ResourceVersion {
		return false, datastore.ErrConflict
	}
	if slices.Contains(categoryUIDs, categoryUID) {
		return false, nil
	}
	if slices.Contains(head.Categories, categoryUID) {
		return false, datastore.ErrConflict
	}
	return true, nil
}

func (s *scyllaDatastore) maintainCategoryProductForwardPage(
	ctx context.Context,
	global categoryProductRecoveryState,
	pageSize int,
) (datastore.CategoryProductProjectionMaintenanceResult, error) {
	var result datastore.CategoryProductProjectionMaintenanceResult
	iter := s.session.Session.Query(
		"SELECT namespace,namespace_uid,category_uid,shard,row_kind,creation_timestamp,product_uid,scope_token,state,resource_version,recovery_epoch,revision,operation_revision FROM " + categoryProductsByCategoryTable,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	rows := make([]categoryProductRecoveryForwardRow, 0, pageSize)
	var row categoryProductRecoveryForwardRow
	for range pageSize {
		if !iter.Scan(&row.Namespace, &row.NamespaceUID, &row.CategoryUID, &row.Shard, &row.RowKind, &row.CreationTimestamp, &row.ProductUID, &row.ScopeToken, &row.State, &row.ResourceVersion, &row.RecoveryEpoch, &row.Revision, &row.OperationRevision) {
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
		if row.RowKind == categoryProductLiveRowKind {
			continue
		}
		if row.Namespace == "" || row.NamespaceUID == (gocql.UUID{}) || row.CategoryUID == "" ||
			row.ProductUID == (gocql.UUID{}) || row.CreationTimestamp.IsZero() || row.ScopeToken == "" ||
			row.RowKind != categoryProductGuardRowKind || row.Revision == "" ||
			(row.State != "ACTIVE" && row.State != "ABSENT" && row.State != "RETIRED") {
			return result, datastore.ErrRepairRequired
		}
		if row.State != "ACTIVE" {
			product := &datastore.Product{Namespace: row.Namespace, CreationTimestamp: row.CreationTimestamp}
			current := categoryProductMaterial{NamespaceUID: row.NamespaceUID, ScopeToken: row.ScopeToken,
				State: row.State, ResourceVersion: row.ResourceVersion, RecoveryEpoch: row.RecoveryEpoch, Revision: row.Revision, OperationRevision: row.OperationRevision}
			applied, err := s.writeCategoryProductForward(ctx, product, row.ProductUID, row.CategoryUID, row.Shard,
				row.NamespaceUID, row.ScopeToken, row.State, row.ResourceVersion, categoryProductEpochValue(row.RecoveryEpoch), &current)
			if err != nil {
				return result, err
			}
			if !applied {
				return result, datastore.ErrConflict
			}
			continue
		}
		if row.ResourceVersion == "" {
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
		currentUID, err := s.categoryAncestorNamespaceUID(ctx, row.Namespace)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return result, err
		}
		operationCtx := ctx
		if err == nil && currentUID == row.NamespaceUID {
			head, err := s.readCategoryProductHead(ctx, row.NamespaceUID, row.ProductUID)
			if err != nil {
				return result, err
			}
			if head.State == "LIVE" && head.ScopeToken == row.ScopeToken {
				operationCtx = context.WithValue(ctx, categoryProductOperationKey{}, categoryProductOperation{
					NamespaceUID: row.NamespaceUID, ProductUID: row.ProductUID, Head: head,
				})
				product, err := s.getProductByKey(ctx, row.Namespace, row.CreationTimestamp, row.ProductUID)
				if err != nil {
					return result, err
				}
				if product.NamespaceUID != row.NamespaceUID.String() || product.Name != head.Name ||
					!scyllaTimestampEqual(head.CreationTimestamp, row.CreationTimestamp) ||
					!scyllaTimestampEqual(product.CreationTimestamp, row.CreationTimestamp) {
					return result, datastore.ErrConflict
				}
				categoryUIDs, err := s.categoryProductUIDsForProduct(ctx, product)
				if err != nil {
					return result, err
				}
				if slices.Contains(categoryUIDs, row.CategoryUID) {
					if err := s.replaceCategoryProductMembership(ctx, product, categoryUIDs, global.Epoch); err != nil {
						return result, err
					}
					if err := s.verifyCategoryProductMembership(ctx, product, categoryUIDs, global.Epoch); err != nil {
						return result, err
					}
					result.Repaired++
					continue
				}
				absent, err := categoryProductReverseNonmembership(head, product, row.CategoryUID, categoryUIDs)
				if err != nil {
					return result, err
				}
				if !absent {
					return result, datastore.ErrConflict
				}
				if err := s.categoryProductSnapshot(ctx, product, row.NamespaceUID, row.ProductUID); err != nil {
					return result, err
				}
			}
		}
		current := categoryProductMaterial{NamespaceUID: row.NamespaceUID, ScopeToken: row.ScopeToken,
			State: row.State, ResourceVersion: row.ResourceVersion, RecoveryEpoch: row.RecoveryEpoch, Revision: row.Revision, OperationRevision: row.OperationRevision}
		product := &datastore.Product{Namespace: row.Namespace, CreationTimestamp: row.CreationTimestamp}
		applied, err := s.writeCategoryProductForward(operationCtx, product, row.ProductUID, row.CategoryUID, row.Shard,
			row.NamespaceUID, row.ScopeToken, "ABSENT", row.ResourceVersion, categoryProductEpochValue(row.RecoveryEpoch), &current)
		if err != nil {
			return result, err
		}
		if applied {
			result.Repaired++
		} else {
			return result, datastore.ErrConflict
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
		"SELECT namespace_uid,product_uid,scope_token,category_uid,creation_timestamp,shard,resource_version,recovery_epoch,state,operation_revision FROM " + categoryProductsByProductTable,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	rows := make([]categoryProductRecoveryReverseRow, 0, pageSize)
	var row categoryProductRecoveryReverseRow
	for range pageSize {
		if !iter.Scan(&row.NamespaceUID, &row.ProductUID, &row.ScopeToken, &row.CategoryUID, &row.CreationTimestamp, &row.Shard, &row.ResourceVersion, &row.RecoveryEpoch, &row.State, &row.OperationRevision) {
			break
		}
		rows = append(rows, row)
		row = categoryProductRecoveryReverseRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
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
		if row.NamespaceUID == (gocql.UUID{}) || row.ProductUID == (gocql.UUID{}) ||
			row.ScopeToken == "" || row.CategoryUID == "" || row.CreationTimestamp.IsZero() ||
			(row.State != "ACTIVE" && row.State != "ABSENT" && row.State != "RETIRED") {
			return result, datastore.ErrRepairRequired
		}
		if row.State != "ACTIVE" {
			continue
		}
		if row.ResourceVersion == "" {
			return result, datastore.ErrRepairRequired
		}
		namespace, err := s.GetNamespace(ctx, row.NamespaceUID.String())
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return result, err
		}
		currentUID, err := s.categoryAncestorNamespaceUID(ctx, namespace.Name)
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return result, err
		}
		if currentUID != row.NamespaceUID {
			continue
		}
		head, err := s.readCategoryProductHead(ctx, row.NamespaceUID, row.ProductUID)
		if errors.Is(err, gocql.ErrNotFound) {
			continue
		}
		if err != nil {
			return result, err
		}
		if head.State != "LIVE" || head.ScopeToken != row.ScopeToken ||
			!scyllaTimestampEqual(head.CreationTimestamp, row.CreationTimestamp) {
			continue
		}
		operationCtx := context.WithValue(ctx, categoryProductOperationKey{}, categoryProductOperation{
			NamespaceUID: row.NamespaceUID, ProductUID: row.ProductUID, Head: head,
		})
		product, err := s.getProductByKey(ctx, namespace.Name, row.CreationTimestamp, row.ProductUID)
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return result, err
		}
		if product.NamespaceUID != row.NamespaceUID.String() || product.Name != head.Name ||
			product.ResourceVersion != head.ResourceVersion || head.ResourceVersion == "" ||
			!scyllaTimestampEqual(product.CreationTimestamp, row.CreationTimestamp) {
			return result, datastore.ErrConflict
		}
		// Header membership is a bounded cache; absence requires current source proof.
		categoryUIDs, err := s.categoryProductUIDsForProduct(ctx, product)
		if err != nil {
			return result, err
		}
		absent, err := categoryProductReverseNonmembership(head, product, row.CategoryUID, categoryUIDs)
		if err != nil {
			return result, err
		}
		if !absent {
			continue
		}
		if err := s.categoryProductSnapshot(ctx, product, row.NamespaceUID, row.ProductUID); err != nil {
			return result, err
		}
		if err := s.removeCategoryProductForward(operationCtx, product, row.ProductUID, row.CategoryUID, row.Shard,
			row.NamespaceUID, row.ScopeToken, "ABSENT"); err != nil {
			return result, err
		}
		if err := s.removeCategoryProductMaterial(operationCtx, product, row.ProductUID, row.CategoryUID,
			row.NamespaceUID, row.ScopeToken, "ABSENT"); err != nil {
			return result, err
		}
		result.Repaired++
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
