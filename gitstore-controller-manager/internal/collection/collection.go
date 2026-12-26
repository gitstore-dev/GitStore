// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package collection reconciles Collection membership: it evaluates each
// Collection's Product selector against the controller's durable Product
// observation and publishes the complete result as status.
package collection

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

// Kind is the work-item kind of the Collection membership controller. It is
// distinct from the metadata-only "Collection" translation-target observer.
const Kind = "CollectionMembership"

// APIKind is the Collection resource kind on the API.
const APIKind = "Collection"

// Metadata is the identity and lifecycle subset of metadata the controller needs.
type Metadata struct {
	UID               string     `json:"uid"`
	Name              string     `json:"name"`
	Namespace         string     `json:"namespace"`
	ResourceVersion   string     `json:"resourceVersion"`
	Generation        int64      `json:"generation"`
	Revision          string     `json:"revision"`
	Finalizers        []string   `json:"finalizers"`
	DeletionTimestamp *time.Time `json:"deletionTimestamp"`
}

// Requirement is one set-based selector requirement. Operator uses the GraphQL
// enum spelling: IN, NOT_IN, EXISTS, DOES_NOT_EXIST.
type Requirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
}

// Selector mirrors the API's LabelSelector.
type Selector struct {
	MatchLabels      map[string]string `json:"matchLabels"`
	MatchExpressions []Requirement     `json:"matchExpressions"`
}

// Spec is the authored subset the controller evaluates.
type Spec struct {
	Selector *Selector `json:"selector"`
}

// Resource is the typed Collection observation: identity, selector and status.
type Resource struct {
	ID         string                `json:"id"`
	APIVersion string                `json:"apiVersion"`
	Kind       string                `json:"kind"`
	Metadata   Metadata              `json:"metadata"`
	Spec       Spec                  `json:"spec"`
	Status     status.ResourceStatus `json:"status"`
}

// Matches reports whether labels satisfy the selector. It must stay in lockstep
// with the API's catalog.MatchesLabels: an absent or empty selector matches
// nothing, matchLabels and matchExpressions combine with AND, NOT_IN and
// DOES_NOT_EXIST match a missing key, and an unknown operator matches nothing.
func (s *Selector) Matches(labels map[string]string) bool {
	if s == nil || (len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0) {
		return false
	}
	for key, want := range s.MatchLabels {
		if labels[key] != want {
			return false
		}
	}
	for _, requirement := range s.MatchExpressions {
		value, present := labels[requirement.Key]
		switch requirement.Operator {
		case "IN":
			if !present || !contains(requirement.Values, value) {
				return false
			}
		case "NOT_IN":
			if present && contains(requirement.Values, value) {
				return false
			}
		case "EXISTS":
			if !present {
				return false
			}
		case "DOES_NOT_EXIST":
			if present {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// GraphQLFields selects the typed Collection observation the controller needs.
const GraphQLFields = `
  id apiVersion kind
  metadata {
    uid name namespace resourceVersion generation revision
    finalizers deletionTimestamp
  }
  spec { selector { matchLabels matchExpressions { key operator values } } }
  status {
    observedGeneration lastAppliedRevision
    conditions { type status observedGeneration lastTransitionTime reason message }
    resolved { memberCount evaluation }
    membershipAttempt
  }
`

// Key is the work-item key of the membership controller for this Collection.
func (r Resource) Key() types.WorkItemKey {
	return types.WorkItemKey{Kind: Kind, Namespace: r.Metadata.Namespace, Name: r.Metadata.Name}
}

// Validate rejects an incomplete observation before it is cached or stored.
func (r Resource) Validate() error {
	m := r.Metadata
	if m.UID == "" || m.Namespace == "" || m.Name == "" || m.ResourceVersion == "" || m.Generation < 1 {
		return errors.New("collection: incomplete response")
	}
	return nil
}

func decodeResource(data []byte, out *Resource) error {
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("collection: decode projection: %w", err)
	}
	return nil
}
