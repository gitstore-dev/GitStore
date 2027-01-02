// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026-2027 GitStore contributors

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
)

const (
	capabilitiesDiscoveryFeature = "admin.self-access-review@1"
	capabilitiesDiagnosticsQuery = `query {
  deploymentDiagnostics {
    apiVersion kind
    status {
      resolved {
        publicationRevision
        metadataRefresh { configured fresh expired pending failed degraded }
      }
    }
  }
}`
	capabilitiesConfigurationQuery = `query {
  deploymentConfiguration {
    apiVersion kind
    status {
      resolved { entries { key state missingFields } }
    }
  }
}`
)

type capabilitiesDiscoveryDocument struct {
	Revision  string `json:"revision"`
	ProfileID string `json:"profileId"`
	Endpoints []struct {
		Protocol string `json:"protocol"`
		URI      string `json:"uri"`
	} `json:"endpoints"`
	Authentication struct {
		Providers []struct {
			ID             string          `json:"id"`
			Kind           string          `json:"kind"`
			MetadataState  string          `json:"metadataState"`
			DiscoveryURI   string          `json:"discoveryUri"`
			Metadata       json.RawMessage `json:"metadata"`
			ClientProfiles []struct {
				ID        string            `json:"id"`
				Callbacks []json.RawMessage `json:"callbacks"`
			} `json:"clientProfiles"`
		} `json:"providers"`
	} `json:"authentication"`
	SelfAccessReview *struct {
		Feature         string `json:"feature"`
		SupportedChecks []struct {
			Action          string `json:"action"`
			Selector        string `json:"selector"`
			ContextRequired bool   `json:"contextRequired"`
		} `json:"supportedChecks"`
	} `json:"selfAccessReview"`
}

type capabilitiesMetadataRefresh struct {
	Configured int  `json:"configured"`
	Fresh      int  `json:"fresh"`
	Expired    int  `json:"expired"`
	Pending    int  `json:"pending"`
	Failed     int  `json:"failed"`
	Degraded   bool `json:"degraded"`
}

type capabilitiesDeploymentDiagnostics struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Status     struct {
		Resolved struct {
			PublicationRevision *string                      `json:"publicationRevision"`
			MetadataRefresh     *capabilitiesMetadataRefresh `json:"metadataRefresh"`
		} `json:"resolved"`
	} `json:"status"`
}

type capabilitiesDeploymentConfiguration struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Status     struct {
		Resolved struct {
			Entries []struct {
				Key           string   `json:"key"`
				State         string   `json:"state"`
				MissingFields []string `json:"missingFields"`
			} `json:"entries"`
		} `json:"resolved"`
	} `json:"status"`
}

type capabilitiesProtectedObservations struct {
	Diagnostics   *capabilitiesDeploymentDiagnostics   `json:"deploymentDiagnostics"`
	Configuration *capabilitiesDeploymentConfiguration `json:"deploymentConfiguration"`
}

