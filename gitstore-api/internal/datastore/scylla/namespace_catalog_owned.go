// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type namespaceCatalogOwnerRecord struct {
	Version   int                                        `json:"version"`
	Operation datastore.ProductVariantNamespaceOperation `json:"operation"`
}

func validNamespaceCatalogMutation(kind datastore.ProductVariantMutationKind) bool {
	switch kind {
	case datastore.ProductVariantMutationCreate, datastore.ProductVariantMutationUpdate, datastore.ProductVariantMutationAttach,
		datastore.ProductVariantMutationStatus, datastore.ProductVariantMutationTerminate, datastore.ProductVariantMutationRemove:
		return true
	default:
		return false
	}
}

func validateProductVariantRetirementPermission(owner datastore.ProductVariantNamespaceOperation) error {
	p := owner.Retirement
	if owner.Kind != datastore.ProductVariantMutationRemove || p == nil || p.Source == nil {
		return datastore.ErrInvalidArgument
	}
	source := p.Source
	if source.Namespace != owner.Source.Identity.Namespace || source.Name != owner.Source.Identity.Name ||
		source.UID != owner.Source.Identity.UID || !source.CreationTimestamp.Equal(owner.Source.CreationTimestamp) ||
		source.ResourceVersion != owner.Source.ResourceVersion || source.DeletionTimestamp == nil ||
		p.SourceTranslation.NamespaceUID != owner.Source.NamespaceUID || p.SourceProof == "" {
		return datastore.ErrInvalidArgument
	}
	var proof translationTargetSourceRecord
	if json.Unmarshal([]byte(p.SourceProof), &proof) != nil || proof.TranslationTargetSourceIdentity != p.SourceTranslation {
		return datastore.ErrInvalidArgument
	}
	for _, finalizer := range source.Finalizers {
		if finalizer != datastore.ProductVariantForegroundDeletionFinalizer {
			return datastore.ErrInvalidArgument
		}
	}
	checkClaim := func(claim datastore.ProductVariantExistingClaimPermission, value string) bool {
		return claim.Value == value && value != "" && claim.VariantUID == source.UID &&
			claim.CreationTimestamp.Equal(source.CreationTimestamp) &&
			validProductVariantClaimReleaseValue(value, productVariantClaimOwner{
				OperationID: claim.OperationID, WriteFence: claim.WriteFence,
			}) && claim.OperationID != "" && claim.WriteFence != ""
	}
	if !checkClaim(p.Name, source.Name) || (p.SKU == nil) != (source.SKU == "") ||
		(p.SKU != nil && !checkClaim(*p.SKU, source.SKU)) {
		return datastore.ErrInvalidArgument
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil || (bound == "") != (owner.RelationPermission == nil) ||
		(bound != "" && owner.RelationPermission.Key.ProductUID != bound) {
		return datastore.ErrInvalidArgument
	}
	if p.Combination != nil && (bound == "" || validateProductVariantCombinationClaimPermission(*p.Combination) != nil ||
		p.Combination.NamespaceUID != owner.Source.NamespaceUID || p.Combination.ProductUID != bound ||
		p.Combination.VariantUID != source.UID || !p.Combination.CreationTimestamp.Equal(source.CreationTimestamp)) {
		return datastore.ErrInvalidArgument
	}
	return nil
}

func matchProductVariantRetirementSource(owner datastore.ProductVariantNamespaceOperation, row *productVariantSourceRow, source *datastore.ProductVariant) error {
	if owner.Retirement == nil || row == nil || source == nil {
		return datastore.ErrProjectionNotReady
	}
	p := owner.Retirement
	expected, err := json.Marshal(p.Source)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	actual, err := json.Marshal(source)
	if err != nil || !bytes.Equal(expected, actual) || row.TranslationSourceIdentity != p.SourceProof {
		return datastore.ErrConflict
	}
	hash := ""
	if row.CombinationHash != nil {
		hash = *row.CombinationHash
	}
	if (p.Combination == nil && hash != "") || (p.Combination != nil && hash != p.Combination.Hash) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) qualifyProductVariantRetirementClaims(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	if owner.Retirement == nil {
		return datastore.ErrProjectionNotReady
	}
	check := func(permission datastore.ProductVariantExistingClaimPermission, sku bool) error {
		current, err := s.readProductVariantClaimOwner(ctx, owner.Source.NamespaceUID, permission.Value, sku)
		if err != nil {
			return err
		}
		if current.Closed || !current.Owned || current.DiscoveryBucket == nil ||
			*current.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(permission.VariantUID)) ||
			!productVariantClaimOwnerMatches(current, productVariantClaimOwner{VariantUID: permission.VariantUID,
				CreationTimestamp: permission.CreationTimestamp, OperationID: permission.OperationID, WriteFence: permission.WriteFence}) {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := check(owner.Retirement.Name, false); err != nil {
		return err
	}
	if owner.Retirement.SKU != nil {
		if err := check(*owner.Retirement.SKU, true); err != nil {
			return err
		}
	}
	if p := owner.Retirement.Combination; p != nil {
		current, err := s.readProductVariantCombinationSlot(ctx, p.NamespaceUID, p.ProductUID, p.Hash)
		if err != nil {
			return err
		}
		if current.Owner.Closed || !current.Owner.Owned || !bytes.Equal(current.CanonicalBytes, p.CanonicalBytes) ||
			!productVariantClaimOwnerMatches(&current.Owner, productVariantClaimOwner{VariantUID: p.VariantUID,
				CreationTimestamp: p.CreationTimestamp, OperationID: p.OperationID, WriteFence: p.WriteFence}) {
			return datastore.ErrConflict
		}
	}
	return nil
}

func encodeNamespaceCatalogOwner(owner datastore.ProductVariantNamespaceOperation) (string, error) {
	if owner.Epoch <= 0 || !validNamespaceCatalogMutation(owner.Kind) || owner.Source.Validate() != nil {
		return "", datastore.ErrInvalidArgument
	}
	for _, value := range []string{owner.OperationID, owner.Source.NamespaceUID, owner.Source.Identity.UID,
		owner.Source.RevocationFence, owner.ReservationWriteFence} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return "", datastore.ErrInvalidArgument
		}
	}
	if owner.ReservationWriteFence == owner.Source.BeforeWriteFence ||
		owner.ReservationWriteFence == owner.Source.RevocationFence {
		return "", datastore.ErrInvalidArgument
	}
	switch owner.Phase {
	case datastore.ProductVariantNamespacePreparing, datastore.ProductVariantNamespaceCoordinating, datastore.ProductVariantNamespaceRecovering,
		datastore.ProductVariantNamespaceClosed:
	default:
		return "", datastore.ErrInvalidArgument
	}
	if owner.InitialCreate != nil {
		if err := validateProductVariantInitialCreatePermission(owner); err != nil {
			return "", err
		}
	}
	version := 1
	if owner.RelationPermission != nil {
		if validateProductVariantUnstartedRelation(owner.RelationPermission) != nil ||
			owner.RelationPermission.Key.NamespaceUID != owner.Source.NamespaceUID {
			return "", datastore.ErrInvalidArgument
		}
		version = 2
	}
	if claim := owner.SKUClaimPermission; claim != nil {
		claimOwner := productVariantClaimOwner{OperationID: claim.OperationID, WriteFence: claim.WriteFence}
		if owner.Kind != datastore.ProductVariantMutationUpdate || claim.NamespaceUID != owner.Source.NamespaceUID ||
			claim.VariantUID != owner.Source.Identity.UID || !claim.CreationTimestamp.Equal(owner.Source.CreationTimestamp) ||
			claim.OperationID != owner.OperationID || claim.WriteFence != owner.ReservationWriteFence ||
			!validProductVariantClaimReleaseValue(claim.SKU, claimOwner) ||
			len(claim.SKU)+len(claim.OperationID)+len(claim.WriteFence) > datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
			return "", datastore.ErrInvalidArgument
		}
		version = 3
	}
	if before := owner.SKUClaimBefore; before != nil {
		claim := owner.SKUClaimPermission
		if claim == nil || before.NamespaceUID != claim.NamespaceUID || before.SKU != claim.SKU ||
			before.WriteFence == "" || before.CreationTimestamp.IsZero() ||
			!before.CreationTimestamp.Equal(before.CreationTimestamp.UTC().Truncate(time.Millisecond)) ||
			!validProductVariantClaimReleaseValue(before.SKU, productVariantClaimOwner{OperationID: before.OperationID, WriteFence: before.WriteFence}) ||
			len(before.SKU)+len(before.OperationID)+len(before.WriteFence) > datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) ||
			(before.VariantUID == claim.VariantUID && before.CreationTimestamp.Equal(claim.CreationTimestamp) &&
				before.OperationID == claim.OperationID && before.WriteFence == claim.WriteFence) {
			return "", datastore.ErrInvalidArgument
		}
		for _, value := range []string{before.VariantUID, before.OperationID} {
			id, err := uuid.Parse(value)
			if err != nil || id == uuid.Nil || id.String() != value {
				return "", datastore.ErrInvalidArgument
			}
		}
		version = 4
	}
	if owner.MutationPermission != nil {
		if _, err := encodeNamespaceCatalogMutation(owner, *owner.MutationPermission); err != nil {
			return "", datastore.ErrInvalidArgument
		}
		version = 5
	}
	if clock := owner.SourceClockPermission; clock != nil {
		if owner.MutationPermission == nil || clock.Namespace != owner.Source.Identity.Namespace ||
			validateProductVariantSourceClockPermission(*clock) != nil ||
			clock.Epoch == owner.ReservationWriteFence || clock.RevocationEpoch == owner.ReservationWriteFence {
			return "", datastore.ErrInvalidArgument
		}
		version = 6
	}
	if permission := owner.TargetPermission; permission != nil {
		if owner.SourceClockPermission == nil || validateProductVariantTranslationTargetPermission(*permission) != nil ||
			permission.Target.NamespaceUID != owner.Source.NamespaceUID || permission.Target.Name != owner.Source.Identity.Name ||
			permission.RevocationToken == owner.ReservationWriteFence ||
			(permission.Before != nil && permission.Before.Token == owner.ReservationWriteFence) {
			return "", datastore.ErrInvalidArgument
		}
		if before := permission.Before; before != nil && before.Evidence != nil {
			if before.Evidence.UID != owner.Source.Identity.UID || before.Evidence.Namespace != owner.Source.Identity.Namespace ||
				(!before.CreationTimestamp.IsZero() && !before.CreationTimestamp.Equal(owner.Source.CreationTimestamp)) {
				return "", datastore.ErrInvalidArgument
			}
		}
		version = 7
	}
	if owner.TargetWritePermission != nil {
		if validateNamespaceCatalogTargetWrite(owner) != nil {
			return "", datastore.ErrInvalidArgument
		}
		version = 8
	}
	if progress := owner.RetiredOwnerCleanup; progress != nil {
		if !productVariantNamespaceRemovalAbortRecovery(owner) ||
			(owner.Phase != datastore.ProductVariantNamespaceCoordinating && owner.Phase != datastore.ProductVariantNamespaceClosed) ||
			!validProductVariantCombinationHash(progress.Digest) || progress.Next <= 0 || progress.Next > translation.MaxDocumentBytes ||
			progress.Verified < 0 || progress.Verified > progress.Next {
			return "", datastore.ErrInvalidArgument
		}
		version = 9
	}
	if owner.InitialCreate == nil && (owner.SourceGeneration < 0 || (owner.SourceGeneration > 0 && owner.TargetWritePermission == nil)) {
		return "", datastore.ErrInvalidArgument
	}
	if owner.InitialCreate != nil && ((owner.TargetWritePermission == nil && owner.SourceGeneration != 0) ||
		(owner.TargetWritePermission != nil && owner.SourceGeneration != owner.InitialCreate.Candidate.Generation)) {
		return "", datastore.ErrInvalidArgument
	}
	if owner.SourceGeneration > 0 {
		version = 10
	}
	if claim := owner.CombinationClaimPermission; claim != nil {
		// UPDATE carries a claim only to acquire a bound source's first combination.
		if (owner.Kind != datastore.ProductVariantMutationAttach && owner.Kind != datastore.ProductVariantMutationUpdate &&
			!(owner.Kind == datastore.ProductVariantMutationCreate && owner.InitialCreate != nil)) || owner.RelationPermission == nil ||
			validateProductVariantCombinationClaimPermission(*claim) != nil ||
			claim.NamespaceUID != owner.Source.NamespaceUID || claim.ProductUID != owner.RelationPermission.Key.ProductUID ||
			claim.VariantUID != owner.Source.Identity.UID || !claim.CreationTimestamp.Equal(owner.Source.CreationTimestamp) ||
			claim.OperationID != owner.OperationID || claim.WriteFence != owner.ReservationWriteFence ||
			(owner.TargetWritePermission != nil && owner.SourceGeneration == 0) {
			return "", datastore.ErrInvalidArgument
		}
		version = 11
	}
	if before := owner.CombinationClaimBefore; before != nil {
		claim := owner.CombinationClaimPermission
		if claim == nil || validateProductVariantCombinationClaimPermission(*before) != nil ||
			before.NamespaceUID != claim.NamespaceUID || before.ProductUID != claim.ProductUID ||
			before.Hash != claim.Hash || !bytes.Equal(before.CanonicalBytes, claim.CanonicalBytes) ||
			!before.CreationTimestamp.Equal(before.CreationTimestamp.UTC().Truncate(time.Millisecond)) ||
			(before.VariantUID == claim.VariantUID && before.CreationTimestamp.Equal(claim.CreationTimestamp) &&
				before.OperationID == claim.OperationID && before.WriteFence == claim.WriteFence) {
			return "", datastore.ErrInvalidArgument
		}
	}
	if progress := owner.OwnerPublication; progress != nil {
		if (!productVariantNamespaceAttachmentRecovery(owner) && owner.Kind != datastore.ProductVariantMutationCreate) ||
			(owner.InitialCreate == nil && owner.SourceGeneration <= 0) ||
			(owner.Phase != datastore.ProductVariantNamespaceCoordinating && owner.Phase != datastore.ProductVariantNamespaceClosed &&
				!productVariantNamespaceRecoveringInitialCreate(owner)) ||
			!validProductVariantCombinationHash(progress.Digest) || progress.Next <= 0 || progress.Next > translation.MaxDocumentBytes ||
			progress.Verified < 0 || progress.Verified > progress.Next {
			return "", datastore.ErrInvalidArgument
		}
		version = 12
		if progress.Verified > 0 {
			version = 13
		}
	}
	if progress := owner.RetiredOwnerCleanup; progress != nil && progress.Verified > 0 {
		version = 14
	}
	if owner.Kind == datastore.ProductVariantMutationCreate {
		if owner.RelationPermission != nil {
			if owner.InitialCreate == nil {
				return "", datastore.ErrInvalidArgument
			}
			bound, err := datastore.ProductVariantBoundProductUID(owner.InitialCreate.Candidate.OwnerReferences)
			if err != nil || bound != owner.RelationPermission.Key.ProductUID {
				return "", datastore.ErrInvalidArgument
			}
		}
		if (version != 1 && version != 5 && version != 6 && version != 7 && version != 10 && version != 12 && version != 13 &&
			!((version == 2 || version == 8 || version == 11) && owner.InitialCreate != nil)) ||
			owner.Source.BeforeWriteFence != "" ||
			(owner.Phase == datastore.ProductVariantNamespaceCoordinating && owner.TargetWritePermission == nil) {
			return "", datastore.ErrInvalidArgument
		}
		if owner.InitialCreate == nil && owner.TargetWritePermission != nil && owner.SourceGeneration != 1 {
			return "", datastore.ErrInvalidArgument
		}
		if permission := owner.TargetPermission; permission != nil &&
			(permission.Target.APIVersion != "catalog.gitstore.dev/v1beta1" ||
				(permission.Before != nil && permission.Before.Evidence != nil)) {
			return "", datastore.ErrInvalidArgument
		}
		version = 15
		if owner.MutationPermission != nil {
			version = 16
		}
		if owner.SourceClockPermission != nil {
			version = 17
		}
		if owner.TargetPermission != nil {
			version = 18
		}
		if owner.TargetWritePermission != nil {
			version = 19
		}
		if owner.OwnerPublication != nil {
			version = 20
			if owner.OwnerPublication.Verified > 0 {
				version = 21
			}
		}
		if owner.InitialCreate != nil {
			if err := validateProductVariantInitialCreatePermission(owner); err != nil {
				return "", err
			}
			version += 7
		}
	} else if owner.InitialCreate != nil {
		return "", datastore.ErrInvalidArgument
	}
	if owner.Retirement != nil {
		if err := validateProductVariantRetirementPermission(owner); err != nil {
			return "", err
		}
		version += 28
	}
	raw, err := json.Marshal(namespaceCatalogOwnerRecord{Version: version, Operation: owner})
	if err != nil || len(raw) > datastore.MaxProductVariantIntentBytes {
		return "", datastore.ErrInvalidArgument
	}
	return string(raw), nil
}

