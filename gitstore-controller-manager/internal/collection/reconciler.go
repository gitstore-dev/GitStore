// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	VisitProducts(ctx context.Context, namespace string, visit func(uid string, labels map[string]string, terminating bool) error) error
}

// Membership reads and writes a Collection's published membership through the
// API: attempt allocation, bounded row batches, and the published members.
type Membership interface {
	AllocateAttempt(ctx context.Context, key types.WorkItemKey, resourceVersion string, attempt int64) (string, error)
	ApplyMembership(ctx context.Context, key types.WorkItemKey, uid string, evaluation int64, add, remove []string) (int, error)
	VisitPublishedMembers(ctx context.Context, key types.WorkItemKey, visit func(collectionUID string, productUIDs []string) error) error
	CurrentResourceVersion(ctx context.Context, key types.WorkItemKey) (string, error)
}

var _ Membership = (*status.CollectionMembershipClient)(nil)

// Reconciler converges one Collection per work item: it derives the expected
// member set from the durable Product observation, diffs it against the
// published members, writes only the difference as bounded row batches for a
// freshly allocated evaluation, and publishes the evaluation number together
// with the member count.
//
// The expected set is held in memory, 16 bytes per member (about 80 MB at 5M
// members), plus the same again for a large difference. Alpha accepts that
// instead of spilling to disk.
type Reconciler struct {
	lookup     cache.LookupFunc[Resource]
	products   ProductSource
	status     status.StatusClient
	membership Membership
	// completion finalizes a terminating Collection; see CompletionClient.
	completion CompletionClient
}

var _ types.Reconciler = (*Reconciler)(nil)

func NewReconcilerWithLookup(lookup cache.LookupFunc[Resource], products ProductSource, statusClient status.StatusClient, membership Membership, completion CompletionClient) *Reconciler {
	return &Reconciler{lookup: lookup, products: products, status: statusClient, membership: membership, completion: completion}
}

type resolvedStatus struct {
	MemberCount int64 `json:"memberCount"`
	Evaluation  int64 `json:"evaluation,omitempty"`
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
	if current.Metadata.DeletionTimestamp != nil {
		return types.ResultOK()
	}

	expected, err := r.expectedMembers(ctx, current)
	if err != nil {
		return types.ResultTransient(fmt.Errorf("collection: evaluate membership: %w", err))
	}
	var published resolvedStatus
	if len(current.Status.Resolved) > 0 {
		if err := json.Unmarshal(current.Status.Resolved, &published); err != nil {
			return types.ResultTransient(fmt.Errorf("collection: decode resolved status: %w", err))
		}
	}
	add, remove, err := r.diff(ctx, key, current, published.Evaluation, expected)
	if err != nil {
		return r.failure(key, err)
	}

	evaluation, resourceVersion := published.Evaluation, current.Metadata.ResourceVersion
	rewrite := len(add)+len(remove) > 0 || published.Evaluation == 0
	rows := 0
	if rewrite {
		defer func() {
			health.CollectionMembershipRowsPerEvaluation.Record(ctx, float64(rows), metric.WithAttributes(attribute.String("kind", key.Kind)))
		}()
		// An attempt is allocated only when rows will be written (or for the
		// first publication): an unpublished attempt makes the next one roll
		// back the table.
		evaluation = max(current.Status.MembershipAttempt, published.Evaluation) + 1
		if _, err = r.membership.AllocateAttempt(ctx, key, resourceVersion, evaluation); err != nil {
			return r.failure(key, err)
		}
		if rows, err = r.writeRows(ctx, key, current.Metadata.UID, evaluation, add, remove); err != nil {
			return r.failure(key, err)
		}
		// Applying batches advances the resource version (rollback progress).
		if resourceVersion, err = r.membership.CurrentResourceVersion(ctx, key); err != nil {
			return r.failure(key, err)
		}
	}
	return r.publish(ctx, key, current, resourceVersion, int64(expected.len()), evaluation, rewrite, &rows)
}

