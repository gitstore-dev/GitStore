// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productProjectionRetirementScrub = "kind='Product',generation=null,revision=null,creation_actor=null,update_timestamp=null," +
	"update_actor=null,labels=null,annotations=null,owner_references=null,finalizers=null,deletion_timestamp=null," +
	"repository_id=null,source_path=null,git_commit_sha=null,git_ref=null,spec=null,body=null,status=null,translation_source_identity=null"

var productProjectionRetirementScalarColumns = []string{
	"generation", "revision", "creation_actor", "update_timestamp", "update_actor",
	"owner_references", "deletion_timestamp", "repository_id", "source_path",
	"git_commit_sha", "git_ref", "spec", "body", "status", "translation_source_identity",
}

type staleProductProjection struct {
	version, source string
	retirement      productRetirementRecord
}

func eligibleRetiredProductProjectionVersion(source, retired string) bool {
	if source == "" || len(source) > productMutationIntentMaxBytes || len(retired) > productMutationIntentMaxBytes {
		return false
	}
	if source == retired {
		return true
	}
	last, positive := positiveProductVersionDigits(retired)
	if !positive {
		return false
	}
	previous, positive := positiveProductVersionDigits(source)
	if !positive {
		// Product status normalizes a non-positive or non-decimal birth version to 1.
		return true
	}
	return len(previous) < len(last) || len(previous) == len(last) && previous < last
}

func positiveProductVersionDigits(version string) (string, bool) {
	if version == "" {
		return "", false
	}
	negative := version[0] == '-'
	if negative || version[0] == '+' {
		version = version[1:]
	}
	if version == "" {
		return "", false
	}
	for i := range len(version) {
		if version[i] < '0' || version[i] > '9' {
			return "", false
		}
	}
	digits := strings.TrimLeft(version, "0")
	return digits, !negative && digits != ""
}

// A retired UID and its immutable deletion operation prove that no later
// Product write can be accepted. A same-incarnation projection no newer than
// the deleted version may be fenced; a newer or unidentifiable row may not.
func (s *scyllaDatastore) readStaleProductProjectionForRetirement(ctx context.Context, row *productRow, token productRetirementToken) (*staleProductProjection, error) {
	var retired *bool
	var namespace string
	var created time.Time
	var tombstone productRetirementRecord
	err := s.session.Session.Query("SELECT retired,namespace,creation_timestamp,"+productRetirementColumns+
		" FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?", row.UID).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&retired, &namespace, &created, &tombstone.Identity,
		&tombstone.Operation, &tombstone.NameGeneration, &tombstone.UIDGeneration, &tombstone.Epoch, &tombstone.Owner)
	if err != nil {
		return nil, err
	}
	if retired == nil || !*retired || namespace != row.Namespace || !scyllaTimestampEqual(created, row.CreationTimestamp) ||
		tombstone.Identity == nil || *tombstone.Identity != token.Identity || tombstone.Operation == nil ||
		*tombstone.Operation != token.Operation || tombstone.NameGeneration == nil || *tombstone.NameGeneration != token.NameGeneration ||
		tombstone.UIDGeneration == nil || *tombstone.UIDGeneration != token.UIDGeneration ||
		tombstone.Epoch == nil || tombstone.Owner == nil || *tombstone.Epoch > token.Epoch ||
		(*tombstone.Epoch == token.Epoch && *tombstone.Owner != token.Owner) {
		return nil, datastore.ErrConflict
	}
	head, err := s.GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: row.NamespaceUID.String(), APIVersion: row.APIVersion, Kind: "Product", Name: row.Name,
	})
	if err != nil {
		return nil, err
	}
	if head.Phase != datastore.TranslationTargetStable || head.Intent != nil ||
		(head.Evidence != nil && head.Evidence.UID == row.UID.String()) {
		return nil, datastore.ErrProjectionNotReady
	}
	var namespaceUID *gocql.UUID
	var name, apiVersion, kind, version, source *string
	var sourceRetired *bool
	var snapshot staleProductProjection
	err = s.session.Session.Query("SELECT namespace_uid,name,api_version,kind,resource_version,translation_source_identity,"+
		"translation_retired,"+productRetirementColumns+" FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		row.Namespace, row.CreationTimestamp, row.UID).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&namespaceUID, &name, &apiVersion, &kind, &version, &source, &sourceRetired, &snapshot.retirement.Identity,
			&snapshot.retirement.Operation, &snapshot.retirement.NameGeneration, &snapshot.retirement.UIDGeneration,
			&snapshot.retirement.Epoch, &snapshot.retirement.Owner)
	if err != nil {
		return nil, err
	}
	if namespaceUID == nil || *namespaceUID != row.NamespaceUID || name == nil || *name != row.Name ||
		apiVersion == nil || *apiVersion != row.APIVersion || kind == nil || *kind != "Product" ||
		version == nil || !eligibleRetiredProductProjectionVersion(*version, row.ResourceVersion) ||
		source == nil || *source == "" || len(*source) > 512 || sourceRetired != nil {
		return nil, datastore.ErrConflict
	}
	var identity translationTargetSourceRecord
	decoder := json.NewDecoder(strings.NewReader(*source))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&identity) != nil || decoder.Decode(new(any)) != io.EOF ||
		identity.NamespaceUID != row.NamespaceUID.String() {
		return nil, datastore.ErrRepairRequired
	}
	mutation, err := uuid.Parse(identity.MutationID)
	if err != nil || mutation == uuid.Nil || mutation.String() != identity.MutationID {
		return nil, datastore.ErrRepairRequired
	}
	if err := validateStaleProductRetirementOwner(snapshot.retirement, token); err != nil {
		return nil, err
	}
	snapshot.version, snapshot.source = *version, *source
	return &snapshot, nil
}