// This opt-in probe uses two explicitly owned API replicas, the existing
// RBAC_TEST_TOKEN_FILE and namespace, an AuthZ provider that advertises
// product.list/in_namespace but not categoryTaxonomy.list/in_namespace, and at least one
// configured OIDC metadata source that reaches AVAILABLE. It only reads owned
// state; it creates no resources and sends credentials only to RBAC_TEST_API_A/B.
func TestCapabilitiesDiscoveryProtectedAndMetadataIntegration(t *testing.T) {
	if os.Getenv("CAPABILITIES_DISCOVERY_TEST_RUN") != "1" {
		t.Skip("owned capabilities/discovery integration not selected")
	}
	require.NoError(t, capabilitiesDiscoveryOwnedPrerequisites(
		os.Getenv("CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT"),
		os.Getenv("RBAC_TEST_RUN"),
		os.Getenv("RBAC_TEST_OWNED_DEPLOYMENT"),
	))
	fixture := ownedRBACNativeFixture(t)
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	instanceIDs := make([]string, 0, len(fixture.apis))
	for _, api := range fixture.apis {
		instanceIDs = append(instanceIDs, capabilitiesProcessInstanceID(t, client, api))
	}
	require.Len(t, instanceIDs, 2)
	require.NotEqual(t, instanceIDs[0], instanceIDs[1],
		"distinct API URLs must identify distinct API processes")

	var firstProfile string
	var firstChecks []struct {
		Action          string `json:"action"`
		Selector        string `json:"selector"`
		ContextRequired bool   `json:"contextRequired"`
	}
	for _, api := range fixture.apis {
		discoveryURL := strings.TrimRight(api, "/") + "/.well-known/gitstore"
		document, body, headers, diagnostics := capabilitiesReadOIDCObservation(t, fixture, client, api, discoveryURL)
		require.NotEmpty(t, document.Revision)
		require.NotEmpty(t, document.ProfileID)
		require.NotEmpty(t, headers.Get("ETag"))
		require.Contains(t, headers.Get("Cache-Control"), "must-revalidate")
		require.Empty(t, headers.Values("Set-Cookie"))
		require.NotNil(t, document.SelfAccessReview)
		require.Equal(t, capabilitiesDiscoveryFeature, document.SelfAccessReview.Feature)
		require.NotEmpty(t, document.SelfAccessReview.SupportedChecks)
		selfReviewJSON, err := json.Marshal(document.SelfAccessReview)
		require.NoError(t, err)
		require.False(t, strings.Contains(string(selfReviewJSON), `"providerId"`),
			"self-review capability publication must not identify the selected provider")
		capabilitiesRequireNoCredentialLeak(t, string(body), fixture.token)

		checks := make(map[string]bool, len(document.SelfAccessReview.SupportedChecks))
		contextRequired := make(map[string]bool, len(document.SelfAccessReview.SupportedChecks))
		for _, check := range document.SelfAccessReview.SupportedChecks {
			require.NotEmpty(t, check.Action)
			require.Contains(t, []string{"id", "namespace_path", "in_namespace", "omitted"}, check.Selector)
			key := check.Action + "\x00" + check.Selector
			require.False(t, checks[key], "public provider cases must be unique")
			checks[key] = true
			contextRequired[key] = check.ContextRequired
		}
		require.True(t, checks["product.list\x00in_namespace"],
			"the selected provider must advertise the supported in-namespace list case")
		require.False(t, contextRequired["product.list\x00in_namespace"],
			"the in-namespace list case must be evaluable without invented request context")
		require.False(t, checks["product.read\x00in_namespace"],
			"an invalid action/selector pairing must not be advertised")
		require.False(t, checks["categoryTaxonomy.list\x00in_namespace"],
			"the selected provider must not advertise this valid but unsupported selector")

		invalidCredential, invalidBody, _, err := capabilitiesFetchDiscovery(t.Context(), client, discoveryURL, http.Header{
			"Authorization":    {"Bearer deliberately-invalid"},
			"X-Forwarded-Host": {"attacker.invalid"},
		})
		require.NoError(t, err)
		require.Equal(t, capabilitiesStableDiscovery(document), capabilitiesStableDiscovery(invalidCredential),
			"public discovery semantics must be independent of credentials and forwarded host headers")
		capabilitiesRequireNoCredentialLeak(t, string(invalidBody), fixture.token)
		require.NotContains(t, string(invalidBody), "attacker.invalid")
		require.False(t, strings.Contains(string(body), "deploymentDiagnostics"))
		require.False(t, strings.Contains(string(body), "deploymentConfiguration"))
		require.False(t, strings.Contains(string(body), "metadataRefresh"))

		unauthorizedDiagnostics := capabilitiesGraphQL(t, client, api, "", capabilitiesDiagnosticsQuery)
		capabilitiesRequireForbidden(t, unauthorizedDiagnostics)
		capabilitiesRequireNoProtectedDiagnosticsLeak(t, unauthorizedDiagnostics, "metadataRefresh", "publicationRevision", "providers")
		unauthorizedConfiguration := capabilitiesGraphQL(t, client, api, "", capabilitiesConfigurationQuery)
		capabilitiesRequireForbidden(t, unauthorizedConfiguration)
		capabilitiesRequireNoProtectedDiagnosticsLeak(t, unauthorizedConfiguration, `"entries"`, "api.discovery")

		require.Empty(t, diagnostics.Errors)
		configuration := fixture.query(t, api, capabilitiesConfigurationQuery, nil)
		require.Empty(t, configuration.Errors)
		protected, err := capabilitiesDecodeProtected(diagnostics, configuration)
		require.NoError(t, err)
		require.NotNil(t, protected.Diagnostics)
		require.NotNil(t, protected.Configuration)
		require.Equal(t, "DeploymentDiagnostics", protected.Diagnostics.Kind)
		require.Equal(t, "DeploymentConfiguration", protected.Configuration.Kind)
		require.NotNil(t, protected.Diagnostics.Status.Resolved.PublicationRevision)
		require.Equal(t, document.Revision, *protected.Diagnostics.Status.Resolved.PublicationRevision,
			"protected diagnostics must report the live public publication revision")
		require.NotNil(t, protected.Diagnostics.Status.Resolved.MetadataRefresh)
		metadata := protected.Diagnostics.Status.Resolved.MetadataRefresh
		require.Equal(t, metadata.Configured, metadata.Fresh+metadata.Expired+metadata.Pending)
		require.LessOrEqual(t, metadata.Failed, metadata.Configured)
		require.Equal(t, metadata.Degraded, metadata.Expired > 0 || metadata.Pending > 0 || metadata.Failed > 0)
		require.GreaterOrEqual(t, capabilitiesAvailableOIDCProviders(document), 1,
			"the owned fixture must publish validated OIDC metadata")
		require.NotContains(t, string(body), `"discoveryUrl"`)
		require.NotContains(t, string(body), `"callback":`)
		for _, provider := range document.Authentication.Providers {
			if provider.Kind != "oidc" || provider.MetadataState != "available" {
				continue
			}
			var metadata struct {
				Issuer string `json:"issuer"`
			}
			require.NoError(t, json.Unmarshal(provider.Metadata, &metadata))
			require.NotEmpty(t, metadata.Issuer)
			require.Equal(t, strings.TrimRight(metadata.Issuer, "/")+"/.well-known/openid-configuration", provider.DiscoveryURI,
				"public discovery URI must derive from the selected verifier's validated issuer")
			for _, profile := range provider.ClientProfiles {
				require.NotEmpty(t, profile.ID)
				for _, callback := range profile.Callbacks {
					var descriptor struct {
						Kind string `json:"kind"`
					}
					require.NoError(t, json.Unmarshal(callback, &descriptor))
					require.Contains(t, []string{"loopback", "https"}, descriptor.Kind,
						"GitStore-defined public discovery enum values must use lowercase snake_case")
				}
			}
		}
		require.GreaterOrEqual(t, metadata.Fresh, 1,
			"diagnostics must observe at least one fresh metadata source")
		require.Equal(t, http.StatusOK, diagnostics.Status)
		require.Equal(t, http.StatusOK, configuration.Status)

		apiDiscoveryConfigured := false
		allowedConfigurationKeys := map[string]bool{
			"api.authentication": true, "api.authorization": true, "api.userdir": true,
			"api.discovery": true, "api.advertised.admin": true, "api.advertised.git_http": true,
			"api.advertised.storefront": true, "api.notification": true,
			"api.optional.admin": true, "api.optional.oidc_bridge": true,
			"api.optional.recommendations": true, "api.optional.hooks": true, "api.optional.search": true,
		}
		for _, entry := range protected.Configuration.Status.Resolved.Entries {
			require.True(t, allowedConfigurationKeys[entry.Key], "configuration response must remain allowlisted")
			require.Contains(t, []string{"CONFIGURED", "MISSING", "DISABLED"}, entry.State)
			if entry.Key == "api.discovery" {
				apiDiscoveryConfigured = entry.State == "CONFIGURED"
			}
		}
		require.True(t, apiDiscoveryConfigured,
			"authorized configuration must expose discovery state without its configured values")
		protectedBody := string(diagnostics.Data) + string(configuration.Data)
		capabilitiesRequireNoCredentialLeak(t, protectedBody, fixture.token)
		require.False(t, strings.Contains(protectedBody, discoveryURL),
			"protected configuration must not reveal runtime URLs")

		actualList := fixture.query(t, api,
			`query($namespace:String!){products(namespace:$namespace,first:1){edges{node{id}}}}`,
			map[string]any{"namespace": fixture.namespace})
		require.Empty(t, actualList.Errors)
		require.Equal(t, http.StatusOK, actualList.Status)
		var actualListData struct {
			Products *struct {
				Edges []json.RawMessage `json:"edges"`
			} `json:"products"`
		}
		require.NoError(t, json.Unmarshal(actualList.Data, &actualListData))
		require.NotNil(t, actualListData.Products,
			"the real list operation must return its connection, not merely avoid a GraphQL error")
		require.NotNil(t, actualListData.Products.Edges,
			"the real list operation must return a valid edges result")
		subject, reviewed, supportedReview := rbacNativeSelfReview(t, fixture, api, map[string]any{"spec": map[string]any{
			"action": "product.list", "target": map[string]any{"inNamespace": map[string]any{"name": fixture.namespace}},
		}})
		require.Empty(t, supportedReview.Errors)
		require.NotEmpty(t, subject)
		require.Len(t, reviewed, 1)
		require.NotNil(t, reviewed[0])
		require.True(t, reviewed[0].Status.Resolved.Allowed,
			"the selected provider's advertised review must match the real product-list authorization")

		_, unsupportedItems, unsupportedReview := rbacNativeSelfReview(t, fixture, api, map[string]any{"spec": map[string]any{
			"action": "categoryTaxonomy.list", "target": map[string]any{"inNamespace": map[string]any{"name": fixture.namespace}},
		}})
		code, reason, _ := rbacNativeSelfReviewFailure(t, unsupportedReview)
		require.Equal(t, "UNSUPPORTED_CAPABILITY", code)
		require.Equal(t, "SELF_ACCESS_REVIEW_UNSUPPORTED", reason)
		require.Len(t, unsupportedItems, 1)
		require.Nil(t, unsupportedItems[0])

		// product.read requires an existing resource; inNamespace does not select one.
		_, _, invalidReview := rbacNativeSelfReview(t, fixture, api, map[string]any{"spec": map[string]any{
			"action": "product.read", "target": map[string]any{"inNamespace": map[string]any{"name": fixture.namespace}},
		}})
		code, reason, _ = rbacNativeSelfReviewFailure(t, invalidReview)
		require.Equal(t, "BAD_USER_INPUT", code)
		require.Equal(t, "INVALID_SELF_ACCESS_REVIEW", reason)

		if firstProfile == "" {
			firstProfile = document.ProfileID
			firstChecks = append(firstChecks, document.SelfAccessReview.SupportedChecks...)
		} else {
			require.Equal(t, firstProfile, document.ProfileID)
			require.Equal(t, firstChecks, document.SelfAccessReview.SupportedChecks,
				"both replicas must agree on their selected-provider feature floor and advertised cases")
		}
	}
}

