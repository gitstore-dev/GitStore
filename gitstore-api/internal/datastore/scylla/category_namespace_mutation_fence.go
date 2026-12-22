// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

// CategoryNamespaceMutationFence serializes cooperating operations on the exact
// namespace key used by Category authority. Idle is not a coverage certificate.
// This isolated primitive does not fence existing Category writes or reads.
type CategoryNamespaceMutationFence struct {
	Epoch int64
	Busy  bool
	Owner string
}

// CategoryNamespaceMutationFenceStore provides durable, non-expiring ownership.
// Owners must identify one logical operation with a fresh UUID and persist the
// expected epoch before acquiring. Concurrent retries of the same operation
// must themselves be serialized. An interrupted owner remains busy indefinitely.
// Completion is permitted only after the caller has proved that all its effects,
// including any uncertain or delayed cross-partition writes, are settled. This
// primitive supplies neither that proof nor automatic recovery or revocation.
type CategoryNamespaceMutationFenceStore interface {
	ReadCategoryNamespaceMutationFence(context.Context, string) (CategoryNamespaceMutationFence, error)
	InitializeCategoryNamespaceMutationFence(context.Context, string) error
	AcquireCategoryNamespaceMutationFence(context.Context, string, int64, string) (CategoryNamespaceMutationFence, error)
	CompleteCategoryNamespaceMutationFence(context.Context, string, int64, string) error
}

func validCategoryFenceNamespace(namespace string) bool {
	return namespace != "" && strings.TrimSpace(namespace) == namespace && len(namespace) <= 1024
}

func validCategoryFenceOwner(owner string) bool {
	id, err := uuid.Parse(owner)
	return err == nil && id != uuid.Nil && id.String() == owner
}

// ReadCategoryNamespaceMutationFence uses a serial read to resolve in-flight
// LWTs. Missing or malformed state is never treated as an idle fence.
func (s *scyllaDatastore) ReadCategoryNamespaceMutationFence(ctx context.Context, namespace string) (CategoryNamespaceMutationFence, error) {
	var result CategoryNamespaceMutationFence
	if !validCategoryFenceNamespace(namespace) {
		return result, datastore.ErrInvalidArgument
	}
	var epoch *int64
	var phase, owner *string
	err := s.session.Session.Query(
		"SELECT epoch,phase,owner FROM category_mutation_fences_by_namespace WHERE namespace=?", namespace,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&epoch, &phase, &owner)
	if errors.Is(err, gocql.ErrNotFound) {
		return result, datastore.ErrNotFound
	}
	if err != nil {
		return result, err
	}
	if epoch == nil || phase == nil || owner == nil || *epoch < 0 ||
		(*phase != "idle" && *phase != "busy") ||
		(*epoch == 0 && (*phase != "idle" || *owner != "")) ||
		(*epoch > 0 && !validCategoryFenceOwner(*owner)) {
		return result, datastore.ErrRepairRequired
	}
	return CategoryNamespaceMutationFence{Epoch: *epoch, Busy: *phase == "busy", Owner: *owner}, nil
}

// InitializeCategoryNamespaceMutationFence creates only an absent fence and
// never resets an existing or interrupted operation.
func (s *scyllaDatastore) InitializeCategoryNamespaceMutationFence(ctx context.Context, namespace string) error {
	if !validCategoryFenceNamespace(namespace) {
		return datastore.ErrInvalidArgument
	}
	_, err := s.session.Session.Query(
		"INSERT INTO category_mutation_fences_by_namespace (namespace,epoch,phase,owner) VALUES (?,0,'idle','') IF NOT EXISTS", namespace,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	_, err = s.ReadCategoryNamespaceMutationFence(ctx, namespace)
	return err
}

// AcquireCategoryNamespaceMutationFence is idempotent while the same operation
// remains busy. A retry after completion conflicts instead of re-granting it.
// An error from the CAS is ambiguous: retry with the same epoch and owner.
func (s *scyllaDatastore) AcquireCategoryNamespaceMutationFence(ctx context.Context, namespace string, expected int64, owner string) (CategoryNamespaceMutationFence, error) {
	var zero CategoryNamespaceMutationFence
	if !validCategoryFenceNamespace(namespace) || expected < 0 || expected == math.MaxInt64 || !validCategoryFenceOwner(owner) {
		return zero, datastore.ErrInvalidArgument
	}
	current, err := s.ReadCategoryNamespaceMutationFence(ctx, namespace)
	if err != nil {
		return zero, err
	}
	next := CategoryNamespaceMutationFence{Epoch: expected + 1, Busy: true, Owner: owner}
	if current == next {
		return next, nil
	}
	if current.Busy || current.Epoch != expected {
		return zero, datastore.ErrConflict
	}
	applied, err := s.session.Session.Query(
		"UPDATE category_mutation_fences_by_namespace SET epoch=?,phase='busy',owner=? WHERE namespace=? IF epoch=? AND phase='idle' AND owner=?",
		next.Epoch, owner, namespace, expected, current.Owner,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return zero, err
	}
	if applied {
		return next, nil
	}
	current, err = s.ReadCategoryNamespaceMutationFence(ctx, namespace)
	if err != nil {
		return zero, err
	}
	if current == next {
		return next, nil
	}
	return zero, datastore.ErrConflict
}

// CompleteCategoryNamespaceMutationFence only releases the exact owner and
// epoch. A lost acknowledgement can be retried; older owners cannot release a
// subsequent operation, even if a UUID is accidentally reused.
func (s *scyllaDatastore) CompleteCategoryNamespaceMutationFence(ctx context.Context, namespace string, epoch int64, owner string) error {
	if !validCategoryFenceNamespace(namespace) || epoch <= 0 || !validCategoryFenceOwner(owner) {
		return datastore.ErrInvalidArgument
	}
	current, err := s.ReadCategoryNamespaceMutationFence(ctx, namespace)
	if err != nil {
		return err
	}
	if current.Epoch != epoch || current.Owner != owner {
		return datastore.ErrConflict
	}
	if !current.Busy {
		return nil
	}
	applied, err := s.session.Session.Query(
		"UPDATE category_mutation_fences_by_namespace SET phase='idle' WHERE namespace=? IF epoch=? AND phase='busy' AND owner=?",
		namespace, epoch, owner,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil || applied {
		return err
	}
	current, err = s.ReadCategoryNamespaceMutationFence(ctx, namespace)
	if err != nil {
		return err
	}
	if current.Epoch == epoch && current.Owner == owner && !current.Busy {
		return nil
	}
	return datastore.ErrConflict
}
