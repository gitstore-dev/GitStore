// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func validCompetingProductClaim(claim productClaim, name bool) bool {
	id, err := gocql.ParseUUID(claim.OperationID)
	return claim.Found && claim.Generation > 0 && err == nil && id != (gocql.UUID{}) &&
		id.String() == claim.OperationID && claim.NamespaceUID != (gocql.UUID{}) &&
		!claim.CreationTimestamp.IsZero() &&
		(claim.State == "CLAIMED" || claim.State == "LIVE" || claim.State == "RELEASED") &&
		((name && claim.OwnerUID != (gocql.UUID{})) || (!name && claim.Name != ""))
}

// While the intent remains durable, a claim it acquired cannot be superseded:
// successors must first observe that intent's retirement. A foreign claim at
// or beyond the frozen generation therefore proves that acquisition was lost.
func (s *scyllaDatastore) productIntentDefinitelyLost(
	ctx context.Context, intent productMutationIntent, payload productMutationPayload, row *productRow,
) (bool, error) {
	if payload.NameClaimBefore == nil || payload.UIDClaimBefore == nil {
		return false, nil
	}
	if err := validateRejectedProductMutation(ctx, intent, payload, row); err != nil {
		return false, err
	}
	name, uid, err := s.readProductClaims(ctx, row)
	if err != nil {
		return false, err
	}
	lost := false
	for i, claim := range []productClaim{name, uid} {
		before, generation := payload.NameClaimBefore, intent.NameClaimGeneration
		if i == 1 {
			before, generation = payload.UIDClaimBefore, intent.UIDClaimGeneration
		}
		next, err := nextProductClaimGeneration(*before, row, intent.Operation == "create", i == 0)
		if err != nil || next != generation {
			return false, datastore.ErrRepairRequired
		}
		if productClaimProvesIntentLost(claim, intent.OperationID, generation, i == 0) {
			lost = true
		}
	}
	return lost, nil
}

func productClaimProvesIntentLost(claim productClaim, operationID string, generation int64, name bool) bool {
	return claim.Generation >= generation && claim.OperationID != operationID &&
		validCompetingProductClaim(claim, name)
}

