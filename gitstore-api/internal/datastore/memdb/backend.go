// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	gomemdb "github.com/hashicorp/go-memdb"
)

// paginateSlice applies keyset pagination to an in-memory slice.
// Items are sorted by (created_at DESC, id DESC) — newest first.
// The getKey function extracts (createdAt, id) from each item.
func paginateSlice[T any](items []*T, page datastore.PageParams, getKey func(*T) (time.Time, string)) *datastore.PageResult[T] {
	// Sort by created_at DESC, id DESC (newest first)
	sort.Slice(items, func(i, j int) bool {
		iTime, iID := getKey(items[i])
		jTime, jID := getKey(items[j])
		cmp := iTime.Compare(jTime)
		if cmp != 0 {
			return cmp > 0 // DESC
		}
		return iID > jID // DESC
	})

	if len(items) == 0 {
		return &datastore.PageResult[T]{Items: []*T{}}
	}

	limit := page.Limit()
	start, end := 0, len(items)

	// Apply "after" cursor: skip items until we pass the cursor position
	// In DESC order, "after" means items that are OLDER (come after in the list)
	if page.After != "" {
		cursor, err := decodeCursor(page.After)
		if err == nil {
			found := false
			for i, item := range items {
				itemTime, itemID := getKey(item)
				if compareKeyset(itemTime, itemID, cursor.CreatedAt, cursor.ID) < 0 {
					start = i
					found = true
					break
				}
			}
			if !found {
				start = end
			}
		}
	}

	// Apply "before" cursor: stop items before we reach the cursor position
	// In DESC order, "before" means items that are NEWER (come before in the list)
	if page.Before != "" {
		cursor, err := decodeCursor(page.Before)
		if err == nil {
			for i, item := range items {
				itemTime, itemID := getKey(item)
				if compareKeyset(itemTime, itemID, cursor.CreatedAt, cursor.ID) <= 0 {
					end = i
					break
				}
			}
		}
	}

	if start >= end {
		return &datastore.PageResult[T]{
			Items:       []*T{},
			HasPrevious: start > 0,
		}
	}

	window := items[start:end]
	hasNext := false
	hasPrevious := start > 0

	if page.Last > 0 {
		// Backward pagination: take last N items from the window
		if len(window) > limit {
			window = window[len(window)-limit:]
			hasPrevious = true
		}
		hasNext = end < len(items)
	} else {
		// Forward pagination: take first N items from the window
		if len(window) > limit {
			window = window[:limit]
			hasNext = true
		}
		hasPrevious = start > 0
	}

	return &datastore.PageResult[T]{
		Items:       window,
		HasNext:     hasNext,
		HasPrevious: hasPrevious,
	}
}

// compareKeyset compares two keyset positions in DESC order.
// Returns < 0 if (aTime, aID) is "after" (older than) (bTime, bID) in DESC order.
func compareKeyset(aTime time.Time, aID string, bTime time.Time, bID string) int {
	cmp := aTime.Compare(bTime)
	if cmp != 0 {
		return cmp
	}
	switch {
	case aID < bID:
		return -1
	case aID > bID:
		return 1
	default:
		return 0
	}
}

func inclusiveReverseBound(bound *datastore.PageCursor, _ bool) *datastore.PageCursor {
	if bound == nil {
		return nil
	}
	copy := *bound
	copy.Inclusive = !bound.Inclusive
	return &copy
}

// decodeCursor decodes an opaque base64 keyset cursor.
func decodeCursor(cursor string) (*datastore.PageCursor, error) {
	decoded, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return nil, fmt.Errorf("invalid base64: %w", err)
	}
	parts := strings.Split(string(decoded), "|")
	if (len(parts) != 3 && len(parts) != 4) || parts[0] != "keyset" {
		return nil, fmt.Errorf("invalid cursor format")
	}
	namespaceUID, timestamp, id := "", parts[1], parts[2]
	if len(parts) == 4 {
		namespaceUID, timestamp, id = parts[1], parts[2], parts[3]
	}
	ts, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return nil, fmt.Errorf("invalid timestamp: %w", err)
	}
	return &datastore.PageCursor{CreatedAt: ts, ID: id, NamespaceUID: namespaceUID}, nil
}

func decodeProductListingCursor(codec *datastore.ProductCursorCodec, encoded string, scope datastore.ProductCursorScope) (*datastore.PageCursor, error) {
	positions, err := codec.Decode(encoded, scope)
	if err != nil || len(positions) != datastore.ProductCursorShardCount {
		return nil, datastore.ErrInvalidArgument
	}
	first := positions[0]
	for shard, position := range positions {
		if int(position.Shard) != shard ||
			!position.CreationTimestamp.Equal(first.CreationTimestamp) ||
			position.UID != first.UID || position.Inclusive != first.Inclusive {
			return nil, datastore.ErrInvalidArgument
		}
	}
	return &datastore.PageCursor{
		CreatedAt: first.CreationTimestamp,
		ID:        first.UID,
		Inclusive: first.Inclusive,
	}, nil
}

// memdbDatastore implements datastore.Datastore using hashicorp/go-memdb.
type memdbDatastore struct {
	db               *gomemdb.MemDB
	productCursorKey []byte

	namespaceMutationMu      sync.Mutex
	repositoryMutationMu     sync.Mutex
	fileMutationMu           sync.Mutex
	categoryMutationMu       sync.Mutex
	targetWatchMutationMu    sync.Mutex
	translationMutationMu    sync.Mutex
	serviceAccountMutationMu sync.Mutex
	namespaceWatchMu         sync.RWMutex
	namespaceWatchEpoch      string
	namespaceWatchSequence   uint64
	namespaceWatchEvents     []datastore.NamespaceWatchEvent
	namespaceWatchBookmark   time.Time
	namespaceWatchLease      datastore.NamespaceWatchLease
	namespaceWatchProgress   map[string]datastore.NamespaceCDCProgress
	namespaceWatchRetention  time.Duration
	sessionRevocationMu      sync.RWMutex
	sessionRevocations       map[string]time.Time
	// categoryProducts is a projection, not an alternate product store. Keys
	// are namespace/category UID and values are product UIDs. Keeping it
	// alongside memdb makes the development backend exercise the same bounded
	// lookup contract as Scylla.
	categoryProductsMu sync.RWMutex
	categoryProducts   map[string]map[string]struct{}
	productCategories  map[string][]string
}

// New creates an empty in-memory datastore backed by go-memdb.
func New(watchRetention ...time.Duration) (datastore.Datastore, error) {
	productCursorKey := make([]byte, 32)
	if _, err := rand.Read(productCursorKey); err != nil {
		return nil, fmt.Errorf("%w: %v", datastore.ErrProductCursorKeyUnavailable, err)
	}
	db, err := gomemdb.NewMemDB(schema)
	if err != nil {
		return nil, fmt.Errorf("memdb: failed to initialise: %w", err)
	}
	retention := 7 * 24 * time.Hour
	if len(watchRetention) > 0 && watchRetention[0] > 0 {
		retention = watchRetention[0]
	}
	return &memdbDatastore{
		db:                      db,
		productCursorKey:        productCursorKey,
		namespaceWatchEpoch:     uuid.NewString(),
		namespaceWatchProgress:  make(map[string]datastore.NamespaceCDCProgress),
		namespaceWatchRetention: retention,
		sessionRevocations:      make(map[string]time.Time),
		categoryProducts:        make(map[string]map[string]struct{}),
		productCategories:       make(map[string][]string),
	}, nil
}

var _ datastore.ProductCursorKeyProvider = (*memdbDatastore)(nil)

func (m *memdbDatastore) ProductCursorKey(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", datastore.ErrProductCursorKeyUnavailable, err)
	}
	if len(m.productCursorKey) < 32 {
		return nil, datastore.ErrProductCursorKeyUnavailable
	}
	return append([]byte(nil), m.productCursorKey...), nil
}

func categoryProductKey(namespace, categoryUID string) string {
	return namespace + "\x00" + categoryUID
}

// ReplaceCategoryProductMembership atomically replaces a Product's resolved
// category/ancestor memberships. It is called after the authoritative status
// CAS succeeds, so retries are idempotent.
func (m *memdbDatastore) ReplaceCategoryProductMembership(_ context.Context, product *datastore.Product, categoryUIDs []string) error {
	if product == nil {
		return fmt.Errorf("%w: product is nil", datastore.ErrInvalidArgument)
	}
	m.categoryProductsMu.Lock()
	defer m.categoryProductsMu.Unlock()
	for _, key := range m.productCategories[product.UID] {
		if members := m.categoryProducts[key]; members != nil {
			delete(members, product.UID)
			if len(members) == 0 {
				delete(m.categoryProducts, key)
			}
		}
	}
	keys := make([]string, 0, len(categoryUIDs))
	seen := make(map[string]struct{}, len(categoryUIDs))
	for _, uid := range categoryUIDs {
		if uid == "" {
			continue
		}
		key := categoryProductKey(product.Namespace, uid)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if m.categoryProducts[key] == nil {
			m.categoryProducts[key] = make(map[string]struct{})
		}
		m.categoryProducts[key][product.UID] = struct{}{}
		keys = append(keys, key)
	}
	m.productCategories[product.UID] = keys
	return nil
}

func (m *memdbDatastore) ListCategoryProducts(_ context.Context, namespace, categoryUID string, page datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	page, err := page.BoundedProductPage()
	if err != nil {
		return nil, err
	}
	if page.First > datastore.DefaultPageSize {
		page.First = datastore.DefaultPageSize
	}
	if page.Last > datastore.DefaultPageSize {
		page.Last = datastore.DefaultPageSize
	}
	var after, before *datastore.PageCursor
	for _, bound := range []struct {
		value *string
		dest  **datastore.PageCursor
	}{{&page.After, &after}, {&page.Before, &before}} {
		if *bound.value == "" {
			continue
		}
		position, err := datastore.DecodeCategoryProductPosition(*bound.value)
		if err != nil || position.Inclusive {
			return nil, datastore.ErrInvalidArgument
		}
		uid, _, physical := strings.Cut(position.ID, "|")
		if _, err := uuid.Parse(uid); err != nil || !physical {
			return nil, datastore.ErrInvalidArgument
		}
		*bound.dest = position
	}
	m.categoryProductsMu.RLock()
	ids := make([]string, 0, len(m.categoryProducts[categoryProductKey(namespace, categoryUID)]))
	for uid := range m.categoryProducts[categoryProductKey(namespace, categoryUID)] {
		ids = append(ids, uid)
	}
	m.categoryProductsMu.RUnlock()
	txn := m.db.Txn(false)
	defer txn.Abort()
	items := make([]*datastore.Product, 0, len(ids))
	for _, uid := range ids {
		raw, err := txn.First("product", "id", uid)
		if err != nil || raw == nil {
			return nil, datastore.ErrProjectionNotReady
		}
		p := raw.(*datastore.Product)
		if p.Namespace != namespace {
			return nil, datastore.ErrProjectionNotReady
		}
		items = append(items, cloneProduct(p))
	}
	sort.Slice(items, func(i, j int) bool {
		return compareKeyset(items[i].CreationTimestamp, items[i].UID, items[j].CreationTimestamp, items[j].UID) > 0
	})
	window := make([]*datastore.Product, 0, len(items))
	result := &datastore.PageResult[datastore.Product]{}
	hasNextOutside := false
	for _, item := range items {
		inside := true
		compareBound := func(bound *datastore.PageCursor) int {
			uid, scope, _ := strings.Cut(bound.ID, "|")
			if cmp := compareKeyset(item.CreationTimestamp, item.UID, bound.CreatedAt, uid); cmp != 0 {
				return cmp
			}
			return strings.Compare("", scope)
		}
		if after != nil {
			cmp := compareBound(after)
			if cmp >= 0 {
				result.HasPrevious = true
				inside = false
			}
		}
		if before != nil {
			cmp := compareBound(before)
			if cmp <= 0 {
				hasNextOutside = true
				inside = false
			}
		}
		if inside {
			window = append(window, item)
		}
	}
	if len(window) > page.Limit() {
		if page.Last > 0 {
			result.HasPrevious = true
			window = window[len(window)-page.Limit():]
		} else {
			result.HasNext = true
			window = window[:page.Limit()]
		}
	}
	result.Items = window
	if page.Last > 0 {
		result.HasNext = result.HasNext || hasNextOutside
	}
	if len(result.Items) != 0 {
		first, last := result.Items[0], result.Items[len(result.Items)-1]
		result.StartCursor = &datastore.PageCursor{CreatedAt: first.CreationTimestamp, ID: first.UID + "|"}
		result.EndCursor = &datastore.PageCursor{CreatedAt: last.CreationTimestamp, ID: last.UID + "|"}
	} else {
		result.HasPrevious, result.HasNext = false, false
	}
	return result, nil
}