func TestCapabilitiesDiscoveryOwnedPrerequisitesRequireRBACOptIn(t *testing.T) {
	tests := []struct {
		name           string
		discoveryOwned string
		rbacRun        string
		rbacOwned      string
		wantErrText    string
	}{
		{name: "discovery deployment not owned", rbacRun: "1", rbacOwned: "1", wantErrText: "CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT"},
		{name: "RBAC runner not selected", discoveryOwned: "1", rbacOwned: "1", wantErrText: "RBAC_TEST_RUN"},
		{name: "RBAC deployment not owned", discoveryOwned: "1", rbacRun: "1", wantErrText: "RBAC_TEST_OWNED_DEPLOYMENT"},
		{name: "all owned deployment gates selected", discoveryOwned: "1", rbacRun: "1", rbacOwned: "1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := capabilitiesDiscoveryOwnedPrerequisites(test.discoveryOwned, test.rbacRun, test.rbacOwned)
			if test.wantErrText == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantErrText)
		})
	}
}

// The optional control endpoint belongs to an exclusively owned loopback issuer.
// This exercises the real fifteen-minute validity window, not a simulated clock.
func TestCapabilitiesDiscoveryMetadataLifecycleIntegration(t *testing.T) {
	controlOrigin := os.Getenv("CAPABILITIES_DISCOVERY_TEST_METADATA_CONTROL_ORIGIN")
	if os.Getenv("CAPABILITIES_DISCOVERY_TEST_RUN") != "1" || controlOrigin == "" {
		t.Skip("owned metadata lifecycle fixture not selected")
	}
	require.NoError(t, capabilitiesDiscoveryOwnedPrerequisites(
		os.Getenv("CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT"),
		os.Getenv("RBAC_TEST_RUN"), os.Getenv("RBAC_TEST_OWNED_DEPLOYMENT")))
	control, err := capabilitiesMetadataControlURL(controlOrigin)
	require.NoError(t, err)
	fixture := ownedRBACNativeFixture(t)
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	setAvailable := func(ctx context.Context, available bool) error {
		body := fmt.Sprintf(`{"available":%t}`, available)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, control, strings.NewReader(body))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("owned metadata control returned status %d", response.StatusCode)
		}
		return nil
	}
	for _, api := range fixture.apis {
		document, _, _, err := capabilitiesFetchDiscovery(t.Context(), client,
			strings.TrimRight(api, "/")+"/.well-known/gitstore", nil)
		require.NoError(t, err)
		matches := 0
		for _, provider := range document.Authentication.Providers {
			if provider.Kind == "oidc" && provider.DiscoveryURI == controlOrigin+"/.well-known/openid-configuration" {
				matches++
			}
		}
		require.Equal(t, 1, matches, "verify the controlled issuer belongs to each owned API before changing availability")
	}
	require.NoError(t, setAvailable(t.Context(), true))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, setAvailable(ctx, true), "restore only the owned issuer")
	})
	initial := make(map[string]capabilitiesDiscoveryDocument)
	for _, api := range fixture.apis {
		document, _, _, _ := capabilitiesReadOIDCObservation(t, fixture, client, api,
			strings.TrimRight(api, "/")+"/.well-known/gitstore")
		initial[api] = document
	}
	require.NoError(t, setAvailable(t.Context(), false))
	started := time.Now()
	waitFor := func(stage string, timeout time.Duration, accepts func(capabilitiesMetadataRefresh, capabilitiesDiscoveryDocument, []byte) bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			for _, api := range fixture.apis {
				document, body, _, err := capabilitiesFetchDiscovery(t.Context(), client,
					strings.TrimRight(api, "/")+"/.well-known/gitstore", nil)
				if err != nil || document.SelfAccessReview == nil ||
					document.SelfAccessReview.Feature != capabilitiesDiscoveryFeature {
					return false
				}
				response, err := capabilitiesFetchGraphQL(t.Context(), client, api, fixture.token, capabilitiesDiagnosticsQuery)
				if err != nil || response.Status != http.StatusOK || len(response.Errors) != 0 {
					return false
				}
				var data struct {
					Diagnostics *capabilitiesDeploymentDiagnostics `json:"deploymentDiagnostics"`
				}
				if json.Unmarshal(response.Data, &data) != nil || data.Diagnostics == nil {
					return false
				}
				resolved := data.Diagnostics.Status.Resolved
				if resolved.MetadataRefresh == nil || resolved.PublicationRevision == nil ||
					*resolved.PublicationRevision != document.Revision ||
					!accepts(*resolved.MetadataRefresh, document, body) {
					return false
				}
				before, _ := json.Marshal(initial[api].SelfAccessReview)
				after, _ := json.Marshal(document.SelfAccessReview)
				if !bytes.Equal(before, after) {
					return false
				}
			}
			return true
		}, timeout, 2*time.Second, "both actual API processes must reach metadata lifecycle stage "+stage)
		t.Logf("metadata lifecycle %s observed on both processes after %s", stage, time.Since(started).Round(time.Second))
	}
	// Allow the 5m30s refresh interval, 3s fetch deadline, and up to 40s
	// for sequential bounded discovery/diagnostic reads of both replicas.
	const refreshObservationTimeout = 7 * time.Minute
	waitFor("failed refresh retaining fresh metadata", refreshObservationTimeout,
		func(state capabilitiesMetadataRefresh, document capabilitiesDiscoveryDocument, _ []byte) bool {
			return state.Configured == 1 && state.Fresh == 1 && state.Failed == 1 &&
				state.Expired == 0 && state.Degraded && capabilitiesAvailableOIDCProviders(document) == 1
		})
	waitFor("expired", 16*time.Minute,
		func(state capabilitiesMetadataRefresh, document capabilitiesDiscoveryDocument, body []byte) bool {
			return state.Configured == 1 && state.Fresh == 0 && state.Expired == 1 &&
				state.Degraded && capabilitiesAvailableOIDCProviders(document) == 0 &&
				bytes.Contains(body, []byte(`"reason":"metadata_expired"`))
		})
	require.NoError(t, setAvailable(t.Context(), true))
	waitFor("recovered", refreshObservationTimeout,
		func(state capabilitiesMetadataRefresh, document capabilitiesDiscoveryDocument, _ []byte) bool {
			return state.Configured == 1 && state.Fresh == 1 && state.Failed == 0 &&
				state.Expired == 0 && !state.Degraded && capabilitiesAvailableOIDCProviders(document) == 1
		})
}

