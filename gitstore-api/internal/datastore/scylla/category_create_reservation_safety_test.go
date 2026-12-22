// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestCategoryCreateReservationsSurviveUnsettledAuthority(t *testing.T) {
	failure := errors.New("injected failure")
	for _, tc := range []struct {
		name              string
		fail              string
		existed           bool
		wantName, wantUID bool
		wantRepair        bool
		wantAuthorityUndo bool
	}{
		{name: "before authority", fail: "uid", wantName: false, wantUID: false},
		{name: "ambiguous authority", fail: "authority", wantName: true, wantUID: true, wantRepair: true},
		{name: "owner failure retains authority", fail: "owner", wantName: true, wantUID: true, wantRepair: true},
		{name: "existing authority", fail: "owner", existed: true, wantName: true, wantUID: true, wantRepair: true},
		{name: "success", wantName: true, wantUID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scyllaDatastore{mutations: newMutationExecutor(nil)}
			name, uid, authorityUndo := false, false, false
			projectionUndos := 0
			step := func(action string) datastore.MutationStep { return datastore.MutationStep{Action: action} }
			err := store.executeCategoryCreation(context.Background(),
				mutationAction{Step: step("name"), Apply: func(context.Context) error {
					name = true
					return nil
				}, Compensate: func(context.Context) error {
					name = false
					return nil
				}},
				mutationAction{Step: step("uid"), Apply: func(context.Context) error {
					if tc.fail == "uid" {
						return failure
					}

					uid = true
					return nil
				}, Compensate: func(context.Context) error {
					uid = false
					return nil
				}},
				mutationAction{Step: step("authority"), Apply: func(context.Context) error {
					if tc.fail == "authority" {
						return failure
					}
					return nil
				}, Compensate: func(context.Context) error {
					if tc.existed {
						return nil
					}
					authorityUndo = true
					return nil
				}},
				mutationAction{Step: step("name locator"), Apply: func(context.Context) error {
					return nil
				}, Compensate: func(context.Context) error {
					projectionUndos++
					return nil
				}},
				mutationAction{Step: step("uid locator"), Apply: func(context.Context) error {
					return nil
				}, Compensate: func(context.Context) error {
					projectionUndos++
					return nil
				}},
				mutationAction{Step: step("owner"), Apply: func(context.Context) error {
					if tc.fail == "owner" {
						return failure
					}
					return nil
				}},
			)
			if tc.fail == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, failure)
			}
			require.Equal(t, tc.wantRepair, errors.Is(err, datastore.ErrRepairRequired))
			require.Equal(t, tc.wantName, name, "reservations must survive any delayed authority commit")
			require.Equal(t, tc.wantUID, uid, "reservations must survive any delayed authority commit")
			require.Equal(t, tc.wantAuthorityUndo, authorityUndo)
			require.Zero(t, projectionUndos, "delayed projection compensation must not undo a later repair")
		})
	}
}

func TestCategoryCreateDuplicateDoesNotPublishRequestedOwnerReferences(t *testing.T) {
	for _, existed := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "duplicate"}[existed], func(t *testing.T) {
			store := &scyllaDatastore{mutations: newMutationExecutor(nil)}
			var ownerWrites int
			existing := false
			err := store.executeCategoryCreation(t.Context(),
				mutationAction{Apply: func(context.Context) error { return nil }},
				mutationAction{Apply: func(context.Context) error { return nil }},
				mutationAction{Apply: func(context.Context) error {
					existing = existed
					return nil
				}},
				mutationAction{Apply: categoryCreateOwnerReferencesIfNew(&existing, func(context.Context) error {
					ownerWrites++
					return nil
				})},
			)
			require.NoError(t, err)
			if existed {
				require.Zero(t, ownerWrites, "duplicate caller data must not replace the authority's projection")
			} else {
				require.Equal(t, 1, ownerWrites)
			}
		})
	}
}

func TestCategoryCreateAuthorityFailureBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name             string
		point            failurePoint
		wantAuthority    bool
		wantReservations bool
		wantRepair       bool
	}{
		{name: "before authority", point: failureBefore},
		{name: "after authority", point: failureAfter, wantAuthority: true, wantReservations: true, wantRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injector := newTestFailureInjector()
			injector.fail("authority", tc.point)
			store := &scyllaDatastore{mutations: newMutationExecutor(injector)}
			var name, uid, authority, owner bool
			reserve := func(present *bool) mutationAction {
				return mutationAction{
					Apply:      func(context.Context) error { *present = true; return nil },
					Compensate: func(context.Context) error { *present = false; return nil },
				}
			}
			err := store.executeCategoryCreation(t.Context(), reserve(&name), reserve(&uid),
				mutationAction{
					Step:       datastore.MutationStep{Action: "authority"},
					Apply:      func(context.Context) error { authority = true; return nil },
					Compensate: func(context.Context) error { authority = false; return nil },
				},
				mutationAction{Apply: func(context.Context) error { owner = true; return nil }},
			)
			require.Error(t, err)
			require.Equal(t, tc.wantRepair, errors.Is(err, datastore.ErrRepairRequired))
			require.Equal(t, tc.wantAuthority, authority)
			require.Equal(t, tc.wantReservations, name)
			require.Equal(t, tc.wantReservations, uid)
			require.False(t, owner)
		})
	}
}

func TestCategoryCreateDoesNotCompensateUnsettledEffects(t *testing.T) {
	for _, tc := range []struct {
		name       string
		projection func(*bool) error
		inject     bool
	}{
		{
			name: "projection acknowledgement lost",
			projection: func(pending *bool) error {
				*pending = true
				return errors.New("projection response lost")
			},
		},
		{
			name: "failure after projection succeeded",
			projection: func(pending *bool) error {
				*pending = true
				return nil
			},
			inject: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			injector := newTestFailureInjector()
			if tc.inject {
				injector.fail("owner", failureAfter)
			}
			store := &scyllaDatastore{mutations: newMutationExecutor(injector)}
			var authority, name, uid, owner, pending bool
			reserve := func(present *bool) mutationAction {
				return mutationAction{
					Apply: func(context.Context) error { *present = true; return nil },
					Compensate: func(context.Context) error {
						*present = false
						return nil
					},
				}
			}
			err := store.executeCategoryCreation(context.Background(),
				reserve(&name), reserve(&uid),
				mutationAction{
					Apply: func(context.Context) error { authority = true; return nil },
					Compensate: func(context.Context) error {
						authority = false
						return nil
					},
				},
				mutationAction{
					Step: datastore.MutationStep{Action: "owner"},
					Apply: func(context.Context) error {
						err := tc.projection(&pending)
						if err == nil {
							owner = true
						}
						return err
					},
					Compensate: func(context.Context) error {
						owner = false
						return nil
					},
				},
			)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.True(t, authority)
			require.True(t, name)
			require.True(t, uid)
			require.True(t, pending)
			if tc.inject {
				require.True(t, owner, "successful projection must not be compensated")
			}
			// The outstanding projection commits after the create returned.
			owner = true
			require.True(t, authority && name && uid && owner)
		})
	}
}

