// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func createTestKeyspace(create, await, cleanup func() error) (err error) {
	if err := create(); err != nil {
		return fmt.Errorf("create keyspace: %w", err)
	}
	agreed := false
	defer func() {
		if agreed {
			return
		}
		panicValue := recover()
		var cleanupErr error
		// CREATE succeeded, so cleanup may retry the owned keyspace before returning.
		for attempt := 0; attempt < 3; attempt++ {
			cleanupErr = cleanup()
			if cleanupErr == nil {
				break
			}
		}
		if panicValue != nil {
			if cleanupErr != nil {
				panicErr, ok := panicValue.(error)
				if !ok {
					panicErr = fmt.Errorf("%v", panicValue)
				}
				panic(errors.Join(fmt.Errorf("schema agreement panic: %w", panicErr), fmt.Errorf("cleanup keyspace: %w", cleanupErr)))
			}
			panic(panicValue)
		}
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup keyspace: %w", cleanupErr))
		}
	}()
	if err := await(); err != nil {
		return fmt.Errorf("await schema agreement: %w", err)
	}
	agreed = true
	return nil
}

func reportKeyspaceCleanup(cleanup func() error, report func(error)) bool {
	if err := cleanup(); err != nil {
		report(err)
		return false
	}
	return true
}

func runWithKeyspaceCleanup(run func() int, cleanup func() error, report func(error)) (code int) {
	defer func() {
		if !reportKeyspaceCleanup(cleanup, report) {
			code = 1
		}
	}()
	return run()
}

func TestCreateTestKeyspaceLifecycle(t *testing.T) {
	createErr := errors.New("ambiguous create")
	agreementErr := errors.New("schema disagreement")
	cleanupErr := errors.New("cleanup failed")
	for _, tt := range []struct {
		name         string
		createErr    error
		agreementErr error
		cleanupErr   error
		wantAwait    bool
		wantCleanup  bool
	}{
		{name: "success", wantAwait: true},
		{name: "ambiguous create", createErr: createErr},
		{name: "schema disagreement", agreementErr: agreementErr, wantAwait: true, wantCleanup: true},
		{name: "cleanup failure", agreementErr: agreementErr, cleanupErr: cleanupErr, wantAwait: true, wantCleanup: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			awaited, cleaned := false, false
			err := createTestKeyspace(
				func() error { return tt.createErr },
				func() error { awaited = true; return tt.agreementErr },
				func() error { cleaned = true; return tt.cleanupErr },
			)
			if awaited != tt.wantAwait || cleaned != tt.wantCleanup {
				t.Fatalf("awaited=%v cleaned=%v, want %v and %v", awaited, cleaned, tt.wantAwait, tt.wantCleanup)
			}
			if tt.createErr == nil && tt.agreementErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, expected := range []error{tt.createErr, tt.agreementErr, tt.cleanupErr} {
				if expected != nil && !errors.Is(err, expected) {
					t.Errorf("error %v does not contain %v", err, expected)
				}
			}
		})
	}
}

func TestCreateTestKeyspaceAgreementPanic(t *testing.T) {
	for _, cleanupFails := range []bool{false, true} {
		t.Run(fmt.Sprint("cleanup failure=", cleanupFails), func(t *testing.T) {
			panicValue := errors.New("agreement panic")
			cleanupErr := errors.New("cleanup failed")
			cleaned := false
			func() {
				defer func() {
					got := recover()
					if got == nil || !cleaned {
						t.Fatalf("panic=%v cleaned=%v", got, cleaned)
					}
					if cleanupFails {
						err, ok := got.(error)
						if !ok || !errors.Is(err, cleanupErr) || !strings.Contains(err.Error(), panicValue.Error()) {
							t.Fatalf("panic does not report both failures: %v", got)
						}
					} else if got != panicValue {
						t.Fatalf("panic=%v, want original panic", got)
					}
				}()
				_ = createTestKeyspace(func() error { return nil }, func() error { panic(panicValue) }, func() error {
					cleaned = true
					if cleanupFails {
						return cleanupErr
					}
					return nil
				})
			}()
		})
	}
}

