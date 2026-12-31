// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type productVariantClaimOwner struct {
	VariantUID        string
	CreationTimestamp time.Time
	OperationID       string
	WriteFence        string
	DiscoveryBucket   *string
	Closed            bool
	Owned             bool
}

func (s *scyllaDatastore) beginProductVariantClaim(ctx context.Context) (context.Context, func(), error) {
	return s.variantOperationBudget.Begin(ctx, 2*time.Second)
}

const productVariantClosedClaimFormat = "pv-claim-closed/"
const productVariantClosedClaimPrefix = productVariantClosedClaimFormat + "v1/"
const productVariantOwnedClaimFormat = "pv-claim-owned/"
const productVariantOwnedClaimPrefix = productVariantOwnedClaimFormat + "v1/"

type productVariantClaimCursor struct {
	SKU          bool
	Shard        int
	NamespaceUID string
	Value        string
}

type productVariantClaimEntry struct {
	NamespaceUID string
	Value        string
	Owner        *productVariantClaimOwner
}

type productVariantClaimPage struct {
	Items []productVariantClaimEntry
	Next  *productVariantClaimCursor
}

type productVariantInitialClaimMaintenanceCursor struct {
	Version int
	SKU     bool
	Shard   int
	After   *productVariantClaimCursor
}

func (s *scyllaDatastore) recoverProductVariantInitialClaimMaintenanceTurn(ctx context.Context) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	const scope = "VariantInitialClaims"
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 6*datastore.MaxProductVariantIntentBytes+4096)
	reset := func() error {
		return s.advanceProductVariantInitialClaimMaintenanceCursor(ctx, previous, productVariantInitialClaimMaintenanceCursor{Version: 1})
	}
	if err != nil {
		if errors.Is(err, datastore.ErrRepairRequired) && previous != nil {
			return errors.Join(err, reset())
		}
		return err
	}
	current := productVariantInitialClaimMaintenanceCursor{Version: 1}
	if previous != nil {
		decoder := json.NewDecoder(strings.NewReader(*previous))
		decoder.DisallowUnknownFields()
		if !json.Valid([]byte(*previous)) || decoder.Decode(&current) != nil ||
			current.Version != 1 || current.Shard < 0 || current.Shard >= 64 {
			return errors.Join(datastore.ErrRepairRequired, reset())
		}
	}
	page, err := s.readProductVariantClaimPage(ctx, current.SKU, current.Shard, current.After, 1)
	if errors.Is(err, datastore.ErrInvalidArgument) {
		return errors.Join(datastore.ErrRepairRequired, reset())
	}
	if err != nil {
		return err
	}
	var held error
	for _, entry := range page.Items {
		if err := s.recoverProductVariantInitialClaim(ctx, entry, current.SKU); err != nil {
			held = errors.Join(held, err)
		}
	}
	current.After = page.Next
	if current.After == nil {
		current.Shard = (current.Shard + 1) % 64
		if current.Shard == 0 {
			current.SKU = !current.SKU
		}
	}
	return errors.Join(held, s.advanceProductVariantInitialClaimMaintenanceCursor(ctx, previous, current))
}

func (s *scyllaDatastore) advanceProductVariantInitialClaimMaintenanceCursor(ctx context.Context, previous *string, current productVariantInitialClaimMaintenanceCursor) error {
	next, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("advance-variant-initial-claims", failureBefore); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, "VariantInitialClaims", translationTargetMaintenanceRoot, previous, string(next)); err != nil {
		return err
	}
	return s.mutations.injector.Inject("advance-variant-initial-claims", failureAfter)
}

func (s *scyllaDatastore) recoverProductVariantInitialClaim(ctx context.Context, entry productVariantClaimEntry, sku bool) error {
	owner := entry.Owner
	if owner.Closed || owner.Owned {
		return nil
	}
	var route struct {
		Namespace         string      `db:"namespace"`
		CreationTimestamp time.Time   `db:"creation_timestamp"`
		NamespaceUID      *gocql.UUID `db:"namespace_uid"`
		Name              *string     `db:"initial_name"`
		OperationID       *string     `db:"initial_operation_id"`
		WriteFence        *string     `db:"initial_write_fence"`
	}
	err := s.session.Query(`SELECT namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence
		FROM product_variants_by_uid WHERE uid=?`, nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(mustParseUUID(owner.VariantUID)).GetRelease(&route)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if route.NamespaceUID == nil && route.Name == nil && route.OperationID == nil && route.WriteFence == nil {
		return nil
	}
	if route.Namespace == "" || route.NamespaceUID == nil || route.Name == nil || route.OperationID == nil || route.WriteFence == nil ||
		route.CreationTimestamp.IsZero() || *route.Name == "" || *route.OperationID == "" || *route.WriteFence == "" {
		return datastore.ErrRepairRequired
	}
	if route.NamespaceUID.String() != entry.NamespaceUID || !scyllaTimestampEqual(route.CreationTimestamp, owner.CreationTimestamp) ||
		*route.OperationID != owner.OperationID || *route.WriteFence != owner.WriteFence {
		return nil
	}
	row, err := s.readProductVariantSourceAuthority(ctx, route.Namespace, owner.CreationTimestamp, owner.VariantUID)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.TranslationRetired == nil || !*row.TranslationRetired {
		return nil
	}
	var proof translationTargetSourceRecord
	if json.Unmarshal([]byte(row.TranslationSourceIdentity), &proof) != nil {
		return datastore.ErrRepairRequired
	}
	if !proof.Canceled {
		return nil
	}
	// The initial UID allocation and irreversible seal fence publication independently of discovery.
	identity := datastore.ProductVariantIdentity{Namespace: route.Namespace, Name: *route.Name, UID: owner.VariantUID}
	_, err = s.releaseCancelledProductVariantInitialClaim(ctx, identity, entry.NamespaceUID, entry.Value, sku, *owner)
	return err
}

func productVariantClaimBucket(uid uuid.UUID) string {
	return fmt.Sprintf("pv-claim-v1/%02d", crc32.ChecksumIEEE(uid[:])%64)
}

func (s *scyllaDatastore) reserveProductVariantClaimSlot(ctx context.Context, namespaceUID, value string, sku bool,
	owner productVariantClaimOwner) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	namespace, err := uuid.Parse(namespaceUID)
	if err != nil || namespace == uuid.Nil {
		return datastore.ErrInvalidArgument
	}
	uid, err := uuid.Parse(owner.VariantUID)
	if err != nil || uid == uuid.Nil || !validProductVariantClaimReleaseValue(value, owner) ||
		owner.CreationTimestamp.IsZero() || owner.OperationID == "" || owner.WriteFence == "" ||
		owner.Closed || strings.HasPrefix(owner.OperationID, productVariantClosedClaimFormat) ||
		strings.HasPrefix(owner.OperationID, productVariantOwnedClaimFormat) {
		return datastore.ErrInvalidArgument
	}
	storedOperation := owner.OperationID
	if owner.Owned {
		operation, err := uuid.Parse(owner.OperationID)
		if err != nil || operation == uuid.Nil || operation.String() != owner.OperationID ||
			len(value)+len(owner.OperationID)+len(owner.WriteFence) > datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
			return datastore.ErrInvalidArgument
		}
		storedOperation = productVariantOwnedClaimPrefix + owner.OperationID
	}
	table, column := "product_variant_names_by_key", "name"
	if sku {
		table, column = "product_variant_skus_by_key", "sku"
	}
	// The existing text partition column stores the namespace UID, not its
	// mutable/reusable display name. No applied migration needs reinterpretation.
	scope := namespace.String()
	created := owner.CreationTimestamp.UTC().Truncate(time.Millisecond)
	bucket := productVariantClaimBucket(uid)
	statement := fmt.Sprintf("INSERT INTO %s (namespace,%s,uid,creation_timestamp,operation_id,write_fence,claim_bucket) VALUES (?,?,?,?,?,?,?) IF NOT EXISTS", table, column)
	applied, err := s.session.Session.Query(statement, scope, value, gocql.UUID(uid), created, storedOperation, owner.WriteFence, bucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: reserve ProductVariant claim: %w", err)
	}
	if applied {
		return nil
	}
	current, err := s.readProductVariantClaimOwner(ctx, scope, value, sku)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if current.Closed {
		if current.VariantUID == uid.String() {
			return datastore.ErrConflict
		}
		return datastore.ErrProjectionNotReady
	}
	if current.VariantUID != uid.String() {
		return datastore.ErrAlreadyExists
	}
	if !current.CreationTimestamp.Equal(created) || current.OperationID != owner.OperationID || current.WriteFence != owner.WriteFence {
		return datastore.ErrConflict
	}
	if current.DiscoveryBucket == nil {
		return datastore.ErrProjectionNotReady
	}
	if *current.DiscoveryBucket != bucket {
		return datastore.ErrRepairRequired
	}
	if owner.Owned && !current.Owned {
		return s.markProductVariantClaimOwned(ctx, scope, value, sku, owner)
	}
	return nil
}

