// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3/table"
)

func commitProductRegistryCreate(
	ctx context.Context,
	store productRegistryAuthorityStore,
	row *productRow,
	operation string,
	project func() (bool, error),
) (bool, error) {
	if row == nil || project == nil || row.MutationOperationID != operation {
		return false, datastore.ErrInvalidArgument
	}
	if err := createProductRegistryAuthority(ctx, store, productRegistryImportedAuthority{productRow: *row}, operation); err != nil {
		return false, err
	}
	return project()
}

func (s *scyllaDatastore) insertProductAuthoritative(ctx context.Context, row *productRow, namespaceUID gocql.UUID) (bool, error) {
	row.NamespaceUID = namespaceUID
	if err := s.checkTranslationTargetInsert(ctx, row); err != nil {
		return false, err
	}
	if err := s.mutations.injector.Inject("prepare-target-source", failureBefore); err != nil {
		return false, err
	}
	if _, err := s.prepareTranslationTargetSourceIdentity(ctx, row, true); err != nil {
		return false, err
	}
	if err := bindProductTranslationMutation(row); err != nil {
		return false, err
	}
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok {
		return false, datastore.ErrProjectionNotReady
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return false, err
	}
	var pending *datastore.TranslationTargetFence
	if payload.BirthGrant != nil {
		pending, err = s.beginFrozenProductTranslationBirth(ctx, intent, payload, row)
		if err != nil {
			return false, err
		}
	}
	if pending != nil {
		if err := s.checkTranslationTargetInsert(ctx, row); err != nil {
			return false, err
		}
	}
	if err := s.mutations.injector.Inject("publish-target-source", failureBefore); err != nil {
		return false, err
	}
	applied, err := s.executeTranslationTargetCAS(ctx, translationTargetRowMutation(row, nil, true, pending), func() (bool, error) {
		if row.MutationOperationID == "" {
			return false, datastore.ErrProjectionNotReady
		}
		// The legacy recovery path and dependent sinks must be cut over before
		// the Product admission gate can open.
		return commitProductRegistryCreate(ctx, scyllaProductRegistryAuthorityStore{store: s}, row, intent.OperationID, func() (bool, error) {
			return s.insertProductNamespaceUIDAuthority(ctx, row, namespaceUID)
		})
	})
	if err != nil {
		return false, err
	}
	if !applied && pending == nil {
		return false, nil
	}
	if applied {
		if err := s.mutations.injector.Inject("project-product-legacy", failureBefore); err != nil {
			return true, err
		}
		if err := s.projectProductCanonicalRow(ctx, row); err != nil {
			return true, err
		}
	}
	return applied, s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, nil)
}

func (s *scyllaDatastore) projectProductCanonicalRow(ctx context.Context, row *productRow) error {
	if intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent); ok && intent.Operation == "create" {
		return s.projectFencedProductCanonicalRow(ctx, intent, row)
	}
	target := table.New(table.Metadata{
		Name:    "products_by_key",
		Columns: authoritativeColumns(true, true, "translation_retired", "translation_source_identity", "namespace_uid"),
		PartKey: []string{"namespace", "creation_timestamp", "uid"},
	})
	statement, names := target.Insert()
	_, err := s.session.Query(statement+" IF NOT EXISTS", names).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).BindStruct(row).ExecCASRelease()
	if err != nil {
		return err
	}
	actual, err := s.readProductLegacyProjection(ctx, row)
	if err != nil {
		return err
	}
	if !productLegacyProjectionEqual(actual, row) {
		return s.fillProductLegacyFragment(ctx, row)
	}
	return nil
}

func (s *scyllaDatastore) createProductInNamespace(ctx context.Context, p *datastore.Product, namespaceUID gocql.UUID) error {
	if namespaceUID == (gocql.UUID{}) {
		return datastore.ErrConflict
	}
	if p.NamespaceUID != "" {
		requested, err := gocql.ParseUUID(p.NamespaceUID)
		if err != nil || requested != namespaceUID {
			return fmt.Errorf("%w: Product Namespace identity mismatch", datastore.ErrConflict)
		}
	}
	if _, err := gocql.ParseUUID(p.UID); err != nil {
		return datastore.ErrInvalidArgument
	}
	if p.RepositoryID != "" {
		if _, err := gocql.ParseUUID(p.RepositoryID); err != nil {
			return datastore.ErrInvalidArgument
		}
	}
	run := func() error {
		current, err := s.getNamespaceUIDByName(ctx, p.Namespace)
		if err != nil {
			return err
		}
		parent, err := s.GetNamespace(ctx, namespaceUID.String())
		if err != nil {
			return err
		}
		if current != namespaceUID || parent.Name != p.Namespace {
			return datastore.ErrConflict
		}
		if err := s.catalogParentsActive(ctx, p.Namespace, p.RepositoryID); err != nil {
			return err
		}
		return s.createProductBound(ctx, p, namespaceUID)
	}
	if err := run(); err != nil {
		return fmt.Errorf("scylla: create Product in Namespace %s: %w", p.Namespace, err)
	}
	return nil
}
