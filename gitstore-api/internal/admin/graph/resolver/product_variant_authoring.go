// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admissionreport"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type productVariantManifestInput struct {
	APIVersion, Kind string
	Metadata         *model.ObjectMetaInput
	Spec             *model.ProductVariantSpecInput
	Body             graphql.Omittable[*string]
}

// Desired state is committed only through Git.
func (s *Service) commitProductVariantManifest(ctx context.Context, input productVariantManifestInput, caller string, create bool) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateMetadataScope("ProductVariant", input.Metadata); err != nil {
		return nil, err
	}
	metadata := input.Metadata
	if metadata == nil || metadata.Name == "" || input.Spec == nil ||
		input.APIVersion != "catalog.gitstore.dev/v1beta1" || input.Kind != "ProductVariant" {
		return nil, admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{{
			Reason: "INVALID_ENVELOPE", Message: "ProductVariant apiVersion/kind, metadata.name/namespace and spec are required", Level: admission.LevelFailure,
		}})
	}
	if s.gitWriter == nil || s.committedAdmitter == nil || s.manifestValidator == nil {
		return nil, fmt.Errorf("ProductVariant admission runtime is unavailable")
	}
	spec, err := productVariantManifestSpec(input.Spec)
	if err != nil {
		return nil, admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{{
			Reason: "INVALID_SPEC", Message: err.Error(), Level: admission.LevelFailure,
		}})
	}
	labels, err := stringMap(metadata.Labels)
	if err != nil {
		return nil, err
	}
	annotations, err := stringMap(metadata.Annotations)
	if err != nil {
		return nil, err
	}
	namespace := namespaceValue(metadata.Namespace)
	existing, lookupErr := s.store.GetProductVariantByName(ctx, namespace, metadata.Name)
	switch {
	case lookupErr == nil && existing == nil:
		return nil, fmt.Errorf("look up ProductVariant: missing lookup result")
	case lookupErr != nil && !errors.Is(lookupErr, datastore.ErrNotFound):
		return nil, fmt.Errorf("look up ProductVariant: %w", lookupErr)
	case create && lookupErr == nil:
		return nil, admission.NewError(admission.CodeAlreadyExists, "PRODUCT_VARIANT_ALREADY_EXISTS", "ProductVariant already exists")
	case !create && lookupErr != nil:
		return nil, admission.NewError(admission.CodeNotFound, "PRODUCT_VARIANT_NOT_FOUND", "ProductVariant not found")
	}
	const ref = "refs/heads/main"
	repositoryID, path, priorSKU := "", fmt.Sprintf("variants/%s.md", metadata.Name), ""
	if create {
		mapping, err := s.store.LookupRepository(ctx, namespace, SystemRepositoryName)
		if err != nil {
			return nil, fmt.Errorf("look up namespace system repository: %w", err)
		}
		if mapping == nil {
			return nil, fmt.Errorf("look up namespace system repository: missing lookup result")
		}
		datastore.NormalizeNamespaceMappingContract(mapping)
		repositoryID = mapping.RepositoryID
	} else {
		if existing.DeletionTimestamp != nil {
			return nil, admission.NewError(admission.CodeFailedPrecondition, "PRODUCT_VARIANT_TERMINATING", "ProductVariant is terminating")
		}
		if existing.GitRef != "" && existing.GitRef != ref {
			return nil, admission.NewError(admission.CodeFailedPrecondition, "PROVENANCE_UNAVAILABLE", "ProductVariant was not authored from the default branch")
		}
		if err := guardOwnerAnnotationUnchanged(existing.Annotations, annotations); err != nil {
			return nil, admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{{
				Reason: "IMMUTABLE_OWNER", Message: err.Error(), Level: admission.LevelFailure, Field: "metadata.annotations", File: existing.SourcePath,
			}})
		}
		repositoryID, path, priorSKU = existing.RepositoryID, existing.SourcePath, existing.SKU
	}
	if repositoryID == "" || path == "" {
		return nil, admission.NewError(admission.CodeFailedPrecondition, "PROVENANCE_UNAVAILABLE", "ProductVariant source repository/path is unavailable")
	}
	current, err := s.readManifestForWrite(ctx, repositoryID, path, ref, create)
	if err != nil {
		return nil, fmt.Errorf("read current ProductVariant manifest: %w", err)
	}
	if !create && current == nil {
		return nil, admission.NewError(admission.CodeFailedPrecondition, "PROVENANCE_UNAVAILABLE", "admitted ProductVariant manifest is absent")
	}
	content, err := renderProductVariantInput(map[string]any{
		"apiVersion": input.APIVersion, "kind": input.Kind,
		"metadata": map[string]any{"name": metadata.Name, "namespace": namespace, "labels": labels, "annotations": annotations},
		"spec":     spec,
	}, priorSKU, markdownBody(current), input.Spec.Sku, input.Body, create)
	if err != nil {
		return nil, err
	}
	verb, operation := "Update", admission.OperationUpdate
	if create {
		verb, operation = "Create", admission.OperationCreate
	}
	sha := ""
	if current != nil && bytes.Equal(current, content) {
		sha, err = s.gitWriter.ResolveRefForRepo(ctx, repositoryID, ref)
		if err != nil {
			return nil, fmt.Errorf("resolve ProductVariant repository head: %w", err)
		}
		resolved, err := s.gitWriter.ReadFileForRepo(ctx, repositoryID, path, sha)
		if err != nil {
			return nil, fmt.Errorf("read ProductVariant manifest at resolved commit: %w", err)
		}
		if !bytes.Equal(resolved, content) {
			return nil, committedAdmissionError(admission.ErrCommittedManifestSuperseded, sha, "ProductVariant")
		}
	} else {
		diagnostics, err := s.manifestValidator.ValidateManifest(ctx, admission.ManifestValidationRequest{
			RepositoryID: repositoryID, Path: path, OldContent: current, NewContent: content,
		})
		if err != nil {
			return nil, fmt.Errorf("validate ProductVariant manifest: %w", err)
		}
		if len(diagnostics) != 0 {
			return nil, admission.Rejected(admission.PhasePreReceive, "", diagnostics)
		}
		sha, err = s.gitWriter.CommitFileForRepo(ctx, repositoryID, gitclient.CommitFileParams{
			Path: path, Content: content, CommitMessage: fmt.Sprintf("%s ProductVariant %s", verb, metadata.Name), AuthorName: caller,
		})
		if err != nil {
			return nil, fmt.Errorf("commit ProductVariant manifest: %w", err)
		}
	}
	result, err := s.committedAdmitter.AdmitCommittedManifest(ctx, admission.CommittedManifestRequest{
		RepositoryID: repositoryID, Namespace: namespace, ActorSubject: caller, CommitSHA: sha,
		RefName: ref, Path: path, Content: content, Operation: operation,
	})
	if err != nil {
		return nil, committedAdmissionError(err, sha, "ProductVariant")
	}
	if result == nil || result.Kind != "ProductVariant" || result.Namespace != namespace ||
		result.Name != metadata.Name || result.CommitSHA != sha {
		return nil, committedAdmissionError(datastore.ErrProjectionNotReady, sha, "ProductVariant")
	}
	variant, err := convergeCommittedResource(result, func() (*datastore.ProductVariant, string, error) {
		record, err := s.store.GetProductVariantByName(ctx, namespace, metadata.Name)
		if err != nil {
			return nil, "", err
		}
		if record == nil {
			return nil, "", datastore.ErrProjectionNotReady
		}
		if record.Namespace != namespace || record.Name != metadata.Name || record.UID == "" || record.ResourceVersion == "" {
			return nil, "", datastore.ErrRepairRequired
		}
		return record, record.GitCommitSHA, nil
	})
	if err != nil {
		return nil, committedAdmissionError(err, sha, "ProductVariant")
	}
	admissionreport.Report(ctx, sha, result.Warnings)
	return variant, nil
}

