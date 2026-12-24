// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These live tests run unchanged against the memdb and the Scylla-backed
// stack; the datastore backend is selected by the Compose overlay, not here.

// requireEquivStack skips when no API is listening, so a plain go test run
// without the Compose stack cannot fail on these live tests.
func requireEquivStack(t *testing.T) {
	t.Helper()
	parsed, err := url.Parse(apiURL)
	if err != nil || parsed.Host == "" {
		t.Skipf("API_URL %q is not usable; start the stack to run this live test", apiURL)
	}
	host := parsed.Host
	if parsed.Port() == "" {
		port := "80"
		if parsed.Scheme == "https" {
			port = "443"
		}
		host = net.JoinHostPort(parsed.Hostname(), port)
	}
	conn, err := net.DialTimeout("tcp", host, time.Second)
	if err != nil {
		t.Skipf("API at %s is unreachable; start the stack to run this live test", host)
	}
	_ = conn.Close()
}

// equivPricing describes the static pricing of one equivalence fixture.
type equivPricing struct {
	Amount     string
	Expression string // empty authors no eligibility
	Name       string // price name; empty means "base"
}

func (p equivPricing) name() string {
	if p.Name == "" {
		return "base"
	}
	return p.Name
}

// equivVariantManifest renders the Git form of the candidate.
func equivVariantManifest(name, ns, product, sku string, selections [][2]string, prices ...equivPricing) string {
	var spec strings.Builder
	fmt.Fprintf(&spec, "  title: %s\n", name)
	if sku != "" {
		fmt.Fprintf(&spec, "  sku: %s\n", sku)
	}
	fmt.Fprintf(&spec, "  productRef:\n    name: %s\n", product)
	if len(selections) != 0 {
		spec.WriteString("  selectedOptions:\n")
		for _, selection := range selections {
			fmt.Fprintf(&spec, "  - {optionKey: %s, valueKey: %s}\n", selection[0], selection[1])
		}
	}
	if len(prices) != 0 {
		spec.WriteString("  pricing:\n    priceSet:\n      name: retail\n      prices:\n")
		for _, price := range prices {
			fmt.Fprintf(&spec, "      - name: %s\n        currencyCode: USD\n        amount: %q\n        strategy:\n          type: Fixed\n", price.name(), price.Amount)
			if price.Expression != "" {
				fmt.Fprintf(&spec, "        eligibility:\n          operator: All\n          constraints:\n          - expression: %q\n", price.Expression)
			}
		}
	}
	return fmt.Sprintf("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: ProductVariant\nmetadata:\n  name: %s\n  namespace: %s\nspec:\n%s---\nEquivalence body.\n",
		name, ns, spec.String())
}

// equivAdminSpec renders the Admin form of the same candidate.
func equivAdminSpec(name, product, sku string, selections [][2]string, prices ...equivPricing) map[string]any {
	spec := map[string]any{"title": name, "productRef": map[string]any{"name": product}}
	if sku != "" {
		spec["sku"] = sku
	}
	if len(selections) != 0 {
		list := make([]map[string]any, 0, len(selections))
		for _, selection := range selections {
			list = append(list, map[string]any{"optionKey": selection[0], "valueKey": selection[1]})
		}
		spec["selectedOptions"] = list
	}
	if len(prices) != 0 {
		list := make([]map[string]any, 0, len(prices))
		for _, price := range prices {
			entry := map[string]any{
				"name": price.name(), "currencyCode": "USD", "amount": price.Amount,
				"strategy": map[string]any{"type": "Fixed"},
			}
			if price.Expression != "" {
				entry["eligibility"] = map[string]any{"operator": "ALL", "constraints": []map[string]any{{"expression": price.Expression}}}
			}
			list = append(list, entry)
		}
		spec["pricing"] = map[string]any{"priceSet": map[string]any{"name": "retail", "prices": list}}
	}
	return spec
}

// equivSummary is the path-independent part of an admitted variant.
type equivSummary struct {
	UID             string
	ResourceVersion string
	Generation      int
	HasSKU          bool
	Selections      string
	PriceCount      int
	Currencies      string
	Compiled        int
	Conditions      string
}

// Condition returns the status of one condition from the rendered set.
func (s *equivSummary) Condition(condType string) string {
	for _, entry := range strings.Split(s.Conditions, ",") {
		if name, status, ok := strings.Cut(entry, "="); ok && name == condType {
			return status
		}
	}
	return ""
}

