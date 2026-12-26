// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"slices"
	"time"
)

// CollectionForegroundDeletionFinalizer is the shared foreground-deletion
// finalizer. The Collection controller owns it; unrelated finalizers are
// preserved by every lifecycle write.
const CollectionForegroundDeletionFinalizer = "gitstore.dev/foreground-deletion"

// MarkCollectionTerminating starts foreground termination on c: it sets the
// deletion timestamp, adds the controller finalizer and advances the resource
// version exactly once. It returns the version c had before, which the caller
// passes as the compare-and-set precondition of UpdateCollection. An already
// terminating Collection is left unchanged and reports ok=false.
func MarkCollectionTerminating(c *Collection, at time.Time) (expectedResourceVersion string, ok bool) {
	if c.DeletionTimestamp != nil {
		return c.ResourceVersion, false
	}
	expectedResourceVersion = c.ResourceVersion
	when := at.UTC()
	c.DeletionTimestamp = &when
	if !slices.Contains(c.Finalizers, CollectionForegroundDeletionFinalizer) {
		c.Finalizers = append(slices.Clone(c.Finalizers), CollectionForegroundDeletionFinalizer)
	}
	AdvanceCollectionSystemVersion(c)
	return expectedResourceVersion, true
}

// RemoveCollectionControllerFinalizer drops only the controller's finalizer,
// preserving every other one, and advances the resource version when it
// removed something.
func RemoveCollectionControllerFinalizer(c *Collection) (removed bool) {
	if !slices.Contains(c.Finalizers, CollectionForegroundDeletionFinalizer) {
		return false
	}
	c.Finalizers = slices.DeleteFunc(slices.Clone(c.Finalizers), func(f string) bool {
		return f == CollectionForegroundDeletionFinalizer
	})
	AdvanceCollectionSystemVersion(c)
	return true
}
