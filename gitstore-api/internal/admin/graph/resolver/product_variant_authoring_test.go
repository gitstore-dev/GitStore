// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const variantCreateMutation = `mutation($input: CreateProductVariantInput!) {
	result: createProductVariant(input: $input) { productVariant {
		id body spec { title sku inventory { managed } pricing { priceSet { prices { quantity { min } } } } }
	} }
}`

const variantUpdateMutation = `mutation($input: UpdateProductVariantInput!) {
	result: updateProductVariant(input: $input) { productVariant { id body spec { title sku } } }
}`

const variantDeleteMutation = `mutation($input: DeleteProductVariantInput!) {
	result: deleteProductVariant(input: $input) {
		outcome productVariant { id metadata { name namespace deletionTimestamp resourceVersion } }
	}
}`

func TestVariantLiveAuthoringPreservesOmissionAndForegroundDeletion(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root := env.mut.Resolver
	root.registry = auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "bearer"}
	input := variantInputEnvelope()
	input["metadata"] = map[string]any{"name": "live", "namespace": lifecycleNamespace}
	input["body"] = "Exact\n\nbody\n"
	spec := input["spec"].(map[string]any)
	spec["sku"] = " Assigned-01 "
	data, rejected := managedContractRequest(t, root, principal, variantCreateMutation, input)
	require.Empty(t, rejected)
	created := data["result"]["productVariant"].(map[string]any)
	id := created["id"].(string)
	require.Equal(t, "Exact\n\nbody\n", created["body"])
	require.Equal(t, " Assigned-01 ", created["spec"].(map[string]any)["sku"])
	require.Equal(t, false, created["spec"].(map[string]any)["inventory"].(map[string]any)["managed"])
	prices := created["spec"].(map[string]any)["pricing"].(map[string]any)["priceSet"].(map[string]any)["prices"].([]any)
	require.Equal(t, float64(0), prices[0].(map[string]any)["quantity"].(map[string]any)["min"])
	require.Equal(t, 1, env.git.commitCount())

	delete(input, "body")
	delete(spec, "sku")
	spec["title"] = "Updated live"
	data, rejected = managedContractRequest(t, root, principal, variantUpdateMutation, input)
	require.Empty(t, rejected)
	updated := data["result"]["productVariant"].(map[string]any)
	require.Equal(t, id, updated["id"])
	require.Equal(t, created["body"], updated["body"])
	require.Equal(t, created["spec"].(map[string]any)["sku"], updated["spec"].(map[string]any)["sku"])
	require.Equal(t, "Updated live", updated["spec"].(map[string]any)["title"])
	require.Equal(t, 2, env.git.commitCount())

	data, rejected = managedContractRequest(t, root, principal, variantDeleteMutation, map[string]any{"id": id})
	require.Empty(t, rejected)
	require.Equal(t, "TERMINATION_STARTED", data["result"]["outcome"])
	terminating := data["result"]["productVariant"].(map[string]any)
	require.Equal(t, id, terminating["id"])
	require.NotNil(t, terminating["metadata"].(map[string]any)["deletionTimestamp"])
	current, err := env.store.GetProductVariantByName(t.Context(), lifecycleNamespace, "live")
	require.NoError(t, err)
	require.NotNil(t, current.DeletionTimestamp)
	require.Equal(t, 2, env.git.commitCount())
	require.Len(t, env.git.deletes, 1)
	data, rejected = managedContractRequest(t, root, principal, variantDeleteMutation, map[string]any{"id": id})
	require.Empty(t, rejected)
	require.Equal(t, "ALREADY_TERMINATING", data["result"]["outcome"])
	require.Equal(t, 2, env.git.commitCount())
	require.Len(t, env.git.deletes, 1)
}

type denyVariantAuthoringAction struct {
	auth.AuthZProvider
	action string
}

func (p denyVariantAuthoringAction) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if action == p.action {
		return auth.Decision{Outcome: auth.OutcomeDeny}, nil
	}
	return p.AuthZProvider.Authorize(ctx, principal, action, resource)
}

func TestVariantLiveAuthoringDenialsDoNotWriteGit(t *testing.T) {
	for _, operation := range []string{"create", "update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			input := variantInputEnvelope()
			input["metadata"] = map[string]any{"name": "denied", "namespace": lifecycleNamespace}
			query := variantCreateMutation
			var variables any = input
			if operation != "create" {
				source, err := env.service.commitProductVariantManifest(t.Context(), variantManifestInput("denied"), "alice", true)
				require.NoError(t, err)
				query = variantUpdateMutation
				if operation == "delete" {
					query = variantDeleteMutation
					variables = map[string]any{"id": mustEncodeNodeID(nodeKindProductVariant, source.UID)}
				}

			}
			root := env.mut.Resolver
			root.registry = auth.NewProviderRegistry(nil, denyVariantAuthoringAction{
				AuthZProvider: testutil.NewAllowAllAuthZ(), action: "productVariant." + operation,
			}, nil)
			before := env.git.commitCount()
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "bearer"}, query, variables)
			require.NotEmpty(t, rejected)
			require.Equal(t, "FORBIDDEN", rejected[0].Extensions["code"])
			require.Equal(t, before, env.git.commitCount())
		})
	}
}

func TestVariantLiveAuthoringUnsupportedStorageDoesNotWriteGit(t *testing.T) {
	for _, instrumented := range []bool{false, true} {
		for _, operation := range []string{"create", "update", "delete"} {
			t.Run(fmt.Sprintf("%s/instrumented=%t", operation, instrumented), func(t *testing.T) {
				env := newCategoryLifecycleEnv(t)
				input := variantInputEnvelope()
				input["metadata"] = map[string]any{"name": "unsupported", "namespace": lifecycleNamespace}
				query := variantCreateMutation
				var variables any = input
				if operation != "create" {
					source, err := env.service.commitProductVariantManifest(t.Context(), variantManifestInput("unsupported"), "alice", true)
					require.NoError(t, err)
					query = variantUpdateMutation
					if operation == "delete" {
						query = variantDeleteMutation
						variables = map[string]any{"id": mustEncodeNodeID(nodeKindProductVariant, source.UID)}
					}
				}
				var unavailable datastore.Datastore = variantDeletionUnsupportedStore{env.store}
				if instrumented {
					unavailable = datastore.NewInstrumentedDatastore(unavailable, "unsupported", zap.NewNop())
				}
				env.service.store = unavailable
				root := env.mut.Resolver
				root.registry = auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
				before := env.git.commitCount()
				_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "bearer"}, query, variables)
				require.NotEmpty(t, rejected)
				require.Equal(t, before, env.git.commitCount())
				require.Empty(t, env.git.deletes)
				require.Equal(t, "FAILED_PRECONDITION", rejected[0].Extensions["code"])
			})
		}
	}
}

func TestVariantAuthoringDeletionResumesCommittedRemoval(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	source, err := env.service.commitProductVariantManifest(t.Context(), variantManifestInput("retry-delete"), "alice", true)
	require.NoError(t, err)
	env.service.committedAdmitter = failedVariantAdmitter{}
	result, started, err := env.service.deleteProductVariantManifest(t.Context(), source.UID, "alice")
	require.Error(t, err)
	require.Nil(t, result)
	require.False(t, started)
	var incomplete *admission.Error
	require.ErrorAs(t, err, &incomplete)
	require.Equal(t, admission.PhasePostReceive, incomplete.Phase)
	require.Len(t, env.git.deletes, 1)
	current, err := env.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current)

	env.service.committedAdmitter = env.catalog
	result, started, err = env.service.deleteProductVariantManifest(t.Context(), source.UID, "alice")
	require.NoError(t, err)
	require.True(t, started)
	require.Equal(t, source.UID, result.UID)
	require.NotNil(t, result.DeletionTimestamp)
	require.Len(t, env.git.deletes, 1, "retry must admit the existing removal without another Git write")
}

type wrongVariantDeletionUIDAdmitter struct {
	admission.CommittedManifestAdmitter
}

func (a wrongVariantDeletionUIDAdmitter) AdmitCommittedManifest(ctx context.Context, request admission.CommittedManifestRequest) (*admission.CommittedManifestResult, error) {
	request.ExpectedUID = "00000000-0000-0000-0000-000000000001"
	return a.CommittedManifestAdmitter.AdmitCommittedManifest(ctx, request)
}

func TestVariantAuthoringDeletionRequiresExactCommittedUID(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	source, err := env.service.commitProductVariantManifest(t.Context(), variantManifestInput("exact-delete"), "alice", true)
	require.NoError(t, err)
	env.service.committedAdmitter = wrongVariantDeletionUIDAdmitter{env.catalog}
	result, started, err := env.service.deleteProductVariantManifest(t.Context(), source.UID, "alice")
	require.Error(t, err)
	require.Nil(t, result)
	require.False(t, started)
	current, err := env.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current, "a committed removal cannot terminate a different incarnation")
	require.Len(t, env.git.deletes, 1)
}

func TestVariantLiveAuthoringRejectsProtectedInputsAndSourceSelectors(t *testing.T) {
	for _, field := range []string{"source", "status", "uid", "ownerReferences"} {
		t.Run(field, func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			root := env.mut.Resolver
			root.registry = auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
			input := variantInputEnvelope()
			input["metadata"] = map[string]any{"name": "protected", "namespace": lifecycleNamespace}
			switch field {
			case "source", "status":
				input[field] = map[string]any{}
			case "uid":
				input["metadata"].(map[string]any)[field] = "caller-identity"
			case "ownerReferences":
				input["metadata"].(map[string]any)[field] = []any{}
			}
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "bearer"}, variantCreateMutation, input)
			require.NotEmpty(t, rejected)
			require.Equal(t, "GRAPHQL_VALIDATION_FAILED", rejected[0].Extensions["code"])
			require.Zero(t, env.git.commitCount())
		})
	}
}

func TestVariantLiveDeletionRejectsRawAndForeignKindIDs(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(fmt.Sprintf("raw=%t", raw), func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			source, err := env.service.commitProductVariantManifest(t.Context(), variantManifestInput("identity"), "alice", true)
			require.NoError(t, err)
			root := env.mut.Resolver
			root.registry = auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
			id := mustEncodeNodeID(nodeKindProduct, source.UID)
			if raw {
				id = source.UID
			}
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "bearer"}, variantDeleteMutation, map[string]any{"id": id})
			require.NotEmpty(t, rejected)
			require.Empty(t, env.git.deletes)
			current, err := env.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, source, current)
		})
	}
}

func TestVariantLiveBodyNullClearsWithoutRemovingAssignedSKU(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root := env.mut.Resolver
	root.registry = auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
	input := variantInputEnvelope()
	input["metadata"] = map[string]any{"name": "clear-body", "namespace": lifecycleNamespace}
	input["body"] = "Original body"
	input["spec"].(map[string]any)["sku"] = "assigned"
	principal := &auth.Principal{Subject: "alice", AuthMethod: "bearer"}
	_, rejected := managedContractRequest(t, root, principal, variantCreateMutation, input)
	require.Empty(t, rejected)
	input["body"] = nil
	delete(input["spec"].(map[string]any), "sku")
	data, rejected := managedContractRequest(t, root, principal, variantUpdateMutation, input)
	require.Empty(t, rejected)
	updated := data["result"]["productVariant"].(map[string]any)
	require.Nil(t, updated["body"])
	require.Equal(t, "assigned", updated["spec"].(map[string]any)["sku"])
	input["spec"].(map[string]any)["sku"] = nil
	_, rejected = managedContractRequest(t, root, principal, variantUpdateMutation, input)
	require.NotEmpty(t, rejected)
	require.Equal(t, 2, env.git.commitCount(), "assigned SKU removal cannot move the Git ref")
}

func variantManifestInput(name string) productVariantManifestInput {
	return productVariantManifestInput{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		Metadata: &model.ObjectMetaInput{Name: name, Namespace: new(lifecycleNamespace)},
		Spec: &model.ProductVariantSpecInput{
			Title: "Variant", ProductRef: &model.CatalogObjectReferenceInput{Name: "parent"},
			Inventory: &model.InventoryDefinitionInput{},
			Pricing: &model.PricingDefinitionInput{PriceSet: &model.PriceSetInput{
				Name: "retail", Prices: []*model.PriceTemplateInput{{
					Name: "base", CurrencyCode: "USD", Amount: "0009.9900",
					Quantity: &model.QuantityDefinitionInput{}, Strategy: &model.StrategyDefinitionInput{Type: "Fixed"},
				}},
			}},
		},
	}
}

func TestVariantAuthoringCommitsAndAdmitsWithOmissionPreserved(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	input := variantManifestInput("offering")
	exact, body := " AbC-01 ", "Original\n\nbody\n"
	input.Spec.Sku, input.Body = graphql.OmittableOf(&exact), graphql.OmittableOf(&body)
	created, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
	require.NoError(t, err)
	require.Equal(t, exact, created.SKU)
	require.Equal(t, lifecycleSystemRepoID, created.RepositoryID)
	require.Equal(t, "variants/offering.md", created.SourcePath)
	require.Equal(t, env.git.heads[lifecycleSystemRepoID], created.GitCommitSHA)
	require.Equal(t, 1, env.git.commitCount())

	update := variantManifestInput("offering")
	update.Spec.Title = "Updated"
	updated, err := env.service.commitProductVariantManifest(t.Context(), update, "alice", false)
	require.NoError(t, err)
	require.Equal(t, created.UID, updated.UID)
	require.Equal(t, exact, updated.SKU)
	require.Greater(t, updated.Generation, created.Generation)
	content, err := env.git.ReadFileForRepo(t.Context(), updated.RepositoryID, updated.SourcePath, updated.GitCommitSHA)
	require.NoError(t, err)
	require.Equal(t, body, string(markdownBody(content)))
	repeated, err := env.service.commitProductVariantManifest(t.Context(), update, "alice", false)
	require.NoError(t, err)
	require.Equal(t, updated, repeated)
	require.Equal(t, 2, env.git.commitCount(), "an admitted identical update must not generate another commit")
}

func TestVariantAuthoringUpdatesRecordedRepositoryAndPath(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	input := variantManifestInput("external")
	spec, err := productVariantManifestSpec(input.Spec)
	require.NoError(t, err)
	content, err := renderProductVariantInput(map[string]any{
		"apiVersion": input.APIVersion, "kind": input.Kind,
		"metadata": map[string]any{"name": input.Metadata.Name, "namespace": lifecycleNamespace},
		"spec":     spec,
	}, "", []byte("External body\n"), input.Spec.Sku, input.Body, false)
	require.NoError(t, err)
	path := "nested/catalog/offering.md"
	sha := env.git.write(lifecycleCatalogRepo, path, content)
	_, err = env.catalog.AdmitCommittedManifest(t.Context(), admission.CommittedManifestRequest{
		RepositoryID: lifecycleCatalogRepo, Namespace: lifecycleNamespace, ActorSubject: "alice",
		CommitSHA: sha, RefName: "refs/heads/main", Path: path, Content: content, Operation: admission.OperationCreate,
	})
	require.NoError(t, err)
	input.Spec.Title = "Updated external"
	updated, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", false)
	require.NoError(t, err)
	require.Equal(t, lifecycleCatalogRepo, updated.RepositoryID)
	require.Equal(t, path, updated.SourcePath)
	require.Empty(t, env.git.heads[lifecycleSystemRepoID])
	source, err := env.git.ReadFileForRepo(t.Context(), lifecycleCatalogRepo, path, updated.GitCommitSHA)
	require.NoError(t, err)
	require.Equal(t, "External body\n", string(markdownBody(source)))
}

type failedVariantAdmitter struct {
	admission.CommittedManifestAdmitter
}

func (failedVariantAdmitter) AdmitCommittedManifest(context.Context, admission.CommittedManifestRequest) (*admission.CommittedManifestResult, error) {
	return nil, errors.New("lost admission response")
}

type variantAuthoringProjectionStore struct {
	datastore.Datastore
	projected bool
	fault     func(*datastore.ProductVariant) *datastore.ProductVariant
}

func (s *variantAuthoringProjectionStore) GetProductVariantByName(ctx context.Context, namespace, name string) (*datastore.ProductVariant, error) {
	record, err := s.Datastore.GetProductVariantByName(ctx, namespace, name)
	if err != nil || !s.projected || s.fault == nil {
		return record, err
	}
	copy := *record
	return s.fault(&copy), nil
}

type variantProjectedAdmitter struct {
	admission.CommittedManifestAdmitter
	store  *variantAuthoringProjectionStore
	change func(*admission.CommittedManifestResult) *admission.CommittedManifestResult
}

func (a variantProjectedAdmitter) AdmitCommittedManifest(ctx context.Context, request admission.CommittedManifestRequest) (*admission.CommittedManifestResult, error) {
	result, err := a.CommittedManifestAdmitter.AdmitCommittedManifest(ctx, request)
	if err == nil {
		a.store.projected = true
		if a.change != nil {
			result = a.change(result)
		}
	}
	return result, err
}

func TestVariantAuthoringRefusesIncoherentCommittedResult(t *testing.T) {
	for _, mode := range []string{"nil", "kind", "namespace", "name", "commit", "noop-commit"} {
		t.Run(mode, func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			store := &variantAuthoringProjectionStore{Datastore: env.store}
			env.service.committedAdmitter = variantProjectedAdmitter{
				CommittedManifestAdmitter: env.catalog, store: store,
				change: func(result *admission.CommittedManifestResult) *admission.CommittedManifestResult {
					switch mode {
					case "nil":
						return nil
					case "kind":
						result.Kind = "Product"
					case "namespace":
						result.Namespace = "other"
					case "name":
						result.Name = "other"
					case "commit", "noop-commit":
						result.CommitSHA = "other-commit"
						result.NoOp = mode == "noop-commit"
					}
					return result
				},
			}
			input := variantManifestInput("result")
			returned, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
			require.Error(t, err)
			require.Nil(t, returned)
			var incomplete *admission.Error
			require.ErrorAs(t, err, &incomplete)
			require.Equal(t, admission.PhasePostReceive, incomplete.Phase)
			require.Equal(t, env.git.heads[lifecycleSystemRepoID], incomplete.CommitSHA)
			require.Equal(t, 1, env.git.commitCount())
			accepted, err := env.store.GetProductVariantByName(t.Context(), lifecycleNamespace, input.Metadata.Name)
			require.NoError(t, err)
			require.Equal(t, env.git.heads[lifecycleSystemRepoID], accepted.GitCommitSHA)
			env.service.committedAdmitter = env.catalog
			retried, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", false)
			require.NoError(t, err)
			require.Equal(t, accepted, retried)
			require.Equal(t, 1, env.git.commitCount())
		})
	}
}

func TestVariantAuthoringRefusesIncoherentPostCommitProjection(t *testing.T) {
	for _, fault := range []struct {
		name   string
		change func(*datastore.ProductVariant) *datastore.ProductVariant
	}{
		{"nil successful lookup", func(*datastore.ProductVariant) *datastore.ProductVariant { return nil }},
		{"foreign namespace", func(record *datastore.ProductVariant) *datastore.ProductVariant {
			record.Namespace = "other"
			return record
		}},
		{"foreign name", func(record *datastore.ProductVariant) *datastore.ProductVariant {
			record.Name = "other"
			return record
		}},
		{"missing UID", func(record *datastore.ProductVariant) *datastore.ProductVariant {
			record.UID = ""
			return record
		}},
		{"missing version", func(record *datastore.ProductVariant) *datastore.ProductVariant {
			record.ResourceVersion = ""
			return record
		}},
	} {
		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replay=%t", fault.name, replay), func(t *testing.T) {
				env := newCategoryLifecycleEnv(t)
				input := variantManifestInput("projected")
				if replay {
					_, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
					require.NoError(t, err)
				}
				store := &variantAuthoringProjectionStore{Datastore: env.store, fault: fault.change}
				env.service.store = store
				env.service.committedAdmitter = variantProjectedAdmitter{CommittedManifestAdmitter: env.catalog, store: store}
				var returned *datastore.ProductVariant
				var err error
				require.NotPanics(t, func() {
					returned, err = env.service.commitProductVariantManifest(t.Context(), input, "alice", !replay)
				})
				require.Error(t, err)
				require.Nil(t, returned)
				var incomplete *admission.Error
				require.ErrorAs(t, err, &incomplete)
				require.Equal(t, admission.PhasePostReceive, incomplete.Phase)
				require.Equal(t, env.git.heads[lifecycleSystemRepoID], incomplete.CommitSHA)
				require.Equal(t, 1, env.git.commitCount())
				accepted, err := env.store.GetProductVariantByName(t.Context(), lifecycleNamespace, input.Metadata.Name)
				require.NoError(t, err)
				require.Equal(t, env.git.heads[lifecycleSystemRepoID], accepted.GitCommitSHA)
				content, err := env.git.ReadFileForRepo(t.Context(), accepted.RepositoryID, accepted.SourcePath, accepted.GitCommitSHA)
				require.NoError(t, err)
				require.NotEmpty(t, content, "an uncertain post-commit read cannot discard accepted Git")
				store.fault = nil
				retried, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", false)
				require.NoError(t, err)
				require.Equal(t, accepted, retried)
				require.Equal(t, 1, env.git.commitCount(), "retry must reuse the accepted commit")
			})
		}
	}
}

func TestVariantAuthoringRetriesCommittedButUnadmittedCreation(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	input := variantManifestInput("retry")
	env.service.committedAdmitter = failedVariantAdmitter{}
	_, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
	require.Error(t, err)
	require.Equal(t, 1, env.git.commitCount())
	_, err = env.store.GetProductVariantByName(t.Context(), lifecycleNamespace, "retry")
	require.ErrorIs(t, err, datastore.ErrNotFound)
	env.service.committedAdmitter = env.catalog
	created, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
	require.NoError(t, err)
	require.Equal(t, env.git.heads[lifecycleSystemRepoID], created.GitCommitSHA)
	require.Equal(t, 1, env.git.commitCount(), "retry must admit retained committed bytes without rewriting Git")
}

func TestVariantAuthoringRejectsInvalidAmountBeforeGit(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	input := variantManifestInput("invalid")
	input.Spec.Pricing.PriceSet.Prices[0].Amount = "9e1"
	_, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
	require.Error(t, err)
	require.Zero(t, env.git.commitCount())
}

func TestVariantAuthoringRefusalsDoNotRewriteGit(t *testing.T) {
	for _, mode := range []string{"duplicate", "clear-sku", "terminating", "source-path", "ref", "missing-manifest", "runtime"} {
		t.Run(mode, func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			input := variantManifestInput("guarded")
			sku := "assigned"
			input.Spec.Sku = graphql.OmittableOf(&sku)
			created, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
			require.NoError(t, err)
			create := false
			switch mode {
			case "duplicate":
				create = true
			case "clear-sku":
				input.Spec.Sku = graphql.OmittableOf[*string](nil)
			case "terminating", "source-path", "ref":
				version := created.ResourceVersion
				switch mode {
				case "terminating":
					now := time.Now().UTC()
					created.DeletionTimestamp = &now
				case "source-path":
					created.SourcePath = ""
				case "ref":
					created.GitRef = "refs/heads/other"
				}
				datastore.AdvanceProductVariantSystemVersion(created)
				require.NoError(t, env.store.UpdateProductVariant(t.Context(), created, version))
			case "missing-manifest":
				env.git.write(created.RepositoryID, created.SourcePath, nil)
			case "runtime":
				env.service.manifestValidator = nil
			}
			before := env.git.commitCount()
			_, err = env.service.commitProductVariantManifest(t.Context(), input, "alice", create)
			require.Error(t, err)
			require.Equal(t, before, env.git.commitCount())
		})
	}
}

type variantSKUFailureStore struct {
	datastore.Datastore
	missingResult bool
}

func (s variantSKUFailureStore) GetProductVariantBySKU(context.Context, string, string) (*datastore.ProductVariant, error) {
	if s.missingResult {
		return nil, nil
	}
	return nil, errors.New("SKU lookup unavailable")
}

func TestVariantAuthoringSKULookupFailureCannotAcknowledgeAdmission(t *testing.T) {
	for _, missingResult := range []bool{false, true} {
		t.Run(fmt.Sprint(missingResult), func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			env.service.committedAdmitter = newLifecycleCatalogFixture(t, cataloggrpc.ServerDeps{
				Store:     variantSKUFailureStore{Datastore: env.store, missingResult: missingResult},
				GitReader: env.git, Logger: zap.NewNop(),
			})
			input := variantManifestInput("lookup")
			sku := "unique"
			input.Spec.Sku = graphql.OmittableOf(&sku)
			_, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
			require.Error(t, err)
			require.Equal(t, 1, env.git.commitCount(), "committed Git must be retained when admission is incomplete")
			_, err = env.store.GetProductVariantByName(t.Context(), lifecycleNamespace, input.Metadata.Name)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			env.service.committedAdmitter = env.catalog
			_, err = env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
			require.NoError(t, err)
			require.Equal(t, 1, env.git.commitCount(), "retry must converge the existing commit")
		})
	}
}

func TestVariantAuthoringDuplicateSKUIsExplicitRejection(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	input := variantManifestInput("first")
	sku := "unique"
	input.Spec.Sku = graphql.OmittableOf(&sku)
	first, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
	require.NoError(t, err)
	before := env.git.commitCount()
	input.Metadata.Name = "second"
	_, err = env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
	var rejected *admission.Error
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, "SKU_CONFLICT", rejected.Reason())
	require.Equal(t, admission.PhasePreReceive, rejected.Phase)
	require.Empty(t, rejected.CommitSHA)
	require.Equal(t, before, env.git.commitCount(), "known SKU conflicts must not advance Git")
	owner, err := env.store.GetProductVariantBySKU(t.Context(), lifecycleNamespace, sku)
	require.NoError(t, err)
	require.Equal(t, first.UID, owner.UID)
	_, err = env.store.GetProductVariantByName(t.Context(), lifecycleNamespace, "second")
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

type variantHeadRaceWriter struct {
	*memGit
	path, conflict string
}

func (w *variantHeadRaceWriter) ResolveRefForRepo(ctx context.Context, repositoryID, ref string) (string, error) {
	if w.conflict != "" {
		w.write(repositoryID, w.path, []byte(w.conflict))
		w.conflict = ""
	}
	return w.memGit.ResolveRefForRepo(ctx, repositoryID, ref)
}

func TestVariantAuthoringNoOpRechecksResolvedHead(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	input := variantManifestInput("noop")
	created, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
	require.NoError(t, err)
	content, err := env.git.ReadFileForRepo(t.Context(), created.RepositoryID, created.SourcePath, created.GitCommitSHA)
	require.NoError(t, err)
	env.service.gitWriter = &variantHeadRaceWriter{memGit: env.git, path: created.SourcePath,
		conflict: string(append(bytes.Clone(content), []byte("Concurrent body\n")...))}
	_, err = env.service.commitProductVariantManifest(t.Context(), input, "alice", false)
	require.Error(t, err)
	current, err := env.store.GetProductVariant(t.Context(), created.UID)
	require.NoError(t, err)
	require.Equal(t, created, current, "a no-op cannot attribute unrelated current HEAD bytes to the submitted source")
	require.Equal(t, 1, env.git.commitCount(), "the no-op must not issue another commit")
}
