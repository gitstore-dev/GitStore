// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"encoding/json"
	"fmt"
	"github.com/gitstore-dev/gitstore/tests/integration/internal/await"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ── Collection fixtures ───────────────────────────────────────────────────────

// minimalCollectionFixture returns a valid Collection with title only (no selector).
// selector is absent, so resolved.memberCount will be 0.
func minimalCollectionFixture(name, ns string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
---

Collection description for %s.
`, name, ns, name, name)
}

// collectionWithMatchLabels returns a Collection with an exact-match selector.
func collectionWithMatchLabels(name, ns string, labels map[string]string) string {
	var sb strings.Builder
	sb.WriteString("    matchLabels:\n")
	for k, v := range labels {
		fmt.Fprintf(&sb, "      %s: %s\n", k, v)
	}
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  selector:
%s---

Collection with matchLabels selector.
`, name, ns, name, sb.String())
}

// collectionWithMatchExpression returns a Collection with a single matchExpressions entry.
func collectionWithMatchExpression(name, ns, key, operator string, values []string) string {
	valuesYAML := ""
	if len(values) > 0 {
		var sb strings.Builder
		sb.WriteString("      values:\n")
		for _, v := range values {
			fmt.Fprintf(&sb, "      - %s\n", v)
		}
		valuesYAML = sb.String()
	}
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  selector:
    matchExpressions:
    - key: %s
      operator: %s
%s---

Collection with matchExpressions selector.
`, name, ns, name, key, operator, valuesYAML)
}

// invalidCollectionMissingTitle returns a Collection document with no spec.title.
func invalidCollectionMissingTitle(name, ns string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec: {}
---
`, name, ns)
}

// invalidCollectionBadTargetRef returns a Collection with targetRef.kind != Product.
func invalidCollectionBadTargetRef(name, ns, targetKind string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  targetRef:
    kind: %s
---
`, name, ns, name, targetKind)
}

// productWithLabel returns a valid product fixture with a single extra label.
func productWithLabel(name, ns, labelKey, labelValue string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
  labels:
    %s: %s
spec:
  title: %s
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

Product with label %s=%s.
`, name, ns, labelKey, labelValue, name, labelKey, labelValue)
}

// ── GraphQL result types ──────────────────────────────────────────────────────

type collectionCondition struct {
	Type               string  `json:"type"`
	Status             string  `json:"status"`
	Reason             *string `json:"reason"`
	Message            *string `json:"message"`
	ObservedGeneration *int    `json:"observedGeneration"`
}

type collectionQueryResult struct {
	ID         string `json:"id"`
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		Title    string `json:"title"`
		Selector any    `json:"selector"`
	} `json:"spec"`
	Status *struct {
		ObservedGeneration  int                   `json:"observedGeneration"`
		LastAppliedRevision *string               `json:"lastAppliedRevision"`
		Conditions          []collectionCondition `json:"conditions"`
		Resolved            *struct {
			MemberCount int `json:"memberCount"`
		} `json:"resolved"`
	} `json:"status"`
	Products *struct {
		Edges []struct {
			Node struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			} `json:"node"`
		} `json:"edges"`
		PageInfo struct {
			HasNextPage bool `json:"hasNextPage"`
		} `json:"pageInfo"`
	} `json:"products"`
}

// queryCollection fetches the full fixture page with bounded quota recovery.
// Functional reads share one principal across the suite; a throttled read may
// wait for refill without reducing the membership assertions' page size.
func queryCollection(t *testing.T, namespace, name string) *collectionQueryResult {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		collection, errs := tryQueryCollection(t, namespace, name)
		if len(errs) == 0 {
			return collection
		}
		// THROTTLED is transient, and NOT_FOUND is expected until the pushed
		// collection has been admitted and published.
		retryable := true
		for _, raw := range errs {
			var problem struct {
				Extensions struct{ Code string }
			}
			if json.Unmarshal(raw, &problem) != nil || (problem.Extensions.Code != "THROTTLED" && problem.Extensions.Code != "NOT_FOUND") {
				retryable = false
				break
			}
		}
		if !retryable || !time.Now().Before(deadline) {
			t.Fatalf("graphql errors querying collection %q: %s", name, errs)
		}
		time.Sleep(min(200*time.Millisecond, time.Until(deadline)))
	}
}