// expectedMembers collects the UIDs of the admitted Products that match the
// selector. An absent selector matches nothing.
func (r *Reconciler) expectedMembers(ctx context.Context, current Resource) (*expectedSet, error) {
	expected := &expectedSet{}
	if current.Spec.Selector != nil {
		err := r.products.VisitProducts(ctx, current.Metadata.Namespace, func(uid string, labels map[string]string, terminating bool) error {
			if terminating || !current.Spec.Selector.Matches(labels) {
				return nil
			}
			id, err := parseProductUID(uid)
			if err != nil {
				return err
			}
			expected.add(id)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	expected.seal()
	return expected, nil
}

// diff reads the members published at the evaluation and returns the Products
// to add and to remove so the table matches the expected set. A Product that
// no longer exists is not served by the API and cannot be listed here.
func (r *Reconciler) diff(ctx context.Context, key types.WorkItemKey, current Resource, published int64, expected *expectedSet) (add, remove []productUID, err error) {
	if published > 0 {
		err = r.membership.VisitPublishedMembers(ctx, key, func(collectionUID string, uids []string) error {
			if collectionUID != current.Metadata.UID {
				return types.ErrConflict // the Collection was recreated; the next observation is fresh
			}
			for _, raw := range uids {
				id, err := parseProductUID(raw)
				if err != nil {
					return err
				}
				if !expected.mark(id) {
					remove = append(remove, id)
				}
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return expected.unseen(), remove, nil
}

// writeRows applies the difference in batches of at most
// status.CollectionMembershipPageSize changes and returns the rows written.
func (r *Reconciler) writeRows(ctx context.Context, key types.WorkItemKey, uid string, evaluation int64, add, remove []productUID) (int, error) {
	total := 0
	strings := func(ids []productUID) []string {
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = id.String()
		}
		return out
	}
	apply := func(add, remove []string) error {
		rows, err := r.membership.ApplyMembership(ctx, key, uid, evaluation, add, remove)
		if err != nil {
			return err
		}
		total += rows
		health.CollectionMembershipRowsPerMutation.Record(ctx, float64(rows), metric.WithAttributes(attribute.String("kind", key.Kind)))
		return nil
	}
	const batch = status.CollectionMembershipPageSize
	for len(remove) > 0 {
		n := min(batch, len(remove))
		if err := apply(nil, strings(remove[:n])); err != nil {
			return total, err
		}
		remove = remove[n:]
	}
	for len(add) > 0 {
		n := min(batch, len(add))
		if err := apply(strings(add[:n]), nil); err != nil {
			return total, err
		}
		add = add[n:]
	}
	return total, nil
}

// publish writes the conditions and the member count with the evaluation they
// refer to. Publication waits for the server-side rollback of abandoned
// attempts by applying empty batches, which continue it.
func (r *Reconciler) publish(ctx context.Context, key types.WorkItemKey, current Resource, resourceVersion string, count, evaluation int64, rewrote bool, rows *int) types.ReconcileResult {
	resolved, err := json.Marshal(resolvedStatus{MemberCount: count, Evaluation: evaluation})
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
		ResourceVersion:    resourceVersion,
		ObservedGeneration: &generation,
		Conditions:         conditions,
		Resolved:           resolved,
	}
	if !rewrote {
		// The API returns every condition, including admission-owned ones; only
		// the controller's own conditions are comparable with this patch.
		observed := current.Status
		observed.ResourceVersion = current.Metadata.ResourceVersion
		observed.Conditions = ownedConditions(current.Status.Conditions)
		if patch.IsNoOp(observed) {
			return types.ResultOK()
		}
	}
	for {
		err = r.status.Apply(ctx, key, patch)
		if !errors.Is(err, status.ErrMembershipRollbackPending) {
			break
		}
		var stepped int
		patch.ResourceVersion, stepped, err = r.continueRollback(ctx, key, current.Metadata.UID, evaluation)
		*rows += stepped
		if err != nil {
			break
		}
	}
	if err != nil {
		return r.failure(key, err)
	}
	return types.ResultOK()
}

// continueRollback applies one empty batch of the attempt, which advances the
// server-side rollback, and returns the refreshed resource version and the
// rows the step rolled back.
func (r *Reconciler) continueRollback(ctx context.Context, key types.WorkItemKey, uid string, evaluation int64) (string, int, error) {
	rows, err := r.membership.ApplyMembership(ctx, key, uid, evaluation, nil, nil)
	if err != nil {
		return "", 0, err
	}
	health.CollectionMembershipRowsPerMutation.Record(ctx, float64(rows), metric.WithAttributes(attribute.String("kind", key.Kind)))
	resourceVersion, err := r.membership.CurrentResourceVersion(ctx, key)
	return resourceVersion, rows, err
}

// failure maps a write error to a retry: contention and a Collection replaced
// while evaluating retry after a short delay, anything else backs off.
func (r *Reconciler) failure(key types.WorkItemKey, err error) types.ReconcileResult {
	if errors.Is(err, types.ErrConflict) || errors.Is(err, types.ErrNotFound) {
		health.ConflictRequeues.Add(context.Background(), 1, metric.WithAttributes(attribute.String("kind", key.Kind)))
		return types.ResultAfter(conflictRequeueDelay)
	}
	return types.ResultTransient(err)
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
