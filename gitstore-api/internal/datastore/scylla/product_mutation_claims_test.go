// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type productAuthorityFenceTestStore struct {
	t       *testing.T
	current productRecoveryAuthorityGrant
	lostAck bool
}

func (s *productAuthorityFenceTestStore) advance(statement string, args []any) (bool, error) {
	require.Contains(s.t, statement, "product_uid_claim_generation=?,product_worker_lease_owner=?")
	require.NotContains(s.t, statement, "USING TTL")
	require.Equal(s.t, "ACTIVE", s.current.state)
	if s.current.generation != args[8] || s.current.operation != args[9] {
		return false, nil
	}
	if s.current.owner == nil {
		require.Contains(s.t, statement, "AND product_worker_lease_owner=null")
		require.Len(s.t, args, 10)
	} else {
		require.Contains(s.t, statement, "AND product_worker_lease_owner=?")
		require.Len(s.t, args, 11)
		if *s.current.owner != args[10] {
			return false, nil
		}
	}
	owner := args[5].(string)
	s.current.generation = args[0].(int64)
	s.current.operation = args[1].(string)
	s.current.owner = &owner
	if s.lostAck {
		return false, errors.New("lost authority CAS acknowledgement")
	}
	return true, nil
}

func TestProductRecoveryAuthorityTakeoverFencesOlderOwner(t *testing.T) {
	operation := uuid.NewString()
	oldOwner, previousOwner, newOwner := uuid.NewString(), uuid.NewString(), uuid.NewString()
	store := productAuthorityFenceTestStore{t: t, current: productRecoveryAuthorityGrant{
		generation: 10, state: "ACTIVE", operation: operation, owner: &oldOwner,
	}}
	stale := store.current
	intent := productMutationIntent{OperationID: operation, LeaseOwner: &newOwner, PreviousLeaseOwner: &previousOwner}
	require.NoError(t, applyProductRecoveryAuthorityFence(&intent, stale, store.advance))
	require.EqualValues(t, 11, intent.AuthorityFenceGeneration)

	delayed := productMutationIntent{OperationID: operation, LeaseOwner: &previousOwner, PreviousLeaseOwner: &oldOwner}
	require.ErrorIs(t, applyProductRecoveryAuthorityFence(&delayed, stale, store.advance), datastore.ErrConflict)
	require.EqualValues(t, 11, store.current.generation)
	require.Equal(t, newOwner, *store.current.owner)
}

func TestProductRecoveryAuthorityTakeoverResumesAfterLostAcknowledgement(t *testing.T) {
	operation := uuid.NewString()
	oldOwner, crashedOwner, successor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	store := productAuthorityFenceTestStore{t: t, current: productRecoveryAuthorityGrant{
		generation: 20, state: "ACTIVE", operation: operation, owner: &oldOwner,
	}, lostAck: true}
	crashed := productMutationIntent{OperationID: operation, LeaseOwner: &crashedOwner, PreviousLeaseOwner: &oldOwner}
	require.ErrorContains(t, applyProductRecoveryAuthorityFence(&crashed, store.current, store.advance), "lost authority")
	require.Zero(t, crashed.AuthorityFenceGeneration)
	require.EqualValues(t, 21, store.current.generation)
	require.Equal(t, crashedOwner, *store.current.owner)

	store.lostAck = false
	next := productMutationIntent{OperationID: operation, LeaseOwner: &successor, PreviousLeaseOwner: &crashedOwner}
	require.NoError(t, applyProductRecoveryAuthorityFence(&next, store.current, store.advance))
	require.EqualValues(t, 22, next.AuthorityFenceGeneration)
	require.Equal(t, successor, *store.current.owner)
}

func TestProductRecoveryAuthorityPausedAndCompetingTakeovers(t *testing.T) {
	operation := uuid.NewString()
	a, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
	store := productAuthorityFenceTestStore{t: t, current: productRecoveryAuthorityGrant{
		generation: 10, state: "ACTIVE", operation: operation, owner: &a,
	}}
	bSnapshot, cSnapshot := store.current, store.current
	// B has claimed the queue but has not yet fenced authority; A can still
	// commit against its current authority grant. The intent must remain.
	canCommit := func(owner string, generation int64) bool {
		return store.current.generation == generation && store.current.owner != nil && *store.current.owner == owner
	}
	require.True(t, canCommit(a, 10))
	bIntent := productMutationIntent{OperationID: operation, LeaseOwner: &b, PreviousLeaseOwner: &a}
	require.NoError(t, applyProductRecoveryAuthorityFence(&bIntent, bSnapshot, store.advance))
	require.False(t, canCommit(a, 10))

	cIntent := productMutationIntent{OperationID: operation, LeaseOwner: &c, PreviousLeaseOwner: &b}
	require.ErrorIs(t, applyProductRecoveryAuthorityFence(&cIntent, cSnapshot, store.advance), datastore.ErrConflict)
	require.NoError(t, applyProductRecoveryAuthorityFence(&cIntent, store.current, store.advance))
	require.False(t, canCommit(b, bIntent.AuthorityFenceGeneration))
	require.True(t, canCommit(c, cIntent.AuthorityFenceGeneration))
}