func validateRejectedProductMutation(ctx context.Context, intent productMutationIntent, payload productMutationPayload, row *productRow) error {
	operationID, err := gocql.ParseUUID(intent.OperationID)
	if row == nil || payload.NameClaimBefore == nil || payload.UIDClaimBefore == nil ||
		payload.AuthorityGrant == nil || *payload.AuthorityGrant < 1 || *payload.AuthorityGrant == math.MaxInt64 ||
		err != nil || operationID == (gocql.UUID{}) || operationID.String() != intent.OperationID ||
		intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.CreationTimestamp.IsZero() ||
		intent.QueueShard != intent.ProductShard || intent.ProductShard != productNamespaceShard(intent.ProductUID.String()) ||
		row.NamespaceUID != intent.NamespaceUID || row.UID != intent.ProductUID ||
		row.Namespace == "" || row.Name == "" || !row.CreationTimestamp.Equal(intent.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	switch intent.Operation {
	case "create":
		if payload.Previous != nil || payload.Next == nil || intent.ExpectedResourceVersion != "" ||
			intent.TargetResourceVersion == "" || row.ResourceVersion != intent.TargetResourceVersion ||
			row.MutationOperationID != intent.OperationID {
			return datastore.ErrRepairRequired
		}
	case "update", "update-status", "delete", "translation-backfill":
		previous := payload.Previous
		if previous == nil || intent.ExpectedResourceVersion == "" ||
			previous.ResourceVersion != intent.ExpectedResourceVersion || previous.UID != row.UID ||
			previous.NamespaceUID != row.NamespaceUID || previous.Namespace != row.Namespace ||
			previous.Name != row.Name || !previous.CreationTimestamp.Equal(row.CreationTimestamp) {
			return datastore.ErrRepairRequired
		}
		if intent.Operation == "delete" {
			if payload.Next != nil || intent.TargetResourceVersion != "" {
				return datastore.ErrRepairRequired
			}
		} else if payload.Next == nil || intent.TargetResourceVersion == "" ||
			(intent.Operation != "translation-backfill" && intent.TargetResourceVersion == intent.ExpectedResourceVersion) ||
			(intent.Operation == "translation-backfill" && intent.TargetResourceVersion != intent.ExpectedResourceVersion) ||
			row.ResourceVersion != intent.TargetResourceVersion || row.MutationOperationID != intent.OperationID {
			return datastore.ErrRepairRequired
		}
	default:
		return datastore.ErrRepairRequired
	}
	if (intent.Operation == "update-status") != (payload.ParentClock == nil) {
		return datastore.ErrRepairRequired
	}
	if payload.ParentClock != nil && validateProductParentClockGrant(payload.ParentClock) != nil {
		return datastore.ErrRepairRequired
	}
	if payload.TargetGrant != nil && (intent.Operation != "update" ||
		validateProductTranslationTargetGrantPayload(ctx, intent, payload) != nil) {
		return datastore.ErrRepairRequired
	}
	if intent.Operation == "translation-backfill" {
		if payload.BackfillGrant == nil || payload.TargetGrant != nil || payload.BirthGrant != nil || payload.ParentRelation != nil ||
			validateProductTranslationBackfillGrant(ctx, payload.Previous, payload.Next, intent.OperationID, payload.BackfillGrant) != nil {
			return datastore.ErrRepairRequired
		}
	} else if payload.BackfillGrant != nil {
		return datastore.ErrRepairRequired
	}
	if payload.BirthGrant != nil {
		if intent.Operation != "create" || validateProductTranslationBirthGrantPayload(ctx, intent, payload) != nil {
			return datastore.ErrRepairRequired
		}
	} else if intent.Operation == "create" {
		qualifies, err := productTranslationBirthQualifies(payload.Next)
		if err != nil || qualifies {
			return datastore.ErrRepairRequired
		}
	}
	if payload.ParentRelation == nil {
		return nil
	}
	if validateProductParentIntentPreimage(intent, payload.ParentRelation) != nil {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) verifyRejectedProductAuthority(
	ctx context.Context, intent productMutationIntent, row *productRow,
) error {
	current, err := s.readProductCanonicalRow(ctx, row.Namespace, intent.NamespaceUID, intent.CreationTimestamp, intent.ProductUID)
	if intent.Operation == "create" {
		if errors.Is(err, datastore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	if current.Namespace != row.Namespace || current.Name != row.Name ||
		current.ResourceVersion != intent.ExpectedResourceVersion ||
		current.MutationOperationID != "" || current.TranslationRetired != nil {
		return datastore.ErrConflict
	}
	if intent.Operation == "translation-backfill" {
		payload, err := decodeProductIntentPayload(intent)
		if err != nil || payload.Previous == nil ||
			current.TranslationSourceIdentity != payload.Previous.TranslationSourceIdentity {
			return datastore.ErrConflict
		}
	}
	return nil
}

func (s *scyllaDatastore) closeRejectedProductClaim(
	ctx context.Context, intent productMutationIntent, row *productRow, before productClaim, name bool,
) error {
	generation := intent.UIDClaimGeneration
	if name {
		generation = intent.NameClaimGeneration
	}
	next, err := nextProductClaimGeneration(before, row, intent.Operation == "create", name)
	if err != nil || next != generation {
		return datastore.ErrRepairRequired
	}
	for range 4 {
		nameClaim, uidClaim, err := s.readProductClaims(ctx, row)
		if err != nil {
			return err
		}
		claim := uidClaim
		if name {
			claim = nameClaim
		}
		if sameProductClaimSnapshot(claim, before) {
			if name {
				err = s.acquireProductNameClaim(ctx, intent, row, before)
			} else {
				err = s.acquireProductUIDClaim(ctx, intent, row, before)
			}
			if err != nil && !errors.Is(err, datastore.ErrConflict) && !errors.Is(err, datastore.ErrAlreadyExists) {
				return err
			}
			continue
		}
		if claim.OperationID != intent.OperationID {
			if claim.Generation >= generation && validCompetingProductClaim(claim, name) {
				return nil
			}
			return datastore.ErrConflict
		}
		if claim.Generation != generation || claim.NamespaceUID != row.NamespaceUID ||
			!scyllaTimestampEqual(claim.CreationTimestamp, row.CreationTimestamp) ||
			(name && claim.OwnerUID != row.UID) || (!name && claim.Name != row.Name) {
			return datastore.ErrRepairRequired
		}
		state := "LIVE"
		if intent.Operation == "create" {
			state = "RELEASED"
		}
		if claim.State == state {
			return nil
		}
		if claim.State != "CLAIMED" {
			return datastore.ErrRepairRequired
		}
		condition, leaseArgs := productClaimLeasePredicate(claim)
		statement := "UPDATE product_uid_claims_by_uid SET state=? WHERE uid=? " +
			"IF generation=? AND operation_id=? AND state='CLAIMED' AND namespace_uid=? AND name=? AND creation_timestamp=?"
		args := []any{state, row.UID, generation, intent.OperationID, row.NamespaceUID, row.Name, row.CreationTimestamp}
		if name {
			statement = "UPDATE product_name_claims_by_key SET state=? WHERE namespace_uid=? AND claim_shard=? AND normalized_name=? " +
				"IF generation=? AND operation_id=? AND state='CLAIMED' AND owner_uid=? AND creation_timestamp=?"
			args = []any{state, row.NamespaceUID, productNamespaceShard(row.Name), row.Name,
				generation, intent.OperationID, row.UID, row.CreationTimestamp}
		}
		args = append(args, leaseArgs...)
		applied, err := s.session.Query(statement+condition, nil).WithContext(ctx).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) closeRejectedProductMutation(
	ctx context.Context, intent productMutationIntent, payload productMutationPayload, row *productRow,
) error {
	if intent.Phase != "REJECTED" || intent.LeaseOwner == nil || intent.LeaseExpiresAt == nil ||
		!intent.LeaseExpiresAt.After(time.Now().UTC()) ||
		payload.NameClaimBefore == nil || payload.UIDClaimBefore == nil {
		return datastore.ErrConflict
	}
	if err := validateRejectedProductMutation(ctx, intent, payload, row); err != nil {
		return err
	}
	if err := s.closeRejectedProductClaim(ctx, intent, row, *payload.NameClaimBefore, true); err != nil {
		return err
	}
	if err := s.closeRejectedProductClaim(ctx, intent, row, *payload.UIDClaimBefore, false); err != nil {
		return err
	}
	if err := rejectProductNameFence(ctx, scyllaProductNameFenceStore{s}, intent, row); err != nil {
		return err
	}
	if err := rejectProductUIDFence(ctx, scyllaProductUIDFenceStore{s}, intent, row); err != nil {
		return err
	}
	if err := rejectProductCanonicalFence(ctx, scyllaProductCanonicalFenceStore{s}, intent, row); err != nil {
		return err
	}
	if err := releaseRejectedProductListingFence(ctx, scyllaProductListingFenceStore{s}, intent, row); err != nil {
		return err
	}
	if err := s.releaseProductRecoveryCandidate(ctx, intent); err != nil {
		return err
	}
	applied, err := s.deleteProductMutationIntentWithNamespaceMarker(ctx, intent,
		"IF phase='REJECTED' AND lease_epoch=? AND lease_owner=? AND lease_expires_at=?",
		intent.LeaseEpoch, *intent.LeaseOwner, *intent.LeaseExpiresAt)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}
