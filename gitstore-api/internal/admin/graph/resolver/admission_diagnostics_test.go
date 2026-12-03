// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func diagnosticHTTPFixture(t *testing.T, provider auth.AuthZProvider, padding int, decorate func(datastore.Datastore) datastore.Datastore) (*datastore.AdmissionReport, http.Handler) {
	t.Helper()
	h := newRepositoryAuthzHarness(t)
	r := reportForHarness(t, h)
	status := r.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	started := r.CreationTimestamp
	status.StartedAt = &started
	var c datastore.AdmissionDiagnosticCollector
	for i := range 33 {
		var region *admission.DiagnosticRegion
		if i == 0 {
			region = &admission.DiagnosticRegion{StartLine: 3, StartColumn: 2, EndColumn: 7}
		}
		require.NoError(t, c.Add(admission.Diagnostic{Reason: "NOTICE", Message: fmt.Sprintf("finding-%02d", i) + strings.Repeat("x", padding), Level: admission.LevelNotice, File: "products/example.md", Region: region}))
	}
	var err error
	r, err = h.store.(datastore.AdmissionReportDiagnosticsCapable).AdmissionReportDiagnostics().CompleteAdmissionReport(t.Context(), r.UID, "1", status, c.Result(false))
	require.NoError(t, err)
	registry := auth.NewProviderRegistry(nil, provider, nil)
	store := h.store
	if decorate != nil {
		store = decorate(store)
	}
	root, err := resolver.NewResolver(resolver.ResolverDeps{Store: store, Registry: registry, Logger: zap.NewNop()})
	require.NoError(t, err)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	authorizer := security.NewAuthorizeWithStore(registry, store, zap.NewNop())
	server.AroundFields(authorizer.GraphQLFieldAuthorizer)
	return r, server
}

type diagnosticHTTPResult struct {
	Data struct {
		Report *struct {
			Status struct {
				Resolved struct {
					Snapshot *string `json:"diagnosticsSnapshot"`
					Counts   struct {
						Known      int64 `json:"diagnosticsKnown"`
						Retained   int   `json:"diagnosticsRetained"`
						Omitted    int64 `json:"diagnosticsOmitted"`
						Incomplete bool  `json:"diagnosticsIncomplete"`
					} `json:"counts"`
					Diagnostics struct {
						Edges []struct {
							Cursor string `json:"cursor"`
							Node   struct {
								Message string `json:"message"`
								Region  *struct {
									StartLine   int32  `json:"startLine"`
									StartColumn *int32 `json:"startColumn"`
									EndLine     *int32 `json:"endLine"`
									EndColumn   *int32 `json:"endColumn"`
								} `json:"region"`
							} `json:"node"`
						} `json:"edges"`
						PageInfo struct {
							HasNext     bool    `json:"hasNextPage"`
							HasPrevious bool    `json:"hasPreviousPage"`
							End         *string `json:"endCursor"`
							Start       *string `json:"startCursor"`
						} `json:"pageInfo"`
					} `json:"diagnostics"`
				} `json:"resolved"`
			} `json:"status"`
		} `json:"admissionReport"`
	} `json:"data"`
	Errors []struct {
		Message    string         `json:"message"`
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
}

func executeDiagnosticHTTP(t *testing.T, server http.Handler, r *datastore.AdmissionReport, args map[string]any, subject string) diagnosticHTTPResult {
	t.Helper()
	id, err := resolver.EncodeNodeID("AdmissionReport", r.UID)
	require.NoError(t, err)
	variables := map[string]any{"by": map[string]any{"id": id}}
	for key, value := range args {
		variables[key] = value
	}
	query := `query($by:AdmissionReportBy!,$first:Int,$after:String,$last:Int,$before:String){admissionReport(by:$by){status{resolved{diagnosticsSnapshot counts{diagnosticsKnown diagnosticsRetained diagnosticsOmitted diagnosticsIncomplete} diagnostics(first:$first,after:$after,last:$last,before:$before){edges{cursor node{message region{startLine startColumn endLine endColumn}}} pageInfo{hasNextPage hasPreviousPage startCursor endCursor}}}}}}`
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(auth.ContextWithPrincipal(request.Context(), &auth.Principal{Subject: subject, AuthMethod: "static-users"}))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, 200, response.Code, response.Body.String())
	var result diagnosticHTTPResult
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	return result
}

