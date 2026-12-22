// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

var productTranslationAuditCursor = []byte("gitstore-product-authority-v1:")

var errProductTranslationAuditPending = errors.New("product Translation audit found a pending Product intent")

func decodeProductTranslationAuditCursor(state []byte) (int8, []byte, error) {
	if len(state) == 0 {
		return 0, nil, nil
	}
	if !bytes.HasPrefix(state, productTranslationAuditCursor) || len(state) <= len(productTranslationAuditCursor) {
		return 0, nil, datastore.ErrInvalidArgument
	}
	shard := state[len(productTranslationAuditCursor)]
	if int(shard) >= productNamespaceShardCount {
		return 0, nil, datastore.ErrInvalidArgument
	}
	return int8(shard), state[len(productTranslationAuditCursor)+1:], nil
}

func encodeProductTranslationAuditCursor(shard int8, state []byte) []byte {
	cursor := append([]byte(nil), productTranslationAuditCursor...)
	cursor = append(cursor, byte(shard))
	return append(cursor, state...)
}

func (s *scyllaDatastore) checkTranslationTargetAuditNamespaceLifetime(ctx context.Context, name string, namespaceUID gocql.UUID) error {
	var current *gocql.UUID
	err := s.session.Session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", name).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&current)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if current == nil || *current != namespaceUID {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) listProductTranslationSourceAudit(
	ctx context.Context, namespace, name string, state []byte, limit int,
) (datastore.TranslationTargetSourceAuditPage, error) {
	var page datastore.TranslationTargetSourceAuditPage
	shard, state, err := decodeProductTranslationAuditCursor(state)
	if err != nil {
		return page, err
	}
	namespaceUID := mustParseUUID(namespace)
	if err := s.checkTranslationTargetAuditNamespaceLifetime(ctx, name, namespaceUID); err != nil {
		return page, err
	}
	if _, err := s.requireActiveProductNamespaceShard(ctx, namespaceUID, shard); err != nil {
		return page, err
	}
	rows := s.session.Session.Query(
		"SELECT namespace,creation_timestamp,uid,name,api_version,resource_version,translation_retired,mutation_operation_id "+
			"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?", namespaceUID, shard,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit).PageState(state).Iter()
	var owner, targetName, version, resourceVersion, operation *string
	var uid *gocql.UUID
	var created *time.Time
	var retired *bool
	for rows.Scan(&owner, &created, &uid, &targetName, &version, &resourceVersion, &retired, &operation) {
		page.Scanned++
		if page.Scanned > limit {
			_ = rows.Close()
			return datastore.TranslationTargetSourceAuditPage{}, datastore.ErrRepairRequired
		}
		// An otherwise empty partition contains only the static lifecycle row.
		if uid == nil && created == nil {
			continue
		}
		if uid == nil || *uid == (gocql.UUID{}) || created == nil || created.IsZero() ||
			owner == nil || *owner != name || targetName == nil || version == nil || resourceVersion == nil ||
			productNamespaceShard(uid.String()) != shard {
			_ = rows.Close()
			return datastore.TranslationTargetSourceAuditPage{}, datastore.ErrRepairRequired
		}
		if retired != nil {
			_ = rows.Close()
			if !*retired {
				return datastore.TranslationTargetSourceAuditPage{}, datastore.ErrRepairRequired
			}
			return datastore.TranslationTargetSourceAuditPage{}, datastore.ErrConflict
		}
		if operation != nil && *operation != "" {
			_ = rows.Close()
			return datastore.TranslationTargetSourceAuditPage{}, errors.Join(datastore.ErrConflict, errProductTranslationAuditPending)
		}
		targetRetired, err := translationTargetUIDRetired(ctx, s.session.Session, "Product", *uid)
		if err != nil {
			_ = rows.Close()
			return datastore.TranslationTargetSourceAuditPage{}, err
		}
		if targetRetired {
			_ = rows.Close()
			return datastore.TranslationTargetSourceAuditPage{}, datastore.ErrConflict
		}
		hint := datastore.TranslationTargetSourceAuditHint{
			Target: datastore.TranslationTargetKey{
				NamespaceUID: namespace, APIVersion: *version, Kind: "Product", Name: *targetName,
			},
			Namespace: *owner, UID: uid.String(), CreationTimestamp: *created, ResourceVersion: *resourceVersion,
		}
		if err := datastore.ValidateTranslationTargetSourceAuditHint(hint); err != nil {
			_ = rows.Close()
			return datastore.TranslationTargetSourceAuditPage{}, datastore.ErrRepairRequired
		}
		page.Items = append(page.Items, hint)
	}
	next := append([]byte(nil), rows.PageState()...)
	if err := rows.Close(); err != nil {
		return datastore.TranslationTargetSourceAuditPage{}, err
	}
	layout := 0
	if len(next) == 0 {
		shard++
		if int(shard) == productNamespaceShardCount {
			layout = 1
		} else {
			next = encodeProductTranslationAuditCursor(shard, nil)
		}
	} else {
		next = encodeProductTranslationAuditCursor(shard, next)
	}
	page.Next, err = datastore.EncodeTranslationTargetSourceAuditCursor(namespace, "scylla", layout, next)
	return page, err
}

