// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/api"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	collectioncontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/collection"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/config"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/health"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/listwatch"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/manager"
	namespacecontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/namespace"
	productcontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/product"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/productvariant"
	rbaccontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/rbac"
	repositorycontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/repository"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/secret"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	translationcontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/translation"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/version"
	"github.com/gitstore-dev/gitstore/observability"
	"go.uber.org/zap"
)

func main() {
	run(false)
}

func run(enableRBAC bool) {
	configFiles, err := parseConfigFiles(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to parse arguments: %v\n", err)
		os.Exit(2)
	}
	var cfg *config.Config
	if len(configFiles) == 0 {
		cfg, err = config.Load()
	} else {
		cfg, err = config.LoadFromFiles(configFiles)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}

	log, err := manager.InitLogger(cfg.Log.Level, cfg.Log.Format)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to init logger: %v\n", err)
		os.Exit(1)
	}
	defer log.Sync() //nolint:errcheck

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log, shutdownTelemetry, err := observability.InitTelemetry(ctx, cfg.Observability.OTLP, observability.ControllerService, version.Version, log)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "Failed to initialize telemetry")
		os.Exit(1)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(ctx); err != nil {
			log.Error("telemetry shutdown failed")
		}
	}()
	shutdownProfiler, err := observability.StartCapacityProfiler(cfg.Controller.Profiling, log)
	if err != nil {
		log.Fatal("Failed to initialize capacity profiler", zap.Error(err))
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownProfiler(ctx); err != nil {
			log.Error("capacity profiler shutdown failed", zap.Error(err))
		}
	}()
	mgr := manager.New().WithLogger(log)

	credentials, err := buildCredentialSource(ctx, cfg, log)
	if err != nil {
		log.Fatal("failed to build credential source", zap.Error(err))
	}
	if closer, ok := credentials.(io.Closer); ok {
		defer func() {
			if err := closer.Close(); err != nil {
				log.Warn("failed to close bootstrap provider", zap.Error(err))
			}
		}()
	}
	client, err := graphqlclient.NewWithRateLimit(cfg.Controller.ApiURI, credentials,
		cfg.Controller.APIClient.RateLimit.PerSecond, cfg.Controller.APIClient.RateLimit.Burst)
	if err != nil {
		log.Fatal("create API client", zap.Error(err))
	}

	// runners tracks every kind's list-then-watch goroutine so shutdown can
	// wait for each Runner's final checkpoint flush before the process exits.
	var runners sync.WaitGroup

	closeStores, err := registerDiskControllersWithRBAC(ctx, &runners, mgr, cfg, log, client, enableRBAC)
	if err != nil {
		log.Fatal("failed to register durable controllers", zap.Error(err))
	}
	defer func() {
		if err := closeStores(); err != nil {
			log.Error("close controller stores", zap.Error(err))
		}
	}()

	addr := fmt.Sprintf(":%d", cfg.Controller.Port)
	srv := &http.Server{
		Addr:    addr,
		Handler: buildMux(mgr, credentialReadiness(credentials)),
	}

	go func() {
		log.Info("HTTP server listening", zap.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("HTTP server error", zap.Error(err))
		}
	}()

	log.Info("controller-manager started", zap.String("apiURI", cfg.Controller.ApiURI))
	if err := mgr.Start(ctx); err != nil {
		log.Error("manager exited with error", zap.Error(err))
	}

	// Stop the runners even when the manager exited on its own error, then
	// wait (bounded) for their final checkpoint flushes.
	stop()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	runnersDone := make(chan struct{})
	go func() {
		runners.Wait()
		close(runnersDone)
	}()
	select {
	case <-runnersDone:
	case <-shutdownCtx.Done():
		log.Warn("list-watch runners did not stop before shutdown timeout")
	}
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("HTTP server shutdown error", zap.Error(err))
	}
	log.Info("controller-manager stopped")
}

func relationIndex(kind, namespace, name string) string {
	return kind + "/" + namespace + "\x00" + name
}

const opaqueIDProjectionVersion = "opaque-graph-identities-v1"

func newDiskRunner[T any](kind string, watcher listwatch.ListWatcher[T], store *checkpoint.DiskStore, cfg *config.Config, log *zap.Logger, key func(T) types.WorkItemKey, revision func(T) string) *listwatch.Runner[T] {
	return &listwatch.Runner[T]{
		Kind: kind, ListWatcher: watcher, Disk: store, Cache: cache.New[T](),
		KeyFunc: key, RevisionFunc: revision, Log: log,
		DiskProjectionVersion: opaqueIDProjectionVersion,
		WaitForReplayComplete: true,
		MaxBackoff:            cfg.Controller.Watch.MaxBackoff,
	}
}