func decodeNamespaceCatalogOwner(raw string) (datastore.ProductVariantNamespaceOperation, error) {
	var record namespaceCatalogOwnerRecord
	if len(raw) == 0 || len(raw) > datastore.MaxProductVariantIntentBytes || !json.Valid([]byte(raw)) {
		return record.Operation, datastore.ErrRepairRequired
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil || record.Version < 1 || record.Version > 42 {
		return record.Operation, datastore.ErrRepairRequired
	}
	retirementVersion := record.Version > 28
	if retirementVersion != (record.Operation.Retirement != nil) {
		return record.Operation, datastore.ErrRepairRequired
	}
	if retirementVersion {
		record.Version -= 28
	}
	initialVersion := record.Version >= 22
	if initialVersion != (record.Operation.InitialCreate != nil) {
		return record.Operation, datastore.ErrRepairRequired
	}
	if initialVersion {
		record.Version -= 7
	}
	if (record.Version >= 15) != (record.Operation.Kind == datastore.ProductVariantMutationCreate) ||
		(record.Version >= 15 && (record.Version >= 16) != (record.Operation.MutationPermission != nil)) ||
		(record.Version >= 15 && (record.Version >= 17) != (record.Operation.SourceClockPermission != nil)) ||
		(record.Version >= 15 && (record.Version >= 18) != (record.Operation.TargetPermission != nil)) ||
		(record.Version >= 15 && (record.Version >= 19) != (record.Operation.TargetWritePermission != nil)) ||
		(record.Version < 12 && (record.Version == 11) != (record.Operation.CombinationClaimPermission != nil)) ||
		(record.Version == 12 || record.Version == 13 || record.Version == 20 || record.Version == 21) != (record.Operation.OwnerPublication != nil) ||
		(record.Version == 14) != (record.Operation.RetiredOwnerCleanup != nil && record.Operation.RetiredOwnerCleanup.Verified > 0) ||
		((record.Version == 13 || record.Version == 21) && record.Operation.OwnerPublication.Verified == 0) ||
		((record.Version == 12 || record.Version == 20) && record.Operation.OwnerPublication.Verified != 0) {
		return record.Operation, datastore.ErrRepairRequired
	}
	if record.Version < 11 && ((record.Version >= 5) != (record.Operation.MutationPermission != nil) ||
		(record.Version >= 6) != (record.Operation.SourceClockPermission != nil) ||
		(record.Version >= 7) != (record.Operation.TargetPermission != nil) ||
		(record.Version >= 8) != (record.Operation.TargetWritePermission != nil) ||
		(record.Version < 9 && record.Operation.RetiredOwnerCleanup != nil) ||
		(record.Version == 9 && record.Operation.RetiredOwnerCleanup == nil) ||
		(record.Version == 10) != (record.Operation.SourceGeneration > 0) ||
		(record.Version < 5 && (record.Version >= 3) != (record.Operation.SKUClaimPermission != nil)) ||
		(record.Version < 5 && (record.Version == 4) != (record.Operation.SKUClaimBefore != nil)) ||
		(record.Version < 3 && (record.Version == 1) != (record.Operation.RelationPermission == nil))) {
		return record.Operation, datastore.ErrRepairRequired
	}
	if permission := record.Operation.RelationPermission; permission != nil && bytes.Equal(permission.Intent, []byte("null")) {
		permission.Intent = nil
	}
	if _, err := encodeNamespaceCatalogOwner(record.Operation); err != nil {
		return record.Operation, datastore.ErrRepairRequired
	}
	return record.Operation, nil
}

func encodeNamespaceCatalogMutation(owner datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantMutationIntent) (json.RawMessage, error) {
	if intent.OperationID != owner.OperationID || intent.Kind != owner.Kind || intent.Identity != owner.Source.Identity {
		return nil, datastore.ErrInvalidArgument
	}
	if owner.Kind == datastore.ProductVariantMutationCreate {
		if owner.SKUClaimPermission != nil {
			return nil, datastore.ErrInvalidArgument
		}
		if intent.NextResourceVersion != owner.Source.ResourceVersion {
			return nil, datastore.ErrInvalidArgument
		}
		if head := owner.RelationPermission; head != nil {
			if intent.ParentUID != head.Key.ProductUID || intent.ParentEpoch != head.Epoch+1 {
				return nil, datastore.ErrInvalidArgument
			}
		} else if intent.ParentUID != "" || intent.ParentEpoch != 0 {
			return nil, datastore.ErrInvalidArgument
		}
		if claim := owner.CombinationClaimPermission; claim != nil {
			if len(intent.NewClaimKeys) != 1 || intent.NewClaimKeys[0] != "combination:"+claim.Hash {
				return nil, datastore.ErrInvalidArgument
			}
		} else if len(intent.NewClaimKeys) != 0 {
			return nil, datastore.ErrInvalidArgument
		}
		raw, err := json.Marshal(intent)
		if err != nil {
			return nil, err
		}
		if _, err := datastore.DecodeProductVariantMutationIntent(raw); err != nil {
			return nil, datastore.ErrInvalidArgument
		}
		return raw, nil
	}
	if intent.ExpectedResourceVersion != owner.Source.ResourceVersion {
		return nil, datastore.ErrInvalidArgument
	}
	if head := owner.RelationPermission; head != nil {
		if intent.ParentUID != head.Key.ProductUID || intent.ParentEpoch != head.Epoch+1 {
			return nil, datastore.ErrInvalidArgument
		}
	} else if intent.ParentUID != "" || intent.ParentEpoch != 0 {
		return nil, datastore.ErrProjectionNotReady
	}
	if claim := owner.CombinationClaimPermission; claim != nil {
		if len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 1 || intent.NewClaimKeys[0] != "combination:"+claim.Hash {
			return nil, datastore.ErrInvalidArgument
		}
	} else if claim := owner.SKUClaimPermission; claim != nil {
		if len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 1 || intent.NewClaimKeys[0] != "sku:"+claim.SKU {
			return nil, datastore.ErrInvalidArgument
		}
	} else if len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 0 {
		return nil, datastore.ErrProjectionNotReady
	}
	if owner.ReservationWriteFence == "" || owner.ReservationWriteFence == owner.Source.BeforeWriteFence {
		return nil, datastore.ErrInvalidArgument
	}
	return datastore.EncodeProductVariantMutationIntent(intent)
}

func matchNamespaceCatalogMutation(owner datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantMutationIntent) error {
	if owner.MutationPermission == nil {
		return nil
	}
	actual, err := encodeNamespaceCatalogMutation(owner, intent)
	if err != nil {
		return err
	}
	expected, err := json.Marshal(owner.MutationPermission)
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, expected) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantNamespacePreparationSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariant, error) {
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if _, err := s.readProductVariantSourceAuthority(ctx, operation.Source.Identity.Namespace, operation.Source.CreationTimestamp, operation.Source.Identity.UID); !errors.Is(err, datastore.ErrNotFound) {
			if err != nil {
				return nil, err
			}
			return nil, datastore.ErrConflict
		}
		return nil, nil
	}
	row, err := s.readProductVariantSource(ctx, operation.Source.Identity.Namespace, operation.Source.CreationTimestamp, operation.Source.Identity.UID)
	if err != nil {
		return nil, err
	}
	source, err := row.source()
	if err != nil {
		return nil, err
	}
	if source.Name != operation.Source.Identity.Name || !source.CreationTimestamp.Equal(operation.Source.CreationTimestamp) ||
		source.ResourceVersion != operation.Source.ResourceVersion || source.TranslationTargetSource.NamespaceUID != operation.Source.NamespaceUID ||
		source.WriteFence != operation.Source.BeforeWriteFence || len(source.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	return source, nil
}

// FreezeProductVariantNamespaceRetirement captures the live incarnation and
// its exact claim owners before handing out a removal grant.
func (s *scyllaDatastore) FreezeProductVariantNamespaceRetirement(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Kind != datastore.ProductVariantMutationRemove || operation.Phase != datastore.ProductVariantNamespacePreparing {
		return nil, datastore.ErrInvalidArgument
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.Retirement != nil {
		base := current
		base.Retirement = operation.Retirement
		previous, err := encodeNamespaceCatalogOwner(base)
		if err != nil || previous != raw {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if operation.Retirement != nil || *fence.OwnerOperation != raw {
		return nil, datastore.ErrConflict
	}
	source, err := s.readProductVariantNamespacePreparationSource(ctx, operation)
	if err != nil {
		return nil, err
	}
	if source.DeletionTimestamp == nil {
		return nil, datastore.ErrConflict
	}
	for _, finalizer := range source.Finalizers {
		if finalizer != datastore.ProductVariantForegroundDeletionFinalizer {
			return nil, datastore.ErrConflict
		}
	}
	row, err := s.readProductVariantSource(ctx, source.Namespace, source.CreationTimestamp, source.UID)
	if err != nil {
		return nil, err
	}
	receipt, err := s.readProductVariantUIDReceipt(ctx, row, false)
	if err != nil {
		return nil, err
	}
	if receipt == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	blocked, err := s.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{
		Namespace: source.Namespace, RepositoryID: source.RepositoryID,
	}, source.UID)
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, datastore.ErrConflict
	}
	readClaim := func(value string, sku bool) (*datastore.ProductVariantExistingClaimPermission, error) {
		claim, err := s.readProductVariantClaimOwner(ctx, operation.Source.NamespaceUID, value, sku)
		if err != nil {
			return nil, err
		}
		if claim.Closed || !claim.Owned || claim.VariantUID != source.UID ||
			!claim.CreationTimestamp.Equal(source.CreationTimestamp) || claim.DiscoveryBucket == nil ||
			*claim.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(source.UID)) {
			return nil, datastore.ErrConflict
		}
		return &datastore.ProductVariantExistingClaimPermission{Value: value, VariantUID: claim.VariantUID,
			CreationTimestamp: claim.CreationTimestamp, OperationID: claim.OperationID, WriteFence: claim.WriteFence}, nil
	}
	name, err := readClaim(source.Name, false)
	if err != nil {
		return nil, err
	}
	frozen := *source
	frozen.TranslationTargetSource = datastore.TranslationTargetSourceIdentity{}
	frozen.WriteFence = ""
	frozen.MutationIntent = nil
	permission := &datastore.ProductVariantRetirementPermission{Source: &frozen, SourceTranslation: source.TranslationTargetSource,
		SourceProof: row.TranslationSourceIdentity, Name: *name}
	if source.SKU != "" {
		permission.SKU, err = readClaim(source.SKU, true)
		if err != nil {
			return nil, err
		}
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if (bound == "") != (operation.RelationPermission == nil) ||
		(bound != "" && operation.RelationPermission.Key.ProductUID != bound) {
		return nil, datastore.ErrConflict
	}
	if row.CombinationHash != nil && *row.CombinationHash != "" {
		if bound == "" {
			return nil, datastore.ErrRepairRequired
		}
		claim, err := s.readProductVariantCombinationSlot(ctx, operation.Source.NamespaceUID, bound, *row.CombinationHash)
		if err != nil {
			return nil, err
		}
		if claim.Owner.Closed || !claim.Owner.Owned || claim.Owner.VariantUID != source.UID ||
			!claim.Owner.CreationTimestamp.Equal(source.CreationTimestamp) {
			return nil, datastore.ErrConflict
		}
		permission.Combination = &datastore.ProductVariantCombinationClaimEvidence{
			NamespaceUID: operation.Source.NamespaceUID, ProductUID: bound, Hash: *row.CombinationHash,
			VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp, OperationID: claim.Owner.OperationID,
			WriteFence: claim.Owner.WriteFence, CanonicalBytes: bytes.Clone(claim.CanonicalBytes),
		}
	}
	next := operation
	next.Retirement = permission
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(after, mustParseUUID(operation.Source.NamespaceUID), operation.Epoch, int64(1), raw).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze ProductVariant retirement: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func (s *scyllaDatastore) BindProductVariantNamespaceRetirementRelation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if operation.Kind != datastore.ProductVariantMutationRemove || operation.Phase != datastore.ProductVariantNamespaceCoordinating ||
		operation.Retirement == nil || operation.MutationPermission == nil {
		return datastore.ErrInvalidArgument
	}
	row, source, err := s.readProductVariantNamespaceSource(ctx, operation)
	if err != nil {
		return err
	}
	if err := matchProductVariantRetirementSource(operation, row, source); err != nil {
		return fmt.Errorf("scylla: qualify frozen retirement source: %w", err)
	}
	if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, false); err != nil {
		return fmt.Errorf("scylla: qualify pending retirement source: %w", err)
	}
	if operation.RelationPermission == nil {
		return nil
	}
	if _, err := s.readProductVariantRelationParent(ctx, source.Namespace, source.ProductRefName,
		operation.RelationPermission.Key, operation.RelationPermission.ResourceVersion, true); err != nil {
		return err
	}
	return s.bindProductVariantRelationSource(ctx, operation.RelationPermission.Key,
		operation.MutationPermission.ParentEpoch, operation.OperationID)
}

// PublishProductVariantNamespaceRetirement consumes the frozen source token;
// every other guard remains held until recovery settles it.
func (s *scyllaDatastore) PublishProductVariantNamespaceRetirement(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if operation.Kind != datastore.ProductVariantMutationRemove || operation.Phase != datastore.ProductVariantNamespaceCoordinating ||
		operation.Retirement == nil || operation.MutationPermission == nil || operation.SourceClockPermission == nil ||
		operation.TargetPermission == nil || operation.TargetWritePermission == nil {
		return datastore.ErrInvalidArgument
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer release()
	row, source, err := s.readProductVariantNamespaceSource(ctx, operation)
	if err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			_, _, committedErr := s.readProductVariantNamespaceCommittedSource(ctx, operation)
			return committedErr
		}
		return fmt.Errorf("scylla: load retirement source: %w", err)
	}
	if err := matchProductVariantRetirementSource(operation, row, source); err != nil {
		return fmt.Errorf("scylla: qualify frozen retirement source: %w", err)
	}
	if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, false); err != nil {
		return fmt.Errorf("scylla: qualify pending retirement source: %w", err)
	}
	if err := s.qualifyProductVariantRetirementClaims(ctx, operation); err != nil {
		return fmt.Errorf("scylla: qualify retirement claims: %w", err)
	}
	receipt, err := s.readProductVariantUIDReceipt(ctx, row, false)
	if err != nil {
		return err
	}
	if receipt == nil {
		return datastore.ErrProjectionNotReady
	}
	if err := s.BindProductVariantNamespaceRetirementRelation(ctx, operation); err != nil {
		return fmt.Errorf("scylla: bind retirement relation: %w", err)
	}
	if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, true); err != nil {
		return fmt.Errorf("scylla: qualify bound retirement source: %w", err)
	}
	blocked, err := s.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{
		Namespace: source.Namespace, RepositoryID: source.RepositoryID,
	}, source.UID)
	if err != nil {
		return err
	}
	if blocked {
		return fmt.Errorf("scylla: retirement has blocking dependents: %w", datastore.ErrConflict)
	}
	clockOwner, err := encodeProductVariantNamespaceSourceClock(operation, row)
	if err != nil {
		return err
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, source.Namespace, false)
	if err != nil {
		return err
	}
	if clock.Owner != clockOwner || clock.Epoch != operation.ReservationWriteFence ||
		clock.CoverageEpoch != operation.SourceClockPermission.CoverageEpoch {
		return fmt.Errorf("scylla: qualify retirement clock: %w", datastore.ErrConflict)
	}
	target, err := s.GetTranslationTargetFence(ctx, operation.TargetPermission.Target)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(target, operation.TargetWritePermission) {
		return fmt.Errorf("scylla: qualify retirement target: %w", datastore.ErrConflict)
	}
	pending, closed, err := s.readTranslationTargetPendingRecord(ctx, operation.OperationID, true)
	if err != nil {
		return err
	}
	expected := ""
	if operation.TargetPermission.Before != nil {
		expected = operation.TargetPermission.Before.Token
	}
	if closed || pending.Expected != expected || !reflect.DeepEqual(&pending.Fence, operation.TargetWritePermission) {
		return fmt.Errorf("scylla: qualify retirement target pending: %w", datastore.ErrConflict)
	}
	if err := s.mutations.injector.Inject("publish-owned-variant-retirement", failureBefore); err != nil {
		return err
	}
	var retired any
	if row.TranslationRetired != nil {
		retired = *row.TranslationRetired
	}
	applied, err := s.session.Query(`UPDATE product_variants_by_key
		SET translation_retired=true,namespace_bucket=null,global_bucket=null,parent_name_bucket=null,
		parent_uid_bucket=null,pending_bucket=null,write_fence=?,mutation_intent=null
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF resource_version=? AND translation_retired=? AND translation_source_identity=? AND write_fence=? AND mutation_intent=?`, nil).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(operation.Source.RevocationFence, source.Namespace, source.CreationTimestamp, mustParseUUID(source.UID),
			source.ResourceVersion, retired, operation.Retirement.SourceProof, operation.ReservationWriteFence, string(source.MutationIntent)).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: publish ProductVariant retirement: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	return s.mutations.injector.Inject("publish-owned-variant-retirement", failureAfter)
}

