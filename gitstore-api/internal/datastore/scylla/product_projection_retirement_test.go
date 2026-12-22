// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSupersedeAbortedProductRetirementAfterUpdate(t *testing.T) {
	image, _ := productRegistryCreateRecoveryFixture(t)
	row := &image.productRow
	row.ResourceVersion = "2"
	identity, err := json.Marshal(productRetirementIdentity{
		row.NamespaceUID.String(), row.Namespace, row.UID.String(), row.Name, row.APIVersion, "1",
		row.CreationTimestamp.UnixMilli(),
	})
	require.NoError(t, err)
	raw, operation, owner := string(identity), "22222222-2222-4222-8222-222222222222", ""
	nameGeneration, uidGeneration, epoch := int64(2), int64(4), int64(0)
	record := productRetirementRecord{&raw, &operation, &nameGeneration, &uidGeneration, &epoch, &owner}
	token := productRetirementToken{Operation: "33333333-3333-4333-8333-333333333333", NameGeneration: 3, UIDGeneration: 5}
	require.True(t, supersedableProductRetirement(record, token, row))
	token.UIDGeneration = 4
	require.False(t, supersedableProductRetirement(record, token, row))
	token.UIDGeneration = 5
	other := *row
	other.Name += "-other"
	require.False(t, supersedableProductRetirement(record, token, &other))
}

func TestEligibleRetiredProductProjectionVersion(t *testing.T) {
	for _, test := range []struct {
		source, retired string
		older           bool
	}{
		{"1", "2", true},
		{"9", "10", true},
		{"+001", "2", true},
		{"002", "2", false},
		{"2", "2", true},
		{"3", "2", false},
		{"legacy", "1", true},
		{"0", "1", true},
		{"-4", "1", true},
		{"", "1", false},
		{"1", "legacy", false},
		{"legacy", "legacy", true},
		{"other", "legacy", false},
	} {
		if got := eligibleRetiredProductProjectionVersion(test.source, test.retired); got != test.older {
			t.Errorf("eligibleRetiredProductProjectionVersion(%q, %q) = %t, want %t",
				test.source, test.retired, got, test.older)
		}
	}
}