func capabilitiesMetadataControlURL(origin string) (string, error) {
	value, err := url.Parse(origin)
	if err != nil {
		return "", err
	}
	ip := net.ParseIP(value.Hostname())
	if value.Scheme != "http" || ip == nil || !ip.IsLoopback() || value.User != nil ||
		value.Host == "" || value.Path != "" || value.RawQuery != "" || value.ForceQuery ||
		value.Fragment != "" || value.Opaque != "" {
		return "", fmt.Errorf("metadata control must be a credential-free HTTP loopback origin")
	}
	return value.String() + "/control", nil
}

func TestCapabilitiesDiscoveryMetadataControlRequiresOwnedLoopbackOrigin(t *testing.T) {
	for _, origin := range []string{"http://127.0.0.1:18444", "http://[::1]:18444"} {
		control, err := capabilitiesMetadataControlURL(origin)
		require.NoError(t, err)
		require.Equal(t, origin+"/control", control)
	}
	for _, origin := range []string{
		"https://127.0.0.1", "http://issuer.example", "http://192.168.1.1",
		"http://user:secret@127.0.0.1", "http://127.0.0.1/control",
		"http://127.0.0.1?token=secret", "http://127.0.0.1?", "http://127.0.0.1#fragment",
	} {
		_, err := capabilitiesMetadataControlURL(origin)
		require.Error(t, err)
	}
}
func capabilitiesDiscoveryOwnedPrerequisites(discoveryOwned, rbacRun, rbacOwned string) error {
	for _, prerequisite := range []struct {
		name  string
		value string
	}{
		{name: "CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT", value: discoveryOwned},
		{name: "RBAC_TEST_RUN", value: rbacRun},
		{name: "RBAC_TEST_OWNED_DEPLOYMENT", value: rbacOwned},
	} {
		if prerequisite.value != "1" {
			return fmt.Errorf("%s=1 is required when the capabilities/discovery probe is explicitly selected", prerequisite.name)
		}
	}
	return nil
}

