// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package status

import (
	"context"
	"fmt"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

// CollectionMembershipPageSize is the page and batch bound of the membership
// API (datastore.CollectionMembershipPageMax).
const CollectionMembershipPageSize = 250

const (
	applyMembershipMutation = `
mutation($input: ApplyCollectionMembershipInput!) {
  applyCollectionMembership(input: $input) { rowsWritten }
}`
	membersQuery = `
query($namespace: String!, $name: String!, $after: String) {
  collection(by: {namespacePath: {namespace: $namespace, name: $name}}) {
    metadata { uid }
    products(first: 250, after: $after) {
      edges { node { metadata { uid } } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`
	currentVersionQuery = `
query($namespace: String!, $name: String!) {
  collection(by: {namespacePath: {namespace: $namespace, name: $name}}) {
    metadata { uid resourceVersion }
  }
}`
)

// CollectionMembershipClient reads and writes a Collection's membership
// through the controller-only membership mutations and Collection.products.
type CollectionMembershipClient struct {
	client *graphqlclient.Client
}

// NewGraphQLCollectionMembershipClient returns the GraphQL membership client.
func NewGraphQLCollectionMembershipClient(client *graphqlclient.Client) *CollectionMembershipClient {
	return &CollectionMembershipClient{client: client}
}

// AllocateAttempt allocates membership evaluation number attempt under the
// resourceVersion precondition and returns the new resourceVersion.
func (c *CollectionMembershipClient) AllocateAttempt(ctx context.Context, key types.WorkItemKey, resourceVersion string, attempt int64) (string, error) {
	input := map[string]any{"name": key.Name, "namespace": key.Namespace, "resourceVersion": resourceVersion, "membershipAttempt": attempt}
	var resp updateCollectionStatusResponse
	if err := c.client.Mutate(ctx, updateCollectionStatusMutation, map[string]any{"input": input}, &resp); err != nil {
		return "", statusMutationError("collectionMembershipClient", "updateCollectionStatus", err)
	}
	return resp.UpdateCollectionStatus.Collection.Metadata.ResourceVersion, nil
}

// ApplyMembership writes one batch (at most CollectionMembershipPageSize
// changes) for the allocated attempt and returns the rows written.
func (c *CollectionMembershipClient) ApplyMembership(ctx context.Context, key types.WorkItemKey, uid string, evaluation int64, add, remove []string) (int, error) {
	if add == nil {
		add = []string{}
	}
	if remove == nil {
		remove = []string{}
	}
	input := map[string]any{"namespace": key.Namespace, "name": key.Name, "uid": uid, "evaluation": evaluation, "add": add, "remove": remove}
	var resp struct {
		Apply struct {
			RowsWritten int `json:"rowsWritten"`
		} `json:"applyCollectionMembership"`
	}
	if err := c.client.Mutate(ctx, applyMembershipMutation, map[string]any{"input": input}, &resp); err != nil {
		return 0, statusMutationError("collectionMembershipClient", "applyCollectionMembership", err)
	}
	return resp.Apply.RowsWritten, nil
}

// VisitPublishedMembers pages the Product UIDs of the Collection's newest
// published evaluation, in the API's traversal order, and reports the UID of
// the Collection the pages belong to. Members whose Product no longer exists
// are not served by the API and are not visited.
func (c *CollectionMembershipClient) VisitPublishedMembers(ctx context.Context, key types.WorkItemKey, visit func(collectionUID string, productUIDs []string) error) error {
	var after *string
	for {
		vars := map[string]any{"namespace": key.Namespace, "name": key.Name}
		if after != nil {
			vars["after"] = *after
		}
		var resp struct {
			Collection *struct {
				Metadata struct {
					UID string `json:"uid"`
				} `json:"metadata"`
				Products struct {
					Edges []struct {
						Node struct {
							Metadata struct {
								UID string `json:"uid"`
							} `json:"metadata"`
						} `json:"node"`
					} `json:"edges"`
					PageInfo struct {
						HasNextPage bool    `json:"hasNextPage"`
						EndCursor   *string `json:"endCursor"`
					} `json:"pageInfo"`
				} `json:"products"`
			} `json:"collection"`
		}
		if err := c.client.Query(ctx, membersQuery, vars, &resp); err != nil {
			return statusMutationError("collectionMembershipClient", "Collection.products", err)
		}
		if resp.Collection == nil {
			return fmt.Errorf("collectionMembershipClient: %w", types.ErrNotFound)
		}
		uids := make([]string, 0, len(resp.Collection.Products.Edges))
		for _, edge := range resp.Collection.Products.Edges {
			uids = append(uids, edge.Node.Metadata.UID)
		}
		if err := visit(resp.Collection.Metadata.UID, uids); err != nil {
			return err
		}
		page := resp.Collection.Products.PageInfo
		if !page.HasNextPage || page.EndCursor == nil {
			return nil
		}
		after = page.EndCursor
	}
}

// CurrentResourceVersion reads the Collection's live resourceVersion, which
// applying membership batches advances (rollback progress is recorded in
// status), so a publication needs a fresh precondition.
func (c *CollectionMembershipClient) CurrentResourceVersion(ctx context.Context, key types.WorkItemKey) (string, error) {
	var resp struct {
		Collection *struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		} `json:"collection"`
	}
	vars := map[string]any{"namespace": key.Namespace, "name": key.Name}
	if err := c.client.Query(ctx, currentVersionQuery, vars, &resp); err != nil {
		return "", statusMutationError("collectionMembershipClient", "collection", err)
	}
	if resp.Collection == nil {
		return "", fmt.Errorf("collectionMembershipClient: %w", types.ErrNotFound)
	}
	return resp.Collection.Metadata.ResourceVersion, nil
}
