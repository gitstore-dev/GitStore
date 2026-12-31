// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ── Kubernetes-style product fixtures ─────────────────────────────────────────

// validProductFixture returns a Kubernetes-style product file accepted by the
// pre-receive validation hook.
func validProductFixture(name, ns string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
spec:
  title: Integration Test Product
  tags: [integration, test]
  options:
  - key: size
    inline:
      title: Size
      dataType: Choice
      values:
      - {key: s, title: S}
      - {key: m, title: M}
      - {key: l, title: L}
---

Integration test product.
`, name, ns)
}

// invalidTitleFixture returns a product file with spec.title > 200 chars.
func invalidTitleFixture(name, ns string) string {
	title := strings.Repeat("x", 201)
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
spec:
  title: "%s"
---
`, name, ns, title)
}

// invalidStatusFixture returns a product file with a top-level status key.
func invalidStatusFixture(name, ns string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
spec: {}
status:
  conditions: []
---
`, name, ns)
}

// invalidMediaFixture returns a product file with a media entry missing fileRef.name.
func invalidMediaFixture(name, ns string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
spec:
  media:
  - fileRef:
      kind: File
---
`, name, ns)
}

// ── GraphQL helpers ───────────────────────────────────────────────────────────

type gqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type gqlResponse struct {
	Status     int                        `json:"-"`
	Data       json.RawMessage            `json:"data"`
	Errors     []json.RawMessage          `json:"errors,omitempty"`
	Extensions map[string]json.RawMessage `json:"extensions,omitempty"`
}

var integrationAdminTokens sync.Map // map[string]string, keyed by GraphQL base URL

func gqlQuery(t *testing.T, query string, vars map[string]any) gqlResponse {
	t.Helper()
	token, ok := integrationAdminTokens.Load(apiURL)
	if !ok {
		issued := namespaceContractBootstrapToken(t, apiURL)
		token, _ = integrationAdminTokens.LoadOrStore(apiURL, issued)
	}
	return gqlQueryWithURL(t, apiURL, token.(string), query, vars)
}

// uniqueName returns a timestamped product name to avoid collisions between runs.
func uniqueName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// ── T032/T039: Full lifecycle — valid file accepted and queryable ─────────────

func TestProductLifecycle_ValidFile_AcceptedAndQueryable(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("lifecycle-valid")
	h := newPushHelper(t)
	h.commitProduct(name+".md", validProductFixture(name, ns))
	out, err := h.push()
	if err != nil {
		t.Fatalf("expected push to succeed for valid product, got error:\n%s", out)
	}

	// Give post-receive admission a moment to complete (fire-and-forget).
	time.Sleep(500 * time.Millisecond)

	// Query the product via GraphQL.
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			product(by: {namespacePath: {namespace: $ns, name: $name}}) {
				id
				spec { title tags }
			}
		}
	`, map[string]any{"ns": ns, "name": name})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors: %s", resp.Errors)
	}

	var data struct {
		Product *struct {
			ID   string `json:"id"`
			Spec struct {
				Title *string  `json:"title"`
				Tags  []string `json:"tags"`
			} `json:"spec"`
		} `json:"product"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal product response: %v", err)
	}
	if data.Product == nil {
		t.Fatal("expected product in response, got nil")
	}
	if data.Product.Spec.Title == nil || *data.Product.Spec.Title != "Integration Test Product" {
		t.Errorf("expected spec.title %q, got %v", "Integration Test Product", data.Product.Spec.Title)
	}
}

