// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/gocql/gocql"
	"github.com/google/uuid"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

const (
	categoryTaxonomyLocatorRecoveryTable = "category_taxonomy_locator_recovery_by_id"
	categoryTaxonomyNameClaimTable       = "category_taxonomy_name_claims_by_key"
	categoryTaxonomyUIDClaimTable        = "category_taxonomy_uid_claims_by_uid"
	categoryTaxonomyLocatorRecoveryID    = "global"

	categoryTaxonomyLocatorPhaseAuthority  = "authority"
	categoryTaxonomyLocatorPhaseNames      = "name_locators"
	categoryTaxonomyLocatorPhaseUIDs       = "uid_locators"
	categoryTaxonomyLocatorPhaseNameClaims = "name_claims"
	categoryTaxonomyLocatorPhaseUIDClaims  = "uid_claims"
	categoryTaxonomyLocatorPhaseReady      = "ready"
)

var errCategoryTaxonomyFenceRepairRequired = errors.New("CategoryTaxonomy reconciliation requires repair")

type categoryTaxonomyLocatorRecoveryState struct {
	ID       string
	Epoch    string
	Revision string
	Phase    string
	Page     []byte
	Ready    bool
}

type categoryTaxonomyLocatorAuthorityRow struct {
	Namespace          string
	Name               string
	UID                gocql.UUID
	CreationTimestamp  time.Time
	TranslationRetired bool
}

type categoryTaxonomyNameClaim struct {
	Namespace         string
	Name              string
	UID               gocql.UUID
	CreationTimestamp time.Time
	SeenEpoch         string
}

type categoryTaxonomyUIDClaim struct {
	Namespace         string
	UID               gocql.UUID
	CreationTimestamp time.Time
	SeenEpoch         string
}

type categoryTaxonomyNameLocator struct {
	Namespace         string
	Name              string
	UID               gocql.UUID
	CreationTimestamp time.Time
}

type categoryTaxonomyUIDLocator struct {
	Namespace         string
	UID               gocql.UUID
	CreationTimestamp time.Time
}

func (s *scyllaDatastore) CategoryTaxonomyLocatorMaintenanceStore() datastore.CategoryTaxonomyLocatorMaintenanceStore {
	return s
}

func (s *scyllaDatastore) CategoryTaxonomyLocatorsReady(ctx context.Context) (bool, error) {
	state, found, err := s.loadCategoryTaxonomyLocatorRecoveryState(ctx)
	if err != nil || !found {
		return false, err
	}
	return state.Ready, nil
}

func (s *scyllaDatastore) requireCategoryTaxonomyLocatorsReady(ctx context.Context) error {
	ready, err := s.CategoryTaxonomyLocatorsReady(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: CategoryTaxonomy identity claims are not fully reconciled", datastore.ErrProjectionNotReady)
	}
	return nil
}

func (s *scyllaDatastore) MaintainCategoryTaxonomyLocators(
	ctx context.Context,
	pageSize int,
) (datastore.CategoryTaxonomyLocatorMaintenanceResult, error) {
	var result datastore.CategoryTaxonomyLocatorMaintenanceResult
	if pageSize < 1 {
		return result, fmt.Errorf("category taxonomy locator maintenance page size must be positive")
	}
	state, err := s.ensureCategoryTaxonomyLocatorRecoveryState(ctx)
	if err != nil {
		return result, err
	}
	if state.Phase == categoryTaxonomyLocatorPhaseReady {
		applied, saveErr := s.saveCategoryTaxonomyLocatorProgress(
			ctx, state, categoryTaxonomyLocatorPhaseAuthority, nil, state.Ready, uuid.NewString(),
		)
		if saveErr != nil {
			return result, saveErr
		}
		if !applied {
			return result, datastore.ErrConflict
		}
		state, _, err = s.loadCategoryTaxonomyLocatorRecoveryState(ctx)
		if err != nil {
			return result, err
		}
	}

	var next []byte
	switch state.Phase {
	case categoryTaxonomyLocatorPhaseAuthority:
		next, result.Scanned, result.Repaired, err = s.maintainCategoryTaxonomyAuthorityPage(ctx, state, pageSize)
	case categoryTaxonomyLocatorPhaseNames:
		next, result.Scanned, result.Repaired, err = s.maintainCategoryTaxonomyNameLocatorPage(ctx, state, pageSize)
	case categoryTaxonomyLocatorPhaseUIDs:
		next, result.Scanned, result.Repaired, err = s.maintainCategoryTaxonomyUIDLocatorPage(ctx, state, pageSize)
	case categoryTaxonomyLocatorPhaseNameClaims:
		next, result.Scanned, result.Repaired, err = s.maintainCategoryTaxonomyNameClaimPage(ctx, state, pageSize)
	case categoryTaxonomyLocatorPhaseUIDClaims:
		next, result.Scanned, result.Repaired, err = s.maintainCategoryTaxonomyUIDClaimPage(ctx, state, pageSize)
	default:
		return result, fmt.Errorf("unknown category taxonomy locator recovery phase %q", state.Phase)
	}
	if err != nil {
		if categoryAncestorInvalidPagingState(err) {
			applied, resetErr := s.resetCategoryTaxonomyLocatorRecovery(ctx, state)
			if resetErr != nil {
				return result, resetErr
			}
			if !applied {
				return result, datastore.ErrConflict
			}
			result.ProgressSaved = true
			return result, nil
		}
		if errors.Is(err, datastore.ErrRepairRequired) {
			applied, gateErr := s.saveCategoryTaxonomyLocatorProgress(
				ctx, state, state.Phase, state.Page, false, "",
			)
			if gateErr != nil {
				return result, errors.Join(err, gateErr)
			}
			if !applied {
				return result, errors.Join(err, datastore.ErrConflict)
			}
			result.ProgressSaved = true
		}
		if errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrRepairRequired) {
			result.Conflicts++
		}
		return result, err
	}

	nextPhase := state.Phase
	if len(next) == 0 {
		switch state.Phase {
		case categoryTaxonomyLocatorPhaseAuthority:
			nextPhase = categoryTaxonomyLocatorPhaseNames
		case categoryTaxonomyLocatorPhaseNames:
			nextPhase = categoryTaxonomyLocatorPhaseUIDs
		case categoryTaxonomyLocatorPhaseUIDs:
			nextPhase = categoryTaxonomyLocatorPhaseNameClaims
		case categoryTaxonomyLocatorPhaseNameClaims:
			nextPhase = categoryTaxonomyLocatorPhaseUIDClaims
		case categoryTaxonomyLocatorPhaseUIDClaims:
			nextPhase = categoryTaxonomyLocatorPhaseReady
		}
	}
	ready := state.Ready || nextPhase == categoryTaxonomyLocatorPhaseReady
	applied, err := s.saveCategoryTaxonomyLocatorProgress(ctx, state, nextPhase, next, ready, "")
	if err != nil {
		return result, err
	}
	if !applied {
		return result, datastore.ErrConflict
	}
	result.ProgressSaved = true
	result.SweepDone = nextPhase == categoryTaxonomyLocatorPhaseReady
	return result, nil
}

