// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
)

const categoryFields = `
  metadata {
    uid name namespace resourceVersion generation revision
    finalizers deletionTimestamp
    ownerReferences { uid kind blockOwnerDeletion }
  }
  spec {
    parentRef { name }
    media { fileRef { name optional } }
  }
  status {
    observedGeneration
    lastAppliedRevision
    conditions { type status observedGeneration lastTransitionTime reason message }
    resolved { depth path childCount productCount }
  }
`

const categoriesListQuery = `
query($namespace: String!, $after: String) {
  categories(namespace: $namespace, first: 100, after: $after) {
    edges {
      cursor
      node {
` + categoryFields + `
      }
    }
    pageInfo { hasNextPage endCursor }
  }
}`

const watchCategoriesSubscription = `
subscription($resourceVersion: String) {
  watchCategories(resourceVersion: $resourceVersion) {
    type
    namespace
    name
    resourceVersion
    category {
` + categoryFields + `
    }
  }
}`

type categoryMetadataJSON struct {
	UID               string     `json:"uid"`
	Name              string     `json:"name"`
	Namespace         string     `json:"namespace"`
	ResourceVersion   string     `json:"resourceVersion"`
	Revision          string     `json:"revision"`
	Generation        int64      `json:"generation"`
	Finalizers        []string   `json:"finalizers"`
	DeletionTimestamp *time.Time `json:"deletionTimestamp"`
	OwnerReferences   []struct {
		UID                string `json:"uid"`
		Kind               string `json:"kind"`
		BlockOwnerDeletion bool   `json:"blockOwnerDeletion"`
	} `json:"ownerReferences"`
}

type mediaJSON struct {
	FileRef struct {
		Name     string `json:"name"`
		Optional bool   `json:"optional"`
	} `json:"fileRef"`
}

type categorySpecJSON struct {
	ParentRef *struct {
		Name string `json:"name"`
	} `json:"parentRef"`
	Media []mediaJSON `json:"media"`
}

type conditionJSON struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	ObservedGeneration int64     `json:"observedGeneration"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
	Reason             string    `json:"reason"`
	Message            string    `json:"message"`
}

type resolvedJSON struct {
	Depth        int8     `json:"depth"`
	Path         []string `json:"path"`
	ChildCount   int64    `json:"childCount"`
	ProductCount int64    `json:"productCount"`
}

type categoryStatusJSON struct {
	ObservedGeneration  int64           `json:"observedGeneration"`
	LastAppliedRevision string          `json:"lastAppliedRevision"`
	Conditions          []conditionJSON `json:"conditions"`
	Resolved            *resolvedJSON   `json:"resolved"`
}

type categoryNodeJSON struct {
	Metadata categoryMetadataJSON `json:"metadata"`
	Spec     categorySpecJSON     `json:"spec"`
	Status   *categoryStatusJSON  `json:"status"`
}

func (n categoryNodeJSON) toCategoryTaxonomy() categorytaxonomy.CategoryTaxonomy {
	c := categorytaxonomy.CategoryTaxonomy{
		UID:               n.Metadata.UID,
		Namespace:         n.Metadata.Namespace,
		Name:              n.Metadata.Name,
		Generation:        n.Metadata.Generation,
		ResourceVersion:   n.Metadata.ResourceVersion,
		Revision:          n.Metadata.Revision,
		Finalizers:        append([]string(nil), n.Metadata.Finalizers...),
		DeletionTimestamp: n.Metadata.DeletionTimestamp,
	}
	for _, ref := range n.Metadata.OwnerReferences {
		c.OwnerReferences = append(c.OwnerReferences, categorytaxonomy.OwnerReference{
			UID: ref.UID, Kind: ref.Kind, BlockOwnerDeletion: ref.BlockOwnerDeletion,
		})
	}
	if n.Spec.ParentRef != nil {
		c.ParentRefName = n.Spec.ParentRef.Name
	}
	for _, m := range n.Spec.Media {
		c.Media = append(c.Media, categorytaxonomy.MediaRef{Name: m.FileRef.Name, Optional: m.FileRef.Optional})
	}
	if n.Status != nil {
		c.Status = status.ResourceStatus{
			ResourceVersion:     n.Metadata.ResourceVersion,
			ObservedGeneration:  n.Status.ObservedGeneration,
			LastAppliedRevision: n.Status.LastAppliedRevision,
		}
		for _, cond := range n.Status.Conditions {
			c.Status.Conditions = append(c.Status.Conditions, &status.Condition{
				Type:               cond.Type,
				Status:             cond.Status,
				ObservedGeneration: cond.ObservedGeneration,
				LastTransitionTime: cond.LastTransitionTime,
				Reason:             cond.Reason,
				Message:            cond.Message,
			})
		}
		if n.Status.Resolved != nil {
			resolvedJSON, err := json.Marshal(categorytaxonomy.ResolvedCategoryTaxonomy{
				Depth:        n.Status.Resolved.Depth,
				Path:         n.Status.Resolved.Path,
				ChildCount:   n.Status.Resolved.ChildCount,
				ProductCount: n.Status.Resolved.ProductCount,
			})
			if err == nil {
				c.Status.Resolved = resolvedJSON
			}
		}
	}
	return c
}

type categoriesListResponse struct {
	Categories struct {
		Edges []struct {
			Node categoryNodeJSON `json:"node"`
		} `json:"edges"`
		PageInfo struct {
			HasNextPage bool    `json:"hasNextPage"`
			EndCursor   *string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"categories"`
}

