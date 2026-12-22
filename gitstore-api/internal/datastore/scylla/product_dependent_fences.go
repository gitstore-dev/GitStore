// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func productDependentFenceRows(payload productMutationPayload) ([]ownerReferenceDependentRow, error) {
	rows := make(map[string]ownerReferenceDependentRow)
	for _, product := range []*productRow{payload.Previous, payload.Next} {
		if product == nil {
			continue
		}
		refs, err := decodeOwnerReferences(fromProductRow(product).OwnerReferences)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if ref.UID == "" {
				continue
			}
			repository := ref.RepositoryID
			if repository == "" {
				repository = product.RepositoryIDString()
			}
			row := ownerReferenceDependentRow{
				Namespace: product.Namespace, RepositoryID: repository, OwnerUID: ref.UID,
				BlockOwnerDeletion: ref.BlockOwnerDeletion, DependentKind: "Product", DependentUID: product.UID.String(),
			}
			key := row.Namespace + "\x00" + row.RepositoryID + "\x00" + row.OwnerUID
			if row.BlockOwnerDeletion {
				key += "\x001"
			} else {
				key += "\x000"
			}
			rows[key] = row
		}
	}
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]ownerReferenceDependentRow, 0, len(keys))
	for _, key := range keys {
		result = append(result, rows[key])
	}
	return result, nil
}

func productIntentLeaseOwner(intent productMutationIntent) string {
	if intent.LeaseOwner == nil {
		return ""
	}
	return *intent.LeaseOwner
}

func (s *scyllaDatastore) prepareProductDependentFences(ctx context.Context, intent productMutationIntent, payload productMutationPayload) error {
	if intent.UIDClaimGeneration < 1 || intent.NameClaimGeneration < 1 || intent.OperationID == "" {
		return datastore.ErrRepairRequired
	}
	rows, err := productDependentFenceRows(payload)
	if err != nil {
		return err
	}
	retained, err := productRetainedDependentFenceRows(payload)
	if err != nil {
		return err
	}
	for _, row := range rows {
		key := []any{row.Namespace, row.RepositoryID, row.OwnerUID, row.BlockOwnerDeletion, "Product:" + row.DependentUID}
		var generation, epoch *int64
		var operation, owner *string
		var retired *bool
		err := s.session.Session.Query(
			"SELECT product_claim_generation,product_operation_id,product_lease_epoch,product_lease_owner,product_projection_retired "+
				"FROM owner_reference_dependents WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? "+
				"AND dependent_kind='' AND dependent_uid=?", key...,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &operation, &epoch, &owner, &retired)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		keepRetired := productDependentKeepRetired(intent, generation, operation, epoch, retired,
			retained[productOwnerReferenceRowKey(row)])
		values := []any{intent.UIDClaimGeneration, intent.OperationID, intent.LeaseEpoch, productIntentLeaseOwner(intent), intent.NamespaceUID, keepRetired}
		statement := "INSERT INTO owner_reference_dependents " +
			"(product_claim_generation,product_operation_id,product_lease_epoch,product_lease_owner,product_namespace_uid,product_projection_retired," +
			"namespace,repository_id,owner_uid,block_owner_deletion,dependent_kind,dependent_uid) VALUES (?,?,?,?,?,?,?,?,?,?,'',?) IF NOT EXISTS"
		args := append(values, key...)
		if generation != nil {
			if epoch == nil || operation == nil ||
				*generation > intent.UIDClaimGeneration ||
				(*generation == intent.UIDClaimGeneration && (*operation != intent.OperationID || *epoch > intent.LeaseEpoch ||
					(*epoch == intent.LeaseEpoch && (owner == nil || *owner != productIntentLeaseOwner(intent))))) {
				return datastore.ErrConflict
			}

			if *generation == intent.UIDClaimGeneration && *epoch == intent.LeaseEpoch && *operation == intent.OperationID &&
				owner != nil && *owner == productIntentLeaseOwner(intent) {
				continue
			}
			statement = "UPDATE owner_reference_dependents SET product_claim_generation=?,product_operation_id=?,product_lease_epoch=?," +
				"product_lease_owner=?,product_namespace_uid=?,product_projection_retired=? WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? " +
				"AND dependent_kind='' AND dependent_uid=? " +
				"IF product_claim_generation=? AND product_operation_id=? AND product_lease_epoch=? AND product_lease_owner=?"
			var previousOwner any
			if owner != nil {
				previousOwner = *owner
			}
			args = append(args, *generation, *operation, *epoch, previousOwner)
		}
		applied, err := s.session.Query(statement, nil).WithContext(ctx).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
	}
	if intent.LeaseOwner != nil {
		return s.renewProductDependentFenceLeases(ctx, intent, payload)
	}
	return nil
}

