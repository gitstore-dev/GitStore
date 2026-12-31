// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWithdrawProductVariantResolution(t *testing.T) {
	resolved := json.RawMessage(`{"conditions":[` +
		`{"type":"ProductResolved","status":"True","observedGeneration":1,"message":"ok"},` +
		`{"type":"OptionsAccepted","status":"True","observedGeneration":1},` +
		`{"type":"Ready","status":"True","observedGeneration":1},` +
		`{"type":"Foreign","status":"True","observedGeneration":1,"extra":{"n":1.50}}],` +
		`"parentEvidence":{"parentUID":"p"},"resolved":{"product":{"uid":"p"},"selectedOptionsHash":"h","shipping":{"keep":true}}}`)
	withdrawn, err := WithdrawProductVariantResolution(resolved)
	require.NoError(t, err)
	require.NoError(t, RequireUnresolvedProductVariantStatus(&ProductVariant{Status: withdrawn}))
	var status struct {
		Conditions     []map[string]json.RawMessage `json:"conditions"`
		ParentEvidence json.RawMessage              `json:"parentEvidence"`
		Resolved       map[string]json.RawMessage   `json:"resolved"`
	}
	require.NoError(t, json.Unmarshal(withdrawn, &status))
	require.Nil(t, status.ParentEvidence)
	require.JSONEq(t, `{"shipping":{"keep":true}}`, string(mustJSON(t, status.Resolved)), "foreign resolved leaves are kept")
	for _, condition := range status.Conditions[:3] {
		require.JSONEq(t, `"Unknown"`, string(condition["status"]))
		require.JSONEq(t, `"SourceUpdated"`, string(condition["reason"]))
		require.NotContains(t, condition, "message")
	}
	require.JSONEq(t, `"True"`, string(status.Conditions[3]["status"]), "foreign conditions are kept")
	require.Equal(t, `{"n":1.50}`, string(status.Conditions[3]["extra"]), "foreign fields keep their bytes")

	unresolved := json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True","observedGeneration":1}]}`)
	same, err := WithdrawProductVariantResolution(unresolved)
	require.NoError(t, err)
	require.Equal(t, string(unresolved), string(same), "nothing to withdraw leaves status untouched")
	empty, err := WithdrawProductVariantResolution(nil)
	require.NoError(t, err)
	require.Nil(t, empty)
	_, err = WithdrawProductVariantResolution(json.RawMessage(`[]`))
	require.ErrorIs(t, err, ErrRepairRequired)
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return raw
}
