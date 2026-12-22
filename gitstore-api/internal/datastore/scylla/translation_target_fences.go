// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type translationTargetFenceRecord struct {
	Name, Token, Phase, Evidence, Intent *string
	CreationTimestamp                    *time.Time
}

const productRetirementColumns = "product_retirement_identity,product_retirement_operation," +
	"product_retirement_name_generation,product_retirement_uid_generation,product_retirement_epoch,product_retirement_owner"

const productRetirementPredicate = " AND product_retirement_identity=? AND product_retirement_operation=?" +
	" AND product_retirement_name_generation=? AND product_retirement_uid_generation=?" +
	" AND product_retirement_epoch=? AND product_retirement_owner=?"

type productRetirementToken struct {
	Identity, Operation                  string
	NameGeneration, UIDGeneration, Epoch int64
	Owner                                string
}

type productRetirementRecord struct {
	Identity, Operation                  *string
	NameGeneration, UIDGeneration, Epoch *int64
	Owner                                *string
}

type productRetirementIdentity struct {
	NamespaceUID, Namespace, UID, Name, APIVersion, ResourceVersion string
	CreatedMillis                                                   int64
}

func (t productRetirementToken) args() []any {
	return []any{t.Identity, t.Operation, t.NameGeneration, t.UIDGeneration, t.Epoch, t.Owner}
}

func (r productRetirementRecord) args() []any {
	return []any{r.Identity, r.Operation, r.NameGeneration, r.UIDGeneration, r.Epoch, r.Owner}
}

