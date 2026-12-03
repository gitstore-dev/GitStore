// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

type Dependencies struct {
	store *checkpoint.DiskStore
}

func NewDependencies(store *checkpoint.DiskStore) *Dependencies {
	return &Dependencies{store: store}
}

// PrepareProjection retains derived indexes only for an identical observation.
// Changed or replaced sources receive ordinary work to register fresh indexes.
func (d *Dependencies) PrepareProjection(ctx context.Context, item *checkpoint.DiskItem) error {
	if d.store == nil || item == nil {
		return errors.New("productvariant: missing dependency projection")
	}
	generation, _, err := d.store.Active(ctx)
	if err != nil || generation == 0 {
		return err
	}
	previous, found, _, err := d.store.Read(ctx, item.Key)
	if err != nil {
		return err
	}
	if found && previous.Version == item.Version && bytes.Equal(previous.Value, item.Value) {
		item.Indexes = append([]string(nil), previous.Indexes...)
	}
	return nil
}

// Initialize durably backfills retained checkpoints once. Fan-out is recorded
// before its marker; an interrupted initialization may repeat, never skip it.
func (d *Dependencies) Initialize(ctx context.Context) error {
	if d.store == nil {
		return errors.New("productvariant: missing dependency checkpoint")
	}
	const key = "productvariant/parent-indexes"
	expected := []byte(`{"version":1}`)
	marker, err := d.store.ReadHint(ctx, key)
	if err != nil {
		return err
	}
	if len(marker) != 0 {
		if !bytes.Equal(marker, expected) {
			return errors.New("productvariant: incompatible parent-index checkpoint")
		}
		return nil
	}
	if err := d.store.RequestCoalescedFanout(ctx, "*"); err != nil {
		return err
	}
	return d.store.WriteHint(ctx, key, expected)
}

func parentIndex(namespace, kind, identity string) string {
	data, _ := json.Marshal([]string{namespace, identity})
	digest := sha256.Sum256(data)
	return "productvariant/parent-" + kind + "/" + hex.EncodeToString(digest[:])
}

// Record precedes parent observation. A concurrent projection change forces
// retry instead of attaching derived membership to another incarnation.
func (d *Dependencies) Record(ctx context.Context, source Variant) error {
	if d.store == nil || source.ID == "" || source.Namespace == "" || source.Name == "" ||
		source.ResourceVersion == "" || source.ProductRefName == "" {
		return errors.New("productvariant: incomplete dependency source")
	}
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: source.Namespace, Name: source.Name}
	generation, _, err := d.store.Active(ctx)
	if err != nil {
		return err
	}
	item, found, _, err := d.store.Read(ctx, key)
	if err != nil {
		return err
	}
	if !found || item.Version != source.ResourceVersion {
		return types.ErrConflict
	}
	var projection struct{ ID string }
	if json.Unmarshal(item.Value, &projection) != nil || projection.ID == "" || projection.ID != source.ID {
		return types.ErrConflict
	}
	indexes := []string{parentIndex(source.Namespace, "name", source.ProductRefName)}
	if source.BoundProductID != "" {
		indexes = append(indexes, parentIndex(source.Namespace, "uid", source.BoundProductID))
	}
	applied, err := d.store.CompareIndexes(ctx, generation, item, indexes)
	if err != nil {
		return err
	}
	if !applied {
		return types.ErrConflict
	}
	return nil
}

// Change persists bounded fan-out before the Product watch cursor can advance.
func (d *Dependencies) Change(ctx context.Context, previous, current *Parent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.store == nil {
		return errors.New("productvariant: missing dependency checkpoint")
	}
	for _, parent := range []*Parent{previous, current} {
		if parent != nil && (parent.Namespace == "" || parent.Name == "") {
			return errors.New("productvariant: incomplete Product invalidation")
		}
	}
	requested := make(map[string]bool, 4)
	for _, parent := range []*Parent{previous, current} {
		if parent == nil {
			continue
		}
		indexes := []string{parentIndex(parent.Namespace, "name", parent.Name)}
		if parent.ID != "" {
			indexes = append(indexes, parentIndex(parent.Namespace, "uid", parent.ID))
		}
		for _, index := range indexes {
			if requested[index] {
				continue
			}
			if err := d.store.RequestCoalescedFanout(ctx, index); err != nil {
				return err
			}
			requested[index] = true
		}
	}
	return nil
}
