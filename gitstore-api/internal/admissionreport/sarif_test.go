// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package admissionreport_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admissionreport"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/stretchr/testify/require"
)

func sarifFixture(t *testing.T, findings []admission.Diagnostic, omitted int64, configure ...func(*datastore.AdmissionReportSpec)) (*datastore.AdmissionReport, datastore.AdmissionReportDiagnosticStore) {
	t.Helper()
	db, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	spec := datastore.AdmissionReportSpec{
		ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
		RepositoryRef: datastore.AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()},
		Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
		Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), PreviousCommit: strings.Repeat("b", 40), InputDigest: strings.Repeat("c", 64), ScopeDigest: strings.Repeat("d", 64), SourceCursor: "private-source-receipt"},
	}
	for _, option := range configure {
		option(&spec)
	}
	r, err := datastore.NewAdmissionReport(spec, "admission", uuid.NewString(), time.Now(), 1)
	require.NoError(t, err)
	require.NoError(t, db.(datastore.AdmissionReportCapable).AdmissionReportStore().CreateAdmissionReport(t.Context(), r))
	status := r.Status
	status.State, status.Conclusion = "COMPLETED", "FAILURE"
	status.Counts.Denied, status.Counts.Unresolved = 1, 0
	if len(findings) == 0 && omitted == 0 {
		status.Conclusion = "SUCCESS"
		status.Counts.Denied = 0
		status.Counts.Accepted = 1
	}
	status.StartedAt = &r.CreationTimestamp
	var collector datastore.AdmissionDiagnosticCollector
	for _, d := range findings {
		require.NoError(t, collector.Add(d))
	}
	input := collector.Result(false)
	input.Known += omitted
	input.Omitted += omitted
	input.Failures += omitted
	store := db.(datastore.AdmissionReportDiagnosticsCapable).AdmissionReportDiagnostics()
	r, err = store.CompleteAdmissionReport(t.Context(), r.UID, "1", status, input)
	require.NoError(t, err)
	return r, store
}

func validateSARIFSchema(t *testing.T, document map[string]any) {
	t.Helper()
	raw, err := os.ReadFile("testdata/sarif/sarif-schema-2.1.0.json")
	require.NoError(t, err)
	digest := sha256.Sum256(raw)
	require.Equal(t, "c3b4bb2d6093897483348925aaa73af03b3e3f4bd4ca38cef26dcb4212a2682e", hex.EncodeToString(digest[:]))
	c := jsonschema.NewCompiler()
	c.LoadURL = func(string) (io.ReadCloser, error) { return nil, fmt.Errorf("schema validation must stay offline") }
	require.NoError(t, c.AddResource(admissionreport.SARIFSchemaURL, strings.NewReader(string(raw))))
	schema, err := c.Compile(admissionreport.SARIFSchemaURL)
	require.NoError(t, err)
	encoded, err := json.Marshal(document)
	require.NoError(t, err)
	var value any
	require.NoError(t, json.Unmarshal(encoded, &value))
	require.NoError(t, schema.Validate(value))
}

func TestSARIFKnownEmptyAndUnavailableSnapshotsStayDistinct(t *testing.T) {
	r, store := sarifFixture(t, nil, 0)
	document, err := admissionreport.RenderSARIF(t.Context(), r, "id", store)
	require.NoError(t, err)
	validateSARIFSchema(t, document)
	run := document["runs"].([]any)[0].(map[string]any)
	require.Empty(t, run["results"].([]any))
	require.Equal(t, "SUCCESS", run["properties"].(map[string]any)["gitstore"].(map[string]any)["conclusion"])
	legacy := datastore.CloneAdmissionReport(r)
	legacy.Status.Diagnostics = nil
	_, err = admissionreport.RenderSARIF(t.Context(), legacy, "id", store)
	require.ErrorIs(t, err, datastore.ErrDiagnosticSnapshotExpired)
	queued, err := datastore.NewAdmissionReport(r.Spec, r.OwnerName, r.OwnerUID, time.Now(), 1)
	require.NoError(t, err)
	_, err = admissionreport.RenderSARIF(t.Context(), queued, "id", store)
	require.ErrorIs(t, err, admissionreport.ErrSARIFReportNotCompleted)
	oldTime := time.Now().Add(-91 * 24 * time.Hour)
	old, err := datastore.NewAdmissionReport(r.Spec, r.OwnerName, r.OwnerUID, oldTime, 1)
	require.NoError(t, err)
	status := old.Status
	status.State, status.Conclusion = "COMPLETED", "FAILURE"
	status.StartedAt = &old.CreationTimestamp
	status.Counts.Denied, status.Counts.Unresolved = 1, 0
	snapshot, err := datastore.PrepareAdmissionDiagnostics(old, status, datastore.AdmissionDiagnosticBatch{}, oldTime.Add(time.Second))
	require.NoError(t, err)
	expired, err := datastore.AttachAdmissionDiagnostics(old, "1", status, snapshot.Manifest, oldTime.Add(2*time.Second))
	require.NoError(t, err)
	_, err = admissionreport.RenderSARIF(t.Context(), expired, "id", store)
	require.ErrorIs(t, err, datastore.ErrDiagnosticSnapshotExpired)
}

