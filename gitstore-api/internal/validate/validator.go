// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/adrg/frontmatter"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	namespaceadmission "github.com/gitstore-dev/gitstore/api/internal/namespace"
	"github.com/go-playground/validator/v10"
	"gopkg.in/yaml.v3"
)

// Parser owns catalog frontmatter parsing and struct validation state.
type Parser struct {
	structValidator     *validator.Validate
	repositoryNamespace func() (string, error)
}

// WithRepositoryNamespace returns a request-scoped parser. The resolver must
// obtain the authoritative namespace from the owning repository, not input.
// The original parser and committed bytes are never changed.
func (p *Parser) WithRepositoryNamespace(resolve func() (string, error)) *Parser {
	return &Parser{structValidator: p.validator(), repositoryNamespace: resolve}
}

// NewParser creates a parser with a fresh struct validator.
func NewParser() *Parser {
	return &Parser{structValidator: validator.New()}
}

func (p *Parser) validator() *validator.Validate {
	if p == nil || p.structValidator == nil {
		return validator.New()
	}
	return p.structValidator
}

// ParsedResource is the result of ParseResource; exactly one resource pointer
// is set, matching the Kind field.
type ParsedResource struct {
	Kind             string
	Product          *catalog.ProductResource
	CategoryTaxonomy *catalog.CategoryTaxonomyResource
	Collection       *catalog.CollectionResource
	ProductVariant   *catalog.ProductVariantResource
	Namespace        *catalog.NamespaceResource
	File             *catalog.FileResource
	Repository       *catalog.RepositoryResource
	Translation      *catalog.TranslationResource
	RawSource        []byte `json:"-" yaml:"-"`
}

