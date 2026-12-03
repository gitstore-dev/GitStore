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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/complexity"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/validator/rules"
	"go.uber.org/zap"
)

type sarifHTTPResult struct {
	Data map[string]struct {
		SARIF map[string]any `json:"sarif"`
	} `json:"data"`
	Errors []struct {
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
	Raw string `json:"-"`
}

func requestSARIF(ctx context.Context, server http.Handler, report *datastore.AdmissionReport, root string) (sarifHTTPResult, error) {
	id, err := resolver.EncodeNodeID("AdmissionReport", report.UID)
	if err != nil {
		return sarifHTTPResult{}, err
	}
	query := `query($id:ID!){admissionReport(by:{id:$id}){sarif}}`
	if root == "node" {
		query = `query($id:ID!){node(id:$id){... on AdmissionReport{sarif}}}`
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"id": id}})
	if err != nil {
		return sarifHTTPResult{}, err
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(auth.ContextWithPrincipal(ctx, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != 200 {
		return sarifHTTPResult{}, fmt.Errorf("HTTP %d: %s", response.Code, response.Body.String())
	}
	var result sarifHTTPResult
	err = json.Unmarshal(response.Body.Bytes(), &result)
	result.Raw = response.Body.String()
	return result, err
}

func TestSARIFHTTPUsesAuthorizedPinnedReport(t *testing.T) {
	r, server := diagnosticHTTPFixture(t, &sarifPolicy{}, 0, nil)
	for _, root := range []string{"admissionReport", "node"} {
		result, err := requestSARIF(t.Context(), server, r, root)
		require.NoError(t, err)
		require.Empty(t, result.Errors, result.Raw)
		doc := result.Data[root].SARIF
		require.Equal(t, "2.1.0", doc["version"])
		run := doc["runs"].([]any)[0].(map[string]any)
		require.Len(t, run["results"].([]any), 33)
		props := run["properties"].(map[string]any)["gitstore"].(map[string]any)
		require.Equal(t, r.Status.Diagnostics.Digest, props["diagnosticsSnapshot"])
		require.Equal(t, r.UID, props["reportUid"])
	}
}

func TestSARIFHTTPRejectsPendingReport(t *testing.T) {
	h := newRepositoryAuthzHarness(t)
	r := reportForHarness(t, h)
	registry := auth.NewProviderRegistry(nil, &sarifPolicy{}, nil)
	root, err := resolver.NewResolver(resolver.ResolverDeps{Store: h.store, Registry: registry, Logger: zap.NewNop()})
	require.NoError(t, err)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	authorizer := security.NewAuthorizeWithStore(registry, h.store, zap.NewNop())
	server.AroundFields(authorizer.GraphQLFieldAuthorizer)
	result, err := requestSARIF(t.Context(), server, r, "admissionReport")
	require.NoError(t, err)
	require.NotEmpty(t, result.Errors)
	require.Contains(t, result.Raw, "REPORT_NOT_COMPLETED")
	require.Nil(t, result.Data["admissionReport"].SARIF)
}

func TestSARIFHTTPFailsClosedOnUnavailableFindings(t *testing.T) {
	for _, mode := range []string{"legacy", "missing", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			var reads atomic.Int32
			r, server := diagnosticHTTPFixture(t, &sarifPolicy{}, 0, func(db datastore.Datastore) datastore.Datastore {
				return diagnosticFaultStore{Datastore: db, mode: mode, reads: &reads}
			})
			result, err := requestSARIF(t.Context(), server, r, "admissionReport")
			require.NoError(t, err)
			require.NotEmpty(t, result.Errors)
			require.Nil(t, result.Data["admissionReport"].SARIF)
			require.NotContains(t, result.Raw, "corrupted-payload-must-not-leak")
			if mode == "legacy" {
				require.Zero(t, reads.Load())
			}
		})
	}
}

func TestSARIFHTTPRechecksDisclosureBeforeReading(t *testing.T) {
	for _, action := range []string{"admissionReport.read", "repository.read"} {
		t.Run(action, func(t *testing.T) {
			var reads atomic.Int32
			r, server := diagnosticHTTPFixture(t, &diagnosticRevocationProvider{action: action}, 0, func(db datastore.Datastore) datastore.Datastore {
				return diagnosticFaultStore{Datastore: db, reads: &reads}
			})
			result, err := requestSARIF(t.Context(), server, r, "admissionReport")
			require.NoError(t, err)
			require.NotEmpty(t, result.Errors)
			require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions["code"])
			require.Zero(t, reads.Load())
		})
	}
}

type sarifPolicy struct{ revoked atomic.Bool }

func (*sarifPolicy) Name() string { return "sarif-test" }
func (p *sarifPolicy) Authorize(_ context.Context, _ *auth.Principal, action string, _ auth.ResourceContext) (auth.Decision, error) {
	if p.revoked.Load() && (action == "admissionReport.read" || action == "repository.read") {
		return auth.Deny(p.Name(), "revoked"), nil
	}
	return auth.Allow(p.Name(), "allowed"), nil
}

type sarifReadStore struct {
	datastore.Datastore
	before func(context.Context, int) error
}