// RevokeSession records a revoked JTI until the caller-provided expiry.
func (m *memdbDatastore) RevokeSession(_ context.Context, jti string, expiresAt time.Time) error {
	m.sessionRevocationMu.Lock()
	m.sessionRevocations[jti] = expiresAt
	m.sessionRevocationMu.Unlock()
	return nil
}

// IsSessionRevoked reports live revocations and lazily removes expired rows.
func (m *memdbDatastore) IsSessionRevoked(_ context.Context, jti string) (bool, error) {
	m.sessionRevocationMu.RLock()
	expiresAt, ok := m.sessionRevocations[jti]
	m.sessionRevocationMu.RUnlock()
	if !ok {
		return false, nil
	}
	if time.Now().After(expiresAt) {
		m.sessionRevocationMu.Lock()
		delete(m.sessionRevocations, jti)
		m.sessionRevocationMu.Unlock()
		return false, nil
	}
	return true, nil
}

// ConsumeSession atomically revokes a JTI only if no live revocation exists.
func (m *memdbDatastore) ConsumeSession(_ context.Context, jti string, expiresAt time.Time) (bool, error) {
	m.sessionRevocationMu.Lock()
	defer m.sessionRevocationMu.Unlock()
	if current, ok := m.sessionRevocations[jti]; ok && time.Now().Before(current) {
		return false, nil
	}
	m.sessionRevocations[jti] = expiresAt
	return true, nil
}

func (m *memdbDatastore) Close() error { return nil }

func (m *memdbDatastore) CreateFile(ctx context.Context, f *datastore.File) error {
	if f == nil {
		return fmt.Errorf("%w: file is nil", datastore.ErrInvalidArgument)
	}
	m.fileMutationMu.Lock()
	defer m.fileMutationMu.Unlock()
	f = cloneFile(f)
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, f.Namespace, f.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	if err := checkTranslationTargetUID(txn, "File", f.UID); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("file", "id", f.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: file uid %s", datastore.ErrAlreadyExists, f.UID)
	}
	if raw, _ := txn.First("file", "name_namespace", f.Namespace, f.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: file %s/%s", datastore.ErrAlreadyExists, f.Namespace, f.Name)
	}
	payload, err := json.Marshal(f)
	if err != nil {
		txn.Abort()
		return fmt.Errorf("%w: serialize File journal payload: %v", datastore.ErrInvalidArgument, err)
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "file", cloneFile(f)); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert file: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, f.Namespace, f.RepositoryID, "File", f.UID, f.Name, f.ResourceVersion, f.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedFile(datastore.ResourceWatchAdded, f, nil, payload)
	return nil
}

func (m *memdbDatastore) GetFile(_ context.Context, uid string) (*datastore.File, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("file", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneFile(raw.(*datastore.File)), nil
}

func (m *memdbDatastore) GetFileByName(_ context.Context, namespace, name string) (*datastore.File, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("file", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneFile(raw.(*datastore.File)), nil
}

func (m *memdbDatastore) ListFiles(_ context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.File], error) {
	page, pageErr := page.BoundedProductPage()
	if pageErr != nil {
		return nil, pageErr
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get("file", "namespace", namespace)
	if err != nil {
		return nil, fmt.Errorf("memdb: list files: %w", err)
	}
	var all []*datastore.File
	for obj := it.Next(); obj != nil; obj = it.Next() {
		all = append(all, cloneFile(obj.(*datastore.File)))
	}
	return paginateSlice(all, page, func(f *datastore.File) (time.Time, string) { return f.CreationTimestamp, f.UID }), nil
}

func (m *memdbDatastore) UpdateFile(ctx context.Context, f *datastore.File, expectedResourceVersion string) error {
	if f == nil {
		return fmt.Errorf("%w: file is nil", datastore.ErrInvalidArgument)
	}
	m.fileMutationMu.Lock()
	defer m.fileMutationMu.Unlock()
	f = cloneFile(f)
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, f.Namespace, f.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	raw, _ := txn.First("file", "id", f.UID)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: file uid %s", datastore.ErrNotFound, f.UID)
	}
	if raw.(*datastore.File).ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return fmt.Errorf("%w: file uid %s", datastore.ErrConflict, f.UID)
	}
	previous := raw.(*datastore.File)
	if reflect.DeepEqual(previous, f) {
		txn.Abort()
		return nil
	}
	if raw, _ := txn.First("file", "name_namespace", f.Namespace, f.Name); raw != nil && raw.(*datastore.File).UID != f.UID {
		txn.Abort()
		return fmt.Errorf("%w: file %s/%s", datastore.ErrAlreadyExists, f.Namespace, f.Name)
	}
	payload, err := json.Marshal(f)
	if err != nil {
		txn.Abort()
		return fmt.Errorf("%w: serialize File journal payload: %v", datastore.ErrInvalidArgument, err)
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "file", cloneFile(f)); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: update file: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, f.Namespace, f.RepositoryID, "File", f.UID, f.Name, f.ResourceVersion, f.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedFile(datastore.ResourceWatchModified, f, previous.Labels, payload)
	return nil
}

func (m *memdbDatastore) DeleteFile(_ context.Context, uid string) error {
	return m.deleteFile(uid, "", false)
}

func (m *memdbDatastore) DeleteFileWithResourceVersion(_ context.Context, uid, expectedResourceVersion string) error {
	return m.deleteFile(uid, expectedResourceVersion, true)
}

func (m *memdbDatastore) deleteFile(uid, expectedResourceVersion string, checkResourceVersion bool) error {
	m.fileMutationMu.Lock()
	defer m.fileMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("file", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: file uid %s", datastore.ErrNotFound, uid)
	}
	if checkResourceVersion && raw.(*datastore.File).ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return datastore.ErrConflict
	}

	if err := deleteTranslationTarget(txn, "File", "file", uid, raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete file: %w", err)
	}
	file := raw.(*datastore.File)
	if err := deleteOwnerReferenceProjections(txn, "File", file.UID); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedFile(datastore.ResourceWatchDeleted, file, nil, nil)
	return nil
}

func (m *memdbDatastore) UpdateFileStatus(ctx context.Context, namespace, name string, patch datastore.FileStatusPatch) (*datastore.File, error) {
	m.fileMutationMu.Lock()
	defer m.fileMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, err := txn.First("file", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		txn.Abort()
		return nil, fmt.Errorf("%w: file %s/%s", datastore.ErrNotFound, namespace, name)
	}
	updated := cloneFile(raw.(*datastore.File))
	if err := datastore.ApplyFileStatusPatch(updated, patch); err != nil {
		txn.Abort()
		return nil, err
	}
	payload, err := json.Marshal(updated)
	if err != nil {
		txn.Abort()
		return nil, fmt.Errorf("%w: serialize File journal payload: %v", datastore.ErrInvalidArgument, err)
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "file", updated); err != nil {
		txn.Abort()
		return nil, fmt.Errorf("memdb: update file status: %w", err)
	}
	txn.Commit()
	m.recordCommittedFile(datastore.ResourceWatchModified, updated, raw.(*datastore.File).Labels, payload)
	return cloneFile(updated), nil
}

// ── helpers ───────────────────────────────────────────────────────────────────

// notFoundOrErr converts a nil result from txn.First into ErrNotFound,
// or propagates any actual error from the transaction.
func notFoundOrErr(err error) error {
	if err != nil {
		return fmt.Errorf("%w: %s", datastore.ErrNotFound, err.Error())
	}
	return datastore.ErrNotFound
}