func (s *scyllaDatastore) loadCategoryTaxonomyLocatorRecoveryState(
	ctx context.Context,
) (categoryTaxonomyLocatorRecoveryState, bool, error) {
	var state categoryTaxonomyLocatorRecoveryState
	state.ID = categoryTaxonomyLocatorRecoveryID
	err := s.session.Session.Query(
		"SELECT epoch,revision,phase,paging_state,ready FROM "+categoryTaxonomyLocatorRecoveryTable+" WHERE id=?",
		categoryTaxonomyLocatorRecoveryID,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(
		&state.Epoch, &state.Revision, &state.Phase, &state.Page, &state.Ready,
	)
	if errors.Is(err, gocql.ErrNotFound) {
		return state, false, nil
	}
	return state, err == nil, err
}

func (s *scyllaDatastore) ensureCategoryTaxonomyLocatorRecoveryState(
	ctx context.Context,
) (categoryTaxonomyLocatorRecoveryState, error) {
	state, found, err := s.loadCategoryTaxonomyLocatorRecoveryState(ctx)
	if err != nil || found {
		return state, err
	}
	_, err = s.session.Session.Query(
		"INSERT INTO "+categoryTaxonomyLocatorRecoveryTable+" (id,epoch,revision,phase,paging_state,ready) VALUES (?,?,?,?,?,?) IF NOT EXISTS",
		categoryTaxonomyLocatorRecoveryID, uuid.NewString(), uuid.NewString(),
		categoryTaxonomyLocatorPhaseAuthority, nil, false,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return state, err
	}
	state, _, err = s.loadCategoryTaxonomyLocatorRecoveryState(ctx)
	return state, err
}

func (s *scyllaDatastore) saveCategoryTaxonomyLocatorProgress(
	ctx context.Context,
	state categoryTaxonomyLocatorRecoveryState,
	phase string,
	page []byte,
	ready bool,
	epoch string,
) (bool, error) {
	if epoch == "" {
		epoch = state.Epoch
	}
	return s.session.Session.Query(
		"UPDATE "+categoryTaxonomyLocatorRecoveryTable+" SET epoch=?,revision=?,phase=?,paging_state=?,ready=? WHERE id=? IF revision=? AND epoch=? AND phase=?",
		epoch, uuid.NewString(), phase, page, ready, state.ID, state.Revision, state.Epoch, state.Phase,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

func (s *scyllaDatastore) resetCategoryTaxonomyLocatorRecovery(
	ctx context.Context,
	state categoryTaxonomyLocatorRecoveryState,
) (bool, error) {
	return s.saveCategoryTaxonomyLocatorProgress(
		ctx, state, categoryTaxonomyLocatorPhaseAuthority, nil, state.Ready, uuid.NewString(),
	)
}

func (s *scyllaDatastore) maintainCategoryTaxonomyAuthorityPage(
	ctx context.Context,
	state categoryTaxonomyLocatorRecoveryState,
	pageSize int,
) ([]byte, int, int, error) {
	iter := s.session.Session.Query(
		"SELECT namespace,name,uid,creation_timestamp,translation_retired FROM category_taxonomies_by_namespace",
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(state.Page).Prefetch(0).Iter()
	rows := make([]categoryTaxonomyLocatorAuthorityRow, 0, pageSize)
	for range pageSize {
		var row categoryTaxonomyLocatorAuthorityRow
		if !iter.Scan(&row.Namespace, &row.Name, &row.UID, &row.CreationTimestamp, &row.TranslationRetired) {
			break
		}
		rows = append(rows, row)
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, 0, 0, err
	}
	repaired := 0
	for _, row := range rows {
		changed, err := s.reconcileCategoryTaxonomyAuthority(ctx, row, state.Epoch)
		if err != nil {
			return nil, len(rows), repaired, fmt.Errorf("reconcile CategoryTaxonomy authority %s/%s: %w", row.Namespace, row.UID, err)
		}
		if changed {
			repaired++
		}
	}
	return next, len(rows), repaired, nil
}

func (s *scyllaDatastore) maintainCategoryTaxonomyNameLocatorPage(
	ctx context.Context,
	state categoryTaxonomyLocatorRecoveryState,
	pageSize int,
) ([]byte, int, int, error) {
	iter := s.session.Session.Query(
		"SELECT namespace,name,uid,creation_timestamp FROM category_taxonomies_by_name",
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(state.Page).Prefetch(0).Iter()
	rows := make([]categoryTaxonomyNameLocator, 0, pageSize)
	for range pageSize {
		var row categoryTaxonomyNameLocator
		if !iter.Scan(&row.Namespace, &row.Name, &row.UID, &row.CreationTimestamp) {
			break
		}
		rows = append(rows, row)
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, 0, 0, err
	}
	repaired := 0
	for _, row := range rows {
		changed, err := s.reconcileCategoryTaxonomyNameLocator(ctx, row, state.Epoch)
		if err != nil {
			return nil, len(rows), repaired, fmt.Errorf("reconcile CategoryTaxonomy name locator %s/%s: %w", row.Namespace, row.Name, err)
		}
		if changed {
			repaired++
		}
	}
	return next, len(rows), repaired, nil
}

func (s *scyllaDatastore) maintainCategoryTaxonomyUIDLocatorPage(
	ctx context.Context,
	state categoryTaxonomyLocatorRecoveryState,
	pageSize int,
) ([]byte, int, int, error) {
	iter := s.session.Session.Query(
		"SELECT uid,namespace,creation_timestamp FROM category_taxonomies_by_uid",
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(state.Page).Prefetch(0).Iter()
	rows := make([]categoryTaxonomyUIDLocator, 0, pageSize)
	for range pageSize {
		var row categoryTaxonomyUIDLocator
		if !iter.Scan(&row.UID, &row.Namespace, &row.CreationTimestamp) {
			break
		}
		rows = append(rows, row)
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, 0, 0, err
	}
	repaired := 0
	for _, row := range rows {
		changed, err := s.reconcileCategoryTaxonomyUIDLocator(ctx, row, state.Epoch)
		if err != nil {
			return nil, len(rows), repaired, fmt.Errorf("reconcile CategoryTaxonomy UID locator %s: %w", row.UID, err)
		}
		if changed {
			repaired++
		}
	}
	return next, len(rows), repaired, nil
}

func (s *scyllaDatastore) maintainCategoryTaxonomyNameClaimPage(
	ctx context.Context,
	state categoryTaxonomyLocatorRecoveryState,
	pageSize int,
) ([]byte, int, int, error) {
	iter := s.session.Session.Query(
		"SELECT namespace,name,uid,creation_timestamp,seen_epoch FROM " + categoryTaxonomyNameClaimTable,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(state.Page).Prefetch(0).Iter()
	rows := make([]categoryTaxonomyNameClaim, 0, pageSize)
	for range pageSize {
		var row categoryTaxonomyNameClaim
		if !iter.Scan(&row.Namespace, &row.Name, &row.UID, &row.CreationTimestamp, &row.SeenEpoch) {
			break
		}
		rows = append(rows, row)
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, 0, 0, err
	}
	repaired := 0
	for _, row := range rows {
		changed, err := s.reconcileCategoryTaxonomyNameClaim(ctx, row, state.Epoch)
		if err != nil {
			return nil, len(rows), repaired, fmt.Errorf("reconcile CategoryTaxonomy name claim %s/%s: %w", row.Namespace, row.Name, err)
		}
		if changed {
			repaired++
		}
	}
	return next, len(rows), repaired, nil
}

func (s *scyllaDatastore) maintainCategoryTaxonomyUIDClaimPage(
	ctx context.Context,
	state categoryTaxonomyLocatorRecoveryState,
	pageSize int,
) ([]byte, int, int, error) {
	iter := s.session.Session.Query(
		"SELECT uid,namespace,creation_timestamp,seen_epoch FROM " + categoryTaxonomyUIDClaimTable,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(state.Page).Prefetch(0).Iter()
	rows := make([]categoryTaxonomyUIDClaim, 0, pageSize)
	for range pageSize {
		var row categoryTaxonomyUIDClaim
		if !iter.Scan(&row.UID, &row.Namespace, &row.CreationTimestamp, &row.SeenEpoch) {
			break
		}
		rows = append(rows, row)
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, 0, 0, err
	}
	repaired := 0
	for _, row := range rows {
		changed, err := s.reconcileCategoryTaxonomyUIDClaim(ctx, row, state.Epoch)
		if err != nil {
			return nil, len(rows), repaired, fmt.Errorf("reconcile CategoryTaxonomy UID claim %s: %w", row.UID, err)
		}
		if changed {
			repaired++
		}
	}
	return next, len(rows), repaired, nil
}

func (s *scyllaDatastore) reconcileCategoryTaxonomyAuthority(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
	epoch string,
) (bool, error) {
	if row.Namespace == "" || row.Name == "" || row.UID == (gocql.UUID{}) || row.CreationTimestamp.IsZero() {
		return false, datastore.ErrRepairRequired
	}
	if row.TranslationRetired {
		retired, err := translationTargetUIDRetired(ctx, s.session.Session, "CategoryTaxonomy", row.UID)
		if err != nil {
			return false, err
		}
		if !retired {
			return false, datastore.ErrRepairRequired
		}
		changed, err := s.withCategoryTaxonomyNamespaceFences(ctx, []string{row.Namespace}, func() (bool, error) {
			return s.retireCategoryTaxonomyIdentity(ctx, row)
		})
		if err != nil {
			return false, fmt.Errorf("fenced retirement reconciliation: %w", err)
		}
		return changed, nil
	}
	nameClaim, err := s.loadCategoryTaxonomyNameClaim(ctx, row.Namespace, row.Name)
	if err != nil {
		return false, err
	}
	uidClaim, err := s.loadCategoryTaxonomyUIDClaim(ctx, row.UID)
	if err != nil {
		return false, err
	}
	namespaces := []string{row.Namespace}
	if nameClaim != nil {
		namespaces = append(namespaces, nameClaim.Namespace)
	}
	if uidClaim != nil {
		namespaces = append(namespaces, uidClaim.Namespace)
	}
	changed, err := s.withCategoryTaxonomyNamespaceFences(ctx, namespaces, func() (bool, error) {
		current, found, retired, err := s.readCategoryTaxonomyIdentity(ctx, row.Namespace, row.CreationTimestamp, row.UID)
		if err != nil {
			return false, err
		}
		if !found || retired || current.Name != row.Name {
			return false, nil
		}
		return s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, current, epoch, namespaces...)
	})
	if err != nil {
		return false, fmt.Errorf("fenced identity reconciliation: %w", err)
	}
	return changed, nil
}

func (s *scyllaDatastore) ensureCategoryTaxonomyIdentityClaimsAndLocators(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
	epoch string,
	lockedNamespaces ...string,
) (bool, error) {
	changed := false
	nameClaim, err := s.loadCategoryTaxonomyNameClaim(ctx, row.Namespace, row.Name)
	if err != nil {
		return false, err
	}
	uidClaim, err := s.loadCategoryTaxonomyUIDClaim(ctx, row.UID)
	if err != nil {
		return false, err
	}
	if nameClaim != nil && !sameCategoryTaxonomyNameClaim(*nameClaim, row) {
		live, err := s.categoryTaxonomyClaimIdentityLive(ctx, nameClaim.Namespace, nameClaim.CreationTimestamp, nameClaim.UID)
		if err != nil {
			return false, err
		}
		if live {
			return false, fmt.Errorf("%w: CategoryTaxonomy name claim conflicts with a live authoritative row", datastore.ErrRepairRequired)
		}
		if err := s.releaseCategoryTaxonomyNameClaim(ctx, *nameClaim); err != nil {
			return false, err
		}
		changed = true
	}
	if uidClaim != nil && !sameCategoryTaxonomyUIDClaim(*uidClaim, row) {
		if !categoryTaxonomyNamespaceIncluded(lockedNamespaces, uidClaim.Namespace) {
			return false, datastore.ErrConflict
		}
		live, err := s.categoryTaxonomyClaimIdentityLive(ctx, uidClaim.Namespace, uidClaim.CreationTimestamp, uidClaim.UID)
		if err != nil {
			return false, err
		}
		if live {
			return false, fmt.Errorf("%w: CategoryTaxonomy UID claim conflicts with a live authoritative row", datastore.ErrRepairRequired)
		}
		if err := s.releaseCategoryTaxonomyUIDClaim(ctx, *uidClaim); err != nil {
			return false, err
		}
		changed = true
	}
	nameAdded, err := s.ensureCategoryTaxonomyNameClaim(ctx, row, epoch)
	if err != nil {
		return false, err
	}
	uidAdded, err := s.ensureCategoryTaxonomyUIDClaim(ctx, row, epoch)
	if err != nil {
		return false, err
	}
	changed = changed || nameAdded || uidAdded
	nameChanged, err := s.upsertCategoryTaxonomyNameLocator(ctx, row)
	if err != nil {
		return false, err
	}
	uidChanged, err := s.upsertCategoryTaxonomyUIDLocator(ctx, row)
	if err != nil {
		return false, err
	}
	return changed || nameChanged || uidChanged, nil
}

func sameCategoryTaxonomyNameClaim(claim categoryTaxonomyNameClaim, row categoryTaxonomyLocatorAuthorityRow) bool {
	return claim.Namespace == row.Namespace && claim.Name == row.Name && claim.UID == row.UID &&
		claim.CreationTimestamp.Equal(row.CreationTimestamp)
}

func sameCategoryTaxonomyUIDClaim(claim categoryTaxonomyUIDClaim, row categoryTaxonomyLocatorAuthorityRow) bool {
	return claim.Namespace == row.Namespace && claim.UID == row.UID &&
		claim.CreationTimestamp.Equal(row.CreationTimestamp)
}

func categoryTaxonomyNamespaceIncluded(namespaces []string, namespace string) bool {
	for _, candidate := range namespaces {
		if candidate == namespace {
			return true
		}
	}
	return false
}

func (s *scyllaDatastore) loadCategoryTaxonomyNameClaim(
	ctx context.Context,
	namespace, name string,
) (*categoryTaxonomyNameClaim, error) {
	var claim categoryTaxonomyNameClaim
	claim.Namespace, claim.Name = namespace, name
	err := s.session.Session.Query(
		"SELECT uid,creation_timestamp,seen_epoch FROM "+categoryTaxonomyNameClaimTable+" WHERE namespace=? AND name=?",
		namespace, name,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&claim.UID, &claim.CreationTimestamp, &claim.SeenEpoch)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &claim, nil
}

func (s *scyllaDatastore) loadCategoryTaxonomyUIDClaim(
	ctx context.Context,
	uid gocql.UUID,
) (*categoryTaxonomyUIDClaim, error) {
	var claim categoryTaxonomyUIDClaim
	claim.UID = uid
	err := s.session.Session.Query(
		"SELECT namespace,creation_timestamp,seen_epoch FROM "+categoryTaxonomyUIDClaimTable+" WHERE uid=?",
		uid,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&claim.Namespace, &claim.CreationTimestamp, &claim.SeenEpoch)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &claim, nil
}

func (s *scyllaDatastore) claimCategoryTaxonomyName(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
) error {
	applied, err := s.session.Session.Query(
		"INSERT INTO "+categoryTaxonomyNameClaimTable+" (namespace,name,uid,creation_timestamp,seen_epoch) VALUES (?,?,?,?,?) IF NOT EXISTS",
		row.Namespace, row.Name, row.UID, row.CreationTimestamp, "",
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("%w: CategoryTaxonomy name %s/%s is already claimed", datastore.ErrAlreadyExists, row.Namespace, row.Name)
	}
	return nil
}

func (s *scyllaDatastore) claimCategoryTaxonomyUID(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
) error {
	applied, err := s.session.Session.Query(
		"INSERT INTO "+categoryTaxonomyUIDClaimTable+" (uid,namespace,creation_timestamp,seen_epoch) VALUES (?,?,?,?) IF NOT EXISTS",
		row.UID, row.Namespace, row.CreationTimestamp, "",
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("%w: CategoryTaxonomy uid %s is already claimed", datastore.ErrAlreadyExists, row.UID)
	}
	return nil
}

func (s *scyllaDatastore) assertCategoryTaxonomyClaims(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
) error {
	nameClaim, err := s.loadCategoryTaxonomyNameClaim(ctx, row.Namespace, row.Name)
	if err != nil {
		return err
	}
	uidClaim, err := s.loadCategoryTaxonomyUIDClaim(ctx, row.UID)
	if err != nil {
		return err
	}
	if nameClaim == nil || !sameCategoryTaxonomyNameClaim(*nameClaim, row) ||
		uidClaim == nil || !sameCategoryTaxonomyUIDClaim(*uidClaim, row) {
		return fmt.Errorf("%w: CategoryTaxonomy identity claims are not ready", datastore.ErrRepairRequired)
	}
	return nil
}

func (s *scyllaDatastore) ensureCategoryTaxonomyNameClaim(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
	epoch string,
) (bool, error) {
	previous := map[string]any{}
	applied, err := s.session.Session.Query(
		"INSERT INTO "+categoryTaxonomyNameClaimTable+" (namespace,name,uid,creation_timestamp,seen_epoch) VALUES (?,?,?,?,?) IF NOT EXISTS",
		row.Namespace, row.Name, row.UID, row.CreationTimestamp, epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(previous)
	if err != nil {
		return false, err
	}
	if applied {
		return true, nil
	}
	if previousUID, ok := previous["uid"].(gocql.UUID); ok && previousUID == row.UID {
		if previousCreated, ok := previous["creation_timestamp"].(time.Time); ok && previousCreated.Equal(row.CreationTimestamp) {
			applied, err := s.session.Session.Query(
				"UPDATE "+categoryTaxonomyNameClaimTable+" SET seen_epoch=? WHERE namespace=? AND name=? IF uid=? AND creation_timestamp=?",
				epoch, row.Namespace, row.Name, row.UID, row.CreationTimestamp,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			if err == nil && !applied {
				return false, datastore.ErrConflict
			}
			return false, err
		}
	}
	return false, fmt.Errorf("%w: CategoryTaxonomy name claim has a different identity", datastore.ErrRepairRequired)
}

func (s *scyllaDatastore) ensureCategoryTaxonomyUIDClaim(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
	epoch string,
) (bool, error) {
	previous := map[string]any{}
	applied, err := s.session.Session.Query(
		"INSERT INTO "+categoryTaxonomyUIDClaimTable+" (uid,namespace,creation_timestamp,seen_epoch) VALUES (?,?,?,?) IF NOT EXISTS",
		row.UID, row.Namespace, row.CreationTimestamp, epoch,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(previous)
	if err != nil {
		return false, err
	}
	if applied {
		return true, nil
	}
	if previousNamespace, ok := previous["namespace"].(string); ok && previousNamespace == row.Namespace {
		if previousCreated, ok := previous["creation_timestamp"].(time.Time); ok && previousCreated.Equal(row.CreationTimestamp) {
			applied, err := s.session.Session.Query(
				"UPDATE "+categoryTaxonomyUIDClaimTable+" SET seen_epoch=? WHERE uid=? IF namespace=? AND creation_timestamp=?",
				epoch, row.UID, row.Namespace, row.CreationTimestamp,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			if err == nil && !applied {
				return false, datastore.ErrConflict
			}
			return false, err
		}
	}
	return false, fmt.Errorf("%w: CategoryTaxonomy UID claim has a different identity", datastore.ErrRepairRequired)
}

func (s *scyllaDatastore) upsertCategoryTaxonomyNameLocator(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
) (bool, error) {
	for range 3 {
		var current categoryTaxonomyNameLocator
		current.Namespace, current.Name = row.Namespace, row.Name
		err := s.session.Session.Query(
			"SELECT uid,creation_timestamp FROM category_taxonomies_by_name WHERE namespace=? AND name=?",
			row.Namespace, row.Name,
		).WithContext(ctx).Consistency(gocql.Quorum).Scan(&current.UID, &current.CreationTimestamp)
		if errors.Is(err, gocql.ErrNotFound) {
			applied, err := s.session.Session.Query(
				"INSERT INTO category_taxonomies_by_name (namespace,name,uid,creation_timestamp) VALUES (?,?,?,?) IF NOT EXISTS",
				row.Namespace, row.Name, row.UID, row.CreationTimestamp,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			if err != nil {
				return false, err
			}
			if applied {
				return true, nil
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if current.UID == row.UID && current.CreationTimestamp.Equal(row.CreationTimestamp) {
			return false, nil
		}
		live, err := s.categoryTaxonomyClaimIdentityLive(ctx, row.Namespace, current.CreationTimestamp, current.UID)
		if err != nil {
			return false, err
		}
		if live {
			return false, fmt.Errorf("%w: CategoryTaxonomy name locator conflicts with a live authoritative row", datastore.ErrRepairRequired)
		}
		applied, err := s.session.Session.Query(
			"UPDATE category_taxonomies_by_name SET uid=?,creation_timestamp=? WHERE namespace=? AND name=? IF uid=? AND creation_timestamp=?",
			row.UID, row.CreationTimestamp, row.Namespace, row.Name, current.UID, current.CreationTimestamp,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return false, err
		}
		if applied {
			return true, nil
		}
	}
	return false, datastore.ErrConflict
}

func (s *scyllaDatastore) upsertCategoryTaxonomyUIDLocator(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
) (bool, error) {
	for range 3 {
		var current categoryTaxonomyUIDLocator
		current.UID = row.UID
		err := s.session.Session.Query(
			"SELECT namespace,creation_timestamp FROM category_taxonomies_by_uid WHERE uid=?",
			row.UID,
		).WithContext(ctx).Consistency(gocql.Quorum).Scan(&current.Namespace, &current.CreationTimestamp)
		if errors.Is(err, gocql.ErrNotFound) {
			applied, err := s.session.Session.Query(
				"INSERT INTO category_taxonomies_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?) IF NOT EXISTS",
				row.UID, row.Namespace, row.CreationTimestamp,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			if err != nil {
				return false, err
			}
			if applied {
				return true, nil
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if current.Namespace == row.Namespace && current.CreationTimestamp.Equal(row.CreationTimestamp) {
			return false, nil
		}
		live, err := s.categoryTaxonomyClaimIdentityLive(ctx, current.Namespace, current.CreationTimestamp, row.UID)
		if err != nil {
			return false, err
		}
		if live {
			return false, fmt.Errorf("%w: CategoryTaxonomy UID locator conflicts with a live authoritative row", datastore.ErrRepairRequired)
		}
		applied, err := s.session.Session.Query(
			"UPDATE category_taxonomies_by_uid SET namespace=?,creation_timestamp=? WHERE uid=? IF namespace=? AND creation_timestamp=?",
			row.Namespace, row.CreationTimestamp, row.UID, current.Namespace, current.CreationTimestamp,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return false, err
		}
		if applied {
			return true, nil
		}
	}
	return false, datastore.ErrConflict
}

func (s *scyllaDatastore) readCategoryTaxonomyIdentity(
	ctx context.Context,
	namespace string,
	created time.Time,
	uid gocql.UUID,
) (categoryTaxonomyLocatorAuthorityRow, bool, bool, error) {
	var row categoryTaxonomyLocatorAuthorityRow
	row.Namespace, row.CreationTimestamp, row.UID = namespace, created, uid
	err := s.session.Session.Query(
		"SELECT name,translation_retired FROM category_taxonomies_by_namespace WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace, created, uid,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&row.Name, &row.TranslationRetired)
	if errors.Is(err, gocql.ErrNotFound) {
		return row, false, false, nil
	}
	if err != nil {
		return row, false, false, err
	}
	if row.TranslationRetired {
		retired, err := translationTargetUIDRetired(ctx, s.session.Session, "CategoryTaxonomy", uid)
		if err != nil {
			return row, false, false, err
		}
		if !retired {
			return row, false, true, datastore.ErrRepairRequired
		}
		return row, true, true, nil
	}
	return row, true, false, nil
}

func (s *scyllaDatastore) categoryTaxonomyClaimIdentityLive(
	ctx context.Context,
	namespace string,
	created time.Time,
	uid gocql.UUID,
) (bool, error) {
	_, found, retired, err := s.readCategoryTaxonomyIdentity(ctx, namespace, created, uid)
	return found && !retired, err
}

func (s *scyllaDatastore) reconcileCategoryTaxonomyNameLocator(
	ctx context.Context,
	locator categoryTaxonomyNameLocator,
	epoch string,
) (bool, error) {
	claim, err := s.loadCategoryTaxonomyNameClaim(ctx, locator.Namespace, locator.Name)
	if err != nil {
		return false, err
	}
	namespaces := []string{locator.Namespace}
	if claim != nil {
		namespaces = append(namespaces, claim.Namespace)
	}
	uids := []gocql.UUID{locator.UID}
	if claim != nil && claim.UID != locator.UID {
		uids = append(uids, claim.UID)
	}
	for _, uid := range uids {
		uidClaim, err := s.loadCategoryTaxonomyUIDClaim(ctx, uid)
		if err != nil {
			return false, err
		}
		if uidClaim != nil {
			namespaces = append(namespaces, uidClaim.Namespace)
		}
	}
	return s.withCategoryTaxonomyNamespaceFences(ctx, namespaces, func() (bool, error) {
		current, found, err := s.readCategoryTaxonomyNameLocator(ctx, locator.Namespace, locator.Name)
		if err != nil || !found {
			return false, err
		}
		claim, err := s.loadCategoryTaxonomyNameClaim(ctx, current.Namespace, current.Name)
		if err != nil {
			return false, err
		}
		if claim != nil {
			row, exists, retired, err := s.readCategoryTaxonomyIdentity(ctx, claim.Namespace, claim.CreationTimestamp, claim.UID)
			if err != nil {
				return false, err
			}
			if exists && !retired {
				return s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, row, epoch, namespaces...)
			}
			if err := s.releaseCategoryTaxonomyNameClaim(ctx, *claim); err != nil {
				return false, err
			}
		}
		row, exists, retired, err := s.readCategoryTaxonomyIdentity(ctx, current.Namespace, current.CreationTimestamp, current.UID)
		if err != nil {
			return false, err
		}
		if exists && !retired {
			return s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, row, epoch, namespaces...)
		}
		changed, err := s.deleteCategoryTaxonomyNameLocator(ctx, current)
		return changed, err
	})
}

func (s *scyllaDatastore) reconcileCategoryTaxonomyUIDLocator(
	ctx context.Context,
	locator categoryTaxonomyUIDLocator,
	epoch string,
) (bool, error) {
	claim, err := s.loadCategoryTaxonomyUIDClaim(ctx, locator.UID)
	if err != nil {
		return false, err
	}
	namespaces := []string{locator.Namespace}
	if claim != nil {
		namespaces = append(namespaces, claim.Namespace)
	}
	return s.withCategoryTaxonomyNamespaceFences(ctx, namespaces, func() (bool, error) {
		current, found, err := s.readCategoryTaxonomyUIDLocator(ctx, locator.UID)
		if err != nil || !found {
			return false, err
		}
		claim, err := s.loadCategoryTaxonomyUIDClaim(ctx, current.UID)
		if err != nil {
			return false, err
		}
		if claim != nil {
			row, exists, retired, err := s.readCategoryTaxonomyIdentity(ctx, claim.Namespace, claim.CreationTimestamp, claim.UID)
			if err != nil {
				return false, err
			}
			if exists && !retired {
				return s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, row, epoch, namespaces...)
			}
			if err := s.releaseCategoryTaxonomyUIDClaim(ctx, *claim); err != nil {
				return false, err
			}
		}
		row, exists, retired, err := s.readCategoryTaxonomyIdentity(ctx, current.Namespace, current.CreationTimestamp, current.UID)
		if err != nil {
			return false, err
		}
		if exists && !retired {
			return s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, row, epoch, namespaces...)
		}
		changed, err := s.deleteCategoryTaxonomyUIDLocator(ctx, current)
		return changed, err
	})
}

func (s *scyllaDatastore) reconcileCategoryTaxonomyNameClaim(
	ctx context.Context,
	claim categoryTaxonomyNameClaim,
	epoch string,
) (bool, error) {
	if claim.SeenEpoch == epoch {
		return false, nil
	}
	uidClaim, err := s.loadCategoryTaxonomyUIDClaim(ctx, claim.UID)
	if err != nil {
		return false, err
	}
	namespaces := []string{claim.Namespace}
	if uidClaim != nil {
		namespaces = append(namespaces, uidClaim.Namespace)
	}
	return s.withCategoryTaxonomyNamespaceFences(ctx, namespaces, func() (bool, error) {
		row, exists, retired, err := s.readCategoryTaxonomyIdentity(ctx, claim.Namespace, claim.CreationTimestamp, claim.UID)
		if err != nil {
			return false, err
		}
		if exists && !retired {
			changed, err := s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, row, epoch, namespaces...)
			return changed, err
		}
		if err := s.releaseCategoryTaxonomyNameClaim(ctx, claim); err != nil {
			return false, err
		}
		return true, nil
	})
}

func (s *scyllaDatastore) reconcileCategoryTaxonomyUIDClaim(
	ctx context.Context,
	claim categoryTaxonomyUIDClaim,
	epoch string,
) (bool, error) {
	if claim.SeenEpoch == epoch {
		return false, nil
	}
	return s.withCategoryTaxonomyNamespaceFences(ctx, []string{claim.Namespace}, func() (bool, error) {
		row, exists, retired, err := s.readCategoryTaxonomyIdentity(ctx, claim.Namespace, claim.CreationTimestamp, claim.UID)
		if err != nil {
			return false, err
		}
		if exists && !retired {
			changed, err := s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, row, epoch, claim.Namespace)
			return changed, err
		}
		if err := s.releaseCategoryTaxonomyUIDClaim(ctx, claim); err != nil {
			return false, err
		}
		return true, nil
	})
}

func (s *scyllaDatastore) retireCategoryTaxonomyIdentity(
	ctx context.Context,
	row categoryTaxonomyLocatorAuthorityRow,
) (bool, error) {
	changed := false
	nameClaim, err := s.loadCategoryTaxonomyNameClaim(ctx, row.Namespace, row.Name)
	if err != nil {
		return false, err
	}
	if nameClaim != nil && sameCategoryTaxonomyNameClaim(*nameClaim, row) {
		if err := s.releaseCategoryTaxonomyNameClaim(ctx, *nameClaim); err != nil {
			return false, err
		}
		changed = true
	}
	uidClaim, err := s.loadCategoryTaxonomyUIDClaim(ctx, row.UID)
	if err != nil {
		return false, err
	}
	if uidClaim != nil && sameCategoryTaxonomyUIDClaim(*uidClaim, row) {
		if err := s.releaseCategoryTaxonomyUIDClaim(ctx, *uidClaim); err != nil {
			return false, err
		}
		changed = true
	}
	nameChanged, err := s.deleteCategoryTaxonomyNameLocator(ctx, categoryTaxonomyNameLocator{
		Namespace: row.Namespace, Name: row.Name, UID: row.UID, CreationTimestamp: row.CreationTimestamp,
	})
	if err != nil {
		return false, err
	}
	uidChanged, err := s.deleteCategoryTaxonomyUIDLocator(ctx, categoryTaxonomyUIDLocator{
		Namespace: row.Namespace, UID: row.UID, CreationTimestamp: row.CreationTimestamp,
	})
	return changed || nameChanged || uidChanged, err
}

func (s *scyllaDatastore) releaseCategoryTaxonomyNameClaim(
	ctx context.Context,
	claim categoryTaxonomyNameClaim,
) error {
	if _, err := s.deleteCategoryTaxonomyNameLocator(ctx, categoryTaxonomyNameLocator{
		Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID, CreationTimestamp: claim.CreationTimestamp,
	}); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(
		"DELETE FROM "+categoryTaxonomyNameClaimTable+" WHERE namespace=? AND name=? IF uid=? AND creation_timestamp=?",
		claim.Namespace, claim.Name, claim.UID, claim.CreationTimestamp,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) releaseCategoryTaxonomyUIDClaim(
	ctx context.Context,
	claim categoryTaxonomyUIDClaim,
) error {
	if _, err := s.deleteCategoryTaxonomyUIDLocator(ctx, categoryTaxonomyUIDLocator{
		Namespace: claim.Namespace, UID: claim.UID, CreationTimestamp: claim.CreationTimestamp,
	}); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(
		"DELETE FROM "+categoryTaxonomyUIDClaimTable+" WHERE uid=? IF namespace=? AND creation_timestamp=?",
		claim.UID, claim.Namespace, claim.CreationTimestamp,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) readCategoryTaxonomyNameLocator(
	ctx context.Context,
	namespace, name string,
) (categoryTaxonomyNameLocator, bool, error) {
	var locator categoryTaxonomyNameLocator
	locator.Namespace, locator.Name = namespace, name
	err := s.session.Session.Query(
		"SELECT uid,creation_timestamp FROM category_taxonomies_by_name WHERE namespace=? AND name=?",
		namespace, name,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&locator.UID, &locator.CreationTimestamp)
	if errors.Is(err, gocql.ErrNotFound) {
		return locator, false, nil
	}
	return locator, err == nil, err
}

func (s *scyllaDatastore) readCategoryTaxonomyUIDLocator(
	ctx context.Context,
	uid gocql.UUID,
) (categoryTaxonomyUIDLocator, bool, error) {
	var locator categoryTaxonomyUIDLocator
	locator.UID = uid
	err := s.session.Session.Query(
		"SELECT namespace,creation_timestamp FROM category_taxonomies_by_uid WHERE uid=?",
		uid,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&locator.Namespace, &locator.CreationTimestamp)
	if errors.Is(err, gocql.ErrNotFound) {
		return locator, false, nil
	}
	return locator, err == nil, err
}

func (s *scyllaDatastore) deleteCategoryTaxonomyNameLocator(
	ctx context.Context,
	locator categoryTaxonomyNameLocator,
) (bool, error) {
	current, found, err := s.readCategoryTaxonomyNameLocator(ctx, locator.Namespace, locator.Name)
	if err != nil || !found {
		return false, err
	}
	if current.UID != locator.UID || !current.CreationTimestamp.Equal(locator.CreationTimestamp) {
		return false, nil
	}
	applied, err := s.session.Session.Query(
		"DELETE FROM category_taxonomies_by_name WHERE namespace=? AND name=? IF uid=? AND creation_timestamp=?",
		locator.Namespace, locator.Name, locator.UID, locator.CreationTimestamp,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return false, err
	}
	if !applied {
		return false, datastore.ErrConflict
	}
	return true, nil
}

func (s *scyllaDatastore) deleteCategoryTaxonomyUIDLocator(
	ctx context.Context,
	locator categoryTaxonomyUIDLocator,
) (bool, error) {
	current, found, err := s.readCategoryTaxonomyUIDLocator(ctx, locator.UID)
	if err != nil || !found {
		return false, err
	}
	if current.Namespace != locator.Namespace || !current.CreationTimestamp.Equal(locator.CreationTimestamp) {
		return false, nil
	}
	applied, err := s.session.Session.Query(
		"DELETE FROM category_taxonomies_by_uid WHERE uid=? IF namespace=? AND creation_timestamp=?",
		locator.UID, locator.Namespace, locator.CreationTimestamp,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return false, err
	}
	if !applied {
		return false, datastore.ErrConflict
	}
	return true, nil
}

func (s *scyllaDatastore) withCategoryTaxonomyNamespaceFences(
	ctx context.Context,
	namespaces []string,
	fn func() (bool, error),
) (bool, error) {
	unique := make(map[string]struct{}, len(namespaces))
	ordered := make([]string, 0, len(namespaces))
	for _, namespace := range namespaces {
		if namespace == "" {
			continue
		}
		if _, ok := unique[namespace]; ok {
			continue
		}
		unique[namespace] = struct{}{}
		ordered = append(ordered, namespace)
	}
	sort.Strings(ordered)
	var repairErr error
	var acquire func(int) (bool, error)
	acquire = func(index int) (bool, error) {
		if index == len(ordered) {
			return fn()
		}
		var changed bool
		err := s.withExistingNamespaceCatalogFence(ctx, ordered[index], true, func() error {
			var err error
			changed, err = acquire(index + 1)
			if errors.Is(err, datastore.ErrRepairRequired) {
				repairErr = err
				return errCategoryTaxonomyFenceRepairRequired
			}
			return err
		})
		return changed, err
	}
	changed, err := acquire(0)
	if errors.Is(err, errCategoryTaxonomyFenceRepairRequired) && repairErr != nil {
		if errors.Is(err, datastore.ErrRepairRequired) {
			return false, err
		}
		return false, repairErr
	}
	return changed, err
}

var (
	_ datastore.CategoryTaxonomyLocatorMaintenanceCapable = (*scyllaDatastore)(nil)
	_ datastore.CategoryTaxonomyLocatorMaintenanceStore   = (*scyllaDatastore)(nil)
	_ datastore.CategoryTaxonomyLocatorReadiness          = (*scyllaDatastore)(nil)
)