func (s sarifReadStore) AdmissionReportStore() datastore.AdmissionReportStore {
	return s.Datastore.(datastore.AdmissionReportCapable).AdmissionReportStore()
}
func (s sarifReadStore) AdmissionReportDiagnostics() datastore.AdmissionReportDiagnosticStore {
	return sarifReadPages{s.Datastore.(datastore.AdmissionReportDiagnosticsCapable).AdmissionReportDiagnostics(), s.before}
}

type sarifReadPages struct {
	datastore.AdmissionReportDiagnosticStore
	before func(context.Context, int) error
}

func (s sarifReadPages) GetAdmissionDiagnosticPage(ctx context.Context, uid, digest string, number int) (*datastore.AdmissionDiagnosticPage, error) {
	if err := s.before(ctx, number); err != nil {
		return nil, err
	}
	return s.AdmissionReportDiagnosticStore.GetAdmissionDiagnosticPage(ctx, uid, digest, number)
}

func TestSARIFHTTPRevocationDuringReadDisclosesNoDocument(t *testing.T) {
	policy := &sarifPolicy{}
	r, server := diagnosticHTTPFixture(t, policy, 0, func(db datastore.Datastore) datastore.Datastore {
		return sarifReadStore{db, func(_ context.Context, number int) error {
			if number == 2 {
				policy.revoked.Store(true)
			}
			return nil
		}}
	})
	result, err := requestSARIF(t.Context(), server, r, "admissionReport")
	require.NoError(t, err)
	require.NotEmpty(t, result.Errors)
	require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions["code"])
	require.Nil(t, result.Data["admissionReport"].SARIF)
	require.NotContains(t, result.Raw, "finding-00")
}

func TestSARIFHTTPLatePageFailureDisclosesNoPartialResults(t *testing.T) {
	r, server := diagnosticHTTPFixture(t, &sarifPolicy{}, 0, func(db datastore.Datastore) datastore.Datastore {
		return sarifReadStore{db, func(_ context.Context, number int) error {
			if number == 2 {
				return fmt.Errorf("private storage failure")
			}
			return nil
		}}
	})
	result, err := requestSARIF(t.Context(), server, r, "admissionReport")
	require.NoError(t, err)
	require.NotEmpty(t, result.Errors)
	require.Nil(t, result.Data["admissionReport"].SARIF)
	require.NotContains(t, result.Raw, "finding-00")
	require.NotContains(t, result.Raw, "private storage failure")
}

func TestSARIFHTTPBoundsConcurrencyAndReleasesCanceledReads(t *testing.T) {
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	decorate := func(db datastore.Datastore) datastore.Datastore {
		return sarifReadStore{db, func(ctx context.Context, number int) error {
			if number == 0 {
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}}
	}
	r, server := diagnosticHTTPFixture(t, &sarifPolicy{}, 0, decorate)
	r2, server2 := diagnosticHTTPFixture(t, &sarifPolicy{}, 0, decorate)
	type response struct {
		result sarifHTTPResult
		err    error
	}
	responses := make(chan response, 3)
	start := func(ctx context.Context, server http.Handler, r *datastore.AdmissionReport) {
		go func() {
			result, err := requestSARIF(ctx, server, r, "admissionReport")
			responses <- response{result, err}
		}()
	}
	waitStart := func() {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("read never started")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start(ctx, server, r)
	waitStart()
	cancel()
	select {
	case canceled := <-responses:
		require.NoError(t, canceled.err)
		require.Nil(t, canceled.result.Data["admissionReport"].SARIF)
	case <-time.After(2 * time.Second):
		t.Fatal("canceled read did not return")
	}
	start(t.Context(), server, r)
	start(t.Context(), server2, r2)
	waitStart()
	waitStart()
	busy, err := requestSARIF(t.Context(), server, r, "admissionReport")
	require.NoError(t, err)
	require.NotEmpty(t, busy.Errors)
	require.Equal(t, "FAILED_PRECONDITION", busy.Errors[0].Extensions["code"])
	require.Contains(t, busy.Raw, "SARIF_BUSY")
	unblock()
	for range 2 {
		select {
		case completed := <-responses:
			require.NoError(t, completed.err)
			require.Empty(t, completed.result.Errors)
			require.NotNil(t, completed.result.Data["admissionReport"].SARIF)
		case <-time.After(2 * time.Second):
			t.Fatal("completed read did not return")
		}
	}
}

func TestSARIFQueryCostIncludesAliasesAndGenericNodes(t *testing.T) {
	limit := config.DefaultEndpoint("admin").Limits
	schema := security.LimitSchema(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}}), limit)
	for _, tc := range []struct {
		query   string
		allowed bool
	}{
		{`{admissionReport(by:{id:"x"}){sarif}}`, true},
		{`{admissionReport(by:{id:"x"}){a:sarif b:sarif}}`, false},
		{`{a:admissionReport(by:{id:"x"}){sarif} b:admissionReport(by:{id:"y"}){sarif}}`, false},
		{`{nodes(ids:["x","y"]){...on AdmissionReport{sarif}}}`, false},
	} {
		doc, errs := gqlparser.LoadQueryWithRules(schema.Schema(), tc.query, rules.NewDefaultRules())
		require.Empty(t, errs)
		cost := complexity.Calculate(t.Context(), schema, doc.Operations[0], nil, security.ComplexityOptions(schema.Schema())...)
		require.Equal(t, tc.allowed, cost <= limit.Complexity, "cost %d for %s", cost, tc.query)
	}
}
