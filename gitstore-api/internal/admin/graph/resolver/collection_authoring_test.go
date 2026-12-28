// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

const collectionFields = `id body
	metadata { name namespace resourceVersion generation revision }
	spec {
		title
		selector { matchLabels matchExpressions { key operator values } }
		targetRef { apiVersion kind }
	}`

const collectionCreateMutation = `mutation($input: CreateCollectionInput!) {
	result: createCollection(input: $input) { collection { ` + collectionFields + ` } }
}`

const collectionUpdateMutation = `mutation($input: UpdateCollectionInput!) {
	result: updateCollection(input: $input) { collection { ` + collectionFields + ` } }
}`

func collectionInputEnvelope(name string) map[string]any {
	return map[string]any{
		"apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "Collection",
		"metadata": map[string]any{"name": name, "namespace": lifecycleNamespace},
		"spec": map[string]any{
			"title": "Gold",
			"selector": map[string]any{
				"matchLabels":      map[string]any{"tier": "gold"},
				"matchExpressions": []any{map[string]any{"key": "region", "operator": "NOT_IN", "values": []any{"eu"}}},
			},
			"targetRef": map[string]any{"apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "Product"},
		},
	}
}

func validCollectionManifest(name string) collectionManifestInput {
	return collectionManifestInput{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Collection",
		Metadata: &model.ObjectMetaInput{Name: name, Namespace: new(lifecycleNamespace)},
		Spec:     &model.CollectionSpecInput{Title: "Gold"},
	}
}

func collectionRoot(env *categoryLifecycleEnv) (*Resolver, *auth.Principal) {
	root := env.mut.Resolver
	root.registry = auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
	return root, &auth.Principal{Subject: "alice", AuthMethod: "bearer"}
}

func requireRejectedCode(t *testing.T, rejected gqlerror.List, code string) {
	t.Helper()
	require.NotEmpty(t, rejected)
	require.Equal(t, code, rejected[0].Extensions["code"], rejected[0].Message)
}

func TestCollectionAuthoringRoundTripsTargetAndPreservesOmission(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root, principal := collectionRoot(env)
	input := collectionInputEnvelope("gold")
	input["body"] = "Exact\n\nbody\n"

	data, rejected := managedContractRequest(t, root, principal, collectionCreateMutation, input)
	require.Empty(t, rejected)
	created := data["result"]["collection"].(map[string]any)
	id := created["id"].(string)
	require.Equal(t, "Exact\n\nbody\n", created["body"])
	spec := created["spec"].(map[string]any)
	require.Equal(t, map[string]any{"apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "Product"}, spec["targetRef"])
	require.Equal(t, map[string]any{"tier": "gold"}, spec["selector"].(map[string]any)["matchLabels"])
	require.Equal(t, 1, env.git.commitCount())

	// The Git manifest is the authored source of truth and carries the
	// type-only declaration, nothing else.
	stored, err := env.store.GetCollectionByName(t.Context(), lifecycleNamespace, "gold")
	require.NoError(t, err)
	manifest, err := env.git.ReadFileForRepo(t.Context(), stored.RepositoryID, stored.SourcePath, "refs/heads/main")
	require.NoError(t, err)
	authored, _, err := validate.NewParser().ParseResource(strings.NewReader(string(manifest)))
	require.NoError(t, err)
	require.Equal(t, &catalog.CollectionTargetType{APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product"}, authored.Collection.Spec.TargetRef)
	require.Equal(t, "collections/gold.md", stored.SourcePath)

	// Update: omitted body is preserved, an explicit declaration survives.
	delete(input, "body")
	input["spec"].(map[string]any)["title"] = "Gold v2"
	data, rejected = managedContractRequest(t, root, principal, collectionUpdateMutation, input)
	require.Empty(t, rejected)
	updated := data["result"]["collection"].(map[string]any)
	require.Equal(t, id, updated["id"])
	require.Equal(t, "Exact\n\nbody\n", updated["body"])
	require.Equal(t, "Gold v2", updated["spec"].(map[string]any)["title"])
	require.Equal(t, spec["targetRef"], updated["spec"].(map[string]any)["targetRef"])
	require.Equal(t, 2, env.git.commitCount())
	after, err := env.store.GetCollectionByName(t.Context(), lifecycleNamespace, "gold")
	require.NoError(t, err)
	require.Equal(t, stored.UID, after.UID)
	require.Equal(t, stored.SourcePath, after.SourcePath, "update keeps admitted provenance")
	require.Greater(t, after.Generation, stored.Generation)

	// An explicit empty body clears it; omitting targetRef is an authored removal.
	input["body"] = ""
	delete(input["spec"].(map[string]any), "targetRef")
	data, rejected = managedContractRequest(t, root, principal, collectionUpdateMutation, input)
	require.Empty(t, rejected)
	cleared := data["result"]["collection"].(map[string]any)
	require.Empty(t, cleared["body"])
	require.Nil(t, cleared["spec"].(map[string]any)["targetRef"])
}

func TestCollectionAuthoringRejectsInvalidInputWithoutWritingGit(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"unsupported kind": func(in map[string]any) {
			in["spec"].(map[string]any)["targetRef"] = map[string]any{"kind": "CategoryTaxonomy"}
		},
		"unsupported apiVersion": func(in map[string]any) {
			in["spec"].(map[string]any)["targetRef"] = map[string]any{"apiVersion": "v1", "kind": "Product"}
		},
		"wrong envelope kind":   func(in map[string]any) { in["kind"] = "Product" },
		"wrong namespace scope": func(in map[string]any) { in["metadata"].(map[string]any)["namespace"] = nil },
	} {
		t.Run(name, func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			root, principal := collectionRoot(env)
			input := collectionInputEnvelope("bad")
			mutate(input)
			_, rejected := managedContractRequest(t, root, principal, collectionCreateMutation, input)
			require.NotEmpty(t, rejected)
			require.Zero(t, env.git.commitCount())
			_, err := env.store.GetCollectionByName(t.Context(), lifecycleNamespace, "bad")
			require.Error(t, err)
		})
	}
}

func TestCollectionAuthoringCreateAndUpdateExistence(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root, principal := collectionRoot(env)
	_, rejected := managedContractRequest(t, root, principal, collectionUpdateMutation, collectionInputEnvelope("absent"))
	requireRejectedCode(t, rejected, "NOT_FOUND")
	require.Zero(t, env.git.commitCount())

	_, rejected = managedContractRequest(t, root, principal, collectionCreateMutation, collectionInputEnvelope("dup"))
	require.Empty(t, rejected)
	_, rejected = managedContractRequest(t, root, principal, collectionCreateMutation, collectionInputEnvelope("dup"))
	requireRejectedCode(t, rejected, "ALREADY_EXISTS")
	require.Equal(t, 1, env.git.commitCount())
}

func TestCollectionAuthoringResourceVersionPrecondition(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root, principal := collectionRoot(env)
	input := collectionInputEnvelope("guarded")
	input["metadata"].(map[string]any)["resourceVersion"] = "1"
	_, rejected := managedContractRequest(t, root, principal, collectionCreateMutation, input)
	require.NotEmpty(t, rejected, "create has no prior version to guard")
	require.Zero(t, env.git.commitCount())

	delete(input["metadata"].(map[string]any), "resourceVersion")
	data, rejected := managedContractRequest(t, root, principal, collectionCreateMutation, input)
	require.Empty(t, rejected)
	current := data["result"]["collection"].(map[string]any)["metadata"].(map[string]any)["resourceVersion"].(string)

	input["metadata"].(map[string]any)["resourceVersion"] = current + "-stale"
	input["spec"].(map[string]any)["title"] = "Stale write"
	_, rejected = managedContractRequest(t, root, principal, collectionUpdateMutation, input)
	requireRejectedCode(t, rejected, "CONFLICT")
	require.Equal(t, 1, env.git.commitCount(), "a stale precondition must not reach Git")

	input["metadata"].(map[string]any)["resourceVersion"] = current
	_, rejected = managedContractRequest(t, root, principal, collectionUpdateMutation, input)
	require.Empty(t, rejected)
	require.Equal(t, 2, env.git.commitCount())
}

func TestCollectionAuthoringCompareAndSetAgainstConcurrentWriters(t *testing.T) {
	t.Run("unrelated head movement is retried", func(t *testing.T) {
		env := newCategoryLifecycleEnv(t)
		root, principal := collectionRoot(env)
		env.git.write(lifecycleSystemRepoID, "unrelated.md", []byte("seed")) // a born ref is guarded by its head
		moved := false
		env.git.beforeConditionalCommit = func(repositoryID string) {
			if !moved {
				moved = true
				env.git.write(repositoryID, "unrelated.md", []byte("other"))
			}
		}
		_, rejected := managedContractRequest(t, root, principal, collectionCreateMutation, collectionInputEnvelope("retry"))
		require.Empty(t, rejected)
		require.Equal(t, 1, env.git.commitCount())
	})
	t.Run("persistent contention reports a conflict", func(t *testing.T) {
		env := newCategoryLifecycleEnv(t)
		root, principal := collectionRoot(env)
		env.git.write(lifecycleSystemRepoID, "unrelated.md", []byte("seed"))
		env.git.beforeConditionalCommit = func(repositoryID string) {
			env.git.write(repositoryID, "unrelated.md", []byte(strings.Repeat("x", env.git.seq+1)))
		}
		_, rejected := managedContractRequest(t, root, principal, collectionCreateMutation, collectionInputEnvelope("contended"))
		requireRejectedCode(t, rejected, "CONFLICT")
		require.Zero(t, env.git.commitCount())
		_, err := env.store.GetCollectionByName(t.Context(), lifecycleNamespace, "contended")
		require.Error(t, err)
	})
	t.Run("a superseding commit is never reported as this request's revision", func(t *testing.T) {
		env := newCategoryLifecycleEnv(t)
		root, principal := collectionRoot(env)
		_, rejected := managedContractRequest(t, root, principal, collectionCreateMutation, collectionInputEnvelope("race"))
		require.Empty(t, rejected)
		stored, err := env.store.GetCollectionByName(t.Context(), lifecycleNamespace, "race")
		require.NoError(t, err)
		raced := false
		env.git.afterWrite = func(repositoryID string) {
			if !raced {
				raced = true
				env.git.write(repositoryID, stored.SourcePath, []byte("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Collection\nmetadata:\n  name: race\n  namespace: "+lifecycleNamespace+"\nspec:\n  title: Other writer\n---\n"))
			}
		}
		input := collectionInputEnvelope("race")
		input["spec"].(map[string]any)["title"] = "Mine"
		_, rejected = managedContractRequest(t, root, principal, collectionUpdateMutation, input)
		requireRejectedCode(t, rejected, "CONFLICT")
	})
}

func TestCollectionAuthoringDenialsDoNotWriteGit(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			query := collectionCreateMutation
			if operation == "update" {
				_, err := env.service.commitCollectionManifest(t.Context(), validCollectionManifest("denied"), "alice", true)
				require.NoError(t, err)
				query = collectionUpdateMutation
			}
			root := env.mut.Resolver
			root.registry = auth.NewProviderRegistry(nil, denyVariantAuthoringAction{
				AuthZProvider: testutil.NewAllowAllAuthZ(), action: "collection." + operation,
			}, nil)
			before := env.git.commitCount()
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "bearer"}, query, collectionInputEnvelope("denied"))
			requireRejectedCode(t, rejected, "FORBIDDEN")
			require.Equal(t, before, env.git.commitCount())
		})
	}
}

