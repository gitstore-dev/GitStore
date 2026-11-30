// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

func variantDiscoveryBucket(scope datastore.ProductVariantCursorScope, uid gocql.UUID) string {
	return variantDiscoveryShardBucket(scope, int(crc32.ChecksumIEEE(uid[:])%64))
}

func variantDiscoveryShardBucket(scope datastore.ProductVariantCursorScope, shard int) string {
	switch scope.Kind {
	case "metadata":
		if scope.Namespace == "" {
			return fmt.Sprintf("pv-global-v1/%02d", shard)
		}
		return fmt.Sprintf("pv-namespace-v1/%s/%02d", scope.NamespaceUID, shard)
	case "parent-name":
		return fmt.Sprintf("pv-parent-name-v1/%s/%s/%02d", scope.NamespaceUID, base64.RawURLEncoding.EncodeToString([]byte(scope.Parent)), shard)
	case "product-uid":
		return fmt.Sprintf("pv-product-uid-v1/%s/%s/%02d", scope.NamespaceUID, scope.Parent, shard)
	case "pending":
		return fmt.Sprintf("pv-pending-v1/%s/%02d", scope.NamespaceUID, shard)
	default:
		return ""
	}
}

func variantDiscoveryLayout(scope datastore.ProductVariantCursorScope) (string, string, error) {
	if scope.Namespace == "" && scope.NamespaceUID == "" && scope.Kind == "metadata" && scope.Parent == "" {
		return "product_variants_by_global", "global_bucket", nil
	}
	namespaceUID, err := uuid.Parse(scope.NamespaceUID)
	if err != nil || namespaceUID == uuid.Nil || namespaceUID.String() != scope.NamespaceUID ||
		scope.Namespace == "" || len(scope.Namespace) > 253 || !utf8.ValidString(scope.Namespace) || strings.ContainsRune(scope.Namespace, 0) {
		return "", "", datastore.ErrInvalidArgument
	}
	switch scope.Kind {
	case "metadata", "pending":
		if scope.Parent != "" {
			return "", "", datastore.ErrInvalidArgument
		}
		if scope.Kind == "pending" {
			return "product_variants_by_pending", "pending_bucket", nil
		}
		return "product_variants_by_namespace_v2", "namespace_bucket", nil
	case "parent-name":
		if scope.Parent == "" || len(scope.Parent) > 253 || !utf8.ValidString(scope.Parent) || strings.ContainsRune(scope.Parent, 0) {
			return "", "", datastore.ErrInvalidArgument
		}
		return "product_variants_by_parent_name", "parent_name_bucket", nil
	case "product-uid":
		parentUID, err := uuid.Parse(scope.Parent)
		if err != nil || parentUID == uuid.Nil || parentUID.String() != scope.Parent {
			return "", "", datastore.ErrInvalidArgument
		}
		return "product_variants_by_product_uid", "parent_uid_bucket", nil
	default:
		return "", "", datastore.ErrInvalidArgument
	}
}

func validProductVariantPageAuthority(kind, apiVersion string, retired *bool, frozen, namespaceUID string) bool {
	if kind != "ProductVariant" || apiVersion != "catalog.gitstore.dev/v1beta1" ||
		retired == nil || *retired || len(frozen) > 4096 {
		return false
	}
	var identity translationTargetSourceRecord
	return json.Unmarshal([]byte(frozen), &identity) == nil &&
		identity.NamespaceUID == namespaceUID && identity.WriteToken != "" &&
		!identity.Canceled && !identity.Invalidated
}