func TestProductRecoveryAuthorityTakeoverRejectsForeignHolder(t *testing.T) {
	owner, previous := uuid.NewString(), uuid.NewString()
	newOwner := uuid.NewString()
	intent := productMutationIntent{OperationID: uuid.NewString(), LeaseOwner: &newOwner, PreviousLeaseOwner: &previous}
	for _, operation := range []string{"", uuid.NewString()} {
		grant := productRecoveryAuthorityGrant{generation: 1, state: "ACTIVE", operation: operation, owner: &owner}
		err := applyProductRecoveryAuthorityFence(&intent, grant, func(string, []any) (bool, error) {
			t.Fatal("an unrelated holder must not be fenced")
			return false, nil
		})
		require.ErrorIs(t, err, datastore.ErrConflict)
	}
}

func TestProductRetirementAuthorityCASFencesDelayedPreparation(t *testing.T) {
	namespace, uid := gocql.TimeUUID(), gocql.TimeUUID()
	operation, firstOwner, secondOwner := uuid.NewString(), uuid.NewString(), uuid.NewString()
	generation := int64(10)
	payload, err := json.Marshal(productMutationPayload{AuthorityGrant: &generation})
	require.NoError(t, err)
	shard := productNamespaceShard(uid.String())
	original := productMutationIntent{
		NamespaceUID: namespace, ProductUID: uid, ProductShard: shard, QueueShard: shard,
		Operation: "delete", OperationID: operation, NameClaimGeneration: 3, UIDClaimGeneration: 4, Payload: string(payload),
	}
	store := productAuthorityFenceTestStore{t: t, current: productRecoveryAuthorityGrant{generation: generation, state: "ACTIVE"}}
	retirement := ""
	execute := func(guard string, guardArgs []any, statement string, args []any) (bool, error) {
		require.Contains(t, statement, "UPDATE products_by_namespace_uid_shard")
		require.Contains(t, statement, "IF product_retirement_identity=?")
		require.Contains(t, guard, "IF namespace_state='ACTIVE' AND fence_generation=?")
		if strings.Contains(guard, "lifecycle_operation_id=''") {
			require.Equal(t, []any{namespace, shard, generation}, guardArgs)
			if store.current.state != "ACTIVE" || store.current.generation != generation || store.current.operation != "" {
				return false, nil
			}
		} else {
			require.Contains(t, guard, "AND product_worker_lease_owner=?")
			require.Contains(t, guard, "AND product_name_claim_generation=? AND product_uid_claim_generation=?")
			if store.current.state != "ACTIVE" || store.current.generation != guardArgs[3] ||
				store.current.operation != guardArgs[4] || store.current.owner == nil || *store.current.owner != guardArgs[6] {
				return false, nil
			}
			require.Equal(t, int64(3), guardArgs[7])
			require.Equal(t, int64(4), guardArgs[8])
		}
		retirement = args[0].(string)
		return true, nil
	}
	statement := "UPDATE products_by_namespace_uid_shard SET product_retirement_identity=? WHERE namespace_uid=? IF product_retirement_identity=?"
	write := func(intent productMutationIntent, value string) bool {
		applied, err := applyProductRetirementAuthorityCAS(intent, statement, []any{value}, execute)
		require.NoError(t, err)
		return applied
	}

	require.True(t, write(original, "original"))
	first := original
	first.LeaseEpoch, first.LeaseOwner = 1, &firstOwner
	require.NoError(t, applyProductRecoveryAuthorityFence(&first, store.current, store.advance))
	// Takeover has fenced the original request, even before it rewrites the
	// retirement token, and despite an otherwise matching row preimage.
	require.False(t, write(original, "delayed-original"))
	require.Equal(t, "original", retirement)
	require.True(t, write(first, "first"))

	second := original
	second.LeaseEpoch, second.LeaseOwner, second.PreviousLeaseOwner = 2, &secondOwner, &firstOwner
	require.NoError(t, applyProductRecoveryAuthorityFence(&second, store.current, store.advance))
	require.False(t, write(first, "delayed-first"))
	require.Equal(t, "first", retirement)
	require.True(t, write(second, "second"))
	require.Equal(t, "second", retirement)
}

type productClaimFenceTestStore struct {
	t       *testing.T
	claim   productClaim
	keyLen  int
	lostAck bool
}

func (s *productClaimFenceTestStore) execute(statement string, args []any) (bool, error) {
	require.NotContains(s.t, statement, "USING TTL")
	if strings.Contains(statement, "SET lease_epoch=?,lease_owner=?") {
		base := 2 + s.keyLen
		if s.claim.Generation != args[base] || s.claim.OperationID != args[base+1] {
			return false, nil
		}
		if strings.Contains(statement, "AND lease_epoch=null") {
			if s.claim.LeaseEpoch != nil {
				return false, nil
			}
		} else if s.claim.LeaseEpoch == nil || *s.claim.LeaseEpoch != args[base+2] {
			return false, nil
		}
		epoch, owner := args[0].(int64), args[1].(string)
		s.claim.LeaseEpoch, s.claim.LeaseOwner = &epoch, &owner
		if s.lostAck {
			return false, errors.New("lost claim fence acknowledgement")
		}
		return true, nil
	}
	require.Contains(s.t, statement, "SET lease_owner=?")
	base := 1 + s.keyLen
	return s.claim.Generation == args[base] && s.claim.OperationID == args[base+1] &&
		s.claim.LeaseEpoch != nil && *s.claim.LeaseEpoch == args[base+2] &&
		s.claim.LeaseOwner != nil && *s.claim.LeaseOwner == args[base+3], nil
}