func TestAdmissionDiagnosticRelayValues(t *testing.T) {
	r, server := diagnosticHTTPFixture(t, &reportAuthZ{}, 0, nil)
	defaultPage := executeDiagnosticHTTP(t, server, r, map[string]any{}, "alice")
	require.Empty(t, defaultPage.Errors)
	require.Len(t, defaultPage.Data.Report.Status.Resolved.Diagnostics.Edges, 33)
	first := executeDiagnosticHTTP(t, server, r, map[string]any{"first": 2}, "alice")
	require.Empty(t, first.Errors)
	require.NotNil(t, first.Data.Report)
	result := first.Data.Report.Status.Resolved
	require.EqualValues(t, 33, result.Counts.Known)
	require.Equal(t, 33, result.Counts.Retained)
	require.False(t, result.Counts.Incomplete)
	require.NotNil(t, result.Snapshot)
	require.Len(t, result.Diagnostics.Edges, 2)
	require.Equal(t, "finding-00", result.Diagnostics.Edges[0].Node.Message)
	region := result.Diagnostics.Edges[0].Node.Region
	require.NotNil(t, region)
	require.EqualValues(t, 3, region.StartLine)
	require.EqualValues(t, 2, *region.StartColumn)
	require.Nil(t, region.EndLine, "unknown coordinates stay absent")
	require.EqualValues(t, 7, *region.EndColumn)
	require.Nil(t, result.Diagnostics.Edges[1].Node.Region)
	require.True(t, result.Diagnostics.PageInfo.HasNext)
	next := executeDiagnosticHTTP(t, server, r, map[string]any{"first": 17, "after": *result.Diagnostics.PageInfo.End}, "alice")
	require.Empty(t, next.Errors)
	require.Len(t, next.Data.Report.Status.Resolved.Diagnostics.Edges, 17)
	require.Equal(t, "finding-02", next.Data.Report.Status.Resolved.Diagnostics.Edges[0].Node.Message)
	last := executeDiagnosticHTTP(t, server, r, map[string]any{"last": 2}, "alice")
	require.Empty(t, last.Errors)
	require.Equal(t, "finding-31", last.Data.Report.Status.Resolved.Diagnostics.Edges[0].Node.Message)
	backward := executeDiagnosticHTTP(t, server, r, map[string]any{"last": 2, "before": *last.Data.Report.Status.Resolved.Diagnostics.PageInfo.Start}, "alice")
	require.Empty(t, backward.Errors)
	require.Equal(t, "finding-29", backward.Data.Report.Status.Resolved.Diagnostics.Edges[0].Node.Message)
	bounded := executeDiagnosticHTTP(t, server, r, map[string]any{"first": 100, "before": *result.Diagnostics.PageInfo.End}, "alice")
	require.Empty(t, bounded.Errors)
	require.Len(t, bounded.Data.Report.Status.Resolved.Diagnostics.Edges, 1)
	require.False(t, bounded.Data.Report.Status.Resolved.Diagnostics.PageInfo.HasNext)
	for _, args := range []map[string]any{{"first": 0}, {"first": 101}, {"first": 2, "last": 2}, {"after": "malformed"}} {
		invalid := executeDiagnosticHTTP(t, server, r, args, "alice")
		require.NotEmpty(t, invalid.Errors)
	}
	foreign := executeDiagnosticHTTP(t, server, r, map[string]any{"after": *result.Diagnostics.PageInfo.End}, "bob")
	require.NotEmpty(t, foreign.Errors)
	decoded, err := resolver.DecodeKeysetCursor(*result.Diagnostics.PageInfo.End)
	require.NoError(t, err)
	parts := strings.Split(decoded.ID, "|")
	parts[2] = strings.Repeat("0", 64)
	stale := resolver.EncodeKeysetCursor(decoded.CreatedAt, strings.Join(parts, "|"))
	expired := executeDiagnosticHTTP(t, server, r, map[string]any{"after": stale}, "alice")
	require.NotEmpty(t, expired.Errors)
	require.Equal(t, "SNAPSHOT_EXPIRED", expired.Errors[0].Extensions["code"])
}

type diagnosticRevocationProvider struct {
	action string
	calls  atomic.Int32
}

func (p *diagnosticRevocationProvider) Name() string { return "diagnostic-revocation" }
func (p *diagnosticRevocationProvider) Authorize(_ context.Context, _ *auth.Principal, action string, _ auth.ResourceContext) (auth.Decision, error) {
	if action == p.action && p.calls.Add(1) > 1 {
		return auth.Deny(p.Name(), "revoked"), nil
	}
	return auth.Allow(p.Name(), "allowed"), nil
}