// CategoryTaxonomyListWatcher satisfies ListWatcher[categorytaxonomy.CategoryTaxonomy]/
// Watcher[categorytaxonomy.CategoryTaxonomy] against a real gitstore-api instance,
// via the categories query and watchCategories subscription (spec 040).
type CategoryTaxonomyListWatcher struct {
	client *graphqlclient.Client
}

// NewCategoryTaxonomyListWatcher returns a CategoryTaxonomyListWatcher issuing
// requests through client.
func NewCategoryTaxonomyListWatcher(client *graphqlclient.Client) *CategoryTaxonomyListWatcher {
	return &CategoryTaxonomyListWatcher{client: client}
}

// categoryWatchBootstrapCursor asks the API's durable journal for a bookmark
// at its current high-water mark, so List can snapshot after a known cursor.
const categoryWatchBootstrapCursor = "__category_watch_bootstrap__"

const productWatchBootstrapCursor = "__product_watch_bootstrap__"

// The API's default periodic bookmark interval is 30 seconds; bound recovery
// if the materializer stops advancing an otherwise-open subscription.
const productRecoveryBookmarkTimeout = 2 * time.Minute
const productListPageTimeout = 2 * time.Minute

var errProductRecoveryBookmarkTimeout = errors.New("listwatch: timed out waiting for product recovery bookmark")

// List establishes a durable journal cursor before enumerating every
// namespace, then paginates the categories query for each to completion.
// Changes that race with the snapshot are replayed by the subsequent Watch
// from that cursor.
func (lw *CategoryTaxonomyListWatcher) List(ctx context.Context) (ListResponse[categorytaxonomy.CategoryTaxonomy], error) {
	return collectList[categorytaxonomy.CategoryTaxonomy](ctx, lw)
}

