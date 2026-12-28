// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"go.uber.org/zap"
)

const pricingWorkPrefix = "~pricing/"

var pricingWorkers = make(chan struct{}, 16)

func PricingSweepWorkKey() types.WorkItemKey {
	return types.WorkItemKey{Kind: "ProductVariant", Name: "~pricing/sweep"}
}

type PricingMetadataReader interface {
	PricingMetadataByID(context.Context, string, string) (*PricingMetadata, error)
	PricingMetadataByName(context.Context, string, string) (*PricingMetadata, error)
}

type PricingReconciler struct {
	store      *checkpoint.DiskStore
	reader     PricingMetadataReader
	status     status.StatusClient
	completion status.ProductVariantCompletionClient
	lifecycle  *Reconciler
	sweep      *PricingSweep
	log        *zap.Logger
}

func NewPricingReconciler(store *checkpoint.DiskStore, reader PricingMetadataReader, writer status.StatusClient, sweep *PricingSweep) (*PricingReconciler, error) {
	if store == nil || reader == nil || writer == nil {
		return nil, errors.New("productvariant: pricing reconciler requires checkpoint, metadata reader and status client")
	}
	if sweep != nil && sweep.store != store {
		return nil, errors.New("productvariant: pricing sweep must share the reconciler checkpoint")
	}
	return &PricingReconciler{store: store, reader: reader, status: writer, sweep: sweep, log: zap.NewNop()}, nil
}

func (r *PricingReconciler) WithLogger(log *zap.Logger) *PricingReconciler {
	if log != nil {
		r.log = log
	}
	return r
}

func (r *PricingReconciler) WithCompletion(client status.ProductVariantCompletionClient) *PricingReconciler {
	r.completion = client
	return r
}

func (r *PricingReconciler) WithLifecycle(reconciler *Reconciler) *PricingReconciler {
	r.lifecycle = reconciler
	return r
}

func pricingWorkKey(metadata PricingMetadata) (types.WorkItemKey, error) {
	if metadata.ID == "" || len(metadata.ID) > 512 || metadata.Namespace == "" ||
		metadata.Name == "" || metadata.ResourceVersion == "" {
		return types.WorkItemKey{}, errors.New("productvariant: incomplete pricing work identity")
	}
	return types.WorkItemKey{Kind: "ProductVariant", Namespace: metadata.Namespace,
		Name: pricingWorkPrefix + base64.RawURLEncoding.EncodeToString([]byte(metadata.ID))}, nil
}

func (r *PricingReconciler) Reconcile(ctx context.Context, key types.WorkItemKey) types.ReconcileResult {
	if err := ctx.Err(); err != nil {
		return r.deferWork(err)
	}
	if key.Kind != "ProductVariant" || key.Name == "" {
		return types.ResultTerminal(errors.New("productvariant: invalid pricing work key"))
	}
	select {
	case pricingWorkers <- struct{}{}:
		defer func() { <-pricingWorkers }()
	default:
		return types.ResultAfter(time.Second)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if key == PricingSweepWorkKey() {
		if r.sweep == nil {
			return r.deferWork(errors.New("productvariant: pricing sweep is unavailable"))
		}
		delay, err := r.sweep.Advance(ctx)
		if err != nil {
			return r.deferWork(err)
		}
		return types.ResultAfter(max(delay, time.Millisecond))
	}
	if key.Namespace == "" {
		return types.ResultTerminal(errors.New("productvariant: missing pricing work namespace"))
	}
	if !strings.HasPrefix(key.Name, pricingWorkPrefix) {
		current, err := r.reader.PricingMetadataByName(ctx, key.Namespace, key.Name)
		if err != nil {
			return r.deferWork(err)
		}
		if current == nil {
			return types.ResultOK()
		}
		if current.Namespace != key.Namespace || current.Name != key.Name {
			return r.deferWork(errors.New("productvariant: pricing name lookup identity mismatch"))
		}
		job, err := pricingWorkKey(*current)
		if err != nil {
			return r.deferWork(err)
		}
		if err := r.store.Enqueue(ctx, job); err != nil {
			return r.deferWork(err)
		}
		return types.ResultOK()
	}
	encoded := strings.TrimPrefix(key.Name, pricingWorkPrefix)
	id, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(id) == 0 || len(id) > 512 || base64.RawURLEncoding.EncodeToString(id) != encoded {
		return types.ResultTerminal(errors.New("productvariant: invalid opaque pricing work id"))
	}
	current, err := r.reader.PricingMetadataByID(ctx, key.Namespace, string(id))
	if err != nil {
		return r.deferWork(err)
	}
	if current == nil {
		return types.ResultOK()
	}
	if current.ID != string(id) || current.Namespace != key.Namespace || current.Name == "" || current.ResourceVersion == "" {
		return r.deferWork(errors.New("productvariant: pricing UID lookup identity mismatch"))
	}
	actual := types.WorkItemKey{Kind: "ProductVariant", Namespace: current.Namespace, Name: current.Name}
	if current.Terminating {
		if r.completion == nil {
			return r.deferWork(errors.New("productvariant: guarded completion client is unavailable"))
		}
		if err := r.completion.Complete(ctx, actual, current.ID, current.ResourceVersion); err != nil {
			return r.deferWork(err)
		}
		return types.ResultOK()
	}
	if err := r.status.Apply(ctx, actual, &status.StatusPatch{UID: current.ID, ResourceVersion: current.ResourceVersion}); err != nil {
		return r.deferWork(err)
	}
	if r.lifecycle != nil {
		return r.lifecycle.ReconcileExact(ctx, actual, current.ID)
	}
	return types.ResultOK()
}

func (r *PricingReconciler) deferWork(err error) types.ReconcileResult {
	r.log.Warn("pricing work deferred", zap.Error(err))
	// Operational failures retain a disk deadline instead of exhausting a
	// quarantine budget that only a later author edit could revive.
	return types.ResultAfter(5 * time.Second)
}

var _ types.Reconciler = (*PricingReconciler)(nil)
