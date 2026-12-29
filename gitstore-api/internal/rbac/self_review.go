// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package rbac

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
)

// BeginSelfReview pins one validation-start model for the selected provider.
func BeginSelfReview(ctx context.Context, capture ValidationCapture, ready func(context.Context) error, principal *auth.Principal, scope auth.SelfReviewScope, checks []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	if len(checks) == 0 || ready != nil && ready(ctx) != nil {
		return nil, ErrUnavailable
	}
	capturedAt := time.Now().UTC()
	if scope.NamespaceIsRoot && scope.NamespaceUID == "" {
		return nil, ErrInvalid
	}
	tier := scope.NamespaceUID
	if scope.NamespaceIsRoot {
		tier = ""
	}
	validation, err := capture.Begin(ctx, principal, tier)
	if err != nil {
		return nil, err
	}
	if scope.NamespaceUID != "" {
		snapshotTier := scope.NamespaceUID
		if scope.NamespaceIsRoot {
			snapshotTier = ClusterTierID
		}
		snapshot, err := validation.Snapshot(snapshotTier)
		if err != nil || scope.NamespaceVersion == "" || snapshot.Origin.NamespaceUID != scope.NamespaceUID ||
			snapshot.Origin.NamespaceVersion != scope.NamespaceVersion || snapshot.Origin.Root != scope.NamespaceIsRoot {
			validation.Close()
			return nil, ErrUnavailable
		}
	}
	return &selfReviewEvaluation{validation: validation, checks: slices.Clone(checks), scope: scope,
		capturedAt: capturedAt, builtinDigest: capture.Reader.BuiltinDigest}, nil
}

type selfReviewEvaluation struct {
	validation    *Validation
	checks        []auth.SelfReviewCheck
	scope         auth.SelfReviewScope
	capturedAt    time.Time
	builtinDigest string
}

func (e *selfReviewEvaluation) Close() { e.validation.Close() }

func (e *selfReviewEvaluation) Authorize(ctx context.Context, index int) (auth.SelfReviewEvidence, error) {
	if index < 0 || index >= len(e.checks) {
		return auth.SelfReviewEvidence{}, ErrInvalid
	}
	check := e.checks[index]
	proof := check.Action == "namespace.create" || check.Action == "product.create"
	if proof {
		if check.Action == "namespace.create" {
			if e.scope.NamespaceUID != "" || check.Selector != auth.SelfReviewSelectorOmitted || check.Resource.Kind != "namespace" {
				return auth.SelfReviewEvidence{}, ErrUnavailable
			}
		} else {
			tier := e.scope.NamespaceUID
			if e.scope.NamespaceIsRoot {
				tier = ClusterTierID
			}
			snapshot, err := e.validation.Snapshot(tier)
			namespace, _ := check.Resource.Attrs["namespace"].(string)
			if err != nil || e.scope.NamespaceUID == "" || snapshot.Origin.Namespace != namespace || namespace == "" ||
				check.Selector != auth.SelfReviewSelectorInNamespace || check.Resource.Kind != "product" {
				return auth.SelfReviewEvidence{}, ErrUnavailable
			}
		}
	}
	decision, err := e.authorize(ctx, check, proof)
	if err != nil {
		return auth.SelfReviewEvidence{}, err
	}
	identity := decision.AuthorizationSnapshot
	expected := 1
	if e.scope.NamespaceUID != "" && !e.scope.NamespaceIsRoot {
		expected++
	}
	if err != nil || identity == nil || !identity.Loaded || identity.ModelVersion != ModelVersion ||
		len(identity.Tiers) != expected || identity.CatalogDigest != auth.AuthorizationCatalogDigest() ||
		identity.BuiltinDigest != e.builtinDigest || decision.Outcome != auth.OutcomeAllow && decision.Outcome != auth.OutcomeDeny {
		return auth.SelfReviewEvidence{}, ErrUnavailable
	}
	result := auth.SelfReviewEvidence{Decision: decision, CatalogDigest: identity.CatalogDigest, BuiltinDigest: identity.BuiltinDigest}
	seen := map[string]bool{}
	for _, tier := range identity.Tiers {
		if seen[tier.TierID] || tier.TierID != ClusterTierID && tier.TierID != e.scope.NamespaceUID {
			return auth.SelfReviewEvidence{}, ErrUnavailable
		}
		seen[tier.TierID] = true
		captured, err := e.validation.Snapshot(tier.TierID)
		if err != nil || captured.State.Revision != tier.Revision ||
			captured.Origin.GitRevision != tier.GitRevision || captured.ContentDigest != tier.ContentDigest {
			return auth.SelfReviewEvidence{}, ErrUnavailable
		}
		result.Revisions = append(result.Revisions, auth.SelfReviewRevision{
			TierID: tier.TierID, NamespaceUID: captured.Origin.NamespaceUID, GitRevision: tier.GitRevision,
			TierRevision: fmt.Sprint(tier.Revision), CapturedAt: e.capturedAt,
		})
	}
	return result, nil
}

func (e *selfReviewEvaluation) authorize(ctx context.Context, check auth.SelfReviewCheck, proof bool) (auth.Decision, error) {
	v := e.validation
	v.mu.RLock()
	defer v.mu.RUnlock()
	if err := v.check(ctx); err != nil {
		return auth.Decision{}, err
	}
	snapshot, ok := v.evaluation.AuthorizationSnapshot()
	if !ok || !snapshot.Loaded || snapshot.Digest == "" {
		return auth.Decision{}, ErrUnavailable
	}
	query, cancel := v.queryContext(ctx)
	defer cancel()
	var decision auth.Decision
	var err error
	if proof {
		provider, supported := v.evaluation.(auth.AuthorizationContextProofProvider)
		if !supported {
			return auth.Decision{}, auth.ErrNotSupported
		}
		decision, err = provider.AuthorizeWithoutProposal(query, &v.principal, check.Action, check.Resource)
	} else {
		decision, err = v.evaluation.Authorize(query, &v.principal, check.Action, check.Resource)
	}
	if checkErr := v.check(ctx); checkErr != nil {
		return auth.Decision{}, checkErr
	}
	if err != nil {
		return auth.Decision{}, err
	}
	if decision.AuthorizationSnapshot == nil || !reflect.DeepEqual(snapshot, *decision.AuthorizationSnapshot) ||
		decision.PolicyDigest != snapshot.Digest {
		return auth.Decision{}, ErrUnavailable
	}
	return decision, nil
}
