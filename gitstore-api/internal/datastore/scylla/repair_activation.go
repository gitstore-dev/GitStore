// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func (s *ProjectionRepairService) requireProductAlphaActivation(ctx context.Context) error {
	if s == nil || s.store == nil {
		return errors.New("projection repair service is not initialized")
	}
	return s.store.RequireProductAlphaActivation(ctx)
}

func (s *scyllaProjectionRepairStore) RequireProductAlphaActivation(ctx context.Context) error {
	if s == nil || s.session.Session == nil {
		return errors.New("projection repair store is not initialized")
	}
	store := scyllaProductAlphaActivationStore{store: &scyllaDatastore{session: s.session, keyspace: s.keyspace}}
	return requireProjectionRepairActivation(ctx, s.keyspace, store.read)
}

func requireProjectionRepairActivation(ctx context.Context, keyspace string, read func(context.Context) ([]byte, bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, exists, err := read(ctx)
	if err != nil {
		return fmt.Errorf("scylla projection repair: read Product activation marker: %w", err)
	}
	if !exists {
		return fmt.Errorf("scylla projection repair: persisted coordinated Product activation marker is missing: %w", datastore.ErrRepairRequired)
	}
	var marker productAlphaMarker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return fmt.Errorf("scylla projection repair: corrupt Product activation marker: %w", errors.Join(datastore.ErrRepairRequired, err))
	}
	if marker.Mode != productAlphaCoordinatedMode || marker.Active != keyspace ||
		marker.Protocol != productAlphaProtocol || !productAlphaKeyspaceName.MatchString(marker.Active) {
		return fmt.Errorf("scylla projection repair: incompatible Product activation mode or keyspace: %w", datastore.ErrRepairRequired)
	}
	// Coordination persists this exact encoding; duplicate or unknown fields
	// must not turn a damaged marker into permission to mutate the keyspace.
	expected, err := json.Marshal(marker)
	if err != nil || !bytes.Equal(raw, expected) {
		return fmt.Errorf("scylla projection repair: corrupt Product activation marker: %w", datastore.ErrRepairRequired)
	}
	return nil
}
