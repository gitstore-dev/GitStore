// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/translation"
	"github.com/stretchr/testify/require"
)

func TestTranslationRelatedDefinitionBoundaries(t *testing.T) {
	product := ProductSpec{Title: "Tee", Options: []ProductOptionDefinition{
		{Key: "size", Inline: InlineChoiceDefinition{Title: "Size", DataType: ProductOptionDataTypeChoice,
			Values: []ChoiceValueDefinition{{Key: "s", Title: "Small"}, {Key: "m", Title: "Medium"}}}},
	}}
	variant := ProductVariantSpec{Title: "Medium tee", SKU: "tee-m",
		ProductRef:      &ObjectReference{Kind: "Product", Name: "tee"},
		SelectedOptions: []SelectedOptionDefinition{{OptionKey: "size", ValueKey: "m"}}}
	before, err := json.Marshal([]any{product, variant})
	require.NoError(t, err)

	target := map[string]any{"title": product.Title, "options": []any{
		map[string]any{"key": product.Options[0].Key, "inline": map[string]any{"title": product.Options[0].Inline.Title,
			"dataType": "Choice", "values": []any{map[string]any{"key": "m", "title": "Medium"}}}},
	}}
	paths, err := translation.ValidateFields("catalog.gitstore.dev/v1beta1", "Product", target,
		[]translation.Patch{{FieldPath: "spec.options{size}.inline.title", Translation: "Groesse"},
			{FieldPath: "spec.options{size}.inline.values{m}.title", Translation: "Mittel"}}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"spec.options{size}.inline.title", "spec.options{size}.inline.values{m}.title"}, paths)

	for _, path := range []string{
		"spec.options{size}.values{m}.title",
		"spec.options{size}.title",
		"spec.options{size}.definitionRef.values{m}.title",
	} {
		t.Run(path, func(t *testing.T) {
			paths, err := translation.ValidateFields("catalog.gitstore.dev/v1beta1", "Product", target,
				[]translation.Patch{{FieldPath: path, Translation: "Mittel"}}, nil)
			require.Error(t, err)
			require.Nil(t, paths)
		})
	}

	extracted := map[string]any{"title": product.Title, "options": []any{
		map[string]any{"key": "size", "definitionRef": map[string]any{"name": "garment-size"}},
	}}
	paths, err = translation.ValidateFields("catalog.gitstore.dev/v1beta1", "Product", extracted,
		[]translation.Patch{{FieldPath: "spec.options{size}.inline.title", Translation: "Groesse"}}, nil)
	require.Error(t, err, "extraction cannot silently follow a shared definition")
	require.Nil(t, paths)

	for _, uid := range []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"} {
		spec := translation.Spec{Locale: "de-DE", TargetRef: translation.Reference{
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "AttributeDefinition", Name: "garment-size", UID: uid,
		}, Patches: []translation.Patch{{FieldPath: "spec.values{m}.title", Translation: "Mittel"}}}
		var issue *translation.Error
		require.True(t, errors.As(translation.ValidateSpec(spec, "shop", nil), &issue))
		require.Equal(t, "UnsupportedTarget", issue.Reason, "explicit defining-UID retargeting does not activate a deferred kind")
		require.Equal(t, uid, spec.TargetRef.UID)
	}

	after, err := json.Marshal([]any{product, variant})
	require.NoError(t, err)
	require.Equal(t, before, after, "validation must not alter source, canonical option values or variant selections")
}

func TestKeyedOptionPresentationChangesMaterialNotCompatibility(t *testing.T) {
	product := ProductSpec{Title: "Tee", Options: []ProductOptionDefinition{
		{Key: "size", Inline: InlineChoiceDefinition{Title: "Size", DataType: ProductOptionDataTypeChoice,
			Values: []ChoiceValueDefinition{{Key: "m", Title: "Medium"}}}},
	}}
	fingerprints := func() (string, string) {
		t.Helper()
		raw, err := json.Marshal(product)
		require.NoError(t, err)
		keys, err := DecodeProductOptionKeySets(raw)
		require.NoError(t, err)
		_, compatibility, err := EncodeProductOptionsCompatibility(keys)
		require.NoError(t, err)
		material, err := translation.TargetContentDigest(t.Context(), "catalog.gitstore.dev/v1beta1", "Product", raw, "Body")
		require.NoError(t, err)
		return compatibility, material
	}
	compatibility, material := fingerprints()
	product.Options[0].Inline.Title = "Garment size"
	product.Options[0].Inline.Values[0].Title = "Medium fit"
	updatedCompatibility, updatedMaterial := fingerprints()
	require.Equal(t, compatibility, updatedCompatibility)
	require.NotEqual(t, material, updatedMaterial, "Translation evidence must change even when claim identity does not")
	product.Options[0].Key = "garment-size"
	renamedCompatibility, renamedMaterial := fingerprints()
	require.NotEqual(t, updatedCompatibility, renamedCompatibility)
	require.NotEqual(t, updatedMaterial, renamedMaterial)
}