func TestProductClaimRecoveryFencesResumeAndRejectDelayedWorkers(t *testing.T) {
	operation, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
	name := productClaimFenceTestStore{t: t, claim: productClaim{Generation: 1, OperationID: operation}, keyLen: 3, lostAck: true}
	uid := productClaimFenceTestStore{t: t, claim: productClaim{Generation: 1, OperationID: operation}, keyLen: 1}
	bIntent := productMutationIntent{OperationID: operation, LeaseEpoch: 2, LeaseOwner: &b}
	cIntent := productMutationIntent{OperationID: operation, LeaseEpoch: 3, LeaseOwner: &c}
	nameKey, uidKey := []any{"namespace", int8(0), "name"}, []any{"uid"}
	uidBefore := uid.claim

	require.ErrorContains(t, applyProductClaimRecoveryFence(bIntent, name.claim, 1, "name_claim", "name_key", nameKey, true, name.execute),
		"lost claim fence")
	require.EqualValues(t, 2, *name.claim.LeaseEpoch)
	require.Equal(t, b, *name.claim.LeaseOwner)
	name.lostAck = false
	require.NoError(t, applyProductClaimRecoveryFence(cIntent, name.claim, 1, "name_claim", "name_key", nameKey, true, name.execute))
	require.NoError(t, applyProductClaimRecoveryFence(cIntent, uid.claim, 1, "uid_claim", "uid_key", uidKey, true, uid.execute))
	require.NoError(t, applyProductClaimRecoveryFence(cIntent, uid.claim, 1, "uid_claim", "uid_key", uidKey, true, uid.execute),
		"the current owner can resume a claim inserted with its lease already installed")
	impostor := cIntent
	impostor.LeaseOwner = &b
	require.ErrorIs(t, applyProductClaimRecoveryFence(impostor, uid.claim, 1, "uid_claim", "uid_key", uidKey, true, uid.execute),
		datastore.ErrConflict)
	require.ErrorIs(t, applyProductClaimRecoveryFence(bIntent, uidBefore, 1, "uid_claim", "uid_key", uidKey, true, uid.execute),
		datastore.ErrConflict)
	require.ErrorIs(t, applyProductClaimRecoveryFence(bIntent, name.claim, 1, "name_claim", "name_key", nameKey, false, name.execute),
		datastore.ErrConflict)
	require.Equal(t, c, *name.claim.LeaseOwner)
	require.Equal(t, c, *uid.claim.LeaseOwner)
}

func TestProductDependentRecoveryFenceRejectsDelayedWorker(t *testing.T) {
	operation, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
	intent := productMutationIntent{OperationID: operation, UIDClaimGeneration: 7, LeaseEpoch: 2, LeaseOwner: &b}
	row := ownerReferenceDependentRow{Namespace: "namespace", RepositoryID: "repository", OwnerUID: "owner", DependentUID: "product"}
	epoch, owner := int64(2), b
	execute := func(statement string, args []any) (bool, error) {
		require.NotContains(t, statement, "USING TTL")
		require.Contains(t, statement, "product_claim_generation=? AND product_operation_id=? AND product_lease_epoch=? AND product_lease_owner=?")
		return args[6] == intent.UIDClaimGeneration && args[7] == operation && args[8] == epoch && args[9] == owner, nil
	}
	require.NoError(t, verifyProductDependentRecoveryFence(intent, row, execute))
	epoch, owner = 3, c
	require.ErrorIs(t, verifyProductDependentRecoveryFence(intent, row, execute), datastore.ErrConflict)
	successor := intent
	successor.LeaseEpoch, successor.LeaseOwner = epoch, &owner
	require.NoError(t, verifyProductDependentRecoveryFence(successor, row, execute))
}

func TestProductMutationQueueReleaseAndCompetingClaims(t *testing.T) {
	a, b, c := uuid.NewString(), uuid.NewString(), uuid.NewString()
	expiry := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	current := productMutationIntent{
		QueueShard: 3, OperationID: uuid.NewString(), Phase: "PREPARED",
		LeaseEpoch: 4, LeaseOwner: &a, LeaseExpiresAt: &expiry,
	}
	old := current
	release := func(statement string, args []any) (bool, error) {
		require.Contains(t, statement, "SET lease_expires_at=null")
		require.Contains(t, statement, "IF phase=? AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?")
		if current.Phase != args[2] || current.LeaseEpoch != args[3] || current.LeaseOwner == nil ||
			*current.LeaseOwner != args[4] || current.LeaseExpiresAt == nil || *current.LeaseExpiresAt != args[5] {
			return false, nil
		}
		current.LeaseExpiresAt = nil
		return true, nil
	}
	applied, err := releaseProductMutationQueue(old, release)
	require.NoError(t, err)
	require.True(t, applied)
	released := current
	require.Equal(t, a, *released.LeaseOwner)
	require.Nil(t, released.LeaseExpiresAt)

	claim := func(statement string, args []any) (bool, error) {
		require.Contains(t, statement, "AND lease_owner=? AND lease_expires_at=null")
		if current.Phase != args[5] || current.LeaseEpoch != args[6] || current.LeaseOwner == nil ||
			*current.LeaseOwner != args[7] || current.LeaseExpiresAt != nil {
			return false, nil
		}
		owner, until := args[1].(string), args[2].(time.Time)
		current.LeaseEpoch, current.LeaseOwner, current.LeaseExpiresAt = args[0].(int64), &owner, &until
		return true, nil
	}
	bNext := released
	bNext.LeaseEpoch, bNext.LeaseOwner, bNext.LeaseExpiresAt = 5, &b, &expiry
	cNext := released
	cNext.LeaseEpoch, cNext.LeaseOwner, cNext.LeaseExpiresAt = 5, &c, &expiry
	applied, err = claimProductMutationQueue(released, bNext, claim)
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = claimProductMutationQueue(released, cNext, claim)
	require.NoError(t, err)
	require.False(t, applied, "a competing claimant must not reuse the old preimage")
	applied, err = releaseProductMutationQueue(old, release)
	require.NoError(t, err)
	require.False(t, applied, "a delayed release must not clear the successor's lease")

	applied, err = releaseProductMutationQueue(bNext, release)
	require.NoError(t, err)
	require.True(t, applied)
	bReleased := current
	cNext = bReleased
	cNext.LeaseEpoch, cNext.LeaseOwner, cNext.LeaseExpiresAt = 6, &c, &expiry
	applied, err = claimProductMutationQueue(bReleased, cNext, claim)
	require.NoError(t, err)
	require.True(t, applied)
}

