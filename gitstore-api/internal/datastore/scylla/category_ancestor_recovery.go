// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const (
	categoryAncestorRecoveryTable      = "category_ancestor_index_recovery_by_id"
	categoryAncestorRecoveryGlobalID   = "global"
	categoryAncestorRecoveryPageLimit  = 64
	categoryAncestorRecoveryStateTries = 8
	categoryAncestorPhasePrepare       = "prepare"
	categoryAncestorPhaseNamespaces    = "namespaces"
	categoryAncestorPhaseIndex         = "index"
	categoryAncestorPhaseReady         = "ready"
)

type categoryAncestorRecoveryState struct {
	ID           string
	Namespace    string
	NamespaceUID gocql.UUID
	Epoch        string
	Revision     string
	Phase        string
	Page         []byte
	Ready        bool
}

type categoryAncestorRecoveryIndexRow struct {
	Namespace       string     `db:"namespace"`
	Ancestor        string     `db:"ancestor"`
	Depth           int8       `db:"depth"`
	Descendant      string     `db:"descendant"`
	DescendantUID   gocql.UUID `db:"descendant_uid"`
	ResourceVersion string     `db:"resource_version"`
}

func (s *scyllaDatastore) CategoryAncestorProjectionMaintenanceStore() datastore.CategoryAncestorProjectionMaintenanceStore {
	return s
}

func (s *scyllaDatastore) BeginCategoryAncestorRead(ctx context.Context, namespace string) (string, error) {
	namespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if err != nil {
		return "", err
	}
	state, found, err := s.loadCategoryAncestorNamespaceState(ctx, namespace)
	if err != nil {
		return "", err
	}
	global, globalFound, err := s.loadCategoryAncestorRecoveryState(ctx, categoryAncestorRecoveryGlobalID)
	if err != nil {
		return "", err
	}
	if globalFound && global.Phase != categoryAncestorPhasePrepare &&
		global.Phase != categoryAncestorPhaseNamespaces &&
		global.Phase != categoryAncestorPhaseIndex &&
		global.Phase != categoryAncestorPhaseReady {
		return "", datastore.ErrProjectionNotReady
	}
	if !found || !globalFound || state.NamespaceUID != namespaceUID ||
		state.Epoch != global.Epoch || state.Phase != "complete" ||
		len(state.Page) != 0 || !state.Ready {
		return "", datastore.ErrProjectionNotReady
	}
	return state.Epoch, nil
}

func (s *scyllaDatastore) ValidateCategoryAncestorRead(ctx context.Context, namespace, epoch string) error {
	if epoch == "" {
		return datastore.ErrInvalidArgument
	}
	current, err := s.BeginCategoryAncestorRead(ctx, namespace)
	if err != nil {
		return err
	}
	if current != epoch {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) MaintainCategoryAncestorIndex(ctx context.Context, pageSize int) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	if pageSize < 1 || pageSize > categoryAncestorRecoveryPageLimit {
		return datastore.CategoryAncestorProjectionMaintenanceResult{}, datastore.ErrInvalidArgument
	}
	state, err := s.ensureCategoryAncestorGlobalState(ctx)
	if err != nil {
		return datastore.CategoryAncestorProjectionMaintenanceResult{}, err
	}
	switch state.Phase {
	case categoryAncestorPhasePrepare:
		return s.startCategoryAncestorSweep(ctx, state)
	case categoryAncestorPhaseNamespaces:
		return s.maintainCategoryAncestorNamespacePage(ctx, state, pageSize)
	case categoryAncestorPhaseIndex:
		return s.maintainCategoryAncestorIndexPage(ctx, state, pageSize)
	case categoryAncestorPhaseReady:
		return s.maintainCategoryAncestorReadyPage(ctx, state, pageSize)
	default:
		return datastore.CategoryAncestorProjectionMaintenanceResult{}, datastore.ErrRepairRequired
	}
}

