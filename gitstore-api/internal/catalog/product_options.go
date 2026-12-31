// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

type ProductOptionDataType string

const ProductOptionDataTypeChoice ProductOptionDataType = "Choice"

const (
	maxProductOptionBindings          = 32
	maxProductOptionChoices           = 256
	maxProductTotalChoices            = 4096
	productVariantOptionsDomain       = "product-variant-options-v2"
	productOptionsCompatibilityDomain = "product-options-compatibility-v1"
)

// Key snapshots exclude presentation and transport details.
type ProductOptionKeySet struct {
	OptionKey string
	DataType  ProductOptionDataType
	ValueKeys []string
}

type ProductOptionKeyPair struct {
	OptionKey string
	ValueKey  string
}

type CanonicalProductVariantOptions struct {
	Bytes []byte
	Hash  string
}

func DecodeProductOptionKeySets(spec json.RawMessage) ([]ProductOptionKeySet, error) {
	raw, err := productOptionSourceField(spec, "options")
	if err != nil || raw == nil {
		return nil, err
	}
	bindings, err := productOptionSourceArray(raw, maxProductOptionBindings)
	if err != nil {
		return nil, err
	}
	var options []ProductOptionKeySet
	total := 0
	for _, binding := range bindings {
		fields, err := productOptionSourceObject(binding, "key", "inline")
		if err != nil {
			return nil, err
		}
		var key string
		if err := json.Unmarshal(fields["key"], &key); err != nil {
			return nil, fmt.Errorf("product options: invalid binding key")
		}
		inline, err := productOptionSourceObject(fields["inline"], "title", "dataType", "values")
		if err != nil {
			return nil, err
		}
		if !validProductOptionTitle(inline["title"]) {
			return nil, fmt.Errorf("product options: invalid inline title")
		}
		var dataType ProductOptionDataType
		if err := json.Unmarshal(inline["dataType"], &dataType); err != nil {
			return nil, fmt.Errorf("product options: invalid inline data type")
		}
		choices, err := productOptionSourceArray(inline["values"], maxProductOptionChoices)
		if err != nil {
			return nil, err
		}
		total += len(choices)
		if total > maxProductTotalChoices {
			return nil, fmt.Errorf("product options: too many total choices")
		}
		option := ProductOptionKeySet{OptionKey: key, DataType: dataType}
		for _, choice := range choices {
			fields, err := productOptionSourceObject(choice, "key", "title")
			if err != nil {
				return nil, err
			}
			var value string
			if err := json.Unmarshal(fields["key"], &value); err != nil || !validProductOptionTitle(fields["title"]) {
				return nil, fmt.Errorf("product options: invalid choice key or title")
			}
			option.ValueKeys = append(option.ValueKeys, value)
		}
		options = append(options, option)
	}
	if _, _, err := EncodeProductOptionsCompatibility(options); err != nil {
		return nil, err
	}
	return options, nil
}

func DecodeProductVariantOptionKeyPairs(spec json.RawMessage) ([]ProductOptionKeyPair, error) {
	raw, err := productOptionSourceField(spec, "selectedOptions")
	if err != nil || raw == nil {
		return nil, err
	}
	selected, err := productOptionSourceArray(raw, maxProductOptionBindings)
	if err != nil {
		return nil, err
	}
	var pairs []ProductOptionKeyPair
	for _, selection := range selected {
		fields, err := productOptionSourceObject(selection, "optionKey", "valueKey")
		if err != nil {
			return nil, err
		}
		var pair ProductOptionKeyPair
		if json.Unmarshal(fields["optionKey"], &pair.OptionKey) != nil || json.Unmarshal(fields["valueKey"], &pair.ValueKey) != nil {
			return nil, fmt.Errorf("product options: invalid selected key type")
		}
		pairs = append(pairs, pair)
	}
	if _, err := EncodeProductVariantOptions(pairs); err != nil {
		return nil, err
	}
	return pairs, nil
}

