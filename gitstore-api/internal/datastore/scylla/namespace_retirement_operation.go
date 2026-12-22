// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const namespaceRetirementPrefix = "namespace-retirement-v1:"

type namespaceRetirementOperation struct {
	ID              string                          `json:"id"`
	Token           string                          `json:"token"`
	Epoch           int64                           `json:"epoch"`
	NamespaceUID    string                          `json:"namespace_uid"`
	Name            string                          `json:"name"`
	Created         time.Time                       `json:"created"`
	ResourceVersion string                          `json:"resource_version"`
	PreviousVersion string                          `json:"previous_version,omitempty"`
	InitialVersion  string                          `json:"initial_version"`
	RecoveryVersion string                          `json:"recovery_version"`
	AbortVersion    string                          `json:"abort_version"`
	Terminating     bool                            `json:"terminating"`
	Abort           bool                            `json:"abort"`
	Recovered       bool                            `json:"recovered"`
	Phase           string                          `json:"phase"`
	Grants          []namespaceRetirementShardGrant `json:"shard_grants,omitempty"`
	LifecycleGate   *productNamespaceLifecycleGrant `json:"lifecycle_gate,omitempty"`
	// Each cursor advances only after its shard's durable work completes.
	LifecycleCapacity     int  `json:"lifecycle_capacity,omitempty"`
	LifecycleStage        int  `json:"lifecycle_stage,omitempty"`
	LifecycleBlockers     int  `json:"lifecycle_blockers,omitempty"`
	LifecycleClose        int  `json:"lifecycle_close,omitempty"`
	LifecycleInspected    bool `json:"lifecycle_inspected,omitempty"`
	LifecycleInspect      int  `json:"lifecycle_inspect,omitempty"`
	LifecycleInspectBusy  bool `json:"lifecycle_inspect_busy,omitempty"`
	LifecycleInspectEmpty int  `json:"lifecycle_inspect_empty,omitempty"`
	LifecycleRetireStage  int  `json:"lifecycle_retire_stage,omitempty"`
	LifecycleRetireProof  int  `json:"lifecycle_retire_proof,omitempty"`
	LifecycleRetireCommit int  `json:"lifecycle_retire_commit,omitempty"`
	LifecycleCleanup      int  `json:"lifecycle_cleanup,omitempty"`
	LifecycleAbort        int  `json:"lifecycle_abort,omitempty"`
	LifecycleGrantFence   int  `json:"lifecycle_grant_fence,omitempty"`
}

type namespaceRetirementShardGrant struct {
	Shard      int8   `json:"shard"`
	State      string `json:"state"`
	Generation int64  `json:"generation"`
	Token      string `json:"token,omitempty"`
	NextState  string `json:"next_state"`
	NextToken  string `json:"next_token,omitempty"`
}

type namespaceRetirementContextKey struct{}

type namespaceRetirementLease struct {
	operation namespaceRetirementOperation
	raw       string
}

