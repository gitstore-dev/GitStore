// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package app

import (
	"context"

	"go.uber.org/zap"
)

// RunProductMutationRecoveryCycleForTest exercises the application coordinator
// with the native Scylla datastore in tagged integration tests.
func RunProductMutationRecoveryCycleForTest(ctx context.Context, recoverer productMutationIntentRecoverer, log *zap.Logger) error {
	readiness := &productMutationRecoveryReadiness{check: func(context.Context) error { return nil }}
	if registry, ok := recoverer.(productRegistryRecoveryAdvancer); ok {
		readiness.registryState.Store(productRegistryPending)
		runProductRegistryRecoveryTurn(ctx, registry, readiness, log)
	}
	runProductMutationRecoveryCycle(ctx, recoverer, readiness, log)
	return readiness.Ready(ctx)
}

// RunProductRegistryRecoveryForTest runs the production registry scheduler.
func RunProductRegistryRecoveryForTest(ctx context.Context, registry productRegistryRecoveryAdvancer, log *zap.Logger) {
	runProductRegistryRecovery(ctx, registry, nil, log)
}

// RunProductMutationRecoveryForTest runs the production worker and readiness
// checks without seeding or bypassing Product admission.
func RunProductMutationRecoveryForTest(ctx context.Context, recoverer productMutationIntentRecoverer, log *zap.Logger) {
	dirty, ok := recoverer.(productMutationDirtyAdvancer)
	if !ok {
		return
	}
	readiness := &productMutationRecoveryReadiness{check: dirty.CheckProductMutationDirtyRecovery}
	runProductMutationRecovery(ctx, recoverer, readiness, log)
}
