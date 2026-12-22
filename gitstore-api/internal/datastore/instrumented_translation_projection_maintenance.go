// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"time"
)

func (d *InstrumentedDatastore) TranslationProjectionMaintenanceStore() TranslationProjectionMaintenanceStore {
	capable, ok := d.next.(TranslationProjectionMaintenanceCapable)
	if !ok {
		return nil
	}
	next := capable.TranslationProjectionMaintenanceStore()
	if next == nil {
		return nil
	}
	return &instrumentedTranslationProjectionMaintenanceStore{next: next, parent: d}
}

type instrumentedTranslationProjectionMaintenanceStore struct {
	next   TranslationProjectionMaintenanceStore
	parent *InstrumentedDatastore
}

func (s *instrumentedTranslationProjectionMaintenanceStore) MaintainTranslationProjections(ctx context.Context) (bool, error) {
	start := time.Now()
	done, err := s.next.MaintainTranslationProjections(ctx)
	s.parent.observe("MaintainTranslationProjections", start, err)
	return done, err
}