// ── Product ───────────────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateProduct(ctx context.Context, p *datastore.Product) error {
	if p == nil {
		return fmt.Errorf("%w: product is nil", datastore.ErrInvalidArgument)
	}
	stored := cloneProduct(p)
	txn := m.db.Txn(true)
	if namespaceRow, err := txn.First("namespaces", "name", stored.Namespace); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: find Product Namespace: %w", err)
	} else if namespaceRow != nil {
		namespaceUID, err := uuid.Parse(namespaceRow.(*datastore.Namespace).UID)
		if err != nil || namespaceUID == uuid.Nil {
			txn.Abort()
			return fmt.Errorf("%w: invalid Product Namespace UID", datastore.ErrProjectionNotReady)
		}
		if stored.NamespaceUID != "" {
			requestedUID, err := uuid.Parse(stored.NamespaceUID)
			if err != nil || requestedUID != namespaceUID {
				txn.Abort()
				return fmt.Errorf("%w: Product Namespace identity mismatch", datastore.ErrConflict)
			}
		}
		stored.NamespaceUID = namespaceUID.String()
	}
	if err := catalogParentsActive(txn, p.Namespace, p.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	if err := checkTranslationTargetUID(txn, "Product", p.UID); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("product", "id", p.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: product uid %s", datastore.ErrAlreadyExists, p.UID)
	}
	if raw, _ := txn.First("product", "name_namespace", p.Namespace, p.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: product %s/%s", datastore.ErrAlreadyExists, p.Namespace, p.Name)
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "product", stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert product: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, stored.Namespace, stored.RepositoryID, "Product", stored.UID, stored.Name, stored.ResourceVersion, stored.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedProduct(datastore.ResourceWatchAdded, stored, nil)
	return nil
}

func (m *memdbDatastore) GetProduct(_ context.Context, uid string) (*datastore.Product, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("product", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneProduct(raw.(*datastore.Product)), nil
}

func (m *memdbDatastore) GetProductByName(_ context.Context, namespace, name string) (*datastore.Product, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("product", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneProduct(raw.(*datastore.Product)), nil
}

func (m *memdbDatastore) ListProducts(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	page, err := page.BoundedProductPage()
	if err != nil || namespace == "" || strings.ContainsRune(namespace, 0) {
		return nil, datastore.ErrInvalidArgument
	}

	txn := m.db.Txn(false)
	defer txn.Abort()
	namespaceRow, err := txn.First("namespaces", "name", namespace)
	if err != nil {
		return nil, fmt.Errorf("memdb: find Product Namespace: %w", err)
	}
	if namespaceRow == nil {
		if page.After != "" || page.Before != "" {
			return nil, fmt.Errorf("%w: invalid product page cursor", datastore.ErrInvalidArgument)
		}
		if page.NamespaceUID == "" {
			return &datastore.PageResult[datastore.Product]{Items: []*datastore.Product{}}, nil
		}
		return nil, fmt.Errorf("%w: Product Namespace binding is unavailable", datastore.ErrProjectionNotReady)
	}
	namespaceUUID, err := uuid.Parse(namespaceRow.(*datastore.Namespace).UID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid Product Namespace UID", datastore.ErrProjectionNotReady)
	}
	namespaceUID := namespaceUUID.String()
	if page.NamespaceUID != "" {
		requestedUID, err := uuid.Parse(page.NamespaceUID)
		if err != nil || requestedUID != namespaceUUID {
			return nil, fmt.Errorf("%w: Product Namespace identity is unproven", datastore.ErrProjectionNotReady)
		}
	}
	page.NamespaceUID = namespaceUID

	backward := page.Last > 0
	var after, before *datastore.PageCursor
	if page.After != "" || page.Before != "" {
		key, keyErr := m.ProductCursorKey(ctx)
		if keyErr != nil {
			return nil, keyErr
		}
		codec, codecErr := datastore.NewProductCursorCodec(key)
		if codecErr != nil {
			return nil, codecErr
		}
		for _, bound := range []struct {
			encoded string
			dest    **datastore.PageCursor
		}{{page.After, &after}, {page.Before, &before}} {
			if bound.encoded == "" {
				continue
			}
			*bound.dest, err = decodeProductListingCursor(codec, bound.encoded, datastore.ProductCursorScope{
				SchemaGeneration: datastore.ProductCursorSchemaGeneration,
				NamespaceUID:     namespaceUID,
			})
			if err != nil {
				return nil, fmt.Errorf("%w: invalid product page cursor", datastore.ErrInvalidArgument)
			}
		}
	}
	position := after
	if backward {
		position = before
	}

	const index = "namespace_uid_order"
	positionKey := func(cursor *datastore.PageCursor) []byte {
		return namespaceUIDOrderKey(namespace, page.NamespaceUID, cursor.CreatedAt, cursor.ID)
	}
	start := string(namespaceUIDOrderPrefix(namespace, page.NamespaceUID))
	if backward {
		start += "\xff"
	}
	if position != nil {
		start = string(positionKey(position))
	}
	var it gomemdb.ResultIterator
	if backward {
		it, err = txn.ReverseLowerBound("product", index, start)
	} else {
		it, err = txn.LowerBound("product", index, start)
	}
	if err != nil {
		return nil, fmt.Errorf("memdb: list products: %w", err)
	}

	items := make([]*datastore.Product, 0, page.Limit()+1)
	for len(items) <= page.Limit() {
		obj := it.Next()
		if obj == nil {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		product := obj.(*datastore.Product)
		if product.Namespace != namespace || product.NamespaceUID != page.NamespaceUID {
			break
		}
		if after != nil && (compareKeyset(product.CreationTimestamp, product.UID, after.CreatedAt, after.ID) > 0 ||
			(!after.Inclusive && compareKeyset(product.CreationTimestamp, product.UID, after.CreatedAt, after.ID) == 0)) {
			if backward {
				break
			}
			continue
		}
		if before != nil && (compareKeyset(product.CreationTimestamp, product.UID, before.CreatedAt, before.ID) < 0 ||
			(!before.Inclusive && compareKeyset(product.CreationTimestamp, product.UID, before.CreatedAt, before.ID) == 0)) {
			if !backward {
				break
			}
			continue
		}
		items = append(items, cloneProduct(product))
	}

	result := &datastore.PageResult[datastore.Product]{Items: items}
	if backward {
		if len(items) > page.Limit() {
			result.Items = result.Items[:page.Limit()]
			result.HasPrevious = true
		}
		for i, j := 0, len(result.Items)-1; i < j; i, j = i+1, j-1 {
			result.Items[i], result.Items[j] = result.Items[j], result.Items[i]
		}
	} else {
		if len(items) > page.Limit() {
			result.Items = result.Items[:page.Limit()]
			result.HasNext = true
		}
	}
	// Cursor flags reflect rows outside the filtered window, while the
	// direction's other flag reflects truncation inside that window.
	for _, bound := range []struct {
		position *datastore.PageCursor
		reverse  bool
		flag     *bool
	}{{after, true, &result.HasPrevious}, {before, false, &result.HasNext}} {
		if bound.position == nil || (!bound.reverse && !backward) {
			continue
		}
		key := string(positionKey(bound.position))
		var opposite gomemdb.ResultIterator
		if bound.reverse {
			opposite, err = txn.ReverseLowerBound("product", index, key)
		} else {
			opposite, err = txn.LowerBound("product", index, key)
		}
		if err != nil {
			return nil, fmt.Errorf("memdb: list products: %w", err)
		}
		obj := opposite.Next()
		if obj != nil && bound.position.Inclusive {
			product := obj.(*datastore.Product)
			if compareKeyset(product.CreationTimestamp, product.UID, bound.position.CreatedAt, bound.position.ID) == 0 {
				obj = opposite.Next()
			}
		}
		if obj != nil {
			product := obj.(*datastore.Product)
			*bound.flag = *bound.flag || (product.Namespace == namespace && product.NamespaceUID == page.NamespaceUID)
		}
	}
	if len(result.Items) > 0 {
		first, last := result.Items[0], result.Items[len(result.Items)-1]
		result.StartCursor = &datastore.PageCursor{CreatedAt: first.CreationTimestamp, ID: first.UID}
		result.EndCursor = &datastore.PageCursor{CreatedAt: last.CreationTimestamp, ID: last.UID}
	} else {
		if result.HasPrevious {
			result.StartCursor = inclusiveReverseBound(after, true)
		}
		if result.HasNext {
			result.EndCursor = inclusiveReverseBound(before, false)
		}
	}
	if (result.HasPrevious && result.StartCursor == nil) || (result.HasNext && result.EndCursor == nil) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (m *memdbDatastore) UpdateProduct(ctx context.Context, p *datastore.Product, expectedResourceVersion string) error {
	if p == nil {
		return fmt.Errorf("%w: product is nil", datastore.ErrInvalidArgument)
	}
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, p.Namespace, p.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	raw, _ := txn.First("product", "id", p.UID)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: product uid %s", datastore.ErrNotFound, p.UID)
	}
	candidate := cloneProduct(p)
	if candidate.NamespaceUID == "" {
		candidate.NamespaceUID = raw.(*datastore.Product).NamespaceUID
	}
	if err := datastore.ValidateProductMutationIdentity(raw.(*datastore.Product), candidate); err != nil {
		txn.Abort()
		return err
	}
	if err := datastore.ValidateCatalogUpdateVersion(raw.(*datastore.Product).ResourceVersion, expectedResourceVersion, p.ResourceVersion); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("product", "name_namespace", p.Namespace, p.Name); raw != nil && raw.(*datastore.Product).UID != p.UID {
		txn.Abort()
		return fmt.Errorf("%w: product %s/%s", datastore.ErrAlreadyExists, p.Namespace, p.Name)
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "product", candidate); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: update product: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, p.Namespace, p.RepositoryID, "Product", p.UID, p.Name, p.ResourceVersion, p.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedProduct(datastore.ResourceWatchModified, candidate, raw.(*datastore.Product).Labels)
	return nil
}

func (m *memdbDatastore) UpdateProductStatus(ctx context.Context, namespace, name string, patch datastore.ProductStatusPatch) (*datastore.Product, error) {
	txn := m.db.Txn(true)
	raw, err := txn.First("product", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		txn.Abort()
		return nil, fmt.Errorf("%w: product %s/%s", datastore.ErrNotFound, namespace, name)
	}
	updated := cloneProduct(raw.(*datastore.Product))
	if err := datastore.ApplyProductStatusPatch(updated, patch); err != nil {
		txn.Abort()
		return nil, err
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "product", updated); err != nil {
		txn.Abort()
		return nil, fmt.Errorf("memdb: update product status: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, updated.Namespace, updated.RepositoryID, "Product", updated.UID, updated.Name, updated.ResourceVersion, updated.OwnerReferences); err != nil {
		txn.Abort()
		return nil, err
	}
	txn.Commit()
	m.recordCommittedProduct(datastore.ResourceWatchModified, updated, raw.(*datastore.Product).Labels)
	return cloneProduct(updated), nil
}

func (m *memdbDatastore) DeleteProduct(_ context.Context, uid string) error {
	return m.deleteProduct(uid, "", false)
}

func (m *memdbDatastore) DeleteProductWithResourceVersion(_ context.Context, uid, expectedResourceVersion string) error {
	return m.deleteProduct(uid, expectedResourceVersion, true)
}

// MarkProductTerminating is the durable first phase of foreground deletion.
// It advances only resourceVersion; generation remains authored-spec state.
func (m *memdbDatastore) MarkProductTerminating(ctx context.Context, uid, expectedResourceVersion, finalizer string, deletionTimestamp time.Time) (*datastore.Product, error) {
	txn := m.db.Txn(true)
	raw, _ := txn.First("product", "id", uid)
	if raw == nil {
		txn.Abort()
		return nil, fmt.Errorf("%w: product uid %s", datastore.ErrNotFound, uid)
	}
	current := raw.(*datastore.Product)
	if current.ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return nil, datastore.ErrConflict
	}
	if current.DeletionTimestamp != nil {
		result := cloneProduct(current)
		txn.Abort()
		return result, nil
	}
	updated := cloneProduct(current)
	when := deletionTimestamp.UTC()
	updated.DeletionTimestamp = &when
	if finalizer != "" {
		found := false
		for _, existing := range updated.Finalizers {
			if existing == finalizer {
				found = true
				break
			}
		}
		if !found {
			updated.Finalizers = append(updated.Finalizers, finalizer)
		}
	}
	datastore.AdvanceProductSystemVersion(updated)
	if err := insertTranslationMaterialTarget(ctx, txn, "product", updated); err != nil {
		txn.Abort()
		return nil, fmt.Errorf("memdb: mark product terminating: %w", err)
	}
	txn.Commit()
	m.recordCommittedProduct(datastore.ResourceWatchModified, updated, current.Labels)
	return cloneProduct(updated), nil
}

// CompleteProductDeletion performs the final expected-version removal after
// the Product controller has completed all foreground finalizers.
func (m *memdbDatastore) CompleteProductDeletion(ctx context.Context, uid, expectedResourceVersion string) error {
	return m.DeleteProductWithResourceVersion(ctx, uid, expectedResourceVersion)
}

func (m *memdbDatastore) deleteProduct(uid, expectedResourceVersion string, checkResourceVersion bool) error {
	txn := m.db.Txn(true)
	raw, _ := txn.First("product", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: product uid %s", datastore.ErrNotFound, uid)
	}
	if checkResourceVersion && raw.(*datastore.Product).ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return datastore.ErrConflict
	}
	product := raw.(*datastore.Product)
	if err := deleteOwnerReferenceProjections(txn, "Product", uid); err != nil {
		txn.Abort()
		return err
	}
	if err := deleteTranslationTarget(txn, "Product", "product", uid, raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete product: %w", err)
	}
	blocked, err := hasBlockingOwnerDependents(txn, datastore.OwnerReferenceScope{
		Namespace: product.Namespace, RepositoryID: product.RepositoryID,
	}, product.UID)
	if err != nil {
		txn.Abort()
		return err
	}
	if blocked {
		txn.Abort()
		return datastore.ErrConflict
	}
	txn.Commit()
	// Removal is intentionally idempotent; a retry after a partially completed
	// API mutation cannot leave a deleted Product visible in a category.
	_ = m.ReplaceCategoryProductMembership(context.Background(), raw.(*datastore.Product), nil)
	m.recordCommittedProduct(datastore.ResourceWatchDeleted, raw.(*datastore.Product), nil)
	return nil
}

// ── ProductVariant ────────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateProductVariant(ctx context.Context, v *datastore.ProductVariant) error {
	if v == nil {
		return fmt.Errorf("%w: product variant is nil", datastore.ErrInvalidArgument)
	}
	stored := cloneProductVariant(v)
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, v.Namespace, v.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	if err := checkTranslationTargetUID(txn, "ProductVariant", v.UID); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("product_variant", "id", v.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: product_variant uid %s", datastore.ErrAlreadyExists, v.UID)
	}
	if raw, _ := txn.First("product_variant", "name_namespace", v.Namespace, v.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: product_variant %s/%s", datastore.ErrAlreadyExists, v.Namespace, v.Name)
	}
	if v.SKU != "" {
		if raw, _ := txn.First("product_variant", "sku_namespace", v.Namespace, v.SKU); raw != nil {
			txn.Abort()
			return fmt.Errorf("%w: product_variant sku %s in namespace %s", datastore.ErrAlreadyExists, v.SKU, v.Namespace)
		}
	}
	if err := guardLegacyVariantRelationWrite(txn, stored); err != nil {
		txn.Abort()
		return err
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "product_variant", stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert product_variant: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, stored.Namespace, stored.RepositoryID, "ProductVariant", stored.UID, stored.Name, stored.ResourceVersion, stored.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedVariant(datastore.ResourceWatchAdded, stored, nil)
	return nil
}

func (m *memdbDatastore) GetProductVariant(_ context.Context, uid string) (*datastore.ProductVariant, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("product_variant", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneProductVariant(raw.(*datastore.ProductVariant)), nil
}

func (m *memdbDatastore) GetProductVariantByName(_ context.Context, namespace, name string) (*datastore.ProductVariant, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("product_variant", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneProductVariant(raw.(*datastore.ProductVariant)), nil
}

func (m *memdbDatastore) GetProductVariantBySKU(_ context.Context, namespace, sku string) (*datastore.ProductVariant, error) {
	if sku == "" {
		return nil, datastore.ErrInvalidArgument
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("product_variant", "sku_namespace", namespace, sku)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneProductVariant(raw.(*datastore.ProductVariant)), nil
}

func (m *memdbDatastore) ListProductVariants(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.ProductVariant], error) {
	result, err := m.variantPage(ctx, namespace, "", "namespace", page, true)
	if err != nil {
		return nil, err
	}
	return &result.PageResult, nil
}

func (m *memdbDatastore) ListProductVariantsByProductRef(_ context.Context, namespace, productRefName string) ([]*datastore.ProductVariant, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get("product_variant", "product_ref", namespace, productRefName)
	if err != nil {
		return nil, fmt.Errorf("memdb: list product_variants by product_ref: %w", err)
	}
	var result []*datastore.ProductVariant
	for obj := it.Next(); obj != nil; obj = it.Next() {
		result = append(result, cloneProductVariant(obj.(*datastore.ProductVariant)))
	}
	return result, nil
}

func (m *memdbDatastore) UpdateProductVariant(ctx context.Context, v *datastore.ProductVariant, expectedResourceVersion string) error {
	if v == nil {
		return fmt.Errorf("%w: product variant is nil", datastore.ErrInvalidArgument)
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, v.Namespace, v.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	raw, _ := txn.First("product_variant", "id", v.UID)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: product_variant uid %s", datastore.ErrNotFound, v.UID)
	}
	existing := raw.(*datastore.ProductVariant)
	if existing.DeletionTimestamp != nil || existing.Namespace != v.Namespace || existing.Name != v.Name ||
		(existing.SKU != "" && existing.SKU != v.SKU) {
		txn.Abort()
		return datastore.ErrConflict
	}
	if raw.(*datastore.ProductVariant).WriteFence != "" || len(raw.(*datastore.ProductVariant).MutationIntent) != 0 {
		txn.Abort()
		return datastore.ErrConflict
	}
	for _, variant := range []*datastore.ProductVariant{raw.(*datastore.ProductVariant), v} {
		if err := guardLegacyVariantRelationWrite(txn, variant); err != nil {
			txn.Abort()
			return err
		}
	}
	if err := datastore.ValidateCatalogUpdateVersion(raw.(*datastore.ProductVariant).ResourceVersion, expectedResourceVersion, v.ResourceVersion); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("product_variant", "name_namespace", v.Namespace, v.Name); raw != nil && raw.(*datastore.ProductVariant).UID != v.UID {
		txn.Abort()
		return fmt.Errorf("%w: product_variant %s/%s", datastore.ErrAlreadyExists, v.Namespace, v.Name)
	}
	if v.SKU != "" {
		if raw, _ := txn.First("product_variant", "sku_namespace", v.Namespace, v.SKU); raw != nil && raw.(*datastore.ProductVariant).UID != v.UID {
			txn.Abort()
			return fmt.Errorf("%w: product_variant sku %s in namespace %s", datastore.ErrAlreadyExists, v.SKU, v.Namespace)
		}
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "product_variant", cloneProductVariant(v)); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: update product_variant: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, v.Namespace, v.RepositoryID, "ProductVariant", v.UID, v.Name, v.ResourceVersion, v.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedVariant(datastore.ResourceWatchModified, v, raw.(*datastore.ProductVariant).Labels)
	return nil
}

func (m *memdbDatastore) DeleteProductVariant(_ context.Context, uid string) error {
	return m.deleteProductVariant(uid, "", false)
}

func (m *memdbDatastore) DeleteProductVariantWithResourceVersion(_ context.Context, uid, expectedResourceVersion string) error {
	return m.deleteProductVariant(uid, expectedResourceVersion, true)
}

func (m *memdbDatastore) deleteProductVariant(uid, expectedResourceVersion string, checkResourceVersion bool) error {
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("product_variant", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: product_variant uid %s", datastore.ErrNotFound, uid)
	}
	if raw.(*datastore.ProductVariant).WriteFence != "" || len(raw.(*datastore.ProductVariant).MutationIntent) != 0 {
		txn.Abort()
		return datastore.ErrConflict
	}
	if err := guardLegacyVariantRelationWrite(txn, raw.(*datastore.ProductVariant)); err != nil {
		txn.Abort()
		return err
	}
	if checkResourceVersion && raw.(*datastore.ProductVariant).ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return datastore.ErrConflict
	}
	if err := deleteOwnerReferenceProjections(txn, "ProductVariant", uid); err != nil {
		txn.Abort()
		return err
	}
	if err := deleteTranslationTarget(txn, "ProductVariant", "product_variant", uid, raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete product_variant: %w", err)
	}
	txn.Commit()
	m.recordCommittedVariant(datastore.ResourceWatchDeleted, raw.(*datastore.ProductVariant), nil)
	return nil
}

// ── CategoryTaxonomy ──────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateCategoryTaxonomy(ctx context.Context, c *datastore.CategoryTaxonomy) error {
	if c == nil {
		return fmt.Errorf("%w: category taxonomy is nil", datastore.ErrInvalidArgument)
	}
	m.categoryMutationMu.Lock()
	defer m.categoryMutationMu.Unlock()
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, c.Namespace, c.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	if err := checkTranslationTargetUID(txn, "CategoryTaxonomy", c.UID); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("category_taxonomy", "id", c.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: category_taxonomy uid %s", datastore.ErrAlreadyExists, c.UID)
	}
	if raw, _ := txn.First("category_taxonomy", "name_namespace", c.Namespace, c.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: category_taxonomy %s/%s", datastore.ErrAlreadyExists, c.Namespace, c.Name)
	}
	if c.CreationTimestamp.IsZero() {
		c.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	}
	stored := cloneCategoryTaxonomy(c)
	stored.CreationTimestamp = stored.CreationTimestamp.UTC().Truncate(time.Millisecond)
	if err := insertTranslationMaterialTarget(ctx, txn, "category_taxonomy", stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert category_taxonomy: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, stored.Namespace, stored.RepositoryID, "CategoryTaxonomy", stored.UID, stored.Name, stored.ResourceVersion, stored.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedCategoryTaxonomy(datastore.ResourceWatchAdded, stored, nil)
	return nil
}

func (m *memdbDatastore) GetCategoryTaxonomy(_ context.Context, uid string) (*datastore.CategoryTaxonomy, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("category_taxonomy", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneCategoryTaxonomy(raw.(*datastore.CategoryTaxonomy)), nil
}

func (m *memdbDatastore) GetCategoryTaxonomyByName(_ context.Context, namespace, name string) (*datastore.CategoryTaxonomy, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("category_taxonomy", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneCategoryTaxonomy(raw.(*datastore.CategoryTaxonomy)), nil
}

func (m *memdbDatastore) ListCategoryTaxonomies(_ context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.CategoryTaxonomy], error) {
	page, pageErr := page.BoundedProductPage()
	if pageErr != nil {
		return nil, pageErr
	}
	if err := datastore.RejectClosureCursors(page); err != nil {
		return nil, err
	}
	txn := m.db.Txn(false)
	defer txn.Abort()

	var it gomemdb.ResultIterator
	var err error
	if namespace != "" {
		it, err = txn.Get("category_taxonomy", "namespace", namespace)
	} else {
		it, err = txn.Get("category_taxonomy", "id")
	}
	if err != nil {
		return nil, fmt.Errorf("memdb: list category_taxonomies: %w", err)
	}
	var all []*datastore.CategoryTaxonomy
	for obj := it.Next(); obj != nil; obj = it.Next() {
		all = append(all, cloneCategoryTaxonomy(obj.(*datastore.CategoryTaxonomy)))
	}
	return paginateSlice(all, page, func(c *datastore.CategoryTaxonomy) (time.Time, string) {
		return c.CreationTimestamp, c.UID
	}), nil
}

func (m *memdbDatastore) UpdateCategoryTaxonomy(ctx context.Context, c *datastore.CategoryTaxonomy, expectedResourceVersion string) error {
	if c == nil {
		return fmt.Errorf("%w: category taxonomy is nil", datastore.ErrInvalidArgument)
	}
	m.categoryMutationMu.Lock()
	defer m.categoryMutationMu.Unlock()
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, c.Namespace, c.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	previous, _ := txn.First("category_taxonomy", "id", c.UID)
	if previous == nil {
		txn.Abort()
		return fmt.Errorf("%w: category_taxonomy uid %s", datastore.ErrNotFound, c.UID)
	}
	existing := previous.(*datastore.CategoryTaxonomy)
	if !c.CreationTimestamp.IsZero() && (existing.Namespace != c.Namespace ||
		!existing.CreationTimestamp.Truncate(time.Millisecond).Equal(c.CreationTimestamp.Truncate(time.Millisecond))) {
		txn.Abort()
		return fmt.Errorf("%w: category_taxonomy %s/%s", datastore.ErrNotFound, c.Namespace, c.UID)
	}
	if existing.Namespace != c.Namespace || existing.Name != c.Name {
		txn.Abort()
		return fmt.Errorf("%w: category taxonomy identity is immutable", datastore.ErrConflict)
	}
	if err := datastore.ValidateCatalogUpdateVersion(existing.ResourceVersion, expectedResourceVersion, c.ResourceVersion); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("category_taxonomy", "name_namespace", c.Namespace, c.Name); raw != nil && raw.(*datastore.CategoryTaxonomy).UID != c.UID {
		txn.Abort()
		return fmt.Errorf("%w: category_taxonomy %s/%s", datastore.ErrAlreadyExists, c.Namespace, c.Name)
	}
	stored := cloneCategoryTaxonomy(c)
	stored.CreationTimestamp = existing.CreationTimestamp
	if err := insertTranslationMaterialTarget(ctx, txn, "category_taxonomy", stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: update category_taxonomy: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, c.Namespace, c.RepositoryID, "CategoryTaxonomy", c.UID, c.Name, c.ResourceVersion, c.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedCategoryTaxonomy(datastore.ResourceWatchModified, stored, previous.(*datastore.CategoryTaxonomy).Labels)
	return nil
}

func (m *memdbDatastore) UpdateCategoryTaxonomyStatus(ctx context.Context, namespace, name string, patch datastore.CategoryTaxonomyStatusPatch) (*datastore.CategoryTaxonomy, error) {
	m.categoryMutationMu.Lock()
	defer m.categoryMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, err := txn.First("category_taxonomy", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		txn.Abort()
		return nil, fmt.Errorf("%w: category_taxonomy %s/%s", datastore.ErrNotFound, namespace, name)
	}
	updated := cloneCategoryTaxonomy(raw.(*datastore.CategoryTaxonomy))

	if applyErr := datastore.ApplyCategoryTaxonomyStatusPatch(updated, patch); applyErr != nil {
		txn.Abort()
		return nil, applyErr
	}

	if insErr := insertTranslationMaterialTarget(ctx, txn, "category_taxonomy", updated); insErr != nil {
		txn.Abort()
		return nil, fmt.Errorf("memdb: update category_taxonomy status: %w", insErr)
	}
	if err := syncOwnerReferenceProjections(txn, updated.Namespace, updated.RepositoryID, "CategoryTaxonomy", updated.UID, updated.Name, updated.ResourceVersion, updated.OwnerReferences); err != nil {
		txn.Abort()
		return nil, err
	}
	if patch.Resolved != nil {
		if err := syncCategoryAncestorIndex(txn, updated); err != nil {
			txn.Abort()
			return nil, err
		}
	}
	txn.Commit()
	m.recordCommittedCategoryTaxonomy(datastore.ResourceWatchModified, updated, raw.(*datastore.CategoryTaxonomy).Labels)
	return cloneCategoryTaxonomy(updated), nil
}

func (m *memdbDatastore) DeleteCategoryTaxonomy(_ context.Context, uid string) error {
	m.categoryMutationMu.Lock()
	defer m.categoryMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("category_taxonomy", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: category_taxonomy uid %s", datastore.ErrNotFound, uid)
	}
	if err := deleteOwnerReferenceProjections(txn, "CategoryTaxonomy", uid); err != nil {
		txn.Abort()
		return err
	}
	if err := deleteCategoryAncestorRows(txn, raw.(*datastore.CategoryTaxonomy)); err != nil {
		txn.Abort()
		return err
	}
	if err := deleteTranslationTarget(txn, "CategoryTaxonomy", "category_taxonomy", uid, raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete category_taxonomy: %w", err)
	}
	txn.Commit()
	m.recordCommittedCategoryTaxonomy(datastore.ResourceWatchDeleted, raw.(*datastore.CategoryTaxonomy), nil)
	return nil
}

// ── Collection ────────────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateCollection(ctx context.Context, c *datastore.Collection) error {
	if c == nil {
		return fmt.Errorf("%w: collection is nil", datastore.ErrInvalidArgument)
	}
	stored := cloneCollection(c)
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, c.Namespace, c.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	if err := checkTranslationTargetUID(txn, "Collection", c.UID); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("collection", "id", c.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: collection uid %s", datastore.ErrAlreadyExists, c.UID)
	}
	if raw, _ := txn.First("collection", "name_namespace", c.Namespace, c.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: collection %s/%s", datastore.ErrAlreadyExists, c.Namespace, c.Name)
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "collection", stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert collection: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, stored.Namespace, stored.RepositoryID, "Collection", stored.UID, stored.Name, stored.ResourceVersion, stored.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedCollection(datastore.ResourceWatchAdded, stored, nil)
	return nil
}

func (m *memdbDatastore) GetCollection(_ context.Context, uid string) (*datastore.Collection, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("collection", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneCollection(raw.(*datastore.Collection)), nil
}

func (m *memdbDatastore) GetCollectionByName(_ context.Context, namespace, name string) (*datastore.Collection, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("collection", "name_namespace", namespace, name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneCollection(raw.(*datastore.Collection)), nil
}

func (m *memdbDatastore) ListCollections(_ context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Collection], error) {
	page, pageErr := page.BoundedProductPage()
	if pageErr != nil {
		return nil, pageErr
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get("collection", "namespace", namespace)
	if err != nil {
		return nil, fmt.Errorf("memdb: list collections: %w", err)
	}
	var all []*datastore.Collection
	for obj := it.Next(); obj != nil; obj = it.Next() {
		all = append(all, cloneCollection(obj.(*datastore.Collection)))
	}
	return paginateSlice(all, page, func(c *datastore.Collection) (time.Time, string) {
		return c.CreationTimestamp, c.UID
	}), nil
}

func (m *memdbDatastore) UpdateCollection(ctx context.Context, c *datastore.Collection, expectedResourceVersion string) error {
	if c == nil {
		return fmt.Errorf("%w: collection is nil", datastore.ErrInvalidArgument)
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	if err := catalogParentsActive(txn, c.Namespace, c.RepositoryID); err != nil {
		txn.Abort()
		return err
	}
	raw, _ := txn.First("collection", "id", c.UID)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: collection uid %s", datastore.ErrNotFound, c.UID)
	}
	if err := datastore.ValidateCatalogUpdateVersion(raw.(*datastore.Collection).ResourceVersion, expectedResourceVersion, c.ResourceVersion); err != nil {
		txn.Abort()
		return err
	}
	if raw, _ := txn.First("collection", "name_namespace", c.Namespace, c.Name); raw != nil && raw.(*datastore.Collection).UID != c.UID {
		txn.Abort()
		return fmt.Errorf("%w: collection %s/%s", datastore.ErrAlreadyExists, c.Namespace, c.Name)
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "collection", cloneCollection(c)); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: update collection: %w", err)
	}
	if err := syncOwnerReferenceProjections(txn, c.Namespace, c.RepositoryID, "Collection", c.UID, c.Name, c.ResourceVersion, c.OwnerReferences); err != nil {
		txn.Abort()
		return err
	}
	txn.Commit()
	m.recordCommittedCollection(datastore.ResourceWatchModified, c, raw.(*datastore.Collection).Labels)
	return nil
}

func (m *memdbDatastore) DeleteCollection(_ context.Context, uid string) error {
	return m.deleteCollection(uid, "", false)
}

func (m *memdbDatastore) DeleteCollectionWithResourceVersion(_ context.Context, uid, expectedResourceVersion string) error {
	return m.deleteCollection(uid, expectedResourceVersion, true)
}

func (m *memdbDatastore) deleteCollection(uid, expectedResourceVersion string, checkResourceVersion bool) error {
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("collection", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: collection uid %s", datastore.ErrNotFound, uid)
	}
	if checkResourceVersion && raw.(*datastore.Collection).ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return datastore.ErrConflict
	}
	if err := deleteOwnerReferenceProjections(txn, "Collection", uid); err != nil {
		txn.Abort()
		return err
	}
	if err := deleteTranslationTarget(txn, "Collection", "collection", uid, raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete collection: %w", err)
	}
	txn.Commit()
	m.recordCommittedCollection(datastore.ResourceWatchDeleted, raw.(*datastore.Collection), nil)
	return nil
}

func (m *memdbDatastore) ListProductsByLabelSelector(_ context.Context, namespace string, selector catalog.LabelSelector) ([]*datastore.Product, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get("product", "namespace", namespace)
	if err != nil {
		return nil, fmt.Errorf("memdb: list products by selector: %w", err)
	}
	var result []*datastore.Product
	for obj := it.Next(); obj != nil; obj = it.Next() {
		p := obj.(*datastore.Product)
		if catalog.MatchesLabels(&selector, p.Labels) {
			result = append(result, cloneProduct(p))
		}
	}
	// Callers (e.g. resolver.BuildProductConnectionFromSlice) require
	// products pre-sorted by (CreationTimestamp DESC, UID DESC) before
	// applying a first/last page limit — the memdb "namespace" index
	// iterates in UID order, not creation order, so without this sort a
	// selector matching more items than the page size silently truncates
	// to an arbitrary (UID-lexical) subset instead of the newest N. The
	// ScyllaDB backend gets this for free by paginating through the
	// already-sorted ListProducts stream.
	sort.Slice(result, func(i, j int) bool {
		cmp := result[i].CreationTimestamp.Compare(result[j].CreationTimestamp)
		if cmp != 0 {
			return cmp > 0 // DESC
		}
		return result[i].UID > result[j].UID // DESC
	})
	return result, nil
}

// ── Namespace ─────────────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateNamespace(_ context.Context, ns *datastore.Namespace) error {
	if ns == nil {
		return fmt.Errorf("%w: namespace is nil", datastore.ErrInvalidArgument)
	}
	datastore.NormalizeNamespaceCreateContract(ns, time.Now())
	if ns.UID == "" {
		return fmt.Errorf("%w: namespace uid is empty", datastore.ErrInvalidArgument)
	}
	m.namespaceMutationMu.Lock()
	defer m.namespaceMutationMu.Unlock()
	stored := normalizedNamespaceCopy(ns)
	txn := m.db.Txn(true)
	if raw, _ := txn.First("namespaces", "id", ns.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace uid %s", datastore.ErrAlreadyExists, ns.UID)
	}
	if raw, _ := txn.First("namespaces", "name", ns.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace name %s", datastore.ErrAlreadyExists, ns.Name)
	}
	if err := txn.Insert("namespaces", stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert namespace: %w", err)
	}
	txn.Commit()
	m.recordCommittedNamespace(datastore.NamespaceWatchAdded, stored, nil)
	return nil
}

func (m *memdbDatastore) GetNamespace(_ context.Context, uid string) (*datastore.Namespace, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("namespaces", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return normalizedNamespaceCopy(raw.(*datastore.Namespace)), nil
}

func (m *memdbDatastore) GetNamespaceByName(_ context.Context, name string) (*datastore.Namespace, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("namespaces", "name", name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return normalizedNamespaceCopy(raw.(*datastore.Namespace)), nil
}

func (m *memdbDatastore) ListNamespaces(_ context.Context, page datastore.PageParams) (*datastore.PageResult[datastore.Namespace], error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get("namespaces", "id")
	if err != nil {
		return nil, fmt.Errorf("memdb: list namespaces: %w", err)
	}
	var all []*datastore.Namespace
	for obj := it.Next(); obj != nil; obj = it.Next() {
		all = append(all, normalizedNamespaceCopy(obj.(*datastore.Namespace)))
	}
	return paginateSlice(all, page, func(ns *datastore.Namespace) (time.Time, string) {
		return ns.CreationTimestamp, ns.UID
	}), nil
}

func (m *memdbDatastore) UpdateNamespace(_ context.Context, ns *datastore.Namespace, expectedResourceVersion string) error {
	if ns == nil {
		return fmt.Errorf("%w: namespace is nil", datastore.ErrInvalidArgument)
	}
	datastore.NormalizeNamespaceContract(ns)
	m.namespaceMutationMu.Lock()
	defer m.namespaceMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("namespaces", "id", ns.UID)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace uid %s", datastore.ErrNotFound, ns.UID)
	}
	current := normalizedNamespaceCopy(raw.(*datastore.Namespace))
	if current.DeletionTimestamp != nil && ns.DeletionTimestamp == nil {
		txn.Abort()
		return datastore.ErrConflict
	}
	if current.Name != ns.Name {
		txn.Abort()
		return datastore.ErrConflict
	}
	if (ns.DeletionTimestamp != nil || datastore.HasDeletionIntent(ns.Status)) &&
		current.DeletionTimestamp == nil && !datastore.HasDeletionIntent(current.Status) {
		if err := namespaceDeletionCheck(txn, current); err != nil {
			txn.Abort()
			return err
		}
	}
	status, err := datastore.MergeNamespaceInfrastructureStatus(current, ns)
	if err != nil {
		txn.Abort()
		return err
	}
	ns.Status = status
	if current.ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return datastore.ErrConflict
	}
	if raw, _ := txn.First("namespaces", "name", ns.Name); raw != nil && raw.(*datastore.Namespace).UID != ns.UID {
		txn.Abort()
		return fmt.Errorf("%w: namespace name %s", datastore.ErrAlreadyExists, ns.Name)
	}
	if err := txn.Insert("namespaces", normalizedNamespaceCopy(ns)); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: update namespace: %w", err)
	}
	txn.Commit()
	m.recordCommittedNamespace(datastore.NamespaceWatchModified, ns, current.Labels)
	return nil
}

func (m *memdbDatastore) MarkNamespaceDeletion(_ context.Context, ns *datastore.Namespace, expectedResourceVersion string) error {
	if ns == nil || ns.DeletionTimestamp == nil {
		return fmt.Errorf("%w: namespace is nil", datastore.ErrInvalidArgument)
	}
	datastore.NormalizeNamespaceContract(ns)
	m.namespaceMutationMu.Lock()
	defer m.namespaceMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("namespaces", "id", ns.UID)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace uid %s", datastore.ErrNotFound, ns.UID)
	}
	current := normalizedNamespaceCopy(raw.(*datastore.Namespace))
	if current.ResourceVersion != expectedResourceVersion || ns.Name != current.Name {
		txn.Abort()
		return datastore.ErrConflict
	}
	if current.DeletionTimestamp != nil {
		txn.Abort()
		return datastore.ErrNamespaceNotActive
	}
	if err := namespaceDeletionCheck(txn, current); err != nil {
		txn.Abort()
		return err
	}
	status, err := datastore.PreserveDeletionStatus(current.Status, ns.Status)
	if err != nil {
		txn.Abort()
		return err
	}
	ns.Status = status
	if err := txn.Insert("namespaces", normalizedNamespaceCopy(ns)); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: mark namespace deletion: %w", err)
	}
	txn.Commit()
	m.recordCommittedNamespace(datastore.NamespaceWatchModified, ns, current.Labels)
	return nil
}

func (m *memdbDatastore) DeleteNamespace(_ context.Context, uid string) error {
	m.namespaceMutationMu.Lock()
	defer m.namespaceMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("namespaces", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace uid %s", datastore.ErrNotFound, uid)
	}
	if err := txn.Delete("namespaces", raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete namespace: %w", err)
	}
	deleted := normalizedNamespaceCopy(raw.(*datastore.Namespace))
	txn.Commit()
	m.recordCommittedNamespace(datastore.NamespaceWatchDeleted, deleted, nil)
	return nil
}

func (m *memdbDatastore) DeleteNamespaceWithResourceVersion(_ context.Context, uid, expectedResourceVersion string) error {
	m.namespaceMutationMu.Lock()
	defer m.namespaceMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("namespaces", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace uid %s", datastore.ErrNotFound, uid)
	}
	current := raw.(*datastore.Namespace)
	if current.ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return datastore.ErrConflict
	}
	if current.DeletionTimestamp == nil || !datastore.DeletionFinalizersClear(current.Finalizers, datastore.NamespaceForegroundDeletionFinalizer) {
		txn.Abort()
		return datastore.ErrConflict
	}
	if repository, err := txn.First("repository", "namespace", current.Name); err != nil || repository != nil {
		txn.Abort()
		if err != nil {
			return err
		}
		return datastore.ErrNamespaceNotEmpty
	}
	if err := txn.Delete("namespaces", raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete namespace with resource version: %w", err)
	}
	deleted := normalizedNamespaceCopy(current)
	txn.Commit()
	m.recordCommittedNamespace(datastore.NamespaceWatchDeleted, deleted, nil)
	return nil
}

func (m *memdbDatastore) HasRepositories(_ context.Context, namespace string) (bool, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("repository", "namespace", namespace)
	if err != nil {
		return false, fmt.Errorf("memdb: has repositories: %w", err)
	}
	return raw != nil, nil
}

func normalizedNamespaceCopy(namespace *datastore.Namespace) *datastore.Namespace {
	if namespace == nil {
		return nil
	}
	clone := *namespace
	clone.Labels = cloneStringMap(namespace.Labels)
	clone.Annotations = cloneStringMap(namespace.Annotations)
	clone.OwnerReferences = append([]byte(nil), namespace.OwnerReferences...)
	clone.Spec = append([]byte(nil), namespace.Spec...)
	clone.Status = append([]byte(nil), namespace.Status...)
	clone.Finalizers = append([]string(nil), namespace.Finalizers...)
	clone.DeletionTimestamp = cloneTimePointer(namespace.DeletionTimestamp)
	datastore.NormalizeNamespaceContract(&clone)
	return &clone
}

// ── Repository ────────────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateRepository(_ context.Context, r *datastore.Repository) error {
	return m.createRepository(r, false)
}

