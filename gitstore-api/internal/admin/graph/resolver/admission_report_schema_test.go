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
	require.Contains(t, schema.Types["AdmissionReport"].Interfaces, "Node")
	requireGraphQLField(t, schema, "AdmissionReport", "metadata", "ObjectMeta!")
	requireGraphQLField(t, schema, "AdmissionReport", "spec", "AdmissionReportSpec!")
	requireGraphQLField(t, schema, "AdmissionReportStatus", "resolved", "ResolvedAdmissionReport!")
	require.Nil(t, schema.Mutation.Fields.ForName("createAdmissionReport"))
	require.Nil(t, schema.Subscription.Fields.ForName("watchAdmissionReports"))
	require.Nil(t, schema.Query.Fields.ForName("admissionReports"))
}
