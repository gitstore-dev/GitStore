// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
)

const (
	productMutationIntentTable     = "product_mutation_intents_by_shard"
	productMutationCursorTable     = "product_mutation_recovery_cursors_by_shard"
	productMutationIntentMaxBytes  = 1 << 20
	productMutationRecoveryMaxPage = 256
	productMutationRecoveryLease   = 2 * time.Minute
	productMutationTurnCursor      = int8(64) // Outside the 0..63 work-shard domain.
)

type productMutationPayload struct {
	Previous          *productRow                           `json:"previous,omitempty"`
	Next              *productRow                           `json:"next,omitempty"`
	CatalogFenceEpoch *int64                                `json:"catalogFenceEpoch,omitempty"`
	ParentRelation    *datastore.ProductVariantRelationHead `json:"parentRelation,omitempty"`
	ParentClock       *productParentClockGrant              `json:"parentClock,omitempty"`
	BirthGrant        *productTranslationTargetGrant        `json:"birthGrant,omitempty"`
	TargetGrant       *productTranslationTargetGrant        `json:"targetGrant,omitempty"`
	BackfillGrant     *productTranslationTargetGrant        `json:"backfillGrant,omitempty"`
	AuthorityGrant    *int64                                `json:"authorityGrant,omitempty"`
	NameClaimBefore   *productClaim                         `json:"nameClaimBefore,omitempty"`
	UIDClaimBefore    *productClaim                         `json:"uidClaimBefore,omitempty"`
}

type productMutationIntent struct {
	QueueShard               int8       `db:"queue_shard"`
	OperationID              string     `db:"operation_id"`
	NamespaceUID             gocql.UUID `db:"namespace_uid"`
	ProductShard             int8       `db:"product_shard"`
	ProductUID               gocql.UUID `db:"product_uid"`
	CreationTimestamp        time.Time  `db:"creation_timestamp"`
	Operation                string     `db:"operation"`
	ExpectedResourceVersion  string     `db:"expected_resource_version"`
	TargetResourceVersion    string     `db:"target_resource_version"`
	NameClaimGeneration      int64      `db:"name_claim_generation"`
	UIDClaimGeneration       int64      `db:"uid_claim_generation"`
	Phase                    string     `db:"phase"`
	Attempt                  int        `db:"attempt"`
	NextAttemptAt            time.Time  `db:"next_attempt_at"`
	LeaseEpoch               int64      `db:"lease_epoch"`
	AuthorityFenceGeneration int64      `db:"authority_fence_generation"`
	PreviousLeaseOwner       *string    `db:"-"`
	LeaseOwner               *string    `db:"lease_owner"`
	LeaseExpiresAt           *time.Time `db:"lease_expires_at"`
	LastErrorClass           string     `db:"last_error_class"`
	Payload                  string     `db:"intent_payload"`
}

type productMutationPreclaimFailure struct {
	cause error
}

func (e *productMutationPreclaimFailure) Error() string { return e.cause.Error() }

func (e *productMutationPreclaimFailure) Unwrap() error { return e.cause }

func productMutationPreclaimFailureAfterPairRead(
	err error, status productMutationIntentMarkerPairStatus, readErr error,
) error {
	var preclaimFailure *productMutationPreclaimFailure
	if !errors.As(err, &preclaimFailure) || preclaimFailure.cause != datastore.ErrConflict ||
		err != preclaimFailure {
		return err
	}
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if status == productMutationIntentMarkerPairAbsent {
		return nil
	}
	return err
}

func (s *scyllaDatastore) suppressRetiredProductMutationPreclaimFailure(
	ctx context.Context, intent productMutationIntent, err error,
) error {
	var preclaimFailure *productMutationPreclaimFailure
	if !errors.As(err, &preclaimFailure) || preclaimFailure.cause != datastore.ErrConflict ||
		err != preclaimFailure {
		return err
	}
	markerKey, keyErr := productNamespaceMutationMarkerKey(intent.NamespaceUID, intent.OperationID)
	if keyErr != nil {
		return errors.Join(err, keyErr)
	}
	status, _, readErr := s.readProductMutationIntentMarkerPairStatus(ctx, intent, markerKey)
	return productMutationPreclaimFailureAfterPairRead(err, status, readErr)
}

func productRetirementClockMutation(intent productMutationIntent, row *productRow) (translationTargetMutation, error) {
	if row == nil || intent.Operation != "delete" || intent.OperationID == "" ||
		row.NamespaceUID != intent.NamespaceUID || row.UID != intent.ProductUID {
		return translationTargetMutation{}, datastore.ErrRepairRequired
	}
	var source translationTargetSourceRecord
	if len(row.TranslationSourceIdentity) == 0 || len(row.TranslationSourceIdentity) > 512 ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil ||
		source.NamespaceUID != intent.NamespaceUID.String() {
		return translationTargetMutation{}, datastore.ErrRepairRequired
	}
	source.MutationID = intent.OperationID
	next, err := json.Marshal(source)
	if err != nil || len(next) > 512 {
		return translationTargetMutation{}, datastore.ErrRepairRequired
	}
	previous := row.TranslationSourceIdentity
	mutation := translationTargetMutation{
		NamespaceUID: intent.NamespaceUID.String(), Namespace: row.Namespace, Kind: "Product",
		Name: row.Name, APIVersion: row.APIVersion, UID: row.UID.String(), CreationTimestamp: row.CreationTimestamp,
		PreviousIdentity: &previous, NextIdentity: string(next), CancellationToken: intent.OperationID, Retiring: true,
	}
	if intent.Payload != "" {
		payload, err := decodeProductIntentPayload(intent)
		if err != nil {
			return translationTargetMutation{}, err
		}
		if payload.ParentRelation != nil {
			mutation.ParentStatusOperation = intent.OperationID
		}
	}
	return mutation, nil
}

func (s *scyllaDatastore) closeProductRetirementClock(ctx context.Context, intent productMutationIntent, row *productRow, ensureLease func() error) error {
	expected, err := productRetirementClockMutation(intent, row)
	if err != nil {
		return err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
	if err != nil || clock.Owner == "" {
		return err
	}
	owner, err := decodeTranslationTargetMutation(row.Namespace, clock.Owner)
	if err != nil {
		return err
	}
	var source translationTargetSourceRecord
	if err := json.Unmarshal([]byte(owner.NextIdentity), &source); err != nil {
		return datastore.ErrRepairRequired
	}
	if source.MutationID != intent.OperationID {
		return nil
	}
	owner.Revoked = false
	if !reflect.DeepEqual(owner, expected) {
		return datastore.ErrProjectionNotReady
	}
	if err := ensureLease(); err != nil {
		return err
	}
	return s.releaseTranslationTargetMutation(ctx, row.Namespace, clock)
}

func bindProductTranslationMutation(row *productRow) error {
	if row == nil || row.NamespaceUID == (gocql.UUID{}) || row.MutationOperationID == "" {
		return datastore.ErrRepairRequired
	}
	var source translationTargetSourceRecord
	if len(row.TranslationSourceIdentity) > 512 ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil ||
		source.NamespaceUID != row.NamespaceUID.String() {
		return datastore.ErrRepairRequired
	}
	source.MutationID = row.MutationOperationID
	raw, err := json.Marshal(source)
	if err != nil || len(raw) > 512 {
		return datastore.ErrRepairRequired
	}
	row.TranslationSourceIdentity = string(raw)
	return nil
}

func (s *scyllaDatastore) beginProductMutationIntent(
	ctx context.Context,
	operation string,
	previous, next *productRow,
	catalogEpoch ...*int64,
) (productMutationIntent, error) {
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return productMutationIntent{}, err
	}
	if len(catalogEpoch) > 1 {
		return productMutationIntent{}, datastore.ErrInvalidArgument
	}
	valid := false
	switch operation {
	case "create":
		valid = previous == nil && next != nil &&
			next.UID != (gocql.UUID{}) && next.Namespace != "" && next.NamespaceUID != (gocql.UUID{}) &&
			!next.CreationTimestamp.IsZero() && next.ResourceVersion != ""
	case "update", "update-status":
		valid = previous != nil && next != nil &&
			previous.UID != (gocql.UUID{}) && next.UID == previous.UID &&
			previous.Namespace == next.Namespace && previous.NamespaceUID != (gocql.UUID{}) &&
			next.NamespaceUID == previous.NamespaceUID &&
			previous.CreationTimestamp.Equal(next.CreationTimestamp) &&
			previous.ResourceVersion != "" && next.ResourceVersion != "" &&
			previous.ResourceVersion != next.ResourceVersion
	case "translation-backfill":
		valid = previous != nil && next != nil &&
			previous.UID != (gocql.UUID{}) && next.UID == previous.UID &&
			previous.Namespace != "" && previous.Namespace == next.Namespace &&
			previous.NamespaceUID != (gocql.UUID{}) && next.NamespaceUID == previous.NamespaceUID &&
			previous.CreationTimestamp.Equal(next.CreationTimestamp) &&
			previous.ResourceVersion != "" && previous.ResourceVersion == next.ResourceVersion
	case "delete":
		valid = previous != nil && next == nil &&
			previous.UID != (gocql.UUID{}) && previous.Namespace != "" &&
			previous.NamespaceUID != (gocql.UUID{}) && !previous.CreationTimestamp.IsZero() &&
			previous.ResourceVersion != ""
	}
	if !valid {
		return productMutationIntent{}, datastore.ErrInvalidArgument
	}
	id, err := gocql.RandomUUID()
	if err != nil {
		return productMutationIntent{}, err
	}
	if next != nil {
		next.MutationOperationID = id.String()
	}
	row := next
	if row == nil {
		row = previous
	}
	generation, err := s.requireActiveProductNamespaceShard(ctx, row.NamespaceUID, productNamespaceShard(row.UID.String()))
	if err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("read Product Namespace shard fence", err)
	}
	if generation == math.MaxInt64 {
		return productMutationIntent{}, datastore.ErrProjectionNotReady
	}
	payload := productMutationPayload{
		Previous: previous, Next: next, ParentRelation: productParentRelationPreimage(ctx), AuthorityGrant: &generation,
	}
	if payload.ParentRelation != nil && operation != "update" && operation != "update-status" && operation != "delete" {
		return productMutationIntent{}, datastore.ErrInvalidArgument
	}
	if operation == "translation-backfill" {
		target := datastore.TranslationTargetKey{
			NamespaceUID: previous.NamespaceUID.String(), APIVersion: previous.APIVersion,
			Kind: "Product", Name: previous.Name,
		}
		before, err := s.GetTranslationTargetFence(ctx, target)
		if errors.Is(err, datastore.ErrNotFound) {
			before, err = nil, nil
		}
		if err != nil {
			return productMutationIntent{}, err
		}
		planned, grant, err := planProductTranslationBackfill(ctx, previous, id.String(), before)
		if err != nil {
			return productMutationIntent{}, err
		}
		*next = *planned
		payload.BackfillGrant = grant
	}
	if operation == "update" && (payload.ParentRelation == nil ||
		validateProductParentLifecycle(fromProductRow(previous), fromProductRow(next)) != nil) {
		if err := bindProductTranslationMutation(next); err != nil {
			return productMutationIntent{}, err
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(previous.TranslationSourceIdentity), &source) != nil {
			return productMutationIntent{}, datastore.ErrRepairRequired
		}
		if source.WriteToken != "" && !source.Invalidated {
			payload.TargetGrant, err = s.prepareProductTranslationTargetGrant(ctx, previous, next)
			if err != nil {
				return productMutationIntent{}, err
			}
		}
	}
	if len(catalogEpoch) == 1 {
		payload.CatalogFenceEpoch = catalogEpoch[0]
	}
	nameClaim, uidClaim, err := s.readProductClaims(ctx, row)
	if err != nil {
		return productMutationIntent{}, err
	}
	nameGeneration, err := nextProductClaimGeneration(nameClaim, row, operation == "create", true)
	if err != nil {
		return productMutationIntent{}, fmt.Errorf("validate Product name claim: %w", err)
	}
	uidGeneration, err := nextProductClaimGeneration(uidClaim, row, operation == "create", false)
	if err != nil {
		return productMutationIntent{}, fmt.Errorf("validate Product UID claim: %w", err)
	}
	if operation != "update-status" {
		clock, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
		if err != nil {
			return productMutationIntent{}, err
		}
		payload.ParentClock, err = planProductMutationParentClock(clock)
		if err != nil {
			return productMutationIntent{}, err
		}
	}
	if operation == "create" {
		if err := bindProductTranslationMutation(next); err != nil {
			return productMutationIntent{}, err
		}
		payload.BirthGrant, err = s.prepareProductTranslationBirthGrant(ctx, next)
		if err != nil {
			return productMutationIntent{}, err
		}
	}
	payload.NameClaimBefore, payload.UIDClaimBefore = &nameClaim, &uidClaim
	rawPayload, err := json.Marshal(payload)
	if err != nil || len(rawPayload) > productMutationIntentMaxBytes {
		return productMutationIntent{}, fmt.Errorf("%w: Product mutation payload exceeds its bounded recovery size", datastore.ErrInvalidArgument)
	}
	expectedVersion, targetVersion := "", ""
	if previous != nil {
		expectedVersion = previous.ResourceVersion
	}
	if next != nil {
		targetVersion = next.ResourceVersion
	}
	intent := productMutationIntent{
		QueueShard: productNamespaceShard(row.UID.String()), OperationID: id.String(),
		NamespaceUID: row.NamespaceUID, ProductShard: productNamespaceShard(row.UID.String()),
		ProductUID: row.UID, CreationTimestamp: row.CreationTimestamp,
		Operation: operation, ExpectedResourceVersion: expectedVersion,
		TargetResourceVersion: targetVersion, Phase: "PREPARED",
		NameClaimGeneration: nameGeneration, UIDClaimGeneration: uidGeneration,
		NextAttemptAt: time.Now().UTC(), Payload: string(rawPayload),
	}
	applied, err := s.insertProductMutationIntentCovered(ctx, intent)
	if err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("persist Product mutation intent", err)
	}
	if !applied {
		return productMutationIntent{}, productRecoveryUnavailable("persist Product mutation intent", datastore.ErrConflict)
	}
	if err := s.acquireProductIntentClaims(ctx, intent, row, nameClaim, uidClaim); err != nil {
		if !errors.Is(err, datastore.ErrConflict) && !errors.Is(err, datastore.ErrAlreadyExists) {
			// A timed-out CAS may still arrive; recovery must fence both
			// frozen claim grants before the durable intent can be removed.
			return productMutationIntent{}, productRecoveryUnavailable("acquire Product intent claims", err)
		}
		// No Product/projection writes have started. Preserve the queue entry
		// unless each partial claim has been safely returned or superseded.
		return productMutationIntent{}, finishRejectedProductIntent(err,
			func() error {
				if operation == "create" {
					return cleanupRejectedProductCreateClaims(ctx, scyllaProductRegistryRecoveryStore{store: s}, intent, next,
						func() error { return s.cleanupPartialProductIntentClaims(ctx, intent, row) })
				}
				return s.cleanupPartialProductIntentClaims(ctx, intent, row)
			},
			func() (bool, error) {
				return s.deleteProductMutationIntentWithNamespaceMarker(ctx, intent,
					"IF phase='PREPARED' AND lease_epoch=0 AND lease_owner=null")
			})
	}
	if err := prepareProductNameFence(ctx, scyllaProductNameFenceStore{s}, intent, row); err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("prepare Product name fence", err)
	}
	if err := prepareProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, intent, row); err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("prepare Product UID fence", err)
	}
	if err := prepareProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row); err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("prepare Product canonical fence", err)
	}
	if err := s.prepareProductListingFence(ctx, intent, row); err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("prepare Product listing fence", err)
	}
	if err := s.prepareProductDependentFences(ctx, intent, productMutationPayload{Previous: previous, Next: next}); err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("prepare Product dependent fences", err)
	}
	if err := s.prepareProductTranslationRetirementFences(productIntentContext(ctx, intent), intent); err != nil {
		return productMutationIntent{}, productRecoveryUnavailable("prepare Product translation retirement fences", err)
	}
	return intent, nil
}