func (s *scyllaDatastore) markProductVariantClaimOwned(ctx context.Context, scope, value string, sku bool, owner productVariantClaimOwner) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	current, err := s.readProductVariantClaimOwner(ctx, scope, value, sku)
	if err != nil {
		return err
	}
	if current.Closed || !productVariantClaimOwnerMatches(current, owner) {
		return datastore.ErrConflict
	}
	bucket := productVariantClaimBucket(uuid.MustParse(owner.VariantUID))
	if current.DiscoveryBucket == nil {
		return datastore.ErrProjectionNotReady
	}
	if *current.DiscoveryBucket != bucket {
		return datastore.ErrRepairRequired
	}
	if current.Owned {
		return nil
	}
	table, column := "product_variant_names_by_key", "name"
	if sku {
		table, column = "product_variant_skus_by_key", "sku"
	}
	if err := s.mutations.injector.Inject("own-variant-claim", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(fmt.Sprintf(`UPDATE %s SET operation_id=? WHERE namespace=? AND %s=?
		IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND claim_bucket=?`, table, column),
		productVariantOwnedClaimPrefix+owner.OperationID, scope, value, mustParseUUID(owner.VariantUID),
		owner.CreationTimestamp.UTC().Truncate(time.Millisecond), current.OperationID, owner.WriteFence, bucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: mark owned ProductVariant claim: %w", err)
	}
	if !applied {
		current, err := s.readProductVariantClaimOwner(ctx, scope, value, sku)
		if err != nil {
			return err
		}
		if !current.Owned || current.Closed || !productVariantClaimOwnerMatches(current, owner) ||
			current.DiscoveryBucket == nil || *current.DiscoveryBucket != bucket {
			return datastore.ErrConflict
		}
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantClaimOwner(ctx context.Context, namespaceUID, value string, sku bool) (*productVariantClaimOwner, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	table, column := "product_variant_names_by_key", "name"
	if sku {
		table, column = "product_variant_skus_by_key", "sku"
	}
	var owner productVariantClaimOwner
	var uid gocql.UUID
	statement := fmt.Sprintf("SELECT uid,creation_timestamp,operation_id,write_fence,claim_bucket FROM %s WHERE namespace=? AND %s=?", table, column)
	err = s.session.Session.Query(statement, namespaceUID, value).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&uid, &owner.CreationTimestamp, &owner.OperationID, &owner.WriteFence, &owner.DiscoveryBucket)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: inspect ProductVariant claim: %w", err)
	}
	if uid == (gocql.UUID{}) || owner.CreationTimestamp.IsZero() || owner.OperationID == "" || owner.WriteFence == "" {
		return nil, datastore.ErrRepairRequired
	}
	remaining := datastore.MaxProductVariantIntentBytes - len(value)
	for _, field := range []string{owner.OperationID, owner.WriteFence} {
		if len(field) > remaining {
			return nil, datastore.ErrRepairRequired
		}
		remaining -= len(field)
	}
	owner.VariantUID = uid.String()
	if err := decodeProductVariantClaimOperation(&owner, uuid.UUID(uid)); err != nil {
		return nil, err
	}
	return &owner, nil
}

func decodeProductVariantClaimOperation(owner *productVariantClaimOwner, uid uuid.UUID) error {
	prefix := ""
	switch {
	case strings.HasPrefix(owner.OperationID, productVariantClosedClaimFormat):
		prefix, owner.Closed = productVariantClosedClaimPrefix, true
	case strings.HasPrefix(owner.OperationID, productVariantOwnedClaimFormat):
		prefix = productVariantOwnedClaimPrefix
	}
	if prefix != "" {
		if !strings.HasPrefix(owner.OperationID, prefix) {
			return datastore.ErrRepairRequired
		}
		operation := strings.TrimPrefix(owner.OperationID, prefix)
		id, err := uuid.Parse(operation)
		if err != nil || id == uuid.Nil || id.String() != operation ||
			owner.DiscoveryBucket == nil || *owner.DiscoveryBucket != productVariantClaimBucket(uid) {
			return datastore.ErrRepairRequired
		}
		owner.OperationID, owner.Owned = operation, true
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantUnstartedSKUClaim(ctx context.Context, permission datastore.ProductVariantSKUClaimEvidence) (bool, error) {
	return s.closeProductVariantUnstartedClaim(ctx, permission.NamespaceUID, permission.SKU, true, productVariantClaimOwner{
		VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: permission.OperationID, WriteFence: permission.WriteFence,
	})
}

func (s *scyllaDatastore) closeProductVariantUnstartedClaim(ctx context.Context, namespaceUID, value string, sku bool, owner productVariantClaimOwner) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	namespace, err := uuid.Parse(namespaceUID)
	if err != nil || namespace == uuid.Nil {
		return false, datastore.ErrInvalidArgument
	}
	uid, err := uuid.Parse(owner.VariantUID)
	if err != nil || uid == uuid.Nil {
		return false, datastore.ErrInvalidArgument
	}
	owner.VariantUID = uid.String()
	operation, err := uuid.Parse(owner.OperationID)
	owner.CreationTimestamp = owner.CreationTimestamp.UTC().Truncate(time.Millisecond)
	if err != nil || operation == uuid.Nil || operation.String() != owner.OperationID ||
		owner.CreationTimestamp.IsZero() || owner.WriteFence == "" ||
		!validProductVariantClaimReleaseValue(value, owner) ||
		len(value)+len(owner.OperationID)+len(owner.WriteFence) > datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
		return false, datastore.ErrInvalidArgument
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	table, column := "product_variant_names_by_key", "name"
	if sku {
		table, column = "product_variant_skus_by_key", "sku"
	}
	// Retain a positive row, not a DELETE tombstone: an old IF NOT EXISTS
	// grant must keep losing after recovery and subsequent release attempts.
	statement := fmt.Sprintf(`INSERT INTO %s
		(namespace,%s,uid,creation_timestamp,operation_id,write_fence,claim_bucket)
		VALUES (?,?,?,?,?,?,?) IF NOT EXISTS`, table, column)
	applied, err := s.session.Session.Query(statement,
		namespace.String(), value, gocql.UUID(uid), owner.CreationTimestamp,
		productVariantClosedClaimPrefix+owner.OperationID, owner.WriteFence, productVariantClaimBucket(uid)).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: close unstarted ProductVariant claim: %w", err)
	}
	if applied {
		return true, nil
	}
	current, err := s.readProductVariantClaimOwner(ctx, namespace.String(), value, sku)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, datastore.ErrRepairRequired
	}
	if err != nil {
		return false, err
	}
	if current.Closed && productVariantClaimOwnerMatches(current, owner) {
		return false, nil
	}
	return false, datastore.ErrConflict
}