func readEquivSummary(t *testing.T, ns, name string) *equivSummary {
	t.Helper()
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			productVariant(by: { namespacePath: { namespace: $ns, name: $name } }) {
				metadata { uid resourceVersion generation }
				spec { sku selectedOptions { optionKey valueKey } }
				status {
					conditions { type status }
					resolved { priceSet { priceCount currencies compiledExpressions } }
				}
			}
		}
	`, map[string]any{"ns": ns, "name": name})
	for _, e := range resp.Errors {
		if strings.Contains(string(e), "not found") {
			return nil
		}
	}
	if len(resp.Errors) != 0 {
		t.Fatalf("graphql errors reading %q: %s", name, resp.Errors)
	}
	var data struct {
		ProductVariant *struct {
			Metadata struct {
				UID             string `json:"uid"`
				ResourceVersion string `json:"resourceVersion"`
				Generation      int    `json:"generation"`
			} `json:"metadata"`
			Spec struct {
				SKU             *string `json:"sku"`
				SelectedOptions []struct {
					OptionKey string `json:"optionKey"`
					ValueKey  string `json:"valueKey"`
				} `json:"selectedOptions"`
			} `json:"spec"`
			Status *struct {
				Conditions []variantCondition `json:"conditions"`
				Resolved   *struct {
					PriceSet *struct {
						PriceCount          int      `json:"priceCount"`
						Currencies          []string `json:"currencies"`
						CompiledExpressions int      `json:"compiledExpressions"`
					} `json:"priceSet"`
				} `json:"resolved"`
			} `json:"status"`
		} `json:"productVariant"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("decode %q: %v", name, err)
	}
	pv := data.ProductVariant
	if pv == nil {
		return nil
	}
	summary := &equivSummary{UID: pv.Metadata.UID, ResourceVersion: pv.Metadata.ResourceVersion,
		Generation: pv.Metadata.Generation, HasSKU: pv.Spec.SKU != nil}
	var selections []string
	for _, selection := range pv.Spec.SelectedOptions {
		selections = append(selections, selection.OptionKey+"="+selection.ValueKey)
	}
	summary.Selections = strings.Join(selections, ",")
	if pv.Status != nil {
		var conditions []string
		for _, condition := range pv.Status.Conditions {
			conditions = append(conditions, condition.Type+"="+condition.Status)
		}
		summary.Conditions = strings.Join(conditions, ",")
		if pv.Status.Resolved != nil && pv.Status.Resolved.PriceSet != nil {
			set := pv.Status.Resolved.PriceSet
			summary.PriceCount, summary.Compiled = set.PriceCount, set.CompiledExpressions
			summary.Currencies = strings.Join(set.Currencies, ",")
		}
	}
	return summary
}

func adminMutationErrors(t *testing.T, mutation string, input map[string]any) (data json.RawMessage, errs []json.RawMessage) {
	t.Helper()
	resp := gqlQuery(t, mutation, map[string]any{"input": input})
	return resp.Data, resp.Errors
}

const createVariantMutation = `mutation($input: CreateProductVariantInput!) { createProductVariant(input: $input) { productVariant { metadata { uid } } } }`
const updateVariantMutation = `mutation($input: UpdateProductVariantInput!) { updateProductVariant(input: $input) { productVariant { metadata { uid } } } }`