func (s *Service) deleteProductVariantManifest(ctx context.Context, uid, caller string) (*datastore.ProductVariant, bool, error) {
	if !datastore.ProductVariantAuthoringSupported(s.store) {
		return nil, false, admission.NewError(admission.CodeFailedPrecondition, "PRODUCT_VARIANT_LIFECYCLE_UNAVAILABLE",
			"ProductVariant authoring is unavailable for this datastore")
	}
	source, err := s.store.GetProductVariant(ctx, uid)
	if err != nil {
		return nil, false, err
	}
	if source == nil || source.UID != uid || source.Name == "" || source.Namespace == "" {
		return nil, false, datastore.ErrRepairRequired
	}
	if source.DeletionTimestamp != nil {
		return source, false, nil
	}
	const ref = "refs/heads/main"
	if source.RepositoryID == "" || source.SourcePath == "" || source.GitCommitSHA == "" ||
		source.GitRef != "" && source.GitRef != ref {
		return nil, false, admission.NewError(admission.CodeFailedPrecondition, "PROVENANCE_UNAVAILABLE", "ProductVariant source provenance is unavailable")
	}
	if s.gitWriter == nil || s.committedAdmitter == nil {
		return nil, false, fmt.Errorf("ProductVariant admission runtime is unavailable")
	}
	sha, err := s.gitWriter.ResolveRefForRepo(ctx, source.RepositoryID, ref)
	if err != nil {
		return nil, false, err
	}
	current, err := s.gitWriter.ReadFileForRepo(ctx, source.RepositoryID, source.SourcePath, sha)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, false, err
	}
	if err == nil {
		admitted, err := s.gitWriter.ReadFileForRepo(ctx, source.RepositoryID, source.SourcePath, source.GitCommitSHA)
		if err != nil {
			return nil, false, err
		}
		if !bytes.Equal(current, admitted) {
			return nil, false, admission.ErrCommittedManifestSuperseded
		}
		sha, err = s.gitWriter.DeleteFileForRepo(ctx, source.RepositoryID, gitclient.DeleteFileParams{
			Path: source.SourcePath, RefName: ref, ExpectedCommitSHA: sha,
			CommitMessage: fmt.Sprintf("Delete ProductVariant %s", source.Name), AuthorName: caller,
		})
		if err != nil {
			return nil, false, err
		}
	}
	result, err := s.committedAdmitter.AdmitCommittedManifest(ctx, admission.CommittedManifestRequest{
		RepositoryID: source.RepositoryID, Namespace: source.Namespace, ActorSubject: caller,
		CommitSHA: sha, RefName: ref, Path: source.SourcePath, Operation: admission.OperationDelete,
		Kind: "ProductVariant", Name: source.Name, ExpectedUID: uid,
	})
	if err != nil {
		return nil, false, committedAdmissionError(err, sha, "ProductVariant")
	}
	if result == nil || result.Kind != "ProductVariant" || result.Namespace != source.Namespace ||
		result.Name != source.Name || result.CommitSHA != sha {
		return nil, false, committedAdmissionError(datastore.ErrProjectionNotReady, sha, "ProductVariant")
	}
	updated, err := s.store.GetProductVariant(ctx, uid)
	if err != nil {
		return nil, false, committedAdmissionError(err, sha, "ProductVariant")
	}
	if updated == nil || updated.UID != uid || updated.Name != source.Name || updated.Namespace != source.Namespace ||
		updated.DeletionTimestamp == nil {
		return nil, false, committedAdmissionError(datastore.ErrProjectionNotReady, sha, "ProductVariant")
	}
	admissionreport.Report(ctx, sha, result.Warnings)
	return updated, true, nil
}