func productDependentKeepRetired(
	intent productMutationIntent, generation *int64, operation *string, epoch *int64, retired *bool, retained bool,
) bool {
	if generation == nil || *generation != intent.UIDClaimGeneration ||
		operation == nil || *operation != intent.OperationID || retired == nil || !*retired {
		return false
	}
	// A newer recovery epoch fences delayed deletes before reopening a retained key.
	return intent.Operation != "update" || epoch == nil || intent.LeaseEpoch <= *epoch || !retained
}

func productRetainedDependentFenceRows(payload productMutationPayload) (map[productOwnerReferenceKey]bool, error) {
	previous, err := productDependentFenceRows(productMutationPayload{Previous: payload.Previous})
	if err != nil {
		return nil, err
	}
	current, err := productDependentFenceRows(productMutationPayload{Next: payload.Next})
	if err != nil {
		return nil, err
	}
	keys := make(map[productOwnerReferenceKey]bool, len(current))
	for _, row := range current {
		keys[productOwnerReferenceRowKey(row)] = true
	}
	retained := make(map[productOwnerReferenceKey]bool)
	for _, row := range previous {
		key := productOwnerReferenceRowKey(row)
		if keys[key] {
			retained[key] = true
		}
	}
	return retained, nil
}

func (s *scyllaDatastore) nextProductRecoveryEpoch(ctx context.Context, intent productMutationIntent, payload productMutationPayload) (int64, error) {
	epoch := intent.LeaseEpoch
	row := payload.Next
	if row == nil {
		row = payload.Previous
	}
	if row == nil {
		return 0, datastore.ErrRepairRequired
	}
	listing, _, err := (scyllaProductListingFenceStore{s}).read(ctx, row)
	if err != nil {
		return 0, err
	}
	if listing != nil && listing.Generation == intent.UIDClaimGeneration && listing.Operation == intent.OperationID {
		epoch = max(epoch, listing.Epoch)
	}
	nameFence, err := (scyllaProductNameFenceStore{s}).read(ctx, row)
	if err != nil {
		return 0, err
	}
	if nameFence.Fence != nil && nameFence.Fence.NamespaceUID == intent.NamespaceUID.String() &&
		nameFence.Fence.Generation == intent.NameClaimGeneration && nameFence.Fence.Operation == intent.OperationID {
		epoch = max(epoch, nameFence.Fence.Epoch)
	}
	uidFence, err := (scyllaProductUIDFenceStore{s}).read(ctx, row)
	if err != nil {
		return 0, err
	}
	if uidFence.Fence != nil && uidFence.Fence.NamespaceUID == intent.NamespaceUID.String() &&
		uidFence.Fence.Generation == intent.UIDClaimGeneration && uidFence.Fence.Operation == intent.OperationID {
		epoch = max(epoch, uidFence.Fence.Epoch)
	}
	if intent.Operation == "create" {
		canonical, err := (scyllaProductCanonicalFenceStore{s}).read(ctx, row)
		if err != nil {
			return 0, err
		}
		if canonical.Fence != nil && canonical.Fence.NamespaceUID == intent.NamespaceUID.String() &&
			canonical.Fence.Generation == intent.UIDClaimGeneration && canonical.Fence.Operation == intent.OperationID {
			epoch = max(epoch, canonical.Fence.Epoch)
		}
	}
	name, uid, err := s.readProductClaims(ctx, row)
	if err != nil {
		return 0, err
	}
	for _, claim := range []productClaim{name, uid} {
		if claim.LeaseEpoch != nil {
			epoch = max(epoch, *claim.LeaseEpoch)
		}
	}
	rows, err := productDependentFenceRows(payload)
	if err != nil {
		return 0, err
	}
	for _, dependent := range rows {
		var previousEpoch *int64
		err := s.session.Session.Query(
			"SELECT product_lease_epoch FROM owner_reference_dependents WHERE namespace=? AND repository_id=? AND owner_uid=? "+
				"AND block_owner_deletion=? AND dependent_kind='' AND dependent_uid=?",
			dependent.Namespace, dependent.RepositoryID, dependent.OwnerUID, dependent.BlockOwnerDeletion, "Product:"+dependent.DependentUID,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&previousEpoch)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return 0, err
		}
		if previousEpoch != nil {
			epoch = max(epoch, *previousEpoch)
		}
	}
	if epoch < 0 || epoch == int64(^uint64(0)>>1) {
		return 0, datastore.ErrRepairRequired
	}
	return epoch + 1, nil
}

