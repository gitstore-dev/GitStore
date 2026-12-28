// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"time"
)

// The ProductVariant capacity scenario extends the Repository lifecycle driver
// with Variant/parent/SKU/pricing work and an independent domain oracle. Only a
// production-mode run at or above the Q-067 floor may certify; diagnostic and
// alpha scales exist to exercise the driver and never produce passing evidence.

func validateVariantCapacityAvailability(value string) error {
	switch value {
	case "", "0", "1":
		return nil
	default:
		return errors.New("REPOSITORY_CAPACITY_VARIANT_SCENARIO must be 0 or 1")
	}
}

func variantCapacityRequested() bool {
	return os.Getenv("REPOSITORY_CAPACITY_VARIANT_SCENARIO") == "1"
}

type variantCapacityScale struct {
	products, variants, familySize int
	observers, authors             int
	pushesPerSecond                int
	documentsPerPush               int
	mutationsPerSecond             int
	duration, doubleLoadDuration   time.Duration
}

func variantCapacityScaleFor(mode capacityMode) variantCapacityScale {
	switch mode {
	case capacityModeProduction:
		return variantCapacityScale{
			products: 5_000_000, variants: 5_000_000, familySize: 10_000,
			observers: 1_000, authors: 32, pushesPerSecond: 5, documentsPerPush: 10,
			mutationsPerSecond: 10, duration: 60 * time.Minute, doubleLoadDuration: 5 * time.Minute,
		}
	case capacityModeAlpha:
		return variantCapacityScale{
			products: 2_000, variants: 2_000, familySize: 200,
			observers: 100, authors: 8, pushesPerSecond: 2, documentsPerPush: 5,
			mutationsPerSecond: 4, duration: 10 * time.Minute, doubleLoadDuration: time.Minute,
		}
	default:
		return variantCapacityScale{
			products: 20, variants: 40, familySize: 10,
			observers: 4, authors: 2, pushesPerSecond: 1, documentsPerPush: 2,
			mutationsPerSecond: 2, duration: 30 * time.Second, doubleLoadDuration: 10 * time.Second,
		}
	}
}

func validateVariantCapacityScale(mode capacityMode, s variantCapacityScale) error {
	if s.products <= 0 || s.variants <= 0 || s.familySize <= 0 || s.familySize > s.variants ||
		s.observers <= 0 || s.authors <= 0 || s.pushesPerSecond <= 0 || s.documentsPerPush <= 0 ||
		s.mutationsPerSecond <= 0 || s.duration <= 0 || s.doubleLoadDuration <= 0 {
		return errors.New("variant capacity scale must be positive and the family must fit the dataset")
	}
	if s.documentsPerPush > 10 {
		return errors.New("variant capacity pushes carry at most ten documents")
	}
	if mode == capacityModeProduction {
		floor := variantCapacityScaleFor(capacityModeProduction)
		if s.products < floor.products || s.variants < floor.variants || s.familySize < floor.familySize ||
			s.observers < floor.observers || s.authors < floor.authors ||
			s.pushesPerSecond < floor.pushesPerSecond || s.documentsPerPush < floor.documentsPerPush ||
			s.mutationsPerSecond < floor.mutationsPerSecond ||
			s.duration < floor.duration || s.doubleLoadDuration < floor.doubleLoadDuration {
			return errors.New("production variant capacity is below the Q-067 floor")
		}
	}
	return nil
}

// variantCapacityCertifies reports whether a run's mode and scale may support a
// passing Q-067 receipt. Callers still need every measured gate to pass.
func variantCapacityCertifies(mode capacityMode, s variantCapacityScale) bool {
	return mode == capacityModeProduction && validateVariantCapacityScale(mode, s) == nil
}

type variantCapacityOutcome string

const (
	variantOutcomeAccepted          variantCapacityOutcome = "accepted"
	variantOutcomeExpectedRejection variantCapacityOutcome = "expected_rejection"
	variantOutcomeBackpressure      variantCapacityOutcome = "backpressure"
	variantOutcomeUnexpectedFailure variantCapacityOutcome = "unexpected_failure"
)