func newRBACDiskRunner(kind string, watcher listwatch.ListWatcher[rbaccontroller.Resource], store *checkpoint.DiskStore, cfg *config.Config, log *zap.Logger) *listwatch.Runner[rbaccontroller.Resource] {
	runner := newDiskRunner(kind, watcher, store, cfg, log,
		func(resource rbaccontroller.Resource) types.WorkItemKey { return resource.Key() },
		func(resource rbaccontroller.Resource) string { return resource.Metadata.ResourceVersion })
	runner.DiskRelatedVersion = func(resource rbaccontroller.Resource) string {
		if resource.Kind == "Role" || resource.Kind == "ClusterRole" {
			return fmt.Sprintf("%s/%t", resource.Metadata.UID, resource.Metadata.DeletionTimestamp != nil)
		}
		return ""
	}
	runner.DiskIndexes = func(resource rbaccontroller.Resource) []string {
		ref := resource.Spec.RoleRef
		if ref == nil {
			return nil
		}
		namespace := ""
		if ref.Kind == "Role" {
			namespace = resource.Metadata.Namespace
		}
		return []string{relationIndex("rbac-"+ref.Kind, namespace, ref.Name)}
	}
	runner.DiskRelated = func(resource rbaccontroller.Resource) []types.WorkItemKey {
		if resource.Kind == "Role" || resource.Kind == "ClusterRole" {
			return []types.WorkItemKey{{Kind: "RBACRoleChanged", Namespace: resource.Metadata.Namespace,
				Name: resource.Kind + "/" + resource.Metadata.Name}}
		}
		if resource.Kind == "RoleBinding" && resource.Metadata.Name == rbaccontroller.ManagedBindingName {
			keys := []types.WorkItemKey{{Kind: "Namespace", Name: resource.Metadata.Namespace}}
			if resource.Spec.RoleRef != nil {
				keys = append(keys, types.WorkItemKey{Kind: resource.Spec.RoleRef.Kind, Name: resource.Spec.RoleRef.Name})
			}
			return keys
		}
		if ref := resource.Spec.RoleRef; ref != nil {
			key := types.WorkItemKey{Kind: ref.Kind, Name: ref.Name}
			if ref.Kind == "Role" {
				key.Namespace = resource.Metadata.Namespace
			}
			return []types.WorkItemKey{key}
		}
		return nil
	}
	return runner
}

func categoryRelatedVersion(c categorytaxonomy.CategoryTaxonomy) string {
	var resolved struct {
		Path []string `json:"path"`
	}
	pathVersion := string(c.Status.Resolved)
	if len(c.Status.Resolved) > 0 {
		if err := json.Unmarshal(c.Status.Resolved, &resolved); err == nil {
			pathVersion = strings.Join(resolved.Path, "\x00")
		}
	}
	deleting := c.DeletionTimestamp != nil || slices.Contains(c.Finalizers, "gitstore.dev/foreground-deletion")
	return fmt.Sprintf("%s/%t/%s", c.UID, deleting, pathVersion)
}

func registerDiskRunner[T any](ctx context.Context, runners *sync.WaitGroup, mgr *manager.Manager, runner *listwatch.Runner[T], reconciler types.Reconciler, cfg *config.Config, related func(context.Context, types.WorkItemKey) error) error {
	resync := cfg.Controller.Watch.ResyncInterval
	if runner.DisableReplay {
		resync = 0
	}
	if err := mgr.Register(manager.ReconcilerRegistration{
		Kind: runner.Kind, Reconciler: reconciler, Cache: runner.Cache, Disk: runner.Disk,
		RelatedEnqueue: related, ResyncInterval: resync,
		RequeueQuarantinedOnResync: runner.RequeueQuarantinedOnResync,
		MaxAttempts:                cfg.Controller.Reconcile.MaxAttempts, StallThreshold: cfg.Controller.Reconcile.StallThreshold,
	}); err != nil {
		return err
	}
	runners.Go(func() {
		if err := runner.Run(ctx); err != nil && ctx.Err() == nil {
			runner.Log.Error("durable runner exited", zap.String("kind", runner.Kind), zap.Error(err))
			if err := runner.Cache.BeginRecovery(ctx); err != nil && ctx.Err() == nil {
				runner.Log.Error("close failed runner admission", zap.Error(err))
			}
		}
	})
	return nil
}

type metadataObserver struct{}

func (metadataObserver) Reconcile(context.Context, types.WorkItemKey) types.ReconcileResult {
	return types.ResultOK()
}

func translationNamespaceFallback(source translationcontroller.Resource, cause error, log *zap.Logger) []string {
	if log == nil {
		log = zap.NewNop()
	}
	index, err := translationcontroller.NamespaceDependencyIndex(source.Metadata.Namespace)
	if err != nil {
		log.Error("Translation dependency indexes unavailable; no safe fallback index",
			zap.String("namespace", source.Metadata.Namespace),
			zap.String("name", source.Metadata.Name),
			zap.Error(cause),
			zap.Error(err))
		return nil
	}
	log.Error("Translation dependency indexes unavailable; using namespace-only fallback",
		zap.String("namespace", source.Metadata.Namespace),
		zap.String("name", source.Metadata.Name),
		zap.Error(cause))
	return []string{index}
}