func TestCollectionSpecConversionExposesTargetType(t *testing.T) {
	encode := func(spec catalog.CollectionSpec) *datastore.Collection {
		raw, err := json.Marshal(spec)
		require.NoError(t, err)
		return &datastore.Collection{UID: "00000000-0000-4000-8000-000000000001", Name: "c", Namespace: "acme", Spec: raw}
	}
	withType := DatastoreCollectionToGraphQL(encode(catalog.CollectionSpec{
		Title:     "Gold",
		TargetRef: &catalog.CollectionTargetType{APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product"},
		Selector:  &catalog.LabelSelector{MatchLabels: map[string]string{"tier": "gold"}},
	}))
	require.NotNil(t, withType.Spec.TargetRef)
	require.Equal(t, "Product", withType.Spec.TargetRef.Kind)
	require.Equal(t, "catalog.gitstore.dev/v1beta1", *withType.Spec.TargetRef.APIVersion)
	require.NotNil(t, withType.Spec.Selector, "the type declaration coexists with the selector")

	kindOnly := DatastoreCollectionToGraphQL(encode(catalog.CollectionSpec{Title: "Gold", TargetRef: &catalog.CollectionTargetType{Kind: "Product"}}))
	require.Nil(t, kindOnly.Spec.TargetRef.APIVersion, "an omitted apiVersion stays omitted, not empty")

	omitted := DatastoreCollectionToGraphQL(encode(catalog.CollectionSpec{Title: "Gold"}))
	require.Nil(t, omitted.Spec.TargetRef, "omission is preserved; Product is implied, not materialized")
}
