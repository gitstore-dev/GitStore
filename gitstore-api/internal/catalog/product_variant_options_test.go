// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProductVariantOptionFactsStrictSourceShape(t *testing.T) {
	spec := json.RawMessage(`{"title":"unrelated","options":[{"key":"color","inline":{"title":"色","dataType":"Choice","values":[{"key":"black","title":"黒"},{"key":"white","title":"黒"}]}}]}`)
	keys, err := DecodeProductOptionKeySets(spec)
	require.NoError(t, err)
	require.Equal(t, []ProductOptionKeySet{{OptionKey: "color", DataType: ProductOptionDataTypeChoice, ValueKeys: []string{"black", "white"}}}, keys)
	pairs, err := DecodeProductVariantOptionKeyPairs(json.RawMessage(`{"sku":"","productRef":{"name":"not-created-yet"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`))
	require.NoError(t, err)
	require.Equal(t, []ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}}, pairs)
	combination, _, err := ResolveProductVariantOptionKeys(keys, pairs)
	require.NoError(t, err)
	require.NotNil(t, combination)
	for _, source := range []string{`{}`, `{"options":[]}`, `{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[]}}]}`} {
		_, err := DecodeProductOptionKeySets(json.RawMessage(source))
		require.NoError(t, err)
	}
	for _, source := range []string{`{}`, `{"selectedOptions":[]}`} {
		pairs, err := DecodeProductVariantOptionKeyPairs(json.RawMessage(source))
		require.NoError(t, err)
		require.Empty(t, pairs)
	}
}

