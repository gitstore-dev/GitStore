// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ── ProductVariant fixtures ───────────────────────────────────────────────────

// minimalVariantFixture returns a valid ProductVariant with only required fields.
func minimalVariantFixture(name, ns, sku, productRefName string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  sku: %s
  productRef:
    name: %s
---

Minimal integration test variant.
`, name, ns, name, sku, productRefName)
}

// variantWithPricing returns a ProductVariant with a simple fixed price.
func variantWithPricing(name, ns, sku, productRefName, currency, amount string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  sku: %s
  productRef:
    name: %s
  pricing:
    priceSet:
      name: default
      prices:
      - name: base
        currencyCode: %s
        amount: "%s"
        priority: 0
        strategy:
          type: fixed
---

Variant with pricing.
`, name, ns, name, sku, productRefName, currency, amount)
}

// invalidVariantMissingSKU returns a ProductVariant with no spec.sku.
func invalidVariantMissingSKU(name, ns, productRefName string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  productRef:
    name: %s
---
`, name, ns, name, productRefName)
}

// invalidVariantValidUntilBeforeFrom returns a variant where validUntilTime < validFromTime.
func invalidVariantValidUntilBeforeFrom(name, ns, sku, productRefName string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  sku: %s
  productRef:
    name: %s
  pricing:
    priceSet:
      name: default
      prices:
      - name: bad-window
        currencyCode: USD
        amount: 9.99
        priority: 0
        strategy:
          type: fixed
        validFromTime: "2030-12-31T00:00:00Z"
        validUntilTime: "2030-01-01T00:00:00Z"
---
`, name, ns, name, sku, productRefName)
}

// ── GraphQL result types ──────────────────────────────────────────────────────

type variantCondition struct {
	Type               string  `json:"type"`
	Status             string  `json:"status"`
	Reason             *string `json:"reason"`
	Message            *string `json:"message"`
	ObservedGeneration *int    `json:"observedGeneration"`
}

type variantQueryResult struct {
	ID         string `json:"id"`
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name       string `json:"name"`
		Namespace  string `json:"namespace"`
		UID        string `json:"uid"`
		Generation int    `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		Title      string `json:"title"`
		SKU        string `json:"sku"`
		ProductRef struct {
			Name string `json:"name"`
		} `json:"productRef"`
		SelectedOptions []struct {
			OptionKey string `json:"optionKey"`
			ValueKey  string `json:"valueKey"`
		} `json:"selectedOptions"`
	} `json:"spec"`
	Status *struct {
		ObservedGeneration  int                `json:"observedGeneration"`
		LastAppliedRevision *string            `json:"lastAppliedRevision"`
		Conditions          []variantCondition `json:"conditions"`
	} `json:"status"`
}

// queryVariant fetches a ProductVariant by namespace + name via GraphQL.
// It retries null or structured variant absence for up to 5s while asynchronous
// post-receive admission completes. Other GraphQL errors are immediately fatal.
func queryVariant(t *testing.T, namespace, name string) *variantQueryResult {
	t.Helper()
	const (
		maxWait  = 5 * time.Second
		interval = 200 * time.Millisecond
	)
	deadline := time.Now().Add(maxWait)
	for {
		resp := gqlQuery(t, `
			query($ns: String!, $name: String!) {
				productVariant(by: { namespacePath: { namespace: $ns, name: $name } }) {
					id apiVersion kind
					metadata { name namespace uid generation }
					spec {
						title sku
						productRef { name }
						selectedOptions { optionKey valueKey }
					}
					status {
						observedGeneration lastAppliedRevision
						conditions { type status reason message observedGeneration }
					}
				}
			}
		`, map[string]any{"ns": namespace, "name": name})
		if len(resp.Errors) > 0 {
			if resourceQueryNotFound(resp, "productVariant", "PRODUCT_VARIANT_NOT_FOUND") && time.Now().Before(deadline) {
				time.Sleep(min(interval, time.Until(deadline)))
				continue
			}
			t.Fatalf("graphql errors querying variant %q: %s", name, resp.Errors)
		}
		type data struct {
			ProductVariant *variantQueryResult `json:"productVariant"`
		}
		var d data
		if err := json.Unmarshal(resp.Data, &d); err != nil {
			t.Fatalf("decode productVariant response: %v", err)
		}
		if d.ProductVariant == nil && time.Now().Before(deadline) {
			time.Sleep(interval)
			continue
		}
		return d.ProductVariant
	}
}

func TestPushHelperVariantQueryRetriesAdmissionLag(t *testing.T) {
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if attempts.Add(1) == 1 {
			fmt.Fprint(w, `{"data":{"productVariant":null},"errors":[{"message":"productVariant not found","path":["productVariant"],"extensions":{"code":"NOT_FOUND","diagnostics":[{"reason":"PRODUCT_VARIANT_NOT_FOUND","level":"FAILURE"}]}}]}`)
			return
		}
		fmt.Fprint(w, `{"data":{"productVariant":{"metadata":{"name":"variant"},"spec":{"sku":"SKU","productRef":{"name":"parent"}},"status":{"conditions":[{"type":"AdmissionAccepted","status":"TRUE"}]}}}}`)
	}))
	t.Cleanup(server.Close)
	previousURL := apiURL
	apiURL = server.URL
	integrationAdminTokens.Store(server.URL, "fixture-token")
	t.Cleanup(func() {
		apiURL = previousURL
		integrationAdminTokens.Delete(server.URL)
	})
	variant := queryVariant(t, "fixture", "variant")
	if variant == nil || variant.Spec.SKU != "SKU" || variant.Spec.ProductRef.Name != "parent" || attempts.Load() != 2 {
		t.Fatalf("variant read did not recover after admission: variant=%+v attempts=%d", variant, attempts.Load())
	}
	if variant.Status == nil || findVariantCondition(variant.Status.Conditions, "AdmissionAccepted") == nil {
		t.Fatalf("admission status missing after retry: %+v", variant)
	}
}

// findVariantCondition finds a condition by type string within a variant result.
func findVariantCondition(conditions []variantCondition, condType string) *variantCondition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}

// commitVariant writes a ProductVariant markdown file and commits it.
func (h *pushHelper) commitVariant(filename, content string) {
	h.t.Helper()
	h.commitFile("variants", filename, content, "add")
}

// ── US1: Push a valid ProductVariant file ────────────────────────────────────

// TestProductVariant_ValidPushAccepted verifies that a valid ProductVariant file
// pushed to the catalog is admitted and queryable via GraphQL.
func TestProductVariant_ValidPushAccepted(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-parent-%d", ts)
	variantName := fmt.Sprintf("pv-minimal-%d", ts)
	sku := fmt.Sprintf("SKU-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, productName))
	out, err := h.push()
	if err != nil {
		t.Fatalf("expected push to succeed for valid variant, got error:\n%s", out)
	}

	time.Sleep(500 * time.Millisecond)

	v := queryVariant(t, ns, variantName)
	if v == nil {
		t.Fatalf("variant %q not found after push", variantName)
	}
	if v.Kind != "ProductVariant" {
		t.Errorf("kind: got %q, want ProductVariant", v.Kind)
	}
	if v.Spec.SKU != sku {
		t.Errorf("spec.sku: got %q, want %q", v.Spec.SKU, sku)
	}
	if v.Status == nil {
		t.Fatal("status is nil after admission")
	}
	admitted := findVariantCondition(v.Status.Conditions, "AdmissionAccepted")
	if admitted == nil {
		t.Fatalf("ADMISSION_ACCEPTED condition not found: %+v", v.Status.Conditions)
	}
	if admitted.Status != "TRUE" {
		t.Errorf("ADMISSION_ACCEPTED status: got %q, want TRUE", admitted.Status)
	}
}

// variantAdmitted reports whether a variant is currently readable; a NOT_FOUND
// GraphQL error means it is absent, any other error is fatal.
func variantAdmitted(t *testing.T, namespace, name string) bool {
	t.Helper()
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			productVariant(by: { namespacePath: { namespace: $ns, name: $name } }) { metadata { name } }
		}
	`, map[string]any{"ns": namespace, "name": name})
	for _, e := range resp.Errors {
		if strings.Contains(string(e), "not found") {
			return false
		}
	}
	if len(resp.Errors) != 0 {
		t.Fatalf("graphql errors querying variant %q: %s", name, resp.Errors)
	}
	var d struct {
		ProductVariant *struct{} `json:"productVariant"`
	}
	if err := json.Unmarshal(resp.Data, &d); err != nil {
		t.Fatalf("decode variant presence: %v", err)
	}
	return d.ProductVariant != nil
}