func (lw *CategoryTaxonomyListWatcher) ListPages(ctx context.Context, visit func([]categorytaxonomy.CategoryTaxonomy) error) (string, error) {
	if visit == nil {
		return "", errors.New("listwatch: missing category page visitor")
	}
	cursor, err := bootstrapCursor[categorytaxonomy.CategoryTaxonomy](ctx, lw, categoryWatchBootstrapCursor)
	if err != nil {
		return "", err
	}
	err = visitNamespaceIdentifiers(ctx, lw.client, func(ns string) error {
		var after *string
		for {
			var resp categoriesListResponse
			vars := map[string]any{"namespace": ns}
			if after != nil {
				vars["after"] = *after
			}
			if err := lw.client.Query(ctx, categoriesListQuery, vars, &resp); err != nil {
				return fmt.Errorf("listwatch: list categories: %w", err)
			}
			observeListPage(ctx, len(resp.Categories.Edges))
			items := make([]categorytaxonomy.CategoryTaxonomy, 0, len(resp.Categories.Edges))
			for _, edge := range resp.Categories.Edges {
				items = append(items, edge.Node.toCategoryTaxonomy())
			}
			if err := visit(items); err != nil {
				return err
			}
			var err error
			after, err = nextListCursor(resp.Categories.PageInfo.HasNextPage, resp.Categories.PageInfo.EndCursor, after)
			if err != nil || after == nil {
				return err
			}
		}
	})
	if err != nil {
		return "", err
	}
	return cursor, nil
}

// Watch opens a watchCategories subscription starting after resourceVersion.
func (lw *CategoryTaxonomyListWatcher) Watch(ctx context.Context, resourceVersion string) (Watcher[categorytaxonomy.CategoryTaxonomy], error) {
	vars := map[string]any{}
	if resourceVersion != "" {
		vars["resourceVersion"] = resourceVersion
	}
	sub, err := lw.client.Subscribe(ctx, watchCategoriesSubscription, vars)
	if err != nil {
		if isWatchExpiredErr(err) {
			return nil, fmt.Errorf("listwatch: watch categories: %w", ErrWatchExpired)
		}
		return nil, fmt.Errorf("listwatch: watch categories: %w", err)
	}

	w := &categoryWatcher{watchStop: newWatchStop(sub.Stop), sub: sub, events: make(chan WatchEvent[categorytaxonomy.CategoryTaxonomy], 16)}
	go w.run()
	return w, nil
}

func isWatchExpiredErr(err error) bool {
	var gqlErr *graphqlclient.Error
	if errors.As(err, &gqlErr) {
		return gqlErr.Extensions["code"] == "WATCH_EXPIRED"
	}
	return false
}

type watchCategoriesEventJSON struct {
	Type            string            `json:"type"`
	Namespace       *string           `json:"namespace"`
	Name            string            `json:"name"`
	ResourceVersion string            `json:"resourceVersion"`
	Category        *categoryNodeJSON `json:"category"`
}

type categoryWatcher struct {
	*watchStop
	sub    graphqlclient.Subscription
	events chan WatchEvent[categorytaxonomy.CategoryTaxonomy]
	err    error
}

func (w *categoryWatcher) Events() <-chan WatchEvent[categorytaxonomy.CategoryTaxonomy] {
	return w.events
}
func (w *categoryWatcher) Err() error { return w.err }

