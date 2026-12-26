// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Admission owns lastAppliedRevision and AdmissionAccepted of a Collection's
// status. Everything the controller wrote, including fields this build does not
// know, must survive an authored write.
func TestMergeCollectionAdmissionStatusKeepsControllerOwnedFields(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	raw := []byte(`{"observedGeneration":3,"lastAppliedRevision":"old","membershipAttempt":7,"futureField":{"x":1},
		"conditions":[{"type":"AdmissionAccepted","status":"False","observedGeneration":3},{"type":"MembersResolved","status":"True","observedGeneration":3}],
		"resolved":{"memberCount":9,"evaluation":6}}`)

	var merged map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(mergeCollectionAdmissionStatus(raw, 4, "new", now), &merged))

	assert.JSONEq(t, `3`, string(merged["observedGeneration"]), "only the controller observes a generation")
	assert.JSONEq(t, `"new"`, string(merged["lastAppliedRevision"]))
	assert.JSONEq(t, `7`, string(merged["membershipAttempt"]))
	assert.JSONEq(t, `{"x":1}`, string(merged["futureField"]))
	assert.JSONEq(t, `{"memberCount":9,"evaluation":6}`, string(merged["resolved"]))
	var conditions []catalog.Condition
	require.NoError(t, json.Unmarshal(merged["conditions"], &conditions))
	require.Len(t, conditions, 2)
	assert.Equal(t, catalog.ConditionAdmissionAccepted, conditions[0].Type)
	assert.Equal(t, catalog.ConditionTrue, conditions[0].Status)
	assert.EqualValues(t, 4, conditions[0].ObservedGeneration)
	assert.Equal(t, catalog.ConditionMembersResolved, conditions[1].Type)
}

func TestMergeCollectionAdmissionStatusStartsFromEmptyOrUnreadableStatus(t *testing.T) {
	now := time.Now().UTC()
	for name, raw := range map[string][]byte{"empty": nil, "object": []byte(`{}`), "corrupt": []byte(`not json`)} {
		t.Run(name, func(t *testing.T) {
			var status catalog.ProductStatus
			require.NoError(t, json.Unmarshal(mergeCollectionAdmissionStatus(raw, 2, "rev", now), &status))
			assert.EqualValues(t, 2, status.ObservedGeneration)
			assert.Equal(t, "rev", status.LastAppliedRevision)
			require.Len(t, status.Conditions, 1)
			assert.Equal(t, catalog.ConditionAdmissionAccepted, status.Conditions[0].Type)
		})
	}
}
