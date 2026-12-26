// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/health"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

const (
	// deletionBlockedRequeueDelay is the short bounded retry while blocking
	// dependents remain. Removal of a dependent raises no Collection event, so
	// this is the only wakeup; it never grows.
	deletionBlockedRequeueDelay = 2 * time.Second

	reasonDeletionBlocked = "DeletionBlocked"

	// blockedDeletionCode is the API extension code of a blocked final removal.
	blockedDeletionCode = "BLOCKING_DEPENDENTS_PRESENT"

	completeCollectionDeletionMutation = `mutation($input: CompleteCollectionDeletionInput!) { completeCollectionDeletion(input: $input) { id } }`
)

// ErrDeletionBlocked reports that final removal found blocking dependents.
var ErrDeletionBlocked = errors.New("collection: deletion blocked by dependents")

// CompletionClient completes foreground deletion of one exact Collection
// incarnation, identified by its Relay node ID and resource version. The API performs the fenced final blocker check, removes the
// controller's own finalizer only, drops the Collection-owned membership rows
// with the final removal and releases the fence. It is idempotent: replay after
// restart, for a removed Collection or for a new UID reusing the name, is safe.
// It returns types.ErrConflict for a stale incarnation or resource version and
// ErrDeletionBlocked while blocking dependents remain.
type CompletionClient interface {
	CompleteDeletion(ctx context.Context, namespace, name, resourceVersion, id string) error
}

// GraphQLCompletionClient calls the controller-only completeCollectionDeletion mutation.
type GraphQLCompletionClient struct{ client *graphqlclient.Client }

func NewGraphQLCompletionClient(client *graphqlclient.Client) *GraphQLCompletionClient {
	return &GraphQLCompletionClient{client: client}
}

func (c *GraphQLCompletionClient) CompleteDeletion(ctx context.Context, namespace, name, resourceVersion, id string) error {
	var response struct {
		CompleteCollectionDeletion struct {
			ID *string `json:"id"`
		} `json:"completeCollectionDeletion"`
	}
	err := c.client.Mutate(ctx, completeCollectionDeletionMutation, map[string]any{"input": map[string]any{
		"id": id, "namespace": namespace, "name": name, "resourceVersion": resourceVersion,
	}}, &response)
	var gqlErr *graphqlclient.Error
	if errors.As(err, &gqlErr) {
		switch code := gqlErr.Extensions["code"]; {
		case graphqlclient.IsConflictCode(code):
			return fmt.Errorf("collection completion: %w", types.ErrConflict)
		case code == blockedDeletionCode:
			return ErrDeletionBlocked
		}
	}
	return err
}

// isTerminating reports whether the controller's foreground-deletion
// finalizer governs a Collection that is going away.
func isTerminating(m Metadata) bool {
	return m.DeletionTimestamp != nil && slices.Contains(m.Finalizers, foregroundDeletionFinalizer)
}

// reconcileTerminating completes a terminating Collection. The mutation is the
// single idempotent step, so a restart at any point only replays it. A blocked
// removal records its state in status and retries after a short fixed delay;
// a conflict re-enters the queue so the next attempt observes fresh state.
func (r *Reconciler) reconcileTerminating(ctx context.Context, key types.WorkItemKey, current Resource) types.ReconcileResult {
	m := current.Metadata
	err := r.completion.CompleteDeletion(ctx, m.Namespace, m.Name, m.ResourceVersion, current.ID)
	switch {
	case err == nil:
		return types.ResultOK()
	case errors.Is(err, types.ErrConflict):
		health.ConflictRequeues.Add(context.Background(), 1, metric.WithAttributes(attribute.String("kind", key.Kind)))
		return types.ResultAfter(conflictRequeueDelay)
	case errors.Is(err, ErrDeletionBlocked):
		return r.recordDeletionBlocked(ctx, key, current)
	}
	return types.ResultTransient(fmt.Errorf("collection: complete deletion: %w", err))
}

func (r *Reconciler) recordDeletionBlocked(ctx context.Context, key types.WorkItemKey, current Resource) types.ReconcileResult {
	generation := current.Metadata.Generation
	ready := &status.Condition{
		Type: conditionReady, Status: statusFalse, ObservedGeneration: generation, LastTransitionTime: time.Now(),
		Reason: reasonDeletionBlocked, Message: "blocking dependents prevent final removal; retrying",
	}
	patch := &status.StatusPatch{
		ResourceVersion:    current.Metadata.ResourceVersion,
		ObservedGeneration: &generation,
		Conditions:         []*status.Condition{ready},
	}
	preserveLastTransitionTimes(patch.Conditions, current.Status.Conditions)
	observed := current.Status
	observed.ResourceVersion = current.Metadata.ResourceVersion
	observed.Conditions = nil
	for _, condition := range current.Status.Conditions {
		if condition != nil && condition.Type == conditionReady {
			observed.Conditions = append(observed.Conditions, condition)
		}
	}
	if !patch.IsNoOp(observed) {
		if err := r.status.Apply(ctx, key, patch); err != nil {
			if errors.Is(err, types.ErrConflict) {
				return types.ResultAfter(conflictRequeueDelay)
			}
			return types.ResultTransient(fmt.Errorf("collection: record blocked deletion: %w", err))
		}
	}
	return types.ResultAfter(deletionBlockedRequeueDelay)
}
