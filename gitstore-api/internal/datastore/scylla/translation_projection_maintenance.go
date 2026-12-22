// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const (
	translationIndexDiscoveryPageSize = 4
	translationIndexRepairPageSize    = 8
)

var translationIndexDiscoveryPhases = [...]struct {
	name      string
	statement string
}{
	{"namespaces", "SELECT uid FROM namespaces_by_uid"},
	{"sources", "SELECT namespace_uid FROM translations_by_key"},
	{"reservations", "SELECT namespace_uid,index_kind FROM translation_index_reservations_by_token"},
	{"namespace_cells", "SELECT namespace_uid FROM translations_by_namespace"},
	{"name_cells", "SELECT namespace_uid FROM translation_dependents_by_target_name"},
	{"uid_cells", "SELECT namespace_uid FROM translation_dependents_by_target_uid"},
}

func (s *scyllaDatastore) TranslationProjectionMaintenanceStore() datastore.TranslationProjectionMaintenanceStore {
	return s
}

// MaintainTranslationProjections discovers namespace lifetimes independently
// of Translation index anchors, then advances bounded index and positive-only
// native variant recovery. Target coverage turns still require an enforceable
// fleet-wide writer compatibility fence, which does not yet exist. Neither
// discovery nor saved target audit progress excludes older writers.
func (s *scyllaDatastore) MaintainTranslationProjections(ctx context.Context) (bool, error) {
	finished, indexErr := s.maintainTranslationIndexProjections(ctx)
	positiveErr := s.maintainTranslationVariantPositiveRecovery(ctx)
	return finished, errors.Join(indexErr, positiveErr)
}

func (s *scyllaDatastore) maintainTranslationIndexProjections(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var version, phase string
	var page []byte
	err := s.session.Session.Query(
		"SELECT version,phase,paging_state FROM translation_index_repair_discovery_by_id WHERE id='sweep'",
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &phase, &page)
	if errors.Is(err, gocql.ErrNotFound) {
		_, err = s.session.Session.Query(
			"INSERT INTO translation_index_repair_discovery_by_id (id,version,phase) VALUES ('sweep',?,'namespaces') IF NOT EXISTS",
			uuid.NewString(),
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		return false, err
	}
	if err != nil {
		return false, err
	}
	id, parseErr := uuid.Parse(version)
	if parseErr != nil || id.String() != version || len(page) > 32<<10 {
		return false, datastore.ErrRepairRequired
	}
	index := -1
	for i := range translationIndexDiscoveryPhases {
		if translationIndexDiscoveryPhases[i].name == phase {
			index = i
			break
		}
	}
	if index < 0 {
		return false, datastore.ErrRepairRequired
	}
	iter := s.session.Session.Query(translationIndexDiscoveryPhases[index].statement).
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(translationIndexDiscoveryPageSize).
		PageState(page).Prefetch(0).Iter()
	var owner gocql.UUID
	var indexKind datastore.TranslationIndexKind
	dest := []any{&owner}
	if phase == "reservations" {
		dest = append(dest, &indexKind)
	}
	scanned := 0
	seen := make(map[gocql.UUID]struct{}, translationIndexDiscoveryPageSize)
	var turnErr error
	for iter.Scan(dest...) {
		if err := ctx.Err(); err != nil {
			turnErr = errors.Join(turnErr, err)
			break
		}
		scanned++
		if scanned > translationIndexDiscoveryPageSize {
			break
		}
		if phase == "reservations" && !datastore.IsTranslationSourceIndex(indexKind) {
			continue
		}
		if owner == (gocql.UUID{}) {
			turnErr = errors.Join(turnErr, datastore.ErrRepairRequired)
			continue
		}
		if _, exists := seen[owner]; exists {
			continue
		}
		seen[owner] = struct{}{}
		if _, err := s.RepairTranslationAuditTurn(ctx, owner.String(), translationIndexRepairPageSize); err != nil {
			turnErr = errors.Join(turnErr, fmt.Errorf("repair Translation indexes for namespace %s: %w", owner, err))
		}
	}
	next := append([]byte(nil), iter.PageState()...)
	closeErr := iter.Close()
	if closeErr != nil {
		return false, errors.Join(turnErr, closeErr)
	}
	if ctx.Err() != nil {
		return false, errors.Join(turnErr, ctx.Err())
	}
	if scanned > translationIndexDiscoveryPageSize || len(next) > 32<<10 {
		return false, errors.Join(turnErr, datastore.ErrRepairRequired)
	}
	finished := false
	if len(next) == 0 {
		index++
		if index == len(translationIndexDiscoveryPhases) {
			index = 0
			finished = true
		}
		phase = translationIndexDiscoveryPhases[index].name
	}
	applied, err := s.session.Session.Query(
		"UPDATE translation_index_repair_discovery_by_id SET version=?,phase=?,paging_state=? WHERE id='sweep' IF version=?",
		uuid.NewString(), phase, next, version,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return false, errors.Join(turnErr, err)
	}
	return finished && applied, turnErr
}

var _ datastore.TranslationProjectionMaintenanceCapable = (*scyllaDatastore)(nil)
