// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productVariantParentReadFrame struct {
	Allocation *productVariantProjectionUIDSnapshot
	Source     *productVariantSourceRow
	Head       *datastore.ProductVariantRelationHead
	Parent     *datastore.Product
	Claim      *productVariantCombinationClaim
	SKU        *datastore.ProductVariantSKUClaimEvidence
	UID        *productVariantParentReadUID
	Domain     productVariantParentReadDomain
	Result     datastore.ProductVariantParentReadResult
}

type productVariantParentReadUID struct {
	Retired           *bool
	Namespace         string
	CreationTimestamp time.Time
}

type productVariantParentReadDomain struct {
	NamespaceVersion, RepositoryVersion string
	NamespaceStatus, RepositoryStatus   *string
	NamespaceDeleted, RepositoryDeleted *time.Time
	Committed                           *bool
}

type productVariantParentPageReadFrame struct {
	Namespace string
	Parent    *datastore.Product
	Head      *datastore.ProductVariantRelationHead
	Items     []*productVariantParentReadFrame
}

func (s *scyllaDatastore) ReadProductVariantParentPageStatus(ctx context.Context, requests []datastore.ProductVariantParentReadRequest) ([]datastore.ProductVariantParentReadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := datastore.ValidateProductVariantParentPageReadRequests(requests); err != nil {
		return nil, err
	}
	if len(requests) == 0 {
		return []datastore.ProductVariantParentReadResult{}, nil
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer cancel()
	// Variants stored without a relation head are verified one by one against
	// plain reads; a head means the guarded page proof applies.
	first, handled, err := s.readProductVariantParentUnfenced(ctx, requests[0])
	if handled {
		results := make([]datastore.ProductVariantParentReadResult, len(requests))
		if err == nil || productVariantParentPageUnknown(err) {
			if err == nil {
				results[0] = first
			}
			for index := 1; index < len(requests); index++ {
				item, _, itemErr := s.readProductVariantParentUnfenced(ctx, requests[index])
				if itemErr != nil && !productVariantParentPageUnknown(itemErr) {
					return nil, itemErr
				}
				if itemErr == nil {
					results[index] = item
				}
			}
			return results, ctx.Err()
		}
		return nil, err
	}
	frame, err := s.prepareProductVariantParentPageRead(ctx, requests)
	if err != nil {
		return nil, err
	}
	return s.verifyProductVariantParentPageRead(ctx, requests, frame)
}

func (s *scyllaDatastore) prepareProductVariantParentPageRead(ctx context.Context, requests []datastore.ProductVariantParentReadRequest) (*productVariantParentPageReadFrame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := datastore.ValidateProductVariantParentPageReadRequests(requests); err != nil {
		return nil, err
	}
	frame := &productVariantParentPageReadFrame{Items: make([]*productVariantParentReadFrame, len(requests))}
	if len(requests) == 0 {
		return frame, nil
	}
	request := requests[0]
	frame.Namespace = request.Identity.Namespace
	namespaceUID, err := s.readVariantPageNamespaceUID(ctx, frame.Namespace)
	if err != nil {
		if productVariantParentPageUnknown(err) {
			return frame, nil
		}
		return nil, err
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID, ProductUID: request.ParentUID}
	frame.Head, _, err = s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		if productVariantParentPageUnknown(err) {
			return frame, nil
		}
		return nil, err
	}
	if !validProductVariantParentReadHead(frame.Head) {
		return frame, nil
	}
	frame.Parent, err = s.readProductVariantRelationParentImage(ctx, frame.Namespace, request.ParentName, key, frame.Head.ResourceVersion, true, true)
	if err != nil {
		if productVariantParentPageUnknown(err) {
			return frame, nil
		}
		return nil, err
	}
	for index, request := range requests {
		item, err := s.readProductVariantParentReadFrameWithParent(ctx, request, frame.Parent, frame.Head)
		if err != nil {
			if productVariantParentPageUnknown(err) {
				continue
			}
			return nil, err
		}
		frame.Items[index] = item
	}
	return frame, ctx.Err()
}

