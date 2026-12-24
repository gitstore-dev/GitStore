// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admissionreport"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	collectionAPIVersion = "catalog.gitstore.dev/v1beta1"
	collectionKind       = "Collection"
	collectionRefName    = "refs/heads/main"
	// collectionCommitAttempts bounds retries when unrelated commits move the
	// repository head between reading the manifest and committing it.
	collectionCommitAttempts = 4
)

type collectionManifestInput struct {
	APIVersion, Kind string
	Metadata         *model.ObjectMetaInput
	Spec             *model.CollectionSpecInput
	// Body nil preserves the current Markdown body; a non-nil empty string clears it.
	Body *string
}

// revisionGuardedWriter commits only if the ref still points at the expected
// commit, so a concurrent writer is never silently overwritten.
type revisionGuardedWriter interface {
	CommitFileAtRevisionForRepo(context.Context, string, gitclient.CommitFileAtRevisionParams) (string, error)
}

// collectionManifestSpec renders the authored spec. It is strict: anything the
// typed input cannot represent faithfully is rejected rather than coerced.
func collectionManifestSpec(spec *model.CollectionSpecInput) (map[string]any, error) {
	out := map[string]any{"title": spec.Title}
	if selector := spec.Selector; selector != nil {
		value := map[string]any{}
		if len(selector.MatchLabels) > 0 {
			labels, err := stringMap(selector.MatchLabels)
			if err != nil {
				return nil, fmt.Errorf("spec.selector.matchLabels: %w", err)
			}
			value["matchLabels"] = labels
		}
		expressions := make([]any, 0, len(selector.MatchExpressions))
		for i, requirement := range selector.MatchExpressions {
			operator := ""
			if requirement != nil {
				operator = catalogOperator(requirement.Operator)
			}
			if operator == "" {
				return nil, fmt.Errorf("spec.selector.matchExpressions[%d] requires a key and a valid operator", i)
			}
			expressions = append(expressions, map[string]any{"key": requirement.Key, "operator": operator, "values": requirement.Values})
		}
		if len(expressions) > 0 {
			value["matchExpressions"] = expressions
		}
		out["selector"] = value
	}
	if target := spec.TargetRef; target != nil {
		value := map[string]any{"kind": target.Kind}
		if target.APIVersion != nil {
			value["apiVersion"] = *target.APIVersion
		}
		out["targetRef"] = value
	}
	if len(spec.Media) > 0 {
		media := make([]any, 0, len(spec.Media))
		for i, item := range spec.Media {
			if item == nil || item.FileRef == nil {
				return nil, fmt.Errorf("spec.media[%d].fileRef is required", i)
			}
			ref := map[string]any{"name": item.FileRef.Name, "kind": item.FileRef.Kind}
			if item.FileRef.Optional != nil {
				ref["optional"] = *item.FileRef.Optional
			}
			media = append(media, map[string]any{"fileRef": ref})
		}
		out["media"] = media
	}
	return out, nil
}

func collectionRejected(reason, message, path, field string) error {
	return admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{{
		Reason: reason, Message: message, Level: admission.LevelFailure, File: path, Field: field,
	}})
}