// ParseResource reads a Markdown document, extracts YAML frontmatter,
// dispatches on the kind field, validates the resource, and returns a
// ParsedResource.
func (p *Parser) ParseResource(r io.Reader) (*ParsedResource, []byte, error) {
	raw, err := readResourceSource(r)
	if err != nil {
		return nil, nil, err
	}

	if !bytes.HasPrefix(bytes.TrimLeftFunc(raw, unicode.IsSpace), []byte("---")) {
		return nil, raw, nil
	}

	if IsTranslationDocument(raw) {
		parsed, body, err := p.parseTranslation(raw)
		if err == nil && parsed != nil {
			parsed.RawSource = bytes.Clone(raw)
		}
		return parsed, body, err
	}

	fmRaw, err := extractFrontmatterBlock(raw)
	if err != nil {
		return nil, nil, err
	}

	effectiveNamespace, err := p.namespaceForManifest(fmRaw)
	if err != nil {
		return nil, nil, err
	}
	if err := preParseChecks(fmRaw, effectiveNamespace); err != nil {
		return nil, nil, err
	}

	// Extract the kind before struct binding.
	var kindProbe struct {
		Kind string `yaml:"kind"`
	}
	if err := yaml.Unmarshal(fmRaw, &kindProbe); err != nil {
		return nil, nil, fmt.Errorf("validate: malformed YAML: %w", err)
	}
	var optionSourceError error
	if kindProbe.Kind == "Product" || kindProbe.Kind == "ProductVariant" {
		optionSourceError = validateAuthoredOptionSource(fmRaw, kindProbe.Kind)
	}

	formats := []*frontmatter.Format{
		frontmatter.NewFormat("---", "---", yaml.Unmarshal),
	}

	switch kindProbe.Kind {
	case "Product":
		var res catalog.ProductResource
		body, err := frontmatter.Parse(bytes.NewReader(raw), &res, formats...)
		if err != nil {
			return nil, nil, fmt.Errorf("validate: parse frontmatter: %w", err)
		}
		if effectiveNamespace != "" {
			res.Metadata.Namespace = effectiveNamespace
		}
		var errs []error
		if optionSourceError != nil {
			errs = append(errs, optionSourceError)
		}
		if err := p.validator().Struct(res); err != nil {
			errs = append(errs, toFriendlyError(err))
		}
		if err := validateLabels(res.Metadata.Labels); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return nil, nil, errors.Join(errs...)
		}
		return &ParsedResource{Kind: "Product", Product: &res}, body, nil

	case "CategoryTaxonomy":
		var res catalog.CategoryTaxonomyResource
		body, err := frontmatter.Parse(bytes.NewReader(raw), &res, formats...)
		if err != nil {
			return nil, nil, fmt.Errorf("validate: parse frontmatter: %w", err)
		}
		if effectiveNamespace != "" {
			res.Metadata.Namespace = effectiveNamespace
		}
		var errs []error
		if err := p.validator().Struct(res); err != nil {
			errs = append(errs, toFriendlyError(err))
		}
		if err := validateCategorySpec(res.Metadata.Name, res.Spec); err != nil {
			errs = append(errs, err)
		}
		if err := validateLabels(res.Metadata.Labels); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return nil, nil, errors.Join(errs...)
		}
		return &ParsedResource{Kind: "CategoryTaxonomy", CategoryTaxonomy: &res}, body, nil

	case "Collection":
		var res catalog.CollectionResource
		body, err := frontmatter.Parse(bytes.NewReader(raw), &res, formats...)
		if err != nil {
			return nil, nil, fmt.Errorf("validate: parse frontmatter: %w", err)
		}
		if effectiveNamespace != "" {
			res.Metadata.Namespace = effectiveNamespace
		}
		var errs []error
		if err := p.validator().Struct(res); err != nil {
			errs = append(errs, toFriendlyError(err))
		}
		if err := validateLabels(res.Metadata.Labels); err != nil {
			errs = append(errs, err)
		}
		if err := validateCollectionSpec(res.Spec); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return nil, nil, errors.Join(errs...)
		}
		return &ParsedResource{Kind: "Collection", Collection: &res}, body, nil

	case "ProductVariant":
		var res catalog.ProductVariantResource
		body, err := frontmatter.Parse(bytes.NewReader(raw), &res, formats...)
		if err != nil {
			return nil, nil, fmt.Errorf("validate: parse frontmatter: %w", err)
		}
		if effectiveNamespace != "" {
			res.Metadata.Namespace = effectiveNamespace
		}
		var errs []error
		if optionSourceError != nil {
			errs = append(errs, optionSourceError)
		}
		if err := p.validator().Struct(res); err != nil {
			errs = append(errs, toFriendlyError(err))
		}
		if err := validateProductVariantSpec(res.Spec); err != nil {
			errs = append(errs, err)
		}
		if err := validateLabels(res.Metadata.Labels); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return nil, nil, errors.Join(errs...)
		}
		return &ParsedResource{Kind: "ProductVariant", ProductVariant: &res}, body, nil

	case "Namespace":
		var res catalog.NamespaceResource
		body, err := frontmatter.Parse(bytes.NewReader(raw), &res, formats...)
		if err != nil {
			return nil, nil, fmt.Errorf("validate: parse frontmatter: %w", err)
		}
		if effectiveNamespace != "" {
			res.Metadata.Namespace = effectiveNamespace
		}
		var errs []error
		if err := p.validator().Struct(res); err != nil {
			errs = append(errs, toFriendlyError(err))
		}
		if res.Metadata.Namespace != "" {
			errs = append(errs, fmt.Errorf("validate: metadata.namespace must not be set for Namespace resources"))
		}
		if err := namespaceadmission.ValidateIdentifier(res.Metadata.Name); err != nil {
			errs = append(errs, fmt.Errorf("validate: %w", err))
		}
		if err := validateLabels(res.Metadata.Labels); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return nil, nil, errors.Join(errs...)
		}
		return &ParsedResource{Kind: "Namespace", Namespace: &res}, body, nil

	case "Repository":
		var res catalog.RepositoryResource
		body, err := frontmatter.Parse(bytes.NewReader(raw), &res, formats...)
		if err != nil {
			return nil, nil, fmt.Errorf("validate: parse frontmatter: %w", err)
		}
		if effectiveNamespace != "" {
			res.Metadata.Namespace = effectiveNamespace
		}
		var errs []error
		if err := p.validator().Struct(res); err != nil {
			errs = append(errs, toFriendlyError(err))
		}
		if res.Metadata.Namespace == "" {
			errs = append(errs, fmt.Errorf("validate: metadata.namespace is required for Repository resources"))
		}
		if err := validateLabels(res.Metadata.Labels); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return nil, nil, errors.Join(errs...)
		}
		return &ParsedResource{Kind: "Repository", Repository: &res}, body, nil

	case "File":
		var res catalog.FileResource
		body, err := frontmatter.Parse(bytes.NewReader(raw), &res, formats...)
		if err != nil {
			return nil, nil, fmt.Errorf("validate: parse frontmatter: %w", err)
		}
		if effectiveNamespace != "" {
			res.Metadata.Namespace = effectiveNamespace
		}
		var errs []error
		if err := p.validator().Struct(res); err != nil {
			errs = append(errs, toFriendlyError(err))
		}
		if err := res.Spec.Validate(res.Metadata.Namespace); err != nil {
			errs = append(errs, err)
		}
		if err := validateLabels(res.Metadata.Labels); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return nil, nil, errors.Join(errs...)
		}
		return &ParsedResource{Kind: "File", File: &res}, body, nil

	default:
		return nil, nil, fmt.Errorf("validate: kind %q is not a recognized catalog resource type", kindProbe.Kind)
	}
}

// validStrategyTypes is the set of recognised pricing strategy type values.
var validStrategyTypes = map[string]struct{}{
	"fixed":          {},
	"fixedUnitPrice": {},
	"percentage":     {},
	"tiered":         {},
}