func (s *scyllaDatastore) readProductVariantSourcePage(ctx context.Context, scope datastore.ProductVariantCursorScope, params datastore.PageParams) (*datastore.ProductVariantPage, error) {
	metadata, err := s.readProductVariantMetadataPage(ctx, scope, params)
	if err != nil {
		return nil, err
	}
	output := &datastore.ProductVariantPage{
		PageResult: datastore.PageResult[datastore.ProductVariant]{
			Items:   make([]*datastore.ProductVariant, 0, len(metadata.Items)),
			HasNext: metadata.HasNext, HasPrevious: metadata.HasPrevious,
		},
		NextCursor: metadata.NextCursor, PreviousCursor: metadata.PreviousCursor, ItemCursors: metadata.ItemCursors,
	}
	for _, item := range metadata.Items {
		row, err := s.readProductVariantSource(ctx, item.Namespace, item.CreationTimestamp, item.UID)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, err
		}
		if !validProductVariantPageAuthority(row.Kind, row.APIVersion, row.TranslationRetired,
			row.TranslationSourceIdentity, row.NamespaceUID.String()) {
			return nil, datastore.ErrRepairRequired
		}
		source, err := row.source()
		if err != nil {
			return nil, err
		}
		parentUID, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
		if err != nil {
			return nil, err
		}
		var bucket *string
		switch scope.Kind {
		case "metadata":
			bucket = row.NamespaceBucket
			if scope.Namespace == "" {
				bucket = row.GlobalBucket
			}
		case "parent-name":
			bucket = row.ParentNameBucket
		case "product-uid":
			bucket = row.ParentUIDBucket
		case "pending":
			bucket = row.PendingBucket
		}
		namespaceUID := scope.NamespaceUID
		if scope.Namespace == "" {
			namespaceUID, err = s.readVariantPageNamespaceUID(ctx, source.Namespace)
			if err != nil {
				return nil, err
			}
		}
		if source.TranslationTargetSource.NamespaceUID != namespaceUID ||
			bucket == nil || *bucket != variantDiscoveryBucket(scope, row.UID) ||
			(scope.Kind == "parent-name" && source.ProductRefName != scope.Parent) ||
			(scope.Kind == "product-uid" && parentUID != scope.Parent) {
			return nil, datastore.ErrRepairRequired
		}
		output.Items = append(output.Items, source)
	}
	return output, nil
}

// Callers must verify conversion/coverage before using a completed page as absence evidence.
func (s *scyllaDatastore) readProductVariantMetadataPage(ctx context.Context, scope datastore.ProductVariantCursorScope, page datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	table, column, err := variantDiscoveryLayout(scope)
	if err != nil {
		return nil, err
	}
	return collectProductVariantMetadataPage(ctx, scope, page, func(shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
		return s.readProductVariantMetadataHead(ctx, scope, table, column, shard, position, backward)
	})
}

func (s *scyllaDatastore) readProductVariantMetadataHead(ctx context.Context, scope datastore.ProductVariantCursorScope, table, column string, shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
	bucket := variantDiscoveryShardBucket(scope, shard)
	statement := "SELECT namespace,creation_timestamp,uid FROM " + table + " WHERE " + column + "=?"
	args := []any{bucket}
	if position != nil {
		operator := "<"
		if backward {
			operator = ">"
		}
		statement += " AND (creation_timestamp,uid) " + operator + " (?,?)"
		args = append(args, position.CreatedAt, mustParseUUID(position.ID))
	}
	order := "DESC"
	if backward {
		order = "ASC"
	}
	statement += " ORDER BY creation_timestamp " + order + ",uid " + order + ",namespace " + order + " LIMIT 1"
	var namespace string
	var created time.Time
	var uid gocql.UUID
	err := s.session.Session.Query(statement, args...).WithContext(ctx).Consistency(gocql.Quorum).Scan(&namespace, &created, &uid)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read Variant discovery shard: %w", err)
	}
	if (scope.Namespace != "" && namespace != scope.Namespace) || namespace == "" ||
		created.IsZero() || uid == (gocql.UUID{}) || variantDiscoveryBucket(scope, uid) != bucket {
		return nil, datastore.ErrRepairRequired
	}
	return s.readProductVariantPageMetadata(ctx, scope, column, namespace, created, uid, bucket)
}

