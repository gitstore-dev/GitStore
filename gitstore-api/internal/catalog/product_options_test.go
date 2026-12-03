// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func keyedOptionFixture() []ProductOptionKeySet {
	return []ProductOptionKeySet{
		{OptionKey: "size", DataType: ProductOptionDataTypeChoice, ValueKeys: []string{"m"}},
		{OptionKey: "color", DataType: ProductOptionDataTypeChoice, ValueKeys: []string{"white", "black"}},
	}
}

func TestProductOptionsCanonicalExactEncodingAndOrder(t *testing.T) {
	pairs := []ProductOptionKeyPair{{OptionKey: "size", ValueKey: "m"}, {OptionKey: "color", ValueKey: "black"}}
	encoded, err := EncodeProductVariantOptions(pairs)
	require.NoError(t, err)
	want := []byte("\x00\x00\x00\x1aproduct-variant-options-v2\x00\x00\x00\x02" +
		"\x00\x00\x00\x05color\x00\x00\x00\x05black\x00\x00\x00\x04size\x00\x00\x00\x01m")
	require.Equal(t, want, encoded.Bytes)
	digest := sha256.Sum256(want)
	require.Equal(t, hex.EncodeToString(digest[:]), encoded.Hash)
	reversed, err := EncodeProductVariantOptions([]ProductOptionKeyPair{pairs[1], pairs[0]})
	require.NoError(t, err)
	require.Equal(t, encoded, reversed)
	require.Equal(t, "size", pairs[0].OptionKey, "encoding must not sort caller-owned pairs")

	options := keyedOptionFixture()
	canonical, hash, err := EncodeProductOptionsCompatibility(options)
	require.NoError(t, err)
	require.Equal(t, "size", options[0].OptionKey)
	require.Equal(t, []string{"white", "black"}, options[1].ValueKeys)
	want = []byte("\x00\x00\x00\x20product-options-compatibility-v1\x00\x00\x00\x02" +
		"\x00\x00\x00\x05color\x00\x00\x00\x06Choice\x00\x00\x00\x02\x00\x00\x00\x05black\x00\x00\x00\x05white" +
		"\x00\x00\x00\x04size\x00\x00\x00\x06Choice\x00\x00\x00\x01\x00\x00\x00\x01m")
	require.Equal(t, want, canonical)
	digest = sha256.Sum256(want)
	require.Equal(t, hex.EncodeToString(digest[:]), hash)
	options[0], options[1] = options[1], options[0]
	options[0].ValueKeys[0], options[0].ValueKeys[1] = options[0].ValueKeys[1], options[0].ValueKeys[0]
	reordered, reorderedHash, err := EncodeProductOptionsCompatibility(options)
	require.NoError(t, err)
	require.Equal(t, canonical, reordered)
	require.Equal(t, hash, reorderedHash)
	require.Equal(t, []string{"black", "white"}, options[0].ValueKeys, "encoding must not sort caller-owned values")
}

func TestProductOptionsCanonicalMembershipAndDeferredPolicy(t *testing.T) {
	options := keyedOptionFixture()
	pairs := []ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}, {OptionKey: "size", ValueKey: "m"}}
	complete, digest, err := ResolveProductVariantOptionKeys(options, pairs)
	require.NoError(t, err)
	require.NotNil(t, complete)
	require.NotEmpty(t, digest)
	incomplete, incompleteDigest, err := ResolveProductVariantOptionKeys(options, pairs[:1])
	require.NoError(t, err)
	require.Nil(t, incomplete)
	require.Equal(t, digest, incompleteDigest)
	noAxes, noAxesDigest, err := ResolveProductVariantOptionKeys(nil, nil)
	require.NoError(t, err)
	require.Nil(t, noAxes, "zero axes must not acquire an incidental empty-combination singleton claim")
	require.NotEmpty(t, noAxesDigest)
	options[0].ValueKeys = nil
	_, changedDigest, err := ResolveProductVariantOptionKeys(options, nil)
	require.NoError(t, err)
	require.NotEqual(t, digest, changedDigest)
	_, _, err = ResolveProductVariantOptionKeys(options, pairs)
	require.Error(t, err, "removed choices strand selections rather than rewriting keys")
	restored, restoredDigest, err := ResolveProductVariantOptionKeys(keyedOptionFixture(), pairs)
	require.NoError(t, err)
	require.Equal(t, complete, restored)
	require.Equal(t, digest, restoredDigest)
}

