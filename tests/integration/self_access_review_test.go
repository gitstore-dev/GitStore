// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026-2027 GitStore contributors

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const rbacNativeSelfReviewQuery = `query($reviews:[SelfSubjectAccessReviewInput!]!){
  me {
    subject
    selfAccessReviews(reviews:$reviews) {
      apiVersion kind
      spec { principal { subject groups } action targetRef { kind name namespace uid resourceVersion } }
      status { conditions { type status } resolved { allowed reason hypothetical catalogDigest builtinDigest revisions { tierID namespaceUID gitRevision tierRevision } } }
    }
  }
}`

type rbacNativeSelfAccessReview struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		Principal struct {
			Subject string   `json:"subject"`
			Groups  []string `json:"groups"`
		} `json:"principal"`
		Action    string `json:"action"`
		TargetRef *struct {
			Kind            string `json:"kind"`
			Name            string `json:"name"`
			Namespace       string `json:"namespace"`
			UID             string `json:"uid"`
			ResourceVersion string `json:"resourceVersion"`
		} `json:"targetRef"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		Resolved struct {
			Allowed       bool   `json:"allowed"`
			Reason        string `json:"reason"`
			Hypothetical  bool   `json:"hypothetical"`
			CatalogDigest string `json:"catalogDigest"`
			BuiltinDigest string `json:"builtinDigest"`
			Revisions     []struct {
				TierID       string `json:"tierID"`
				NamespaceUID string `json:"namespaceUID"`
				GitRevision  string `json:"gitRevision"`
				TierRevision string `json:"tierRevision"`
			} `json:"revisions"`
		} `json:"resolved"`
	} `json:"status"`
}

func rbacNativeSelfReview(t *testing.T, f rbacNativeFixture, api string, reviews ...map[string]any) (string, []*rbacNativeSelfAccessReview, gqlResponse) {
	t.Helper()
	inputs := make([]any, 0, len(reviews))
	for _, review := range reviews {
		inputs = append(inputs, review)
	}
	response := f.query(t, api, rbacNativeSelfReviewQuery, map[string]any{"reviews": inputs})
	var result struct {
		Me *struct {
			Subject           string                        `json:"subject"`
			SelfAccessReviews []*rbacNativeSelfAccessReview `json:"selfAccessReviews"`
		} `json:"me"`
	}
	if len(response.Data) != 0 {
		require.NoError(t, json.Unmarshal(response.Data, &result))
	}
	if result.Me == nil {
		return "", nil, response
	}
	return result.Me.Subject, result.Me.SelfAccessReviews, response
}

func rbacNativeSelfReviewFailure(t *testing.T, response gqlResponse) (string, string, string) {
	t.Helper()
	require.Len(t, response.Errors, 1)
	var failure struct {
		Message    string `json:"message"`
		Extensions struct {
			Code        string `json:"code"`
			Diagnostics []struct {
				Reason string `json:"reason"`
			} `json:"diagnostics"`
		} `json:"extensions"`
	}
	require.NoError(t, json.Unmarshal(response.Errors[0], &failure))
	reason := ""
	if len(failure.Extensions.Diagnostics) != 0 {
		reason = failure.Extensions.Diagnostics[0].Reason
	}
	return failure.Extensions.Code, reason, failure.Message
}

func rbacNativeRequireNoSelfReviewTargetLeak(t *testing.T, response gqlResponse, reviews []*rbacNativeSelfAccessReview, name string) {
	t.Helper()
	require.NotContains(t, string(response.Data), name)
	for _, failure := range response.Errors {
		require.NotContains(t, string(failure), name)
	}
	if len(response.Errors) != 0 {
		code, _, _ := rbacNativeSelfReviewFailure(t, response)
		require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, code)
		return
	}
	require.Len(t, reviews, 1)
	if reviews[0] != nil {
		require.False(t, reviews[0].Status.Resolved.Allowed)
		require.Nil(t, reviews[0].Spec.TargetRef)
	}
}

func TestRBACNativeSelfAccessReviewMatchesEnforcement(t *testing.T) {
	rbacNativeSelfReviewMatchesEnforcement(t, "")
}

func TestRBACNativeSelfAccessReviewTrustedGroups(t *testing.T) {
	group := os.Getenv("RBAC_TEST_SELF_REVIEW_GROUP")
	if group == "" {
		t.Skip("set RBAC_TEST_SELF_REVIEW_GROUP to an existing owned actor's UserDir group; membership is not modified")
	}
	require.True(t, strings.HasPrefix(group, "system:group:"), "use the trusted canonical UserDir group name")
	rbacNativeSelfReviewMatchesEnforcement(t, group)
}

func rbacNativeSelfReviewMatchesEnforcement(t *testing.T, group string) {
	t.Helper()
	admin := ownedRBACNativeFixture(t)
	subject := os.Getenv("RBAC_TEST_SUBJECT")
	require.NotEmpty(t, subject, "a real, initially unprivileged owned UserDir subject is required")
	actor := admin
	actor.token = rbacNativeToken(t, os.Getenv("RBAC_TEST_ACTOR_TOKEN_FILE"))

	visibleName := uniqueName("self-review-visible")
	hiddenName := uniqueName("self-review-hidden")
	visible := admin.create(t, "Role", admin.manifest("Role", visibleName))
	hidden := admin.create(t, "Role", admin.manifest("Role", hiddenName))
	for _, api := range admin.apis {
		_, denied := actor.lookup(t, api, "Role", visibleName)
		rbacNativeErrorCode(t, denied, "FORBIDDEN")
	}

	readerName := uniqueName("self-review-reader")
	readerManifest := admin.manifest("Role", readerName)
	readerManifest["spec"] = map[string]any{"rules": []any{
		map[string]any{
			"resources": []string{"role"}, "verbs": []string{"read"},
			"resourceNames": []string{visibleName},
		},
	}}
	admin.create(t, "Role", readerManifest)
	bindingName := uniqueName("self-review-reader")
	bindingManifest := admin.manifest("RoleBinding", bindingName)
	bindingSubject := map[string]any{"kind": "User", "name": subject}
	if group != "" {
		bindingSubject = map[string]any{"kind": "Group", "name": group}
	}
	bindingManifest["spec"] = map[string]any{
		"roleRef":  map[string]any{"kind": "Role", "name": readerName},
		"subjects": []any{bindingSubject},
	}
	var bindingUID string
	defer admin.revokeBinding(t, "RoleBinding", bindingName, bindingManifest["spec"], &bindingUID)
	binding := admin.create(t, "RoleBinding", bindingManifest)
	bindingUID = binding.Metadata.UID

	createRoleName := uniqueName("self-review-create-context")
	createRoleManifest := admin.manifest("ClusterRole", createRoleName)
	createRoleManifest["spec"] = map[string]any{"rules": []any{
		map[string]any{
			"resources": []string{"namespace"}, "verbs": []string{"create"},
			"when": []any{map[string]any{"attribute": map[string]any{"attr": "tier", "op": "eq", "value": "USER"}}},
		},
		map[string]any{
			"resources": []string{"namespace"}, "verbs": []string{"read"},
			"resourceNames": []string{admin.namespace},
		},
		map[string]any{
			"resources": []string{"product"}, "verbs": []string{"create"},
			"when": []any{map[string]any{"attribute": map[string]any{"attr": "visibility", "op": "eq", "value": "public"}}},
		},
	}}
	admin.create(t, "ClusterRole", createRoleManifest)
	createBindingName := uniqueName("self-review-create-context")
	createBindingManifest := admin.manifest("ClusterRoleBinding", createBindingName)
	createBindingManifest["spec"] = map[string]any{
		"roleRef":  map[string]any{"kind": "ClusterRole", "name": createRoleName},
		"subjects": []any{map[string]any{"kind": "User", "name": subject}},
	}
	var createBindingUID string
	defer admin.revokeBinding(t, "ClusterRoleBinding", createBindingName, createBindingManifest["spec"], &createBindingUID)
	createBinding := admin.create(t, "ClusterRoleBinding", createBindingManifest)
	createBindingUID = createBinding.Metadata.UID

	for _, api := range admin.apis {
		rbacNativeEventually(t, func() bool {
			response := actor.query(t, api,
				`query($name:String!){namespace(by:{name:$name}){metadata{name}}}`,
				map[string]any{"name": admin.namespace})
			return len(response.Errors) == 0 && strings.Contains(string(response.Data), admin.namespace)
		}, "actor namespace read access must converge before reviewing an in-namespace create")
	}

	visibleReview := map[string]any{"spec": map[string]any{
		"action": "role.read",
		"target": map[string]any{"namespacePath": map[string]any{"namespace": admin.namespace, "name": visibleName}},
	}}
	for _, api := range admin.apis {
		idReview := map[string]any{"spec": map[string]any{
			"action": "role.read", "target": map[string]any{"id": visible.ID},
		}}
		gotSubject, reviews, response := rbacNativeSelfReview(t, actor, api, visibleReview, idReview)
		require.Empty(t, response.Errors)
		require.Equal(t, subject, gotSubject)
		require.Len(t, reviews, 2)
		require.NotNil(t, reviews[0])
		require.NotNil(t, reviews[1])
		require.Equal(t, reviews[0].Spec, reviews[1].Spec, "ID and path resolve to the same authoritative target")
		require.Equal(t, reviews[0].Status.Resolved, reviews[1].Status.Resolved, "both checks use the same capture")
		require.Equal(t, "authorization.gitstore.dev/v1beta1", reviews[0].APIVersion)
		require.Equal(t, "SelfSubjectAccessReview", reviews[0].Kind)
		require.Equal(t, subject, reviews[0].Spec.Principal.Subject)
		if group != "" {
			require.Contains(t, reviews[0].Spec.Principal.Groups, group)
		}
		require.Equal(t, "role.read", reviews[0].Spec.Action)
		require.True(t, reviews[0].Status.Resolved.Allowed)
		require.False(t, reviews[0].Status.Resolved.Hypothetical)
		require.NotNil(t, reviews[0].Spec.TargetRef)
		require.Equal(t, visibleName, reviews[0].Spec.TargetRef.Name)
		require.Equal(t, visible.Metadata.UID, reviews[0].Spec.TargetRef.UID)
		require.Equal(t, visible.Metadata.ResourceVersion, reviews[0].Spec.TargetRef.ResourceVersion)
		require.NotEmpty(t, reviews[0].Status.Resolved.CatalogDigest)
		require.NotEmpty(t, reviews[0].Status.Resolved.BuiltinDigest)
		require.Len(t, reviews[0].Status.Resolved.Revisions, 2)
		for _, revision := range reviews[0].Status.Resolved.Revisions {
			require.NotEmpty(t, revision.TierID)
			require.NotEmpty(t, revision.GitRevision)
			require.NotEmpty(t, revision.TierRevision)
		}
		require.Len(t, reviews[0].Status.Conditions, 1)
		require.Equal(t, "Evaluated", reviews[0].Status.Conditions[0].Type)
		require.Equal(t, "TRUE", reviews[0].Status.Conditions[0].Status)
		resource, read := actor.lookup(t, api, "Role", visibleName)
		require.Empty(t, read.Errors)
		require.Equal(t, visible.ID, resource.ID, "the self-review allow must match a real authorized read")

		arbitraryInput := map[string]any{"spec": map[string]any{
			"principal": map[string]any{"subject": subject},
			"action":    "role.read", "resourceRef": map[string]any{"id": visible.ID},
		}}
		rbacNativeErrorCode(t, actor.query(t, api, rbacNativeReviewQuery, map[string]any{"review": arbitraryInput}), "FORBIDDEN")
		hypotheticalInput := map[string]any{"spec": map[string]any{
			"principal": map[string]any{"subject": subject, "groups": []any{}},
			"action":    "role.read", "resourceRef": map[string]any{"id": visible.ID},
			"context": map[string]any{"visibility": "private"},
		}}
		hypothetical := admin.review(t, api, hypotheticalInput)
		require.True(t, hypothetical.Status.Hypothetical, "arbitrary reviews retain their hypothetical-input semantics")

		hiddenReview := map[string]any{"spec": map[string]any{
			"action": "role.read",
			"target": map[string]any{"namespacePath": map[string]any{"namespace": admin.namespace, "name": hiddenName}},
		}}
		_, hiddenItems, hiddenResponse := rbacNativeSelfReview(t, actor, api, hiddenReview)
		rbacNativeRequireNoSelfReviewTargetLeak(t, hiddenResponse, hiddenItems, hiddenName)
		missingName := uniqueName("self-review-absent")
		_, missingItems, missingResponse := rbacNativeSelfReview(t, actor, api, map[string]any{"spec": map[string]any{
			"action": "role.read",
			"target": map[string]any{"namespacePath": map[string]any{"namespace": admin.namespace, "name": missingName}},
		}})
		rbacNativeRequireNoSelfReviewTargetLeak(t, missingResponse, missingItems, missingName)
		hiddenCode, _, hiddenMessage := rbacNativeSelfReviewFailure(t, hiddenResponse)
		missingCode, _, missingMessage := rbacNativeSelfReviewFailure(t, missingResponse)
		require.Equal(t, hiddenCode, missingCode)
		require.Equal(t, hiddenMessage, missingMessage, "absent and inaccessible targets are indistinguishable")
		_, hiddenIDItems, hiddenIDResponse := rbacNativeSelfReview(t, actor, api, map[string]any{"spec": map[string]any{
			"action": "role.read", "target": map[string]any{"id": hidden.ID},
		}})
		rbacNativeRequireNoSelfReviewTargetLeak(t, hiddenIDResponse, hiddenIDItems, hiddenName)
		hiddenIDCode, _, hiddenIDMessage := rbacNativeSelfReviewFailure(t, hiddenIDResponse)
		require.Equal(t, hiddenCode, hiddenIDCode)
		require.Equal(t, hiddenMessage, hiddenIDMessage, "opaque IDs cannot bypass path disclosure checks")

		_, mixedItems, unsupported := rbacNativeSelfReview(t, actor, api, visibleReview, map[string]any{"spec": map[string]any{
			"action": "role.update", "target": map[string]any{"id": visible.ID},
		}})
		unsupportedCode, unsupportedReason, _ := rbacNativeSelfReviewFailure(t, unsupported)
		require.Equal(t, "UNSUPPORTED_CAPABILITY", unsupportedCode)
		require.Equal(t, "SELF_ACCESS_REVIEW_UNSUPPORTED", unsupportedReason)
		require.Len(t, mixedItems, 2)
		require.NotNil(t, mixedItems[0])
		require.True(t, mixedItems[0].Status.Resolved.Allowed)
		require.Nil(t, mixedItems[1], "unsupported is not a definitive policy denial")
		var indexed struct {
			Path []any `json:"path"`
		}
		require.NoError(t, json.Unmarshal(unsupported.Errors[0], &indexed))
		require.Equal(t, []any{"me", "selfAccessReviews", float64(1)}, indexed.Path)

		for _, override := range []map[string]any{
			{"subject": "system:admin"},
			{"groups": []string{"system:group:administrators"}},
		} {
			spec := map[string]any{"action": "role.read", "target": map[string]any{"id": visible.ID}, "principal": override}
			_, overrideItems, rejected := rbacNativeSelfReview(t, actor, api, map[string]any{"spec": spec})
			require.NotEmpty(t, rejected.Errors, "the self-review schema rejects caller identity overrides")
			require.Empty(t, overrideItems)
		}

		_, contextItems, contextResponse := rbacNativeSelfReview(t, actor, api, map[string]any{"spec": map[string]any{"action": "namespace.create"}})
		contextCode, contextReason, _ := rbacNativeSelfReviewFailure(t, contextResponse)
		if contextCode != "UNSUPPORTED_CAPABILITY" {
			t.Logf("namespace.create self-review GraphQL error: %s", contextResponse.Errors[0])
		}
		require.Equal(t, "UNSUPPORTED_CAPABILITY", contextCode, "GraphQL failure: %s", contextResponse.Errors[0])
		require.Equal(t, "REVIEW_CONTEXT_REQUIRED", contextReason)
		require.Len(t, contextItems, 1)
		require.Nil(t, contextItems[0], "unknown proposed tier must not yield a definitive create decision")
		productReview := map[string]any{"spec": map[string]any{
			"action": "product.create", "target": map[string]any{"inNamespace": map[string]any{"name": admin.namespace}},
		}}
		_, unconditionalItems, unconditionalResponse := rbacNativeSelfReview(t, admin, api, productReview)
		require.Empty(t, unconditionalResponse.Errors)
		require.Len(t, unconditionalItems, 1)
		require.NotNil(t, unconditionalItems[0])
		require.True(t, unconditionalItems[0].Status.Resolved.Allowed)
		_, productItems, productContext := rbacNativeSelfReview(t, actor, api, productReview)
		productCode, productReason, _ := rbacNativeSelfReviewFailure(t, productContext)
		require.Equal(t, "UNSUPPORTED_CAPABILITY", productCode, "unexpected product.create self-review reason: %s", productReason)
		require.Equal(t, "REVIEW_CONTEXT_REQUIRED", productReason)
		require.Len(t, productItems, 1)
		require.Nil(t, productItems[0], "a namespace context is not a proposed product payload")
	}

	t.Run("two-owned-namespaces", func(t *testing.T) {
		namespaceB := os.Getenv("RBAC_TEST_SELF_REVIEW_NAMESPACE_B")
		if namespaceB == "" {
			t.Skip("a second existing owned namespace is required; no namespace or UserDir state is created")
		}
		require.NotEqual(t, admin.namespace, namespaceB)
		second := admin
		second.namespace = namespaceB
		other := second.create(t, "Role", second.manifest("Role", visibleName))
		for _, api := range admin.apis {
			_, _, mixed := rbacNativeSelfReview(t, admin, api, visibleReview, map[string]any{"spec": map[string]any{
				"action": "role.read", "target": map[string]any{"id": other.ID},
			}})
			code, _, _ := rbacNativeSelfReviewFailure(t, mixed)
			require.Equal(t, "BAD_USER_INPUT", code, "two accessible namespace scopes cannot share a batch")
			var failure struct {
				Extensions struct {
					Reason string `json:"reason"`
				} `json:"extensions"`
			}
			require.NoError(t, json.Unmarshal(mixed.Errors[0], &failure))
			require.Equal(t, "MIXED_AUTHORIZATION_SCOPE", failure.Extensions.Reason)
			require.NotContains(t, string(mixed.Errors[0]), namespaceB)
			require.NotContains(t, string(mixed.Errors[0]), admin.namespace)
			otherActor := actor
			otherActor.namespace = namespaceB
			_, denied := otherActor.lookup(t, api, "Role", visibleName)
			rbacNativeErrorCode(t, denied, "FORBIDDEN")
			_, items, response := rbacNativeSelfReview(t, actor, api, map[string]any{"spec": map[string]any{
				"action": "role.read", "target": map[string]any{"id": other.ID},
			}})
			rbacNativeRequireNoSelfReviewTargetLeak(t, response, items, visibleName)
			_, items, response = rbacNativeSelfReview(t, actor, api, visibleReview)
			require.Empty(t, response.Errors)
			require.Len(t, items, 1)
			require.True(t, items[0].Status.Resolved.Allowed, "namespace A's grant cannot authorize the same name in B")
		}
	})

	admin.revokeBinding(t, "RoleBinding", bindingName, bindingManifest["spec"], &bindingUID)
	for _, api := range admin.apis {
		rbacNativeEventually(t, func() bool {
			_, denied := actor.lookup(t, api, "Role", visibleName)
			return graphqlErrorHasCode(denied.Errors, "FORBIDDEN")
		}, "the real operation must recheck authorization after the grant is revoked")
		_, reviews, response := rbacNativeSelfReview(t, actor, api, visibleReview)
		if len(response.Errors) == 0 {
			require.Len(t, reviews, 1)
			require.NotNil(t, reviews[0])
			require.False(t, reviews[0].Status.Resolved.Allowed, "a previous review cannot reserve permission after revocation")
		} else {
			code, _, _ := rbacNativeSelfReviewFailure(t, response)
			require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, code)
		}
	}

}

func TestRBACNativeSelfAccessReviewUnavailableOrUnsupportedProvider(t *testing.T) {
	expected := os.Getenv("RBAC_TEST_SELF_REVIEW_PROVIDER_ERROR")
	if expected == "" {
		t.Skip("requires an explicitly prepared owned unsupported/unavailable provider fixture; this test injects no faults")
	}
	require.Contains(t, []string{"UNSUPPORTED_CAPABILITY", "AUTHORIZATION_UNAVAILABLE"}, expected)
	admin := ownedRBACNativeFixture(t)
	id := os.Getenv("RBAC_TEST_SELF_REVIEW_PROVIDER_TARGET_ID")
	require.NotEmpty(t, id, "provide an existing ClusterRole ID recorded before the owned provider became unavailable")
	// Replicas are queried concurrently: an outage is only observable through
	// self-review until each replica's last provider proof expires.
	var replicas sync.WaitGroup
	defer replicas.Wait()
	for index, api := range admin.apis {
		replicas.Add(1)
		go func() {
			defer replicas.Done()
			t.Run(fmt.Sprintf("replica-%d", index), func(t *testing.T) {
				response := secretTestGraphQLWithContextBounded(t, t.Context(), api, admin.token, rbacNativeSelfReviewQuery,
					map[string]any{"reviews": []any{map[string]any{"spec": map[string]any{
						"action": "clusterRole.read", "target": map[string]any{"id": id},
					}}}}, 15*time.Second, nil, 1<<20)
				code, _, _ := rbacNativeSelfReviewFailure(t, response)
				require.Equal(t, expected, code)
				if expected == "AUTHORIZATION_UNAVAILABLE" {
					var failure struct {
						Extensions struct {
							Retryable bool `json:"retryable"`
						} `json:"extensions"`
					}
					require.NoError(t, json.Unmarshal(response.Errors[0], &failure))
					require.True(t, failure.Extensions.Retryable)
				}
				var result struct {
					Me *struct {
						Reviews []*rbacNativeSelfAccessReview `json:"selfAccessReviews"`
					} `json:"me"`
				}
				if len(response.Data) != 0 {
					require.NoError(t, json.Unmarshal(response.Data, &result))
				}
				if result.Me != nil {
					for _, review := range result.Me.Reviews {
						require.Nil(t, review, "provider failure must never fabricate an allow or policy denial")
					}
				}
			})
		}()
	}
}