func (s *scyllaDatastore) FreezeProductVariantNamespaceMutation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantMutationIntent) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespacePreparing {
		return nil, datastore.ErrInvalidArgument
	}
	before, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	mutation, err := encodeNamespaceCatalogMutation(operation, intent)
	if err != nil {
		return nil, err
	}
	saved, err := datastore.DecodeProductVariantMutationIntent(mutation)
	if err != nil {
		return nil, err
	}
	next := operation
	next.MutationPermission = &saved
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.MutationPermission != nil {
		base := current
		base.MutationPermission = operation.MutationPermission
		raw, err := encodeNamespaceCatalogOwner(base)
		if err != nil || raw != before {
			return nil, datastore.ErrConflict
		}
		if err := matchNamespaceCatalogMutation(current, intent); err != nil {
			return nil, err
		}
		return &current, nil
	}
	if operation.MutationPermission != nil || *fence.OwnerOperation != before {
		return nil, datastore.ErrConflict
	}
	source, err := s.readProductVariantNamespacePreparationSource(ctx, operation)
	if err != nil {
		return nil, err
	}
	if source != nil && operation.RelationPermission == nil {
		bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
		if err != nil {
			return nil, err
		}
		if bound != "" {
			return nil, datastore.ErrProjectionNotReady
		}
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(after, mustParseUUID(operation.Source.NamespaceUID), operation.Epoch, int64(1), before).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze Namespace mutation permission: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func (s *scyllaDatastore) FreezeProductVariantNamespaceSourceClock(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespacePreparing || operation.MutationPermission == nil {
		return nil, datastore.ErrInvalidArgument
	}
	before, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.SourceClockPermission != nil {
		base := current
		base.SourceClockPermission = operation.SourceClockPermission
		raw, err := encodeNamespaceCatalogOwner(base)
		if err != nil || raw != before {
			return nil, datastore.ErrConflict
		}
		if operation.SourceClockPermission != nil && *operation.SourceClockPermission != *current.SourceClockPermission {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if operation.SourceClockPermission != nil || *fence.OwnerOperation != before {
		return nil, datastore.ErrConflict
	}
	if _, err := s.readProductVariantNamespacePreparationSource(ctx, operation); err != nil {
		return nil, err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, operation.Source.Identity.Namespace)
	if err != nil {
		return nil, err
	}
	if clock.Owner != "" {
		return nil, datastore.ErrConflict
	}
	next := operation
	next.SourceClockPermission = &datastore.ProductVariantSourceClockPermission{
		Namespace: operation.Source.Identity.Namespace, Epoch: clock.Epoch, CoverageEpoch: clock.CoverageEpoch, RevocationEpoch: uuid.NewString(),
	}
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(after, mustParseUUID(operation.Source.NamespaceUID), operation.Epoch, int64(1), before).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze Namespace source-clock permission: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func (s *scyllaDatastore) FreezeProductVariantNamespaceTarget(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespacePreparing || operation.SourceClockPermission == nil {
		return nil, datastore.ErrInvalidArgument
	}
	before, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.TargetPermission != nil {
		base := current
		base.TargetPermission = operation.TargetPermission
		raw, err := encodeNamespaceCatalogOwner(base)
		if err != nil || raw != before ||
			(operation.TargetPermission != nil && !reflect.DeepEqual(operation.TargetPermission, current.TargetPermission)) {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if operation.TargetPermission != nil || *fence.OwnerOperation != before {
		return nil, datastore.ErrConflict
	}
	source, err := s.readProductVariantNamespacePreparationSource(ctx, operation)
	if err != nil {
		return nil, err
	}
	if source != nil && source.Kind != "ProductVariant" {
		return nil, datastore.ErrRepairRequired
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, operation.Source.Identity.Namespace, false)
	if err != nil {
		return nil, err
	}
	if clock.Owner != "" || clock.Epoch != operation.SourceClockPermission.Epoch || clock.CoverageEpoch != operation.SourceClockPermission.CoverageEpoch {
		return nil, datastore.ErrConflict
	}
	target := datastore.TranslationTargetKey{NamespaceUID: operation.Source.NamespaceUID, APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Name: operation.Source.Identity.Name}
	if source != nil {
		target.APIVersion = source.APIVersion
	}
	captured, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	if captured != nil && (captured.Phase != datastore.TranslationTargetStable ||
		(captured.Evidence != nil && (source == nil || captured.Evidence.UID != source.UID || captured.Evidence.Namespace != source.Namespace ||
			(!captured.CreationTimestamp.IsZero() && !captured.CreationTimestamp.Equal(source.CreationTimestamp))))) {
		return nil, datastore.ErrConflict
	}
	next := operation
	next.TargetPermission = &datastore.ProductVariantTranslationTargetPermission{Target: target, Before: captured, RevocationToken: uuid.NewString()}
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(after, mustParseUUID(operation.Source.NamespaceUID), operation.Epoch, int64(1), before).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze Namespace target permission: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func validateNamespaceCatalogTargetWrite(owner datastore.ProductVariantNamespaceOperation) error {
	permission, next := owner.TargetPermission, owner.TargetWritePermission
	if permission == nil || next == nil || next.Intent == nil || next.Target != permission.Target ||
		next.Phase != datastore.TranslationTargetUpdating || next.Token == permission.RevocationToken ||
		(permission.Before != nil && next.Token == permission.Before.Token) ||
		next.Token == owner.ReservationWriteFence || validateNamespaceCatalogTargetIntent(owner, *next.Intent) != nil {
		return datastore.ErrInvalidArgument
	}
	token, err := uuid.Parse(next.Token)
	if err != nil || token == uuid.Nil || token.String() != next.Token {
		return datastore.ErrInvalidArgument
	}
	var proof translationTargetSourceProof
	decoder := json.NewDecoder(strings.NewReader(next.Intent.SourceProof))
	decoder.DisallowUnknownFields()
	if !json.Valid([]byte(next.Intent.SourceProof)) || decoder.Decode(&proof) != nil ||
		proof.Namespace != owner.Source.Identity.Namespace ||
		(proof.PreviousIdentity == nil) != (owner.Kind == datastore.ProductVariantMutationCreate) {
		return datastore.ErrInvalidArgument
	}
	if proof.PreviousIdentity != nil {
		var previous translationTargetSourceRecord
		decoder = json.NewDecoder(strings.NewReader(*proof.PreviousIdentity))
		decoder.DisallowUnknownFields()
		if !json.Valid([]byte(*proof.PreviousIdentity)) || decoder.Decode(&previous) != nil ||
			previous.NamespaceUID != owner.Source.NamespaceUID {
			return datastore.ErrInvalidArgument
		}
	}
	planned, err := planNamespaceCatalogTargetWrite(owner, *next.Intent)
	if err != nil {
		return datastore.ErrInvalidArgument
	}
	planned.Token = next.Token
	if !reflect.DeepEqual(planned, next) {
		return datastore.ErrInvalidArgument
	}
	return nil
}

func validateNamespaceCatalogTargetIntent(owner datastore.ProductVariantNamespaceOperation, intent datastore.TranslationTargetWriteIntent) error {
	previousUID, expectedVersion := owner.Source.Identity.UID, owner.Source.ResourceVersion
	creating := owner.Kind == datastore.ProductVariantMutationCreate
	if creating {
		previousUID, expectedVersion = "", ""
		if intent.Invalidating || intent.Backfilling {
			return datastore.ErrInvalidArgument
		}
	}
	if owner.TargetPermission == nil || owner.MutationPermission == nil || owner.SourceClockPermission == nil ||
		intent.ID != owner.OperationID || intent.PreviousUID != previousUID ||
		intent.ExpectedResourceVersion != expectedVersion || !intent.CreationTimestamp.Equal(owner.Source.CreationTimestamp) ||
		intent.Deleting != (owner.Kind == datastore.ProductVariantMutationRemove) {
		return datastore.ErrInvalidArgument
	}
	if (intent.Deleting && intent.NextUID != "") || (!intent.Deleting && intent.NextUID != owner.Source.Identity.UID) {
		return datastore.ErrInvalidArgument
	}
	empty := owner.TargetPermission.Before == nil || owner.TargetPermission.Before.Evidence == nil
	if intent.Backfilling != (empty && !creating && !intent.Deleting && !intent.Invalidating) {
		return datastore.ErrInvalidArgument
	}
	if intent.SourceProof == "" {
		intent.SourceProof = "{}"
	}
	_, err := planNamespaceCatalogTargetWrite(owner, intent)
	return err
}

func planNamespaceCatalogTargetWrite(owner datastore.ProductVariantNamespaceOperation, intent datastore.TranslationTargetWriteIntent) (*datastore.TranslationTargetFence, error) {
	permission := owner.TargetPermission
	expected := ""
	if permission.Before != nil {
		expected = permission.Before.Token
	}
	next, err := datastore.PlanTranslationTargetWrite(permission.Before, permission.Target, intent, expected)
	if !errors.Is(err, datastore.ErrConflict) || owner.Kind != datastore.ProductVariantMutationRemove || !intent.Deleting ||
		permission.Before == nil || permission.Before.Phase != datastore.TranslationTargetStable || permission.Before.Evidence != nil {
		return next, err
	}
	// Namespace ownership binds the deleting source separately from the empty
	// target. Retain its exact before image for source-fenced cancellation.
	next, err = datastore.PlanTranslationTargetWrite(nil, permission.Target, intent, "")
	if err != nil {
		return nil, err
	}
	next.CreationTimestamp = permission.Before.CreationTimestamp
	return next, nil
}

func (s *scyllaDatastore) FreezeProductVariantNamespaceTargetWrite(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, intent datastore.TranslationTargetWriteIntent) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespacePreparing {
		return nil, datastore.ErrInvalidArgument
	}
	intent.CreationTimestamp = intent.CreationTimestamp.UTC().Truncate(time.Millisecond)
	if err := validateNamespaceCatalogTargetIntent(operation, intent); err != nil {
		return nil, err
	}
	before, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.TargetWritePermission != nil {
		base := current
		base.TargetWritePermission = operation.TargetWritePermission
		if operation.TargetWritePermission == nil {
			base.SourceGeneration = 0
		}
		raw, err := encodeNamespaceCatalogOwner(base)
		if intent.SourceProof == "" {
			intent.SourceProof = current.TargetWritePermission.Intent.SourceProof
		}
		if err != nil || raw != before || intent != *current.TargetWritePermission.Intent ||
			(operation.TargetWritePermission != nil && !reflect.DeepEqual(operation.TargetWritePermission, current.TargetWritePermission)) {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if operation.TargetWritePermission != nil || *fence.OwnerOperation != before {
		return nil, datastore.ErrConflict
	}
	var row *productVariantSourceRow
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if _, err := s.readProductVariantNamespacePreparationSource(ctx, operation); err != nil {
			return nil, err
		}
	} else {
		row, err = s.readProductVariantSource(ctx, operation.Source.Identity.Namespace, operation.Source.CreationTimestamp, operation.Source.Identity.UID)
		if err != nil {
			return nil, err
		}
		source, err := row.source()
		if err != nil {
			return nil, err
		}
		if row.Kind != "ProductVariant" {
			return nil, datastore.ErrRepairRequired
		}
		if source.Name != operation.Source.Identity.Name || source.ResourceVersion != operation.Source.ResourceVersion ||
			!source.CreationTimestamp.Equal(operation.Source.CreationTimestamp) || source.TranslationTargetSource.NamespaceUID != operation.Source.NamespaceUID ||
			source.WriteFence != operation.Source.BeforeWriteFence || len(source.MutationIntent) != 0 {
			return nil, datastore.ErrConflict
		}
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, operation.Source.Identity.Namespace, false)
	if err != nil {
		return nil, err
	}
	if clock.Owner != "" || clock.Epoch != operation.SourceClockPermission.Epoch || clock.CoverageEpoch != operation.SourceClockPermission.CoverageEpoch {
		return nil, datastore.ErrConflict
	}
	permission := operation.TargetPermission
	actual, err := s.GetTranslationTargetFence(ctx, permission.Target)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	if !reflect.DeepEqual(actual, permission.Before) {
		return nil, datastore.ErrConflict
	}
	sourceProof := translationTargetSourceProof{Namespace: operation.Source.Identity.Namespace}
	if row != nil {
		previous := row.TranslationSourceIdentity
		sourceProof.PreviousIdentity = &previous
	}
	proof, err := json.Marshal(sourceProof)
	if err != nil {
		return nil, err
	}
	if intent.SourceProof != "" && intent.SourceProof != string(proof) {
		return nil, datastore.ErrConflict
	}
	intent.SourceProof = string(proof)
	planned, err := planNamespaceCatalogTargetWrite(operation, intent)
	if err != nil {
		return nil, err
	}
	next := operation
	next.TargetWritePermission = planned
	next.SourceGeneration = 1
	if operation.InitialCreate != nil {
		next.SourceGeneration = operation.InitialCreate.Candidate.Generation
	}
	if row != nil {
		if row.Generation <= 0 {
			return nil, datastore.ErrRepairRequired
		}
		next.SourceGeneration = row.Generation
	}
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(after, mustParseUUID(operation.Source.NamespaceUID), operation.Epoch, int64(1), before).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze Namespace target write permission: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func (s *scyllaDatastore) holdNamespaceProductVariantTarget(ctx context.Context, target datastore.TranslationTargetKey) error {
	if target.Kind != "ProductVariant" {
		return nil
	}
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(target.NamespaceUID))
	if errors.Is(err, gocql.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if fence.Pending == 0 || fence.OwnerOperation == nil || isNamespaceCatalogOrdinaryOwner(*fence.OwnerOperation) {
		return nil
	}
	owner, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return err
	}
	if owner.TargetPermission != nil && owner.TargetPermission.Target == target {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) ReserveProductVariantNamespaceTarget(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.TranslationTargetFence, error) {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	grant, err := s.prepareProductVariantNamespaceTarget(ctx, operation)
	if err != nil {
		return nil, err
	}
	return grant()
}

func (s *scyllaDatastore) prepareProductVariantNamespaceTarget(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (func() (*datastore.TranslationTargetFence, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.TargetPermission == nil || operation.TargetWritePermission == nil {
		return nil, datastore.ErrInvalidArgument
	}
	var row *productVariantSourceRow
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if err := s.validateProductVariantNamespaceInitialGrant(ctx, operation); err != nil {
			return nil, err
		}
	} else {
		var source *datastore.ProductVariant
		var err error
		row, source, err = s.readProductVariantNamespaceSource(ctx, operation)
		if err != nil {
			return nil, err
		}
		if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, true); err != nil {
			return nil, err
		}
	}
	if permission := operation.SKUClaimPermission; permission != nil {
		claim, err := s.readProductVariantClaimOwner(ctx, permission.NamespaceUID, permission.SKU, true)
		if err != nil {
			return nil, err
		}
		if !claim.Owned || claim.Closed || claim.VariantUID != permission.VariantUID ||
			!claim.CreationTimestamp.Equal(permission.CreationTimestamp) || claim.OperationID != permission.OperationID ||
			claim.WriteFence != permission.WriteFence {
			return nil, datastore.ErrConflict
		}
	}
	if permission := operation.CombinationClaimPermission; permission != nil {
		claim, err := s.readProductVariantCombination(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
		if err != nil {
			return nil, err
		}
		if !claim.Owner.Owned || claim.Owner.VariantUID != permission.VariantUID ||
			!claim.Owner.CreationTimestamp.Equal(permission.CreationTimestamp) ||
			claim.Owner.OperationID != permission.OperationID || claim.Owner.WriteFence != permission.WriteFence ||
			!bytes.Equal(claim.CanonicalBytes, permission.CanonicalBytes) {
			return nil, datastore.ErrConflict
		}
	}
	owner, err := encodeProductVariantNamespaceSourceClock(operation, row)
	if err != nil {
		return nil, err
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, operation.Source.Identity.Namespace, false)
	if err != nil {
		return nil, err
	}
	if clock.Epoch != operation.ReservationWriteFence || clock.Owner != owner ||
		clock.CoverageEpoch != operation.SourceClockPermission.CoverageEpoch {
		return nil, datastore.ErrConflict
	}
	sourceProof := translationTargetSourceProof{Namespace: operation.Source.Identity.Namespace}
	if row != nil {
		previous := row.TranslationSourceIdentity
		sourceProof.PreviousIdentity = &previous
	}
	proof, err := json.Marshal(sourceProof)
	if err != nil {
		return nil, err
	}
	next := datastore.CloneTranslationTargetFence(operation.TargetWritePermission)
	if next.Intent.SourceProof != string(proof) {
		return nil, datastore.ErrConflict
	}
	before := datastore.CloneTranslationTargetFence(operation.TargetPermission.Before)
	target := next.Target
	expected := ""
	if before != nil {
		expected = before.Token
	}
	current, cells, err := s.readTranslationTargetFence(ctx, target)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	begun := reflect.DeepEqual(current, next)
	if !begun && !reflect.DeepEqual(current, before) {
		return nil, datastore.ErrConflict
	}
	if begun {
		record, closed, err := s.readTranslationTargetPendingRecord(ctx, next.Intent.ID, true)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrRepairRequired
		}
		if err != nil {
			return nil, err
		}
		if closed || record.Expected != expected || !reflect.DeepEqual(&record.Fence, next) {
			return nil, datastore.ErrConflict
		}
	}
	prepared, err := s.prepareTranslationTargetPendingToken(ctx, next, expected, false)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(prepared, next) {
		return nil, datastore.ErrConflict
	}
	key, _ := datastore.TranslationTargetFenceID(target)
	raw, err := json.Marshal(next.Intent)
	if err != nil {
		return nil, err
	}
	return func() (*datastore.TranslationTargetFence, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.mutations.injector.Inject("reserve-target-head", failureBefore); err != nil {
			return nil, err
		}
		var applied bool
		var err error
		if before == nil {
			applied, err = s.translationIndexCAS(ctx,
				"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence,write_intent) VALUES (?,?,?,?,?,?,'UPDATING','null',?) IF NOT EXISTS",
				mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, next.Token, string(raw))
		} else {
			applied, err = s.translationIndexCAS(ctx,
				"UPDATE translation_target_fences_by_name SET fence_token=?,phase='UPDATING',write_intent=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
				next.Token, string(raw), mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
				cells.Name, cells.Token, cells.Phase, cells.Evidence, cells.Intent, cells.CreationTimestamp)
		}
		if err != nil {
			return nil, err
		}
		if applied {
			return datastore.CloneTranslationTargetFence(next), nil
		}
		actual, err := s.GetTranslationTargetFence(ctx, target)
		if err != nil {
			return nil, err
		}
		if reflect.DeepEqual(actual, next) {
			return actual, nil
		}
		return nil, datastore.ErrConflict
	}, nil
}

func (s *scyllaDatastore) validateProductVariantNamespaceTargetCleanup(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if operation.TargetPermission == nil || operation.TargetWritePermission == nil {
		return datastore.ErrInvalidArgument
	}
	if operation.Phase != datastore.ProductVariantNamespaceCoordinating && operation.Phase != datastore.ProductVariantNamespaceRecovering {
		return datastore.ErrInvalidArgument
	}
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if _, err := encodeNamespaceCatalogOwner(operation); err != nil {
			return err
		}
		if err := s.validateProductVariantNamespaceInitialSeal(ctx, operation); err != nil {
			return err
		}
		clock, err := s.loadTranslationTargetMutationClock(ctx, operation.Source.Identity.Namespace, false)
		if err != nil {
			return err
		}
		permission := *operation.SourceClockPermission
		if (clock.Owner == "" && clock.Epoch == permission.Epoch && clock.CoverageEpoch == permission.CoverageEpoch) ||
			productVariantNamespaceSourceClockClosed(clock, permission) {
			return nil
		}
		owned, err := encodeProductVariantNamespaceSourceClock(operation, nil)
		if err != nil {
			return err
		}
		if clock.Owner == owned && clock.Epoch == operation.ReservationWriteFence && clock.CoverageEpoch == permission.CoverageEpoch {
			return nil
		}
		if productVariantNamespaceSourceClockSuperseded(clock, owned, permission, operation) {
			return nil
		}
		return datastore.ErrConflict
	}
	row, source, err := s.readProductVariantNamespaceSavedSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	previous := row.TranslationSourceIdentity
	proof, err := json.Marshal(translationTargetSourceProof{Namespace: row.Namespace, PreviousIdentity: &previous})
	if err != nil {
		return err
	}
	if operation.TargetWritePermission.Intent.SourceProof != string(proof) {
		return datastore.ErrConflict
	}
	owner, err := encodeProductVariantNamespaceSourceClock(operation, row)
	if err != nil {
		return err
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, operation.Source.Identity.Namespace, false)
	if err != nil {
		return err
	}
	if productVariantNamespaceSourceClockSuperseded(clock, owner, *operation.SourceClockPermission, operation) {
		return nil
	}
	return s.qualifyProductVariantNamespaceTargetClock(ctx, operation, row)
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceTargetClock(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, row *productVariantSourceRow) error {
	owner, err := encodeProductVariantNamespaceSourceClock(operation, row)
	if err != nil {
		return err
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, operation.Source.Identity.Namespace, false)
	if err != nil {
		return err
	}
	permission := *operation.SourceClockPermission
	unstarted := clock.Epoch == permission.Epoch && clock.Owner == "" && clock.CoverageEpoch == permission.CoverageEpoch
	owned := clock.Epoch == operation.ReservationWriteFence && clock.Owner == owner && clock.CoverageEpoch == permission.CoverageEpoch
	if owned {
		return nil
	}
	if operation.Kind != datastore.ProductVariantMutationCreate && (unstarted || productVariantNamespaceSourceClockClosed(clock, permission)) {
		return nil
	}
	retired := operation.Kind == datastore.ProductVariantMutationRemove
	if (operation.Kind != datastore.ProductVariantMutationCreate && !productVariantNamespaceAttachmentRecovery(operation) && !retired) || row == nil {
		return datastore.ErrConflict
	}
	var source *datastore.ProductVariant
	if retired {
		source, err = productVariantRetiredSource(row)
	} else {
		source, err = row.source()
	}
	if err != nil {
		return err
	}
	if retired {
		if err := s.qualifyProductVariantUIDRetirement(ctx, source); err != nil {
			return err
		}
	}
	if !productVariantNamespaceCommittedClockClosed(clock, operation, source) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) CompleteProductVariantNamespaceStatusTarget(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !productVariantNamespaceStatusRecovery(operation) {
		return datastore.ErrInvalidArgument
	}
	return s.completeProductVariantNamespaceCommittedTarget(ctx, operation)
}

func (s *scyllaDatastore) completeProductVariantNamespaceCommittedTarget(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	readSource := s.readProductVariantNamespaceCommittedSource
	if operation.Kind == datastore.ProductVariantMutationCreate {
		readSource = s.readProductVariantNamespaceInitialCommittedSource
	}
	row, source, err := readSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.qualifyProductVariantNamespaceTargetClock(ctx, operation, row); err != nil {
		return err
	}
	future := datastore.CloneTranslationTargetFence(operation.TargetWritePermission)
	next, err := productVariantNamespaceCommittedTargetImage(ctx, operation, row)
	if err != nil {
		return err
	}
	completed := datastore.CloneTranslationTargetFence(next)
	next.Token = operation.TargetPermission.RevocationToken
	expected := ""
	if operation.TargetPermission.Before != nil {
		expected = operation.TargetPermission.Before.Token
	}
	record, closed, err := s.readTranslationTargetPendingRecord(ctx, future.Intent.ID, true)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if record.Expected != expected || !reflect.DeepEqual(&record.Fence, future) {
		return datastore.ErrConflict
	}
	target := future.Target
	key, _ := datastore.TranslationTargetFenceID(target)
	raw, err := json.Marshal(next.Evidence)
	if err != nil {
		return err
	}
	var createdAt *time.Time
	if !next.CreationTimestamp.IsZero() {
		createdAt = &next.CreationTimestamp
	}
	for range 2 {
		current, cells, err := s.readTranslationTargetFence(ctx, target)
		if err != nil {
			return err
		}
		if reflect.DeepEqual(current, next) {
			return nil
		}
		alreadyPublished := reflect.DeepEqual(current, completed)
		if !alreadyPublished && (closed || !reflect.DeepEqual(current, future)) {
			return datastore.ErrConflict
		}
		if err := s.mutations.injector.Inject("publish-owned-status-target", failureBefore); err != nil {
			return err
		}
		var applied bool
		if alreadyPublished {
			applied, err = s.translationIndexCAS(ctx,
				"UPDATE translation_target_fences_by_name SET fence_token=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
				next.Token, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
				cells.Name, cells.Token, cells.Phase, cells.Evidence, cells.Intent, cells.CreationTimestamp)
		} else {
			applied, err = s.translationIndexCAS(ctx,
				"UPDATE translation_target_fences_by_name SET fence_token=?,phase='STABLE',evidence=?,write_intent=null,target_creation_timestamp=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
				next.Token, string(raw), createdAt, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
				cells.Name, cells.Token, cells.Phase, cells.Evidence, cells.Intent, cells.CreationTimestamp)
		}
		if err != nil {
			return err
		}
		if applied {
			return s.mutations.injector.Inject("publish-owned-status-target", failureAfter)
		}
	}
	current, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	if reflect.DeepEqual(current, next) {
		return nil
	}
	return datastore.ErrConflict
}

func productVariantNamespaceCommittedTargetImage(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, row *productVariantSourceRow) (*datastore.TranslationTargetFence, error) {
	future := operation.TargetWritePermission
	if operation.Kind == datastore.ProductVariantMutationRemove ||
		(operation.Kind == datastore.ProductVariantMutationTerminate && future.Intent.Invalidating) {
		return datastore.PlanTranslationTargetCompletion(future, future.Token, nil)
	}
	digest, err := translation.TargetContentDigestStringSpec(ctx, row.APIVersion, row.Kind, row.Spec, row.Body)
	if err != nil {
		return nil, err
	}
	evidence := &catalog.TranslationTargetEvidence{
		APIVersion: row.APIVersion, Kind: row.Kind, Namespace: row.Namespace, Name: row.Name,
		UID: row.UID.String(), Generation: row.Generation, ResourceVersion: row.ResourceVersion,
		Revision: row.Revision, ContentDigest: digest,
	}
	return datastore.PlanTranslationTargetCompletion(future, future.Token, evidence)
}

func (s *scyllaDatastore) CloseProductVariantNamespaceTarget(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	if err := s.validateProductVariantNamespaceTargetCleanup(ctx, operation); err != nil {
		return err
	}
	targetPermission := *operation.TargetPermission
	targetPermission.Before = datastore.CloneTranslationTargetFence(targetPermission.Before)
	future := datastore.CloneTranslationTargetFence(operation.TargetWritePermission)
	target := future.Target
	key, _ := datastore.TranslationTargetFenceID(target)
	expected := ""
	if targetPermission.Before != nil {
		expected = targetPermission.Before.Token
	}
	for range 2 {
		current, cells, err := s.readTranslationTargetFence(ctx, target)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return err
		}
		if productVariantTranslationTargetClosed(current, targetPermission) {
			return nil
		}
		if reflect.DeepEqual(current, targetPermission.Before) {
			err := s.CloseProductVariantUnstartedTranslationTarget(ctx, targetPermission)
			if errors.Is(err, datastore.ErrConflict) {
				continue
			}
			return err
		}
		if !reflect.DeepEqual(current, future) {
			return datastore.ErrConflict
		}
		record, closed, err := s.readTranslationTargetPendingRecord(ctx, future.Intent.ID, true)
		if errors.Is(err, datastore.ErrNotFound) {
			return datastore.ErrRepairRequired
		}
		if err != nil {
			return err
		}
		if closed || record.Expected != expected || !reflect.DeepEqual(&record.Fence, future) {
			return datastore.ErrConflict
		}
		_, err = planProductVariantNamespaceTargetAbort(operation)
		if err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("publish-target-abort", failureBefore); err != nil {
			return err
		}
		applied, err := s.translationIndexCAS(ctx,
			"UPDATE translation_target_fences_by_name SET fence_token=?,phase='STABLE',write_intent=null WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
			targetPermission.RevocationToken, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
			cells.Name, cells.Token, cells.Phase, cells.Evidence, cells.Intent, cells.CreationTimestamp)
		if err != nil || applied {
			return err
		}
	}
	current, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	if productVariantTranslationTargetClosed(current, targetPermission) {
		return nil
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) validateProductVariantNamespaceClosedTarget(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if (operation.Phase == datastore.ProductVariantNamespaceCoordinating || productVariantNamespaceRecoveringInitialCreate(operation)) &&
		(operation.Kind == datastore.ProductVariantMutationCreate || productVariantNamespaceCommittedRecovery(operation)) {
		var row *productVariantSourceRow
		var source *datastore.ProductVariant
		var committed bool
		var err error
		if operation.Kind == datastore.ProductVariantMutationCreate {
			row, source, err = s.readProductVariantNamespaceInitialCommittedSource(ctx, operation)
			committed = err == nil
			if errors.Is(err, datastore.ErrNotFound) {
				// A cancellation seal is not live authority; qualify it below.
				err = nil
			}
		} else {
			row, source, committed, err = s.readProductVariantNamespaceSettlementSource(ctx, operation)
		}
		if err != nil {
			return err
		}
		if committed {
			if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
				return datastore.ErrConflict
			}
			if err := s.qualifyProductVariantNamespaceTargetClock(ctx, operation, row); err != nil {
				return err
			}
			expected, err := productVariantNamespaceCommittedTargetImage(ctx, operation, row)
			if err != nil {
				return err
			}
			expected.Token = operation.TargetPermission.RevocationToken
			current, err := s.GetTranslationTargetFence(ctx, expected.Target)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, expected) {
				return datastore.ErrConflict
			}
			return nil
		}
	}
	if err := s.validateProductVariantNamespaceTargetCleanup(ctx, operation); err != nil {
		return err
	}
	permission := *operation.TargetPermission
	current, err := s.GetTranslationTargetFence(ctx, permission.Target)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	if !productVariantTranslationTargetClosed(current, permission) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantNamespaceTargetPending(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	permission := *operation.TargetPermission
	future := datastore.CloneTranslationTargetFence(operation.TargetWritePermission)
	expected := ""
	if permission.Before != nil {
		expected = permission.Before.Token
	}
	candidate := translationTargetPendingRecord{Fence: *future, Expected: expected}
	encoded, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	id := mustParseUUID(future.Intent.ID)
	for range 2 {
		var raw string
		var closed *bool
		err := s.session.Session.Query("SELECT record,closed FROM translation_target_write_intents_by_id WHERE id=?", id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&raw, &closed)
		if errors.Is(err, gocql.ErrNotFound) {
			if err := s.mutations.injector.Inject("close-owned-target-pending", failureBefore); err != nil {
				return err
			}
			applied, err := s.translationIndexCAS(ctx,
				"INSERT INTO translation_target_write_intents_by_id (id,record,closed) VALUES (?,?,true) IF NOT EXISTS", id, string(encoded))
			if err != nil {
				return err
			}
			if applied {
				return s.mutations.injector.Inject("close-owned-target-pending", failureAfter)
			}
			continue
		}
		if err != nil {
			return err
		}
		record, nowClosed, err := decodeTranslationTargetPendingRecord(future.Intent.ID, raw, closed, true)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(*record, candidate) {
			return datastore.ErrConflict
		}
		if nowClosed {
			return nil
		}
		if err := s.mutations.injector.Inject("close-owned-target-pending", failureBefore); err != nil {
			return err
		}
		applied, err := s.translationIndexCAS(ctx,
			"UPDATE translation_target_write_intents_by_id SET closed=true WHERE id=? IF record=? AND closed=false", id, raw)
		if err != nil {
			return err
		}
		if applied {
			return s.mutations.injector.Inject("close-owned-target-pending", failureAfter)
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) CloseProductVariantNamespaceTargetDiscovery(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	future := operation.TargetWritePermission
	record, closed, err := s.readTranslationTargetPendingRecord(ctx, future.Intent.ID, true)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	expected := ""
	if operation.TargetPermission.Before != nil {
		expected = operation.TargetPermission.Before.Token
	}
	if !closed || record.Expected != expected || !reflect.DeepEqual(&record.Fence, future) {
		return datastore.ErrConflict
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	shard, err := datastore.TranslationIndexShard(future.Intent.ID)
	if err != nil {
		return err
	}
	index := datastore.TranslationIndexKey{
		Kind: datastore.TranslationTargetPendingIndex, NamespaceUID: future.Target.NamespaceUID, Shard: shard,
	}
	entry := translationTargetMaintenanceEntry(future.Intent.ID, future.Intent.ID)
	placement, err := s.ReserveTranslationIndex(ctx, index, entry, future.Intent.ID,
		int64(len(raw))+datastore.TranslationIndexPayloadBytes(index, entry))
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("retire-owned-target-discovery", failureBefore); err != nil {
		return err
	}
	if err := s.RemoveTranslationIndex(ctx, placement); err != nil {
		return err
	}
	return s.mutations.injector.Inject("retire-owned-target-discovery", failureAfter)
}

func (s *scyllaDatastore) ReserveProductVariantNamespaceSourceClock(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	grant, err := s.prepareProductVariantNamespaceSourceClock(ctx, operation)
	if err != nil {
		return err
	}
	return grant()
}

func (s *scyllaDatastore) prepareProductVariantNamespaceSourceClock(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.SourceClockPermission == nil || operation.MutationPermission == nil {
		return nil, datastore.ErrInvalidArgument
	}
	var row *productVariantSourceRow
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if err := s.validateProductVariantNamespaceInitialGrant(ctx, operation); err != nil {
			return nil, err
		}
	} else {
		var source *datastore.ProductVariant
		var err error
		row, source, err = s.readProductVariantNamespaceSource(ctx, operation)
		if err != nil {
			return nil, err
		}
		if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, true); err != nil {
			return nil, err
		}
	}
	owner, err := encodeProductVariantNamespaceSourceClock(operation, row)
	if err != nil {
		return nil, err
	}
	permission, epoch := *operation.SourceClockPermission, operation.ReservationWriteFence
	return func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("reserve-owned-variant-source-clock", failureBefore); err != nil {
			return err
		}
		applied, err := s.translationIndexCAS(ctx,
			"UPDATE "+translationTargetMutationClockTable+" SET translation_epoch=?,translation_owner=? WHERE namespace=? IF translation_epoch=? AND translation_owner='' AND translation_coverage_epoch=?",
			epoch, owner, permission.Namespace, permission.Epoch, permission.CoverageEpoch)
		if err != nil || applied {
			return err
		}
		current, err := s.readTranslationTargetMutationClock(ctx, permission.Namespace)
		if err != nil {
			return err
		}
		if current.Epoch == epoch && current.Owner == owner && current.CoverageEpoch == permission.CoverageEpoch {
			return nil
		}
		return datastore.ErrConflict
	}, nil
}

func (s *scyllaDatastore) validateProductVariantNamespaceInitialGrant(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if operation.Phase != datastore.ProductVariantNamespaceCoordinating || operation.Kind != datastore.ProductVariantMutationCreate {
		return datastore.ErrInvalidArgument
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return err
	}
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil || *fence.OwnerOperation != raw {
		return datastore.ErrConflict
	}
	_, err = s.readProductVariantNamespacePreparationSource(ctx, operation)
	return err
}

func (s *scyllaDatastore) readProductVariantNamespaceInitialCommittedSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	if operation.Kind != datastore.ProductVariantMutationCreate ||
		(operation.Phase != datastore.ProductVariantNamespaceCoordinating && !productVariantNamespaceRecoveringInitialCreate(operation)) {
		return nil, nil, datastore.ErrInvalidArgument
	}
	row, source, err := s.readProductVariantNamespaceSavedSource(ctx, operation)
	if err != nil {
		return nil, nil, err
	}
	if row.Kind != "ProductVariant" || row.APIVersion != operation.TargetPermission.Target.APIVersion ||
		source.Generation != operation.SourceGeneration || source.DeletionTimestamp != nil || len(source.MutationIntent) != 0 ||
		(source.WriteFence != operation.ReservationWriteFence && source.WriteFence != operation.Source.RevocationFence) ||
		source.TranslationTargetSource.WriteToken != operation.TargetWritePermission.Token ||
		source.TranslationTargetSource.ContentDigest != operation.TargetWritePermission.Intent.SourceDigest {
		return nil, nil, datastore.ErrConflict
	}
	proof, err := json.Marshal(source.TranslationTargetSource)
	if err != nil || row.TranslationSourceIdentity != string(proof) {
		return nil, nil, datastore.ErrRepairRequired
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, nil, datastore.ErrRepairRequired
	}
	if bound != "" {
		wantHash := ""
		if claim := operation.CombinationClaimPermission; claim != nil {
			wantHash = claim.Hash
		}
		if row.CombinationHash == nil || *row.CombinationHash != wantHash {
			return nil, nil, datastore.ErrRepairRequired
		}
		if err := s.qualifyProductVariantNamespaceBoundInitial(ctx, operation, source); err != nil {
			return nil, nil, err
		}
	}
	if operation.InitialCreate == nil {
		if datastore.RequireUnresolvedProductVariantStatus(source) != nil {
			return nil, nil, datastore.ErrRepairRequired
		}
	} else {
		if !productVariantInitialEnvelopeMatches(operation.InitialCreate.Candidate, source) {
			return nil, nil, datastore.ErrConflict
		}
	}
	digest, err := datastore.ProductVariantMutationDigest(source)
	if err != nil || digest != operation.MutationPermission.CandidateDigest {
		return nil, nil, datastore.ErrRepairRequired
	}
	if _, err := productVariantNamespaceCommittedTargetImage(ctx, operation, row); err != nil {
		return nil, nil, err
	}
	frame := &productVariantInitialSource{Row: *row, Owner: productVariantClaimOwner{
		VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp,
		OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence,
	}}
	if err := s.checkProductVariantInitialUID(ctx, frame); err != nil {
		return nil, nil, err
	}
	if err := s.qualifyProductVariantInitialIdentity(ctx, frame); err != nil {
		return nil, nil, err
	}
	if err := s.qualifyProductVariantInitialClaims(ctx, frame); err != nil {
		return nil, nil, err
	}
	return row, source, nil
}

func productVariantInitialEnvelopeMatches(candidate, source *datastore.ProductVariant) bool {
	if candidate == nil || source == nil {
		return false
	}
	expected := *candidate
	expected.WriteFence = source.WriteFence
	expected.MutationIntent = source.MutationIntent
	expected.TranslationTargetSource = source.TranslationTargetSource
	// Scylla stores an empty map as null, so an empty candidate map reads back nil.
	actual := *source
	for _, v := range []*datastore.ProductVariant{&expected, &actual} {
		if len(v.Labels) == 0 {
			v.Labels = nil
		}
		if len(v.Annotations) == 0 {
			v.Annotations = nil
		}
	}
	actualJSON, actualErr := json.Marshal(&actual)
	expectedJSON, expectedErr := json.Marshal(&expected)
	return actualErr == nil && expectedErr == nil && bytes.Equal(actualJSON, expectedJSON)
}

func (s *scyllaDatastore) closeProductVariantNamespaceInitialCommittedSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	row, source, err := s.readProductVariantNamespaceInitialCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence == operation.Source.RevocationFence {
		return nil
	}
	next := *source
	next.WriteFence = operation.Source.RevocationFence
	if err := s.mutations.injector.Inject("close-owned-variant-initial-source", failureBefore); err != nil {
		return err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, &next, true)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return s.mutations.injector.Inject("close-owned-variant-initial-source", failureAfter)
}

func (s *scyllaDatastore) ownProductVariantNamespaceInitialClaims(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	_, source, err := s.readProductVariantNamespaceInitialCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	if err := s.validateProductVariantNamespaceCommittedPending(ctx, operation); err != nil {
		return err
	}
	owner := productVariantClaimOwner{VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp,
		OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence}
	for _, claim := range []struct {
		value string
		sku   bool
	}{{value: source.Name}, {value: source.SKU, sku: true}} {
		if claim.sku && claim.value == "" {
			continue
		}
		if err := s.mutations.injector.Inject("own-variant-initial-claim", failureBefore); err != nil {
			return err
		}
		if err := s.markProductVariantClaimOwned(ctx, operation.Source.NamespaceUID, claim.value, claim.sku, owner); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("own-variant-initial-claim", failureAfter); err != nil {
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) validateProductVariantNamespaceCommittedPending(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	record, closed, err := s.readTranslationTargetPendingRecord(ctx, operation.OperationID, true)
	if err != nil {
		return err
	}
	expected := ""
	if operation.TargetPermission.Before != nil {
		expected = operation.TargetPermission.Before.Token
	}
	if !closed || record.Expected != expected || !reflect.DeepEqual(&record.Fence, operation.TargetWritePermission) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) publishProductVariantNamespaceInitialUID(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	row, source, err := s.readProductVariantNamespaceInitialCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("publish-owned-variant-initial-uid", failureBefore); err != nil {
		return err
	}
	if err := s.prepareTranslationTargetRetirement(ctx, "ProductVariant", source.Namespace, source.CreationTimestamp, source.UID); err != nil {
		return err
	}
	receipt, err := s.readProductVariantUIDReceipt(ctx, row, false)
	if err != nil {
		return err
	}
	if receipt == nil {
		return datastore.ErrProjectionNotReady
	}
	return s.mutations.injector.Inject("publish-owned-variant-initial-uid", failureAfter)
}

func encodeProductVariantNamespaceSourceClock(operation datastore.ProductVariantNamespaceOperation, row *productVariantSourceRow) (string, error) {
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if _, err := encodeNamespaceCatalogOwner(operation); err != nil {
			return "", err
		}
		if operation.TargetWritePermission == nil {
			return "", datastore.ErrInvalidArgument
		}
		identity, err := json.Marshal(datastore.TranslationTargetSourceIdentity{
			NamespaceUID: operation.Source.NamespaceUID, WriteToken: operation.TargetWritePermission.Token,
			ContentDigest: operation.TargetWritePermission.Intent.SourceDigest,
		})
		if err != nil {
			return "", err
		}
		mutation := translationTargetMutation{
			NamespaceUID: operation.Source.NamespaceUID, Namespace: operation.Source.Identity.Namespace,
			Kind: "ProductVariant", Name: operation.Source.Identity.Name, APIVersion: operation.TargetPermission.Target.APIVersion,
			UID: operation.Source.Identity.UID, CreationTimestamp: operation.Source.CreationTimestamp,
			NextIdentity: string(identity), Creating: true, CancellationToken: operation.ReservationWriteFence, VariantAuthority: true,
			VariantNamespaceOperation: operation.OperationID, VariantInitialOperation: operation.OperationID,
		}
		raw, err := json.Marshal(mutation)
		if err != nil {
			return "", err
		}
		if _, err := decodeTranslationTargetMutation(mutation.Namespace, string(raw)); err != nil {
			return "", err
		}
		return string(raw), nil
	}
	if row == nil {
		return "", datastore.ErrRepairRequired
	}
	if row.Kind != "ProductVariant" {
		return "", datastore.ErrRepairRequired
	}
	previous := row.TranslationSourceIdentity
	mutation := translationTargetMutation{
		NamespaceUID: operation.Source.NamespaceUID, Namespace: row.Namespace, Kind: "ProductVariant", Name: row.Name,
		APIVersion: row.APIVersion, UID: row.UID.String(), CreationTimestamp: row.CreationTimestamp, PreviousIdentity: &previous,
		NextIdentity: previous, CancellationToken: operation.ReservationWriteFence, VariantAuthority: true,
		VariantNamespaceOperation: operation.OperationID,
	}
	raw, err := json.Marshal(mutation)
	if err != nil {
		return "", err
	}
	if _, err := decodeTranslationTargetMutation(row.Namespace, string(raw)); err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *scyllaDatastore) readProductVariantNamespaceDomainGeneration(ctx context.Context) (*productVariantProjectionControl, error) {
	raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	generation, err := decodeProductVariantProjectionControl(*raw, s.keyspace)
	if err != nil {
		return nil, err
	}
	if generation.Phase != "VERIFYING" {
		return nil, datastore.ErrProjectionNotReady
	}
	schemas, err := s.readProductVariantProjectionSchemas(ctx)
	if err != nil {
		return nil, err
	}
	hosts, err := s.readProductVariantProjectionHosts(ctx)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(schemas, generation.Schemas) || !slices.Equal(hosts, generation.Hosts) {
		return nil, datastore.ErrProjectionNotReady
	}
	return generation, nil
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceRetiredDomain(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if operation.Kind != datastore.ProductVariantMutationRemove {
		return datastore.ErrInvalidArgument
	}
	generation, err := s.readProductVariantNamespaceDomainGeneration(ctx)
	if err != nil {
		return err
	}
	row, source, err := s.readProductVariantNamespaceCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 ||
		!(productVariantSourceDiscovery{}).matches(row) {
		return datastore.ErrProjectionNotReady
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	if err := s.validateProductVariantNamespaceCommittedPending(ctx, operation); err != nil {
		return err
	}
	if err := s.verifyProductVariantNamespaceOwnerPage(ctx, operation); err != nil {
		return err
	}
	created, err := s.readProductVariantIdentityLocator(ctx, operation.Source.Identity)
	if err != nil {
		return err
	}
	if !created.Equal(source.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	receipt, err := s.readProductVariantUIDReceipt(ctx, row, true)
	if err != nil {
		return err
	}
	if receipt == nil {
		return datastore.ErrProjectionNotReady
	}
	domain, err := s.readProductVariantRetainedDomain(ctx, source.Namespace, operation.Source.NamespaceUID, source.RepositoryID, false)
	if err != nil {
		return err
	}
	if source.RepositoryID != "" {
		if err := s.verifyProductVariantNamespaceRepositoryMembership(ctx, operation.Epoch, source, true); err != nil {
			return err
		}
	}
	type parentProof struct {
		Head   *datastore.ProductVariantRelationHead
		Parent *datastore.Product
		Domain productVariantParentReadDomain
	}
	readParent := func(reverse bool) (*parentProof, error) {
		if operation.RelationPermission == nil {
			return nil, nil
		}
		expected, err := productVariantNamespaceCommittedRelationImage(operation)
		if err != nil {
			return nil, err
		}
		head, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
		if err != nil {
			return nil, err
		}
		if !sameProductVariantRelationHead(head, expected) &&
			!productVariantNamespaceAdvancedRetiredHead(operation, source, head, expected) {
			return nil, datastore.ErrConflict
		}
		parent, err := s.readProductVariantRelationParent(ctx, source.Namespace, source.ProductRefName, head.Key, head.ResourceVersion, true)
		if err != nil {
			return nil, err
		}
		domain, err := s.readProductVariantRetainedDomain(ctx, source.Namespace, operation.Source.NamespaceUID, parent.RepositoryID, reverse)
		if err != nil {
			return nil, err
		}
		references, err := decodeOwnerReferences(source.OwnerReferences)
		if err != nil {
			return nil, err
		}
		found := false
		for _, reference := range references {
			if reference.Kind != "Product" {
				continue
			}
			repositoryID := reference.RepositoryID
			if repositoryID == "" {
				repositoryID = source.RepositoryID
			}
			if reference.UID != head.Key.ProductUID || repositoryID != parent.RepositoryID {
				return nil, datastore.ErrRepairRequired
			}
			if err := s.verifyProductVariantNamespaceDependent(ctx, operation.Epoch, source, reference, true); err != nil {
				return nil, err
			}
			found = true
		}
		if !found {
			return nil, datastore.ErrRepairRequired
		}
		return &parentProof{Head: head, Parent: parent, Domain: domain}, nil
	}
	parent, err := readParent(false)
	if err != nil {
		return err
	}
	readClaims := func() (*productVariantCombinationClaim, error) {
		for _, key := range []struct {
			value string
			sku   bool
		}{{source.Name, false}, {source.SKU, true}} {
			if key.value == "" {
				continue
			}
			current, err := s.readProductVariantClaimOwner(ctx, operation.Source.NamespaceUID, key.value, key.sku)
			if err != nil {
				return nil, err
			}
			permission := &operation.Retirement.Name
			if key.sku {
				permission = operation.Retirement.SKU
			}
			if permission == nil || !current.Closed ||
				!productVariantClaimOwnerMatches(current, productVariantClaimOwner{
					VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
					OperationID: permission.OperationID, WriteFence: permission.WriteFence,
				}) {
				return nil, datastore.ErrConflict
			}
		}
		if row.CombinationHash == nil || *row.CombinationHash == "" {
			return nil, nil
		}
		claim, err := s.readProductVariantCombinationSlot(ctx, operation.Source.NamespaceUID, operation.MutationPermission.ParentUID, *row.CombinationHash)
		if errors.Is(err, datastore.ErrNotFound) {
			// Absence cannot fence an already captured owned assignment grant.
			return nil, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, err
		}
		permission := operation.Retirement.Combination
		if permission == nil || !claim.Owner.Closed || !claim.Owner.Owned ||
			!productVariantClaimOwnerMatches(&claim.Owner, productVariantClaimOwner{
				VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence,
			}) {
			return nil, datastore.ErrConflict
		}
		pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
		if err != nil {
			return nil, datastore.ErrRepairRequired
		}
		combination, err := catalog.EncodeProductVariantOptions(pairs)
		if err != nil || combination == nil || combination.Hash != *row.CombinationHash ||
			!bytes.Equal(combination.Bytes, claim.CanonicalBytes) {
			return nil, datastore.ErrRepairRequired
		}
		return claim, nil
	}
	claim, err := readClaims()
	if err != nil {
		return err
	}
	blocked, err := s.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{
		Namespace: source.Namespace, RepositoryID: source.RepositoryID,
	}, source.UID)
	if err != nil {
		return err
	}
	if blocked {
		return datastore.ErrProjectionNotReady
	}
	outcome, err := s.checkProductVariantSourceViews(ctx, row, source, operation.MutationPermission.ParentUID, true)
	if err != nil {
		return err
	}
	if outcome != "RETIRED_MATCH" {
		return datastore.ErrProjectionNotReady
	}
	checked, _, err := s.readProductVariantNamespaceCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(row, checked) {
		return datastore.ErrConflict
	}
	currentReceipt, err := s.readProductVariantUIDReceipt(ctx, checked, true)
	if err != nil {
		return err
	}
	if currentReceipt == nil {
		return datastore.ErrProjectionNotReady
	}
	if !reflect.DeepEqual(receipt, currentReceipt) {
		return datastore.ErrConflict
	}
	currentDomain, err := s.readProductVariantRetainedDomain(ctx, source.Namespace, operation.Source.NamespaceUID, source.RepositoryID, true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(domain, currentDomain) {
		return datastore.ErrConflict
	}
	currentParent, err := readParent(true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(parent, currentParent) {
		return datastore.ErrConflict
	}
	currentClaim, err := readClaims()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(claim, currentClaim) {
		return datastore.ErrConflict
	}
	blocked, err = s.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{
		Namespace: source.Namespace, RepositoryID: source.RepositoryID,
	}, source.UID)
	if err != nil {
		return err
	}
	if blocked {
		return datastore.ErrProjectionNotReady
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, operation.SourceClockPermission.Namespace, false)
	if err != nil {
		return err
	}
	if !productVariantNamespaceCommittedClockClosed(clock, operation, source) {
		return datastore.ErrConflict
	}
	return s.checkProductVariantProjectionGeneration(ctx, generation)
}

// retryProductVariantQualification re-runs a read-only qualification that
// raced a settling parent writer. Each pass revalidates everything, so a
// persistent conflict still surfaces after the short window.
func retryProductVariantQualification(ctx context.Context, qualify func() error) error {
	deadline := time.Now().Add(productVariantQualifyRetryWindow)
	for {
		err := qualify()
		if !errors.Is(err, datastore.ErrConflict) || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(10 * time.Millisecond):
		}
	}
}

const productVariantQualifyRetryWindow = time.Second

func (s *scyllaDatastore) qualifyProductVariantNamespaceLiveDomain(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	return retryProductVariantQualification(ctx, func() error {
		return s.qualifyProductVariantNamespaceLiveDomainOnce(ctx, operation)
	})
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceLiveDomainOnce(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	readSource := s.readProductVariantNamespaceInitialCommittedSource
	readDomain := s.readProductVariantRetainedDomain
	productUID := ""
	switch operation.Kind {
	case datastore.ProductVariantMutationCreate:
		if operation.RelationPermission != nil {
			readDomain = s.readProductVariantParentReadDomain
			productUID = operation.RelationPermission.Key.ProductUID
		}
	case datastore.ProductVariantMutationAttach:
		if operation.RelationPermission == nil {
			return datastore.ErrInvalidArgument
		}
		readSource = s.readProductVariantNamespaceCommittedSource
		readDomain = s.readProductVariantParentReadDomain
		productUID = operation.RelationPermission.Key.ProductUID
	default:
		return datastore.ErrInvalidArgument
	}
	generation, err := s.readProductVariantNamespaceDomainGeneration(ctx)
	if err != nil {
		return err
	}
	row, source, err := readSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence ||
		!productVariantExpectedSourceDiscovery(row, source.ProductRefName, productUID).matches(row) {
		return datastore.ErrProjectionNotReady
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	if err := s.validateProductVariantNamespaceCommittedPending(ctx, operation); err != nil {
		return err
	}
	if err := s.verifyProductVariantNamespaceOwnerPage(ctx, operation); err != nil {
		return err
	}
	receipt, err := s.readProductVariantUIDReceipt(ctx, row, false)
	if err != nil {
		return err
	}
	if receipt == nil {
		return datastore.ErrProjectionNotReady
	}
	domain, err := readDomain(ctx, source.Namespace, operation.Source.NamespaceUID, source.RepositoryID, false)
	if err != nil {
		return err
	}
	if source.RepositoryID != "" {
		if err := s.verifyProductVariantNamespaceRepositoryMembership(ctx, operation.Epoch, source, false); err != nil {
			return err
		}
	}
	var head *datastore.ProductVariantRelationHead
	if productUID != "" {
		if operation.Kind != datastore.ProductVariantMutationCreate {
			if err := s.qualifyProductVariantNamespaceAttachmentClaims(ctx, operation); err != nil {
				return err
			}
		}
		expected, err := productVariantNamespaceCommittedRelationImage(operation)
		if err != nil {
			return err
		}
		head, _, err = s.readProductVariantRelationHead(ctx, expected.Key)
		if err != nil {
			return err
		}
		if !sameProductVariantRelationHead(head, expected) &&
			!productVariantNamespaceAdvancedAttachmentHead(operation, source, head, expected) &&
			!productVariantNamespaceAdvancedInitialHead(operation, source, head, expected) {
			return datastore.ErrConflict
		}
		references, err := decodeOwnerReferences(source.OwnerReferences)
		if err != nil {
			return err
		}
		parentFound := false
		for _, reference := range references {
			if reference.Kind != "Product" {
				continue
			}
			if reference.UID != productUID {
				return datastore.ErrRepairRequired
			}
			if err := s.verifyProductVariantNamespaceDependent(ctx, operation.Epoch, source, reference, false); err != nil {
				return err
			}
			parentFound = true
		}
		if !parentFound {
			return datastore.ErrRepairRequired
		}
	}
	claimKeys := []struct {
		value string
		sku   bool
	}{{value: source.Name}, {value: source.SKU, sku: true}}
	var claims []*productVariantClaimOwner
	for _, claim := range claimKeys {
		if claim.sku && claim.value == "" {
			continue
		}
		actual, err := s.readProductVariantClaimOwner(ctx, operation.Source.NamespaceUID, claim.value, claim.sku)
		if err != nil {
			return err
		}
		if actual.Closed || (operation.Kind == datastore.ProductVariantMutationCreate && !actual.Owned) {
			return datastore.ErrProjectionNotReady
		}
		claims = append(claims, actual)
	}
	outcome, err := s.checkProductVariantSourceViews(ctx, row, source, productUID, false)
	if err != nil {
		return err
	}
	if outcome != "MATCH" {
		return datastore.ErrProjectionNotReady
	}
	checked, _, err := readSource(ctx, operation)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(row, checked) {
		return datastore.ErrConflict
	}
	checkedReceipt, err := s.readProductVariantUIDReceipt(ctx, checked, false)
	if err != nil {
		return err
	}
	if checkedReceipt == nil {
		return datastore.ErrProjectionNotReady
	}
	if !reflect.DeepEqual(receipt, checkedReceipt) {
		return datastore.ErrConflict
	}
	currentDomain, err := readDomain(ctx, source.Namespace, operation.Source.NamespaceUID, source.RepositoryID, true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(domain, currentDomain) {
		return datastore.ErrConflict
	}
	if head != nil {
		current, _, err := s.readProductVariantRelationHead(ctx, head.Key)
		if err != nil {
			return err
		}
		if !sameProductVariantRelationHead(head, current) &&
			!productVariantNamespaceAdvancedInitialHead(operation, source, current, head) {
			return datastore.ErrConflict
		}
		if operation.Kind != datastore.ProductVariantMutationCreate {
			if err := s.qualifyProductVariantNamespaceAttachmentClaims(ctx, operation); err != nil {
				return err
			}
		}
	}
	for _, claim := range claimKeys {
		if claim.sku && claim.value == "" {
			continue
		}
		current, err := s.readProductVariantClaimOwner(ctx, operation.Source.NamespaceUID, claim.value, claim.sku)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(claims[0], current) {
			return datastore.ErrConflict
		}
		claims = claims[1:]
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	return s.checkProductVariantProjectionGeneration(ctx, generation)
}

func (s *scyllaDatastore) CloseProductVariantNamespaceSourceClock(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if operation.SourceClockPermission == nil || operation.MutationPermission == nil ||
		(operation.Phase != datastore.ProductVariantNamespaceCoordinating && !productVariantNamespaceRecoveringInitialCreate(operation)) {
		return datastore.ErrInvalidArgument
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	var row *productVariantSourceRow
	var source *datastore.ProductVariant
	var committed bool
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if _, err := encodeNamespaceCatalogOwner(operation); err != nil {
			return err
		}
		if err := s.validateProductVariantNamespaceInitialSeal(ctx, operation); err != nil {
			var err error
			row, source, err = s.readProductVariantNamespaceInitialCommittedSource(ctx, operation)
			if err != nil {
				return err
			}
			if source.WriteFence != operation.Source.RevocationFence {
				return datastore.ErrConflict
			}
			if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
				return err
			}
		}
	} else {
		var err error
		row, source, committed, err = s.readProductVariantNamespaceSettlementSource(ctx, operation)
		if err != nil {
			return err
		}
		if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
			return datastore.ErrConflict
		}
	}
	owner, err := encodeProductVariantNamespaceSourceClock(operation, row)
	if err != nil {
		return err
	}
	permission := *operation.SourceClockPermission
	current, err := s.loadTranslationTargetMutationClockWithAdmission(ctx, permission.Namespace, true, nil)
	if err != nil {
		return err
	}
	if productVariantNamespaceCommittedClockClosed(current, operation, source) {
		return nil
	}
	if current.Epoch == permission.Epoch && current.Owner == "" && current.CoverageEpoch == permission.CoverageEpoch {
		return s.CloseProductVariantUnstartedSourceClock(ctx, permission)
	}
	if (operation.Kind == datastore.ProductVariantMutationCreate && source == nil ||
		operation.Kind != datastore.ProductVariantMutationCreate && !committed) &&
		productVariantNamespaceSourceClockSuperseded(current, owner, permission, operation) {
		return nil
	}
	if current.Epoch != operation.ReservationWriteFence || current.Owner != owner || current.CoverageEpoch != permission.CoverageEpoch {
		return datastore.ErrConflict
	}
	initial := operation.Kind == datastore.ProductVariantMutationCreate && source != nil
	if initial {
		if err := s.mutations.injector.Inject("close-owned-variant-initial-clock", failureBefore); err != nil {
			return err
		}
	}
	applied, err := s.translationIndexCAS(ctx,
		"UPDATE "+translationTargetMutationClockTable+" SET translation_epoch=?,translation_owner='',translation_coverage_epoch=? WHERE namespace=? IF translation_epoch=? AND translation_owner=? AND translation_coverage_epoch=?",
		permission.RevocationEpoch, permission.RevocationEpoch, permission.Namespace, current.Epoch, owner, permission.CoverageEpoch)
	if err == nil && applied && initial {
		return s.mutations.injector.Inject("close-owned-variant-initial-clock", failureAfter)
	}
	if err != nil || applied {
		return err
	}
	current, err = s.loadTranslationTargetMutationClockWithAdmission(ctx, permission.Namespace, true, nil)
	if err != nil {
		return err
	}
	if productVariantNamespaceCommittedClockClosed(current, operation, source) {
		return nil
	}
	return datastore.ErrConflict
}

// productVariantNamespaceSourceClockSuperseded reports a clock that another
// writer (for example a parent status write) moved off the frozen epoch before
// this uncommitted mutation reserved it. Epochs are fresh UUIDs, so the frozen
// grant can never be reserved afterwards and needs no revocation.
func productVariantNamespaceSourceClockSuperseded(clock translationTargetMutationClock, owned string,
	permission datastore.ProductVariantSourceClockPermission, operation datastore.ProductVariantNamespaceOperation) bool {
	return clock.Owner != owned && clock.Epoch != permission.Epoch && clock.Epoch != operation.ReservationWriteFence
}

func productVariantNamespaceSourceClockClosed(clock translationTargetMutationClock, permission datastore.ProductVariantSourceClockPermission) bool {
	return clock.Epoch == permission.RevocationEpoch && clock.Owner == "" &&
		(clock.CoverageEpoch == permission.CoverageEpoch || clock.CoverageEpoch == permission.RevocationEpoch)
}

func productVariantNamespaceCommittedClockClosed(clock translationTargetMutationClock, operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant) bool {
	permission := *operation.SourceClockPermission
	if operation.Kind == datastore.ProductVariantMutationCreate && source != nil {
		// Callers qualify the accepted initial source against its complete retained owner.
		return source.WriteFence == operation.Source.RevocationFence && len(source.MutationIntent) == 0 &&
			clock.Owner == "" && clock.Epoch != "" && clock.Epoch == clock.CoverageEpoch &&
			clock.Epoch != permission.Epoch && clock.Epoch != operation.ReservationWriteFence
	}
	if productVariantNamespaceSourceClockClosed(clock, permission) {
		return true
	}
	// A qualified committed/revoked source cannot use its old publication grant.
	// A distinct completed clock also fences acquisition of its old clock grant.
	// Neither acknowledgement certifies current material or domain readiness.
	return clock.Owner == "" && clock.Epoch == clock.CoverageEpoch &&
		clock.Epoch != permission.Epoch && clock.Epoch != permission.RevocationEpoch &&
		clock.Epoch != operation.ReservationWriteFence &&
		(productVariantNamespaceClosedAttachmentSource(operation, source) || productVariantNamespaceClosedRetiredSource(operation, source))
}

func productVariantNamespaceClosedRetiredSource(operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant) bool {
	return operation.Kind == datastore.ProductVariantMutationRemove && operation.MutationPermission != nil && source != nil &&
		source.Namespace == operation.Source.Identity.Namespace && source.Name == operation.Source.Identity.Name &&
		source.UID == operation.Source.Identity.UID && source.CreationTimestamp.Equal(operation.Source.CreationTimestamp) &&
		source.ResourceVersion == operation.Source.ResourceVersion && source.WriteFence == operation.Source.RevocationFence &&
		len(source.MutationIntent) == 0 && validateProductVariantMutationBinding(source, *operation.MutationPermission) == nil
}

// productVariantNamespaceClosedInitialSource reports whether source is the
// committed, closed source of this bound create.
func productVariantNamespaceClosedInitialSource(operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant) bool {
	if operation.Kind != datastore.ProductVariantMutationCreate || operation.RelationPermission == nil || source == nil ||
		source.Namespace != operation.Source.Identity.Namespace || source.Name != operation.Source.Identity.Name ||
		source.UID != operation.Source.Identity.UID || !source.CreationTimestamp.Equal(operation.Source.CreationTimestamp) ||
		source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return false
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	return err == nil && bound == operation.RelationPermission.Key.ProductUID
}

// productVariantNamespaceAdvancedInitialHead accepts a head that a settled
// parent status or update writer advanced after this create closed its own
// relation grant. Parent status writes are legal as soon as the head is
// stable, so recovery must not treat their progress as a conflict.
func productVariantNamespaceAdvancedInitialHead(operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant, current, completed *datastore.ProductVariantRelationHead) bool {
	return productVariantNamespaceAdvancedRelationHead(current, completed) &&
		productVariantNamespaceClosedInitialSource(operation, source)
}

func productVariantNamespaceClosedAttachmentSource(operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant) bool {
	if !productVariantNamespaceAttachmentRecovery(operation) || source == nil ||
		source.Namespace != operation.Source.Identity.Namespace || source.Name != operation.Source.Identity.Name ||
		source.UID != operation.Source.Identity.UID || !source.CreationTimestamp.Equal(operation.Source.CreationTimestamp) ||
		source.ResourceVersion != operation.MutationPermission.NextResourceVersion || source.Generation != operation.SourceGeneration ||
		source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return false
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil || bound != operation.RelationPermission.Key.ProductUID {
		return false
	}
	digest, err := datastore.ProductVariantMutationDigest(source)
	return err == nil && digest == operation.MutationPermission.CandidateDigest
}

// errNamespaceCatalogFenceBusy reports that another operation currently holds
// the Namespace catalog fence. It is transient: the holder closes within
// milliseconds, so a reservation retries briefly instead of failing the write.
var errNamespaceCatalogFenceBusy = fmt.Errorf("scylla: Namespace catalog fence is held by another operation: %w", datastore.ErrConflict)

const (
	namespaceCatalogFenceRetryWindow = 2 * time.Second
	namespaceCatalogFenceRetryBase   = 5 * time.Millisecond
	namespaceCatalogFenceRetryMax    = 50 * time.Millisecond
)

// ReserveProductVariantNamespaceOperation reserves the Namespace catalog fence,
// retrying a busy fence with bounded, jittered backoff. Anything else, and a
// fence still busy after the window, is returned as is (ErrConflict).
func (s *scyllaDatastore) ReserveProductVariantNamespaceOperation(ctx context.Context, request datastore.ProductVariantNamespaceRequest) (*datastore.ProductVariantNamespaceOperation, error) {
	deadline := time.Now().Add(namespaceCatalogFenceRetryWindow)
	backoff := namespaceCatalogFenceRetryBase
	for {
		owner, err := s.reserveProductVariantNamespaceOperation(ctx, request)
		if !errors.Is(err, errNamespaceCatalogFenceBusy) || !time.Now().Add(backoff).Before(deadline) {
			return owner, err
		}
		timer := time.NewTimer(time.Duration(rand.Int64N(int64(backoff)) + 1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, namespaceCatalogFenceRetryMax)
	}
}

func (s *scyllaDatastore) reserveProductVariantNamespaceOperation(ctx context.Context, request datastore.ProductVariantNamespaceRequest) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	operationID, err := uuid.Parse(request.OperationID)
	if err != nil || operationID == uuid.Nil || operationID.String() != request.OperationID ||
		!validNamespaceCatalogMutation(request.Kind) || request.Identity.Namespace == "" || request.Identity.Name == "" ||
		request.CreationTimestamp.IsZero() || request.ResourceVersion == "" {
		return nil, datastore.ErrInvalidArgument
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	// Commit qualification needs a serving projection generation; refuse before
	// reserving anything rather than after the source is published.
	if _, err := s.readProductVariantNamespaceDomainGeneration(ctx); err != nil {
		return nil, err
	}
	request.CreationTimestamp = request.CreationTimestamp.UTC().Truncate(time.Millisecond)
	namespaceUID, err := s.getNamespaceUIDByName(ctx, request.Identity.Namespace)
	if err != nil {
		return nil, err
	}
	fence, err := s.readNamespaceCatalogFence(ctx, namespaceUID)
	if errors.Is(err, gocql.ErrNotFound) {
		fence, err = s.loadNamespaceCatalogFence(ctx, namespaceUID)
	}
	if err != nil {
		return nil, err
	}
	if fence.Pending != 0 {
		if fence.OwnerOperation != nil {
			if isNamespaceCatalogOrdinaryOwner(*fence.OwnerOperation) {
				return nil, errNamespaceCatalogFenceBusy
			}
			owner, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
			if err != nil {
				return nil, err
			}
			if owner.OperationID == request.OperationID && owner.Kind == request.Kind &&
				owner.Source.Identity == request.Identity && owner.Source.CreationTimestamp.Equal(request.CreationTimestamp) &&
				owner.Source.ResourceVersion == request.ResourceVersion && owner.Phase != datastore.ProductVariantNamespaceRecovering {
				return &owner, nil
			}
		}
		return nil, errNamespaceCatalogFenceBusy
	}
	if fence.Epoch == math.MaxInt64 {
		return nil, datastore.ErrRepairRequired
	}
	if fence.OwnerOperation != nil {
		closed, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
		if err != nil {
			return nil, err
		}
		if closed.OperationID == request.OperationID {
			return nil, datastore.ErrConflict
		}
	}
	var beforeWriteFence string
	if request.Kind == datastore.ProductVariantMutationCreate {
		if len(request.Identity.Name) > 253 || !utf8.ValidString(request.Identity.Name) ||
			strings.ContainsRune(request.Identity.Name, 0) {
			return nil, datastore.ErrInvalidArgument
		}
		if _, err := s.readProductVariantSourceAuthority(ctx, request.Identity.Namespace, request.CreationTimestamp, request.Identity.UID); !errors.Is(err, datastore.ErrNotFound) {
			if err != nil {
				return nil, err
			}
			return nil, datastore.ErrConflict
		}
		id, err := uuid.Parse(request.Identity.UID)
		if err != nil || id == uuid.Nil || id.String() != request.Identity.UID {
			return nil, datastore.ErrInvalidArgument
		}
		if err := s.checkLiveTranslationTargetUID(ctx, "ProductVariant", gocql.UUID(id), nil); err != nil {
			return nil, err
		}
		var existingUID gocql.UUID
		if err := s.session.Session.Query("SELECT uid FROM product_variants_by_uid WHERE uid=?", gocql.UUID(id)).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&existingUID); !errors.Is(err, gocql.ErrNotFound) {
			if err != nil {
				return nil, err
			}
			return nil, datastore.ErrConflict
		}
	} else {
		row, err := s.readProductVariantSource(ctx, request.Identity.Namespace, request.CreationTimestamp, request.Identity.UID)
		if err != nil {
			return nil, err
		}
		source, err := row.source()
		if err != nil {
			return nil, err
		}
		if source.Name != request.Identity.Name || source.ResourceVersion != request.ResourceVersion ||
			source.TranslationTargetSource.NamespaceUID != namespaceUID.String() || len(source.MutationIntent) != 0 {
			return nil, datastore.ErrConflict
		}
		beforeWriteFence = source.WriteFence
	}
	owner := datastore.ProductVariantNamespaceOperation{
		Epoch: fence.Epoch + 1, OperationID: request.OperationID, Kind: request.Kind,
		Phase: datastore.ProductVariantNamespacePreparing, ReservationWriteFence: uuid.NewString(),
		Source: datastore.ProductVariantUnstartedMutationClosure{
			Identity: request.Identity, NamespaceUID: namespaceUID.String(), CreationTimestamp: request.CreationTimestamp,
			ResourceVersion: request.ResourceVersion, BeforeWriteFence: beforeWriteFence, RevocationFence: uuid.NewString(),
		},
	}
	raw, err := encodeNamespaceCatalogOwner(owner)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET epoch=?,pending=?,owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(owner.Epoch, int64(1), raw, namespaceUID, fence.Epoch, int64(0), fence.OwnerOperation).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: reserve owned Namespace catalog operation: %w", err)
	}
	if !applied {
		return nil, errNamespaceCatalogFenceBusy
	}
	parent, parentErr := s.loadNamespaceRepositoryFence(ctx, namespaceUID.String())
	if parentErr == nil && parent.WatchCommitted != nil && !*parent.WatchCommitted {
		parentErr = datastore.ErrNotFound
	}
	cleanup := owner.Kind == datastore.ProductVariantMutationStatus || owner.Kind == datastore.ProductVariantMutationTerminate ||
		owner.Kind == datastore.ProductVariantMutationRemove
	if parentErr == nil && !cleanup && (parent.DeletionTimestamp != nil || parent.hasDeletionIntent()) {
		parentErr = datastore.ErrNamespaceNotActive
	}
	if parentErr == nil && parent.pending() != 0 {
		parentErr = datastore.ErrConflict
	}
	if parentErr != nil {
		recoveryCtx, recoveryCancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
		recoveryErr := s.RecoverProductVariantNamespaceOperation(recoveryCtx, namespaceUID.String(), owner.Epoch, owner.OperationID)
		recoveryCancel()
		if recoveryErr != nil {
			return nil, datastore.NewRepairRequiredError(datastore.MutationStep{
				Operation: "catalog_lifecycle", ResourceKind: "Namespace", ResourceUID: namespaceUID.String(),
				Projection: namespaceCatalogFencesTable, Action: "recover_preparation",
			}, parentErr, recoveryErr)
		}
		return nil, parentErr
	}
	return &owner, nil
}

func (s *scyllaDatastore) AdvanceProductVariantNamespaceOperation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespacePreparing {
		return nil, datastore.ErrInvalidArgument
	}
	if operation.Kind == datastore.ProductVariantMutationCreate && operation.InitialCreate == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	if operation.Kind == datastore.ProductVariantMutationRemove && (operation.Retirement == nil ||
		operation.MutationPermission == nil || operation.SourceClockPermission == nil ||
		operation.TargetPermission == nil || operation.TargetWritePermission == nil) {
		return nil, datastore.ErrProjectionNotReady
	}
	if operation.Kind == datastore.ProductVariantMutationCreate && operation.InitialCreate != nil {
		if operation.InitialCreate.Candidate == nil {
			return nil, datastore.ErrInvalidArgument
		}
		bound, err := datastore.ProductVariantBoundProductUID(operation.InitialCreate.Candidate.OwnerReferences)
		if err != nil {
			return nil, err
		}
		if bound != "" {
			if operation.RelationPermission == nil ||
				operation.MutationPermission == nil || operation.SourceClockPermission == nil ||
				operation.TargetPermission == nil || operation.TargetWritePermission == nil {
				return nil, datastore.ErrProjectionNotReady
			}
		}
	}
	before, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	next := operation
	next.Phase = datastore.ProductVariantNamespaceCoordinating
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(after, mustParseUUID(operation.Source.NamespaceUID), operation.Epoch, int64(1), before).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: hand off owned Namespace catalog operation: %w", err)
	}
	if !applied {
		fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
		if err != nil {
			return nil, err
		}
		if fence.OwnerOperation == nil || *fence.OwnerOperation != after || fence.Pending != 1 || fence.Epoch != operation.Epoch {
			return nil, datastore.ErrConflict
		}
	}
	return &next, nil
}

func (s *scyllaDatastore) RecoverProductVariantNamespaceOperation(ctx context.Context, namespaceUID string, epoch int64, operationID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	uid, err := uuid.Parse(namespaceUID)
	if err != nil || uid == uuid.Nil || uid.String() != namespaceUID || epoch <= 0 || operationID == "" {
		return datastore.ErrInvalidArgument
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, gocql.UUID(uid))
	if err != nil {
		return err
	}
	if fence.Epoch != epoch {
		return datastore.ErrConflict
	}
	if fence.OwnerOperation == nil {
		return datastore.ErrRepairRequired
	}
	owner, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return err
	}
	if owner.OperationID != operationID {
		return datastore.ErrConflict
	}
	if owner.Phase == datastore.ProductVariantNamespaceClosed {
		return nil
	}

	if owner.Phase == datastore.ProductVariantNamespaceCoordinating && owner.Kind != datastore.ProductVariantMutationCreate {
		if !productVariantNamespaceContentRecovery(owner) && !productVariantNamespaceTerminationRecovery(owner) &&
			!productVariantNamespaceRemovalAbortRecovery(owner) && !productVariantNamespaceAttachmentRecovery(owner) {
			return datastore.ErrProjectionNotReady
		}
		_, _, committed, err := s.readProductVariantNamespaceSettlementSource(ctx, owner)
		if err != nil {
			return err
		}
		if err := s.closeProductVariantNamespaceMutationGuards(ctx, owner, committed); err != nil {
			return err
		}
		if committed && owner.Kind == datastore.ProductVariantMutationAttach {
			if err := s.mutations.injector.Inject("release-owned-variant-attachment-namespace", failureBefore); err != nil {
				return err
			}
			if err := s.qualifyProductVariantNamespaceLiveDomain(ctx, owner); err != nil {
				return err
			}
			if err := s.closeProductVariantNamespaceOperation(ctx, gocql.UUID(uid), owner, *fence.OwnerOperation, fence.Variants, 0); err != nil {
				return err
			}
			return s.mutations.injector.Inject("release-owned-variant-attachment-namespace", failureAfter)
		}
		if committed && owner.Kind == datastore.ProductVariantMutationRemove {
			if err := s.mutations.injector.Inject("release-owned-variant-retired-namespace", failureBefore); err != nil {
				return err
			}
			if err := s.qualifyProductVariantNamespaceRetiredDomain(ctx, owner); err != nil {
				return err
			}
			if err := s.closeProductVariantNamespaceOperation(ctx, gocql.UUID(uid), owner, *fence.OwnerOperation, fence.Variants, -1); err != nil {
				return err
			}
			return s.mutations.injector.Inject("release-owned-variant-retired-namespace", failureAfter)
		}
		return s.closeProductVariantNamespaceOperation(ctx, gocql.UUID(uid), owner, *fence.OwnerOperation, fence.Variants, 0)
	}
	if owner.Phase == datastore.ProductVariantNamespacePreparing ||
		(owner.Kind == datastore.ProductVariantMutationCreate && owner.InitialCreate != nil &&
			owner.Phase == datastore.ProductVariantNamespaceCoordinating) {
		next := owner
		if next.InitialCreate != nil {
			permission := *next.InitialCreate
			permission.RecoveringFromCoordinating = owner.Phase == datastore.ProductVariantNamespaceCoordinating
			next.InitialCreate = &permission
		}
		next.Phase = datastore.ProductVariantNamespaceRecovering
		raw, err := encodeNamespaceCatalogOwner(next)
		if err != nil {
			return err
		}
		applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
			" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
			WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
			Bind(raw, gocql.UUID(uid), epoch, int64(1), *fence.OwnerOperation).ExecCASRelease()
		if err != nil {
			return fmt.Errorf("scylla: claim Namespace catalog recovery: %w", err)
		}
		if !applied {
			return datastore.ErrConflict
		}
		owner = next
		fence.OwnerOperation = &raw
	}
	if owner.Kind == datastore.ProductVariantMutationCreate {
		if owner.Phase == datastore.ProductVariantNamespaceCoordinating || productVariantNamespaceRecoveringInitialCreate(owner) {
			row, err := s.readProductVariantSourceAuthority(ctx, owner.Source.Identity.Namespace, owner.Source.CreationTimestamp, owner.Source.Identity.UID)
			if err != nil && !errors.Is(err, datastore.ErrNotFound) {
				return err
			}
			if err == nil && (row.TranslationRetired == nil || !*row.TranslationRetired) {
				if err := s.closeProductVariantNamespaceInitialCommittedSource(ctx, owner); err != nil {
					return fmt.Errorf("scylla: close committed initial source: %w", err)
				}
				if err := s.completeProductVariantNamespaceCommittedTarget(ctx, owner); err != nil {
					return fmt.Errorf("scylla: settle committed initial target: %w", err)
				}
				if err := s.CloseProductVariantNamespaceTargetPending(ctx, owner); err != nil {
					return fmt.Errorf("scylla: close committed initial target pending: %w", err)
				}
				if err := s.CloseProductVariantNamespaceTargetDiscovery(ctx, owner); err != nil {
					return fmt.Errorf("scylla: close committed initial target discovery: %w", err)
				}
				if err := s.ownProductVariantNamespaceInitialClaims(ctx, owner); err != nil {
					return fmt.Errorf("scylla: own committed initial claims: %w", err)
				}
				if err := s.publishProductVariantNamespaceInitialUID(ctx, owner); err != nil {
					return fmt.Errorf("scylla: publish committed initial UID: %w", err)
				}
				if err := s.publishProductVariantNamespaceRepositoryMembership(ctx, owner); err != nil {
					return fmt.Errorf("scylla: publish committed initial repository membership: %w", err)
				}
				if err := s.repairProductVariantNamespaceCommittedDiscovery(ctx, owner); err != nil {
					return fmt.Errorf("scylla: repair committed initial discovery: %w", err)
				}
				if err := s.publishProductVariantNamespaceOwnerPage(ctx, owner); err != nil {
					return fmt.Errorf("scylla: publish committed initial owner page: %w", err)
				}
				if err := s.verifyProductVariantNamespaceOwnerPage(ctx, owner); err != nil {
					return fmt.Errorf("scylla: verify committed initial owner page: %w", err)
				}
				if owner.RelationPermission == nil {
					if err := s.qualifyProductVariantNamespaceLiveDomain(ctx, owner); err != nil {
						return fmt.Errorf("scylla: qualify committed initial domain: %w", err)
					}
				}
				if err := s.CloseProductVariantNamespaceSourceClock(ctx, owner); err != nil {
					return fmt.Errorf("scylla: close committed initial source clock: %w", err)
				}
				if owner.RelationPermission != nil {
					if err := s.mutations.injector.Inject("settle-owned-variant-initial-relation", failureBefore); err != nil {
						return err
					}
					if err := s.closeProductVariantNamespaceInitialRelation(ctx, owner, true); err != nil {
						return fmt.Errorf("scylla: settle committed initial relation: %w", err)
					}
					if err := s.mutations.injector.Inject("settle-owned-variant-initial-relation", failureAfter); err != nil {
						return err
					}
				}
				if err := s.mutations.injector.Inject("release-owned-variant-initial-namespace", failureBefore); err != nil {
					return err
				}
				if err := s.qualifyProductVariantNamespaceLiveDomain(ctx, owner); err != nil {
					return fmt.Errorf("scylla: requalify committed initial domain: %w", err)
				}
				_, source, err := s.readProductVariantNamespaceInitialCommittedSource(ctx, owner)
				if err != nil {
					return err
				}
				clock, err := s.loadTranslationTargetMutationClock(ctx, owner.SourceClockPermission.Namespace, false)
				if err != nil {
					return err
				}
				if !productVariantNamespaceCommittedClockClosed(clock, owner, source) {
					return datastore.ErrConflict
				}
				if err := s.closeProductVariantNamespaceOperation(ctx, gocql.UUID(uid), owner, *fence.OwnerOperation, fence.Variants, 1); err != nil {
					return err
				}
				return s.mutations.injector.Inject("release-owned-variant-initial-namespace", failureAfter)
			}
		}
		if err := s.closeProductVariantNamespaceInitialSource(ctx, owner); err != nil {
			return fmt.Errorf("scylla: seal initial ProductVariant source: %w", err)
		}
		if owner.InitialCreate != nil {
			if err := s.closeProductVariantNamespaceInitialClaims(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close initial ProductVariant claims: %w", err)
			}
		}
		clockCleanup := owner
		if owner.InitialCreate != nil && owner.InitialCreate.RecoveringFromCoordinating {
			clockCleanup.Phase = datastore.ProductVariantNamespaceCoordinating
			permission := *clockCleanup.InitialCreate
			permission.RecoveringFromCoordinating = false
			clockCleanup.InitialCreate = &permission
		}
		if owner.TargetPermission != nil {
			if owner.Phase == datastore.ProductVariantNamespaceCoordinating ||
				(owner.InitialCreate != nil && owner.InitialCreate.RecoveringFromCoordinating) {
				if err := s.CloseProductVariantNamespaceTarget(ctx, owner); err != nil {
					return fmt.Errorf("scylla: close initial ProductVariant target: %w", err)
				}
			} else {
				if err := s.CloseProductVariantUnstartedTranslationTarget(ctx, *owner.TargetPermission); err != nil {
					return err
				}
			}
		}
		if owner.TargetWritePermission != nil {
			if err := s.CloseProductVariantNamespaceTargetPending(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close initial ProductVariant target pending: %w", err)
			}
			if err := s.CloseProductVariantNamespaceTargetDiscovery(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close initial ProductVariant target discovery: %w", err)
			}
		}
		if owner.SourceClockPermission != nil {
			if clockCleanup.Phase == datastore.ProductVariantNamespaceCoordinating {
				if err := s.CloseProductVariantNamespaceSourceClock(ctx, clockCleanup); err != nil {
					return fmt.Errorf("scylla: close initial ProductVariant clock: %w", err)
				}
			} else {
				if err := s.CloseProductVariantUnstartedSourceClock(ctx, *owner.SourceClockPermission); err != nil {
					return err
				}
			}
		}
		if productVariantNamespaceRecoveringInitialCreate(owner) && owner.RelationPermission != nil {
			if owner.CombinationClaimPermission != nil {
				if err := s.closeProductVariantNamespaceInitialCombination(ctx, owner); err != nil {
					return fmt.Errorf("scylla: close initial ProductVariant combination: %w", err)
				}
			}
			if err := s.closeProductVariantNamespaceInitialRelation(ctx, owner, false); err != nil {
				return fmt.Errorf("scylla: close initial ProductVariant relation: %w", err)
			}
		}
		return s.closeProductVariantNamespaceOperation(ctx, gocql.UUID(uid), owner, *fence.OwnerOperation, fence.Variants, 0)
	}
	if _, err := s.CloseProductVariantUnstartedMutation(ctx, owner.Source); err != nil {
		return err
	}
	if owner.SKUClaimPermission != nil {
		if err := s.closeProductVariantNamespaceUnstartedSKUClaim(ctx, owner); err != nil {
			return err
		}
	}
	if owner.CombinationClaimPermission != nil {
		if err := s.closeProductVariantNamespaceUnstartedCombinationClaim(ctx, owner); err != nil {
			return err
		}
	}
	if owner.TargetPermission != nil {
		if err := s.CloseProductVariantUnstartedTranslationTarget(ctx, *owner.TargetPermission); err != nil {
			return err
		}
	}
	if owner.TargetWritePermission != nil {
		if err := s.CloseProductVariantNamespaceTargetPending(ctx, owner); err != nil {
			return err
		}
		if err := s.CloseProductVariantNamespaceTargetDiscovery(ctx, owner); err != nil {
			return err
		}
	}
	if owner.SourceClockPermission != nil {
		if err := s.CloseProductVariantUnstartedSourceClock(ctx, *owner.SourceClockPermission); err != nil {
			return err
		}
	}
	return s.closeProductVariantNamespaceOperation(ctx, gocql.UUID(uid), owner, *fence.OwnerOperation, fence.Variants, 0)
}

func productVariantNamespaceRecoveringInitialCreate(owner datastore.ProductVariantNamespaceOperation) bool {
	return owner.Kind == datastore.ProductVariantMutationCreate && owner.Phase == datastore.ProductVariantNamespaceRecovering &&
		owner.InitialCreate != nil && owner.InitialCreate.RecoveringFromCoordinating
}

func (s *scyllaDatastore) closeProductVariantNamespaceInitialSource(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	permission := owner.Source
	claimOwner := productVariantClaimOwner{VariantUID: permission.Identity.UID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence}
	frame := &productVariantInitialSource{Row: productVariantSourceRow{
		productVariantRow: productVariantRow{Namespace: permission.Identity.Namespace, Name: permission.Identity.Name,
			UID: mustParseUUID(permission.Identity.UID), CreationTimestamp: permission.CreationTimestamp,
			NamespaceUID: mustParseUUID(permission.NamespaceUID)}}, Owner: claimOwner}
	if err := s.reserveProductVariantInitialIdentity(ctx, frame); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("seal-owned-variant-initial-source", failureBefore); err != nil {
		return err
	}
	if _, err := s.insertProductVariantInitialSeal(ctx, permission.Identity.Namespace, permission.NamespaceUID, permission.Identity.Name,
		claimOwner, permission.RevocationFence); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("seal-owned-variant-initial-source", failureAfter); err != nil {
		return err
	}
	return s.validateProductVariantNamespaceInitialSeal(ctx, owner)
}

func (s *scyllaDatastore) validateProductVariantNamespaceInitialSeal(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	permission := owner.Source
	row, err := s.readProductVariantSourceAuthority(ctx, permission.Identity.Namespace, permission.CreationTimestamp, permission.Identity.UID)
	if err != nil {
		return err
	}
	if row.WriteFence == nil || *row.WriteFence != permission.RevocationFence {
		return datastore.ErrConflict
	}
	return validateProductVariantInitialCancellation(row, permission.Identity, permission.NamespaceUID, owner.ReservationWriteFence)
}

func productVariantNamespaceStatusRecovery(owner datastore.ProductVariantNamespaceOperation) bool {
	return owner.Kind == datastore.ProductVariantMutationStatus && productVariantNamespaceContentRecovery(owner)
}

func productVariantNamespaceContentRecovery(owner datastore.ProductVariantNamespaceOperation) bool {
	if (owner.Kind != datastore.ProductVariantMutationStatus && owner.Kind != datastore.ProductVariantMutationUpdate) ||
		owner.MutationPermission == nil || owner.MutationPermission.Kind != owner.Kind || owner.MutationPermission.CandidateDigest == "" ||
		len(owner.MutationPermission.OldClaimKeys) != 0 || owner.TargetWritePermission == nil || owner.TargetWritePermission.Intent == nil ||
		owner.TargetWritePermission.Intent.Deleting || owner.TargetWritePermission.Intent.Invalidating {
		return false
	}
	if claim := owner.CombinationClaimPermission; claim != nil {
		// An acquiring UPDATE takes only the bound source's first combination.
		return owner.Kind == datastore.ProductVariantMutationUpdate && owner.SKUClaimPermission == nil &&
			owner.RelationPermission != nil && len(owner.MutationPermission.NewClaimKeys) == 1 &&
			owner.MutationPermission.NewClaimKeys[0] == "combination:"+claim.Hash
	}
	if owner.SKUClaimPermission == nil {
		return len(owner.MutationPermission.NewClaimKeys) == 0
	}
	return owner.Kind == datastore.ProductVariantMutationUpdate && len(owner.MutationPermission.NewClaimKeys) == 1 &&
		owner.MutationPermission.NewClaimKeys[0] == "sku:"+owner.SKUClaimPermission.SKU
}

func productVariantNamespaceTerminationRecovery(owner datastore.ProductVariantNamespaceOperation) bool {
	return owner.Kind == datastore.ProductVariantMutationTerminate &&
		owner.MutationPermission != nil && owner.MutationPermission.Kind == owner.Kind &&
		len(owner.MutationPermission.OldClaimKeys) == 0 && len(owner.MutationPermission.NewClaimKeys) == 0 &&
		owner.SKUClaimPermission == nil && owner.TargetWritePermission != nil &&
		owner.TargetWritePermission.Intent != nil && !owner.TargetWritePermission.Intent.Deleting
}

func productVariantNamespaceAttachmentRecovery(owner datastore.ProductVariantNamespaceOperation) bool {
	if owner.CombinationClaimPermission != nil {
		return productVariantNamespaceCombinationRecovery(owner)
	}
	return owner.Kind == datastore.ProductVariantMutationAttach && owner.RelationPermission != nil &&
		owner.MutationPermission != nil && owner.MutationPermission.Kind == owner.Kind &&
		len(owner.MutationPermission.OldClaimKeys) == 0 && len(owner.MutationPermission.NewClaimKeys) == 0 &&
		owner.SKUClaimPermission == nil && owner.TargetWritePermission != nil &&
		owner.TargetWritePermission.Intent != nil && !owner.TargetWritePermission.Intent.Deleting &&
		!owner.TargetWritePermission.Intent.Invalidating
}

func productVariantNamespaceCombinationRecovery(owner datastore.ProductVariantNamespaceOperation) bool {
	return owner.Kind == datastore.ProductVariantMutationAttach && owner.RelationPermission != nil &&
		owner.CombinationClaimPermission != nil && owner.SKUClaimPermission == nil &&
		owner.MutationPermission != nil && owner.MutationPermission.Kind == owner.Kind &&
		len(owner.MutationPermission.OldClaimKeys) == 0 && len(owner.MutationPermission.NewClaimKeys) == 1 &&
		owner.MutationPermission.NewClaimKeys[0] == "combination:"+owner.CombinationClaimPermission.Hash &&
		owner.SourceGeneration > 0 && owner.SourceClockPermission != nil && owner.TargetPermission != nil &&
		owner.TargetWritePermission != nil && owner.TargetWritePermission.Intent != nil &&
		!owner.TargetWritePermission.Intent.Deleting && !owner.TargetWritePermission.Intent.Invalidating
}

func productVariantNamespaceCommittedRecovery(owner datastore.ProductVariantNamespaceOperation) bool {
	return productVariantNamespaceContentRecovery(owner) ||
		productVariantNamespaceTerminationRecovery(owner) || productVariantNamespaceRemovalAbortRecovery(owner) ||
		productVariantNamespaceAttachmentRecovery(owner)
}

func productVariantNamespaceRemovalAbortRecovery(owner datastore.ProductVariantNamespaceOperation) bool {
	return owner.Kind == datastore.ProductVariantMutationRemove &&
		owner.MutationPermission != nil && owner.MutationPermission.Kind == owner.Kind &&
		len(owner.MutationPermission.OldClaimKeys) == 0 && len(owner.MutationPermission.NewClaimKeys) == 0 &&
		owner.SKUClaimPermission == nil && owner.TargetWritePermission != nil &&
		owner.TargetWritePermission.Intent != nil && owner.TargetWritePermission.Intent.Deleting
}

func planProductVariantNamespaceTargetAbort(owner datastore.ProductVariantNamespaceOperation) (*datastore.TranslationTargetFence, error) {
	future := owner.TargetWritePermission
	next, err := datastore.PlanTranslationTargetAbort(future, future.Token, future.Evidence)
	if err != nil {
		if !errors.Is(err, datastore.ErrRepairRequired) || !productVariantNamespaceRemovalAbortRecovery(owner) ||
			owner.TargetPermission == nil || (owner.TargetPermission.Before != nil && owner.TargetPermission.Before.Evidence != nil) ||
			validateNamespaceCatalogTargetWrite(owner) != nil {
			return nil, err
		}
		// The frozen empty before image plus source-CAS revocation permits
		// restoring it without inventing positive material evidence.
		next = datastore.CloneTranslationTargetFence(future)
		next.Phase, next.Intent = datastore.TranslationTargetStable, nil
	}
	next.Token = owner.TargetPermission.RevocationToken
	if !productVariantTranslationTargetClosed(next, *owner.TargetPermission) {
		return nil, datastore.ErrConflict
	}
	return next, nil
}

func (s *scyllaDatastore) publishProductVariantNamespaceUIDRetirement(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	if owner.Kind != datastore.ProductVariantMutationRemove {
		return datastore.ErrInvalidArgument
	}
	_, source, err := s.readProductVariantNamespaceCommittedSource(ctx, owner)
	if err != nil {
		return err
	}
	if source.WriteFence != owner.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, owner); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("publish-owned-variant-uid-retirement", failureBefore); err != nil {
		return err
	}
	if err := s.publishProductVariantUIDRetirement(ctx, owner.Source.Identity, owner.Source.ResourceVersion); err != nil {
		return err
	}
	return s.mutations.injector.Inject("publish-owned-variant-uid-retirement", failureAfter)
}

func (s *scyllaDatastore) closeProductVariantNamespaceRetiredRepositoryMembership(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	if owner.Kind != datastore.ProductVariantMutationRemove {
		return datastore.ErrInvalidArgument
	}
	_, source, err := s.readProductVariantNamespaceCommittedSource(ctx, owner)
	if err != nil {
		return err
	}
	if source.WriteFence != owner.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, owner); err != nil {
		return err
	}
	if err := s.qualifyProductVariantUIDRetirement(ctx, source); err != nil {
		return err
	}
	if source.RepositoryID == "" {
		return nil
	}
	if err := s.mutations.injector.Inject("delete-owned-variant-repository-membership", failureBefore); err != nil {
		return err
	}
	if err := s.writeProductVariantNamespaceRepositoryMembership(ctx, owner.Epoch, source, true); err != nil {
		return err
	}
	if err := s.verifyProductVariantNamespaceRepositoryMembership(ctx, owner.Epoch, source, true); err != nil {
		return err
	}
	return s.mutations.injector.Inject("delete-owned-variant-repository-membership", failureAfter)
}

func (s *scyllaDatastore) publishProductVariantNamespaceRepositoryMembership(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	if !productVariantNamespaceAttachmentRecovery(owner) && owner.Kind != datastore.ProductVariantMutationCreate {
		return datastore.ErrInvalidArgument
	}
	readSource := s.readProductVariantNamespaceCommittedSource
	readDomain := s.readProductVariantParentReadDomain
	if owner.Kind == datastore.ProductVariantMutationCreate {
		readSource = s.readProductVariantNamespaceInitialCommittedSource
		readDomain = s.readProductVariantRetainedDomain
	}
	_, source, err := readSource(ctx, owner)
	if err != nil {
		return err
	}
	if source.WriteFence != owner.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, owner); err != nil {
		return err
	}
	if source.RepositoryID == "" {
		return nil
	}
	domain, err := readDomain(ctx, source.Namespace, owner.Source.NamespaceUID, source.RepositoryID, false)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("publish-owned-variant-repository-membership", failureBefore); err != nil {
		return err
	}
	if err := s.writeProductVariantNamespaceRepositoryMembership(ctx, owner.Epoch, source, false); err != nil {
		return err
	}
	if err := s.verifyProductVariantNamespaceRepositoryMembership(ctx, owner.Epoch, source, false); err != nil {
		return err
	}
	checkedDomain, err := readDomain(ctx, source.Namespace, owner.Source.NamespaceUID, source.RepositoryID, true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(domain, checkedDomain) {
		return datastore.ErrConflict
	}
	return s.mutations.injector.Inject("publish-owned-variant-repository-membership", failureAfter)
}

func (s *scyllaDatastore) writeProductVariantNamespaceRepositoryMembership(ctx context.Context, epoch int64, source *datastore.ProductVariant, retired bool) error {
	if epoch <= 0 || source.Namespace == "" {
		return datastore.ErrInvalidArgument
	}
	key := translationCellLocation{
		table: repositoryResourcesTable, columns: []string{"repository_id", "shard", "kind", "uid"},
		values: []any{mustParseUUID(source.RepositoryID), categoryProductShard(source.UID), "", mustParseUUID(source.UID)},
	}
	state := "live"
	if retired {
		state = "retired"
	}
	next := "pv-membership/v1/" + strconv.FormatInt(epoch, 10) + "/" + state
	for range 4 {
		var before, namespace *string
		err := s.session.Session.Query("SELECT name,namespace FROM "+key.table+" WHERE "+key.predicate(), key.values...).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&before, &namespace)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		marker := "UPDATE " + key.table + " SET name=?,namespace=? WHERE " + key.predicate()
		args := append([]any{next, source.Namespace}, key.values...)
		if before == nil {
			if namespace != nil {
				return datastore.ErrRepairRequired
			}
			marker += " IF name=null AND namespace=null"
		} else {
			beforeEpoch, wasRetired, err := decodeProductVariantRepositoryFence(*before)
			if err != nil || namespace == nil || *namespace == "" {
				return datastore.ErrRepairRequired
			}
			if *namespace != source.Namespace {
				return datastore.ErrConflict
			}
			if beforeEpoch > epoch {
				return nil
			}
			if beforeEpoch == epoch && wasRetired != retired {
				return datastore.ErrRepairRequired
			}
			marker += " IF name=? AND namespace=?"
			args = append(args, *before, *namespace)
		}
		values := []any{mustParseUUID(source.RepositoryID), categoryProductShard(source.UID), "ProductVariant", mustParseUUID(source.UID)}
		statement := "DELETE FROM " + key.table + " WHERE " + key.predicate()
		if !retired {
			statement = "INSERT INTO " + key.table + " (repository_id,shard,kind,uid,namespace,name,creation_timestamp) VALUES (?,?,?,?,?,?,?)"
			values = append(values, source.Namespace, source.Name, source.CreationTimestamp)
		}
		args = append(args, values...)
		applied, err := s.translationIndexCAS(ctx, "BEGIN BATCH "+marker+"; "+statement+"; APPLY BATCH", args...)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) verifyProductVariantNamespaceRepositoryMembership(ctx context.Context, epoch int64, source *datastore.ProductVariant, retired bool) error {
	key := translationCellLocation{
		table: repositoryResourcesTable, columns: []string{"repository_id", "shard", "kind", "uid"},
		values: []any{mustParseUUID(source.RepositoryID), categoryProductShard(source.UID), "", mustParseUUID(source.UID)},
	}
	checkMarker := func() error {
		var marker, namespace string
		err := s.session.Session.Query("SELECT name,namespace FROM "+key.table+" WHERE "+key.predicate(), key.values...).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&marker, &namespace)
		if errors.Is(err, gocql.ErrNotFound) {
			return datastore.ErrProjectionNotReady
		}
		if err != nil {
			return err
		}
		currentEpoch, closed, err := decodeProductVariantRepositoryFence(marker)
		if err != nil {
			return err
		}
		if namespace != source.Namespace || currentEpoch != epoch || closed != retired {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := checkMarker(); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("verify-owned-variant-repository-membership", failureBefore); err != nil {
		return err
	}
	values := append([]any(nil), key.values...)
	values[2] = "ProductVariant"
	var name, namespace string
	var created time.Time
	err := s.session.Session.Query("SELECT name,namespace,creation_timestamp FROM "+key.table+" WHERE "+key.predicate(), values...).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&name, &namespace, &created)
	if errors.Is(err, gocql.ErrNotFound) {
		if retired {
			return checkMarker()
		}
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if retired || name != source.Name || namespace != source.Namespace || !created.Equal(source.CreationTimestamp) {
		return datastore.ErrProjectionNotReady
	}
	return checkMarker()
}

func decodeProductVariantRepositoryFence(raw string) (int64, bool, error) {
	value, ok := strings.CutPrefix(raw, "pv-membership/v1/")
	epochRaw, state, split := strings.Cut(value, "/")
	epoch, err := strconv.ParseInt(epochRaw, 10, 64)
	if !ok || !split || err != nil || epoch <= 0 || strconv.FormatInt(epoch, 10) != epochRaw ||
		(state != "live" && state != "retired") {
		return 0, false, datastore.ErrRepairRequired
	}
	return epoch, state == "retired", nil
}

func guardLegacyProductVariantRepositoryWrite(row ProjectionRecord, statement string, args []any) (string, []any) {
	if row.Kind != "ProductVariant" {
		return statement, args
	}
	// Native and Translation fences occupy independent cells of the empty-kind
	// row. The null-cell condition also fences already captured legacy repairs.
	guard := "UPDATE " + repositoryResourcesTable + " SET name=null WHERE repository_id=? AND shard=? AND kind='' AND uid=? IF name=null AND namespace=null"
	values := []any{mustParseUUID(row.RepositoryID), row.Shard, mustParseUUID(row.UID)}
	return "BEGIN BATCH " + guard + "; " + statement + "; APPLY BATCH", append(values, args...)
}

func (s *scyllaDatastore) closeProductVariantNamespaceRetiredOwnerPage(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	if owner.Kind != datastore.ProductVariantMutationRemove {
		return datastore.ErrInvalidArgument
	}
	_, source, err := s.readProductVariantNamespaceCommittedSource(ctx, owner)
	if err != nil {
		return err
	}
	if source.WriteFence != owner.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, owner); err != nil {
		return err
	}
	if err := s.qualifyProductVariantUIDRetirement(ctx, source); err != nil {
		return err
	}
	if len(source.OwnerReferences) > translation.MaxDocumentBytes {
		return datastore.ErrRepairRequired
	}
	references, err := decodeOwnerReferences(source.OwnerReferences)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(source.OwnerReferences))
	start := 0
	if progress := owner.RetiredOwnerCleanup; progress != nil {
		if progress.Digest != digest || progress.Next > len(references) ||
			(progress.Verified > 0 && progress.Next != len(references)) {
			return datastore.ErrRepairRequired
		}
		start = progress.Next
	}
	if start == len(references) {
		return nil
	}
	end := min(start+datastore.MaxOwnerDependentPageSize, len(references))
	for _, ref := range references[start:end] {
		if ref.UID == "" {
			continue
		}
		if err := s.mutations.injector.Inject("delete-owned-variant-owner-reference", failureBefore); err != nil {
			return err
		}
		if err := s.writeProductVariantNamespaceDependent(ctx, owner.Epoch, source, ref, true); err != nil {
			return err
		}
		if err := s.verifyProductVariantNamespaceDependent(ctx, owner.Epoch, source, ref, true); err != nil {
			return err
		}
	}
	return s.advanceProductVariantNamespaceOwnerProgress(ctx, owner, digest, end, true)
}

func (s *scyllaDatastore) publishProductVariantNamespaceOwnerPage(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	initial := owner.Kind == datastore.ProductVariantMutationCreate
	if !initial && !productVariantNamespaceAttachmentRecovery(owner) {
		return datastore.ErrInvalidArgument
	}
	readSource := s.readProductVariantNamespaceCommittedSource
	if initial {
		readSource = s.readProductVariantNamespaceInitialCommittedSource
	}
	_, source, err := readSource(ctx, owner)
	if err != nil {
		return err
	}
	if source.WriteFence != owner.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, owner); err != nil {
		return err
	}
	if len(source.OwnerReferences) > translation.MaxDocumentBytes {
		return datastore.ErrRepairRequired
	}
	references, err := decodeOwnerReferences(source.OwnerReferences)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(source.OwnerReferences))
	start := 0
	if progress := owner.OwnerPublication; progress != nil {
		if progress.Digest != digest || progress.Next > len(references) ||
			(progress.Verified > 0 && progress.Next != len(references)) {
			return datastore.ErrRepairRequired
		}
		start = progress.Next
	} else if !initial && len(references) <= 1 {
		return nil
	}
	if start == len(references) {
		return nil
	}
	pageSize := productVariantNamespaceOwnerPageSize(owner)
	end := min(start+pageSize, len(references))
	for _, reference := range references[start:end] {
		if reference.UID == "" {
			continue
		}
		if err := s.mutations.injector.Inject("publish-owned-variant-owner-reference", failureBefore); err != nil {
			return err
		}
		if err := s.writeProductVariantNamespaceDependent(ctx, owner.Epoch, source, reference, false); err != nil {
			return err
		}
		if err := s.verifyProductVariantNamespaceDependent(ctx, owner.Epoch, source, reference, false); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("publish-owned-variant-owner-reference", failureAfter); err != nil {
			return err
		}
	}
	if owner.OwnerPublication == nil && end == len(references) {
		return nil
	}
	return s.advanceProductVariantNamespaceOwnerProgress(ctx, owner, digest, end, false)
}

func (s *scyllaDatastore) verifyProductVariantNamespaceOwnerPage(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	retired := owner.Kind == datastore.ProductVariantMutationRemove
	initial := owner.Kind == datastore.ProductVariantMutationCreate
	if !initial && !retired && !productVariantNamespaceAttachmentRecovery(owner) {
		return datastore.ErrInvalidArgument
	}
	readSource := s.readProductVariantNamespaceCommittedSource
	if initial {
		readSource = s.readProductVariantNamespaceInitialCommittedSource
	}
	_, source, err := readSource(ctx, owner)
	if err != nil {
		return err
	}
	if source.WriteFence != owner.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, owner); err != nil {
		return err
	}
	if retired {
		if err := s.qualifyProductVariantUIDRetirement(ctx, source); err != nil {
			return err
		}
	}
	if len(source.OwnerReferences) > translation.MaxDocumentBytes {
		return datastore.ErrRepairRequired
	}
	references, err := decodeOwnerReferences(source.OwnerReferences)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(source.OwnerReferences))
	start := 0
	progress := owner.OwnerPublication
	if retired {
		progress = owner.RetiredOwnerCleanup
	}
	if progress != nil {
		if progress.Digest != digest || progress.Next != len(references) || progress.Verified < 0 || progress.Verified > progress.Next {
			return datastore.ErrRepairRequired
		}
		start = progress.Verified
	} else if len(references) > productVariantNamespaceOwnerPageSize(owner) {
		return datastore.ErrProjectionNotReady
	}
	if start == len(references) {
		return nil
	}
	end := min(start+productVariantNamespaceOwnerPageSize(owner), len(references))
	for _, reference := range references[start:end] {
		if reference.UID == "" {
			continue
		}
		err := s.verifyProductVariantNamespaceDependent(ctx, owner.Epoch, source, reference, retired)
		if errors.Is(err, datastore.ErrProjectionNotReady) {
			if err := s.writeProductVariantNamespaceDependent(ctx, owner.Epoch, source, reference, retired); err != nil {
				return err
			}
			err = s.verifyProductVariantNamespaceDependent(ctx, owner.Epoch, source, reference, retired)
		}
		if err != nil {
			return err
		}
	}
	if progress == nil || (retired && len(references) <= datastore.MaxOwnerDependentPageSize) {
		return nil
	}
	next := owner
	verified := *progress
	verified.Verified = end
	step := "advance-owned-variant-owner-verification"
	if retired {
		next.RetiredOwnerCleanup = &verified
		step = "advance-owned-variant-owner-cleanup-verification"
	} else {
		next.OwnerPublication = &verified
	}
	return s.saveProductVariantNamespaceOwnerProgress(ctx, owner, next, step)
}

