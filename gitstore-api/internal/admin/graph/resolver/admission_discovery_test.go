// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/99designs/gqlgen/complexity"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/validator/rules"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestAdmissionDiscoveryPaginationAndScope(t *testing.T) {
	h := newRepositoryAuthzHarness(t)
	registry := auth.NewProviderRegistry(nil, &reportAuthZ{}, nil)
	root, err := resolver.NewResolver(resolver.ResolverDeps{Store: h.store, Registry: registry, Logger: zap.NewNop()})
	require.NoError(t, err)
	ctx := auth.ContextWithPrincipal(t.Context(), &auth.Principal{Subject: "alice"})
	one := int32(1)
	first := reportForHarness(t, h)
	// Same-millisecond timestamp exercises UID tie breaking.
	second, err := datastore.NewAdmissionReport(func() datastore.AdmissionReportSpec { s := first.Spec; s.ExecutionID = uuid.NewString(); return s }(), first.OwnerName, first.OwnerUID, first.CreationTimestamp, 0)
	require.NoError(t, err)
	require.NoError(t, h.store.(datastore.AdmissionReportCapable).AdmissionReportStore().CreateAdmissionReport(ctx, second))
	page, err := root.Query().AdmissionReports(ctx, h.sourceNamespace.Name, &one, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Edges, 1)
	require.True(t, page.PageInfo.HasNextPage)
	continuation := page.PageInfo.EndCursor
	seen := map[string]bool{page.Edges[0].Node.Metadata.UID: true}
	for i := 0; i < 5; i++ {
		page, err = root.Query().AdmissionReports(ctx, h.sourceNamespace.Name, &one, continuation, nil, nil, nil)
		require.NoError(t, err)
		for _, e := range page.Edges {
			require.False(t, seen[e.Node.Metadata.UID])
			seen[e.Node.Metadata.UID] = true
		}
		if !page.PageInfo.HasNextPage {
			break
		}
		continuation = page.PageInfo.EndCursor
	}
	require.Len(t, seen, 2)
	for _, other := range []context.Context{auth.ContextWithPrincipal(ctx, &auth.Principal{Subject: "bob"})} {
		_, err = root.Query().AdmissionReports(other, h.sourceNamespace.Name, &one, continuation, nil, nil, nil)
		require.Error(t, err)
	}
	_, err = root.Query().AdmissionReports(ctx, h.targetNamespace.Name, &one, continuation, nil, nil, nil)
	require.Error(t, err)
	q := fmt.Sprintf(`spec.repositoryRef.uid:"%s" spec.target.commit:"%s"`, admissionNodeID(t, "Repository", h.repository.UID), first.Spec.Target.Commit)
	_, err = root.Query().AdmissionReports(ctx, h.sourceNamespace.Name, &one, continuation, nil, nil, &q)
	require.Error(t, err)
	tampered := *continuation
	tampered = tampered[:len(tampered)-4] + "AAAA"
	_, err = root.Query().AdmissionReports(ctx, h.sourceNamespace.Name, &one, &tampered, nil, nil, nil)
	require.Error(t, err)
}

