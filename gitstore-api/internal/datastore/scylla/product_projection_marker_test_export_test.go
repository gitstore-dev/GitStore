// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func ReadProductListingSweepPageForTest(ctx context.Context, store datastore.Datastore, page []byte) ([]AuthoritativeResource, []byte, error) {
	return (&scyllaProductListingSweep{store: store.(*scyllaDatastore)}).readProductListingPage(ctx, page)
}