func TestSARIFRefusesUnsafeArtifactPaths(t *testing.T) {
	r, store := sarifFixture(t, []admission.Diagnostic{{Reason: "DENIED", Message: "safe", Level: admission.LevelFailure, File: "products/tab\tname.md"}}, 0)
	doc, err := admissionreport.RenderSARIF(t.Context(), r, "id", store)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Nil(t, doc, "invalid artifact paths must not produce a success-shaped partial document")
}

func TestSARIFDeletionAndLargeCountsRemainExact(t *testing.T) {
	r, store := sarifFixture(t, []admission.Diagnostic{{Reason: "DENIED", Message: "safe", Level: admission.LevelFailure}}, math.MaxInt64-1, func(s *datastore.AdmissionReportSpec) { s.Target.Commit = "" })
	document, err := admissionreport.RenderSARIF(t.Context(), r, "id", store)
	require.NoError(t, err)
	validateSARIFSchema(t, document)
	props := document["runs"].([]any)[0].(map[string]any)["properties"].(map[string]any)["gitstore"].(map[string]any)
	require.True(t, props["deleted"].(bool))
	require.NotContains(t, props, "commit")
	require.Equal(t, r.Spec.Target.PreviousCommit, props["previousCommit"])
	encoded, err := json.Marshal(document)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"diagnosticsKnown":9223372036854775807`)
	require.Contains(t, string(encoded), `"diagnosticsOmitted":9223372036854775806`)
}

func TestSARIFMaximumEscapedSnapshotFitsDocumentLimit(t *testing.T) {
	findings := make([]admission.Diagnostic, 1000)
	for i := range findings {
		findings[i] = admission.Diagnostic{Reason: "DENIED", Message: strings.Repeat("<\x00", 250), Level: admission.LevelFailure, File: "products/" + strings.Repeat("🧥", 400) + ".md", Field: strings.Repeat("a", 900), Region: &admission.DiagnosticRegion{StartLine: 3, StartColumn: 2, EndColumn: 7}}
	}
	r, store := sarifFixture(t, findings, 0)
	require.Positive(t, r.Status.Diagnostics.Omitted)
	document, err := admissionreport.RenderSARIF(t.Context(), r, "id", store)
	require.NoError(t, err)
	validateSARIFSchema(t, document)
	encoded, err := json.Marshal(document)
	require.NoError(t, err)
	require.LessOrEqual(t, len(encoded), admissionreport.MaxSARIFDocumentBytes)
	require.Len(t, document["runs"].([]any)[0].(map[string]any)["results"].([]any), r.Status.Diagnostics.Retained)
}

func TestSARIFMaximumFindingAndRuleCount(t *testing.T) {
	findings := make([]admission.Diagnostic, 1000)
	for i := range findings {
		findings[i] = admission.Diagnostic{Reason: fmt.Sprintf("POLICY_%04d", i), Message: "safe", Level: admission.LevelFailure}
	}
	r, store := sarifFixture(t, findings, 0)
	require.Equal(t, 1000, r.Status.Diagnostics.Retained)
	doc, err := admissionreport.RenderSARIF(t.Context(), r, "id", store)
	require.NoError(t, err)
	validateSARIFSchema(t, doc)
	run := doc["runs"].([]any)[0].(map[string]any)
	require.Len(t, run["results"].([]any), 1000)
	require.Len(t, run["tool"].(map[string]any)["driver"].(map[string]any)["rules"].([]any), 1000)
}

type sarifWrongPage struct {
	admissionreport.DiagnosticPageReader
}

func (r sarifWrongPage) GetAdmissionDiagnosticPage(ctx context.Context, uid, digest string, number int) (*datastore.AdmissionDiagnosticPage, error) {
	if number == 1 {
		number = 0
	}
	return r.DiagnosticPageReader.GetAdmissionDiagnosticPage(ctx, uid, digest, number)
}

func TestSARIFRejectsSubstitutingAnotherValidPage(t *testing.T) {
	findings := make([]admission.Diagnostic, 33)
	for i := range findings {
		findings[i] = admission.Diagnostic{Reason: "DENIED", Message: fmt.Sprintf("finding %d", i), Level: admission.LevelFailure}
	}
	r, store := sarifFixture(t, findings, 0)
	doc, err := admissionreport.RenderSARIF(t.Context(), r, "id", sarifWrongPage{store})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Nil(t, doc, "a valid page from another ordinal is not the requested page")
}

func TestSARIFPreservesSnapshotFactsAndLocations(t *testing.T) {
	r, store := sarifFixture(t, []admission.Diagnostic{
		{Reason: "REQUIRED_FIELD", Message: "missing title", Level: admission.LevelFailure, File: "products/café🧥 #%.md", Field: "spec.title", Region: &admission.DiagnosticRegion{StartLine: 3, StartColumn: 2, EndColumn: 7}},
		{Reason: "MEDIA_UNRESOLVED", Message: "optional media missing", Level: admission.LevelWarning},
		{Reason: "NOTICE", Message: "safe <text>", Level: admission.LevelNotice, File: "names:custom/a.md"},
	}, 1)
	document, err := admissionreport.RenderSARIF(t.Context(), r, "report-id", store)
	require.NoError(t, err)
	validateSARIFSchema(t, document)
	run := document["runs"].([]any)[0].(map[string]any)
	require.Equal(t, "unicodeCodePoints", run["columnKind"])
	require.NotContains(t, run, "versionControlProvenance", "no absolute repository URI is known")
	results := run["results"].([]any)
	require.Len(t, results, 3)
	for i, level := range []string{"error", "warning", "note"} {
		require.Equal(t, level, results[i].(map[string]any)["level"])
	}
	physical := results[0].(map[string]any)["locations"].([]any)[0].(map[string]any)["physicalLocation"].(map[string]any)
	require.Equal(t, "products/caf%C3%A9%F0%9F%A7%A5%20%23%25.md", physical["artifactLocation"].(map[string]any)["uri"])
	require.Equal(t, map[string]any{"startLine": int32(3), "startColumn": int32(2), "endColumn": int32(7)}, physical["region"])
	require.NotContains(t, results[1].(map[string]any), "locations")
	colonURI := results[2].(map[string]any)["locations"].([]any)[0].(map[string]any)["physicalLocation"].(map[string]any)["artifactLocation"].(map[string]any)["uri"].(string)
	parsed, err := url.Parse(colonURI)
	require.NoError(t, err)
	require.False(t, parsed.IsAbs(), "a colon in the filename must not become a URI scheme")
	props := run["properties"].(map[string]any)["gitstore"].(map[string]any)
	require.Equal(t, "FAILURE", props["conclusion"])
	require.Equal(t, r.Status.Diagnostics.Digest, props["diagnosticsSnapshot"])
	require.EqualValues(t, 1, props["diagnosticsOmitted"])
	require.Equal(t, r.Spec.Target.Commit, props["commit"])
	require.NotContains(t, props, "sourceCursor")
	second, err := admissionreport.RenderSARIF(t.Context(), r, "report-id", store)
	require.NoError(t, err)
	a, _ := json.Marshal(document)
	b, _ := json.Marshal(second)
	require.Equal(t, string(a), string(b))
	require.NotContains(t, string(a), "private-source-receipt")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = admissionreport.RenderSARIF(canceled, r, "report-id", store)
	require.ErrorIs(t, err, context.Canceled)
}