func productVariantNamespaceOwnerPageSize(owner datastore.ProductVariantNamespaceOperation) int {
	if productVariantNamespaceRecoveringInitialCreate(owner) {
		return 16
	}
	return datastore.MaxOwnerDependentPageSize
}

func (s *scyllaDatastore) advanceProductVariantNamespaceOwnerProgress(ctx context.Context, owner datastore.ProductVariantNamespaceOperation, digest string, end int, retired bool) error {
	next := owner
	progress := &datastore.ProductVariantOwnerProjectionProgress{Digest: digest, Next: end}
	step := "advance-owned-variant-owner-publication"
	if retired {
		next.RetiredOwnerCleanup = progress
		step = "advance-owned-variant-owner-cleanup"
	} else {
		next.OwnerPublication = progress
	}
	return s.saveProductVariantNamespaceOwnerProgress(ctx, owner, next, step)
}

func (s *scyllaDatastore) saveProductVariantNamespaceOwnerProgress(ctx context.Context, owner, next datastore.ProductVariantNamespaceOperation, step string) error {
	before, err := encodeNamespaceCatalogOwner(owner)
	if err != nil {
		return err
	}
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(after, mustParseUUID(owner.Source.NamespaceUID), owner.Epoch, int64(1), before).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: save ProductVariant owner projection progress: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject(step, failureAfter); err != nil {
		return err
	}
	// The saved progress changed the raw owner; reload before any later cleanup.
	return datastore.ErrProjectionNotReady
}

