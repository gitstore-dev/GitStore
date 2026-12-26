// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

func collectionWith(namespace, name string, selector *Selector) Resource {
	return Resource{Kind: APIKind, Metadata: Metadata{UID: testUID(name), Namespace: namespace, Name: name, ResourceVersion: "1", Generation: 1},
		Spec: Spec{Selector: selector}}
}

func openCollections(t *testing.T, resources ...Resource) *checkpoint.DiskStore {
	t.Helper()
	store, err := checkpoint.OpenDiskStore(t.TempDir(), Kind)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	var items []checkpoint.DiskItem
	for _, r := range resources {
		data, err := json.Marshal(r)
		require.NoError(t, err)
		items = append(items, checkpoint.DiskItem{Key: r.Key(), Version: "1", Value: data, Indexes: []string{NamespaceIndex(r.Metadata.Namespace)}})
	}
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, items))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "rwv1:test:1"))
	return store
}

func affected(t *testing.T, l *LabelIndex, namespace, related string) []string {
	t.Helper()
	names, ok, err := l.Affected(t.Context(), namespace, related)
	require.NoError(t, err)
	require.True(t, ok)
	return names
}

func TestProductRelatedKeysListLabelKeysAndTheNegativeKey(t *testing.T) {
	p := testProduct("shop", "a", map[string]string{"tier": "gold", "color": "red"})
	assert.Equal(t, []types.WorkItemKey{
		{Kind: RelatedKind, Namespace: "shop", Name: "color"},
		{Kind: RelatedKind, Namespace: "shop", Name: "tier"},
		{Kind: RelatedKind, Namespace: "shop", Name: relatedNegative},
	}, ProductRelatedKeys(p))
	assert.Equal(t, []types.WorkItemKey{{Kind: RelatedKind, Namespace: "shop", Name: relatedNegative}}, ProductRelatedKeys(testProduct("shop", "b", nil)))

	many := map[string]string{}
	for i := range maxRelatedLabelKeys + 1 {
		many[fmt.Sprintf("k%02d", i)] = "v"
	}
	assert.Equal(t, []types.WorkItemKey{{Kind: RelatedKind, Namespace: "shop", Name: relatedAll}}, ProductRelatedKeys(testProduct("shop", "c", many)),
		"a Product with too many labels wakes the whole namespace")
}

func TestSelectorKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		selector *Selector
		keys     []string
		negative bool
	}{
		"nil":                  {nil, nil, false},
		"empty":                {&Selector{}, nil, false},
		"matchLabels":          {&Selector{MatchLabels: map[string]string{"a": "1"}}, []string{"a"}, false},
		"matchLabels empty":    {&Selector{MatchLabels: map[string]string{"a": ""}}, []string{"a"}, true},
		"in":                   {&Selector{MatchExpressions: []Requirement{{"a", "IN", []string{"x"}}}}, []string{"a"}, false},
		"exists":               {&Selector{MatchExpressions: []Requirement{{"a", "EXISTS", nil}}}, []string{"a"}, false},
		"only negatives":       {&Selector{MatchExpressions: []Requirement{{"a", "NOT_IN", []string{"x"}}, {"b", "DOES_NOT_EXIST", nil}}}, []string{"a", "b"}, true},
		"negative plus in":     {&Selector{MatchExpressions: []Requirement{{"a", "NOT_IN", []string{"x"}}, {"b", "IN", []string{"y"}}}}, []string{"a", "b"}, false},
		"label plus negatives": {&Selector{MatchLabels: map[string]string{"a": "1"}, MatchExpressions: []Requirement{{"b", "DOES_NOT_EXIST", nil}}}, []string{"a", "b"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			keys, negative := selectorKeys(tc.selector)
			sort.Strings(keys)
			assert.Equal(t, tc.keys, keys)
			assert.Equal(t, tc.negative, negative)
		})
	}
}

