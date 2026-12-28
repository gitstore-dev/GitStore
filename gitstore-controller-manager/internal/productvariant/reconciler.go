// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"encoding/json"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/gitstore-dev/gitstore/lifecycle"
)

// IDs in this projection are opaque Admin IDs, including the immutable binding.
// Pricing freshness is supplied by the API's qualified current status read.
type Variant struct {
	ID, Namespace, Name, ResourceVersion, Revision string
	Generation                                     int64
	DeletionTimestamp                              *time.Time
	ProductRefName, BoundProductID                 string
	SelectedOptions                                []Selection
	Status                                         status.ResourceStatus
}

type Selection struct {
	OptionKey, ValueKey string
}

type Option struct {
	Key     string
	Choices []string
}

type Parent struct {
	ID, Namespace, Name, ResourceVersion string
	DeletionTimestamp                    *time.Time
	Options                              []Option
}

type Reconciler struct {
	lookup       cache.LookupFunc[Variant]
	parentLookup cache.LookupFunc[Parent]
	status       status.StatusClient
	completion   status.ProductVariantCompletionClient
	dependencies *Dependencies
	metrics      *metrics
}

func NewReconcilerWithLookup(lookup cache.LookupFunc[Variant], parents cache.LookupFunc[Parent], writer status.StatusClient, completion status.ProductVariantCompletionClient) *Reconciler {
	return &Reconciler{lookup: lookup, parentLookup: parents, status: writer, completion: completion, metrics: defaultMetrics}
}

func (r *Reconciler) WithDependencies(dependencies *Dependencies) *Reconciler {
	r.dependencies = dependencies
	return r
}

func (r *Reconciler) Reconcile(ctx context.Context, key types.WorkItemKey) types.ReconcileResult {
	return r.ReconcileExact(ctx, key, "")
}

// ReconcileExact preserves a durable UID obligation across same-name replacement.
// The API, not this observation, qualifies claims and parent evidence at commit.
func (r *Reconciler) ReconcileExact(ctx context.Context, key types.WorkItemKey, id string) types.ReconcileResult {
	started := time.Now()
	result, phase, outcome := r.reconcileExact(ctx, key, id)
	r.metrics.observe(ctx, phase, outcome, started)
	return result
}