func (s *scyllaDatastore) closeProductVariantNamespaceRetiredClaims(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) error {
	if owner.Kind != datastore.ProductVariantMutationRemove {
		return datastore.ErrInvalidArgument
	}
	row, source, err := s.readProductVariantNamespaceCommittedSource(ctx, owner)
	if err != nil {
		return err
	}
	if source.WriteFence != owner.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, owner); err != nil {
		return err
	}
	if err := s.qualifyProductVariantUIDRetirement(ctx, source); err != nil {
		return err
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	if row.CombinationHash == nil && len(pairs) != 0 {
		return datastore.ErrProjectionNotReady
	}
	blocked, err := s.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{
		Namespace: source.Namespace, RepositoryID: source.RepositoryID,
	}, source.UID)
	if err != nil {
		return err
	}
	if blocked {
		return datastore.ErrProjectionNotReady
	}
	var combination *productVariantCombinationClaim
	var retiredCombination *catalog.CanonicalProductVariantOptions
	if row.CombinationHash != nil && *row.CombinationHash != "" {
		retiredCombination, err = catalog.EncodeProductVariantOptions(pairs)
		if err != nil || retiredCombination == nil || retiredCombination.Hash != *row.CombinationHash {
			return datastore.ErrRepairRequired
		}
		combination, err = s.readProductVariantCombinationSlot(ctx, owner.Source.NamespaceUID, owner.MutationPermission.ParentUID, *row.CombinationHash)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return err
		}
		if combination != nil && (combination.Owner.VariantUID != source.UID ||
			!scyllaTimestampEqual(combination.Owner.CreationTimestamp, source.CreationTimestamp)) {
			return datastore.ErrConflict
		}
		if combination != nil && !bytes.Equal(combination.CanonicalBytes, retiredCombination.Bytes) {
			return datastore.ErrRepairRequired
		}
		permission := owner.Retirement.Combination
		if permission == nil || combination == nil || !bytes.Equal(combination.CanonicalBytes, permission.CanonicalBytes) ||
			!productVariantClaimOwnerMatches(&combination.Owner, productVariantClaimOwner{
				VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence,
			}) {
			return datastore.ErrConflict
		}
	}
	type retiredClaim struct {
		sku   bool
		owner productVariantClaimOwner
	}
	var claims []retiredClaim
	for _, sku := range []bool{false, true} {
		value := source.Name
		if sku {
			value = source.SKU
		}
		if value == "" {
			continue
		}
		claim, err := s.readProductVariantClaimOwner(ctx, owner.Source.NamespaceUID, value, sku)
		if err != nil {
			return err
		}
		if claim.VariantUID != source.UID || !scyllaTimestampEqual(claim.CreationTimestamp, source.CreationTimestamp) {
			return datastore.ErrConflict
		}
		permission := &owner.Retirement.Name
		if sku {
			permission = owner.Retirement.SKU
		}
		if permission == nil || permission.Value != value ||
			!productVariantClaimOwnerMatches(claim, productVariantClaimOwner{
				VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence,
			}) {
			return datastore.ErrConflict
		}
		claims = append(claims, retiredClaim{sku: sku, owner: *claim})
	}
	if combination != nil {
		if err := s.mutations.injector.Inject("release-owned-variant-retired-combination", failureBefore); err != nil {
			return err
		}
		applied, err := s.releaseRetiredProductVariantCombination(ctx, owner.Source.Identity, owner.Source.ResourceVersion,
			owner.Source.NamespaceUID, owner.MutationPermission.ParentUID, *row.CombinationHash, combination.Owner)
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		if err := s.mutations.injector.Inject("release-owned-variant-retired-combination", failureAfter); err != nil {
			return err
		}
	}
	if retiredCombination != nil && (combination == nil || !combination.Owner.Owned) {
		if err := s.mutations.injector.Inject("close-owned-variant-retired-legacy-combination", failureBefore); err != nil {
			return err
		}
		// Retirement permits a negative slot, never reconstruction of live ownership.
		if _, err := s.CloseProductVariantUnstartedCombinationClaim(ctx, datastore.ProductVariantCombinationClaimEvidence{
			NamespaceUID: owner.Source.NamespaceUID, ProductUID: owner.MutationPermission.ParentUID,
			Hash: retiredCombination.Hash, CanonicalBytes: retiredCombination.Bytes,
			VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp,
			OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence,
		}); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("close-owned-variant-retired-legacy-combination", failureAfter); err != nil {
			return err
		}
	}
	for _, claim := range claims {
		if err := s.mutations.injector.Inject("release-owned-variant-retired-claim", failureBefore); err != nil {
			return err
		}
		applied, err := s.releaseRetiredProductVariantClaim(ctx, owner.Source.Identity, owner.Source.ResourceVersion, claim.sku, claim.owner)
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		if err := s.mutations.injector.Inject("release-owned-variant-retired-claim", failureAfter); err != nil {
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) closeProductVariantNamespaceMutationGuards(ctx context.Context, owner datastore.ProductVariantNamespaceOperation, committed bool) error {
	if committed {
		if err := s.closeProductVariantNamespaceCommittedSource(ctx, owner); err != nil {
			return fmt.Errorf("scylla: close committed source: %w", err)
		}
		if err := s.completeProductVariantNamespaceCommittedTarget(ctx, owner); err != nil {
			return fmt.Errorf("scylla: settle committed target: %w", err)
		}
		if owner.Kind == datastore.ProductVariantMutationAttach {
			if err := s.CloseProductVariantNamespaceSourceClock(ctx, owner); err != nil {
				return err
			}
			if _, err := s.CloseProductVariantNamespaceRelation(ctx, owner); err != nil {
				return err
			}
			if err := s.qualifyProductVariantNamespaceAttachmentClaims(ctx, owner); err != nil {
				return err
			}
			if err := s.repairProductVariantNamespaceCommittedDiscovery(ctx, owner); err != nil {
				return err
			}
			if err := s.publishProductVariantNamespaceParentDependent(ctx, owner); err != nil {
				return err
			}
			if err := s.publishProductVariantNamespaceOwnerPage(ctx, owner); err != nil {
				return err
			}
			if err := s.verifyProductVariantNamespaceOwnerPage(ctx, owner); err != nil {
				return err
			}
			if err := s.publishProductVariantNamespaceRepositoryMembership(ctx, owner); err != nil {
				return err
			}
			if err := s.CloseProductVariantNamespaceTargetPending(ctx, owner); err != nil {
				return err
			}
			if err := s.CloseProductVariantNamespaceTargetDiscovery(ctx, owner); err != nil {
				return err
			}
			return s.qualifyProductVariantNamespaceLiveDomain(ctx, owner)
		}
		if owner.Kind == datastore.ProductVariantMutationRemove {
			if err := s.publishProductVariantNamespaceUIDRetirement(ctx, owner); err != nil {
				return fmt.Errorf("scylla: publish retired UID: %w", err)
			}
			if err := s.closeProductVariantNamespaceRetiredRepositoryMembership(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close retired repository membership: %w", err)
			}
			if err := s.closeProductVariantNamespaceRetiredOwnerPage(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close retired owner page: %w", err)
			}
			if err := s.verifyProductVariantNamespaceOwnerPage(ctx, owner); err != nil {
				return fmt.Errorf("scylla: verify retired owner page: %w", err)
			}
			if err := s.closeProductVariantNamespaceRetiredClaims(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close retired claims: %w", err)
			}
			if err := s.CloseProductVariantNamespaceTargetPending(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close retired target pending: %w", err)
			}
			if err := s.CloseProductVariantNamespaceTargetDiscovery(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close retired target discovery: %w", err)
			}
			if err := s.CloseProductVariantNamespaceSourceClock(ctx, owner); err != nil {
				return fmt.Errorf("scylla: close retired source clock: %w", err)
			}
			if owner.RelationPermission != nil {
				if _, err := s.CloseProductVariantNamespaceRelation(ctx, owner); err != nil {
					return fmt.Errorf("scylla: close retired relation: %w", err)
				}
			}
			if err := s.qualifyProductVariantNamespaceRetiredDomain(ctx, owner); err != nil {
				return fmt.Errorf("scylla: qualify retired domain: %w", err)
			}
			return nil
		}
	} else {
		if _, err := planProductVariantNamespaceTargetAbort(owner); err != nil {
			return err
		}
		if err := s.AbortProductVariantNamespaceSource(ctx, owner); err != nil {
			return err
		}
		if owner.SKUClaimPermission != nil {
			if err := s.CloseProductVariantNamespaceSKUClaim(ctx, owner); err != nil {
				return err
			}
		}
		if owner.CombinationClaimPermission != nil {
			if err := s.CloseProductVariantNamespaceCombinationClaim(ctx, owner); err != nil {
				return err
			}
		}
		if err := s.CloseProductVariantNamespaceTarget(ctx, owner); err != nil {
			return err
		}
	}
	if err := s.CloseProductVariantNamespaceTargetPending(ctx, owner); err != nil {
		return err
	}
	if err := s.CloseProductVariantNamespaceTargetDiscovery(ctx, owner); err != nil {
		return err
	}
	if err := s.CloseProductVariantNamespaceSourceClock(ctx, owner); err != nil {
		return err
	}
	if owner.RelationPermission != nil {
		if _, err := s.CloseProductVariantNamespaceRelation(ctx, owner); err != nil {
			return err
		}
	}
	return nil
}

// closeProductVariantNamespaceOperation releases the fence and applies the
// operation's change to the live ProductVariant count in the same LWT: +1 for a
// committed creation, -1 for a committed removal, 0 otherwise.
func (s *scyllaDatastore) closeProductVariantNamespaceOperation(ctx context.Context, namespaceUID gocql.UUID, owner datastore.ProductVariantNamespaceOperation,
	expected string, variants, delta int64) error {
	if variants+delta < 0 {
		return fmt.Errorf("%w: namespace catalog fence %s would count %d ProductVariants", datastore.ErrRepairRequired, namespaceUID, variants+delta)
	}
	closed := owner
	closed.Phase = datastore.ProductVariantNamespaceClosed
	closedRaw, err := encodeNamespaceCatalogOwner(closed)
	if err != nil {
		return err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET pending=?,owner_operation=?,variants=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=? AND variants=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(int64(0), closedRaw, variants+delta, namespaceUID, owner.Epoch, int64(1), expected, variants).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: release recovered Namespace catalog operation: %w", err)
	}
	if !applied {
		current, err := s.readNamespaceCatalogFence(ctx, namespaceUID)
		if err != nil {
			return err
		}
		if current.Epoch != owner.Epoch || current.Pending != 0 || current.OwnerOperation == nil || *current.OwnerOperation != closedRaw {
			return datastore.ErrConflict
		}
	}
	return nil
}

func (s *scyllaDatastore) ReserveProductVariantNamespaceSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantMutationIntent) (*datastore.ProductVariant, error) {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	reserve, err := s.prepareProductVariantNamespaceSourceReservation(ctx, operation, intent)
	if err != nil {
		return nil, err
	}
	return reserve()
}