func (s *scyllaDatastore) renewProductDependentFenceLeases(ctx context.Context, intent productMutationIntent, payload productMutationPayload) error {
	rows, err := productDependentFenceRows(payload)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := verifyProductDependentRecoveryFence(intent, row, func(statement string, args []any) (bool, error) {
			return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
				SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
		}); err != nil {
			return err
		}
	}
	return nil
}

func verifyProductDependentRecoveryFence(
	intent productMutationIntent, row ownerReferenceDependentRow, executeCAS func(string, []any) (bool, error),
) error {
	if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 {
		return datastore.ErrConflict
	}
	owner := *intent.LeaseOwner
	applied, err := executeCAS(
		"UPDATE owner_reference_dependents SET product_lease_owner=? "+
			"WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? "+
			"AND dependent_kind='' AND dependent_uid=? "+
			"IF product_claim_generation=? AND product_operation_id=? AND product_lease_epoch=? AND product_lease_owner=?",
		[]any{owner, row.Namespace, row.RepositoryID, row.OwnerUID, row.BlockOwnerDeletion, "Product:" + row.DependentUID,
			intent.UIDClaimGeneration, intent.OperationID, intent.LeaseEpoch, owner},
	)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) productDependentIntent(ctx context.Context, row ownerReferenceDependentRow) (productMutationIntent, error) {
	if intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent); ok {
		if intent.ProductUID.String() != row.DependentUID {
			return productMutationIntent{}, datastore.ErrConflict
		}
		return intent, nil
	}
	uid, err := gocql.ParseUUID(row.DependentUID)
	if err != nil {
		return productMutationIntent{}, datastore.ErrInvalidArgument
	}
	var operation string
	err = s.session.Session.Query("SELECT operation_id FROM product_uid_claims_by_uid WHERE uid=?", uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&operation)
	if err != nil {
		return productMutationIntent{}, datastore.ErrProjectionNotReady
	}
	var intent productMutationIntent
	err = s.session.Query("SELECT queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
		"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,phase,lease_epoch,lease_owner,"+
		"lease_expires_at,intent_payload FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(productNamespaceShard(row.DependentUID), operation).GetRelease(&intent)
	if err != nil || intent.LeaseEpoch != 0 || intent.LeaseOwner != nil || intent.Phase != "PREPARED" {
		return productMutationIntent{}, datastore.ErrConflict
	}
	version := intent.TargetResourceVersion
	if intent.Operation == "delete" {
		version = intent.ExpectedResourceVersion
	}
	if row.ResourceVersion != "" && row.ResourceVersion != version {
		return productMutationIntent{}, datastore.ErrConflict
	}

	return intent, nil
}