func prepareTranslationSource(client *translationcontroller.GraphQLClient, log *zap.Logger) func(context.Context, translationcontroller.Resource, *checkpoint.DiskItem) error {
	if log == nil {
		log = zap.NewNop()
	}
	return func(ctx context.Context, source translationcontroller.Resource, item *checkpoint.DiskItem) error {
		binding, err := client.GetBinding(ctx, source.Metadata.Namespace, source.Metadata.Name)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Private bindings only add UID indexes. On any non-cancellation lookup
		// failure, retain the safe source-authored indexes and let reconciliation
		// retry the lookup instead of blocking the list.
		if err != nil {
			if !errors.Is(err, types.ErrNotFound) {
				log.Warn("Translation binding unavailable while preparing checkpoint indexes",
					zap.String("namespace", source.Metadata.Namespace),
					zap.String("name", source.Metadata.Name),
					zap.Error(err))
			}
			binding = nil
		} else if binding == nil || binding.TranslationID != source.Metadata.UID || binding.SourceVersion != source.Metadata.ResourceVersion {
			binding = nil
		}
		indexes, indexErr := translationcontroller.SourceDependencyIndexes(source, binding)
		if indexErr != nil {
			item.Indexes = translationNamespaceFallback(source, indexErr, log)
			return nil
		}
		item.Indexes = indexes
		return nil
	}
}

func refreshTranslationSourceIndexes(ctx context.Context, store *checkpoint.DiskStore, source translationcontroller.Resource, binding *translationcontroller.BindingState, log *zap.Logger) error {
	if store == nil {
		return errors.New("translation: missing checkpoint store for index refresh")
	}
	key := types.WorkItemKey{Kind: "Translation", Namespace: source.Metadata.Namespace, Name: source.Metadata.Name}
	generation, _, err := store.Active(ctx)
	if err != nil {
		return err
	}
	item, found, _, err := store.Read(ctx, key)
	if err != nil || !found {
		return err
	}
	var current translationcontroller.Resource
	if err := json.Unmarshal(item.Value, &current); err != nil {
		return fmt.Errorf("translation: decode checkpoint for index refresh: %w", err)
	}
	if item.Version != source.Metadata.ResourceVersion ||
		current.Metadata.UID != source.Metadata.UID ||
		current.Metadata.ResourceVersion != source.Metadata.ResourceVersion {
		return nil
	}
	indexes, err := translationcontroller.SourceDependencyIndexes(source, binding)
	if err != nil {
		indexes = translationNamespaceFallback(source, err, log)
	}
	applied, err := store.CompareIndexes(ctx, generation, item, indexes)
	if err != nil {
		return err
	}
	if !applied {
		activeGeneration, _, activeErr := store.Active(ctx)
		if activeErr != nil {
			return activeErr
		}
		if activeGeneration != generation {
			return checkpoint.ErrSnapshotInProgress
		}
		// The item changed after the fenced read. Its watch/snapshot publication
		// owns the newer projection; never overwrite it with this stale reconcile.
		return nil
	}
	return nil
}

func targetHandoffHook[T any](handoff *translationcontroller.TargetHandoff, project func(T) translationcontroller.TargetHint) func(context.Context, *T, *T) error {
	return func(ctx context.Context, previous, current *T) error {
		var before, after *translationcontroller.TargetHint
		if previous != nil {
			hint := project(*previous)
			before = &hint
		}
		if current != nil {
			hint := project(*current)
			after = &hint
		}
		return handoff.Change(ctx, before, after)
	}
}

