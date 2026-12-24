// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package membershipindex

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// oracle is the reference semantics, written directly from the Collection
// selector contract rather than from the index implementation.
func oracle(s Selector, labels map[string]string) bool {
	if len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0 {
		return false
	}
	for k, want := range s.MatchLabels {
		if labels[k] != want {
			return false
		}
	}
	for _, r := range s.MatchExpressions {
		value, present := labels[r.Key]
		switch r.Operator {
		case "IN":
			if !present || !slices.Contains(r.Values, value) {
				return false
			}
		case "NOT_IN":
			if present && slices.Contains(r.Values, value) {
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

func TestMatchAgreesWithOracleOnRandomDatasetsAndMutations(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	keys, values := []string{"a", "b", "c", "d"}, []string{"", "x", "y", "z"}
	randomLabels := func() map[string]string {
		labels := map[string]string{}
		for _, k := range keys {
			if rng.Intn(2) == 0 {
				labels[k] = values[rng.Intn(len(values))]
			}
		}
		return labels
	}
	randomSelector := func() Selector {
		s := Selector{MatchLabels: map[string]string{}}
		for range rng.Intn(3) {
			s.MatchLabels[keys[rng.Intn(len(keys))]] = values[rng.Intn(len(values))]
		}
		for range rng.Intn(4) {
			r := Requirement{Key: keys[rng.Intn(len(keys))],
				Operator: []string{"IN", "NOT_IN", "EXISTS", "DOES_NOT_EXIST", "UNKNOWN"}[rng.Intn(5)]}
			for range 1 + rng.Intn(3) {
				r.Values = append(r.Values, values[rng.Intn(len(values))])
			}
			s.MatchExpressions = append(s.MatchExpressions, r)
		}
		return s
	}

	index, truth := New(1000), map[string]map[string]string{}
	for round := range 400 {
		id := fmt.Sprintf("p%d", rng.Intn(60))
		switch rng.Intn(4) {
		case 0:
			index.Delete(id)
			delete(truth, id)
		default:
			labels := randomLabels()
			require.NoError(t, index.Upsert(id, labels))
			truth[id] = labels
		}
		selector := randomSelector()
		var want []string
		for pid, labels := range truth {
			if oracle(selector, labels) {
				want = append(want, pid)
			}
		}
		got := index.Match(selector)
		require.ElementsMatch(t, want, got, "round %d selector %+v", round, selector)
	}
}

func TestUpsertReplacesLabelsAndCapacityIsBounded(t *testing.T) {
	index := New(2)
	require.NoError(t, index.Upsert("a", map[string]string{"tier": "gold"}))
	require.NoError(t, index.Upsert("b", map[string]string{"tier": "gold"}))
	require.ErrorIs(t, index.Upsert("c", nil), ErrFull)
	require.NoError(t, index.Upsert("a", map[string]string{"tier": "silver"}), "replacing an existing Product is not growth")
	require.ElementsMatch(t, []string{"b"}, index.Match(Selector{MatchLabels: map[string]string{"tier": "gold"}}))
	require.Equal(t, Stats{Products: 2, Postings: 2}, index.Stats())
	index.Delete("a")
	index.Delete("b")
	require.Equal(t, Stats{}, index.Stats(), "deleting every Product leaves no postings behind")
}