func (m *memdbDatastore) CreateRepositoryInActiveNamespace(_ context.Context, r *datastore.Repository) error {
	return m.createRepository(r, true)
}

func (m *memdbDatastore) createRepository(r *datastore.Repository, requireActiveNamespace bool) error {
	m.repositoryMutationMu.Lock()
	defer m.repositoryMutationMu.Unlock()
	if r == nil {
		return fmt.Errorf("%w: repository is nil", datastore.ErrInvalidArgument)
	}
	datastore.NormalizeRepositoryContract(r)
	if r.UID == "" {
		return fmt.Errorf("%w: repository uid is empty", datastore.ErrInvalidArgument)
	}
	stored := normalizedRepositoryCopy(r)
	txn := m.db.Txn(true)
	if deleted, err := txn.First("deleted_repository", "id", r.UID); err != nil || deleted != nil {
		txn.Abort()
		if err != nil {
			return err
		}
		return datastore.ErrConflict
	}
	{
		rawNamespace, err := txn.First("namespaces", "name", r.Namespace)
		if err != nil {
			txn.Abort()
			return fmt.Errorf("memdb: repository namespace lookup: %w", err)
		}
		if rawNamespace == nil && requireActiveNamespace {
			txn.Abort()
			return fmt.Errorf("%w: namespace %s", datastore.ErrNotFound, r.Namespace)
		}
		if rawNamespace != nil && (rawNamespace.(*datastore.Namespace).DeletionTimestamp != nil || datastore.HasDeletionIntent(rawNamespace.(*datastore.Namespace).Status)) {
			txn.Abort()
			return datastore.ErrNamespaceNotActive
		}
	}
	if raw, _ := txn.First("repository", "id", r.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: repository uid %s", datastore.ErrAlreadyExists, r.UID)
	}
	if raw, _ := txn.First("repository", "name_namespace", r.Namespace, r.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: repository %s/%s", datastore.ErrAlreadyExists, r.Namespace, r.Name)
	}
	if err := txn.Insert("repository", stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert repository: %w", err)
	}
	txn.Commit()
	m.recordCommittedRepository(datastore.ResourceWatchAdded, stored, nil)
	return nil
}