func capabilitiesStableDiscovery(document capabilitiesDiscoveryDocument) capabilitiesDiscoveryDocument {
	document.Revision = ""
	document.Authentication.Providers = slices.Clone(document.Authentication.Providers)
	for i := range document.Authentication.Providers {
		document.Authentication.Providers[i].MetadataState = ""
		document.Authentication.Providers[i].Metadata = nil
	}
	return document
}

func TestCapabilitiesStableDiscoveryPreservesOriginal(t *testing.T) {
	var original capabilitiesDiscoveryDocument
	require.NoError(t, json.Unmarshal([]byte(`{"revision":"r1","authentication":{"providers":[{"id":"oidc","kind":"oidc","metadataState":"available","metadata":{"issuer":"https://issuer.example"}}]}}`), &original))
	var refreshed capabilitiesDiscoveryDocument
	require.NoError(t, json.Unmarshal([]byte(`{"revision":"r2","authentication":{"providers":[{"id":"oidc","kind":"oidc","metadataState":"pending"}]}}`), &refreshed))

	stable := capabilitiesStableDiscovery(original)
	require.Equal(t, stable, capabilitiesStableDiscovery(refreshed))
	require.Empty(t, stable.Revision)
	require.Empty(t, stable.Authentication.Providers[0].MetadataState)
	require.Empty(t, stable.Authentication.Providers[0].Metadata)
	require.Equal(t, "r1", original.Revision)
	require.Equal(t, "available", original.Authentication.Providers[0].MetadataState)
	require.JSONEq(t, `{"issuer":"https://issuer.example"}`, string(original.Authentication.Providers[0].Metadata))
	require.Equal(t, "pending", refreshed.Authentication.Providers[0].MetadataState)
	refreshed.Authentication.Providers[0].ID = "another-provider"
	require.NotEqual(t, stable, capabilitiesStableDiscovery(refreshed))
}

