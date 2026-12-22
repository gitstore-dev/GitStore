// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type productOperationFixture struct {
	durable   productListingRepairOperation
	owner     string
	epoch     int64
	gate      string
	listed    bool
	late      func()
	timeout   bool
	completed bool
	retireErr error
	pending   bool
}

func productOperationForTest() productListingRepairOperation {
	return productListingRepairOperation{
		ID: uuid.NewString(), NamespaceUID: uuid.NewString(), Epoch: 1,
		RetiredGate: mustRepairUUID(uuid.NewString()), Phase: "prepared",
		Resource: AuthoritativeResource{Kind: "Product", Namespace: "ns", Name: "p",
			UID: uuid.NewString(), ResourceVersion: "rv-1", CreationTimestamp: time.Unix(100, 0).UTC()},
	}
}

func (s *productOperationFixture) saveProductListingOperation(_ context.Context, op productListingRepairOperation) error {
	s.durable = op
	return nil
}
func (s *productOperationFixture) markProductListingOperation(_ context.Context, op productListingRepairOperation, before, after string) error {
	if !sameProductListingOperation(s.durable, op) || s.durable.Phase != before {
		return datastore.ErrConflict
	}
	s.durable.Phase = after
	return nil
}
func (s *productOperationFixture) reserveProductListingOperation(_ context.Context, op productListingRepairOperation) error {
	if !sameProductListingOperation(s.durable, op) || s.owner != "" || s.pending || s.epoch != op.Epoch-1 {
		return datastore.ErrConflict
	}
	s.owner, s.epoch = op.ID, op.Epoch
	s.pending = true
	return nil
}
func (s *productOperationFixture) insertProductListingOperation(_ context.Context, op productListingRepairOperation) (bool, error) {
	previous := ""
	if op.PreviousGate != nil {
		previous = op.PreviousGate.String()
	}
	if s.gate != previous {
		return false, datastore.ErrConflict
	}
	s.gate = op.ID
	s.late = func() {
		if s.gate == op.ID && !s.listed {
			s.listed = true
		}
	}
	if s.timeout {
		return false, context.DeadlineExceeded
	}
	s.late()
	return true, nil
}
func (s *productOperationFixture) retireProductListingGate(_ context.Context, op productListingRepairOperation) error {
	if s.retireErr != nil {
		return s.retireErr
	}
	if !sameProductListingOperation(s.durable, op) ||
		(s.pending && s.owner != op.ID) || (s.owner != "" && s.owner != op.ID) {
		return datastore.ErrRepairRequired
	}
	s.gate = op.RetiredGate.String()
	return nil
}
func (s *productOperationFixture) releaseProductListingOperation(_ context.Context, op productListingRepairOperation) error {
	if s.gate != op.RetiredGate.String() {
		return datastore.ErrRepairRequired
	}
	if s.owner != "" && s.owner != op.ID {
		return datastore.ErrConflict
	}
	s.owner, s.epoch = "", op.Epoch
	s.pending = false
	return nil
}
func (s *productOperationFixture) completeProductListingOperation(context.Context, productListingRepairOperation) error {
	s.completed = true
	return nil
}

func TestProductListingOperationTimeoutAndDelayedAckCannotMutateAfterRecovery(t *testing.T) {
	for _, arrivedBeforeRecovery := range []bool{false, true} {
		t.Run(map[bool]string{false: "unarrived request", true: "lost acknowledgement"}[arrivedBeforeRecovery], func(t *testing.T) {
			op := productOperationForTest()
			s := &productOperationFixture{durable: op, timeout: true}
			_, err := runProductListingOperation(t.Context(), op, s, func(context.Context) error { return nil })
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Equal(t, op.ID, s.owner)
			require.False(t, s.completed)
			if arrivedBeforeRecovery {
				s.late()
			}
			require.NoError(t, recoverProductListingOperation(t.Context(), op, s))
			require.Empty(t, s.owner)
			require.True(t, s.completed)
			s.listed = false // A competing writer deletes after the namespace release.
			s.late()
			require.False(t, s.listed, "the old insertion must not resurrect the row")
		})
	}
}

