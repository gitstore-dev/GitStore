// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/binary"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantLiveClaimRequiresOwnedUnclosedState(t *testing.T) {
	uid := uuid.New()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	bucket := productVariantClaimBucket(uid)
	row := &productVariantSourceRow{}
	row.UID, row.CreationTimestamp = gocql.UUID(uid), birth
	claim := &productVariantClaimOwner{
		VariantUID: uid.String(), CreationTimestamp: birth, DiscoveryBucket: &bucket, Owned: true,
	}
	require.True(t, productVariantProjectionLiveClaimMatches(row, claim))
	claim.Closed = true
	require.False(t, productVariantProjectionLiveClaimMatches(row, claim), "closed owned claims cannot qualify live rows")
	require.True(t, productVariantProjectionClosedClaimMatches(row, claim))
	claim.Closed, claim.Owned = false, false
	require.False(t, productVariantProjectionLiveClaimMatches(row, claim), "uncommitted grants cannot qualify live rows")
	require.False(t, productVariantProjectionClosedClaimMatches(row, claim))
	claim.Closed = true
	require.False(t, productVariantProjectionClosedClaimMatches(row, claim), "an unowned closure is not valid proof")
}

func TestProductVariantCanceledNameClaimRequiresExactClosedAllocation(t *testing.T) {
	uid := uuid.New()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	bucket := productVariantClaimBucket(uid)
	operation, fence := uuid.NewString(), uuid.NewString()
	row := &productVariantSourceRow{}
	row.UID, row.CreationTimestamp = gocql.UUID(uid), birth
	claim := productVariantClaimOwner{
		VariantUID: uid.String(), CreationTimestamp: birth, OperationID: operation, WriteFence: fence,
		DiscoveryBucket: &bucket, Owned: true, Closed: true,
	}
	require.True(t, productVariantProjectionCanceledNameClaimMatches(row, &claim, operation, fence))
	for _, mutate := range []func(*productVariantClaimOwner){
		func(c *productVariantClaimOwner) { c.Owned = false },
		func(c *productVariantClaimOwner) { c.Closed = false },
		func(c *productVariantClaimOwner) { c.OperationID = uuid.NewString() },
		func(c *productVariantClaimOwner) { c.WriteFence = uuid.NewString() },
		func(c *productVariantClaimOwner) { c.CreationTimestamp = birth.Add(time.Millisecond) },
		func(c *productVariantClaimOwner) { c.DiscoveryBucket = nil },
	} {
		changed := claim
		mutate(&changed)
		require.False(t, productVariantProjectionCanceledNameClaimMatches(row, &changed, operation, fence))
	}
}

func TestProductVariantProjectionForwardCheckpointScope(t *testing.T) {
	valid := func() productVariantProjectionForwardCheckpoint {
		return productVariantProjectionForwardCheckpoint{
			Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
			Pending: &productVariantProjectionCandidate{
				Namespace: "source", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: uuid.NewString(),
			},
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantProjectionForwardCheckpoint)
	}{
		{"unknown version", func(c *productVariantProjectionForwardCheckpoint) { c.Version++ }},
		{"foreign keyspace", func(c *productVariantProjectionForwardCheckpoint) { c.Keyspace = "foreign" }},
		{"foreign shard", func(c *productVariantProjectionForwardCheckpoint) { c.Shard = 64 }},
		{"reverse view", func(c *productVariantProjectionForwardCheckpoint) { c.View = "product_variants_by_global" }},
		{"reverse entry", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.Bucket = "foreign" }},
		{"negative shard", func(c *productVariantProjectionForwardCheckpoint) { c.Shard = -1 }},
		{"oversized cursor", func(c *productVariantProjectionForwardCheckpoint) { c.Cursor = make([]byte, 16385) }},
		{"closed continuation", func(c *productVariantProjectionForwardCheckpoint) { c.Exhausted = true; c.Cursor = []byte{1} }},
		{"premature end", func(c *productVariantProjectionForwardCheckpoint) { c.LastScan = time.Now() }},
		{"unknown generation", func(c *productVariantProjectionForwardCheckpoint) { c.Generation = "" }},
		{"same coverage identity", func(c *productVariantProjectionForwardCheckpoint) { c.Coverage = c.Generation }},
		{"empty namespace", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.Namespace = "" }},
		{"oversized namespace", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.Namespace = strings.Repeat("x", 254) }},
		{"invalid namespace", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.Namespace = "\x00" }},
		{"unknown birth", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.CreationTimestamp = time.Time{} }},
		{"unpersisted precision", func(c *productVariantProjectionForwardCheckpoint) {
			c.Pending.CreationTimestamp = c.Pending.CreationTimestamp.Add(time.Nanosecond)
		}},
		{"unknown UID", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.UID = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkpoint := valid()
			test.mutate(&checkpoint)
			raw, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			_, err = decodeProductVariantProjectionForwardCheckpoint(string(raw), "owned", false)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	checkpoint := valid()
	for _, anchor := range []bool{false, true} {
		if anchor {
			checkpoint.Pending = nil
		}
		raw, err := json.Marshal(checkpoint)
		require.NoError(t, err)
		decoded, err := decodeProductVariantProjectionForwardCheckpoint(string(raw), "owned", anchor)
		require.NoError(t, err)
		require.Equal(t, checkpoint, *decoded)
		_, err = decodeProductVariantProjectionForwardCheckpoint(string(raw[:len(raw)-1])+`,"Unknown":true}`, "owned", anchor)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	checkpoint = valid()
	raw, err := json.Marshal(checkpoint)
	require.NoError(t, err)
	_, err = decodeProductVariantProjectionForwardCheckpoint(string(raw), "owned", true)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "an anchor cannot discard in-flight candidate work")
}

