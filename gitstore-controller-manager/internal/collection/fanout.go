// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"sort"
	"sync"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

const (
	// relatedNegative wakes the Collections that can match a Product without
	// any particular label: selectors with no positive requirement. A Product
	// added, removed or terminated can change their result whatever its labels.
	relatedNegative = "*"
	// relatedAll wakes every Collection of the namespace. It stands in for a
	// Product with too many labels to list as individual related keys.
	relatedAll = "**"
	// maxRelatedLabelKeys keeps a Product's related keys within the durable
	// per-item bound (32) next to relatedNegative.
	maxRelatedLabelKeys = 30
)

// ProductRelatedKeys are the durable related work keys of a Product: one per
// label key it carries plus relatedNegative. Related work is emitted for the
// prior and the new version of a changed Product, so the keys cover every label
// key that was added, removed, or kept with a different value.
func ProductRelatedKeys(p categorytaxonomy.Product) []types.WorkItemKey {
	if len(p.Labels) > maxRelatedLabelKeys {
		return []types.WorkItemKey{{Kind: RelatedKind, Namespace: p.Namespace, Name: relatedAll}}
	}
	keys := make([]string, 0, len(p.Labels))
	for key := range p.Labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]types.WorkItemKey, 0, len(keys)+1)
	for _, key := range keys {
		out = append(out, types.WorkItemKey{Kind: RelatedKind, Namespace: p.Namespace, Name: key})
	}
	return append(out, types.WorkItemKey{Kind: RelatedKind, Namespace: p.Namespace, Name: relatedNegative})
}

// selectorKeys returns the label keys a selector mentions and whether it can
// match a Product that carries none of them (no positive requirement).
func selectorKeys(s *Selector) (keys []string, negative bool) {
	if s == nil || (len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0) {
		return nil, false
	}
	seen := map[string]bool{}
	note := func(key string) {
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	negative = true
	for key, value := range s.MatchLabels {
		note(key)
		if value != "" {
			negative = false
		}
	}
	for _, requirement := range s.MatchExpressions {
		note(requirement.Key)
		if requirement.Operator != "NOT_IN" && requirement.Operator != "DOES_NOT_EXIST" {
			negative = false
		}
	}
	return keys, negative
}

type indexEntry struct {
	keys     []string
	negative bool
}

type indexDelta struct {
	namespace, name string
	entry           *indexEntry // nil removes
}

// LabelIndex is the controller-local map from a label key to the Collections
// of a namespace whose selector mentions it. It is rebuilt from the durable
// Collection projection after that observation has synced and kept current by
// Observe, so it needs no persistence of its own.
type LabelIndex struct {
	store  *checkpoint.DiskStore
	synced func() bool

	mu      sync.Mutex
	loaded  bool
	pending []indexDelta
	byKey   map[string]map[string]struct{} // namespace\x00key -> collection names
	byName  map[string]indexEntry          // namespace\x00name -> entry
	nameKey map[string]map[string]struct{} // namespace\x00relatedNegative -> names (negative-capable)
}

// NewLabelIndex returns an index over the Collection projection store; synced
// reports that the Collection observation is complete.
func NewLabelIndex(store *checkpoint.DiskStore, synced func() bool) *LabelIndex {
	return &LabelIndex{
		store: store, synced: synced,
		byKey: map[string]map[string]struct{}{}, byName: map[string]indexEntry{}, nameKey: map[string]map[string]struct{}{},
	}
}

func entryOf(r *Resource) *indexEntry {
	if r == nil || r.Spec.Selector == nil {
		return &indexEntry{}
	}
	keys, negative := selectorKeys(r.Spec.Selector)
	return &indexEntry{keys: keys, negative: negative}
}

// Observe records a Collection change before it is persisted. Changes seen
// before the first load are replayed over the loaded snapshot.
func (l *LabelIndex) Observe(_ context.Context, previous, current *Resource) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, delta := range deltasOf(previous, current) {
		if l.loaded {
			l.apply(delta)
		} else {
			l.pending = append(l.pending, delta)
		}
	}
	return nil
}

