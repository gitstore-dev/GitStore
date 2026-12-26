// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
)

// ErrOwnerFenceClosed rejects a new blocking attachment to an owner whose
// final removal has begun. It wraps ErrConflict so existing conflict handling
// rejects the writer; the dependent is never recorded, so no blocker dangles.
var ErrOwnerFenceClosed = fmt.Errorf("%w: owner is closed to new blocking dependents", ErrConflict)

// OwnerFenceKind is the only owner kind whose final removal runs behind the
// attachment/removal fence (spec 068). Fencing every blocking attach would add
// a conditional write to dependents of owners that are never closed.
const OwnerFenceKind = "Collection"

// OwnerReferenceFenced reports whether attaching ref is a fenced new blocking
// attachment: a blocking reference to an owner kind that closes for removal.
func OwnerReferenceFenced(ref catalog.OwnerReference) bool {
	return ref.BlockOwnerDeletion && ref.Kind == OwnerFenceKind
}

// OwnerReferenceFence is the conditional fence shared by blocking-dependent
// attachment and an owner's final removal. Attachment is the dependent write
// path itself (the owner-reference projection write); it succeeds only while
// the owner's fence is open, and the same conditional write and CloseOwner
// are serialized per owner. A dependent that attaches before CloseOwner is
// seen by its blocker check; one that races it is rejected with
// ErrOwnerFenceClosed. Detachment and updates of an already attached
// dependent are never fenced.
type OwnerReferenceFence interface {
	// CloseOwner closes the owner's fence (idempotent, never reopened) and
	// then reports whether blocking dependents remain. The check runs after
	// the close, so it is the fresh fenced blocker check final removal needs.
	CloseOwner(ctx context.Context, scope OwnerReferenceScope, ownerUID string) (blocked bool, err error)
	// ReleaseOwnerFence deletes the owner's fence record after final
	// removal. The owner UID is never reused, so a missed release only leaves
	// one inert record.
	ReleaseOwnerFence(ctx context.Context, scope OwnerReferenceScope, ownerUID string) error
}