func TestProductVariantClosedPermissionProjectionRecordsPreserveTheirScope(t *testing.T) {
	valid := func() productVariantClaimProjectionObservation {
		now := time.Now().UTC().Truncate(time.Millisecond)
		return productVariantClaimProjectionObservation{
			Work: productVariantClaimProjectionCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
				},
				Family: 9, Claim: &productVariantClaimProjectionKey{NamespaceUID: uuid.NewString(), Value: "never-assigned"},
			},
			Outcome: "CLOSED_PERMISSION", CheckedAt: now, OwnerDigest: strings.Repeat("a", 64),
			ClosedPermission: &productVariantProjectionClosedPermission{
				UID: uuid.NewString(), CreationTimestamp: now, OperationID: uuid.NewString(), WriteFenceDigest: strings.Repeat("b", 64),
			},
		}
	}
	for _, family := range []int{8, 9, 10} {
		observation := valid()
		observation.Work.Family = family
		if family == 10 {
			observation.Work.Claim.ProductUID, observation.Work.Claim.Value = uuid.NewString(), strings.Repeat("c", 64)
		}
		raw, err := json.Marshal(observation)
		require.NoError(t, err)
		decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", family, 5)
		require.NoError(t, err)
		require.Equal(t, observation, *decoded)
		future := strings.Replace(string(raw), `"ClosedPermission":{`, `"ClosedPermission":{"Future":true,`, 1)
		_, err = decodeProductVariantClaimProjectionObservation(future, "owned", family, 5)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantClaimProjectionObservation)
	}{
		{"physical role", func(o *productVariantClaimProjectionObservation) { o.Work.Family = 1 }},
		{"missing denial", func(o *productVariantClaimProjectionObservation) { o.ClosedPermission = nil }},
		{"physical match", func(o *productVariantClaimProjectionObservation) { o.Outcome = "ENTRY_MATCH" }},
		{"contributor substitution", func(o *productVariantClaimProjectionObservation) { o.Outcome = "CONTRIBUTOR_MATCH" }},
		{"missing fingerprint", func(o *productVariantClaimProjectionObservation) { o.OwnerDigest = "" }},
		{"unknown UID", func(o *productVariantClaimProjectionObservation) { o.ClosedPermission.UID = "" }},
		{"unknown operation", func(o *productVariantClaimProjectionObservation) { o.ClosedPermission.OperationID = "" }},
		{"unknown birth", func(o *productVariantClaimProjectionObservation) { o.ClosedPermission.CreationTimestamp = time.Time{} }},
		{"unpersisted precision", func(o *productVariantClaimProjectionObservation) {
			o.ClosedPermission.CreationTimestamp = o.ClosedPermission.CreationTimestamp.Add(time.Nanosecond)
		}},
		{"unknown fence", func(o *productVariantClaimProjectionObservation) { o.ClosedPermission.WriteFenceDigest = "" }},
		{"unproved retry", func(o *productVariantClaimProjectionObservation) {
			o.Outcome, o.OwnerDigest, o.Attempts = "SOURCE_MISSING", "", 1
			o.NextAttempt = o.CheckedAt.Add(time.Second)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := valid()
			test.mutate(&observation)
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", observation.Work.Family, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
}

func TestProductVariantDomainProjectionRecordsPreserveTheirScope(t *testing.T) {
	valid := func() productVariantClaimProjectionObservation {
		id := uuid.NewString()
		return productVariantClaimProjectionObservation{
			Work: productVariantClaimProjectionCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
				},
				Family: 15, Claim: &productVariantClaimProjectionKey{UID: id},
			},
			Outcome: "DOMAIN_MATCH", OwnerDigest: strings.Repeat("a", 64), CheckedAt: time.Now().UTC().Truncate(time.Millisecond),
			UID: &productVariantProjectionUID{
				Source: productVariantProjectionCandidate{Namespace: "source", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: id},
				State:  "MATCH", ResourceVersion: "7", WriteFence: uuid.NewString(),
			},
			Domain: &productVariantProjectionDomain{
				NamespaceUID: uuid.NewString(), NamespaceEpoch: 5, RepositoryUID: uuid.NewString(), RepositoryEpoch: 3,
			},
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantClaimProjectionObservation)
	}{
		{"wrong role", func(o *productVariantClaimProjectionObservation) { o.Work.Family = 13 }},
		{"point proof only", func(o *productVariantClaimProjectionObservation) { o.Outcome, o.Domain = "UID_MATCH", nil }},
		{"missing domain", func(o *productVariantClaimProjectionObservation) { o.Domain = nil }},
		{"missing source", func(o *productVariantClaimProjectionObservation) { o.UID = nil }},
		{"canceled domain", func(o *productVariantClaimProjectionObservation) { o.UID.State = "CANCELED_MATCH" }},
		{"retired domain", func(o *productVariantClaimProjectionObservation) { o.UID.State = "RETIRED_MATCH" }},
		{"invalid Namespace", func(o *productVariantClaimProjectionObservation) { o.Domain.NamespaceUID = uuid.Nil.String() }},
		{"negative epoch", func(o *productVariantClaimProjectionObservation) { o.Domain.NamespaceEpoch = -1 }},
		{"future membership", func(o *productVariantClaimProjectionObservation) { o.Domain.RepositoryEpoch = 6 }},
		{"missing membership epoch", func(o *productVariantClaimProjectionObservation) { o.Domain.RepositoryEpoch = 0 }},
		{"foreign empty membership", func(o *productVariantClaimProjectionObservation) { o.Domain.RepositoryUID = "" }},
		{"missing digest", func(o *productVariantClaimProjectionObservation) { o.OwnerDigest = "" }},
		{"live excluded source", func(o *productVariantClaimProjectionObservation) { o.Outcome, o.Domain = "DOMAIN_NOT_LIVE", nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := valid()
			test.mutate(&observation)
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", observation.Work.Family, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	for _, state := range []string{"MATCH", "RETIRED_MATCH", "CANCELED_MATCH"} {
		observation := valid()
		if state != "MATCH" {
			observation.UID.State, observation.Outcome, observation.Domain = state, "DOMAIN_NOT_LIVE", nil
		}
		raw, err := json.Marshal(observation)
		require.NoError(t, err)
		decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", 15, 5)
		require.NoError(t, err)
		require.Equal(t, observation, *decoded)
		if state == "MATCH" {
			raw = []byte(strings.Replace(string(raw), `"NamespaceEpoch":`, `"Future":true,"NamespaceEpoch":`, 1))
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", 15, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		}
	}
}

func TestProductVariantUIDProjectionRecordsPreserveTheirScope(t *testing.T) {
	valid := func() productVariantClaimProjectionObservation {
		id := uuid.NewString()
		return productVariantClaimProjectionObservation{
			Work: productVariantClaimProjectionCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
				},
				Family: 13, Claim: &productVariantClaimProjectionKey{UID: id},
			},
			Outcome: "UID_MATCH", OwnerDigest: strings.Repeat("a", 64), CheckedAt: time.Now().UTC().Truncate(time.Millisecond),
			UID: &productVariantProjectionUID{
				Source: productVariantProjectionCandidate{Namespace: "source", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: id},
				State:  "CANCELED_MATCH", ResourceVersion: "7", WriteFence: uuid.NewString(),
			},
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantClaimProjectionObservation)
	}{
		{"missing UID", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.UID = "" }},
		{"zero UID", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.UID = uuid.Nil.String() }},
		{"name key", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.Value = "name" }},
		{"namespace key", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.NamespaceUID = uuid.NewString() }},
		{"receipt key on allocation", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.Kind = "ProductVariant" }},
		{"missing proof", func(o *productVariantClaimProjectionObservation) { o.UID = nil }},
		{"foreign source", func(o *productVariantClaimProjectionObservation) { o.UID.Source.UID = uuid.NewString() }},
		{"physical-only proof", func(o *productVariantClaimProjectionObservation) { o.Outcome = "ENTRY_MATCH"; o.UID = nil }},
		{"missing source version", func(o *productVariantClaimProjectionObservation) { o.UID.ResourceVersion = "" }},
		{"missing source fence", func(o *productVariantClaimProjectionObservation) { o.UID.WriteFence = "" }},
		{"unproved state", func(o *productVariantClaimProjectionObservation) { o.UID.State = "SOURCE_MISSING" }},
		{"canceled acceptance receipt", func(o *productVariantClaimProjectionObservation) {
			o.Work.Family = 14
			o.Work.Claim.Kind = "ProductVariant"
		}},
		{"foreign receipt proof", func(o *productVariantClaimProjectionObservation) {
			o.Work.Family, o.Work.Claim.Kind, o.UID.State = 14, "Product", "MATCH"
		}},
		{"skip allocation", func(o *productVariantClaimProjectionObservation) {
			o.Outcome = "ENTRY_OUT_OF_SCOPE"
			o.UID = nil
			o.OwnerDigest = ""
		}},
		{"skip own Kind", func(o *productVariantClaimProjectionObservation) {
			o.Work.Family, o.Work.Claim.Kind, o.Outcome, o.UID, o.OwnerDigest = 14, "ProductVariant", "ENTRY_OUT_OF_SCOPE", nil, ""
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := valid()
			test.mutate(&observation)
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", observation.Work.Family, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	for _, state := range []string{"MATCH", "RETIRED_MATCH", "CANCELED_MATCH"} {
		observation := valid()
		observation.UID.State = state
		raw, err := json.Marshal(observation)
		require.NoError(t, err)
		decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", 13, 5)
		require.NoError(t, err)
		require.Equal(t, observation, *decoded)
		raw = []byte(strings.Replace(string(raw), `"State":`, `"Future":true,"State":`, 1))
		_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", 13, 5)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

func TestProductVariantMissingKeyAuthorityDoesNotConsumeUIDClaimCandidate(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	observation := productVariantClaimProjectionObservation{
		Work: productVariantClaimProjectionCheckpoint{
			productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
				Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
			},
			Family: 13, Claim: &productVariantClaimProjectionKey{UID: uuid.NewString()},
		},
		Outcome: "SOURCE_MISSING", Attempts: 1, CheckedAt: now, NextAttempt: now.Add(time.Second),
	}
	raw, err := json.Marshal(observation)
	require.NoError(t, err)
	decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", 13, 5)
	require.NoError(t, err)
	require.False(t, decoded.finished(), "a missing authoritative key row is unresolved, not proof that a UID claim can be discarded")
	require.Nil(t, decoded.UID)
	require.Empty(t, decoded.OwnerDigest)
}

func TestProductVariantRetiredClaimLaneKeepsRootCheckpointButRejectsOldWork(t *testing.T) {
	root := productVariantClaimProjectionCheckpoint{
		productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
			Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
		},
		Family: 16,
	}
	raw, err := json.Marshal(root)
	require.NoError(t, err)
	decoded, err := decodeProductVariantClaimProjectionCheckpoint(string(raw), "owned", true)
	require.NoError(t, err)
	require.Equal(t, root, *decoded)

	root.Claim = &productVariantClaimProjectionKey{
		Namespace: "legacy", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: uuid.NewString(),
	}
	raw, err = json.Marshal(root)
	require.NoError(t, err)
	_, err = decodeProductVariantClaimProjectionCheckpoint(string(raw), "owned", false)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "retired retained-source work cannot be treated as authority")
}