// The caller must first prove that the source grant was irrevocably closed.
func (s *scyllaDatastore) closeProductVariantClaimGrant(ctx context.Context, namespaceUID, value string, sku bool, owner productVariantClaimOwner) (bool, error) {
	for range 4 {
		_, err := s.closeProductVariantUnstartedClaim(ctx, namespaceUID, value, sku, owner)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, datastore.ErrConflict) {
			return false, err
		}
		current, err := s.readProductVariantClaimOwner(ctx, namespaceUID, value, sku)
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !productVariantClaimOwnerMatches(current, owner) {
			return false, datastore.ErrConflict
		}
		if current.Closed {
			return true, nil
		}
		applied, err := s.closeProductVariantLiveClaim(ctx, namespaceUID, value, sku, current)
		if err != nil || applied {
			return applied, err
		}
	}
	return false, datastore.ErrConflict
}

func productVariantClaimOwnerMatches(current *productVariantClaimOwner, owner productVariantClaimOwner) bool {
	return current.VariantUID == owner.VariantUID && scyllaTimestampEqual(current.CreationTimestamp, owner.CreationTimestamp) &&
		current.OperationID == owner.OperationID && current.WriteFence == owner.WriteFence
}

func validateProductVariantInitialCreatePermission(operation datastore.ProductVariantNamespaceOperation) error {
	p := operation.InitialCreate
	if operation.Kind != datastore.ProductVariantMutationCreate || p == nil || p.Candidate == nil {
		return datastore.ErrInvalidArgument
	}
	v := p.Candidate
	if v.Namespace != operation.Source.Identity.Namespace || v.Name != operation.Source.Identity.Name ||
		v.UID != operation.Source.Identity.UID || !v.CreationTimestamp.Equal(operation.Source.CreationTimestamp) ||
		v.ResourceVersion != operation.Source.ResourceVersion ||
		len(v.MutationIntent) != 0 || v.WriteFence != "" || (v.SKU != "" && strings.TrimSpace(v.SKU) == "") ||
		v.TranslationTargetSource != (datastore.TranslationTargetSourceIdentity{}) ||
		(p.SKUBefore != nil && v.SKU == "") ||
		(p.RecoveringFromCoordinating && operation.Phase != datastore.ProductVariantNamespaceRecovering &&
			operation.Phase != datastore.ProductVariantNamespaceClosed) {
		return datastore.ErrInvalidArgument
	}
	for _, before := range []*datastore.ProductVariantInitialClaimBefore{p.NameBefore, p.SKUBefore} {
		if before == nil {
			continue
		}
		for _, value := range []string{before.VariantUID, before.OperationID} {
			id, err := uuid.Parse(value)
			if err != nil || id == uuid.Nil || id.String() != value {
				return datastore.ErrInvalidArgument
			}
		}
		if before.CreationTimestamp.IsZero() || !before.CreationTimestamp.Equal(before.CreationTimestamp.UTC().Truncate(time.Millisecond)) ||
			before.WriteFence == "" || (before.VariantUID == v.UID && before.CreationTimestamp.Equal(v.CreationTimestamp)) {
			return datastore.ErrInvalidArgument
		}
	}
	if operation.MutationPermission != nil {
		digest, err := datastore.ProductVariantMutationDigest(v)
		if err != nil || digest != operation.MutationPermission.CandidateDigest {
			return datastore.ErrInvalidArgument
		}
	}
	return nil
}

