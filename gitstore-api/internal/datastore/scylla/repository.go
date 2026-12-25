// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/scylladb/gocqlx/v3/qb"
)

type repositoryRow struct {
	APIVersion        string            `db:"api_version"`
	Kind              string            `db:"kind"`
	Namespace         string            `db:"namespace"`
	UID               gocql.UUID        `db:"uid"`
	Name              string            `db:"name"`
	Generation        int64             `db:"generation"`
	ResourceVersion   string            `db:"resource_version"`
	Revision          string            `db:"revision"`
	CreationTimestamp time.Time         `db:"creation_timestamp"`
	CreationActor     string            `db:"creation_actor"`
	UpdateTimestamp   time.Time         `db:"update_timestamp"`
	UpdateActor       string            `db:"update_actor"`
	Labels            map[string]string `db:"labels"`
	Annotations       map[string]string `db:"annotations"`
	OwnerReferences   string            `db:"owner_references"`
	Finalizers        []string          `db:"finalizers"`
	DeletionTimestamp *time.Time        `db:"deletion_timestamp"`
	RepositoryID      *gocql.UUID       `db:"repository_id"`
	SourcePath        string            `db:"source_path"`
	GitCommitSHA      string            `db:"git_commit_sha"`
	GitRef            string            `db:"git_ref"`
	Spec              string            `db:"spec"`
	Body              string            `db:"body"`
	Status            string            `db:"status"`
	DefaultBranch     string            `db:"default_branch"`
	StorageClass      string            `db:"storage_class"`
	MaxPackSizeBytes  int64             `db:"max_pack_size_bytes"`
	MaxFileSizeBytes  int64             `db:"max_file_size_bytes"`
}

