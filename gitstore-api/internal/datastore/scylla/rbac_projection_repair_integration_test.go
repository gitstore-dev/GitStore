// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRBACRepairPreservesConflictingProjectionOwners(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	store := first.(datastore.RBACCapable).RBACStore()

	for _, tc := range []struct {
		name        string
		uidRow      string
		bindingRow  string
		removed     bool
		wantPending bool
	}{
		{name: "missing rows"},
		{name: "matching rows", uidRow: "matching", bindingRow: "matching"},
		{name: "uid owned elsewhere", uidRow: "other", wantPending: true},
		{name: "retired uid", uidRow: "retired", wantPending: true},
		{name: "retired uid without owner", uidRow: "retired-empty", wantPending: true},
		{name: "binding owned elsewhere", bindingRow: "other", wantPending: true},
		{name: "retired binding", bindingRow: "retired", wantPending: true},
		{name: "retired binding without owner", bindingRow: "retired-empty", wantPending: true},
		{name: "remove missing rows", removed: true},
		{name: "remove matching rows", uidRow: "matching", bindingRow: "matching", removed: true},
		{name: "remove already retired rows", uidRow: "retired", bindingRow: "retired", removed: true},
		{name: "remove ownerless tombstones", uidRow: "retired-empty", bindingRow: "retired-empty", removed: true},
		{name: "remove uid owned elsewhere", uidRow: "other", removed: true, wantPending: true},
		{name: "remove binding owned elsewhere", uidRow: "matching", bindingRow: "other", removed: true, wantPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tier, otherTier, uid, roleUID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
			key := rbac.ResourceKey{TierID: tier, Kind: rbac.RoleBinding, Name: "binding"}
			entry := string(key.Kind) + "/" + key.Name
			steps, err := json.Marshal([]struct {
				Key           rbac.ResourceKey
				UID           string
				BeforeRoleUID string
				AfterRoleUID  string
				Removed       bool
			}{{Key: key, UID: uid, BeforeRoleUID: roleUID, AfterRoleUID: roleUID, Removed: tc.removed}})
			require.NoError(t, err)
			require.NoError(t, raw.Query(
				"INSERT INTO rbac_resources_by_scope (tier,entry,revision,projection,repair) VALUES (?,'',1,?,?)",
				tier, []byte("{}"), steps,
			).Exec())
			owner := func(state string) (string, bool) {
				if state == "other" {
					return otherTier, false
				}
				return tier, state == "retired"
			}
			if tc.uidRow == "retired-empty" {
				require.NoError(t, raw.Query("INSERT INTO rbac_resources_by_id (uid,deleted) VALUES (?,true)", uid).Exec())
			} else if tc.uidRow != "" {
				rowTier, deleted := owner(tc.uidRow)
				require.NoError(t, raw.Query(
					"INSERT INTO rbac_resources_by_id (uid,tier,entry,deleted) VALUES (?,?,?,?)",
					uid, rowTier, entry, deleted,
				).Exec())
			}
			if tc.bindingRow == "retired-empty" {
				require.NoError(t, raw.Query("INSERT INTO rbac_bindings_by_role (role_uid,binding_uid,deleted) VALUES (?,?,true)", roleUID, uid).Exec())
			} else if tc.bindingRow != "" {
				rowTier, deleted := owner(tc.bindingRow)
				require.NoError(t, raw.Query(
					"INSERT INTO rbac_bindings_by_role (role_uid,binding_uid,tier,entry,deleted) VALUES (?,?,?,?,?)",
					roleUID, uid, rowTier, entry, deleted,
				).Exec())
			}

			err = store.RepairRBACProjection(t.Context(), tier, 1)
			if tc.wantPending {
				require.ErrorIs(t, err, datastore.ErrConflict)
			} else {
				require.NoError(t, err)
			}
			state, err := store.ReadRBACTier(t.Context(), tier)
			require.NoError(t, err)
			require.Equal(t, tc.wantPending, state.ProjectionPending)
			if tc.uidRow == "other" || tc.uidRow == "retired" {
				var rowTier string
				var deleted bool
				require.NoError(t, raw.Query("SELECT tier,deleted FROM rbac_resources_by_id WHERE uid=?", uid).Scan(&rowTier, &deleted))
				wantTier, wantDeleted := owner(tc.uidRow)
				require.Equal(t, wantTier, rowTier)
				require.Equal(t, wantDeleted, deleted)
			}
			if tc.bindingRow == "other" || tc.bindingRow == "retired" {
				var rowTier string
				var deleted bool
				require.NoError(t, raw.Query("SELECT tier,deleted FROM rbac_bindings_by_role WHERE role_uid=? AND binding_uid=?", roleUID, uid).Scan(&rowTier, &deleted))
				wantTier, wantDeleted := owner(tc.bindingRow)
				require.Equal(t, wantTier, rowTier)
				require.Equal(t, wantDeleted, deleted)
			}
			if tc.removed && !tc.wantPending {
				var uidDeleted, bindingDeleted bool
				require.NoError(t, raw.Query("SELECT deleted FROM rbac_resources_by_id WHERE uid=?", uid).Scan(&uidDeleted))
				require.NoError(t, raw.Query("SELECT deleted FROM rbac_bindings_by_role WHERE role_uid=? AND binding_uid=?", roleUID, uid).Scan(&bindingDeleted))
				require.True(t, uidDeleted)
				require.True(t, bindingDeleted)
			}
		})
	}
}