func (s *scyllaDatastore) readProductTranslationAuditSource(
	ctx context.Context, hint datastore.TranslationTargetSourceAuditHint,
) (*productRow, error) {
	namespaceUID := mustParseUUID(hint.Target.NamespaceUID)
	uid := mustParseUUID(hint.UID)
	if err := s.checkTranslationTargetAuditNamespaceLifetime(ctx, hint.Namespace, namespaceUID); err != nil {
		return nil, err
	}
	if _, err := s.requireActiveProductNamespaceShard(ctx, namespaceUID, productNamespaceShard(hint.UID)); err != nil {
		return nil, err
	}
	row, err := s.readProductCanonicalRow(ctx, hint.Namespace, namespaceUID, hint.CreationTimestamp, uid)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, datastore.ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if row.Namespace != hint.Namespace || row.Name != hint.Target.Name ||
		row.APIVersion != hint.Target.APIVersion || row.Kind != "Product" ||
		row.ResourceVersion != hint.ResourceVersion {
		return nil, datastore.ErrConflict
	}
	if row.MutationOperationID != "" {
		return nil, errors.Join(datastore.ErrConflict, errProductTranslationAuditPending)
	}
	if row.TranslationRetired != nil {
		if !*row.TranslationRetired {
			return nil, datastore.ErrRepairRequired
		}
		return nil, datastore.ErrConflict
	}
	retired, err := translationTargetUIDRetired(ctx, s.session.Session, "Product", uid)
	if err != nil {
		return nil, err
	}
	if retired {
		return nil, datastore.ErrConflict
	}
	return row, nil
}

func (s *scyllaDatastore) recoverProductTranslationSourceAudit(
	ctx context.Context, hint datastore.TranslationTargetSourceAuditHint,
) error {
	if _, err := s.readProductTranslationAuditSource(ctx, hint); err != nil {
		return err
	}
	fence, err := s.GetTranslationTargetFence(ctx, hint.Target)
	if errors.Is(err, datastore.ErrNotFound) {
		return s.backfillTranslationTargetSource(ctx, hint, nil)
	}
	if err != nil {
		return err
	}
	if fence.Phase == datastore.TranslationTargetUpdating {
		if fence.Intent == nil || !fence.Intent.CreationTimestamp.Equal(hint.CreationTimestamp) ||
			(fence.Intent.NextUID != hint.UID && fence.Intent.PreviousUID != hint.UID) {
			return datastore.ErrConflict
		}
		if err := s.RecoverTranslationTargetWrite(ctx, hint.Target); err != nil {
			return err
		}
		return datastore.ErrConflict
	}
	evidence, err := s.ReadTargetEvidence(ctx, hint.Target)
	if errors.Is(err, datastore.ErrRepairRequired) && fence.Evidence == nil {
		return s.backfillTranslationTargetSource(ctx, hint, fence)
	}
	if err != nil {
		return err
	}
	if evidence.UID != hint.UID || evidence.ResourceVersion != hint.ResourceVersion ||
		!fence.CreationTimestamp.Equal(hint.CreationTimestamp) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) verifyProductTranslationSourceCoverage(
	ctx context.Context, hint datastore.TranslationTargetSourceAuditHint,
) error {
	row, err := s.readProductTranslationAuditSource(ctx, hint)
	if err != nil {
		return err
	}
	var source translationTargetSourceRecord
	if len(row.TranslationSourceIdentity) > 512 ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil || source.Invalidated {
		return datastore.ErrRepairRequired
	}
	if err := validateTranslationTargetCoverageMaterial(ctx, hint, source.TranslationTargetSourceIdentity, row.Spec, row.Body); err != nil {
		return err
	}
	fence, err := s.GetTranslationTargetFence(ctx, hint.Target)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if fence.Phase != datastore.TranslationTargetStable {
		return datastore.ErrRepairRequired
	}
	return datastore.ValidateTranslationTargetSourceCoverage(hint, source.TranslationTargetSourceIdentity, fence)
}
