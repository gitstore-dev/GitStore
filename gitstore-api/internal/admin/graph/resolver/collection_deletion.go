// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

// collectionDeletionBlockedCode is the extension code the controller keys on
// to record a blocked deletion in status and retry with short backoff.
const collectionDeletionBlockedCode = "BLOCKING_DEPENDENTS_PRESENT"

// DeleteCollectionManifest starts foreground termination by removing the
// Collection's manifest from Git through committed admission, which leaves it
// terminating for the controller. It never waits for final removal and never
// touches Products. It reports whether this call started termination.
func (s *Service) DeleteCollectionManifest(ctx context.Context, uid, caller string) (*datastore.Collection, model.ResourceDeletionOutcome, error) {
	collection, err := s.store.GetCollection(ctx, uid)
	if err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, "", admission.NewError(admission.CodeNotFound, "COLLECTION_NOT_FOUND", "Collection not found")
		}
		return nil, "", fmt.Errorf("look up Collection: %w", err)
	}
	if collection.DeletionTimestamp != nil {
		return collection, model.ResourceDeletionOutcomeAlreadyTerminating, nil
	}
	if collection.RepositoryID == "" || collection.SourcePath == "" || collection.GitRef != "" && collection.GitRef != collectionRefName {
		return nil, "", admission.NewError(admission.CodeFailedPrecondition, "PROVENANCE_UNAVAILABLE", "Collection source provenance is unavailable")
	}
	if s.gitWriter == nil || s.committedAdmitter == nil {
		return nil, "", fmt.Errorf("Collection admission runtime is unavailable")
	}
	sha, err := s.gitWriter.DeleteFileForRepo(ctx, collection.RepositoryID, gitclient.DeleteFileParams{
		Path: collection.SourcePath, CommitMessage: fmt.Sprintf("Delete Collection %s", collection.Name), AuthorName: caller,
	})
	if err != nil {
		return nil, "", fmt.Errorf("delete Collection manifest: %w", err)
	}
	if _, err := s.committedAdmitter.AdmitCommittedManifest(ctx, admission.CommittedManifestRequest{
		RepositoryID: collection.RepositoryID, Namespace: collection.Namespace, ActorSubject: caller, CommitSHA: sha,
		RefName: collectionRefName, Path: collection.SourcePath, Operation: admission.OperationDelete,
		Kind: collectionKind, Name: collection.Name,
	}); err != nil {
		return nil, "", committedAdmissionError(err, sha, collectionKind)
	}
	terminating, err := s.store.GetCollection(ctx, uid)
	if err != nil {
		return nil, "", committedAdmissionError(err, sha, collectionKind)
	}
	if terminating.DeletionTimestamp == nil {
		return nil, "", committedAdmissionError(datastore.ErrProjectionNotReady, sha, collectionKind)
	}
	return terminating, model.ResourceDeletionOutcomeTerminationStarted, nil
}

// CompleteCollectionDeletion is the controller-owned final removal of an exact
// terminating Collection incarnation. It is idempotent and safe to replay:
//
//   - It closes the Collection's blocking-dependent fence and takes the fresh
//     blocker check from that same close, so a dependent either is seen or is
//     rejected with ErrOwnerFenceClosed; a separate read then unfenced removal
//     is never used.
//   - It removes only the controller's own finalizer. Unrelated finalizers keep
//     the Collection terminating and are never touched.
//   - With no finalizer left, the final removal drops the Collection-owned
//     membership rows with it, then releases the fence.
//
// A removed Collection, or one recreated under the same name with a new UID,
// is reported as complete or as a conflict respectively and is never affected.
func (s *Service) CompleteCollectionDeletion(ctx context.Context, namespace, name, expectedResourceVersion, expectedUID string) (*datastore.Collection, error) {
	if namespace == "" || name == "" || expectedResourceVersion == "" || expectedUID == "" {
		return nil, admission.NewError(admission.CodeBadUserInput, "INVALID_COLLECTION_IDENTITY", "Collection completion requires an exact identity and resource version")
	}
	collection, err := s.store.GetCollectionByName(ctx, namespace, name)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up Collection: %w", err)
	}
	if collection.UID != expectedUID || collection.ResourceVersion != expectedResourceVersion {
		return collection, datastore.ErrConflict
	}
	if collection.DeletionTimestamp == nil {
		return collection, admission.NewError(admission.CodeFailedPrecondition, "COLLECTION_NOT_TERMINATING", "Collection is not terminating")
	}
	fence, ok := s.store.(datastore.OwnerReferenceFence)
	if !ok {
		return collection, fmt.Errorf("Collection deletion is unavailable while owner-reference indexing is disabled")
	}
	scope := datastore.OwnerReferenceScope{Namespace: collection.Namespace, RepositoryID: collection.RepositoryID}
	blocked, err := fence.CloseOwner(ctx, scope, collection.UID)
	if err != nil {
		return collection, fmt.Errorf("close Collection owner fence: %w", err)
	}
	if blocked {
		return collection, &gqlerror.Error{
			Message:    fmt.Sprintf("Collection %q still has blocking dependents", name),
			Extensions: map[string]any{"code": collectionDeletionBlockedCode, "retryable": true},
		}
	}

	if len(collection.Finalizers) > 1 || len(collection.Finalizers) == 1 && !slices.Contains(collection.Finalizers, datastore.CollectionForegroundDeletionFinalizer) {
		// Unrelated finalizers keep the Collection terminating: release only
		// the controller's own.
		updated := *collection
		expected := updated.ResourceVersion
		if datastore.RemoveCollectionControllerFinalizer(&updated) {
			if err := s.store.UpdateCollection(ctx, &updated, expected); err != nil {
				return collection, err
			}
		}
		return collection, nil
	}
	if err := s.store.DeleteCollectionWithResourceVersion(ctx, collection.UID, collection.ResourceVersion); err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, nil
		}
		return collection, err
	}
	if err := fence.ReleaseOwnerFence(ctx, scope, collection.UID); err != nil {
		// The Collection is gone and its UID is never reused: a missed
		// release leaves one inert record, so it must not fail the removal.
		s.logger.Warn("release Collection owner fence", zap.String("namespace", namespace), zap.String("name", name), zap.Error(err))
	}
	return collection, nil
}