func TestLabelIndexNarrowsToCollectionsMentioningTheKey(t *testing.T) {
	store := openCollections(t,
		collectionWith("shop", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}}),
		collectionWith("shop", "red", &Selector{MatchExpressions: []Requirement{{"color", "IN", []string{"red"}}}}),
		collectionWith("shop", "legacy", &Selector{MatchExpressions: []Requirement{{"legacy", "DOES_NOT_EXIST", nil}}}),
		collectionWith("shop", "empty", nil),
		collectionWith("other", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}}),
	)
	index := NewLabelIndex(store, func() bool { return true })

	assert.Equal(t, []string{"gold"}, affected(t, index, "shop", "tier"))
	assert.Equal(t, []string{"red"}, affected(t, index, "shop", "color"))
	assert.Equal(t, []string{"legacy"}, affected(t, index, "shop", "legacy"))
	assert.Empty(t, affected(t, index, "shop", "unmentioned"))
	assert.Equal(t, []string{"legacy"}, affected(t, index, "shop", relatedNegative), "negative selectors wake on any Product add or removal")
	assert.Equal(t, []string{"gold"}, affected(t, index, "other", "tier"), "namespaces are isolated")
}

func TestLabelIndexIsNotAvailableUntilTheObservationSyncs(t *testing.T) {
	store := openCollections(t, collectionWith("shop", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}}))
	ready := false
	index := NewLabelIndex(store, func() bool { return ready })
	_, ok, err := index.Affected(t.Context(), "shop", "tier")
	require.NoError(t, err)
	assert.False(t, ok, "the caller falls back to waking the namespace")

	ready = true
	assert.Equal(t, []string{"gold"}, affected(t, index, "shop", "tier"))
}

// Changes observed before the first load are replayed over the loaded store,
// including one the store does not hold yet (observed before it is persisted).
func TestLabelIndexReplaysChangesObservedBeforeLoad(t *testing.T) {
	old := collectionWith("shop", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}})
	store := openCollections(t, old, collectionWith("shop", "doomed", &Selector{MatchLabels: map[string]string{"tier": "gold"}}))
	index := NewLabelIndex(store, func() bool { return true })

	updated := old
	updated.Spec.Selector = &Selector{MatchLabels: map[string]string{"color": "red"}}
	created := collectionWith("shop", "new", &Selector{MatchLabels: map[string]string{"tier": "gold"}})
	doomed := collectionWith("shop", "doomed", &Selector{MatchLabels: map[string]string{"tier": "gold"}})
	require.NoError(t, index.Observe(t.Context(), &old, &updated))
	require.NoError(t, index.Observe(t.Context(), nil, &created))
	require.NoError(t, index.Observe(t.Context(), &doomed, nil))

	assert.Equal(t, []string{"new"}, affected(t, index, "shop", "tier"))
	assert.Equal(t, []string{"gold"}, affected(t, index, "shop", "color"))
}

func TestLabelIndexFollowsSelectorChangesAfterLoad(t *testing.T) {
	gold := collectionWith("shop", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}})
	index := NewLabelIndex(openCollections(t, gold), func() bool { return true })
	require.Equal(t, []string{"gold"}, affected(t, index, "shop", "tier"))

	next := gold
	next.Spec.Selector = &Selector{MatchExpressions: []Requirement{{"color", "DOES_NOT_EXIST", nil}}}
	require.NoError(t, index.Observe(t.Context(), &gold, &next))
	assert.Empty(t, affected(t, index, "shop", "tier"))
	assert.Equal(t, []string{"gold"}, affected(t, index, "shop", "color"))
	assert.Equal(t, []string{"gold"}, affected(t, index, "shop", relatedNegative))

	require.NoError(t, index.Observe(t.Context(), &next, nil))
	assert.Empty(t, affected(t, index, "shop", "color"))
	assert.Empty(t, affected(t, index, "shop", relatedNegative))
}

func readyKeys(t *testing.T, store *checkpoint.DiskStore) []string {
	t.Helper()
	var out []string
	for _, work := range drainReady(t, store) {
		out = append(out, work.Key.Namespace+"/"+work.Key.Name)
	}
	sort.Strings(out)
	return out
}

