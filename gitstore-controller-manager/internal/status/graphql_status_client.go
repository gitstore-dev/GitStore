// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

// ErrMembershipRollbackPending reports that publishing an evaluation waits for
// the server-side rollback of an abandoned earlier attempt; applying another
// (possibly empty) membership batch of the same attempt continues it.
var ErrMembershipRollbackPending = errors.New("membership rollback of abandoned attempts is pending")

const graphQLDateTimeLayout = "2006-01-02T15:04:05.000Z07:00"

const updateCategoryStatusMutation = `
mutation($input: UpdateCategoryStatusInput!) {
  updateCategoryStatus(input: $input) {
    category { metadata { resourceVersion } }
  }
}`

type updateCategoryStatusResponse struct {
	UpdateCategoryStatus struct {
		Category *struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		} `json:"category"`
	} `json:"updateCategoryStatus"`
}

// graphqlStatusClient satisfies StatusClient by issuing the updateCategoryStatus
// mutation (spec 040's status-subresource contract) through a graphqlclient.Client.
type graphqlStatusClient struct {
	client *graphqlclient.Client
}

// NewGraphQLStatusClient returns a StatusClient that writes CategoryTaxonomy
// status via the updateCategoryStatus GraphQL mutation.
func NewGraphQLStatusClient(client *graphqlclient.Client) StatusClient {
	return &graphqlStatusClient{client: client}
}

// Apply issues updateCategoryStatus for key using patch. A non-null conflict
// in the response maps to types.ErrConflict. A NOT_FOUND-extension GraphQL
// error maps to types.ErrNotFound. Any other GraphQL error (including
// FORBIDDEN) is returned wrapped, without a sentinel.
func (c *graphqlStatusClient) Apply(ctx context.Context, key types.WorkItemKey, patch *StatusPatch) error {
	input, err := toStatusInput(key, patch)
	if err != nil {
		return fmt.Errorf("graphqlStatusClient: build input: %w", err)
	}

	var resp updateCategoryStatusResponse
	if err := c.client.Mutate(ctx, updateCategoryStatusMutation, map[string]any{"input": input}, &resp); err != nil {
		return statusMutationError("graphqlStatusClient", "updateCategoryStatus", err)
	}
	return nil
}

func statusMutationError(clientName, operation string, err error) error {
	var gqlErr *graphqlclient.Error
	if errors.As(err, &gqlErr) {
		switch {
		case gqlErr.Extensions["code"] == "NOT_FOUND":
			return fmt.Errorf("%s: %w: %w", clientName, types.ErrNotFound, err)
		case gqlErr.Extensions["code"] == "FAILED_PRECONDITION" && gqlErr.Extensions["reason"] == "MEMBERSHIP_ROLLBACK_PENDING":
			return fmt.Errorf("%s: %w: %w", clientName, ErrMembershipRollbackPending, err)
		case graphqlclient.IsConflictCode(gqlErr.Extensions["code"]):
			return fmt.Errorf("%s: %w: current resourceVersion %q: %w", clientName, types.ErrConflict, conflictResourceVersion(gqlErr.Extensions), err)
		}
	}
	return fmt.Errorf("%s: %s: %w", clientName, operation, err)
}

func toStatusInput(key types.WorkItemKey, patch *StatusPatch) (map[string]any, error) {
	input := map[string]any{
		"name":            key.Name,
		"namespace":       key.Namespace,
		"resourceVersion": patch.ResourceVersion,
	}
	if patch.ObservedGeneration != nil {
		input["observedGeneration"] = *patch.ObservedGeneration
	}
	if patch.LastAppliedRevision != nil {
		input["lastAppliedRevision"] = *patch.LastAppliedRevision
	}
	if patch.Conditions != nil {
		input["conditions"] = ToConditionInputs(patch.Conditions)
	}
	if patch.Resolved != nil {
		var resolved map[string]any
		if err := json.Unmarshal(patch.Resolved, &resolved); err != nil {
			return nil, fmt.Errorf("unmarshal patch.Resolved: %w", err)
		}
		input["resolved"] = resolved
	}
	return input, nil
}

func ToConditionInputs(conditions []*Condition) []map[string]any {
	out := make([]map[string]any, 0, len(conditions))
	for _, c := range conditions {
		out = append(out, map[string]any{
			"type":               c.Type,
			"status":             c.Status,
			"observedGeneration": c.ObservedGeneration,
			"lastTransitionTime": c.LastTransitionTime.Format(graphQLDateTimeLayout),
			"reason":             c.Reason,
			"message":            c.Message,
		})
	}
	return out
}