func encodeNamespaceRetirementOperation(operation namespaceRetirementOperation) (string, error) {
	for _, value := range []string{operation.ID, operation.Token, operation.NamespaceUID} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return "", datastore.ErrRepairRequired
		}
		initial, initialOK := new(big.Int).SetString(operation.InitialVersion, 10)
		recovery, recoveryOK := new(big.Int).SetString(operation.RecoveryVersion, 10)
		abort, abortOK := new(big.Int).SetString(operation.AbortVersion, 10)
		if !initialOK || !recoveryOK || !abortOK || initial.Sign() <= 0 ||
			recovery.Cmp(initial) <= 0 || abort.Cmp(recovery) <= 0 ||
			len(operation.RecoveryVersion) > 256 || len(operation.AbortVersion) > 256 {
			return "", datastore.ErrRepairRequired
		}
		if operation.ResourceVersion != operation.InitialVersion &&
			operation.ResourceVersion != operation.RecoveryVersion && operation.ResourceVersion != operation.AbortVersion {
			return "", datastore.ErrRepairRequired
		}
		if !operation.Recovered && operation.ResourceVersion != operation.InitialVersion {
			return "", datastore.ErrRepairRequired
		}
		if operation.PreviousVersion != "" {
			previous, ok := new(big.Int).SetString(operation.PreviousVersion, 10)
			if !ok || previous.Sign() <= 0 {
				return "", datastore.ErrRepairRequired
			}
		}
	}
	if operation.Epoch <= 0 || operation.Name == "" ||
		operation.ResourceVersion == "" || len(operation.ResourceVersion) > 256 ||
		operation.InitialVersion == "" || len(operation.InitialVersion) > 256 ||
		operation.RecoveryVersion == operation.AbortVersion ||
		len(operation.PreviousVersion) > 256 ||
		(operation.Phase != "WORKING" && operation.Phase != "FENCING" && operation.Phase != "CLOSING" && operation.Phase != "CLOSED") ||
		(operation.Phase == "FENCING") != (operation.PreviousVersion != "") {
		return "", datastore.ErrRepairRequired
	}
	if operation.LifecycleGate != nil && (validateProductNamespaceLifecycleGrant(*operation.LifecycleGate) != nil ||
		operation.LifecycleGate.NamespaceUID.String() != operation.NamespaceUID ||
		operation.LifecycleGate.OperationID != operation.ID) {
		return "", datastore.ErrRepairRequired
	}
	if operation.LifecycleCapacity < 0 || operation.LifecycleCapacity > productNamespaceShardCount ||
		operation.LifecycleStage < 0 || operation.LifecycleStage > productNamespaceShardCount ||
		operation.LifecycleBlockers < 0 || operation.LifecycleBlockers > productNamespaceShardCount ||
		operation.LifecycleClose < 0 || operation.LifecycleClose > productNamespaceShardCount ||
		operation.LifecycleInspect < 0 || operation.LifecycleInspect > productNamespaceShardCount ||
		operation.LifecycleInspectEmpty < 0 || operation.LifecycleInspectEmpty > productNamespaceShardCount ||
		operation.LifecycleRetireStage < 0 || operation.LifecycleRetireStage > productNamespaceShardCount ||
		operation.LifecycleRetireProof < 0 || operation.LifecycleRetireProof > productNamespaceShardCount ||
		operation.LifecycleRetireCommit < 0 || operation.LifecycleRetireCommit > productNamespaceShardCount ||
		operation.LifecycleCleanup < 0 || operation.LifecycleCleanup > 4 ||
		operation.LifecycleAbort < 0 || operation.LifecycleAbort > productNamespaceShardCount ||
		operation.LifecycleGrantFence < 0 || operation.LifecycleGrantFence > len(operation.Grants) ||
		(operation.LifecycleGate == nil && (operation.LifecycleCapacity != 0 || operation.LifecycleStage != 0 || operation.LifecycleClose != 0)) ||
		(operation.LifecycleStage != 0 && operation.LifecycleCapacity != productNamespaceShardCount) ||
		(operation.LifecycleInspectEmpty != 0 && operation.LifecycleInspect != productNamespaceShardCount) ||
		(operation.LifecycleInspected && (operation.LifecycleInspect != productNamespaceShardCount ||
			(!operation.LifecycleInspectBusy && operation.LifecycleInspectEmpty != productNamespaceShardCount))) ||
		(operation.LifecycleGate != nil && operation.LifecycleBlockers != 0 && operation.LifecycleStage != productNamespaceShardCount) ||
		(operation.LifecycleRetireStage != 0 && (!operation.LifecycleInspected || operation.LifecycleBlockers != productNamespaceShardCount)) ||
		(operation.LifecycleRetireProof != 0 && operation.LifecycleRetireStage != productNamespaceShardCount) ||
		(operation.LifecycleRetireCommit != 0 && operation.LifecycleRetireProof != productNamespaceShardCount) ||
		(operation.LifecycleAbort != 0 && !operation.Abort) ||
		(operation.LifecycleGrantFence != 0 && operation.Phase != "FENCING" && operation.Phase != "CLOSING") ||
		(operation.LifecycleClose != 0 && operation.Phase != "CLOSED") {
		return "", datastore.ErrRepairRequired
	}
	var seen [productNamespaceShardCount]bool
	for _, grant := range operation.Grants {
		if grant.Shard < 0 || int(grant.Shard) >= productNamespaceShardCount ||
			seen[grant.Shard] || grant.Generation < 1 || grant.Generation == math.MaxInt64 ||
			!validNamespaceRetirementShardState(grant.State) || !validNamespaceRetirementShardState(grant.NextState) ||
			!validNamespaceRetirementToken(grant.Token) || !validNamespaceRetirementToken(grant.NextToken) {
			return "", datastore.ErrRepairRequired
		}
		seen[grant.Shard] = true
	}
	raw, err := json.Marshal(operation)
	if err != nil || len(raw) > 16<<10 {
		return "", datastore.ErrRepairRequired
	}
	return namespaceRetirementPrefix + string(raw), nil
}

