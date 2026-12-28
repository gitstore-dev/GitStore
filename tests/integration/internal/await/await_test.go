// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package await

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type recorder struct{ failed string }

func (r *recorder) Helper() {}
func (r *recorder) Fatalf(format string, args ...any) {
	r.failed = strings.TrimSpace(fmt.Sprintf(format, args...))
}

func TestUntilReturnsAsSoonAsTheConditionHolds(t *testing.T) {
	calls := 0
	start := time.Now()
	got := Until(t, "counter", func() (int, bool, error) { calls++; return calls, calls == 3, nil })
	if got != 3 || calls != 3 {
		t.Fatalf("got %d after %d calls", got, calls)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("a fast condition should not wait for a long interval, took %s", elapsed)
	}
}

func TestUntilReportsTheLastObservedValueOnTimeout(t *testing.T) {
	r := &recorder{}
	Until(r, "never ready", func() (string, bool, error) { return "pending", false, nil }, AtMost(60*time.Millisecond))
	if !strings.Contains(r.failed, "never ready") || !strings.Contains(r.failed, "pending") {
		t.Fatalf("failure should name the wait and the last value: %q", r.failed)
	}
}

func TestUntilFailsFastOnATerminalState(t *testing.T) {
	r := &recorder{}
	start := time.Now()
	Until(r, "quarantined", func() (int, bool, error) { return 7, false, errors.New("quarantined") }, AtMost(time.Minute))
	if time.Since(start) > time.Second || !strings.Contains(r.failed, "quarantined") {
		t.Fatalf("a terminal error must fail immediately: %q after %s", r.failed, time.Since(start))
	}
}

func TestTimeoutScaleMultipliesEveryBound(t *testing.T) {
	t.Setenv("TEST_TIMEOUT_SCALE", "3")
	if Scale() != 3 {
		t.Fatalf("scale = %v", Scale())
	}
	r := &recorder{}
	start := time.Now()
	Condition(r, "slow", func() bool { return false }, AtMost(40*time.Millisecond))
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("a 40ms bound scaled by 3 should wait about 120ms, waited %s", elapsed)
	}
}

func TestInvalidScaleFallsBackToOne(t *testing.T) {
	t.Setenv("TEST_TIMEOUT_SCALE", "nonsense")
	if Scale() != 1 {
		t.Fatalf("scale = %v", Scale())
	}
}