func (r *Reconciler) reconcileExact(ctx context.Context, key types.WorkItemKey, id string) (types.ReconcileResult, string, string) {
	if ctx.Err() != nil || r.lookup == nil || key.Kind != "ProductVariant" || key.Namespace == "" || key.Name == "" {
		return types.ResultAfter(5 * time.Second), phaseLifecycle, "invalid"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	current, found, err := r.lookup(ctx, key)
	if err != nil {
		return types.ResultAfter(5 * time.Second), phaseLifecycle, failureOutcome(err)
	}
	if !found {
		if id != "" {
			return types.ResultAfter(5 * time.Second), phaseLifecycle, "missing"
		}
		return types.ResultOK(), phaseLifecycle, "absent"
	}
	if current.ID == "" || current.Namespace != key.Namespace || current.Name != key.Name ||
		current.ResourceVersion == "" || current.Generation < 1 || id != "" && current.ID != id {
		return types.ResultAfter(5 * time.Second), phaseLifecycle, "invalid"
	}
	if current.DeletionTimestamp != nil {
		if deletionDecision(current).Outcome() == lifecycle.Denied {
			return types.ResultAfter(5 * time.Second), phaseCompletion, "denied"
		}
		if r.completion == nil {
			return types.ResultAfter(5 * time.Second), phaseCompletion, "unavailable"
		}
		if err := r.completion.Complete(ctx, key, current.ID, current.ResourceVersion); err != nil {
			return types.ResultAfter(5 * time.Second), phaseCompletion, failureOutcome(err)
		}
		return types.ResultOK(), phaseCompletion, "success"
	}
	if r.parentLookup == nil || r.status == nil || current.ProductRefName == "" || current.Revision == "" {
		return types.ResultAfter(5 * time.Second), phaseLifecycle, "invalid"
	}
	if r.dependencies != nil {
		if err := r.dependencies.Record(ctx, current); err != nil {
			return types.ResultAfter(5 * time.Second), phaseLifecycle, failureOutcome(err)
		}
	}
	parent, found, err := r.parentLookup(ctx, types.WorkItemKey{Kind: "Product", Namespace: key.Namespace, Name: current.ProductRefName})
	if err != nil {
		return types.ResultAfter(5 * time.Second), phaseLifecycle, failureOutcome(err)
	}
	if found && (parent.ID == "" || parent.Namespace != key.Namespace || parent.Name != current.ProductRefName || parent.ResourceVersion == "") {
		return types.ResultAfter(5 * time.Second), phaseLifecycle, "invalid"
	}
	resolvedStatus, resolvedReason := "FALSE", "ProductNotFound"
	optionsStatus, optionsReason := "UNKNOWN", "ProductUnresolved"
	resolved := json.RawMessage(`{"product":null}`)
	if found {
		switch {
		case current.BoundProductID != "" && current.BoundProductID != parent.ID:
			resolvedReason = "ProductReplaced"
		case parent.DeletionTimestamp != nil:
			resolvedReason = "ProductTerminating"
		default:
			accepted, valid := selectionsOffered(parent.Options, current.SelectedOptions)
			if reconcileDecision(current, valid, true).Outcome() == lifecycle.Denied {
				return types.ResultAfter(5 * time.Second), phaseLifecycle, "denied"
			}
			resolvedStatus, resolvedReason = "TRUE", "ProductFound"
			optionsStatus, optionsReason = "FALSE", "IncompleteOrInvalidSelection"
			if accepted {
				optionsStatus, optionsReason = "TRUE", "OptionsOffered"
			}
			resolved, _ = json.Marshal(map[string]any{"product": map[string]string{
				"name": parent.Name, "uid": parent.ID, "resourceVersion": parent.ResourceVersion,
			}})
		}
	}
	readyStatus, readyReason := "FALSE", "ProductUnresolved"
	switch {
	case resolvedStatus != "TRUE":
	case optionsStatus != "TRUE":
		readyReason = "OptionsNotAccepted"
	case !currentVariantCondition(current.Status.Conditions, "AdmissionAccepted", current.Generation):
		readyReason = "AdmissionNotCurrent"
	case !currentVariantCondition(current.Status.Conditions, "PricingAccepted", current.Generation):
		readyReason = "PricingNotCurrent"
	default:
		readyStatus, readyReason = "TRUE", "DependenciesResolved"
	}
	now := time.Now().UTC()
	condition := func(kind, value, reason string) *status.Condition {
		next := &status.Condition{Type: kind, Status: value, Reason: reason,
			ObservedGeneration: current.Generation, LastTransitionTime: now}
		for _, previous := range current.Status.Conditions {
			if previous != nil && previous.Type == kind && previous.Status == value && !previous.LastTransitionTime.IsZero() {
				next.LastTransitionTime = previous.LastTransitionTime
				break
			}
		}
		return next
	}
	patch := &status.StatusPatch{
		UID: current.ID, ResourceVersion: current.ResourceVersion, ObservedGeneration: &current.Generation, Resolved: resolved,
		Conditions: []*status.Condition{
			condition("ProductResolved", resolvedStatus, resolvedReason),
			condition("OptionsAccepted", optionsStatus, optionsReason),
			condition("Ready", readyStatus, readyReason),
		},
	}
	patch.LastAppliedRevision = &current.Revision
	// Even an unchanged lifecycle patch asks the API to recheck pricing.
	if err := r.status.Apply(ctx, key, patch); err != nil {
		return types.ResultAfter(5 * time.Second), phaseLifecycle, failureOutcome(err)
	}
	if readyStatus != "TRUE" {
		r.metrics.observeUnready(ctx, current.Status.Conditions)
		return types.ResultAfter(time.Minute), phaseLifecycle, "requeue"
	}
	return types.ResultOK(), phaseLifecycle, "success"
}

func currentVariantCondition(conditions []*status.Condition, kind string, generation int64) bool {
	matches, current := 0, false
	for _, condition := range conditions {
		if condition != nil && condition.Type == kind {
			matches++
			current = condition.Status == "TRUE" && condition.ObservedGeneration == generation
		}
	}
	return matches == 1 && current
}

// Local observations only propose compatibility; storage owns completeness,
// canonical combination claims and the atomic publication proof.
func selectionsOffered(options []Option, selected []Selection) (accepted, valid bool) {
	offered := make(map[string]map[string]bool, len(options))
	for _, option := range options {
		if option.Key == "" || offered[option.Key] != nil || len(option.Choices) == 0 {
			return false, false
		}
		choices := make(map[string]bool, len(option.Choices))
		for _, choice := range option.Choices {
			if choice == "" || choices[choice] {
				return false, false
			}
			choices[choice] = true
		}
		offered[option.Key] = choices
	}
	seen := make(map[string]bool, len(selected))
	for _, selection := range selected {
		if seen[selection.OptionKey] || !offered[selection.OptionKey][selection.ValueKey] {
			return false, true
		}
		seen[selection.OptionKey] = true
	}
	return len(seen) == len(offered), true
}

var _ types.Reconciler = (*Reconciler)(nil)