func validNamespaceRetirementShardState(state string) bool {
	return state == "ACTIVE" || state == "TERMINATING" || state == "RETIRED"
}

func validNamespaceRetirementPending(pending int64, phase string) bool {
	return pending == 1 || pending == 0 && phase == "CLOSED"
}

func validNamespaceRetirementToken(token string) bool {
	if token == "" {
		return true
	}
	id, err := uuid.Parse(token)
	return err == nil && id != uuid.Nil && id.String() == token
}

func namespaceRetirementVersionAfter(value string) (string, error) {
	version, ok := new(big.Int).SetString(value, 10)
	if !ok || version.Sign() <= 0 {
		return "", datastore.ErrRepairRequired
	}
	token := uuid.New()
	// Namespace versions are positive decimal counters. An attributable,
	// monotonic jump cannot collide with an ordinary next-version update.
	offset := new(big.Int).SetBytes(token[:])
	offset.Add(offset, new(big.Int).Lsh(big.NewInt(1), 128))
	version.Add(version, offset)
	if len(version.String()) > 256 {
		return "", datastore.ErrRepairRequired
	}
	return version.String(), nil
}

func decodeNamespaceRetirementOperation(raw string) (namespaceRetirementOperation, error) {
	var operation namespaceRetirementOperation
	if !strings.HasPrefix(raw, namespaceRetirementPrefix) || len(raw) > 17<<10 {
		return operation, datastore.ErrRepairRequired
	}
	decoder := json.NewDecoder(strings.NewReader(strings.TrimPrefix(raw, namespaceRetirementPrefix)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&operation); err != nil {
		return operation, datastore.ErrRepairRequired
	}
	canonical, err := encodeNamespaceRetirementOperation(operation)
	if err != nil || canonical != raw {
		return operation, datastore.ErrRepairRequired
	}
	return operation, nil
}

func (s *scyllaDatastore) requireNamespaceRetirementLease(ctx context.Context) error {
	lease, ok := ctx.Value(namespaceRetirementContextKey{}).(*namespaceRetirementLease)
	if !ok {
		return nil
	}
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(lease.operation.NamespaceUID))
	if err != nil {
		return err
	}
	if fence.Epoch != lease.operation.Epoch || fence.Pending != 1 ||
		fence.OwnerOperation == nil || *fence.OwnerOperation != lease.raw {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) changeNamespaceRetirementOwner(
	ctx context.Context, previous namespaceCatalogFence, operation namespaceRetirementOperation, pending int64,
) (*namespaceRetirementLease, error) {
	raw, err := encodeNamespaceRetirementOperation(operation)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query(
		"UPDATE "+namespaceCatalogFencesTable+" SET epoch=?,pending=?,owner_operation=? WHERE uid=? "+
			"IF epoch=? AND pending=? AND owner_operation=?", nil,
	).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(operation.Epoch, pending, raw, mustParseUUID(operation.NamespaceUID),
			previous.Epoch, previous.Pending, previous.OwnerOperation).ExecCASRelease()
	if err != nil || !applied {
		// A serial read resolves an ambiguous response or a duplicate actor
		// that already published this exact owner value.
		current, readErr := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.NamespaceUID))
		if readErr != nil || current.Epoch != operation.Epoch || current.OwnerOperation == nil ||
			*current.OwnerOperation != raw || current.Pending != pending {
			return nil, errors.Join(datastore.ErrConflict, err, readErr)
		}
	}
	return &namespaceRetirementLease{operation: operation, raw: raw}, nil
}

func (s *scyllaDatastore) checkpointNamespaceRetirement(ctx context.Context, lease *namespaceRetirementLease, next namespaceRetirementOperation) error {
	updated, err := s.changeNamespaceRetirementOwner(ctx, namespaceCatalogFence{
		Epoch: lease.operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
	}, next, 1)
	if err != nil {
		return err
	}
	*lease = *updated
	return nil
}