// validateProductVariantSpec enforces spec-level pre-receive rules for ProductVariant.
// These are stateless structural checks that do not require DB access.
func validateProductVariantSpec(spec catalog.ProductVariantSpec) error {
	if spec.SKU != "" && strings.TrimSpace(spec.SKU) == "" {
		return fmt.Errorf("validate: spec.sku must be empty or contain a non-whitespace character")
	}
	if spec.Inventory != nil {
		switch spec.Inventory.Policy {
		case "", "deny", "backorder":
			// valid
		default:
			return fmt.Errorf("validate: spec.inventory.policy must be one of deny, backorder, got %q", spec.Inventory.Policy)
		}
	}

	return ValidatePricingMoney(spec.Pricing)
}

// validateCategorySpec enforces spec-level rules for CategoryTaxonomy.
func validateCategorySpec(name string, spec catalog.CategoryTaxonomySpec) error {
	if spec.ParentRef != nil && spec.ParentRef.Name == name {
		return fmt.Errorf("validate: spec.parentRef.name must not reference the category itself")
	}
	return nil
}

// validateCollectionSpec enforces spec-level rules for Collection.
func validateCollectionSpec(spec catalog.CollectionSpec) error {
	if spec.Selector != nil {
		for i, expr := range spec.Selector.MatchExpressions {
			if (expr.Operator == "In" || expr.Operator == "NotIn") && len(expr.Values) == 0 {
				return fmt.Errorf("validate: spec.selector.matchExpressions[%d]: operator %q requires at least one value", i, expr.Operator)
			}
		}
	}
	return nil
}

// extractFrontmatterBlock returns the raw bytes between the opening and
// closing --- delimiters so they can be unmarshalled as a generic map.
func extractFrontmatterBlock(src []byte) ([]byte, error) {
	const delim = "---"
	_, rest, found := strings.Cut(string(src), delim)
	if !found {
		return nil, fmt.Errorf("validate: document does not use Kubernetes-style frontmatter (missing apiVersion); migration is not supported in alpha")
	}
	inner, _, ok := strings.Cut(rest, delim)
	if !ok {
		return nil, fmt.Errorf("validate: unclosed frontmatter block")
	}
	return []byte(inner), nil
}

// preParseChecks unmarshals the frontmatter block into a raw map and enforces
// rules that must fire before struct binding.
func preParseChecks(fmRaw []byte, repositoryNamespace string) error {
	var raw map[string]any
	if err := yaml.Unmarshal(fmRaw, &raw); err != nil {
		return fmt.Errorf("validate: malformed YAML: %w", err)
	}

	// Legacy format guard: apiVersion must be present.
	if _, ok := raw["apiVersion"]; !ok {
		return fmt.Errorf("validate: document does not use Kubernetes-style frontmatter (missing apiVersion); migration is not supported in alpha")
	}

	// spec block must be present.
	if _, ok := raw["spec"]; !ok {
		return fmt.Errorf("validate: spec is required")
	}
	if raw["kind"] == "ProductVariant" {
		spec, _ := raw["spec"].(map[string]any)
		if sku := spec["sku"]; sku != nil {
			if _, ok := sku.(string); !ok {
				return fmt.Errorf("validate: spec.sku must be a string or null")
			}
		}
		if err := validatePricingSourceFields(spec); err != nil {
			return err
		}
	}
	if raw["kind"] == "Collection" {
		// targetRef is a type descriptor; typed binding would silently drop
		// object-reference fields, so reject them from the raw document.
		spec, _ := raw["spec"].(map[string]any)
		if target, present := spec["targetRef"]; present {
			fields, ok := target.(map[string]any)
			if !ok {
				return fmt.Errorf("validate: spec.targetRef must be an object with apiVersion and kind")
			}
			for field := range fields {
				switch field {
				case "apiVersion", "kind":
				default:
					return fmt.Errorf("validate: unknown spec.targetRef field %q: targetRef declares a resource type and identifies no individual resource", field)
				}
			}
		}
	}
	if raw["kind"] == "File" {
		spec, _ := raw["spec"].(map[string]any)
		source, _ := spec["source"].(map[string]any)
		for field := range source {
			switch field {
			case "uri", "checksum", "credentialsRef":
			default:
				return fmt.Errorf("validate: unknown spec.source field %q", field)
			}
		}
		if ref, present := source["credentialsRef"]; present {
			if err := catalog.ValidateFileCredentialsInput(ref); err != nil {
				return err
			}
		}
	}

	// Check the raw value before string binding discards null/presence.
	kind, _ := raw["kind"].(string)
	meta, _ := raw["metadata"].(map[string]any)
	var namespace *string
	if value, present := meta["namespace"]; present && value != nil {
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("validate: metadata.namespace must be a string or null")
		}
		namespace = &text
	}
	if repositoryNamespace != "" && namespace == nil {
		if _, present := meta["namespace"]; !present {
			namespace = &repositoryNamespace
		}
	}
	if err := admission.ValidateNamespaceScope(kind, namespace); err != nil {
		return fmt.Errorf("validate: metadata.namespace %s: %s", err.Reason(), err.Error())
	}

	// Status is system-managed and written only through the status path; it
	// must never appear in an author-controlled Git manifest.
	if _, ok := raw["status"]; ok {
		return fmt.Errorf("validate: status is system-managed and must not be set by authors")
	}

	// Forbidden read-only metadata keys — collect all before returning (FR-008, FR-009).
	if meta, ok := raw["metadata"].(map[string]any); ok {
		readOnly := []string{"uid", "resourceVersion", "generation", "creationTimestamp", "revision", "ownerReferences", "finalizers"}
		var forbidden []string
		for _, field := range readOnly {
			if _, present := meta[field]; present {
				forbidden = append(forbidden, field)
			}
		}
		if len(forbidden) > 0 {
			msgs := make([]string, len(forbidden))
			for i, f := range forbidden {
				msgs[i] = fmt.Sprintf("validate: metadata.%s is read-only and must not be set by authors", f)
			}
			return fmt.Errorf("%s", strings.Join(msgs, "\n"))
		}
	}

	return nil
}

