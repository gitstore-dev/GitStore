// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"go.uber.org/zap"
)

type reportAuthZ struct {
	deny  string
	calls []string
}

func reportForHarness(t *testing.T, h *repositoryAuthzHarness) *datastore.AdmissionReport {
	t.Helper()
	r, err := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{
		ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
		RepositoryRef: datastore.AdmissionReportRepository{Namespace: h.sourceNamespace.Name, NamespaceUID: h.sourceNamespace.UID, Name: h.repository.Name, UID: h.repository.UID},
		Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
		Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
	}, "admission", uuid.NewString(), time.Now(), 0)
	require.NoError(t, err)
	require.NoError(t, h.store.(datastore.AdmissionReportCapable).AdmissionReportStore().CreateAdmissionReport(t.Context(), r))
	return r
}

type reportReadProbe struct {
	datastore.Datastore
	reports datastore.AdmissionReportStore
	reads   int
	drift   string
}

func (s *reportReadProbe) AdmissionReportStore() datastore.AdmissionReportStore {
	return &reportProbeStore{AdmissionReportStore: s.reports, probe: s}
}

type reportProbeStore struct {
	datastore.AdmissionReportStore
	probe *reportReadProbe
}

func (s *reportProbeStore) GetAdmissionReport(ctx context.Context, uid string) (*datastore.AdmissionReport, error) {
	s.probe.reads++
	if s.probe.drift == "report-unavailable" {
		return nil, errors.New("private report failure")
	}
	if s.probe.reads > 1 {
		return nil, errors.New("unexpected second report read")
	}
	return s.AdmissionReportStore.GetAdmissionReport(ctx, uid)
}
func (s *reportReadProbe) GetNamespace(ctx context.Context, uid string) (*datastore.Namespace, error) {
	ns, err := s.Datastore.GetNamespace(ctx, uid)
	if err != nil {
		return nil, err
	}
	copy := *ns
	switch s.drift {
	case "namespace":
		copy.UID = uuid.NewString()
	case "unavailable":
		return nil, errors.New("unavailable")
	}
	return &copy, nil
}
func (s *reportReadProbe) GetRepository(ctx context.Context, uid string) (*datastore.Repository, error) {
	repo, err := s.Datastore.GetRepository(ctx, uid)
	if err != nil {
		return nil, err
	}
	copy := *repo
	switch s.drift {
	case "repository":
		copy.UID = uuid.NewString()
	case "scope":
		copy.Namespace = "other"
	case "deleted":
		now := time.Now()
		copy.DeletionTimestamp = &now
	}
	return &copy, nil
}