func (s *scyllaDatastore) closeNamespaceRetirement(ctx context.Context, lease *namespaceRetirementLease) error {
	if lease.operation.Phase != "CLOSED" {
		if lease.operation.Phase != "CLOSING" {
			closing := lease.operation
			closing.Phase, closing.PreviousVersion, closing.LifecycleGrantFence = "CLOSING", "", 0
			next, err := s.changeNamespaceRetirementOwner(ctx, namespaceCatalogFence{
				Epoch: lease.operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
			}, closing, 1)
			if err != nil {
				return err
			}
			*lease = *next
		}
		if err := s.mutations.injector.Inject("namespace-retirement-closing", failureBefore); err != nil {
			return err
		}
		if err := s.fenceNamespaceRetirementGrants(ctx, lease); err != nil {
			return err
		}
		closed := lease.operation
		closed.Phase, closed.Grants, closed.LifecycleGrantFence = "CLOSED", nil, 0
		next, err := s.changeNamespaceRetirementOwner(ctx, namespaceCatalogFence{
			Epoch: lease.operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
		}, closed, 1)
		if err != nil {
			return err
		}
		*lease = *next
	}
	if err := s.mutations.injector.Inject("namespace-retirement-closed", failureBefore); err != nil {
		return err
	}
	if err := s.recordClosedNamespaceRetirement(ctx, lease); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("namespace-retirement-closure-recorded", failureBefore); err != nil {
		return err
	}
	if lease.operation.LifecycleGate != nil {
		if err := s.closeProductNamespaceLifecycleGateOwned(ctx, *lease.operation.LifecycleGate, lease); err != nil {
			return err
		}
	}
	applied, err := s.session.Query(
		"UPDATE "+namespaceCatalogFencesTable+" SET pending=0,owner_operation=? WHERE uid=? "+
			"IF epoch=? AND pending=1 AND owner_operation=?", nil,
	).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(nil, mustParseUUID(lease.operation.NamespaceUID), lease.operation.Epoch, lease.raw).ExecCASRelease()
	if err == nil && applied {
		return nil
	}
	current, readErr := s.readNamespaceCatalogFence(ctx, mustParseUUID(lease.operation.NamespaceUID))
	if readErr == nil && current.Epoch == lease.operation.Epoch && current.Pending == 0 && current.OwnerOperation == nil {
		return nil
	}
	return errors.Join(datastore.ErrConflict, err, readErr)
}

func (s *scyllaDatastore) beginNamespaceRetirement(ctx context.Context, ns *datastore.Namespace, terminating bool) error {
	if terminating && (ns.DeletionTimestamp == nil ||
		!datastore.DeletionFinalizersClear(ns.Finalizers, datastore.NamespaceForegroundDeletionFinalizer)) {
		return datastore.ErrConflict
	}
	fence, err := s.loadNamespaceCatalogFence(ctx, mustParseUUID(ns.UID))
	if err != nil {
		return err
	}
	if fence.Pending != 0 {
		return datastore.ErrConflict
	}
	if fence.Epoch == math.MaxInt64 {
		return datastore.ErrRepairRequired
	}
	recoveryVersion, err := namespaceRetirementVersionAfter(ns.ResourceVersion)
	if err != nil {
		return err
	}
	abortVersion, err := namespaceRetirementVersionAfter(recoveryVersion)
	if err != nil {
		return err
	}
	operation := namespaceRetirementOperation{
		ID: uuid.NewString(), Token: uuid.NewString(), Epoch: fence.Epoch + 1,
		NamespaceUID: ns.UID, Name: ns.Name, Created: ns.CreationTimestamp,
		ResourceVersion: ns.ResourceVersion, Terminating: terminating, Phase: "WORKING",
		InitialVersion: ns.ResourceVersion, RecoveryVersion: recoveryVersion, AbortVersion: abortVersion,
	}
	lease, err := s.changeNamespaceRetirementOwner(ctx, fence, operation, 1)
	if err != nil {
		return err
	}
	if err := s.ensureProductNamespaceLifecycleGate(ctx, lease); err != nil {
		return err
	}
	return s.runNamespaceRetirement(ctx, lease)
}

func (s *scyllaDatastore) namespaceRetirementSnapshot(operation namespaceRetirementOperation) *datastore.Namespace {
	return &datastore.Namespace{UID: operation.NamespaceUID, Name: operation.Name, CreationTimestamp: operation.Created}
}

