// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package membershipindex is a diagnostic inverted label index used only to
// compare membership-storage candidates (spec 068, storage-evidence.md). It is
// in-memory, bounded by an explicit capacity, and is not a production design:
// it says nothing about durable representation, repair or recovery.
package membershipindex

import (
	"errors"
	"sync"
)

// ErrFull is returned when an insert would exceed the configured capacity.
var ErrFull = errors.New("membership index capacity reached")

// Requirement mirrors one set-based selector requirement.
type Requirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
}

// Selector mirrors the Collection LabelSelector. Like the API, an empty
// selector matches nothing.
type Selector struct {
	MatchLabels      map[string]string `json:"matchLabels"`
	MatchExpressions []Requirement     `json:"matchExpressions"`
}

type set map[string]struct{}

// Index maps (key, value) and key to the Product IDs carrying them.
type Index struct {
	mu       sync.RWMutex
	capacity int
	labels   map[string]map[string]string // id -> labels
	byPair   map[string]map[string]set    // key -> value -> ids
	byKey    map[string]set               // key -> ids
}

// New returns an index that accepts at most capacity Products.
func New(capacity int) *Index {
	return &Index{capacity: capacity, labels: map[string]map[string]string{},
		byPair: map[string]map[string]set{}, byKey: map[string]set{}}
}

// Upsert replaces the labels of one Product.
func (x *Index) Upsert(id string, labels map[string]string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, exists := x.labels[id]; !exists && len(x.labels) >= x.capacity {
		return ErrFull
	}
	x.removeLocked(id)
	copied := make(map[string]string, len(labels))
	for k, v := range labels {
		copied[k] = v
		if x.byPair[k] == nil {
			x.byPair[k] = map[string]set{}
		}
		if x.byPair[k][v] == nil {
			x.byPair[k][v] = set{}
		}
		x.byPair[k][v][id] = struct{}{}
		if x.byKey[k] == nil {
			x.byKey[k] = set{}
		}
		x.byKey[k][id] = struct{}{}
	}
	x.labels[id] = copied
	return nil
}

// Delete removes one Product.
func (x *Index) Delete(id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.removeLocked(id)
}

func (x *Index) removeLocked(id string) {
	for k, v := range x.labels[id] {
		delete(x.byPair[k][v], id)
		if len(x.byPair[k][v]) == 0 {
			delete(x.byPair[k], v)
		}
		if len(x.byPair[k]) == 0 {
			delete(x.byPair, k)
		}
		delete(x.byKey[k], id)
		if len(x.byKey[k]) == 0 {
			delete(x.byKey, k)
		}
	}
	delete(x.labels, id)
}

// Stats reports index cardinality.
type Stats struct {
	Products int `json:"products"`
	Postings int `json:"postings"`
}

func (x *Index) Stats() Stats {
	x.mu.RLock()
	defer x.mu.RUnlock()
	postings := 0
	for _, values := range x.byPair {
		for _, ids := range values {
			postings += len(ids)
		}
	}
	return Stats{Products: len(x.labels), Postings: postings}
}

// Match returns the matching Product IDs. Semantics must stay in lockstep with
// the API's catalog.MatchesLabels: a missing key matches a matchLabels value of
// "" and the NOT_IN/DOES_NOT_EXIST operators, and an unknown operator matches
// nothing.
func (x *Index) Match(s Selector) []string {
	if len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0 {
		return nil
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	var current set // nil means "every Product" until a requirement narrows it
	narrow := func(next set) {
		if current == nil {
			current = next
			return
		}
		small, large := current, next
		if len(large) < len(small) {
			small, large = large, small
		}
		out := set{}
		for id := range small {
			if _, ok := large[id]; ok {
				out[id] = struct{}{}
			}
		}
		current = out
	}
	for key, want := range s.MatchLabels {
		match := x.byPair[key][want]
		if want == "" { // a missing key also equals ""
			match = x.union(x.complement(x.byKey[key]), match)
		}
		narrow(orEmpty(match))
	}
	for _, r := range s.MatchExpressions {
		switch r.Operator {
		case "IN":
			var union set
			for _, v := range r.Values {
				union = x.union(union, x.byPair[r.Key][v])
			}
			narrow(orEmpty(union))
		case "NOT_IN":
			var union set
			for _, v := range r.Values {
				union = x.union(union, x.byPair[r.Key][v])
			}
			narrow(x.complement(union))
		case "EXISTS":
			narrow(orEmpty(x.byKey[r.Key]))
		case "DOES_NOT_EXIST":
			narrow(x.complement(x.byKey[r.Key]))
		default:
			return nil
		}
		if current != nil && len(current) == 0 {
			return nil
		}
	}
	ids := make([]string, 0, len(current))
	for id := range current {
		ids = append(ids, id)
	}
	return ids
}

func orEmpty(s set) set {
	if s == nil {
		return set{}
	}
	return s
}

func (x *Index) union(a, b set) set {
	out := make(set, len(a)+len(b))
	for id := range a {
		out[id] = struct{}{}
	}
	for id := range b {
		out[id] = struct{}{}
	}
	return out
}

func (x *Index) complement(s set) set {
	out := make(set, len(x.labels))
	for id := range x.labels {
		if _, in := s[id]; !in {
			out[id] = struct{}{}
		}
	}
	return out
}
