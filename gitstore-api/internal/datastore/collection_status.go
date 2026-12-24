// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
)

// CollectionResolvedStatus is the controller-published summary of one complete
// membership evaluation. MemberCount is the cardinality of that evaluation; a
// valid zero result is published as 0, never omitted.
type CollectionResolvedStatus struct {
	MemberCount int64 `json:"memberCount"`
}

// CollectionStatusPatch is a partial merge into a Collection's status. Nil
// fields are preserved. Conditions replace only the supplied condition types.
type CollectionStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition
	Resolved            *CollectionResolvedStatus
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
