// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

// ProductMutationRecoverySample describes one bounded queue page, not the
// total queue. Ages are based on the payload's datastore write timestamp.
type ProductMutationRecoverySample struct {
	Pending   int64
	Retried   int64
	Conflicts int64
	Aged      int64
	OldestAge float64
}