func TestAdmissionReportHTTPDisclosureAndSnapshots(t *testing.T) {
	for _, drift := range []string{"", "namespace", "repository", "scope", "deleted", "unavailable", "authz-unavailable", "report-unavailable", "missing", "invalid-id"} {
		t.Run(drift, func(t *testing.T) {
			h := newRepositoryAuthzHarness(t)
			r := reportForHarness(t, h)
			probe := &reportReadProbe{Datastore: h.store, reports: h.store.(datastore.AdmissionReportCapable).AdmissionReportStore(), drift: drift}
			provider := &reportAuthZ{}
			registry := auth.NewProviderRegistry(nil, provider, nil)
			if drift == "authz-unavailable" {
				registry = auth.NewProviderRegistry(nil, nil, nil)
			}
			root, err := resolver.NewResolver(resolver.ResolverDeps{Store: probe, Registry: registry, Logger: zap.NewNop()})
			require.NoError(t, err)
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			authorizer := security.NewAuthorizeWithStore(registry, probe, zap.NewNop())
			server.AroundFields(authorizer.GraphQLFieldAuthorizer)
			uid := r.UID
			if drift == "missing" {
				uid = uuid.NewString()
			}
			if drift == "invalid-id" {
				uid = strings.Repeat("a", 4096)
			}
			id, err := resolver.EncodeNodeID("AdmissionReport", uid)
			require.NoError(t, err)
			repositoryID, err := resolver.EncodeNodeID("Repository", r.Spec.RepositoryRef.UID)
			require.NoError(t, err)
			for _, field := range []string{"admissionReport", "admissionReportByName", "node", "nodes"} {
				probe.reads = 0
				selection := `id ... on AdmissionReport { apiVersion kind metadata {name namespace uid generation resourceVersion owner {kind name}} spec {executionId batchId attempt repositoryRef {apiVersion name namespace uid} target {commit inputDigest}} status {observedGeneration conditions {type} resolved {state conclusion counts {planned unresolved}}}}`
				query := `query($id:ID!){ ` + field + `(id:$id){` + selection + `}}`
				if field == "admissionReport" {
					query = `query($id:ID!){admissionReport(by:{id:$id}){` + selection + `}}`
				}
				if field == "admissionReportByName" {
					query = `query($id:ID!,$namespace:String!,$name:String!){admissionReport(by:{namespacePath:{namespace:$namespace,name:$name}}){` + selection + `}}`
					query = strings.ReplaceAll(query, "$id:ID!,", "")
				}
				if field == "nodes" {
					query = `query($id:ID!){nodes(ids:[$id]){` + selection + `}}`
				}
				body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"id": id, "namespace": h.sourceNamespace.Name, "name": "admission-" + uid}})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(auth.ContextWithPrincipal(req.Context(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
				response := httptest.NewRecorder()
				server.ServeHTTP(response, req)
				require.Equal(t, 200, response.Code, response.Body.String())
				var result struct {
					Data   map[string]any `json:"data"`
					Errors []any          `json:"errors"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
				if drift == "" {
					require.Empty(t, result.Errors, response.Body.String())
					require.Contains(t, response.Body.String(), `"state":"QUEUED"`)
					require.Contains(t, response.Body.String(), `"apiVersion":"admission.gitstore.dev/v1beta1"`)
					require.Contains(t, response.Body.String(), `"apiVersion":"gitstore.dev/v1beta1"`)
					require.Contains(t, response.Body.String(), `"kind":"SERVICE_ACCOUNT"`)
					require.Contains(t, response.Body.String(), `"id":"`+id+`"`)
					require.Contains(t, response.Body.String(), `"uid":"`+id+`"`)
					require.Contains(t, response.Body.String(), `"uid":"`+repositoryID+`"`)
					require.NotContains(t, response.Body.String(), `"uid":"`+r.UID+`"`)
					require.NotContains(t, response.Body.String(), `"uid":"`+r.Spec.RepositoryRef.UID+`"`)
				} else {
					require.NotEmpty(t, result.Errors, response.Body.String())
					require.NotContains(t, response.Body.String(), r.Spec.ExecutionID)
				}
				require.NotContains(t, response.Body.String(), "private report failure")
				if drift == "invalid-id" {
					require.Zero(t, probe.reads)
				}
				require.LessOrEqual(t, probe.reads, 1, "read must use the authorized field snapshot")
			}
		})
	}
}

func TestAdmissionReportNamedSelectorsAndOneOf(t *testing.T) {
	h := newRepositoryAuthzHarness(t)
	r := reportForHarness(t, h)
	id, err := resolver.EncodeNodeID("AdmissionReport", r.UID)
	require.NoError(t, err)
	wrongKindID, err := resolver.EncodeNodeID("Repository", r.UID)
	require.NoError(t, err)
	validPath := map[string]any{"namespace": r.Namespace, "name": r.Name}
	for _, tc := range []struct {
		name  string
		by    map[string]any
		reads int
		code  string
	}{
		{"empty", map[string]any{}, 0, ""},
		{"null-id", map[string]any{"id": nil}, 0, ""},
		{"both", map[string]any{"id": id, "namespacePath": validPath}, 0, ""},
		{"raw-id", map[string]any{"id": r.UID}, 0, "BAD_USER_INPUT"},
		{"wrong-kind-id", map[string]any{"id": wrongKindID}, 0, "BAD_USER_INPUT"},
		{"null-extra-field", map[string]any{"id": id, "namespacePath": nil}, 0, ""},
		{"null-extra-id", map[string]any{"id": nil, "namespacePath": validPath}, 0, ""},
		{"blank-namespace", map[string]any{"namespacePath": map[string]any{"namespace": " ", "name": r.Name}}, 0, ""},
		{"blank-name", map[string]any{"namespacePath": map[string]any{"namespace": r.Namespace, "name": ""}}, 0, ""},
		{"wrong-namespace", map[string]any{"namespacePath": map[string]any{"namespace": "another-store", "name": r.Name}}, 1, "NOT_FOUND"},
		{"unknown-name", map[string]any{"namespacePath": map[string]any{"namespace": r.Namespace, "name": "missing"}}, 0, "NOT_FOUND"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &reportReadProbe{Datastore: h.store, reports: h.store.(datastore.AdmissionReportCapable).AdmissionReportStore()}
			registry := auth.NewProviderRegistry(nil, &reportAuthZ{}, nil)
			root, err := resolver.NewResolver(resolver.ResolverDeps{Store: probe, Registry: registry, Logger: zap.NewNop()})
			require.NoError(t, err)
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			authorizer := security.NewAuthorizeWithStore(registry, probe, zap.NewNop())
			server.AroundFields(authorizer.GraphQLFieldAuthorizer)
			body, err := json.Marshal(map[string]any{"query": `query($by:AdmissionReportBy!){admissionReport(by:$by){id spec{executionId}}}`, "variables": map[string]any{"by": tc.by}})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(auth.ContextWithPrincipal(req.Context(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			require.NotEqual(t, http.StatusInternalServerError, response.Code, response.Body.String())
			var result struct {
				Errors []struct {
					Extensions map[string]any `json:"extensions"`
				} `json:"errors"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.NotEmpty(t, result.Errors, response.Body.String())
			if tc.code != "" {
				require.Equal(t, tc.code, result.Errors[0].Extensions["code"])
			}
			require.NotContains(t, response.Body.String(), r.Spec.ExecutionID)
			require.Equal(t, tc.reads, probe.reads)
		})
	}
}

func (a *reportAuthZ) Name() string { return "report-test" }
func (a *reportAuthZ) Authorize(_ context.Context, _ *auth.Principal, action string, _ auth.ResourceContext) (auth.Decision, error) {
	a.calls = append(a.calls, action)
	if action == a.deny {
		return auth.Deny(a.Name(), "denied"), nil
	}
	return auth.Allow(a.Name(), "allowed"), nil
}

func TestAdmissionReportReadAuthorization(t *testing.T) {
	for _, field := range []string{"admissionReport", "admissionReportByName", "node", "nodes"} {
		for _, deny := range []string{"", "admissionReport.read", "repository.read"} {
			t.Run(field+"/"+deny, func(t *testing.T) {
				h := newRepositoryAuthzHarness(t)
				r, err := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{
					ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
					RepositoryRef: datastore.AdmissionReportRepository{Namespace: h.sourceNamespace.Name, NamespaceUID: h.sourceNamespace.UID, Name: h.repository.Name, UID: h.repository.UID},
					Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
					Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
				}, "admission", uuid.NewString(), time.Now(), 0)
				require.NoError(t, err)
				require.NoError(t, h.store.(datastore.AdmissionReportCapable).AdmissionReportStore().CreateAdmissionReport(t.Context(), r))
				provider := &reportAuthZ{deny: deny}
				registry := auth.NewProviderRegistry(nil, provider, nil)
				middleware := security.NewAuthorizeWithStore(registry, h.store, zap.NewNop())
				id := base64.StdEncoding.EncodeToString([]byte("gid://GitStore/AdmissionReport/" + r.UID))
				args := map[string]any{"id": id}
				if field == "admissionReport" {
					args = map[string]any{"by": model.AdmissionReportBy{ID: &id}}
				}
				if field == "admissionReportByName" {
					args = map[string]any{"by": model.AdmissionReportBy{NamespacePath: &model.AdmissionReportNamespacePath{Namespace: r.Namespace, Name: r.Name}}}
				}
				if field == "nodes" {
					args = map[string]any{"ids": []string{id}}
				}
				fieldName := field
				if field == "admissionReportByName" {
					fieldName = "admissionReport"
				}
				fc := &graphql.FieldContext{Object: "Query", Field: graphql.CollectedField{Field: &ast.Field{Name: fieldName}}, Args: args}
				ctx := graphql.WithFieldContext(auth.ContextWithPrincipal(t.Context(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"}), fc)
				called := false
				_, err = middleware.GraphQLFieldAuthorizer(ctx, func(ctx context.Context) (any, error) {
					called = true
					// The field-authorized snapshot must be used by both typed and generic reads.
					root, rootErr := resolver.NewResolver(resolver.ResolverDeps{Store: h.store, Registry: registry, Logger: zap.NewNop()})
					require.NoError(t, rootErr)
					if field == "admissionReport" {
						return root.Query().AdmissionReport(ctx, model.AdmissionReportBy{ID: &id})
					}
					if field == "admissionReportByName" {
						return root.Query().AdmissionReport(ctx, model.AdmissionReportBy{NamespacePath: &model.AdmissionReportNamespacePath{Namespace: r.Namespace, Name: r.Name}})
					}
					if field == "node" {
						return root.Query().Node(ctx, id)
					}
					return root.Query().Nodes(ctx, []string{id})
				})
				if deny != "" {
					require.Error(t, err)
					require.False(t, called)
				} else {
					require.NoError(t, err)
					require.True(t, called)
					require.Contains(t, provider.calls, "admissionReport.read")
					require.Contains(t, provider.calls, "repository.read")
				}
			})
		}
	}
}