func (s *scyllaDatastore) verifyProductVariantParentPageRead(ctx context.Context, requests []datastore.ProductVariantParentReadRequest, frame *productVariantParentPageReadFrame) ([]datastore.ProductVariantParentReadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make([]datastore.ProductVariantParentReadResult, len(requests))
	if frame.Parent == nil || frame.Head == nil {
		return results, nil
	}
	// One shared parent/head interval encloses every child's forward and
	// reverse proof reads; a first-pass snapshot is not a freshness lease.
	for index := len(frame.Items) - 1; index >= 0; index-- {
		if frame.Items[index] == nil {
			continue
		}
		result, err := s.verifyProductVariantParentReadFrameWithParent(ctx, requests[index], frame.Items[index], false)
		if err != nil {
			if productVariantParentPageUnknown(err) {
				continue
			}
			return nil, err
		}
		results[index] = result
	}
	parent, err := s.readProductVariantRelationParentImage(ctx, frame.Namespace, frame.Parent.Name, frame.Head.Key, frame.Head.ResourceVersion, true, true)
	if err != nil {
		return nil, err
	}
	head, _, err := s.readProductVariantRelationHead(ctx, frame.Head.Key)
	if err != nil {
		return nil, err
	}
	namespaceUID, err := s.readVariantPageNamespaceUID(ctx, frame.Namespace)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(parent, frame.Parent) || !reflect.DeepEqual(head, frame.Head) ||
		namespaceUID != frame.Head.Key.NamespaceUID {
		return nil, datastore.ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func productVariantParentPageUnknown(err error) bool {
	return errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrConflict) ||
		errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired) ||
		errors.Is(err, datastore.ErrInvalidArgument)
}

func validProductVariantParentReadHead(head *datastore.ProductVariantRelationHead) bool {
	return head != nil && (head.Phase == datastore.ProductVariantRelationStable || head.Phase == datastore.ProductVariantRelationTerminating) &&
		head.OperationID == "" && len(head.Intent) == 0 && head.BlockingCount > 0 &&
		head.CoveragePhase == datastore.ProductVariantRelationServing && head.CoverageEpoch != ""
}

func (s *scyllaDatastore) ReadProductVariantParentStatus(ctx context.Context, request datastore.ProductVariantParentReadRequest) (datastore.ProductVariantParentReadResult, error) {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return datastore.ProductVariantParentReadResult{}, err
	}
	defer cancel()
	// Only a variant stored without a relation head is verified here; anything
	// else, including a lookup that is not conclusive, takes the guarded proof.
	if result, handled, err := s.readProductVariantParentUnfenced(ctx, request); handled {
		return result, err
	}
	frame, err := s.readProductVariantParentReadFrame(ctx, request)
	if err != nil {
		return datastore.ProductVariantParentReadResult{}, err
	}
	return s.verifyProductVariantParentReadFrame(ctx, request, frame)
}

// A no-op proof precedes reservation; it never grants permission to publish.
func (s *scyllaDatastore) productVariantParentStatusNoop(ctx context.Context, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch) (bool, error) {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer cancel()
	frame, request, err := s.prepareProductVariantParentStatusNoop(ctx, identity, patch)
	if err != nil || frame == nil {
		return false, err
	}
	result, err := s.verifyProductVariantParentReadFrame(ctx, request, frame)
	return err == nil && result.Current && !result.Terminating, err
}

func (s *scyllaDatastore) prepareProductVariantParentStatusNoop(ctx context.Context, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch) (*productVariantParentReadFrame, datastore.ProductVariantParentReadRequest, error) {
	var request datastore.ProductVariantParentReadRequest
	if err := ctx.Err(); err != nil {
		return nil, request, err
	}
	if patch.ResourceVersion == "" || patch.Parent == nil || patch.Parent.Name == "" || patch.Parent.UID == "" ||
		patch.Parent.ResourceVersion == "" || len(patch.Resolved) != 0 {
		return nil, request, datastore.ErrInvalidArgument
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return nil, request, err
	}
	source, err := row.source()
	if err != nil {
		return nil, request, err
	}
	request = datastore.ProductVariantParentReadRequest{
		Identity: identity, ResourceVersion: patch.ResourceVersion, Generation: source.Generation,
		SpecDigest: sha256.Sum256(source.Spec), StatusDigest: sha256.Sum256(source.Status),
		ParentName: patch.Parent.Name, ParentUID: patch.Parent.UID,
	}
	frame, err := s.readProductVariantParentReadFrame(ctx, request)
	if err != nil || !frame.Result.Current || frame.Result.Terminating {
		return nil, request, err
	}
	source, err = frame.Source.source()
	if err != nil {
		return nil, request, err
	}
	if source.SKU != "" {
		frame.SKU, err = s.readProductVariantSKUClaimEvidence(ctx, frame.Head.Key.NamespaceUID, source.SKU)
		if err != nil {
			return nil, request, err
		}
		if frame.SKU.VariantUID != source.UID || !scyllaTimestampEqual(frame.SKU.CreationTimestamp, source.CreationTimestamp) {
			return nil, request, datastore.ErrConflict
		}
	}
	patch, err = datastore.QualifyProductVariantParentStatus(source, patch, frame.parentStatusEvidence())
	if err != nil {
		return nil, request, err
	}
	candidate := *source
	changed, err := datastore.ApplyProductVariantStatusPatch(&candidate, identity, patch)
	if err != nil || changed {
		return nil, request, err
	}
	return frame, request, nil
}