func validateStaleProductRetirementOwner(record productRetirementRecord, token productRetirementToken) error {
	if record.Identity == nil && record.Operation == nil && record.NameGeneration == nil && record.UIDGeneration == nil &&
		record.Epoch == nil && record.Owner == nil {
		return nil
	}
	if record.Identity == nil || *record.Identity != token.Identity || record.Operation == nil || *record.Operation != token.Operation ||
		record.NameGeneration == nil || *record.NameGeneration != token.NameGeneration || record.UIDGeneration == nil ||
		*record.UIDGeneration != token.UIDGeneration || record.Epoch == nil || record.Owner == nil ||
		*record.Epoch < 0 || (*record.Owner == "") != (*record.Epoch == 0) || *record.Epoch > token.Epoch ||
		(*record.Epoch == token.Epoch && *record.Owner != token.Owner) {
		return datastore.ErrConflict
	}
	return nil
}

func (p staleProductProjection) predicate(row *productRow) (string, []any) {
	return " AND namespace_uid=? AND name=? AND api_version=? AND kind=? AND resource_version=?" +
			" AND translation_source_identity=? AND translation_retired=null",
		[]any{row.NamespaceUID, row.Name, row.APIVersion, row.Kind, p.version, p.source}
}

func (s *scyllaDatastore) adoptStaleProductProjection(ctx context.Context, row *productRow, ensureLease func() error) error {
	token, err := productTranslationRetirementToken(ctx)
	if err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	snapshot, err := s.readStaleProductProjectionForRetirement(ctx, row, token)
	if err != nil {
		return err
	}
	fence, err := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, row)
	if err != nil {
		return err
	}
	condition, conditionArgs := snapshot.predicate(row)
	args := append(token.args(), row.Namespace, row.CreationTimestamp, row.UID)
	args = append(args, snapshot.retirement.args()...)
	args = append(args, fence)
	args = append(args, conditionArgs...)
	applied, err := s.translationIndexCAS(ctx, "UPDATE products_by_key SET product_retirement_identity=?,product_retirement_operation=?,"+
		"product_retirement_name_generation=?,product_retirement_uid_generation=?,product_retirement_epoch=?,product_retirement_owner=? "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=? IF product_retirement_identity=? AND product_retirement_operation=?"+
		" AND product_retirement_name_generation=? AND product_retirement_uid_generation=? AND product_retirement_epoch=?"+
		" AND product_retirement_owner=? AND product_canonical_fence=?"+condition, args...)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("fence-stale-target-source", failureAfter); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	fence, err = productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, row)
	if err != nil {
		return err
	}
	applied, err = s.productTranslationRetirementCAS(ctx, "UPDATE products_by_key SET resource_version=?,translation_retired=true,"+
		productProjectionRetirementScrub+" WHERE namespace=? AND creation_timestamp=? AND uid=? "+
		"IF resource_version=? AND translation_source_identity=? AND translation_retired=null AND product_canonical_fence=?",
		row.ResourceVersion, row.Namespace, row.CreationTimestamp, row.UID, snapshot.version, snapshot.source, fence)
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
		return datastore.ErrConflict
	}
	return s.mutations.injector.Inject("compact-target-retirement", failureAfter)
}