func (s *scyllaDatastore) recoverNamespaceRetirement(ctx context.Context, previous namespaceCatalogFence) error {
	if previous.OwnerOperation == nil {
		return datastore.ErrRepairRequired
	}
	operation, err := decodeNamespaceRetirementOperation(*previous.OwnerOperation)
	if err != nil || operation.Epoch != previous.Epoch {
		return datastore.ErrRepairRequired
	}
	lease := &namespaceRetirementLease{operation: operation, raw: *previous.OwnerOperation}
	if operation.Phase == "CLOSED" {
		return s.closeNamespaceRetirement(ctx, lease)
	}
	if err := s.ensureProductNamespaceLifecycleGate(ctx, lease); err != nil {
		return err
	}
	operation = lease.operation
	previous.OwnerOperation = &lease.raw
	if operation.Phase == "CLOSING" {
		return s.closeNamespaceRetirement(ctx, lease)
	}
	if operation.Epoch == math.MaxInt64 {
		return datastore.ErrRepairRequired
	}
	ns, readErr := s.GetNamespace(ctx, operation.NamespaceUID)
	if readErr != nil && !errors.Is(readErr, datastore.ErrNotFound) {
		return readErr
	}
	if operation.Recovered {
		lease := &namespaceRetirementLease{operation: operation, raw: *previous.OwnerOperation}
		if readErr == nil && operation.Phase == "FENCING" {
			if err := s.fenceNamespaceRetirementVersion(ctx, lease); err != nil {
				if errors.Is(err, datastore.ErrNotFound) {
					return s.finishNamespaceRetirement(ctx, lease)
				}
				if errors.Is(err, datastore.ErrConflict) {
					return s.abortNamespaceRetirement(ctx, lease, err)
				}
				return err
			}
			if err := s.fenceNamespaceRetirementGrants(ctx, lease); err != nil {
				return err
			}
			working := operation
			working.Phase, working.PreviousVersion, working.LifecycleGrantFence = "WORKING", "", 0
			working.Grants = nil
			previous.OwnerOperation = &lease.raw
			lease, err = s.changeNamespaceRetirementOwner(ctx, previous, working, 1)
			if err != nil {
				return err
			}
		}
		// Recovery actors join the same duplicate-safe operation rather than
		// expiring it or repeatedly invalidating persisted shard progress.
		return s.runNamespaceRetirement(ctx, lease)
	}
	operation.Epoch++
	operation.Token = uuid.NewString()
	operation.Recovered = true
	operation.LifecycleRetireStage, operation.LifecycleRetireProof, operation.LifecycleRetireCommit = 0, 0, 0
	operation.LifecycleAbort, operation.LifecycleGrantFence = 0, 0
	if readErr == nil {
		if ns.Name != operation.Name || !ns.CreationTimestamp.Equal(operation.Created) {
			return datastore.ErrRepairRequired
		}
		if ns.ResourceVersion != operation.InitialVersion && ns.ResourceVersion != operation.RecoveryVersion {
			operation.Abort = true
		}
		operation.PreviousVersion, operation.ResourceVersion = ns.ResourceVersion, operation.RecoveryVersion
		if operation.Abort {
			operation.ResourceVersion = operation.AbortVersion
		}
		operation.Phase = "FENCING"
	}
	lease, err = s.changeNamespaceRetirementOwner(ctx, previous, operation, 1)
	if err != nil {
		return err
	}
	if readErr == nil {
		if err := s.fenceNamespaceRetirementVersion(ctx, lease); err != nil {
			if errors.Is(err, datastore.ErrNotFound) {
				return s.finishNamespaceRetirement(ctx, lease)
			}
			if errors.Is(err, datastore.ErrConflict) {
				return s.abortNamespaceRetirement(ctx, lease, err)
			}
			return err
		}

		if err := s.fenceNamespaceRetirementGrants(ctx, lease); err != nil {
			return err
		}
		working := operation
		working.Phase, working.PreviousVersion, working.LifecycleGrantFence = "WORKING", "", 0
		working.Grants = nil
		lease, err = s.changeNamespaceRetirementOwner(ctx, namespaceCatalogFence{
			Epoch: operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
		}, working, 1)
		if err != nil {
			return err
		}
	}
	return s.runNamespaceRetirement(ctx, lease)
}

func (s *scyllaDatastore) fenceNamespaceRetirementVersion(ctx context.Context, lease *namespaceRetirementLease) error {
	ctx = context.WithValue(ctx, namespaceRetirementContextKey{}, lease)
	if err := s.mutations.injector.Inject("namespace-retirement-version-fence", failureBefore); err != nil {
		return err
	}
	for attempt := 0; attempt < 3; attempt++ {
		ns, err := s.GetNamespace(ctx, lease.operation.NamespaceUID)
		if err != nil {
			return err
		}
		if err := s.requireNamespaceRetirementLease(ctx); err != nil {
			return err
		}
		if ns.ResourceVersion == lease.operation.ResourceVersion {
			return nil
		}
		currentVersion, currentOK := new(big.Int).SetString(ns.ResourceVersion, 10)
		targetVersion, targetOK := new(big.Int).SetString(lease.operation.ResourceVersion, 10)
		if !currentOK || !targetOK {
			return datastore.ErrRepairRequired
		}
		if lease.operation.Abort && currentVersion.Cmp(targetVersion) >= 0 {
			// A later ordinary update preserves the abort fence. Never move
			// its version backwards to resurrect an initial or recovery delete.
			return nil
		}
		if !lease.operation.Abort && ns.ResourceVersion != lease.operation.InitialVersion {
			return datastore.ErrConflict
		}
		if targetVersion.Cmp(currentVersion) <= 0 {
			return datastore.ErrRepairRequired
		}
		applied, err := s.session.Query(
			"UPDATE namespaces_by_uid SET resource_version=? WHERE uid=? IF resource_version=?", nil,
		).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(lease.operation.ResourceVersion, mustParseUUID(ns.UID), ns.ResourceVersion).ExecCASRelease()
		if err == nil && applied {
			return nil
		}
	}
	return datastore.ErrProjectionNotReady
}

