// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/diagnostic"
	"github.com/gocql/gocql"
	"go.uber.org/zap/zapcore"
)

func TestClassifyProductVariantSourceReadDeadline(t *testing.T) {
	base := time.Now()
	child := base.Add(2 * time.Second)
	parentShorter := base.Add(time.Second)
	tests := []struct {
		name           string
		parentHas      bool
		parentDeadline time.Time
		parentErr      error
		childHas       bool
		childDeadline  time.Time
		childErr       error
		want           productVariantSourceReadDeadlineClass
	}{
		{"no parent deadline", false, time.Time{}, nil, true, child, context.DeadlineExceeded, productVariantSourceReadDeadlineReadBudget},
		{"parent deadline is earlier", true, parentShorter, context.DeadlineExceeded, true, child, context.DeadlineExceeded, productVariantSourceReadDeadlineAmbiguous},
		{"parent cancelled", true, base.Add(3 * time.Second), context.Canceled, true, child, context.DeadlineExceeded, productVariantSourceReadDeadlineAmbiguous},
		{"equal deadlines not expired at parent", true, child, nil, true, child, context.DeadlineExceeded, productVariantSourceReadDeadlineAmbiguous},
		{"equal deadlines establish caller deadline", true, child, context.DeadlineExceeded, true, child, context.DeadlineExceeded, productVariantSourceReadDeadlineCaller},
		{"parent expires despite earlier child", true, base.Add(3 * time.Second), context.DeadlineExceeded, true, child, context.DeadlineExceeded, productVariantSourceReadDeadlineAmbiguous},
		{"child did not expire", false, time.Time{}, nil, true, child, nil, productVariantSourceReadDeadlineAmbiguous},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := classifyProductVariantSourceReadDeadline(test.parentHas, test.parentDeadline, test.parentErr,
				test.childHas, test.childDeadline, test.childErr)
			if got != test.want {
				t.Fatalf("classification = %v, want %v", got, test.want)
			}
		})
	}
}

func TestBeginProductVariantSourceReadFailureHasNoDiagnostic(t *testing.T) {
	var output bytes.Buffer
	store := &scyllaDatastore{log: diagnostic.NewProductVariantSourceReadBudgetTestLogger(zapcore.AddSync(&output))}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := store.readProductVariantSourceAuthority(ctx, "ns", time.Now(), "invalid")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Begin error = %v, want context.Canceled", err)
	}
	if output.Len() != 0 {
		t.Fatalf("Begin failure emitted a diagnostic: %q", output.String())
	}
}

func TestProductVariantSourceQueryErrorKeepsExistingText(t *testing.T) {
	original := fmt.Errorf("%w", context.DeadlineExceeded)
	got := productVariantSourceQueryError(original)
	want := "scylla: read ProductVariant source: context deadline exceeded"
	if got.Error() != want || !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("error = %q, want %q and preserved wrapping", got, want)
	}
}

func TestProductVariantSourceReadDiagnosticPassesStrictFilter(t *testing.T) {
	var output bytes.Buffer
	logger := diagnostic.NewProductVariantSourceReadBudgetTestLogger(zapcore.AddSync(&output))
	parentCtx := context.Background()
	childDeadline := time.Now().Add(-time.Second)
	childCtx, cancel := context.WithDeadline(context.Background(), childDeadline)
	defer cancel()
	started := childDeadline.Add(-2 * time.Second)
	operation := productVariantSourceReadOperation{
		parentCtx: parentCtx, childCtx: childCtx, startedAt: started,
		childHasDeadline: true, childDeadline: childDeadline,
	}
	original := fmt.Errorf("query failed: %w", context.DeadlineExceeded)
	calls := 0
	if err := runProductVariantSourceReadQuery(logger, operation, func() error {
		calls++
		return original
	}); err != original || calls != 1 {
		t.Fatalf("query error = %v, calls = %d; want original error and one call", err, calls)
	}
	if err := runProductVariantSourceReadQuery(nil, operation, func() error { return original }); err != original {
		t.Fatalf("nil logger query error = %v, want original error", err)
	}

	if !strings.Contains(output.String(), "scylla: ProductVariant source read exceeded its local read budget") {
		t.Fatalf("actual source diagnostic did not pass filter: %q", output.String())
	}
}

func TestProductVariantSourceNonDeadlineAndNotFoundErrorsDoNotLog(t *testing.T) {
	var output bytes.Buffer
	logger := diagnostic.NewProductVariantSourceReadBudgetTestLogger(zapcore.AddSync(&output))
	operation := productVariantSourceReadOperation{
		parentCtx: context.Background(), childCtx: context.Background(),
	}
	for _, original := range []error{errors.New("query failed"), gocql.ErrNotFound, nil} {
		if err := runProductVariantSourceReadQuery(logger, operation, func() error { return original }); err != original {
			t.Fatalf("query error = %v, want %v", err, original)
		}
	}

	if output.Len() != 0 {
		t.Fatalf("non-deadline or not-found error emitted a diagnostic: %q", output.String())
	}
}
