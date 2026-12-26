// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"slices"
)

// expectedSet is the sorted set of Product IDs a Collection should contain,
// with a seen flag per member for diffing against the published members.
//
// IDs are the opaque Relay global IDs the API serves as metadata.uid; the
// controller never decodes them and hands them back to the API verbatim, which
// alone knows their structure. The set holds one string per member (about 100
// bytes), so a 5M-member Collection needs roughly 500 MB while it reconciles.
type expectedSet struct {
	ids  []string
	seen []bool
}

func (e *expectedSet) add(id string) { e.ids = append(e.ids, id) }

// seal sorts and de-duplicates the set; call it once after the last add.
func (e *expectedSet) seal() {
	slices.Sort(e.ids)
	e.ids = slices.Compact(e.ids)
	e.seen = make([]bool, len(e.ids))
}

func (e *expectedSet) len() int { return len(e.ids) }

// mark records that id is published and reports whether it is expected.
func (e *expectedSet) mark(id string) bool {
	i, found := slices.BinarySearch(e.ids, id)
	if found {
		e.seen[i] = true
	}
	return found
}

// unseen returns the expected members that were not marked.
func (e *expectedSet) unseen() []string {
	var out []string
	for i, id := range e.ids {
		if !e.seen[i] {
			out = append(out, id)
		}
	}
	return out
}