// A permanent, payload-free row blocks a delayed IF NOT EXISTS projection
// insert. The UID tombstone proves that this is retirement evidence, not data.
func readProductProjectionRetirement(ctx context.Context, session *gocql.Session, namespace string, created time.Time, uid gocql.UUID) (bool, error) {
	var namespaceUID *gocql.UUID
	var name, apiVersion, kind, version, source *string
	var retired *bool
	var record productRetirementRecord
	err := session.Query(
		"SELECT namespace_uid,name,api_version,kind,resource_version,translation_source_identity,translation_retired,"+
			productRetirementColumns+" FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace, created, uid,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&namespaceUID, &name, &apiVersion, &kind, &version, &source, &retired,
		&record.Identity, &record.Operation, &record.NameGeneration, &record.UIDGeneration, &record.Epoch, &record.Owner)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if source != nil || retired == nil || !*retired {
		return false, nil
	}
	var identity struct {
		NamespaceUID, Namespace, UID, Name, APIVersion, ResourceVersion string
		CreatedMillis                                                   int64
	}
	if namespaceUID == nil || *namespaceUID == (gocql.UUID{}) || name == nil || apiVersion == nil || kind == nil ||
		version == nil || record.Identity == nil || len(*record.Identity) > 2048 || record.Operation == nil ||
		record.NameGeneration == nil || *record.NameGeneration < 1 || record.UIDGeneration == nil || *record.UIDGeneration < 1 ||
		record.Epoch == nil || *record.Epoch < 0 || record.Owner == nil ||
		(*record.Owner == "") != (*record.Epoch == 0) || *kind != "Product" ||
		json.Unmarshal([]byte(*record.Identity), &identity) != nil ||
		identity.NamespaceUID != namespaceUID.String() || identity.Namespace != namespace || identity.UID != uid.String() ||
		identity.Name != *name || identity.APIVersion != *apiVersion || identity.ResourceVersion != *version ||
		identity.CreatedMillis != created.UnixMilli() {
		return false, datastore.ErrRepairRequired
	}
	operation, err := uuid.Parse(*record.Operation)
	if err != nil || operation == uuid.Nil || operation.String() != *record.Operation {
		return false, datastore.ErrRepairRequired
	}
	var retiredUID *bool
	var tombstoneNamespace string
	var tombstoneCreated time.Time
	var tombstone productRetirementRecord
	err = session.Query(
		"SELECT retired,namespace,creation_timestamp,"+productRetirementColumns+
			" FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?", uid,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&retiredUID, &tombstoneNamespace, &tombstoneCreated,
		&tombstone.Identity, &tombstone.Operation, &tombstone.NameGeneration, &tombstone.UIDGeneration, &tombstone.Epoch, &tombstone.Owner)
	if err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return false, datastore.ErrRepairRequired
		}
		return false, err
	}
	if retiredUID == nil || !*retiredUID || tombstoneNamespace != namespace ||
		!scyllaTimestampEqual(tombstoneCreated, created) || tombstone.Identity == nil || *tombstone.Identity != *record.Identity ||
		tombstone.Operation == nil || *tombstone.Operation != *record.Operation ||
		tombstone.NameGeneration == nil || *tombstone.NameGeneration != *record.NameGeneration ||
		tombstone.UIDGeneration == nil || *tombstone.UIDGeneration != *record.UIDGeneration {
		return false, datastore.ErrRepairRequired
	}
	fields := make([]string, len(productProjectionRetirementScalarColumns))
	writes := make([]*int64, len(fields))
	destinations := make([]any, 0, len(fields)+3)
	for i, column := range productProjectionRetirementScalarColumns {
		fields[i] = "writetime(" + column + ")"
		destinations = append(destinations, &writes[i])
	}
	var labels, annotations map[string]string
	var finalizers []string
	destinations = append(destinations, &labels, &annotations, &finalizers)
	err = session.Query("SELECT "+strings.Join(fields, ",")+",labels,annotations,finalizers"+
		" FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace, created, uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(destinations...)
	if err != nil {
		return false, err
	}
	for _, write := range writes {
		if write != nil {
			return false, datastore.ErrProjectionNotReady
		}
	}
	if labels != nil || annotations != nil || finalizers != nil {
		return false, datastore.ErrProjectionNotReady
	}
	return true, nil
}