func (m *memdbDatastore) GetRepository(_ context.Context, uid string) (*datastore.Repository, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("repository", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return normalizedRepositoryCopy(raw.(*datastore.Repository)), nil
}

func (m *memdbDatastore) ListRepositoriesByNamespace(_ context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Repository], error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	if page.After == "" && page.Before == "" && page.Last == 0 {
		it, err := txn.Get("repository", "namespace_created_prefix", namespace)
		if err != nil {
			return nil, err
		}
		result := &datastore.PageResult[datastore.Repository]{}
		for raw := it.Next(); raw != nil; raw = it.Next() {
			if len(result.Items) == page.Limit() {
				result.HasNext = true
				break
			}
			result.Items = append(result.Items, normalizedRepositoryCopy(raw.(*datastore.Repository)))
		}
		return result, nil
	}
	it, err := txn.Get("repository", "namespace", namespace)
	if err != nil {
		return nil, fmt.Errorf("memdb: list repositories by namespace: %w", err)
	}
	var all []*datastore.Repository
	for obj := it.Next(); obj != nil; obj = it.Next() {
		all = append(all, normalizedRepositoryCopy(obj.(*datastore.Repository)))
	}
	return paginateSlice(all, page, func(r *datastore.Repository) (time.Time, string) {
		return r.CreationTimestamp, r.UID
	}), nil
}