func (s *scyllaDatastore) startCategoryAncestorSweep(
	ctx context.Context,
	state categoryAncestorRecoveryState,
) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	applied, err := s.session.Session.Query(
		"UPDATE "+categoryAncestorRecoveryTable+" SET epoch=?,revision=?,phase=?,paging_state=null WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), uuid.NewString(), categoryAncestorPhaseNamespaces, state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return datastore.CategoryAncestorProjectionMaintenanceResult{}, err
	}
	if !applied {
		return datastore.CategoryAncestorProjectionMaintenanceResult{}, datastore.ErrConflict
	}
	return datastore.CategoryAncestorProjectionMaintenanceResult{ProgressSaved: true}, nil
}

func (s *scyllaDatastore) categoryAncestorNamespaceUID(ctx context.Context, namespace string) (gocql.UUID, error) {
	var uid gocql.UUID
	err := s.session.Session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", namespace).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&uid)
	if errors.Is(err, gocql.ErrNotFound) {
		return gocql.UUID{}, datastore.ErrNotFound
	}
	if err != nil {
		return gocql.UUID{}, err
	}
	if uid == (gocql.UUID{}) {
		return gocql.UUID{}, datastore.ErrRepairRequired
	}
	var authoritativeName string
	err = s.session.Session.Query("SELECT name FROM namespaces_by_uid WHERE uid=?", uid).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&authoritativeName)
	if errors.Is(err, gocql.ErrNotFound) {
		return gocql.UUID{}, datastore.ErrNotFound
	}
	if err != nil {
		return gocql.UUID{}, err
	}
	if authoritativeName != namespace {
		return gocql.UUID{}, datastore.ErrRepairRequired
	}
	return uid, nil
}

func categoryAncestorNamespaceStateID(namespace string) string {
	return "namespace:" + namespace
}

