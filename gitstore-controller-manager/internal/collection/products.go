// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
)

// NamespaceIndex is the per-namespace relation index of a kind's disk store.
// Products and Collections use it to enumerate and fan out by namespace.
func NamespaceIndex(namespace string) string {
	return "namespace/" + namespace + "\x00"
}

// RelatedKind is the related work kind that routes a Product change to the
// Collections of its namespace.
const RelatedKind = "CollectionProducts"

const productPageSize = 100

// ProductRelatedVersion changes exactly when a Product change can alter a
// Collection's result: labels, termination, or identity.
func ProductRelatedVersion(p categorytaxonomy.Product) string {
	labels, _ := json.Marshal(p.Labels) // map keys marshal sorted
	return fmt.Sprintf("%s/%t/%s", p.UID, productTerminating(p), labels)
}

func productTerminating(p categorytaxonomy.Product) bool {
	return p.DeletionTimestamp != nil || slices.Contains(p.Finalizers, foregroundDeletionFinalizer)
}

// DiskProducts reads the controller's durable Product observation. It never
// reports a partial result: until the observation has synced, or while it is
// recovering, it returns checkpoint.ErrSnapshotInProgress.
type DiskProducts struct {
	Store      *checkpoint.DiskStore
	Synced     func() bool
	Recovering func() bool
}

var _ ProductSource = DiskProducts{}

func (d DiskProducts) VisitProducts(ctx context.Context, namespace string, visit func(string, map[string]string, bool) error) error {
	ready := func() bool { return d.Synced() && !d.Recovering() }
	if !ready() {
		return checkpoint.ErrSnapshotInProgress
	}
	var after string
	for {
		keys, next, err := d.Store.IndexPage(ctx, NamespaceIndex(namespace), after, productPageSize)
		if err != nil {
			return err
		}
		for _, key := range keys {
			item, found, _, err := d.Store.Read(ctx, key)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			var product categorytaxonomy.Product
			if err := json.Unmarshal(item.Value, &product); err != nil {
				return fmt.Errorf("collection: decode Product projection: %w", err)
			}
			if err := visit(product.UID, product.Labels, productTerminating(product)); err != nil {
				return err
			}
		}
		// The observation can start recovering mid-scan; discard the result then.
		if !ready() {
			return checkpoint.ErrSnapshotInProgress
		}
		if len(keys) < productPageSize || next == "" {
			return nil
		}
		after = next
	}
}