func (w *categoryWatcher) run() {
	defer close(w.events)
	for raw := range w.sub.Next() {
		var payload struct {
			WatchCategories watchCategoriesEventJSON `json:"watchCategories"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			w.err = fmt.Errorf("listwatch: decode watchCategories payload: %w", err)
			return
		}
		ev := payload.WatchCategories

		var evType EventType
		switch ev.Type {
		case "ADDED":
			evType = Added
		case "MODIFIED":
			evType = Modified
		case "DELETED":
			evType = Deleted
		case "BOOKMARK":
			evType = Bookmark
		default:
			w.err = fmt.Errorf("listwatch: unknown watchCategories event type %q", ev.Type)
			return
		}

		var obj categorytaxonomy.CategoryTaxonomy
		if ev.Category != nil {
			obj = ev.Category.toCategoryTaxonomy()
		} else {
			obj.Namespace = derefOr(ev.Namespace, "")
			obj.Name = ev.Name
			obj.ResourceVersion = ev.ResourceVersion
		}

		if !sendWatchEvent(w.watchStop, w.events, WatchEvent[categorytaxonomy.CategoryTaxonomy]{
			Type:            evType,
			Object:          obj,
			ResourceVersion: ev.ResourceVersion,
		}) {
			return
		}
	}
	if err := w.sub.Err(); err != nil {
		if isWatchExpiredErr(err) {
			w.err = ErrWatchExpired
		} else {
			w.err = err
		}
	}
}

func derefOr(s *string, def string) string {
	if s == nil {
		return def
	}
	return *s
}

// ── Product ──────────────────────────────────────────────────────────────────

const namespacesListQuery = `
query($after: String) {
  namespaces(first: 100, after: $after) {
    edges {
      cursor
      node { metadata { name } }
    }
    pageInfo { hasNextPage endCursor }
  }
}`

type namespacesListResponse struct {
	Namespaces struct {
		Edges []struct {
			Node struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			} `json:"node"`
		} `json:"edges"`
		PageInfo struct {
			HasNextPage bool    `json:"hasNextPage"`
			EndCursor   *string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"namespaces"`
}

const productFields = `
  id
  metadata { uid name namespace resourceVersion generation revision finalizers deletionTimestamp }
  spec { categoryRef { name } }
  status {
    observedGeneration
    lastAppliedRevision
    conditions { type status observedGeneration lastTransitionTime reason message }
    resolved { category { name uid } }
  }
`

// productsListQueryByNamespace paginates products within one namespace.
// ProductListWatcher.List first enumerates namespaces via namespacesListQuery,
// then paginates this query once per namespace.
const productsListQueryByNamespace = `
query($namespace: String!, $after: String) {
  products(namespace: $namespace, first: 250, after: $after) {
    edges {
      cursor
      node {
` + productFields + `
      }
    }
    pageInfo { hasNextPage endCursor }
  }
}`

const watchProductsSubscription = `
subscription($namespace: String, $resourceVersion: String) {
  watchProducts(namespace: $namespace, resourceVersion: $resourceVersion) {
    type
    namespace
    name
    resourceVersion
    product {
` + productFields + `
    }
  }
}`

type productMetadataJSON struct {
	UID               string     `json:"uid"`
	Name              string     `json:"name"`
	Namespace         string     `json:"namespace"`
	ResourceVersion   string     `json:"resourceVersion"`
	Revision          string     `json:"revision"`
	Generation        int64      `json:"generation"`
	Finalizers        []string   `json:"finalizers"`
	DeletionTimestamp *time.Time `json:"deletionTimestamp"`
}

type productSpecJSON struct {
	CategoryRef *struct {
		Name string `json:"name"`
	} `json:"categoryRef"`
}

type productResolvedJSON struct {
	Category *struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"category"`
}

type productStatusJSON struct {
	ObservedGeneration  int64                `json:"observedGeneration"`
	LastAppliedRevision string               `json:"lastAppliedRevision"`
	Conditions          []conditionJSON      `json:"conditions"`
	Resolved            *productResolvedJSON `json:"resolved"`
}

type productNodeJSON struct {
	ID       string              `json:"id"`
	Metadata productMetadataJSON `json:"metadata"`
	Spec     productSpecJSON     `json:"spec"`
	Status   *productStatusJSON  `json:"status"`
}

func (n productNodeJSON) toProduct() categorytaxonomy.Product {
	p := categorytaxonomy.Product{
		ID:                n.ID,
		UID:               n.Metadata.UID,
		Namespace:         n.Metadata.Namespace,
		Name:              n.Metadata.Name,
		Generation:        n.Metadata.Generation,
		ResourceVersion:   n.Metadata.ResourceVersion,
		Revision:          n.Metadata.Revision,
		Finalizers:        n.Metadata.Finalizers,
		DeletionTimestamp: n.Metadata.DeletionTimestamp,
	}
	if n.Spec.CategoryRef != nil {
		p.CategoryRefName = n.Spec.CategoryRef.Name
	}
	if n.Status == nil {
		return p
	}
	p.Status = status.ResourceStatus{
		ResourceVersion:     n.Metadata.ResourceVersion,
		ObservedGeneration:  n.Status.ObservedGeneration,
		LastAppliedRevision: n.Status.LastAppliedRevision,
	}
	for _, condition := range n.Status.Conditions {
		p.Status.Conditions = append(p.Status.Conditions, &status.Condition{
			Type: condition.Type, Status: condition.Status,
			ObservedGeneration: condition.ObservedGeneration,
			LastTransitionTime: condition.LastTransitionTime,
			Reason:             condition.Reason, Message: condition.Message,
		})
	}
	if n.Status.Resolved != nil && n.Status.Resolved.Category != nil {
		resolvedJSON, err := json.Marshal(n.Status.Resolved)
		if err == nil {
			p.Status.Resolved = resolvedJSON
		}
	}
	return p
}

type productsListResponse struct {
	Products struct {
		Edges []struct {
			Node productNodeJSON `json:"node"`
		} `json:"edges"`
		PageInfo struct {
			HasNextPage bool    `json:"hasNextPage"`
			EndCursor   *string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"products"`
}

// ProductListWatcher satisfies ListWatcher[categorytaxonomy.Product]/
// Watcher[categorytaxonomy.Product] against a real gitstore-api instance,
// via the products query and watchProducts subscription (spec 042).
// Product is observed only to drive CategoryTaxonomy enqueues — it is
// never registered as its own reconciled kind (research.md R1).
type ProductListWatcher struct {
	client *graphqlclient.Client
}

// NewProductListWatcher returns a ProductListWatcher issuing requests
// through client.
func NewProductListWatcher(client *graphqlclient.Client) *ProductListWatcher {
	return &ProductListWatcher{client: client}
}

func visitNamespaceIdentifiers(ctx context.Context, client *graphqlclient.Client, visit func(string) error) error {
	return visitNamespaceIdentifiersWithTimeout(ctx, client, 0, visit)
}

func visitNamespaceIdentifiersWithTimeout(ctx context.Context, client *graphqlclient.Client, timeout time.Duration, visit func(string) error) error {
	var after *string
	for {
		var resp namespacesListResponse
		vars := map[string]any{}
		if after != nil {
			vars["after"] = *after
		}
		if err := queryWithTimeout(ctx, timeout, func(queryCtx context.Context) error {
			return client.Query(queryCtx, namespacesListQuery, vars, &resp)
		}); err != nil {
			return fmt.Errorf("listwatch: list namespaces: %w", err)
		}
		observeListPage(ctx, len(resp.Namespaces.Edges))
		for _, edge := range resp.Namespaces.Edges {
			if err := visit(edge.Node.Metadata.Name); err != nil {
				return err
			}
		}
		var err error
		after, err = nextListCursor(resp.Namespaces.PageInfo.HasNextPage, resp.Namespaces.PageInfo.EndCursor, after)
		if err != nil || after == nil {
			return err
		}
	}
}

// List establishes a durable journal cursor before enumerating every namespace,
// then paginates the products query for each to completion. Changes that race
// with the snapshot are replayed by the subsequent Watch from that cursor.
func (lw *ProductListWatcher) List(ctx context.Context) (ListResponse[categorytaxonomy.Product], error) {
	return collectList[categorytaxonomy.Product](ctx, lw)
}

func productBootstrapCursor(ctx context.Context, lw PagedListWatcher[categorytaxonomy.Product], timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return bootstrapCursor[categorytaxonomy.Product](ctx, lw, productWatchBootstrapCursor)
}

func (lw *ProductListWatcher) ListPages(ctx context.Context, visit func([]categorytaxonomy.Product) error) (string, error) {
	return lw.listPages(ctx, visit, productListPageTimeout)
}

func (lw *ProductListWatcher) listPages(ctx context.Context, visit func([]categorytaxonomy.Product) error, pageTimeout time.Duration) (string, error) {
	if visit == nil {
		return "", errors.New("listwatch: missing product page visitor")
	}
	cursor, err := productBootstrapCursor(ctx, lw, productRecoveryBookmarkTimeout)
	if err != nil {
		return "", err
	}
	err = visitNamespaceIdentifiersWithTimeout(ctx, lw.client, pageTimeout, func(ns string) error {
		var after *string
		for {
			var resp productsListResponse
			vars := map[string]any{"namespace": ns}
			if after != nil {
				vars["after"] = *after
			}
			if err := queryWithTimeout(ctx, pageTimeout, func(queryCtx context.Context) error {
				return lw.client.Query(queryCtx, productsListQueryByNamespace, vars, &resp)
			}); err != nil {
				return fmt.Errorf("listwatch: list products: %w", err)
			}
			observeListPage(ctx, len(resp.Products.Edges))
			items := make([]categorytaxonomy.Product, 0, len(resp.Products.Edges))
			for _, edge := range resp.Products.Edges {
				p := edge.Node.toProduct()
				items = append(items, p)
			}
			if err := visit(items); err != nil {
				return err
			}
			var err error
			after, err = nextListCursor(resp.Products.PageInfo.HasNextPage, resp.Products.PageInfo.EndCursor, after)
			if err != nil || after == nil {
				return err
			}
		}
	})
	if err != nil {
		return "", err
	}
	return cursor, nil
}

func queryWithTimeout(ctx context.Context, timeout time.Duration, query func(context.Context) error) error {
	if timeout <= 0 {
		return query(ctx)
	}
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return query(queryCtx)
}

// Watch opens a typed Product watch subscription (across all namespaces)
// starting after resourceVersion.
func (lw *ProductListWatcher) Watch(ctx context.Context, resourceVersion string) (Watcher[categorytaxonomy.Product], error) {
	vars := map[string]any{}
	if resourceVersion != "" {
		vars["resourceVersion"] = resourceVersion
	}
	sub, err := lw.client.Subscribe(ctx, watchProductsSubscription, vars)
	if err != nil {
		if isWatchExpiredErr(err) {
			return nil, fmt.Errorf("listwatch: watch products: %w", ErrWatchExpired)
		}
		return nil, fmt.Errorf("listwatch: watch products: %w", err)
	}

	w := &productWatcher{watchStop: newWatchStop(sub.Stop), sub: sub, events: make(chan WatchEvent[categorytaxonomy.Product], 16)}
	go w.run()
	return w, nil
}

// WatchRecovery skips the bootstrap subscription's synthetic high-water
// bookmark, then waits for a later journal bookmark to prove catch-up from the
// snapshot (or checkpoint resume). Older replay bookmarks cannot establish
// catch-up.
func (lw *ProductListWatcher) WatchRecovery(ctx context.Context, resourceVersion string) (Watcher[categorytaxonomy.Product], error) {
	barrier, err := lw.Watch(ctx, productWatchBootstrapCursor)
	if err != nil {
		return nil, err
	}
	defer barrier.Stop()
	target, err := waitForProductRecoveryBookmark(ctx, barrier, productRecoveryBookmarkTimeout)
	if err != nil {
		return nil, err
	}
	watch, err := lw.Watch(ctx, resourceVersion)
	if err != nil {
		return nil, err
	}
	filtered := &productRecoveryWatcher{
		watchStop: newWatchStop(watch.Stop), source: watch,
		events: make(chan WatchEvent[categorytaxonomy.Product], 16),
	}
	go filtered.run(ctx, target, productRecoveryBookmarkTimeout)
	return filtered, nil
}

func waitForProductRecoveryBookmark(ctx context.Context, barrier Watcher[categorytaxonomy.Product], timeout time.Duration) (string, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	initial := false
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
			return "", fmt.Errorf("%w after %s", errProductRecoveryBookmarkTimeout, timeout)
		case event, ok := <-barrier.Events():
			if !ok {
				return "", errors.Join(errors.New("listwatch: product recovery barrier closed"), barrier.Err())
			}
			if event.Type == Bookmark && event.ResourceVersion != "" {
				if initial {
					return event.ResourceVersion, nil
				}
				initial = true
			}
		}
	}
}