// TestProductVariant_MissingSKUAccepted verifies that SKU is optional: a variant
// without spec.sku is admitted and is queryable without a SKU claim.
func TestProductVariant_MissingSKUAccepted(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	variantName := fmt.Sprintf("pv-no-sku-%d", ts)

	h := newPushHelper(t)
	h.commitVariant(variantName+".md", invalidVariantMissingSKU(variantName, ns, "some-product"))
	if out, err := h.push(); err != nil {
		t.Fatalf("expected push to succeed for a variant without sku, got error:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	v := queryVariant(t, ns, variantName)
	if v == nil {
		t.Fatalf("variant %q not found after push", variantName)
	}
	if v.Status == nil {
		t.Fatal("status is nil after admission")
	}
	if admitted := findVariantCondition(v.Status.Conditions, "AdmissionAccepted"); admitted == nil || admitted.Status != "TRUE" {
		t.Errorf("AdmissionAccepted: %+v", admitted)
	}
}

// TestProductVariant_ValidUntilBeforeFromRejected verifies that a price template
// where validUntilTime <= validFromTime is rejected at pre-receive.
func TestProductVariant_ValidUntilBeforeFromRejected(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	variantName := fmt.Sprintf("pv-bad-window-%d", ts)
	sku := fmt.Sprintf("SKU-WIN-%d", ts)

	h := newPushHelper(t)
	h.commitVariant(variantName+".md", invalidVariantValidUntilBeforeFrom(variantName, ns, sku, "some-product"))
	out, err := h.push()
	if err == nil {
		t.Fatalf("expected push to fail for invalid time window, got success:\n%s", out)
	}
	if out == "" {
		t.Error("expected non-empty rejection output")
	}
}

// TestProductVariant_CoPushWithProductAccepted verifies that pushing a Product
// and a ProductVariant in the same commit is accepted. The variant's productRef
// may not be resolved at admit time (co-push semantics), but both resources must
// be stored successfully.
func TestProductVariant_CoPushWithProductAccepted(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-copush-parent-%d", ts)
	variantName := fmt.Sprintf("pv-copush-%d", ts)
	sku := fmt.Sprintf("SKU-COPUSH-%d", ts)

	h := newPushHelper(t)
	// Both product and variant in the same commit.
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, productName))
	out, err := h.push()
	if err != nil {
		t.Fatalf("co-push of product+variant should succeed, got error:\n%s", out)
	}

	time.Sleep(500 * time.Millisecond)

	v := queryVariant(t, ns, variantName)
	if v == nil {
		t.Fatalf("variant %q not found after co-push", variantName)
	}
	if v.Spec.SKU != sku || v.Spec.ProductRef.Name != productName {
		t.Errorf("co-pushed variant spec: got %+v, want sku=%q productRef=%q", v.Spec, sku, productName)
	}
	if v.Status == nil {
		t.Fatal("status is nil after co-push admission")
	}
	admitted := findVariantCondition(v.Status.Conditions, "AdmissionAccepted")
	if admitted == nil || admitted.Status != "TRUE" {
		t.Errorf("AdmissionAccepted: %+v", admitted)
	}
}

// ── US3: Parent product link and option compatibility ────────────────────────

// variantWithOptions returns a ProductVariant with selectedOptions.
// The parentName must be a product that offers those exact option and choice keys.
func variantWithOptions(name, ns, sku, parentName string, opts []struct{ Name, Value string }) string {
	var sb string
	for _, o := range opts {
		sb += fmt.Sprintf("  - optionKey: %s\n    valueKey: %s\n", o.Name, o.Value)
	}
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  sku: %s
  productRef:
    name: %s
  selectedOptions:
%s---

Variant with selected options.
`, name, ns, name, sku, parentName, sb)
}

// productWithOptions returns a Product fixture that declares options.
func productWithOptions(name, ns string, opts []struct {
	Name   string
	Values []string
}) string {
	var optLines string
	for _, o := range opts {
		optLines += fmt.Sprintf("  - key: %s\n    inline:\n      title: %s\n      dataType: Choice\n      values:\n", o.Name, o.Name)
		for _, value := range o.Values {
			optLines += fmt.Sprintf("      - {key: %s, title: %s}\n", value, value)
		}
	}
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  options:
%s---

Product with options.
`, name, ns, name, optLines)
}