// The same candidate authored through Git and through the Admin mutation
// yields the same keyed selections, SKU presence, static pricing evidence and
// condition set, with a distinct incarnation for each path.
func TestProductVariant_GitAdminAuthoringEquivalence(t *testing.T) {
	requireEquivStack(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	options := []scenarioOption{{"size", []string{"small", "large"}}}

	for _, test := range []struct {
		name       string
		sku        bool
		selections [][2]string
		prices     []equivPricing
	}{
		{"bare", false, nil, nil},
		{"sku-and-selection", true, [][2]string{{"size", "large"}}, nil},
		{"static-pricing", false, [][2]string{{"size", "small"}}, []equivPricing{{Amount: "9.99", Expression: `region.code == "US"`}}},
		{"two-prices", true, [][2]string{{"size", "small"}}, []equivPricing{{Amount: "9.99", Name: "a"}, {Amount: "0.5", Name: "b", Expression: `region.code == "DE"`}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			gitName := fmt.Sprintf("pv-eq-%s-git-%d", test.name, ts)
			adminName := fmt.Sprintf("pv-eq-%s-admin-%d", test.name, ts)
			skuFor := func(name string) string {
				if test.sku {
					return strings.ToUpper("sku-" + name)
				}
				return ""
			}

			// Each authoring path of each case binds its own identical parent:
			// two variants selecting the same option combination under one
			// Product collide on the combination claim, which is not what this
			// test compares.
			gitProduct := fmt.Sprintf("pv-eq-parent-git-%s-%d", test.name, ts)
			adminProduct := fmt.Sprintf("pv-eq-parent-admin-%s-%d", test.name, ts)
			hp := newPushHelper(t)
			hp.commitProduct(gitProduct+".md", scenarioProduct(gitProduct, ns, options))
			hp.commitProduct(adminProduct+".md", scenarioProduct(adminProduct, ns, options))
			if out, err := hp.push(); err != nil {
				t.Fatalf("product push failed:\n%s", out)
			}

			hg := newPushHelper(t)
			hg.commitVariant(gitName+".md", equivVariantManifest(gitName, ns, gitProduct, skuFor(gitName), test.selections, test.prices...))
			if out, err := hg.push(); err != nil {
				t.Fatalf("Git authoring failed:\n%s", out)
			}
			_, errs := adminMutationErrors(t, createVariantMutation, map[string]any{
				"metadata": map[string]any{"name": adminName, "namespace": ns},
				"spec":     equivAdminSpec(adminName, adminProduct, skuFor(adminName), test.selections, test.prices...),
			})
			if len(errs) != 0 {
				t.Fatalf("Admin authoring failed: %s", errs)
			}
			waited := []string{"ProductResolved"}
			if len(test.selections) != 0 {
				waited = append(waited, "OptionsAccepted")
			}
			if len(test.prices) != 0 {
				waited = append(waited, "PricingAccepted")
			}
			git := waitEquivSummary(t, ns, gitName, waited, 45*time.Second)
			admin := waitEquivSummary(t, ns, adminName, waited, 45*time.Second)
			if git.UID == admin.UID {
				t.Errorf("the two authored variants must be distinct incarnations: %s", git.UID)
			}
			if git.HasSKU != admin.HasSKU || git.HasSKU != test.sku {
				t.Errorf("SKU presence: git=%v admin=%v want=%v", git.HasSKU, admin.HasSKU, test.sku)
			}
			if git.Selections != admin.Selections {
				t.Errorf("selections: git=%q admin=%q", git.Selections, admin.Selections)
			}
			if git.PriceCount != admin.PriceCount || git.Currencies != admin.Currencies || git.Compiled != admin.Compiled {
				t.Errorf("pricing evidence: git=%+v admin=%+v", git, admin)
			}
			if len(test.prices) != 0 && git.PriceCount != len(test.prices) {
				t.Errorf("priceCount = %d, want %d", git.PriceCount, len(test.prices))
			}
			for _, condType := range waited {
				if g, a := git.Condition(condType), admin.Condition(condType); g != "TRUE" || a != "TRUE" {
					t.Errorf("condition %s: git=%q admin=%q, want TRUE on both", condType, g, a)
				}
			}
		})
	}
}

func waitEquivSummary(t *testing.T, namespace, name string, conditions []string, timeout time.Duration) *equivSummary {
	t.Helper()
	var last *equivSummary
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		last = readEquivSummary(t, namespace, name)
		if last != nil {
			ready := true
			for _, condition := range conditions {
				if last.Condition(condition) != "TRUE" {
					ready = false
					break
				}
			}
			if ready {
				return last
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("variant %q conditions %v did not converge within %s: last=%+v", name, conditions, timeout, last)
	return nil
}

func TestWaitEquivSummaryRequiresOneConvergedSnapshot(t *testing.T) {
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		product, options := "UNKNOWN", "TRUE"
		switch attempts.Add(1) {
		case 1:
			product, options = "TRUE", "UNKNOWN"
		case 3:
			product = "TRUE"
		}
		fmt.Fprintf(w, `{"data":{"productVariant":{"metadata":{"uid":"fixture"},"status":{"conditions":[{"type":"ProductResolved","status":%q},{"type":"OptionsAccepted","status":%q}]}}}}`, product, options)
	}))
	t.Cleanup(server.Close)
	previousURL := apiURL
	apiURL = server.URL
	integrationAdminTokens.Store(server.URL, "fixture-token")
	t.Cleanup(func() {
		apiURL = previousURL
		integrationAdminTokens.Delete(server.URL)
	})

	summary := waitEquivSummary(t, "fixture", "variant", []string{"ProductResolved", "OptionsAccepted"}, 5*time.Second)
	if attempts.Load() != 3 || summary.Condition("ProductResolved") != "TRUE" || summary.Condition("OptionsAccepted") != "TRUE" {
		t.Fatalf("expected a single converged snapshot after 3 attempts, got %+v after %d", summary, attempts.Load())
	}
}

