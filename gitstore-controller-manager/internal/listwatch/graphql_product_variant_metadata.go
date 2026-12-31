// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/productvariant"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

const pricingNamespacesPageQuery = `
query($after: String) {
  namespaces(first: 1, after: $after) {
    edges { node { metadata { name } } }
    pageInfo { hasNextPage endCursor }
  }
}`

const pricingVariantsPageQuery = `
query($namespace: String!, $first: Int!, $after: String) {
  resources: productVariants(namespace: $namespace, first: $first, after: $after) {
    edges { node { ` + targetMetadataFields + ` } }
    pageInfo { hasNextPage endCursor }
  }
}`

const pricingVariantLookupQuery = `
query($by: ProductVariantBy!) {
  productVariant(by: $by) { ` + targetMetadataFields + ` }
}`

const lifecycleVariantLookupQuery = `
query($by: ProductVariantBy!) {
  productVariant(by: $by) {
    id apiVersion kind
    metadata {
      name namespace resourceVersion generation revision deletionTimestamp
      ownerReferences { kind name uid }
    }
    spec { productRef { name } selectedOptions { optionKey valueKey } }
    status {
      observedGeneration lastAppliedRevision
      conditions { type status observedGeneration lastTransitionTime reason message }
    }
  }
}`

const lifecycleParentLookupQuery = `
query($by: ProductBy!) {
  product(by: $by) {
    id
    metadata { name namespace resourceVersion deletionTimestamp }
    spec { options { key inline { dataType values { key } } } }
  }
}`

type variantLifecycleMetadata struct {
	Name, Namespace, ResourceVersion, Revision string
	Generation                                 int64
	DeletionTimestamp                          *time.Time
	OwnerReferences                            *[]struct{ Kind, Name, UID string }
}

func (l *ProductVariantMetadataListWatcher) LifecycleVariant(ctx context.Context, key types.WorkItemKey) (productvariant.Variant, bool, error) {
	var result productvariant.Variant
	if key.Kind != "ProductVariant" {
		return result, false, errors.New("listwatch: invalid Variant lifecycle kind")
	}
	var node struct {
		ID, APIVersion, Kind string
		Metadata             variantLifecycleMetadata
		Spec                 *struct {
			ProductRef      *struct{ Name string }
			SelectedOptions *[]productvariant.Selection
		}
		Status status.ResourceStatus
	}
	found, err := l.lifecycleLookup(ctx, key, "productVariant", lifecycleVariantLookupQuery, &node)
	if err != nil || !found {
		return result, false, err
	}
	metadata := node.Metadata
	if node.ID == "" || node.Kind != "ProductVariant" || node.APIVersion != "catalog.gitstore.dev/v1beta1" ||
		metadata.Namespace != key.Namespace || metadata.Name != key.Name || metadata.ResourceVersion == "" || metadata.Generation < 1 ||
		metadata.OwnerReferences == nil || node.Spec == nil || node.Spec.ProductRef == nil ||
		node.Spec.ProductRef.Name == "" || node.Spec.SelectedOptions == nil {
		return result, false, errors.New("listwatch: incomplete Variant lifecycle response")
	}
	result = productvariant.Variant{ID: node.ID, Namespace: metadata.Namespace, Name: metadata.Name,
		ResourceVersion: metadata.ResourceVersion, Generation: metadata.Generation, Revision: metadata.Revision,
		DeletionTimestamp: metadata.DeletionTimestamp, ProductRefName: node.Spec.ProductRef.Name,
		SelectedOptions: *node.Spec.SelectedOptions, Status: node.Status}
	result.Status.ResourceVersion = metadata.ResourceVersion
	for _, owner := range *metadata.OwnerReferences {
		if owner.Kind == "Product" {
			if owner.UID == "" || owner.Name != result.ProductRefName || result.BoundProductID != "" {
				return productvariant.Variant{}, false, errors.New("listwatch: incoherent immutable Product binding")
			}
			result.BoundProductID = owner.UID
		}
	}
	for _, selection := range result.SelectedOptions {
		if selection.OptionKey == "" || selection.ValueKey == "" {
			return productvariant.Variant{}, false, errors.New("listwatch: incomplete Variant selection")
		}
	}
	return result, true, nil
}