type diagnosticFaultStore struct {
	datastore.Datastore
	mode  string
	reads *atomic.Int32
}

func (s diagnosticFaultStore) AdmissionReportStore() datastore.AdmissionReportStore {
	return diagnosticFaultReportStore{AdmissionReportStore: s.Datastore.(datastore.AdmissionReportCapable).AdmissionReportStore(), mode: s.mode}
}

type diagnosticFaultReportStore struct {
	datastore.AdmissionReportStore
	mode string
}

func (s diagnosticFaultReportStore) GetAdmissionReport(ctx context.Context, uid string) (*datastore.AdmissionReport, error) {
	r, err := s.AdmissionReportStore.GetAdmissionReport(ctx, uid)
	if err == nil && s.mode == "legacy" {
		r.Status.Diagnostics = nil
	}
	return r, err
}
func (s diagnosticFaultStore) AdmissionReportDiagnostics() datastore.AdmissionReportDiagnosticStore {
	return diagnosticFaultReader{AdmissionReportDiagnosticStore: s.Datastore.(datastore.AdmissionReportDiagnosticsCapable).AdmissionReportDiagnostics(), mode: s.mode, reads: s.reads}
}

type diagnosticFaultReader struct {
	datastore.AdmissionReportDiagnosticStore
	mode  string
	reads *atomic.Int32
}

func (s diagnosticFaultReader) GetAdmissionDiagnosticPage(ctx context.Context, uid, digest string, page int) (*datastore.AdmissionDiagnosticPage, error) {
	s.reads.Add(1)
	if s.mode == "missing" {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	result, err := s.AdmissionReportDiagnosticStore.GetAdmissionDiagnosticPage(ctx, uid, digest, page)
	if err == nil && s.mode == "corrupt" {
		result.Findings[0].Message = "corrupted-payload-must-not-leak"
	}
	return result, err
}

func TestAdmissionDiagnosticDisclosureRechecks(t *testing.T) {
	for _, action := range []string{"admissionReport.read", "repository.read"} {
		t.Run(action, func(t *testing.T) {
			var reads atomic.Int32
			r, server := diagnosticHTTPFixture(t, &diagnosticRevocationProvider{action: action}, 0, func(db datastore.Datastore) datastore.Datastore {
				return diagnosticFaultStore{Datastore: db, reads: &reads}
			})
			result := executeDiagnosticHTTP(t, server, r, map[string]any{"first": 2}, "alice")
			require.NotEmpty(t, result.Errors)
			require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions["code"])
			require.Nil(t, result.Data.Report)
			require.Zero(t, reads.Load())
		})
	}
	for _, mode := range []string{"missing", "corrupt", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			var reads atomic.Int32
			r, server := diagnosticHTTPFixture(t, &reportAuthZ{}, 0, func(db datastore.Datastore) datastore.Datastore {
				return diagnosticFaultStore{Datastore: db, mode: mode, reads: &reads}
			})
			result := executeDiagnosticHTTP(t, server, r, map[string]any{"first": 2}, "alice")
			if mode == "legacy" {
				require.Empty(t, result.Errors)
				require.Nil(t, result.Data.Report.Status.Resolved.Snapshot)
				require.True(t, result.Data.Report.Status.Resolved.Counts.Incomplete)
				require.Empty(t, result.Data.Report.Status.Resolved.Diagnostics.Edges)
				require.Zero(t, reads.Load())
				return
			}
			require.NotEmpty(t, result.Errors)
			require.Nil(t, result.Data.Report)
			if mode == "missing" {
				require.Equal(t, "SNAPSHOT_EXPIRED", result.Errors[0].Extensions["code"])
			} else {
				require.Equal(t, "ADMISSION_REPORT_UNAVAILABLE", result.Errors[0].Extensions["code"])
			}
		})
	}
}

func TestAdmissionDiagnosticConnectionByteBudget(t *testing.T) {
	r, server := diagnosticHTTPFixture(t, &reportAuthZ{}, 4000, nil)
	args := map[string]any{"first": 100}
	total := 0
	for range 4 {
		result := executeDiagnosticHTTP(t, server, r, args, "alice")
		require.Empty(t, result.Errors)
		page := result.Data.Report.Status.Resolved.Diagnostics
		require.NotEmpty(t, page.Edges)
		require.Less(t, len(page.Edges), 33)
		total += len(page.Edges)
		if !page.PageInfo.HasNext {
			break
		}
		args["after"] = *page.PageInfo.End
	}
	require.Equal(t, 33, total)
}
