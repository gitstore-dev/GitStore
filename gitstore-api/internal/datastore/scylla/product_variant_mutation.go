// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

var (
	_ datastore.ProductVariantMutationStore = (*scyllaDatastore)(nil)
	_ datastore.ProductVariantAuthoringGate = (*scyllaDatastore)(nil)
)

// ProductVariantAuthoringReady is false until claim-bearing intents (first SKU,
// combination, attachment) are supported, so authoring stays gated.
func (s *scyllaDatastore) ProductVariantAuthoringReady() bool { return false }

// The guarded mutation store keeps a per-row write fence and saved intent on the
// authoritative ProductVariant row. A conditional write on the row's resource
// version and fence gives one winner per variant. It carries no Product relation
// head: a variant that races onto a terminating or removed Product converges
// through controller reconciliation. Claim-bearing intents (SKU, combination,
// attachment) are not yet supported on this backend and fail closed.

type productVariantFenceState struct {
	Fence, Intent *string
}

func (s *scyllaDatastore) readProductVariantFenceState(ctx context.Context, variant *datastore.ProductVariant) (productVariantFenceState, error) {
	var state productVariantFenceState
	err := s.session.Session.Query(
		"SELECT write_fence, mutation_intent FROM "+authoritativeTable("ProductVariant")+" WHERE namespace=? AND creation_timestamp=? AND uid=?",
		variant.Namespace, variant.CreationTimestamp, mustParseUUID(variant.UID),
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&state.Fence, &state.Intent)
	if errors.Is(err, gocql.ErrNotFound) {
		return state, datastore.ErrNotFound
	}
	if err != nil {
		return state, fmt.Errorf("scylla: read ProductVariant fence: %w", err)
	}
	return state, nil
}

func (s *scyllaDatastore) readProductVariantForMutation(ctx context.Context, identity datastore.ProductVariantIdentity) (*datastore.ProductVariant, error) {
	if identity.UID == "" || identity.Namespace == "" || identity.Name == "" {
		return nil, datastore.ErrInvalidArgument
	}
	variant, err := s.GetProductVariant(ctx, identity.UID)
	if err != nil {
		return nil, err
	}
	if variant.Namespace != identity.Namespace || variant.Name != identity.Name {
		return nil, datastore.ErrConflict
	}
	state, err := s.readProductVariantFenceState(ctx, variant)
	if err != nil {
		return nil, err
	}
	if state.Fence != nil {
		variant.WriteFence = *state.Fence
	}
	if state.Intent != nil {
		variant.MutationIntent = jsonOrNil(*state.Intent)
	}
	return variant, nil
}

func (s *scyllaDatastore) GetProductVariantMutation(ctx context.Context, identity datastore.ProductVariantIdentity) (*datastore.ProductVariant, error) {
	return s.readProductVariantForMutation(ctx, identity)
}

func (s *scyllaDatastore) BeginProductVariantMutation(ctx context.Context, intent datastore.ProductVariantMutationIntent) (*datastore.ProductVariant, error) {
	if intent.Kind != datastore.ProductVariantMutationUpdate || intent.ParentUID != "" ||
		len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 0 {
		return nil, datastore.ErrProjectionNotReady
	}
	if intent.CandidateDigest == "" {
		return nil, datastore.ErrInvalidArgument
	}
	variant, err := s.readProductVariantForMutation(ctx, intent.Identity)
	if err != nil {
		return nil, err
	}
	if variant.DeletionTimestamp != nil {
		return nil, datastore.ErrConflict
	}
	next := *variant
	if err := datastore.ReserveProductVariantMutation(&next, intent, uuid.NewString()); err != nil {
		return nil, err
	}
	if err := s.compareProductVariantFence(ctx, variant, "", nil, &next, variant.ResourceVersion); err != nil {
		return nil, err
	}
	return &next, nil
}