func planProductMutationParentClock(clock translationTargetMutationClock) (*productParentClockGrant, error) {
	if clock.Owner != "" {
		return nil, productRecoveryUnavailable("Product Namespace mutation clock is busy", datastore.ErrConflict)
	}
	grant := &productParentClockGrant{Epoch: clock.Epoch}
	if validateProductParentClockGrant(grant) != nil {
		return nil, datastore.ErrRepairRequired
	}
	return grant, nil
}

func finishRejectedProductIntent(cause error, cleanup func() error, remove func() (bool, error)) error {
	if err := cleanup(); err != nil {
		return productRecoveryUnavailable("clean up rejected Product intent", errors.Join(cause, err))
	}
	deleted, err := remove()
	if err != nil {
		return productRecoveryUnavailable("remove rejected Product intent", errors.Join(cause, err))
	}
	if !deleted {
		return productRecoveryUnavailable("remove rejected Product intent", errors.Join(cause, datastore.ErrConflict))
	}
	return fmt.Errorf("acquire Product intent claims: %w", cause)
}

func (s *scyllaDatastore) markProductMutationPending(ctx context.Context, previous *productRow, operationID string) error {
	_, err := s.requireActiveProductNamespaceShard(ctx, previous.NamespaceUID, productNamespaceShard(previous.UID.String()))
	if err != nil {
		return err
	}
	previous.MutationOperationID = operationID
	applied, err := s.executeProductMutationCAS(ctx, previous,
		"UPDATE products_by_namespace_uid_shard SET mutation_operation_id=? "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND mutation_operation_id=''",
		[]any{
			operationID, previous.NamespaceUID, productNamespaceShard(previous.UID.String()),
			previous.CreationTimestamp, previous.UID, previous.ResourceVersion,
		})
	if err != nil {
		return productRecoveryUnavailable("mark Product mutation pending", err)
	}
	if applied {
		return nil
	}
	current, marker, err := s.readProductAuthorityMutationState(ctx, previous)
	if err != nil {
		return err
	}
	if current == previous.ResourceVersion && marker == operationID {
		return nil
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) readProductAuthorityMutationState(ctx context.Context, row *productRow) (string, string, error) {
	var resourceVersion, operationID *string
	err := s.session.Session.Query(
		"SELECT resource_version,mutation_operation_id FROM products_by_namespace_uid_shard "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		row.NamespaceUID, productNamespaceShard(row.UID.String()), row.CreationTimestamp, row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&resourceVersion, &operationID)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && resourceVersion == nil) {
		return "", "", datastore.ErrProjectionNotReady
	}
	if err != nil {
		return "", "", err
	}
	marker := ""
	if operationID != nil {
		marker = *operationID
	}
	return *resourceVersion, marker, nil
}

type productMutationPublicationStore interface {
	requireActiveProductNamespaceShard(context.Context, gocql.UUID, int8) (int64, error)
	transitionProductIntentClaims(context.Context, productMutationIntent, *productRow, string) error
	executeProductMutationCAS(context.Context, *productRow, string, []any) (bool, error)
	readProductAuthorityMutationState(context.Context, *productRow) (string, string, error)
}