func TestProductOptionsCanonicalSourcePresentationInvariance(t *testing.T) {
	snapshot := func(parent, variant string) ([]byte, string, *CanonicalProductVariantOptions) {
		t.Helper()
		options, err := DecodeProductOptionKeySets(json.RawMessage(parent))
		require.NoError(t, err)
		pairs, err := DecodeProductVariantOptionKeyPairs(json.RawMessage(variant))
		require.NoError(t, err)
		bytes, digest, err := EncodeProductOptionsCompatibility(options)
		require.NoError(t, err)
		combination, _, err := ResolveProductVariantOptionKeys(options, pairs)
		require.NoError(t, err)
		require.NotNil(t, combination)
		return bytes, digest, combination
	}
	before, beforeDigest, beforeCombination := snapshot(
		`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"},{"key":"white","title":"White"}]}},
			{"key":"size","inline":{"title":"Size","dataType":"Choice","values":[{"key":"m","title":"Medium"}]}}]}`,
		`{"sku":"","selectedOptions":[{"optionKey":"color","valueKey":"black"},{"optionKey":"size","valueKey":"m"}]}`)
	after, afterDigest, afterCombination := snapshot(
		`{"options":[{"key":"size","inline":{"title":"Größe","dataType":"Choice","values":[{"key":"m","title":"Mittel"}]}},
			{"key":"color","inline":{"title":"Farbe","dataType":"Choice","values":[{"key":"white","title":"Weiß"},{"key":"black","title":"Schwarz"}]}}]}`,
		`{"sku":"Assigned-SKU","selectedOptions":[{"optionKey":"size","valueKey":"m"},{"optionKey":"color","valueKey":"black"}]}`)
	require.Equal(t, before, after, "titles and option/choice order cannot alter compatibility bytes")
	require.Equal(t, beforeDigest, afterDigest)
	require.Equal(t, beforeCombination, afterCombination, "SKU and selection order cannot alter combination identity")
}

func TestProductOptionsCanonicalRejectsInvalidKeysTypesAndDuplicates(t *testing.T) {
	for _, key := range []string{"", "Color", "-color", "color-", "co lor", "café", "a\x00b", strings.Repeat("a", 64)} {
		t.Run(fmt.Sprintf("%q", key), func(t *testing.T) {
			_, err := EncodeProductVariantOptions([]ProductOptionKeyPair{{OptionKey: key, ValueKey: "black"}})
			require.Error(t, err)
			_, err = EncodeProductVariantOptions([]ProductOptionKeyPair{{OptionKey: "color", ValueKey: key}})
			require.Error(t, err)
		})
	}
	_, err := EncodeProductVariantOptions([]ProductOptionKeyPair{
		{OptionKey: "color", ValueKey: "black"}, {OptionKey: "color", ValueKey: "white"},
	})
	require.Error(t, err)
	for _, kind := range []ProductOptionDataType{"CHOICE", "choice", "", "Number"} {
		_, _, err := EncodeProductOptionsCompatibility([]ProductOptionKeySet{{OptionKey: "color", DataType: kind}})
		require.Error(t, err)
	}
	_, _, err = EncodeProductOptionsCompatibility([]ProductOptionKeySet{
		{OptionKey: "color", DataType: ProductOptionDataTypeChoice},
		{OptionKey: "color", DataType: ProductOptionDataTypeChoice},
	})
	require.Error(t, err)
	_, _, err = EncodeProductOptionsCompatibility([]ProductOptionKeySet{
		{OptionKey: "color", DataType: ProductOptionDataTypeChoice, ValueKeys: []string{"black", "black"}},
	})
	require.Error(t, err)
	_, _, err = ResolveProductVariantOptionKeys(keyedOptionFixture(), []ProductOptionKeyPair{{OptionKey: "unknown", ValueKey: "black"}})
	require.Error(t, err)
}