func (m *memdbDatastore) ListRepositories(_ context.Context, page datastore.PageParams) (*datastore.PageResult[datastore.Repository], error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get("repository", "id")
	if err != nil {
		return nil, fmt.Errorf("memdb: list repositories: %w", err)
	}
	var all []*datastore.Repository
	for obj := it.Next(); obj != nil; obj = it.Next() {
		all = append(all, normalizedRepositoryCopy(obj.(*datastore.Repository)))
	}
	return paginateSlice(all, page, func(r *datastore.Repository) (time.Time, string) {
		return r.CreationTimestamp, r.UID
	}), nil
}

func (m *memdbDatastore) UpdateRepository(_ context.Context, r *datastore.Repository, expectedResourceVersion string) error {
	m.repositoryMutationMu.Lock()
	defer m.repositoryMutationMu.Unlock()
	if r == nil {
		return fmt.Errorf("%w: repository is nil", datastore.ErrInvalidArgument)
	}
	datastore.NormalizeRepositoryContract(r)
	txn := m.db.Txn(true)
	raw, _ := txn.First("repository", "id", r.UID)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: repository uid %s", datastore.ErrNotFound, r.UID)
	}
	current := normalizedRepositoryCopy(raw.(*datastore.Repository))
	if current.DeletionTimestamp != nil && r.DeletionTimestamp == nil {
		txn.Abort()
		return datastore.ErrConflict
	}
	if (r.DeletionTimestamp != nil || datastore.HasDeletionIntent(r.Status)) &&
		current.DeletionTimestamp == nil && !datastore.HasDeletionIntent(current.Status) {
		blocked, err := hasCatalogResources(txn, current.UID)
		if err != nil || blocked {
			txn.Abort()
			if err != nil {
				return err
			}
			return datastore.ErrConflict
		}
	}
	status, err := datastore.MergeInfrastructureStatus(current.Status, r.Status)
	if err != nil {
		txn.Abort()
		return err
	}
	r.Status = status
	if current.ResourceVersion != expectedResourceVersion {
		txn.Abort()
		return datastore.ErrConflict
	}
	if raw, _ := txn.First("repository", "name_namespace", r.Namespace, r.Name); raw != nil && raw.(*datastore.Repository).UID != r.UID {
		txn.Abort()
		return fmt.Errorf("%w: repository %s/%s", datastore.ErrAlreadyExists, r.Namespace, r.Name)
	}
	candidate := normalizedRepositoryCopy(r)
	if reflect.DeepEqual(current, candidate) {
		txn.Abort()
		return nil
	}
	if err := txn.Insert("repository", candidate); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: update repository: %w", err)
	}
	txn.Commit()
	m.recordCommittedRepository(datastore.ResourceWatchModified, r, current.Labels)
	return nil
}

