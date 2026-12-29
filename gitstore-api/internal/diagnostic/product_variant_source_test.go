// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package diagnostic

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestProductVariantSourceReadBudgetLoggerFiltersAndDropsBoundFields(t *testing.T) {
	var output bytes.Buffer
	logger := NewProductVariantSourceReadBudgetTestLogger(zapcore.AddSync(&output)).With(zap.String("private", "must-not-leak"))
	LogProductVariantSourceReadBudget(logger,
		zap.Bool("parent_has_deadline", false),
		zap.Duration("parent_remaining_at_start", 0),
		zap.Duration("read_budget", 2*time.Second),
		zap.Duration("query_elapsed", 2*time.Second),
	)
	logger.Info("unrelated message", zap.String("private", "must-not-leak"))
	logger.Warn("warning should stay hidden")
	logger.Info(productVariantSourceReadBudgetMessage, zap.String("unexpected", "must-not-leak"))

	logged := output.String()
	if strings.Count(logged, productVariantSourceReadBudgetMessage) != 1 {
		t.Fatalf("expected one diagnostic, got %q", logged)
	}
	if strings.Contains(logged, "private") || strings.Contains(logged, "unexpected") || strings.Contains(logged, "unrelated") || strings.Contains(logged, "warning") {
		t.Fatalf("filtered log leaked unexpected content: %q", logged)
	}
}