func (s *scyllaDatastore) readProductVariantPageMetadata(ctx context.Context, scope datastore.ProductVariantCursorScope, column, namespace string, created time.Time, uid gocql.UUID, bucket string) (*datastore.ProductVariantMetadata, error) {
	item := &datastore.ProductVariantMetadata{Namespace: namespace, UID: uid.String(), CreationTimestamp: created}
	var namespaceUID gocql.UUID
	var repositoryUID *gocql.UUID
	var proof, owners string
	var storedBucket, pending, fence, intent *string
	var retired *bool
	var kind, apiVersion string
	err := s.session.Session.Query(`SELECT namespace_uid,name,repository_id,resource_version,generation,deletion_timestamp,product_ref_name,
		translation_source_identity,owner_references,translation_retired,write_fence,mutation_intent,pending_bucket,kind,api_version,`+column+`
		FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, created, uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespaceUID, &item.Name, &repositoryUID, &item.ResourceVersion, &item.Generation,
		&item.DeletionTimestamp, &item.ProductRefName, &proof, &owners, &retired, &fence, &intent, &pending, &kind, &apiVersion, &storedBucket)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read Variant page authority metadata: %w", err)
	}
	expectedNamespaceUID := scope.NamespaceUID
	if scope.Namespace == "" {
		expectedNamespaceUID, err = s.readVariantPageNamespaceUID(ctx, namespace)
		if err != nil {
			return nil, err
		}
	}
	if namespaceUID.String() != expectedNamespaceUID || item.Name == "" || item.ResourceVersion == "" || item.ProductRefName == "" ||
		storedBucket == nil || *storedBucket != bucket ||
		!validProductVariantPageAuthority(kind, apiVersion, retired, proof, expectedNamespaceUID) {
		return nil, datastore.ErrRepairRequired
	}
	item.RepositoryID = uuidString(repositoryUID)
	item.ResolvedProductUID, err = datastore.ProductVariantBoundProductUID(jsonOrNil(owners))
	if err != nil {
		return nil, err
	}
	if (scope.Kind == "parent-name" && item.ProductRefName != scope.Parent) ||
		(scope.Kind == "product-uid" && item.ResolvedProductUID != scope.Parent) {
		return nil, datastore.ErrRepairRequired
	}
	active := intent != nil && *intent != ""
	if scope.Kind == "pending" && !active {
		return nil, datastore.ErrRepairRequired
	}
	if active {
		current := &datastore.ProductVariant{Namespace: namespace, Name: item.Name, UID: item.UID, ResourceVersion: item.ResourceVersion, MutationIntent: jsonOrNil(*intent)}
		if fence != nil {
			current.WriteFence = *fence
		}
		identity := datastore.ProductVariantIdentity{Namespace: namespace, Name: item.Name, UID: item.UID}
		if datastore.CheckProductVariantMutation(current, identity, item.ResourceVersion, current.WriteFence) != nil ||
			pending == nil || *pending != variantPendingBucket(namespaceUID, uid) {
			return nil, datastore.ErrRepairRequired
		}
	} else if pending != nil {
		return nil, datastore.ErrRepairRequired
	}
	return item, nil
}

func (s *scyllaDatastore) readVariantPageNamespaceUID(ctx context.Context, namespace string) (string, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return "", err
	}
	defer release()
	var uid gocql.UUID
	err = s.session.Session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", namespace).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&uid)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && uid == (gocql.UUID{})) {
		return "", datastore.ErrRepairRequired
	}
	if err != nil {
		return "", fmt.Errorf("scylla: read global Variant namespace identity: %w", err)
	}
	var name string
	var committed *bool
	err = s.session.Session.Query("SELECT name,watch_committed FROM namespaces_by_uid WHERE uid=?", uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&name, &committed)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && (name != namespace || (committed != nil && !*committed))) {
		return "", datastore.ErrRepairRequired
	}
	if err != nil {
		return "", fmt.Errorf("scylla: read global Variant namespace authority: %w", err)
	}
	return uid.String(), nil
}

func collectProductVariantMetadataPage(ctx context.Context, scope datastore.ProductVariantCursorScope, page datastore.PageParams,
	fetch func(int, *datastore.PageCursor, bool) (*datastore.ProductVariantMetadata, error),
) (*datastore.ProductVariantMetadataPage, error) {
	page, err := page.BoundedProductVariantPage()
	if err != nil {
		return nil, err
	}
	backward := page.Last > 0
	encoded := page.After
	if backward {
		encoded = page.Before
	}
	var position *datastore.PageCursor
	if encoded != "" {
		cursor, err := datastore.DecodeProductVariantCursor(scope, encoded)
		id, idErr := uuid.Parse(cursor.ID)
		if err != nil || idErr != nil || id == uuid.Nil || id.String() != cursor.ID || cursor.CreatedAt.IsZero() {
			return nil, datastore.ErrInvalidArgument
		}
		position = &cursor
	}
	var heads [64]*datastore.ProductVariantMetadata
	for shard := range heads {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		heads[shard], err = fetch(shard, position, backward)
		if err != nil {
			return nil, err
		}
	}
	items := make([]*datastore.ProductVariantMetadata, 0, page.Limit()+1)
	seen := make(map[string]struct{}, page.Limit()+1)
	for len(items) <= page.Limit() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		selected := -1
		for shard, head := range heads {
			if head != nil && (selected < 0 || (variantMetadataBefore(head, heads[selected]) == backward)) {
				selected = shard
			}
		}
		if selected < 0 {
			break
		}
		item := heads[selected]
		if _, duplicate := seen[item.UID]; duplicate {
			return nil, datastore.ErrRepairRequired
		}
		seen[item.UID] = struct{}{}
		items = append(items, item)
		if len(items) > page.Limit() {
			break
		}
		cursor := datastore.PageCursor{CreatedAt: item.CreationTimestamp, ID: item.UID}
		heads[selected], err = fetch(selected, &cursor, backward)
		if err != nil {
			return nil, err
		}
	}
	extra := len(items) > page.Limit()
	if extra {
		items = items[:page.Limit()]
	}
	if backward {
		slices.Reverse(items)
	}
	output := &datastore.ProductVariantMetadataPage{
		PageResult:  datastore.PageResult[datastore.ProductVariantMetadata]{Items: items},
		ItemCursors: make(map[string]string, len(items)),
	}
	if backward {
		output.HasPrevious = extra
	} else {
		output.HasNext = extra
	}
	probe := position
	if len(items) > 0 {
		item := items[0]
		if backward {
			item = items[len(items)-1]
		}
		probe = &datastore.PageCursor{CreatedAt: item.CreationTimestamp, ID: item.UID}
	}
	if probe != nil {
		for shard := range heads {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			opposite, err := fetch(shard, probe, !backward)
			if err != nil {
				return nil, err
			}
			if opposite != nil {
				if backward {
					output.HasNext = true
				} else {
					output.HasPrevious = true
				}
				break
			}
		}
	}
	for _, item := range items {
		output.ItemCursors[item.UID] = datastore.EncodeProductVariantCursor(scope, datastore.PageCursor{CreatedAt: item.CreationTimestamp, ID: item.UID})
	}
	if len(items) > 0 {
		if output.HasNext {
			output.NextCursor = output.ItemCursors[items[len(items)-1].UID]
		}
		if output.HasPrevious {
			output.PreviousCursor = output.ItemCursors[items[0].UID]
		}
	}
	return output, nil
}

func variantMetadataBefore(left, right *datastore.ProductVariantMetadata) bool {
	if !left.CreationTimestamp.Equal(right.CreationTimestamp) {
		return left.CreationTimestamp.Before(right.CreationTimestamp)
	}
	return compareVariantPageUUID(mustParseUUID(left.UID), mustParseUUID(right.UID)) < 0
}

func compareVariantPageUUID(left, right gocql.UUID) int {
	if left[6]>>4 != right[6]>>4 {
		return int(left[6]>>4) - int(right[6]>>4)
	}
	if left[6]>>4 == 1 {
		for _, index := range []int{6, 7, 4, 5, 0, 1, 2, 3} {
			if left[index] != right[index] {
				return int(left[index]) - int(right[index])
			}
		}
	}
	return bytes.Compare(left[:], right[:])
}
