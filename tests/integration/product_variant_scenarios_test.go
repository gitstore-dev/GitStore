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

type scenarioOption struct {
	Key    string
	Values []string
}

// scenarioProduct renders a Product that declares keyed Choice options.
func scenarioProduct(name, ns string, options []scenarioOption) string {
	var lines strings.Builder
	for _, option := range options {
		fmt.Fprintf(&lines, "  - key: %s\n    inline:\n      title: %s\n      dataType: Choice\n      values:\n", option.Key, option.Key)
		for _, value := range option.Values {
			fmt.Fprintf(&lines, "      - {key: %s, title: %s}\n", value, value)
		}
	}
	optionsBlock := ""
	if lines.Len() != 0 {
		optionsBlock = "  options:\n" + lines.String()
	}
	return fmt.Sprintf("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Product\nmetadata:\n  name: %s\n  namespace: %s\nspec:\n  title: %s\n%s---\n\nScenario product.\n",
		name, ns, name, optionsBlock)
}

// scenarioVariant renders a ProductVariant. An empty sku omits the field.
func scenarioVariant(name, ns, product, sku string, selections [][2]string, inventory string) string {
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
	spec.WriteString(inventory)
	return fmt.Sprintf("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: ProductVariant\nmetadata:\n  name: %s\n  namespace: %s\nspec:\n%s---\n\nScenario variant.\n",
		name, ns, spec.String())
}

