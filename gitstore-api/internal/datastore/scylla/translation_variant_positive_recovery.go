// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

const translationVariantPositiveScope = "TranslationVariantPositiveDiscovery/v1"

type translationVariantPositiveCheckpoint struct {
	Version  int
	Keyspace string
	Shard    int
	Cursor   []byte
	Pending  *productVariantProjectionCandidate
}

func decodeTranslationVariantPositiveCheckpoint(raw, keyspace string, shard int, anchor bool) (*translationVariantPositiveCheckpoint, error) {
	var checkpoint translationVariantPositiveCheckpoint
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 24<<10 || !json.Valid([]byte(raw)) || decoder.Decode(&checkpoint) != nil ||
		checkpoint.Version != 1 || checkpoint.Keyspace != keyspace || checkpoint.Shard < 0 || checkpoint.Shard >= 64 ||
		(!anchor && checkpoint.Shard != shard) || len(checkpoint.Cursor) > 16384 ||
		(anchor && (len(checkpoint.Cursor) != 0 || checkpoint.Pending != nil)) {
		return nil, datastore.ErrRepairRequired
	}
	if pending := checkpoint.Pending; pending != nil {
		if err := validateProductVariantProjectionCandidate(*pending, false); err != nil {
			return nil, err
		}
	}
	return &checkpoint, nil
}

type translationVariantPositiveRecoveryIO struct {
	read   func(context.Context, string) (*string, error)
	save   func(context.Context, string, *string, string) error
	page   func(context.Context, int, []byte) (*productVariantProjectionCandidate, []byte, error)
	repair func(context.Context, productVariantProjectionCandidate) error
}

func advanceTranslationVariantPositiveLane(ctx context.Context, keyspace string, shard int, io translationVariantPositiveRecoveryIO) error {
	scope := fmt.Sprintf("%s/%02d", translationVariantPositiveScope, shard)
	previous, err := io.read(ctx, scope)
	if err != nil {
		return err
	}
	next := &translationVariantPositiveCheckpoint{Version: 1, Keyspace: keyspace, Shard: shard}
	if previous != nil {
		next, err = decodeTranslationVariantPositiveCheckpoint(*previous, keyspace, shard, false)
		if err != nil {
			return err
		}
	}
	if next.Pending != nil {
		if err := io.repair(ctx, *next.Pending); err != nil {
			if ctx.Err() != nil {
				return errors.Join(err, ctx.Err())
			}
			return fmt.Errorf("translation ProductVariant positive recovery blocked: lane=%s namespace=%s uid=%s created=%s: %w",
				scope, next.Pending.Namespace, next.Pending.UID, next.Pending.CreationTimestamp.Format(time.RFC3339Nano),
				errors.Join(datastore.ErrProjectionNotReady, err))
		}
		next.Pending = nil
	} else {
		pending, cursor, err := io.page(ctx, shard, next.Cursor)
		if err != nil {
			return err
		}
		next.Pending, next.Cursor = pending, cursor
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err := decodeTranslationVariantPositiveCheckpoint(string(raw), keyspace, shard, false); err != nil {
		return err
	}
	// Persist the candidate together with the continuation before repairing.
	// Failed repair or a lost save acknowledgement therefore cannot skip it.
	return io.save(ctx, scope, previous, string(raw))
}

func (s *scyllaDatastore) maintainTranslationVariantPositiveRecovery(ctx context.Context) error {
	read := func(ctx context.Context, scope string) (*string, error) {
		return s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 24<<10)
	}
	save := func(ctx context.Context, scope string, previous *string, next string) error {
		return s.advanceTranslationTargetMaintenanceCursor(ctx, scope, translationTargetMaintenanceRoot, previous, next)
	}
	return maintainTranslationVariantPositiveRecovery(ctx, s.keyspace, translationVariantPositiveRecoveryIO{
		read: read, save: save, page: s.readProductVariantProjectionForwardPage,
		repair: s.repairTranslationVariantPositiveCandidate,
	})
}

func maintainTranslationVariantPositiveRecovery(ctx context.Context, keyspace string, io translationVariantPositiveRecoveryIO) error {
	previous, err := io.read(ctx, translationVariantPositiveScope)
	if err != nil {
		return err
	}
	anchor := &translationVariantPositiveCheckpoint{Version: 1, Keyspace: keyspace}
	if previous != nil {
		anchor, err = decodeTranslationVariantPositiveCheckpoint(*previous, keyspace, 0, true)
		if err != nil {
			return err
		}
	}
	workErr := advanceTranslationVariantPositiveLane(ctx, keyspace, anchor.Shard, io)
	if ctx.Err() != nil {
		return errors.Join(workErr, ctx.Err())
	}
	// Rotate independently of unresolved candidates; each lane retains its
	// pending identity so one unsafe row cannot starve every other shard.
	anchor.Shard = (anchor.Shard + 1) % 64
	raw, err := json.Marshal(anchor)
	if err != nil {
		return errors.Join(workErr, err)
	}
	return errors.Join(workErr, io.save(ctx, translationVariantPositiveScope, previous, string(raw)))
}