// FreezeProductVariantNamespaceInitialClaims persists the complete candidate and
// the exact claim before-images. It performs no downstream grant.
func (s *scyllaDatastore) FreezeProductVariantNamespaceInitialClaims(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, candidate *datastore.ProductVariant) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Kind != datastore.ProductVariantMutationCreate || operation.Phase != datastore.ProductVariantNamespacePreparing || candidate == nil {
		return nil, datastore.ErrInvalidArgument
	}
	if candidate.WriteFence != "" || len(candidate.MutationIntent) != 0 ||
		candidate.TranslationTargetSource != (datastore.TranslationTargetSourceIdentity{}) {
		return nil, datastore.ErrInvalidArgument
	}
	rawCandidate, err := json.Marshal(candidate)
	if err != nil || len(rawCandidate) > datastore.MaxProductVariantIntentBytes {
		return nil, datastore.ErrInvalidArgument
	}
	var frozen datastore.ProductVariant
	if err := json.Unmarshal(rawCandidate, &frozen); err != nil {
		return nil, datastore.ErrInvalidArgument
	}
	before, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	next := operation
	next.InitialCreate = &datastore.ProductVariantInitialCreatePermission{Candidate: &frozen}
	if err := validateProductVariantInitialCreatePermission(next); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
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
	if current.InitialCreate != nil {
		base := current
		base.InitialCreate = operation.InitialCreate
		raw, err := encodeNamespaceCatalogOwner(base)
		if err != nil || raw != before || !reflect.DeepEqual(current.InitialCreate.Candidate, &frozen) {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if operation.InitialCreate != nil || *fence.OwnerOperation != before {
		return nil, datastore.ErrConflict
	}
	if _, err := s.readProductVariantNamespacePreparationSource(ctx, operation); err != nil {
		return nil, err
	}
	for _, entry := range []struct {
		value string
		sku   bool
		dest  **datastore.ProductVariantInitialClaimBefore
	}{
		{frozen.Name, false, &next.InitialCreate.NameBefore},
		{frozen.SKU, true, &next.InitialCreate.SKUBefore},
	} {
		if entry.sku && entry.value == "" {
			continue
		}
		owner := productVariantClaimOwner{OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence}
		if !validProductVariantClaimReleaseValue(entry.value, owner) ||
			len(entry.value)+len(owner.OperationID)+len(owner.WriteFence) > datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
			return nil, datastore.ErrInvalidArgument
		}
		claim, err := s.readProductVariantClaimOwner(ctx, operation.Source.NamespaceUID, entry.value, entry.sku)
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !claim.Closed || !claim.Owned {
			return nil, datastore.ErrAlreadyExists
		}
		uid := uuid.MustParse(claim.VariantUID)
		if claim.DiscoveryBucket == nil || *claim.DiscoveryBucket != productVariantClaimBucket(uid) {
			return nil, datastore.ErrProjectionNotReady
		}
		*entry.dest = &datastore.ProductVariantInitialClaimBefore{
			VariantUID: claim.VariantUID, CreationTimestamp: claim.CreationTimestamp,
			OperationID: claim.OperationID, WriteFence: claim.WriteFence,
		}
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
		return nil, fmt.Errorf("scylla: freeze initial ProductVariant claims: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func (s *scyllaDatastore) closeProductVariantNamespaceInitialClaims(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if err := validateProductVariantInitialCreatePermission(operation); err != nil {
		return err
	}
	p := operation.InitialCreate
	owner := productVariantClaimOwner{VariantUID: operation.Source.Identity.UID, CreationTimestamp: operation.Source.CreationTimestamp,
		OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence}
	for _, entry := range []struct {
		value  string
		sku    bool
		before *datastore.ProductVariantInitialClaimBefore
	}{{p.Candidate.Name, false, p.NameBefore}, {p.Candidate.SKU, true, p.SKUBefore}} {
		if entry.sku && entry.value == "" {
			continue
		}
		if entry.before != nil {
			previous := productVariantClaimOwner{VariantUID: entry.before.VariantUID, CreationTimestamp: entry.before.CreationTimestamp,
				OperationID: entry.before.OperationID, WriteFence: entry.before.WriteFence}
			err := s.replaceProductVariantRetainedClaim(ctx, operation.Source.NamespaceUID, entry.value, entry.sku, owner, previous, true)
			if err == nil {
				continue
			}
			if !errors.Is(err, datastore.ErrConflict) {
				return err
			}
		}
		closed, err := s.closeProductVariantClaimGrant(ctx, operation.Source.NamespaceUID, entry.value, entry.sku, owner)
		if err != nil {
			return err
		}
		if !closed {
			return datastore.ErrConflict
		}
	}
	return nil
}

// ReserveProductVariantNamespaceInitialClaims consumes only the frozen slot
// permissions; recovery closes both slots before releasing the Namespace.
func (s *scyllaDatastore) ReserveProductVariantNamespaceInitialClaims(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if operation.InitialCreate == nil || operation.MutationPermission == nil || operation.SourceClockPermission == nil ||
		operation.TargetPermission == nil || operation.TargetWritePermission == nil {
		return datastore.ErrInvalidArgument
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return err
	}
	operation, err = decodeNamespaceCatalogOwner(raw)
	if err != nil {
		return err
	}
	if err := s.validateProductVariantNamespaceInitialGrant(ctx, operation); err != nil {
		return err
	}
	p := operation.InitialCreate
	owner := productVariantClaimOwner{VariantUID: operation.Source.Identity.UID, CreationTimestamp: operation.Source.CreationTimestamp,
		OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence, Owned: true}
	for _, entry := range []struct {
		value  string
		sku    bool
		before *datastore.ProductVariantInitialClaimBefore
	}{{p.Candidate.Name, false, p.NameBefore}, {p.Candidate.SKU, true, p.SKUBefore}} {
		if entry.sku && entry.value == "" {
			continue
		}
		if err := s.mutations.injector.Inject("grant-owned-variant-initial-claim", failureBefore); err != nil {
			return err
		}
		if entry.before == nil {
			if err := s.reserveProductVariantClaimSlot(ctx, operation.Source.NamespaceUID, entry.value, entry.sku, owner); err != nil {
				return err
			}
		} else {
			previous := productVariantClaimOwner{VariantUID: entry.before.VariantUID, CreationTimestamp: entry.before.CreationTimestamp,
				OperationID: entry.before.OperationID, WriteFence: entry.before.WriteFence}
			if err := s.replaceProductVariantRetainedClaim(ctx, operation.Source.NamespaceUID, entry.value, entry.sku, owner, previous, false); err != nil {
				return err
			}
		}
		if err := s.mutations.injector.Inject("grant-owned-variant-initial-claim", failureAfter); err != nil {
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) FreezeProductVariantNamespaceSKUClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, sku string) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespacePreparing || operation.Kind != datastore.ProductVariantMutationUpdate {
		return nil, datastore.ErrInvalidArgument
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	next := operation
	next.SKUClaimPermission = &datastore.ProductVariantSKUClaimEvidence{
		NamespaceUID: operation.Source.NamespaceUID, SKU: sku, VariantUID: operation.Source.Identity.UID,
		CreationTimestamp: operation.Source.CreationTimestamp, OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence,
	}
	if _, err := encodeNamespaceCatalogOwner(next); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.OwnerOperation == nil || fence.Epoch != operation.Epoch || fence.Pending != 1 {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.SKUClaimPermission != nil {
		base := current
		base.SKUClaimPermission = operation.SKUClaimPermission
		base.SKUClaimBefore = operation.SKUClaimBefore
		before, err := encodeNamespaceCatalogOwner(base)
		if err != nil || before != raw || current.SKUClaimPermission.SKU != sku {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if operation.SKUClaimPermission != nil || *fence.OwnerOperation != raw {
		return nil, datastore.ErrConflict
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
	if source.Name != permission.Identity.Name || source.ResourceVersion != permission.ResourceVersion ||
		source.TranslationTargetSource.NamespaceUID != permission.NamespaceUID || source.WriteFence != permission.BeforeWriteFence ||
		len(source.MutationIntent) != 0 || source.SKU != "" || source.DeletionTimestamp != nil {
		return nil, datastore.ErrConflict
	}
	claim, err := s.readProductVariantClaimOwner(ctx, permission.NamespaceUID, sku, true)
	if err == nil {
		if !claim.Closed {
			return nil, datastore.ErrAlreadyExists
		}
		next.SKUClaimBefore = &datastore.ProductVariantSKUClaimEvidence{
			NamespaceUID: permission.NamespaceUID, SKU: sku, VariantUID: claim.VariantUID,
			CreationTimestamp: claim.CreationTimestamp, OperationID: claim.OperationID, WriteFence: claim.WriteFence,
		}
	} else if !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	encoded, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(encoded, mustParseUUID(permission.NamespaceUID), operation.Epoch, int64(1), raw).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze Namespace SKU claim permission: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func (s *scyllaDatastore) ReserveProductVariantNamespaceSKUClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	grant, err := s.prepareProductVariantNamespaceSKUClaim(ctx, operation)
	if err != nil {
		return err
	}
	return grant()
}

func (s *scyllaDatastore) prepareProductVariantNamespaceSKUClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (func() error, error) {
	_, source, err := s.readProductVariantNamespaceSKUClaimSource(ctx, operation)
	if err != nil {
		return nil, err
	}
	if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, true); err != nil {
		return nil, err
	}
	permission := *operation.SKUClaimPermission
	owner := productVariantClaimOwner{VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: permission.OperationID, WriteFence: permission.WriteFence, Owned: true}
	var before *datastore.ProductVariantSKUClaimEvidence
	if operation.SKUClaimBefore != nil {
		captured := *operation.SKUClaimBefore
		before = &captured
	}
	// Consume the persisted slot permission, not fresh source
	// authority. Exact claim closure must precede upstream release.
	return func() error {
		if before != nil {
			return s.replaceProductVariantRetainedSKUClaim(ctx, permission, *before, false)
		}
		return s.reserveProductVariantClaimSlot(ctx, permission.NamespaceUID, permission.SKU, true, owner)
	}, nil
}

func (s *scyllaDatastore) validateProductVariantNamespacePendingSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant, requireBoundHead bool) error {
	if source.WriteFence != operation.ReservationWriteFence || len(source.MutationIntent) == 0 {
		return datastore.ErrConflict
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(source.MutationIntent)
	if err != nil {
		return err
	}
	if intent.Identity != operation.Source.Identity || intent.OperationID != operation.OperationID || intent.Kind != operation.Kind ||
		intent.ExpectedResourceVersion != source.ResourceVersion {
		return datastore.ErrConflict
	}
	if err := matchNamespaceCatalogMutation(operation, intent); err != nil {
		return err
	}
	if claim := operation.CombinationClaimPermission; claim != nil {
		if len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 1 || intent.NewClaimKeys[0] != "combination:"+claim.Hash {
			return datastore.ErrConflict
		}
	} else if claim := operation.SKUClaimPermission; claim != nil {
		if len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 1 || intent.NewClaimKeys[0] != "sku:"+claim.SKU {
			return datastore.ErrConflict
		}
	} else if len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 0 {
		return datastore.ErrProjectionNotReady
	}
	if headPermission := operation.RelationPermission; headPermission != nil {
		if intent.ParentUID != headPermission.Key.ProductUID || intent.ParentEpoch != headPermission.Epoch+1 {
			return datastore.ErrConflict
		}
		head, _, err := s.readProductVariantRelationHead(ctx, headPermission.Key)
		if err != nil {
			return err
		}
		binding, err := datastore.DecodeProductVariantRelationIntent(head, headPermission.Key, intent.ParentEpoch, operation.OperationID)
		if err != nil {
			return err
		}
		actual, err := json.Marshal(binding.Mutation)
		if err != nil {
			return err
		}
		expected, err := json.Marshal(intent)
		if err != nil {
			return err
		}
		if !bytes.Equal(actual, expected) ||
			(binding.VariantWriteFence != "" && binding.VariantWriteFence != operation.ReservationWriteFence) ||
			(requireBoundHead && binding.VariantWriteFence != operation.ReservationWriteFence) {
			return datastore.ErrConflict
		}
	} else {
		bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
		if err != nil {
			return err
		}
		if intent.ParentUID != "" || intent.ParentEpoch != 0 || bound != "" {
			return datastore.ErrProjectionNotReady
		}
	}
	return nil
}

func (s *scyllaDatastore) closeProductVariantNamespaceUnstartedSKUClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if operation.SKUClaimBefore != nil {
		return s.replaceProductVariantRetainedSKUClaim(ctx, *operation.SKUClaimPermission, *operation.SKUClaimBefore, true)
	}
	_, err := s.CloseProductVariantUnstartedSKUClaim(ctx, *operation.SKUClaimPermission)
	return err
}

func (s *scyllaDatastore) replaceProductVariantRetainedSKUClaim(ctx context.Context, permission, before datastore.ProductVariantSKUClaimEvidence, closed bool) error {
	return s.replaceProductVariantRetainedClaim(ctx, permission.NamespaceUID, permission.SKU, true,
		productVariantClaimOwner{VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp, OperationID: permission.OperationID, WriteFence: permission.WriteFence},
		productVariantClaimOwner{VariantUID: before.VariantUID, CreationTimestamp: before.CreationTimestamp, OperationID: before.OperationID, WriteFence: before.WriteFence}, closed)
}

func (s *scyllaDatastore) replaceProductVariantRetainedClaim(ctx context.Context, scope, value string, sku bool, owner, before productVariantClaimOwner, closed bool) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	namespace, err := uuid.Parse(scope)
	if err != nil || namespace == uuid.Nil || namespace.String() != scope {
		return datastore.ErrInvalidArgument
	}
	for _, claim := range []productVariantClaimOwner{owner, before} {
		uid, uidErr := uuid.Parse(claim.VariantUID)
		operation, operationErr := uuid.Parse(claim.OperationID)
		if uidErr != nil || uid == uuid.Nil || uid.String() != claim.VariantUID ||
			operationErr != nil || operation == uuid.Nil || operation.String() != claim.OperationID ||
			claim.CreationTimestamp.IsZero() || claim.WriteFence == "" || !validProductVariantClaimReleaseValue(value, claim) ||
			len(value)+len(claim.OperationID)+len(claim.WriteFence) > datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
			return datastore.ErrInvalidArgument
		}
	}
	prefix := productVariantOwnedClaimPrefix
	if closed {
		prefix = productVariantClosedClaimPrefix
	}
	bucket := productVariantClaimBucket(uuid.MustParse(owner.VariantUID))
	beforeBucket := productVariantClaimBucket(uuid.MustParse(before.VariantUID))
	table, column := "product_variant_names_by_key", "name"
	if sku {
		table, column = "product_variant_skus_by_key", "sku"
	}
	statement := fmt.Sprintf(`UPDATE %s
		SET uid=?,creation_timestamp=?,operation_id=?,write_fence=?,claim_bucket=? WHERE namespace=? AND %s=?
		IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND claim_bucket=?`, table, column)
	applied, err := s.session.Session.Query(statement,
		mustParseUUID(owner.VariantUID), owner.CreationTimestamp.UTC().Truncate(time.Millisecond),
		prefix+owner.OperationID, owner.WriteFence, bucket, scope, value,
		mustParseUUID(before.VariantUID), before.CreationTimestamp.UTC().Truncate(time.Millisecond),
		productVariantClosedClaimPrefix+before.OperationID, before.WriteFence, beforeBucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: consume retained ProductVariant claim permission: %w", err)
	}
	if applied {
		return nil
	}
	current, err := s.readProductVariantClaimOwner(ctx, scope, value, sku)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if !current.Owned || current.Closed != closed || !productVariantClaimOwnerMatches(current, owner) ||
		current.DiscoveryBucket == nil || *current.DiscoveryBucket != bucket {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantNamespaceSKUClaimSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if operation.SKUClaimPermission == nil {
		return nil, nil, datastore.ErrInvalidArgument
	}
	row, source, err := s.readProductVariantNamespaceSource(ctx, operation)
	if err != nil {
		return nil, nil, err
	}
	if source.SKU != "" || source.DeletionTimestamp != nil {
		return nil, nil, datastore.ErrConflict
	}
	return row, source, nil
}

func (s *scyllaDatastore) readProductVariantNamespaceSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespaceCoordinating {
		return nil, nil, datastore.ErrInvalidArgument
	}
	return s.readProductVariantNamespaceSavedSource(ctx, operation)
}

func (s *scyllaDatastore) readProductVariantNamespaceSavedSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	return s.readProductVariantNamespaceSavedSourceVersion(ctx, operation, operation.Source.ResourceVersion)
}

func (s *scyllaDatastore) readProductVariantNamespaceSettlementSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*productVariantSourceRow, *datastore.ProductVariant, bool, error) {
	if operation.RetiredOwnerCleanup != nil || operation.OwnerPublication != nil {
		row, source, err := s.readProductVariantNamespaceCommittedSource(ctx, operation)
		return row, source, err == nil, err
	}
	row, source, err := s.readProductVariantNamespaceSavedSource(ctx, operation)
	retired := operation.Kind == datastore.ProductVariantMutationRemove && errors.Is(err, datastore.ErrNotFound)
	if (errors.Is(err, datastore.ErrConflict) || retired) && operation.Phase == datastore.ProductVariantNamespaceCoordinating && productVariantNamespaceCommittedRecovery(operation) {
		row, source, err = s.readProductVariantNamespaceCommittedSource(ctx, operation)
		return row, source, err == nil, err
	}
	return row, source, false, err
}