type productRecoveryWatcher struct {
	*watchStop
	source Watcher[categorytaxonomy.Product]
	events chan WatchEvent[categorytaxonomy.Product]
	err    error
}

func (w *productRecoveryWatcher) Events() <-chan WatchEvent[categorytaxonomy.Product] {
	return w.events
}
func (w *productRecoveryWatcher) Err() error {
	if w.err != nil {
		return w.err
	}
	return w.source.Err()
}

func (w *productRecoveryWatcher) run(ctx context.Context, target string, timeout time.Duration) {
	defer close(w.events)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	expired := func() {
		w.err = fmt.Errorf("listwatch: product replay did not reach recovery bookmark: %w", ErrWatchExpired)
		w.Stop()
	}
	reached := false
	for {
		var event WatchEvent[categorytaxonomy.Product]
		var ok bool
		var deadline <-chan time.Time
		if !reached {
			deadline = timer.C
		}
		select {
		case <-ctx.Done():
			w.err = ctx.Err()
			w.Stop()
			return
		case <-w.done:
			return
		case <-deadline:
			expired()
			return
		case event, ok = <-w.source.Events():
		}
		if !ok {
			if ctx.Err() != nil {
				w.err = ctx.Err()
				return
			}
			select {
			case <-w.done:
				return
			default:
			}
			if !reached {
				w.err = errors.Join(
					fmt.Errorf("listwatch: product replay ended before recovery bookmark: %w", ErrWatchExpired),
					w.source.Err(),
				)
			}
			return
		}
		if event.Type == Bookmark && !reached {
			if event.ResourceVersion != target {
				continue
			}
			reached = true
		}
		select {
		case <-ctx.Done():
			w.err = ctx.Err()
			w.Stop()
			return
		case <-w.done:
			return
		case <-deadline:
			expired()
			return
		case w.events <- event:
		}
		if reached && deadline != nil {
			timer.Stop()
		}
	}
}