func TestAdmissionDiscoveryHistoryDeletionAndAuthorization(t *testing.T) {
	for _, deny := range []string{"", "admissionReport.list", "admissionReport.read", "repository.read"} {
		t.Run(deny, func(t *testing.T) {
			h := newRepositoryAuthzHarness(t)
			prototype := reportForHarness(t, h)
			spec := prototype.Spec
			spec.ExecutionID = uuid.NewString()
			spec.Target.PreviousCommit = spec.Target.Commit
			spec.Target.Commit = ""
			old, err := datastore.NewAdmissionReport(spec, prototype.OwnerName, prototype.OwnerUID, time.Now().Add(-datastore.AdmissionReportRetention-time.Hour-time.Hour), 0)
			require.NoError(t, err)
			store := h.store.(datastore.AdmissionReportCapable).AdmissionReportStore()
			require.NoError(t, store.CreateAdmissionReport(t.Context(), old))
			status := old.Status
			status.State = "IN_PROGRESS"
			started := time.Now().UTC().Add(-time.Second)
			status.StartedAt = &started
			old, err = store.UpdateAdmissionReportStatus(t.Context(), old.UID, old.ResourceVersion, status)
			require.NoError(t, err)
			status = old.Status
			status.State = "COMPLETED"
			status.Conclusion = "SUCCESS"
			old, err = store.UpdateAdmissionReportStatus(t.Context(), old.UID, old.ResourceVersion, status)
			require.NoError(t, err)
			root, err := resolver.NewResolver(resolver.ResolverDeps{Store: h.store, Registry: auth.NewProviderRegistry(nil, &reportAuthZ{deny: deny}, nil), Logger: zap.NewNop()})
			require.NoError(t, err)
			q := fmt.Sprintf(`spec.repositoryRef.uid:"%s" spec.target.previousCommit:"%s" spec.target.ref:"refs/heads/main"`, admissionNodeID(t, "Repository", h.repository.UID), old.Spec.Target.PreviousCommit)
			var after *string
			found := []string{}
			for i := 0; i < 95; i++ {
				page, err := root.Query().AdmissionReports(t.Context(), old.Namespace, nil, after, nil, nil, &q)
				if deny == "admissionReport.list" {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				for _, e := range page.Edges {
					found = append(found, e.Node.Metadata.UID)
				}
				if !page.PageInfo.HasNextPage {
					break
				}
				after = page.PageInfo.EndCursor
			}
			if deny == "" {
				require.Equal(t, []string{admissionNodeID(t, "AdmissionReport", old.UID)}, found)
			} else {
				require.Empty(t, found)
			}
			bad := `spec.title:"private query"`
			_, err = root.Query().AdmissionReports(t.Context(), old.Namespace, nil, nil, nil, nil, &bad)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private query")
		})
	}
}

func TestAdmissionDiscoveryPinnedHighWaterAndBackward(t *testing.T) {
	h := newRepositoryAuthzHarness(t)
	first := reportForHarness(t, h)
	root, err := resolver.NewResolver(resolver.ResolverDeps{Store: h.store, Registry: auth.NewProviderRegistry(nil, &reportAuthZ{}, nil), Logger: zap.NewNop()})
	require.NoError(t, err)
	one := int32(1)
	page, err := root.Query().AdmissionReports(t.Context(), first.Namespace, &one, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Edges, 1)
	time.Sleep(2 * time.Millisecond)
	newer := reportForHarness(t, h)
	var seen []string
	after := page.PageInfo.EndCursor
	for i := 0; i < 5; i++ {
		page, err = root.Query().AdmissionReports(t.Context(), first.Namespace, &one, after, nil, nil, nil)
		require.NoError(t, err)
		for _, e := range page.Edges {
			seen = append(seen, e.Node.Metadata.UID)
		}
		if !page.PageInfo.HasNextPage {
			break
		}
		after = page.PageInfo.EndCursor
	}
	require.NotContains(t, seen, newer.UID)
	var before *string
	seen = nil
	for i := 0; i < 5; i++ {
		page, err = root.Query().AdmissionReports(t.Context(), first.Namespace, nil, nil, &one, before, nil)
		require.NoError(t, err)
		for _, e := range page.Edges {
			seen = append(seen, e.Node.Metadata.UID)
		}
		if !page.PageInfo.HasPreviousPage {
			break
		}
		before = page.PageInfo.StartCursor
	}
	require.Len(t, seen, 2)
	// Neither a query nor an invalid page size may silently become a full scan.
	bad := int32(101)
	_, err = root.Query().AdmissionReports(t.Context(), first.Namespace, &bad, nil, nil, nil, nil)
	require.Error(t, err)
	q := `spec.repositoryRef.uid:"` + admissionNodeID(t, "Repository", h.repository.UID) + `" spec.target.commit:"` + strings.Repeat("d", 40) + `"`
	page, err = root.Query().AdmissionReports(t.Context(), first.Namespace, nil, nil, nil, nil, &q)
	require.NoError(t, err)
	require.Empty(t, page.Edges)
	require.True(t, page.PageInfo.HasNextPage)
	require.NotNil(t, page.PageInfo.EndCursor)
}

func TestAdmissionDiscoveryHTTPAndCanonicalWorkBudget(t *testing.T) {
	for _, deny := range []string{"", "admissionReport.list", "admissionReport.read", "repository.read"} {
		t.Run(deny, func(t *testing.T) {
			h := newRepositoryAuthzHarness(t)
			r := reportForHarness(t, h)
			registry := auth.NewProviderRegistry(nil, &reportAuthZ{deny: deny}, nil)
			root, err := resolver.NewResolver(resolver.ResolverDeps{Store: h.store, Registry: registry, Logger: zap.NewNop()})
			require.NoError(t, err)
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			authorizer := security.NewAuthorizeWithStore(registry, h.store, zap.NewNop())
			server.AroundFields(authorizer.GraphQLFieldAuthorizer)
			body, err := json.Marshal(map[string]any{"query": `query($ns:String!){admissionReports(namespace:$ns,first:1){edges{node{id metadata{uid} status{resolved{state}}}} pageInfo{hasNextPage endCursor}}}`, "variables": map[string]any{"ns": r.Namespace}})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body)))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(auth.ContextWithPrincipal(request.Context(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			require.Equal(t, 200, response.Code)
			var result struct {
				Errors []any
				Data   map[string]any
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			opaqueID := admissionNodeID(t, "AdmissionReport", r.UID)
			if deny == "admissionReport.list" {
				require.NotEmpty(t, result.Errors)
			} else {
				require.Empty(t, result.Errors, response.Body.String())
			}
			if deny == "" {
				require.Contains(t, response.Body.String(), opaqueID)
			} else {
				require.NotContains(t, response.Body.String(), r.UID)
				require.NotContains(t, response.Body.String(), opaqueID)
			}
		})
	}
	limit := config.DefaultEndpoint("admin").Limits
	schema := security.LimitSchema(generated.NewExecutableSchema(generated.Config{}), limit)
	for _, tc := range []struct {
		q       string
		allowed bool
	}{
		{`{admissionReports(namespace:"demo",first:1){edges{node{id}}}}`, true},
		{`{a:admissionReports(namespace:"demo",first:1){edges{node{id}}} b:admissionReports(namespace:"demo",first:1){edges{node{id}}} c:admissionReports(namespace:"demo",first:1){edges{node{id}}} d:admissionReports(namespace:"demo",first:1){edges{node{id}}}}`, false},
		{`{admissionReports(namespace:"demo",first:2){edges{node{sarif}}}}`, false},
	} {
		doc, errs := gqlparser.LoadQueryWithRules(schema.Schema(), tc.q, rules.NewDefaultRules())
		require.Empty(t, errs)
		cost := complexity.Calculate(t.Context(), schema, doc.Operations[0], nil, security.ComplexityOptions(schema.Schema())...)
		require.Equal(t, tc.allowed, cost <= limit.Complexity, "cost %d", cost)
	}
}

func TestAdmissionDiscoveryRepositoryFilterRequiresOpaqueRepositoryID(t *testing.T) {
	h := newRepositoryAuthzHarness(t)
	report := reportForHarness(t, h)
	root, err := resolver.NewResolver(resolver.ResolverDeps{Store: h.store, Registry: auth.NewProviderRegistry(nil, &reportAuthZ{}, nil), Logger: zap.NewNop()})
	require.NoError(t, err)
	commit := report.Spec.Target.Commit
	queryFor := func(repositoryID string) string {
		return fmt.Sprintf(`spec.repositoryRef.uid:"%s" spec.target.commit:"%s"`, repositoryID, commit)
	}

	validQuery := queryFor(admissionNodeID(t, "Repository", h.repository.UID))
	page, err := root.Query().AdmissionReports(t.Context(), report.Namespace, nil, nil, nil, nil, &validQuery)
	require.NoError(t, err)
	require.Len(t, page.Edges, 1)
	require.Equal(t, admissionNodeID(t, "AdmissionReport", report.UID), page.Edges[0].Node.Metadata.UID)

	for _, id := range []string{
		h.repository.UID,
		admissionNodeID(t, "AdmissionReport", h.repository.UID),
	} {
		invalidQuery := queryFor(id)
		_, err := root.Query().AdmissionReports(t.Context(), report.Namespace, nil, nil, nil, nil, &invalidQuery)
		require.Error(t, err)
	}
}

func admissionNodeID(t *testing.T, kind, uid string) string {
	t.Helper()
	id, err := resolver.EncodeNodeID(kind, uid)
	require.NoError(t, err)
	return id
}
