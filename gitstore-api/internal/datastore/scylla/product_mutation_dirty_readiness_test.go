// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
)

type productDirtyReadinessTestStore struct {
	rounds        []productDirtyRound
	snapshotValue productCoverageSnapshot
	clock         int64
}

func (s *productDirtyReadinessTestStore) load(context.Context) (productDirtyRound, error) {
	current := s.rounds[0]
	if len(s.rounds) > 1 {
		s.rounds = s.rounds[1:]
	}
	return current, nil
}

func (s *productDirtyReadinessTestStore) snapshot(context.Context) (productCoverageSnapshot, error) {
	return s.snapshotValue, nil
}

func (s *productDirtyReadinessTestStore) now() int64 { return s.clock }
