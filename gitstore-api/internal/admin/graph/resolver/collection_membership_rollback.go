// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// continueMembershipRollback runs one bounded rollback step for the
// Collection's allocated attempt when an abandoned attempt may have left rows
// between the published evaluation and it, and records the cursor in the
// Collection's status. It returns the rows the step changed.
//
// The server knows the rollback is complete when the recorded cursor says
// Done for the allocated attempt: updateCollectionStatus refuses to publish
// that evaluation before. Recording is a best-effort guarded status write; if
// it loses the resourceVersion race to the controller the step is simply
// repeated by the next batch (every step is idempotent), so nothing needs
// repair and no extra state exists beyond the cursor.
func (r *mutationResolver) continueMembershipRollback(ctx context.Context, store datastore.CollectionMembershipStore, collection *datastore.Collection, published int64) (int, error) {
	attempt := datastore.CollectionMembershipAttempt(collection)
	if !datastore.CollectionMembershipRollbackNeeded(published, attempt) {
		return 0, nil
	}
	progress := datastore.CollectionMembershipRollback(collection)
	if progress.Done {
		return 0, nil
	}
	step, err := store.RollbackCollectionMembership(ctx, collection.UID, published, attempt, progress.After)
	if err != nil {
		return 0, err
	}
	next := datastore.CollectionMembershipRollbackProgress{Attempt: attempt, After: step.Next, Done: step.Done}
	if next == progress {
		return step.RowsChanged, nil
	}
	_, err = r.store.UpdateCollectionStatus(ctx, collection.Namespace, collection.Name, datastore.CollectionStatusPatch{
		ResourceVersion: collection.ResourceVersion, MembershipRollback: &next,
	})
	if err != nil && !errors.Is(err, datastore.ErrConflict) {
		return step.RowsChanged, err
	}
	return step.RowsChanged, nil
}