func requirePublishedProductAuthority(row *productRow) error {
	if row == nil || row.MutationOperationID != "" {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) clearProductMutationPending(ctx context.Context, row *productRow, operationID string) error {
	return clearProductMutationPending(ctx, s, row, operationID)
}

func clearProductMutationPending(ctx context.Context, store productMutationPublicationStore, row *productRow, operationID string) error {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok || row == nil || operationID == "" || intent.OperationID != operationID ||
		intent.NamespaceUID != row.NamespaceUID || intent.ProductUID != row.UID ||
		!scyllaTimestampEqual(intent.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrProjectionNotReady
	}
	_, err := store.requireActiveProductNamespaceShard(ctx, row.NamespaceUID, productNamespaceShard(row.UID.String()))
	if err != nil {
		return err
	}
	// Authority readers may expose this row as soon as its marker is cleared.
	if err := store.transitionProductIntentClaims(ctx, intent, row, "LIVE"); err != nil {
		return productRecoveryUnavailable("publish Product claims", err)
	}
	row.MutationOperationID = operationID
	applied, err := store.executeProductMutationCAS(ctx, row,
		"UPDATE products_by_namespace_uid_shard SET mutation_operation_id='' "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND mutation_operation_id=?",
		[]any{
			row.NamespaceUID, productNamespaceShard(row.UID.String()), row.CreationTimestamp, row.UID,
			row.ResourceVersion, operationID,
		})
	if err != nil {
		return productRecoveryUnavailable("clear Product mutation marker", err)
	}
	if applied {
		return nil
	}
	version, marker, err := store.readProductAuthorityMutationState(ctx, row)
	if err != nil {
		return err
	}
	if version == row.ResourceVersion && marker == "" {
		return nil
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) finishProductMutationIntent(ctx context.Context, intent productMutationIntent) error {
	if err := s.mutations.injector.Inject("finish-product-intent", failureBefore); err != nil {
		return err
	}
	if intent.LeaseEpoch < 0 ||
		(intent.LeaseOwner == nil && intent.LeaseEpoch != 0) ||
		(intent.LeaseOwner != nil && (*intent.LeaseOwner == "" || intent.LeaseEpoch < 1)) {
		return datastore.ErrConflict
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return err
	}
	row := payload.Next
	if row == nil {
		row = payload.Previous
	}
	if row == nil {
		return datastore.ErrRepairRequired
	}
	state := "LIVE"
	name, uid, err := s.readProductClaims(ctx, row)
	if err != nil {
		return err
	}
	if name.State == "RELEASED" && uid.State == "RELEASED" {
		state = "RELEASED"
	}
	if intent.Operation == "delete" {
		current, readErr := s.readProductCanonicalRow(ctx, row.Namespace, row.NamespaceUID, row.CreationTimestamp, row.UID)
		if errors.Is(readErr, datastore.ErrNotFound) {
			state = "RELEASED"
		} else if readErr != nil {
			return readErr
		} else if current.ResourceVersion != intent.ExpectedResourceVersion ||
			(current.TranslationRetired != nil && *current.TranslationRetired) {
			return datastore.ErrConflict
		} else {
			state = "LIVE"
		}
	}
	if err := s.transitionProductIntentClaims(ctx, intent, row, state); err != nil {
		return err
	}
	if intent.Operation == "delete" && state == "RELEASED" {
		if err := settleProductRegistryDelete(ctx, scyllaProductRegistryRecoveryStore{store: s}, intent, row); err != nil {
			return err
		}
	}
	if err := s.mutations.injector.Inject("publish-product-intent-claims", failureAfter); err != nil {
		return err
	}
	condition := "IF phase=? AND lease_epoch=?"
	args := []any{intent.QueueShard, intent.OperationID, intent.Phase, intent.LeaseEpoch}
	if intent.LeaseOwner != nil {
		condition += " AND lease_owner=?"
		args = append(args, *intent.LeaseOwner)
	}
	applied, err := s.session.Query(
		"UPDATE "+productMutationIntentTable+" SET phase='COMPLETE' WHERE queue_shard=? AND operation_id=? "+
			condition,
		nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(args...).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		var phase *string
		err := s.session.Session.Query(
			"SELECT phase FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?",
			intent.QueueShard, intent.OperationID,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) || (err == nil && phase == nil) {
			return nil
		}
		if err != nil {
			return err
		}
		if *phase != "COMPLETE" {
			return datastore.ErrConflict
		}
	}
	if err := s.mutations.injector.Inject("complete-product-intent", failureAfter); err != nil {
		return err
	}
	return s.deleteCompletedProductMutationIntent(ctx, intent)
}

func (s *scyllaDatastore) deleteCompletedProductMutationIntent(ctx context.Context, intent productMutationIntent) error {
	deleteCondition := "IF phase='COMPLETE' AND lease_epoch=?"
	deleteArgs := []any{intent.QueueShard, intent.OperationID, intent.LeaseEpoch}
	if intent.LeaseOwner != nil {
		deleteCondition += " AND lease_owner=?"
		deleteArgs = append(deleteArgs, *intent.LeaseOwner)
	}
	deleted, err := s.deleteProductMutationIntentWithNamespaceMarker(ctx, intent, deleteCondition, deleteArgs[2:]...)
	if err != nil {
		return err
	}
	if deleted {
		return nil
	}
	var phase *string
	err = s.session.Session.Query(
		"SELECT phase FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?",
		intent.QueueShard, intent.OperationID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&phase)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && phase == nil) {
		markerKey, keyErr := productNamespaceMutationMarkerKey(intent.NamespaceUID, intent.OperationID)
		if keyErr != nil {
			return keyErr
		}
		var marker string
		markerErr := s.session.Session.Query(
			"SELECT operation_id FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?",
			intent.QueueShard, markerKey,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&marker)
		if errors.Is(markerErr, gocql.ErrNotFound) {
			return nil
		}
		if markerErr != nil {
			return markerErr
		}
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) readProductMutationIntentPage(ctx context.Context, queueShard int8, after string, limit int, exact ...bool) ([]productMutationIntent, error) {
	var rows []productMutationIntent
	statement := "SELECT queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation," +
		"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,phase,attempt," +
		"next_attempt_at,lease_epoch,lease_owner,lease_expires_at,authority_fence_generation,last_error_class,intent_payload FROM " + productMutationIntentTable +
		" WHERE queue_shard=?"
	args := []any{queueShard, after}
	if len(exact) > 0 && exact[0] {
		statement += " AND operation_id=?"
	} else {
		statement += " AND operation_id > ? AND operation_id < '~' LIMIT ?"
		args = append(args, limit)
	}
	query := s.session.Query(statement, nil).WithContext(ctx)
	if len(exact) > 0 && exact[0] {
		query = query.Consistency(gocql.Serial)
	}
	if err := query.Bind(args...).SelectRelease(&rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *scyllaDatastore) readProductMutationCursor(ctx context.Context, shard int8) (string, int64, error) {
	var cursor *string
	var revision *int64
	err := s.session.Session.Query(
		"SELECT cursor_operation_id,revision FROM "+productMutationCursorTable+" WHERE queue_shard=?",
		shard,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&cursor, &revision)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && cursor == nil && revision == nil) {
		_, insertErr := s.session.Query(
			"INSERT INTO "+productMutationCursorTable+" (queue_shard,cursor_operation_id,revision) VALUES (?,'',0) IF NOT EXISTS",
			nil,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(shard).ExecCASRelease()
		if insertErr != nil {
			return "", 0, insertErr
		}
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	if cursor == nil || revision == nil || *revision < 0 {
		return "", 0, datastore.ErrRepairRequired
	}
	return *cursor, *revision, nil
}

func (s *scyllaDatastore) advanceProductMutationCursor(ctx context.Context, shard int8, from string, revision int64, to string) (bool, error) {
	if revision == math.MaxInt64 {
		return false, datastore.ErrRepairRequired
	}
	return s.session.Query(
		"UPDATE "+productMutationCursorTable+" SET cursor_operation_id=?,revision=? WHERE queue_shard=? "+
			"IF cursor_operation_id=? AND revision=?",
		nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(to, revision+1, shard, from, revision).ExecCASRelease()
}

func (s *scyllaDatastore) reserveProductMutationStartingShard(ctx context.Context) (int, error) {
	for range 8 {
		cursor, revision, err := s.readProductMutationCursor(ctx, productMutationTurnCursor)
		if err != nil {
			return 0, err
		}
		start := 0
		if cursor != "" {
			start, err = strconv.Atoi(cursor)
			if err != nil || start < 0 || start >= productNamespaceShardCount || strconv.Itoa(start) != cursor {
				return 0, datastore.ErrRepairRequired
			}
		}
		next := (start + 1) % productNamespaceShardCount
		applied, err := s.advanceProductMutationCursor(ctx, productMutationTurnCursor, cursor, revision, strconv.Itoa(next))
		if err != nil {
			return 0, err
		}
		if applied {
			return start, nil
		}
	}
	return 0, datastore.ErrConflict
}

func (s *scyllaDatastore) RecoverProductMutationIntents(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > productMutationRecoveryMaxPage {
		return 0, datastore.ErrInvalidArgument
	}
	start, err := s.reserveProductMutationStartingShard(ctx)
	if err != nil {
		return 0, fmt.Errorf("scylla: reserve Product mutation recovery turn: %w", err)
	}
	processed := 0
	var failures []error
	for offset := 0; offset < productNamespaceShardCount && processed < limit; offset++ {
		shard := int8((start + offset) % productNamespaceShardCount)
		cursor, revision, err := s.readProductMutationCursor(ctx, shard)
		if err != nil {
			return processed, fmt.Errorf("scylla: read Product mutation recovery cursor: %w", err)
		}
		pageSize := min(4, limit-processed)
		rows, err := s.readProductMutationIntentPage(ctx, shard, cursor, pageSize)
		if err != nil {
			return processed, fmt.Errorf("scylla: discover Product mutation intents: %w", err)
		}
		if len(rows) == 0 {
			if cursor != "" {
				if _, err := s.advanceProductMutationCursor(ctx, shard, cursor, revision, ""); err != nil {
					return processed, err
				}
			}
			continue
		}
		nextCursor := rows[len(rows)-1].OperationID
		advanced, err := s.advanceProductMutationCursor(ctx, shard, cursor, revision, nextCursor)
		if err != nil {
			return processed, err
		}
		if !advanced {
			continue
		}
		for _, intent := range rows {
			if processed >= limit {
				break
			}
			processed++
			namespaceUID, operationID, blocker, err := parseProductNamespaceCoverageBlockerKey(intent.OperationID)
			if err != nil {
				failures = append(failures, sanitizeProductMutationRecoveryError(intent, err))
				continue
			}
			if blocker {
				if err := s.recoverProductNamespaceCoverageBlocker(ctx, intent, namespaceUID, operationID); err != nil {
					failures = append(failures, sanitizeProductMutationRecoveryError(intent, err))
				}
				continue
			}
			// Existing queue entries remain recoverable with admission closed.
			// Publish their Namespace marker before this worker can resume any
			// sink; new entries publish it atomically with the intent.
			shouldRecover, err := s.ensureProductNamespaceMutationMarker(ctx, intent)
			if err != nil {
				failures = append(failures, sanitizeProductMutationRecoveryError(intent, err))
				continue
			}
			if !shouldRecover {
				continue
			}
			if intent.Phase == "COMPLETE" {
				// Terminal intents need only conditional queue retirement.
				if _, _, err := s.claimProductMutationIntent(ctx, intent, time.Time{}); err != nil {
					err = s.suppressRetiredProductMutationPreclaimFailure(ctx, intent, err)
					if err != nil {
						failures = append(failures, sanitizeProductMutationRecoveryError(intent, err))
					}
				}
				continue
			}
			if intent.NextAttemptAt.After(time.Now().UTC()) {
				continue
			}
			claimed, ok, err := s.claimProductMutationIntent(ctx, intent, time.Now().UTC())
			if err != nil {
				err = s.suppressRetiredProductMutationPreclaimFailure(ctx, intent, err)
				if err != nil {
					failures = append(failures, sanitizeProductMutationRecoveryError(intent, err))
				}
				continue
			}
			if !ok {
				continue
			}
			if err := s.recoverProductMutationIntent(ctx, &claimed); err != nil {
				if recordErr := s.recordProductMutationFailure(ctx, claimed, err); recordErr != nil {
					err = errors.Join(err, recordErr)
				}
				failures = append(failures, sanitizeProductMutationRecoveryError(intent, err))
			}
		}
	}
	return processed, errors.Join(failures...)
}

// The UID release is published only after delete projections and the name
// release complete; shard generation and ownership fence the original writer.
func (s *scyllaDatastore) finishCompletedProductDeleteIntent(
	ctx context.Context, intent productMutationIntent, payload productMutationPayload, grant productRecoveryAuthorityGrant,
) (bool, error) {
	if intent.Phase != "PREPARED" || intent.LeaseEpoch != 0 || intent.LeaseOwner != nil ||
		intent.LeaseExpiresAt != nil || payload.Previous == nil || payload.AuthorityGrant == nil {
		return false, nil
	}
	row := payload.Previous
	if err := validateRejectedProductMutation(ctx, intent, payload, row); err != nil {
		return false, err
	}
	if grant.generation < *payload.AuthorityGrant+1 ||
		grant.operation == intent.OperationID ||
		(grant.state == "RETIRED" && grant.generation == *payload.AuthorityGrant+1) {
		return false, nil
	}
	name, uid, err := s.readProductClaims(ctx, row)
	if err != nil {
		return false, err
	}
	nameReleased := name.Found && name.State == "RELEASED" &&
		name.Generation == intent.NameClaimGeneration && name.OperationID == intent.OperationID &&
		name.NamespaceUID == intent.NamespaceUID && name.OwnerUID == intent.ProductUID &&
		scyllaTimestampEqual(name.CreationTimestamp, row.CreationTimestamp) &&
		name.LeaseEpoch == nil && name.LeaseOwner == nil
	nameReplaced := name.Generation > intent.NameClaimGeneration && name.OperationID != intent.OperationID &&
		name.NamespaceUID == intent.NamespaceUID && validCompetingProductClaim(name, true)
	if (!nameReleased && !nameReplaced) || !uid.Found || uid.State != "RELEASED" ||
		uid.Generation != intent.UIDClaimGeneration || uid.OperationID != intent.OperationID ||
		uid.NamespaceUID != intent.NamespaceUID || uid.Name != row.Name ||
		!scyllaTimestampEqual(uid.CreationTimestamp, row.CreationTimestamp) ||
		uid.LeaseEpoch != nil || uid.LeaseOwner != nil {
		return false, nil
	}
	sentinel, err := readProductProjectionRetirement(ctx, s.session.Session, row.Namespace, row.CreationTimestamp, row.UID)
	if err != nil || !sentinel {
		return false, err
	}
	var namespaceUID gocql.UUID
	var nameValue, apiVersion, version, operation, retirementOwner string
	var nameGeneration, uidGeneration, retirementEpoch int64
	err = s.session.Session.Query(
		"SELECT namespace_uid,name,api_version,resource_version,product_retirement_operation,"+
			"product_retirement_name_generation,product_retirement_uid_generation,product_retirement_epoch,product_retirement_owner FROM products_by_key "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=?",
		row.Namespace, row.CreationTimestamp, row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&namespaceUID, &nameValue, &apiVersion, &version,
		&operation, &nameGeneration, &uidGeneration, &retirementEpoch, &retirementOwner)
	if err != nil {
		return false, err
	}
	if namespaceUID != intent.NamespaceUID || nameValue != row.Name || apiVersion != row.APIVersion ||
		version != intent.ExpectedResourceVersion || operation != intent.OperationID ||
		nameGeneration != intent.NameClaimGeneration || uidGeneration != intent.UIDClaimGeneration ||
		retirementEpoch != 0 || retirementOwner != "" {
		return false, nil
	}
	err = s.session.Session.Query(
		"SELECT product_retirement_epoch,product_retirement_owner FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?",
		row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&retirementEpoch, &retirementOwner)
	if err != nil {
		return false, err
	}
	if retirementEpoch != 0 || retirementOwner != "" {
		return false, nil
	}
	_, err = s.readProductCanonicalRow(ctx, row.Namespace, intent.NamespaceUID, row.CreationTimestamp, row.UID)
	if !errors.Is(err, datastore.ErrNotFound) {
		return false, err
	}
	state, generation, operation, err := s.readProductNamespaceShardFence(ctx, intent.NamespaceUID, intent.ProductShard)
	if err != nil {
		return false, err
	}
	if state != grant.state || generation != grant.generation || operation != grant.operation {
		return false, nil
	}
	canonical, err := (scyllaProductCanonicalFenceStore{s}).read(ctx, row)
	if err != nil {
		return false, err
	}
	if canonical.Fence == nil || canonical.Fence.State != productListingRetired ||
		canonical.Fence.NamespaceUID != intent.NamespaceUID.String() ||
		canonical.Fence.Generation != intent.UIDClaimGeneration ||
		canonical.Fence.Operation != intent.OperationID || canonical.Fence.Epoch != 0 ||
		canonical.Fence.LeaseOwner != "" {
		return false, nil
	}
	if err := settleProductRegistryDelete(ctx, scyllaProductRegistryRecoveryStore{store: s}, intent, row); err != nil {
		return false, err
	}
	if err := s.mutations.injector.Inject("finish-retired-product-delete", failureBefore); err != nil {
		return false, err
	}
	applied, err := s.deleteProductMutationIntentWithNamespaceMarker(ctx, intent,
		"IF phase='PREPARED' AND lease_epoch=0 AND lease_owner=null AND lease_expires_at=null")
	return applied, err
}

func (s *scyllaDatastore) claimProductMutationIntent(
	ctx context.Context,
	intent productMutationIntent,
	now time.Time,
) (claimed productMutationIntent, ok bool, err error) {
	preclaim := true
	defer func() {
		// Only the bare stale-state conflict is eligible. Joined failures may
		// contain corruption, storage or cancellation and must remain visible.
		if preclaim && err == datastore.ErrConflict {
			err = &productMutationPreclaimFailure{cause: err}
		}
	}()
	if err := s.mutations.injector.Inject("claim-product-mutation-precheck", failureBefore); err != nil {
		return productMutationIntent{}, false, err
	}
	if intent.Attempt < 0 {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	if intent.LeaseEpoch < 0 {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	if intent.LeaseEpoch == math.MaxInt64 {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	// A nonempty owner with no expiry is an explicitly relinquished lease;
	// retaining the owner identifies the predecessor for sink takeover.
	if intent.LeaseExpiresAt != nil && intent.LeaseOwner == nil {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	if intent.LeaseEpoch == 0 && intent.LeaseOwner != nil {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	if intent.LeaseOwner != nil && *intent.LeaseOwner == "" {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	if intent.Phase == "COMPLETE" {
		// Both claims were published before COMPLETE. Only queue retirement
		// remains; do not reacquire authority or claims for a terminal intent.
		return productMutationIntent{}, false, s.deleteCompletedProductMutationIntent(ctx, intent)
	}
	if intent.LeaseExpiresAt != nil && intent.LeaseExpiresAt.After(now) {
		return productMutationIntent{}, false, nil
	}
	owner, err := gocql.RandomUUID()
	if err != nil {
		return productMutationIntent{}, false, err
	}
	expiresAt := now.UTC().Truncate(time.Millisecond).Add(productMutationRecoveryLease)
	nextEpoch := intent.LeaseEpoch + 1
	candidate := intent
	ownerString := owner.String()
	candidate.LeaseEpoch, candidate.LeaseOwner, candidate.LeaseExpiresAt = nextEpoch, &ownerString, &expiresAt
	candidate.PreviousLeaseOwner = intent.LeaseOwner
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return productMutationIntent{}, false, err
	}
	authorityGrant, err := s.readProductRecoveryAuthorityGrant(ctx, candidate)
	if err != nil && !errors.Is(err, datastore.ErrConflict) {
		return productMutationIntent{}, false, err
	}
	if authorityGrant.generation == math.MaxInt64 {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	if (authorityGrant.state == "ACTIVE" || authorityGrant.state == "RETIRED") && intent.Operation == "delete" {
		event, eventErr := productRegistryMutationChange(intent.OperationID, "delete", nil, nil)
		if eventErr != nil {
			return productMutationIntent{}, false, eventErr
		}
		entry, eventErr := productRegistryReadOptional(ctx, scyllaProductRegistryRecoveryStore{store: s}, event.Entry.Key)
		if eventErr != nil {
			return productMutationIntent{}, false, eventErr
		}
		if entry.Version != 0 {
			decision, decisionErr := resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{store: s}, intent, payload)
			if decisionErr != nil {
				return productMutationIntent{}, false, decisionErr
			}
			if decision.Committed {
				finished, finishErr := s.finishCompletedProductDeleteIntent(ctx, intent, payload, authorityGrant)
				if finishErr != nil || finished {
					return productMutationIntent{}, false, finishErr
				}
			}
		}
	}
	rejectedOnly := errors.Is(err, datastore.ErrConflict) ||
		(authorityGrant.operation != "" && authorityGrant.operation != intent.OperationID)
	row := payload.Next
	if row == nil {
		row = payload.Previous
	}
	if row == nil {
		return productMutationIntent{}, false, datastore.ErrRepairRequired
	}
	if rejectedOnly && intent.Phase != "REJECTED" {
		if intent.Phase != "PREPARED" {
			return productMutationIntent{}, false, nil
		}
		lost, err := s.productIntentDefinitelyLost(ctx, intent, payload, row)
		if err != nil || !lost {
			return productMutationIntent{}, false, err
		}
		if err := s.verifyRejectedProductAuthority(ctx, intent, row); err != nil {
			return productMutationIntent{}, false, err
		}
	}
	if !rejectedOnly {
		nextEpoch, err = s.nextProductRecoveryEpoch(ctx, intent, payload)
		if err != nil {
			return productMutationIntent{}, false, err
		}
		nextEpoch, err = s.nextProductTranslationRetirementEpoch(ctx, intent, nextEpoch)
		if err != nil {
			return productMutationIntent{}, false, err
		}
	} else {
		listing, _, err := (scyllaProductListingFenceStore{s}).read(ctx, row)
		if err != nil {
			return productMutationIntent{}, false, err
		}
		if listing != nil && listing.Generation == intent.UIDClaimGeneration && listing.Operation == intent.OperationID && listing.Epoch >= nextEpoch {
			if listing.Epoch == math.MaxInt64 {
				return productMutationIntent{}, false, datastore.ErrRepairRequired
			}
			nextEpoch = listing.Epoch + 1
		}
		nameFence, err := (scyllaProductNameFenceStore{s}).read(ctx, row)
		if err != nil {
			return productMutationIntent{}, false, err
		}
		if nameFence.Fence != nil && nameFence.Fence.NamespaceUID == intent.NamespaceUID.String() &&
			nameFence.Fence.Generation == intent.NameClaimGeneration && nameFence.Fence.Operation == intent.OperationID &&
			nameFence.Fence.Epoch >= nextEpoch {
			if nameFence.Fence.Epoch == math.MaxInt64 {
				return productMutationIntent{}, false, datastore.ErrRepairRequired
			}
			nextEpoch = nameFence.Fence.Epoch + 1
		}
		uidFence, err := (scyllaProductUIDFenceStore{s}).read(ctx, row)
		if err != nil {
			return productMutationIntent{}, false, err
		}
		if uidFence.Fence != nil && uidFence.Fence.NamespaceUID == intent.NamespaceUID.String() &&
			uidFence.Fence.Generation == intent.UIDClaimGeneration && uidFence.Fence.Operation == intent.OperationID &&
			uidFence.Fence.Epoch >= nextEpoch {
			if uidFence.Fence.Epoch == math.MaxInt64 {
				return productMutationIntent{}, false, datastore.ErrRepairRequired
			}
			nextEpoch = uidFence.Fence.Epoch + 1
		}
		canonical, err := (scyllaProductCanonicalFenceStore{s}).read(ctx, row)
		if err != nil {
			return productMutationIntent{}, false, err
		}
		if canonical.Fence != nil && canonical.Fence.NamespaceUID == intent.NamespaceUID.String() &&
			canonical.Fence.Generation == intent.UIDClaimGeneration && canonical.Fence.Operation == intent.OperationID &&
			canonical.Fence.Epoch >= nextEpoch {
			if canonical.Fence.Epoch == math.MaxInt64 {
				return productMutationIntent{}, false, datastore.ErrRepairRequired
			}
			nextEpoch = canonical.Fence.Epoch + 1
		}
	}
	candidate.LeaseEpoch = nextEpoch
	// Acquire the queue before changing claims so original error cleanup cannot
	// delete the intent while recovery is still publishing claim fences.
	preclaim = false
	applied, err := claimProductMutationQueue(intent, candidate, func(statement string, args []any) (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
			SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	})
	if err != nil {
		return productMutationIntent{}, false, err
	}
	if !applied {
		return productMutationIntent{}, false, nil
	}
	if err := s.mutations.injector.Inject("claim-product-recovery-queue", failureAfter); err != nil {
		return productMutationIntent{}, false, err
	}
	abandon := func(cause error) (productMutationIntent, bool, error) {
		fenceErr := s.releaseProductRecoveryCandidate(ctx, candidate)
		if cause != nil {
			if recordErr := s.recordProductMutationFailure(ctx, candidate, cause); recordErr == nil {
				return productMutationIntent{}, false, errors.Join(cause, fenceErr)
			}
		}
		_, leaseErr := releaseProductMutationQueue(candidate, func(statement string, args []any) (bool, error) {
			return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
				SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
		})
		return productMutationIntent{}, false, errors.Join(cause, fenceErr, leaseErr)
	}
	if err := s.mutations.injector.Inject("claim-product-recovery-queue", failureBefore); err != nil {
		return abandon(err)
	}
	registryCommitted := false
	if intent.Operation == "create" {
		committed, err := resolveProductRegistryCreate(ctx, scyllaProductRegistryRecoveryStore{store: s},
			intent, payload.Next)
		if err != nil {
			return abandon(err)
		}
		if committed != nil && (rejectedOnly || candidate.Phase == "REJECTED") {
			return abandon(datastore.ErrProjectionNotReady)
		}
	} else if intent.Operation == "update" || intent.Operation == "update-status" || intent.Operation == "delete" {
		decision, err := resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{store: s}, intent, payload)
		if err != nil {
			return abandon(err)
		}
		registryCommitted = decision.Committed
		if registryCommitted && (rejectedOnly || candidate.Phase == "REJECTED") {
			return abandon(datastore.ErrProjectionNotReady)
		}
	}
	// The queue lease does not fence another partition. Revoke each commit
	// predicate before classifying authority or performing recovery work.
	if !rejectedOnly {
		if err := s.prepareProductRecoveryAuthorityFence(ctx, &candidate, authorityGrant); err != nil {
			if errors.Is(err, datastore.ErrConflict) {
				return abandon(nil)
			}
			return abandon(err)
		}
		if err := s.mutations.injector.Inject("fence-product-recovery-authority", failureAfter); err != nil {
			return productMutationIntent{}, false, err
		}
	}
	if candidate.Phase == "PREPARED" {
		lost, err := s.productIntentDefinitelyLost(ctx, candidate, payload, row)
		if err != nil {
			return abandon(err)
		}
		if lost {
			if registryCommitted {
				return abandon(datastore.ErrProjectionNotReady)
			}
			if err := s.verifyRejectedProductAuthority(ctx, candidate, row); err != nil {
				return abandon(err)
			}
			applied, err := s.session.Query(
				"UPDATE "+productMutationIntentTable+" SET phase='REJECTED' WHERE queue_shard=? AND operation_id=? "+
					"IF phase='PREPARED' AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?", nil,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(candidate.QueueShard, candidate.OperationID, candidate.LeaseEpoch,
					*candidate.LeaseOwner, *candidate.LeaseExpiresAt).ExecCASRelease()
			if err != nil || !applied {
				return abandon(errors.Join(datastore.ErrConflict, err))
			}
			candidate.Phase = "REJECTED"
			if err := s.mutations.injector.Inject("reject-product-mutation", failureAfter); err != nil {
				return abandon(err)
			}
		}
	}
	if candidate.Phase == "REJECTED" {
		if err := s.closeRejectedProductMutation(ctx, candidate, payload, row); err != nil {
			return abandon(err)
		}
		return productMutationIntent{}, false, nil
	}
	if err := s.recoverProductIntentClaims(ctx, candidate, row); err != nil {
		return abandon(err)
	}
	if err := s.prepareProductClaimLeases(ctx, candidate, row, true); err != nil {
		return abandon(err)
	}
	if err := prepareProductNameFence(ctx, scyllaProductNameFenceStore{s}, candidate, row); err != nil {
		return abandon(err)
	}
	if err := prepareProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, candidate, row); err != nil {
		return abandon(err)
	}
	if err := prepareProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, candidate, row); err != nil {
		return abandon(err)
	}
	if err := s.prepareProductListingFence(ctx, candidate, row); err != nil {
		return abandon(err)
	}
	if err := s.mutations.injector.Inject("fence-product-recovery-claims", failureAfter); err != nil {
		return productMutationIntent{}, false, err
	}
	if err := s.prepareProductDependentFences(ctx, candidate, payload); err != nil {
		return abandon(err)
	}
	if err := s.mutations.injector.Inject("fence-product-recovery-dependents", failureAfter); err != nil {
		return productMutationIntent{}, false, err
	}
	if err := s.prepareProductTranslationRetirementFences(productIntentContext(ctx, candidate), candidate); err != nil {
		return abandon(err)
	}
	if err := s.mutations.injector.Inject("fence-product-recovery-retirement", failureAfter); err != nil {
		return productMutationIntent{}, false, err
	}
	applied, err = s.session.Query(
		"UPDATE "+productMutationIntentTable+" SET authority_fence_generation=? WHERE queue_shard=? AND operation_id=? "+
			"IF lease_epoch=? AND lease_owner=? AND lease_expires_at=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(candidate.AuthorityFenceGeneration, intent.QueueShard, intent.OperationID, nextEpoch, ownerString, expiresAt).ExecCASRelease()
	if err != nil || !applied {
		return abandon(errors.Join(datastore.ErrConflict, err))
	}
	intent.LeaseEpoch = nextEpoch
	intent.LeaseOwner = &ownerString
	intent.LeaseExpiresAt = &expiresAt
	var current productMutationIntent
	err = s.session.Query(
		"SELECT queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
			"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,phase,attempt,"+
			"next_attempt_at,lease_epoch,lease_owner,lease_expires_at,authority_fence_generation,last_error_class,intent_payload FROM "+
			productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?", nil,
	).WithContext(ctx).Consistency(gocql.Serial).Bind(intent.QueueShard, intent.OperationID).GetRelease(&current)
	if err != nil {
		return productMutationIntent{}, false, err
	}
	if current.LeaseEpoch != nextEpoch || current.LeaseOwner == nil || *current.LeaseOwner != ownerString ||
		current.LeaseExpiresAt == nil || !current.LeaseExpiresAt.Equal(expiresAt) {
		return productMutationIntent{}, false, nil
	}
	return current, true, nil
}

func claimProductMutationQueue(
	previous, next productMutationIntent, executeCAS func(string, []any) (bool, error),
) (bool, error) {
	if next.LeaseOwner == nil || *next.LeaseOwner == "" || next.LeaseExpiresAt == nil ||
		next.LeaseEpoch <= previous.LeaseEpoch || previous.LeaseEpoch < 0 ||
		next.QueueShard != previous.QueueShard || next.OperationID != previous.OperationID ||
		next.Phase != previous.Phase || previous.LeaseOwner == nil && previous.LeaseExpiresAt != nil ||
		previous.LeaseOwner != nil && (*previous.LeaseOwner == "" || previous.LeaseEpoch == 0) {
		return false, datastore.ErrRepairRequired
	}
	condition := "IF phase=? AND lease_epoch=?"
	args := []any{next.LeaseEpoch, *next.LeaseOwner, *next.LeaseExpiresAt,
		previous.QueueShard, previous.OperationID, previous.Phase, previous.LeaseEpoch}
	switch {
	case previous.LeaseOwner == nil:
		condition += " AND lease_owner=null AND lease_expires_at=null"
	case previous.LeaseExpiresAt == nil:
		condition += " AND lease_owner=? AND lease_expires_at=null"
		args = append(args, *previous.LeaseOwner)
	default:
		condition += " AND lease_owner=? AND lease_expires_at=?"
		args = append(args, *previous.LeaseOwner, *previous.LeaseExpiresAt)
	}
	return executeCAS("UPDATE "+productMutationIntentTable+
		" SET lease_epoch=?,lease_owner=?,lease_expires_at=? WHERE queue_shard=? AND operation_id=? "+condition, args)
}

func releaseProductMutationQueue(
	intent productMutationIntent, executeCAS func(string, []any) (bool, error),
) (bool, error) {
	if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 || intent.LeaseExpiresAt == nil {
		return false, datastore.ErrConflict
	}
	return executeCAS("UPDATE "+productMutationIntentTable+" SET lease_expires_at=null WHERE queue_shard=? AND operation_id=? "+
		"IF phase=? AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?",
		[]any{intent.QueueShard, intent.OperationID, intent.Phase, intent.LeaseEpoch, *intent.LeaseOwner, *intent.LeaseExpiresAt})
}

func (s *scyllaDatastore) renewProductMutationIntentLease(ctx context.Context, intent *productMutationIntent) error {
	if intent == nil || intent.LeaseOwner == nil || *intent.LeaseOwner == "" ||
		intent.LeaseExpiresAt == nil || intent.LeaseEpoch < 1 {
		return datastore.ErrConflict
	}
	payload, err := decodeProductIntentPayload(*intent)
	if err != nil {
		return err
	}
	if err := s.renewProductRecoveryAuthorityFence(ctx, *intent); err != nil {
		return err
	}
	if err := s.renewProductDependentFenceLeases(ctx, *intent, payload); err != nil {
		return err
	}
	row := payload.Next
	if row == nil {
		row = payload.Previous
	}
	if row == nil {
		return datastore.ErrRepairRequired
	}
	if err := verifyProductListingFence(ctx, scyllaProductListingFenceStore{s}, *intent, row); err != nil {
		return err
	}
	if err := verifyProductNameFence(ctx, scyllaProductNameFenceStore{s}, *intent, row); err != nil {
		return err
	}
	if err := verifyProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, *intent, row); err != nil {
		return err
	}
	if err := verifyProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, *intent, row); err != nil {
		return err
	}
	if err := s.prepareProductClaimLeases(ctx, *intent, row, false); err != nil {
		return err
	}
	expiresAt := time.Now().UTC().Truncate(time.Millisecond).Add(productMutationRecoveryLease)
	applied, err := renewProductMutationQueue(*intent, expiresAt, func(statement string, args []any) (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
			SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	intent.LeaseExpiresAt = &expiresAt
	return nil
}

func renewProductMutationQueue(
	intent productMutationIntent, nextExpiry time.Time, executeCAS func(string, []any) (bool, error),
) (bool, error) {
	if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 || intent.LeaseExpiresAt == nil {
		return false, datastore.ErrConflict
	}
	return executeCAS("UPDATE "+productMutationIntentTable+" SET lease_expires_at=? WHERE queue_shard=? AND operation_id=? "+
		"IF phase=? AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?",
		[]any{nextExpiry, intent.QueueShard, intent.OperationID, intent.Phase, intent.LeaseEpoch, *intent.LeaseOwner, *intent.LeaseExpiresAt})
}

type productRecoveryUnavailableError struct {
	operation string
	cause     error
}

func (e productRecoveryUnavailableError) Error() string {
	return fmt.Sprintf("%s: %s", datastore.ErrProjectionNotReady, e.operation)
}

func (e productRecoveryUnavailableError) Unwrap() error { return datastore.ErrProjectionNotReady }

func productRecoveryUnavailable(operation string, cause error) error {
	return productRecoveryUnavailableError{operation: operation, cause: cause}
}

func sanitizeProductMutationRecoveryError(intent productMutationIntent, err error) error {
	class := "storage"
	retryOnly := productRegistryRecoveryRetryOnly(err)
	switch {
	case errors.Is(err, datastore.ErrConflict), errors.Is(err, datastore.ErrAlreadyExists):
		class = "conflict"
	case errors.Is(err, datastore.ErrProjectionNotReady), errors.Is(err, datastore.ErrRepairRequired):
		class = "identity_unproven"
	}
	if !retryOnly && (errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrProjectionNotReady)) {
		class = "storage"
	}
	message := fmt.Sprintf("product mutation recovery %s: %s", intent.OperationID, class)
	if retryOnly {
		retry := datastore.ErrProjectionNotReady
		if errors.Is(err, datastore.ErrConflict) {
			retry = datastore.ErrConflict
		}
		return sanitizedProductMutationRetry{message: message, retry: retry}
	}
	return errors.New(message)
}

type sanitizedProductMutationRetry struct {
	message string
	retry   error
}

func (e sanitizedProductMutationRetry) Error() string { return e.message }
func (e sanitizedProductMutationRetry) Unwrap() error { return e.retry }

func (s *scyllaDatastore) recordProductMutationFailure(ctx context.Context, intent productMutationIntent, err error) error {
	if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseExpiresAt == nil {
		return datastore.ErrConflict
	}
	if intent.Attempt < 0 {
		return datastore.ErrRepairRequired
	}
	attempt := intent.Attempt
	if attempt < 16 {
		attempt++
	} else {
		attempt = 16
	}
	delay := time.Second << min(attempt-1, 8)
	class := "storage"
	if errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrAlreadyExists) {
		class = "conflict"
	} else if errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired) {
		class = "identity_unproven"
	}
	updated, updateErr := recordProductMutationQueueFailure(intent, attempt, time.Now().UTC().Add(delay), class,
		func(statement string, args []any) (bool, error) {
			return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
				SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
		})
	if updateErr != nil {
		return updateErr
	}
	if !updated {
		return datastore.ErrConflict
	}
	return nil
}

func recordProductMutationQueueFailure(
	intent productMutationIntent, attempt int, nextAttempt time.Time, class string, executeCAS func(string, []any) (bool, error),
) (bool, error) {
	if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 || intent.LeaseExpiresAt == nil {
		return false, datastore.ErrConflict
	}
	return executeCAS("UPDATE "+productMutationIntentTable+" SET attempt=?,next_attempt_at=?,last_error_class=?,lease_expires_at=null "+
		"WHERE queue_shard=? AND operation_id=? IF phase=? AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?",
		[]any{attempt, nextAttempt, class, intent.QueueShard, intent.OperationID, intent.Phase,
			intent.LeaseEpoch, *intent.LeaseOwner, *intent.LeaseExpiresAt})
}

func (s *scyllaDatastore) recoverProductMutationIntent(ctx context.Context, intent *productMutationIntent) error {
	ctx = productIntentContext(ctx, *intent)
	if err := s.renewProductMutationIntentLease(ctx, intent); err != nil {
		return err
	}
	ctx = productIntentContext(ctx, *intent)
	ensureLease := func() error {
		return s.renewProductMutationIntentLease(ctx, intent)
	}
	if intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.ProductShard != productNamespaceShard(intent.ProductUID.String()) ||
		intent.QueueShard != intent.ProductShard || len(intent.Payload) == 0 ||
		len(intent.Payload) > productMutationIntentMaxBytes {
		return datastore.ErrRepairRequired
	}
	var payload productMutationPayload
	decoder := json.NewDecoder(strings.NewReader(intent.Payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&payload) != nil {
		return datastore.ErrRepairRequired
	}
	if decoder.Decode(new(any)) != io.EOF {
		return datastore.ErrRepairRequired
	}
	previous, next := payload.Previous, payload.Next
	var product *productRow
	switch intent.Operation {
	case "create":
		if previous != nil || next == nil || intent.ExpectedResourceVersion != "" ||
			intent.TargetResourceVersion == "" || next.ResourceVersion != intent.TargetResourceVersion ||
			next.MutationOperationID != intent.OperationID || next.Namespace == "" {
			return datastore.ErrRepairRequired
		}
		product = next
	case "translation-backfill":
		if previous == nil || next == nil || intent.ExpectedResourceVersion == "" ||
			intent.TargetResourceVersion != intent.ExpectedResourceVersion ||
			previous.ResourceVersion != intent.ExpectedResourceVersion || next.ResourceVersion != intent.TargetResourceVersion ||
			next.MutationOperationID != intent.OperationID || previous.Namespace == "" || next.Namespace != previous.Namespace {
			return datastore.ErrRepairRequired
		}
		product = next
	case "delete":
		if previous == nil || next != nil || intent.ExpectedResourceVersion == "" ||
			intent.TargetResourceVersion != "" || previous.ResourceVersion != intent.ExpectedResourceVersion ||
			previous.Namespace == "" {
			return datastore.ErrRepairRequired
		}
		product = previous
	case "update", "update-status":
		if previous == nil || next == nil || intent.ExpectedResourceVersion == "" ||
			intent.TargetResourceVersion == "" || previous.ResourceVersion != intent.ExpectedResourceVersion ||
			next.ResourceVersion != intent.TargetResourceVersion || next.MutationOperationID != intent.OperationID ||
			previous.Namespace == "" || next.Namespace != previous.Namespace {
			return datastore.ErrRepairRequired
		}
		product = next
	default:
		return datastore.ErrRepairRequired
	}
	if product.UID != intent.ProductUID || product.NamespaceUID != intent.NamespaceUID ||
		!product.CreationTimestamp.Equal(intent.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	if previous != nil && (previous.UID != intent.ProductUID || previous.NamespaceUID != intent.NamespaceUID ||
		!previous.CreationTimestamp.Equal(intent.CreationTimestamp) || previous.Namespace != product.Namespace) {
		return datastore.ErrRepairRequired
	}
	if next != nil && (next.UID != intent.ProductUID || next.NamespaceUID != intent.NamespaceUID ||
		!next.CreationTimestamp.Equal(intent.CreationTimestamp) || next.Namespace != product.Namespace) {
		return datastore.ErrRepairRequired
	}
	if payload.ParentRelation != nil && intent.Operation != "update" && intent.Operation != "update-status" && intent.Operation != "delete" {
		return datastore.ErrRepairRequired
	}
	requiresParentClock := intent.Operation != "update-status"
	if requiresParentClock != (payload.ParentClock != nil) ||
		(payload.ParentClock != nil && validateProductParentClockGrant(payload.ParentClock) != nil) {
		return datastore.ErrRepairRequired
	}
	if payload.TargetGrant != nil &&
		(intent.Operation != "update" || previous == nil || next == nil ||
			payload.TargetGrant.Intent.ExpectedResourceVersion != intent.ExpectedResourceVersion ||
			payload.TargetGrant.Intent.PreviousUID != intent.ProductUID.String() ||
			validateProductTranslationTargetGrantPayload(ctx, *intent, payload) != nil) {
		return datastore.ErrRepairRequired
	}
	if intent.Operation == "translation-backfill" {
		if payload.BackfillGrant == nil || payload.TargetGrant != nil || payload.BirthGrant != nil ||
			payload.ParentRelation != nil || payload.CatalogFenceEpoch != nil ||
			validateProductTranslationBackfillGrant(ctx, previous, next, intent.OperationID, payload.BackfillGrant) != nil {
			return datastore.ErrRepairRequired
		}
	} else if payload.BackfillGrant != nil {
		return datastore.ErrRepairRequired
	}
	if payload.BirthGrant != nil && validateProductTranslationBirthGrantPayload(ctx, *intent, payload) != nil {
		return datastore.ErrRepairRequired
	}
	if payload.BirthGrant == nil && intent.Operation == "create" {
		qualified, err := productTranslationBirthQualifies(next)
		if err != nil || qualified {
			return datastore.ErrRepairRequired
		}
	}
	if intent.Operation == "update" && (payload.ParentRelation == nil ||
		validateProductParentLifecycle(fromProductRow(previous), fromProductRow(next)) != nil) {
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(previous.TranslationSourceIdentity), &source) != nil ||
			(source.WriteToken != "" && !source.Invalidated && payload.TargetGrant == nil) {
			return datastore.ErrRepairRequired
		}
	}
	if err := s.fenceProductParentClock(ctx, *intent, payload, ensureLease); err != nil {
		return fmt.Errorf("fence Product parent Translation clock: %w", err)
	}
	if err := s.fenceProductParentRelation(ctx, *intent, payload.ParentRelation, ensureLease); err != nil {
		return fmt.Errorf("fence Product parent relation: %w", err)
	}
	if intent.Operation == "translation-backfill" {
		return s.recoverProductTranslationBackfill(ctx, *intent, payload, ensureLease)
	}
	parentLifecycle := payload.ParentRelation != nil && intent.Operation == "update" &&
		validateProductParentLifecycle(fromProductRow(previous), fromProductRow(next)) == nil
	for _, row := range []*productRow{previous, next} {
		if row == nil || row.RepositoryID == nil || (row == next && previous != nil &&
			previous.RepositoryID != nil && *previous.RepositoryID == *row.RepositoryID) {
			continue
		}
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.reserveProductRepositoryMembership(ctx, *intent, row); err != nil {
			return err
		}
	}
	if payload.CatalogFenceEpoch != nil {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.revokeProductCatalogReservation(ctx, *intent, *payload.CatalogFenceEpoch, ensureLease); err != nil {
			return err
		}
	}
	{
		if err := ensureLease(); err != nil {
			return err
		}
		var registryCreate *productRow
		var registryMutation productRegistryMutationDecision
		if intent.Operation == "create" {
			var err error
			registryCreate, err = resolveProductRegistryCreate(ctx, scyllaProductRegistryRecoveryStore{store: s},
				*intent, next)
			if err != nil {
				return err
			}
		} else if intent.Operation == "update" || intent.Operation == "update-status" || intent.Operation == "delete" {
			var err error
			registryMutation, err = resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{store: s},
				*intent, payload)
			if err != nil {
				return err
			}
		}
		current, err := s.readProductCanonicalRow(ctx, product.Namespace, intent.NamespaceUID, intent.CreationTimestamp, intent.ProductUID)
		if err != nil {
			if errors.Is(err, datastore.ErrNotFound) {
				switch intent.Operation {
				case "create":
					if registryCreate != nil {
						return s.finishProductCreateIntent(ctx, *intent, registryCreate, ensureLease)
					}
					if payload.BirthGrant != nil {
						if err := s.abortFrozenProductTranslationBirth(ctx, *intent, payload, ensureLease); err != nil {
							return err
						}
					} else {
						if err := s.abortInterruptedProductTranslationCreate(ctx, *intent, product, ensureLease); err != nil {
							return err
						}
					}
					return s.rollbackProductCreateIntent(ctx, *intent, product, ensureLease)
				case "delete":
					if !registryMutation.Committed {
						return datastore.ErrProjectionNotReady
					}
					if err := s.recoverProductParentRelation(ctx, *intent, payload.ParentRelation, true, ensureLease); err != nil {
						return fmt.Errorf("recover deleted Product parent relation: %w", err)
					}
					if err := s.finishProductDeleteIntent(ctx, *intent, previous, ensureLease); err != nil {
						return err
					}
					return nil
				default:
					return datastore.ErrProjectionNotReady
				}
			}
			return err
		}
		if current.Namespace != product.Namespace || current.NamespaceUID != intent.NamespaceUID ||
			current.UID != intent.ProductUID || !current.CreationTimestamp.Equal(intent.CreationTimestamp) {
			return datastore.ErrConflict
		}
		if intent.Operation == "update" || intent.Operation == "update-status" {
			if registryMutation.Committed && current.ResourceVersion == intent.ExpectedResourceVersion {
				if !productRegistryCreateProjectionMatches(registryMutation.Before, current, intent.OperationID) {
					return datastore.ErrConflict
				}
				if err := ensureLease(); err != nil {
					return err
				}
				if err := s.convergeProductAuthorityForIntent(ctx, registryMutation.After, current, *intent); err != nil {
					return err
				}
				if err := s.mutations.injector.Inject("replay-product-registry-authority", failureAfter); err != nil {
					return err
				}
				current, err = s.readProductCanonicalRow(ctx, product.Namespace, intent.NamespaceUID, intent.CreationTimestamp, intent.ProductUID)
				if err != nil {
					return err
				}
			}
			if registryMutation.Committed {
				if !productRegistryCreateProjectionMatches(registryMutation.After, current, intent.OperationID) {
					return datastore.ErrConflict
				}
			} else if current.ResourceVersion != intent.ExpectedResourceVersion {
				return datastore.ErrProjectionNotReady
			}
		}
		switch intent.Operation {
		case "create":
			if registryCreate == nil {
				return datastore.ErrProjectionNotReady
			}
			if registryCreate != nil && !productRegistryCreateProjectionMatches(registryCreate, current, intent.OperationID) {
				return datastore.ErrConflict
			}
			return s.finishProductCreateIntent(ctx, *intent, current, ensureLease)
		case "delete":
			if current.ResourceVersion != intent.ExpectedResourceVersion {
				return datastore.ErrConflict
			}
			if registryMutation.Committed && (current.TranslationRetired == nil || !*current.TranslationRetired) {
				if !productRegistryCreateProjectionMatches(registryMutation.Before, current, intent.OperationID) {
					return datastore.ErrConflict
				}
				if err := ensureLease(); err != nil {
					return err
				}
				current.MutationOperationID = intent.OperationID
				if err := s.deleteProductNamespaceUIDAuthority(ctx, current, intent.NamespaceUID, intent.ExpectedResourceVersion); err != nil {
					return err
				}
				if err := s.mutations.injector.Inject("replay-product-registry-authority", failureAfter); err != nil {
					return err
				}
				if err := s.recoverProductParentRelation(ctx, *intent, payload.ParentRelation, true, ensureLease); err != nil {
					return fmt.Errorf("recover deleted Product parent relation: %w", err)
				}
				return s.finishProductDeleteIntent(ctx, *intent, previous, ensureLease)
			}
			if current.TranslationRetired == nil || !*current.TranslationRetired {
				if previous.RepositoryID != nil {
					if err := ensureLease(); err != nil {
						return err
					}
					if err := s.writeProductRepositoryMembership(ctx, *intent, previous, false); err != nil {
						return err
					}
				}
				if err := ensureLease(); err != nil {
					return err
				}
				if err := s.clearProductMutationPending(ctx, previous, intent.OperationID); err != nil {
					return err
				}
				if err := s.closeProductRetirementClock(ctx, *intent, previous, ensureLease); err != nil {
					return err
				}
				if err := s.recoverProductParentRelation(ctx, *intent, payload.ParentRelation, false, ensureLease); err != nil {
					return fmt.Errorf("recover uncommitted Product parent deletion: %w", err)
				}
				if err := s.clearProductCreateNamespaceShard(ctx, previous, intent.OperationID); err != nil {
					return err
				}
				return s.finishProductMutationIntent(ctx, *intent)
			}
			if !registryMutation.Committed {
				return datastore.ErrProjectionNotReady
			}
			if err := s.recoverProductParentRelation(ctx, *intent, payload.ParentRelation, true, ensureLease); err != nil {
				return fmt.Errorf("recover deleted Product parent relation: %w", err)
			}
			return s.finishProductDeleteIntent(ctx, *intent, current, ensureLease)
		default:
			switch current.ResourceVersion {
			case intent.ExpectedResourceVersion:
				if payload.TargetGrant != nil {
					if err := s.abortFrozenProductTargetGrant(ctx, *intent, payload, current, ensureLease); err != nil {
						return fmt.Errorf("abort frozen Product target grant: %w", err)
					}
					if err := s.mutations.injector.Inject("abort-product-registry-target", failureAfter); err != nil {
						return err
					}
					if err := settleAbortedProductRegistryTarget(ctx, scyllaProductRegistryRecoveryStore{store: s},
						scyllaProductRegistrySourceBarrierStore{store: s}, *intent, payload, current, ensureLease); err != nil {
						return fmt.Errorf("settle aborted Product registry target: %w", err)
					}
				} else if parentLifecycle {
					if err := s.closeProductParentLifecycleClock(ctx, *intent, payload, ensureLease); err != nil {
						return err
					}
				} else if err := s.abortInterruptedProductTranslationUpdate(ctx, *intent, current, ensureLease); err != nil {
					return err
				}
				if err := s.recoverProductParentRelation(ctx, *intent, payload.ParentRelation, false, ensureLease); err != nil {
					return fmt.Errorf("recover uncommitted Product parent relation: %w", err)
				}
				if err := ensureLease(); err != nil {
					return err
				}
				if err := s.settleProductRepositoryMutation(ctx, *intent, previous, next, false); err != nil {
					return err
				}
				if err := s.clearProductMutationPending(ctx, previous, intent.OperationID); err != nil {
					return err
				}
				if err := s.clearProductCreateNamespaceShard(ctx, previous, intent.OperationID); err != nil {
					return err
				}
				return s.finishProductMutationIntent(ctx, *intent)
			case intent.TargetResourceVersion:
				if current.TranslationRetired != nil && *current.TranslationRetired {
					return datastore.ErrConflict
				}
				current.MutationOperationID = intent.OperationID
				if err := ensureLease(); err != nil {
					return err
				}
				if err := s.convergeProductAuthorityForIntent(ctx, current, nil, *intent); err != nil {
					return err
				}
				if err := s.convergeProductMutationProjections(ctx, previous, current, ensureLease); err != nil {
					return err
				}
				if err := ensureLease(); err != nil {
					return err
				}
				if err := s.settleProductRepositoryMutation(ctx, *intent, previous, current, true); err != nil {
					return err
				}
				if parentLifecycle {
					if err := s.closeProductParentLifecycleClock(ctx, *intent, payload, ensureLease); err != nil {
						return err
					}
				} else if err := s.finishInterruptedProductTranslationMutation(ctx, *intent, current, ensureLease); err != nil {
					return err
				}
				if err := s.recoverProductParentRelation(ctx, *intent, payload.ParentRelation, true, ensureLease); err != nil {
					return fmt.Errorf("recover committed Product parent relation: %w", err)
				}
				if err := ensureLease(); err != nil {
					return err
				}
				if err := s.clearProductMutationPending(ctx, current, intent.OperationID); err != nil {
					return err
				}
				if err := s.clearProductCreateNamespaceShard(ctx, current, intent.OperationID); err != nil {
					return err
				}
				return s.finishProductMutationIntent(ctx, *intent)
			default:
				return datastore.ErrConflict
			}
		}
	}
}

func (s *scyllaDatastore) finishInterruptedProductTranslationMutation(
	ctx context.Context,
	intent productMutationIntent,
	current *productRow,
	ensureLease func() error,
) error {
	if intent.Operation != "update" && intent.Operation != "create" {
		return nil
	}
	creating := intent.Operation == "create"
	var source translationTargetSourceRecord
	if json.Unmarshal([]byte(current.TranslationSourceIdentity), &source) != nil ||
		source.NamespaceUID != intent.NamespaceUID.String() || source.MutationID != intent.OperationID || source.Canceled {
		return datastore.ErrProjectionNotReady
	}
	if err := ensureLease(); err != nil {
		return err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, current.Namespace)
	if err != nil {
		return err
	}
	ownedClock := false
	if clock.Owner != "" {
		mutation, err := decodeTranslationTargetMutation(current.Namespace, clock.Owner)
		if err != nil {
			return err
		}
		var next translationTargetSourceRecord
		if json.Unmarshal([]byte(mutation.NextIdentity), &next) != nil {
			return datastore.ErrRepairRequired
		}
		if next.MutationID == intent.OperationID {
			if mutation.Kind != "Product" || mutation.UID != current.UID.String() ||
				mutation.NamespaceUID != intent.NamespaceUID.String() || mutation.Name != current.Name ||
				!scyllaTimestampEqual(mutation.CreationTimestamp, current.CreationTimestamp) ||
				mutation.NextIdentity != current.TranslationSourceIdentity ||
				mutation.Creating != creating || mutation.Retiring || !productParentUpdateClockMatches(intent, mutation) ||
				(creating && mutation.PreviousIdentity != nil) ||
				mutation.CancellationToken != source.WriteToken {
				return datastore.ErrProjectionNotReady
			}
			ownedClock = true
		}
	}
	if source.WriteToken != "" {
		target := datastore.TranslationTargetKey{
			NamespaceUID: intent.NamespaceUID.String(), APIVersion: "catalog.gitstore.dev/v1beta1",
			Kind: "Product", Name: current.Name,
		}
		fence, err := s.GetTranslationTargetFence(ctx, target)
		if err != nil {
			return err
		}
		if fence.Token != source.WriteToken {
			return datastore.ErrProjectionNotReady
		}
		if fence.Phase == datastore.TranslationTargetUpdating {
			previousUID := current.UID.String()
			if creating {
				previousUID = ""
			}
			if fence.Intent == nil || fence.Intent.PreviousUID != previousUID ||
				fence.Intent.NextUID != current.UID.String() ||
				fence.Intent.ExpectedResourceVersion != intent.ExpectedResourceVersion ||
				fence.Intent.SourceDigest != source.ContentDigest ||
				fence.Intent.Invalidating != source.Invalidated ||
				!scyllaTimestampEqual(fence.Intent.CreationTimestamp, current.CreationTimestamp) {
				return datastore.ErrProjectionNotReady
			}
		} else if fence.Phase != datastore.TranslationTargetStable {
			return datastore.ErrProjectionNotReady
		}
		var evidence *catalog.TranslationTargetEvidence
		if !source.Invalidated {
			evidence = &catalog.TranslationTargetEvidence{
				APIVersion: current.APIVersion, Kind: current.Kind, Namespace: current.Namespace, Name: current.Name,
				UID: current.UID.String(), Generation: current.Generation, ResourceVersion: current.ResourceVersion,
				Revision: current.Revision, ContentDigest: source.ContentDigest,
			}
			if err := verifyTranslationTargetRecoveryMaterial(ctx, evidence, current.Spec, current.Body); err != nil {
				return err
			}
		}
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.CompleteTranslationTargetWrite(ctx, target, fence.Token, evidence); err != nil {
			return err
		}
	}
	if ownedClock {
		if err := ensureLease(); err != nil {
			return err
		}
		return s.releaseTranslationTargetMutation(ctx, current.Namespace, clock)
	}
	return nil
}

func productParentUpdateClockMatches(intent productMutationIntent, mutation translationTargetMutation) bool {
	if mutation.ParentStatusOperation != "" {
		return false
	}
	if intent.Payload == "" {
		return mutation.ParentUpdateOperation == ""
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return false
	}
	if payload.ParentRelation == nil {
		return mutation.ParentUpdateOperation == ""
	}
	return intent.Operation == "update" && intent.OperationID != "" && mutation.ParentUpdateOperation == intent.OperationID
}

func (s *scyllaDatastore) abortInterruptedProductTranslationCreate(
	ctx context.Context,
	intent productMutationIntent,
	row *productRow,
	ensureLease func() error,
) error {
	if err := ensureLease(); err != nil {
		return err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
	if err != nil {
		return err
	}
	target := datastore.TranslationTargetKey{
		NamespaceUID: intent.NamespaceUID.String(), APIVersion: row.APIVersion,
		Kind: "Product", Name: row.Name,
	}
	if clock.Owner == "" {
		fence, err := s.GetTranslationTargetFence(ctx, target)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if fence.Phase != datastore.TranslationTargetStable ||
			(fence.Evidence != nil && fence.Evidence.UID == row.UID.String()) {
			return datastore.ErrProjectionNotReady
		}
		return nil
	}
	mutation, err := decodeTranslationTargetMutation(row.Namespace, clock.Owner)
	if err != nil {
		return err
	}
	var source translationTargetSourceRecord
	if mutation.Kind != "Product" || mutation.UID != row.UID.String() ||
		mutation.NamespaceUID != intent.NamespaceUID.String() || mutation.Name != row.Name ||
		!scyllaTimestampEqual(mutation.CreationTimestamp, row.CreationTimestamp) ||
		!mutation.Creating || mutation.Retiring || mutation.PreviousIdentity != nil ||
		mutation.productVariantParentOperation() != "" ||
		json.Unmarshal([]byte(mutation.NextIdentity), &source) != nil ||
		source.NamespaceUID != intent.NamespaceUID.String() || source.MutationID != intent.OperationID ||
		source.WriteToken != mutation.CancellationToken {
		return datastore.ErrProjectionNotReady
	}
	if mutation.CancellationToken != "" {
		fence, err := s.GetTranslationTargetFence(ctx, target)
		if err != nil {
			return err
		}
		if fence.Token != mutation.CancellationToken {
			return datastore.ErrProjectionNotReady
		}
		if fence.Phase == datastore.TranslationTargetUpdating {
			if fence.Intent == nil || fence.Intent.PreviousUID != "" ||
				fence.Intent.NextUID != row.UID.String() ||
				fence.Intent.SourceDigest != source.ContentDigest ||
				!scyllaTimestampEqual(fence.Intent.CreationTimestamp, row.CreationTimestamp) ||
				fence.Evidence != nil {
				return datastore.ErrProjectionNotReady
			}
			var proof translationTargetSourceProof
			if json.Unmarshal([]byte(fence.Intent.SourceProof), &proof) != nil ||
				proof.Namespace != row.Namespace || proof.PreviousIdentity != nil {
				return datastore.ErrProjectionNotReady
			}
			if err := ensureLease(); err != nil {
				return err
			}
			if err := s.abortTranslationTargetWrite(ctx, fence, nil); err != nil {
				return err
			}
		} else if _, err := datastore.PlanTranslationTargetAbort(fence, fence.Token, nil); err != nil {
			return err
		}
	}
	if err := ensureLease(); err != nil {
		return err
	}
	return s.releaseTranslationTargetMutation(ctx, row.Namespace, clock)
}

func (s *scyllaDatastore) abortInterruptedProductTranslationUpdate(
	ctx context.Context,
	intent productMutationIntent,
	current *productRow,
	ensureLease func() error,
) error {
	if intent.Operation != "update" {
		return nil
	}
	if err := ensureLease(); err != nil {
		return err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, current.Namespace)
	if err != nil {
		return err
	}
	if clock.Owner == "" {
		target := datastore.TranslationTargetKey{
			NamespaceUID: current.NamespaceUID.String(), APIVersion: "catalog.gitstore.dev/v1beta1",
			Kind: "Product", Name: current.Name,
		}
		fence, err := s.GetTranslationTargetFence(ctx, target)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if fence.Phase != datastore.TranslationTargetStable {
			return datastore.ErrProjectionNotReady
		}
		return nil
	}
	mutation, err := decodeTranslationTargetMutation(current.Namespace, clock.Owner)
	if err != nil {
		return err
	}
	if mutation.Kind != "Product" || mutation.UID != current.UID.String() ||
		mutation.NamespaceUID != current.NamespaceUID.String() || mutation.Name != current.Name ||
		!scyllaTimestampEqual(mutation.CreationTimestamp, current.CreationTimestamp) ||
		mutation.Creating || mutation.Retiring || !productParentUpdateClockMatches(intent, mutation) ||
		mutation.PreviousIdentity == nil {
		return datastore.ErrProjectionNotReady
	}
	var next, previous translationTargetSourceRecord
	if json.Unmarshal([]byte(mutation.NextIdentity), &next) != nil ||
		json.Unmarshal([]byte(*mutation.PreviousIdentity), &previous) != nil ||
		next.MutationID != intent.OperationID || next.NamespaceUID != current.NamespaceUID.String() ||
		previous.NamespaceUID != current.NamespaceUID.String() {
		return datastore.ErrProjectionNotReady
	}
	if mutation.CancellationToken == "" {
		if current.TranslationSourceIdentity != *mutation.PreviousIdentity || next.WriteToken != "" {
			return datastore.ErrProjectionNotReady
		}
		if err := ensureLease(); err != nil {
			return err
		}
		return s.releaseTranslationTargetMutation(ctx, current.Namespace, clock)
	}
	target := datastore.TranslationTargetKey{
		NamespaceUID: current.NamespaceUID.String(), APIVersion: "catalog.gitstore.dev/v1beta1",
		Kind: "Product", Name: current.Name,
	}
	fence, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	if fence.Token != mutation.CancellationToken || fence.Token != next.WriteToken {
		return datastore.ErrProjectionNotReady
	}
	if fence.Phase == datastore.TranslationTargetUpdating {
		if fence.Intent == nil || fence.Intent.PreviousUID != current.UID.String() ||
			fence.Intent.NextUID != current.UID.String() ||
			fence.Intent.ExpectedResourceVersion != intent.ExpectedResourceVersion ||
			fence.Intent.SourceDigest != next.ContentDigest ||
			!scyllaTimestampEqual(fence.Intent.CreationTimestamp, current.CreationTimestamp) {
			return datastore.ErrProjectionNotReady
		}
		var proof translationTargetSourceProof
		if json.Unmarshal([]byte(fence.Intent.SourceProof), &proof) != nil ||
			proof.Namespace != current.Namespace || proof.PreviousIdentity == nil ||
			*proof.PreviousIdentity != *mutation.PreviousIdentity {
			return datastore.ErrProjectionNotReady
		}
	} else if fence.Phase != datastore.TranslationTargetStable {
		return datastore.ErrProjectionNotReady
	}
	evidence := &catalog.TranslationTargetEvidence{
		APIVersion: current.APIVersion, Kind: current.Kind, Namespace: current.Namespace, Name: current.Name,
		UID: current.UID.String(), Generation: current.Generation, ResourceVersion: current.ResourceVersion,
		Revision: current.Revision, ContentDigest: previous.ContentDigest,
	}
	if err := verifyTranslationTargetRecoveryMaterial(ctx, evidence, current.Spec, current.Body); err != nil {
		return err
	}
	previous.WriteToken, previous.Canceled, previous.MutationID = fence.Token, true, intent.OperationID
	raw, err := json.Marshal(previous)
	if err != nil || len(raw) > 512 {
		return datastore.ErrRepairRequired
	}
	canceled := string(raw)
	if fence.Phase == datastore.TranslationTargetStable && current.TranslationSourceIdentity != canceled {
		return datastore.ErrProjectionNotReady
	}
	if current.TranslationSourceIdentity != canceled {
		if current.TranslationSourceIdentity != *mutation.PreviousIdentity {
			return datastore.ErrConflict
		}
		if err := ensureLease(); err != nil {
			return err
		}
		applied, err := s.executeProductMutationCAS(ctx, current,
			"UPDATE products_by_namespace_uid_shard SET translation_source_identity=? "+
				"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
				"IF resource_version=? AND mutation_operation_id=? AND translation_source_identity=?",
			[]any{canceled, current.NamespaceUID, intent.ProductShard, current.CreationTimestamp, current.UID,
				intent.ExpectedResourceVersion, intent.OperationID, *mutation.PreviousIdentity})
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		current.TranslationSourceIdentity = canceled
	}
	if err := ensureLease(); err != nil {
		return err
	}
	_, err = s.session.Query(
		"UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND namespace_uid=? AND translation_source_identity=? AND product_canonical_fence=null", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(
		canceled, current.Namespace, current.CreationTimestamp, current.UID,
		intent.ExpectedResourceVersion, current.NamespaceUID, *mutation.PreviousIdentity,
	).ExecCASRelease()
	if err != nil {
		return err
	}
	var legacyVersion, legacyIdentity string
	var legacyNamespace gocql.UUID
	err = s.session.Session.Query(
		"SELECT resource_version,namespace_uid,translation_source_identity FROM products_by_key "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=?",
		current.Namespace, current.CreationTimestamp, current.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&legacyVersion, &legacyNamespace, &legacyIdentity)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if legacyVersion != intent.ExpectedResourceVersion || legacyNamespace != current.NamespaceUID {
		return datastore.ErrConflict
	}
	if legacyIdentity != canceled {
		if legacyIdentity == *mutation.PreviousIdentity {
			return datastore.ErrProjectionNotReady
		}
		return datastore.ErrConflict
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if fence.Phase == datastore.TranslationTargetStable {
		if _, err := datastore.PlanTranslationTargetAbort(fence, fence.Token, evidence); err != nil {
			return err
		}
	} else if err := s.abortTranslationTargetWrite(ctx, fence, evidence); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	return s.releaseTranslationTargetMutation(ctx, current.Namespace, clock)
}

func (s *scyllaDatastore) finishProductCreateIntent(
	ctx context.Context,
	intent productMutationIntent,
	current *productRow,
	ensureLease func() error,
) error {
	if current.ResourceVersion != intent.TargetResourceVersion ||
		(current.TranslationRetired != nil && *current.TranslationRetired) {
		return datastore.ErrConflict
	}
	current.MutationOperationID = intent.OperationID
	if err := ensureLease(); err != nil {
		return err
	}
	version, marker, err := s.readProductAuthorityMutationState(ctx, current)
	if errors.Is(err, datastore.ErrProjectionNotReady) {
		if err := ensureLease(); err != nil {
			return err
		}
		statement := "INSERT INTO products_by_namespace_uid_shard (" + productAuthorityResourceColumns + ") VALUES (" +
			strings.TrimSuffix(strings.Repeat("?,", len(strings.Split(productAuthorityResourceColumns, ","))), ",") + ") IF NOT EXISTS"
		var applied bool
		applied, err = s.executeProductMutationCAS(ctx, current, statement, productAuthorityInsertArgs(current))
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		version, marker, err = s.readProductAuthorityMutationState(ctx, current)
	}
	if err != nil {
		return err
	}
	if version != intent.TargetResourceVersion || (marker != "" && marker != intent.OperationID) {
		return datastore.ErrConflict
	}
	if err := s.convergeProductCreateProjections(ctx, current, ensureLease); err != nil {
		return err
	}
	if current.RepositoryID != nil {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.writeProductRepositoryMembership(ctx, intent, current, false); err != nil {
			return err
		}
	}
	if err := s.finishInterruptedProductTranslationMutation(ctx, intent, current, ensureLease); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.clearProductMutationPending(ctx, current, intent.OperationID); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.clearProductCreateNamespaceShard(ctx, current, intent.OperationID); err != nil {
		return err
	}
	return s.finishProductMutationIntent(ctx, intent)
}

func (s *scyllaDatastore) rollbackProductCreateIntent(
	ctx context.Context,
	intent productMutationIntent,
	row *productRow,
	leaseChecks ...func() error,
) error {
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return err
	}
	committed, err := resolveProductRegistryCreate(ctx, scyllaProductRegistryRecoveryStore{store: s},
		intent, payload.Next)
	if err != nil {
		return err
	}
	if committed != nil {
		return datastore.ErrProjectionNotReady
	}
	ctx = productIntentContext(ctx, intent)
	ensureLease := func() error { return nil }
	if len(leaseChecks) > 1 {
		return datastore.ErrInvalidArgument
	}
	if len(leaseChecks) == 1 && leaseChecks[0] != nil {
		ensureLease = leaseChecks[0]
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := retireProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("rollback-product-canonical-fence", failureAfter); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.deleteProductMutationAuthorityIfOwned(ctx, intent, row, ensureLease); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.deleteProductListing(ctx, row); err != nil {
		return err
	}
	if err := s.releaseName(ctx, "products_by_identity", row.Namespace, row.Name, row.UID); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.releaseUID(ctx, "products_by_uid", row.Namespace, row.UID, row.CreationTimestamp); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("rollback-product-uid-fence", failureAfter); err != nil {
		return err
	}
	product := fromProductRow(row)
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.syncOwnerReferenceDependents(ctx, row.Namespace, row.RepositoryIDString(), "Product",
		row.UID.String(), row.Name, row.ResourceVersion, product.OwnerReferences, nil); err != nil {
		return err
	}
	if row.RepositoryID != nil {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.writeProductRepositoryMembership(ctx, intent, row, true); err != nil {
			return err
		}
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.clearProductCreateNamespaceShard(ctx, row, intent.OperationID); err != nil {
		return err
	}
	if err := s.transitionProductIntentClaims(ctx, intent, row, "RELEASED"); err != nil {
		return err
	}
	return s.finishProductMutationIntent(ctx, intent)
}

func (s *scyllaDatastore) clearProductCreateNamespaceShard(
	ctx context.Context,
	row *productRow,
	operationID string,
) error {
	if row == nil || row.NamespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) {
		return datastore.ErrRepairRequired
	}
	generation := row.FenceGeneration
	if intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent); ok && intent.LeaseOwner != nil {
		generation = intent.AuthorityFenceGeneration
	}
	if generation < 1 {
		var operation *string
		err := s.session.Session.Query(
			"SELECT lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
			row.NamespaceUID, productNamespaceShard(row.UID.String()),
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&operation)
		if err == nil && operation != nil && *operation == "" {
			return nil
		}
		return datastore.ErrConflict
	}
	applied, err := s.executeProductMutationCAS(ctx, row,
		"UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='',product_worker_lease_owner=null WHERE namespace_uid=? AND shard=? "+
			"IF fence_generation=? AND lifecycle_operation_id=?",
		[]any{row.NamespaceUID, productNamespaceShard(row.UID.String()), generation, operationID})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) deleteProductMutationAuthorityIfOwned(
	ctx context.Context,
	intent productMutationIntent,
	row *productRow,
	leaseChecks ...func() error,
) error {
	ensureLease := func() error { return nil }
	if len(leaseChecks) > 1 {
		return datastore.ErrInvalidArgument
	}
	if len(leaseChecks) == 1 && leaseChecks[0] != nil {
		ensureLease = leaseChecks[0]
	}
	version, marker, err := s.readProductAuthorityMutationState(ctx, row)
	if errors.Is(err, datastore.ErrProjectionNotReady) {
		return nil
	}
	if err != nil {
		return err
	}
	if version != intent.TargetResourceVersion || marker != intent.OperationID {
		return datastore.ErrConflict
	}
	shard := productNamespaceShard(row.UID.String())
	_, err = s.requireActiveProductNamespaceShard(ctx, intent.NamespaceUID, shard)
	if err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	applied, err := s.executeProductMutationCAS(ctx, row,
		"DELETE FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND mutation_operation_id=?",
		[]any{intent.NamespaceUID, shard, row.CreationTimestamp, row.UID, intent.TargetResourceVersion, intent.OperationID})
	if err != nil {
		return err
	}
	if !applied {
		version, marker, err = s.readProductAuthorityMutationState(ctx, row)
		if errors.Is(err, datastore.ErrProjectionNotReady) {
			return nil
		}
		if err != nil {
			return err
		}
		if version != intent.TargetResourceVersion || marker != intent.OperationID {
			return datastore.ErrConflict
		}
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) convergeProductCreateProjections(
	ctx context.Context,
	row *productRow,
	ensureLease func() error,
) error {
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.projectProductCanonicalRow(ctx, row); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.reserveName(ctx, "Product", "products_by_identity", row.Namespace, row.Name, row.UID, row.CreationTimestamp); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.reserveUID(ctx, "Product", "products_by_uid", row.Namespace, row.UID, row.CreationTimestamp); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.writeProductListing(ctx, row); err != nil {
		return err
	}
	product := fromProductRow(row)
	if err := ensureLease(); err != nil {
		return err
	}
	return s.syncOwnerReferenceDependents(ctx, row.Namespace, row.RepositoryIDString(), "Product",
		row.UID.String(), row.Name, row.ResourceVersion, nil, product.OwnerReferences)
}

func (s *scyllaDatastore) finishProductDeleteIntent(
	ctx context.Context,
	intent productMutationIntent,
	row *productRow,
	ensureLease func() error,
) error {
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.settleProductTranslationRetirement(ctx, row, ensureLease); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	version, marker, err := s.readProductAuthorityMutationState(ctx, row)
	if err == nil {
		if version != intent.ExpectedResourceVersion || (marker != "" && marker != intent.OperationID) {
			return datastore.ErrConflict
		}
		if err := ensureLease(); err != nil {
			return err
		}
		row.MutationOperationID = intent.OperationID
		token, err := productTranslationRetirementToken(ctx)
		if err != nil {
			return err
		}
		applied, err := s.executeProductMutationCAS(ctx, row,
			"DELETE FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
				"IF resource_version=? AND mutation_operation_id=? AND translation_retired=true AND translation_source_identity=?"+productRetirementPredicate,
			append([]any{intent.NamespaceUID, intent.ProductShard, row.CreationTimestamp, row.UID,
				intent.ExpectedResourceVersion, intent.OperationID, row.TranslationSourceIdentity}, token.args()...))
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
	} else if !errors.Is(err, datastore.ErrProjectionNotReady) {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.deleteProductListing(ctx, row); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.ReplaceCategoryProductMembership(ctx, fromProductRow(row), nil); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.syncOwnerReferenceDependents(ctx, row.Namespace, row.RepositoryIDString(), "Product",
		row.UID.String(), row.Name, row.ResourceVersion, fromProductRow(row).OwnerReferences, nil); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if row.RepositoryID != nil {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.writeProductRepositoryMembership(ctx, intent, row, true); err != nil {
			return err
		}
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := retireProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.releaseName(ctx, "products_by_identity", row.Namespace, row.Name, row.UID); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.releaseUID(ctx, "products_by_uid", row.Namespace, row.UID, row.CreationTimestamp); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.closeProductRetirementClock(ctx, intent, row, ensureLease); err != nil {
		return err
	}
	if err := s.clearProductCreateNamespaceShard(ctx, row, intent.OperationID); err != nil {
		return err
	}
	if err := s.transitionProductIntentClaims(ctx, intent, row, "RELEASED"); err != nil {
		return err
	}
	return s.finishProductMutationIntent(ctx, intent)
}

func (s *scyllaDatastore) retireProductTranslationForMutation(ctx context.Context, namespace string, created time.Time, uid, expected string, identity *string) error {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok || intent.Operation != "delete" || intent.ProductUID.String() != uid ||
		intent.ExpectedResourceVersion != expected || !scyllaTimestampEqual(intent.CreationTimestamp, created) {
		return datastore.ErrProjectionNotReady
	}
	var payload productMutationPayload
	if json.Unmarshal([]byte(intent.Payload), &payload) != nil || payload.Previous == nil ||
		payload.Next != nil || payload.Previous.Namespace != namespace ||
		payload.Previous.NamespaceUID != intent.NamespaceUID || payload.Previous.UID != intent.ProductUID ||
		payload.Previous.ResourceVersion != expected || !scyllaTimestampEqual(payload.Previous.CreationTimestamp, created) {
		return datastore.ErrRepairRequired
	}
	row := *payload.Previous
	if identity != nil {
		row.TranslationSourceIdentity = *identity
	}
	ensureLease := func() error {
		if intent.LeaseOwner != nil {
			return s.renewProductMutationIntentLease(ctx, &intent)
		}
		namespaceUID, err := s.getNamespaceUIDByName(ctx, namespace)
		if err != nil || namespaceUID != intent.NamespaceUID {
			return datastore.ErrProjectionNotReady
		}
		if _, err := s.requireActiveProductNamespaceShard(ctx, intent.NamespaceUID, intent.ProductShard); err != nil {
			return err
		}
		name, uid, err := s.readProductClaims(ctx, &row)
		if err != nil {
			return err
		}
		if name.Generation != intent.NameClaimGeneration || uid.Generation != intent.UIDClaimGeneration ||
			name.OperationID != intent.OperationID || uid.OperationID != intent.OperationID ||
			name.State != "CLAIMED" || uid.State != "CLAIMED" ||
			name.LeaseOwner != nil || uid.LeaseOwner != nil || name.LeaseEpoch != nil || uid.LeaseEpoch != nil {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := ensureLease(); err != nil {
		return err
	}
	current, err := s.readProductCanonicalRow(ctx, namespace, intent.NamespaceUID, created, intent.ProductUID)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return err
	}
	if err == nil && (current.ResourceVersion != expected || current.TranslationRetired == nil || !*current.TranslationRetired) {
		return datastore.ErrConflict
	}
	return s.settleProductTranslationRetirement(ctx, &row, ensureLease)
}

func (s *scyllaDatastore) markProductProjectionRetired(ctx context.Context, row *productRow) (bool, error) {
	fence, err := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, row)
	if err != nil {
		return false, err
	}
	return s.productTranslationRetirementCAS(ctx,
		"UPDATE products_by_key SET translation_retired=true WHERE namespace=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND translation_source_identity=? AND translation_retired=null AND product_canonical_fence=?",
		row.Namespace, row.CreationTimestamp, row.UID, row.ResourceVersion, row.TranslationSourceIdentity, fence)
}

func (s *scyllaDatastore) settleProductTranslationRetirement(
	ctx context.Context,
	row *productRow,
	ensureLease func() error,
) error {
	if _, err := productTranslationRetirementToken(ctx); err != nil {
		return err
	}
	if row == nil || row.UID == (gocql.UUID{}) || row.NamespaceUID == (gocql.UUID{}) ||
		row.Namespace == "" || row.Name == "" || row.CreationTimestamp.IsZero() {
		return datastore.ErrRepairRequired
	}
	if err := ensureLease(); err != nil {
		return err
	}
	// The partition authority may already be removed, or retain the pre-write
	// source envelope. Resume from the exact retained translation source, never
	// from a name/UID projection or the retirement flag alone.
	sourceRow := *row
	var name, apiVersion, resourceVersion *string
	var identity *string
	var sourceRetired *bool
	err := s.session.Session.Query(
		"SELECT name,api_version,resource_version,translation_source_identity,translation_retired "+
			"FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		row.Namespace, row.CreationTimestamp, row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&name, &apiVersion, &resourceVersion, &identity, &sourceRetired)
	retainedSource := err == nil && name != nil
	if err == nil && name != nil {
		if identity == nil && sourceRetired != nil && *sourceRetired {
			sentinel, sentinelErr := readProductProjectionRetirement(ctx, s.session.Session, row.Namespace, row.CreationTimestamp, row.UID)
			if sentinelErr != nil {
				return sentinelErr
			}
			if !sentinel {
				return datastore.ErrRepairRequired
			}
			return nil
		}
		if resourceVersion == nil || *resourceVersion != row.ResourceVersion {
			if err := s.mutations.injector.Inject("compact-target-retirement", failureBefore); err != nil {
				return err
			}
			return s.adoptStaleProductProjection(ctx, row, ensureLease)
		}
		if *name != row.Name || apiVersion == nil || *apiVersion != row.APIVersion ||
			resourceVersion == nil || *resourceVersion != row.ResourceVersion ||
			identity == nil || *identity == "" ||
			(row.TranslationSourceIdentity != "" && row.TranslationSourceIdentity != *identity) ||
			(sourceRetired != nil && !*sourceRetired) {
			return datastore.ErrRepairRequired
		}
		sourceRow.TranslationSourceIdentity = *identity
	} else if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return err
	}
	row = &sourceRow
	if (row.TranslationSourceIdentity == "" && retainedSource) || row.APIVersion == "" {
		return datastore.ErrRepairRequired
	}
	var sourceRecord translationTargetSourceRecord
	hasSourceProof := row.TranslationSourceIdentity != ""
	if hasSourceProof {
		decoder := json.NewDecoder(strings.NewReader(row.TranslationSourceIdentity))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&sourceRecord); err != nil || decoder.Decode(new(any)) != io.EOF {
			return datastore.ErrRepairRequired
		}
	}
	source := sourceRecord.TranslationTargetSourceIdentity
	if hasSourceProof && (source.NamespaceUID == "" || source.NamespaceUID != row.NamespaceUID.String()) {
		return datastore.ErrRepairRequired
	}
	if retainedSource {
		if err := s.prepareTranslationTargetRetirement(ctx, "Product", row.Namespace, row.CreationTimestamp, row.UID.String()); err != nil {
			return err
		}
		if err := ensureLease(); err != nil {
			return err
		}
		if sourceRetired == nil {
			applied, err := s.markProductProjectionRetired(ctx, row)
			if err != nil {
				return err
			}
			if !applied {
				return datastore.ErrConflict
			}
		}
	} else {
		intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
		if !ok {
			return datastore.ErrProjectionNotReady
		}
		payload, err := decodeProductIntentPayload(intent)
		if err != nil {
			return err
		}
		decision, err := resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{s}, intent, payload)
		if err != nil {
			return err
		}
		if !decision.Committed || decision.Before == nil ||
			!productRegistryCreateProjectionMatches(decision.Before, row, intent.OperationID) {
			return datastore.ErrConflict
		}
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("publish-target-retirement", failureBefore); err != nil {
		return err
	}
	if err := s.retireTranslationTargetUID(ctx, "Product", row.UID.String()); err != nil {
		return err
	}

	var retired *bool
	var namespace string
	var creationTimestamp time.Time
	err = s.session.Session.Query(
		"SELECT retired,namespace,creation_timestamp FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&retired, &namespace, &creationTimestamp)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if retired == nil || !*retired || namespace != row.Namespace ||
		!scyllaTimestampEqual(creationTimestamp, row.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}

	target := datastore.TranslationTargetKey{
		NamespaceUID: row.NamespaceUID.String(),
		APIVersion:   row.APIVersion,
		Kind:         "Product",
		Name:         row.Name,
	}
	compact := func() error {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("compact-target-retirement", failureBefore); err != nil {
			return err
		}
		var applied bool
		var err error
		if retainedSource {
			fence, err := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, row)
			if err != nil {
				return err
			}
			applied, err = s.productTranslationRetirementCAS(ctx,
				"UPDATE products_by_key SET "+productProjectionRetirementScrub+
					" WHERE namespace=? AND creation_timestamp=? AND uid=? "+
					"IF resource_version=? AND translation_source_identity=? AND translation_retired=true AND product_canonical_fence=?",
				row.Namespace, row.CreationTimestamp, row.UID, row.ResourceVersion, row.TranslationSourceIdentity, fence)
		} else {
			token, tokenErr := productTranslationRetirementToken(ctx)
			if tokenErr != nil {
				return tokenErr
			}
			fence, fenceErr := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, row)
			if fenceErr != nil {
				return fenceErr
			}
			applied, err = s.translationIndexCAS(ctx,
				"UPDATE products_by_key SET namespace_uid=?,name=?,api_version=?,kind=?,resource_version=?,translation_retired=true,"+
					"product_retirement_identity=?,product_retirement_operation=?,product_retirement_name_generation=?,"+
					"product_retirement_uid_generation=?,product_retirement_epoch=?,product_retirement_owner=? "+
					"WHERE namespace=? AND creation_timestamp=? AND uid=? IF product_canonical_fence=? "+
					"AND name=null AND namespace_uid=null AND api_version=null AND kind=null AND generation=null "+
					"AND resource_version=null AND revision=null AND creation_actor=null AND update_timestamp=null AND update_actor=null "+
					"AND labels=null AND annotations=null AND owner_references=null AND finalizers=null AND deletion_timestamp=null "+
					"AND repository_id=null AND source_path=null AND git_commit_sha=null AND git_ref=null AND spec=null AND body=null "+
					"AND status=null AND translation_retired=null AND translation_source_identity=null "+
					"AND product_retirement_identity=null AND product_retirement_operation=null "+
					"AND product_retirement_name_generation=null AND product_retirement_uid_generation=null "+
					"AND product_retirement_epoch=null AND product_retirement_owner=null",
				row.NamespaceUID, row.Name, row.APIVersion, "Product", row.ResourceVersion,
				token.Identity, token.Operation, token.NameGeneration, token.UIDGeneration, token.Epoch, token.Owner,
				row.Namespace, row.CreationTimestamp, row.UID, fence)
		}
		if err != nil {
			return err
		}
		sentinel, err := readProductProjectionRetirement(ctx, s.session.Session, row.Namespace, row.CreationTimestamp, row.UID)
		if err != nil {
			return err
		}
		if !sentinel {
			if applied {
				return datastore.ErrProjectionNotReady
			}
			if !retainedSource {
				return s.adoptStaleProductProjection(ctx, row, ensureLease)
			}
			return datastore.ErrConflict
		}
		return s.mutations.injector.Inject("compact-target-retirement", failureAfter)
	}
	for range 4 {
		current, err := s.GetTranslationTargetFence(ctx, target)
		if errors.Is(err, datastore.ErrNotFound) {
			if hasSourceProof && source.WriteToken == "" {
				return compact()
			}
			return datastore.ErrRepairRequired
		}
		if err != nil {
			return err
		}
		if current.Phase == datastore.TranslationTargetUpdating {
			if current.Intent == nil || !hasSourceProof {
				return datastore.ErrRepairRequired
			}
			if current.Intent.PreviousUID != row.UID.String() && current.Intent.NextUID != row.UID.String() {
				return datastore.ErrProjectionNotReady
			}
			if !scyllaTimestampEqual(current.Intent.CreationTimestamp, row.CreationTimestamp) {
				return datastore.ErrRepairRequired
			}
			var proof translationTargetSourceProof
			if !current.Intent.Deleting || current.Intent.PreviousUID != row.UID.String() ||
				current.Intent.ExpectedResourceVersion != row.ResourceVersion ||
				json.Unmarshal([]byte(current.Intent.SourceProof), &proof) != nil ||
				proof.Namespace != row.Namespace || proof.PreviousIdentity == nil ||
				*proof.PreviousIdentity != row.TranslationSourceIdentity ||
				current.Evidence == nil || current.Evidence.UID != row.UID.String() ||
				current.Evidence.Namespace != row.Namespace {
				return datastore.ErrRepairRequired
			}
			if err := validateProductRetirementEvidence(ctx, row, sourceRecord, current); err != nil {
				return err
			}
			if err := ensureLease(); err != nil {
				return err
			}
			if err := s.CompleteTranslationTargetWrite(ctx, target, current.Token, nil); err != nil {
				return err
			}
			if err := ensureLease(); err != nil {
				return err
			}
			continue
		}
		if current.Phase != datastore.TranslationTargetStable {
			return datastore.ErrRepairRequired
		}
		if current.Evidence == nil || current.Evidence.UID != row.UID.String() {
			return compact()
		}
		if !hasSourceProof {
			return datastore.ErrRepairRequired
		}
		if current.Evidence.Namespace != row.Namespace ||
			!scyllaTimestampEqual(current.CreationTimestamp, row.CreationTimestamp) {
			return datastore.ErrRepairRequired
		}
		if err := validateProductRetirementEvidence(ctx, row, sourceRecord, current); err != nil {
			return err
		}
		proof, err := json.Marshal(translationTargetSourceProof{
			Namespace: row.Namespace, PreviousIdentity: &row.TranslationSourceIdentity,
		})
		if err != nil {
			return err
		}
		id, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		if err := ensureLease(); err != nil {
			return err
		}
		pending, err := s.BeginTranslationTargetWrite(ctx, target, datastore.TranslationTargetWriteIntent{
			ID: id.String(), PreviousUID: row.UID.String(),
			ExpectedResourceVersion: row.ResourceVersion,
			SourceProof:             string(proof), Deleting: true, CreationTimestamp: row.CreationTimestamp,
		}, current.Token)
		if err != nil {
			return err
		}
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.CompleteTranslationTargetWrite(ctx, target, pending.Token, nil); err != nil {
			return err
		}
		if err := ensureLease(); err != nil {
			return err
		}
	}
	return datastore.ErrProjectionNotReady
}

func validateProductRetirementEvidence(ctx context.Context, row *productRow, source translationTargetSourceRecord, head *datastore.TranslationTargetFence) error {
	if head.Evidence.ResourceVersion == row.ResourceVersion {
		return nil
	}
	if _, err := datastore.AdvanceTranslationIndexVersion(head.Evidence.ResourceVersion); err != nil {
		return datastore.ErrRepairRequired
	}
	if _, err := datastore.AdvanceTranslationIndexVersion(row.ResourceVersion); err != nil ||
		compareResourceVersions(head.Evidence.ResourceVersion, row.ResourceVersion) >= 0 {
		return datastore.ErrRepairRequired
	}
	evidence := *head.Evidence
	evidence.ResourceVersion = row.ResourceVersion
	expected := catalog.TranslationTargetEvidence{
		Namespace: row.Namespace, UID: row.UID.String(), Name: row.Name, APIVersion: row.APIVersion,
		Kind: row.Kind, Generation: row.Generation, ResourceVersion: row.ResourceVersion,
		Revision: row.Revision, ContentDigest: source.ContentDigest,
	}
	if evidence != expected || source.NamespaceUID != row.NamespaceUID.String() || source.Invalidated ||
		source.Canceled || source.WriteToken == "" ||
		(head.Phase == datastore.TranslationTargetStable && source.WriteToken != head.Token) {
		return datastore.ErrRepairRequired
	}
	digest, err := translation.TargetContentDigestStringSpec(ctx, row.APIVersion, row.Kind, row.Spec, row.Body)
	if err != nil {
		return err
	}
	if digest != source.ContentDigest {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) readProductCanonicalRow(ctx context.Context, namespace string, namespaceUID gocql.UUID, createdAt time.Time, uid gocql.UUID) (*productRow, error) {
	const statement = "SELECT " + productAuthorityColumns +
		" FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?"
	var row productRow
	if err := s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Serial).
		Bind(namespaceUID, productNamespaceShard(uid.String()), createdAt, uid).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, datastore.ErrNotFound
		}
		return nil, err
	}
	if row.NamespaceUID != namespaceUID || row.UID != uid || !row.CreationTimestamp.Equal(createdAt) {
		return nil, datastore.ErrConflict
	}
	return &row, nil
}

func (s *scyllaDatastore) convergeProductAuthorityForIntent(ctx context.Context, row, before *productRow, intent productMutationIntent) error {
	version, marker, err := s.readProductAuthorityMutationState(ctx, row)
	if err != nil {
		return err
	}
	switch version {
	case intent.ExpectedResourceVersion:
		statement := "UPDATE products_by_namespace_uid_shard SET namespace=?,name=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?," +
			"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?," +
			"repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,mutation_operation_id=?,translation_source_identity=?,translation_retired=? " +
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? IF resource_version=? AND mutation_operation_id=?"
		args := []any{
			row.Namespace, row.Name, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
			row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations,
			row.OwnerReferences, row.Finalizers, row.DeletionTimestamp, row.RepositoryID,
			row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status, intent.OperationID,
			row.TranslationSourceIdentity, row.TranslationRetired, intent.NamespaceUID, intent.ProductShard,
			row.CreationTimestamp, row.UID, intent.ExpectedResourceVersion, intent.OperationID,
		}
		if before != nil {
			if before.TranslationRetired != nil {
				return datastore.ErrConflict
			}
			statement += " AND translation_source_identity=? AND translation_retired=null"
			args = append(args, before.TranslationSourceIdentity)
		}
		applied, err := s.executeProductMutationCAS(ctx, row, statement, args)
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		return nil
	case intent.TargetResourceVersion:
		if marker == "" || marker == intent.OperationID {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) convergeProductMutationProjections(
	ctx context.Context,
	previous, current *productRow,
	ensureLease func() error,
) error {
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.convergeProductLegacyProjection(ctx, previous, current); err != nil {
		if !errors.Is(err, datastore.ErrConflict) {
			return err
		}
		if err := s.reconstructMissingProductLegacyProjection(ctx, current, ensureLease); err != nil {
			return err
		}
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.reserveName(ctx, "Product", "products_by_identity", current.Namespace, current.Name, current.UID, current.CreationTimestamp); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.reserveUID(ctx, "Product", "products_by_uid", current.Namespace, current.UID, current.CreationTimestamp); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.writeProductListing(ctx, current); err != nil {
		return err
	}
	oldProduct, newProduct := fromProductRow(previous), fromProductRow(current)
	if err := ensureLease(); err != nil {
		return err
	}
	return s.syncOwnerReferenceDependents(ctx, current.Namespace, current.RepositoryIDString(), "Product",
		current.UID.String(), current.Name, current.ResourceVersion, oldProduct.OwnerReferences, newProduct.OwnerReferences)
}

func (s *scyllaDatastore) reconstructMissingProductLegacyProjection(ctx context.Context, current *productRow, ensureLease func() error) error {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok || (intent.Operation != "update" && intent.Operation != "update-status" && intent.Operation != "translation-backfill") ||
		intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 ||
		intent.OperationID == "" || current.MutationOperationID != intent.OperationID ||
		current.ResourceVersion != intent.TargetResourceVersion || current.NamespaceUID != intent.NamespaceUID ||
		current.UID != intent.ProductUID || !scyllaTimestampEqual(current.CreationTimestamp, intent.CreationTimestamp) {
		return datastore.ErrConflict
	}
	if err := ensureLease(); err != nil {
		return err
	}
	authority, err := s.readProductCanonicalRow(ctx, current.Namespace, current.NamespaceUID, current.CreationTimestamp, current.UID)
	if err != nil {
		return err
	}
	if authority.MutationOperationID != intent.OperationID || authority.ResourceVersion != intent.TargetResourceVersion ||
		authority.TranslationRetired != nil || !sameProductRecoveryAuthority(authority, current) {
		return datastore.ErrConflict
	}
	var retired *bool
	var tombstoneNamespace string
	var tombstoneCreated time.Time
	err = s.session.Session.Query("SELECT retired,namespace,creation_timestamp FROM translation_target_tombstones_by_uid "+
		"WHERE kind='Product' AND uid=?", current.UID).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&retired, &tombstoneNamespace, &tombstoneCreated)
	if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return err
	}
	if err == nil && (retired == nil || *retired || tombstoneNamespace != current.Namespace ||
		!scyllaTimestampEqual(tombstoneCreated, current.CreationTimestamp)) {
		return datastore.ErrConflict
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("reconstruct-product-legacy", failureBefore); err != nil {
		return err
	}
	if err := s.projectFencedProductCanonicalRow(ctx, intent, authority); err != nil {
		if !errors.Is(err, datastore.ErrConflict) {
			return err
		}
		if err := s.convergeProductBirthProjection(ctx, authority, intent, ensureLease); err != nil {
			return err
		}
	}
	if err := s.mutations.injector.Inject("reconstruct-product-legacy", failureAfter); err != nil {
		return err
	}
	return ensureLease()
}

func sameProductRecoveryAuthority(left, right *productRow) bool {
	a, b := normalizeProductRegistryRow(*left), normalizeProductRegistryRow(*right)
	a.Shard, b.Shard = 0, 0
	a.NamespaceState, b.NamespaceState = "", ""
	a.FenceGeneration, b.FenceGeneration = 0, 0
	a.LifecycleOperationID, b.LifecycleOperationID = "", ""
	return reflect.DeepEqual(a, b)
}

func (s *scyllaDatastore) convergeProductLegacyProjection(ctx context.Context, previous, current *productRow) error {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok || (intent.Operation != "update" && intent.Operation != "update-status") {
		return datastore.ErrProjectionNotReady
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Previous == nil || previous == nil || current == nil ||
		payload.Previous.ResourceVersion != previous.ResourceVersion {
		return datastore.ErrRepairRequired
	}
	fence, err := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, current)
	if err != nil {
		return err
	}
	decision, err := resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{s}, intent, payload)
	if err != nil {
		return err
	}
	if !decision.Committed || decision.After == nil ||
		!productRegistryCreateProjectionMatches(decision.After, current, intent.OperationID) {
		return datastore.ErrConflict
	}
	var source *string
	err = s.session.Session.Query(
		"SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		current.Namespace, current.CreationTimestamp, current.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&source)
	if err != nil {
		return err
	}
	sourceValue := ""
	if source != nil {
		sourceValue = *source
	}
	if sourceValue != payload.Previous.TranslationSourceIdentity && sourceValue != current.TranslationSourceIdentity {
		return datastore.ErrConflict
	}
	const statement = "UPDATE products_by_key SET name=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?," +
		"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?," +
		"repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,translation_source_identity=?,translation_retired=? " +
		"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND namespace_uid=? " +
		"AND name=? AND api_version=? AND kind=? AND translation_retired=null AND translation_source_identity=? AND product_canonical_fence=?"
	applied, err := s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(current.Name, current.APIVersion, current.Kind, current.Generation, current.ResourceVersion, current.Revision,
			current.CreationActor, current.UpdateTimestamp, current.UpdateActor, current.Labels, current.Annotations,
			current.OwnerReferences, current.Finalizers, current.DeletionTimestamp, current.RepositoryID,
			current.SourcePath, current.GitCommitSHA, current.GitRef, current.Spec, current.Body, current.Status,
			current.TranslationSourceIdentity, current.TranslationRetired, current.Namespace, current.CreationTimestamp,
			current.UID, previous.ResourceVersion, current.NamespaceUID, current.Name, current.APIVersion, current.Kind,
			source, fence).ExecCASRelease()
	if err != nil {
		return err
	}
	actual, err := s.readProductLegacyProjection(ctx, current)
	if err != nil {
		return err
	}
	if !productLegacyProjectionEqual(actual, current) {
		if applied && actual.ResourceVersion == previous.ResourceVersion && actual.NamespaceUID == current.NamespaceUID {
			return datastore.ErrProjectionNotReady
		}
		return datastore.ErrConflict
	}
	return verifyProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, current)
}

func (s *scyllaDatastore) readProductLegacyProjection(ctx context.Context, current *productRow) (*productRow, error) {
	columns := authoritativeColumns(true, true, "translation_retired", "translation_source_identity", "namespace_uid")
	var actual productRow
	err := s.session.Query("SELECT "+strings.Join(columns, ",")+" FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(current.Namespace, current.CreationTimestamp, current.UID).GetRelease(&actual)
	if err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, datastore.ErrConflict
		}
		return nil, err
	}
	return &actual, nil
}

func productLegacyProjectionEqual(actual, current *productRow) bool {
	expected := normalizeProductRegistryRow(*current)
	normalized := normalizeProductRegistryRow(*actual)
	expected.Shard, expected.MutationOperationID, expected.NamespaceState, expected.FenceGeneration, expected.LifecycleOperationID = 0, "", "", 0, ""
	return reflect.DeepEqual(normalized, expected)
}

func (row *productRow) RepositoryIDString() string {
	if row == nil || row.RepositoryID == nil {
		return ""
	}
	return row.RepositoryID.String()
}
