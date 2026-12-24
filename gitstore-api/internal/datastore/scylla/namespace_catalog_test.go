// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

func WithNamespaceCatalogFenceForTest(ctx context.Context, store datastore.Datastore, namespace string, operation func(context.Context) error) error {
	return store.(*scyllaDatastore).withNamespaceCatalogFence(ctx, namespace, false, func() error { return operation(ctx) })
}

func ReleaseNamespaceCatalogForTest(ctx context.Context, store datastore.Datastore, uid string, epoch int64) error {
	return store.(*scyllaDatastore).releaseNamespaceCatalog(ctx, uid, epoch)
}

func CancelNamespaceCatalogReservationForTest(ctx context.Context, store datastore.Datastore, uid string, epoch int64, owner string) error {
	return store.(*scyllaDatastore).cancelNamespaceCatalogReservation(ctx, mustParseUUID(uid), namespaceCatalogFence{Epoch: epoch}, owner)
}

func NamespaceCatalogOwnerForTest() string {
	return namespaceCatalogOrdinaryOwnerPrefix + uuid.NewString()
}

func TestSettleNamespaceCatalogRelease(t *testing.T) {
	timeout := errors.New("release timed out")
	t.Run("success does not read", func(t *testing.T) {
		err := settleNamespaceCatalogRelease(t.Context(), 5, nil, func() (bool, error) {
			return true, nil
		}, func() (namespaceCatalogFence, error) {
			t.Fatal("successful release must not perform an extra read")
			return namespaceCatalogFence{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("ambiguous release applied", func(t *testing.T) {
		err := settleNamespaceCatalogRelease(t.Context(), 5, nil, func() (bool, error) {
			return false, timeout
		}, func() (namespaceCatalogFence, error) {
			return namespaceCatalogFence{Epoch: 5}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("ambiguous release retries its own reservation", func(t *testing.T) {
		attempts := 0
		err := settleNamespaceCatalogRelease(t.Context(), 5, nil, func() (bool, error) {
			attempts++
			if attempts == 1 {
				return false, timeout
			}
			return true, nil
		}, func() (namespaceCatalogFence, error) {
			return namespaceCatalogFence{Epoch: 5, Pending: 1}, nil
		})
		if err != nil || attempts != 2 {
			t.Fatalf("release error=%v attempts=%d", err, attempts)
		}
	})
	t.Run("newer holder is never released", func(t *testing.T) {
		attempts := 0
		err := settleNamespaceCatalogRelease(t.Context(), 5, nil, func() (bool, error) {
			attempts++
			return false, timeout
		}, func() (namespaceCatalogFence, error) {
			return namespaceCatalogFence{Epoch: 6, Pending: 1}, nil
		})
		if err != nil || attempts != 1 {
			t.Fatalf("release error=%v attempts=%d", err, attempts)
		}
	})
	t.Run("conflicting owner is not released", func(t *testing.T) {
		owner := "other"
		err := settleNamespaceCatalogRelease(t.Context(), 5, nil, func() (bool, error) {
			return false, timeout
		}, func() (namespaceCatalogFence, error) {
			return namespaceCatalogFence{Epoch: 5, Pending: 1, OwnerOperation: &owner}, nil
		})
		if !errors.Is(err, datastore.ErrConflict) || !errors.Is(err, timeout) {
			t.Fatalf("expected conflict and original error, got %v", err)
		}
	})
	t.Run("retry respects deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		err := settleNamespaceCatalogRelease(ctx, 5, nil, func() (bool, error) {
			return false, timeout
		}, func() (namespaceCatalogFence, error) {
			return namespaceCatalogFence{Epoch: 5, Pending: 1}, nil
		})
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, timeout) {
			t.Fatalf("expected deadline and original error, got %v", err)
		}
	})
}
