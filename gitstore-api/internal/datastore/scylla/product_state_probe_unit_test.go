// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type probeFixture struct {
	intent      *productMutationIntent
	name, claim productClaim
	row         *productRow
}
type probeFakeStore struct{ fixtures map[string]probeFixture }

func (f probeFakeStore) readProductMutationIntentPage(_ context.Context, _ int8, operation string, _ int, exact ...bool) ([]productMutationIntent, error) {
	if len(exact) != 1 || !exact[0] {
		return nil, errors.New("non-keyed intent read")
	}
	fixture := f.fixtures[operation]
	if fixture.intent == nil {
		return nil, nil
	}
	return []productMutationIntent{*fixture.intent}, nil
}
func (f probeFakeStore) readProductClaims(_ context.Context, row *productRow) (productClaim, productClaim, error) {
	for _, fixture := range f.fixtures {
		if fixture.claim.Found && fixture.claim.OwnerUID == row.UID {
			return fixture.name, fixture.claim, nil
		}
	}
	return productClaim{}, productClaim{}, nil
}
func (f probeFakeStore) readProductCanonicalRow(_ context.Context, _ string, _ gocql.UUID, _ time.Time, uid gocql.UUID) (*productRow, error) {
	for _, fixture := range f.fixtures {
		if fixture.row != nil && fixture.row.UID == uid {
			return fixture.row, nil
		}
	}
	return nil, datastore.ErrNotFound
}

func TestProductStateProbeUnit(t *testing.T) {
	ns := gocql.TimeUUID().String()
	namespace, _ := gocql.ParseUUID(ns)
	created := time.Now().UTC().Truncate(time.Millisecond)
	container := productPendingContainerReceipt{ContainerID: strings.Repeat("a", 64), ContainerName: "gitstore-scylla", OwnershipLabel: "gitstore.owner", Owner: "owned", Role: "scylla", VerifiedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	owned := probeOwnedReceipt{Schema: "t027.owned-keyspace/v1", Keyspace: "gs_owned", OwnershipLabel: container.OwnershipLabel, Owner: container.Owner, ContainerReceipt: container}
	pending := productPendingIntentReceipt{Schema: productPendingIntentReceiptSchema, NamespaceUID: ns, Keyspace: owned.Keyspace, ContainerReceipt: container, Count: 7}
	fixtures := map[string]probeFixture{}
	for i := 0; i < 7; i++ {
		uid := gocql.TimeUUID()
		op := gocql.TimeUUID().String()
		row := &productRow{NamespaceUID: namespace, UID: uid, Name: fmt.Sprintf("item-%d", i), CreationTimestamp: created, FenceGeneration: 4}
		ref := productPendingIntent{UID: uid.String(), OperationID: op}
		pending.Intents = append(pending.Intents, ref)
		payload, _ := json.Marshal(productMutationPayload{Next: row})
		intent := &productMutationIntent{OperationID: op, NamespaceUID: namespace, ProductUID: uid, ProductShard: productNamespaceShard(uid.String()), CreationTimestamp: created, Operation: "create", Phase: "PREPARED", NameClaimGeneration: 1, UIDClaimGeneration: 1, Payload: string(payload)}
		name := productClaim{Found: true, NamespaceUID: namespace, OwnerUID: uid, CreationTimestamp: created, State: "CLAIMED", Generation: 1, OperationID: op}
		claim := productClaim{Found: true, NamespaceUID: namespace, OwnerUID: uid, Name: row.Name, CreationTimestamp: created, State: "CLAIMED", Generation: 1, OperationID: op}
		fixture := probeFixture{intent: intent, name: name, claim: claim}
		if i >= 2 {
			fixture.name.State = "LIVE"
			fixture.claim.State = "LIVE"
			fixture.row = row
			if i == 2 {
				fixture.intent.Phase = "COMPLETE"
			} else {
				fixture.intent = nil
			}
		}
		if i == 5 {
			fixture.claim.OperationID = "different"
		}
		if i == 6 {
			fixture.row = nil
		}
		fixtures[op] = fixture
	}
	if err := probeValidate(owned, pending, owned.Keyspace, ns, 7); err != nil {
		t.Fatal(err)
	}
	results, err := probeCollect(context.Background(), pending.Intents, ns, probeNative{probeFakeStore{fixtures}})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range results {
		wantState := "absent"
		if i < 2 {
			wantState = "pending"
		}
		if i >= 2 && i < 5 {
			wantState = "completed"
		}
		wantResidue := i == 2 || i >= 5
		if v.IntentState != wantState || v.Residue != wantResidue {
			t.Errorf("item %d: %+v", i, v)
		}
		if i >= 2 && i < 5 && (v.ClaimGeneration != 1 || v.CanonicalAuthorityGeneration != 4) {
			t.Errorf("item %d conflated claim and authority generations: %+v", i, v)
		}
	}
	encoded, err := json.Marshal(probeOutput{Schema: "t027.live-state-probe/v1", Items: results})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Items []struct {
			Residue json.RawMessage `json:"residue"`
		} `json:"items"`
	}
	if err := json.Unmarshal(encoded, &wire); err != nil || len(wire.Items) != len(results) {
		t.Fatalf("probe output schema: %v", err)
	}
	var residue bool
	if err := json.Unmarshal(wire.Items[0].Residue, &residue); err != nil {
		t.Fatalf("probe residue must serialize as boolean: %v", err)
	}
	bad := pending
	bad.NamespaceUID = gocql.TimeUUID().String()
	if probeValidate(owned, bad, owned.Keyspace, ns, 7) == nil {
		t.Error("wrong namespace accepted")
	}
	bad = pending
	bad.Intents = append([]productPendingIntent(nil), pending.Intents...)
	bad.Intents[1].UID = bad.Intents[0].UID
	if probeValidate(owned, bad, owned.Keyspace, ns, 7) == nil {
		t.Error("duplicate UID accepted")
	}
	bad.Intents[1] = bad.Intents[0]
	bad.Intents[1].UID = uuid.NewString()
	if probeValidate(owned, bad, owned.Keyspace, ns, 7) == nil {
		t.Error("duplicate operation accepted")
	}
	bad = pending
	bad.Intents = bad.Intents[:6]
	if probeValidate(owned, bad, owned.Keyspace, ns, 7) == nil {
		t.Error("missing intent accepted")
	}
	if probeValidate(owned, pending, owned.Keyspace, ns, 1001) == nil {
		t.Error("oversized count accepted")
	}
	unowned := owned
	unowned.Owner = "other"
	if probeValidate(unowned, pending, owned.Keyspace, ns, 7) == nil {
		t.Error("unowned receipt accepted")
	}
	path, err := filepath.Abs("probe-oversize-" + uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	if err = file.Truncate((512 << 10) + 1); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = probeReadFile(path, 512<<10); err == nil {
		t.Error("oversized file accepted")
	}
}