func deltasOf(previous, current *Resource) []indexDelta {
	var out []indexDelta
	if previous != nil && (current == nil || current.Metadata.Namespace != previous.Metadata.Namespace || current.Metadata.Name != previous.Metadata.Name) {
		out = append(out, indexDelta{namespace: previous.Metadata.Namespace, name: previous.Metadata.Name})
	}
	if current != nil {
		out = append(out, indexDelta{namespace: current.Metadata.Namespace, name: current.Metadata.Name, entry: entryOf(current)})
	}
	return out
}

func (l *LabelIndex) apply(d indexDelta) {
	id := d.namespace + "\x00" + d.name
	if old, ok := l.byName[id]; ok {
		for _, key := range old.keys {
			l.drop(l.byKey, d.namespace+"\x00"+key, d.name)
		}
		if old.negative {
			l.drop(l.nameKey, d.namespace+"\x00"+relatedNegative, d.name)
		}
		delete(l.byName, id)
	}
	if d.entry == nil {
		return
	}
	l.byName[id] = *d.entry
	for _, key := range d.entry.keys {
		l.add(l.byKey, d.namespace+"\x00"+key, d.name)
	}
	if d.entry.negative {
		l.add(l.nameKey, d.namespace+"\x00"+relatedNegative, d.name)
	}
}

func (l *LabelIndex) add(m map[string]map[string]struct{}, key, name string) {
	if m[key] == nil {
		m[key] = map[string]struct{}{}
	}
	m[key][name] = struct{}{}
}

func (l *LabelIndex) drop(m map[string]map[string]struct{}, key, name string) {
	delete(m[key], name)
	if len(m[key]) == 0 {
		delete(m, key)
	}
}

// load reads the synced Collection projection, then replays the changes
// observed meanwhile. It reports false while the observation is incomplete.
func (l *LabelIndex) load(ctx context.Context) (bool, error) {
	if l.loaded {
		return true, nil
	}
	if !l.synced() {
		return false, nil
	}
	var after string
	for {
		items, next, err := l.store.DataPage(ctx, after, 100)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			var resource Resource
			if err := decodeResource(item.Value, &resource); err != nil {
				return false, err
			}
			l.apply(indexDelta{namespace: resource.Metadata.Namespace, name: resource.Metadata.Name, entry: entryOf(&resource)})
		}
		if len(items) == 0 || next == "" {
			break
		}
		after = next
	}
	for _, delta := range l.pending {
		l.apply(delta)
	}
	l.pending, l.loaded = nil, true
	return true, nil
}

// Affected returns the names of the namespace's Collections whose selector
// mentions the related key (a label key, relatedNegative for negative-capable
// selectors). ok is false when the index cannot answer yet or the key stands
// for every Collection; the caller then wakes the whole namespace.
func (l *LabelIndex) Affected(ctx context.Context, namespace, related string) (names []string, ok bool, err error) {
	if related == relatedAll {
		return nil, false, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	loaded, err := l.load(ctx)
	if err != nil || !loaded {
		return nil, false, err
	}
	source := l.byKey
	if related == relatedNegative {
		source = l.nameKey
	}
	for name := range source[namespace+"\x00"+related] {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, true, nil
}

// Fanout turns a durable Product related key into Collection work.
type Fanout struct {
	Collections *checkpoint.DiskStore
	Index       *LabelIndex
}

// Wake enqueues the Collections a Product related key can affect, or the whole
// namespace when the index cannot narrow it. Work is durable before the related
// key is acknowledged.
func (f Fanout) Wake(ctx context.Context, key types.WorkItemKey) error {
	names, ok, err := f.Index.Affected(ctx, key.Namespace, key.Name)
	if err != nil {
		return err
	}
	if !ok {
		return f.Collections.RequestCoalescedFanout(ctx, NamespaceIndex(key.Namespace))
	}
	for _, name := range names {
		if err := f.Collections.Enqueue(ctx, types.WorkItemKey{Kind: Kind, Namespace: key.Namespace, Name: name}); err != nil {
			return err
		}
	}
	return nil
}
