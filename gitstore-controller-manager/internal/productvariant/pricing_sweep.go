// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package productvariant owns controller-side Variant work, not pricing validation.
package productvariant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/budget"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

const pricingSweepHint = "product-variant-pricing-sweep-v1"

var ErrPricingSweepBusy = errors.New("productvariant: pricing sweep turn budget exhausted")

type PricingMetadata struct {
	ID, Namespace, Name, ResourceVersion string
	Terminating                          bool
}

type PricingNamespacePage struct {
	Namespace   string
	EndCursor   string
	HasNextPage bool
}

type PricingMetadataPage struct {
	Items       []PricingMetadata
	EndCursor   string
	HasNextPage bool
}

// PricingSweepSource reads one authorized namespace or at most limit metadata
// rows per call. Lookup or authorization errors are not successful empty pages.
type PricingSweepSource interface {
	NextNamespace(context.Context, string) (PricingNamespacePage, error)
	ListVariants(context.Context, string, string, int) (PricingMetadataPage, error)
}

type pricingSweepCursor struct {
	Version        int       `json:"version"`
	Sequence       uint64    `json:"sequence"`
	NamespaceAfter string    `json:"namespaceAfter,omitempty"`
	Namespace      string    `json:"namespace,omitempty"`
	NamespaceLast  bool      `json:"namespaceLast,omitempty"`
	VariantAfter   string    `json:"variantAfter,omitempty"`
	NextPassAt     time.Time `json:"nextPassAt,omitempty"`
}

type PricingSweep struct {
	store          *checkpoint.DiskStore
	source         PricingSweepSource
	now            func() time.Time
	maximumPending uint64
}

func NewPricingSweep(store *checkpoint.DiskStore, source PricingSweepSource) (*PricingSweep, error) {
	if store == nil || source == nil {
		return nil, errors.New("productvariant: pricing sweep requires checkpoint and metadata source")
	}
	return &PricingSweep{store: store, source: source, now: time.Now, maximumPending: 4096}, nil
}

// Advance commits at most one metadata page and its UID-bound work using the
// existing checkpoint queue. The returned delay is durable, not a local timer.
func (s *PricingSweep) Advance(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	select {
	case budget.Turns <- struct{}{}:
		defer func() { <-budget.Turns }()
	default:
		return 0, ErrPricingSweepBusy
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	expected, err := s.store.ReadHint(ctx, pricingSweepHint)
	if err != nil {
		return 0, err
	}
	cursor := pricingSweepCursor{Version: 1}
	if len(expected) != 0 {
		cursor = pricingSweepCursor{}
		decoder := json.NewDecoder(bytes.NewReader(expected))
		decoder.DisallowUnknownFields()
		if !json.Valid(expected) || decoder.Decode(&cursor) != nil {
			return 0, errors.New("productvariant: invalid persisted pricing sweep")
		}
	}
	if cursor.Version != 1 || len(cursor.NamespaceAfter) > 4096 ||
		len(cursor.VariantAfter) > 4096 || len(cursor.Namespace) > 512 ||
		cursor.Namespace == "" && (cursor.NamespaceLast || cursor.VariantAfter != "") ||
		!cursor.NextPassAt.IsZero() && (cursor.Namespace != "" || cursor.NamespaceAfter != "") {
		return 0, errors.New("productvariant: inconsistent persisted pricing sweep")
	}
	if delay := cursor.NextPassAt.Sub(s.now()); delay > 0 {
		return delay, nil
	}
	cursor.NextPassAt = time.Time{}
	var work []types.WorkItemKey
	if cursor.Namespace == "" {
		page, err := s.source.NextNamespace(ctx, cursor.NamespaceAfter)
		if err != nil {
			return 0, fmt.Errorf("productvariant: pricing namespace page: %w", err)
		}
		if len(page.Namespace) > 512 || len(page.EndCursor) > 4096 ||
			page.HasNextPage && (page.EndCursor == "" || page.EndCursor == cursor.NamespaceAfter) {
			return 0, errors.New("productvariant: incomplete or nonadvancing pricing namespace page")
		}
		if page.Namespace == "" && page.HasNextPage {
			cursor.NamespaceAfter = page.EndCursor
		} else if page.Namespace == "" {
			s.completePass(&cursor)
		} else {
			cursor.Namespace = page.Namespace
			cursor.NamespaceAfter = page.EndCursor
			cursor.NamespaceLast = !page.HasNextPage
		}
	} else {
		page, err := s.source.ListVariants(ctx, cursor.Namespace, cursor.VariantAfter, 250)
		if err != nil {
			return 0, fmt.Errorf("productvariant: pricing metadata page: %w", err)
		}
		if len(page.Items) > 250 || len(page.EndCursor) > 4096 ||
			page.HasNextPage && (page.EndCursor == "" || page.EndCursor == cursor.VariantAfter) {
			return 0, errors.New("productvariant: oversized or nonadvancing pricing metadata page")
		}
		work = make([]types.WorkItemKey, 0, len(page.Items))
		for _, metadata := range page.Items {
			if metadata.Namespace != cursor.Namespace {
				return 0, errors.New("productvariant: cross-namespace pricing metadata")
			}
			key, err := pricingWorkKey(metadata)
			if err != nil {
				return 0, err
			}
			work = append(work, key)
		}
		if page.HasNextPage {
			cursor.VariantAfter = page.EndCursor
		} else if cursor.NamespaceLast {
			s.completePass(&cursor)
		} else {
			cursor.Namespace = ""
			cursor.VariantAfter = ""
			cursor.NamespaceLast = false
		}
	}
	cursor.Sequence++
	if cursor.Sequence == 0 {
		return 0, errors.New("productvariant: pricing sweep sequence overflow")
	}
	next, err := json.Marshal(cursor)
	if err != nil {
		return 0, err
	}
	committed, err := s.store.CommitWorkPage(ctx, pricingSweepHint, expected, next, work, s.maximumPending)
	if err != nil || !committed {
		return 0, err
	}
	return max(0, cursor.NextPassAt.Sub(s.now())), nil
}

func (s *PricingSweep) completePass(cursor *pricingSweepCursor) {
	*cursor = pricingSweepCursor{Version: 1, Sequence: cursor.Sequence, NextPassAt: s.now().UTC().Add(time.Minute)}
}
