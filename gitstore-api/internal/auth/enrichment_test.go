// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package auth

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReviewEnrichmentRefreshesDirectoryFactsAndPreservesTrustedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		principal *Principal
		profile   *UserProfile
		marker    string
	}{
		{
			name: "human",
			principal: &Principal{Subject: "alice", Issuer: "issuer", AuthMethod: "oidc-jwt",
				TokenID: "token", Claims: map[string]any{"groups": []string{"claim-only"}}},
			profile: &UserProfile{Username: "alice", Kind: ProfileStaff, Active: true, Lifecycle: ActorActive},
			marker:  "system:staff",
		},
		{
			name: "service-account",
			principal: &Principal{Subject: "system:serviceaccount:worker", Issuer: "issuer",
				AuthMethod: "serviceaccount-jwt", ServiceAccountUID: "uid", TokenID: "token"},
			profile: &UserProfile{Username: "worker", Kind: ProfileServiceAccount, ServiceAccountUID: "uid"},
			marker:  "system:serviceaccounts",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.principal.Groups = []string{"provider:trusted", "system:group:forged"}
			ingress, ok := normalizeAuthenticatedPrincipal(tc.principal.AuthMethod, tc.principal)
			require.True(t, ok)
			tc.profile.Groups = []string{"system:group:old", "directory:old", "system:customers", "system:unauthenticated"}
			directory := &contractDirectory{profile: tc.profile}
			operation, err := EnrichPrincipal(t.Context(), leaseContractDirectory{directory}, ingress)
			require.NoError(t, err)
			require.Contains(t, operation.Groups, "provider:trusted")
			require.Contains(t, operation.Groups, "system:group:old")
			require.Contains(t, operation.Groups, tc.marker)
			require.NotContains(t, operation.Groups, "system:group:forged")
			require.NotContains(t, operation.Groups, "claim-only")
			require.NotContains(t, operation.Groups, "system:unauthenticated")

			tc.profile.Groups = []string{"system:group:current"}
			review, err := EnrichSelfReviewPrincipal(t.Context(), leaseContractDirectory{directory}, operation)
			require.NoError(t, err)
			require.Equal(t, ingress.Subject, review.Subject)
			require.Equal(t, ingress.AuthMethod, review.AuthMethod)
			require.Equal(t, ingress.Issuer, review.Issuer)
			require.Equal(t, ingress.TokenID, review.TokenID)
			require.Equal(t, ingress.ServiceAccountUID, review.ServiceAccountUID)
			require.Equal(t, ingress.Claims, review.Claims)
			require.ElementsMatch(t, []string{"provider:trusted", "system:authenticated", "system:group:current", tc.marker}, review.Groups)
			require.NotContains(t, review.Groups, "directory:old")
			require.Contains(t, operation.Groups, "system:group:old", "enrichment must not mutate the input")
		})
	}
}

func TestReviewEnrichmentRequiresAuthenticIngressProvenance(t *testing.T) {
	directory := &contractDirectory{profile: &UserProfile{Username: "alice", Active: true}}
	principal := &Principal{Subject: "alice", AuthMethod: "oidc-jwt", Groups: []string{"provider:admin"}}
	_, err := EnrichSelfReviewPrincipal(t.Context(), directory, principal)
	require.ErrorIs(t, err, ErrDirectoryUnavailable)
	ingress, ok := normalizeAuthenticatedPrincipal("oidc-jwt", principal)
	require.True(t, ok)
	serialized, err := json.Marshal(ingress)
	require.NoError(t, err)
	var decoded Principal
	require.NoError(t, json.Unmarshal(serialized, &decoded))
	_, err = EnrichSelfReviewPrincipal(t.Context(), directory, &decoded)
	require.ErrorIs(t, err, ErrDirectoryUnavailable)
	ingress.Subject = "bob"
	_, err = EnrichSelfReviewPrincipal(t.Context(), directory, ingress)
	require.ErrorIs(t, err, ErrDirectoryUnavailable)
}

func TestSelfReviewServiceAccountRequiresMatchingDirectoryIdentity(t *testing.T) {
	principal, ok := normalizeAuthenticatedPrincipal("serviceaccount-jwt", &Principal{
		Subject: "system:serviceaccount:worker", AuthMethod: "serviceaccount-jwt", ServiceAccountUID: "uid",
	})
	require.True(t, ok)
	for _, profile := range []*UserProfile{
		{Username: "worker", Active: true, Kind: ProfileStaff, Lifecycle: ActorActive},
		{Username: "worker", Kind: ProfileServiceAccount, ServiceAccountUID: "other"},
	} {
		_, err := EnrichSelfReviewPrincipal(t.Context(), &contractDirectory{profile: profile}, principal)
		require.ErrorIs(t, err, ErrDirectoryUnavailable)
	}
}

func TestReviewEnrichmentFailsClosedWithoutCompleteDirectory(t *testing.T) {
	principal := &Principal{Subject: "alice", AuthMethod: "oidc-jwt", Groups: []string{"system:authenticated", "provider:trusted"}}
	principal, ok := normalizeAuthenticatedPrincipal("oidc-jwt", principal)
	require.True(t, ok)
	for _, tc := range []struct {
		name      string
		directory UserDirProvider
	}{
		{"missing", nil},
		{"unknown profile", &contractDirectory{err: ErrProfileNotFound}},
		{"groups unsupported", &contractDirectory{profile: &UserProfile{Username: "alice", Active: true}, groupsErr: ErrNotSupported}},
		{"outage", &contractDirectory{err: ErrDirectoryUnavailable}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review, err := EnrichSelfReviewPrincipal(t.Context(), tc.directory, principal)
			require.ErrorIs(t, err, ErrDirectoryUnavailable)
			require.Nil(t, review)
		})
	}
}