// A Product label change wakes only the Collections mentioning a key it carries.
func TestFanoutWakesOnlyCollectionsMentioningTheChangedKey(t *testing.T) {
	store := openCollections(t,
		collectionWith("shop", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}}),
		collectionWith("shop", "red", &Selector{MatchLabels: map[string]string{"color": "red"}}),
		collectionWith("shop", "legacy", &Selector{MatchExpressions: []Requirement{{"legacy", "DOES_NOT_EXIST", nil}}}),
	)
	drainReady(t, store)
	fanout := Fanout{Collections: store, Index: NewLabelIndex(store, func() bool { return true })}

	require.NoError(t, fanout.Wake(t.Context(), types.WorkItemKey{Kind: RelatedKind, Namespace: "shop", Name: "tier"}))
	assert.Equal(t, []string{"shop/gold"}, readyKeys(t, store))

	require.NoError(t, fanout.Wake(t.Context(), types.WorkItemKey{Kind: RelatedKind, Namespace: "shop", Name: relatedNegative}))
	assert.Equal(t, []string{"shop/legacy"}, readyKeys(t, store))

	require.NoError(t, fanout.Wake(t.Context(), types.WorkItemKey{Kind: RelatedKind, Namespace: "shop", Name: "nobody-mentions-this"}))
	assert.Empty(t, readyKeys(t, store))
}

// While the index cannot answer (or a Product has too many labels) the whole
// namespace is woken through the durable coalesced fan-out.
func TestFanoutFallsBackToTheNamespace(t *testing.T) {
	store := openCollections(t,
		collectionWith("shop", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}}),
		collectionWith("shop", "red", &Selector{MatchLabels: map[string]string{"color": "red"}}),
		collectionWith("other", "far", &Selector{MatchLabels: map[string]string{"tier": "gold"}}),
	)
	drainReady(t, store)
	for name, fanout := range map[string]struct {
		ready   bool
		related string
	}{"index not ready": {false, "tier"}, "too many labels": {true, relatedAll}} {
		t.Run(name, func(t *testing.T) {
			f := Fanout{Collections: store, Index: NewLabelIndex(store, func() bool { return fanout.ready })}
			require.NoError(t, f.Wake(t.Context(), types.WorkItemKey{Kind: RelatedKind, Namespace: "shop", Name: fanout.related}))
			for range 5 {
				if more, err := store.ProcessFanout(t.Context()); err != nil || !more {
					require.NoError(t, err)
					break
				}
			}
			assert.Equal(t, []string{"shop/gold", "shop/red"}, readyKeys(t, store))
		})
	}
}

// End to end through the durable Product store: relabeling one Product leaves
// related work for exactly the keys involved, which the fan-out then narrows.
func TestProductRelabelWakesOnlyAffectedCollections(t *testing.T) {
	collections := openCollections(t,
		collectionWith("shop", "gold", &Selector{MatchLabels: map[string]string{"tier": "gold"}}),
		collectionWith("shop", "red", &Selector{MatchLabels: map[string]string{"color": "red"}}),
	)
	drainReady(t, collections)
	products := openProducts(t, t.TempDir(), testProduct("shop", "a", map[string]string{"tier": "gold"}))
	ackAllRelated(t, products)

	relabeled := categorytaxonomy.Product{UID: testUID("a"), Namespace: "shop", Name: "a", ResourceVersion: "2", Labels: map[string]string{"tier": "silver"}}
	require.NoError(t, products.Apply(t.Context(), productItem(t, relabeled), false, true, "rwv1:test:2"))

	fanout := Fanout{Collections: collections, Index: NewLabelIndex(collections, func() bool { return true })}
	pending, err := products.RelatedPending(t.Context(), "", 10)
	require.NoError(t, err)
	for _, work := range pending {
		require.NoError(t, fanout.Wake(t.Context(), work.Key))
	}
	assert.Equal(t, []string{"shop/gold"}, readyKeys(t, collections), "the color Collection is not woken by a tier change")
}

func ackAllRelated(t *testing.T, store *checkpoint.DiskStore) {
	t.Helper()
	pending, err := store.RelatedPending(context.Background(), "", 100)
	require.NoError(t, err)
	for _, work := range pending {
		_, err := store.AcknowledgeRelated(context.Background(), work.Key, work.Token)
		require.NoError(t, err)
	}
}