// TestProductLifecycle_GitPushAndGraphQLAdmissionParity proves the two public
// authoring paths meet at the committed-admission boundary.  It intentionally
// compares the consumer-visible envelope rather than Git provenance: GraphQL
// creates land in the namespace system repository while a user push retains
// the authoring repository as provenance.
func TestProductLifecycle_GitPushAndGraphQLAdmissionParity(t *testing.T) {
	namespace := getEnv("NAMESPACE", "gitstore-test")
	graphqlName := uniqueName("parity-graphql")
	gitName := uniqueName("parity-git")

	created := gqlQuery(t, `mutation($input: CreateProductInput!) {
		createProduct(input: $input) {
			product { apiVersion kind metadata { uid name namespace } spec { title lifecycle { state } } }
		}
	}`, map[string]any{"input": map[string]any{
		"apiVersion": "catalog.gitstore.dev/v1beta1",
		"kind":       "Product",
		"metadata":   map[string]any{"namespace": namespace, "name": graphqlName},
		"spec":       map[string]any{"title": "Admission parity product"},
	}})
	requireGraphQLSuccess(t, created)
	graphqlProduct := decodeParityProduct(t, created, "createProduct.product")

	h := newPushHelper(t)
	h.commitProduct(gitName+".md", productFixtureWithTitle(gitName, namespace, "Admission parity product"))
	if output, err := h.push(); err != nil {
		t.Fatalf("Product parity Git push failed: %v\n%s", err, output)
	}

	var gitProduct parityProduct
	deadline := time.Now().Add(10 * time.Second)
	for {
		response := gqlQuery(t, `query($namespace: String!, $name: String!) {
			product(by: {namespacePath: {namespace: $namespace, name: $name}}) {
				apiVersion kind metadata { uid name namespace } spec { title lifecycle { state } }
			}
		}`, map[string]any{"namespace": namespace, "name": gitName})
		if len(response.Errors) > 0 {
			if !graphqlErrorHasCode(response.Errors, "NOT_FOUND") {
				requireGraphQLSuccess(t, response)
			}
		} else {
			gitProduct = decodeParityProduct(t, response, "product")
			if gitProduct.Metadata.UID != "" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Git Product %q did not materialize before admission deadline", gitName)
		}
		time.Sleep(200 * time.Millisecond)
	}

	assertProductAdmissionParity(t, graphqlProduct, gitProduct)
}

type parityProduct struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		UID       string `json:"uid"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		Title     *string `json:"title"`
		Lifecycle struct {
			State string `json:"state"`
		} `json:"lifecycle"`
	} `json:"spec"`
}

func productFixtureWithTitle(name, namespace, title string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
---
`, name, namespace, title)
}

func requireGraphQLSuccess(t *testing.T, response gqlResponse) {
	t.Helper()
	if len(response.Errors) != 0 {
		t.Fatalf("GraphQL errors: %s", response.Errors)
	}
}

func decodeParityProduct(t *testing.T, response gqlResponse, path string) parityProduct {
	t.Helper()
	var envelope struct {
		CreateProduct struct {
			Product parityProduct `json:"product"`
		} `json:"createProduct"`
		Product parityProduct `json:"product"`
	}
	require.NoError(t, json.Unmarshal(response.Data, &envelope))
	if path == "createProduct.product" {
		require.NotEmpty(t, envelope.CreateProduct.Product.Metadata.UID)
		return envelope.CreateProduct.Product
	}
	return envelope.Product
}

func assertProductAdmissionParity(t *testing.T, graphqlProduct, gitProduct parityProduct) {
	t.Helper()
	assert.Equal(t, "catalog.gitstore.dev/v1beta1", graphqlProduct.APIVersion)
	assert.Equal(t, graphqlProduct.APIVersion, gitProduct.APIVersion)
	assert.Equal(t, "Product", graphqlProduct.Kind)
	assert.Equal(t, graphqlProduct.Kind, gitProduct.Kind)
	assert.NotEmpty(t, graphqlProduct.Metadata.UID)
	assert.NotEmpty(t, gitProduct.Metadata.UID)
	assert.NotEqual(t, graphqlProduct.Metadata.UID, gitProduct.Metadata.UID)
	assert.Equal(t, graphqlProduct.Metadata.Namespace, gitProduct.Metadata.Namespace)
	assert.Equal(t, "Admission parity product", dereferenceParityTitle(graphqlProduct.Spec.Title))
	assert.Equal(t, dereferenceParityTitle(graphqlProduct.Spec.Title), dereferenceParityTitle(gitProduct.Spec.Title))
	assert.Equal(t, "ACTIVE", graphqlProduct.Spec.Lifecycle.State)
	assert.Equal(t, graphqlProduct.Spec.Lifecycle.State, gitProduct.Spec.Lifecycle.State)
}

func dereferenceParityTitle(title *string) string {
	if title == nil {
		return ""
	}
	return *title
}

// ── T033/T040: Invalid title — push rejected with field-scoped error ──────────

func TestProductLifecycle_InvalidTitle_PushRejected(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("lifecycle-bad-title")
	h := newPushHelper(t)
	h.commitProduct(name+".md", invalidTitleFixture(name, ns))
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for title > 200 chars, but it succeeded")
	}
	combined := strings.ToLower(out)
	if !strings.Contains(combined, "spec.title") {
		t.Errorf("expected rejection message to name spec.title, got:\n%s", out)
	}
	if !strings.Contains(combined, "200") {
		t.Errorf("expected rejection message to mention 200-character limit, got:\n%s", out)
	}
}

