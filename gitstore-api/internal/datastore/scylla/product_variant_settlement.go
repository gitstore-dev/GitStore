// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func (s *scyllaDatastore) compareProductVariantSourceClosure(ctx context.Context, row *productVariantSourceRow, next *datastore.ProductVariant, pinFinalizers bool) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	owners, status, unchanged, err := s.readProductVariantSourceProtected(ctx, row)
	if err != nil || !unchanged {
		return false, err
	}
	authoredPredicate, authoredValues, unchanged, err := s.readProductVariantSourceClosureFacts(ctx, row)
	if err != nil || !unchanged {
		return false, err
	}
	query := `UPDATE product_variants_by_key SET write_fence=?,mutation_intent=null,pending_bucket=null
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=?
		AND owner_references=? AND status=? AND deletion_timestamp=?`
	values := []any{
		next.WriteFence, row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, owners, status, row.DeletionTimestamp,
	}
	if pinFinalizers {
		query += ` AND finalizers=?`
		values = append(values, row.Finalizers)
	}
	query += authoredPredicate
	values = append(values, authoredValues...)
	applied, err := s.session.Session.Query(query, values...).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: close unattached ProductVariant operation: %w", err)
	}
	return applied, nil
}

func (s *scyllaDatastore) readProductVariantSourceClosureFacts(ctx context.Context, row *productVariantSourceRow) (string, []any, bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return "", nil, false, err
	}
	defer release()
	columns := []string{"api_version", "kind", "revision", "creation_actor", "update_actor", "sku",
		"product_ref_name", "source_path", "git_commit_sha", "git_ref", "spec", "body"}
	expected := []string{row.APIVersion, row.Kind, row.Revision, row.CreationActor, row.UpdateActor, row.SKU,
		row.ProductRefName, row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body}
	actual := make([]*string, len(columns))
	destinations := make([]any, len(columns))
	for i := range actual {
		destinations[i] = &actual[i]
	}
	var labels, annotations map[string]string
	var repositoryID *gocql.UUID
	var updated *time.Time
	var generation *int64
	destinations = append(destinations, &labels, &annotations, &repositoryID, &updated, &generation)
	err = s.session.Session.Query(`SELECT `+strings.Join(columns, ",")+`,labels,annotations,repository_id,update_timestamp,generation
		FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		row.Namespace, row.CreationTimestamp, row.UID).
		WithContext(ctx).Consistency(gocql.Serial).Scan(destinations...)
	if errors.Is(err, gocql.ErrNotFound) {
		return "", nil, false, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return "", nil, false, fmt.Errorf("scylla: read ProductVariant closure facts: %w", err)
	}
	values := make([]any, 0, len(destinations))
	predicates := make([]string, 0, len(destinations))
	for i, column := range columns {
		text := ""
		if actual[i] != nil {
			text = *actual[i]
		}
		if text != expected[i] {
			return "", nil, false, nil
		}
		predicates = append(predicates, column+"=?")
		values = append(values, actual[i])
	}
	var timestamp time.Time
	if updated != nil {
		timestamp = *updated
	}
	var counter int64
	if generation != nil {
		counter = *generation
	}
	if !reflect.DeepEqual(labels, row.Labels) || !reflect.DeepEqual(annotations, row.Annotations) ||
		!reflect.DeepEqual(repositoryID, row.RepositoryID) || !timestamp.Equal(row.UpdateTimestamp) || counter != row.Generation {
		return "", nil, false, nil
	}
	predicates = append(predicates, "labels=?", "annotations=?", "repository_id=?", "update_timestamp=?", "generation=?")
	values = append(values, labels, annotations, repositoryID, updated, generation)
	return " AND " + strings.Join(predicates, " AND "), values, true, nil
}

