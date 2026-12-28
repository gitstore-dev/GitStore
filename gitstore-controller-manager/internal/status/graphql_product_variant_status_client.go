// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package status

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

const updateProductVariantStatusMutation = `
mutation($input: UpdateProductVariantStatusInput!) {
  updateProductVariantStatus(input: $input) {
    productVariant {
      id
      metadata { name namespace resourceVersion generation }
    }
  }
}`

type graphqlProductVariantStatusClient struct {
	client *graphqlclient.Client
}

type ProductVariantCompletionClient interface {
	Complete(context.Context, types.WorkItemKey, string, string) error
}

const completeProductVariantDeletionMutation = `mutation($input: CompleteProductVariantDeletionInput!) {
	completeProductVariantDeletion(input: $input) { id }
}`

func NewGraphQLProductVariantCompletionClient(client *graphqlclient.Client) ProductVariantCompletionClient {
	return &graphqlProductVariantStatusClient{client: client}
}

func (c *graphqlProductVariantStatusClient) Complete(ctx context.Context, key types.WorkItemKey, id, version string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.client == nil || key.Kind != "ProductVariant" || key.Namespace == "" || key.Name == "" || id == "" || version == "" {
		return errors.New("ProductVariant completion requires a client and exact identity/version")
	}
	var response struct {
		Completion *struct {
			ID string `json:"id"`
		} `json:"completeProductVariantDeletion"`
	}
	input := map[string]any{"id": id, "namespace": key.Namespace, "name": key.Name, "resourceVersion": version}
	if err := c.client.Mutate(ctx, completeProductVariantDeletionMutation, map[string]any{"input": input}, &response); err != nil {
		return statusMutationError("graphqlProductVariantCompletionClient", "completeProductVariantDeletion", err)
	}
	if response.Completion == nil || response.Completion.ID != id {
		return errors.New("ProductVariant completion response did not certify the exact retired ID")
	}
	return nil
}

// NewGraphQLProductVariantStatusClient writes guarded Variant status. StatusPatch.UID
// must be the opaque root id read from the API, not metadata.uid or a decoded UUID.
func NewGraphQLProductVariantStatusClient(client *graphqlclient.Client) StatusClient {
	return &graphqlProductVariantStatusClient{client: client}
}

func (c *graphqlProductVariantStatusClient) Apply(ctx context.Context, key types.WorkItemKey, patch *StatusPatch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	input, err := toProductVariantStatusInput(key, patch)
	if err != nil {
		return fmt.Errorf("graphqlProductVariantStatusClient: build input: %w", err)
	}
	if c.client == nil {
		return errors.New("graphqlProductVariantStatusClient: missing GraphQL client")
	}
	var response struct {
		UpdateProductVariantStatus *struct {
			ProductVariant *struct {
				ID       string `json:"id"`
				Metadata struct {
					Name, Namespace, ResourceVersion string
					Generation                       int64
				} `json:"metadata"`
			} `json:"productVariant"`
		} `json:"updateProductVariantStatus"`
	}
	if err := c.client.Mutate(ctx, updateProductVariantStatusMutation, map[string]any{"input": input}, &response); err != nil {
		return statusMutationError("graphqlProductVariantStatusClient", "updateProductVariantStatus", err)
	}
	if response.UpdateProductVariantStatus != nil {
		variant := response.UpdateProductVariantStatus.ProductVariant
		if variant != nil && variant.ID == patch.UID && variant.Metadata.Name == key.Name &&
			variant.Metadata.Namespace == key.Namespace && variant.Metadata.ResourceVersion != "" &&
			variant.Metadata.Generation > 0 &&
			(patch.ObservedGeneration == nil || variant.Metadata.Generation == *patch.ObservedGeneration) {
			return nil
		}
	}
	return errors.New("graphqlProductVariantStatusClient: incomplete or mismatched status response")
}

func toProductVariantStatusInput(key types.WorkItemKey, patch *StatusPatch) (map[string]any, error) {
	if key.Kind != "ProductVariant" || key.Namespace == "" || key.Name == "" ||
		patch == nil || patch.UID == "" || patch.ResourceVersion == "" {
		return nil, errors.New("exact Variant kind, namespace, name, opaque id and resourceVersion are required")
	}
	for _, condition := range patch.Conditions {
		if condition == nil {
			return nil, errors.New("nil Variant condition")
		}
		switch condition.Type {
		case "Ready", "ProductResolved", "OptionsAccepted":
		default:
			return nil, errors.New("condition is not owned by Variant lifecycle reconciliation")
		}
	}
	input, err := toStatusInput(key, patch)
	if err != nil {
		return nil, err
	}
	input["id"] = patch.UID
	if patch.Resolved != nil {
		resolved := input["resolved"].(map[string]any)
		if resolved == nil {
			input["resolved"] = map[string]any{"product": nil}
		}
		for field, value := range resolved {
			if field != "product" {
				return nil, errors.New("resolved field is not owned by Variant lifecycle reconciliation")
			}
			if value == nil {
				continue
			}
			product, ok := value.(map[string]any)
			if !ok || len(product) != 3 {
				return nil, errors.New("resolved Product requires name, opaque uid and resourceVersion")
			}
			for _, field := range []string{"name", "uid", "resourceVersion"} {
				if text, ok := product[field].(string); !ok || text == "" {
					return nil, errors.New("resolved Product requires name, opaque uid and resourceVersion")
				}
			}
		}
	}
	return input, nil
}
