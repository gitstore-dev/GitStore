// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestCollectionTargetRefTypeContract pins spec 068's authored contract:
// spec.targetRef is a Resource-type descriptor (apiVersion and kind only),
// Product is the only supported type, omission means Product, and the
// descriptor may coexist with a selector. The JSON schema and the runtime
// validator must agree on every case.
func TestCollectionTargetRefTypeContract(t *testing.T) {
	const location = "https://schemas.gitstore.dev/catalog.gitstore.dev/v1beta1/collection.schema.json"
	data, err := os.ReadFile("../../../schemas/catalog.gitstore.dev/v1beta1/collection.schema.json")
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource(location, bytes.NewReader(data)))
	schema, err := compiler.Compile(location)
	require.NoError(t, err)

	const selector = `"selector":{"matchLabels":{"tier":"gold"}}`
	for _, test := range []struct {
		name  string
		spec  string
		valid bool
	}{
		{"omitted implies Product", `{"title":"Gold",` + selector + `}`, true},
		{"kind only", `{"title":"Gold","targetRef":{"kind":"Product"}}`, true},
		{"kind and supported apiVersion", `{"title":"Gold","targetRef":{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product"}}`, true},
		{"coexists with selector", `{"title":"Gold","targetRef":{"kind":"Product"},` + selector + `}`, true},
		{"unsupported kind", `{"title":"Gold","targetRef":{"kind":"CategoryTaxonomy"}}`, false},
		{"lowercase kind", `{"title":"Gold","targetRef":{"kind":"product"}}`, false},
		{"missing kind", `{"title":"Gold","targetRef":{"apiVersion":"catalog.gitstore.dev/v1beta1"}}`, false},
		{"empty descriptor", `{"title":"Gold","targetRef":{}}`, false},
		{"unsupported apiVersion", `{"title":"Gold","targetRef":{"apiVersion":"catalog.gitstore.dev/v1","kind":"Product"}}`, false},
		{"instance name", `{"title":"Gold","targetRef":{"kind":"Product","name":"tee"}}`, false},
		{"instance namespace", `{"title":"Gold","targetRef":{"kind":"Product","namespace":"shop"}}`, false},
		{"instance uid", `{"title":"Gold","targetRef":{"kind":"Product","uid":"00000000-0000-4000-8000-000000000001"}}`, false},
		{"instance resourceVersion", `{"title":"Gold","targetRef":{"kind":"Product","resourceVersion":"1"}}`, false},
		{"instance fieldPath", `{"title":"Gold","targetRef":{"kind":"Product","fieldPath":"spec"}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var spec map[string]any
			require.NoError(t, json.Unmarshal([]byte(test.spec), &spec))
			schemaErr := schema.Validate(map[string]any{
				"apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "Collection",
				"metadata": map[string]any{"name": "gold", "namespace": "shop"},
				"spec":     spec,
			})
			manifest := "---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Collection\n" +
				"metadata: {name: gold, namespace: shop}\nspec: " + test.spec + "\n---\nBody\n"
			parsed, body, parseErr := validate.NewParser().ParseResource(strings.NewReader(manifest))
			if !test.valid {
				require.Error(t, schemaErr, "schema must reject")
				require.Error(t, parseErr, "validator must reject")
				require.Nil(t, parsed)
				return
			}
			require.NoError(t, schemaErr)
			require.NoError(t, parseErr)
			require.Equal(t, "Body\n", string(body))

			// The authored declaration survives a canonical round trip.
			encoded, err := yaml.Marshal(parsed.Collection)
			require.NoError(t, err)
			reparsed, _, err := validate.NewParser().ParseResource(strings.NewReader("---\n" + string(encoded) + "---\n" + string(body)))
			require.NoError(t, err)
			require.Equal(t, parsed.Collection.Spec.TargetRef, reparsed.Collection.Spec.TargetRef)
			if strings.Contains(test.spec, `"targetRef"`) {
				require.NotNil(t, parsed.Collection.Spec.TargetRef)
				require.Equal(t, "Product", parsed.Collection.Spec.TargetRef.Kind)
			} else {
				require.Nil(t, parsed.Collection.Spec.TargetRef, "omission stays omitted; Product is the implied default")
			}
		})
	}
}
