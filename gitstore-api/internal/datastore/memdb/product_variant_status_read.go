// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	gomemdb "github.com/hashicorp/go-memdb"
)

func (m *memdbDatastore) ReadProductVariantParentStatus(ctx context.Context, request datastore.ProductVariantParentReadRequest) (datastore.ProductVariantParentReadResult, error) {
	unknown := datastore.ProductVariantParentReadResult{}
	if err := ctx.Err(); err != nil {
		return unknown, err
	}
	if request.Identity.UID == "" || request.Identity.Namespace == "" || request.Identity.Name == "" ||
		request.ResourceVersion == "" || request.ParentUID == "" || request.ParentName == "" {
		return unknown, datastore.ErrInvalidArgument
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	source, err := variantParentReadSource(txn, request)
	if err != nil {
		return unknown, err
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: source.TranslationTargetSource.NamespaceUID, ProductUID: request.ParentUID}
	parent, err := variantRelationParentState(txn, key, true)
	if err != nil {
		return unknown, err
	}
	if parent.Namespace != source.Namespace || parent.Name != request.ParentName {
		return unknown, datastore.ErrConflict
	}
	if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return unknown, datastore.ErrRepairRequired
	}
	if parent.DeletionTimestamp != nil {
		return datastore.ProductVariantParentReadResult{Terminating: true}, ctx.Err()
	}
	var status catalog.ProductVariantStatus
	if json.Unmarshal(source.Status, &status) != nil || status.ParentEvidence == nil {
		return unknown, datastore.ErrProjectionNotReady
	}
	patch, err := qualifyVariantParentStatus(txn, source, datastore.ProductVariantStatusPatch{
		ResourceVersion: source.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: request.ParentName, UID: request.ParentUID, ResourceVersion: status.ParentEvidence.ParentResourceVersion,
		},
	})
	if err != nil {
		return unknown, err
	}
	return datastore.ProductVariantParentReadResult{Current: datastore.ProductVariantParentStatusEvidenceMatches(source, patch)}, ctx.Err()
}

func (m *memdbDatastore) ReadProductVariantParentPageStatus(ctx context.Context, requests []datastore.ProductVariantParentReadRequest) ([]datastore.ProductVariantParentReadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := datastore.ValidateProductVariantParentPageReadRequests(requests); err != nil {
		return nil, err
	}
	results := make([]datastore.ProductVariantParentReadResult, len(requests))
	if len(requests) == 0 {
		return results, nil
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	request := requests[0]
	namespace, err := txn.First("namespaces", "name", request.Identity.Namespace)
	if err != nil {
		return nil, err
	}
	if namespace == nil {
		return results, nil
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.(*datastore.Namespace).UID, ProductUID: request.ParentUID}
	parent, err := variantRelationParentState(txn, key, true)
	if err != nil {
		if variantParentPageUnknown(err) {
			return results, nil
		}
		return nil, err
	}
	if parent.Namespace != request.Identity.Namespace || parent.Name != request.ParentName {
		return results, nil
	}
	if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return results, nil
	}
	head, err := variantRelationHead(txn, key)
	if err != nil {
		if variantParentPageUnknown(err) {
			return results, nil
		}
		return nil, err
	}
	for index, request := range requests {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result, err := readVariantParentPageItem(txn, request, parent, head)
		if err != nil && !variantParentPageUnknown(err) {
			return nil, err
		}
		if err == nil {
			results[index] = result
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func variantParentPageUnknown(err error) bool {
	return errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrConflict) ||
		errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired) ||
		errors.Is(err, datastore.ErrInvalidArgument)
}

func readVariantParentPageItem(txn *gomemdb.Txn, request datastore.ProductVariantParentReadRequest, parent *datastore.Product, head *datastore.ProductVariantRelationHead) (datastore.ProductVariantParentReadResult, error) {
	unknown := datastore.ProductVariantParentReadResult{}
	source, err := variantParentReadSource(txn, request)
	if err != nil {
		return unknown, err
	}
	if source.TranslationTargetSource.NamespaceUID != head.Key.NamespaceUID {
		return unknown, datastore.ErrConflict
	}
	if parent.DeletionTimestamp != nil {
		return datastore.ProductVariantParentReadResult{Terminating: true}, nil
	}
	state, err := variantCombinationState(txn, source)
	if err != nil {
		return unknown, err
	}
	if state == nil || state.NamespaceUID != head.Key.NamespaceUID || state.ProductUID != head.Key.ProductUID {
		return unknown, datastore.ErrProjectionNotReady
	}
	facts := datastore.ProductVariantParentStatusEvidence{Parent: parent, Head: head, AssignmentHash: &state.Hash}
	if state.Hash != "" {
		facts.Combination, err = variantCombinationClaim(txn, head.Key, state.Hash)
		if err != nil {
			return unknown, err
		}
	}
	var status catalog.ProductVariantStatus
	if json.Unmarshal(source.Status, &status) != nil || status.ParentEvidence == nil {
		return unknown, datastore.ErrProjectionNotReady
	}
	patch, err := datastore.QualifyProductVariantParentStatus(source, datastore.ProductVariantStatusPatch{
		ResourceVersion: source.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: request.ParentName, UID: request.ParentUID, ResourceVersion: status.ParentEvidence.ParentResourceVersion,
		},
	}, facts)
	if err != nil {
		return unknown, err
	}
	return datastore.ProductVariantParentReadResult{Current: datastore.ProductVariantParentStatusEvidenceMatches(source, patch)}, nil
}

func variantParentReadSource(txn *gomemdb.Txn, request datastore.ProductVariantParentReadRequest) (*datastore.ProductVariant, error) {
	source, err := variantForMutation(txn, request.Identity)
	if err != nil {
		return nil, err
	}
	if source.ResourceVersion != request.ResourceVersion || source.Generation != request.Generation ||
		sha256.Sum256(source.Spec) != request.SpecDigest || sha256.Sum256(source.Status) != request.StatusDigest ||
		source.DeletionTimestamp != nil || len(source.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	if source.Kind != "ProductVariant" || source.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return nil, datastore.ErrRepairRequired
	}
	if err := variantMutationParentsActive(txn, source); err != nil {
		return nil, err
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if bound != request.ParentUID || source.ProductRefName != request.ParentName {
		return nil, datastore.ErrConflict
	}
	return source, nil
}

var _ datastore.ProductVariantParentReadStore = (*memdbDatastore)(nil)
var _ datastore.ProductVariantParentPageReadStore = (*memdbDatastore)(nil)