// tryQueryCollection is queryCollection without the fatal-on-GraphQL-error
// behavior, so a poll loop can tolerate a transient "not found" (the
// collection's own existence, not just its status, races the GraphQL read
// path immediately after push) instead of dying on the first attempt.
func tryQueryCollection(t *testing.T, namespace, name string) (*collectionQueryResult, []json.RawMessage) {
	t.Helper()
	resp := gqlQuery(t, `
		query($namespace: String!, $name: String!) {
			collection(by: {namespacePath: {namespace: $namespace, name: $name}}) {
				id
				apiVersion
				kind
				metadata { name uid }
				spec { title }
				status {
					observedGeneration
					lastAppliedRevision
					conditions { type status reason message observedGeneration }
					resolved { memberCount }
				}
				products(first: 50) {
					edges { node { metadata { name } } }
					pageInfo { hasNextPage }
				}
			}
		}
	`, map[string]any{"namespace": namespace, "name": name})
	if len(resp.Errors) > 0 {
		return nil, resp.Errors
	}
	var data struct {
		Collection *collectionQueryResult `json:"collection"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal collection response: %v", err)
	}
	return data.Collection, nil
}

func TestCollectionQueryRetriesThrottledRead(t *testing.T) {
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/admin/graphql" {
			t.Errorf("unexpected collection request: %s %s", r.Method, r.URL.Path)
		}
		var request gqlRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode collection request: %v", err)
			return
		}
		if !strings.Contains(request.Query, "products(first: 50)") {
			t.Error("quota recovery must retain the full membership fixture page")
		}
		w.Header().Set("Content-Type", "application/json")
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"errors":[{"message":"operation admission exhausted","extensions":{"code":"THROTTLED"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"collection":{"id":"fixture","metadata":{"name":"collection-fixture"}}}}`))
	}))
	t.Cleanup(server.Close)
	previousURL := apiURL
	apiURL = server.URL
	integrationAdminTokens.Store(server.URL, "fixture-token")
	t.Cleanup(func() {
		apiURL = previousURL
		integrationAdminTokens.Delete(server.URL)
	})
	collection := queryCollection(t, "fixture", "collection-fixture")
	if collection == nil || collection.ID != "fixture" || attempts.Load() != 2 {
		t.Fatalf("collection read did not recover after quota refill: collection=%+v attempts=%d", collection, attempts.Load())
	}
}

// findCondition returns the first condition with the given type, or nil.
func findCondition(conditions []collectionCondition, condType string) *collectionCondition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}

// waitForCollectionStatus polls until name's status satisfies want, or fails
// the test after timeout. Admission-time status writeback races the
// GraphQL read path under load, so a fixed sleep before the first (and
// only) query is not reliable — see waitForResolved in
// categorytaxonomy_reconciler_test.go for the same pattern.
func waitForCollectionStatus(t *testing.T, namespace, name string, timeout time.Duration, want func(*collectionQueryResult) bool) *collectionQueryResult {
	t.Helper()
	type observation struct {
		Collection *collectionQueryResult
		Errors     []json.RawMessage
	}
	return await.Until(t, fmt.Sprintf("collection %s/%s status", namespace, name), func() (observation, bool, error) {
		coll, errs := tryQueryCollection(t, namespace, name)
		if len(errs) != 0 {
			return observation{Errors: errs}, false, nil
		}
		return observation{Collection: coll}, coll != nil && coll.Status != nil && want(coll), nil
	}, await.AtMost(timeout)).Collection
}

// ── US1: Valid Collection Accepted ───────────────────────────────────────────