func capabilitiesReadDiscovery(t *testing.T, client *http.Client, target string) (capabilitiesDiscoveryDocument, []byte, http.Header) {
	t.Helper()
	document, body, headers, err := capabilitiesFetchDiscovery(t.Context(), client, target, nil)
	require.NoError(t, err)
	return document, body, headers
}

func capabilitiesReadOIDCObservation(t *testing.T, fixture rbacNativeFixture, client *http.Client, api, discoveryURL string) (capabilitiesDiscoveryDocument, []byte, http.Header, gqlResponse) {
	t.Helper()
	initial, _, _ := capabilitiesReadDiscovery(t, client, discoveryURL)
	require.NotNil(t, initial.SelfAccessReview,
		"the required provider-bound feature must be available on each replica")
	require.Equal(t, capabilitiesDiscoveryFeature, initial.SelfAccessReview.Feature)
	require.NotEmpty(t, initial.ProfileID)
	var document capabilitiesDiscoveryDocument
	var body []byte
	var headers http.Header
	var diagnostics gqlResponse
	require.Eventually(t, func() bool {
		var err error
		document, body, headers, err = capabilitiesFetchDiscovery(t.Context(), client, discoveryURL, nil)
		if err != nil {
			return false
		}
		diagnostics, err = capabilitiesFetchGraphQL(t.Context(), client, api, fixture.token, capabilitiesDiagnosticsQuery)
		if err != nil {
			return false
		}
		if diagnostics.Status != http.StatusOK || len(diagnostics.Errors) != 0 {
			return false
		}
		var observed struct {
			DeploymentDiagnostics *capabilitiesDeploymentDiagnostics `json:"deploymentDiagnostics"`
		}
		if err := json.Unmarshal(diagnostics.Data, &observed); err != nil || observed.DeploymentDiagnostics == nil {
			return false
		}
		resolved := observed.DeploymentDiagnostics.Status.Resolved
		return capabilitiesAvailableOIDCProviders(document) > 0 &&
			resolved.MetadataRefresh != nil && resolved.MetadataRefresh.Fresh > 0 &&
			resolved.PublicationRevision != nil && *resolved.PublicationRevision == document.Revision
	}, 45*time.Second, 500*time.Millisecond,
		"the owned OIDC source must converge to a fresh public and protected observation")
	return document, body, headers, diagnostics
}

