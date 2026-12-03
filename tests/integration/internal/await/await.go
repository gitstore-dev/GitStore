// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package await waits for asynchronous conditions in integration tests. GitStore
// converges through control loops, so tests observe state until a condition
// holds instead of sleeping for a guessed time. Polling backs off from a short
// interval so fast convergence is noticed quickly, and every timeout is scaled
// by one environment variable instead of per-call constants.
package await

import (
	"os"
	"strconv"
	"time"
)

// TB is the subset of testing.TB the helpers use.
type TB interface {
	Helper()
	Fatalf(format string, args ...any)
}

const (
	defaultAtMost  = 30 * time.Second
	defaultInitial = 25 * time.Millisecond
	defaultMax     = 500 * time.Millisecond
)

type config struct {
	atMost, initial, max time.Duration
}

// Option adjusts one wait.
type Option func(*config)

// AtMost bounds the wait. The bound is multiplied by TEST_TIMEOUT_SCALE.
func AtMost(d time.Duration) Option { return func(c *config) { c.atMost = d } }

// PollEvery sets the first and the longest poll interval. Intervals grow by half
// after each unsuccessful probe.
func PollEvery(initial, max time.Duration) Option {
	return func(c *config) { c.initial, c.max = initial, max }
}

// Scale returns the timeout multiplier from TEST_TIMEOUT_SCALE (default 1).
func Scale() float64 {
	if v, err := strconv.ParseFloat(os.Getenv("TEST_TIMEOUT_SCALE"), 64); err == nil && v > 0 {
		return v
	}
	return 1
}

// Until probes until it reports done, returns the last value, or fails the test
// with what was last observed. A non-nil error from the probe is a terminal
// state (for example a quarantined resource) and fails immediately.
func Until[T any](t TB, what string, probe func() (T, bool, error), opts ...Option) T {
	t.Helper()
	cfg := config{atMost: defaultAtMost, initial: defaultInitial, max: defaultMax}
	for _, opt := range opts {
		opt(&cfg)
	}
	limit := time.Duration(float64(cfg.atMost) * Scale())
	started := time.Now()
	deadline := started.Add(limit)
	interval := cfg.initial
	var last T
	for {
		value, done, err := probe()
		last = value
		if err != nil {
			t.Fatalf("%s: failed after %s: %v; last observed: %+v", what, time.Since(started).Round(time.Millisecond), err, last)
			return last
		}
		if done {
			return value
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("%s: not reached within %s; last observed: %+v", what, limit, last)
			return last
		}
		time.Sleep(min(interval, remaining))
		interval = min(interval+interval/2, cfg.max)
	}
}

// Condition waits for a boolean condition.
func Condition(t TB, what string, cond func() bool, opts ...Option) {
	t.Helper()
	Until(t, what, func() (bool, bool, error) { ok := cond(); return ok, ok, nil }, opts...)
}
