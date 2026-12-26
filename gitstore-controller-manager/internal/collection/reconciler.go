// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/health"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

const (
	conditionMembersResolved = "MembersResolved"
	conditionReady           = "Ready"
	conditionAdmission       = "AdmissionAccepted"

	// statusTrue/statusFalse match the GraphQL ConditionStatus wire enum.
	statusTrue  = "TRUE"
	statusFalse = "FALSE"

	foregroundDeletionFinalizer = "gitstore.dev/foreground-deletion"
	conflictRequeueDelay        = 100 * time.Millisecond
)

// ProductSource enumerates the controller's durable Product observation for one
// namespace. It must return an error (never a partial visit) while that
// observation is not complete, so an incomplete result cannot be published.
type ProductSource interface {
	VisitProducts(ctx context.Context, namespace string, visit func(labels map[string]string, terminating bool) error) error
}

// Reconciler evaluates one Collection per work item and publishes the complete
// member count and conditions through the guarded status write.
type Reconciler struct {
	lookup   cache.LookupFunc[Resource]
	products ProductSource
	status   status.StatusClient
	// completion finalizes a terminating Collection; see CompletionClient.
	completion CompletionClient
}

var _ types.Reconciler = (*Reconciler)(nil)

func NewReconcilerWithLookup(lookup cache.LookupFunc[Resource], products ProductSource, statusClient status.StatusClient, completion CompletionClient) *Reconciler {
	return &Reconciler{lookup: lookup, products: products, status: statusClient, completion: completion}
}

type resolvedStatus struct {
	MemberCount int64 `json:"memberCount"`
}

func (r *Reconciler) Reconcile(ctx context.Context, key types.WorkItemKey) types.ReconcileResult {
	current, ok, err := r.lookup(ctx, key)
	if err != nil {
		return types.ResultTransient(fmt.Errorf("collection: read projection: %w", err))
	}
	if !ok {
		return types.ResultOK()
	}
	// A stale evaluation must not touch a Collection that is going away:
	// termination only runs the deletion lifecycle.
	if isTerminating(current.Metadata) {
		return r.reconcileTerminating(ctx, key, current)
	}
	if current.Metadata.DeletionTimestamp != nil || slices.Contains(current.Metadata.Finalizers, foregroundDeletionFinalizer) {
		return types.ResultOK()
	}

	var count int64
	if current.Spec.Selector != nil {
		err := r.products.VisitProducts(ctx, current.Metadata.Namespace, func(labels map[string]string, terminating bool) error {
			if !terminating && current.Spec.Selector.Matches(labels) {
				count++
			}
			return nil
		})
		if err != nil {
			return types.ResultTransient(fmt.Errorf("collection: evaluate membership: %w", err))
		}
	}
	resolved, err := json.Marshal(resolvedStatus{MemberCount: count})
	if err != nil {
		return types.ResultTransient(err)
	}

	generation := current.Metadata.Generation
	admitted := conditionStatus(current.Status.Conditions, conditionAdmission) == statusTrue
	ready := statusFalse
	readyReason, readyMessage := "NotAdmitted", "the Collection revision has not been admitted"
	if admitted {
		ready, readyReason, readyMessage = statusTrue, "Ready", ""
	}
	conditions := []*status.Condition{
		{Type: conditionMembersResolved, Status: statusTrue, ObservedGeneration: generation, LastTransitionTime: time.Now(),
			Reason: "Evaluated", Message: fmt.Sprintf("%d matching Products", count)},
		{Type: conditionReady, Status: ready, ObservedGeneration: generation, LastTransitionTime: time.Now(),
			Reason: readyReason, Message: readyMessage},
	}
	preserveLastTransitionTimes(conditions, current.Status.Conditions)

	patch := &status.StatusPatch{
		ResourceVersion:    current.Metadata.ResourceVersion,
		ObservedGeneration: &generation,
		Conditions:         conditions,
		Resolved:           resolved,
	}
	// The API returns every condition, including admission-owned ones; only
	// the controller's own conditions are comparable with this patch.
	observed := current.Status
	observed.ResourceVersion = current.Metadata.ResourceVersion
	observed.Conditions = ownedConditions(current.Status.Conditions)
	if patch.IsNoOp(observed) {
		return types.ResultOK()
	}
	if err := r.status.Apply(ctx, key, patch); err != nil {
		if errors.Is(err, types.ErrConflict) {
			health.ConflictRequeues.Add(context.Background(), 1, metric.WithAttributes(attribute.String("kind", key.Kind)))
			return types.ResultAfter(conflictRequeueDelay)
		}
		return types.ResultTransient(err)
	}
	return types.ResultOK()
}

func ownedConditions(conditions []*status.Condition) []*status.Condition {
	var owned []*status.Condition
	for _, condition := range conditions {
		if condition != nil && (condition.Type == conditionMembersResolved || condition.Type == conditionReady) {
			owned = append(owned, condition)
		}
	}
	return owned
}

func conditionStatus(conditions []*status.Condition, conditionType string) string {
	for _, condition := range conditions {
		if condition != nil && condition.Type == conditionType {
			return condition.Status
		}
	}
	return ""
}

// preserveLastTransitionTimes keeps the prior timestamp for a condition whose
// status did not change, so an unchanged result stays a no-op.
func preserveLastTransitionTimes(fresh, prior []*status.Condition) {
	for _, f := range fresh {
		for _, p := range prior {
			if p != nil && p.Type == f.Type && p.Status == f.Status {
				f.LastTransitionTime = p.LastTransitionTime
			}
		}
	}
}