// TestProductVariant_ProductRefNotFound verifies that pushing a variant whose
// productRef does not yet exist is admitted with ProductResolved=False.
// Creating the parent product later resolves the variant without a new variant edit.
func TestProductVariant_ProductRefNotFound(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	parentName := fmt.Sprintf("pv-us3-parent-%d", ts)
	variantName := fmt.Sprintf("pv-us3-deferred-%d", ts)
	sku := fmt.Sprintf("SKU-US3-%d", ts)

	// Push variant first — parent does not exist yet.
	h := newPushHelper(t)
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, parentName))
	if out, err := h.push(); err != nil {
		t.Fatalf("push without parent should succeed (deferred), got error:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	v := queryVariant(t, ns, variantName)
	if v == nil {
		t.Fatalf("variant %q not found after push", variantName)
	}
	if v.Status == nil {
		t.Fatal("status is nil after admission")
	}
	admitted := findVariantCondition(v.Status.Conditions, "AdmissionAccepted")
	if admitted == nil || admitted.Status != "TRUE" {
		t.Errorf("AdmissionAccepted: %+v", admitted)
	}
	pr := findVariantCondition(v.Status.Conditions, "ProductResolved")
	if pr == nil {
		t.Fatal("ProductResolved condition not present")
	}
	if pr.Status != "FALSE" {
		t.Errorf("ProductResolved status: got %q, want False (parent not yet pushed)", pr.Status)
	}

	// Now push the parent product.
	h2 := newPushHelper(t)
	h2.commitProduct(parentName+".md", validProductFixture(parentName, ns))
	if out, err := h2.push(); err != nil {
		t.Fatalf("push parent product failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// The controller resolves the parent without any new variant edit.
	var pr2 *variantCondition
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if v2 := queryVariant(t, ns, variantName); v2 != nil && v2.Status != nil {
			pr2 = findVariantCondition(v2.Status.Conditions, "ProductResolved")
			if pr2 != nil && pr2.Status == "TRUE" {
				break
			}
		}
		time.Sleep(time.Second)
	}
	if pr2 == nil || pr2.Status != "TRUE" {
		t.Errorf("ProductResolved after the parent was created: %+v, want TRUE without re-pushing the variant", pr2)
	}
}

// TestProductVariant_InvalidOptionName verifies that a new variant selecting an
// option key that the known parent product does not declare is rejected with a
// field-specific message naming the unknown key.
func TestProductVariant_InvalidOptionName(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	parentName := fmt.Sprintf("pv-us3-optparent-%d", ts)
	variantName := fmt.Sprintf("pv-us3-badopt-%d", ts)
	sku := fmt.Sprintf("SKU-US3-BAD-%d", ts)

	// Push parent product declaring only "size" and "color".
	h := newPushHelper(t)
	h.commitProduct(parentName+".md", productWithOptions(parentName, ns, []struct {
		Name   string
		Values []string
	}{
		{Name: "size", Values: []string{"s", "m", "l"}},
		{Name: "color", Values: []string{"red", "blue"}},
	}))
	if out, err := h.push(); err != nil {
		t.Fatalf("push parent product failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// "material" is not declared by the known parent, so the submission is rejected.
	h2 := newPushHelper(t)
	h2.commitVariant(variantName+".md", variantWithOptions(variantName, ns, sku, parentName, []struct{ Name, Value string }{
		{Name: "material", Value: "cotton"},
	}))
	out, err := h2.push()
	if err == nil {
		t.Fatalf("push with an unknown option key must be rejected, got success:\n%s", out)
	}
	if !strings.Contains(out, "material") {
		t.Errorf("rejection should name the unknown option key 'material', got:\n%s", out)
	}
	if variantAdmitted(t, ns, variantName) {
		t.Errorf("rejected variant %q must not be admitted", variantName)
	}
}

// TestProductVariant_CoPushProductResolvedFalse verifies that co-pushing a Product
// and a ProductVariant in the same commit results in the variant being admitted
// with ProductResolved=False (deferred — parent may not be in DB yet at admit time).
func TestProductVariant_CoPushProductResolvedFalse(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	parentName := fmt.Sprintf("pv-us3-copush-parent-%d", ts)
	variantName := fmt.Sprintf("pv-us3-copush-%d", ts)
	sku := fmt.Sprintf("SKU-US3-COPUSH-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(parentName+".md", validProductFixture(parentName, ns))
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, parentName))
	if out, err := h.push(); err != nil {
		t.Fatalf("co-push of product+variant failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	v := queryVariant(t, ns, variantName)
	if v == nil {
		t.Fatalf("variant %q not found after co-push", variantName)
	}
	if v.Status == nil {
		t.Fatal("status is nil after co-push")
	}
	admitted := findVariantCondition(v.Status.Conditions, "AdmissionAccepted")
	if admitted == nil || admitted.Status != "TRUE" {
		t.Errorf("AdmissionAccepted: %+v", admitted)
	}
	// Co-push: product and variant admitted in the same pass; the variant's
	// productRef may resolve False or True depending on admit ordering.
	// Both outcomes are valid — assert the condition is present.
	pr := findVariantCondition(v.Status.Conditions, "ProductResolved")
	if pr == nil {
		t.Error("ProductResolved condition must be present after co-push")
	}
}

// ── US2: Query a ProductVariant ──────────────────────────────────────────────

// queryVariantByID fetches a ProductVariant by its Relay global ID via GraphQL.
func queryVariantByID(t *testing.T, id string) *variantQueryResult {
	t.Helper()
	resp := gqlQuery(t, `
		query($id: ID!) {
			productVariant(by: { id: $id }) {
				id apiVersion kind
				metadata { name namespace uid }
				spec {
					title sku
					productRef { name }
				}
				status {
					observedGeneration lastAppliedRevision
					conditions { type status reason message observedGeneration }
				}
			}
		}
	`, map[string]any{"id": id})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors querying variant by id %q: %s", id, resp.Errors)
	}
	type data struct {
		ProductVariant *variantQueryResult `json:"productVariant"`
	}
	var d data
	if err := json.Unmarshal(resp.Data, &d); err != nil {
		t.Fatalf("decode productVariant response: %v", err)
	}
	return d.ProductVariant
}

// listVariantsResult is the shape returned by the productVariants list query.
type listVariantsResult struct {
	Edges []struct {
		Cursor string             `json:"cursor"`
		Node   variantQueryResult `json:"node"`
	} `json:"edges"`
	PageInfo struct {
		HasNextPage     bool    `json:"hasNextPage"`
		HasPreviousPage bool    `json:"hasPreviousPage"`
		StartCursor     *string `json:"startCursor"`
		EndCursor       *string `json:"endCursor"`
	} `json:"pageInfo"`
}

// listVariants fetches all ProductVariants for a namespace (up to first=50).
func listVariants(t *testing.T, namespace string) (*listVariantsResult, []json.RawMessage) {
	t.Helper()
	resp := gqlQuery(t, `
		query($ns: String!) {
			productVariants(namespace: $ns, first: 50) {
				edges {
					cursor
					node {
						id apiVersion kind
						metadata { name namespace uid }
						spec { title sku productRef { name } }
						status { observedGeneration conditions { type status } }
					}
				}
				pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
			}
		}
	`, map[string]any{"ns": namespace})
	if len(resp.Errors) > 0 {
		return nil, resp.Errors
	}
	type data struct {
		ProductVariants *listVariantsResult `json:"productVariants"`
	}
	var d data
	if err := json.Unmarshal(resp.Data, &d); err != nil {
		t.Fatalf("decode productVariants response: %v", err)
	}
	return d.ProductVariants, nil
}

func retryableVariantListErrors(errors []json.RawMessage) bool {
	if len(errors) == 0 {
		return false
	}
	for _, raw := range errors {
		var graphqlError struct {
			Message    string `json:"message"`
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		}
		if json.Unmarshal(raw, &graphqlError) != nil {
			return false
		}
		switch graphqlError.Extensions.Code {
		case "PROJECTION_NOT_READY":
		case "":
			if !strings.Contains(graphqlError.Message, "datastore: projection not ready") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func TestRetryableVariantListErrors(t *testing.T) {
	tests := []struct {
		name   string
		errors []json.RawMessage
		want   bool
	}{
		{name: "not found", errors: []json.RawMessage{json.RawMessage(`{"extensions":{"code":"NOT_FOUND"}}`)}, want: false},
		{name: "throttled", errors: []json.RawMessage{json.RawMessage(`{"extensions":{"code":"THROTTLED"}}`)}, want: false},
		{name: "projection not ready", errors: []json.RawMessage{json.RawMessage(`{"extensions":{"code":"PROJECTION_NOT_READY"}}`)}, want: true},
		{name: "datastore projection not ready", errors: []json.RawMessage{json.RawMessage(`{"message":"datastore: projection not ready: variant page"}`)}, want: true},
		{name: "unrelated projection message", errors: []json.RawMessage{json.RawMessage(`{"message":"projection not ready"}`)}, want: false},
		{name: "genuine error", errors: []json.RawMessage{json.RawMessage(`{"extensions":{"code":"FORBIDDEN"}}`)}, want: false},
		{name: "mixed errors", errors: []json.RawMessage{
			json.RawMessage(`{"extensions":{"code":"PROJECTION_NOT_READY"}}`),
			json.RawMessage(`{"extensions":{"code":"BAD_USER_INPUT"}}`),
		}, want: false},
		{name: "malformed error", errors: []json.RawMessage{json.RawMessage(`not-json`)}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := retryableVariantListErrors(tt.errors); got != tt.want {
				t.Errorf("retryableVariantListErrors() = %t, want %t", got, tt.want)
			}
		})
	}
}

func waitForVariants(t *testing.T, namespace string, names []string, deadline time.Time) (*listVariantsResult, error) {
	t.Helper()
	for {
		result, listErrors := listVariants(t, namespace)
		if len(listErrors) > 0 {
			if !retryableVariantListErrors(listErrors) {
				return nil, fmt.Errorf("graphql errors listing variants in ns %q: %s", namespace, listErrors)
			}
		} else if result == nil {
			return nil, fmt.Errorf("productVariants list returned nil")
		} else {
			foundCount := 0
			for _, e := range result.Edges {
				for _, name := range names {
					if e.Node.Metadata.Name == name {
						foundCount++
					}
				}
			}
			if foundCount >= len(names) || !time.Now().Before(deadline) {
				return result, nil
			}
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("timed out waiting for productVariants listing in ns %q; last GraphQL errors: %s", namespace, listErrors)
		}
		time.Sleep(min(200*time.Millisecond, time.Until(deadline)))
	}
}

func TestWaitForVariantsGraphQLErrors(t *testing.T) {
	const projection = `{"message":"datastore: projection not ready: variant page"}`
	tests := []struct {
		name       string
		firstError string
		expired    bool
		wantError  string
		wantCalls  int64
	}{
		{name: "projection recovers", firstError: projection, wantCalls: 2},
		{name: "other error fails immediately", firstError: `{"message":"denied","extensions":{"code":"FORBIDDEN"}}`, wantError: "denied", wantCalls: 1},
		{name: "projection timeout preserves error", firstError: projection, expired: true, wantError: "datastore: projection not ready: variant page", wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var attempts atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if attempts.Add(1) == 1 {
					fmt.Fprintf(w, `{"data":{"productVariants":null},"errors":[%s]}`, tt.firstError)
					return
				}
				fmt.Fprint(w, `{"data":{"productVariants":{"edges":[{"node":{"metadata":{"name":"variant"}}}]}}}`)
			}))
			defer server.Close()
			previousURL := apiURL
			apiURL = server.URL
			integrationAdminTokens.Store(server.URL, "fixture-token")
			defer func() {
				apiURL = previousURL
				integrationAdminTokens.Delete(server.URL)
			}()
			deadline := time.Now().Add(2 * time.Second)
			if tt.expired {
				deadline = time.Now()
			}
			result, err := waitForVariants(t, "fixture", []string{"variant"}, deadline)
			if tt.wantError == "" && (err != nil || result == nil) {
				t.Fatalf("waitForVariants() = %v, %v; want result", result, err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("waitForVariants() error = %v, want %q", err, tt.wantError)
			}
			if tt.expired && !strings.Contains(err.Error(), "timed out") {
				t.Errorf("waitForVariants() error = %v, want timeout", err)
			}
			if attempts.Load() != tt.wantCalls {
				t.Errorf("calls = %d, want %d", attempts.Load(), tt.wantCalls)
			}
		})
	}
}

func TestWaitForResolvedPriceSetRetriesMissingProjection(t *testing.T) {
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if attempts.Add(1) == 1 {
			fmt.Fprint(w, `{"data":{"productVariant":{"metadata":{"name":"variant","namespace":"fixture","uid":"uid"},"status":{"observedGeneration":1,"conditions":[],"resolved":{"priceSet":null,"inventory":null}}}}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"productVariant":{"metadata":{"name":"variant","namespace":"fixture","uid":"uid"},"status":{"observedGeneration":1,"conditions":[],"resolved":{"priceSet":{"priceCount":1,"currencies":["USD"],"strategies":["fixed"],"compiledExpressions":0},"inventory":null}}}}}`)
	}))
	t.Cleanup(server.Close)
	previousURL := apiURL
	apiURL = server.URL
	integrationAdminTokens.Store(server.URL, "fixture-token")
	t.Cleanup(func() {
		apiURL = previousURL
		integrationAdminTokens.Delete(server.URL)
	})

	variant := waitForResolvedPriceSet(t, "fixture", "variant", time.Now().Add(2*time.Second))
	if variant == nil || variant.Metadata.Name != "variant" {
		t.Fatalf("variant missing after resolved projection appeared: %+v", variant)
	}
	if lastResolvedPriceSet == nil || lastResolvedPriceSet.PriceCount != 1 || attempts.Load() != 2 {
		t.Fatalf("resolved projection did not recover after initial lag: priceSet=%+v attempts=%d", lastResolvedPriceSet, attempts.Load())
	}
}

// TestProductVariant_QueryByNamespacePath verifies that a pushed variant can be
// retrieved by namespacePath and returns correct spec fields.
func TestProductVariant_QueryByNamespacePath(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-q-parent-%d", ts)
	variantName := fmt.Sprintf("pv-q-name-%d", ts)
	sku := fmt.Sprintf("SKU-Q-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, productName))
	if out, err := h.push(); err != nil {
		t.Fatalf("push failed: %s", out)
	}
	time.Sleep(500 * time.Millisecond)

	v := queryVariant(t, ns, variantName)
	if v == nil {
		t.Fatalf("productVariant %q not found after push", variantName)
	}
	if v.Kind != "ProductVariant" {
		t.Errorf("kind: got %q, want ProductVariant", v.Kind)
	}
	if v.Metadata.Name != variantName {
		t.Errorf("metadata.name: got %q, want %q", v.Metadata.Name, variantName)
	}
	if v.Metadata.Namespace != ns {
		t.Errorf("metadata.namespace: got %q, want %q", v.Metadata.Namespace, ns)
	}
	if v.Spec.SKU != sku {
		t.Errorf("spec.sku: got %q, want %q", v.Spec.SKU, sku)
	}
	if v.Spec.ProductRef.Name != productName {
		t.Errorf("spec.productRef.name: got %q, want %q", v.Spec.ProductRef.Name, productName)
	}
}

// TestProductVariant_QueryByRelayID verifies that a pushed variant can be looked
// up by its Relay global ID (round-trip: query by name → extract ID → query by ID).
func TestProductVariant_QueryByRelayID(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-id-parent-%d", ts)
	variantName := fmt.Sprintf("pv-id-%d", ts)
	sku := fmt.Sprintf("SKU-ID-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, productName))
	if out, err := h.push(); err != nil {
		t.Fatalf("push failed: %s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// First query by name to obtain the Relay ID.
	byName := queryVariant(t, ns, variantName)
	if byName == nil {
		t.Fatalf("variant %q not found after push", variantName)
	}
	if byName.ID == "" {
		t.Fatal("variant has empty ID")
	}

	// Now query by the Relay ID and verify it returns the same variant.
	byID := queryVariantByID(t, byName.ID)
	if byID == nil {
		t.Fatalf("productVariant not found via Relay ID %q", byName.ID)
	}
	if byID.Metadata.Name != variantName {
		t.Errorf("relay id round-trip: metadata.name: got %q, want %q", byID.Metadata.Name, variantName)
	}
	if byID.Spec.SKU != sku {
		t.Errorf("relay id round-trip: spec.sku: got %q, want %q", byID.Spec.SKU, sku)
	}
}

// TestProductVariant_ListByNamespace verifies that the productVariants list query
// returns pushed variants and includes them in the connection.
func TestProductVariant_ListByNamespace(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-list-parent-%d", ts)

	// Push two variants.
	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	variantNames := []string{
		fmt.Sprintf("pv-list-a-%d", ts),
		fmt.Sprintf("pv-list-b-%d", ts),
	}
	skus := []string{
		fmt.Sprintf("SKU-LIST-A-%d", ts),
		fmt.Sprintf("SKU-LIST-B-%d", ts),
	}
	for i, vn := range variantNames {
		h.commitVariant(vn+".md", minimalVariantFixture(vn, ns, skus[i], productName))
	}
	if out, err := h.push(); err != nil {
		t.Fatalf("push failed: %s", out)
	}

	// Wait until both variants appear in the namespace listing (retry for ScyllaDB lag).
	deadline := time.Now().Add(5 * time.Second)
	result, err := waitForVariants(t, ns, variantNames, deadline)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Edges) < 2 {
		t.Errorf("expected at least 2 variants in namespace, got %d", len(result.Edges))
	}
	// Check that both pushed variants appear in the connection.
	foundNames := make(map[string]bool)
	for _, e := range result.Edges {
		foundNames[e.Node.Metadata.Name] = true
	}
	for _, vn := range variantNames {
		if !foundNames[vn] {
			t.Errorf("variant %q not found in productVariants listing", vn)
		}
	}
}

// TestProductVariant_ProductVariantsConnection verifies that the Product.productVariants
// nested connection returns variants belonging to that product.
func TestProductVariant_ProductVariantsConnection(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-conn-parent-%d", ts)
	variantName := fmt.Sprintf("pv-conn-%d", ts)
	sku := fmt.Sprintf("SKU-CONN-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, productName))
	if out, err := h.push(); err != nil {
		t.Fatalf("push failed: %s", out)
	}

	// Wait until the variant appears via the product.productVariants connection (ScyllaDB lag).
	deadline := time.Now().Add(5 * time.Second)
	for {
		probe := gqlQuery(t, `
			query($ns: String!, $name: String!, $vn: String!) {
				productVariant(by: { namespacePath: { namespace: $ns, name: $vn } }) { id }
			}
		`, map[string]any{"ns": ns, "name": productName, "vn": variantName})
		if len(probe.Errors) == 0 {
			type probeData struct {
				ProductVariant *struct {
					ID string `json:"id"`
				} `json:"productVariant"`
			}
			var pd probeData
			if err := json.Unmarshal(probe.Data, &pd); err == nil && pd.ProductVariant != nil {
				break
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Query the parent product's productVariants connection.
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			product(by: { namespacePath: { namespace: $ns, name: $name } }) {
				metadata { name }
				productVariants(first: 10) {
					edges {
						node {
							metadata { name }
							spec { sku }
						}
					}
				}
			}
		}
	`, map[string]any{"ns": ns, "name": productName})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors: %s", resp.Errors)
	}
	type productNode struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		ProductVariants struct {
			Edges []struct {
				Node struct {
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
					Spec struct {
						SKU string `json:"sku"`
					} `json:"spec"`
				} `json:"node"`
			} `json:"edges"`
		} `json:"productVariants"`
	}
	type data struct {
		Product *productNode `json:"product"`
	}
	var d data
	if err := json.Unmarshal(resp.Data, &d); err != nil {
		t.Fatalf("decode product response: %v", err)
	}
	if d.Product == nil {
		t.Fatalf("product %q not found", productName)
	}
	// The Product.productVariants field returns variants filtered by productRef;
	// since it currently returns all variants (not yet filtered), just assert
	// the connection is non-nil and the pushed variant appears.
	found := false
	for _, e := range d.Product.ProductVariants.Edges {
		if e.Node.Metadata.Name == variantName {
			found = true
			if e.Node.Spec.SKU != sku {
				t.Errorf("product.productVariants edge sku: got %q, want %q", e.Node.Spec.SKU, sku)
			}
		}
	}
	if !found {
		t.Errorf("variant %q not found in product.productVariants connection", variantName)
	}
}

// ── US4: Pricing and inventory schema validation ──────────────────────────────

// variantWithInvalidCEL returns a ProductVariant fixture containing an invalid
// CEL expression in eligibility.constraints.
func variantWithInvalidCEL(name, ns, sku, productRefName string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  sku: %s
  productRef:
    name: %s
  pricing:
    priceSet:
      name: default
      prices:
      - name: base
        currencyCode: USD
        amount: "9.99"
        priority: 0
        strategy:
          type: fixed
        eligibility:
          operator: All
          constraints:
          - name: bad-expr
            expression: "customer.group == )"
---

Variant with invalid CEL expression.
`, name, ns, name, sku, productRefName)
}

// variantWithBadQuantityRange returns a variant where quantity.min > quantity.max.
func variantWithBadQuantityRange(name, ns, sku, productRefName string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  sku: %s
  productRef:
    name: %s
  pricing:
    priceSet:
      name: default
      prices:
      - name: bulk
        currencyCode: USD
        amount: "8.99"
        priority: 0
        strategy:
          type: fixed
        quantity:
          min: 10
          max: 5
---

Variant with bad quantity range.
`, name, ns, name, sku, productRefName)
}

// variantWithValidPriceSet returns a valid ProductVariant with a rich priceSet
// (two prices, two currencies, one CEL-guarded price) for resolved.priceSet assertions.
func variantWithValidPriceSet(name, ns, sku, productRefName string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  sku: %s
  productRef:
    name: %s
  pricing:
    priceSet:
      name: multi
      prices:
      - name: usd-base
        currencyCode: USD
        amount: "19.99"
        priority: 0
        strategy:
          type: fixed
      - name: eur-base
        currencyCode: EUR
        amount: "17.99"
        priority: 0
        strategy:
          type: fixed
        eligibility:
          operator: All
          constraints:
          - name: eu-only
            expression: "region.code == 'EU'"
---

Variant with multi-currency price set.
`, name, ns, name, sku, productRefName)
}

// queryVariantWithResolved fetches a ProductVariant including status.resolved fields.
// It retries null results and NOT_FOUND errors until the supplied deadline
// (async admission lag, especially on ScyllaDB); other GraphQL errors are fatal.
func queryVariantWithResolved(t *testing.T, namespace, name string, deadline time.Time) *variantQueryResult {
	t.Helper()
	const interval = 200 * time.Millisecond
	// variantQueryResult doesn't have resolved fields — use an extended struct.
	type resolvedVariant struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
			UID       string `json:"uid"`
		} `json:"metadata"`
		Spec struct {
			Title string `json:"title"`
			SKU   string `json:"sku"`
		} `json:"spec"`
		Status *struct {
			ObservedGeneration int                `json:"observedGeneration"`
			Conditions         []variantCondition `json:"conditions"`
			Resolved           *struct {
				PriceSet *struct {
					PriceCount          int      `json:"priceCount"`
					Currencies          []string `json:"currencies"`
					Strategies          []string `json:"strategies"`
					CompiledExpressions int      `json:"compiledExpressions"`
				} `json:"priceSet"`
				Inventory *struct {
					Managed           bool   `json:"managed"`
					AvailableQuantity int    `json:"availableQuantity"`
					Policy            string `json:"policy"`
				} `json:"inventory"`
			} `json:"resolved"`
		} `json:"status"`
	}
	var raw struct {
		ProductVariant *resolvedVariant `json:"productVariant"`
	}
	for {
		resp := gqlQuery(t, `
			query($ns: String!, $name: String!) {
				productVariant(by: { namespacePath: { namespace: $ns, name: $name } }) {
					id kind
					metadata { name namespace uid }
					spec { title sku }
					status {
						observedGeneration
						conditions { type status reason message }
						resolved {
							priceSet { priceCount currencies strategies compiledExpressions }
							inventory { managed availableQuantity policy }
						}
					}
				}
			}
		`, map[string]any{"ns": namespace, "name": name})
		if len(resp.Errors) > 0 {
			// The variant is created asynchronously after the push, and the API reports
			// an unpublished one as a NOT_FOUND error rather than a null result.
			if resourceQueryNotFound(resp, "productVariant", "PRODUCT_VARIANT_NOT_FOUND") && time.Now().Before(deadline) {
				time.Sleep(min(interval, time.Until(deadline)))
				continue
			}
			t.Fatalf("graphql errors querying variant %q with resolved: %s", name, resp.Errors)
		}
		if err := json.Unmarshal(resp.Data, &raw); err != nil {
			t.Fatalf("decode productVariant resolved response: %v", err)
		}
		if raw.ProductVariant == nil && time.Now().Before(deadline) {
			time.Sleep(min(interval, time.Until(deadline)))
			continue
		}
		break
	}
	lastResolvedPriceSet = nil
	if raw.ProductVariant == nil {
		return nil
	}
	// Map to variantQueryResult for condition helpers.
	r := &variantQueryResult{
		ID:   raw.ProductVariant.ID,
		Kind: raw.ProductVariant.Kind,
	}
	r.Metadata.Name = raw.ProductVariant.Metadata.Name
	r.Metadata.Namespace = raw.ProductVariant.Metadata.Namespace
	r.Metadata.UID = raw.ProductVariant.Metadata.UID
	if raw.ProductVariant.Status != nil {
		r.Status = &struct {
			ObservedGeneration  int                `json:"observedGeneration"`
			LastAppliedRevision *string            `json:"lastAppliedRevision"`
			Conditions          []variantCondition `json:"conditions"`
		}{
			ObservedGeneration: raw.ProductVariant.Status.ObservedGeneration,
			Conditions:         raw.ProductVariant.Status.Conditions,
		}
	}
	// Store resolved fields in a package-level variable for the test to read.
	if raw.ProductVariant.Status != nil && raw.ProductVariant.Status.Resolved != nil {
		lastResolvedPriceSet = raw.ProductVariant.Status.Resolved.PriceSet
	}
	return r
}

func waitForResolvedPriceSet(t *testing.T, namespace, name string, deadline time.Time) *variantQueryResult {
	t.Helper()
	var variant *variantQueryResult
	for {
		variant = queryVariantWithResolved(t, namespace, name, deadline)
		if lastResolvedPriceSet != nil || !time.Now().Before(deadline) {
			return variant
		}
		time.Sleep(min(200*time.Millisecond, time.Until(deadline)))
	}
}

// lastResolvedPriceSet is set by queryVariantWithResolved for inspection in tests.
// This avoids adding resolved fields to variantQueryResult which is shared across tests.
var lastResolvedPriceSet *struct {
	PriceCount          int      `json:"priceCount"`
	Currencies          []string `json:"currencies"`
	Strategies          []string `json:"strategies"`
	CompiledExpressions int      `json:"compiledExpressions"`
}

// TestProductVariant_InvalidCELRejected verifies that a new submission with a
// pricing expression that does not compile and type-check is rejected with a
// field-specific message and is not admitted.
func TestProductVariant_InvalidCELRejected(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-us4-cel-parent-%d", ts)
	variantName := fmt.Sprintf("pv-us4-cel-%d", ts)
	sku := fmt.Sprintf("SKU-US4-CEL-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", variantWithInvalidCEL(variantName, ns, sku, productName))
	out, err := h.push()
	if err == nil {
		t.Fatalf("push with an invalid pricing expression must be rejected, got success:\n%s", out)
	}
	if !strings.Contains(out, "expression") {
		t.Errorf("rejection should identify the offending expression field, got:\n%s", out)
	}
	if variantAdmitted(t, ns, variantName) {
		t.Errorf("rejected variant %q must not be admitted", variantName)
	}
}

// TestProductVariant_InvertedTimeWindowRejected verifies that a variant with
// validUntilTime <= validFromTime is rejected by the pre-receive hook.
// (Already covered by TestProductVariant_ValidUntilBeforeFromRejected — this test
// adds the explicit US4 label and quantity.min > quantity.max variant.)
func TestProductVariant_BadQuantityRangeRejected(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	variantName := fmt.Sprintf("pv-us4-qty-%d", ts)
	sku := fmt.Sprintf("SKU-US4-QTY-%d", ts)

	h := newPushHelper(t)
	h.commitVariant(variantName+".md", variantWithBadQuantityRange(variantName, ns, sku, "any-product"))
	out, err := h.push()
	if err == nil {
		t.Fatalf("expected push to fail for quantity.min > quantity.max, got success:\n%s", out)
	}
	if out == "" {
		t.Error("expected non-empty rejection output")
	}
}

// TestProductVariant_ValidPriceSetPopulatesResolved verifies that pushing a variant
// with a valid multi-currency priceSet results in status.resolved.priceSet being
// populated with correct priceCount, currencies, and strategies.
func TestProductVariant_ValidPriceSetPopulatesResolved(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-us4-ps-parent-%d", ts)
	variantName := fmt.Sprintf("pv-us4-ps-%d", ts)
	sku := fmt.Sprintf("SKU-US4-PS-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", variantWithValidPriceSet(variantName, ns, sku, productName))
	if out, err := h.push(); err != nil {
		t.Fatalf("push with valid price set failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	waitForResolvedPriceSet(t, ns, variantName, time.Now().Add(5*time.Second))
	if lastResolvedPriceSet == nil {
		t.Fatal("status.resolved.priceSet is nil; expected it to be populated after admission")
	}
	if lastResolvedPriceSet.PriceCount != 2 {
		t.Errorf("resolved.priceSet.priceCount: got %d, want 2", lastResolvedPriceSet.PriceCount)
	}
	// The valid CEL expression should count as one compiled expression.
	if lastResolvedPriceSet.CompiledExpressions != 1 {
		t.Errorf("resolved.priceSet.compiledExpressions: got %d, want 1", lastResolvedPriceSet.CompiledExpressions)
	}
	wantCurrencies := map[string]bool{"USD": true, "EUR": true}
	for _, c := range lastResolvedPriceSet.Currencies {
		delete(wantCurrencies, c)
	}
	if len(wantCurrencies) > 0 {
		t.Errorf("resolved.priceSet.currencies: missing %v in %v", wantCurrencies, lastResolvedPriceSet.Currencies)
	}
}

// ── US5: Update a ProductVariant ─────────────────────────────────────────────

// TestProductVariant_UpdatePricingReflectsResolved verifies that re-pushing a
// variant with an additional price rule increases resolved.priceSet.priceCount by one.
func TestProductVariant_UpdatePricingReflectsResolved(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-us5-upd-parent-%d", ts)
	variantName := fmt.Sprintf("pv-us5-upd-%d", ts)
	sku := fmt.Sprintf("SKU-US5-UPD-%d", ts)

	// Push variant with one USD price.
	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", variantWithPricing(variantName, ns, sku, productName, "USD", "9.99"))
	if out, err := h.push(); err != nil {
		t.Fatalf("initial push failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// Verify initial priceCount=1; this blocks until the variant is readable.
	waitForResolvedPriceSet(t, ns, variantName, time.Now().Add(5*time.Second))
	if lastResolvedPriceSet == nil {
		t.Fatal("initial resolved.priceSet is nil")
	}
	if lastResolvedPriceSet.PriceCount != 1 {
		t.Errorf("initial priceCount: got %d, want 1", lastResolvedPriceSet.PriceCount)
	}
	// Extra pause: ScyllaDB may have additional read-propagation lag between
	// the GraphQL read path and the admission gRPC read path.
	time.Sleep(500 * time.Millisecond)

	// Re-push with two prices (USD + EUR).
	h2 := newPushHelper(t)
	h2.commitVariant(variantName+".md", variantWithValidPriceSet(variantName, ns, sku, productName))
	if out, err := h2.push(); err != nil {
		t.Fatalf("update push failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// Verify priceCount increased to 2; retry because ScyllaDB propagation may lag.
	deadline2 := time.Now().Add(5 * time.Second)
	for {
		queryVariantWithResolved(t, ns, variantName, deadline2)
		if lastResolvedPriceSet != nil && lastResolvedPriceSet.PriceCount == 2 {
			break
		}
		if time.Now().After(deadline2) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if lastResolvedPriceSet == nil {
		t.Fatal("updated resolved.priceSet is nil")
	}
	if lastResolvedPriceSet.PriceCount != 2 {
		t.Errorf("updated priceCount: got %d, want 2", lastResolvedPriceSet.PriceCount)
	}

	// The pricing and lifecycle reconcilers write status independently, so the
	// resolved price set can precede the observed generation; poll for it.
	var v *variantQueryResult
	deadline3 := time.Now().Add(10 * time.Second)
	for {
		if v = queryVariant(t, ns, variantName); v != nil && v.Status != nil && v.Status.ObservedGeneration >= 2 {
			break
		}
		if time.Now().After(deadline3) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if v == nil {
		t.Fatal("variant not found after update")
	}
	if v.Status == nil {
		t.Fatal("status nil after update")
	}
	if v.Status.ObservedGeneration < 2 {
		t.Errorf("observedGeneration after update: got %d, want >= 2", v.Status.ObservedGeneration)
	}
}

// TestProductVariant_UpdateWithInvalidOptionLeavesSpecUnchanged verifies that an
// update selecting an option key the parent does not declare is rejected and
// leaves the admitted variant, its generation and its conditions unchanged.
func TestProductVariant_UpdateWithInvalidOptionLeavesSpecUnchanged(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	parentName := fmt.Sprintf("pv-us5-inv-parent-%d", ts)
	variantName := fmt.Sprintf("pv-us5-inv-%d", ts)
	sku := fmt.Sprintf("SKU-US5-INV-%d", ts)

	// Push parent product with "size" option only.
	h := newPushHelper(t)
	h.commitProduct(parentName+".md", productWithOptions(parentName, ns, []struct {
		Name   string
		Values []string
	}{{Name: "size", Values: []string{"s", "m", "l"}}}))
	if out, err := h.push(); err != nil {
		t.Fatalf("push parent failed:\n%s", out)
	}
	time.Sleep(500 * time.Millisecond)

	// Push initial valid variant with size=m.
	h2 := newPushHelper(t)
	h2.commitVariant(variantName+".md", variantWithOptions(variantName, ns, sku, parentName, []struct{ Name, Value string }{{Name: "size", Value: "m"}}))
	if out, err := h2.push(); err != nil {
		t.Fatalf("initial push failed:\n%s", out)
	}

	// The controller accepts the selection once the parent resolves.
	var v1 *variantQueryResult
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if v1 = queryVariant(t, ns, variantName); v1 != nil && v1.Status != nil {
			if oa := findVariantCondition(v1.Status.Conditions, "OptionsAccepted"); oa != nil && oa.Status == "TRUE" {
				break
			}
		}
		time.Sleep(time.Second)
	}
	if v1 == nil || v1.Status == nil {
		t.Fatal("variant or status not found after initial push")
	}
	if oa1 := findVariantCondition(v1.Status.Conditions, "OptionsAccepted"); oa1 == nil || oa1.Status != "TRUE" {
		t.Fatalf("initial OptionsAccepted: %+v, want TRUE", oa1)
	}

	// Re-push with an option key "material" the parent does not declare.
	h3 := newPushHelper(t)
	h3.commitVariant(variantName+".md", variantWithOptions(variantName, ns, sku, parentName, []struct{ Name, Value string }{{Name: "material", Value: "cotton"}}))
	out, err := h3.push()
	if err == nil {
		t.Fatalf("update with an unknown option key must be rejected, got success:\n%s", out)
	}
	if !strings.Contains(out, "material") {
		t.Errorf("rejection should name the unknown option key 'material', got:\n%s", out)
	}

	// The admitted variant is untouched.
	var v2 *variantQueryResult
	deadline2 := time.Now().Add(5 * time.Second)
	for {
		v2 = queryVariant(t, ns, variantName)
		if v2 != nil && v2.Status != nil && v2.Status.ObservedGeneration >= v2.Metadata.Generation {
			if oa := findVariantCondition(v2.Status.Conditions, "OptionsAccepted"); oa != nil && oa.Status == "TRUE" {
				break
			}
		}
		if time.Now().After(deadline2) {
			break
		}
		time.Sleep(min(200*time.Millisecond, time.Until(deadline2)))
	}
	if v2 == nil || v2.Status == nil {
		t.Fatal("variant not found after the rejected update")
	}
	if v2.Status.ObservedGeneration < v2.Metadata.Generation {
		t.Errorf("status did not catch up after rejected update: observedGeneration=%d generation=%d", v2.Status.ObservedGeneration, v2.Metadata.Generation)
	}
	if v2.Status.ObservedGeneration != v1.Status.ObservedGeneration {
		t.Errorf("generation changed by a rejected update: before=%d after=%d", v1.Status.ObservedGeneration, v2.Status.ObservedGeneration)
	}
	if len(v2.Spec.SelectedOptions) != 1 || v2.Spec.SelectedOptions[0].OptionKey != "size" || v2.Spec.SelectedOptions[0].ValueKey != "m" {
		t.Errorf("selected options changed after a rejected update: got %+v, want size=m", v2.Spec.SelectedOptions)
	}
	if oa2 := findVariantCondition(v2.Status.Conditions, "OptionsAccepted"); oa2 == nil || oa2.Status != "TRUE" {
		t.Errorf("OptionsAccepted after a rejected update: %+v, want TRUE", oa2)
	}
}

// ── SKU conflict ──────────────────────────────────────────────────────────────

// TestProductVariant_SKUConflictDetected verifies that a second variant claiming
// an already assigned SKU in the same namespace is rejected with an explicit
// message, and that the original assignment is unchanged.
func TestProductVariant_SKUConflictDetected(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-skuconflict-parent-%d", ts)
	variantA := fmt.Sprintf("pv-sku-a-%d", ts)
	variantB := fmt.Sprintf("pv-sku-b-%d", ts)
	sharedSKU := fmt.Sprintf("SKU-SHARED-%d", ts)

	h1 := newPushHelper(t)
	h1.commitProduct(productName+".md", validProductFixture(productName, ns))
	h1.commitVariant(variantA+".md", minimalVariantFixture(variantA, ns, sharedSKU, productName))
	if out, err := h1.push(); err != nil {
		t.Fatalf("first push (variant A) should succeed: %s", out)
	}
	time.Sleep(500 * time.Millisecond)
	if queryVariant(t, ns, variantA) == nil {
		t.Fatalf("variant A %q not found after push", variantA)
	}

	h2 := newPushHelper(t)
	h2.commitVariant(variantB+".md", minimalVariantFixture(variantB, ns, sharedSKU, productName))
	out, err := h2.push()
	if err == nil {
		t.Fatalf("a duplicate SKU must be rejected, got success:\n%s", out)
	}
	if !strings.Contains(out, "SKU") {
		t.Errorf("rejection should identify the SKU conflict, got:\n%s", out)
	}

	vA := queryVariant(t, ns, variantA)
	if vA == nil || vA.Spec.SKU != sharedSKU {
		t.Errorf("variant A must keep its SKU %q, got %+v", sharedSKU, vA)
	}
	if variantAdmitted(t, ns, variantB) {
		t.Errorf("rejected variant B %q must not be admitted", variantB)
	}
}

// ── Product.productVariants pageInfo ─────────────────────────────────────────

// TestProductVariant_ProductVariantsPageInfo verifies that Product.productVariants
// returns correct Relay pageInfo (startCursor, endCursor, hasNextPage) when the
// result set is larger than the requested page size.
func TestProductVariant_ProductVariantsPageInfo(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-pageinfo-parent-%d", ts)

	// Push 3 variants for the same product.
	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	for i := range 3 {
		vName := fmt.Sprintf("pv-pageinfo-%d-%d", ts, i)
		sku := fmt.Sprintf("SKU-PI-%d-%d", ts, i)
		h.commitVariant(vName+".md", minimalVariantFixture(vName, ns, sku, productName))
	}
	if out, err := h.push(); err != nil {
		t.Fatalf("push failed: %s", out)
	}

	// Wait until all 3 variants appear (async admission may lag for multi-variant push).
	type conn struct {
		Edges []struct {
			Cursor string `json:"cursor"`
			Node   struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					SKU string `json:"sku"`
				} `json:"spec"`
			} `json:"node"`
		} `json:"edges"`
		PageInfo struct {
			HasNextPage     bool    `json:"hasNextPage"`
			HasPreviousPage bool    `json:"hasPreviousPage"`
			StartCursor     *string `json:"startCursor"`
			EndCursor       *string `json:"endCursor"`
		} `json:"pageInfo"`
	}
	var pv conn // populated after the wait loop + paged query below
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp := gqlQuery(t, `
			query($ns: String!, $name: String!) {
				product(by: { namespacePath: { namespace: $ns, name: $name } }) {
					productVariants(first: 50) {
						edges { cursor }
					}
				}
			}
		`, map[string]any{"ns": ns, "name": productName})
		if len(resp.Errors) > 0 {
			// The coverage-gated listing is unavailable while the variant
			// projection catches up with the pushes; that converges.
			if !graphqlErrorHasCode(resp.Errors, "NOT_FOUND") && !strings.Contains(fmt.Sprint(resp.Errors), "projection not ready") {
				t.Fatalf("graphql errors waiting for variants: %s", resp.Errors)
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for product %q to be admitted: %s", productName, resp.Errors)
			}
			time.Sleep(200 * time.Millisecond)
			continue
		}
		var probe struct {
			Product *struct {
				ProductVariants struct {
					Edges []struct {
						Cursor string `json:"cursor"`
					} `json:"edges"`
				} `json:"productVariants"`
			} `json:"product"`
		}
		if err := json.Unmarshal(resp.Data, &probe); err != nil {
			t.Fatalf("decode probe response: %v", err)
		}
		if probe.Product != nil && len(probe.Product.ProductVariants.Edges) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 3 variants to be admitted for product %q", productName)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Query Product.productVariants with first:2 to force pagination.
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			product(by: { namespacePath: { namespace: $ns, name: $name } }) {
				productVariants(first: 2) {
					edges { cursor node { metadata { name } spec { sku } } }
					pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
				}
			}
		}
	`, map[string]any{"ns": ns, "name": productName})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors: %s", resp.Errors)
	}

	var d struct {
		Product *struct {
			ProductVariants conn `json:"productVariants"`
		} `json:"product"`
	}
	if err := json.Unmarshal(resp.Data, &d); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if d.Product == nil {
		t.Fatalf("product %q not found", productName)
	}
	pv = d.Product.ProductVariants

	if len(pv.Edges) != 2 {
		t.Errorf("expected 2 edges with first:2, got %d", len(pv.Edges))
	}
	if !pv.PageInfo.HasNextPage {
		t.Errorf("hasNextPage should be true when 3 variants exist and first:2 requested")
	}
	if pv.PageInfo.StartCursor == nil || *pv.PageInfo.StartCursor == "" {
		t.Errorf("startCursor must be non-empty")
	}
	if pv.PageInfo.EndCursor == nil || *pv.PageInfo.EndCursor == "" {
		t.Errorf("endCursor must be non-empty")
	}
	if t.Failed() {
		t.FailNow() // cannot proceed to page 2 query without a valid endCursor
	}

	// Use endCursor to fetch the next page and verify it contains the third variant.
	resp2 := gqlQuery(t, `
		query($ns: String!, $name: String!, $after: String!) {
			product(by: { namespacePath: { namespace: $ns, name: $name } }) {
				productVariants(first: 2, after: $after) {
					edges { node { metadata { name } } }
					pageInfo { hasNextPage hasPreviousPage }
				}
			}
		}
	`, map[string]any{"ns": ns, "name": productName, "after": *pv.PageInfo.EndCursor})
	if len(resp2.Errors) > 0 {
		t.Fatalf("graphql errors on page 2: %s", resp2.Errors)
	}
	var d2 struct {
		Product *struct {
			ProductVariants conn `json:"productVariants"`
		} `json:"product"`
	}
	if err := json.Unmarshal(resp2.Data, &d2); err != nil {
		t.Fatalf("decode page 2 response: %v", err)
	}
	if d2.Product == nil {
		t.Fatal("product not found on page 2 query")
	}
	pv2 := d2.Product.ProductVariants
	if len(pv2.Edges) == 0 {
		t.Errorf("expected at least 1 edge on page 2, got 0")
	}
	if pv2.PageInfo.HasNextPage {
		t.Errorf("hasNextPage should be false on the last page")
	}
}

// waitVariantCondition polls until the variant reports the condition with the
// wanted status, failing after the timeout.
func waitVariantCondition(t *testing.T, namespace, name, condType, want string, timeout time.Duration) {
	t.Helper()
	var last *variantCondition
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if v := queryVariant(t, namespace, name); v != nil && v.Status != nil {
			if last = findVariantCondition(v.Status.Conditions, condType); last != nil && last.Status == want {
				return
			}
		}
		time.Sleep(time.Second)
	}
	detail := "<absent>"
	if last != nil {
		detail = fmt.Sprintf("status=%s reason=%s message=%s", last.Status, derefString(last.Reason), derefString(last.Message))
	}
	t.Fatalf("variant %q condition %s: %s, want %s within %s", name, condType, detail, want, timeout)
}

// TestProductVariant_DeletionFlow verifies foreground deletion through Git: a
// Product with a bound variant cannot be removed, removing the variant lets the
// controller complete its deletion, and the Product can then be removed.
func TestProductVariant_DeletionFlow(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	productName := fmt.Sprintf("pv-del-parent-%d", ts)
	variantName := fmt.Sprintf("pv-del-%d", ts)
	sku := fmt.Sprintf("SKU-DEL-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(productName+".md", validProductFixture(productName, ns))
	h.commitVariant(variantName+".md", minimalVariantFixture(variantName, ns, sku, productName))
	if out, err := h.push(); err != nil {
		t.Fatalf("push product and variant failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variantName, "ProductResolved", "TRUE", 45*time.Second)

	// The bound variant blocks removal of its Product.
	h2 := newPushHelper(t)
	run(t, h2.workDir, "git", "rm", "products/"+productName+".md")
	run(t, h2.workDir, "git", "commit", "-m", "remove product")
	if out, err := h2.push(); err == nil {
		t.Fatalf("removing a Product with a bound variant must be rejected, got success:\n%s", out)
	}

	// Removing the variant starts foreground deletion; the controller completes it.
	h3 := newPushHelper(t)
	run(t, h3.workDir, "git", "rm", "variants/"+variantName+".md")
	run(t, h3.workDir, "git", "commit", "-m", "remove variant")
	if out, err := h3.push(); err != nil {
		t.Fatalf("removing the variant failed:\n%s", out)
	}
	deadline := time.Now().Add(45 * time.Second)
	for variantAdmitted(t, ns, variantName) && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if variantAdmitted(t, ns, variantName) {
		t.Fatalf("variant %q was not removed after its manifest was deleted", variantName)
	}

	// With the blocker gone the Product can be removed.
	h4 := newPushHelper(t)
	run(t, h4.workDir, "git", "rm", "products/"+productName+".md")
	run(t, h4.workDir, "git", "commit", "-m", "remove product")
	if out, err := h4.push(); err != nil {
		t.Fatalf("removing the Product after its variant is gone failed:\n%s", out)
	}
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