func TestProductMutationQueueFailureReleasesWithoutLeaseDeadline(t *testing.T) {
	owner := uuid.NewString()
	expiry := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	nextAttempt := expiry.Add(time.Minute)
	intent := productMutationIntent{QueueShard: 1, OperationID: uuid.NewString(), Phase: "PREPARED",
		LeaseEpoch: 4, LeaseOwner: &owner, LeaseExpiresAt: &expiry}
	applied, err := recordProductMutationQueueFailure(intent, 2, nextAttempt, "storage", func(statement string, args []any) (bool, error) {
		require.Contains(t, statement, "last_error_class=?,lease_expires_at=null")
		require.Contains(t, statement, "IF phase=? AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?")
		require.Equal(t, 2, args[0])
		require.Equal(t, nextAttempt, args[1])
		require.Equal(t, owner, args[7])
		require.Equal(t, expiry, args[8])
		return true, nil
	})
	require.NoError(t, err)
	require.True(t, applied)
}

func TestProductMutationQueueRenewalFencedDespiteClockRollback(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	expired := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	rolledBack := expired.Add(-time.Hour)
	current := productMutationIntent{QueueShard: 1, OperationID: uuid.NewString(), Phase: "PREPARED",
		LeaseEpoch: 1, LeaseOwner: &a, LeaseExpiresAt: &expired}
	renew := func(statement string, args []any) (bool, error) {
		require.Contains(t, statement, "IF phase=? AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?")
		if current.Phase != args[3] || current.LeaseEpoch != args[4] || current.LeaseOwner == nil ||
			*current.LeaseOwner != args[5] || current.LeaseExpiresAt == nil || *current.LeaseExpiresAt != args[6] {
			return false, nil
		}
		until := args[0].(time.Time)
		current.LeaseExpiresAt = &until
		return true, nil
	}
	applied, err := renewProductMutationQueue(current, rolledBack, renew)
	require.NoError(t, err)
	require.True(t, applied, "a deadline is not proof of ownership loss")
	old := current
	next := current
	next.LeaseEpoch, next.LeaseOwner, next.LeaseExpiresAt = 2, &b, &expired
	applied, err = claimProductMutationQueue(old, next, func(statement string, args []any) (bool, error) {
		require.Contains(t, statement, "AND lease_owner=? AND lease_expires_at=?")
		if current.LeaseEpoch != args[6] || *current.LeaseOwner != args[7] || *current.LeaseExpiresAt != args[8] {
			return false, nil
		}
		current = next
		return true, nil
	})
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = renewProductMutationQueue(old, expired, renew)
	require.NoError(t, err)
	require.False(t, applied, "a delayed renewal cannot undo takeover")
	require.Equal(t, b, *current.LeaseOwner)
}

type productPublicationTestStore struct {
	t                  *testing.T
	row                *productRow
	name, uid          productClaim
	marker             string
	failAfter          string
	failBeforeClear    bool
	clearCalls         int
	claimsAtClear      [2]string
	visibleDuringClaim bool
	authorityEpoch     int64
	authorityOwner     string
}

func TestPartialProductClaimCleanupAfterRejectedIntentRetirement(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		for _, target := range []string{"name", "uid"} {
			t.Run(operation+"/"+target, func(t *testing.T) {
				row := &productRow{NamespaceUID: gocql.TimeUUID(), UID: gocql.TimeUUID(),
					Name: "item", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
				intent := productMutationIntent{Operation: operation, OperationID: uuid.NewString(),
					NameClaimGeneration: 1, UIDClaimGeneration: 1}
				name := productClaim{Found: true, NamespaceUID: row.NamespaceUID, OwnerUID: row.UID,
					CreationTimestamp: row.CreationTimestamp, Generation: 1, OperationID: intent.OperationID, State: "CLAIMED"}
				uid := productClaim{Found: true, NamespaceUID: row.NamespaceUID, Name: row.Name,
					CreationTimestamp: row.CreationTimestamp, Generation: 1, OperationID: intent.OperationID, State: "CLAIMED"}
				if target == "name" {
					uid.OperationID = uuid.NewString()
				} else {
					name.OperationID = uuid.NewString()
				}
				terminal := "LIVE"
				if operation == "create" {
					terminal = "RELEASED"
				}
				var staleApplied bool
				execute := func(statement string, args []any) (bool, error) {
					claim, current := &name, "name"
					if strings.Contains(statement, "product_uid_claims_by_uid") {
						claim, current = &uid, "uid"
					}
					if current != target {
						return false, nil
					}
					// Recovery settles the claim and retires the queue while
					// the original cleanup CAS is delayed.
					claim.State = terminal
					if strings.Contains(statement, "state='CLAIMED'") && claim.State != "CLAIMED" {
						return false, nil
					}
					staleApplied = true
					claim.State = args[0].(string)
					return true, nil
				}
				read := func(context.Context, *productRow) (productClaim, productClaim, error) {
					return name, uid, nil
				}
				require.NoError(t, cleanupPartialProductIntentClaims(t.Context(), intent, row, execute, read))
				require.False(t, staleApplied, "a retired intent must not rewrite its settled claim")
			})
		}
	}
}