func (l *ProductVariantMetadataListWatcher) LifecycleParent(ctx context.Context, key types.WorkItemKey) (productvariant.Parent, bool, error) {
	var result productvariant.Parent
	if key.Kind != "Product" {
		return result, false, errors.New("listwatch: invalid Variant parent kind")
	}
	var node struct {
		ID       string
		Metadata variantLifecycleMetadata
		Spec     *struct {
			Options *[]struct {
				Key    string
				Inline *struct {
					DataType string
					Values   *[]struct{ Key string }
				}
			}
		}
	}
	found, err := l.lifecycleLookup(ctx, key, "product", lifecycleParentLookupQuery, &node)
	if err != nil || !found {
		return result, false, err
	}
	metadata := node.Metadata
	if node.ID == "" || metadata.Namespace != key.Namespace || metadata.Name != key.Name ||
		metadata.ResourceVersion == "" || node.Spec == nil || node.Spec.Options == nil {
		return result, false, errors.New("listwatch: incomplete Variant parent response")
	}
	result = productvariant.Parent{ID: node.ID, Namespace: metadata.Namespace, Name: metadata.Name,
		ResourceVersion: metadata.ResourceVersion, DeletionTimestamp: metadata.DeletionTimestamp}
	for _, option := range *node.Spec.Options {
		if option.Key == "" || option.Inline == nil || option.Inline.DataType != "CHOICE" || option.Inline.Values == nil {
			return productvariant.Parent{}, false, errors.New("listwatch: incomplete parent option")
		}
		entry := productvariant.Option{Key: option.Key}
		for _, value := range *option.Inline.Values {
			entry.Choices = append(entry.Choices, value.Key)
		}
		result.Options = append(result.Options, entry)
	}
	return result, true, nil
}

func (l *ProductVariantMetadataListWatcher) lifecycleLookup(ctx context.Context, key types.WorkItemKey, field, query string, out any) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if l.client == nil || key.Namespace == "" || key.Name == "" || len(key.Namespace) > 512 || len(key.Name) > 512 {
		return false, errors.New("listwatch: invalid lifecycle lookup")
	}
	var response map[string]json.RawMessage
	by := map[string]any{"namespacePath": map[string]string{"namespace": key.Namespace, "name": key.Name}}
	if err := l.client.Query(ctx, query, map[string]any{"by": by}, &response); err != nil {
		var lookup *graphqlclient.Error
		if errors.As(err, &lookup) && lookup.Extensions["code"] == "NOT_FOUND" && len(lookup.Path) == 1 && lookup.Path[0] == field {
			return false, nil
		}
		return false, err
	}
	raw := bytes.TrimSpace(response[field])
	if len(raw) == 0 {
		return false, errors.New("listwatch: missing lifecycle lookup result")
	}
	if bytes.Equal(raw, []byte("null")) {
		return false, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return false, fmt.Errorf("listwatch: malformed lifecycle lookup: %w", err)
	}
	return true, nil
}

type pricingMetadataPageInfo struct {
	HasNextPage *bool   `json:"hasNextPage"`
	EndCursor   *string `json:"endCursor"`
}

func pricingMetadataNext(info *pricingMetadataPageInfo, after string) (string, bool, error) {
	if info == nil || info.HasNextPage == nil {
		return "", false, errors.New("listwatch: missing pricing metadata page info")
	}
	var prior *string
	if after != "" {
		prior = &after
	}
	next, err := nextListCursor(*info.HasNextPage, info.EndCursor, prior)
	if err != nil || next == nil {
		return "", false, err
	}
	return *next, true, nil
}

func (l *ProductVariantMetadataListWatcher) NextNamespace(ctx context.Context, after string) (productvariant.PricingNamespacePage, error) {
	var result productvariant.PricingNamespacePage
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if l.client == nil || len(after) > 4096 {
		return result, errors.New("listwatch: invalid pricing namespace request")
	}
	var response struct {
		Namespaces *struct {
			Edges []struct {
				Node *struct {
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
				} `json:"node"`
			} `json:"edges"`
			PageInfo *pricingMetadataPageInfo `json:"pageInfo"`
		} `json:"namespaces"`
	}
	variables := map[string]any{}
	if after != "" {
		variables["after"] = after
	}
	if err := l.client.Query(ctx, pricingNamespacesPageQuery, variables, &response); err != nil {
		return result, fmt.Errorf("listwatch: pricing namespaces: %w", err)
	}
	if response.Namespaces == nil || response.Namespaces.Edges == nil || len(response.Namespaces.Edges) > 1 {
		return result, errors.New("listwatch: missing or oversized pricing namespace page")
	}
	page := response.Namespaces
	next, more, err := pricingMetadataNext(page.PageInfo, after)
	if err != nil {
		return result, err
	}
	if len(page.Edges) == 1 {
		if page.Edges[0].Node == nil || page.Edges[0].Node.Metadata.Name == "" {
			return result, errors.New("listwatch: missing pricing namespace identity")
		}
		result.Namespace = page.Edges[0].Node.Metadata.Name
	}
	result.EndCursor, result.HasNextPage = next, more
	observeListPage(ctx, len(page.Edges))
	return result, nil
}