// T050: Push minimal valid collection (title only, no selector).
// Asserts: push succeeds, AdmissionAccepted condition is True, products connection is empty.
func TestCollection_ValidPushAccepted(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("coll-valid")
	h := newPushHelper(t)
	h.commitCollection(name+".md", minimalCollectionFixture(name, ns))
	out, err := h.push()
	if err != nil {
		t.Fatalf("expected push to succeed for valid collection, got error:\n%s", out)
	}

	coll := waitForCollectionStatus(t, ns, name, 10*time.Second, func(c *collectionQueryResult) bool {
		return findCondition(c.Status.Conditions, "AdmissionAccepted") != nil
	})
	if coll.Kind != "Collection" {
		t.Errorf("kind: got %q, want %q", coll.Kind, "Collection")
	}
	if coll.Spec.Title != name {
		t.Errorf("spec.title: got %q, want %q", coll.Spec.Title, name)
	}
	admitted := findCondition(coll.Status.Conditions, "AdmissionAccepted")
	if admitted.Status != "TRUE" {
		t.Errorf("AdmissionAccepted condition status: got %q, want %q", admitted.Status, "TRUE")
	}
	// No selector → products connection must be empty.
	if coll.Products != nil && len(coll.Products.Edges) != 0 {
		t.Errorf("expected 0 products for collection with no selector, got %d", len(coll.Products.Edges))
	}
}