func (s *productPublicationTestStore) requireActiveProductNamespaceShard(
	_ context.Context, namespace gocql.UUID, shard int8,
) (int64, error) {
	require.Equal(s.t, s.row.NamespaceUID, namespace)
	require.Equal(s.t, productNamespaceShard(s.row.UID.String()), shard)
	return 1, nil
}

func (s *productPublicationTestStore) transitionProductIntentClaims(
	ctx context.Context, intent productMutationIntent, row *productRow, state string,
) error {
	return applyProductIntentClaimTransitions(ctx, intent, row, state, [2]string{s.name.State, s.uid.State}, s.claimCAS)
}

func (s *productPublicationTestStore) claimCAS(_ context.Context, statement string, args []any) (bool, error) {
	var claim *productClaim
	var label string
	var generationIndex, operationIndex, leaseIndex int
	switch {
	case strings.Contains(statement, "product_name_claims_by_key"):
		claim, label = &s.name, "name"
		generationIndex, operationIndex, leaseIndex = 4, 5, 9
		require.Equal(s.t, s.row.NamespaceUID, args[1])
		require.Equal(s.t, productNamespaceShard(s.row.Name), args[2])
		require.Equal(s.t, s.row.Name, args[3])
		require.Equal(s.t, s.row.UID, args[6])
		require.Equal(s.t, s.row.CreationTimestamp, args[7])
	case strings.Contains(statement, "product_uid_claims_by_uid"):
		claim, label = &s.uid, "uid"
		generationIndex, operationIndex, leaseIndex = 2, 3, 7
		require.Equal(s.t, s.row.UID, args[1])
		require.Equal(s.t, s.row.NamespaceUID, args[4])
		require.Equal(s.t, s.row.CreationTimestamp, args[5])
	default:
		s.t.Fatalf("unexpected claim statement: %s", statement)
	}
	if claim.Generation != args[generationIndex] || claim.OperationID != args[operationIndex] {
		return false, nil
	}
	if !strings.Contains(statement, "AND state=?") || claim.State != args[leaseIndex-1] {
		return false, nil
	}
	if claim.LeaseOwner == nil {
		if !strings.Contains(statement, "lease_epoch=null AND lease_owner=null") || len(args) != leaseIndex {
			return false, nil
		}
	} else if !strings.Contains(statement, "lease_epoch=? AND lease_owner=?") ||
		len(args) != leaseIndex+2 || claim.LeaseEpoch == nil ||
		*claim.LeaseEpoch != args[leaseIndex] || *claim.LeaseOwner != args[leaseIndex+1] {
		return false, nil
	}
	claim.State = args[0].(string)
	s.visibleDuringClaim = s.visibleDuringClaim || s.marker == ""
	if s.failAfter == label {
		return false, errors.New("lost claim publication acknowledgement")
	}
	return true, nil
}

func (s *productPublicationTestStore) executeProductMutationCAS(
	ctx context.Context, row *productRow, _ string, _ []any,
) (bool, error) {
	s.clearCalls++
	s.claimsAtClear = [2]string{s.name.State, s.uid.State}
	if s.failBeforeClear {
		return false, errors.New("interrupted before authority visibility")
	}
	intent := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if intent.LeaseEpoch != s.authorityEpoch ||
		(intent.LeaseOwner == nil && s.authorityOwner != "") ||
		(intent.LeaseOwner != nil && *intent.LeaseOwner != s.authorityOwner) ||
		s.marker != intent.OperationID || row.ResourceVersion != s.row.ResourceVersion {
		return false, nil
	}
	s.marker = ""
	return true, nil
}

func (s *productPublicationTestStore) readProductAuthorityMutationState(
	_ context.Context, _ *productRow,
) (string, string, error) {
	return s.row.ResourceVersion, s.marker, nil
}

func (s *productPublicationTestStore) readAuthority() error {
	row := *s.row
	row.MutationOperationID = s.marker
	return requirePublishedProductAuthority(&row)
}

func newProductPublicationTestStore(t *testing.T) (*productPublicationTestStore, productMutationIntent) {
	row := &productRow{
		NamespaceUID: gocql.TimeUUID(), UID: gocql.TimeUUID(), Name: "product",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), ResourceVersion: "1",
	}
	intent := productMutationIntent{
		NamespaceUID: row.NamespaceUID, ProductUID: row.UID, CreationTimestamp: row.CreationTimestamp,
		OperationID: "operation", NameClaimGeneration: 3, UIDClaimGeneration: 4,
	}
	store := &productPublicationTestStore{
		t: t, row: row, marker: intent.OperationID,
		name: productClaim{Generation: intent.NameClaimGeneration, OperationID: intent.OperationID, State: "CLAIMED"},
		uid:  productClaim{Generation: intent.UIDClaimGeneration, OperationID: intent.OperationID, State: "CLAIMED"},
	}
	return store, intent
}