func productRetirementTokenForIntent(intent productMutationIntent) (productRetirementToken, *productRow, error) {
	if intent.Operation != "delete" || intent.OperationID == "" || intent.NameClaimGeneration < 1 ||
		intent.UIDClaimGeneration < 1 || intent.LeaseEpoch < 0 ||
		(intent.LeaseOwner == nil) != (intent.LeaseEpoch == 0) ||
		(intent.LeaseOwner != nil && *intent.LeaseOwner == "") {
		return productRetirementToken{}, nil, datastore.ErrConflict
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Previous == nil || payload.Next != nil {
		return productRetirementToken{}, nil, datastore.ErrRepairRequired
	}
	row := payload.Previous
	if row.UID != intent.ProductUID || row.NamespaceUID != intent.NamespaceUID ||
		row.NamespaceUID == (gocql.UUID{}) || row.Namespace == "" || row.Name == "" || row.APIVersion == "" ||
		!scyllaTimestampEqual(row.CreationTimestamp, intent.CreationTimestamp) ||
		row.ResourceVersion != intent.ExpectedResourceVersion {
		return productRetirementToken{}, nil, datastore.ErrConflict
	}
	identity, err := json.Marshal(productRetirementIdentity{row.NamespaceUID.String(), row.Namespace, row.UID.String(), row.Name, row.APIVersion,
		row.ResourceVersion, row.CreationTimestamp.UnixMilli()})
	if err != nil {
		return productRetirementToken{}, nil, err
	}
	return productRetirementToken{string(identity), intent.OperationID, intent.NameClaimGeneration,
		intent.UIDClaimGeneration, intent.LeaseEpoch, productIntentLeaseOwner(intent)}, row, nil
}

func supersedableProductRetirement(record productRetirementRecord, token productRetirementToken, row *productRow) bool {
	if row == nil || record.Identity == nil || record.Operation == nil ||
		record.NameGeneration == nil || *record.NameGeneration < 1 || *record.NameGeneration >= token.NameGeneration ||
		record.UIDGeneration == nil || *record.UIDGeneration < 1 || *record.UIDGeneration >= token.UIDGeneration ||
		record.Epoch == nil || *record.Epoch < 0 || record.Owner == nil ||
		(*record.Epoch == 0) != (*record.Owner == "") || !validProductNameUUID(*record.Operation) ||
		*record.Operation == token.Operation {
		return false
	}
	var old productRetirementIdentity
	if json.Unmarshal([]byte(*record.Identity), &old) != nil || old.ResourceVersion == "" {
		return false
	}
	return old.NamespaceUID == row.NamespaceUID.String() && old.Namespace == row.Namespace &&
		old.UID == row.UID.String() && old.Name == row.Name && old.APIVersion == row.APIVersion &&
		old.CreatedMillis == row.CreationTimestamp.UnixMilli()
}

func productTranslationRetirementToken(ctx context.Context) (productRetirementToken, error) {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok {
		return productRetirementToken{}, datastore.ErrProjectionNotReady
	}
	token, _, err := productRetirementTokenForIntent(intent)
	return token, err
}

func validateProductRetirementHead(ctx context.Context, target datastore.TranslationTargetKey, deleting *datastore.TranslationTargetWriteIntent) error {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok {
		return datastore.ErrProjectionNotReady
	}
	_, row, err := productRetirementTokenForIntent(intent)
	if err != nil {
		return err
	}
	if target.NamespaceUID != row.NamespaceUID.String() || target.APIVersion != row.APIVersion ||
		target.Kind != "Product" || target.Name != row.Name || deleting == nil || !deleting.Deleting ||
		deleting.PreviousUID != row.UID.String() || deleting.ExpectedResourceVersion != row.ResourceVersion ||
		!scyllaTimestampEqual(deleting.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrConflict
	}
	return nil
}

// Commit checks never refresh a local token. Only intent preparation/takeover
// may advance it, before the queue lease is published.
func (s *scyllaDatastore) productTranslationRetirementCAS(ctx context.Context, statement string, args ...any) (bool, error) {
	token, err := productTranslationRetirementToken(ctx)
	if err != nil {
		return false, err
	}
	return s.translationIndexCAS(ctx, statement+productRetirementPredicate, append(args, token.args()...)...)
}

type productRetirementPartition struct {
	table, key, condition, hook string
	args, conditionArgs         []any
	replaceIdentity             bool
}

func productRetirementPartitions(row *productRow) ([]productRetirementPartition, error) {
	target := datastore.TranslationTargetKey{NamespaceUID: row.NamespaceUID.String(), APIVersion: row.APIVersion, Kind: "Product", Name: row.Name}
	key, err := datastore.TranslationTargetFenceID(target)
	if err != nil {
		return nil, err
	}
	return []productRetirementPartition{
		{table: "products_by_namespace_uid_shard", key: "namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
			args:          []any{row.NamespaceUID, productNamespaceShard(row.UID.String()), row.CreationTimestamp, row.UID},
			condition:     " AND resource_version=? AND namespace=? AND name=? AND api_version=?",
			conditionArgs: []any{row.ResourceVersion, row.Namespace, row.Name, row.APIVersion}, hook: "fence-target-authority"},
		{table: "products_by_key", key: "namespace=? AND creation_timestamp=? AND uid=?",
			args:          []any{row.Namespace, row.CreationTimestamp, row.UID},
			condition:     " AND resource_version=? AND name=? AND api_version=?",
			conditionArgs: []any{row.ResourceVersion, row.Name, row.APIVersion}, hook: "fence-target-source"},
		{table: "translation_target_tombstones_by_uid", key: "kind=? AND uid=?", args: []any{"Product", row.UID},
			condition: " AND namespace=? AND creation_timestamp=?", conditionArgs: []any{row.Namespace, row.CreationTimestamp}, hook: "fence-target-tombstone"},
		{table: "translation_target_fences_by_name", key: "namespace_uid=? AND api_version=? AND kind=? AND name=?",
			args:      []any{row.NamespaceUID, row.APIVersion, "Product", key},
			condition: " AND target_name=?", conditionArgs: []any{row.Name}, hook: "fence-target-head", replaceIdentity: true},
	}, nil
}

func (s *scyllaDatastore) readProductRetirementRecord(ctx context.Context, partition productRetirementPartition) (productRetirementRecord, error) {
	var record productRetirementRecord
	err := s.session.Session.Query("SELECT "+productRetirementColumns+" FROM "+partition.table+" WHERE "+partition.key, partition.args...).
		WithContext(ctx).Consistency(gocql.Serial).
		Scan(&record.Identity, &record.Operation, &record.NameGeneration, &record.UIDGeneration, &record.Epoch, &record.Owner)
	return record, err
}

func (s *scyllaDatastore) nextProductTranslationRetirementEpoch(ctx context.Context, intent productMutationIntent, epoch int64) (int64, error) {
	if intent.Operation != "delete" {
		return epoch, nil
	}
	_, row, err := productRetirementTokenForIntent(intent)
	if err != nil {
		return 0, err
	}
	partitions, err := productRetirementPartitions(row)
	if err != nil {
		return 0, err
	}
	for _, partition := range partitions {
		record, err := s.readProductRetirementRecord(ctx, partition)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return 0, err
		}
		if record.Epoch != nil && *record.Epoch >= epoch {
			if *record.Epoch == math.MaxInt64 {
				return 0, datastore.ErrRepairRequired
			}
			epoch = *record.Epoch + 1
		}
	}
	return epoch, nil
}