func capabilitiesProcessInstanceID(t *testing.T, client *http.Client, api string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, strings.TrimRight(api, "/")+"/metrics", nil)
	require.NoError(t, err)
	response, err := client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	body, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	require.NoError(t, err)
	instanceID, err := capabilitiesParseProcessInstanceID(body)
	require.NoError(t, err)
	return instanceID
}

func capabilitiesParseProcessInstanceID(body []byte) (string, error) {
	if len(body) == 0 || len(body) > 1<<20 {
		return "", fmt.Errorf("API metrics body is empty or exceeds its size limit")
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("invalid API metrics: %w", err)
	}
	family := families["gitstore_api_process_instance_info"]
	if family == nil || len(family.Metric) != 1 {
		return "", fmt.Errorf("API metrics omitted or ambiguously reported the process instance identity")
	}
	metric := family.Metric[0]
	if metric.Gauge == nil || metric.Gauge.GetValue() != 1 {
		return "", fmt.Errorf("API process instance metric must be a gauge with value 1")
	}
	var instanceID string
	for _, label := range metric.Label {
		if label.GetName() == "instance_id" {
			if instanceID != "" || label.GetValue() == "" {
				return "", fmt.Errorf("API process instance identity is empty or ambiguous")
			}
			instanceID = label.GetValue()
		}
	}
	if instanceID == "" {
		return "", fmt.Errorf("API metrics omitted the process instance identity label")
	}
	return instanceID, nil
}

func TestCapabilitiesDiscoveryProcessInstanceMetricLabels(t *testing.T) {
	const prefix = "# TYPE gitstore_api_process_instance_info gauge\n"
	for _, labels := range []string{
		`instance_id="api-a"`,
		`instance_id="api-a",service_name="gitstore-api"`,
		`service_name="gitstore-api",instance_id="api-a",extra="escaped\\value"`,
	} {
		t.Run(labels, func(t *testing.T) {
			id, err := capabilitiesParseProcessInstanceID([]byte(prefix + "gitstore_api_process_instance_info{" + labels + "} 1\n"))
			require.NoError(t, err)
			require.Equal(t, "api-a", id)
		})
	}
	for _, body := range []string{
		prefix + "gitstore_api_process_instance_info{service_name=\"gitstore-api\"} 1\n",
		prefix + "gitstore_api_process_instance_info{instance_id=\"\"} 1\n",
		prefix + "gitstore_api_process_instance_info{instance_id=\"api-a\"} 0\n",
		prefix + "gitstore_api_process_instance_info{instance_id=\"api-a\"} 1\n" +
			"gitstore_api_process_instance_info{instance_id=\"api-b\"} 1\n",
	} {
		_, err := capabilitiesParseProcessInstanceID([]byte(body))
		require.Error(t, err)
	}
}

func capabilitiesFetchDiscovery(ctx context.Context, client *http.Client, target string, headers http.Header) (capabilitiesDiscoveryDocument, []byte, http.Header, error) {
	var document capabilitiesDiscoveryDocument
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return document, nil, nil, err
	}
	request.Header = headers.Clone()
	response, err := client.Do(request)
	if err != nil {
		return document, nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 256*1024+1))
	if err != nil {
		return document, nil, nil, err
	}
	if response.StatusCode != http.StatusOK || len(body) > 256*1024 {
		return document, nil, response.Header.Clone(), io.ErrUnexpectedEOF
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return document, nil, response.Header.Clone(), err
	}
	return document, body, response.Header.Clone(), nil
}