func wireTranslationTargetHandoffs(handoff *translationcontroller.TargetHandoff, store *checkpoint.DiskStore,
	namespace *listwatch.Runner[namespacecontroller.Namespace], product *listwatch.Runner[categorytaxonomy.Product],
	category *listwatch.Runner[categorytaxonomy.CategoryTaxonomy], targets []*listwatch.Runner[listwatch.TargetMetadataResource],
) {
	product.BeforeDiskChange = targetHandoffHook(handoff, func(resource categorytaxonomy.Product) translationcontroller.TargetHint {
		return translationcontroller.TargetHint{Namespace: resource.Namespace, APIVersion: "catalog.gitstore.dev/v1beta1",
			Kind: "Product", Name: resource.Name, UID: resource.UID, ResourceVersion: resource.ResourceVersion,
			Terminating: resource.DeletionTimestamp != nil || slices.Contains(resource.Finalizers, "gitstore.dev/foreground-deletion")}
	})
	category.BeforeDiskChange = targetHandoffHook(handoff, func(resource categorytaxonomy.CategoryTaxonomy) translationcontroller.TargetHint {
		return translationcontroller.TargetHint{Namespace: resource.Namespace, APIVersion: "catalog.gitstore.dev/v1beta1",
			Kind: "CategoryTaxonomy", Name: resource.Name, UID: resource.UID, ResourceVersion: resource.ResourceVersion,
			Terminating: resource.DeletionTimestamp != nil || slices.Contains(resource.Finalizers, "gitstore.dev/foreground-deletion")}
	})
	for _, runner := range targets {
		runner.BeforeDiskChange = targetHandoffHook(handoff, func(resource listwatch.TargetMetadataResource) translationcontroller.TargetHint {
			version := "catalog.gitstore.dev/v1beta1"
			if resource.Kind == "File" {
				version = "storage.gitstore.dev/v1beta1"
			}
			return translationcontroller.TargetHint{Namespace: resource.Metadata.Namespace, APIVersion: version,
				Kind: resource.Kind, Name: resource.Metadata.Name, UID: resource.Metadata.UID, ResourceVersion: resource.Metadata.ResourceVersion,
				Terminating: resource.Metadata.DeletionTimestamp != nil || slices.Contains(resource.Metadata.Finalizers, "gitstore.dev/foreground-deletion")}
		})
	}
	namespace.BeforeDiskChange = func(ctx context.Context, previous, current *namespacecontroller.Namespace) error {
		if previous != nil && current != nil && previous.Name == current.Name && previous.UID == current.UID &&
			(previous.DeletionTimestamp == nil) == (current.DeletionTimestamp == nil) &&
			slices.Contains(previous.Finalizers, "gitstore.dev/foreground-deletion") == slices.Contains(current.Finalizers, "gitstore.dev/foreground-deletion") {
			return nil
		}
		for _, resource := range []*namespacecontroller.Namespace{previous, current} {
			if resource != nil {
				if err := translationcontroller.QueueNamespaceChange(ctx, store, resource.Name); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

func wireVariantParentChanges(dependencies *productvariant.Dependencies, product *listwatch.Runner[categorytaxonomy.Product]) {
	prior := product.BeforeDiskChange
	product.BeforeDiskChange = func(ctx context.Context, previous, current *categorytaxonomy.Product) error {
		if prior != nil {
			if err := prior(ctx, previous, current); err != nil {
				return err
			}
		}
		var before, after *productvariant.Parent
		if previous != nil {
			before = &productvariant.Parent{Namespace: previous.Namespace, Name: previous.Name, ID: previous.ID}
		}
		if current != nil {
			after = &productvariant.Parent{Namespace: current.Namespace, Name: current.Name, ID: current.ID}
		}
		return dependencies.Change(ctx, before, after)
	}
}

func registerDiskControllers(ctx context.Context, runners *sync.WaitGroup, mgr *manager.Manager, cfg *config.Config, log *zap.Logger, client *graphqlclient.Client) (func() error, error) {
	return registerDiskControllersWithRBAC(ctx, runners, mgr, cfg, log, client, false)
}

func registerDiskControllersWithRBAC(ctx context.Context, runners *sync.WaitGroup, mgr *manager.Manager, cfg *config.Config, log *zap.Logger, client *graphqlclient.Client, enableRBAC bool) (func() error, error) {
	if err := cfg.Controller.Translation.Validate(); err != nil {
		return nil, err
	}
	return registerDiskControllersWithFeatures(ctx, runners, mgr, cfg, log, client, enableRBAC)
}

func registerDiskControllersWithFeatures(ctx context.Context, runners *sync.WaitGroup, mgr *manager.Manager, cfg *config.Config, log *zap.Logger, client *graphqlclient.Client, enableRBAC bool) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)
	stores := make(map[string]*checkpoint.DiskStore, 4)
	closeStores := func() error {
		cancel()
		runners.Wait()
		var result error
		for _, store := range stores {
			result = errors.Join(result, store.Close())
		}
		return result
	}
	kinds := []string{"Namespace", "Repository", "CategoryTaxonomy", "Product", "ProductVariant"}
	kinds = append(kinds, "Translation", "Collection", "File", collectioncontroller.Kind)
	if enableRBAC {
		kinds = append(kinds, rbaccontroller.Kinds...)
		kinds = append(kinds, rbaccontroller.NamespaceCleanupWorkKind)
	}
	for _, kind := range kinds {
		var options []checkpoint.DiskOption
		if kind == "Translation" {
			options = append(options, checkpoint.WithPendingAge(), checkpoint.WithProjectionLimit(8<<20))
		}
		store, err := checkpoint.OpenDiskStore(cfg.Controller.Checkpoint.Dir, kind, options...)
		if err != nil {
			return nil, errors.Join(err, closeStores())
		}
		stores[kind] = store
	}
	ns := newDiskRunner("Namespace", listwatch.NewNamespaceListWatcher(client), stores["Namespace"], cfg, log,
		func(n namespacecontroller.Namespace) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Namespace", Name: n.Name}
		},
		func(n namespacecontroller.Namespace) string { return n.ResourceVersion })
	repo := newDiskRunner("Repository", listwatch.NewRepositoryListWatcher(client), stores["Repository"], cfg, log,
		func(r repositorycontroller.Repository) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Repository", Namespace: r.Namespace, Name: r.Name}
		},
		func(r repositorycontroller.Repository) string { return r.ResourceVersion })
	cat := newDiskRunner("CategoryTaxonomy", listwatch.NewCategoryTaxonomyListWatcher(client), stores["CategoryTaxonomy"], cfg, log,
		func(c categorytaxonomy.CategoryTaxonomy) types.WorkItemKey {
			return types.WorkItemKey{Kind: "CategoryTaxonomy", Namespace: c.Namespace, Name: c.Name}
		},
		func(c categorytaxonomy.CategoryTaxonomy) string { return c.ResourceVersion })
	product := newDiskRunner("Product", listwatch.NewProductListWatcher(client), stores["Product"], cfg, log,
		func(p categorytaxonomy.Product) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Product", Namespace: p.Namespace, Name: p.Name}
		},
		func(p categorytaxonomy.Product) string { return p.ResourceVersion })
	collectionMembers := newDiskRunner(collectioncontroller.Kind, listwatch.NewCollectionListWatcher(client), stores[collectioncontroller.Kind], cfg, log,
		func(c collectioncontroller.Resource) types.WorkItemKey { return c.Key() },
		func(c collectioncontroller.Resource) string { return c.Metadata.ResourceVersion })
	collectionMembers.DiskIndexes = func(c collectioncontroller.Resource) []string {
		return []string{collectioncontroller.NamespaceIndex(c.Metadata.Namespace)}
	}
	// The label-key index narrows a Product change to the Collections whose
	// selector mentions one of its label keys. It is rebuilt from the durable
	// Collection projection once that observation is complete.
	collectionLabels := collectioncontroller.NewLabelIndex(collectionMembers.Disk, func() bool {
		return collectionMembers.Cache.HasSynced() && !collectionMembers.Cache.RecoveryState().Recovering
	})
	collectionMembers.BeforeDiskChange = collectionLabels.Observe
	collectionFanout := collectioncontroller.Fanout{Collections: collectionMembers.Disk, Index: collectionLabels}
	variantWatcher, err := listwatch.NewProductVariantMetadataListWatcher(client)
	if err != nil {
		return nil, errors.Join(err, closeStores())
	}
	variant := newDiskRunner("ProductVariant", variantWatcher, stores["ProductVariant"], cfg, log,
		func(resource listwatch.TargetMetadataResource) types.WorkItemKey {
			return types.WorkItemKey{Kind: "ProductVariant", Namespace: resource.Metadata.Namespace, Name: resource.Metadata.Name}
		}, func(resource listwatch.TargetMetadataResource) string { return resource.Metadata.ResourceVersion })
	variantDependencies := productvariant.NewDependencies(stores["ProductVariant"])
	if err := variantDependencies.Initialize(context.Background()); err != nil {
		return nil, errors.Join(err, closeStores())
	}
	variant.PrepareDiskItem = func(ctx context.Context, _ listwatch.TargetMetadataResource, item *checkpoint.DiskItem) error {
		return variantDependencies.PrepareProjection(ctx, item)
	}
	pricingSweep, err := productvariant.NewPricingSweep(stores["ProductVariant"], variantWatcher)
	if err != nil {
		return nil, errors.Join(err, closeStores())
	}
	variantReconciler, err := productvariant.NewPricingReconciler(stores["ProductVariant"], variantWatcher,
		status.NewGraphQLProductVariantStatusClient(client), pricingSweep)
	if err != nil {
		return nil, errors.Join(err, closeStores())
	}
	variantReconciler.WithLogger(log).WithCompletion(status.NewGraphQLProductVariantCompletionClient(client))
	variantReconciler.WithLifecycle(productvariant.NewReconcilerWithLookup(
		variantWatcher.LifecycleVariant, variantWatcher.LifecycleParent,
		status.NewGraphQLProductVariantStatusClient(client), status.NewGraphQLProductVariantCompletionClient(client)).
		WithDependencies(variantDependencies))
	var translationRunner *listwatch.Runner[translationcontroller.Resource]
	var targetRunners []*listwatch.Runner[listwatch.TargetMetadataResource]
	translationClient := translationcontroller.NewGraphQLClient(client)
	if err := stores["Translation"].RequestCoalescedFanout(context.Background(), "*"); err != nil {
		return nil, errors.Join(err, closeStores())
	}
	translationRunner = newDiskRunner("Translation", listwatch.NewTranslationListWatcher(client), stores["Translation"], cfg, log,
		func(source translationcontroller.Resource) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Translation", Namespace: source.Metadata.Namespace, Name: source.Metadata.Name}
		}, func(source translationcontroller.Resource) string { return source.Metadata.ResourceVersion })
	translationRunner.PrepareDiskItem = prepareTranslationSource(translationClient, log)
	translationRunner.RequeueUnchanged = true
	translationRunner.RequeueQuarantinedOnResync = true
	for _, kind := range []string{"Collection", "File"} {
		watcher, err := listwatch.NewTranslationTargetListWatcher(client, kind)
		if err != nil {
			return nil, errors.Join(err, closeStores())
		}
		runner := newDiskRunner(kind, watcher, stores[kind], cfg, log,
			func(target listwatch.TargetMetadataResource) types.WorkItemKey {
				return types.WorkItemKey{Kind: target.Kind, Namespace: target.Metadata.Namespace, Name: target.Metadata.Name}
			}, func(target listwatch.TargetMetadataResource) string { return target.Metadata.ResourceVersion })
		runner.DisableReplay = true
		targetRunners = append(targetRunners, runner)
	}
	wireTranslationTargetHandoffs(translationcontroller.NewTargetHandoff(stores["Translation"], translationClient),
		stores["Translation"], ns, product, cat,
		append([]*listwatch.Runner[listwatch.TargetMetadataResource]{variant}, targetRunners...))
	wireVariantParentChanges(variantDependencies, product)
	rbacClient := rbaccontroller.NewGraphQLClient(client)
	rbacRunners := map[string]*listwatch.Runner[rbaccontroller.Resource]{}
	if enableRBAC {
		for _, kind := range rbaccontroller.Kinds {
			runner := newRBACDiskRunner(kind, rbaccontroller.NewGraphQLListWatcher(rbacClient, kind, listwatch.NewNamespaceListWatcher(client)),
				stores[kind], cfg, log)
			rbacRunners[kind] = runner
		}
	}
	cat.AcceptUpdate, cat.ShouldEnqueueUpdate = categorytaxonomy.AcceptWatchUpdate, categorytaxonomy.ShouldEnqueueWatchUpdate
	cat.DiskIndexes = func(c categorytaxonomy.CategoryTaxonomy) []string {
		if c.ParentRefName == "" {
			return nil
		}
		return []string{relationIndex("parent", c.Namespace, c.ParentRefName)}
	}
	cat.DiskRelated = func(c categorytaxonomy.CategoryTaxonomy) []types.WorkItemKey {
		keys := []types.WorkItemKey{{Kind: "ProductCategory", Namespace: c.Namespace, Name: c.Name}}
		if c.ParentRefName != "" {
			keys = append(keys, types.WorkItemKey{Kind: "CategoryTaxonomy", Namespace: c.Namespace, Name: c.ParentRefName})
		}
		return keys
	}
	cat.DiskRelatedVersion = func(c categorytaxonomy.CategoryTaxonomy) string {
		return categoryRelatedVersion(c)
	}
	product.DiskIndexes = func(p categorytaxonomy.Product) []string {
		indexes := []string{collectioncontroller.NamespaceIndex(p.Namespace)}
		if p.CategoryRefName != "" {
			indexes = append(indexes, relationIndex("category", p.Namespace, p.CategoryRefName))
		}
		return indexes
	}
	// A Product's labels and termination decide Collection membership. The
	// pending related keys are durable, one per label key, and coalesce.
	product.DiskRelated = func(p categorytaxonomy.Product) []types.WorkItemKey {
		keys := collectioncontroller.ProductRelatedKeys(p)
		if p.CategoryRefName != "" {
			keys = append(keys, types.WorkItemKey{Kind: "CategoryTaxonomy", Namespace: p.Namespace, Name: p.CategoryRefName})
		}
		return keys
	}
	product.DiskRelatedVersion = collectioncontroller.ProductRelatedVersion
	related := func(ctx context.Context, key types.WorkItemKey) error {
		if key.Kind == "RBACRoleChanged" {
			roleKind, name, ok := strings.Cut(key.Name, "/")
			if !ok {
				return errors.New("invalid RBAC relation work key")
			}
			for _, kind := range []string{"RoleBinding", "ClusterRoleBinding"} {
				if err := stores[kind].RequestFanout(ctx, relationIndex("rbac-"+roleKind, key.Namespace, name)); err != nil {
					return err
				}
			}
			return nil
		}
		if key.Kind == collectioncontroller.RelatedKind {
			return collectionFanout.Wake(ctx, key)
		}
		if key.Kind == "ProductCategory" {
			return product.Disk.RequestFanout(ctx, relationIndex("category", key.Namespace, key.Name))
		}
		store := stores[key.Kind]
		if store == nil {
			return fmt.Errorf("related kind %q: %w", key.Kind, types.ErrKindNotRegistered)
		}
		return store.Enqueue(ctx, key)
	}
	counter := func(store *checkpoint.DiskStore, synced func() bool, recovering func() cache.RecoveryState, index string) categorytaxonomy.ProductCounter {
		return func(ctx context.Context, namespace, name string) (int64, error) {
			if !synced() || recovering().Recovering {
				return 0, checkpoint.ErrSnapshotInProgress
			}
			count, err := store.IndexCount(ctx, relationIndex(index, namespace, name))
			if err != nil {
				return 0, err
			}
			if count > 1<<63-1 {
				return 0, errors.New("relation count exceeds status integer range")
			}
			return int64(count), nil
		}
	}
	categoryReconciler := categorytaxonomy.NewReconcilerWithLookup(cat.Lookup, status.NewGraphQLStatusClient(client),
		counter(product.Disk, product.Cache.HasSynced, product.Cache.RecoveryState, "category"),
		counter(cat.Disk, cat.Cache.HasSynced, cat.Cache.RecoveryState, "parent"),
		func(ctx context.Context, key types.WorkItemKey) error {
			return cat.Disk.RequestFanout(ctx, relationIndex("parent", key.Namespace, key.Name))
		}, categorytaxonomy.NewGraphQLDeletionClient(client))
	namespaceReconciler := namespacecontroller.NewReconcilerWithLookup(ns.Lookup, status.NewGraphQLNamespaceStatusClient(client),
		namespacecontroller.NewGraphQLRepositoryClient(client), namespacecontroller.NewGraphQLDeletionClient(client))
	if enableRBAC {
		namespaceReconciler.WithOwnerAccess(rbacClient)
	}
	registrations := []func() error{
		func() error {
			return registerDiskRunner(ctx, runners, mgr, ns, namespaceReconciler, cfg, related)
		},
		func() error {
			return registerDiskRunner(ctx, runners, mgr, repo, repositorycontroller.NewReconcilerWithLookup(repo.Lookup, status.NewGraphQLRepositoryStatusClient(client), repositorycontroller.NewGraphQLStorageClient(client), repositorycontroller.NewGraphQLCompletionClient(client)), cfg, related)
		},
		func() error { return registerDiskRunner(ctx, runners, mgr, cat, categoryReconciler, cfg, related) },
		func() error {
			return registerDiskRunner(ctx, runners, mgr, product, productcontroller.NewReconcilerWithLookup(product.Lookup, cat.Lookup, status.NewGraphQLProductStatusClient(client), productcontroller.NewGraphQLCompletionClient(client)), cfg, related)
		},
		func() error {
			if err := registerDiskRunner(ctx, runners, mgr, variant, variantReconciler, cfg, related); err != nil {
				return err
			}
			return variant.Disk.EnsureEnqueued(context.Background(), productvariant.PricingSweepWorkKey())
		},
	}
	registrations = append(registrations, func() error {
		return registerDiskRunner(ctx, runners, mgr, translationRunner,
			translationcontroller.NewReconcilerWithLookup(translationRunner.Lookup, translationClient, translationClient).
				WithIndexRefresher(func(ctx context.Context, source translationcontroller.Resource, binding *translationcontroller.BindingState) error {
					return refreshTranslationSourceIndexes(ctx, stores["Translation"], source, binding, log)
				}), cfg, related)
	})
	registrations = append(registrations, func() error {
		products := collectioncontroller.DiskProducts{Store: product.Disk, Synced: product.Cache.HasSynced,
			Recovering: func() bool { return product.Cache.RecoveryState().Recovering }}
		return registerDiskRunner(ctx, runners, mgr, collectionMembers,
			collectioncontroller.NewReconcilerWithLookup(collectionMembers.Lookup, products,
				status.NewGraphQLCollectionStatusClient(client), status.NewGraphQLCollectionMembershipClient(client),
				collectioncontroller.NewGraphQLCompletionClient(client)), cfg, related)
	})
	for _, runner := range targetRunners {
		registrations = append(registrations, func() error {
			return registerDiskRunner(ctx, runners, mgr, runner, metadataObserver{}, cfg, related)
		})
	}
	for _, register := range registrations {
		if err := register(); err != nil {
			return nil, errors.Join(err, closeStores())
		}
	}
	if enableRBAC {
		reconciler := rbaccontroller.NewReconciler(func(ctx context.Context, key types.WorkItemKey) (rbaccontroller.Resource, bool, error) {
			runner := rbacRunners[key.Kind]
			if runner == nil {
				return rbaccontroller.Resource{}, false, types.ErrKindNotRegistered
			}
			if !runner.Cache.HasSynced() || runner.Cache.RecoveryState().Recovering {
				return rbaccontroller.Resource{}, false, checkpoint.ErrSnapshotInProgress
			}
			return runner.Lookup(ctx, key)
		}, rbacClient).WithRoleLookup(rbacClient.Get)
		for _, kind := range rbaccontroller.Kinds {
			if err := registerDiskRunner(ctx, runners, mgr, rbacRunners[kind], reconciler, cfg, related); err != nil {
				return nil, errors.Join(err, closeStores())
			}
		}
		cleanupCache := cache.New[rbaccontroller.Resource]()
		cleanupCache.MarkSynced()
		if err := mgr.Register(manager.ReconcilerRegistration{
			Kind:       rbaccontroller.NamespaceCleanupWorkKind,
			Reconciler: rbaccontroller.NewNamespaceCleanupPoller(rbacClient),
			Cache:      cleanupCache, Disk: stores[rbaccontroller.NamespaceCleanupWorkKind], WorkerCount: 1,
		}); err != nil {
			return nil, errors.Join(err, closeStores())
		}
		if err := mgr.Enqueue(types.WorkItemKey{Kind: rbaccontroller.NamespaceCleanupWorkKind, Name: "pending"}); err != nil {
			return nil, errors.Join(err, closeStores())
		}
	}
	return closeStores, nil
}

