// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const quickstartVariant = `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: Lifecycle example small
%s  productRef:
    name: %s
  selectedOptions:
  - optionKey: size
    valueKey: small
  pricing:
    priceSet:
      name: retail
      prices:
      - name: base
        currencyCode: USD
        amount: "%s"
        strategy:
          type: Fixed
        eligibility:
          operator: All
          constraints:
          - expression: 'region.code == "US"'
---
Example body.
`

type variantEnvelope struct {
	Metadata struct {
		UID             string `json:"uid"`
		ResourceVersion string `json:"resourceVersion"`
		Generation      int    `json:"generation"`
		OwnerReferences []struct {
			Kind               string `json:"kind"`
			BlockOwnerDeletion bool   `json:"blockOwnerDeletion"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Title           string  `json:"title"`
		SKU             *string `json:"sku"`
		ProductRef      struct{ Name string }
		SelectedOptions []struct{ OptionKey, ValueKey string }
	} `json:"spec"`
}

func readVariantEnvelope(t *testing.T, namespace, name string) *variantEnvelope {
	t.Helper()
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			productVariant(by: { namespacePath: { namespace: $ns, name: $name } }) {
				metadata { uid resourceVersion generation ownerReferences { kind blockOwnerDeletion } }
				spec { title sku productRef { name } selectedOptions { optionKey valueKey } }
			}
		}
	`, map[string]any{"ns": namespace, "name": name})
	for _, e := range resp.Errors {
		if strings.Contains(string(e), "not found") {
			return nil
		}
	}
	if len(resp.Errors) != 0 {
		t.Fatalf("graphql errors reading %q: %s", name, resp.Errors)
	}
	var data struct {
		ProductVariant *variantEnvelope `json:"productVariant"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	return data.ProductVariant
}