// Validate raw fields before typed binding can discard unsupported author input.
func validateAuthoredOptionSource(frontmatter []byte, kind string) error {
	var envelope struct {
		Spec map[string]any `yaml:"spec"`
	}
	if err := yaml.Unmarshal(frontmatter, &envelope); err != nil {
		return fmt.Errorf("validate: malformed spec: %w", err)
	}
	if envelope.Spec == nil {
		return nil
	}
	spec, err := json.Marshal(envelope.Spec)
	if err != nil {
		return fmt.Errorf("validate: invalid spec: %w", err)
	}
	if kind == "Product" {
		_, err = catalog.DecodeProductOptionKeySets(spec)
	} else {
		_, err = catalog.DecodeProductVariantOptionKeyPairs(spec)
	}
	if err != nil {
		return fmt.Errorf("validate: spec: %w", err)
	}
	return nil
}

// fieldPath converts a go-playground/validator StructNamespace to a dotted
// lowercase path relative to the root struct.
// e.g. "ProductResource.Spec.Media[0].FileRef.Name" → "spec.media[0].fileref.name"
func fieldPath(fe validator.FieldError) string {
	ns := fe.StructNamespace()
	// Strip the root struct name prefix (everything up to and including the first dot).
	if idx := strings.IndexByte(ns, '.'); idx >= 0 {
		ns = ns[idx+1:]
	}
	return strings.ToLower(ns)
}

// toFriendlyError converts go-playground/validator field errors into
// lower-case, user-readable messages that match the spec error format.
func toFriendlyError(err error) error {
	var ve validator.ValidationErrors
	if !errors.As(err, &ve) {
		return fmt.Errorf("validate: %w", err)
	}
	msgs := make([]string, 0, len(ve))
	for _, fe := range ve {
		path := fieldPath(fe)
		switch fe.Tag() {
		case "required":
			msgs = append(msgs, fmt.Sprintf("validate: %s is required", path))
		case "eq":
			msgs = append(msgs, fmt.Sprintf("validate: %s must be %q, got %q", path, fe.Param(), fe.Value()))
		case "max":
			msgs = append(msgs, fmt.Sprintf("validate: %s exceeds maximum length of %s characters", path, fe.Param()))
		default:
			msgs = append(msgs, fmt.Sprintf("validate: %s failed %s", path, fe.Tag()))
		}
	}
	return fmt.Errorf("%s", strings.Join(msgs, "; "))
}

// validateLabels enforces Kubernetes label key/value length conventions.
func ValidateLabels(labels map[string]string) error { return validateLabels(labels) }

func validateLabels(labels map[string]string) error {
	for k, v := range labels {
		// Key may have a prefix/name form: "prefix/name"
		prefix, name, hasSep := strings.Cut(k, "/")
		if hasSep {
			if len(prefix) > 253 {
				return fmt.Errorf("validate: label key prefix %q exceeds 253-character maximum", prefix)
			}
			if len(name) > 63 {
				return fmt.Errorf("validate: label key name segment %q exceeds 63-character maximum", name)
			}
		} else {
			if len(prefix) > 63 {
				return fmt.Errorf("validate: label key %q exceeds 63-character maximum", k)
			}
		}
		if len(v) > 63 {
			return fmt.Errorf("validate: label value for key %q exceeds 63-character maximum", k)
		}
	}
	return nil
}