type watchProductsEventJSON struct {
	Type            string           `json:"type"`
	Namespace       *string          `json:"namespace"`
	Name            string           `json:"name"`
	ResourceVersion string           `json:"resourceVersion"`
	Product         *productNodeJSON `json:"product"`
}

type productWatcher struct {
	*watchStop
	sub    graphqlclient.Subscription
	events chan WatchEvent[categorytaxonomy.Product]
	err    error
}

func (w *productWatcher) Events() <-chan WatchEvent[categorytaxonomy.Product] {
	return w.events
}
func (w *productWatcher) Err() error { return w.err }

func (w *productWatcher) run() {
	defer close(w.events)
	for raw := range w.sub.Next() {
		var payload struct {
			WatchProducts watchProductsEventJSON `json:"watchProducts"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			w.err = fmt.Errorf("listwatch: decode watchProducts payload: %w", err)
			return
		}
		ev := payload.WatchProducts
		var evType EventType
		switch ev.Type {
		case "ADDED":
			evType = Added
		case "MODIFIED":
			evType = Modified
		case "DELETED":
			evType = Deleted
		case "BOOKMARK":
			evType = Bookmark
		default:
			w.err = fmt.Errorf("listwatch: unknown watchProducts event type %q", ev.Type)
			return
		}

		var obj categorytaxonomy.Product
		if ev.Product != nil {
			obj = ev.Product.toProduct()
		} else {
			obj.Namespace = derefOr(ev.Namespace, "")
			obj.Name = ev.Name
			obj.ResourceVersion = ev.ResourceVersion
		}

		if !sendWatchEvent(w.watchStop, w.events, WatchEvent[categorytaxonomy.Product]{
			Type:            evType,
			Object:          obj,
			ResourceVersion: ev.ResourceVersion,
		}) {
			return
		}
	}
	if err := w.sub.Err(); err != nil {
		if isWatchExpiredErr(err) {
			w.err = ErrWatchExpired
		} else {
			w.err = err
		}
	}
}
