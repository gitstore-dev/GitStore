// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductBirthProjectionRequiresFrozenProof(t *testing.T) {
	namespace, uid := gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	identity, version := "birth-source", "1"
	current := productRow{NamespaceUID: namespace, Namespace: "store", UID: uid, Name: "item",
		APIVersion: "v1", Kind: "Product", CreationTimestamp: created, ResourceVersion: "3"}
	actual := current
	actual.ResourceVersion, actual.TranslationSourceIdentity = version, identity
	intent := productMutationIntent{UIDClaimGeneration: 3, OperationID: "update"}
	proof := productBirthProjectionProof{namespaceUID: namespace, name: "item", created: created,
		generation: 3, operation: "update", state: "CLAIMED", identity: &identity, version: &version}
	require.True(t, proof.authorizes(&current, &actual, intent))

	for name, mutate := range map[string]func(*productBirthProjectionProof, *productRow){
		"missing proof": func(p *productBirthProjectionProof, _ *productRow) { p.identity = nil },
		"foreign source": func(_ *productBirthProjectionProof, row *productRow) {
			row.TranslationSourceIdentity = "foreign"
		},
		"foreign namespace": func(_ *productBirthProjectionProof, row *productRow) {
			row.NamespaceUID = gocql.TimeUUID()
		},
		"foreign owner":    func(p *productBirthProjectionProof, _ *productRow) { p.operation = "other" },
		"stale generation": func(p *productBirthProjectionProof, _ *productRow) { p.generation-- },
		"same version": func(p *productBirthProjectionProof, row *productRow) {
			p.version = &current.ResourceVersion
			row.ResourceVersion = current.ResourceVersion
		},
		"retired projection": func(_ *productBirthProjectionProof, row *productRow) {
			retired := true
			row.TranslationRetired = &retired
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, row := proof, actual
			mutate(&p, &row)
			require.False(t, p.authorizes(&current, &row, intent))
		})
	}
}