func EncodeProductVariantOptions(pairs []ProductOptionKeyPair) (*CanonicalProductVariantOptions, error) {
	if len(pairs) > maxProductOptionBindings {
		return nil, fmt.Errorf("product options: too many selections")
	}
	sorted := slices.Clone(pairs)
	for _, pair := range sorted {
		if !validProductOptionKey(pair.OptionKey) || !validProductOptionKey(pair.ValueKey) {
			return nil, fmt.Errorf("product options: invalid selection key")
		}
	}
	slices.SortFunc(sorted, func(a, b ProductOptionKeyPair) int { return strings.Compare(a.OptionKey, b.OptionKey) })
	canonical := appendProductOptionText(nil, productVariantOptionsDomain)
	canonical = binary.BigEndian.AppendUint32(canonical, uint32(len(sorted)))
	for i, pair := range sorted {
		if i > 0 && sorted[i-1].OptionKey == pair.OptionKey {
			return nil, fmt.Errorf("product options: repeated selection key")
		}
		canonical = appendProductOptionText(canonical, pair.OptionKey)
		canonical = appendProductOptionText(canonical, pair.ValueKey)
	}
	return &CanonicalProductVariantOptions{Bytes: canonical, Hash: productOptionDigest(canonical)}, nil
}

func EncodeProductOptionsCompatibility(options []ProductOptionKeySet) ([]byte, string, error) {
	if len(options) > maxProductOptionBindings {
		return nil, "", fmt.Errorf("product options: too many bindings")
	}
	sorted := slices.Clone(options)
	total := 0
	for i, option := range sorted {
		total += len(option.ValueKeys)
		if !validProductOptionKey(option.OptionKey) || option.DataType != ProductOptionDataTypeChoice ||
			len(option.ValueKeys) > maxProductOptionChoices || total > maxProductTotalChoices {
			return nil, "", fmt.Errorf("product options: invalid binding or choice bounds")
		}
		values := slices.Clone(option.ValueKeys)
		slices.Sort(values)
		for j, value := range values {
			if !validProductOptionKey(value) || (j > 0 && values[j-1] == value) {
				return nil, "", fmt.Errorf("product options: invalid or repeated choice key")
			}
		}
		sorted[i].ValueKeys = values
	}
	slices.SortFunc(sorted, func(a, b ProductOptionKeySet) int { return strings.Compare(a.OptionKey, b.OptionKey) })
	canonical := appendProductOptionText(nil, productOptionsCompatibilityDomain)
	canonical = binary.BigEndian.AppendUint32(canonical, uint32(len(sorted)))
	for i, option := range sorted {
		if i > 0 && sorted[i-1].OptionKey == option.OptionKey {
			return nil, "", fmt.Errorf("product options: repeated binding key")
		}
		canonical = appendProductOptionText(canonical, option.OptionKey)
		canonical = appendProductOptionText(canonical, string(ProductOptionDataTypeChoice))
		canonical = binary.BigEndian.AppendUint32(canonical, uint32(len(option.ValueKeys)))
		for _, value := range option.ValueKeys {
			canonical = appendProductOptionText(canonical, value)
		}
	}
	return canonical, productOptionDigest(canonical), nil
}

// Completeness is evaluated only against supplied verified parent keys. No-axis
// and incomplete results carry no combination; this is not a readiness policy.
func ResolveProductVariantOptionKeys(options []ProductOptionKeySet, pairs []ProductOptionKeyPair) (*CanonicalProductVariantOptions, string, error) {
	_, digest, err := EncodeProductOptionsCompatibility(options)
	if err != nil {
		return nil, "", err
	}
	combination, err := EncodeProductVariantOptions(pairs)
	if err != nil {
		return nil, "", err
	}
	for _, pair := range pairs {
		index := slices.IndexFunc(options, func(option ProductOptionKeySet) bool { return option.OptionKey == pair.OptionKey })
		if index == -1 || !slices.Contains(options[index].ValueKeys, pair.ValueKey) {
			return nil, "", fmt.Errorf("product options: selection is not offered")
		}
	}
	if len(options) == 0 || len(pairs) != len(options) {
		return nil, digest, nil
	}
	return combination, digest, nil
}