func (s *scyllaDatastore) prepareProductTranslationRetirementFences(ctx context.Context, intent productMutationIntent) error {
	if intent.Operation != "delete" {
		return nil
	}
	token, row, err := productRetirementTokenForIntent(intent)
	if err != nil {
		return err
	}
	if err := s.prepareTranslationTargetRetirement(ctx, "Product", row.Namespace, row.CreationTimestamp, row.UID.String()); err != nil {
		return err
	}
	partitions, err := productRetirementPartitions(row)
	if err != nil {
		return err
	}
	for _, partition := range partitions {
		record, err := s.readProductRetirementRecord(ctx, partition)
		if errors.Is(err, gocql.ErrNotFound) && partition.table != "translation_target_tombstones_by_uid" {
			continue // Removed authority/source or a target that never had a head.
		}
		if err != nil {
			return err
		}
		if partition.table == "products_by_key" {
			var version *string
			err := s.session.Session.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
				row.Namespace, row.CreationTimestamp, row.UID).WithContext(ctx).Consistency(gocql.Serial).Scan(&version)
			if errors.Is(err, gocql.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if version == nil {
				continue
			}
			if *version != row.ResourceVersion {
				stale, err := s.readStaleProductProjectionForRetirement(ctx, row, token)
				if err != nil {
					return err
				}
				record = stale.retirement
				partition.condition, partition.conditionArgs = stale.predicate(row)
			}
		}
		if record.Identity != nil {
			if record.Operation == nil || record.NameGeneration == nil || record.UIDGeneration == nil ||
				record.Epoch == nil || record.Owner == nil {
				return datastore.ErrRepairRequired
			}
			if *record.Identity != token.Identity {
				if !partition.replaceIdentity {
					if !supersedableProductRetirement(record, token, row) {
						return datastore.ErrConflict
					}
					aborted, err := productRegistryMutationChange(*record.Operation, "abort-delete", nil, nil)
					if err != nil {
						return err
					}
					entry, err := (scyllaProductRegistryRecoveryStore{s}).read(ctx, aborted.Entry.Key)
					if err != nil {
						return err
					}
					if entry.Version != 1 || !entry.Tombstone || !reflect.DeepEqual(entry.Payload, aborted.Entry.Payload) {
						return datastore.ErrConflict
					}
				} else {
					target := datastore.TranslationTargetKey{NamespaceUID: row.NamespaceUID.String(), APIVersion: row.APIVersion, Kind: "Product", Name: row.Name}
					head, _, err := s.readTranslationTargetFence(ctx, target)
					if err != nil || head.Phase != datastore.TranslationTargetStable || head.Evidence == nil ||
						head.Evidence.UID != row.UID.String() || head.Evidence.ResourceVersion != row.ResourceVersion {
						return datastore.ErrConflict
					}
					partition.condition += " AND phase='STABLE' AND fence_token=?"
					partition.conditionArgs = append(partition.conditionArgs, head.Token)
				}
			} else {
				if *record.NameGeneration > token.NameGeneration || *record.UIDGeneration > token.UIDGeneration ||
					(*record.Operation == token.Operation && (*record.Epoch > token.Epoch ||
						(*record.Epoch == token.Epoch && *record.Owner != token.Owner))) ||
					(*record.Operation != token.Operation && (*record.NameGeneration >= token.NameGeneration || *record.UIDGeneration >= token.UIDGeneration)) {
					return datastore.ErrConflict
				}
				if reflect.DeepEqual(record.args(), []any{&token.Identity, &token.Operation, &token.NameGeneration, &token.UIDGeneration, &token.Epoch, &token.Owner}) {
					continue
				}
			}
		}
		if partition.hook != "" {
			if err := s.mutations.injector.Inject(partition.hook, failureBefore); err != nil {
				return err
			}
		}
		if partition.table == "products_by_key" {
			fence, err := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, row)
			if err != nil {
				return err
			}
			partition.condition += " AND product_canonical_fence=?"
			partition.conditionArgs = append(partition.conditionArgs, fence)
		}
		args := append(token.args(), partition.args...)
		args = append(args, record.args()...)
		args = append(args, partition.conditionArgs...)
		statement := "UPDATE " + partition.table +
			" SET product_retirement_identity=?,product_retirement_operation=?,product_retirement_name_generation=?," +
			"product_retirement_uid_generation=?,product_retirement_epoch=?,product_retirement_owner=? WHERE " + partition.key +
			" IF product_retirement_identity=? AND product_retirement_operation=? AND product_retirement_name_generation=?" +
			" AND product_retirement_uid_generation=? AND product_retirement_epoch=? AND product_retirement_owner=?" + partition.condition
		var applied bool
		if partition.table == "products_by_namespace_uid_shard" {
			applied, err = s.executeProductRetirementAuthorityCAS(ctx, intent, statement, args)
		} else {
			applied, err = s.translationIndexCAS(ctx, statement, args...)
		}
		if err != nil {
			return productRecoveryUnavailable("persist Product retirement fence in "+partition.table, err)
		}
		if !applied {
			return datastore.ErrConflict
		}
		if partition.hook != "" {
			if err := s.mutations.injector.Inject(partition.hook, failureAfter); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *scyllaDatastore) GetTranslationTargetFence(ctx context.Context, target datastore.TranslationTargetKey) (*datastore.TranslationTargetFence, error) {
	fence, _, err := s.readTranslationTargetFence(ctx, target)
	return fence, err
}

func (s *scyllaDatastore) readTranslationTargetFence(ctx context.Context, target datastore.TranslationTargetKey) (*datastore.TranslationTargetFence, translationTargetFenceRecord, error) {
	var row translationTargetFenceRecord
	if err := ctx.Err(); err != nil {
		return nil, row, err
	}
	key, err := datastore.TranslationTargetFenceID(target)
	if err != nil {
		return nil, row, err
	}
	fence := &datastore.TranslationTargetFence{Target: target}
	err = s.session.Session.Query(
		"SELECT target_name,fence_token,phase,evidence,write_intent,target_creation_timestamp FROM translation_target_fences_by_name WHERE namespace_uid=? AND api_version=? AND kind=? AND name=?",
		mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&row.Name, &row.Token, &row.Phase, &row.Evidence, &row.Intent, &row.CreationTimestamp)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, row, datastore.ErrNotFound
	}
	if err != nil {
		return nil, row, err
	}
	if row.Name == nil || row.Token == nil || row.Phase == nil || row.Evidence == nil {
		return nil, row, datastore.ErrRepairRequired
	}
	fence.Token, fence.Phase = *row.Token, datastore.TranslationTargetPhase(*row.Phase)
	if row.CreationTimestamp != nil {
		fence.CreationTimestamp = *row.CreationTimestamp
	}
	intent := ""
	if row.Intent != nil {
		intent = *row.Intent
	}
	if *row.Name != target.Name || len(*row.Evidence) > 2<<20 || json.Unmarshal([]byte(*row.Evidence), &fence.Evidence) != nil ||
		len(intent) > datastore.MaxTranslationTargetIntentBytes ||
		(intent != "" && json.Unmarshal([]byte(intent), &fence.Intent) != nil) || datastore.ValidateTranslationTargetFence(fence) != nil {
		return nil, row, datastore.ErrRepairRequired
	}
	return fence, row, nil
}

