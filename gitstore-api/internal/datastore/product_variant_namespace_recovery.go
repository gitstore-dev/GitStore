// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

func RecoverProductVariantNamespaceFencePage(ctx context.Context, shard, limit int, cursor string,
	discovery ProductVariantNamespaceDiscoveryStore, operations ProductVariantNamespaceStore,
) (*ProductVariantNamespaceFenceRecoveryPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if shard < 0 || shard >= 64 || limit < 1 || limit > 250 || len(cursor) > 16384 ||
		discovery == nil || operations == nil {
		return nil, ErrInvalidArgument
	}
	page, err := discovery.ListProductVariantNamespaceFences(ctx, shard, limit, cursor)
	if err != nil {
		return nil, err
	}
	if page == nil || len(page.Items) > limit || len(page.NextCursor) > 16384 ||
		(page.NextCursor != "" && page.NextCursor == cursor) {
		return nil, ErrRepairRequired
	}
	result := &ProductVariantNamespaceFenceRecoveryPage{
		Items: make([]ProductVariantNamespaceFenceRecovery, 0, len(page.Items)),
	}
	for _, fence := range page.Items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		item := ProductVariantNamespaceFenceRecovery{Fence: fence}
		uid, parseErr := uuid.Parse(fence.NamespaceUID)
		if fence.Invalid || parseErr != nil || uid == uuid.Nil || uid.String() != fence.NamespaceUID ||
			fence.Epoch < 0 || fence.Pending < 0 || fence.Pending > 1 {
			item.Err = ErrRepairRequired
		} else {
			owner, err := discovery.GetProductVariantNamespaceOperation(ctx, fence.NamespaceUID)
			switch {
			case err != nil:
				item.Err = err
			case owner == nil:
			case owner.Source.NamespaceUID != fence.NamespaceUID:
				item.Err = ErrRepairRequired
			case owner.Epoch != fence.Epoch:
				item.Err = ErrConflict
			case owner.Phase == ProductVariantNamespaceClosed:
			case owner.Phase == ProductVariantNamespacePreparing || owner.Phase == ProductVariantNamespaceRecovering ||
				owner.Phase == ProductVariantNamespaceCoordinating:
				item.Err = operations.RecoverProductVariantNamespaceOperation(ctx, fence.NamespaceUID, owner.Epoch, owner.OperationID)
				item.Recovered = item.Err == nil
			default:
				item.Err = ErrRepairRequired
			}
		}
		if errors.Is(item.Err, ErrNotFound) {
			item.Err = ErrRepairRequired
		}
		if item.Err != nil && !errors.Is(item.Err, ErrConflict) && !errors.Is(item.Err, ErrRepairRequired) &&
			!errors.Is(item.Err, ErrProjectionNotReady) {
			return nil, item.Err
		}
		result.Items = append(result.Items, item)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Held authority is retried on recurring traversal, not treated as absence.
	result.NextCursor = page.NextCursor
	return result, nil
}
