// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The controller allocates the next evaluation above status.membershipAttempt,
// so it must read what was allocated even when nothing was published.
func TestCollectionStatusExposesMembershipAttempt(t *testing.T) {
	status := collectionStatusFromJSON(json.RawMessage(`{"observedGeneration":1,"membershipAttempt":3,"resolved":{"memberCount":2,"evaluation":1}}`))
	require.NotNil(t, status.MembershipAttempt)
	require.EqualValues(t, 3, *status.MembershipAttempt)
	require.EqualValues(t, 1, *status.Resolved.Evaluation)

	require.Nil(t, collectionStatusFromJSON(json.RawMessage(`{"observedGeneration":1}`)).MembershipAttempt, "null before the first allocation")
}