func validateProductVariantTranslationTargetPermission(permission datastore.ProductVariantTranslationTargetPermission) error {
	if permission.Target.Kind != "ProductVariant" {
		return datastore.ErrInvalidArgument
	}
	if _, err := datastore.TranslationTargetFenceID(permission.Target); err != nil {
		return datastore.ErrInvalidArgument
	}
	id, err := uuid.Parse(permission.RevocationToken)
	if err != nil || id == uuid.Nil || id.String() != permission.RevocationToken {
		return datastore.ErrInvalidArgument
	}
	if before := permission.Before; before != nil {
		if before.Target != permission.Target || before.Phase != datastore.TranslationTargetStable ||
			datastore.ValidateTranslationTargetFence(before) != nil || before.Token == permission.RevocationToken ||
			(!before.CreationTimestamp.IsZero() && !before.CreationTimestamp.Equal(before.CreationTimestamp.UTC().Truncate(time.Millisecond))) {
			return datastore.ErrInvalidArgument
		}
	}
	raw, err := json.Marshal(permission)
	if err != nil || len(raw) > datastore.MaxProductVariantIntentBytes {
		return datastore.ErrInvalidArgument
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantUnstartedTranslationTarget(ctx context.Context, permission datastore.ProductVariantTranslationTargetPermission) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateProductVariantTranslationTargetPermission(permission); err != nil {
		return err
	}
	permission.Before = datastore.CloneTranslationTargetFence(permission.Before)
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	target := permission.Target
	key, _ := datastore.TranslationTargetFenceID(target)
	current, row, err := s.readTranslationTargetFence(ctx, target)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return err
	}
	if productVariantTranslationTargetClosed(current, permission) {
		return nil
	}
	if !reflect.DeepEqual(current, permission.Before) {
		return datastore.ErrConflict
	}
	var applied bool
	if current == nil {
		applied, err = s.translationIndexCAS(ctx,
			"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence) VALUES (?,?,?,?,?,?,'STABLE','null') IF NOT EXISTS",
			mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, permission.RevocationToken)
	} else {
		applied, err = s.translationIndexCAS(ctx,
			"UPDATE translation_target_fences_by_name SET fence_token=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
			permission.RevocationToken, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
			row.Name, row.Token, row.Phase, row.Evidence, row.Intent, row.CreationTimestamp)
	}
	if err != nil || applied {
		return err
	}
	current, _, err = s.readTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	if productVariantTranslationTargetClosed(current, permission) {
		return nil
	}
	return datastore.ErrConflict
}