func TestProductClaimReleaseFencesDelayedLivePublication(t *testing.T) {
	store, intent := newProductPublicationTestStore(t)
	store.name.State, store.uid.State = "LIVE", "LIVE"
	var writes []struct {
		statement string
		args      []any
	}
	err := applyProductIntentClaimTransitions(t.Context(), intent, store.row, "LIVE", [2]string{"LIVE", "LIVE"},
		func(_ context.Context, statement string, args []any) (bool, error) {
			writes = append(writes, struct {
				statement string
				args      []any
			}{statement, args})
			return true, nil
		})
	require.NoError(t, err)
	require.Len(t, writes, 2)

	store.name.State, store.uid.State = "RELEASED", "RELEASED"
	for _, write := range writes {
		applied, err := store.claimCAS(t.Context(), write.statement, write.args)
		require.NoError(t, err)
		require.False(t, applied, "a delayed LIVE write must not undo release")
	}
	require.ErrorIs(t, store.transitionProductIntentClaims(t.Context(), intent, store.row, "LIVE"), datastore.ErrConflict)
	require.Equal(t, "RELEASED", store.name.State)
	require.Equal(t, "RELEASED", store.uid.State)
}

func TestProductPublicationInterruptionsKeepAuthorityPending(t *testing.T) {
	for _, tc := range []struct {
		name, failAfter string
		failBeforeClear bool
		wantName        string
		wantUID         string
		wantClearCalls  int
	}{
		{name: "after-name", failAfter: "name", wantName: "LIVE", wantUID: "CLAIMED"},
		{name: "after-uid", failAfter: "uid", wantName: "LIVE", wantUID: "LIVE"},
		{name: "before-authority", failBeforeClear: true, wantName: "LIVE", wantUID: "LIVE", wantClearCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, intent := newProductPublicationTestStore(t)
			store.failAfter, store.failBeforeClear = tc.failAfter, tc.failBeforeClear
			ctx := productIntentContext(t.Context(), intent)
			require.ErrorIs(t, clearProductMutationPending(ctx, store, store.row, intent.OperationID),
				datastore.ErrProjectionNotReady)
			require.Equal(t, tc.wantName, store.name.State)
			require.Equal(t, tc.wantUID, store.uid.State)
			require.Equal(t, intent.OperationID, store.marker)
			require.Equal(t, tc.wantClearCalls, store.clearCalls)
			require.False(t, store.visibleDuringClaim)
			require.ErrorIs(t, store.readAuthority(), datastore.ErrProjectionNotReady)
			if tc.wantClearCalls > 0 {
				require.Equal(t, [2]string{"LIVE", "LIVE"}, store.claimsAtClear)
			}

			store.failAfter, store.failBeforeClear = "", false
			require.NoError(t, clearProductMutationPending(ctx, store, store.row, intent.OperationID))
			require.Equal(t, [2]string{"LIVE", "LIVE"}, store.claimsAtClear)
			require.False(t, store.visibleDuringClaim)
			require.Empty(t, store.marker)
			require.NoError(t, store.readAuthority())
		})
	}
}

func TestProductPublicationTakeoverFencesDelayedWriter(t *testing.T) {
	for _, stage := range []string{"name", "uid", "authority"} {
		t.Run(stage, func(t *testing.T) {
			store, original := newProductPublicationTestStore(t)
			store.failAfter = stage
			store.failBeforeClear = stage == "authority"
			originalCtx := productIntentContext(t.Context(), original)
			require.ErrorIs(t, clearProductMutationPending(originalCtx, store, store.row, original.OperationID),
				datastore.ErrProjectionNotReady)
			require.ErrorIs(t, store.readAuthority(), datastore.ErrProjectionNotReady)
			require.Equal(t, original.OperationID, store.marker)
			if stage != "name" {
				require.Equal(t, "LIVE", store.name.State)
				require.Equal(t, "LIVE", store.uid.State)
			}

			owner, epoch := "recovery-worker", int64(1)
			store.name.LeaseOwner, store.uid.LeaseOwner = &owner, &owner
			store.name.LeaseEpoch, store.uid.LeaseEpoch = &epoch, &epoch
			store.authorityOwner, store.authorityEpoch = owner, epoch
			store.failAfter, store.failBeforeClear = "", false
			clearCalls := store.clearCalls
			require.ErrorIs(t, clearProductMutationPending(originalCtx, store, store.row, original.OperationID),
				datastore.ErrProjectionNotReady)
			require.Equal(t, clearCalls, store.clearCalls)
			require.ErrorIs(t, store.readAuthority(), datastore.ErrProjectionNotReady)

			recovery := original
			recovery.LeaseOwner, recovery.LeaseEpoch = &owner, epoch
			recoveryCtx := productIntentContext(t.Context(), recovery)
			require.NoError(t, clearProductMutationPending(recoveryCtx, store, store.row, recovery.OperationID))
			require.Equal(t, [2]string{"LIVE", "LIVE"}, store.claimsAtClear)
			require.Empty(t, store.marker)
			require.NoError(t, store.readAuthority())
			require.ErrorIs(t, clearProductMutationPending(originalCtx, store, store.row, original.OperationID),
				datastore.ErrProjectionNotReady)
			require.Equal(t, clearCalls+1, store.clearCalls)
		})
	}
}