func TestCreateTestKeyspaceCreatePanicDoesNotCleanup(t *testing.T) {
	cleaned := false
	defer func() {
		if got := recover(); got != "create panic" || cleaned {
			t.Fatalf("panic=%v cleaned=%v", got, cleaned)
		}
	}()
	_ = createTestKeyspace(func() error { panic("create panic") }, func() error { return nil }, func() error {
		cleaned = true
		return nil
	})
}

func TestCreateTestKeyspaceCleanupRetry(t *testing.T) {
	agreementErr := errors.New("schema disagreement")
	firstErr := errors.New("first drop failed")
	finalErr := errors.New("final drop failed")
	for _, tt := range []struct {
		name        string
		panicOnWait bool
		dropErrors  []error
		wantFinal   error
	}{
		{name: "error then success", dropErrors: []error{firstErr, nil}},
		{name: "error exhausted", dropErrors: []error{firstErr, firstErr, finalErr}, wantFinal: finalErr},
		{name: "panic then success", panicOnWait: true, dropErrors: []error{firstErr, nil}},
		{name: "panic exhausted", panicOnWait: true, dropErrors: []error{firstErr, firstErr, finalErr}, wantFinal: finalErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attempts := 0
			run := func() error {
				return createTestKeyspace(func() error { return nil }, func() error {
					if tt.panicOnWait {
						panic(agreementErr)
					}
					return agreementErr
				}, func() error {
					attempts++
					if attempts > len(tt.dropErrors) {
						t.Fatalf("unexpected cleanup attempt %d", attempts)
					}
					return tt.dropErrors[attempts-1]
				})
			}
			var got error
			if tt.panicOnWait {
				func() {
					defer func() {
						value := recover()
						var ok bool
						got, ok = value.(error)
						if !ok {
							t.Fatalf("unexpected panic: %v", value)
						}
					}()
					_ = run()
					t.Fatal("expected panic")
				}()
			} else {
				got = run()
			}
			if attempts != len(tt.dropErrors) || !errors.Is(got, agreementErr) {
				t.Fatalf("attempts=%d error=%v", attempts, got)
			}
			if tt.wantFinal != nil && !errors.Is(got, tt.wantFinal) {
				t.Fatalf("final cleanup error missing: %v", got)
			}
			if tt.wantFinal == nil && errors.Is(got, firstErr) {
				t.Fatalf("recovered cleanup error reported: %v", got)
			}
		})
	}
}

func TestKeyspaceCleanupReporting(t *testing.T) {
	cleanupErr := errors.New("drop failed")
	for _, code := range []int{0, 7} {
		var reported error
		got := runWithKeyspaceCleanup(func() int { return code }, func() error { return cleanupErr }, func(err error) { reported = err })
		if got == 0 || !errors.Is(reported, cleanupErr) {
			t.Fatalf("code=%d reported=%v", got, reported)
		}
	}
	var reported error
	if reportKeyspaceCleanup(func() error { return cleanupErr }, func(err error) { reported = err }) || !errors.Is(reported, cleanupErr) {
		t.Fatalf("per-test cleanup failure not reported: %v", reported)
	}
	if got := runWithKeyspaceCleanup(func() int { return 7 }, func() error { return nil }, func(err error) { t.Errorf("unexpected: %v", err) }); got != 7 {
		t.Fatalf("successful cleanup changed exit code: %d", got)
	}
}

func TestRunWithKeyspaceCleanupPanic(t *testing.T) {
	cleaned := false
	cleanupErr := errors.New("drop failed")
	var reported error
	defer func() {
		if got := recover(); got != "test panic" || !cleaned || !errors.Is(reported, cleanupErr) {
			t.Fatalf("panic=%v cleaned=%v reported=%v", got, cleaned, reported)
		}
	}()
	runWithKeyspaceCleanup(func() int { panic("test panic") }, func() error { cleaned = true; return cleanupErr }, func(err error) { reported = err })
}