func productVariantTranslationTargetClosed(current *datastore.TranslationTargetFence, permission datastore.ProductVariantTranslationTargetPermission) bool {
	next := datastore.CloneTranslationTargetFence(permission.Before)
	if next == nil {
		next = &datastore.TranslationTargetFence{Target: permission.Target, Phase: datastore.TranslationTargetStable}
	}
	next.Token = permission.RevocationToken
	return reflect.DeepEqual(current, next)
}

func (s *scyllaDatastore) BeginTranslationTargetWrite(ctx context.Context, target datastore.TranslationTargetKey, intent datastore.TranslationTargetWriteIntent, expected string) (*datastore.TranslationTargetFence, error) {
	if target.Kind == "Product" && intent.Deleting {
		if err := validateProductRetirementHead(ctx, target, &intent); err != nil {
			return nil, err
		}
	}
	for range 4 {
		current, err := s.GetTranslationTargetFence(ctx, target)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return nil, err
		}
		if current == nil && target.Kind == "Product" && intent.Deleting {
			return nil, datastore.ErrRepairRequired
		}
		if err := s.holdNamespaceProductVariantTarget(ctx, target); err != nil {
			return nil, err
		}
		next, err := datastore.PlanTranslationTargetWrite(current, target, intent, expected)
		if err != nil {
			return nil, err
		}
		if current != nil && current.Token == next.Token {
			return next, nil
		}
		next, err = s.prepareTranslationTargetPending(ctx, next, expected)
		if err != nil {
			return nil, err
		}
		if err := s.mutations.injector.Inject("reserve-target-head", failureBefore); err != nil {
			return nil, err
		}
		key, _ := datastore.TranslationTargetFenceID(target)
		rawIntent, err := json.Marshal(next.Intent)
		if err != nil {
			return nil, err
		}
		var applied bool
		if current == nil {
			applied, err = s.translationIndexCAS(ctx,
				"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence,write_intent) VALUES (?,?,?,?,?,?,'UPDATING','null',?) IF NOT EXISTS",
				mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, next.Token, string(rawIntent))
		} else {
			statement := "UPDATE translation_target_fences_by_name SET fence_token=?,phase='UPDATING',write_intent=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF phase='STABLE' AND fence_token=?"
			args := []any{next.Token, string(rawIntent), mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, current.Token}
			if target.Kind == "Product" && intent.Deleting {
				if err := validateProductRetirementHead(ctx, target, &intent); err != nil {
					return nil, err
				}
				applied, err = s.productTranslationRetirementCAS(ctx, statement, args...)
			} else {
				applied, err = s.translationIndexCAS(ctx, statement, args...)
			}
		}
		if err != nil {
			return nil, err
		}
		if applied {
			return next, nil
		}
	}
	return nil, datastore.ErrConflict
}