// configFileFlags collects repeated --config-file occurrences in the order
// given; each one after the first is merged additively on top of the
// previous ones (see config.LoadFromFiles).
type configFileFlags []string

func (f *configFileFlags) String() string { return strings.Join(*f, ",") }

func (f *configFileFlags) Set(value string) error {
	*f = append(*f, value)
	return nil
}

func parseConfigFiles(args []string) ([]string, error) {
	flags := flag.NewFlagSet("gitstore-controller-manager", flag.ContinueOnError)
	var paths configFileFlags
	flags.Var(&paths, "config-file", "path to a TOML configuration file; repeat to layer additive overlays on top of the first")
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	return paths, nil
}

func buildCredentialSource(ctx context.Context, cfg *config.Config, log *zap.Logger) (graphqlclient.CredentialSource, error) {
	controller := cfg.Controller
	if controller.ServiceAccount.KeyRef.Name == "" {
		return nil, fmt.Errorf("configure controller.serviceaccount.key_ref")
	}

	owner := "system:serviceaccount:" + controller.ServiceAccount.Name + ":" + controller.ServiceAccount.UID
	resolver, err := secret.NewBootstrapResolver(controller.SecretProviders.Bootstrap, owner,
		controller.ServiceAccount.KeyRef, secret.NewObserver(log))
	if err != nil {
		return nil, fmt.Errorf("create bootstrap secret resolver: %w", err)
	}
	signer, err := graphqlclient.NewResolvingTokenSigner(ctx, resolver, controller.ServiceAccount.UID)
	if err != nil {
		return nil, fmt.Errorf("create service account signer: %w", errors.Join(err, resolver.Close()))
	}
	return graphqlclient.NewServiceAccountSource(
		controller.ApiURI,
		controller.ServiceAccount.Name,
		signer,
		controller.ServiceAccount.AssertionAudience,
		controller.ServiceAccount.AccessTokenAudience,
		10*time.Minute,
		time.Hour,
	), nil
}