func TestCategoryCreateConfirmedAuthorityConflictCompensatesOwnedReservations(t *testing.T) {
	for _, tc := range []struct {
		name                string
		uidOwned            bool
		compensationFailure bool
	}{
		{name: "only name newly acquired"},
		{name: "both newly acquired", uidOwned: true},
		{name: "compensation fails", uidOwned: true, compensationFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scyllaDatastore{mutations: newMutationExecutor(nil)}
			nameReserved, uidReserved := false, true
			ownerCalled := false
			cleanupErr := errors.New("name release failed")
			err := store.executeCategoryCreation(context.Background(),
				mutationAction{Apply: func(context.Context) error {
					nameReserved = true
					return nil
				}, Compensate: func(context.Context) error {
					if tc.compensationFailure {
						return cleanupErr
					}
					nameReserved = false
					return nil
				}},
				mutationAction{Apply: func(context.Context) error { return nil }, Compensate: func(context.Context) error {
					if tc.uidOwned {
						uidReserved = false
					}
					return nil
				}},
				mutationAction{Apply: func(context.Context) error {
					return checkCategoryAuthorityConflict(
						&datastore.CategoryTaxonomy{UID: "uid", Name: "old"},
						&datastore.CategoryTaxonomy{UID: "uid", Name: "new"},
					)
				}},
				mutationAction{Apply: func(context.Context) error {
					ownerCalled = true
					return nil
				}},
			)
			require.ErrorIs(t, err, datastore.ErrAlreadyExists)
			require.Equal(t, tc.compensationFailure, errors.Is(err, datastore.ErrRepairRequired))
			require.Equal(t, tc.compensationFailure, nameReserved)
			require.True(t, uidReserved, "UID lookup still serves the existing authority")
			require.False(t, ownerCalled)
			if tc.compensationFailure {
				require.ErrorContains(t, err, cleanupErr.Error())
			}
		})
	}
}

func TestCategoryCreateUnclassifiedAlreadyExistsRetainsReservations(t *testing.T) {
	for _, conflict := range []error{
		datastore.ErrAlreadyExists,
		checkCategoryAuthorityConflict(
			&datastore.CategoryTaxonomy{UID: "other", Name: "name"},
			&datastore.CategoryTaxonomy{UID: "uid", Name: "name"},
		),
	} {
		store := &scyllaDatastore{mutations: newMutationExecutor(nil)}
		name, uid := false, false
		reserve := func(reserved *bool) mutationAction {
			return mutationAction{
				Apply:      func(context.Context) error { *reserved = true; return nil },
				Compensate: func(context.Context) error { *reserved = false; return nil },
			}
		}
		err := store.executeCategoryCreation(context.Background(), reserve(&name), reserve(&uid),
			mutationAction{Apply: func(context.Context) error { return conflict }},
			mutationAction{},
		)
		require.ErrorIs(t, err, datastore.ErrAlreadyExists)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
		require.True(t, name)
		require.True(t, uid)
	}
}

func TestCategoryCreateTombstoneRejectionDoesNotProveAuthorityAbsent(t *testing.T) {
	for _, tc := range []struct {
		name                string
		authorityExists     bool
		delayedOtherAttempt bool
	}{
		{name: "retirement in progress", authorityExists: true},
		{name: "another create may still commit", delayedOtherAttempt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scyllaDatastore{mutations: newMutationExecutor(nil)}
			name, uid, authority := false, false, tc.authorityExists
			reserve := func(reserved *bool) mutationAction {
				return mutationAction{
					Apply:      func(context.Context) error { *reserved = true; return nil },
					Compensate: func(context.Context) error { *reserved = false; return nil },
				}
			}
			// Model the first tombstone check rejecting this attempt before its
			// authority CAS, not an error returned by the CAS itself.
			err := store.executeCategoryCreation(context.Background(), reserve(&name), reserve(&uid),
				mutationAction{Apply: func(context.Context) error { return datastore.ErrAlreadyExists }},
				mutationAction{},
			)
			require.ErrorIs(t, err, datastore.ErrAlreadyExists)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			if tc.delayedOtherAttempt {
				authority = true
			}
			require.True(t, authority)
			require.True(t, name)
			require.True(t, uid)
		})
	}
}

func TestCheckCategoryAuthorityConflict(t *testing.T) {
	requested := &datastore.CategoryTaxonomy{UID: "uid", Name: "name"}
	require.NoError(t, checkCategoryAuthorityConflict(requested, requested))
	require.ErrorIs(t, checkCategoryAuthorityConflict(
		&datastore.CategoryTaxonomy{UID: "other", Name: "name"}, requested,
	), datastore.ErrAlreadyExists)
}
