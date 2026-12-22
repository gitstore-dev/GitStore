// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestRetiredProductDirtyWorkerCannotCertify(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		store := &scyllaDatastore{productAlphaEnabled: enabled}
		require.NoError(t, store.AdvanceProductMutationDirtyCoverage(t.Context(), 4))
		require.ErrorIs(t, store.AdvanceProductMutationDirtyCoverage(t.Context(), 0), datastore.ErrInvalidArgument)
		require.ErrorIs(t, store.AdvanceProductMutationDirtyRecovery(t.Context(), 4, 16), datastore.ErrProjectionNotReady)
		require.ErrorIs(t, store.CheckProductMutationDirtyRecovery(t.Context()), datastore.ErrProjectionNotReady)
	}
}