func TestProductVariantClaimProjectionRecordsPreserveTheirScope(t *testing.T) {
	valid := func() productVariantClaimProjectionObservation {
		return productVariantClaimProjectionObservation{
			Work: productVariantClaimProjectionCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
				},
				Family: 2, Claim: &productVariantClaimProjectionKey{NamespaceUID: uuid.NewString(), Value: "assigned", Bucket: "pv-claim-v1/05"},
			},
			Outcome: "ENTRY_MATCH", OwnerDigest: strings.Repeat("a", 64), CheckedAt: time.Now().UTC().Truncate(time.Millisecond),
		}
	}
	t.Run("source checkpoint cannot become claim discovery", func(t *testing.T) {
		raw, err := json.Marshal(valid().Work.productVariantProjectionForwardCheckpoint)
		require.NoError(t, err)
		_, err = decodeProductVariantClaimProjectionCheckpoint(string(raw), "owned", false)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	})
	for _, test := range []struct {
		name   string
		mutate func(*productVariantClaimProjectionObservation)
	}{
		{"foreign keyspace", func(o *productVariantClaimProjectionObservation) { o.Work.Keyspace = "foreign" }},
		{"foreign family", func(o *productVariantClaimProjectionObservation) { o.Work.Family++ }},
		{"unknown family", func(o *productVariantClaimProjectionObservation) {
			o.Work.Family = len(productVariantClaimProjectionFamilies)
		}},
		{"foreign shard", func(o *productVariantClaimProjectionObservation) { o.Work.Shard++ }},
		{"reused generation", func(o *productVariantClaimProjectionObservation) { o.Work.Coverage = o.Work.Generation }},
		{"source candidate", func(o *productVariantClaimProjectionObservation) {
			o.Work.Pending = &productVariantProjectionCandidate{}
		}},
		{"source view", func(o *productVariantClaimProjectionObservation) { o.Work.View = "product_variants_by_global" }},
		{"missing key", func(o *productVariantClaimProjectionObservation) { o.Work.Claim = nil }},
		{"unknown Namespace", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.NamespaceUID = "" }},
		{"invalid value", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.Value = "\x00" }},
		{"unbounded value", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.Value = strings.Repeat("x", 4097) }},
		{"foreign Product scope", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.ProductUID = uuid.NewString() }},
		{"missing reverse bucket", func(o *productVariantClaimProjectionObservation) { o.Work.Claim.Bucket = "" }},
		{"saved discovery cursor", func(o *productVariantClaimProjectionObservation) { o.Work.Cursor = []byte{1} }},
		{"serving assertion", func(o *productVariantClaimProjectionObservation) { o.Outcome = "SERVING" }},
		{"source assertion", func(o *productVariantClaimProjectionObservation) { o.Outcome = "MATCH" }},
		{"unknown owner", func(o *productVariantClaimProjectionObservation) { o.OwnerDigest = "" }},
		{"noncanonical digest", func(o *productVariantClaimProjectionObservation) { o.OwnerDigest = strings.Repeat("A", 64) }},
		{"unproved missing owner", func(o *productVariantClaimProjectionObservation) { o.Outcome = "OWNER_MISSING" }},
		{"claimed absent owner", func(o *productVariantClaimProjectionObservation) { o.Outcome = "ENTRY_GONE" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := valid()
			test.mutate(&observation)
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", 2, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	for family, layout := range productVariantClaimProjectionFamilies {
		if layout.table == "" {
			continue
		}
		observation := valid()
		observation.Work.Family = family
		if layout.combination {
			observation.Work.Claim.ProductUID, observation.Work.Claim.Value = uuid.NewString(), strings.Repeat("a", 64)
		} else if layout.head {
			observation.Work.Claim.ProductUID, observation.Work.Claim.Value = uuid.NewString(), ""
		} else if layout.uidAuthority() {
			observation.Work.Claim = &productVariantClaimProjectionKey{UID: uuid.NewString()}
			if layout.receipt() {
				observation.Work.Claim.Kind = "ProductVariant"
			}
		}
		outcomes := []string{"ENTRY_MATCH", "ENTRY_GONE", "OWNER_INVALID"}
		if layout.parent {
			outcomes = append(outcomes, "PARENT_MISSING", "PARENT_UNVERIFIED")
		} else if layout.children {
			outcomes = append(outcomes, "CHILDREN_UNVERIFIED", "COUNTING")
		} else if layout.contributor || layout.uidAuthority() {
			outcomes = append(outcomes, "SOURCE_MISSING", "SOURCE_MISMATCH", "SOURCE_UNVERIFIED")
			if layout.column == "name" {
				outcomes = append(outcomes, "CHILD_UNVERIFIED")
			}
		}
		for _, outcome := range outcomes {
			observation.Outcome, observation.OwnerDigest = outcome, ""
			observation.Contributor = nil
			observation.Parent = nil
			observation.Children = nil
			observation.UID = nil
			observation.Domain = nil
			observation.Attempts, observation.NextAttempt = 0, time.Time{}
			if outcome == "ENTRY_MATCH" {
				observation.OwnerDigest = strings.Repeat("a", 64)
				if layout.contributor {
					observation.Outcome = "CONTRIBUTOR_MATCH"
					observation.Contributor = &productVariantProjectionContributor{
						Source: productVariantProjectionCandidate{
							Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: uuid.NewString(),
						},
						ResourceVersion: "7", WriteFence: uuid.NewString(),
					}
				}
				if layout.parent {
					observation.Outcome = "PARENT_MATCH"
					observation.Parent = &productVariantProjectionParent{
						Source: productVariantProjectionCandidate{
							Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: observation.Work.Claim.ProductUID,
						},
						Name: "parent", ResourceVersion: "7", MetadataDigest: strings.Repeat("b", 64),
					}
				}
				if layout.children {
					observation.Outcome = "CHILDREN_MATCH"
				}
				if layout.uidAuthority() {
					observation.Outcome = "UID_MATCH"
					observation.UID = &productVariantProjectionUID{
						Source: productVariantProjectionCandidate{
							Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: observation.Work.Claim.UID,
						},
						State: "MATCH", ResourceVersion: "7", WriteFence: uuid.NewString(),
					}
				}
				if layout.domain {
					observation.Outcome = "DOMAIN_MATCH"
					observation.Domain = &productVariantProjectionDomain{NamespaceUID: uuid.NewString(), NamespaceEpoch: 5}
				}
			} else if outcome != "ENTRY_GONE" {
				observation.Attempts, observation.NextAttempt = 1, observation.CheckedAt.Add(time.Second)
			}
			if layout.children && (outcome == "ENTRY_MATCH" || outcome == "COUNTING") {
				observation.Attempts, observation.NextAttempt = 0, time.Time{}
				observation.Children = &productVariantProjectionChildren{
					Parent: productVariantProjectionParent{
						Source: productVariantProjectionCandidate{
							Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: observation.Work.Claim.ProductUID,
						},
						Name: "parent", ResourceVersion: "7", MetadataDigest: strings.Repeat("b", 64),
					},
					HeadDigest: strings.Repeat("a", 64), Epoch: 1, Phase: datastore.ProductVariantRelationStable, Shard: 64,
				}
			}
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", family, 5)
			require.NoError(t, err)
			require.Equal(t, observation, *decoded)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw[:len(raw)-1])+`,"Unknown":true}`, "owned", family, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		}
		raw, err := json.Marshal(observation.Work)
		require.NoError(t, err)
		_, err = decodeProductVariantClaimProjectionCheckpoint(string(raw), "owned", true)
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "an anchor cannot discard in-flight claim work")
	}
	t.Run("physical and contributor evidence cannot substitute", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			mutate func(*productVariantClaimProjectionObservation)
		}{
			{"physical outcome", func(o *productVariantClaimProjectionObservation) { o.Outcome = "ENTRY_MATCH" }},
			{"physical role", func(o *productVariantClaimProjectionObservation) { o.Work.Family = 0 }},
			{"missing contributor", func(o *productVariantClaimProjectionObservation) { o.Contributor = nil }},
			{"absent entry with contributor", func(o *productVariantClaimProjectionObservation) {
				o.Outcome, o.OwnerDigest = "ENTRY_GONE", ""
			}},
			{"unknown source", func(o *productVariantClaimProjectionObservation) { o.Contributor.Source.UID = "" }},
			{"unassigned source bucket", func(o *productVariantClaimProjectionObservation) { o.Contributor.Source.Bucket = "foreign" }},
			{"unknown source birth", func(o *productVariantClaimProjectionObservation) {
				o.Contributor.Source.CreationTimestamp = time.Time{}
			}},
			{"unknown source version", func(o *productVariantClaimProjectionObservation) { o.Contributor.ResourceVersion = "" }},
			{"unknown source fence", func(o *productVariantClaimProjectionObservation) { o.Contributor.WriteFence = "" }},
			{"retired name assignment", func(o *productVariantClaimProjectionObservation) { o.Contributor.Retired = true }},
			{"unproved contributor", func(o *productVariantClaimProjectionObservation) {
				o.Outcome, o.OwnerDigest, o.Attempts = "SOURCE_UNVERIFIED", "", 1
				o.NextAttempt = o.CheckedAt.Add(time.Second)
			}},
		} {
			t.Run(test.name, func(t *testing.T) {
				observation := valid()
				observation.Work.Family = 8
				observation.Outcome = "CONTRIBUTOR_MATCH"
				observation.Contributor = &productVariantProjectionContributor{
					Source: productVariantProjectionCandidate{
						Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: uuid.NewString(),
					},
					ResourceVersion: "7", WriteFence: uuid.NewString(),
				}
				test.mutate(&observation)
				raw, err := json.Marshal(observation)
				require.NoError(t, err)
				_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", observation.Work.Family, 5)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			})
		}
		t.Run("bound child evidence cannot bypass source and parent scope", func(t *testing.T) {
			for _, test := range []struct {
				name   string
				mutate func(*productVariantClaimProjectionObservation)
			}{
				{"missing bound marker", func(o *productVariantClaimProjectionObservation) { o.Contributor.Bound = false }},
				{"missing child", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child = nil }},
				{"SKU role", func(o *productVariantClaimProjectionObservation) { o.Work.Family = 9 }},
				{"foreign Namespace", func(o *productVariantClaimProjectionObservation) {
					o.Contributor.Child.Key.NamespaceUID = uuid.NewString()
				}},
				{"foreign parent", func(o *productVariantClaimProjectionObservation) {
					o.Contributor.Child.Parent.Source.UID = uuid.NewString()
				}},
				{"foreign parent Namespace", func(o *productVariantClaimProjectionObservation) {
					o.Contributor.Child.Parent.Source.Namespace = "replacement"
				}},
				{"unknown head", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child.Epoch = 0 }},
				{"overflow epoch", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child.Epoch = uint64(1) << 63 }},
				{"pending head", func(o *productVariantClaimProjectionObservation) {
					o.Contributor.Child.Phase = datastore.ProductVariantRelationUpdating
				}},
				{"negative count", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child.BlockingCount = -1 }},
				{"unaccounted blocker", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child.BlockingCount = 0 }},
				{"missing fingerprint", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child.HeadDigest = "" }},
				{"unknown parent version", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child.Parent.ResourceVersion = "" }},
				{"retired parent is not live child evidence", func(o *productVariantClaimProjectionObservation) { o.Contributor.Child.Parent.Retired = true }},
			} {
				t.Run(test.name, func(t *testing.T) {
					observation := valid()
					observation.Work.Family, observation.Outcome = 8, "CONTRIBUTOR_MATCH"
					uid := uuid.NewString()
					observation.Contributor = &productVariantProjectionContributor{
						Source: productVariantProjectionCandidate{
							Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: uuid.NewString(),
						},
						ResourceVersion: "7", WriteFence: uuid.NewString(), Bound: true,
						Child: &productVariantProjectionChild{
							Key:   datastore.ProductVariantRelationKey{NamespaceUID: observation.Work.Claim.NamespaceUID, ProductUID: uid},
							Epoch: 1, Phase: datastore.ProductVariantRelationStable, Blocking: true, BlockingCount: 1, HeadDigest: strings.Repeat("b", 64),
							Parent: productVariantProjectionParent{
								Source: productVariantProjectionCandidate{
									Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: uid,
								},
								Name: "parent", ResourceVersion: "7", MetadataDigest: strings.Repeat("c", 64),
							},
						},
					}
					raw, err := json.Marshal(observation)
					require.NoError(t, err)
					decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", 8, 5)
					require.NoError(t, err)
					require.Equal(t, observation, *decoded)
					test.mutate(&observation)
					raw, err = json.Marshal(observation)
					require.NoError(t, err)
					_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", observation.Work.Family, 5)
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
				})
			}
		})
		t.Run("parent evidence is bounded and independently scoped", func(t *testing.T) {
			for _, test := range []struct {
				name   string
				mutate func(*productVariantClaimProjectionObservation)
			}{
				{"physical role", func(o *productVariantClaimProjectionObservation) { o.Work.Family = 6 }},
				{"physical match", func(o *productVariantClaimProjectionObservation) { o.Outcome = "ENTRY_MATCH" }},
				{"missing parent", func(o *productVariantClaimProjectionObservation) { o.Parent = nil }},
				{"foreign Product", func(o *productVariantClaimProjectionObservation) { o.Parent.Source.UID = uuid.NewString() }},
				{"unknown parent birth", func(o *productVariantClaimProjectionObservation) { o.Parent.Source.CreationTimestamp = time.Time{} }},
				{"source view evidence", func(o *productVariantClaimProjectionObservation) { o.Parent.Source.Bucket = "foreign" }},
				{"unknown name", func(o *productVariantClaimProjectionObservation) { o.Parent.Name = "" }},
				{"invalid name", func(o *productVariantClaimProjectionObservation) { o.Parent.Name = "\x00" }},
				{"unbounded name", func(o *productVariantClaimProjectionObservation) { o.Parent.Name = strings.Repeat("x", 254) }},
				{"unknown version", func(o *productVariantClaimProjectionObservation) { o.Parent.ResourceVersion = "" }},
				{"unbounded version", func(o *productVariantClaimProjectionObservation) { o.Parent.ResourceVersion = strings.Repeat("x", 257) }},
				{"unknown snapshot", func(o *productVariantClaimProjectionObservation) { o.Parent.MetadataDigest = "" }},
				{"noncanonical snapshot", func(o *productVariantClaimProjectionObservation) { o.Parent.MetadataDigest = strings.Repeat("B", 64) }},
				{"absent entry with parent", func(o *productVariantClaimProjectionObservation) {
					o.Outcome, o.OwnerDigest = "ENTRY_GONE", ""
				}},
				{"unproved parent", func(o *productVariantClaimProjectionObservation) {
					o.Outcome, o.OwnerDigest, o.Attempts = "PARENT_UNVERIFIED", "", 1
					o.NextAttempt = o.CheckedAt.Add(time.Second)
				}},
			} {
				t.Run(test.name, func(t *testing.T) {
					observation := valid()
					observation.Work.Family, observation.Work.Claim.Value = 11, ""
					observation.Work.Claim.ProductUID = uuid.NewString()
					observation.Outcome = "PARENT_MATCH"
					observation.Parent = &productVariantProjectionParent{
						Source: productVariantProjectionCandidate{
							Namespace: "source", CreationTimestamp: observation.CheckedAt, UID: observation.Work.Claim.ProductUID,
						},
						Name: "parent", ResourceVersion: "7", MetadataDigest: strings.Repeat("b", 64),
					}
					test.mutate(&observation)
					raw, err := json.Marshal(observation)
					require.NoError(t, err)
					_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", observation.Work.Family, 5)
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
				})
			}
		})
	})
	for _, invalid := range []string{"unknown Product", "malformed Product", "noncanonical hash", "missing hash"} {
		t.Run(invalid, func(t *testing.T) {
			observation := valid()
			observation.Work.Family = 4
			observation.Work.Claim.ProductUID, observation.Work.Claim.Value = uuid.NewString(), strings.Repeat("a", 64)
			switch invalid {
			case "unknown Product":
				observation.Work.Claim.ProductUID = ""
			case "malformed Product":
				observation.Work.Claim.ProductUID = "foreign"
			case "noncanonical hash":
				observation.Work.Claim.Value = strings.Repeat("A", 64)
			case "missing hash":
				observation.Work.Claim.Value = ""
			}
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", 4, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	t.Run("head keys cannot borrow claim values", func(t *testing.T) {
		for _, family := range []int{6, 7} {
			observation := valid()
			observation.Work.Family = family
			observation.Work.Claim.ProductUID = uuid.NewString()
			for _, value := range []string{"assigned", strings.Repeat("a", 64)} {
				observation.Work.Claim.Value = value
				raw, err := json.Marshal(observation)
				require.NoError(t, err)
				_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", family, 5)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
			observation.Work.Claim.Value, observation.Work.Claim.ProductUID = "", ""
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", family, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired, "head inventory retains exact Product identity")
		}
	})
}

func TestProductVariantProjectionChildrenRecordsPreserveFoldScope(t *testing.T) {
	valid := func() productVariantClaimProjectionObservation {
		now := time.Now().UTC().Truncate(time.Millisecond)
		key := &productVariantClaimProjectionKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
		return productVariantClaimProjectionObservation{
			Work: productVariantClaimProjectionCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
				},
				Family: 12, Claim: key,
			},
			Outcome: "CHILDREN_MATCH", OwnerDigest: strings.Repeat("a", 64), CheckedAt: now,
			Children: &productVariantProjectionChildren{
				Parent: productVariantProjectionParent{
					Source: productVariantProjectionCandidate{Namespace: "source", UID: key.ProductUID, CreationTimestamp: now},
					Name:   "parent", ResourceVersion: "7", MetadataDigest: strings.Repeat("b", 64),
				},
				HeadDigest: strings.Repeat("a", 64), Epoch: 1, Phase: datastore.ProductVariantRelationStable,
				Count: 1, Expected: 1, Shard: 64,
			},
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantClaimProjectionObservation)
	}{
		{"missing count proof", func(o *productVariantClaimProjectionObservation) { o.Children = nil }},
		{"physical role", func(o *productVariantClaimProjectionObservation) { o.Work.Family = 6 }},
		{"parent-only role", func(o *productVariantClaimProjectionObservation) { o.Work.Family = 11 }},
		{"retired parent is not live count evidence", func(o *productVariantClaimProjectionObservation) { o.Children.Parent.Retired = true }},
		{"absent source is not live parent evidence", func(o *productVariantClaimProjectionObservation) { o.Children.Parent.SourceAbsent = true }},
		{"physical outcome", func(o *productVariantClaimProjectionObservation) { o.Outcome = "ENTRY_MATCH" }},
		{"foreign Product", func(o *productVariantClaimProjectionObservation) { o.Children.Parent.Source.UID = uuid.NewString() }},
		{"unbounded version", func(o *productVariantClaimProjectionObservation) {
			o.Children.Parent.ResourceVersion = strings.Repeat("x", 257)
		}},
		{"unknown head", func(o *productVariantClaimProjectionObservation) { o.Children.HeadDigest = "" }},
		{"changed head", func(o *productVariantClaimProjectionObservation) { o.Children.HeadDigest = strings.Repeat("c", 64) }},
		{"unknown epoch", func(o *productVariantClaimProjectionObservation) { o.Children.Epoch = 0 }},
		{"unbounded epoch", func(o *productVariantClaimProjectionObservation) { o.Children.Epoch = uint64(1) << 63 }},
		{"pending phase", func(o *productVariantClaimProjectionObservation) {
			o.Children.Phase = datastore.ProductVariantRelationUpdating
		}},
		{"removed phase without historical proof", func(o *productVariantClaimProjectionObservation) {
			o.Children.Phase, o.Children.Count, o.Children.Expected = datastore.ProductVariantRelationRemoved, 0, 0
		}},
		{"removed phase with blockers", func(o *productVariantClaimProjectionObservation) {
			o.Children.Phase, o.Children.Parent.Retired = datastore.ProductVariantRelationRemoved, true
		}},
		{"negative count", func(o *productVariantClaimProjectionObservation) { o.Children.Count = -1 }},
		{"mismatched count", func(o *productVariantClaimProjectionObservation) { o.Children.Expected++ }},
		{"overflow count", func(o *productVariantClaimProjectionObservation) { o.Children.Count++ }},
		{"incomplete ranges", func(o *productVariantClaimProjectionObservation) { o.Children.Shard = 63 }},
		{"foreign range", func(o *productVariantClaimProjectionObservation) { o.Children.Shard = 65 }},
		{"unconsumed source", func(o *productVariantClaimProjectionObservation) {
			o.Children.Pending = &productVariantProjectionCandidate{}
		}},
		{"unfinished position", func(o *productVariantClaimProjectionObservation) {
			o.Children.Cursor = &productVariantProjectionCandidate{}
		}},
		{"progress is not a match", func(o *productVariantClaimProjectionObservation) { o.Outcome = "COUNTING" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := valid()
			raw, err := json.Marshal(observation)
			require.NoError(t, err)
			decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", 12, 5)
			require.NoError(t, err)
			require.Equal(t, observation, *decoded)
			test.mutate(&observation)
			raw, err = json.Marshal(observation)
			require.NoError(t, err)
			_, err = decodeProductVariantClaimProjectionObservation(string(raw), "owned", observation.Work.Family, 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	t.Run("retired parent evidence round trips without becoming live proof", func(t *testing.T) {
		observation := valid()
		observation.Work.Family, observation.Outcome = 11, "PARENT_MATCH"
		observation.Parent = &observation.Children.Parent
		observation.Children = nil
		observation.Parent.Retired = true
		observation.Parent.SourceAbsent = true
		raw, err := json.Marshal(observation)
		require.NoError(t, err)
		decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", 11, 5)
		require.NoError(t, err)
		require.Equal(t, observation, *decoded)
		require.True(t, decoded.Parent.Retired)
	})
	t.Run("removed count requires historical parent evidence and exact zero", func(t *testing.T) {
		observation := valid()
		observation.Children.Parent.Retired = true
		observation.Children.Phase = datastore.ProductVariantRelationRemoved
		observation.Children.Count, observation.Children.Expected = 0, 0
		raw, err := json.Marshal(observation)
		require.NoError(t, err)
		decoded, err := decodeProductVariantClaimProjectionObservation(string(raw), "owned", 12, 5)
		require.NoError(t, err)
		require.Equal(t, observation, *decoded)
	})
}

func TestProductVariantProjectionReverseCheckpointScope(t *testing.T) {
	valid := func() productVariantProjectionForwardCheckpoint {
		return productVariantProjectionForwardCheckpoint{
			Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(),
			Shard: 5, View: "product_variants_by_global",
			Pending: &productVariantProjectionCandidate{
				Namespace: "source", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: uuid.NewString(), Bucket: "global/05",
			},
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantProjectionForwardCheckpoint)
	}{
		{"missing view", func(c *productVariantProjectionForwardCheckpoint) { c.View = "" }},
		{"authority instead of view", func(c *productVariantProjectionForwardCheckpoint) { c.View = "product_variants_by_key" }},
		{"claim view with different key", func(c *productVariantProjectionForwardCheckpoint) { c.View = "product_variant_names_by_bucket" }},
		{"missing bucket", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.Bucket = "" }},
		{"oversized bucket", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.Bucket = strings.Repeat("x", 4097) }},
		{"invalid bucket", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.Bucket = "\x00" }},
		{"unknown source", func(c *productVariantProjectionForwardCheckpoint) { c.Pending.UID = "" }},
		{"foreign shard", func(c *productVariantProjectionForwardCheckpoint) { c.Shard = 64 }},
		{"reused generation", func(c *productVariantProjectionForwardCheckpoint) { c.Generation = c.Coverage }},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkpoint := valid()
			test.mutate(&checkpoint)
			raw, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			_, err = decodeProductVariantProjectionCheckpoint(string(raw), "owned", false, true)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	for _, projection := range productVariantProjectionReverseViews {
		checkpoint := valid()
		checkpoint.View = projection.view
		checkpoint.Cursor = make([]byte, 16384)
		raw, err := json.Marshal(checkpoint)
		require.NoError(t, err)
		decoded, err := decodeProductVariantProjectionCheckpoint(string(raw), "owned", false, true)
		require.NoError(t, err)
		require.Equal(t, checkpoint, *decoded)
		_, err = decodeProductVariantProjectionCheckpoint(string(raw), "owned", true, true)
		require.ErrorIs(t, err, datastore.ErrRepairRequired, "an anchor cannot discard an unconsumed reverse candidate")
		_, err = decodeProductVariantProjectionCheckpoint(string(raw[:len(raw)-1])+`,"Unknown":true}`, "owned", false, true)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

func TestProductVariantProjectionReverseObservationCannotBecomeForwardEvidence(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	observation := productVariantProjectionVerification{
		Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
		Pending: productVariantProjectionCandidate{Namespace: "source", CreationTimestamp: now, UID: uuid.NewString(), Bucket: "global/05"},
		View:    "product_variants_by_global", Outcome: "VIEW_GONE", CheckedAt: now,
	}
	for _, outcome := range []string{"VIEW_GONE", "MATCH", "VIEW_UNEXPECTED"} {
		observation.Outcome, observation.Attempts, observation.NextAttempt = outcome, 0, time.Time{}
		observation.ResourceVersion, observation.WriteFence = "", ""
		if outcome == "MATCH" {
			observation.ResourceVersion, observation.WriteFence = "7", uuid.NewString()
		} else if outcome == "VIEW_UNEXPECTED" {
			observation.Attempts, observation.NextAttempt = 1, now.Add(time.Second)
		}
		raw, err := json.Marshal(observation)
		require.NoError(t, err)
		decoded, err := decodeProductVariantProjectionVerificationDirection(string(raw), "owned", 5, observation.View)
		require.NoError(t, err)
		require.Equal(t, observation, *decoded)
		_, err = decodeProductVariantProjectionVerification(string(raw), "owned", 5)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
		_, err = decodeProductVariantProjectionVerificationDirection(string(raw), "owned", 5, "product_variants_by_pending")
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	observation.View, observation.Pending.Bucket, observation.Outcome = "", "", "VIEW_GONE"
	observation.Attempts, observation.NextAttempt = 0, time.Time{}
	raw, err := json.Marshal(observation)
	require.NoError(t, err)
	_, err = decodeProductVariantProjectionVerification(string(raw), "owned", 5)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "view absence proves neither a source version nor forward correspondence")
	observation.View, observation.Pending.Bucket, observation.Outcome = "product_variants_by_global", "global/05", "CANCELED_MATCH"
	observation.ResourceVersion, observation.WriteFence = "7", uuid.NewString()
	raw, err = json.Marshal(observation)
	require.NoError(t, err)
	_, err = decodeProductVariantProjectionVerificationDirection(string(raw), "owned", 5, observation.View)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "cancellation cannot certify absence of a reverse entry")
}

func TestProductVariantProjectionVerificationRetainsScopedRetry(t *testing.T) {
	valid := func() productVariantProjectionVerification {
		now := time.Now().UTC().Truncate(time.Millisecond)
		return productVariantProjectionVerification{
			Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(), Shard: 5,
			Pending: productVariantProjectionCandidate{Namespace: "source", CreationTimestamp: now, UID: uuid.NewString()},
			Outcome: "BUCKET_MISMATCH", Attempts: 1, CheckedAt: now, NextAttempt: now.Add(time.Second),
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantProjectionVerification)
	}{
		{"unknown protocol", func(v *productVariantProjectionVerification) { v.Version = 99 }},
		{"foreign keyspace", func(v *productVariantProjectionVerification) { v.Keyspace = "foreign" }},
		{"foreign lane", func(v *productVariantProjectionVerification) { v.Shard++ }},
		{"unknown generation", func(v *productVariantProjectionVerification) { v.Generation = "" }},
		{"reused coverage", func(v *productVariantProjectionVerification) { v.Coverage = v.Generation }},
		{"missing candidate", func(v *productVariantProjectionVerification) { v.Pending.UID = "" }},
		{"missing observation", func(v *productVariantProjectionVerification) { v.CheckedAt = time.Time{} }},
		{"unknown outcome", func(v *productVariantProjectionVerification) { v.Outcome = "SERVING" }},
		{"discarded retry", func(v *productVariantProjectionVerification) { v.Attempts = 0 }},
		{"unbounded retry", func(v *productVariantProjectionVerification) { v.Attempts = 8 }},
		{"missing retry delay", func(v *productVariantProjectionVerification) { v.NextAttempt = time.Time{} }},
		{"arbitrary retry delay", func(v *productVariantProjectionVerification) { v.NextAttempt = v.CheckedAt.Add(time.Hour) }},
		{"unproved source version", func(v *productVariantProjectionVerification) { v.ResourceVersion = "7" }},
		{"unproved source fence", func(v *productVariantProjectionVerification) { v.WriteFence = uuid.NewString() }},
		{"unproved match", func(v *productVariantProjectionVerification) {
			v.Outcome, v.Attempts, v.NextAttempt = "MATCH", 0, time.Time{}
		}},
		{"unproved retirement match", func(v *productVariantProjectionVerification) {
			v.Outcome, v.Attempts, v.NextAttempt = "RETIRED_MATCH", 0, time.Time{}
		}},
		{"unproved cancellation match", func(v *productVariantProjectionVerification) {
			v.Outcome, v.Attempts, v.NextAttempt = "CANCELED_MATCH", 0, time.Time{}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := valid()
			test.mutate(&result)
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			_, err = decodeProductVariantProjectionVerification(string(raw), "owned", 5)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	result := valid()
	for attempt, seconds := range []int{1, 2, 4, 8, 16, 32, 60} {
		result.Attempts = attempt + 1
		delay := productVariantProjectionRetryDelay(result.Attempts)
		require.Equal(t, time.Duration(seconds)*time.Second, delay)
		result.NextAttempt = result.CheckedAt.Add(delay)
		raw, err := json.Marshal(result)
		require.NoError(t, err)
		decoded, err := decodeProductVariantProjectionVerification(string(raw), "owned", 5)
		require.NoError(t, err)
		require.Equal(t, result, *decoded)
	}
	for _, outcome := range []string{"MATCH", "RETIRED_MATCH", "CANCELED_MATCH"} {
		result.Outcome, result.Attempts, result.NextAttempt = outcome, 0, time.Time{}
		result.ResourceVersion, result.WriteFence = "7", uuid.NewString()
		raw, err := json.Marshal(result)
		require.NoError(t, err)
		decoded, err := decodeProductVariantProjectionVerification(string(raw), "owned", 5)
		require.NoError(t, err)
		require.Equal(t, result, *decoded)
		if outcome == "CANCELED_MATCH" {
			require.True(t, decoded.finished(), "bounded discovery can consume a proved canceled source")
			require.False(t, decoded.matched(), "negative authority must never become live or retired resource evidence")
		}
		_, err = decodeProductVariantProjectionVerification(string(raw[:len(raw)-1])+`,"Unknown":true}`, "owned", 5)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	result.Outcome, result.WriteFence = "MATCH", "null"
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	_, err = decodeProductVariantProjectionVerification(string(raw), "owned", 5)
	require.NoError(t, err, "fresh authoritative rows may have a null fence")
	result.Outcome = "CANCELED_MATCH"
	raw, err = json.Marshal(result)
	require.NoError(t, err)
	_, err = decodeProductVariantProjectionVerification(string(raw), "owned", 5)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "cancellation requires its write fence")
}

func TestProductVariantProjectionBuildRequiresEveryParticipant(t *testing.T) {
	first, second, foreign := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, test := range []struct {
		name     string
		statuses map[string]string
		complete bool
	}{
		{"missing", nil, false},
		{"partial", map[string]string{first: "SUCCESS"}, false},
		{"foreign success", map[string]string{first: "SUCCESS", foreign: "SUCCESS"}, false},
		{"building", map[string]string{first: "SUCCESS", second: "STARTED"}, false},
		{"failed", map[string]string{first: "SUCCESS", second: "FAILED"}, false},
		{"unknown", map[string]string{first: "SUCCESS", second: ""}, false},
		{"complete", map[string]string{first: "SUCCESS", second: "SUCCESS"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.complete, productVariantProjectionBuildComplete([]string{first, second}, test.statuses))
		})
	}
	require.False(t, productVariantProjectionBuildComplete(nil, map[string]string{first: "SUCCESS"}))
}

func TestProductVariantProjectionViewShapeRequiresExactMetadata(t *testing.T) {
	var expected productVariantProjectionViewDefinition
	for _, view := range productVariantProjectionViews {
		if view.view == "product_variant_relation_heads_by_pending" {
			expected = view.definition()
		}
	}
	require.NotEmpty(t, expected.Columns)
	condition := `"product_uid" is not NULL AND (pending_bucket IS NOT null) AND namespace_uid IS NOT NULL`
	require.True(t, expected.matches(condition, maps.Clone(expected.Columns)),
		"equivalent predicate order, quoting, grouping and keyword case are not schema drift")
	for _, test := range []struct {
		name   string
		mutate func(map[string]productVariantProjectionColumn)
	}{
		{"missing column", func(columns map[string]productVariantProjectionColumn) { delete(columns, "epoch") }},
		{"extra column", func(columns map[string]productVariantProjectionColumn) {
			columns["intent"] = productVariantProjectionColumn{Kind: "regular", Type: "text", Order: "none", Position: -1}
		}},
		{"different type", func(columns map[string]productVariantProjectionColumn) {
			column := columns["epoch"]
			column.Type = "text"
			columns["epoch"] = column
		}},
		{"static column", func(columns map[string]productVariantProjectionColumn) {
			column := columns["epoch"]
			column.Kind = "static"
			columns["epoch"] = column
		}},
		{"different key position", func(columns map[string]productVariantProjectionColumn) {
			column := columns["namespace_uid"]
			column.Position = 0
			columns["namespace_uid"] = column
		}},
		{"different clustering direction", func(columns map[string]productVariantProjectionColumn) {
			column := columns["product_uid"]
			column.Order = "desc"
			columns["product_uid"] = column
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			columns := maps.Clone(expected.Columns)
			test.mutate(columns)
			require.False(t, expected.matches(condition, columns))
		})
	}
	for _, condition := range []string{
		"",
		`product_uid IS NOT NULL AND pending_bucket IS NOT NULL`,
		`product_uid IS NOT NULL AND pending_bucket IS NOT NULL OR namespace_uid IS NOT NULL`,
		`product_uid IS NOT NULL AND pending_bucket IS NOT NULL AND namespace_uid = 'foreign'`,
		`product_uid IS NOT NULL AND pending_bucket IS NOT NULL AND namespace_uid IS NOT NULL AND epoch IS NOT NULL`,
		`product_uid IS NOT NULL AND pending_bucket IS NOT NULL AND namespace_uid IS NOT NULL AND product_uid IS NOT NULL`,
		`product_uid IS NOT NULL AND pending_bucket IS NOT NULL AND namespace_uid IS NOT NULL AND`,
		strings.Repeat("x", 4097),
	} {
		require.False(t, expected.matches(condition, maps.Clone(expected.Columns)), "%q", condition)
	}
}

func TestProductVariantProjectionViewStatementRejectsUnknownViews(t *testing.T) {
	_, err := productVariantProjectionViewStatement("unknown_view")
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductVariantSynchronousViewRequiresPositiveMetadata(t *testing.T) {
	tags := func(values ...string) []byte {
		raw := binary.LittleEndian.AppendUint32(nil, uint32(len(values)/2))
		for _, value := range values {
			raw = binary.LittleEndian.AppendUint32(raw, uint32(len(value)))
			raw = append(raw, value...)
		}
		return raw
	}
	valid := tags("system:synchronous_view_updates", "true")
	for _, test := range []struct {
		name string
		raw  []byte
		ok   bool
	}{
		{"missing", nil, false},
		{"false", tags("system:synchronous_view_updates", "false"), false},
		{"foreign tag", tags("other", "true"), false},
		{"truncated", valid[:len(valid)-1], false},
		{"trailing", append(append([]byte(nil), valid...), 0), false},
		{"duplicate", tags("system:synchronous_view_updates", "false", "system:synchronous_view_updates", "true"), false},
		{"excess count", binary.LittleEndian.AppendUint32(nil, 65), false},
		{"excess string length", append(binary.LittleEndian.AppendUint32(nil, 1), 255, 255, 255, 255), false},
		{"positive", valid, true},
		{"other properties", tags("other", "value", "system:synchronous_view_updates", "true"), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.ok, productVariantSynchronousView(map[string][]byte{"scylla_tags": test.raw}))
		})
	}
}

func TestProductVariantProjectionControlRejectsAmbiguousAuthority(t *testing.T) {
	valid := func() productVariantProjectionControl {
		control := productVariantProjectionControl{
			Version: 1, Keyspace: "owned", Generation: uuid.NewString(), Coverage: uuid.NewString(),
			Phase: "BUILDING", Hosts: []string{uuid.NewString()},
		}
		bases := make(map[string][2]string)
		for _, expected := range productVariantProjectionViews {
			if _, found := bases[expected.base]; !found {
				bases[expected.base] = [2]string{uuid.NewString(), uuid.NewString()}
			}
			control.Schemas = append(control.Schemas, productVariantProjectionSchema{
				Base: expected.base, View: expected.view, BaseID: bases[expected.base][0], BaseVersion: bases[expected.base][1],
				ID: uuid.NewString(), Version: uuid.NewString(),
			})
		}
		return control
	}
	for _, test := range []struct {
		name   string
		mutate func(*productVariantProjectionControl)
	}{
		{"unknown version", func(c *productVariantProjectionControl) { c.Version++ }},
		{"foreign keyspace", func(c *productVariantProjectionControl) { c.Keyspace = "foreign" }},
		{"serving assertion", func(c *productVariantProjectionControl) { c.Phase = "SERVING" }},
		{"missing host", func(c *productVariantProjectionControl) { c.Hosts = nil }},
		{"duplicate host", func(c *productVariantProjectionControl) { c.Hosts = append(c.Hosts, c.Hosts[0]) }},
		{"unknown host", func(c *productVariantProjectionControl) { c.Hosts[0] = "" }},
		{"missing schema", func(c *productVariantProjectionControl) { c.Schemas = c.Schemas[:1] }},
		{"foreign schema", func(c *productVariantProjectionControl) { c.Schemas[0].View = "foreign" }},
		{"duplicate view", func(c *productVariantProjectionControl) { c.Schemas[1].ID = c.Schemas[0].ID }},
		{"view aliases base", func(c *productVariantProjectionControl) { c.Schemas[0].ID = c.Schemas[0].BaseID }},
		{"foreign base aliases view", func(c *productVariantProjectionControl) { c.Schemas[5].BaseID = c.Schemas[0].ID }},
		{"different bases share identity", func(c *productVariantProjectionControl) { c.Schemas[5].BaseID = c.Schemas[0].BaseID }},
		{"contradictory base", func(c *productVariantProjectionControl) { c.Schemas[1].BaseID = uuid.NewString() }},
		{"missing schema version", func(c *productVariantProjectionControl) { c.Schemas[0].Version = "" }},
		{"missing generation", func(c *productVariantProjectionControl) { c.Generation = "" }},
		{"shared generation coverage", func(c *productVariantProjectionControl) { c.Coverage = c.Generation }},
		{"past last view", func(c *productVariantProjectionControl) { c.BuildIndex = len(c.Schemas) + 1 }},
		{"incomplete build", func(c *productVariantProjectionControl) { c.Phase = "VERIFYING"; c.CheckedAt = time.Now() }},
		{"unknown observation time", func(c *productVariantProjectionControl) { c.Phase = "VERIFYING"; c.BuildIndex = len(c.Schemas) }},
		{"premature observation time", func(c *productVariantProjectionControl) { c.CheckedAt = time.Now() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := valid()
			test.mutate(&current)
			raw, err := json.Marshal(current)
			require.NoError(t, err)
			_, err = decodeProductVariantProjectionControl(string(raw), "owned")
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	current := valid()
	for _, complete := range []bool{false, true} {
		if complete {
			current.Phase, current.BuildIndex, current.CheckedAt = "VERIFYING", len(current.Schemas), time.Now().UTC().Truncate(time.Millisecond)
		}
		raw, err := json.Marshal(current)
		require.NoError(t, err)
		decoded, err := decodeProductVariantProjectionControl(string(raw), "owned")
		require.NoError(t, err)
		require.Equal(t, current, *decoded)
		_, err = decodeProductVariantProjectionControl(string(raw[:len(raw)-1])+`,"Unknown":true}`, "owned")
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	_, err := decodeProductVariantProjectionControl(strings.Repeat(" ", 64<<10)+"{}", "owned")
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}
