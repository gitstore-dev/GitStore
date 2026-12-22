// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"

	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestFromNamespaceRowPreservesLegacyZeroCreationTimestamp(t *testing.T) {
	uid, err := gocql.ParseUUID("00000000-0000-0000-0000-000000000001")
	require.NoError(t, err)

	namespace := fromNamespaceRow(&namespaceRow{
		UID:  uid,
		Name: "legacy-zero-birth",
	})

	require.True(t, namespace.CreationTimestamp.IsZero())
}