// T051: Push collection with matchLabels selector; products with matching labels must appear.
func TestCollection_WithSelectorMatchesProducts(t *testing.T) {
	skipUntilCollectionMembershipReconciler(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()

	// Seed 3 products with brand=apple.
	h := newPushHelper(t)
	for i := 0; i < 3; i++ {
		pName := fmt.Sprintf("apple-prod-%d-%d", ts, i)
		h.commitProduct(pName+".md", productWithLabel(pName, ns, "gitstore.dev/brand", "apple"))
	}
	if out, err := h.push(); err != nil {
		t.Fatalf("seeding apple products failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// Push collection selecting brand=apple.
	collName := fmt.Sprintf("apple-laptops-%d", ts)
	h2 := newPushHelper(t)
	h2.commitCollection(collName+".md", collectionWithMatchLabels(collName, ns, map[string]string{"gitstore.dev/brand": "apple"}))
	if out, err := h2.push(); err != nil {
		t.Fatalf("expected push to succeed for collection with selector, got error:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	coll := queryCollection(t, ns, collName)
	if coll == nil {
		t.Fatalf("collection %q not found after push", collName)
	}
	if coll.Status == nil {
		t.Fatal("status is nil")
	}
	admitted := findCondition(coll.Status.Conditions, "AdmissionAccepted")
	if admitted == nil || admitted.Status != "TRUE" {
		t.Errorf("AdmissionAccepted condition: %+v", admitted)
	}
	// products connection is authoritative for live membership count.
	if coll.Products == nil || len(coll.Products.Edges) < 3 {
		t.Errorf("collection.products edges: got %d, want >= 3", len(coll.Products.Edges))
	}
}

// T052: Push collection with optional media reference to a non-existent file.
// Asserts: push accepted, status.resolved.media is empty.
func TestCollection_OptionalMediaAbsent(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("coll-media")
	fixture := fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  media:
  - fileRef:
      name: missing-hero
      kind: File
      optional: true
---

Collection with optional media.
`, name, ns, name)

	h := newPushHelper(t)
	h.commitCollection(name+".md", fixture)
	out, err := h.push()
	if err != nil {
		t.Fatalf("expected push to succeed with optional missing media, got error:\n%s", out)
	}
	coll := waitForCollectionStatus(t, ns, name, 10*time.Second, func(c *collectionQueryResult) bool {
		return findCondition(c.Status.Conditions, "AdmissionAccepted") != nil
	})
	if coll == nil {
		t.Fatalf("collection %q not found after push", name)
	}
	if coll.Status == nil {
		t.Fatal("status is nil, expected populated status after admission")
	}
	// Verify push succeeded; resolved.media is not yet in the schema.
	admitted := findCondition(coll.Status.Conditions, "AdmissionAccepted")
	if admitted == nil || admitted.Status != "TRUE" {
		t.Errorf("AdmissionAccepted condition: %+v", admitted)
	}
}

// ── US2: Invalid Collection Rejected ─────────────────────────────────────────

// T053: Push collection missing spec.title → rejected with title-related error.
func TestCollection_MissingTitle(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("coll-notitle")
	h := newPushHelper(t)
	h.commitCollection(name+".md", invalidCollectionMissingTitle(name, ns))
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for missing spec.title, but it succeeded")
	}
	if !strings.Contains(strings.ToLower(out), "title") {
		t.Errorf("expected rejection message to mention 'title', got:\n%s", out)
	}
}

// T054: Push document with an unknown kind → rejected with unrecognized kind error.
func TestCollection_WrongKind(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("coll-wrongkind")
	// "Widget" is not a recognized catalog resource type.
	fixture := fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Widget
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
---
`, name, ns, name)

	h := newPushHelper(t)
	h.commitCollection(name+".md", fixture)
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for unrecognized kind 'Widget', but it succeeded")
	}
	combined := strings.ToLower(out)
	if !strings.Contains(combined, "kind") && !strings.Contains(combined, "widget") && !strings.Contains(combined, "recognized") {
		t.Errorf("expected rejection to mention kind or 'Widget', got:\n%s", out)
	}
}

// T055: Push collection with targetRef.kind: CategoryTaxonomy → rejected.
func TestCollection_InvalidTargetRefKind(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("coll-badref")
	h := newPushHelper(t)
	h.commitCollection(name+".md", invalidCollectionBadTargetRef(name, ns, "CategoryTaxonomy"))
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for targetRef.kind != Product, but it succeeded")
	}
	if !strings.Contains(strings.ToLower(out), "targetref") && !strings.Contains(strings.ToLower(out), "target_ref") {
		t.Errorf("expected rejection message to mention targetRef, got:\n%s", out)
	}
}

// T056: Push collection with operator: Between (invalid) → rejected.
func TestCollection_InvalidOperatorInExpression(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("coll-badop")
	fixture := fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  selector:
    matchExpressions:
    - key: env
      operator: Between
      values:
      - a
      - z
---
`, name, ns, name)

	h := newPushHelper(t)
	h.commitCollection(name+".md", fixture)
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for invalid operator 'Between', but it succeeded")
	}
	if !strings.Contains(strings.ToLower(out), "operator") && !strings.Contains(strings.ToLower(out), "matchexpression") {
		t.Errorf("expected rejection message to mention operator or matchExpressions, got:\n%s", out)
	}
}

// T057: Push collection with operator: In and empty values → rejected.
func TestCollection_InOperatorEmptyValues(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	name := uniqueName("coll-emptyvals")
	fixture := fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  selector:
    matchExpressions:
    - key: env
      operator: In
      values: []
---
`, name, ns, name)

	h := newPushHelper(t)
	h.commitCollection(name+".md", fixture)
	out, err := h.push()
	if err == nil {
		t.Fatal("expected push to be rejected for operator In with empty values, but it succeeded")
	}
	if !strings.Contains(strings.ToLower(out), "value") {
		t.Errorf("expected rejection message to mention values requirement, got:\n%s", out)
	}
}

// ── US3: Selector Semantics and Determinism ───────────────────────────────────

// T058: Resolve the same collection twice → identical membership.
func TestCollection_DeterministicMembership(t *testing.T) {
	skipUntilCollectionMembershipReconciler(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()

	// Seed products with a unique label to isolate this test run.
	labelKey := "gitstore.dev/det-test"
	labelVal := fmt.Sprintf("run-%d", ts)
	var productNames []string
	h := newPushHelper(t)
	for i := 0; i < 4; i++ {
		pName := fmt.Sprintf("det-prod-%d-%d", ts, i)
		productNames = append(productNames, pName)
		h.commitProduct(pName+".md", productWithLabel(pName, ns, labelKey, labelVal))
	}
	if out, err := h.push(); err != nil {
		t.Fatalf("seeding products failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	collName := fmt.Sprintf("det-coll-%d", ts)
	h2 := newPushHelper(t)
	h2.commitCollection(collName+".md", collectionWithMatchLabels(collName, ns, map[string]string{labelKey: labelVal}))
	if out, err := h2.push(); err != nil {
		t.Fatalf("collection push failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// Resolve twice and compare.
	coll1 := queryCollection(t, ns, collName)
	coll2 := queryCollection(t, ns, collName)
	if coll1 == nil || coll2 == nil {
		t.Fatal("collection not found")
	}

	names1 := productNamesFromEdges(coll1)
	names2 := productNamesFromEdges(coll2)
	if len(names1) != len(names2) {
		t.Fatalf("non-deterministic: first query returned %d products, second returned %d", len(names1), len(names2))
	}
	for i := range names1 {
		if names1[i] != names2[i] {
			t.Errorf("non-deterministic ordering at index %d: %q vs %q", i, names1[i], names2[i])
		}
	}
	if len(names1) < 4 {
		t.Errorf("expected >= 4 products in collection, got %d", len(names1))
	}
}

// T059: Selector NotIn — only products not matching the excluded value are included.
func TestCollection_SelectorNotIn(t *testing.T) {
	skipUntilCollectionMembershipReconciler(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()

	labelKey := "gitstore.dev/brand"
	hProducts := newPushHelper(t)
	appleProduct := fmt.Sprintf("notin-apple-%d", ts)
	samsungProduct := fmt.Sprintf("notin-samsung-%d", ts)
	hProducts.commitProduct(appleProduct+".md", productWithLabel(appleProduct, ns, labelKey, "apple"))
	hProducts.commitProduct(samsungProduct+".md", productWithLabel(samsungProduct, ns, labelKey, "samsung"))
	if out, err := hProducts.push(); err != nil {
		t.Fatalf("seeding products failed:\n%s", out)
	}

	collName := fmt.Sprintf("notin-coll-%d", ts)
	hColl := newPushHelper(t)
	hColl.commitCollection(collName+".md", collectionWithMatchExpression(collName, ns, labelKey, "NotIn", []string{"apple"}))
	if out, err := hColl.push(); err != nil {
		t.Fatalf("collection push failed:\n%s", out)
	}

	// Admission-time membership computation races the GraphQL read path
	// under load (same pattern as TestCollection_SelectorDoesNotExist);
	// poll for the samsung product to appear rather than a fixed sleep
	// followed by a single query.
	coll := waitForCollectionStatus(t, ns, collName, 10*time.Second, func(c *collectionQueryResult) bool {
		for _, n := range productNamesFromEdges(c) {
			if n == samsungProduct {
				return true
			}
		}
		return false
	})
	names := productNamesFromEdges(coll)
	for _, n := range names {
		if n == appleProduct {
			t.Errorf("apple product should be excluded by NotIn selector, but was found in collection")
		}
	}
}

// T060: Selector Exists — products with the label key (any value) are included.
func TestCollection_SelectorExists(t *testing.T) {
	skipUntilCollectionMembershipReconciler(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()

	labelKey := fmt.Sprintf("gitstore.dev/exists-test-%d", ts)
	hProducts := newPushHelper(t)
	featuredProduct := fmt.Sprintf("exists-feat-%d", ts)
	plainProduct := fmt.Sprintf("exists-plain-%d", ts)
	hProducts.commitProduct(featuredProduct+".md", productWithLabel(featuredProduct, ns, labelKey, "true"))
	hProducts.commitProduct(plainProduct+".md", validProductFixture(plainProduct, ns))
	if out, err := hProducts.push(); err != nil {
		t.Fatalf("seeding products failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	collName := fmt.Sprintf("exists-coll-%d", ts)
	hColl := newPushHelper(t)
	hColl.commitCollection(collName+".md", collectionWithMatchExpression(collName, ns, labelKey, "Exists", nil))
	if out, err := hColl.push(); err != nil {
		t.Fatalf("collection push failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	coll := queryCollection(t, ns, collName)
	if coll == nil {
		t.Fatal("collection not found")
	}
	names := productNamesFromEdges(coll)
	found := false
	for _, n := range names {
		if n == featuredProduct {
			found = true
		}
		if n == plainProduct {
			t.Errorf("plain product (no matching label) should not be in Exists collection, but was found")
		}
	}
	if !found {
		t.Errorf("featured product should be included by Exists selector, but was not found")
	}
}

// T061: Selector DoesNotExist — only products without the label key are included.
func TestCollection_SelectorDoesNotExist(t *testing.T) {
	skipUntilCollectionMembershipReconciler(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()

	labelKey := fmt.Sprintf("gitstore.dev/dne-test-%d", ts)
	hProducts := newPushHelper(t)
	saleProduct := fmt.Sprintf("dne-sale-%d", ts)
	noSaleProduct := fmt.Sprintf("dne-nosale-%d", ts)
	hProducts.commitProduct(saleProduct+".md", productWithLabel(saleProduct, ns, labelKey, "true"))
	hProducts.commitProduct(noSaleProduct+".md", validProductFixture(noSaleProduct, ns))
	if out, err := hProducts.push(); err != nil {
		t.Fatalf("seeding products failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	collName := fmt.Sprintf("dne-coll-%d", ts)
	hColl := newPushHelper(t)
	hColl.commitCollection(collName+".md", collectionWithMatchExpression(collName, ns, labelKey, "DoesNotExist", nil))
	if out, err := hColl.push(); err != nil {
		t.Fatalf("collection push failed:\n%s", out)
	}

	coll := waitForCollectionStatus(t, ns, collName, 10*time.Second, func(c *collectionQueryResult) bool {
		for _, n := range productNamesFromEdges(c) {
			if n == noSaleProduct {
				return true
			}
		}
		return false
	})
	names := productNamesFromEdges(coll)
	for _, n := range names {
		if n == saleProduct {
			t.Errorf("sale product (has label) should be excluded by DoesNotExist selector, but was found")
		}
	}
}

// T062: Push a new matching product after collection exists → memberCount increases.
func TestCollection_NewProductAppearsAfterPush(t *testing.T) {
	skipUntilCollectionMembershipReconciler(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()

	labelKey := fmt.Sprintf("gitstore.dev/grow-test-%d", ts)
	labelVal := "included"

	// Seed 2 products initially.
	hProducts := newPushHelper(t)
	for i := 0; i < 2; i++ {
		pName := fmt.Sprintf("grow-prod-%d-%d", ts, i)
		hProducts.commitProduct(pName+".md", productWithLabel(pName, ns, labelKey, labelVal))
	}
	if out, err := hProducts.push(); err != nil {
		t.Fatalf("initial product seed failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// Push collection.
	collName := fmt.Sprintf("grow-coll-%d", ts)
	hColl := newPushHelper(t)
	hColl.commitCollection(collName+".md", collectionWithMatchLabels(collName, ns, map[string]string{labelKey: labelVal}))
	if out, err := hColl.push(); err != nil {
		t.Fatalf("collection push failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	coll1 := queryCollection(t, ns, collName)
	if coll1 == nil {
		t.Fatal("collection not found")
	}
	initialCount := 0
	if coll1.Status != nil && coll1.Status.Resolved != nil {
		initialCount = coll1.Status.Resolved.MemberCount
	}

	// Add a third matching product.
	newProductName := fmt.Sprintf("grow-prod-%d-new", ts)
	hNew := newPushHelper(t)
	hNew.commitProduct(newProductName+".md", productWithLabel(newProductName, ns, labelKey, labelVal))
	if out, err := hNew.push(); err != nil {
		t.Fatalf("new product push failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// Re-query the collection; live products count should increase.
	coll2 := queryCollection(t, ns, collName)
	if coll2 == nil {
		t.Fatal("collection not found after adding new product")
	}
	// The live products connection should reflect the new product.
	liveCount := 0
	if coll2.Products != nil {
		liveCount = len(coll2.Products.Edges)
	}
	if liveCount <= initialCount {
		t.Errorf("expected collection to include new product: initial products=%d, current products=%d",
			initialCount, liveCount)
	}
}

// skipUntilCollectionMembershipReconciler skips tests that read members through
// Collection.products. That field serves only the membership the controller
// publishes (spec 068, ADR 0017) and no longer scans selectors live, so these
// tests resume with the membership reconciler slice (F3b).
func skipUntilCollectionMembershipReconciler(t *testing.T) {
	t.Helper()
	t.Skip("Collection.products serves controller-published membership; the reconciler lands in spec 068 slice F3b")
}

// productNamesFromEdges extracts product metadata.name from collection.products edges.
func productNamesFromEdges(coll *collectionQueryResult) []string {
	if coll == nil || coll.Products == nil {
		return nil
	}
	var names []string
	for _, edge := range coll.Products.Edges {
		names = append(names, edge.Node.Metadata.Name)
	}
	return names
}