func TestProductListingOperationCrashAfterAtomicOwnerClaimRecovers(t *testing.T) {
	op := productOperationForTest()
	s := &productOperationFixture{durable: op}
	require.NoError(t, s.reserveProductListingOperation(t.Context(), op))
	require.Equal(t, op.ID, s.owner, "reservation never has nil ownership")
	require.NoError(t, recoverProductListingOperation(t.Context(), op, s))
	require.Empty(t, s.owner)
	require.Equal(t, op.RetiredGate.String(), s.gate)
	_, err := s.insertProductListingOperation(t.Context(), op)
	require.ErrorIs(t, err, datastore.ErrConflict, "a delayed gate claim cannot reopen the retired permission")
}

func TestProductListingOperationCrashBeforeOwnerClaimRevokesDelayedReservation(t *testing.T) {
	op := productOperationForTest()
	s := &productOperationFixture{durable: op}
	require.NoError(t, recoverProductListingOperation(t.Context(), op, s))
	require.ErrorIs(t, s.reserveProductListingOperation(t.Context(), op), datastore.ErrConflict)
}

func TestProductListingOperationStaleOwnerAndAlteredBindingFailClosed(t *testing.T) {
	op := productOperationForTest()
	s := &productOperationFixture{durable: op, owner: uuid.NewString(), epoch: op.Epoch}
	require.ErrorIs(t, recoverProductListingOperation(t.Context(), op, s), datastore.ErrRepairRequired)
	require.NotEmpty(t, s.owner)
	require.False(t, s.completed)
	s.owner = op.ID
	for _, change := range []func(*productListingRepairOperation){
		func(o *productListingRepairOperation) { o.NamespaceUID = uuid.NewString() },
		func(o *productListingRepairOperation) { o.Resource.ResourceVersion = "new-rv" },
		func(o *productListingRepairOperation) {
			o.Resource.CreationTimestamp = o.Resource.CreationTimestamp.Add(time.Millisecond)
		},
		func(o *productListingRepairOperation) { o.Resource.UID = uuid.NewString() },
	} {
		changed := op
		change(&changed)
		require.ErrorIs(t, recoverProductListingOperation(t.Context(), changed, s), datastore.ErrRepairRequired)
		require.Equal(t, op.ID, s.owner)
	}
}

func TestProductListingOperationUnknownGateRevocationDoesNotReleaseOwner(t *testing.T) {
	op := productOperationForTest()
	s := &productOperationFixture{durable: op, owner: op.ID, epoch: op.Epoch,
		retireErr: errors.New("serial reconciliation unavailable")}
	require.ErrorContains(t, recoverProductListingOperation(t.Context(), op, s), "serial reconciliation unavailable")
	require.Equal(t, op.ID, s.owner)
	require.False(t, s.completed)
	s.retireErr = nil
	require.NoError(t, recoverProductListingOperation(t.Context(), op, s))
}

func TestProductListingOperationRejectsReusedRetirementGate(t *testing.T) {
	op := productOperationForTest()
	op.PreviousGate = new(gocql.UUID)
	*op.PreviousGate = op.RetiredGate
	require.False(t, validProductListingOperation(op))
}

func TestProductListingOperationNeverStealsLegacyOwnerlessPendingFence(t *testing.T) {
	op := productOperationForTest()
	s := &productOperationFixture{durable: op, epoch: op.Epoch, pending: true}
	require.ErrorIs(t, recoverProductListingOperation(t.Context(), op, s), datastore.ErrRepairRequired)
	require.True(t, s.pending)
	require.Empty(t, s.owner)
	require.False(t, s.completed)
}

func TestProductListingOperationValidatesAuthorityOnlyAfterOwnedReservation(t *testing.T) {
	op := productOperationForTest()
	s := &productOperationFixture{durable: op}
	applied, err := runProductListingOperation(t.Context(), op, s, func(context.Context) error {
		require.Equal(t, op.ID, s.owner)
		require.Equal(t, "reserved", s.durable.Phase)
		return datastore.ErrConflict
	})
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Empty(t, s.owner)
	require.Nil(t, s.late)
	require.True(t, s.completed)
}