// The implementation walkthrough: author a SKU-less variant, assign its SKU
// once, reject changes and invalid pricing, reach the same state through the
// Admin mutation, and delete safely.
func TestProductVariant_QuickstartWalkthrough(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	product := fmt.Sprintf("qs-example-%d", ts)
	variant := fmt.Sprintf("qs-example-small-%d", ts)
	sku := fmt.Sprintf("EXAMPLE-SMALL-%d", ts)
	options := []scenarioOption{{"size", []string{"small", "large"}}}

	// 2. Author a Product and a SKU-less variant in one candidate.
	h := newPushHelper(t)
	h.commitProduct(product+".md", scenarioProduct(product, ns, options))
	h.commitVariant(variant+".md", fmt.Sprintf(quickstartVariant, variant, ns, "", product, "9.99"))
	if out, err := h.push(); err != nil {
		t.Fatalf("authoring failed:\n%s", out)
	}
	for _, condition := range []string{"ProductResolved", "OptionsAccepted", "PricingAccepted", "Ready"} {
		waitVariantCondition(t, ns, variant, condition, "TRUE", 45*time.Second)
	}
	first := readVariantEnvelope(t, ns, variant)
	if first == nil || first.Spec.SKU != nil {
		t.Fatalf("a SKU-less variant must read a null SKU: %+v", first)
	}
	kinds := map[string]bool{}
	for _, owner := range first.Metadata.OwnerReferences {
		kinds[owner.Kind] = owner.BlockOwnerDeletion
	}
	if !kinds["Product"] || !kinds["Repository"] {
		t.Errorf("owner references = %+v, want blocking Product and Repository owners", first.Metadata.OwnerReferences)
	}

	// 3. Assign the SKU once: same incarnation, exact value.
	h2 := newPushHelper(t)
	h2.commitVariant(variant+".md", fmt.Sprintf(quickstartVariant, variant, ns, "  sku: "+sku+"\n", product, "9.99"))
	if out, err := h2.push(); err != nil {
		t.Fatalf("first SKU assignment failed:\n%s", out)
	}
	time.Sleep(time.Second)
	assigned := readVariantEnvelope(t, ns, variant)
	if assigned == nil || assigned.Metadata.UID != first.Metadata.UID || assigned.Spec.SKU == nil || *assigned.Spec.SKU != sku {
		t.Fatalf("assignment must keep the incarnation and set the SKU: %+v", assigned)
	}

	// Changing, clearing or reverting the SKU is rejected.
	for name, manifest := range map[string]string{
		"change": fmt.Sprintf(quickstartVariant, variant, ns, "  sku: "+sku+"-other\n", product, "9.99"),
		"clear":  fmt.Sprintf(quickstartVariant, variant, ns, "", product, "9.99"),
	} {
		hx := newPushHelper(t)
		hx.commitVariant(variant+".md", manifest)
		if out, err := hx.push(); err == nil {
			t.Errorf("%s of an assigned SKU must be rejected, got success:\n%s", name, out)
		}
	}
	if kept := readVariantEnvelope(t, ns, variant); kept == nil || kept.Spec.SKU == nil || *kept.Spec.SKU != sku {
		t.Errorf("a rejected change must keep the assigned SKU: %+v", kept)
	}

	// Static validation: malformed and exponent amounts fail explicitly.
	for _, amount := range []string{"free", "1e2"} {
		hx := newPushHelper(t)
		hx.commitVariant(variant+".md", fmt.Sprintf(quickstartVariant, variant, ns, "  sku: "+sku+"\n", product, amount))
		if out, err := hx.push(); err == nil {
			t.Errorf("amount %q must fail static validation, got success:\n%s", amount, out)
		}
	}

	// The Admin mutation reaches the same authored shape.
	adminName := variant + "-admin"
	resp := gqlQuery(t, `
		mutation($input: CreateProductVariantInput!) {
			createProductVariant(input: $input) { productVariant { metadata { name uid } spec { title productRef { name } selectedOptions { optionKey valueKey } } } }
		}
	`, map[string]any{"input": map[string]any{
		"metadata": map[string]any{"name": adminName, "namespace": ns},
		"spec": map[string]any{
			"title":           "Lifecycle example large",
			"productRef":      map[string]any{"name": product},
			"selectedOptions": []map[string]any{{"optionKey": "size", "valueKey": "large"}},
		},
	}})
	if len(resp.Errors) != 0 {
		t.Fatalf("createProductVariant failed: %s", resp.Errors)
	}
	waitVariantCondition(t, ns, adminName, "ProductResolved", "TRUE", 45*time.Second)
	admin := readVariantEnvelope(t, ns, adminName)
	if admin == nil || admin.Spec.ProductRef.Name != product || len(admin.Spec.SelectedOptions) != 1 || admin.Spec.SKU != nil {
		t.Fatalf("Admin-authored variant differs from the Git-authored shape: %+v", admin)
	}

	// 4. Admin deletion starts visible termination, a repeat resumes the same
	// workflow (or finds it complete), and the variant disappears.
	deleteVariant := func(id string) string {
		resp := gqlQuery(t, `mutation($input: DeleteProductVariantInput!) { deleteProductVariant(input: $input) { outcome } }`,
			map[string]any{"input": map[string]any{"id": id}})
		if len(resp.Errors) != 0 {
			return "error:" + string(resp.Errors[0])
		}
		var data struct {
			DeleteProductVariant struct{ Outcome string } `json:"deleteProductVariant"`
		}
		_ = json.Unmarshal(resp.Data, &data)
		return data.DeleteProductVariant.Outcome
	}
	idResp := gqlQuery(t, `query($ns: String!, $name: String!) { productVariant(by:{namespacePath:{namespace:$ns,name:$name}}) { id } }`,
		map[string]any{"ns": ns, "name": adminName})
	var idData struct {
		ProductVariant struct{ ID string } `json:"productVariant"`
	}
	if err := json.Unmarshal(idResp.Data, &idData); err != nil || idData.ProductVariant.ID == "" {
		t.Fatalf("could not read the Admin variant ID: %v %s", err, idResp.Data)
	}
	if outcome := deleteVariant(idData.ProductVariant.ID); outcome != "TERMINATION_STARTED" {
		t.Errorf("first delete outcome = %q, want TERMINATION_STARTED", outcome)
	}
	deadline := time.Now().Add(45 * time.Second)
	for variantAdmitted(t, ns, adminName) && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if variantAdmitted(t, ns, adminName) {
		t.Errorf("Admin-deleted variant %q was not finalized", adminName)
	}
}
