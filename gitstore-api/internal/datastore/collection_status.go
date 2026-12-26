// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
)

// CollectionResolvedStatus is the controller-published summary of one complete
// membership evaluation. MemberCount is the cardinality of that evaluation; a
// valid zero result is published as 0, never omitted.
type CollectionResolvedStatus struct {
	MemberCount int64 `json:"memberCount"`
	// Evaluation is the membership table evaluation number that MemberCount
	// and a pinned traversal refer to. It is published together with the
	// count and never exceeds the allocated membership attempt.
	Evaluation int64 `json:"evaluation,omitempty"`
}

// CollectionStatusPatch is a partial merge into a Collection's status. Nil
// fields are preserved. Conditions replace only the supplied condition types.
type CollectionStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition
	Resolved            *CollectionResolvedStatus
	// MembershipAttempt allocates the next membership evaluation number. It
	// must exceed the current one; the resourceVersion CAS makes the
	// allocation exclusive, and only the allocated attempt may write rows.
	MembershipAttempt *int64
	// MembershipRollback records the progress of the abandoned-attempt rollback.
	// Only the API writes it (it is not part of the updateCollectionStatus
	// input), so a controller cannot declare the rollback complete.
	MembershipRollback *CollectionMembershipRollbackProgress
}

// ErrMembershipRollbackPending rejects publishing an evaluation whose
// abandoned predecessors have not been rolled back yet. Applying further
// membership batches of the same attempt (an empty one suffices) continues the
// rollback; publication then succeeds.
var ErrMembershipRollbackPending = errors.New("datastore: membership rollback of abandoned attempts is not complete")

// CollectionMembershipRollbackProgress is the durable cursor of the rollback
// for one allocated attempt. A record for another attempt is ignored, so the
// marker needs no reset and no cleanup.
type CollectionMembershipRollbackProgress struct {
	Attempt int64 `json:"attempt"`
	// After is the last Product the rollback finished, in traversal order.
	After string `json:"after,omitempty"`
	// Done reports that the whole table was rolled back for Attempt.
	Done bool `json:"done,omitempty"`
}

// CollectionMembershipRollback returns the rollback progress recorded for the
// Collection's allocated attempt: a fresh record when none exists for it.
func CollectionMembershipRollback(collection *Collection) CollectionMembershipRollbackProgress {
	attempt := CollectionMembershipAttempt(collection)
	var status struct {
		Rollback CollectionMembershipRollbackProgress `json:"membershipRollback"`
	}
	_ = json.Unmarshal(collection.Status, &status)
	if status.Rollback.Attempt != attempt {
		return CollectionMembershipRollbackProgress{Attempt: attempt}
	}
	return status.Rollback
}

// collectionControllerConditions are the only condition types the Collection
// controller may write; admission and lifecycle own the rest.
var collectionControllerConditions = map[catalog.ConditionType]bool{
	catalog.ConditionMembersResolved: true,
	catalog.ConditionReady:           true,
}

