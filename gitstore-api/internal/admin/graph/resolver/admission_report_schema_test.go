// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestAdmissionReportSchemaContract(t *testing.T) {
	schema := productContractSchema(t)
	requireGraphQLField(t, schema, "Query", "admissionReport", "AdmissionReport")
	lookup := schema.Query.Fields.ForName("admissionReport")
	require.Len(t, lookup.Arguments, 1)
	require.NotNil(t, lookup.Arguments.ForName("by"), "single-item queries must use a by selector")
	require.Equal(t, "AdmissionReportBy!", lookup.Arguments.ForName("by").Type.String())
	require.NotNil(t, schema.Types["AdmissionReportBy"].Directives.ForName("oneOf"))
	requireGraphQLField(t, schema, "AdmissionReportBy", "id", "ID")
	requireGraphQLField(t, schema, "AdmissionReportBy", "namespacePath", "AdmissionReportNamespacePath")
	requireGraphQLField(t, schema, "AdmissionReportNamespacePath", "namespace", "String!")
	requireGraphQLField(t, schema, "AdmissionReportNamespacePath", "name", "String!")
	require.Contains(t, schema.Types["AdmissionReport"].Interfaces, "Node")
	requireGraphQLField(t, schema, "AdmissionReport", "metadata", "ObjectMeta!")
	requireGraphQLField(t, schema, "AdmissionReport", "spec", "AdmissionReportSpec!")
	requireGraphQLField(t, schema, "AdmissionReport", "sarif", "JSON")
	requireGraphQLField(t, schema, "AdmissionReportStatus", "resolved", "ResolvedAdmissionReport!")
	requireGraphQLField(t, schema, "ResolvedAdmissionReport", "diagnosticsSnapshot", "String")
	requireGraphQLField(t, schema, "ResolvedAdmissionReport", "diagnostics", "AdmissionDiagnosticConnection!")
	require.Empty(t, schema.Types["AdmissionDiagnostic"].Interfaces, "diagnostics are values, not Nodes")
	requireGraphQLField(t, schema, "AdmissionDiagnostic", "region", "AdmissionDiagnosticRegion")
	requireGraphQLField(t, schema, "AdmissionDiagnosticRegion", "startLine", "Int!")
	requireGraphQLField(t, schema, "AdmissionDiagnosticRegion", "startColumn", "Int")
	requireGraphQLField(t, schema, "AdmissionDiagnosticRegion", "endLine", "Int")
	requireGraphQLField(t, schema, "AdmissionDiagnosticRegion", "endColumn", "Int")
	requireGraphQLField(t, schema, "AdmissionDiagnosticConnection", "edges", "[AdmissionDiagnosticEdge!]!")
	requireGraphQLField(t, schema, "AdmissionDiagnosticConnection", "pageInfo", "PageInfo!")
	require.Nil(t, schema.Mutation.Fields.ForName("createAdmissionReport"))
	requireGraphQLField(t, schema, "Subscription", "watchAdmissionReports", "AdmissionReportWatchEvent!")
	requireGraphQLField(t, schema, "Query", "admissionReports", "AdmissionReportConnection!")
}
