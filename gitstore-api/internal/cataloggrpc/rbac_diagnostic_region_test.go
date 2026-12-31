// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/stretchr/testify/require"
)

func TestRBACDiagnosticRegionDisclosure(t *testing.T) {
	d := admission.Diagnostic{Reason: "POLICY_DENIED", Message: "private detail", File: "roles/example.md", Region: &admission.DiagnosticRegion{StartLine: 3, StartColumn: 2}}
	visible := rbacValidationErrors(admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{d}))
	require.Len(t, visible, 1)
	require.EqualValues(t, 3, visible[0].GetRegion().GetStartLine())
	denied := rbacValidationErrors(&admission.Error{Code: admission.CodeForbidden, Diagnostics: []admission.Diagnostic{d}})
	require.Len(t, denied, 1)
	require.Equal(t, "forbidden", denied[0].Message)
	require.Nil(t, denied[0].Region, "authorization denials must not add source-coordinate disclosure")
}