func (s *scyllaDatastore) runNamespaceRetirement(ctx context.Context, lease *namespaceRetirementLease) error {
	ctx = context.WithValue(ctx, namespaceRetirementContextKey{}, lease)
	ns, err := s.GetNamespace(ctx, lease.operation.NamespaceUID)
	if errors.Is(err, datastore.ErrNotFound) {
		return s.finishNamespaceRetirement(ctx, lease)
	}
	if err != nil {
		return err
	}
	if ns.ResourceVersion != lease.operation.ResourceVersion ||
		(lease.operation.Terminating && (ns.DeletionTimestamp == nil ||
			!datastore.DeletionFinalizersClear(ns.Finalizers, datastore.NamespaceForegroundDeletionFinalizer))) {
		lease.operation.Abort = true
	}
	parent, err := s.loadNamespaceRepositoryFence(ctx, ns.UID)
	if err != nil {
		return err
	}
	if parent.pending() != 0 {
		return s.abortNamespaceRetirement(ctx, lease, datastore.ErrNamespaceNotEmpty)
	}
	if err := s.checkNamespaceNativeVariantChildren(ctx, ns); err != nil {
		return s.abortNamespaceRetirement(ctx, lease, err)
	}
	blocked, err := s.HasRepositories(ctx, ns.Name)
	if err != nil {
		return err
	}
	if blocked {
		return s.abortNamespaceRetirement(ctx, lease, datastore.ErrNamespaceNotEmpty)
	}
	if lease.operation.Abort {
		return s.abortNamespaceRetirement(ctx, lease, datastore.ErrConflict)
	}
	if err := s.retireProductNamespaceFences(ctx, mustParseUUID(ns.UID)); err != nil {
		if errors.Is(err, datastore.ErrNamespaceNotEmpty) ||
			(errors.Is(err, datastore.ErrConflict) && !lease.operation.Recovered) {
			return s.abortNamespaceRetirement(ctx, lease, err)
		}
		return err
	}
	if err := s.mutations.injector.Inject("namespace-retirement-before-delete", failureBefore); err != nil {
		return err
	}
	if err := s.requireNamespaceRetirementLease(ctx); err != nil {
		return err
	}
	applied, err := s.session.Query(
		"DELETE FROM namespaces_by_uid WHERE uid=? IF resource_version=?", nil,
	).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(mustParseUUID(ns.UID), lease.operation.ResourceVersion).ExecCASRelease()
	if err != nil || !applied {
		committed, resolveErr := s.resolveNamespaceDeleteCommit(ctx, mustParseUUID(ns.UID), err)
		if resolveErr != nil {
			return resolveErr
		}
		if !committed {
			return errors.Join(datastore.ErrProjectionNotReady, err)
		}
	}
	return s.finishNamespaceRetirement(ctx, lease)
}

func (s *scyllaDatastore) finishNamespaceRetirement(ctx context.Context, lease *namespaceRetirementLease) error {
	ctx = context.WithValue(ctx, namespaceRetirementContextKey{}, lease)
	if err := s.requireNamespaceRetirementLease(ctx); err != nil {
		return err
	}
	if err := s.completeResumableNamespaceDeleteCleanup(ctx, lease); err != nil {
		return err
	}
	return s.closeNamespaceRetirement(ctx, lease)
}