func (s *scyllaDatastore) readProductVariantNamespaceSavedSourceVersion(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, version string) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	return s.readProductVariantNamespaceSavedSourceImage(ctx, operation, version, false)
}

func (s *scyllaDatastore) readProductVariantNamespaceSavedSourceImage(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, version string, retired bool) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, nil, err
	}
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil || *fence.OwnerOperation != raw {
		return nil, nil, datastore.ErrConflict
	}
	permission := operation.Source
	row, err := s.readProductVariantSourceAuthority(ctx, permission.Identity.Namespace, permission.CreationTimestamp, permission.Identity.UID)
	if err != nil {
		return nil, nil, err
	}
	var source *datastore.ProductVariant
	if retired {
		source, err = productVariantRetiredSource(row)
	} else {
		source, err = row.source()
	}
	if err != nil {
		return nil, nil, err
	}
	if source.Name != permission.Identity.Name || !source.CreationTimestamp.Equal(permission.CreationTimestamp) ||
		source.ResourceVersion != version || source.TranslationTargetSource.NamespaceUID != permission.NamespaceUID {
		return nil, nil, datastore.ErrConflict
	}
	return row, source, nil
}

func (s *scyllaDatastore) AbortProductVariantNamespaceSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	row, source, err := s.readProductVariantNamespaceSource(ctx, operation)
	if err != nil {
		return err
	}
	if operation.SKUClaimPermission != nil && (source.SKU != "" || source.DeletionTimestamp != nil) {
		return datastore.ErrConflict
	}
	if len(source.MutationIntent) == 0 {
		if source.WriteFence == operation.Source.RevocationFence {
			return nil
		}
		if source.WriteFence != operation.Source.BeforeWriteFence {
			return datastore.ErrConflict
		}
		_, err := s.CloseProductVariantUnstartedMutation(ctx, operation.Source)
		return err
	}
	if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, false); err != nil {
		return err
	}
	next := *source
	if err := datastore.CloseProductVariantMutation(&next, operation.Source.Identity, operation.Source.ResourceVersion,
		operation.ReservationWriteFence, operation.Source.RevocationFence, false); err != nil {
		return err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, &next, false)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantNamespaceStatusSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !productVariantNamespaceStatusRecovery(operation) {
		return datastore.ErrInvalidArgument
	}
	return s.closeProductVariantNamespaceCommittedSource(ctx, operation)
}