func credentialReadiness(source graphqlclient.CredentialSource) health.CredentialReadiness {
	readiness, _ := source.(health.CredentialReadiness)
	return readiness
}

// registerRepository constructs the Repository runner and reconciler once the
// process has been supplied with the concrete typed Repository ListWatcher and
// idempotent storage provisioner. They are explicit dependencies because the
// controller has no direct Git-service credentials: the provisioner must use a
// server-side API contract rather than teach the controller a second transport.
func registerRepository(
	ctx context.Context,
	runners *sync.WaitGroup,
	mgr *manager.Manager,
	checkpointStore *checkpoint.FilesystemStore,
	cfg *config.Config,
	log *zap.Logger,
	client *graphqlclient.Client,
	watcher listwatch.ListWatcher[repositorycontroller.Repository],
	storageClient repositorycontroller.StorageClient,
) (*listwatch.Runner[repositorycontroller.Repository], error) {
	repositoryCache := cache.New[repositorycontroller.Repository]()
	runner := &listwatch.Runner[repositorycontroller.Repository]{
		Kind:                  "Repository",
		WaitForReplayComplete: true,
		ListWatcher:           watcher,
		Cache:                 repositoryCache,
		Store:                 checkpointStore,
		Enqueue:               mgr.Enqueue,
		KeyFunc: func(item repositorycontroller.Repository) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Repository", Namespace: item.Namespace, Name: item.Name}
		},
		RevisionFunc: func(item repositorycontroller.Repository) string {
			return item.ResourceVersion
		},
		FlushIntervalEvents: cfg.Controller.Checkpoint.FlushIntervalEvents,
		MaxBackoff:          cfg.Controller.Watch.MaxBackoff,
		ResyncInterval:      cfg.Controller.Watch.ResyncInterval,
		Log:                 log,
	}
	reconciler := repositorycontroller.NewReconciler(
		cache.AsReadOnly(repositoryCache),
		status.NewGraphQLRepositoryStatusClient(client),
		storageClient,
		repositorycontroller.NewGraphQLCompletionClient(client),
	)
	if err := mgr.Register(manager.ReconcilerRegistration{
		Kind:           "Repository",
		Reconciler:     reconciler,
		Cache:          repositoryCache,
		OnSuccess:      runner.MarkCompleted,
		MaxAttempts:    cfg.Controller.Reconcile.MaxAttempts,
		StallThreshold: cfg.Controller.Reconcile.StallThreshold,
	}); err != nil {
		return nil, fmt.Errorf("register Repository: %w", err)
	}
	runners.Go(func() {
		if err := runner.Run(ctx); err != nil && ctx.Err() == nil {
			log.Error("Repository runner exited with error", zap.Error(err))
		}
	})
	return runner, nil
}

// buildMux returns the HTTP handler for the health/metrics and management surface.
func buildMux(mgr *manager.Manager, credentialReadiness ...health.CredentialReadiness) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /health", health.NewHandler(mgr, version.Version, credentialReadiness...))
	mux.Handle("GET /metrics", health.NewMetricsHandler(mgr))
	mux.HandleFunc("GET /controller/v1/poison/{kind}", api.ListPoisonHandler(mgr))
	mux.HandleFunc("POST /controller/v1/poison/{namespace}/{kind}/{name}/requeue", api.RequeuePoisonHandler(mgr))
	mux.HandleFunc("POST /controller/v1/poison/{kind}/{name}/requeue", api.RequeuePoisonHandler(mgr))
	return mux
}
