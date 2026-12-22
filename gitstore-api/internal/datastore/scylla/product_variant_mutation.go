// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

var _ datastore.ProductVariantProjectionReadiness = (*scyllaDatastore)(nil)

func (s *scyllaDatastore) ProductVariantProjectionReady(ctx context.Context) (bool, error) {
	if _, err := s.readProductVariantNamespaceDomainGeneration(ctx); err != nil {
		if errors.Is(err, datastore.ErrProjectionNotReady) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

type productVariantFenceState struct {
	Fence, Intent *string
	NamespaceUID  gocql.UUID
}

func (s *scyllaDatastore) readProductVariantFenceState(ctx context.Context, variant *datastore.ProductVariant) (productVariantFenceState, error) {
	var state productVariantFenceState
	err := s.session.Session.Query(
		"SELECT write_fence, mutation_intent, namespace_uid FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		variant.Namespace, variant.CreationTimestamp, mustParseUUID(variant.UID),
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&state.Fence, &state.Intent, &state.NamespaceUID)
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