func DecodeCanonicalProductVariantOptions(canonical []byte, hash string) ([]ProductOptionKeyPair, error) {
	if len(canonical) > 4+len(productVariantOptionsDomain)+4+maxProductOptionBindings*(8+2*63) {
		return nil, fmt.Errorf("product options: oversized canonical combination")
	}
	remaining := canonical
	readCount := func() (uint32, error) {
		if len(remaining) < 4 {
			return 0, fmt.Errorf("product options: truncated canonical count")
		}
		count := binary.BigEndian.Uint32(remaining[:4])
		remaining = remaining[4:]
		return count, nil
	}
	readText := func() (string, error) {
		size, err := readCount()
		if err != nil || uint64(size) > uint64(len(remaining)) {
			return "", fmt.Errorf("product options: truncated canonical text")
		}
		text := string(remaining[:size])
		remaining = remaining[size:]
		return text, nil
	}
	domain, err := readText()
	if err != nil || domain != productVariantOptionsDomain {
		return nil, fmt.Errorf("product options: unknown canonical domain")
	}
	count, err := readCount()
	if err != nil || count > maxProductOptionBindings {
		return nil, fmt.Errorf("product options: invalid canonical pair count")
	}
	pairs := make([]ProductOptionKeyPair, count)
	for i := range pairs {
		key, err := readText()
		if err != nil {
			return nil, err
		}
		value, err := readText()
		if err != nil {
			return nil, err
		}
		pairs[i] = ProductOptionKeyPair{OptionKey: key, ValueKey: value}
	}
	encoded, err := EncodeProductVariantOptions(pairs)
	if err != nil || len(remaining) != 0 || !bytes.Equal(encoded.Bytes, canonical) || encoded.Hash != hash {
		return nil, fmt.Errorf("product options: noncanonical combination or hash mismatch")
	}
	return pairs, nil
}

func validProductOptionKey(key string) bool {
	if len(key) == 0 || len(key) > 63 || key[0] == '-' || key[len(key)-1] == '-' {
		return false
	}
	for i := range key {
		c := key[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func appendProductOptionText(canonical []byte, text string) []byte {
	canonical = binary.BigEndian.AppendUint32(canonical, uint32(len(text)))
	return append(canonical, text...)
}

func productOptionDigest(canonical []byte) string {
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}

func productOptionSourceField(spec json.RawMessage, field string) (json.RawMessage, error) {
	fields, err := productOptionSourceObject(spec)
	if err != nil {
		return nil, err
	}
	for key := range fields {
		if key != field && strings.EqualFold(key, field) {
			return nil, fmt.Errorf("product options: field names are case-sensitive")
		}
	}
	return fields[field], nil
}

func productOptionSourceObject(raw json.RawMessage, required ...string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("product options: invalid UTF-8 source")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("product options: expected source object")
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("product options: malformed source object")
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("product options: invalid source field")
		}
		if _, exists := fields[key]; exists || (len(required) != 0 && !slices.Contains(required, key)) {
			return nil, fmt.Errorf("product options: repeated or unsupported source field")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("product options: malformed source value")
		}
		fields[key] = value
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return nil, fmt.Errorf("product options: unterminated source object")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("product options: trailing source content")
	}
	for _, key := range required {
		if _, exists := fields[key]; !exists {
			return nil, fmt.Errorf("product options: missing required source field")
		}
	}
	return fields, nil
}

func productOptionSourceArray(raw json.RawMessage, limit int) ([]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, fmt.Errorf("product options: expected source array")
	}
	var items []json.RawMessage
	for decoder.More() {
		if len(items) == limit {
			return nil, fmt.Errorf("product options: source array exceeds bound")
		}
		var item json.RawMessage
		if err := decoder.Decode(&item); err != nil {
			return nil, fmt.Errorf("product options: malformed source array member")
		}
		items = append(items, item)
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim(']') {
		return nil, fmt.Errorf("product options: unterminated source array")
	}
	return items, nil
}

func validProductOptionTitle(raw json.RawMessage) bool {
	var title string
	return json.Unmarshal(raw, &title) == nil && strings.TrimSpace(title) != "" && utf8.RuneCountInString(title) <= 200
}