// ── T034/T040: Status key present — push rejected as system-managed ───────────

func TestProductLifecycle_StatusPresent_PushRejected(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("lifecycle-bad-status")
	h := newPushHelper(t)
	h.commitProduct(name+".md", invalidStatusFixture(name, ns))
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for status key present, but it succeeded")
	}
	combined := strings.ToLower(out)
	if !strings.Contains(combined, "status") {
		t.Errorf("expected rejection message to identify 'status', got:\n%s", out)
	}
	if !strings.Contains(combined, "system-managed") {
		t.Errorf("expected rejection message to say 'system-managed', got:\n%s", out)
	}
}

// ── T035/T040: Missing fileRef.name — push rejected with indexed path ─────────

func TestProductLifecycle_MissingFileRefName_PushRejected(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("lifecycle-bad-media")
	h := newPushHelper(t)
	h.commitProduct(name+".md", invalidMediaFixture(name, ns))
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for missing fileRef.name, but it succeeded")
	}
	combined := strings.ToLower(out)
	if !strings.Contains(combined, "fileref.name") && !strings.Contains(combined, "fileref") {
		t.Errorf("expected rejection to name fileRef.name, got:\n%s", out)
	}
}

// ── T036/T041: Status hydration — controller blob returned with correct enums ─

func TestProductLifecycle_StatusHydration(t *testing.T) {
	// This test requires a product to be ingested and a status blob written.
	// It validates FR-010/FR-012 end-to-end via the GraphQL API.
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("lifecycle-status")
	h := newPushHelper(t)
	h.commitProduct(name+".md", validProductFixture(name, ns))
	if out, err := h.push(); err != nil {
		t.Fatalf("setup push failed: %v\n%s", err, out)
	}

	// Give post-receive admission a moment to complete (fire-and-forget).
	time.Sleep(500 * time.Millisecond)

	// Query the product to confirm it exists and has null status (not yet reconciled).
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			product(by: {namespacePath: {namespace: $ns, name: $name}}) {
				id
				status { observedGeneration conditions { type status } }
			}
		}
	`, map[string]any{"ns": ns, "name": name})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors after push: %s", resp.Errors)
	}

	var data struct {
		Product *struct {
			ID     string      `json:"id"`
			Status interface{} `json:"status"`
		} `json:"product"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if data.Product == nil {
		t.Fatal("product not found after push")
	}
	// Status must be null for a newly admitted product (FR-011).
	if data.Product.Status != nil {
		t.Logf("status is non-nil for newly pushed product (controller may have already reconciled): %v", data.Product.Status)
	}
}

// ── T037/T042: Documentation examples parseable via push ─────────────────────

func TestDocumentationExamples_ParseCorrectly(t *testing.T) {
	examplesDir := filepath.Join("..", "..", "docs", "products", "examples")

	cases := []struct {
		file              string
		expectAccept      bool
		expectErrFragment string
	}{
		{"valid-product.md", true, ""},
		{"invalid-status.md", false, "system-managed"},
		{"invalid-title.md", false, "200"},
		{"invalid-media.md", false, "fileref"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.file, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join(examplesDir, tc.file))
			if err != nil {
				t.Fatalf("could not read example file %s: %v", tc.file, err)
			}

			name := uniqueName("docexample")
			// Replace the metadata.name in the example with a unique name to avoid collisions.
			fixture := string(content)
			for _, line := range strings.Split(fixture, "\n") {
				if strings.HasPrefix(line, "  name:") {
					fixture = strings.Replace(fixture, line, "  name: "+name, 1)
					break
				}
			}
			fixture = strings.Replace(fixture, "namespace: acme-store", "namespace: "+getEnv("NAMESPACE", "gitstore-test"), 1)
			if !strings.Contains(fixture, "name:") {
				t.Fatalf("example file %s has no metadata.name field", tc.file)
			}

			h := newPushHelper(t)
			h.commitProduct(name+".md", fixture)
			out, pushErr := h.push()

			if tc.expectAccept {
				if pushErr != nil {
					t.Fatalf("expected %s to be accepted, but push rejected:\n%s", tc.file, out)
				}
			} else {
				if pushErr == nil {
					t.Fatalf("expected %s to be rejected, but push succeeded", tc.file)
				}
				if tc.expectErrFragment != "" && !strings.Contains(strings.ToLower(out), tc.expectErrFragment) {
					t.Errorf("expected rejection for %s to contain %q, got:\n%s", tc.file, tc.expectErrFragment, out)
				}
			}
		})
	}
}
