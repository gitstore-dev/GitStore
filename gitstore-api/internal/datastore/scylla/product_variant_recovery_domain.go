// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productVariantProjectionDomain struct {
	NamespaceUID, RepositoryUID     string
	NamespaceEpoch, RepositoryEpoch int64
}

type productVariantProjectionDomainSource struct {
	NamespaceUID                 gocql.UUID
	RepositoryUID                *gocql.UUID
	Name, ResourceVersion, Fence string
	FrozenIdentityHash           [sha256.Size]byte
}

type productVariantProjectionDomainSnapshot struct {
	Source          productVariantProjectionDomainSource
	Fence           namespaceCatalogFence
	Metadata        productVariantParentReadDomain
	RepositoryEpoch int64
}

func (s *scyllaDatastore) readProductVariantProjectionDomain(ctx context.Context, proof *productVariantProjectionUID,
	previous *productVariantProjectionDomainSnapshot) (*productVariantProjectionDomainSnapshot, error) {
	result := &productVariantProjectionDomainSnapshot{}
	readSource := func() error {
		var intent, pending *string
		var retired *bool
		var kind, apiVersion *string
		var frozen string
		err := s.session.Session.Query(`SELECT namespace_uid,repository_id,name,resource_version,write_fence,
			mutation_intent,pending_bucket,translation_retired,kind,api_version,translation_source_identity
			FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			proof.Source.Namespace, proof.Source.CreationTimestamp, mustParseUUID(proof.Source.UID)).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&result.Source.NamespaceUID, &result.Source.RepositoryUID,
			&result.Source.Name, &result.Source.ResourceVersion, &result.Source.Fence, &intent, &pending, &retired, &kind, &apiVersion, &frozen)
		if err != nil {
			return err
		}
		if result.Source.NamespaceUID == (gocql.UUID{}) || result.Source.ResourceVersion != proof.ResourceVersion ||
			result.Source.Fence != proof.WriteFence || result.Source.RepositoryUID != nil && *result.Source.RepositoryUID == (gocql.UUID{}) ||
			intent != nil || pending != nil || retired == nil || *retired ||
			kind == nil || *kind != "ProductVariant" || apiVersion == nil || *apiVersion != "catalog.gitstore.dev/v1beta1" {
			return datastore.ErrProjectionNotReady
		}
		var identity translationTargetSourceRecord
		if len(frozen) > 4096 || json.Unmarshal([]byte(frozen), &identity) != nil ||
			identity.NamespaceUID != result.Source.NamespaceUID.String() || identity.WriteToken == "" ||
			identity.Canceled || identity.Invalidated {
			return datastore.ErrProjectionNotReady
		}
		result.Source.FrozenIdentityHash = sha256.Sum256([]byte(frozen))
		return nil
	}
	reverse := previous != nil
	if !reverse {
		if err := readSource(); err != nil {
			return nil, err
		}
	} else {
		result.Source = previous.Source
	}
	namespaceUID := result.Source.NamespaceUID.String()
	repositoryUID := ""
	if result.Source.RepositoryUID != nil {
		repositoryUID = result.Source.RepositoryUID.String()
	}
	readIdentity := func() error {
		current, err := s.readVariantPageNamespaceUID(ctx, proof.Source.Namespace)
		if err == nil && current != namespaceUID {
			err = datastore.ErrProjectionNotReady
		}
		return err
	}
	readFence := func() error {
		var err error
		result.Fence, err = s.readNamespaceCatalogFence(ctx, result.Source.NamespaceUID)
		if err == nil && result.Fence.Pending != 0 {
			err = datastore.ErrProjectionNotReady
		}
		return err
	}
	readMetadata := func() error {
		var err error
		result.Metadata, err = s.readProductVariantRetainedDomain(ctx, proof.Source.Namespace, namespaceUID, repositoryUID, reverse)
		return err
	}
	readMembership := func() error {
		if repositoryUID == "" {
			return nil
		}
		var marker, namespace string
		err := s.session.Session.Query("SELECT name,namespace FROM "+repositoryResourcesTable+
			" WHERE repository_id=? AND shard=? AND kind='' AND uid=?",
			*result.Source.RepositoryUID, categoryProductShard(proof.Source.UID), mustParseUUID(proof.Source.UID)).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&marker, &namespace)
		if err != nil {
			return err
		}
		epoch, retired, err := decodeProductVariantRepositoryFence(marker)
		if err != nil {
			return err
		}
		if retired || namespace != proof.Source.Namespace {
			return datastore.ErrProjectionNotReady
		}
		result.RepositoryEpoch = epoch
		source := &datastore.ProductVariant{
			Namespace: proof.Source.Namespace, UID: proof.Source.UID, Name: result.Source.Name,
			CreationTimestamp: proof.Source.CreationTimestamp, RepositoryID: repositoryUID,
		}
		return s.verifyProductVariantNamespaceRepositoryMembership(ctx, epoch, source, false)
	}
	reads := []func() error{readIdentity, readFence, readMetadata, readMembership}
	if reverse {
		reads = []func() error{readMembership, readMetadata, readFence, readIdentity, readSource}
	}
	for _, read := range reads {
		if err := read(); err != nil {
			return nil, err
		}
	}
	if result.RepositoryEpoch > result.Fence.Epoch {
		return nil, datastore.ErrProjectionNotReady
	}
	return result, nil
}

func (s *scyllaDatastore) checkProductVariantProjectionDomain(ctx context.Context, generation *productVariantProjectionControl,
	family int, key productVariantClaimProjectionKey) (*productVariantProjectionUID, *productVariantProjectionDomain, string, string, error) {
	uid, digest, outcome, err := s.checkProductVariantProjectionUIDAuthority(ctx, generation, family, key)
	if err != nil || outcome != "UID_MATCH" {
		return nil, nil, "", outcome, err
	}
	if uid.State != "MATCH" {
		// Closed source correspondence is not live ownership-domain permission.
		return uid, nil, digest, "DOMAIN_NOT_LIVE", nil
	}
	classify := func(err error) (*productVariantProjectionUID, *productVariantProjectionDomain, string, string, error) {
		if errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired) ||
			errors.Is(err, datastore.ErrNotFound) || errors.Is(err, gocql.ErrNotFound) || errors.Is(err, datastore.ErrConflict) {
			return nil, nil, "", "DOMAIN_UNVERIFIED", nil
		}
		return nil, nil, "", "READ_FAILED", err
	}
	before, err := s.readProductVariantProjectionDomain(ctx, uid, nil)
	if err != nil {
		return classify(err)
	}
	if err := s.mutations.injector.Inject("verify-variant-projection-domain", failureBefore); err != nil {
		return nil, nil, "", "READ_FAILED", err
	}
	current, currentDigest, outcome, err := s.checkProductVariantProjectionUIDAuthority(ctx, generation, family, key)
	if err != nil {
		return nil, nil, "", "READ_FAILED", err
	}
	if outcome != "UID_MATCH" || digest != currentDigest || !reflect.DeepEqual(uid, current) {
		return nil, nil, "", "SOURCE_UNVERIFIED", nil
	}
	if err := s.mutations.injector.Inject("verify-variant-projection-domain-current", failureBefore); err != nil {
		return nil, nil, "", "READ_FAILED", err
	}
	after, err := s.readProductVariantProjectionDomain(ctx, current, before)
	if err != nil {
		return classify(err)
	}
	if !reflect.DeepEqual(before, after) {
		return nil, nil, "", "DOMAIN_CHANGED", nil
	}
	// Domain reads cannot extend the earlier allocation/acceptance observation.
	receipt, err := s.readProductVariantUIDReceipt(ctx, &productVariantSourceRow{
		productVariantRow: productVariantRow{Namespace: uid.Source.Namespace, CreationTimestamp: uid.Source.CreationTimestamp,
			UID: mustParseUUID(uid.Source.UID)},
	}, false)
	if errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired) ||
		err == nil && receipt == nil {
		return nil, nil, "", "SOURCE_UNVERIFIED", nil
	}
	if err != nil {
		return nil, nil, "", "READ_FAILED", err
	}
	allocation, err := s.readProductVariantProjectionUIDAuthority(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil, "", "SOURCE_UNVERIFIED", nil
	}
	if err != nil {
		return nil, nil, "", "READ_FAILED", err
	}
	allocationDigest, err := productVariantProjectionOwnerDigest(allocation)
	if err != nil {
		return nil, nil, "", "READ_FAILED", err
	}
	if allocationDigest != digest {
		return nil, nil, "", "SOURCE_UNVERIFIED", nil
	}
	boundary := struct {
		UID      string
		Snapshot *productVariantProjectionDomainSnapshot
	}{digest, before}
	digest, err = productVariantProjectionOwnerDigest(boundary)
	if err != nil {
		return nil, nil, "", "READ_FAILED", err
	}
	proof := &productVariantProjectionDomain{
		NamespaceUID: before.Source.NamespaceUID.String(), NamespaceEpoch: before.Fence.Epoch,
		RepositoryEpoch: before.RepositoryEpoch,
	}
	if before.Source.RepositoryUID != nil {
		proof.RepositoryUID = before.Source.RepositoryUID.String()
	}
	return uid, proof, digest, "DOMAIN_MATCH", nil
}