func (s *scyllaDatastore) closeProductVariantNamespaceCommittedSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	row, source, err := s.readProductVariantNamespaceCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	mutation := *operation.MutationPermission
	if source.WriteFence == operation.Source.RevocationFence && len(source.MutationIntent) == 0 {
		return nil
	}
	retired := operation.Kind == datastore.ProductVariantMutationRemove
	if !retired {
		if source.WriteFence != operation.ReservationWriteFence || len(source.MutationIntent) == 0 {
			return datastore.ErrConflict
		}
		actual, err := datastore.DecodeProductVariantMutationIntent(source.MutationIntent)
		if err != nil {
			return err
		}
		if err := matchNamespaceCatalogMutation(operation, actual); err != nil {
			return err
		}
	}
	if err := s.qualifyProductVariantSourceMutationHead(ctx, row, source, mutation, operation.ReservationWriteFence); err != nil {
		return err
	}
	if operation.Kind == datastore.ProductVariantMutationStatus {
		if err := s.validateProductVariantSourceStatusCompletion(ctx, row, source, mutation); err != nil {
			return err
		}
	} else if _, err := productVariantNamespaceCommittedTargetImage(ctx, operation, row); err != nil {
		return err
	}
	next := *source
	if retired {
		next.WriteFence = operation.Source.RevocationFence
	} else if err := datastore.CloseProductVariantMutation(&next, operation.Source.Identity, mutation.NextResourceVersion,
		operation.ReservationWriteFence, operation.Source.RevocationFence, true); err != nil {
		return err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, &next, retired)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantNamespaceCommittedSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespaceCoordinating || !productVariantNamespaceCommittedRecovery(operation) {
		return nil, nil, datastore.ErrInvalidArgument
	}
	retired := operation.Kind == datastore.ProductVariantMutationRemove
	version := operation.MutationPermission.NextResourceVersion
	if retired {
		version = operation.Source.ResourceVersion
	}
	row, source, err := s.readProductVariantNamespaceSavedSourceImage(ctx, operation, version, retired)
	if err != nil {
		return nil, nil, fmt.Errorf("scylla: load committed ProductVariant source: %w", err)
	}
	if retired {
		if err := matchProductVariantRetirementSource(operation, row, source); err != nil {
			return nil, nil, err
		}
	}
	if row.Kind != "ProductVariant" || row.APIVersion != operation.TargetPermission.Target.APIVersion {
		return nil, nil, datastore.ErrConflict
	}
	previous := row.TranslationSourceIdentity
	proof, err := json.Marshal(translationTargetSourceProof{Namespace: row.Namespace, PreviousIdentity: &previous})
	if err != nil {
		return nil, nil, err
	}
	if operation.TargetWritePermission.Intent.SourceProof != string(proof) {
		return nil, nil, datastore.ErrConflict
	}
	mutation := *operation.MutationPermission
	if operation.Kind == datastore.ProductVariantMutationStatus {
		if err := validateProductVariantStatusCompletion(source, mutation); err != nil {
			return nil, nil, err
		}
	} else if operation.Kind == datastore.ProductVariantMutationTerminate || retired {
		if retired {
			if source.WriteFence == operation.Source.BeforeWriteFence || source.WriteFence == operation.ReservationWriteFence {
				return nil, nil, datastore.ErrRepairRequired
			}
			if err := s.qualifyProductVariantNamespaceRetiredRelation(ctx, operation, row, source); err != nil {
				return nil, nil, fmt.Errorf("scylla: qualify retired ProductVariant relation: %w", err)
			}
		} else {
			if err := validateProductVariantTerminationCompletion(source, mutation); err != nil {
				return nil, nil, err
			}
		}
		if err := validateProductVariantMutationBinding(source, mutation); err != nil {
			return nil, nil, err
		}
		if datastore.ValidateProductVariantSourceIndexes(source) != nil ||
			(mutation.ParentUID == "" && datastore.RequireUnresolvedProductVariantStatus(source) != nil) {
			return nil, nil, datastore.ErrRepairRequired
		}
	} else {
		if source.DeletionTimestamp != nil || datastore.RequireUnresolvedProductVariantStatus(source) != nil ||
			datastore.ValidateProductVariantSourceIndexes(source) != nil {
			return nil, nil, datastore.ErrRepairRequired
		}
		if err := validateProductVariantMutationBinding(source, mutation); err != nil {
			return nil, nil, err
		}
		digest, err := datastore.ProductVariantMutationDigest(source)
		if err != nil || digest != mutation.CandidateDigest {
			return nil, nil, datastore.ErrRepairRequired
		}
		if err := s.qualifyProductVariantNamespaceCommittedSKU(ctx, operation, source); err != nil {
			return nil, nil, err
		}
		if operation.Kind == datastore.ProductVariantMutationUpdate && operation.CombinationClaimPermission != nil {
			if err := s.qualifyProductVariantNamespaceAcquiredCombination(ctx, operation, row, source); err != nil {
				return nil, nil, err
			}
		}
		if operation.Kind == datastore.ProductVariantMutationAttach {
			if err := retryProductVariantQualification(ctx, func() error {
				return s.qualifyProductVariantNamespaceAttachment(ctx, operation, row, source)
			}); err != nil {
				return nil, nil, fmt.Errorf("scylla: qualify committed ProductVariant attachment: %w", err)
			}
		}
	}
	return row, source, nil
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceAttachmentClaims(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if !productVariantNamespaceAttachmentRecovery(operation) {
		return datastore.ErrInvalidArgument
	}
	row, source, err := s.readProductVariantNamespaceCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	created, err := s.readProductVariantIdentityLocator(ctx, operation.Source.Identity)
	if err != nil {
		return err
	}
	if !created.Equal(source.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	identity, err := s.readProductVariantParentReadUID(ctx, row)
	if err != nil {
		return err
	}
	if identity == nil {
		return datastore.ErrProjectionNotReady
	}
	bucket := productVariantClaimBucket(uuid.MustParse(source.UID))
	for _, key := range []struct {
		value string
		sku   bool
	}{{source.Name, false}, {source.SKU, true}} {
		if key.value == "" {
			continue
		}
		claim, err := s.readProductVariantClaimOwner(ctx, operation.Source.NamespaceUID, key.value, key.sku)
		if errors.Is(err, datastore.ErrNotFound) {
			return datastore.ErrProjectionNotReady
		}
		if err != nil {
			return err
		}
		if claim.VariantUID != source.UID || !claim.CreationTimestamp.Equal(source.CreationTimestamp) {
			return datastore.ErrConflict
		}
		if claim.DiscoveryBucket == nil {
			return datastore.ErrProjectionNotReady
		}
		if *claim.DiscoveryBucket != bucket {
			return datastore.ErrRepairRequired
		}
	}
	return nil
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceCommittedSKU(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant) error {
	permission := operation.SKUClaimPermission
	if permission == nil {
		return nil
	}
	if source.SKU != permission.SKU {
		return datastore.ErrConflict
	}
	claim, err := s.readProductVariantClaimOwner(ctx, permission.NamespaceUID, permission.SKU, true)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if !claim.Owned || claim.Closed || !productVariantClaimOwnerMatches(claim, productVariantClaimOwner{
		VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: permission.OperationID, WriteFence: permission.WriteFence,
	}) {
		return datastore.ErrConflict
	}
	if claim.DiscoveryBucket == nil {
		return datastore.ErrProjectionNotReady
	}
	if *claim.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(permission.VariantUID)) {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantNamespaceSKUClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	_, source, err := s.readProductVariantNamespaceSKUClaimSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	permission := *operation.SKUClaimPermission
	owner := productVariantClaimOwner{VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: permission.OperationID, WriteFence: permission.WriteFence}
	current, err := s.readProductVariantClaimOwner(ctx, permission.NamespaceUID, permission.SKU, true)
	if errors.Is(err, datastore.ErrNotFound) {
		if operation.SKUClaimBefore != nil {
			return datastore.ErrProjectionNotReady
		}
		_, err = s.CloseProductVariantUnstartedSKUClaim(ctx, permission)
		return err
	}
	if err != nil {
		return err
	}
	if before := operation.SKUClaimBefore; before != nil && current.Closed &&
		productVariantClaimOwnerMatches(current, productVariantClaimOwner{VariantUID: before.VariantUID,
			CreationTimestamp: before.CreationTimestamp, OperationID: before.OperationID, WriteFence: before.WriteFence}) {
		return s.closeProductVariantNamespaceUnstartedSKUClaim(ctx, operation)
	}
	if !productVariantClaimOwnerMatches(current, owner) {
		return datastore.ErrConflict
	}
	if current.Closed {
		return nil
	}
	if current.DiscoveryBucket == nil {
		return datastore.ErrProjectionNotReady
	}
	bucket := productVariantClaimBucket(uuid.MustParse(permission.VariantUID))
	if *current.DiscoveryBucket != bucket {
		return datastore.ErrRepairRequired
	}
	applied, err := s.closeProductVariantLiveClaim(ctx, permission.NamespaceUID, permission.SKU, true, current)
	if err != nil {
		return fmt.Errorf("scylla: close owned ProductVariant SKU claim: %w", err)
	}
	if applied {
		return nil
	}
	current, err = s.readProductVariantClaimOwner(ctx, permission.NamespaceUID, permission.SKU, true)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	if !current.Closed || !productVariantClaimOwnerMatches(current, owner) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) closeProductVariantLiveClaim(ctx context.Context, scope, value string, sku bool, current *productVariantClaimOwner) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if current.DiscoveryBucket == nil {
		return false, datastore.ErrProjectionNotReady
	}
	bucket := productVariantClaimBucket(uuid.MustParse(current.VariantUID))
	if *current.DiscoveryBucket != bucket {
		return false, datastore.ErrRepairRequired
	}
	table, column := "product_variant_names_by_key", "name"
	if sku {
		table, column = "product_variant_skus_by_key", "sku"
	}
	storedOperation := current.OperationID
	if current.Owned {
		storedOperation = productVariantOwnedClaimPrefix + current.OperationID
	}
	applied, err := s.session.Session.Query(fmt.Sprintf(`UPDATE %s SET operation_id=? WHERE namespace=? AND %s=?
		IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND claim_bucket=?`, table, column),
		productVariantClosedClaimPrefix+current.OperationID, scope, value, mustParseUUID(current.VariantUID),
		current.CreationTimestamp.UTC().Truncate(time.Millisecond), storedOperation, current.WriteFence, bucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: retain closed ProductVariant claim: %w", err)
	}
	return applied, nil
}

// Inventory includes committed claims and retained permission closures.
// Discovery is not publication or compensation proof.
func (s *scyllaDatastore) readProductVariantClaimPage(ctx context.Context, sku bool, shard int, after *productVariantClaimCursor, limit int) (*productVariantClaimPage, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if shard < 0 || shard >= 64 || limit < 1 || limit > 250 {
		return nil, datastore.ErrInvalidArgument
	}
	validKey := func(namespace, value string) bool {
		uid, err := uuid.Parse(namespace)
		return err == nil && uid != uuid.Nil && uid.String() == namespace &&
			value != "" && strings.TrimSpace(value) != "" && utf8.ValidString(value) &&
			!strings.ContainsRune(value, 0) && len(value) <= datastore.MaxProductVariantIntentBytes
	}
	if after != nil && (after.SKU != sku || after.Shard != shard || !validKey(after.NamespaceUID, after.Value)) {
		return nil, datastore.ErrInvalidArgument
	}
	view, column := "product_variant_names_by_bucket", "name"
	if sku {
		view, column = "product_variant_skus_by_bucket", "sku"
	}
	bucket := fmt.Sprintf("pv-claim-v1/%02d", shard)
	statement := "SELECT namespace," + column + " FROM " + view + " WHERE claim_bucket=?"
	args := []any{bucket}
	if after != nil {
		statement += " AND (namespace," + column + ") > (?,?)"
		args = append(args, after.NamespaceUID, after.Value)
	}
	statement += " LIMIT ?"
	args = append(args, limit+1)
	iter := s.session.Session.Query(statement, args...).WithContext(ctx).Consistency(gocql.Quorum).Iter()
	keys := make([]productVariantClaimCursor, 0, limit+1)
	var namespace, value string
	for iter.Scan(&namespace, &value) {
		keys = append(keys, productVariantClaimCursor{SKU: sku, Shard: shard, NamespaceUID: namespace, Value: value})
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("scylla: discover ProductVariant claims: %w", err)
	}
	page := &productVariantClaimPage{Items: make([]productVariantClaimEntry, 0, limit)}
	previous := after
	for i := range keys {
		key := &keys[i]
		if !validKey(key.NamespaceUID, key.Value) || (previous != nil &&
			(key.NamespaceUID < previous.NamespaceUID || (key.NamespaceUID == previous.NamespaceUID && key.Value <= previous.Value))) {
			return nil, datastore.ErrRepairRequired
		}
		owner, err := s.readProductVariantClaimOwner(ctx, key.NamespaceUID, key.Value, sku)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, err
		}
		uid, err := uuid.Parse(owner.VariantUID)
		if err != nil || owner.DiscoveryBucket == nil || *owner.DiscoveryBucket != bucket ||
			productVariantClaimBucket(uid) != bucket {
			return nil, datastore.ErrRepairRequired
		}
		if i < limit {
			page.Items = append(page.Items, productVariantClaimEntry{NamespaceUID: key.NamespaceUID, Value: key.Value, Owner: owner})
		}
		previous = key
	}
	if len(keys) > limit {
		next := keys[limit-1]
		page.Next = &next
	}
	return page, nil
}