func (s *scyllaDatastore) completeResumableNamespaceDeleteCleanup(ctx context.Context, lease *namespaceRetirementLease) error {
	ns := s.namespaceRetirementSnapshot(lease.operation)
	uid := mustParseUUID(ns.UID)
	for lease.operation.LifecycleCleanup < 4 {
		if err := s.requireNamespaceRetirementLease(ctx); err != nil {
			return err
		}
		switch lease.operation.LifecycleCleanup {
		case 0:
			if err := s.session.Query("DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?", nil).
				WithContext(ctx).Consistency(gocql.Quorum).
				Bind(namespaceBucket(ns.CreationTimestamp), ns.CreationTimestamp, uid).ExecRelease(); err != nil {
				return errors.Join(datastore.ErrProjectionNotReady, err)
			}
		case 1:
			if _, err := s.session.Query("DELETE FROM namespaces_by_name WHERE name=? IF uid=?", nil).
				WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(ns.Name, uid).ExecCASRelease(); err != nil {
				return errors.Join(datastore.ErrProjectionNotReady, err)
			}
		case 2:
			var found gocql.UUID
			err := s.session.Session.Query("SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
				namespaceBucket(ns.CreationTimestamp), ns.CreationTimestamp, uid).
				WithContext(ctx).Consistency(gocql.Quorum).Scan(&found)
			if err == nil {
				return datastore.ErrProjectionNotReady
			}
			if !errors.Is(err, gocql.ErrNotFound) {
				return errors.Join(datastore.ErrProjectionNotReady, err)
			}
		case 3:
			var found namespaceNameRow
			err := s.session.Query("SELECT name,uid FROM namespaces_by_name WHERE name=?", nil).
				WithContext(ctx).Consistency(gocql.Quorum).Bind(ns.Name).GetRelease(&found)
			if err == nil && found.UID == uid {
				return datastore.ErrProjectionNotReady
			}
			if err != nil && !errors.Is(err, gocql.ErrNotFound) {
				return errors.Join(datastore.ErrProjectionNotReady, err)
			}
		}
		next := lease.operation
		next.LifecycleCleanup++
		if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("namespace-lifecycle-cleanup-checkpoint", failureAfter); err != nil {
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) abortNamespaceRetirement(ctx context.Context, lease *namespaceRetirementLease, cause error) error {
	cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cleanupCtx = context.WithValue(cleanupCtx, namespaceRetirementContextKey{}, lease)
	uid := mustParseUUID(lease.operation.NamespaceUID)
	ns, err := s.GetNamespace(cleanupCtx, lease.operation.NamespaceUID)
	if err != nil {
		return errors.Join(cause, err)
	}
	alreadyFenced := lease.operation.Abort && lease.operation.Recovered && lease.operation.Phase == "WORKING" &&
		lease.operation.ResourceVersion == lease.operation.AbortVersion
	if !alreadyFenced {
		operation := lease.operation
		operation.Abort = true
		operation.Recovered = true
		operation.Phase = "FENCING"
		operation.PreviousVersion, operation.ResourceVersion = ns.ResourceVersion, operation.AbortVersion
		operation.LifecycleAbort, operation.LifecycleGrantFence = 0, 0
		lease, err = s.changeNamespaceRetirementOwner(cleanupCtx, namespaceCatalogFence{
			Epoch: lease.operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
		}, operation, 1)
		if err != nil {
			return errors.Join(cause, err)
		}
		cleanupCtx = context.WithValue(cleanupCtx, namespaceRetirementContextKey{}, lease)
		// The selected abort version fences initial and recovery deletes.
		if err := s.fenceNamespaceRetirementVersion(cleanupCtx, lease); err != nil {
			return errors.Join(cause, err)
		}
		if err := s.fenceNamespaceRetirementGrants(cleanupCtx, lease); err != nil {
			return errors.Join(cause, err)
		}
		working := lease.operation
		working.Phase, working.PreviousVersion, working.Grants, working.LifecycleGrantFence = "WORKING", "", nil, 0
		lease, err = s.changeNamespaceRetirementOwner(cleanupCtx, namespaceCatalogFence{
			Epoch: lease.operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
		}, working, 1)
		if err != nil {
			return errors.Join(cause, err)
		}
		cleanupCtx = context.WithValue(cleanupCtx, namespaceRetirementContextKey{}, lease)
	}
	if err := s.mutations.injector.Inject("namespace-retirement-abort-fenced", failureBefore); err != nil {
		return errors.Join(cause, err)
	}
	if err := s.ensureAllProductNamespaceCoverageBlockers(cleanupCtx, lease); err != nil {
		return errors.Join(cause, err)
	}
	start := lease.operation.LifecycleAbort
	for index := start; index < productNamespaceShardCount; index++ {
		shard := int8(index)
		state, generation, token, err := s.readProductNamespaceShardFence(cleanupCtx, uid, shard)
		if err != nil {
			return errors.Join(cause, err)
		}
		if err := s.requireNamespaceRetirementLease(cleanupCtx); err != nil {
			return errors.Join(cause, err)
		}
		if state == "ACTIVE" && token != "" {
			// Release can clear a holder without advancing its generation.
			// Keep abort ownership until that generation can be refenced.
			return errors.Join(cause, fmt.Errorf("%w: Namespace abort awaits Product shard %d holder release",
				datastore.ErrProjectionNotReady, shard))
		}
		if state != "ACTIVE" && state != "TERMINATING" && state != "RETIRED" {
			return errors.Join(cause, datastore.ErrRepairRequired)
		}
		if generation == math.MaxInt64 {
			return errors.Join(cause, datastore.ErrRepairRequired)
		}
		// Refence quiescent ACTIVE shards too: a revoked actor's staging CAS
		// may already be in flight but not yet visible. Preserve live writers.
		err = s.executeNamespaceRetirementGrant(cleanupCtx, lease, namespaceRetirementShardGrant{
			Shard: shard, State: state, Generation: generation, Token: token, NextState: "ACTIVE",
		})
		if err != nil {
			return errors.Join(cause, datastore.ErrProjectionNotReady, err)
		}
		if (index+1)%productNamespaceLifecycleBatchSize == 0 || index+1 == productNamespaceShardCount {
			next := lease.operation
			next.LifecycleAbort = index + 1
			if err := s.checkpointNamespaceRetirement(cleanupCtx, lease, next); err != nil {
				return errors.Join(cause, err)
			}
			if err := s.mutations.injector.Inject("namespace-lifecycle-abort-checkpoint", failureAfter); err != nil {
				return errors.Join(cause, err)
			}
		}
	}
	if err := s.closeNamespaceRetirement(cleanupCtx, lease); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func (s *scyllaDatastore) recoverNamespaceCatalogPage(
	ctx context.Context, shard, limit int, cursor string,
) (*datastore.ProductVariantNamespaceFenceRecoveryPage, error) {
	page, err := s.ListProductVariantNamespaceFences(ctx, shard, limit, cursor)
	if err != nil {
		return nil, err
	}
	result := &datastore.ProductVariantNamespaceFenceRecoveryPage{NextCursor: page.NextCursor}
	for _, metadata := range page.Items {
		item := datastore.ProductVariantNamespaceFenceRecovery{Fence: metadata}
		if metadata.Invalid {
			item.Err = datastore.ErrRepairRequired
		} else {
			fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(metadata.NamespaceUID))
			switch {
			case err != nil:
				item.Err = err
			case fence.Epoch != metadata.Epoch || fence.Pending != metadata.Pending:
				item.Err = datastore.ErrConflict
			case fence.OwnerOperation != nil && strings.HasPrefix(*fence.OwnerOperation, namespaceRetirementPrefix):
				item.Err = s.recoverNamespaceRetirement(ctx, fence)
				if errors.Is(item.Err, context.DeadlineExceeded) || errors.Is(item.Err, context.Canceled) {
					item.Err = errors.Join(datastore.ErrProjectionNotReady, item.Err)
				}
				if item.Err == datastore.ErrNamespaceNotEmpty {
					item.Err = nil
				}
				item.Recovered = item.Err == nil
			default:
				owner, err := s.GetProductVariantNamespaceOperation(ctx, metadata.NamespaceUID)
				if err != nil {
					item.Err = err
				} else if owner != nil && (owner.Epoch != metadata.Epoch || owner.Source.NamespaceUID != metadata.NamespaceUID) {
					item.Err = datastore.ErrConflict
				} else if owner != nil && owner.Phase != datastore.ProductVariantNamespaceClosed {
					item.Err = s.RecoverProductVariantNamespaceOperation(ctx, metadata.NamespaceUID, owner.Epoch, owner.OperationID)
					item.Recovered = item.Err == nil
				}
				if errors.Is(item.Err, datastore.ErrNotFound) {
					item.Err = datastore.ErrRepairRequired
				}
			}
		}
		if item.Err != nil && !errors.Is(item.Err, datastore.ErrConflict) &&
			!errors.Is(item.Err, datastore.ErrRepairRequired) && !errors.Is(item.Err, datastore.ErrProjectionNotReady) {
			return nil, fmt.Errorf("namespace catalog recovery: %w", item.Err)
		}
		result.Items = append(result.Items, item)
	}
	return result, nil
}
