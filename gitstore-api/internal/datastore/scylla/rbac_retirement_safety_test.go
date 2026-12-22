// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/rbac"
)

func TestRBACWritePlanDoesNotFenceReusedUIDs(t *testing.T) {
	const uid = "11111111-1111-4111-8111-111111111111"
	role := func(name string) *rbac.Resource {
		return &rbac.Resource{
			APIVersion: rbac.APIVersion,
			Kind:       rbac.ClusterRole,
			Metadata:   rbac.Metadata{Name: name, UID: uid},
			Spec:       json.RawMessage(`{"rules":[{"resources":["product"],"verbs":["read"]}]}`),
		}
	}
	projection := rbac.ProjectionIdentity{
		RepositoryID: "repository", GitRef: "refs/heads/main", GitRevision: "revision",
		TreeDigest: "digest", Actor: "actor",
	}
	write := rbac.TierWrite{
		TierID: rbac.ClusterTierID, Projection: &projection,
		Changes: []rbac.Change{{Resource: role("first")}, {Resource: role("second")}},
	}
	plan, err := rbac.PlanTierWrite(rbac.TierState{TierID: write.TierID},
		map[rbac.ResourceKey]*rbac.Resource{}, write, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 2 || plan.Changes[0].After.Metadata.UID != uid ||
		plan.Changes[1].After.Metadata.UID != uid {
		t.Fatalf("expected two accepted identities with the same UID: %+v", plan.Changes)
	}
}

func TestRBACPendingIntentBlocksNewWritesButAllowsReplay(t *testing.T) {
	projection := rbac.ProjectionIdentity{
		RepositoryID: "repository", GitRef: "refs/heads/main", GitRevision: "revision",
		TreeDigest: "digest", Actor: "actor",
	}
	state := rbac.TierState{
		TierID: rbac.ClusterTierID, Revision: 7, Projection: projection, ProjectionPending: true,
	}
	write := rbac.TierWrite{TierID: state.TierID, ExpectedRevision: state.Revision, Projection: &projection}
	plan, err := rbac.PlanTierWrite(state, nil, write, time.Now())
	if err != nil || !plan.Replay {
		t.Fatalf("pending committed intent must remain replayable: plan=%+v err=%v", plan, err)
	}
	other := projection
	other.GitRevision = "next"
	write.Projection = &other
	write.ExpectedGitRevision = projection.GitRevision
	_, err = rbac.PlanTierWrite(state, nil, write, time.Now())
	if !errors.Is(err, rbac.ErrUnavailable) {
		t.Fatalf("new write must not supersede pending intent: %v", err)
	}
}

func TestRBACConcurrentRepairCanOutlivePeerCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	step := rbacRepairStep{UID: "same-identity"}
	go func() {
		done <- runRBACSteps(ctx, []rbacRepairStep{step}, func(ctx context.Context, _ rbacRepairStep) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("delayed repair did not start")
	}
	err := runRBACSteps(ctx, []rbacRepairStep{step}, func(context.Context, rbacRepairStep) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("older repair unexpectedly finished with its peer: %v", err)
	default:
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