func (s *scyllaDatastore) readProductVariantSKUClaimEvidence(ctx context.Context, namespaceUID, value string) (*datastore.ProductVariantSKUClaimEvidence, error) {
	owner, err := s.readProductVariantClaimOwner(ctx, namespaceUID, value, true)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, err
	}
	if owner.Closed || owner.DiscoveryBucket == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	if *owner.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(owner.VariantUID)) {
		return nil, datastore.ErrRepairRequired
	}
	return &datastore.ProductVariantSKUClaimEvidence{
		NamespaceUID: namespaceUID, SKU: value, VariantUID: owner.VariantUID,
		CreationTimestamp: owner.CreationTimestamp, OperationID: owner.OperationID, WriteFence: owner.WriteFence,
	}, nil
}

func (s *scyllaDatastore) releaseRetiredProductVariantClaim(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion string, sku bool, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateProductVariantClaimRelease(identity, expectedVersion, owner); err != nil {
		return false, err
	}
	source, err := s.readRetiredProductVariantClaimSource(ctx, identity, expectedVersion, owner)
	if err != nil {
		return false, err
	}
	value := source.Name
	if sku {
		value = source.SKU
	}
	noSKU := sku && value == ""
	if !noSKU && !validProductVariantClaimReleaseValue(value, owner) {
		return false, datastore.ErrRepairRequired
	}
	if noSKU {
		return true, nil
	}
	return s.compareProductVariantClaimRelease(ctx, source.TranslationTargetSource.NamespaceUID, value, sku, owner)
}