func (s *scyllaDatastore) AbortProductVariantMutation(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion, fence string) error {
	variant, err := s.readProductVariantForMutation(ctx, identity)
	if err != nil {
		return err
	}
	previousIntent := string(variant.MutationIntent)
	next := *variant
	if err := datastore.CloseProductVariantMutation(&next, identity, expectedVersion, fence, uuid.NewString(), false); err != nil {
		return err
	}
	return s.compareProductVariantFence(ctx, variant, fence, &previousIntent, &next, expectedVersion)
}

func (s *scyllaDatastore) CommitProductVariantMutation(ctx context.Context, candidate *datastore.ProductVariant, expectedVersion, fence string) error {
	if candidate == nil {
		return datastore.ErrInvalidArgument
	}
	identity := datastore.ProductVariantIdentity{Namespace: candidate.Namespace, Name: candidate.Name, UID: candidate.UID}
	current, err := s.readProductVariantForMutation(ctx, identity)
	if err != nil {
		return err
	}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return err
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return err
	}
	if intent.Kind != datastore.ProductVariantMutationUpdate || intent.ParentUID != "" ||
		len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 0 || (current.SKU == "" && candidate.SKU != "") {
		return datastore.ErrProjectionNotReady
	}
	next, _, err := datastore.PrepareProductVariantMutationCommit(current, candidate, expectedVersion, fence)
	if err != nil {
		return err
	}
	if err := datastore.CloseProductVariantMutation(next, identity, candidate.ResourceVersion, fence, uuid.NewString(), true); err != nil {
		return err
	}
	return s.writeProductVariantFenced(ctx, next, current.ResourceVersion, fence, string(current.MutationIntent))
}

// compareProductVariantFence swaps only the private fence and intent columns.
// An empty fence means the row must be unfenced.
func (s *scyllaDatastore) compareProductVariantFence(ctx context.Context, variant *datastore.ProductVariant, fence string, intent *string, next *datastore.ProductVariant, expectedVersion string) error {
	var fenceValue, intentValue *string
	if next.WriteFence != "" {
		fenceValue = &next.WriteFence
	}
	if len(next.MutationIntent) != 0 {
		text := string(next.MutationIntent)
		intentValue = &text
	}
	statement := "UPDATE " + authoritativeTable("ProductVariant") + " SET write_fence=?, mutation_intent=? " +
		"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null AND "
	args := []any{fenceValue, intentValue, variant.Namespace, variant.CreationTimestamp, mustParseUUID(variant.UID), expectedVersion}
	if intent == nil {
		statement += "mutation_intent=null"
	} else {
		statement += "write_fence=? AND mutation_intent=?"
		args = append(args, fence, *intent)
	}
	applied, err := s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
		SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: ProductVariant fence: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

// writeProductVariantFenced publishes a committed candidate and closes the
// intent in one conditional write on the saved fence and intent.
func (s *scyllaDatastore) writeProductVariantFenced(ctx context.Context, next *datastore.ProductVariant, expectedVersion, fence, intent string) error {
	return s.legacyProductVariantWrite(ctx, func(ctx context.Context) error {
		return s.catalogMutation(ctx, "ProductVariant", next.Namespace, next.RepositoryID, next.UID, false, func() error {
			row := toProductVariantRow(next)
			row.CreationTimestamp = next.CreationTimestamp
			var fenceValue *string
			if next.WriteFence != "" {
				fenceValue = &next.WriteFence
			}
			err := s.mutations.executeUpdate(ctx, row.ResourceVersion, mutationAction{
				Step: catalogueStep("update", "ProductVariant", next.UID, "product_variants_by_namespace", next.UID, "update-authoritative"),
				Apply: func(ctx context.Context) error {
					return s.updateProductVariantAuthoritativeFenced(ctx, row, expectedVersion, fenceValue, fence, intent)
				},
			})
			if err != nil {
				return fmt.Errorf("scylla: commit product_variant mutation: %w", err)
			}
			return nil
		})
	})
}