// commitCollectionManifest routes Collection authoring through Git and the
// shared committed-admission boundary; GraphQL never writes Collection desired
// state to the datastore. Creation targets the namespace's system repository.
// Updates reuse the admitted repository and path. The commit is guarded by the
// head that was read, so a concurrent writer is retried or reported as a
// conflict, never overwritten. The returned record is this request's own
// admitted revision; anything else is reported as superseded.
func (s *Service) commitCollectionManifest(ctx context.Context, input collectionManifestInput, caller string, create bool) (*datastore.Collection, error) {
	metadata := input.Metadata
	var precondition *string
	if metadata != nil && metadata.ResourceVersion != nil {
		// Unlike other kinds, Collection honors an optional resourceVersion
		// precondition on update; it has no meaning on create.
		if create {
			return nil, admission.NewError(admission.CodeBadUserInput, "UNSUPPORTED_RESOURCE_VERSION", "metadata.resourceVersion is not accepted on create")
		}
		precondition = metadata.ResourceVersion
		scoped := *metadata
		scoped.ResourceVersion = nil
		metadata = &scoped
	}
	if err := validateMetadataScope(collectionKind, metadata); err != nil {
		return nil, err
	}
	if metadata == nil || input.Spec == nil || metadata.Name == "" || namespaceValue(metadata.Namespace) == "" ||
		input.APIVersion != collectionAPIVersion || input.Kind != collectionKind {
		return nil, admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{{
			Reason: "INVALID_ENVELOPE", Message: "Collection apiVersion/kind, metadata.name/namespace and spec are required", Level: admission.LevelFailure,
		}})
	}
	writer, guarded := s.gitWriter.(revisionGuardedWriter)
	if s.gitWriter == nil || s.committedAdmitter == nil || s.manifestValidator == nil || !guarded {
		return nil, fmt.Errorf("Collection admission runtime is unavailable")
	}
	spec, err := collectionManifestSpec(input.Spec)
	if err != nil {
		return nil, collectionRejected("INVALID_SPEC", err.Error(), "", "spec")
	}
	labels, err := stringMap(metadata.Labels)
	if err != nil {
		return nil, collectionRejected("INVALID_FIELD", err.Error(), "", "metadata.labels")
	}
	annotations, err := stringMap(metadata.Annotations)
	if err != nil {
		return nil, collectionRejected("INVALID_FIELD", err.Error(), "", "metadata.annotations")
	}
	namespace := namespaceValue(metadata.Namespace)

	for attempt := 0; attempt < collectionCommitAttempts; attempt++ {
		collection, retry, err := s.commitCollectionOnce(ctx, writer, input, metadata, namespace, spec, labels, annotations, precondition, caller, create)
		if !retry {
			return collection, err
		}
	}
	return nil, committedAdmissionError(admission.ErrCommittedManifestSuperseded, "", "Collection")
}