func variantInventory(t *testing.T, namespace, name string) (managed bool, quantity int, policy string, present bool) {
	t.Helper()
	resp := gqlQuery(t, `
		query($ns: String!, $name: String!) {
			productVariant(by: { namespacePath: { namespace: $ns, name: $name } }) {
				status { resolved { inventory { managed availableQuantity policy } } }
			}
		}
	`, map[string]any{"ns": namespace, "name": name})
	if len(resp.Errors) != 0 {
		t.Fatalf("graphql errors reading inventory of %q: %s", name, resp.Errors)
	}
	var data struct {
		ProductVariant struct {
			Status struct {
				Resolved struct {
					Inventory *struct {
						Managed           bool   `json:"managed"`
						AvailableQuantity int    `json:"availableQuantity"`
						Policy            string `json:"policy"`
					} `json:"inventory"`
				} `json:"resolved"`
			} `json:"status"`
		} `json:"productVariant"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("decode inventory: %v", err)
	}
	inventory := data.ProductVariant.Status.Resolved.Inventory
	if inventory == nil {
		return false, 0, "", false
	}
	return inventory.Managed, inventory.AvailableQuantity, inventory.Policy, true
}

// The authoring contract is commerce-neutral: optional SKU and inventory are
// accepted for tracked goods, digital goods, orders prepared ahead and
// serialized assets alike, and acceptance implies no stock, entitlement,
// preparation, serial, reservation or checkout behaviour.
func TestProductVariant_CommerceShapesAreAccepted(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	for _, test := range []struct {
		name       string
		options    []scenarioOption
		sku        string
		selections [][2]string
		inventory  string
		managed    bool
		policy     string
	}{
		{"tracked merchandise", []scenarioOption{{"color", []string{"black", "white"}}}, "SKU-TRK-%d",
			[][2]string{{"color", "black"}}, "  inventory:\n    managed: true\n    policy: Deny\n", true, "Deny"},
		{"untracked digital", nil, "", nil, "  inventory:\n    managed: false\n", false, ""},
		{"food order ahead", []scenarioOption{{"size", []string{"small", "large"}}, {"pickup", []string{"today", "tomorrow"}}}, "",
			[][2]string{{"size", "large"}, {"pickup", "tomorrow"}}, "  inventory:\n    managed: true\n    policy: Backorder\n", true, "Backorder"},
		{"serialized vehicle", []scenarioOption{{"trim", []string{"base", "sport"}}}, "VIN-%d",
			[][2]string{{"trim", "sport"}}, "  inventory:\n    managed: true\n    policy: Deny\n", true, "Deny"},
	} {
		t.Run(test.name, func(t *testing.T) {
			slug := strings.ReplaceAll(test.name, " ", "-")
			product := fmt.Sprintf("pv-shape-%s-parent-%d", slug, ts)
			variant := fmt.Sprintf("pv-shape-%s-%d", slug, ts)
			sku := test.sku
			if strings.Contains(sku, "%d") {
				sku = fmt.Sprintf(sku, ts)
			}
			h := newPushHelper(t)
			h.commitProduct(product+".md", scenarioProduct(product, ns, test.options))
			h.commitVariant(variant+".md", scenarioVariant(variant, ns, product, sku, test.selections, test.inventory))
			if out, err := h.push(); err != nil {
				t.Fatalf("push failed:\n%s", out)
			}
			waitVariantCondition(t, ns, variant, "ProductResolved", "TRUE", 45*time.Second)
			waitVariantCondition(t, ns, variant, "OptionsAccepted", "TRUE", 45*time.Second)
			managed, quantity, policy, present := variantInventory(t, ns, variant)
			if !present || managed != test.managed || !strings.EqualFold(policy, test.policy) {
				t.Errorf("resolved inventory: managed=%v policy=%q present=%v, want managed=%v policy=%q", managed, policy, present, test.managed, test.policy)
			}
			if quantity != 0 {
				t.Errorf("availableQuantity = %d: acceptance must not imply stock", quantity)
			}
			v := queryVariant(t, ns, variant)
			if v == nil {
				t.Fatalf("variant %q not found", variant)
			}
			if v.Spec.SKU != sku {
				t.Errorf("sku = %q, want %q", v.Spec.SKU, sku)
			}
		})
	}
}

// A variant authored before its Product, then updated and finally deleted
// while the Product never arrives, keeps its identity and generation behaviour
// and never gains an owner, head or selection it did not author.
func TestProductVariant_NoParentUpdateAndDelete(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	product := fmt.Sprintf("pv-noparent-parent-%d", ts)
	variant := fmt.Sprintf("pv-noparent-%d", ts)

	h := newPushHelper(t)
	h.commitVariant(variant+".md", scenarioVariant(variant, ns, product, "", nil, ""))
	if out, err := h.push(); err != nil {
		t.Fatalf("push without parent failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variant, "ProductResolved", "FALSE", 45*time.Second)
	first := queryVariant(t, ns, variant)
	if first == nil || first.Metadata.UID == "" {
		t.Fatalf("variant not readable: %+v", first)
	}

	h2 := newPushHelper(t)
	h2.commitVariant(variant+".md", strings.Replace(scenarioVariant(variant, ns, product, "", nil, ""), "Scenario variant.", "Scenario variant, edited.", 1))
	if out, err := h2.push(); err != nil {
		t.Fatalf("update without parent failed:\n%s", out)
	}
	time.Sleep(time.Second)
	second := queryVariant(t, ns, variant)
	if second == nil || second.Metadata.UID != first.Metadata.UID {
		t.Fatalf("the incarnation changed across an update: %+v then %+v", first, second)
	}
	if pr := findVariantCondition(second.Status.Conditions, "ProductResolved"); pr == nil || pr.Status != "FALSE" {
		t.Errorf("ProductResolved after update = %+v, want FALSE", pr)
	}

	h3 := newPushHelper(t)
	run(t, h3.workDir, "git", "rm", "variants/"+variant+".md")
	run(t, h3.workDir, "git", "commit", "-m", "remove variant")
	if out, err := h3.push(); err != nil {
		t.Fatalf("delete without parent failed:\n%s", out)
	}
	deadline := time.Now().Add(45 * time.Second)
	for variantAdmitted(t, ns, variant) && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if variantAdmitted(t, ns, variant) {
		t.Fatalf("variant %q without a parent was not finalized after its manifest was deleted", variant)
	}
}

// Removing an option key from the Product while no variant selects it is
// accepted; restoring the key lets a later variant select it again, and the
// authored selections of an existing variant never change.
func TestProductVariant_OptionKeyRemovalAndRestoration(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	product := fmt.Sprintf("pv-keys-parent-%d", ts)
	variant := fmt.Sprintf("pv-keys-%d", ts)
	both := []scenarioOption{{"color", []string{"black", "white"}}, {"size", []string{"s", "m"}}}

	h := newPushHelper(t)
	h.commitProduct(product+".md", scenarioProduct(product, ns, both))
	h.commitVariant(variant+".md", scenarioVariant(variant, ns, product, "", [][2]string{{"color", "black"}, {"size", "m"}}, ""))
	if out, err := h.push(); err != nil {
		t.Fatalf("initial push failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variant, "OptionsAccepted", "TRUE", 45*time.Second)

	// Removing a key the variant selects leaves the variant stored but not ready.
	h2 := newPushHelper(t)
	h2.commitProduct(product+".md", scenarioProduct(product, ns, both[:1]))
	if out, err := h2.push(); err != nil {
		t.Fatalf("removing the size option failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variant, "OptionsAccepted", "FALSE", 45*time.Second)
	if v := queryVariant(t, ns, variant); v == nil || len(v.Spec.SelectedOptions) != 2 {
		t.Fatalf("authored selections must be unchanged by a parent edit: %+v", v)
	}

	// Restoring the key converges without resubmitting the variant.
	h3 := newPushHelper(t)
	h3.commitProduct(product+".md", scenarioProduct(product, ns, both)+"\n")
	if out, err := h3.push(); err != nil {
		t.Fatalf("restoring the size option failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variant, "OptionsAccepted", "TRUE", 45*time.Second)
}

// A removed variant's name and SKU are free again only after its final removal,
// and a recreated variant is a new incarnation with a new UID.
func TestProductVariant_RecreationAfterRemovalGetsNewIdentity(t *testing.T) {
	ns := getEnv("NAMESPACE", "gitstore-test")
	ts := time.Now().UnixNano()
	product := fmt.Sprintf("pv-recreate-parent-%d", ts)
	variant := fmt.Sprintf("pv-recreate-%d", ts)
	sku := fmt.Sprintf("SKU-RECREATE-%d", ts)
	options := []scenarioOption{{"size", []string{"small", "large"}}}
	manifest := scenarioVariant(variant, ns, product, sku, [][2]string{{"size", "small"}}, "")

	h := newPushHelper(t)
	h.commitProduct(product+".md", scenarioProduct(product, ns, options))
	h.commitVariant(variant+".md", manifest)
	if out, err := h.push(); err != nil {
		t.Fatalf("initial push failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variant, "ProductResolved", "TRUE", 45*time.Second)
	original := readVariantEnvelope(t, ns, variant)
	if original == nil {
		t.Fatal("variant not readable")
	}

	h2 := newPushHelper(t)
	run(t, h2.workDir, "git", "rm", "variants/"+variant+".md")
	run(t, h2.workDir, "git", "commit", "-m", "remove variant")
	if out, err := h2.push(); err != nil {
		t.Fatalf("removal failed:\n%s", out)
	}
	deadline := time.Now().Add(45 * time.Second)
	for variantAdmitted(t, ns, variant) && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if variantAdmitted(t, ns, variant) {
		t.Fatalf("variant %q was not finalized", variant)
	}

	h3 := newPushHelper(t)
	h3.commitVariant(variant+".md", manifest)
	if out, err := h3.push(); err != nil {
		t.Fatalf("recreating the removed name and SKU failed:\n%s", out)
	}
	waitVariantCondition(t, ns, variant, "ProductResolved", "TRUE", 45*time.Second)
	recreated := readVariantEnvelope(t, ns, variant)
	if recreated == nil || recreated.Metadata.UID == original.Metadata.UID {
		t.Fatalf("a recreated variant must be a new incarnation: %+v then %+v", original, recreated)
	}
	if recreated.Spec.SKU == nil || *recreated.Spec.SKU != sku {
		t.Errorf("the released SKU must be reusable: %+v", recreated.Spec.SKU)
	}
}