func TestProductOptionsCanonicalRetainedByteValidation(t *testing.T) {
	pairs := []ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}, {OptionKey: "size", ValueKey: "m"}}
	encoded, err := EncodeProductVariantOptions(pairs)
	require.NoError(t, err)
	decoded, err := DecodeCanonicalProductVariantOptions(encoded.Bytes, encoded.Hash)
	require.NoError(t, err)
	require.Equal(t, pairs, decoded)
	for _, invalid := range []string{"truncated", "trailing", "hash", "domain", "ordering", "count"} {
		t.Run(invalid, func(t *testing.T) {
			canonical, hash := append([]byte(nil), encoded.Bytes...), encoded.Hash
			switch invalid {
			case "truncated":
				canonical = canonical[:len(canonical)-1]
			case "trailing":
				canonical = append(canonical, 0)
			case "hash":
				hash = strings.Repeat("0", 64)
			case "domain":
				canonical[4] = 'P'
			case "ordering":
				canonical = []byte("\x00\x00\x00\x1aproduct-variant-options-v2\x00\x00\x00\x02" +
					"\x00\x00\x00\x04size\x00\x00\x00\x01m\x00\x00\x00\x05color\x00\x00\x00\x05black")
				digest := sha256.Sum256(canonical)
				hash = hex.EncodeToString(digest[:])
			case "count":
				canonical[30], canonical[31], canonical[32], canonical[33] = 0xff, 0xff, 0xff, 0xff
			}
			decoded, err := DecodeCanonicalProductVariantOptions(canonical, hash)
			require.Error(t, err)
			require.Nil(t, decoded)
		})
	}
	other, err := EncodeProductVariantOptions([]ProductOptionKeyPair{{OptionKey: "color", ValueKey: "white"}})
	require.NoError(t, err)
	_, err = DecodeCanonicalProductVariantOptions(other.Bytes, encoded.Hash)
	require.Error(t, err, "a retained hash cannot certify different canonical bytes")
}

func TestProductOptionsCanonicalCollectionBounds(t *testing.T) {
	options := make([]ProductOptionKeySet, 32)
	pairs := make([]ProductOptionKeyPair, 32)
	for i := range options {
		values := make([]string, 128)
		for j := range values {
			values[j] = fmt.Sprintf("v%d", j)
		}
		key := fmt.Sprintf("o%d", i)
		options[i] = ProductOptionKeySet{OptionKey: key, DataType: ProductOptionDataTypeChoice, ValueKeys: values}
		pairs[i] = ProductOptionKeyPair{OptionKey: key, ValueKey: "v0"}
	}
	resolved, _, err := ResolveProductVariantOptionKeys(options, pairs)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	options[0].ValueKeys = append(options[0].ValueKeys, "additional")
	_, _, err = EncodeProductOptionsCompatibility(options)
	require.Error(t, err, "aggregate choice count exceeds 4096")
	_, err = EncodeProductVariantOptions(append(pairs, ProductOptionKeyPair{OptionKey: "extra", ValueKey: "v0"}))
	require.Error(t, err)
	_, _, err = EncodeProductOptionsCompatibility(append(keyedOptionFixture(), options...))
	require.Error(t, err)
	tooManyChoices := ProductOptionKeySet{OptionKey: "color", DataType: ProductOptionDataTypeChoice}
	for i := 0; i < 257; i++ {
		tooManyChoices.ValueKeys = append(tooManyChoices.ValueKeys, fmt.Sprintf("v%d", i))
	}
	_, _, err = EncodeProductOptionsCompatibility([]ProductOptionKeySet{tooManyChoices})
	require.Error(t, err)
	_, err = EncodeProductVariantOptions([]ProductOptionKeyPair{{OptionKey: "a", ValueKey: strings.Repeat("a", 63)}})
	require.NoError(t, err)
}