// A rejected candidate leaves the admitted variant (UID, version, generation,
// selections, pricing evidence) untouched, whether it arrives through Git or
// the Admin update, and the static validation outcome is the same on both.
func TestProductVariant_RejectedCandidatesLeaveAdmittedStateUnchanged(t *testing.T) {
	requireEquivStack(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	product := fmt.Sprintf("pv-rej-parent-%d", ts)
	variant := fmt.Sprintf("pv-rej-%d", ts)
	sku := fmt.Sprintf("SKU-REJ-%d", ts)
	selections := [][2]string{{"size", "small"}}
	good := equivPricing{Amount: "9.99", Expression: `region.code == "US"`}

	h := newPushHelper(t)
	h.commitProduct(product+".md", scenarioProduct(product, ns, []scenarioOption{{"size", []string{"small", "large"}}}))
	h.commitVariant(variant+".md", equivVariantManifest(variant, ns, product, sku, selections, good))
	if out, err := h.push(); err != nil {
		t.Fatalf("initial push failed:\n%s", out)
	}
	// Baseline only once the variant has converged: status written while the
	// controller is still resolving the parent is not a rejection side effect.
	for _, condition := range []string{"ProductResolved", "OptionsAccepted", "PricingAccepted", "Ready"} {
		waitVariantCondition(t, ns, variant, condition, "TRUE", 45*time.Second)
	}
	before := readEquivSummary(t, ns, variant)
	if before == nil {
		t.Fatal("variant not readable")
	}

	for _, test := range []struct {
		name   string
		prices []equivPricing
		reason string // substring of the validator's rejection reason
	}{
		{"unknown path", []equivPricing{{Amount: "9.99", Expression: `customer.id == "x"`}}, "must compile and type-check"},
		{"non-boolean", []equivPricing{{Amount: "9.99", Expression: `42`}}, "Boolean result type"},
		{"unknown function", []equivPricing{{Amount: "9.99", Expression: `nope(region.code)`}}, "must compile and type-check"},
		{"malformed amount", []equivPricing{{Amount: "free"}}, "ASCII decimal"},
		{"exponent amount", []equivPricing{{Amount: "1e2"}}, "without exponent notation"},
		{"duplicate price names", []equivPricing{{Amount: "1.00", Name: "dup"}, {Amount: "2.00", Name: "dup"}}, "duplicates an earlier template"},
	} {
		t.Run(test.name, func(t *testing.T) {
			hx := newPushHelper(t)
			hx.commitVariant(variant+".md", equivVariantManifest(variant, ns, product, sku, selections, test.prices...))
			if out, err := hx.push(); err == nil {
				t.Errorf("Git candidate must be rejected, got success:\n%s", out)
			} else if !strings.Contains(out, test.reason) {
				t.Errorf("Git rejection must mention %q, got:\n%s", test.reason, out)
			}
			_, errs := adminMutationErrors(t, updateVariantMutation, map[string]any{
				"metadata": map[string]any{"name": variant, "namespace": ns},
				"spec":     equivAdminSpec(variant, product, sku, selections, test.prices...),
			})
			if len(errs) == 0 {
				t.Errorf("Admin candidate must be rejected")
			} else if !strings.Contains(fmt.Sprintf("%s", errs), test.reason) {
				t.Errorf("Admin rejection must mention %q, got: %s", test.reason, errs)
			}
			// Allow a lagging acceptance to surface before comparing.
			time.Sleep(time.Second)
			after := readEquivSummary(t, ns, variant)
			if after == nil || after.UID != before.UID || after.ResourceVersion != before.ResourceVersion ||
				after.Generation != before.Generation || after.PriceCount != before.PriceCount ||
				after.Selections != before.Selections || after.Compiled != before.Compiled {
				t.Errorf("a rejected candidate changed the admitted state: before=%+v after=%+v", before, after)
			}
		})
	}
}

func equivTranslationManifest(name, ns, product string) string {
	return fmt.Sprintf(`---
apiVersion: i18n.gitstore.dev/v1beta1
kind: Translation
metadata:
  name: %s
  namespace: %s
spec:
  locale: de-DE
  targetRef:
    apiVersion: catalog.gitstore.dev/v1beta1
    kind: Product
    namespace: %s
    name: %s
  patches:
  - fieldPath: spec.options{size}.inline.title
    translation: Groesse
  - fieldPath: spec.options{size}.inline.values{small}.title
    translation: Klein
---
Translated option titles.
`, name, ns, ns, product)
}

func equivProductWithTitles(name, ns, optionTitle, firstValue, secondValue string) string {
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
  options:
  - key: size
    inline:
      title: %s
      dataType: Choice
      values:
      - {key: %s, title: %s}
      - {key: %s, title: %s}
---
Product body.
`, name, ns, name, optionTitle, firstValue, firstValue, secondValue, secondValue)
}

type equivProductState struct {
	Generation int
	Observed   int
}

func readEquivProduct(t *testing.T, ns, name string) *equivProductState {
	t.Helper()
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			product(by: { namespacePath: { namespace: $ns, name: $name } }) {
				metadata { generation }
				status { observedGeneration }
			}
		}
	`, map[string]any{"ns": ns, "name": name})
	for _, e := range resp.Errors {
		if strings.Contains(string(e), "not found") {
			return nil
		}
	}
	if len(resp.Errors) != 0 {
		t.Fatalf("graphql errors reading product %q: %s", name, resp.Errors)
	}
	var data struct {
		Product *struct {
			Metadata struct {
				Generation int `json:"generation"`
			} `json:"metadata"`
			Status *struct {
				ObservedGeneration int `json:"observedGeneration"`
			} `json:"status"`
		} `json:"product"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("decode product: %v", err)
	}
	if data.Product == nil {
		return nil
	}
	state := &equivProductState{Generation: data.Product.Metadata.Generation}
	if data.Product.Status != nil {
		state.Observed = data.Product.Status.ObservedGeneration
	}
	return state
}

type equivTranslationState struct {
	Generation int
	Observed   int
	Resolved   string
	Patches    int
}

// readEquivTranslation returns the Translation state. A transient
// TRANSLATION_UNAVAILABLE (retryable) error is returned as notReady so callers
// can keep polling; any other graphql error is fatal.
func readEquivTranslation(t *testing.T, ns, name string) (state *equivTranslationState, notReady error) {
	t.Helper()
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			translation(by: { namespacePath: { namespace: $ns, name: $name } }) {
				metadata { generation }
				spec { patches { fieldPath } }
				status { observedGeneration conditions { type status } }
			}
		}
	`, map[string]any{"ns": ns, "name": name})
	for _, e := range resp.Errors {
		if strings.Contains(string(e), "not found") {
			return nil, nil
		}
	}
	if len(resp.Errors) != 0 {
		retryable := true
		for _, e := range resp.Errors {
			var ge struct {
				Extensions struct {
					Code      string `json:"code"`
					Retryable bool   `json:"retryable"`
				} `json:"extensions"`
			}
			if json.Unmarshal(e, &ge) != nil || ge.Extensions.Code != "TRANSLATION_UNAVAILABLE" || !ge.Extensions.Retryable {
				retryable = false
				break
			}
		}
		if !retryable {
			t.Fatalf("graphql errors reading translation %q: %s", name, resp.Errors)
		}
		return nil, fmt.Errorf("translation %q not ready: %s", name, resp.Errors)
	}
	var data struct {
		Translation *struct {
			Metadata struct {
				Generation int `json:"generation"`
			} `json:"metadata"`
			Spec struct {
				Patches []struct{} `json:"patches"`
			} `json:"spec"`
			Status *struct {
				ObservedGeneration int                `json:"observedGeneration"`
				Conditions         []variantCondition `json:"conditions"`
			} `json:"status"`
		} `json:"translation"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("decode translation: %v", err)
	}
	tr := data.Translation
	if tr == nil {
		return nil, nil
	}
	state = &equivTranslationState{Generation: tr.Metadata.Generation, Patches: len(tr.Spec.Patches)}
	if tr.Status != nil {
		state.Observed = tr.Status.ObservedGeneration
		if c := findVariantCondition(tr.Status.Conditions, "Ready"); c != nil {
			state.Resolved = c.Status
		}
	}
	return state, nil
}

// Editing an option title and reordering choices keeps the selected keys, the
// Variant incarnation and generation fixed, and a Translation authored against
// the Product's keyed title paths stays resolvable without being rewritten.
func TestProductVariant_OptionTitleEditKeepsVariantAndTranslationKeys(t *testing.T) {
	requireEquivStack(t)
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	product := fmt.Sprintf("pv-tt-parent-%d", ts)
	variant := fmt.Sprintf("pv-tt-%d", ts)
	translation := fmt.Sprintf("pv-tt-de-%d", ts)

	h := newPushHelper(t)
	h.commitProduct(product+".md", equivProductWithTitles(product, ns, "Size", "small", "large"))
	h.commitVariant(variant+".md", equivVariantManifest(variant, ns, product, "", [][2]string{{"size", "small"}}))
	if out, err := h.push(); err != nil {
		t.Fatalf("initial push failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variant, "OptionsAccepted", "TRUE", 45*time.Second)

	ht := newPushHelper(t)
	ht.commitFile("translations", translation+".md", equivTranslationManifest(translation, ns, product), "add")
	// Translation target-authorization facts (fences) are written only by the
	// Scylla datastore. The memdb never records them, so every Translation
	// that targets an existing Product is rejected as "validation service
	// unavailable" (the datastore reports ErrProjectionNotReady). That is a
	// property of the development backend, not of the behavior under test.
	// The git client only reports "validation service unavailable"; the
	// finer "target authorization facts unavailable" text stays in the
	// git-service log, so the skip can only match the client wording.
	if out, err := ht.push(); err != nil {
		if strings.Contains(out, "validation service unavailable") {
			t.Skipf("Translation target facts are unavailable on this datastore (memdb writes no target fences):\n%s", out)
		}
		t.Fatalf("translation push failed:\n%s", out)
	}
	waitTranslationResolved := func(label string) *equivTranslationState {
		var last *equivTranslationState
		var lastErr error
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			last, lastErr = readEquivTranslation(t, ns, translation)
			if lastErr == nil && last != nil && last.Resolved == "TRUE" && last.Observed == last.Generation {
				return last
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("%s: translation not resolved at its current generation: %+v (last error: %v)", label, last, lastErr)
		return nil
	}
	translationBefore := waitTranslationResolved("before the title edit")
	variantBefore := readEquivSummary(t, ns, variant)
	if variantBefore == nil {
		t.Fatal("variant not readable")
	}

	productBefore := readEquivProduct(t, ns, product)
	if productBefore == nil {
		t.Fatal("product not readable")
	}

	// Change the option title and reorder the choices: keys are unchanged.
	h2 := newPushHelper(t)
	h2.commitProduct(product+".md", equivProductWithTitles(product, ns, "Dimension", "large", "small"))
	if out, err := h2.push(); err != nil {
		t.Fatalf("title edit and reorder failed:\n%s", out)
	}
	// Prove the controller reprocessed the edited Product before asserting
	// that nothing downstream changed.
	var productAfter *equivProductState
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		productAfter = readEquivProduct(t, ns, product)
		if productAfter != nil && productAfter.Generation > productBefore.Generation && productAfter.Observed == productAfter.Generation {
			break
		}
	}
	if productAfter == nil || productAfter.Generation <= productBefore.Generation || productAfter.Observed != productAfter.Generation {
		t.Fatalf("the edited Product was not reprocessed: before=%+v after=%+v", productBefore, productAfter)
	}

	waitVariantCondition(t, ns, variant, "OptionsAccepted", "TRUE", 45*time.Second)
	variantAfter := readEquivSummary(t, ns, variant)
	if variantAfter == nil || variantAfter.UID != variantBefore.UID || variantAfter.Generation != variantBefore.Generation ||
		variantAfter.Selections != variantBefore.Selections {
		t.Errorf("a parent title edit must not rewrite the variant: before=%+v after=%+v", variantBefore, variantAfter)
	}
	translationAfter := waitTranslationResolved("after the title edit")
	if translationAfter.Generation != translationBefore.Generation || translationAfter.Patches != translationBefore.Patches {
		t.Errorf("a parent title edit must not rewrite the Translation source: before=%+v after=%+v", translationBefore, translationAfter)
	}
}