func TestProductVariantOptionFactsRejectOldMixedAndUnsupportedSources(t *testing.T) {
	for _, source := range []string{
		`null`, `[]`, `{`, `{"options":null}`, `{"Options":[]}`,
		`{"options":[{"name":"color","title":"Color","values":["black"]}]}`,
		`{"options":[{"key":"color","name":"old","inline":{"title":"Color","dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":"color","definitionRef":{"name":"color"}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Number","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"CHOICE","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"choice","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[],"role":"BuyerInput"}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black","swatch":{}}]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[],"valueKeys":[]}}]}`,
		`{"options":[{"Key":"color","inline":{"title":"Color","dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":"color","inline":null}]}`,
		`{"options":[{"inline":{"title":"Color","dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":null,"inline":{"title":"Color","dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":"Color","inline":{"title":"Color","dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"title":null,"dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"Title":"Color","dataType":"Choice","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":null,"values":[]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice"}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":null}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":["black"]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[null]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black"}]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"},{"key":"black","title":"Other"}]}}]}`,
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[]}},{"key":"color","inline":{"title":"Duplicate","dataType":"Choice","values":[]}}]}`,
		`{"options":[],"options":[]}`,
		`{"options":[{"key":"color","inline":{"title":"` + string([]byte{0xff}) + `","dataType":"Choice","values":[]}}]}`,
	} {
		t.Run(source, func(t *testing.T) {
			keys, err := DecodeProductOptionKeySets(json.RawMessage(source))
			require.Error(t, err)
			require.Nil(t, keys)
		})
	}
	for _, source := range []string{
		`{"selectedOptions":null}`, `{"SelectedOptions":[]}`,
		`{"selectedOptions":[{"name":"color","value":"black"}]}`,
		`{"selectedOptions":[{"optionKey":"color","valueKey":"black","name":"old"}]}`,
		`{"selectedOptions":[{"OptionKey":"color","valueKey":"black"}]}`,
		`{"selectedOptions":[{"optionKey":"color"}]}`,
		`{"selectedOptions":[{"optionKey":"color","valueKey":null}]}`,
		`{"selectedOptions":[{"optionKey":"color","valueKey":1}]}`,
		`{"selectedOptions":[null]}`,
		`{"selectedOptions":[{"optionKey":"color","optionKey":"size","valueKey":"black"}]}`,
		`{"selectedOptions":[{"optionKey":"color","valueKey":"black"},{"optionKey":"color","valueKey":"white"}]}`,
	} {
		t.Run(source, func(t *testing.T) {
			pairs, err := DecodeProductVariantOptionKeyPairs(json.RawMessage(source))
			require.Error(t, err)
			require.Nil(t, pairs)
		})
	}
}

func TestProductOptionSourceKeyGrammar(t *testing.T) {
	for _, key := range []string{"a", "0", "a--b", strings.Repeat("a", 63),
		"", "A", "-a", "a-", "a_b", "a.b", "a b", "é", "a\x00b", strings.Repeat("a", 64)} {
		for _, valueKey := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/value=%t", key, valueKey), func(t *testing.T) {
				option, value := key, "m"
				if valueKey {
					option, value = "size", key
				}
				optionJSON, err := json.Marshal(option)
				require.NoError(t, err)
				valueJSON, err := json.Marshal(value)
				require.NoError(t, err)
				parent := fmt.Sprintf(`{"options":[{"key":%s,"inline":{"title":"Size","dataType":"Choice","values":[{"key":%s,"title":"Medium"}]}}]}`, optionJSON, valueJSON)
				variant := fmt.Sprintf(`{"selectedOptions":[{"optionKey":%s,"valueKey":%s}]}`, optionJSON, valueJSON)
				_, parentErr := DecodeProductOptionKeySets(json.RawMessage(parent))
				_, variantErr := DecodeProductVariantOptionKeyPairs(json.RawMessage(variant))
				switch key {
				case "a", "0", "a--b", strings.Repeat("a", 63):
					require.NoError(t, parentErr)
					require.NoError(t, variantErr)
				default:
					require.Error(t, parentErr)
					require.Error(t, variantErr)
				}
			})
		}
	}
}

func TestProductVariantOptionFactsTitleAndAggregateBounds(t *testing.T) {
	binding := func(key, title string, choices []map[string]string) map[string]any {
		return map[string]any{"key": key, "inline": map[string]any{"title": title, "dataType": "Choice", "values": choices}}
	}
	for _, title := range []string{"", " \t\n", "\u2003", strings.Repeat("界", 201)} {
		for _, choiceTitle := range []bool{false, true} {
			optionTitle, valueTitle := "Color", "Black"
			if choiceTitle {
				valueTitle = title
			} else {
				optionTitle = title
			}
			source, err := json.Marshal(map[string]any{"options": []any{binding("color", optionTitle, []map[string]string{{"key": "black", "title": valueTitle}})}})
			require.NoError(t, err)
			_, err = DecodeProductOptionKeySets(source)
			require.Error(t, err)
		}
	}
	makeChoices := func(count int) []map[string]string {
		choices := make([]map[string]string, count)
		for i := range choices {
			choices[i] = map[string]string{"key": fmt.Sprintf("v%d", i), "title": strings.Repeat("界", 200)}
		}
		return choices
	}
	options := make([]any, 32)
	for i := range options {
		options[i] = binding(fmt.Sprintf("o%d", i), strings.Repeat("界", 200), makeChoices(128))
	}
	source, err := json.Marshal(map[string]any{"options": options})
	require.NoError(t, err)
	keys, err := DecodeProductOptionKeySets(source)
	require.NoError(t, err)
	require.Len(t, keys, 32)
	options[0] = binding("o0", "Color", makeChoices(129))
	source, err = json.Marshal(map[string]any{"options": options})
	require.NoError(t, err)
	_, err = DecodeProductOptionKeySets(source)
	require.Error(t, err, "aggregate count exceeds 4096")
	options = []any{binding("color", "Color", makeChoices(256))}
	source, err = json.Marshal(map[string]any{"options": options})
	require.NoError(t, err)
	keys, err = DecodeProductOptionKeySets(source)
	require.NoError(t, err)
	require.Len(t, keys[0].ValueKeys, 256)
	options = []any{binding("color", "Color", makeChoices(257))}
	source, err = json.Marshal(map[string]any{"options": options})
	require.NoError(t, err)
	_, err = DecodeProductOptionKeySets(source)
	require.Error(t, err)
	options = make([]any, 33)
	for i := range options {
		options[i] = binding(fmt.Sprintf("o%d", i), "Option", makeChoices(0))
	}
	source, err = json.Marshal(map[string]any{"options": options})
	require.NoError(t, err)
	_, err = DecodeProductOptionKeySets(source)
	require.Error(t, err)
	selected := make([]map[string]string, 33)
	for i := range selected {
		selected[i] = map[string]string{"optionKey": fmt.Sprintf("o%d", i), "valueKey": "not-offered-yet"}
	}
	source, err = json.Marshal(map[string]any{"selectedOptions": selected[:32]})
	require.NoError(t, err)
	pairs, err := DecodeProductVariantOptionKeyPairs(source)
	require.NoError(t, err, "local facts do not require an existing Product or offered-key lookup")
	require.Len(t, pairs, 32)
	source, err = json.Marshal(map[string]any{"selectedOptions": selected})
	require.NoError(t, err)
	_, err = DecodeProductVariantOptionKeyPairs(source)
	require.Error(t, err)
}
