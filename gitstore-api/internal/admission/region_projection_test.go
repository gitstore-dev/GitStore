// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package admission_test

import (
	"encoding/hex"
	"testing"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestRegionSurvivesValidationWireAndErrorProjection(t *testing.T) {
	d := admission.Diagnostic{Reason: "REQUIRED_FIELD", Message: "safe", Level: admission.LevelFailure, File: "products/café🧥.md", Field: "spec.title", Region: &admission.DiagnosticRegion{StartLine: 3, StartColumn: 2, EndLine: 4, EndColumn: 1}}
	wire, err := proto.Marshal(&catalogv1.ValidationError{FilePath: d.File, Field: d.Field, Constraint: "required", Message: d.Message, Region: admission.DiagnosticRegionToProto(d)})
	require.NoError(t, err)
	var decoded catalogv1.ValidationError
	require.NoError(t, proto.Unmarshal(wire, &decoded))
	findings := admission.FromValidationErrors([]*catalogv1.ValidationError{&decoded})
	require.Equal(t, []admission.Diagnostic{d}, findings)
	rejected := admission.Rejected(admission.PhasePostReceive, "abc", findings)
	findings[0].Region.StartLine = 99
	require.Equal(t, "products/café🧥.md:3:2: safe", rejected.Error())
	gql := rejected.ToGQLError()
	require.Equal(t, "abc", gql.Extensions["commit"])
	require.Equal(t, []map[string]any{{"reason": "REQUIRED_FIELD", "message": "safe", "level": "FAILURE", "file": d.File, "field": "spec.title", "region": map[string]any{"startLine": int32(3), "startColumn": int32(2), "endLine": int32(4), "endColumn": int32(1)}}}, gql.Extensions["diagnostics"])
	forbidden := &admission.Error{Code: admission.CodeForbidden, Diagnostics: []admission.Diagnostic{d}}
	require.Equal(t, map[string]any{"code": "FORBIDDEN"}, forbidden.ToGQLError().Extensions)
	d.Region.StartLine = 0
	require.Nil(t, admission.DiagnosticRegionToProto(d))
	decoded.Region.StartLine = 0
	require.Nil(t, admission.FromValidationErrors([]*catalogv1.ValidationError{&decoded})[0].Region)
	require.NotContains(t, admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{d}).ToGQLError().Extensions["diagnostics"].([]map[string]any)[0], "region")
}

func TestLegacyValidationWireBytesRemainStable(t *testing.T) {
	wire, err := proto.Marshal(&catalogv1.ValidationError{FilePath: "products/a.md", Message: "safe"})
	require.NoError(t, err)
	require.Equal(t, "0a0d70726f64756374732f612e6d64220473616665", hex.EncodeToString(wire))
}