func (frame *productVariantParentReadFrame) parentStatusEvidence() datastore.ProductVariantParentStatusEvidence {
	facts := datastore.ProductVariantParentStatusEvidence{Parent: frame.Parent, Head: frame.Head, AssignmentHash: frame.Source.CombinationHash}
	if frame.Claim != nil {
		owner := frame.Claim.Owner
		facts.Combination = &datastore.ProductVariantCombinationClaimEvidence{
			NamespaceUID: frame.Head.Key.NamespaceUID, ProductUID: frame.Head.Key.ProductUID, Hash: *frame.Source.CombinationHash,
			VariantUID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp, OperationID: owner.OperationID,
			WriteFence: owner.WriteFence, CanonicalBytes: frame.Claim.CanonicalBytes,
		}
	}
	return facts
}

func (s *scyllaDatastore) readProductVariantParentReadFrame(ctx context.Context, request datastore.ProductVariantParentReadRequest) (*productVariantParentReadFrame, error) {
	return s.readProductVariantParentReadFrameWithParent(ctx, request, nil, nil)
}

func (s *scyllaDatastore) readProductVariantParentReadFrameWithParent(ctx context.Context, request datastore.ProductVariantParentReadRequest, parent *datastore.Product, head *datastore.ProductVariantRelationHead) (*productVariantParentReadFrame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request.ResourceVersion == "" || request.ParentName == "" || request.ParentUID == "" {
		return nil, datastore.ErrInvalidArgument
	}
	row, allocation, err := s.readProductVariantSourceRowAndLocator(ctx, request.Identity)
	if err != nil {
		return nil, err
	}
	source, err := row.source()
	if err != nil {
		return nil, err
	}
	if source.APIVersion != "catalog.gitstore.dev/v1beta1" || source.Kind != "ProductVariant" {
		return nil, datastore.ErrRepairRequired
	}
	if source.ResourceVersion != request.ResourceVersion || source.Generation != request.Generation ||
		sha256.Sum256(source.Spec) != request.SpecDigest || sha256.Sum256(source.Status) != request.StatusDigest ||
		source.DeletionTimestamp != nil || len(source.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if bound != request.ParentUID || source.ProductRefName != request.ParentName {
		return nil, datastore.ErrConflict
	}
	if err := validateProductVariantProductBinding(source, bound); err != nil {
		return nil, err
	}
	uid, err := s.readProductVariantParentReadUID(ctx, row)
	if err != nil {
		return nil, err
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: row.NamespaceUID.String(), ProductUID: bound}
	if head == nil {
		head, _, err = s.readProductVariantRelationHead(ctx, key)
		if err != nil {
			return nil, err
		}
	}
	if !validProductVariantParentReadHead(head) {
		return nil, datastore.ErrProjectionNotReady
	}
	if head.Key != key {
		return nil, datastore.ErrConflict
	}
	if parent == nil {
		parent, err = s.readProductVariantRelationParentImage(ctx, source.Namespace, request.ParentName, key, head.ResourceVersion, true, true)
		if err != nil {
			return nil, err
		}
	} else if parent.Namespace != source.Namespace || parent.Name != request.ParentName || parent.UID != request.ParentUID {
		return nil, datastore.ErrConflict
	}
	frame := &productVariantParentReadFrame{Source: row, Allocation: allocation, Parent: parent, Head: head, UID: uid}
	if row.CombinationHash != nil && *row.CombinationHash != "" {
		frame.Claim, err = s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, *row.CombinationHash)
		if err != nil {
			return nil, err
		}
	}
	frame.Domain, err = s.readProductVariantParentReadDomain(ctx, source.Namespace, key.NamespaceUID, source.RepositoryID, false)
	if err != nil {
		return nil, err
	}
	if parent.DeletionTimestamp != nil {
		frame.Result.Terminating = true
		return frame, nil
	}
	var status catalog.ProductVariantStatus
	if json.Unmarshal(source.Status, &status) != nil || status.ParentEvidence == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	patch, err := datastore.QualifyProductVariantParentStatus(source, datastore.ProductVariantStatusPatch{
		ResourceVersion: source.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: request.ParentName, UID: request.ParentUID, ResourceVersion: status.ParentEvidence.ParentResourceVersion,
		},
	}, frame.parentStatusEvidence())
	if err != nil {
		return nil, err
	}
	frame.Result.Current = datastore.ProductVariantParentStatusEvidenceMatches(source, patch)
	return frame, nil
}

