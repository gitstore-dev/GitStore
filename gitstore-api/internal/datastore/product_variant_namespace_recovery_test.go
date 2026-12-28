// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type namespaceRecoveryFixture struct {
	ProductVariantNamespaceDiscoveryStore
	ProductVariantNamespaceStore
	page       *ProductVariantNamespaceFencePage
	owners     map[string]*ProductVariantNamespaceOperation
	lookupErr  map[string]error
	recoverErr map[string]error
	recovered  []string
}

func (s *namespaceRecoveryFixture) ListProductVariantNamespaceFences(context.Context, int, int, string) (*ProductVariantNamespaceFencePage, error) {
	return s.page, nil
}

func (s *namespaceRecoveryFixture) GetProductVariantNamespaceOperation(_ context.Context, uid string) (*ProductVariantNamespaceOperation, error) {
	return s.owners[uid], s.lookupErr[uid]
}

func (s *namespaceRecoveryFixture) RecoverProductVariantNamespaceOperation(_ context.Context, uid string, epoch int64, operationID string) error {
	owner := s.owners[uid]
	if owner == nil || owner.Epoch != epoch || owner.OperationID != operationID {
		return ErrConflict
	}
	s.recovered = append(s.recovered, uid)
	return s.recoverErr[uid]
}

func TestProductVariantNamespaceRecoveryPageRetainsHoldsAndRechecksOwnership(t *testing.T) {
	fixture := &namespaceRecoveryFixture{
		page:   &ProductVariantNamespaceFencePage{NextCursor: "next"},
		owners: make(map[string]*ProductVariantNamespaceOperation), lookupErr: make(map[string]error),
		recoverErr: make(map[string]error),
	}
	states := []string{"invalid", "opaque", "coordinating held", "new epoch", "wrong scope", "source conflict", "preparing", "recovering", "closed", "idle", "coordinating recovered", "coordinating corrupt"}
	for _, state := range states {
		uid := uuid.NewString()
		fixture.page.Items = append(fixture.page.Items, ProductVariantNamespaceFenceMetadata{
			NamespaceUID: uid, Epoch: 3, Pending: 1, Invalid: state == "invalid",
		})
		fixture.owners[uid] = &ProductVariantNamespaceOperation{
			Epoch: 3, OperationID: uuid.NewString(), Phase: ProductVariantNamespacePreparing,
			Source: ProductVariantUnstartedMutationClosure{NamespaceUID: uid},
		}
		switch state {
		case "opaque":
			fixture.lookupErr[uid] = ErrRepairRequired
		case "coordinating held", "coordinating recovered", "coordinating corrupt":
			fixture.owners[uid].Phase = ProductVariantNamespaceCoordinating
			if state == "coordinating held" {
				fixture.recoverErr[uid] = ErrProjectionNotReady
			} else if state == "coordinating corrupt" {
				fixture.recoverErr[uid] = ErrRepairRequired
			}
		case "new epoch":
			fixture.owners[uid].Epoch++
		case "wrong scope":
			fixture.owners[uid].Source.NamespaceUID = uuid.NewString()
		case "source conflict":
			fixture.recoverErr[uid] = ErrConflict
		case "recovering":
			fixture.owners[uid].Phase = ProductVariantNamespaceRecovering
		case "closed":
			fixture.owners[uid].Phase = ProductVariantNamespaceClosed
		case "idle":
			delete(fixture.owners, uid)
		}
	}
	result, err := RecoverProductVariantNamespaceFencePage(t.Context(), 0, len(states), "", fixture, fixture)
	require.NoError(t, err)
	require.Equal(t, "next", result.NextCursor, "held rows do not pin discovery progress")
	require.Len(t, result.Items, len(states))
	for index, expected := range []error{ErrRepairRequired, ErrRepairRequired, ErrProjectionNotReady, ErrConflict,
		ErrRepairRequired, ErrConflict, nil, nil, nil, nil, nil, ErrRepairRequired} {
		if expected != nil {
			require.ErrorIs(t, result.Items[index].Err, expected, states[index])
		} else {
			require.NoError(t, result.Items[index].Err, states[index])
		}
		require.Equal(t, index == 6 || index == 7 || index == 10, result.Items[index].Recovered, states[index])
	}
	require.Equal(t, []string{fixture.page.Items[2].NamespaceUID, fixture.page.Items[5].NamespaceUID,
		fixture.page.Items[6].NamespaceUID, fixture.page.Items[7].NamespaceUID,
		fixture.page.Items[10].NamespaceUID, fixture.page.Items[11].NamespaceUID}, fixture.recovered,
		"only serialized, same-epoch, same-scope owners may attempt proof-qualified closure")
}

func TestProductVariantNamespaceRecoveryPageDoesNotAdvanceIncompleteWork(t *testing.T) {
	uid := uuid.NewString()
	fixture := &namespaceRecoveryFixture{
		page: &ProductVariantNamespaceFencePage{Items: []ProductVariantNamespaceFenceMetadata{
			{NamespaceUID: uid, Epoch: 1, Pending: 1},
		}, NextCursor: "next"},
		lookupErr: map[string]error{uid: errors.New("transport unavailable")},
	}
	page, err := RecoverProductVariantNamespaceFencePage(t.Context(), 0, 1, "", fixture, fixture)
	require.ErrorContains(t, err, "transport unavailable")
	require.Nil(t, page, "transport failure must not produce saveable progress")
	fixture.lookupErr[uid] = context.DeadlineExceeded
	page, err = RecoverProductVariantNamespaceFencePage(t.Context(), 0, 1, "", fixture, fixture)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, page)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	page, err = RecoverProductVariantNamespaceFencePage(canceled, 0, 1, "", fixture, fixture)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, page)
	fixture.page.Items = append(fixture.page.Items, fixture.page.Items[0])
	page, err = RecoverProductVariantNamespaceFencePage(t.Context(), 0, 1, "", fixture, fixture)
	require.ErrorIs(t, err, ErrRepairRequired)
	require.Nil(t, page, "an over-limit page cannot be accepted as bounded work")
}

func TestProductVariantNamespaceRecoveryPageRetriesCoordinatingFailure(t *testing.T) {
	uid := uuid.NewString()
	fixture := &namespaceRecoveryFixture{
		page: &ProductVariantNamespaceFencePage{Items: []ProductVariantNamespaceFenceMetadata{
			{NamespaceUID: uid, Epoch: 1, Pending: 1},
		}, NextCursor: "next"},
		owners: map[string]*ProductVariantNamespaceOperation{uid: {
			Epoch: 1, OperationID: uuid.NewString(), Phase: ProductVariantNamespaceCoordinating,
			Source: ProductVariantUnstartedMutationClosure{NamespaceUID: uid},
		}},
		recoverErr: map[string]error{uid: context.DeadlineExceeded},
	}
	page, err := RecoverProductVariantNamespaceFencePage(t.Context(), 0, 1, "", fixture, fixture)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, page, "interrupted coordinating cleanup cannot produce saveable progress")
	fixture.recoverErr[uid] = nil
	page, err = RecoverProductVariantNamespaceFencePage(t.Context(), 0, 1, "", fixture, fixture)
	require.NoError(t, err)
	require.Equal(t, "next", page.NextCursor)
	require.True(t, page.Items[0].Recovered)
	require.Equal(t, []string{uid, uid}, fixture.recovered)
}
