// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func collectionWithStatus(t *testing.T, status string) *datastore.Collection {
	t.Helper()
	return &datastore.Collection{
		UID: "00000000-0000-0000-0000-0000000000c1", Namespace: "acme", Name: "summer", ResourceVersion: "4", Generation: 2,
		Status: json.RawMessage(status),
	}
}

func int64Ptr(v int64) *int64 { return &v }

// The controller owns only MembersResolved/Ready and the resolved summary.
// Everything another writer put in status must survive a controller write.
func TestApplyCollectionStatusPatchPreservesFieldsOwnedByOtherWriters(t *testing.T) {
	c := collectionWithStatus(t, `{
		"observedGeneration": 2, "lastAppliedRevision": "main@abc",
		"conditions": [{"type":"AdmissionAccepted","status":"True","reason":"Accepted"}],
		"deletion": {"outcome": "kept"}, "futureField": {"x": 1}
	}`)
	changed, err := datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{
		ResourceVersion: "4",
		Conditions:      []catalog.Condition{{Type: catalog.ConditionMembersResolved, Status: "True", Reason: "Evaluated"}},
		Resolved:        &datastore.CollectionResolvedStatus{MemberCount: 0},
	})
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "5", c.ResourceVersion)
	assert.Equal(t, int64(2), c.Generation, "status writes never change generation")

	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(c.Status, &status))
	assert.JSONEq(t, `{"outcome":"kept"}`, string(status["deletion"]))
	assert.JSONEq(t, `{"x":1}`, string(status["futureField"]))
	assert.JSONEq(t, `"main@abc"`, string(status["lastAppliedRevision"]))
	assert.JSONEq(t, `{"memberCount":0}`, string(status["resolved"]), "a valid zero result is published, not omitted")
	var conditions []catalog.Condition
	require.NoError(t, json.Unmarshal(status["conditions"], &conditions))
	require.Len(t, conditions, 2)
	assert.Equal(t, "AdmissionAccepted", conditions[0].Type)
	assert.Equal(t, catalog.ConditionMembersResolved, conditions[1].Type)
}

func TestApplyCollectionStatusPatchReplacesOnlyTheSameConditionType(t *testing.T) {
	c := collectionWithStatus(t, `{"conditions":[{"type":"MembersResolved","status":"False","reason":"Pending"},{"type":"AdmissionAccepted","status":"True"}]}`)
	_, err := datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{
		ResourceVersion: "4",
		Conditions:      []catalog.Condition{{Type: catalog.ConditionMembersResolved, Status: "True", Reason: "Evaluated"}},
	})
	require.NoError(t, err)
	var status struct {
		Conditions []catalog.Condition `json:"conditions"`
	}
	require.NoError(t, json.Unmarshal(c.Status, &status))
	require.Len(t, status.Conditions, 2)
	assert.Equal(t, "True", string(status.Conditions[0].Status))
	assert.Equal(t, "AdmissionAccepted", status.Conditions[1].Type)
}

func TestApplyCollectionStatusPatchRejectsStaleVersionForeignConditionsAndBadCounts(t *testing.T) {
	c := collectionWithStatus(t, `{}`)
	_, err := datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{ResourceVersion: "3"})
	require.ErrorIs(t, err, datastore.ErrConflict)

	_, err = datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{
		ResourceVersion: "4", Conditions: []catalog.Condition{{Type: catalog.ConditionAdmissionAccepted, Status: "True"}},
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument, "admission-owned conditions are not controller-writable")

	_, err = datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{
		ResourceVersion: "4", Resolved: &datastore.CollectionResolvedStatus{MemberCount: -1},
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	assert.Equal(t, "4", c.ResourceVersion, "a rejected patch leaves the resource untouched")
	assert.JSONEq(t, `{}`, string(c.Status))
}

// An unchanged result must not advance the resource version, or the controller
// would re-trigger itself through its own status write.
func TestApplyCollectionStatusPatchUnchangedResultDoesNotAdvanceVersion(t *testing.T) {
	c := collectionWithStatus(t, `{}`)
	patch := datastore.CollectionStatusPatch{
		ResourceVersion: "4", ObservedGeneration: int64Ptr(2),
		Resolved: &datastore.CollectionResolvedStatus{MemberCount: 3},
	}
	changed, err := datastore.ApplyCollectionStatusPatch(c, patch)
	require.NoError(t, err)
	require.True(t, changed)
	patch.ResourceVersion = c.ResourceVersion
	changed, err = datastore.ApplyCollectionStatusPatch(c, patch)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, "5", c.ResourceVersion)
}

// A membership attempt number is allocated by a status write guarded by the
// resourceVersion CAS, so two derivations of one Collection cannot share a
// number, and a published evaluation can only be one that was allocated.
func TestApplyCollectionStatusPatchAllocatesAndPublishesEvaluationNumbers(t *testing.T) {
	c := collectionWithStatus(t, `{"futureField":{"x":1}}`)
	assert.EqualValues(t, 0, datastore.CollectionMembershipAttempt(c), "no attempt before the first allocation")

	_, err := datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{ResourceVersion: "4", MembershipAttempt: int64Ptr(1)})
	require.NoError(t, err)
	assert.EqualValues(t, 1, datastore.CollectionMembershipAttempt(c))

	_, err = datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{
		ResourceVersion: c.ResourceVersion, Resolved: &datastore.CollectionResolvedStatus{MemberCount: 7, Evaluation: 1},
	})
	require.NoError(t, err)
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(c.Status, &status))
	assert.JSONEq(t, `{"memberCount":7,"evaluation":1}`, string(status["resolved"]), "count and evaluation are published together")
	assert.JSONEq(t, `{"x":1}`, string(status["futureField"]))
}

func TestApplyCollectionStatusPatchRejectsRegressingOrUnallocatedEvaluations(t *testing.T) {
	c := collectionWithStatus(t, `{"membershipAttempt":3,"resolved":{"memberCount":1,"evaluation":2}}`)
	for name, patch := range map[string]datastore.CollectionStatusPatch{
		"same attempt":           {MembershipAttempt: int64Ptr(3)},
		"lower attempt":          {MembershipAttempt: int64Ptr(2)},
		"zero attempt":           {MembershipAttempt: int64Ptr(0)},
		"unallocated evaluation": {Resolved: &datastore.CollectionResolvedStatus{MemberCount: 1, Evaluation: 4}},
		"regressing evaluation":  {Resolved: &datastore.CollectionResolvedStatus{MemberCount: 1, Evaluation: 1}},
		"negative evaluation":    {Resolved: &datastore.CollectionResolvedStatus{MemberCount: 1, Evaluation: -1}},
	} {
		patch.ResourceVersion = "4"
		_, err := datastore.ApplyCollectionStatusPatch(c, patch)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument, name)
	}
	assert.Equal(t, "4", c.ResourceVersion)

	changed, err := datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{
		ResourceVersion: "4", Resolved: &datastore.CollectionResolvedStatus{MemberCount: 5, Evaluation: 3},
	})
	require.NoError(t, err)
	assert.True(t, changed, "the allocated evaluation can be published")
	changed, err = datastore.ApplyCollectionStatusPatch(c, datastore.CollectionStatusPatch{
		ResourceVersion: c.ResourceVersion, Resolved: &datastore.CollectionResolvedStatus{MemberCount: 5, Evaluation: 3},
	})
	require.NoError(t, err)
	assert.False(t, changed, "republishing the same evaluation is a no-op")
}