func (s *scyllaDatastore) verifyProductVariantParentReadFrame(ctx context.Context, request datastore.ProductVariantParentReadRequest, frame *productVariantParentReadFrame) (datastore.ProductVariantParentReadResult, error) {
	return s.verifyProductVariantParentReadFrameWithParent(ctx, request, frame, true)
}

func (s *scyllaDatastore) verifyProductVariantParentReadFrameWithParent(ctx context.Context, request datastore.ProductVariantParentReadRequest, frame *productVariantParentReadFrame, verifyParent bool) (datastore.ProductVariantParentReadResult, error) {
	unknown := datastore.ProductVariantParentReadResult{}
	source, err := frame.Source.source()
	if err != nil {
		return unknown, err
	}
	// Reverse the authority read order so unchanged monotonic snapshots share
	// a common interval. A detached first-pass qualification is not a lease.
	if frame.SKU != nil {
		sku, err := s.readProductVariantSKUClaimEvidence(ctx, frame.Head.Key.NamespaceUID, source.SKU)
		if err != nil {
			return unknown, err
		}
		if !reflect.DeepEqual(sku, frame.SKU) {
			return unknown, datastore.ErrConflict
		}
	}
	domain, err := s.readProductVariantParentReadDomain(ctx, source.Namespace, frame.Head.Key.NamespaceUID, source.RepositoryID, true)
	if err != nil {
		return unknown, err
	}
	if !reflect.DeepEqual(domain, frame.Domain) {
		return unknown, datastore.ErrConflict
	}
	if frame.Claim != nil {
		claim, err := s.readProductVariantCombination(ctx, frame.Head.Key.NamespaceUID, frame.Head.Key.ProductUID, *frame.Source.CombinationHash)
		if err != nil {
			return unknown, err
		}
		if !reflect.DeepEqual(claim, frame.Claim) {
			return unknown, datastore.ErrConflict
		}
	}
	parent, head := frame.Parent, frame.Head
	if verifyParent {
		parent, err = s.readProductVariantRelationParentImage(ctx, source.Namespace, request.ParentName, frame.Head.Key, frame.Head.ResourceVersion, true, true)
		if err != nil {
			return unknown, err
		}
		head, _, err = s.readProductVariantRelationHead(ctx, frame.Head.Key)
		if err != nil {
			return unknown, err
		}
	}
	uid, err := s.readProductVariantParentReadUID(ctx, frame.Source)
	if err != nil {
		return unknown, err
	}
	row, err := s.readProductVariantSource(ctx, source.Namespace, source.CreationTimestamp, source.UID)
	if err != nil {
		return unknown, err
	}
	if !reflect.DeepEqual(parent, frame.Parent) || !reflect.DeepEqual(head, frame.Head) ||
		!reflect.DeepEqual(uid, frame.UID) || !reflect.DeepEqual(row, frame.Source) {
		return unknown, datastore.ErrConflict
	}
	locator, err := s.readProductVariantIdentityLocatorSnapshot(ctx, request.Identity)
	if err != nil {
		return unknown, err
	}
	if !reflect.DeepEqual(locator, frame.Allocation) {
		return unknown, datastore.ErrConflict
	}
	return frame.Result, ctx.Err()
}

