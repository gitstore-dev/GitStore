// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

type productDirtyRawDeleteFixture struct {
	*productDirtyRoundTestStore
	t              *testing.T
	snapshotValue  productCoverageSnapshot
	authority      bool
	nameClaim      bool
	uidClaim       bool
	deleteAfter    productDriftPhase
	deleteTarget   string
	scanned        []productDriftPhase
	rawDeleteFired bool
	replayCalls    int
}

func (s *productDirtyRawDeleteFixture) snapshot(context.Context) (productCoverageSnapshot, error) {
	return s.snapshotValue, nil
}

func (s *productDirtyRawDeleteFixture) scan(_ context.Context, progress productDriftProgress) ([]byte, error) {
	s.t.Helper()
	switch progress.phase {
	case productDriftAuthority:
		require.True(s.t, s.authority, "authority row must be present when its baseline page scans")
	case productDriftNames:
		require.True(s.t, s.nameClaim, "name claim must be present when its baseline page scans")
	case productDriftUIDs:
		require.True(s.t, s.uidClaim, "UID claim must be present when its baseline page scans")
	default:
		s.t.Fatalf("unexpected baseline scan phase %d", progress.phase)
	}
	s.scanned = append(s.scanned, progress.phase)
	if progress.phase == s.deleteAfter {
		// Model a deletion in memory after its baseline page scans. This
		// fixture leaves the managed dirty intent/revision unchanged.
		switch s.deleteTarget {
		case "authority":
			s.authority = false
		case "name":
			s.nameClaim = false
		case "UID":
			s.uidClaim = false
		default:
			s.t.Fatalf("unexpected raw delete target %q", s.deleteTarget)
		}
		s.rawDeleteFired = true
	}
	return nil, nil
}

func (s *productDirtyRawDeleteFixture) replay(context.Context, productDirtyReplayProgress) (bool, error) {
	s.replayCalls++
	return true, nil
}

func TestProductDirtyRetainedCertificateNeedsNewSweepAfterMockedDeletion(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	for _, test := range []struct {
		name        string
		target      string
		deleteAfter productDriftPhase
	}{
		{name: "authority after authority page", target: "authority", deleteAfter: productDriftAuthority},
		{name: "name claim after name page", target: "name", deleteAfter: productDriftNames},
		{name: "UID claim after UID page", target: "UID", deleteAfter: productDriftUIDs},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := &productDirtyRawDeleteFixture{
				productDirtyRoundTestStore: &productDirtyRoundTestStore{},
				t:                          t,
				snapshotValue:              snapshot,
				authority:                  true,
				nameClaim:                  true,
				uidClaim:                   true,
				deleteAfter:                test.deleteAfter,
				deleteTarget:               test.target,
			}

			// Exercise the state machine with an in-memory counterexample:
			// each simulated deletion follows its corresponding scan.
			for range 5 {
				require.NoError(t, advanceProductDirtyRoundStep(t.Context(), fixture))
			}
			require.True(t, fixture.rawDeleteFired)
			require.Equal(t, []productDriftPhase{
				productDriftAuthority, productDriftNames, productDriftUIDs,
			}, fixture.scanned)
			require.Equal(t, snapshot, fixture.snapshotValue,
				"the fixture leaves the mocked revision snapshot unchanged")
			switch test.target {
			case "authority":
				require.False(t, fixture.authority)
			case "name":
				require.False(t, fixture.nameClaim)
			case "UID":
				require.False(t, fixture.uidClaim)
			}
			require.Equal(t, productDirtyRoundCertified, fixture.progress.phase)
			require.Equal(t, snapshot, fixture.progress.through)
			require.Equal(t, snapshot, fixture.progress.start)
			// The unchanged snapshot is fixture construction, not evidence
			// about native CQL, CDC, or a change barrier.
			require.Zero(t, fixture.replayCalls, "the unchanged fixture snapshot opens no replay range")

			scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{
				phase: productDriftScanned, epoch: 1, completed: 1,
			}}
			_, err := readFreshProductDirtyCertificate(t.Context(), &productDirtyScanFreshness{}, scan,
				func() (time.Duration, error) { return 0, nil },
				func(ctx context.Context) (productCoverageSnapshot, error) {
					return readProductDirtyCertificate(ctx, fixture)
				})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
				"a retained candidate is not a new process-local sweep")
		})
	}
}
