// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAdmissionReportExactPlan(t *testing.T) {
	repo := "2532ee43-adba-448d-b5af-582608af40fa"
	oid := strings.Repeat("a", 40)
	a, err := Compile(`spec.repositoryRef.uid:"`+repo+`" spec.target.commit:"`+oid+`"`, AdmissionReports)
	require.NoError(t, err)
	b, err := Compile(`spec.repositoryRef.uid:"`+repo+`" AND spec.target.commit:"`+oid+`"`, AdmissionReports)
	require.NoError(t, err)
	require.Equal(t, a, b)
	for _, q := range []string{`spec.target.commit:"` + oid + `"`, `spec.repositoryRef.uid:"` + repo + `" OR spec.target.commit:"` + oid + `"`, `spec.title:"private"`, strings.Repeat("x", 8193), `spec.repositoryRef.uid:"bad" spec.target.commit:"` + oid + `"`, `spec.repositoryRef.uid:"` + repo + `" spec.target.commit:"` + oid + `" spec.target.commit:"` + oid + `"`} {
		_, err := Compile(q, AdmissionReports)
		require.Error(t, err, q)
		require.NotContains(t, err.Error(), "private")
	}
}

func TestCursorIsOpaqueAuthenticatedAndPurposeBound(t *testing.T) {
	key := []byte(strings.Repeat("a", 32))
	payload := map[string]string{"position": "private-candidate-uid"}
	cursor, err := SealCursor(key, "list/v1", payload)
	require.NoError(t, err)
	require.NotContains(t, cursor, "private")
	var decoded map[string]string
	require.NoError(t, OpenCursor(key, "list/v1", cursor, &decoded))
	require.Equal(t, payload, decoded)
	require.Error(t, OpenCursor(key, "other", cursor, &decoded))
	require.Error(t, OpenCursor([]byte(strings.Repeat("b", 32)), "list/v1", cursor, &decoded))
}