// ApplyCollectionStatusPatch merges patch into the Collection's status in
// place. It checks the resourceVersion precondition (ErrConflict), rejects
// conditions the controller does not own and negative counts
// (ErrInvalidArgument), preserves every status field it was not asked to
// change, and advances the resource version only when the status changed. It
// never touches generation or author-controlled fields.
func ApplyCollectionStatusPatch(collection *Collection, patch CollectionStatusPatch) (bool, error) {
	if patch.ResourceVersion != collection.ResourceVersion {
		return false, ErrConflict
	}
	for _, condition := range patch.Conditions {
		if !collectionControllerConditions[condition.Type] {
			return false, fmt.Errorf("%w: condition %q is not writable by the Collection controller", ErrInvalidArgument, condition.Type)
		}
	}
	if patch.Resolved != nil && patch.Resolved.MemberCount < 0 {
		return false, fmt.Errorf("%w: memberCount must not be negative", ErrInvalidArgument)
	}
	attempt, published := CollectionMembershipAttempt(collection), collectionPublishedEvaluation(collection)
	if patch.MembershipAttempt != nil {
		if *patch.MembershipAttempt <= attempt {
			return false, fmt.Errorf("%w: membership attempt %d does not exceed the allocated %d", ErrInvalidArgument, *patch.MembershipAttempt, attempt)
		}
		attempt = *patch.MembershipAttempt
	}
	if patch.Resolved != nil {
		if evaluation := patch.Resolved.Evaluation; evaluation < published || evaluation > attempt {
			return false, fmt.Errorf("%w: evaluation %d must be an allocated number of at least the published %d (allocated %d)", ErrInvalidArgument, evaluation, published, attempt)
		}
	}
	if patch.Resolved != nil && patch.Resolved.Evaluation > published && CollectionMembershipRollbackNeeded(published, attempt) {
		// Abandoned attempts lie between the published evaluation and the
		// attempt: only the attempt itself, rolled back completely, may be
		// published.
		rollback := CollectionMembershipRollback(collection)
		if patch.Resolved.Evaluation != attempt || patch.MembershipAttempt != nil || !rollback.Done {
			return false, ErrMembershipRollbackPending
		}
	}
	fields := map[string]json.RawMessage{}
	if len(collection.Status) > 0 {
		if err := json.Unmarshal(collection.Status, &fields); err != nil {
			return false, fmt.Errorf("datastore: unmarshal existing Collection status: %w", err)
		}
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
	}
	set := func(key string, value any) error {
		data, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("datastore: marshal Collection status %s: %w", key, err)
		}
		fields[key] = data
		return nil
	}
	if patch.ObservedGeneration != nil {
		if err := set("observedGeneration", *patch.ObservedGeneration); err != nil {
			return false, err
		}
	}
	if patch.LastAppliedRevision != nil {
		if err := set("lastAppliedRevision", *patch.LastAppliedRevision); err != nil {
			return false, err
		}
	}
	if patch.Conditions != nil {
		var existing []catalog.Condition
		if raw, ok := fields["conditions"]; ok {
			if err := json.Unmarshal(raw, &existing); err != nil {
				return false, fmt.Errorf("datastore: unmarshal existing Collection conditions: %w", err)
			}
		}
		if err := set("conditions", mergeConditionsByType(existing, patch.Conditions)); err != nil {
			return false, err
		}
	}
	if patch.MembershipAttempt != nil {
		if err := set("membershipAttempt", *patch.MembershipAttempt); err != nil {
			return false, err
		}
	}
	if patch.MembershipRollback != nil {
		if err := set("membershipRollback", patch.MembershipRollback); err != nil {
			return false, err
		}
	}
	if patch.Resolved != nil {
		if err := set("resolved", patch.Resolved); err != nil {
			return false, err
		}
	}
	updated, err := json.Marshal(fields)
	if err != nil {
		return false, fmt.Errorf("datastore: marshal updated Collection status: %w", err)
	}
	if statusEqual(collection.Status, updated) {
		return false, nil
	}
	collection.Status = updated
	AdvanceCollectionSystemVersion(collection)
	return true, nil
}

func mergeConditionsByType(existing, incoming []catalog.Condition) []catalog.Condition {
	merged := append([]catalog.Condition(nil), existing...)
	for _, condition := range incoming {
		replaced := false
		for i := range merged {
			if merged[i].Type == condition.Type {
				merged[i], replaced = condition, true
				break
			}
		}
		if !replaced {
			merged = append(merged, condition)
		}
	}
	return merged
}

// statusEqual compares two status documents semantically so key order and
// whitespace never read as a change.
func statusEqual(a, b json.RawMessage) bool {
	var left, right any
	if len(bytes.TrimSpace(a)) == 0 {
		left = map[string]any{}
	} else if err := json.Unmarshal(a, &left); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &right); err != nil {
		return false
	}
	l, _ := json.Marshal(left)
	r, _ := json.Marshal(right)
	return bytes.Equal(l, r)
}

// CollectionMembershipAttempt returns the membership evaluation number last
// allocated in the Collection's status, or 0 before the first allocation.
func CollectionMembershipAttempt(collection *Collection) int64 {
	var status struct {
		MembershipAttempt int64 `json:"membershipAttempt"`
	}
	_ = json.Unmarshal(collection.Status, &status)
	return status.MembershipAttempt
}

func collectionPublishedEvaluation(collection *Collection) int64 {
	return CollectionMembershipStatus(collection).Evaluation
}

// CollectionMembershipView is what a reader needs from a Collection's status
// to choose and describe a membership traversal.
type CollectionMembershipView struct {
	// Attempt is the last allocated evaluation number, published or not.
	Attempt int64
	// Evaluation is the published evaluation; 0 before the first publication.
	Evaluation int64
	// MemberCount is the count published with Evaluation.
	MemberCount int64
	// ObservedGeneration is the spec generation the controller last evaluated.
	ObservedGeneration int64
	// MembersResolved is the MembersResolved condition status: "True", "False"
	// or "" when the controller has not reported it.
	MembersResolved string
}

// CollectionMembershipStatus reads the membership fields of a Collection's
// status. A status that does not parse reads as nothing published.
func CollectionMembershipStatus(collection *Collection) CollectionMembershipView {
	var status struct {
		MembershipAttempt  int64 `json:"membershipAttempt"`
		ObservedGeneration int64 `json:"observedGeneration"`
		Conditions         []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		Resolved struct {
			MemberCount int64 `json:"memberCount"`
			Evaluation  int64 `json:"evaluation"`
		} `json:"resolved"`
	}
	_ = json.Unmarshal(collection.Status, &status)
	view := CollectionMembershipView{
		Attempt: status.MembershipAttempt, Evaluation: status.Resolved.Evaluation,
		MemberCount: status.Resolved.MemberCount, ObservedGeneration: status.ObservedGeneration,
	}
	for _, condition := range status.Conditions {
		if condition.Type == "MembersResolved" {
			view.MembersResolved = condition.Status
		}
	}
	return view
}