func (s *scyllaDatastore) readProductVariantParentReadUID(ctx context.Context, row *productVariantSourceRow) (*productVariantParentReadUID, error) {
	return s.readProductVariantUIDReceipt(ctx, row, false)
}

func (s *scyllaDatastore) readProductVariantUIDReceipt(ctx context.Context, row *productVariantSourceRow, retired bool) (*productVariantParentReadUID, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer release()
	snapshot, err := s.readProductVariantProjectionUIDAuthority(ctx, 14,
		productVariantClaimProjectionKey{Kind: "ProductVariant", UID: row.UID.String()})
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := productVariantParentReadUID{Retired: snapshot.Retired,
		Namespace: snapshot.Namespace, CreationTimestamp: snapshot.CreationTimestamp}
	if result.Retired == nil || *result.Retired != retired {
		return nil, datastore.ErrProjectionNotReady
	}
	if result.Namespace != row.Namespace || !result.CreationTimestamp.Equal(row.CreationTimestamp) {
		return nil, datastore.ErrRepairRequired
	}
	return &result, nil
}

func (s *scyllaDatastore) readProductVariantParentReadDomain(ctx context.Context, namespace, namespaceUID, repositoryUID string, reverse bool) (productVariantParentReadDomain, error) {
	result, err := s.readProductVariantRetainedDomain(ctx, namespace, namespaceUID, repositoryUID, reverse)
	if err != nil {
		return result, err
	}
	for _, status := range []*string{result.NamespaceStatus, result.RepositoryStatus} {
		if status != nil && datastore.HasDeletionIntent(jsonOrNil(*status)) {
			return result, datastore.ErrConflict
		}
	}
	if result.NamespaceDeleted != nil || result.RepositoryDeleted != nil {
		return result, datastore.ErrConflict
	}
	return result, nil
}

func (s *scyllaDatastore) readProductVariantRetainedDomain(ctx context.Context, namespace, namespaceUID, repositoryUID string, reverse bool) (productVariantParentReadDomain, error) {
	var result productVariantParentReadDomain
	var id gocql.UUID
	if repositoryUID != "" {
		var err error
		id, err = gocql.ParseUUID(repositoryUID)
		if err != nil || id.String() != repositoryUID {
			return result, datastore.ErrRepairRequired
		}
	}
	readNamespace := func() error {
		var name string
		err := s.session.Session.Query(`SELECT name,resource_version,status,deletion_timestamp,watch_committed
			FROM namespaces_by_uid WHERE uid=?`, mustParseUUID(namespaceUID)).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&name, &result.NamespaceVersion, &result.NamespaceStatus, &result.NamespaceDeleted, &result.Committed)
		if err != nil {
			return err
		}
		if name != namespace || result.NamespaceVersion == "" || result.Committed != nil && !*result.Committed {
			return datastore.ErrProjectionNotReady
		}
		return nil
	}
	readRepository := func() error {
		if repositoryUID == "" {
			return nil
		}
		var name string
		err := s.session.Session.Query(`SELECT namespace,resource_version,status,deletion_timestamp FROM repositories_by_uid WHERE uid=?`, id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&name, &result.RepositoryVersion, &result.RepositoryStatus, &result.RepositoryDeleted)
		if err != nil {
			return err
		}
		if name != namespace || result.RepositoryVersion == "" {
			return datastore.ErrProjectionNotReady
		}
		return nil
	}
	reads := []func() error{readNamespace, readRepository}
	if reverse {
		reads[0], reads[1] = reads[1], reads[0]
	}
	for _, read := range reads {
		if err := read(); err != nil {
			if errors.Is(err, gocql.ErrNotFound) {
				err = datastore.ErrProjectionNotReady
			}
			return result, err
		}
	}
	for _, status := range []*string{result.NamespaceStatus, result.RepositoryStatus} {
		if status != nil && *status != "" && !json.Valid([]byte(*status)) {
			return result, datastore.ErrRepairRequired
		}
	}
	return result, nil
}

var _ datastore.ProductVariantParentReadStore = (*scyllaDatastore)(nil)