func translationVariantPositiveSource(ctx context.Context, row *productVariantSourceRow, head *datastore.TranslationTargetFence) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if row == nil || row.TranslationRetired == nil || *row.TranslationRetired || row.DeletionTimestamp != nil ||
		row.MutationIntent != nil || row.PendingBucket != nil || row.WriteFence == nil {
		return nil, datastore.ErrRepairRequired
	}
	writeFence, err := uuid.Parse(*row.WriteFence)
	if err != nil || writeFence == uuid.Nil || writeFence.String() != *row.WriteFence {
		return nil, datastore.ErrRepairRequired
	}
	source, err := row.source()
	if err != nil || source.Kind != "ProductVariant" || source.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return nil, datastore.ErrRepairRequired
	}
	var identity translationTargetSourceRecord
	if len(row.TranslationSourceIdentity) > 512 || json.Unmarshal([]byte(row.TranslationSourceIdentity), &identity) != nil ||
		identity.Canceled || identity.Invalidated || datastore.ValidateTranslationTargetFence(head) != nil ||
		head.Phase != datastore.TranslationTargetStable || head.Evidence == nil ||
		head.Target != (datastore.TranslationTargetKey{
			NamespaceUID: row.NamespaceUID.String(), APIVersion: row.APIVersion, Kind: row.Kind, Name: row.Name,
		}) || identity.WriteToken != head.Token || !head.CreationTimestamp.Equal(row.CreationTimestamp) {
		return nil, datastore.ErrRepairRequired
	}
	evidence := catalog.TranslationTargetEvidence{
		Namespace: row.Namespace, UID: row.UID.String(), Name: row.Name, APIVersion: row.APIVersion, Kind: row.Kind,
		Generation: row.Generation, ResourceVersion: row.ResourceVersion, Revision: row.Revision, ContentDigest: identity.ContentDigest,
	}
	if evidence != *head.Evidence {
		return nil, datastore.ErrConflict
	}
	if err := verifyTranslationTargetRecoveryMaterial(ctx, &evidence, row.Spec, row.Body); err != nil {
		return nil, err
	}
	return source, nil
}

type translationVariantPositiveCandidateIO struct {
	authority func(context.Context, string, time.Time, string) (*productVariantSourceRow, error)
	head      func(context.Context, datastore.TranslationTargetKey) (*datastore.TranslationTargetFence, error)
	uid       func(context.Context, *productVariantSourceRow, bool, bool) error
	claims    func(context.Context, *productVariantSourceRow, string, bool, bool) (*productVariantProjectionSourceClaims, string, error)
	repair    func(context.Context, *productVariantSourceRow, *datastore.ProductVariant, productVariantSourceDiscovery, func() error) error
}

func (s *scyllaDatastore) repairTranslationVariantPositiveCandidate(ctx context.Context, candidate productVariantProjectionCandidate) error {
	return repairTranslationVariantPositiveCandidate(ctx, candidate, translationVariantPositiveCandidateIO{
		authority: s.readProductVariantSourceAuthority, head: s.GetTranslationTargetFence,
		uid: s.checkProductVariantProjectionUID, claims: s.checkProductVariantProjectionSourceClaims,
		repair: s.repairProductVariantProjectionLive,
	})
}

func repairTranslationVariantPositiveCandidate(ctx context.Context, candidate productVariantProjectionCandidate, io translationVariantPositiveCandidateIO) error {
	row, err := io.authority(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if row == nil || row.Namespace != candidate.Namespace || row.UID.String() != candidate.UID ||
		!row.CreationTimestamp.Equal(candidate.CreationTimestamp) {
		return datastore.ErrConflict
	}
	target := datastore.TranslationTargetKey{
		NamespaceUID: row.NamespaceUID.String(), APIVersion: row.APIVersion, Kind: row.Kind, Name: row.Name,
	}
	head, err := io.head(ctx, target)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	source, err := translationVariantPositiveSource(ctx, row, head)
	if err != nil {
		return err
	}
	parentUID, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return err
	}
	discovery := productVariantExpectedSourceDiscovery(row, source.ProductRefName, parentUID)
	if discovery.matches(row) {
		return nil
	}
	if err := io.uid(ctx, row, false, false); err != nil {
		return err
	}
	claims, outcome, err := io.claims(ctx, row, parentUID, false, false)
	if err != nil {
		return err
	}
	if outcome != "MATCH" {
		return datastore.ErrRepairRequired
	}
	return io.repair(ctx, row, source, discovery, func() error {
		current, err := io.authority(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
		if err != nil {
			return err
		}
		currentHead, err := io.head(ctx, target)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(row, current) || !reflect.DeepEqual(head, currentHead) {
			return datastore.ErrConflict
		}
		if _, err := translationVariantPositiveSource(ctx, current, currentHead); err != nil {
			return err
		}
		currentClaims, outcome, err := io.claims(ctx, row, parentUID, false, true)
		if err != nil {
			return err
		}
		if outcome != "MATCH" || !reflect.DeepEqual(claims, currentClaims) {
			return datastore.ErrConflict
		}
		return io.uid(ctx, row, false, true)
	})
}