func ownerReferencePayloadEqual(left, right json.RawMessage) bool {
	l, leftErr := decodeOwnerReferences(left)
	r, rightErr := decodeOwnerReferences(right)
	return leftErr == nil && rightErr == nil && reflect.DeepEqual(l, r)
}

func (s *scyllaDatastore) writeProductOwnerReferenceDependent(ctx context.Context, row ownerReferenceDependentRow, statement string, args []any) error {
	intent, err := s.productDependentIntent(ctx, row)
	if err != nil {
		return err
	}
	return executeProductOwnerReferenceMutation(intent, row, statement, args, func(query string, values []any) (bool, error) {
		return s.session.Query(query, nil).WithContext(ctx).Consistency(gocql.Quorum).
			SerialConsistency(gocql.Serial).Bind(values...).ExecCASRelease()
	})
}

func executeProductOwnerReferenceMutation(
	intent productMutationIntent, row ownerReferenceDependentRow, statement string, args []any,
	executeCAS func(string, []any) (bool, error),
) error {
	if strings.HasPrefix(strings.TrimSpace(statement), "DELETE") {
		return deleteProductOwnerReferenceDependent(intent, row, statement, args, executeCAS)
	}
	applied, err := writeProductOwnerReferenceDependentCAS(intent, row, statement, args, executeCAS)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func writeProductOwnerReferenceDependentCAS(
	intent productMutationIntent, row ownerReferenceDependentRow, statement string, args []any,
	executeCAS func(string, []any) (bool, error),
) (bool, error) {
	guard := "UPDATE owner_reference_dependents SET product_operation_id=? " +
		"WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? AND dependent_kind='' AND dependent_uid=? " +
		"IF product_claim_generation=? AND product_operation_id=? AND product_lease_epoch=? AND product_lease_owner=? AND product_namespace_uid=? AND product_projection_retired=false"
	values := []any{intent.OperationID, row.Namespace, row.RepositoryID, row.OwnerUID, row.BlockOwnerDeletion,
		"Product:" + row.DependentUID, intent.UIDClaimGeneration, intent.OperationID,
		intent.LeaseEpoch, productIntentLeaseOwner(intent), intent.NamespaceUID}
	values = append(values, args...)
	return executeCAS("BEGIN BATCH "+guard+"; "+statement+"; APPLY BATCH", values)
}

func deleteProductOwnerReferenceDependent(
	intent productMutationIntent, row ownerReferenceDependentRow, statement string, args []any,
	executeCAS func(string, []any) (bool, error),
) error {
	guard := "UPDATE owner_reference_dependents SET product_projection_retired=true " +
		"WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? AND dependent_kind='' AND dependent_uid=? " +
		"IF product_claim_generation=? AND product_operation_id=? AND product_lease_epoch=? AND product_lease_owner=? AND product_namespace_uid=? AND product_projection_retired=?"
	for _, retired := range []bool{false, true} {
		values := []any{row.Namespace, row.RepositoryID, row.OwnerUID, row.BlockOwnerDeletion,
			"Product:" + row.DependentUID, intent.UIDClaimGeneration, intent.OperationID,
			intent.LeaseEpoch, productIntentLeaseOwner(intent), intent.NamespaceUID, retired}
		values = append(values, args...)
		applied, err := executeCAS("BEGIN BATCH "+guard+"; "+statement+"; APPLY BATCH", values)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func decodeProductIntentPayload(intent productMutationIntent) (productMutationPayload, error) {
	var payload productMutationPayload
	if len(intent.Payload) == 0 || len(intent.Payload) > productMutationIntentMaxBytes ||
		json.Unmarshal([]byte(intent.Payload), &payload) != nil {
		return payload, datastore.ErrRepairRequired
	}
	return payload, nil
}