func (s *scyllaDatastore) loadCategoryAncestorRecoveryState(ctx context.Context, id string) (categoryAncestorRecoveryState, bool, error) {
	var state categoryAncestorRecoveryState
	var namespace *string
	var namespaceUID *gocql.UUID
	var ready *bool
	err := s.session.Session.Query(
		"SELECT namespace,namespace_uid,epoch,revision,phase,paging_state,ready FROM "+categoryAncestorRecoveryTable+" WHERE id=?",
		id,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(
		&namespace, &namespaceUID, &state.Epoch, &state.Revision, &state.Phase, &state.Page, &ready,
	)
	if errors.Is(err, gocql.ErrNotFound) {
		return categoryAncestorRecoveryState{}, false, nil
	}
	if err != nil {
		return categoryAncestorRecoveryState{}, false, err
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
		return categoryAncestorRecoveryState{}, false, datastore.ErrRepairRequired
	}
	return state, true, nil
}

func (s *scyllaDatastore) loadCategoryAncestorNamespaceState(ctx context.Context, namespace string) (categoryAncestorRecoveryState, bool, error) {
	state, found, err := s.loadCategoryAncestorRecoveryState(ctx, categoryAncestorNamespaceStateID(namespace))
	if err == nil && found && state.Namespace != namespace {
		return categoryAncestorRecoveryState{}, false, datastore.ErrRepairRequired
	}
	if err == nil && found && state.Phase != "authority" && state.Phase != "complete" {
		return categoryAncestorRecoveryState{}, false, datastore.ErrRepairRequired
	}
	return state, found, err
}

func (s *scyllaDatastore) insertCategoryAncestorNamespaceState(
	ctx context.Context,
	namespace string,
	namespaceUID gocql.UUID,
	epoch, revision string,
) (bool, error) {
	return s.session.Session.Query(
		"INSERT INTO "+categoryAncestorRecoveryTable+" (id,namespace,namespace_uid,epoch,revision,phase,paging_state,ready) VALUES (?,?,?,?,?,'authority',null,false) IF NOT EXISTS",
		categoryAncestorNamespaceStateID(namespace), namespace, namespaceUID, epoch, revision,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

func (s *scyllaDatastore) ensureCategoryAncestorNamespaceState(
	ctx context.Context,
	namespace string,
	namespaceUID gocql.UUID,
) (categoryAncestorRecoveryState, error) {
	for range categoryAncestorRecoveryStateTries {
		state, found, err := s.loadCategoryAncestorNamespaceState(ctx, namespace)
		if err != nil {
			return categoryAncestorRecoveryState{}, err
		}
		if !found {
			epoch, revision := uuid.NewString(), uuid.NewString()
			applied, err := s.insertCategoryAncestorNamespaceState(ctx, namespace, namespaceUID, epoch, revision)
			if err != nil {
				return categoryAncestorRecoveryState{}, err
			}
			if applied {
				return categoryAncestorRecoveryState{
					ID: categoryAncestorNamespaceStateID(namespace), Namespace: namespace, NamespaceUID: namespaceUID,
					Epoch: epoch, Revision: revision, Phase: "authority",
				}, nil
			}
			continue
		}
		if state.NamespaceUID == namespaceUID {
			return state, nil
		}
		epoch, revision := uuid.NewString(), uuid.NewString()
		applied, err := s.session.Session.Query(
			"UPDATE "+categoryAncestorRecoveryTable+" SET namespace=?,namespace_uid=?,epoch=?,revision=?,phase='authority',paging_state=null,ready=false WHERE id=? IF revision=?",
			namespace, namespaceUID, epoch, revision, state.ID, state.Revision,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return categoryAncestorRecoveryState{}, err
		}
		if applied {
			return categoryAncestorRecoveryState{
				ID: state.ID, Namespace: namespace, NamespaceUID: namespaceUID,
				Epoch: epoch, Revision: revision, Phase: "authority",
			}, nil
		}
	}
	return categoryAncestorRecoveryState{}, datastore.ErrConflict
}

func (s *scyllaDatastore) invalidateCategoryAncestorNamespaceState(ctx context.Context, namespace string) error {
	namespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if errors.Is(err, datastore.ErrNotFound) {
		// Catalog writes tolerate a missing Namespace row; a Namespace created
		// later starts with not-ready state until a sweep covers its categories.
		return nil
	}
	if err != nil {
		return err
	}
	for range categoryAncestorRecoveryStateTries {
		state, err := s.ensureCategoryAncestorNamespaceState(ctx, namespace, namespaceUID)
		if err != nil {
			return err
		}
		epoch, revision := uuid.NewString(), uuid.NewString()
		applied, err := s.session.Session.Query(
			"UPDATE "+categoryAncestorRecoveryTable+" SET epoch=?,revision=?,phase='authority',paging_state=null,ready=false WHERE id=? IF revision=?",
			epoch, revision, state.ID, state.Revision,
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

func (s *scyllaDatastore) ensureCategoryAncestorGlobalState(ctx context.Context) (categoryAncestorRecoveryState, error) {
	for range categoryAncestorRecoveryStateTries {
		state, found, err := s.loadCategoryAncestorRecoveryState(ctx, categoryAncestorRecoveryGlobalID)
		if err != nil {
			return categoryAncestorRecoveryState{}, err
		}
		if found {
			return state, nil
		}
		epoch, revision := uuid.NewString(), uuid.NewString()
		_, err = s.session.Session.Query(
			"INSERT INTO "+categoryAncestorRecoveryTable+" (id,epoch,revision,phase,paging_state,ready) VALUES (?,?,?,'prepare',null,false) IF NOT EXISTS",
			categoryAncestorRecoveryGlobalID, epoch, revision,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return categoryAncestorRecoveryState{}, err
		}
	}
	return categoryAncestorRecoveryState{}, datastore.ErrConflict
}

func (s *scyllaDatastore) maintainCategoryAncestorNamespacePage(
	ctx context.Context,
	global categoryAncestorRecoveryState,
	pageSize int,
) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	var result datastore.CategoryAncestorProjectionMaintenanceResult
	iter := s.session.Session.Query("SELECT uid,name FROM namespaces_by_uid").
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	type namespaceRow struct {
		UID  gocql.UUID `db:"uid"`
		Name string     `db:"name"`
	}
	namespaces := make([]namespaceRow, 0, pageSize)
	var row namespaceRow
	for range pageSize {
		if !iter.Scan(&row.UID, &row.Name) {
			break
		}
		namespaces = append(namespaces, row)
		row = namespaceRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryAncestorGlobalState(ctx, global)
		}
		return result, err
	}
	for _, namespace := range namespaces {
		if namespace.Name == "" || namespace.UID == (gocql.UUID{}) {
			return result, datastore.ErrRepairRequired
		}
		namespaceState, err := s.ensureCategoryAncestorNamespaceState(ctx, namespace.Name, namespace.UID)
		if err != nil {
			return result, err
		}
		if namespaceState.Epoch != global.Epoch {
			revision := uuid.NewString()
			applied, err := s.session.Session.Query(
				"UPDATE "+categoryAncestorRecoveryTable+" SET epoch=?,revision=?,phase='authority',paging_state=null,ready=false WHERE id=? IF revision=? AND namespace_uid=?",
				global.Epoch, revision, namespaceState.ID, namespaceState.Revision, namespace.UID,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			if err != nil {
				return result, err
			}
			if !applied {
				return result, datastore.ErrConflict
			}
			namespaceState.Epoch = global.Epoch
			namespaceState.Revision = revision
			namespaceState.Phase = "authority"
			namespaceState.Page = nil
			namespaceState.Ready = false
		}
		if namespaceState.Phase == "complete" && len(namespaceState.Page) == 0 {
			continue
		}
		pageResult, err := s.maintainCategoryAncestorNamespace(ctx, namespace.Name, namespace.UID, global.Epoch, pageSize)
		result.Scanned += pageResult.Scanned
		result.Repaired += pageResult.Repaired
		result.Conflicts += pageResult.Conflicts
		if err != nil {
			return result, err
		}
		return result, nil
	}
	phase := "namespaces"
	done := len(next) == 0
	if done {
		phase = categoryAncestorPhaseIndex
	}
	applied, err := s.saveCategoryAncestorGlobalProgress(ctx, global, phase, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	return result, nil
}

func (s *scyllaDatastore) maintainCategoryAncestorNamespace(
	ctx context.Context,
	namespace string,
	namespaceUID gocql.UUID,
	cycleEpoch string,
	pageSize int,
) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	var result datastore.CategoryAncestorProjectionMaintenanceResult
	state, err := s.ensureCategoryAncestorNamespaceState(ctx, namespace, namespaceUID)
	if err != nil {
		return result, err
	}
	if state.Epoch != cycleEpoch {
		revision := uuid.NewString()
		applied, err := s.session.Session.Query(
			"UPDATE "+categoryAncestorRecoveryTable+" SET epoch=?,revision=?,phase='authority',paging_state=null,ready=false WHERE id=? IF revision=? AND namespace_uid=?",
			cycleEpoch, revision, state.ID, state.Revision, namespaceUID,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return result, err
		}
		if !applied {
			return result, datastore.ErrConflict
		}
		state.Epoch = cycleEpoch
		state.Revision = revision
		state.Page = nil
		state.Ready = false
	}
	iter := s.session.Session.Query("SELECT uid FROM category_taxonomies_by_namespace WHERE namespace=?", namespace).
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(state.Page).Prefetch(0).Iter()
	uids := make([]gocql.UUID, 0, pageSize)
	var uid gocql.UUID
	for range pageSize {
		if !iter.Scan(&uid) {
			break
		}
		uids = append(uids, uid)
		uid = gocql.UUID{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err = iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryAncestorNamespaceState(ctx, state)
		}
		return result, err
	}
	for _, categoryUID := range uids {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Scanned++
		category, err := s.GetCategoryTaxonomy(ctx, categoryUID.String())
		if errors.Is(err, datastore.ErrNotFound) {
			retired, retiredErr := translationTargetUIDRetired(ctx, s.session.Session, "CategoryTaxonomy", categoryUID)
			if retiredErr != nil {
				return result, retiredErr
			}
			if retired {
				continue
			}
			result.Conflicts++
			return result, datastore.ErrRepairRequired
		}
		if err != nil {
			return result, err
		}
		if category.Namespace != namespace {
			result.Conflicts++
			return result, datastore.ErrRepairRequired
		}
		rows, err := categoryAncestorRowsFor(category)
		if err != nil {
			return result, err
		}
		if len(rows) > 0 {
			result.Repaired++
		}
		if err := s.syncCategoryAncestorRows(ctx, category, rows, nil); err != nil {
			return result, err
		}
	}
	currentNamespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if err != nil {
		return result, err
	}
	if currentNamespaceUID != namespaceUID {
		return result, datastore.ErrConflict
	}
	applied, err := s.saveCategoryAncestorNamespaceProgress(ctx, state, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	return result, nil
}

func (s *scyllaDatastore) maintainCategoryAncestorIndexPage(
	ctx context.Context,
	global categoryAncestorRecoveryState,
	pageSize int,
) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	var result datastore.CategoryAncestorProjectionMaintenanceResult
	iter := s.session.Session.Query(
		"SELECT namespace,ancestor,depth,descendant,descendant_uid,resource_version FROM category_ancestor_index",
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	rows := make([]categoryAncestorRecoveryIndexRow, 0, pageSize)
	var row categoryAncestorRecoveryIndexRow
	for range pageSize {
		if !iter.Scan(
			&row.Namespace,
			&row.Ancestor,
			&row.Depth,
			&row.Descendant,
			&row.DescendantUID,
			&row.ResourceVersion,
		) {
			break
		}
		rows = append(rows, row)
		row = categoryAncestorRecoveryIndexRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryAncestorGlobalState(ctx, global)
		}
		return result, err
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Scanned++
		repaired, err := s.reconcileCategoryAncestorIndexRow(ctx, row)
		if err != nil {
			if errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrRepairRequired) {
				result.Conflicts++
			}
			return result, err
		}
		if repaired {
			result.Repaired++
		}
	}
	phase := "index"
	done := len(next) == 0
	if done {
		phase = categoryAncestorPhaseReady
	}
	applied, err := s.saveCategoryAncestorGlobalProgress(ctx, global, phase, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	result.SweepDone = done
	return result, nil
}

func (s *scyllaDatastore) maintainCategoryAncestorReadyPage(
	ctx context.Context,
	global categoryAncestorRecoveryState,
	pageSize int,
) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	var result datastore.CategoryAncestorProjectionMaintenanceResult
	iter := s.session.Session.Query("SELECT uid,name FROM namespaces_by_uid").
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(global.Page).Prefetch(0).Iter()
	type namespaceRow struct {
		UID  gocql.UUID `db:"uid"`
		Name string     `db:"name"`
	}
	namespaces := make([]namespaceRow, 0, pageSize)
	var row namespaceRow
	for range pageSize {
		if !iter.Scan(&row.UID, &row.Name) {
			break
		}
		namespaces = append(namespaces, row)
		row = namespaceRow{}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			return result, s.resetCategoryAncestorGlobalState(ctx, global)
		}
		return result, err
	}
	for _, namespace := range namespaces {
		if namespace.Name == "" || namespace.UID == (gocql.UUID{}) {
			return result, datastore.ErrRepairRequired
		}
		state, found, err := s.loadCategoryAncestorNamespaceState(ctx, namespace.Name)
		if err != nil {
			return result, err
		}
		if !found || state.NamespaceUID != namespace.UID || state.Epoch != global.Epoch ||
			state.Phase != "complete" || len(state.Page) != 0 {
			continue
		}
		applied, err := s.session.Session.Query(
			"UPDATE "+categoryAncestorRecoveryTable+" SET revision=?,ready=true WHERE id=? IF revision=? AND epoch=? AND namespace_uid=?",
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
	phase := categoryAncestorPhaseReady
	done := len(next) == 0
	if done {
		phase = categoryAncestorPhasePrepare
	}
	applied, err := s.saveCategoryAncestorGlobalProgress(ctx, global, phase, next)
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	result.SweepDone = done
	return result, nil
}

func (s *scyllaDatastore) reconcileCategoryAncestorIndexRow(
	ctx context.Context,
	row categoryAncestorRecoveryIndexRow,
) (bool, error) {
	if row.Namespace == "" || row.Ancestor == "" || row.Descendant == "" ||
		row.DescendantUID == (gocql.UUID{}) || row.ResourceVersion == "" {
		return false, datastore.ErrRepairRequired
	}
	category, err := s.GetCategoryTaxonomy(ctx, row.DescendantUID.String())
	if errors.Is(err, datastore.ErrNotFound) {
		retired, retiredErr := translationTargetUIDRetired(ctx, s.session.Session, "CategoryTaxonomy", row.DescendantUID)
		if retiredErr != nil {
			return false, retiredErr
		}
		if !retired {
			return false, datastore.ErrRepairRequired
		}
		return s.deleteCategoryAncestorIndexRecord(ctx, row)
	}
	if err != nil {
		return false, err
	}
	if category.Namespace != row.Namespace || category.Name != row.Descendant {
		return s.deleteCategoryAncestorIndexRecord(ctx, row)
	}
	expected, err := categoryAncestorRowsFor(category)
	if err != nil {
		return false, err
	}
	for _, candidate := range expected {
		if candidate.Ancestor == row.Ancestor && candidate.Depth == int(row.Depth) {
			if row.ResourceVersion == category.ResourceVersion {
				return false, nil
			}
			if compareResourceVersions(row.ResourceVersion, category.ResourceVersion) > 0 {
				return false, datastore.ErrRepairRequired
			}
			return true, s.upsertCategoryAncestorRow(
				ctx, category.Namespace, candidate.Ancestor, candidate.Depth, category.Name,
				mustParseUUID(category.UID), category.ResourceVersion,
			)
		}
	}
	return s.deleteCategoryAncestorIndexRecord(ctx, row)
}

func (s *scyllaDatastore) deleteCategoryAncestorIndexRecord(
	ctx context.Context,
	row categoryAncestorRecoveryIndexRow,
) (bool, error) {
	applied, err := s.session.Session.Query(
		"DELETE FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=? IF descendant_uid=? AND resource_version=?",
		row.Namespace, row.Ancestor, row.Depth, row.Descendant, row.DescendantUID, row.ResourceVersion,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	return applied, err
}

func (s *scyllaDatastore) saveCategoryAncestorGlobalProgress(
	ctx context.Context,
	state categoryAncestorRecoveryState,
	phase string,
	page []byte,
) (bool, error) {
	return s.session.Session.Query(
		"UPDATE "+categoryAncestorRecoveryTable+" SET revision=?,phase=?,paging_state=? WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), phase, page, state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

func (s *scyllaDatastore) saveCategoryAncestorNamespaceProgress(
	ctx context.Context,
	state categoryAncestorRecoveryState,
	page []byte,
) (bool, error) {
	phase := "authority"
	if len(page) == 0 {
		phase = "complete"
	}
	return s.session.Session.Query(
		"UPDATE "+categoryAncestorRecoveryTable+" SET revision=?,phase=?,paging_state=?,ready=false WHERE id=? IF revision=? AND epoch=? AND namespace_uid=?",
		uuid.NewString(), phase, page, state.ID, state.Revision, state.Epoch, state.NamespaceUID,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

func (s *scyllaDatastore) resetCategoryAncestorNamespaceState(ctx context.Context, state categoryAncestorRecoveryState) error {
	_, err := s.session.Session.Query(
		"UPDATE "+categoryAncestorRecoveryTable+" SET epoch=?,revision=?,phase='authority',paging_state=null,ready=false WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), uuid.NewString(), state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) resetCategoryAncestorGlobalState(ctx context.Context, state categoryAncestorRecoveryState) error {
	_, err := s.session.Session.Query(
		"UPDATE "+categoryAncestorRecoveryTable+" SET epoch=?,revision=?,phase=?,paging_state=null WHERE id=? IF revision=? AND epoch=?",
		uuid.NewString(), uuid.NewString(), categoryAncestorPhasePrepare, state.ID, state.Revision, state.Epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	return datastore.ErrConflict
}

func categoryAncestorInvalidPagingState(err error) bool {
	var protocolErr interface {
		GetCode() int
		GetMessage() string
	}
	if !errors.As(err, &protocolErr) || protocolErr.GetCode() != gocql.ErrCodeInvalid {
		return false
	}
	message := strings.ToLower(protocolErr.GetMessage())
	return strings.Contains(message, "paging state") || strings.Contains(message, "paging cursor")
}

var (
	_ datastore.CategoryAncestorIndexReadiness               = (*scyllaDatastore)(nil)
	_ datastore.CategoryAncestorProjectionMaintenanceCapable = (*scyllaDatastore)(nil)
)