// commitCollectionOnce makes one guarded attempt. retry reports that the
// repository head moved before the commit landed, so nothing was written.
func (s *Service) commitCollectionOnce(ctx context.Context, writer revisionGuardedWriter, input collectionManifestInput, metadata *model.ObjectMetaInput, namespace string, spec map[string]any, labels, annotations map[string]string, precondition *string, caller string, create bool) (collection *datastore.Collection, retry bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	existing, lookupErr := s.store.GetCollectionByName(ctx, namespace, metadata.Name)
	switch {
	case lookupErr != nil && !errors.Is(lookupErr, datastore.ErrNotFound):
		return nil, false, fmt.Errorf("look up Collection: %w", lookupErr)
	case create && lookupErr == nil:
		return nil, false, admission.NewError(admission.CodeAlreadyExists, "COLLECTION_ALREADY_EXISTS", "Collection already exists")
	case !create && lookupErr != nil:
		return nil, false, admission.NewError(admission.CodeNotFound, "COLLECTION_NOT_FOUND", "Collection not found")
	}
	repositoryID, path := "", fmt.Sprintf("collections/%s.md", metadata.Name)
	if create {
		mapping, err := s.store.LookupRepository(ctx, namespace, SystemRepositoryName)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, false, admission.NewError(admission.CodeNotFound, "NAMESPACE_NOT_FOUND", "namespace system repository is unavailable")
		}
		if err != nil {
			return nil, false, fmt.Errorf("look up namespace system repository: %w", err)
		}
		datastore.NormalizeNamespaceMappingContract(mapping)
		repositoryID = mapping.RepositoryID
	} else {
		if existing.DeletionTimestamp != nil {
			return nil, false, admission.NewError(admission.CodeFailedPrecondition, "COLLECTION_TERMINATING", "Collection is terminating")
		}
		if precondition != nil && *precondition != existing.ResourceVersion {
			return nil, false, admission.NewError(admission.CodeConflict, "RESOURCE_VERSION_CONFLICT", "metadata.resourceVersion does not match the current Collection")
		}
		if existing.RepositoryID == "" || existing.SourcePath == "" || existing.GitRef != "" && existing.GitRef != collectionRefName {
			return nil, false, admission.NewError(admission.CodeFailedPrecondition, "PROVENANCE_UNAVAILABLE", "Collection source provenance is unavailable")
		}
		if err := guardOwnerAnnotationUnchanged(existing.Annotations, annotations); err != nil {
			return nil, false, collectionRejected("IMMUTABLE_OWNER", err.Error(), existing.SourcePath, "metadata.annotations")
		}
		repositoryID, path = existing.RepositoryID, existing.SourcePath
	}

	// Read the manifest at one resolved head so the guarded commit below
	// expects exactly the state this attempt observed. An unborn ref has no
	// head to guard; the first commit initializes it.
	head, err := s.gitWriter.ResolveRefForRepo(ctx, repositoryID, collectionRefName)
	if status.Code(err) == codes.NotFound && create {
		head, err = "", nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("resolve Collection repository head: %w", err)
	}
	var current []byte
	if head != "" {
		current, err = s.gitWriter.ReadFileForRepo(ctx, repositoryID, path, head)
		if status.Code(err) == codes.NotFound {
			current, err = nil, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("read current Collection manifest: %w", err)
		}
	}
	if !create && current == nil {
		return nil, false, admission.NewError(admission.CodeFailedPrecondition, "PROVENANCE_UNAVAILABLE", "admitted Collection manifest is absent")
	}
	body := []byte{}
	switch {
	case input.Body != nil:
		body = []byte(*input.Body)
	case !create:
		body = markdownBody(current)
	}
	content, err := renderManifest(map[string]any{
		"apiVersion": input.APIVersion, "kind": input.Kind,
		"metadata": map[string]any{"name": metadata.Name, "namespace": namespace, "labels": labels, "annotations": annotations},
		"spec":     spec,
	}, body)
	if err != nil {
		return nil, false, collectionRejected("INVALID_FIELD", err.Error(), path, "")
	}

	verb, operation := "Update", admission.OperationUpdate
	if create {
		verb, operation = "Create", admission.OperationCreate
	}
	sha := head
	if current == nil || !bytes.Equal(current, content) {
		diagnostics, err := s.manifestValidator.ValidateManifest(ctx, admission.ManifestValidationRequest{
			RepositoryID: repositoryID, Path: path, OldContent: current, NewContent: content,
		})
		if err != nil {
			return nil, false, fmt.Errorf("validate Collection manifest: %w", err)
		}
		if len(diagnostics) != 0 {
			return nil, false, admission.Rejected(admission.PhasePreReceive, "", diagnostics)
		}
		params := gitclient.CommitFileParams{Path: path, Content: content, CommitMessage: fmt.Sprintf("%s Collection %s", verb, metadata.Name), AuthorName: caller}
		if head == "" {
			sha, err = s.gitWriter.CommitFileForRepo(ctx, repositoryID, params)
		} else {
			sha, err = writer.CommitFileAtRevisionForRepo(ctx, repositoryID, gitclient.CommitFileAtRevisionParams{
				CommitFileParams: params, RefName: collectionRefName, ExpectedCommitSHA: head,
			})
		}
		if status.Code(err) == codes.Aborted {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("commit Collection manifest: %w", err)
		}
	}
	// An identical manifest at the observed head is admitted again without a
	// new commit, so a retry after unfinished admission produces no new generation.
	result, err := s.committedAdmitter.AdmitCommittedManifest(ctx, admission.CommittedManifestRequest{
		RepositoryID: repositoryID, Namespace: namespace, ActorSubject: caller, CommitSHA: sha,
		RefName: collectionRefName, Path: path, Content: content, Operation: operation,
	})
	if err != nil {
		return nil, false, committedAdmissionError(err, sha, "Collection")
	}
	if result == nil || result.Kind != collectionKind || result.Namespace != namespace || result.Name != metadata.Name || result.CommitSHA != sha {
		return nil, false, committedAdmissionError(datastore.ErrProjectionNotReady, sha, "Collection")
	}
	collection, err = convergeCommittedResource(result, func() (*datastore.Collection, string, error) {
		record, err := s.store.GetCollectionByName(ctx, namespace, metadata.Name)
		if err != nil {
			return nil, "", err
		}
		return record, record.GitCommitSHA, nil
	})
	if err != nil {
		return nil, false, committedAdmissionError(err, sha, "Collection")
	}
	admissionreport.Report(ctx, sha, result.Warnings)
	return collection, false, nil
}