func (l *ProductVariantMetadataListWatcher) ListVariants(ctx context.Context, namespace, after string, limit int) (productvariant.PricingMetadataPage, error) {
	var result productvariant.PricingMetadataPage
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if l.client == nil || namespace == "" || len(namespace) > 512 || len(after) > 4096 || limit < 1 || limit > 250 {
		return result, errors.New("listwatch: invalid pricing metadata request")
	}
	first := min(limit, 100)
	variables := map[string]any{"namespace": namespace, "first": first}
	if after != "" {
		variables["after"] = after
	}
	var response struct {
		Resources *struct {
			Edges []struct {
				Node *TargetMetadataResource `json:"node"`
			} `json:"edges"`
			PageInfo *pricingMetadataPageInfo `json:"pageInfo"`
		} `json:"resources"`
	}
	if err := l.client.Query(ctx, pricingVariantsPageQuery, variables, &response); err != nil {
		return result, fmt.Errorf("listwatch: pricing variants: %w", err)
	}
	if response.Resources == nil || response.Resources.Edges == nil || len(response.Resources.Edges) > first {
		return result, errors.New("listwatch: missing or oversized pricing metadata page")
	}
	page := response.Resources
	next, more, err := pricingMetadataNext(page.PageInfo, after)
	if err != nil {
		return result, err
	}
	result.Items = make([]productvariant.PricingMetadata, 0, len(page.Edges))
	for _, edge := range page.Edges {
		if edge.Node == nil {
			return productvariant.PricingMetadataPage{}, errors.New("listwatch: missing pricing metadata identity")
		}
		actualNamespace, name, err := l.identity(*edge.Node)
		if err != nil {
			return productvariant.PricingMetadataPage{}, err
		}
		if actualNamespace != namespace {
			return productvariant.PricingMetadataPage{}, errors.New("listwatch: pricing metadata crossed namespace")
		}
		result.Items = append(result.Items, productvariant.PricingMetadata{ID: edge.Node.ID, Namespace: actualNamespace,
			Name: name, ResourceVersion: edge.Node.Metadata.ResourceVersion, Terminating: edge.Node.Metadata.DeletionTimestamp != nil})
	}
	result.EndCursor, result.HasNextPage = next, more
	observeListPage(ctx, len(page.Edges))
	return result, nil
}

// A null lookup is absence of an observable source, not a retirement certificate.
func (l *ProductVariantMetadataListWatcher) PricingMetadataByID(ctx context.Context, namespace, id string) (*productvariant.PricingMetadata, error) {
	if id == "" || len(id) > 512 {
		return nil, errors.New("listwatch: invalid opaque pricing Variant id")
	}
	return l.pricingMetadataLookup(ctx, map[string]any{"id": id}, namespace, "", id)
}

func (l *ProductVariantMetadataListWatcher) PricingMetadataByName(ctx context.Context, namespace, name string) (*productvariant.PricingMetadata, error) {
	if name == "" || len(name) > 512 {
		return nil, errors.New("listwatch: invalid pricing Variant name")
	}
	return l.pricingMetadataLookup(ctx, map[string]any{"namespacePath": map[string]any{"namespace": namespace, "name": name}}, namespace, name, "")
}

func (l *ProductVariantMetadataListWatcher) pricingMetadataLookup(ctx context.Context, by map[string]any, namespace, name, id string) (*productvariant.PricingMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l.client == nil || namespace == "" || len(namespace) > 512 {
		return nil, errors.New("listwatch: invalid pricing metadata lookup")
	}
	var response struct {
		ProductVariant json.RawMessage `json:"productVariant"`
	}
	if err := l.client.Query(ctx, pricingVariantLookupQuery, map[string]any{"by": by}, &response); err != nil {
		return nil, fmt.Errorf("listwatch: pricing Variant lookup: %w", err)
	}
	if len(response.ProductVariant) == 0 {
		return nil, errors.New("listwatch: missing pricing Variant lookup result")
	}
	if bytes.Equal(bytes.TrimSpace(response.ProductVariant), []byte("null")) {
		return nil, nil
	}
	var node TargetMetadataResource
	if err := json.Unmarshal(response.ProductVariant, &node); err != nil {
		return nil, fmt.Errorf("listwatch: decode pricing Variant metadata: %w", err)
	}
	actualNamespace, actualName, err := l.identity(node)
	if err != nil {
		return nil, err
	}
	if actualNamespace != namespace || name != "" && actualName != name || id != "" && node.ID != id {
		return nil, errors.New("listwatch: pricing Variant lookup identity mismatch")
	}
	return &productvariant.PricingMetadata{ID: node.ID, Namespace: actualNamespace, Name: actualName,
		ResourceVersion: node.Metadata.ResourceVersion, Terminating: node.Metadata.DeletionTimestamp != nil}, nil
}

var _ productvariant.PricingSweepSource = (*ProductVariantMetadataListWatcher)(nil)
