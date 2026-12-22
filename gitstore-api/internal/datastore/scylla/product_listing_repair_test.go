// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProductListingMissingProjectionRequiresProductionProof(t *testing.T) {
	resource := AuthoritativeResource{
		Kind: "Product", UID: "11111111-1111-1111-1111-111111111111",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	expected := expectedProjections(resource)
	projections := make([]ProjectionRecord, 0, len(expected)-1)
	for _, projection := range expected {
		if projection.Table != productsByNamespaceShard {
			projections = append(projections, projection)
		}
	}

	plan, err := BuildRepairPlan(ProjectionSnapshot{
		Authoritative: []AuthoritativeResource{resource},
		Projections:   projections,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Actions) != 0 {
		t.Fatalf("missing Product listing must not emit an unsafe action: %+v", plan)
	}
	if len(plan.Findings) != 1 || plan.Findings[0].Type != FindingMissing ||
		plan.Findings[0].Repairable || plan.Findings[0].Table != productsByNamespaceShard ||
		!strings.Contains(plan.Findings[0].Reason, "integrated production proof of namespace incarnation, authority identity, and mutation fencing") {
		t.Fatalf("missing Product listing must report its production safety blocker: %+v", plan.Findings)
	}
	if err := ValidateRepairPlan(plan); err == nil {
		t.Fatal("a complete plan with unresolved Product findings must remain blocked")
	}
}

func TestProductListingDriftPreservesUnrelatedRepairActions(t *testing.T) {
	resource := AuthoritativeResource{
		Kind: "Product", UID: "22222222-2222-2222-2222-222222222222",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	for _, drift := range []string{"missing", "wrong-shard", "wrong-namespace", "wrong-timestamp", "duplicate", "dangling", "retired-dangling"} {
		t.Run(drift, func(t *testing.T) {
			snapshot := missingNamespaceBucketSnapshot()
			listing := expectedProjections(resource)[2]
			if drift == "dangling" || drift == "retired-dangling" {
				snapshot.Projections = append(snapshot.Projections, listing)
				if drift == "retired-dangling" {
					snapshot.retiredTargets = map[string]bool{resourceKey(resource.Kind, resource.UID): true}
				}
			} else {
				snapshot.Authoritative = append(snapshot.Authoritative, resource)
				snapshot.Projections = append(snapshot.Projections, expectedProjections(resource)[:2]...)
				switch drift {
				case "wrong-shard":
					listing.Shard = (listing.Shard + 1) % productNamespaceShardCount
				case "wrong-namespace":
					listing.Namespace = "other-shop"
				case "wrong-timestamp":
					listing.CreationTimestamp = listing.CreationTimestamp.Add(time.Second)
				case "duplicate":
					snapshot.Projections = append(snapshot.Projections, listing)
					listing.Shard = (listing.Shard + 1) % productNamespaceShardCount
				}
				if drift != "missing" {
					snapshot.Projections = append(snapshot.Projections, listing)
				}
			}
			plan, err := BuildRepairPlan(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Actions) != 1 || plan.Actions[0].Kind != "Namespace" ||
				plan.Actions[0].Type != RepairInsert || actionTable(plan.Actions[0]) != "namespaces_by_bucket" {
				t.Fatalf("Product drift must not contaminate the unrelated action: %+v", plan)
			}
			var productFindings []ProjectionFinding
			for _, finding := range plan.Findings {
				if finding.Table == productsByNamespaceShard {
					productFindings = append(productFindings, finding)
					if finding.Repairable || !strings.Contains(finding.Reason, "integrated production proof") {
						t.Fatalf("Product listing drift must remain blocked: %+v", finding)
					}
				}
			}
			if len(productFindings) == 0 {
				t.Fatal("Product drift was not audited")
			}
			expectedRows := append(slices.Clone(snapshot.Projections), *plan.Actions[0].After)
			expectedAuthority := slices.Clone(snapshot.Authoritative)
			store := newFakeRepairStore(snapshot)
			service := &ProjectionRepairService{store: store}
			result, err := service.Apply(context.Background(), plan)
			if !errors.Is(err, ErrProjectionRepairBlocked) || result.PlannedActions != 1 ||
				result.AppliedActions != 1 || store.applyCalls != 1 {
				t.Fatalf("complete mixed plan must apply exactly the independent Namespace action and report blockers: %+v, %v", result, err)
			}
			if !reflect.DeepEqual(result.OriginalPlan, &plan) ||
				!reflect.DeepEqual(result.BlockedFindings, productFindings) || len(result.BlockedActions) != 0 {
				t.Fatalf("partial repair lost the original audit or Product blockers: %+v", result)
			}
			if !reflect.DeepEqual(store.snapshot.Projections, expectedRows) ||
				!reflect.DeepEqual(store.snapshot.Authoritative, expectedAuthority) {
				t.Fatalf("repair must insert only the Namespace bucket and preserve all Product rows and authority: %+v", store.snapshot)
			}
			if len(result.Verification.Actions) != 0 ||
				!reflect.DeepEqual(result.Verification.Findings, productFindings) {
				t.Fatalf("Namespace action did not converge or Product drift was lost: %+v", result.Verification)
			}
			reversed := ProjectionSnapshot{
				Authoritative:  slices.Clone(snapshot.Authoritative),
				Projections:    slices.Clone(snapshot.Projections),
				retiredTargets: snapshot.retiredTargets,
			}
			slices.Reverse(reversed.Authoritative)
			slices.Reverse(reversed.Projections)
			reordered, err := BuildRepairPlan(reversed)
			if err != nil || stringifyPlan(reordered) != stringifyPlan(plan) {
				t.Fatalf("plan depends on snapshot order: %v", err)
			}
			if err := ValidateRepairPlan(plan); err == nil {
				t.Fatal("strict validation must still reject the complete audit with Product blockers")
			}
			safePlan := RepairPlan{Actions: plan.Actions}
			for _, finding := range plan.Findings {
				if finding.Repairable {
					safePlan.Findings = append(safePlan.Findings, finding)
				}
			}
			if err := ValidateRepairPlan(safePlan); err != nil {
				t.Fatalf("unrelated repairable subset rejected: %v", err)
			}
		})
	}
}

func TestProductNameDriftPreservesUnrelatedRepairActions(t *testing.T) {
	resource := AuthoritativeResource{
		Kind: "Product", UID: "22222222-2222-2222-2222-222222222222",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	for _, drift := range []string{"missing", "stale", "retired-dangling"} {
		t.Run(drift, func(t *testing.T) {
			snapshot := missingNamespaceBucketSnapshot()
			product := expectedProjections(resource)
			if drift == "retired-dangling" {
				snapshot.Projections = append(snapshot.Projections, product[0])
				snapshot.retiredTargets = map[string]bool{resourceKey(resource.Kind, resource.UID): true}
			} else {
				snapshot.Authoritative = append(snapshot.Authoritative, resource)
				snapshot.Projections = append(snapshot.Projections, product[1:]...)
				if drift == "stale" {
					name := product[0]
					name.CreationTimestamp = name.CreationTimestamp.Add(time.Second)
					snapshot.Projections = append(snapshot.Projections, name)
				}
			}
			plan, err := BuildRepairPlan(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Actions) != 1 || actionTable(plan.Actions[0]) != "namespaces_by_bucket" {
				t.Fatalf("expected only the independent Namespace repair: %+v", plan.Actions)
			}
			var blockers []ProjectionFinding
			for _, finding := range plan.Findings {
				if finding.Table == "products_by_identity" {
					blockers = append(blockers, finding)
					if finding.Repairable || !strings.Contains(finding.Reason, "fenced recovery") {
						t.Fatalf("Product name drift must remain blocked: %+v", finding)
					}
				}
			}
			if len(blockers) != 1 {
				t.Fatalf("expected one Product name blocker: %+v", plan.Findings)
			}
			expectedRows := append(slices.Clone(snapshot.Projections), *plan.Actions[0].After)
			store := newFakeRepairStore(snapshot)
			service := &ProjectionRepairService{store: store}
			result, err := service.Apply(context.Background(), plan)
			if !errors.Is(err, ErrProjectionRepairBlocked) || result.AppliedActions != 1 ||
				store.applyCalls != 1 || !reflect.DeepEqual(result.BlockedFindings, blockers) {
				t.Fatalf("expected independent repair and visible blocker: %+v, %v", result, err)
			}
			if !reflect.DeepEqual(store.snapshot.Projections, expectedRows) ||
				!reflect.DeepEqual(result.Verification.Findings, blockers) {
				t.Fatalf("repair changed Product data or lost its blocker: %+v", result)
			}
		})
	}
}

func TestProductListingWithoutAuthorityRemainsNonRepairable(t *testing.T) {
	listing := ProjectionRecord{
		Table: productsByNamespaceShard, UID: "11111111-1111-1111-1111-111111111111",
		Namespace: "shop", CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Shard: 3,
	}

	plan, err := BuildRepairPlan(ProjectionSnapshot{Projections: []ProjectionRecord{listing}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Actions) != 0 || len(plan.Findings) != 1 || plan.Findings[0].Repairable {
		t.Fatalf("listing without authority may be an in-flight create reservation: %+v", plan)
	}
}

func TestProductListingConflictingRowsAreNeverDeleted(t *testing.T) {
	resource := AuthoritativeResource{
		Kind: "Product", UID: "11111111-1111-1111-1111-111111111111",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	projections := expectedProjections(resource)
	stale := productListingProjection(resource)
	stale.Shard = (stale.Shard + 1) % productNamespaceShardCount
	projections = append(projections, stale)
	plan, err := BuildRepairPlan(ProjectionSnapshot{Authoritative: []AuthoritativeResource{resource}, Projections: projections})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Actions) != 0 || len(plan.Findings) != 1 || plan.Findings[0].Repairable {
		t.Fatalf("conflicting listing must be retained: %+v", plan)
	}
}

func TestProductListingRejectsMismatchedInsertAndDelete(t *testing.T) {
	resource := AuthoritativeResource{
		Kind: "Product", UID: "11111111-1111-1111-1111-111111111111",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}

	row := productListingProjection(resource)
	row.Shard = (row.Shard + 1) % productNamespaceShardCount
	if err := ValidateRepairPlan(RepairPlan{Actions: []RepairAction{insertAction(resource, row)}}); err == nil {
		t.Fatal("accepted insertion at a different listing identity")
	}
	if err := ValidateRepairPlan(RepairPlan{Actions: []RepairAction{deleteAction(resource, true, row)}}); err == nil {
		t.Fatal("accepted listing deletion")
	}
}

func TestProductListingMissingWithConflictingRowIsNotInserted(t *testing.T) {
	resource := AuthoritativeResource{
		Kind: "Product", UID: "11111111-1111-1111-1111-111111111111",
		Namespace: "shop", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	var rows []ProjectionRecord
	for _, row := range expectedProjections(resource) {
		if row.Table != productsByNamespaceShard {
			rows = append(rows, row)
		}
	}
	stale := productListingProjection(resource)
	stale.Shard = (stale.Shard + 1) % productNamespaceShardCount
	rows = append(rows, stale)
	plan, err := BuildRepairPlan(ProjectionSnapshot{Authoritative: []AuthoritativeResource{resource}, Projections: rows})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Actions) != 0 || len(plan.Findings) != 2 {
		t.Fatalf("conflicting listing cannot authorize insert or delete: %+v", plan)
	}
	for _, finding := range plan.Findings {
		if finding.Repairable {
			t.Fatalf("conflicting listing finding marked repairable: %+v", finding)
		}
	}
}