func (s *scyllaDatastore) prepareProductVariantNamespaceSourceReservation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantMutationIntent) (func() (*datastore.ProductVariant, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespaceCoordinating || intent.OperationID != operation.OperationID ||
		intent.Kind != operation.Kind || intent.Identity != operation.Source.Identity ||
		intent.ExpectedResourceVersion != operation.Source.ResourceVersion {
		return nil, datastore.ErrInvalidArgument
	}
	if permission := operation.RelationPermission; permission != nil &&
		(intent.ParentUID != permission.Key.ProductUID || intent.ParentEpoch != permission.Epoch+1) {
		return nil, datastore.ErrInvalidArgument
	}
	if claim := operation.SKUClaimPermission; claim != nil &&
		(len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 1 || intent.NewClaimKeys[0] != "sku:"+claim.SKU) {
		return nil, datastore.ErrInvalidArgument
	}
	if claim := operation.CombinationClaimPermission; claim != nil &&
		(len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 1 || intent.NewClaimKeys[0] != "combination:"+claim.Hash) {
		return nil, datastore.ErrInvalidArgument
	}
	if err := matchNamespaceCatalogMutation(operation, intent); err != nil {
		return nil, err
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	if intent.Kind == datastore.ProductVariantMutationCreate {
		return nil, datastore.ErrInvalidArgument
	}
	if _, err := datastore.EncodeProductVariantMutationIntent(intent); err != nil {
		return nil, err
	}
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil || *fence.OwnerOperation != raw {
		return nil, datastore.ErrConflict
	}
	if permission := operation.RelationPermission; permission != nil {
		head, _, err := s.readProductVariantRelationHead(ctx, permission.Key)
		if err != nil {
			return nil, err
		}
		binding, err := datastore.DecodeProductVariantRelationIntent(head, permission.Key, intent.ParentEpoch, operation.OperationID)
		if err != nil {
			return nil, err
		}
		expected, err := json.Marshal(intent)
		if err != nil {
			return nil, err
		}
		actual, err := json.Marshal(binding.Mutation)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(expected, actual) || (binding.VariantWriteFence != "" && binding.VariantWriteFence != operation.ReservationWriteFence) {
			return nil, datastore.ErrConflict
		}
	}
	permission := operation.Source
	row, err := s.readProductVariantSource(ctx, permission.Identity.Namespace, permission.CreationTimestamp, permission.Identity.UID)
	if err != nil {
		return nil, err
	}
	source, err := row.source()
	if err != nil {
		return nil, err
	}
	if row.NamespaceUID.String() != permission.NamespaceUID || source.Name != permission.Identity.Name ||
		!source.CreationTimestamp.Equal(permission.CreationTimestamp) || source.ResourceVersion != permission.ResourceVersion {
		return nil, datastore.ErrConflict
	}
	if operation.Kind == datastore.ProductVariantMutationRemove {
		if err := matchProductVariantRetirementSource(operation, row, source); err != nil {
			return nil, err
		}
	}
	next := *source
	next.MutationIntent = nil
	next.WriteFence = permission.BeforeWriteFence
	if err := datastore.ReserveProductVariantMutation(&next, intent, operation.ReservationWriteFence); err != nil {
		return nil, err
	}
	pending := len(source.MutationIntent) != 0
	if pending {
		if source.WriteFence != operation.ReservationWriteFence || !bytes.Equal(source.MutationIntent, next.MutationIntent) {
			return nil, datastore.ErrConflict
		}
	} else if source.WriteFence != permission.BeforeWriteFence {
		return nil, datastore.ErrConflict
	}
	// The frozen source token, not the preceding owner read, fences a late CAS.
	return func() (*datastore.ProductVariant, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !pending {
			bucket := variantPendingBucket(row.NamespaceUID, row.UID)
			applied, err := s.compareProductVariantSourceToken(ctx, row, &next, &bucket)
			if err != nil {
				return nil, err
			}
			if applied {
				return &next, nil
			}
		}
		current, err := s.readProductVariantSource(ctx, permission.Identity.Namespace, permission.CreationTimestamp, permission.Identity.UID)
		if err != nil {
			return nil, err
		}
		retained, err := current.source()
		if err != nil {
			return nil, err
		}
		if current.NamespaceUID == row.NamespaceUID && current.TranslationSourceIdentity == row.TranslationSourceIdentity &&
			reflect.DeepEqual(current.DeletionTimestamp, row.DeletionTimestamp) &&
			retained.Name == permission.Identity.Name && retained.ResourceVersion == permission.ResourceVersion &&
			retained.WriteFence == operation.ReservationWriteFence && bytes.Equal(retained.MutationIntent, next.MutationIntent) {
			return retained, nil
		}
		return nil, datastore.ErrConflict
	}, nil
}
