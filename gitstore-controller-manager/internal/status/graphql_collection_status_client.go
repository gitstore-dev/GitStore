// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package status

import (
	"context"
	"fmt"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

const updateCollectionStatusMutation = `
mutation($input: UpdateCollectionStatusInput!) {
  updateCollectionStatus(input: $input) {
    collection { metadata { resourceVersion } }
  }
}`

type updateCollectionStatusResponse struct {
	UpdateCollectionStatus struct {
		Collection struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		} `json:"collection"`
	} `json:"updateCollectionStatus"`
}

// graphqlCollectionStatusClient satisfies StatusClient by issuing the
// updateCollectionStatus mutation through a graphqlclient.Client.
type graphqlCollectionStatusClient struct {
	client *graphqlclient.Client
}

// NewGraphQLCollectionStatusClient returns a StatusClient that writes
// Collection status via the updateCollectionStatus GraphQL mutation.
func NewGraphQLCollectionStatusClient(client *graphqlclient.Client) StatusClient {
	return &graphqlCollectionStatusClient{client: client}
}

func (c *graphqlCollectionStatusClient) Apply(ctx context.Context, key types.WorkItemKey, patch *StatusPatch) error {
	input, err := toStatusInput(key, patch)
	if err != nil {
		return fmt.Errorf("graphqlCollectionStatusClient: build input: %w", err)
	}

	var resp updateCollectionStatusResponse
	if err := c.client.Mutate(ctx, updateCollectionStatusMutation, map[string]any{"input": input}, &resp); err != nil {
		return statusMutationError("graphqlCollectionStatusClient", "updateCollectionStatus", err)
	}
	return nil
}