func normalizedRepositoryCopy(repository *datastore.Repository) *datastore.Repository {
	if repository == nil {
		return nil
	}
	clone := *repository
	clone.Labels = cloneStringMap(repository.Labels)
	clone.Annotations = cloneStringMap(repository.Annotations)
	clone.OwnerReferences = append([]byte(nil), repository.OwnerReferences...)
	clone.Finalizers = append([]string(nil), repository.Finalizers...)
	clone.Spec = append([]byte(nil), repository.Spec...)
	clone.Status = append([]byte(nil), repository.Status...)
	clone.DeletionTimestamp = cloneTimePointer(repository.DeletionTimestamp)
	datastore.NormalizeRepositoryContract(&clone)
	return &clone
}

func (m *memdbDatastore) DeleteRepository(_ context.Context, uid string) error {
	m.repositoryMutationMu.Lock()
	defer m.repositoryMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("repository", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: repository uid %s", datastore.ErrNotFound, uid)
	}
	if err := txn.Delete("repository", raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete repository: %w", err)
	}
	deleted := normalizedRepositoryCopy(raw.(*datastore.Repository))
	txn.Commit()
	m.recordCommittedRepository(datastore.ResourceWatchDeleted, deleted, nil)
	return nil
}

// catalogTablesWithRepositoryID lists every table indexed on RepositoryID,
// checked in order by HasCatalogResources with short-circuit on first match.
var catalogTablesWithRepositoryID = []string{"product", "product_variant", "category_taxonomy", "collection", "file", "translation"}

func (m *memdbDatastore) HasCatalogResources(_ context.Context, repositoryID string) (bool, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	return hasCatalogResources(txn, repositoryID)
}

func hasCatalogResources(txn *gomemdb.Txn, repositoryID string) (bool, error) {
	for _, table := range catalogTablesWithRepositoryID {
		raw, err := txn.First(table, "repository_id", repositoryID)
		if err != nil {
			return false, fmt.Errorf("memdb: has catalog resources (%s): %w", table, err)
		}
		if raw != nil {
			return true, nil
		}
	}
	return false, nil
}

func namespaceDeletionCheck(txn *gomemdb.Txn, namespace *datastore.Namespace) error {
	repositories, err := txn.Get("repository", "namespace", namespace.Name)
	if err != nil {
		return err
	}
	first := repositories.Next()
	if first == nil {
		return nil
	}
	repository := first.(*datastore.Repository)
	if repositories.Next() != nil || !datastore.IsNamespaceSystemRepository(namespace, repository) {
		return datastore.ErrNamespaceNotEmpty
	}
	blocked, err := hasCatalogResources(txn, repository.UID)
	if err != nil {
		return err
	}
	if blocked {
		return datastore.ErrNamespaceNotEmpty
	}
	return nil
}

func (m *memdbDatastore) CompleteRepositoryDeletion(_ context.Context, uid, expectedResourceVersion string) error {
	m.repositoryMutationMu.Lock()
	defer m.repositoryMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	raw, err := txn.First("repository", "id", uid)
	if err != nil {
		return err
	}
	if raw == nil {
		return datastore.ErrNotFound
	}
	repository := raw.(*datastore.Repository)
	if repository.ResourceVersion != expectedResourceVersion || repository.DeletionTimestamp == nil ||
		!datastore.DeletionFinalizersClear(repository.Finalizers, datastore.RepositoryForegroundDeletionFinalizer) {
		return datastore.ErrConflict
	}
	blocked, err := hasCatalogResources(txn, uid)
	if err != nil {
		return err
	}
	if blocked {
		return datastore.ErrConflict
	}
	mapping, err := txn.First("namespace_mapping", "repository_id", uid)
	if err != nil {
		return err
	}
	if mapping != nil {
		if err := txn.Delete("namespace_mapping", mapping); err != nil {
			return err
		}
	}
	if err := txn.Delete("repository", raw); err != nil {
		return err
	}
	if err := txn.Insert("deleted_repository", normalizedRepositoryCopy(repository)); err != nil {
		return err
	}
	txn.Commit()
	m.recordCommittedRepository(datastore.ResourceWatchDeleted, normalizedRepositoryCopy(repository), nil)
	return nil
}

func catalogParentsActive(txn *gomemdb.Txn, namespace, repositoryID string) error {
	return catalogParentsState(txn, namespace, repositoryID, false)
}

func catalogParentsState(txn *gomemdb.Txn, namespace, repositoryID string, allowTerminatingRepository bool) error {
	raw, err := txn.First("namespaces", "name", namespace)
	if err != nil {
		return err
	}
	if raw != nil {
		ns := raw.(*datastore.Namespace)
		if ns.DeletionTimestamp != nil || datastore.HasDeletionIntent(ns.Status) {
			return datastore.ErrNamespaceNotActive
		}
	}
	if repositoryID == "" {
		return nil
	}
	if _, err := uuid.Parse(repositoryID); err != nil {
		// Legacy owner-reference fixtures carry opaque repository scopes.
		return nil
	}
	if deleted, err := txn.First("deleted_repository", "id", repositoryID); err != nil || deleted != nil {
		if err != nil {
			return err
		}
		return datastore.ErrNotFound
	}
	raw, err = txn.First("repository", "id", repositoryID)
	if err != nil {
		return err
	}
	if raw == nil {
		return datastore.ErrNotFound
	}
	repository := raw.(*datastore.Repository)
	if repository.Namespace != namespace ||
		!allowTerminatingRepository && (repository.DeletionTimestamp != nil || datastore.HasDeletionIntent(repository.Status)) {
		return datastore.ErrConflict
	}
	return nil
}

// ── NamespaceMapping ──────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateNamespaceMapping(_ context.Context, mp *datastore.NamespaceMapping) error {
	if mp == nil {
		return fmt.Errorf("%w: namespace mapping is nil", datastore.ErrInvalidArgument)
	}
	datastore.NormalizeNamespaceMappingContract(mp)
	stored := *mp
	txn := m.db.Txn(true)
	if raw, _ := txn.First("namespace_mapping", "id", mp.Namespace, mp.Name); raw != nil {
		existing := normalizedNamespaceMappingCopy(raw.(*datastore.NamespaceMapping))
		if existing.RepositoryID == mp.RepositoryID {
			txn.Abort()
			return nil
		}
		txn.Abort()
		return fmt.Errorf("%w: namespace_mapping (%s, %s)", datastore.ErrAlreadyExists, mp.Namespace, mp.Name)
	}
	if raw, _ := txn.First("namespace_mapping", "repository_id", mp.RepositoryID); raw != nil {
		existing := normalizedNamespaceMappingCopy(raw.(*datastore.NamespaceMapping))
		if existing.Namespace == mp.Namespace && existing.Name == mp.Name {
			txn.Abort()
			return nil
		}
		txn.Abort()
		return fmt.Errorf("%w: namespace_mapping repository_id %s", datastore.ErrAlreadyExists, mp.RepositoryID)
	}
	if err := txn.Insert("namespace_mapping", &stored); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert namespace_mapping: %w", err)
	}
	txn.Commit()
	return nil
}

func (m *memdbDatastore) LookupRepository(_ context.Context, namespace, name string) (*datastore.NamespaceMapping, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("namespace_mapping", "id", namespace, name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return normalizedNamespaceMappingCopy(raw.(*datastore.NamespaceMapping)), nil
}

func (m *memdbDatastore) LookupNamespaceByRepoID(_ context.Context, repositoryID string) (*datastore.NamespaceMapping, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("namespace_mapping", "repository_id", repositoryID)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return normalizedNamespaceMappingCopy(raw.(*datastore.NamespaceMapping)), nil
}

func (m *memdbDatastore) LookupNamespaceByRepositoryID(ctx context.Context, repositoryID string) (*datastore.NamespaceMapping, error) {
	return m.LookupNamespaceByRepoID(ctx, repositoryID)
}

func (m *memdbDatastore) RenameRepository(_ context.Context, namespace, oldName, newName string) error {
	txn := m.db.Txn(true)
	raw, _ := txn.First("namespace_mapping", "id", namespace, oldName)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace_mapping (%s, %s)", datastore.ErrNotFound, namespace, oldName)
	}
	old := raw.(*datastore.NamespaceMapping)
	if oldName == newName {
		txn.Abort()
		return nil
	}
	if target, _ := txn.First("namespace_mapping", "id", namespace, newName); target != nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace_mapping (%s, %s)", datastore.ErrAlreadyExists, namespace, newName)
	}
	if err := txn.Delete("namespace_mapping", old); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: rename delete old mapping: %w", err)
	}
	updated := &datastore.NamespaceMapping{
		Namespace:    namespace,
		Name:         newName,
		RepositoryID: old.RepositoryID,
	}
	datastore.NormalizeNamespaceMappingContract(updated)
	if err := txn.Insert("namespace_mapping", updated); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: rename insert new mapping: %w", err)
	}
	txn.Commit()
	return nil
}

func (m *memdbDatastore) DeleteNamespaceMapping(_ context.Context, namespace, name string) error {
	txn := m.db.Txn(true)
	raw, _ := txn.First("namespace_mapping", "id", namespace, name)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: namespace_mapping (%s, %s)", datastore.ErrNotFound, namespace, name)
	}
	if err := txn.Delete("namespace_mapping", raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete namespace_mapping: %w", err)
	}
	txn.Commit()
	return nil
}

func normalizedNamespaceMappingCopy(mapping *datastore.NamespaceMapping) *datastore.NamespaceMapping {
	if mapping == nil {
		return nil
	}
	clone := *mapping
	datastore.NormalizeNamespaceMappingContract(&clone)
	return &clone
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	clone := make(map[string]string, len(values))
	maps.Copy(clone, values)
	return clone
}