type repositoryIndexRow struct {
	Namespace         string     `db:"namespace"`
	Bucket            string     `db:"bucket"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	UID               gocql.UUID `db:"uid"`
}

const (
	namespaceRepositoryFenceAttempts   = 8
	namespaceRepositoryReleaseTimeout  = 5 * time.Second
	namespaceCatalogReservationTimeout = 5 * time.Second
)

// The pending counter blocks termination while a create is in flight. The
// monotonic epoch also detects a create that starts and finishes between the
// deletion path's fence snapshot and its emptiness check.
type namespaceRepositoryFence struct {
	RepositoryCreationEpoch    *int64     `db:"repository_creation_epoch"`
	PendingRepositoryCreations *int64     `db:"pending_repository_creations"`
	DeletionTimestamp          *time.Time `db:"deletion_timestamp"`
	Status                     *string    `db:"status"`
	WatchCommitted             *bool      `db:"watch_committed"`
}

func (f namespaceRepositoryFence) hasDeletionIntent() bool {
	return f.Status != nil && datastore.HasDeletionIntent(json.RawMessage(*f.Status))
}

func (f namespaceRepositoryFence) epoch() int64 {
	if f.RepositoryCreationEpoch == nil {
		return 0
	}
	return *f.RepositoryCreationEpoch
}

func (f namespaceRepositoryFence) pending() int64 {
	if f.PendingRepositoryCreations == nil {
		return 0
	}
	return *f.PendingRepositoryCreations
}

func (f namespaceRepositoryFence) expectedEpoch() any {
	if f.RepositoryCreationEpoch == nil {
		return nil
	}
	return *f.RepositoryCreationEpoch
}

func (f namespaceRepositoryFence) expectedPending() any {
	if f.PendingRepositoryCreations == nil {
		return nil
	}
	return *f.PendingRepositoryCreations
}

func (s *scyllaDatastore) CreateRepositoryInActiveNamespace(ctx context.Context, repository *datastore.Repository) error {
	if repository == nil {
		return fmt.Errorf("%w: repository is nil", datastore.ErrInvalidArgument)
	}
	namespace, err := s.GetNamespaceByName(ctx, repository.Namespace)
	if err != nil {
		return err
	}
	if namespace.DeletionTimestamp != nil || datastore.HasDeletionIntent(namespace.Status) {
		return datastore.ErrNamespaceNotActive
	}
	return executeNamespaceRepositoryReservation(
		ctx,
		func() error { return s.reserveNamespaceRepository(ctx, namespace.UID) },
		func(releaseCtx context.Context) error {
			return s.releaseNamespaceRepository(releaseCtx, namespace.UID)
		},
		func() error { return s.createRepository(ctx, repository) },
		datastore.MutationStep{
			Operation:    "create_repository",
			ResourceKind: "Namespace",
			ResourceUID:  namespace.UID,
			Projection:   "namespaces_by_uid.pending_repository_creations",
			LookupKey:    namespace.Name,
		},
		fmt.Sprintf("repository %s was created", repository.UID),
	)
}

func executeNamespaceRepositoryReservation(
	ctx context.Context,
	reserve func() error,
	release func(context.Context) error,
	operation func() error,
	step datastore.MutationStep,
	successDescription string,
) error {
	if err := reserve(); err != nil {
		return err
	}
	operationErr := operation()
	if errors.Is(operationErr, datastore.ErrRepairRequired) {
		return operationErr
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
	defer cancel()
	releaseErr := release(releaseCtx)
	if releaseErr == nil {
		return operationErr
	}
	step.Action = "release_reservation"
	primary := operationErr
	if primary == nil {
		step.Action = "complete_reservation"
		primary = errors.New(successDescription)
	}
	return datastore.NewRepairRequiredError(step, primary, releaseErr)
}

func (s *scyllaDatastore) completeNamespaceRepositoryRepair(
	ctx context.Context,
	repair NamespaceRepositoryFenceRepair,
) error {
	uid := mustParseUUID(repair.UID)
	if repair.Catalog {
		applied, err := s.session.Query(
			"UPDATE "+namespaceCatalogFencesTable+" SET pending=?,owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil,
		).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
			Bind(int64(0), nil, uid, repair.RepositoryCreationEpoch, repair.PendingRepositoryCreations, repair.CatalogOwnerOperation).ExecCASRelease()
		if err != nil {
			return fmt.Errorf("scylla: complete namespace catalog repair: %w", err)
		}
		if !applied {
			return datastore.ErrConflict
		}
		return nil
	}
	applied, err := s.session.Query(
		"UPDATE namespaces_by_uid SET pending_repository_creations=? WHERE uid=? "+
			"IF repository_creation_epoch=? AND pending_repository_creations=? AND deletion_timestamp=?",
		nil,
	).WithContext(ctx).Bind(
		int64(0),
		uid,
		repair.RepositoryCreationEpoch,
		repair.PendingRepositoryCreations,
		nil,
	).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: complete namespace repository repair: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) loadNamespaceRepositoryFence(ctx context.Context, namespaceUID string) (namespaceRepositoryFence, error) {
	uid, err := gocql.ParseUUID(namespaceUID)
	if err != nil {
		return namespaceRepositoryFence{}, fmt.Errorf("%w: invalid namespace uid %s", datastore.ErrInvalidArgument, namespaceUID)
	}
	var fence namespaceRepositoryFence
	if err := s.session.Query(
		"SELECT repository_creation_epoch, pending_repository_creations, deletion_timestamp, status, watch_committed FROM namespaces_by_uid WHERE uid=?",
		nil,
	).WithContext(ctx).Bind(uid).GetRelease(&fence); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return namespaceRepositoryFence{}, fmt.Errorf("%w: namespace uid %s", datastore.ErrNotFound, namespaceUID)
		}
		return namespaceRepositoryFence{}, fmt.Errorf("scylla: load namespace repository fence: %w", err)
	}
	if fence.RepositoryCreationEpoch == nil || fence.PendingRepositoryCreations == nil {
		return namespaceRepositoryFence{}, fmt.Errorf("%w: namespace uid %s has an uninitialized repository fence", datastore.ErrRepairRequired, namespaceUID)
	}
	return fence, nil
}

func (s *scyllaDatastore) reserveNamespaceRepository(ctx context.Context, namespaceUID string) error {
	uid := mustParseUUID(namespaceUID)
	for range namespaceRepositoryFenceAttempts {
		fence, err := s.loadNamespaceRepositoryFence(ctx, namespaceUID)
		if err != nil {
			return err
		}
		if fence.DeletionTimestamp != nil || fence.hasDeletionIntent() {
			return datastore.ErrNamespaceNotActive
		}
		applied, err := s.session.Query(
			"UPDATE namespaces_by_uid SET repository_creation_epoch=?, pending_repository_creations=? WHERE uid=? "+
				"IF repository_creation_epoch=? AND pending_repository_creations=? AND deletion_timestamp=? AND status=?",
			nil,
		).WithContext(ctx).Bind(
			fence.epoch()+1,
			fence.pending()+1,
			uid,
			fence.expectedEpoch(),
			fence.expectedPending(),
			nil,
			fence.Status,
		).ExecCASRelease()
		if err != nil {
			return fmt.Errorf("scylla: reserve namespace repository creation: %w", err)
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) reserveNamespaceCatalog(ctx context.Context, namespaceUID string, allowTerminating bool) (int64, string, error) {
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	uid := mustParseUUID(namespaceUID)
	delay := 10 * time.Millisecond
	for {
		fence, err := s.loadNamespaceCatalogFence(ctx, uid)
		if err != nil {
			return 0, "", err
		}
		if fence.Pending == 0 {
			if fence.Epoch == math.MaxInt64 {
				return 0, "", datastore.ErrRepairRequired
			}
			owner := namespaceCatalogOrdinaryOwnerPrefix + uuid.NewString()
			applied, err := s.session.Query(
				"UPDATE "+namespaceCatalogFencesTable+" SET epoch=?,pending=?,owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil,
			).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
				Bind(fence.Epoch+1, int64(1), owner, uid, fence.Epoch, int64(0), fence.OwnerOperation).ExecCASRelease()
			if err != nil {
				cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
				cleanupErr := s.cancelNamespaceCatalogReservation(cleanupCtx, uid, fence, owner)
				cleanupCancel()
				if cleanupErr == nil {
					return 0, "", err
				}
				return 0, "", datastore.NewRepairRequiredError(datastore.MutationStep{
					Operation: "catalog_lifecycle", ResourceKind: "Namespace", ResourceUID: namespaceUID,
					Projection: namespaceCatalogFencesTable, Action: "reserve",
				}, err, cleanupErr)
			}
			if applied {
				parent, parentErr := s.loadNamespaceRepositoryFence(ctx, namespaceUID)
				if parentErr == nil && parent.WatchCommitted != nil && !*parent.WatchCommitted {
					parentErr = datastore.ErrNotFound
				}
				if parentErr == nil && !allowTerminating && (parent.DeletionTimestamp != nil || parent.hasDeletionIntent()) {
					parentErr = datastore.ErrNamespaceNotActive
				}
				if parentErr == nil && parent.pending() == 0 {
					return fence.Epoch + 1, owner, nil
				}
				releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
				releaseErr := s.releaseOwnedNamespaceCatalog(releaseCtx, namespaceUID, fence.Epoch+1, &owner)
				releaseCancel()
				if releaseErr != nil {
					return 0, "", datastore.NewRepairRequiredError(datastore.MutationStep{
						Operation: "catalog_lifecycle", ResourceKind: "Namespace", ResourceUID: namespaceUID,
						Projection: namespaceCatalogFencesTable, Action: "release_reservation",
					}, parentErr, releaseErr)
				}
				if parentErr != nil {
					return 0, "", parentErr
				}
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, "", ctx.Err()
		case <-timer.C:
		}
		if delay < 100*time.Millisecond {
			delay = min(2*delay, 100*time.Millisecond)
		}
	}
}

// A failed acquisition never enters the mutation. Advancing its old epoch
// fences a delayed CAS; a matching owner identifies an acquisition that won.
func (s *scyllaDatastore) cancelNamespaceCatalogReservation(ctx context.Context, uid gocql.UUID, before namespaceCatalogFence, owner string) error {
	for {
		applied, err := s.session.Query(
			"UPDATE "+namespaceCatalogFencesTable+" SET epoch=?,pending=?,owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil,
		).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
			Bind(before.Epoch+1, int64(0), nil, uid, before.Epoch, int64(0), before.OwnerOperation).ExecCASRelease()
		if err == nil && applied {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		current, readErr := s.readNamespaceCatalogFence(ctx, uid)
		if readErr != nil {
			return errors.Join(err, fmt.Errorf("scylla: confirm canceled namespace reservation: %w", readErr))
		}
		if current.Epoch > before.Epoch {
			if current.Epoch == before.Epoch+1 && current.Pending == 1 && sameNamespaceCatalogOwner(current.OwnerOperation, &owner) {
				return s.releaseOwnedNamespaceCatalog(ctx, uid.String(), current.Epoch, &owner)
			}
			return nil
		}
		if current.Epoch != before.Epoch || current.Pending != 0 || !sameNamespaceCatalogOwner(current.OwnerOperation, before.OwnerOperation) {
			return errors.Join(err, datastore.ErrConflict)
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

func (s *scyllaDatastore) withExistingNamespaceCatalogFence(ctx context.Context, namespace string, allowTerminating bool, operation func() error) error {
	if _, err := s.getNamespaceUIDByName(ctx, namespace); err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			return operation()
		}
		return err
	}
	return s.withNamespaceCatalogFence(ctx, namespace, allowTerminating, operation)
}

func (s *scyllaDatastore) withNamespaceCatalogFence(ctx context.Context, namespace string, allowTerminating bool, operation func() error) error {
	uid, err := s.getNamespaceUIDByName(ctx, namespace)
	if err != nil {
		return err
	}
	var epoch int64
	var owner string
	return executeNamespaceRepositoryReservation(ctx,
		func() error {
			var err error
			epoch, owner, err = s.reserveNamespaceCatalog(ctx, uid.String(), allowTerminating)
			return err
		},
		func(releaseCtx context.Context) error {
			return s.releaseOwnedNamespaceCatalog(releaseCtx, uid.String(), epoch, &owner)
		},
		operation,
		datastore.MutationStep{Operation: "catalog_lifecycle", ResourceKind: "Namespace", ResourceUID: uid.String(), Projection: namespaceCatalogFencesTable, LookupKey: namespace},
		"catalog lifecycle mutation committed",
	)
}

// productVariantCreateProgress records how far a create attempt got.
type productVariantCreateProgress struct{ reserved, published bool }

// createProductVariantWithNamespaceCatalogOperation retries an attempt that
// lost a race (ErrConflict) before the source was published. Such an attempt
// is fully compensated, so a concurrent parent status or clock writer only
// costs a short bounded backoff instead of failing the create.
func (s *scyllaDatastore) createProductVariantWithNamespaceCatalogOperation(ctx context.Context, variant *datastore.ProductVariant,
	verify func(context.Context, datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariant, error)) error {
	deadline := time.Now().Add(namespaceCatalogFenceRetryWindow)
	backoff := namespaceCatalogFenceRetryBase
	for {
		var progress productVariantCreateProgress
		err := s.createProductVariantWithNamespaceCatalogOperationOnce(ctx, variant, verify, &progress)
		// Only a compensated attempt that lost a race after reserving is
		// retried; a conflict found at reservation (for example a retired UID)
		// is genuine and must reach the caller.
		if err == nil || !progress.reserved || progress.published || !errors.Is(err, datastore.ErrConflict) ||
			errors.Is(err, datastore.ErrRepairRequired) || !time.Now().Add(backoff).Before(deadline) {
			return err
		}
		timer := time.NewTimer(time.Duration(rand.Int64N(int64(backoff)) + 1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, namespaceCatalogFenceRetryMax)
		// The aborted attempt sealed its UID, so the next one is a new incarnation.
		variant.UID = uuid.NewString()
	}
}

func (s *scyllaDatastore) createProductVariantWithNamespaceCatalogOperationOnce(ctx context.Context, variant *datastore.ProductVariant,
	verify func(context.Context, datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariant, error), progress *productVariantCreateProgress) (result error) {
	if verify == nil {
		return datastore.ErrProjectionNotReady
	}
	if variant == nil {
		return datastore.ErrInvalidArgument
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	owner, err := s.ReserveProductVariantNamespaceOperation(ctx, datastore.ProductVariantNamespaceRequest{
		Identity: datastore.ProductVariantIdentity{
			Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID,
		},
		CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
		OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationCreate,
	})
	if err != nil {
		return fmt.Errorf("owned ProductVariant create reserve-operation: %w", err)
	}
	progress.reserved = true
	reserved := *owner
	var frozen *datastore.ProductVariantNamespaceOperation
	defer func() {
		if result == nil {
			return
		}
		recoveryCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
		defer stop()
		if err := s.recoverProductVariantNamespaceOperation(recoveryCtx, reserved.Source.NamespaceUID, reserved.Epoch, reserved.OperationID); err != nil {
			result = datastore.NewRepairRequiredError(datastore.MutationStep{
				Operation: "create", ResourceKind: "ProductVariant", ResourceUID: reserved.Source.Identity.UID,
				Projection: namespaceCatalogFencesTable, Action: "recover_owned_creation",
			}, result, err)
			return
		}
		// Recovery closed the operation; when it proved the frozen candidate
		// committed, the interrupted call succeeded and must not report failure.
		if frozen == nil {
			return
		}
		if verified, err := verify(recoveryCtx, *frozen); err == nil && verified != nil {
			*variant, result = *verified, nil
			return
		}
		if progress.published && errors.Is(result, datastore.ErrConflict) {
			if err := s.validateProductVariantNamespaceInitialSeal(recoveryCtx, *frozen); err != nil {
				result = errors.Join(result, fmt.Errorf("scylla: prove aborted ProductVariant create: %w", err))
			} else {
				progress.published = false
			}
		}
	}()
	owner, err = s.FreezeProductVariantNamespaceInitialClaims(ctx, *owner, variant)
	if err != nil {
		return fmt.Errorf("owned ProductVariant create freeze-initial-claims: %w", err)
	}
	frozen = owner
	bound, err := datastore.ProductVariantBoundProductUID(owner.InitialCreate.Candidate.OwnerReferences)
	if err != nil {
		return fmt.Errorf("owned ProductVariant create bound-product: %w", err)
	}
	if bound != "" {
		head, err := s.ensureProductVariantRelationHead(ctx, datastore.ProductVariantRelationKey{
			NamespaceUID: owner.Source.NamespaceUID, ProductUID: bound,
		})
		if err != nil {
			return fmt.Errorf("owned ProductVariant create read-relation-head: %w", err)
		}
		if head.OperationID != "" || len(head.Intent) != 0 ||
			(head.Phase != datastore.ProductVariantRelationStable && head.Phase != datastore.ProductVariantRelationTerminating) {
			// A parent status or update writer holds the head for milliseconds.
			return fmt.Errorf("owned ProductVariant create relation-head: parent write in flight: %w", datastore.ErrConflict)
		}
		owner, err = s.FreezeProductVariantNamespaceRelation(ctx, *owner, head)
		if err != nil {
			return fmt.Errorf("owned ProductVariant create freeze-relation: %w", err)
		}
		// Incomplete or unoffered selections bind without a combination claim.
		resolves, err := s.productVariantSelectionsResolve(ctx, owner.InitialCreate.Candidate, owner.RelationPermission)
		if err != nil {
			return fmt.Errorf("owned ProductVariant create resolve-selections: %w", err)
		}
		if resolves {
			owner, err = s.FreezeProductVariantNamespaceCombinationClaim(ctx, *owner)
			if err != nil {
				return fmt.Errorf("owned ProductVariant create freeze-combination: %w", err)
			}
		}
	}
	digest, err := datastore.ProductVariantMutationDigest(owner.InitialCreate.Candidate)
	if err != nil {
		return fmt.Errorf("owned ProductVariant create digest: %w", err)
	}
	intent := datastore.ProductVariantMutationIntent{
		OperationID: owner.OperationID, Identity: owner.Source.Identity,
		Kind: datastore.ProductVariantMutationCreate, NextResourceVersion: owner.Source.ResourceVersion,
		CandidateDigest: digest,
	}
	if bound != "" {
		intent.ParentUID, intent.ParentEpoch = owner.RelationPermission.Key.ProductUID, owner.RelationPermission.Epoch+1
		if claim := owner.CombinationClaimPermission; claim != nil {
			intent.NewClaimKeys = []string{"combination:" + claim.Hash}
		}
	}
	owner, err = s.FreezeProductVariantNamespaceMutation(ctx, *owner, intent)
	if err != nil {
		return fmt.Errorf("owned ProductVariant create freeze-mutation: %w", err)
	}
	for _, freeze := range []func(context.Context, datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantNamespaceOperation, error){
		s.FreezeProductVariantNamespaceSourceClock, s.FreezeProductVariantNamespaceTarget,
	} {
		owner, err = freeze(ctx, *owner)
		if err != nil {
			return fmt.Errorf("owned ProductVariant create freeze-clock-or-target: %w", err)
		}
	}
	candidate := owner.InitialCreate.Candidate
	contentDigest, err := translation.TargetContentDigestStringSpec(ctx, candidate.APIVersion, candidate.Kind, string(candidate.Spec), candidate.Body)
	if err != nil {
		return fmt.Errorf("owned ProductVariant create content-digest: %w", err)
	}
	owner, err = s.FreezeProductVariantNamespaceTargetWrite(ctx, *owner, datastore.TranslationTargetWriteIntent{
		ID: owner.OperationID, NextUID: owner.Source.Identity.UID,
		SourceDigest: contentDigest, CreationTimestamp: owner.Source.CreationTimestamp,
	})
	if err != nil {
		return fmt.Errorf("owned ProductVariant create freeze-target-write: %w", err)
	}
	owner, err = s.AdvanceProductVariantNamespaceOperation(ctx, *owner)
	if err != nil {
		return fmt.Errorf("owned ProductVariant create advance: %w", err)
	}
	if bound != "" {
		_, err = s.ReserveProductVariantNamespaceRelation(ctx, *owner, datastore.ProductVariantRelationIntent{
			Mutation: *owner.MutationPermission, ParentResourceVersion: owner.RelationPermission.ResourceVersion,
			BlockingDelta: 1,
		})
		if err != nil {
			return fmt.Errorf("owned ProductVariant create reserve-relation: %w", err)
		}
		if owner.CombinationClaimPermission != nil {
			if err := s.ReserveProductVariantNamespaceCombinationClaim(ctx, *owner); err != nil {
				return fmt.Errorf("owned ProductVariant create reserve-combination: %w", err)
			}
		}
	}
	for _, grant := range []func(context.Context, datastore.ProductVariantNamespaceOperation) error{
		s.ReserveProductVariantNamespaceInitialClaims, s.ReserveProductVariantNamespaceSourceClock,
	} {
		if err := grant(ctx, *owner); err != nil {
			return fmt.Errorf("owned ProductVariant create grant: %w", err)
		}
	}
	if _, err := s.ReserveProductVariantNamespaceTarget(ctx, *owner); err != nil {
		return fmt.Errorf("owned ProductVariant create reserve-target: %w", err)
	}
	progress.published = true
	if err := s.PublishProductVariantNamespaceInitialSource(ctx, *owner); err != nil {
		return fmt.Errorf("owned ProductVariant create publish-source product_variants_by_key: %w", err)
	}
	if err := s.recoverProductVariantNamespaceOperation(ctx, owner.Source.NamespaceUID, owner.Epoch, owner.OperationID); err != nil {
		return fmt.Errorf("owned ProductVariant create recover: %w", err)
	}
	verified, err := verify(ctx, *owner)
	if err != nil {
		return fmt.Errorf("owned ProductVariant create verify: %w", err)
	}
	if verified == nil {
		return datastore.ErrProjectionNotReady
	}
	*variant = *verified
	return nil
}

func (s *scyllaDatastore) releaseNamespaceRepository(ctx context.Context, namespaceUID string) error {
	uid := mustParseUUID(namespaceUID)
	for range namespaceRepositoryFenceAttempts {
		fence, err := s.loadNamespaceRepositoryFence(ctx, namespaceUID)
		if err != nil {
			if errors.Is(err, datastore.ErrNotFound) {
				return nil
			}
			return err
		}
		if fence.pending() <= 0 {
			return nil
		}
		applied, err := s.session.Query(
			"UPDATE namespaces_by_uid SET pending_repository_creations=? WHERE uid=? "+
				"IF repository_creation_epoch=? AND pending_repository_creations=?",
			nil,
		).WithContext(ctx).Bind(
			fence.pending()-1,
			uid,
			fence.expectedEpoch(),
			fence.expectedPending(),
		).ExecCASRelease()
		if err != nil {
			return fmt.Errorf("scylla: release namespace repository reservation: %w", err)
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) CreateRepository(ctx context.Context, repository *datastore.Repository) error {
	if repository == nil {
		return datastore.ErrInvalidArgument
	}
	_, err := s.GetNamespaceByName(ctx, repository.Namespace)
	if err == nil {
		return s.CreateRepositoryInActiveNamespace(ctx, repository)
	}
	if !errors.Is(err, datastore.ErrNotFound) {
		return err
	}
	return s.createRepository(ctx, repository)
}

func (s *scyllaDatastore) createRepository(ctx context.Context, repository *datastore.Repository) error {
	if repository == nil {
		return fmt.Errorf("%w: repository is nil", datastore.ErrInvalidArgument)
	}
	if repository.UID == "" || repository.Namespace == "" || repository.Name == "" {
		return fmt.Errorf("%w: repository uid, namespace, and name are required", datastore.ErrInvalidArgument)
	}
	if _, err := gocql.ParseUUID(repository.UID); err != nil {
		return fmt.Errorf("%w: invalid repository uid %s", datastore.ErrInvalidArgument, repository.UID)
	}
	var lifecycle struct {
		Deleted bool `db:"deleted"`
	}
	err := s.session.Query("SELECT deleted FROM repository_catalog_projection_state WHERE repository_id=?", nil).
		WithContext(ctx).Bind(mustParseUUID(repository.UID)).GetRelease(&lifecycle)
	if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return err
	}
	if lifecycle.Deleted {
		return datastore.ErrConflict
	}
	datastore.NormalizeRepositoryContract(repository)
	row := toRepositoryRow(repository)
	path := repositoryPath{namespace: repository.Namespace, name: repository.Name}
	pathCreated, err := s.reserveRepositoryPathOwned(ctx, path, repository.UID)
	if err != nil {
		return err
	}

	insert, names := s.repositoryByUIDTable.Insert()
	err = s.mutations.injector.Inject("create-retained-repository-domain", failureBefore)
	var applied bool
	if err == nil {
		applied, err = s.session.Query(insert+" IF NOT EXISTS", names).WithContext(ctx).
			BindStruct(row).ExecCASRelease()
	}
	if err != nil {
		if pathCreated {
			if compensationErr := s.releaseRepositoryPath(ctx, path, repository.UID); compensationErr != nil {
				return datastore.NewRepairRequiredError(
					datastore.MutationStep{
						Operation:    "create_repository",
						ResourceKind: "Repository",
						ResourceUID:  repository.UID,
						Projection:   "namespace_mappings",
						LookupKey:    path.key(),
						Action:       "reserve",
					},
					fmt.Errorf("scylla: create repository authoritative row: %w", err),
					compensationErr,
				)
			}
		}
		return fmt.Errorf("scylla: create repository authoritative row: %w", err)
	}
	if !applied {
		if pathCreated {
			if compensationErr := s.releaseRepositoryPath(ctx, path, repository.UID); compensationErr != nil {
				return datastore.NewRepairRequiredError(
					datastore.MutationStep{
						Operation:    "create_repository",
						ResourceKind: "Repository",
						ResourceUID:  repository.UID,
						Projection:   "namespace_mappings",
						LookupKey:    path.key(),
						Action:       "reserve",
					},
					fmt.Errorf("%w: repository uid %s", datastore.ErrAlreadyExists, repository.UID),
					compensationErr,
				)
			}
		}
		return fmt.Errorf("%w: repository uid %s", datastore.ErrAlreadyExists, repository.UID)
	}

	reverseCreated, err := s.reserveRepositoryReverseMappingOwned(ctx, path, repository.UID)
	if err != nil {
		return s.failRepositoryCreate(ctx, repository, path, pathCreated, false, err)
	}
	bucket := namespaceBucket(repository.CreationTimestamp)
	if err := s.insertRepositoryProjections(ctx, repository.Namespace, bucket, repository.CreationTimestamp, row.UID); err != nil {
		return s.failRepositoryCreate(ctx, repository, path, pathCreated, reverseCreated, err)
	}
	if err := s.session.Query("INSERT INTO repository_catalog_projection_state (repository_id,membership_ready) VALUES (?,?)", nil).
		WithContext(ctx).Bind(row.UID, true).ExecRelease(); err != nil {
		return s.failRepositoryCreate(ctx, repository, path, pathCreated, reverseCreated, err)
	}
	return nil
}

func (s *scyllaDatastore) failRepositoryCreate(
	ctx context.Context,
	repository *datastore.Repository,
	path repositoryPath,
	pathCreated, reverseCreated bool,
	primary error,
) error {
	var compensationErr error
	uid := mustParseUUID(repository.UID)
	applied, err := s.session.Query(
		"DELETE FROM repositories_by_uid WHERE uid=? IF resource_version=?",
		nil,
	).WithContext(ctx).Bind(uid, repository.ResourceVersion).ExecCASRelease()
	if err != nil {
		compensationErr = errors.Join(compensationErr, fmt.Errorf("delete authoritative repository: %w", err))
	} else if !applied {
		compensationErr = errors.Join(compensationErr, fmt.Errorf("authoritative repository changed during compensation"))
	}
	if reverseCreated {
		if err := s.releaseRepositoryReverseMapping(ctx, path, repository.UID); err != nil {
			compensationErr = errors.Join(compensationErr, err)
		}
	}
	if pathCreated {
		if err := s.releaseRepositoryPath(ctx, path, repository.UID); err != nil {
			compensationErr = errors.Join(compensationErr, err)
		}
	}
	if compensationErr != nil {
		return datastore.NewRepairRequiredError(
			datastore.MutationStep{
				Operation:    "create_repository",
				ResourceKind: "Repository",
				ResourceUID:  repository.UID,
				Projection:   "repository_projections",
				LookupKey:    path.key(),
				Action:       "compensate",
			},
			primary,
			compensationErr,
		)
	}
	return primary
}

func (s *scyllaDatastore) GetRepository(ctx context.Context, uidString string) (*datastore.Repository, error) {
	uid, err := gocql.ParseUUID(uidString)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid repository uid %s", datastore.ErrNotFound, uidString)
	}
	stmt, names := s.repositoryByUIDTable.Get()
	var row repositoryRow
	if err := s.session.Query(stmt, names).WithContext(ctx).
		BindMap(qb.M{"uid": uid}).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: repository uid %s", datastore.ErrNotFound, uidString)
		}
		return nil, fmt.Errorf("scylla: get repository: %w", err)
	}
	return fromRepositoryRow(&row), nil
}

func (s *scyllaDatastore) ListRepositoriesByNamespace(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Repository], error) {
	return s.listRepositories(ctx, namespace, page)
}

func (s *scyllaDatastore) ListRepositories(ctx context.Context, page datastore.PageParams) (*datastore.PageResult[datastore.Repository], error) {
	return s.listRepositories(ctx, "", page)
}

func (s *scyllaDatastore) listRepositories(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Repository], error) {
	limit := page.Limit()
	items, err := collectRepositoryPage(
		ctx,
		repositoryBucketsForPage(page, time.Now().UTC()),
		page,
		func(ctx context.Context, bucket string, bucketPage datastore.PageParams) ([]repositoryIndexRow, error) {
			statement, args, err := repositoryIndexSelect(namespace, bucket, bucketPage)
			if err != nil {
				return nil, err
			}
			var rows []repositoryIndexRow
			if err := s.session.Query(statement, nil).WithContext(ctx).Bind(args...).SelectRelease(&rows); err != nil {
				return nil, fmt.Errorf("scylla: list repositories bucket %s: %w", bucket, err)
			}
			return rows, nil
		},
		func(ctx context.Context, uid string) (*datastore.Repository, error) {
			return s.GetRepository(ctx, uid)
		},
	)
	if err != nil {
		return nil, err
	}
	result := buildPageResult(items, limit, page)
	return result, nil
}

type repositoryIndexFetcher func(context.Context, string, datastore.PageParams) ([]repositoryIndexRow, error)
type repositoryHydrator func(context.Context, string) (*datastore.Repository, error)

func collectRepositoryPage(
	ctx context.Context,
	buckets []string,
	page datastore.PageParams,
	fetch repositoryIndexFetcher,
	hydrate repositoryHydrator,
) ([]*datastore.Repository, error) {
	limit := page.Limit()
	items := make([]*datastore.Repository, 0, limit+1)
	for _, bucket := range buckets {
		bucketPage := page
		if page.After != "" && !cursorInNamespaceBucket(page.After, bucket) {
			bucketPage.After = ""
		}
		if page.Before != "" && !cursorInNamespaceBucket(page.Before, bucket) {
			bucketPage.Before = ""
		}

		for len(items) < limit+1 {
			rows, err := fetch(ctx, bucket, bucketPage)
			if err != nil {
				return nil, err
			}
			if len(rows) == 0 {
				break
			}
			for _, index := range rows {
				repository, err := hydrate(ctx, index.UID.String())
				if errors.Is(err, datastore.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, fmt.Errorf("scylla: hydrate listed repository: %w", err)
				}
				items = append(items, repository)
				if len(items) >= limit+1 {
					break
				}
			}
			if len(items) >= limit+1 || len(rows) < limit+1 {
				break
			}

			last := rows[len(rows)-1]
			cursor := encodeKeysetCursor(last.CreationTimestamp, last.UID.String())
			if page.Last > 0 {
				bucketPage.Before = cursor
				bucketPage.After = ""
			} else {
				bucketPage.After = cursor
				bucketPage.Before = ""
			}
		}
		if len(items) >= limit+1 {
			break
		}
	}
	if page.Last > 0 {
		for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
			items[left], items[right] = items[right], items[left]
		}
	}
	return items, nil
}

func repositoryBucketsForPage(page datastore.PageParams, now time.Time) []string {
	// Include the adjacent future bucket so accepted clock-skewed timestamps remain pageable.
	return namespaceBucketsForPage(page, now.AddDate(0, 1, 0))
}

func repositoryIndexSelect(namespace, bucket string, page datastore.PageParams) (string, []any, error) {
	tableName := "repositories_by_bucket"
	columns := "bucket, creation_timestamp, uid"
	where := "bucket = ?"
	args := []any{bucket}
	if namespace != "" {
		tableName = "repositories_by_namespace"
		columns = "namespace, bucket, creation_timestamp, uid"
		where = "namespace = ? AND bucket = ?"
		args = []any{namespace, bucket}
	}

	backward := page.Last > 0
	cursor := page.After
	operator := "<"
	order := "DESC"
	if backward {
		cursor = page.Before
		operator = ">"
		order = "ASC"
	}
	if cursor != "" {
		parsed, err := parsePageCursor(cursor)
		if err != nil {
			return "", nil, err
		}
		where += fmt.Sprintf(" AND (creation_timestamp, uid) %s (?, ?)", operator)
		args = append(args, parsed.CreatedAt, mustParseUUID(parsed.ID))
	}
	args = append(args, page.Limit()+1)
	return fmt.Sprintf(
		"SELECT %s FROM %s WHERE %s ORDER BY creation_timestamp %s, uid %s LIMIT ?",
		columns,
		tableName,
		where,
		order,
		order,
	), args, nil
}

func (s *scyllaDatastore) UpdateRepository(ctx context.Context, repository *datastore.Repository, expectedResourceVersion string) error {
	if repository == nil {
		return datastore.ErrInvalidArgument
	}
	existing, err := s.GetRepository(ctx, repository.UID)
	if err != nil {
		return err
	}
	if repository.Namespace != existing.Namespace && (existing.DeletionTimestamp != nil || datastore.HasDeletionIntent(existing.Status)) {
		return datastore.ErrConflict
	}
	return s.withNamespaceCatalogFence(ctx, existing.Namespace, true, func() error {
		return s.updateRepository(ctx, repository, expectedResourceVersion)
	})
}

func (s *scyllaDatastore) updateRepository(ctx context.Context, repository *datastore.Repository, expectedResourceVersion string) error {
	if repository == nil {
		return fmt.Errorf("%w: repository is nil", datastore.ErrInvalidArgument)
	}
	existing, err := s.GetRepository(ctx, repository.UID)
	if err != nil {
		return err
	}
	if existing.ResourceVersion != expectedResourceVersion ||
		(existing.DeletionTimestamp != nil && repository.DeletionTimestamp == nil) {
		return datastore.ErrConflict
	}
	repository.Status, err = datastore.MergeInfrastructureStatus(existing.Status, repository.Status)
	if err != nil {
		return err
	}
	if (repository.DeletionTimestamp != nil || datastore.HasDeletionIntent(repository.Status)) &&
		existing.DeletionTimestamp == nil && !datastore.HasDeletionIntent(existing.Status) {
		blocked, err := s.HasCatalogResources(ctx, existing.UID)
		if err != nil {
			return err
		}
		if blocked {
			return datastore.ErrConflict
		}
	}
	if err := s.updateRepositoryAuthoritative(ctx, repository, existing.CreationTimestamp, expectedResourceVersion); err != nil {
		return err
	}

	if existing.Namespace != repository.Namespace {
		if err := s.syncRepositoryNamespaceProjection(ctx, existing, repository); err != nil {
			return datastore.NewRepairRequiredError(
				datastore.MutationStep{
					Operation:    "update_repository",
					ResourceKind: "Repository",
					ResourceUID:  repository.UID,
					Projection:   "repositories_by_namespace",
					LookupKey:    repository.Namespace,
					Action:       "roll_forward",
				},
				err,
				fmt.Errorf("authoritative repository version %s is already committed", repository.ResourceVersion),
			)
		}
	}
	return nil
}

func (s *scyllaDatastore) updateRepositoryAuthoritative(
	ctx context.Context,
	repository *datastore.Repository,
	creationTimestamp time.Time,
	expectedResourceVersion string,
) error {
	datastore.NormalizeRepositoryContract(repository)
	row := toRepositoryRow(repository)
	row.CreationTimestamp = creationTimestamp

	const statement = "UPDATE repositories_by_uid SET api_version=?, kind=?, namespace=?, name=?, generation=?, resource_version=?, revision=?, " +
		"creation_timestamp=?, creation_actor=?, update_timestamp=?, update_actor=?, labels=?, annotations=?, owner_references=?, finalizers=?, " +
		"deletion_timestamp=?, repository_id=?, source_path=?, git_commit_sha=?, git_ref=?, spec=?, body=?, status=?, default_branch=?, storage_class=?, " +
		"max_pack_size_bytes=?, max_file_size_bytes=? WHERE uid=? IF resource_version=?"
	applied, err := s.session.Query(statement, nil).WithContext(ctx).Bind(
		row.APIVersion, row.Kind, row.Namespace, row.Name, row.Generation, row.ResourceVersion, row.Revision,
		row.CreationTimestamp, row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations, row.OwnerReferences, row.Finalizers,
		row.DeletionTimestamp, row.RepositoryID, row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status,
		row.DefaultBranch, row.StorageClass, row.MaxPackSizeBytes, row.MaxFileSizeBytes, row.UID, expectedResourceVersion,
	).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: update repository: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) syncRepositoryNamespaceProjection(
	ctx context.Context,
	existing, repository *datastore.Repository,
) error {
	if existing.Namespace == repository.Namespace {
		return nil
	}
	uid := mustParseUUID(repository.UID)
	bucket := namespaceBucket(existing.CreationTimestamp)
	if err := s.session.Query(
		"INSERT INTO repositories_by_namespace (namespace, bucket, creation_timestamp, uid) VALUES (?, ?, ?, ?)",
		nil,
	).WithContext(ctx).DefaultTimestamp(false).Bind(repository.Namespace, bucket, existing.CreationTimestamp, uid).ExecRelease(); err != nil {
		return fmt.Errorf("scylla: insert repository namespace projection: %w", err)
	}
	if err := s.session.Query(
		"DELETE FROM repositories_by_namespace WHERE namespace=? AND bucket=? AND creation_timestamp=? AND uid=?",
		nil,
	).WithContext(ctx).DefaultTimestamp(false).Bind(existing.Namespace, bucket, existing.CreationTimestamp, uid).ExecRelease(); err != nil {
		return fmt.Errorf("scylla: delete stale repository namespace projection: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) DeleteRepository(ctx context.Context, uidString string) error {
	repository, err := s.GetRepository(ctx, uidString)
	if err != nil {
		return err
	}
	return s.withNamespaceCatalogFence(ctx, repository.Namespace, true, func() error {
		return s.deleteRepository(ctx, uidString, repository.Namespace)
	})
}

func (s *scyllaDatastore) deleteRepository(ctx context.Context, uidString, namespace string) error {
	repository, err := s.GetRepository(ctx, uidString)
	if err != nil {
		return err
	}
	if repository.Namespace != namespace {
		return datastore.ErrConflict
	}
	hasChildren, err := s.HasCatalogResources(ctx, uidString)
	if err != nil {
		return err
	}
	if hasChildren {
		return datastore.ErrConflict
	}
	uid := mustParseUUID(uidString)
	bucket := namespaceBucket(repository.CreationTimestamp)
	if err := s.deleteRepositoryProjections(ctx, repository.Namespace, bucket, repository.CreationTimestamp, uid); err != nil {
		return err
	}
	err = s.mutations.injector.Inject("delete-retained-repository-authority", failureBefore)
	if err == nil {
		err = s.session.Query("DELETE FROM repositories_by_uid WHERE uid=?", nil).WithContext(ctx).DefaultTimestamp(false).Bind(uid).ExecRelease()
	}
	if err != nil {
		if restoreErr := s.insertRepositoryProjections(ctx, repository.Namespace, bucket, repository.CreationTimestamp, uid); restoreErr != nil {
			return datastore.NewRepairRequiredError(
				datastore.MutationStep{
					Operation:    "delete_repository",
					ResourceKind: "Repository",
					ResourceUID:  uidString,
					Projection:   "repositories_by_uid",
					Action:       "delete_authoritative",
				},
				fmt.Errorf("scylla: delete repository: %w", err),
				restoreErr,
			)
		}
		return fmt.Errorf("scylla: delete repository: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) HasRepositories(ctx context.Context, namespace string) (bool, error) {
	result, err := s.ListRepositoriesByNamespace(ctx, namespace, datastore.PageParams{First: 1})
	if err != nil {
		return false, fmt.Errorf("scylla: has repositories: %w", err)
	}

	return len(result.Items) > 0, nil
}

func (s *scyllaDatastore) CompleteRepositoryDeletion(ctx context.Context, uidString, expectedResourceVersion string) error {
	repository, err := s.GetRepository(ctx, uidString)
	if err != nil {
		return err
	}
	return s.withNamespaceCatalogFence(ctx, repository.Namespace, true, func() error {
		return s.completeRepositoryDeletion(ctx, uidString, expectedResourceVersion)
	})
}

func (s *scyllaDatastore) completeRepositoryDeletion(ctx context.Context, uidString, expectedResourceVersion string) error {
	repository, err := s.GetRepository(ctx, uidString)
	if err != nil {
		return err
	}
	if repository.ResourceVersion != expectedResourceVersion || repository.DeletionTimestamp == nil ||
		!datastore.DeletionFinalizersClear(repository.Finalizers, datastore.RepositoryForegroundDeletionFinalizer) {
		return datastore.ErrConflict
	}
	// The namespace catalog reservation excludes child admissions and other
	// repository lifecycle writers until cleanup and the final CAS complete.
	blocked, err := s.HasCatalogResources(ctx, uidString)
	if err != nil {
		return err
	}
	if blocked {
		return datastore.ErrConflict
	}
	uid := mustParseUUID(uidString)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
	defer cancel()
	return runInfrastructureDeletionCompletion(func() error {
		var cleanupErrors []error
		// Conditional path release must never remove a replacement UID's mapping.
		if _, err := s.session.Query("DELETE FROM namespace_mappings WHERE namespace=? AND name=? IF repository_id=?", nil).
			WithContext(cleanupCtx).Bind(repository.Namespace, repository.Name, uid).ExecCASRelease(); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if err := s.deleteRepositoryReverseMapping(cleanupCtx, repositoryPath{namespace: repository.Namespace, name: repository.Name}, uidString); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if err := s.deleteRepositoryProjections(cleanupCtx, repository.Namespace, namespaceBucket(repository.CreationTimestamp), repository.CreationTimestamp, uid); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if len(cleanupErrors) > 0 {
			return errors.Join(cleanupErrors...)
		}
		if err := s.mutations.injector.Inject("complete-repository-projections", failureAfter); err != nil {
			return err
		}
		if err := s.session.Query("INSERT INTO repository_catalog_projection_state (repository_id,membership_ready,deleted) VALUES (?,?,?)", nil).
			WithContext(cleanupCtx).Bind(uid, true, true).ExecRelease(); err != nil {
			return err
		}
		return nil
	}, func() error {
		if err := s.mutations.injector.Inject("complete-repository-authoritative", failureBefore); err != nil {
			return err
		}
		applied, err := s.session.Query("DELETE FROM repositories_by_uid WHERE uid=? IF resource_version=?", nil).
			WithContext(cleanupCtx).Bind(uid, expectedResourceVersion).ExecCASRelease()
		if err == nil && applied {
			err = s.mutations.injector.Inject("complete-repository-authoritative", failureAfter)
		}
		if err != nil || !applied {
			// Resolve a lost CAS response before restoring projections.
			var found struct {
				UID gocql.UUID `db:"uid"`
			}
			readErr := s.session.Query("SELECT uid FROM repositories_by_uid WHERE uid=?", nil).
				Consistency(gocql.LocalSerial).WithContext(cleanupCtx).Bind(uid).GetRelease(&found)
			if errors.Is(readErr, gocql.ErrNotFound) {
				return nil
			}
			if readErr != nil {
				return datastore.NewRepairRequiredError(datastore.MutationStep{Operation: "complete_repository_deletion", ResourceKind: "Repository", ResourceUID: uidString, Projection: "repositories_by_uid", Action: "confirm_authoritative_delete"}, err, readErr)
			}
			if err == nil {
				err = datastore.ErrConflict
			}
			return err
		}
		return nil
	}, func() error {
		restoreCtx, restoreCancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
		defer restoreCancel()
		path := repositoryPath{namespace: repository.Namespace, name: repository.Name}
		restoreErr := errors.Join(
			s.reserveRepositoryPath(restoreCtx, path, uidString),
			s.reserveRepositoryReverseMapping(restoreCtx, path, uidString),
			s.insertRepositoryProjections(restoreCtx, repository.Namespace, namespaceBucket(repository.CreationTimestamp), repository.CreationTimestamp, uid),
		)
		if restoreErr != nil {
			return datastore.NewRepairRequiredError(
				datastore.MutationStep{Operation: "complete_repository_deletion", ResourceKind: "Repository", ResourceUID: uidString, Projection: "repository_projections", Action: "restore_visibility"},
				fmt.Errorf("repository deletion did not commit"), restoreErr,
			)
		}
		return nil
	})
}

func runInfrastructureDeletionCompletion(cleanup, commit, restoreVisibility func() error) error {
	if err := cleanup(); err != nil {
		return errors.Join(err, restoreVisibility())
	}
	if err := commit(); err != nil {
		if errors.Is(err, datastore.ErrRepairRequired) {
			return err
		}
		return errors.Join(err, restoreVisibility())
	}
	return nil
}

func (s *scyllaDatastore) insertRepositoryProjections(ctx context.Context, namespace, bucket string, createdAt time.Time, uid gocql.UUID) error {
	if err := s.session.Query(
		"INSERT INTO repositories_by_namespace (namespace, bucket, creation_timestamp, uid) VALUES (?, ?, ?, ?)",
		nil,
	).WithContext(ctx).DefaultTimestamp(false).Bind(namespace, bucket, createdAt, uid).ExecRelease(); err != nil {
		return fmt.Errorf("scylla: insert repository namespace projection: %w", err)
	}
	if err := s.session.Query(
		"INSERT INTO repositories_by_bucket (bucket, creation_timestamp, uid) VALUES (?, ?, ?)",
		nil,
	).WithContext(ctx).DefaultTimestamp(false).Bind(bucket, createdAt, uid).ExecRelease(); err != nil {
		_ = s.session.Query(
			"DELETE FROM repositories_by_namespace WHERE namespace=? AND bucket=? AND creation_timestamp=? AND uid=?",
			nil,
		).WithContext(ctx).DefaultTimestamp(false).Bind(namespace, bucket, createdAt, uid).ExecRelease()
		return fmt.Errorf("scylla: insert repository global projection: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) deleteRepositoryProjections(ctx context.Context, namespace, bucket string, createdAt time.Time, uid gocql.UUID) error {
	var cleanupErr error
	if err := s.session.Query(
		"DELETE FROM repositories_by_namespace WHERE namespace=? AND bucket=? AND creation_timestamp=? AND uid=?",
		nil,
	).WithContext(ctx).DefaultTimestamp(false).Bind(namespace, bucket, createdAt, uid).ExecRelease(); err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("delete namespace projection: %w", err))
	}
	if err := s.session.Query(
		"DELETE FROM repositories_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		nil,
	).WithContext(ctx).DefaultTimestamp(false).Bind(bucket, createdAt, uid).ExecRelease(); err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("delete global projection: %w", err))
	}
	if cleanupErr != nil {
		return fmt.Errorf("scylla: delete repository projections: %w", cleanupErr)
	}
	return nil
}

func toRepositoryRow(repository *datastore.Repository) *repositoryRow {
	return &repositoryRow{
		APIVersion:        repository.APIVersion,
		Kind:              repository.Kind,
		Namespace:         repository.Namespace,
		UID:               mustParseUUID(repository.UID),
		Name:              repository.Name,
		Generation:        repository.Generation,
		ResourceVersion:   repository.ResourceVersion,
		Revision:          repository.Revision,
		CreationTimestamp: repository.CreationTimestamp,
		CreationActor:     repository.CreationActor,
		UpdateTimestamp:   repository.UpdateTimestamp,
		UpdateActor:       repository.UpdateActor,
		Labels:            repository.Labels,
		Annotations:       repository.Annotations,
		OwnerReferences:   string(repository.OwnerReferences),
		Finalizers:        append([]string(nil), repository.Finalizers...),
		DeletionTimestamp: repository.DeletionTimestamp,
		RepositoryID:      optionalUUID(repository.RepositoryID),
		SourcePath:        repository.SourcePath,
		GitCommitSHA:      repository.GitCommitSHA,
		GitRef:            repository.GitRef,
		Spec:              string(repository.Spec),
		Body:              repository.Body,
		Status:            string(repository.Status),
		DefaultBranch:     repository.DefaultBranch,
		StorageClass:      repository.StorageClass,
		MaxPackSizeBytes:  repository.MaxPackSizeBytes,
		MaxFileSizeBytes:  repository.MaxFileSizeBytes,
	}
}

func fromRepositoryRow(row *repositoryRow) *datastore.Repository {
	repository := &datastore.Repository{
		APIVersion:        row.APIVersion,
		Kind:              row.Kind,
		Namespace:         row.Namespace,
		UID:               row.UID.String(),
		Name:              row.Name,
		Generation:        row.Generation,
		ResourceVersion:   row.ResourceVersion,
		Revision:          row.Revision,
		CreationTimestamp: row.CreationTimestamp,
		CreationActor:     row.CreationActor,
		UpdateTimestamp:   row.UpdateTimestamp,
		UpdateActor:       row.UpdateActor,
		Labels:            row.Labels,
		Annotations:       row.Annotations,
		OwnerReferences:   jsonOrNil(row.OwnerReferences),
		Finalizers:        append([]string(nil), row.Finalizers...),
		DeletionTimestamp: row.DeletionTimestamp,
		RepositoryID:      uuidString(row.RepositoryID),
		SourcePath:        row.SourcePath,
		GitCommitSHA:      row.GitCommitSHA,
		GitRef:            row.GitRef,
		Spec:              jsonOrNil(row.Spec),
		Body:              row.Body,
		Status:            jsonOrNil(row.Status),
		DefaultBranch:     row.DefaultBranch,
		StorageClass:      row.StorageClass,
		MaxPackSizeBytes:  row.MaxPackSizeBytes,
		MaxFileSizeBytes:  row.MaxFileSizeBytes,
	}
	datastore.NormalizeRepositoryContract(repository)
	return repository
}

func optionalUUID(value string) *gocql.UUID {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parsed := mustParseUUID(value)
	return &parsed
}

func uuidString(value *gocql.UUID) string {
	if value == nil {
		return ""
	}
	return value.String()
}

func reverseRows[T any](rows []T) {
	for left, right := 0, len(rows)-1; left < right; left, right = left+1, right-1 {
		rows[left], rows[right] = rows[right], rows[left]
	}
}