func (s *scyllaDatastore) readRetiredProductVariantClaimSource(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion string, owner productVariantClaimOwner) (*datastore.ProductVariant, error) {
	evidence, err := s.readProductVariantRetirementEvidence(ctx, identity)
	if err != nil {
		return nil, err
	}
	if err := datastore.ValidateProductVariantRetirementEvidence(evidence); err != nil {
		return nil, err
	}
	source := evidence.Source
	if source.ResourceVersion != expectedVersion || !scyllaTimestampEqual(source.CreationTimestamp, owner.CreationTimestamp) {
		return nil, datastore.ErrConflict
	}
	if err := s.qualifyProductVariantUIDRetirement(ctx, source); err != nil {
		return nil, err
	}
	return source, nil
}

func (s *scyllaDatastore) qualifyProductVariantUIDRetirement(ctx context.Context, source *datastore.ProductVariant) error {
	var retired *bool
	var namespace string
	var created time.Time
	err := s.session.Session.Query(`SELECT retired,namespace,creation_timestamp FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`,
		"ProductVariant", mustParseUUID(source.UID)).WithContext(ctx).Consistency(gocql.Serial).Scan(&retired, &namespace, &created)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && retired != nil && !*retired) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return fmt.Errorf("scylla: prove retired ProductVariant UID: %w", err)
	}
	if retired == nil || namespace != source.Namespace || !scyllaTimestampEqual(created, source.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	return nil
}

func validateProductVariantClaimRelease(identity datastore.ProductVariantIdentity, expectedVersion string, owner productVariantClaimOwner) error {
	if expectedVersion == "" || len(expectedVersion) > datastore.MaxProductVariantIntentBytes {
		return datastore.ErrInvalidArgument
	}
	return validateProductVariantClaimOwner(identity, owner)
}

func validateProductVariantClaimOwner(identity datastore.ProductVariantIdentity, owner productVariantClaimOwner) error {
	if owner.VariantUID != identity.UID || owner.CreationTimestamp.IsZero() || owner.OperationID == "" || owner.WriteFence == "" ||
		len(owner.OperationID) > datastore.MaxProductVariantIntentBytes || len(owner.WriteFence) > datastore.MaxProductVariantIntentBytes-len(owner.OperationID) {
		return datastore.ErrInvalidArgument
	}
	return nil
}

func validProductVariantClaimReleaseValue(value string, owner productVariantClaimOwner) bool {
	return value != "" && strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0) &&
		len(value) <= datastore.MaxProductVariantIntentBytes-len(owner.OperationID)-len(owner.WriteFence)
}

func (s *scyllaDatastore) releaseAbortedProductVariantSKUClaim(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion, value string, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateProductVariantClaimRelease(identity, expectedVersion, owner); err != nil {
		return false, err
	}
	if !validProductVariantClaimReleaseValue(value, owner) {
		return false, datastore.ErrInvalidArgument
	}
	source, err := s.readProductVariantSourceForIdentity(ctx, identity)
	if err != nil {
		return false, err
	}
	if source.ResourceVersion != expectedVersion || source.DeletionTimestamp != nil || source.SKU == value ||
		!scyllaTimestampEqual(source.CreationTimestamp, owner.CreationTimestamp) ||
		len(source.MutationIntent) != 0 || source.WriteFence == owner.WriteFence {
		return false, datastore.ErrConflict
	}
	if source.WriteFence == "" {
		return false, datastore.ErrRepairRequired
	}
	return s.compareProductVariantClaimRelease(ctx, source.TranslationTargetSource.NamespaceUID, value, true, owner)
}

// Callers qualify abandoned creation by guards or exact initial allocation plus an irreversible seal.
func (s *scyllaDatastore) releaseCancelledProductVariantInitialClaim(ctx context.Context, identity datastore.ProductVariantIdentity, namespaceUID, value string, sku bool, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateProductVariantClaimOwner(identity, owner); err != nil {
		return false, err
	}
	uid, err := uuid.Parse(identity.UID)
	if err != nil || uid == uuid.Nil || uid.String() != identity.UID ||
		!validProductVariantClaimReleaseValue(identity.Name, owner) || !validProductVariantClaimReleaseValue(value, owner) ||
		(!sku && value != identity.Name) {
		return false, datastore.ErrInvalidArgument
	}
	scope := datastore.ProductVariantCursorScope{Namespace: identity.Namespace, NamespaceUID: namespaceUID, Kind: "metadata"}
	if _, _, err := variantDiscoveryLayout(scope); err != nil {
		return false, err
	}
	var row productVariantSourceRow
	err = s.session.Query(`SELECT * FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		[]string{"namespace", "creation_timestamp", "uid"}).WithContext(ctx).Consistency(gocql.Serial).
		BindMap(map[string]any{"namespace": identity.Namespace, "creation_timestamp": owner.CreationTimestamp.UTC().Truncate(time.Millisecond), "uid": gocql.UUID(uid)}).
		GetRelease(&row)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return false, fmt.Errorf("scylla: prove cancelled initial ProductVariant claim: %w", err)
	}
	if err := validateProductVariantInitialCancellation(&row, identity, namespaceUID, owner.WriteFence); err != nil {
		return false, err
	}
	return s.closeProductVariantClaimGrant(ctx, namespaceUID, value, sku, owner)
}

func validateProductVariantInitialCancellation(row *productVariantSourceRow, identity datastore.ProductVariantIdentity, namespaceUID, previousFence string) error {
	if row.TranslationRetired == nil || !*row.TranslationRetired {
		return datastore.ErrConflict
	}
	var proof translationTargetSourceRecord
	if row.NamespaceUID.String() != namespaceUID || row.Name != identity.Name || row.ResourceVersion == "" ||
		row.WriteFence == nil || *row.WriteFence == "" ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &proof) != nil ||
		proof.NamespaceUID != namespaceUID || !proof.Canceled || !proof.Invalidated ||
		proof.WriteToken != *row.WriteFence || proof.ContentDigest != "" ||
		row.APIVersion != "" || row.Kind != "" || row.Generation != 0 || row.Spec != "" || row.Body != "" ||
		row.SKU != "" || row.ProductRefName != "" || row.OwnerReferences != "" || row.Status != "" ||
		row.Revision != "" || row.CreationActor != "" || !row.UpdateTimestamp.IsZero() || row.UpdateActor != "" ||
		len(row.Labels) != 0 || len(row.Annotations) != 0 || len(row.Finalizers) != 0 || row.DeletionTimestamp != nil ||
		row.RepositoryID != nil || row.SourcePath != "" || row.GitCommitSHA != "" || row.GitRef != "" || row.CombinationHash != nil ||
		row.MutationIntent != nil || row.NamespaceBucket != nil || row.GlobalBucket != nil ||
		row.ParentNameBucket != nil || row.ParentUIDBucket != nil || row.PendingBucket != nil {
		return datastore.ErrRepairRequired
	}
	if *row.WriteFence == previousFence {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) compareProductVariantClaimRelease(ctx context.Context, scope, value string, sku bool, owner productVariantClaimOwner) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	current, err := s.readProductVariantClaimOwner(ctx, scope, value, sku)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return false, err
	}
	if err == nil && !productVariantClaimOwnerMatches(current, owner) {
		return false, nil
	}
	return s.closeProductVariantClaimGrant(ctx, scope, value, sku, owner)
}