func cloneProduct(product *datastore.Product) *datastore.Product {
	if product == nil {
		return nil
	}
	clone := *product
	clone.TranslationTargetSource = datastore.TranslationTargetSourceIdentity{}
	clone.Labels = cloneStringMap(product.Labels)
	clone.Annotations = cloneStringMap(product.Annotations)
	clone.OwnerReferences = append([]byte(nil), product.OwnerReferences...)
	clone.Finalizers = append([]string(nil), product.Finalizers...)
	clone.Spec = append([]byte(nil), product.Spec...)
	clone.Status = append([]byte(nil), product.Status...)
	clone.DeletionTimestamp = cloneTimePointer(product.DeletionTimestamp)
	return &clone
}

func cloneFile(file *datastore.File) *datastore.File {
	if file == nil {
		return nil
	}
	clone := *file
	clone.TranslationTargetSource = datastore.TranslationTargetSourceIdentity{}
	clone.Labels = cloneStringMap(file.Labels)
	clone.Annotations = cloneStringMap(file.Annotations)
	clone.OwnerReferences = append([]byte(nil), file.OwnerReferences...)
	clone.Finalizers = append([]string(nil), file.Finalizers...)
	clone.Spec = append([]byte(nil), file.Spec...)
	clone.Status = append([]byte(nil), file.Status...)
	clone.DeletionTimestamp = cloneTimePointer(file.DeletionTimestamp)
	return &clone
}

func cloneProductVariant(variant *datastore.ProductVariant) *datastore.ProductVariant {
	if variant == nil {
		return nil
	}
	clone := *variant
	clone.TranslationTargetSource = datastore.TranslationTargetSourceIdentity{}
	clone.WriteFence, clone.MutationIntent = "", nil
	clone.Labels = cloneStringMap(variant.Labels)
	clone.Annotations = cloneStringMap(variant.Annotations)
	clone.OwnerReferences = append([]byte(nil), variant.OwnerReferences...)
	clone.Finalizers = append([]string(nil), variant.Finalizers...)
	clone.Spec = append([]byte(nil), variant.Spec...)
	clone.Status = append([]byte(nil), variant.Status...)
	clone.DeletionTimestamp = cloneTimePointer(variant.DeletionTimestamp)
	return &clone
}

func cloneCategoryTaxonomy(category *datastore.CategoryTaxonomy) *datastore.CategoryTaxonomy {
	if category == nil {
		return nil
	}
	clone := *category
	clone.TranslationTargetSource = datastore.TranslationTargetSourceIdentity{}
	clone.Labels = cloneStringMap(category.Labels)
	clone.Annotations = cloneStringMap(category.Annotations)
	clone.OwnerReferences = append([]byte(nil), category.OwnerReferences...)
	clone.Finalizers = append([]string(nil), category.Finalizers...)
	clone.Spec = append([]byte(nil), category.Spec...)
	clone.Status = append([]byte(nil), category.Status...)
	clone.DeletionTimestamp = cloneTimePointer(category.DeletionTimestamp)
	return &clone
}

func cloneCollection(collection *datastore.Collection) *datastore.Collection {
	if collection == nil {
		return nil
	}
	clone := *collection
	clone.TranslationTargetSource = datastore.TranslationTargetSourceIdentity{}
	clone.Labels = cloneStringMap(collection.Labels)
	clone.Annotations = cloneStringMap(collection.Annotations)
	clone.OwnerReferences = append([]byte(nil), collection.OwnerReferences...)
	clone.Finalizers = append([]string(nil), collection.Finalizers...)
	clone.Spec = append([]byte(nil), collection.Spec...)
	clone.Status = append([]byte(nil), collection.Status...)
	clone.DeletionTimestamp = cloneTimePointer(collection.DeletionTimestamp)
	return &clone
}

func cloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

// ── ServiceAccount ───────────────────────────────────────────────────────────

func (m *memdbDatastore) CreateServiceAccount(_ context.Context, sa *datastore.ServiceAccount) error {
	if sa == nil || sa.UID == "" || sa.Name == "" {
		return fmt.Errorf("%w: service account uid and global name are required", datastore.ErrInvalidArgument)
	}
	m.serviceAccountMutationMu.Lock()
	defer m.serviceAccountMutationMu.Unlock()
	txn := m.db.Txn(true)
	if raw, _ := txn.First("service_account", "id", sa.UID); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: service account uid %s", datastore.ErrAlreadyExists, sa.UID)
	}
	if raw, _ := txn.First("service_account", "name", sa.Name); raw != nil {
		txn.Abort()
		return fmt.Errorf("%w: service account %s", datastore.ErrAlreadyExists, sa.Name)
	}
	if err := txn.Insert("service_account", cloneServiceAccount(sa)); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: insert service account: %w", err)
	}
	txn.Commit()
	m.recordCommittedServiceAccount(datastore.ResourceWatchAdded, sa)
	return nil
}

func (m *memdbDatastore) GetServiceAccountByUID(_ context.Context, uid string) (*datastore.ServiceAccount, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("service_account", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneServiceAccount(raw.(*datastore.ServiceAccount)), nil
}

func (m *memdbDatastore) GetServiceAccountBySubject(_ context.Context, name string) (*datastore.ServiceAccount, error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("service_account", "name", name)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneServiceAccount(raw.(*datastore.ServiceAccount)), nil
}

func (m *memdbDatastore) ListServiceAccounts(_ context.Context, page datastore.PageParams) (*datastore.PageResult[datastore.ServiceAccount], error) {
	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get("service_account", "id")
	if err != nil {
		return nil, fmt.Errorf("memdb: list service accounts: %w", err)
	}
	var all []*datastore.ServiceAccount
	for obj := it.Next(); obj != nil; obj = it.Next() {
		all = append(all, cloneServiceAccount(obj.(*datastore.ServiceAccount)))
	}
	return paginateSlice(all, page, func(sa *datastore.ServiceAccount) (time.Time, string) { return sa.CreationTimestamp, sa.UID }), nil
}

func (m *memdbDatastore) UpdateServiceAccountKeys(_ context.Context, uid string, add []datastore.ServiceAccountPublicKey, removeKeyIDs []string, expectedResourceVersion string) (*datastore.ServiceAccount, error) {
	m.serviceAccountMutationMu.Lock()
	defer m.serviceAccountMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("service_account", "id", uid)
	if raw == nil {
		txn.Abort()
		return nil, fmt.Errorf("%w: service account uid %s", datastore.ErrNotFound, uid)
	}
	updated := cloneServiceAccount(raw.(*datastore.ServiceAccount))
	if err := datastore.ApplyServiceAccountKeyUpdate(updated, add, removeKeyIDs, expectedResourceVersion); err != nil {
		txn.Abort()
		return nil, err
	}
	if err := txn.Insert("service_account", updated); err != nil {
		txn.Abort()
		return nil, fmt.Errorf("memdb: update service account keys: %w", err)
	}
	txn.Commit()
	m.recordCommittedServiceAccount(datastore.ResourceWatchModified, updated)
	return cloneServiceAccount(updated), nil
}

func (m *memdbDatastore) SetServiceAccountDisabled(_ context.Context, uid string, disabled bool) error {
	m.serviceAccountMutationMu.Lock()
	defer m.serviceAccountMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("service_account", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: service account uid %s", datastore.ErrNotFound, uid)
	}
	updated := cloneServiceAccount(raw.(*datastore.ServiceAccount))
	updated.Disabled = disabled
	datastore.AdvanceServiceAccountSystemVersion(updated)
	updated.UpdateTimestamp = time.Now().UTC()
	if err := txn.Insert("service_account", updated); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: set service account disabled: %w", err)
	}
	txn.Commit()
	m.recordCommittedServiceAccount(datastore.ResourceWatchModified, updated)
	return nil
}

func (m *memdbDatastore) DeleteServiceAccount(_ context.Context, uid string) error {
	m.serviceAccountMutationMu.Lock()
	defer m.serviceAccountMutationMu.Unlock()
	txn := m.db.Txn(true)
	raw, _ := txn.First("service_account", "id", uid)
	if raw == nil {
		txn.Abort()
		return fmt.Errorf("%w: service account uid %s", datastore.ErrNotFound, uid)
	}
	if err := txn.Delete("service_account", raw); err != nil {
		txn.Abort()
		return fmt.Errorf("memdb: delete service account: %w", err)
	}
	txn.Commit()
	m.recordCommittedServiceAccount(datastore.ResourceWatchDeleted, raw.(*datastore.ServiceAccount))
	return nil
}

const serviceAccountAssertionReplayPruneLimit = 256

type serviceAccountAssertionReplay struct {
	JTIDigest      string
	ExpiresAt      time.Time
	ExpiresAtIndex string
}

// TryConsumeServiceAccountAssertion atomically consumes a JTI digest until its
// expiry. Expired rows are reclaimed in bounded batches on each write so the
// development backend has the same finite replay window as Scylla's TTL rows.
func (m *memdbDatastore) TryConsumeServiceAccountAssertion(_ context.Context, jtiDigest string, expiresAt time.Time) (bool, error) {
	if jtiDigest == "" {
		return false, fmt.Errorf("%w: assertion JTI digest is required", datastore.ErrInvalidArgument)
	}
	now := time.Now().UTC()
	if !expiresAt.After(now) {
		return false, fmt.Errorf("%w: assertion replay expiry must be in the future", datastore.ErrInvalidArgument)
	}

	txn := m.db.Txn(true)
	defer txn.Abort()
	if err := pruneServiceAccountAssertionReplays(txn, now); err != nil {
		return false, err
	}
	if raw, _ := txn.First("service_account_assertion_replay", "id", jtiDigest); raw != nil {
		replay := raw.(*serviceAccountAssertionReplay)
		if replay.ExpiresAt.After(now) {
			return false, nil
		}
		if err := txn.Delete("service_account_assertion_replay", replay); err != nil {
			return false, fmt.Errorf("memdb: delete expired assertion replay: %w", err)
		}
	}
	replay := &serviceAccountAssertionReplay{
		JTIDigest:      jtiDigest,
		ExpiresAt:      expiresAt.UTC(),
		ExpiresAtIndex: assertionReplayExpirationIndex(expiresAt),
	}
	if err := txn.Insert("service_account_assertion_replay", replay); err != nil {
		return false, fmt.Errorf("memdb: consume assertion replay: %w", err)
	}
	txn.Commit()
	return true, nil
}

func pruneServiceAccountAssertionReplays(txn *gomemdb.Txn, now time.Time) error {
	it, err := txn.LowerBound("service_account_assertion_replay", "expires_at", "")
	if err != nil {
		return fmt.Errorf("memdb: list expired assertion replays: %w", err)
	}
	for deleted := 0; deleted < serviceAccountAssertionReplayPruneLimit; deleted++ {
		raw := it.Next()
		if raw == nil {
			return nil
		}
		replay := raw.(*serviceAccountAssertionReplay)
		if replay.ExpiresAt.After(now) {
			return nil
		}
		if err := txn.Delete("service_account_assertion_replay", replay); err != nil {
			return fmt.Errorf("memdb: delete expired assertion replay: %w", err)
		}
	}
	return nil
}

func assertionReplayExpirationIndex(expiresAt time.Time) string {
	return fmt.Sprintf("%020d", expiresAt.UTC().UnixNano())
}

func cloneServiceAccount(sa *datastore.ServiceAccount) *datastore.ServiceAccount {
	if sa == nil {
		return nil
	}
	clone := *sa
	clone.PublicKeys = append([]datastore.ServiceAccountPublicKey(nil), sa.PublicKeys...)
	clone.DeletionTimestamp = cloneTimePointer(sa.DeletionTimestamp)
	return &clone
}