func TestProductPublicationPriorOrderingCounterexample(t *testing.T) {
	store, intent := newProductPublicationTestStore(t)
	ctx := productIntentContext(t.Context(), intent)
	applied, err := store.executeProductMutationCAS(ctx, store.row, "", nil)
	require.NoError(t, err)
	require.True(t, applied)
	require.Empty(t, store.marker)
	require.Equal(t, [2]string{"CLAIMED", "CLAIMED"}, store.claimsAtClear)
	require.NoError(t, store.readAuthority())

	store.failAfter = "name"
	require.Error(t, store.transitionProductIntentClaims(ctx, intent, store.row, "LIVE"))
	require.True(t, store.visibleDuringClaim)
	require.Equal(t, "CLAIMED", store.uid.State)
}

type productClaimPredecessorReader struct {
	intent *productMutationIntent
	err    error
	shard  int8
	id     string
}

func (r *productClaimPredecessorReader) readProductMutationIntentPage(
	_ context.Context, shard int8, id string, limit int, exact ...bool,
) ([]productMutationIntent, error) {
	r.shard, r.id = shard, id
	if limit != 1 || len(exact) != 1 || !exact[0] {
		return nil, errors.New("predecessor lookup must be bounded and serial")
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.intent == nil {
		return nil, nil
	}
	return []productMutationIntent{*r.intent}, nil
}

func TestProductClaimSuccessorWaitsForInterruptedPredecessorRetirement(t *testing.T) {
	row := &productRow{UID: gocql.TimeUUID(), NamespaceUID: gocql.TimeUUID(), Name: "product"}
	owner := gocql.TimeUUID()
	for _, name := range []bool{true, false} {
		for _, state := range []string{"LIVE", "RELEASED"} {
			claim := productClaim{
				Found: true, Generation: 7, OperationID: gocql.TimeUUID().String(),
				State: state, OwnerUID: owner,
			}
			reader := &productClaimPredecessorReader{
				intent: &productMutationIntent{OperationID: claim.OperationID},
			}
			for _, phase := range []string{"PREPARED", "COMPLETE"} {
				reader.intent.Phase = phase
				require.ErrorIs(t, requireRetiredProductClaimPredecessor(t.Context(), reader, claim, row, name),
					datastore.ErrConflict, "published claims do not prove intent retirement")
			}
			expectedUID := row.UID
			if name {
				expectedUID = owner
			}
			require.Equal(t, productNamespaceShard(expectedUID.String()), reader.shard)
			require.Equal(t, claim.OperationID, reader.id)
			reader.intent = nil
			require.NoError(t, requireRetiredProductClaimPredecessor(t.Context(), reader, claim, row, name))
		}
	}
}

func TestProductClaimPredecessorReadFailureFailsClosed(t *testing.T) {
	reader := &productClaimPredecessorReader{err: errors.New("interrupted serial read")}
	claim := productClaim{Found: true, Generation: 1, OperationID: gocql.TimeUUID().String()}
	row := &productRow{UID: gocql.TimeUUID()}
	require.ErrorIs(t, requireRetiredProductClaimPredecessor(t.Context(), reader, claim, row, false), reader.err)
	require.NoError(t, requireRetiredProductClaimPredecessor(t.Context(), reader, productClaim{}, row, false))
}

func TestProductClaimDelayedSuccessorMustKeepFrozenPredecessor(t *testing.T) {
	row := &productRow{
		UID: gocql.TimeUUID(), NamespaceUID: gocql.TimeUUID(), Name: "product",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	before := productClaim{
		Found: true, Generation: 1, OperationID: gocql.TimeUUID().String(), State: "LIVE",
		NamespaceUID: row.NamespaceUID, OwnerUID: row.UID, Name: row.Name,
		CreationTimestamp: row.CreationTimestamp,
	}
	reader := &productClaimPredecessorReader{}
	require.NoError(t, requireRetiredProductClaimPredecessor(t.Context(), reader, before, row, true))
	// A successor wins while another writer's original claim CAS is delayed.
	current := before
	current.Generation++
	current.OperationID = gocql.TimeUUID().String()
	reader.intent = &productMutationIntent{OperationID: current.OperationID, Phase: "PREPARED"}
	require.False(t, sameProductClaimSnapshot(current, before), "a delayed frozen grant cannot match the new owner")
	require.ErrorIs(t, requireRetiredProductClaimPredecessor(t.Context(), reader, current, row, true), datastore.ErrConflict)
	reader.intent = nil
	require.NoError(t, requireRetiredProductClaimPredecessor(t.Context(), reader, current, row, true))
	require.False(t, sameProductClaimSnapshot(current, before), "retirement must not revive a delayed predecessor CAS")
}

func TestProductRejectedClaimStaysLostAfterCompetingSuccessors(t *testing.T) {
	loser, winner := gocql.TimeUUID().String(), gocql.TimeUUID().String()
	claim := productClaim{
		Found: true, Generation: 2, OperationID: winner, State: "LIVE",
		NamespaceUID: gocql.TimeUUID(), OwnerUID: gocql.TimeUUID(), Name: "product",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	for _, name := range []bool{true, false} {
		require.True(t, productClaimProvesIntentLost(claim, loser, 2, name))
		claim.Generation = 3
		require.True(t, productClaimProvesIntentLost(claim, loser, 2, name),
			"another completed successor must not strand the rejected intent")
		claim.State = "RELEASED"
		require.True(t, productClaimProvesIntentLost(claim, loser, 2, name))
		claim.State = "LIVE"
		require.False(t, productClaimProvesIntentLost(claim, winner, 2, name),
			"the original operation is not a competing owner")
		claim.Generation = 1
		require.False(t, productClaimProvesIntentLost(claim, loser, 2, name))
		claim.Generation = 3
		claim.OperationID = "invalid"
		require.False(t, productClaimProvesIntentLost(claim, loser, 2, name))
		claim.OperationID, claim.Generation = winner, 2
	}
}

func TestProductParentUpdateClockRequiresFrozenMatchingOperation(t *testing.T) {
	payload, err := json.Marshal(productMutationPayload{ParentRelation: &datastore.ProductVariantRelationHead{}})
	require.NoError(t, err)
	intent := productMutationIntent{Operation: "update", OperationID: uuid.NewString(), Payload: string(payload)}
	mutation := translationTargetMutation{ParentUpdateOperation: intent.OperationID}
	require.True(t, productParentUpdateClockMatches(intent, mutation))
	mutation.ParentUpdateOperation = uuid.NewString()
	require.False(t, productParentUpdateClockMatches(intent, mutation))
	mutation.ParentUpdateOperation, mutation.ParentStatusOperation = intent.OperationID, intent.OperationID
	require.False(t, productParentUpdateClockMatches(intent, mutation))
	intent.Payload = `{}`
	mutation.ParentStatusOperation = ""
	require.False(t, productParentUpdateClockMatches(intent, mutation))
	mutation.ParentUpdateOperation = ""
	require.True(t, productParentUpdateClockMatches(intent, mutation))
}

func TestProductRowNormalizesScyllaTimestamps(t *testing.T) {
	timestamp := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.FixedZone("test", 3600))
	product := &datastore.Product{
		UID: uuid.NewString(), CreationTimestamp: timestamp,
		UpdateTimestamp: timestamp, DeletionTimestamp: &timestamp,
	}
	row := toProductRow(product)
	expected := timestamp.UTC().Truncate(time.Millisecond)
	require.Equal(t, expected, row.CreationTimestamp)
	require.Equal(t, expected, row.UpdateTimestamp)
	require.Equal(t, expected, *row.DeletionTimestamp)
	require.Equal(t, timestamp, *product.DeletionTimestamp)
}

func TestProductMutationRequiresExistingClaimsForNonCreate(t *testing.T) {
	row := &productRow{}
	for _, name := range []bool{true, false} {
		generation, err := nextProductClaimGeneration(productClaim{}, row, false, name)
		require.Zero(t, generation)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)

		generation, err = nextProductClaimGeneration(productClaim{}, row, true, name)
		require.NoError(t, err)
		require.EqualValues(t, 1, generation)
	}
}

func TestProductMutationRejectsMalformedExistingClaim(t *testing.T) {
	for _, name := range []bool{true, false} {
		generation, err := nextProductClaimGeneration(productClaim{Found: true}, &productRow{}, true, name)
		require.Zero(t, generation)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

func TestProductRetirementAcceptsOnlyProvenStatusAdvance(t *testing.T) {
	namespace, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	uid, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	row := productRow{
		NamespaceUID: namespace, Namespace: "shop", UID: uid, Name: "product",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		Generation: 1, ResourceVersion: "2", Revision: "revision", Spec: `{"title":"Product"}`,
	}
	digest, err := translation.TargetContentDigestStringSpec(t.Context(), row.APIVersion, row.Kind, row.Spec, row.Body)
	require.NoError(t, err)
	source := translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
		NamespaceUID: namespace.String(), WriteToken: uuid.NewString(), ContentDigest: digest,
	}}
	head := datastore.TranslationTargetFence{
		Phase: datastore.TranslationTargetStable, Token: source.WriteToken,
		Evidence: &catalog.TranslationTargetEvidence{
			Namespace: row.Namespace, UID: uid.String(), Name: row.Name, APIVersion: row.APIVersion,
			Kind: row.Kind, Generation: row.Generation, ResourceVersion: "1", Revision: row.Revision, ContentDigest: digest,
		},
	}
	require.NoError(t, validateProductRetirementEvidence(t.Context(), &row, source, &head))
	for _, change := range []string{
		"future version", "invalid version", "changed content", "changed generation", "foreign product",
		"foreign namespace", "foreign token", "missing token", "invalidated", "canceled",
	} {
		t.Run(change, func(t *testing.T) {
			changedRow, changedSource, changedHead := row, source, head
			evidence := *head.Evidence
			changedHead.Evidence = &evidence
			switch change {
			case "future version":
				evidence.ResourceVersion = "3"
			case "invalid version":
				evidence.ResourceVersion = "invalid"
			case "changed content":
				changedRow.Spec = `{"title":"Different"}`
			case "changed generation":
				changedRow.Generation++
			case "foreign product":
				evidence.UID = uuid.NewString()
			case "foreign namespace":
				changedSource.NamespaceUID = uuid.NewString()
			case "foreign token":
				changedSource.WriteToken = uuid.NewString()
			case "missing token":
				changedSource.WriteToken = ""
			case "invalidated":
				changedSource.Invalidated = true
			case "canceled":
				changedSource.Canceled = true
			}
			require.ErrorIs(t, validateProductRetirementEvidence(t.Context(), &changedRow, changedSource, &changedHead), datastore.ErrRepairRequired)
		})
	}
}