// variantCapacityObservation is one Variant as read back through the API, never
// the workload's own request, so the oracle checks stored domain state.
type variantCapacityObservation struct {
	Name, Parent, SKU, Price, UID string
	ParentResolved                bool
	// Conditions is a bounded diagnostic rendering of the stored conditions.
	Conditions string
}

type variantCapacityExpectation struct {
	parent, sku, price string
	deleted            bool
}

type variantCapacityOracle struct {
	expected map[string]*variantCapacityExpectation
	counts   map[variantCapacityOutcome]int
}

func newVariantCapacityOracle() *variantCapacityOracle {
	return &variantCapacityOracle{
		expected: make(map[string]*variantCapacityExpectation),
		counts:   make(map[variantCapacityOutcome]int),
	}
}

func (o *variantCapacityOracle) expectCreate(name, parent, sku, price string) {
	o.expected[name] = &variantCapacityExpectation{parent: parent, sku: sku, price: price}
}

// forget drops an expectation whose write never reached the store.
func (o *variantCapacityOracle) forget(name string) { delete(o.expected, name) }

func (o *variantCapacityOracle) expectDelete(name string) {
	if e, ok := o.expected[name]; ok {
		e.deleted = true
	}
}

func (o *variantCapacityOracle) recordOutcome(outcome variantCapacityOutcome) { o.counts[outcome]++ }

func (o *variantCapacityOracle) unexpectedFailures() int {
	return o.counts[variantOutcomeUnexpectedFailure]
}

func (o *variantCapacityOracle) outcomes() map[string]int {
	result := make(map[string]int, len(o.counts))
	for outcome, n := range o.counts {
		result[string(outcome)] = n
	}
	return result
}

// verify compares observed state with expectations. knownUIDs maps names to the
// UID first observed for that incarnation; a different UID is a rebinding.
func (o *variantCapacityOracle) verify(observed []variantCapacityObservation, knownUIDs map[string]string) []string {
	var violations []string
	skuOwner := make(map[string]string)
	seen := make(map[string]bool, len(observed))
	for _, got := range observed {
		seen[got.Name] = true
		want, ok := o.expected[got.Name]
		if !ok {
			violations = append(violations, fmt.Sprintf("unexpected variant %s", got.Name))
		} else if want.deleted {
			violations = append(violations, fmt.Sprintf("deleted variant %s is still present", got.Name))
		} else {
			if got.Price != want.price {
				violations = append(violations, fmt.Sprintf("variant %s price %s differs from authored %s", got.Name, got.Price, want.price))
			}
			if got.Parent != want.parent {
				violations = append(violations, fmt.Sprintf("variant %s parent %s differs from authored %s", got.Name, got.Parent, want.parent))
			}
			if got.SKU != want.sku {
				violations = append(violations, fmt.Sprintf("variant %s sku %q differs from authored %q", got.Name, got.SKU, want.sku))
			}
		}
		if ok && !want.deleted && !got.ParentResolved {
			violations = append(violations, fmt.Sprintf("variant %s is not resolved against its parent", got.Name))
		}
		if uid, known := knownUIDs[got.Name]; known && uid != got.UID {
			violations = append(violations, fmt.Sprintf("variant %s was rebound to a new uid", got.Name))
		}
		if got.SKU != "" {
			if first, dup := skuOwner[got.SKU]; dup {
				violations = append(violations, fmt.Sprintf("sku %s is held by both %s and %s", got.SKU, first, got.Name))
			} else {
				skuOwner[got.SKU] = got.Name
			}
		}
	}
	names := make([]string, 0, len(o.expected))
	for name, want := range o.expected {
		if !want.deleted && !seen[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		violations = append(violations, fmt.Sprintf("variant %s is missing", name))
	}
	return violations
}