func capabilitiesFetchGraphQL(ctx context.Context, client *http.Client, api, token, query string) (gqlResponse, error) {
	var result gqlResponse
	body, err := json.Marshal(gqlRequest{Query: query})
	if err != nil {
		return result, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(api, "/")+"/admin/graphql", strings.NewReader(string(body)))
	if err != nil {
		return result, err
	}
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	result.Status = response.StatusCode
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return result, err
	}
	return result, nil
}

func capabilitiesGraphQL(t *testing.T, client *http.Client, api, token, query string) gqlResponse {
	t.Helper()
	result, err := capabilitiesFetchGraphQL(t.Context(), client, api, token, query)
	require.NoError(t, err)
	return result
}

func capabilitiesRequireForbidden(t *testing.T, response gqlResponse) {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Status)
	require.Len(t, response.Errors, 1)
	var failure struct {
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	}
	require.NoError(t, json.Unmarshal(response.Errors[0], &failure))
	require.Equal(t, "FORBIDDEN", failure.Extensions.Code)
}

func capabilitiesRequireNoProtectedDiagnosticsLeak(t *testing.T, response gqlResponse, markers ...string) {
	t.Helper()
	protectedResponse := string(response.Data)
	for _, failure := range response.Errors {
		protectedResponse += string(failure)
	}
	for _, marker := range markers {
		require.False(t, strings.Contains(protectedResponse, marker),
			"unauthorized response must not expose protected deployment state")
	}
}

func capabilitiesDecodeProtected(diagnostics, configuration gqlResponse) (capabilitiesProtectedObservations, error) {
	var result capabilitiesProtectedObservations
	var diagnosticsData struct {
		DeploymentDiagnostics *capabilitiesDeploymentDiagnostics `json:"deploymentDiagnostics"`
	}
	if err := json.Unmarshal(diagnostics.Data, &diagnosticsData); err != nil {
		return result, err
	}
	result.Diagnostics = diagnosticsData.DeploymentDiagnostics
	var configurationData struct {
		DeploymentConfiguration *capabilitiesDeploymentConfiguration `json:"deploymentConfiguration"`
	}
	if err := json.Unmarshal(configuration.Data, &configurationData); err != nil {
		return result, err
	}
	result.Configuration = configurationData.DeploymentConfiguration
	return result, nil
}

func capabilitiesAvailableOIDCProviders(document capabilitiesDiscoveryDocument) int {
	available := 0
	for _, provider := range document.Authentication.Providers {
		if provider.Kind == "oidc" && provider.MetadataState == "available" && len(provider.Metadata) > 0 &&
			string(provider.Metadata) != "null" && provider.DiscoveryURI != "" {
			available++
		}
	}
	return available
}

func TestCapabilitiesDiscoveryOIDCURIAndCallbacksContract(t *testing.T) {
	var document capabilitiesDiscoveryDocument
	require.NoError(t, json.Unmarshal([]byte(`{"authentication":{"providers":[{
		"kind":"oidc","metadataState":"available",
		"discoveryUri":"https://issuer.example/.well-known/openid-configuration",
		"metadata":{"issuer":"https://issuer.example"},
		"clientProfiles":[{"id":"browser","callbacks":[
			{"kind":"https","uri":"https://client.example/callback"},
			{"kind":"https","uri":"https://client.example/alternate"}
		]}]
	}]}}`), &document))
	require.Equal(t, 1, capabilitiesAvailableOIDCProviders(document))
	require.Len(t, document.Authentication.Providers[0].ClientProfiles, 1)
	require.Len(t, document.Authentication.Providers[0].ClientProfiles[0].Callbacks, 2)

	document = capabilitiesDiscoveryDocument{}
	require.NoError(t, json.Unmarshal([]byte(`{"authentication":{"providers":[{
		"kind":"oidc","metadataState":"available",
		"discoveryUrl":"https://issuer.example/.well-known/openid-configuration",
		"metadata":{"issuer":"https://issuer.example"}
	}]}}`), &document))
	require.Zero(t, capabilitiesAvailableOIDCProviders(document),
		"the legacy discoveryUrl field must not satisfy the integrated fixture contract")
}

func capabilitiesRequireNoCredentialLeak(t *testing.T, body, token string) {
	t.Helper()
	require.False(t, token != "" && strings.Contains(body, token),
		"responses must not disclose caller credentials")
	for _, field := range []string{`"accessToken"`, `"refreshToken"`, `"clientSecret"`, `"apiKey"`} {
		require.False(t, strings.Contains(body, field),
			"public and protected discovery views must not contain credentials")
	}
}