func (s *scyllaDatastore) CompleteTranslationTargetWrite(ctx context.Context, target datastore.TranslationTargetKey, token string, evidence *catalog.TranslationTargetEvidence) error {
	current, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	next, err := datastore.PlanTranslationTargetCompletion(current, token, evidence)
	if err != nil || current.Phase == datastore.TranslationTargetStable {
		return err
	}
	key, _ := datastore.TranslationTargetFenceID(target)
	raw, err := json.Marshal(next.Evidence)
	if err != nil {
		return err
	}
	var createdAt *time.Time
	if !next.CreationTimestamp.IsZero() {
		createdAt = &next.CreationTimestamp
	}
	statement := "UPDATE translation_target_fences_by_name SET phase='STABLE',evidence=?,write_intent=null,target_creation_timestamp=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF phase='UPDATING' AND fence_token=?"
	args := []any{string(raw), createdAt, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, token}
	var applied bool
	if target.Kind == "Product" && current.Intent.Deleting {
		if err := validateProductRetirementHead(ctx, target, current.Intent); err != nil {
			return err
		}
		applied, err = s.productTranslationRetirementCAS(ctx, statement, args...)
	} else {
		applied, err = s.translationIndexCAS(ctx, statement, args...)
	}
	if err != nil {
		return err
	}
	if applied {
		return s.closeTranslationTargetPending(ctx, current, current.Intent.Deleting)
	}
	if target.Kind == "Product" && current.Intent.Deleting {
		return datastore.ErrConflict
	}
	latest, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	_, err = datastore.PlanTranslationTargetCompletion(latest, token, evidence)
	return err
}

func (s *scyllaDatastore) abortTranslationTargetWrite(ctx context.Context, current *datastore.TranslationTargetFence, evidence *catalog.TranslationTargetEvidence) error {
	next, err := datastore.PlanTranslationTargetAbort(current, current.Token, evidence)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("publish-target-abort", failureBefore); err != nil {
		return err
	}
	key, _ := datastore.TranslationTargetFenceID(current.Target)
	raw, err := json.Marshal(next.Evidence)
	if err != nil {
		return err
	}
	var createdAt *time.Time
	if !next.CreationTimestamp.IsZero() {
		createdAt = &next.CreationTimestamp
	}
	statement := "UPDATE translation_target_fences_by_name SET phase='STABLE',evidence=?,write_intent=null,target_creation_timestamp=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF phase='UPDATING' AND fence_token=?"
	args := []any{string(raw), createdAt, mustParseUUID(current.Target.NamespaceUID), current.Target.APIVersion,
		current.Target.Kind, key, current.Token}
	var applied bool
	if current.Target.Kind == "Product" && current.Intent.Deleting {
		if err := validateProductRetirementHead(ctx, current.Target, current.Intent); err != nil {
			return err
		}
		applied, err = s.productTranslationRetirementCAS(ctx, statement, args...)
	} else {
		applied, err = s.translationIndexCAS(ctx, statement, args...)
	}
	if err != nil {
		return err
	}
	if applied {
		return s.closeTranslationTargetPending(ctx, current, current.Intent.PreviousUID == "" && evidence == nil)
	}
	latest, err := s.GetTranslationTargetFence(ctx, current.Target)
	if err != nil {
		return err
	}
	_, err = datastore.PlanTranslationTargetAbort(latest, current.Token, evidence)
	return err
}
