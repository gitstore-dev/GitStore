// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/google/uuid"
)

// productUID is a Product UID in binary form. Product UIDs are UUIDs; keeping
// 16 bytes per member bounds the expected set at about 80 MB for 5M members.
type productUID [16]byte

func parseProductUID(s string) (productUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return productUID{}, fmt.Errorf("collection: Product UID %q is not a UUID: %w", s, err)
	}
	return productUID(id), nil
}

func (u productUID) String() string { return uuid.UUID(u).String() }

// expectedSet is the sorted set of Product UIDs a Collection should contain,
// with a seen flag per member for diffing against the published members.
type expectedSet struct {
	uids   []productUID
	seen   []bool
	sealed bool
}

func (e *expectedSet) add(u productUID) { e.uids = append(e.uids, u) }

// seal sorts and de-duplicates the set; call it once after the last add.
func (e *expectedSet) seal() {
	slices.SortFunc(e.uids, func(a, b productUID) int { return bytes.Compare(a[:], b[:]) })
	e.uids = slices.Compact(e.uids)
	e.seen = make([]bool, len(e.uids))
	e.sealed = true
}

func (e *expectedSet) len() int { return len(e.uids) }

// mark records that u is published and reports whether it is expected.
func (e *expectedSet) mark(u productUID) bool {
	i, found := slices.BinarySearchFunc(e.uids, u, func(a, b productUID) int { return bytes.Compare(a[:], b[:]) })
	if found {
		e.seen[i] = true
	}
	return found
}

// unseen returns the expected members that were not marked.
func (e *expectedSet) unseen() []productUID {
	var out []productUID
	for i, u := range e.uids {
		if !e.seen[i] {
			out = append(out, u)
		}
	}
	return out
}
