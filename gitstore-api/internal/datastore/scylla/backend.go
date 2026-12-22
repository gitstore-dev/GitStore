// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/qb"
	"github.com/scylladb/gocqlx/v3/table"
	"go.uber.org/zap"
)

// scyllaDatastore implements datastore.Datastore backed by ScyllaDB.
type scyllaDatastore struct {
	session                           gocqlx.Session
	keyspace                          string
	log                               *zap.Logger
	productByNamespaceTable           *table.Table
	productByNameTable                *table.Table
	productByUIDTable                 *table.Table
	categoryTaxonomyTable             *table.Table
	categoryTaxonomyByNameTable       *table.Table
	categoryTaxonomyByUIDTable        *table.Table
	collectionTable                   *table.Table
	collectionByNameTable             *table.Table
	collectionByUIDTable              *table.Table
	fileByNamespaceTable              *table.Table
	fileByNameTable                   *table.Table
	fileByUIDTable                    *table.Table
	productVariantByNamespaceTable    *table.Table
	productVariantByNameTable         *table.Table
	productVariantByUIDTable          *table.Table
	productVariantBySKUTable          *table.Table
	productVariantByProductRefTable   *table.Table
	namespaceByUIDTable               *table.Table
	namespaceByNameTable              *table.Table
	namespaceByBucketTable            *table.Table
	repositoryByUIDTable              *table.Table
	repositoryByNamespaceTable        *table.Table
	repositoryByBucketTable           *table.Table
	namespaceMappingTable             *table.Table
	namespaceMappingByRepositoryTable *table.Table
	serviceAccountByNameTable         *table.Table
	serviceAccountByUIDTable          *table.Table
	serviceAccountByBucketTable       *table.Table
	mutations                         *mutationExecutor
	variantOperationBudget            datastore.ProductVariantOperationBudget
	// namespaceWatchBucketSize starts at the configured constant and adopts the
	// journal's persisted bucket size on first clock read.
	namespaceWatchBucketSize       atomic.Int64
	categoryProductProjectionReady atomic.Bool
	productAlphaEnabled            bool
	productRegistryRecovery        productRegistryRecoveryCoordinator
	productDirtyFreshness          productDirtyScanFreshness
}

func (s *scyllaDatastore) ProductVariantOperationBudget() *datastore.ProductVariantOperationBudget {
	return &s.variantOperationBudget
}

// row structs mirror the CQL columns.

// productRow mirrors the columns of products_by_key.
type productRow struct {
	TranslationSourceIdentity string            `db:"translation_source_identity"`
	TranslationRetired        *bool             `db:"translation_retired"`
	NamespaceUID              gocql.UUID        `db:"namespace_uid"`
	Shard                     int8              `db:"shard"`
	Namespace                 string            `db:"namespace"`
	CreationTimestamp         time.Time         `db:"creation_timestamp"`
	UID                       gocql.UUID        `db:"uid"`
	Name                      string            `db:"name"`
	APIVersion                string            `db:"api_version"`
	Kind                      string            `db:"kind"`
	Generation                int64             `db:"generation"`
	ResourceVersion           string            `db:"resource_version"`
	Revision                  string            `db:"revision"`
	CreationActor             string            `db:"creation_actor"`
	UpdateTimestamp           time.Time         `db:"update_timestamp"`
	UpdateActor               string            `db:"update_actor"`
	Labels                    map[string]string `db:"labels"`
	Annotations               map[string]string `db:"annotations"`
	OwnerReferences           string            `db:"owner_references"`
	Finalizers                []string          `db:"finalizers"`
	DeletionTimestamp         *time.Time        `db:"deletion_timestamp"`
	RepositoryID              *gocql.UUID       `db:"repository_id"`
	SourcePath                string            `db:"source_path"`
	GitCommitSHA              string            `db:"git_commit_sha"`
	GitRef                    string            `db:"git_ref"`
	Spec                      string            `db:"spec"`
	Body                      string            `db:"body"`
	Status                    string            `db:"status"`
	MutationOperationID       string            `db:"mutation_operation_id"`
	NamespaceState            string            `db:"namespace_state"`
	FenceGeneration           int64             `db:"fence_generation"`
	LifecycleOperationID      string            `db:"lifecycle_operation_id"`
}

// productUIDRow mirrors products_by_uid (index only).
type productUIDRow struct {
	UID               gocql.UUID `db:"uid"`
	Namespace         string     `db:"namespace"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	Fence             *string    `db:"product_uid_fence"`
}

type categoryTaxonomyRow struct {
	TranslationSourceIdentity string            `db:"translation_source_identity"`
	TranslationRetired        *bool             `db:"translation_retired"`
	Namespace                 string            `db:"namespace"`
	CreationTimestamp         time.Time         `db:"creation_timestamp"`
	UID                       gocql.UUID        `db:"uid"`
	Name                      string            `db:"name"`
	APIVersion                string            `db:"api_version"`
	Kind                      string            `db:"kind"`
	Generation                int64             `db:"generation"`
	ResourceVersion           string            `db:"resource_version"`
	Revision                  string            `db:"revision"`
	CreationActor             string            `db:"creation_actor"`
	UpdateTimestamp           time.Time         `db:"update_timestamp"`
	UpdateActor               string            `db:"update_actor"`
	Labels                    map[string]string `db:"labels"`
	Annotations               map[string]string `db:"annotations"`
	OwnerReferences           string            `db:"owner_references"`
	Finalizers                []string          `db:"finalizers"`
	DeletionTimestamp         *time.Time        `db:"deletion_timestamp"`
	ParentName                string            `db:"parent_name"`
	AncestorPath              string            `db:"ancestor_path"`
	RepositoryID              *gocql.UUID       `db:"repository_id"`
	SourcePath                string            `db:"source_path"`
	GitCommitSHA              string            `db:"git_commit_sha"`
	GitRef                    string            `db:"git_ref"`
	Spec                      string            `db:"spec"`
	Body                      string            `db:"body"`
	Status                    string            `db:"status"`
}

type collectionRow struct {
	TranslationSourceIdentity string            `db:"translation_source_identity"`
	TranslationRetired        *bool             `db:"translation_retired"`
	Namespace                 string            `db:"namespace"`
	CreationTimestamp         time.Time         `db:"creation_timestamp"`
	UID                       gocql.UUID        `db:"uid"`
	Name                      string            `db:"name"`
	APIVersion                string            `db:"api_version"`
	Kind                      string            `db:"kind"`
	Generation                int64             `db:"generation"`
	ResourceVersion           string            `db:"resource_version"`
	Revision                  string            `db:"revision"`
	CreationActor             string            `db:"creation_actor"`
	UpdateTimestamp           time.Time         `db:"update_timestamp"`
	UpdateActor               string            `db:"update_actor"`
	Labels                    map[string]string `db:"labels"`
	Annotations               map[string]string `db:"annotations"`
	OwnerReferences           string            `db:"owner_references"`
	Finalizers                []string          `db:"finalizers"`
	DeletionTimestamp         *time.Time        `db:"deletion_timestamp"`
	RepositoryID              *gocql.UUID       `db:"repository_id"`
	SourcePath                string            `db:"source_path"`
	GitCommitSHA              string            `db:"git_commit_sha"`
	GitRef                    string            `db:"git_ref"`
	Spec                      string            `db:"spec"`
	Body                      string            `db:"body"`
	Status                    string            `db:"status"`
}

type collectionNameRow struct {
	Namespace         string     `db:"namespace"`
	Name              string     `db:"name"`
	UID               gocql.UUID `db:"uid"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
}

type collectionUIDRow struct {
	UID               gocql.UUID `db:"uid"`
	Namespace         string     `db:"namespace"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
}

type productVariantRow struct {
	TranslationSourceIdentity string            `db:"translation_source_identity"`
	TranslationRetired        *bool             `db:"translation_retired"`
	Namespace                 string            `db:"namespace"`
	CreationTimestamp         time.Time         `db:"creation_timestamp"`
	UID                       gocql.UUID        `db:"uid"`
	Name                      string            `db:"name"`
	APIVersion                string            `db:"api_version"`
	Kind                      string            `db:"kind"`
	Generation                int64             `db:"generation"`
	ResourceVersion           string            `db:"resource_version"`
	Revision                  string            `db:"revision"`
	CreationActor             string            `db:"creation_actor"`
	UpdateTimestamp           time.Time         `db:"update_timestamp"`
	UpdateActor               string            `db:"update_actor"`
	Labels                    map[string]string `db:"labels"`
	Annotations               map[string]string `db:"annotations"`
	OwnerReferences           string            `db:"owner_references"`
	Finalizers                []string          `db:"finalizers"`
	DeletionTimestamp         *time.Time        `db:"deletion_timestamp"`
	SKU                       string            `db:"sku"`
	ProductRefName            string            `db:"product_ref_name"`
	RepositoryID              *gocql.UUID       `db:"repository_id"`
	SourcePath                string            `db:"source_path"`
	GitCommitSHA              string            `db:"git_commit_sha"`
	GitRef                    string            `db:"git_ref"`
	Spec                      string            `db:"spec"`
	Body                      string            `db:"body"`
	Status                    string            `db:"status"`
}

type productVariantNameRow struct {
	Namespace         string     `db:"namespace"`
	Name              string     `db:"name"`
	UID               gocql.UUID `db:"uid"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
}

type productVariantUIDRow struct {
	UID               gocql.UUID `db:"uid"`
	Namespace         string     `db:"namespace"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
}

type productVariantSKURow struct {
	Namespace         string     `db:"namespace"`
	SKU               string     `db:"sku"`
	UID               gocql.UUID `db:"uid"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
}

type productVariantProductRefRow struct {
	Namespace         string     `db:"namespace"`
	ProductRefName    string     `db:"product_ref_name"`
	UID               gocql.UUID `db:"uid"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
}

type namespaceRow struct {
	APIVersion                 string            `db:"api_version"`
	Kind                       string            `db:"kind"`
	UID                        gocql.UUID        `db:"uid"`
	Name                       string            `db:"name"`
	Title                      string            `db:"title"`
	Tier                       string            `db:"tier"`
	Generation                 int64             `db:"generation"`
	ResourceVersion            string            `db:"resource_version"`
	Revision                   string            `db:"revision"`
	CreationTimestamp          time.Time         `db:"creation_timestamp"`
	CreationActor              string            `db:"creation_actor"`
	UpdateTimestamp            time.Time         `db:"update_timestamp"`
	UpdateActor                string            `db:"update_actor"`
	Labels                     map[string]string `db:"labels"`
	Annotations                map[string]string `db:"annotations"`
	OwnerReferences            string            `db:"owner_references"`
	Finalizers                 []string          `db:"finalizers"`
	DeletionTimestamp          *time.Time        `db:"deletion_timestamp"`
	SourcePath                 string            `db:"source_path"`
	GitCommitSHA               string            `db:"git_commit_sha"`
	GitRef                     string            `db:"git_ref"`
	Spec                       string            `db:"spec"`
	Body                       string            `db:"body"`
	Status                     string            `db:"status"`
	RepositoryCreationEpoch    *int64            `db:"repository_creation_epoch"`
	PendingRepositoryCreations *int64            `db:"pending_repository_creations"`
	WatchCommitted             *bool             `db:"watch_committed"`
}

type namespaceNameRow struct {
	Name string     `db:"name"`
	UID  gocql.UUID `db:"uid"`
}

type namespaceIndexRow struct {
	Bucket            string     `db:"bucket"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	UID               gocql.UUID `db:"uid"`
}

func openSession(cfg config.ScyllaConfig) (*gocql.Session, error) {
	parsedHosts, port := parseHosts(cfg.Hosts)
	cluster := gocql.NewCluster(parsedHosts...)
	cluster.Keyspace = cfg.Keyspace
	cluster.Consistency = gocql.Quorum
	cluster.DisableShardAwarePort = cfg.DisableShardAwarePort
	cluster.IgnorePeerAddr = cfg.IgnorePeerAddr
	if at, ok := cfg.AddressTranslator.(gocql.AddressTranslator); ok {
		cluster.AddressTranslator = at
	}
	if port > 0 {
		cluster.Port = port
	}
	if cfg.Username != "" {
		cluster.Authenticator = gocql.PasswordAuthenticator{
			Username: cfg.Username,
			Password: cfg.Password,
		}
	}

	if cfg.TLS {
		cluster.SslOpts = &gocql.SslOptions{EnableHostVerification: true}
	}
	rawSession, err := cluster.CreateSession()
	if err != nil {
		return nil, fmt.Errorf("scylla: open session: %w", err)
	}
	return rawSession, nil
}

// New opens an existing keyspace, optionally migrates it, and validates its
// migration history before exposing the datastore.
func New(cfg config.ScyllaConfig, log *zap.Logger, watchBucketSize ...int) (datastore.Datastore, error) {
	if err := validateProductAlphaActivation(cfg); err != nil {
		return nil, err
	}
	rawSession, err := openSession(cfg)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	preflight := scyllaProductAlphaPreflightStore{
		scyllaProductAlphaActivationStore: scyllaProductAlphaActivationStore{
			store: &scyllaDatastore{session: gocqlx.NewSession(rawSession), keyspace: cfg.Keyspace},
		},
	}
	if err := preflightProductAlphaActivation(ctx, preflight, cfg); err != nil {
		rawSession.Close()
		return nil, fmt.Errorf("scylla: Product alpha startup preflight: %w", err)
	}
	if cfg.AutoMigrate {
		if err := RunMigrations(ctx, rawSession, cfg.Keyspace, uuid.New().String(), log); err != nil {
			rawSession.Close()
			return nil, fmt.Errorf("scylla: migrations: %w", err)
		}
	}
	if err := ValidateSchema(ctx, rawSession); err != nil {
		rawSession.Close()
		return nil, fmt.Errorf("scylla: schema validation: %w", err)
	}

	bucketSize := int64(watchjournal.DefaultBucketSize)
	if len(watchBucketSize) > 0 && watchBucketSize[0] > 0 {
		bucketSize = int64(watchBucketSize[0])
	}
	ds := &scyllaDatastore{
		session:                           gocqlx.NewSession(rawSession),
		keyspace:                          cfg.Keyspace,
		log:                               log,
		productByNamespaceTable:           ProductByNamespace,
		productByNameTable:                ProductByName,
		productByUIDTable:                 ProductByUID,
		categoryTaxonomyTable:             CategoryTaxonomy,
		categoryTaxonomyByNameTable:       CategoryTaxonomyByName,
		categoryTaxonomyByUIDTable:        CategoryTaxonomyByUID,
		collectionTable:                   Collection,
		collectionByNameTable:             CollectionByName,
		collectionByUIDTable:              CollectionByUID,
		fileByNamespaceTable:              FileByNamespace,
		fileByNameTable:                   FileByName,
		fileByUIDTable:                    FileByUID,
		productVariantByNamespaceTable:    ProductVariantByNamespace,
		productVariantByNameTable:         ProductVariantByName,
		productVariantByUIDTable:          ProductVariantByUID,
		productVariantBySKUTable:          ProductVariantBySKU,
		productVariantByProductRefTable:   ProductVariantByProductRef,
		namespaceByUIDTable:               NamespaceByUID,
		namespaceByNameTable:              NamespaceByName,
		namespaceByBucketTable:            NamespaceByBucket,
		repositoryByUIDTable:              RepositoryByUID,
		repositoryByNamespaceTable:        RepositoryByNamespace,
		repositoryByBucketTable:           RepositoryByBucket,
		namespaceMappingTable:             NamespaceMapping,
		namespaceMappingByRepositoryTable: NamespaceMappingByRepository,
		serviceAccountByNameTable:         ServiceAccountByName,
		serviceAccountByUIDTable:          ServiceAccountByUID,
		serviceAccountByBucketTable:       ServiceAccountByBucket,
		mutations:                         newMutationExecutor(nil),
	}
	if err := coordinateProductAlphaActivation(ctx, scyllaProductAlphaActivationStore{store: ds}, cfg); err != nil {
		ds.Close()
		return nil, fmt.Errorf("scylla: Product alpha coordination: %w", err)
	}
	ds.productAlphaEnabled = true
	ds.namespaceWatchBucketSize.Store(bucketSize)
	_ = ds.refreshCategoryProductProjectionReady(ctx)
	return ds, nil
}

// refreshCategoryProductProjectionReady observes the durable rollout marker on
// every connection read.  A repair command can set it while API replicas are
// live, so startup-only caching would leave those replicas permanently stale.
func (s *scyllaDatastore) refreshCategoryProductProjectionReady(ctx context.Context) error {
	var ready struct {
		Ready bool `db:"ready"`
	}
	err := s.session.Query("SELECT ready FROM category_product_projection_state WHERE projection=?", nil).WithContext(ctx).Bind("category-products").GetRelease(&ready)
	if errors.Is(err, gocql.ErrNotFound) {
		s.categoryProductProjectionReady.Store(false)
		return nil
	}
	if err != nil {
		return fmt.Errorf("scylla: read category product projection state: %w", err)
	}
	s.categoryProductProjectionReady.Store(ready.Ready)
	return nil
}

// parseHosts splits "host:port" entries into plain hostnames and returns
// them alongside the port (0 meaning "use the default CQL port 9042").
// gocql.NewCluster only accepts hostnames; the port is set via cluster.Port.
func parseHosts(hosts []string) ([]string, int) {
	out := make([]string, 0, len(hosts))
	port := 0
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if host, portStr, err := net.SplitHostPort(h); err == nil {
			if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
				port = p
			}
			out = append(out, host)
		} else {
			out = append(out, h)
		}
	}
	return out, port
}

func (s *scyllaDatastore) Close() error {
	s.session.Close()
	return nil
}

// ── Product ───────────────────────────────────────────────────────────────────

func (s *scyllaDatastore) CreateProduct(ctx context.Context, p *datastore.Product) error {
	if p == nil || p.UID == "" || p.Namespace == "" || p.Name == "" {
		return datastore.ErrInvalidArgument
	}
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return err
	}
	namespaceUID, err := s.getNamespaceUIDByName(ctx, p.Namespace)
	if err != nil {
		return err
	}
	return s.createProductInNamespace(ctx, p, namespaceUID)
}

func (s *scyllaDatastore) createProductBound(ctx context.Context, p *datastore.Product, namespaceUID gocql.UUID) (retErr error) {
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return err
	}
	if p == nil || p.UID == "" || p.Namespace == "" || p.Name == "" {
		return fmt.Errorf("%w: product uid, namespace, and name are required", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(p.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid product uid %s", datastore.ErrInvalidArgument, p.UID)
	}
	if err := s.catalogParentsActive(ctx, p.Namespace, p.RepositoryID); err != nil {
		return err
	}
	if _, err := s.requireActiveProductNamespaceShard(ctx, namespaceUID, productNamespaceShard(p.UID)); err != nil {
		return err
	}
	if path, err := productCategoryPath(p.Status); err != nil {
		return fmt.Errorf("scylla: decode product category membership before create: %w", err)
	} else if len(path) > 0 {
		if err := s.invalidateCategoryProductNamespaceState(ctx, p.Namespace); err != nil {
			return fmt.Errorf("scylla: invalidate category product coverage before create: %w", err)
		}
		defer func() {
			if err := s.invalidateCategoryProductNamespaceState(ctx, p.Namespace); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category product coverage after create: %w", err))
			}
		}()
	}
	if p.CreationTimestamp.IsZero() {
		p.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	}
	row := toProductRow(p)
	row.NamespaceUID = namespaceUID
	if err := s.freezeTranslationTargetBirth(ctx, row); err != nil {
		return err
	}
	if _, err := s.prepareTranslationTargetSourceIdentity(ctx, row, true); err != nil {
		return err
	}
	var catalogEpoch *int64
	if row.RepositoryID != nil {
		catalogEpoch, err = s.productCatalogEpoch(ctx, namespaceUID)
		if err != nil {
			return err
		}
	}
	intent, err := s.beginProductMutationIntent(ctx, "create", nil, row, catalogEpoch)
	if err != nil {
		return err
	}
	ctx = productIntentContext(ctx, intent)
	row.MutationOperationID = intent.OperationID
	if err := s.reserveProductAuthorityFence(ctx, row, intent.OperationID); err != nil {
		return err
	}
	if catalogEpoch != nil {
		if err := s.withProductCatalogReservation(ctx, intent, *catalogEpoch, func() error {
			current, err := s.getNamespaceUIDByName(ctx, row.Namespace)
			if err != nil {
				return err
			}
			if current != namespaceUID {
				return datastore.ErrConflict
			}
			if err := s.catalogParentsActive(ctx, row.Namespace, p.RepositoryID); err != nil {
				return err
			}
			if err := s.reserveProductRepositoryMembership(ctx, intent, row); err != nil {
				return err
			}
			return s.writeProductRepositoryMembership(ctx, intent, row, false)
		}); err != nil {
			return err
		}
	}
	var (
		existed                bool
		authoritativeAttempted bool
		nameReserved           bool
		uidReserved            bool
		listCreated            bool
	)
	err = s.mutations.execute(ctx,
		mutationAction{
			Step: catalogueStep("create", "Product", p.UID, "products_by_identity", p.Namespace+"/"+p.Name, "reserve-name"),
			Apply: func(ctx context.Context) error {
				var reserveErr error
				nameReserved, reserveErr = s.reserveNameOwned(ctx, "Product", "products_by_identity", row.Namespace, row.Name, uid, row.CreationTimestamp)
				return reserveErr
			},
			Compensate: func(ctx context.Context) error {
				if authoritativeAttempted || !nameReserved {
					return nil
				}
				compensationErr := s.releaseName(ctx, "products_by_identity", row.Namespace, row.Name, uid)
				return compensationErr
			},
		},
		mutationAction{
			Step: catalogueStep("create", "Product", p.UID, "products_by_uid", p.UID, "reserve-uid"),
			Apply: func(ctx context.Context) error {
				var reserveErr error
				uidReserved, reserveErr = s.reserveUIDOwned(ctx, "Product", "products_by_uid", row.Namespace, uid, row.CreationTimestamp)
				return reserveErr
			},
			Compensate: func(ctx context.Context) error {
				if authoritativeAttempted || !uidReserved {
					return nil
				}
				compensationErr := s.releaseUID(ctx, "products_by_uid", row.Namespace, uid, row.CreationTimestamp)
				return compensationErr
			},
		},
		mutationAction{
			Step: catalogueStep("create", "Product", p.UID, productsByNamespaceShard, p.UID, "write-list"),
			Apply: func(ctx context.Context) error {
				var err error
				listCreated, err = s.changeProductListing(ctx, row, productListingLive)
				return err
			},
			Compensate: func(ctx context.Context) error {
				if authoritativeAttempted || !listCreated {
					return nil
				}
				compensationErr := s.deleteProductListing(ctx, row)
				return compensationErr
			},
		},
		mutationAction{
			Step: catalogueStep("create", "Product", p.UID, "products_by_key", p.UID, "write-authoritative"),
			Apply: func(ctx context.Context) error {
				authoritativeAttempted = true
				applied, applyErr := s.insertProductAuthoritative(ctx, row, namespaceUID)
				if applyErr != nil {
					return applyErr
				}
				if applied {
					return nil
				}
				current, getErr := s.getProductByKey(ctx, row.Namespace, row.CreationTimestamp, uid)
				if getErr != nil {
					return getErr
				}
				if current.UID != p.UID || current.Name != p.Name {
					return fmt.Errorf("%w: product uid %s already has a different authoritative row", datastore.ErrAlreadyExists, p.UID)
				}
				existed = true
				return nil
			},
		},
		mutationAction{
			Step: catalogueStep("create", "Product", p.UID, ownerReferenceDependentsTable, p.UID, "write-owner-references"),
			Apply: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, p.Namespace, p.RepositoryID, "Product", p.UID, p.Name, p.ResourceVersion, nil, p.OwnerReferences)
			},
		},
	)
	if err != nil {
		if !authoritativeAttempted {
			if rollbackErr := s.rollbackProductCreateIntent(ctx, intent, row); rollbackErr != nil {
				err = errors.Join(err, fmt.Errorf("roll back rejected Product create intent: %w", rollbackErr))
			}
		}
		return fmt.Errorf("scylla: create product: %w", err)
	}
	if existed {
		if err := s.releaseProductAuthorityFence(ctx, row); err != nil {
			return productRecoveryUnavailable("clear duplicate Product create shard reservation", err)
		}
		if err := s.finishProductMutationIntent(ctx, intent); err != nil {
			return productRecoveryUnavailable("finish duplicate Product create intent", err)
		}
		return fmt.Errorf("%w: product uid %s", datastore.ErrAlreadyExists, p.UID)
	}
	if err := s.clearProductMutationPending(ctx, row, intent.OperationID); err != nil {
		return err
	}
	if err := s.releaseProductAuthorityFence(ctx, row); err != nil {
		return productRecoveryUnavailable("clear Product create shard reservation", err)
	}
	if err := s.finishProductMutationIntent(ctx, intent); err != nil {
		return productRecoveryUnavailable("finish Product create intent", err)
	}
	p.ProjectionSourceIdentity = row.TranslationSourceIdentity
	return nil
}

func (s *scyllaDatastore) GetProduct(ctx context.Context, uid string) (*datastore.Product, error) {
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return nil, err
	}
	parsedUID, err := gocql.ParseUUID(uid)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid product uid %s", datastore.ErrNotFound, uid)
	}
	key, err := productRegistryUIDKey(parsedUID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid product uid %s", datastore.ErrNotFound, uid)
	}
	return s.getProductByRegistryKey(ctx, scyllaProductRegistryAuthorityStore{s}, key)
}

func (s *scyllaDatastore) GetProductByName(ctx context.Context, namespace, name string) (*datastore.Product, error) {
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return nil, err
	}
	namespaceUID, err := s.getNamespaceUIDByName(ctx, namespace)
	if err != nil {
		return nil, err
	}
	key, err := productRegistryNameKey(namespaceUID, name)
	if err != nil {
		return nil, fmt.Errorf("%w: product %s/%s", datastore.ErrNotFound, namespace, name)
	}
	product, err := s.getProductByRegistryKey(ctx, scyllaProductRegistryAuthorityStore{s}, key)
	if err == nil && (product.Name != name || product.Namespace != namespace || product.NamespaceUID != namespaceUID.String()) {
		return nil, datastore.ErrProjectionNotReady
	}
	return product, err
}

func (s *scyllaDatastore) getProductByRegistryKey(
	ctx context.Context, store productRegistryAuthorityStore, key productRegistryKey,
) (*datastore.Product, error) {
	snapshot, err := readProductRegistrySnapshot(ctx, store, key)
	if err != nil {
		return nil, err
	}
	image := &snapshot.image.productRow
	shard := productNamespaceShard(image.UID.String())
	namespaceFence, err := s.requireActiveProductNamespaceShard(ctx, image.NamespaceUID, shard)
	if err != nil {
		return nil, err
	}
	parent, err := s.GetNamespace(ctx, image.NamespaceUID.String())
	if err != nil || parent == nil || parent.Name != image.Namespace {
		return nil, datastore.ErrProjectionNotReady
	}
	row, err := s.readProductCanonicalRow(ctx, image.Namespace, image.NamespaceUID, image.CreationTimestamp, image.UID)
	if err != nil {
		return nil, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	if row.NamespaceState != "ACTIVE" || row.FenceGeneration < 1 || row.MutationOperationID != "" ||
		row.TranslationRetired != nil || !productRegistryMutationImageClean(&snapshot.image) ||
		!productRegistryCreateProjectionMatches(image, row, image.MutationOperationID) {
		return nil, datastore.ErrProjectionNotReady
	}
	nameClaim, uidClaim, err := s.readProductClaims(ctx, row)
	if err != nil {
		return nil, err
	}
	if err := validateProductDriftAuthority(*row, nameClaim, uidClaim); err != nil {
		return nil, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	if err := s.checkLiveTranslationTargetUID(ctx, "Product", row.UID, nil); err != nil {
		return nil, err
	}
	currentNamespaceUID, err := s.getNamespaceUIDByName(ctx, row.Namespace)
	if err != nil || currentNamespaceUID != row.NamespaceUID {
		return nil, datastore.ErrProjectionNotReady
	}
	currentFence, err := s.requireActiveProductNamespaceShard(ctx, image.NamespaceUID, shard)
	if err != nil {
		return nil, err
	}
	if namespaceFence != currentFence {
		return nil, datastore.ErrProjectionNotReady
	}
	for _, before := range []productRegistryEntry{snapshot.authority, snapshot.name, snapshot.uid} {
		after, err := productRegistryReadOptional(ctx, store, before.Key)
		if err != nil {
			return nil, err
		}
		if after.Version != before.Version {
			return nil, datastore.ErrProjectionNotReady
		}
	}
	if err := productRegistryFenceUnchanged(ctx, store, snapshot.fence); err != nil {
		return nil, errors.Join(datastore.ErrProjectionNotReady, err)
	}
	return fromProductRow(row), nil
}

// getProductByKey resolves the current Namespace incarnation and reads authority,
// never the rebuildable canonical projection.
func (s *scyllaDatastore) getProductByKey(ctx context.Context, namespace string, createdAt time.Time, uid gocql.UUID) (*datastore.Product, error) {
	currentNamespaceUID, err := s.getNamespaceUIDByName(ctx, namespace)
	if err != nil {
		return nil, productRecoveryUnavailable("Product Namespace binding is unavailable", err)
	}
	parent, err := s.GetNamespace(ctx, currentNamespaceUID.String())
	if err != nil || parent == nil || parent.Name != namespace {
		return nil, fmt.Errorf("%w: Product Namespace identity is unproven for uid %s", datastore.ErrProjectionNotReady, uid)
	}
	product, err := s.getProductAuthorityPointReadByKey(ctx, currentNamespaceUID, productNamespaceShard(uid.String()), createdAt, uid)
	if err != nil {
		return nil, err
	}
	if product.Namespace != namespace || product.NamespaceUID != currentNamespaceUID.String() ||
		!product.CreationTimestamp.Equal(createdAt) || product.UID != uid.String() {
		return nil, fmt.Errorf("%w: Product authority identity does not match uid %s", datastore.ErrProjectionNotReady, uid)
	}
	if err := s.checkLiveTranslationTargetUID(ctx, "Product", uid, nil); err != nil {
		return nil, err
	}
	return product, nil
}

func (s *scyllaDatastore) ListProducts(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	page, err := page.BoundedProductPage()
	if err != nil {
		return nil, err
	}
	if namespace == "" {
		return nil, fmt.Errorf("%w: Product listing requires a Namespace", datastore.ErrInvalidArgument)
	}
	// Keep public listing closed until namespace-local baseline, settlement
	// fencing and retained-tombstone pagination are qualified end to end.
	return nil, datastore.ErrProjectionNotReady
}

const productAuthorityResourceColumns = "namespace_uid,shard,namespace,creation_timestamp,uid,name,api_version,kind,generation,resource_version,revision,creation_actor,update_timestamp,update_actor,labels,annotations,owner_references,finalizers,deletion_timestamp,repository_id,source_path,git_commit_sha,git_ref,spec,body,status,mutation_operation_id,translation_source_identity,translation_retired"
const productAuthorityColumns = productAuthorityResourceColumns + ",namespace_state,fence_generation,lifecycle_operation_id"

func (s *scyllaDatastore) listProductsByNamespaceUID(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	namespaceUID, err := gocql.ParseUUID(page.NamespaceUID)
	if err != nil || namespace == "" {
		return nil, fmt.Errorf("%w: invalid Product Namespace UID %q", datastore.ErrInvalidArgument, page.NamespaceUID)
	}
	limit := page.Limit()
	var bounds productListingBounds
	if page.After != "" || page.Before != "" {
		key, err := s.ProductCursorKey(ctx)
		if err != nil {
			return nil, err
		}
		codec, err := datastore.NewProductCursorCodec(key)
		if err != nil {
			return nil, err
		}
		bounds, err = decodeProductListingBounds(codec, namespaceUID.String(), page)
		if err != nil {
			return nil, err
		}
	}
	snapshot, err := s.productRegistryNamespaceListingSnapshot(ctx, namespace, namespaceUID)
	if err != nil {
		return nil, err
	}
	if err := s.mutations.injector.Inject("list-product-registry-authority", failureBefore); err != nil {
		return nil, err
	}

	budget := &productRegistryListingBudget{}
	reserved := 0
	if bounds.after != nil {
		reserved += productNamespaceShardCount
	}
	if bounds.before != nil && page.Last > 0 {
		reserved += productNamespaceShardCount
	}
	hydrate := func(ctx context.Context, key categoryProductRow) (*datastore.Product, error) {
		shard := key.Shard
		if shard < 0 || int(shard) >= productNamespaceShardCount ||
			productNamespaceShard(key.ProductUID.String()) != shard {
			return nil, datastore.ErrProjectionNotReady
		}
		registryKey, err := productRegistryUIDKey(key.ProductUID)
		if err != nil {
			return nil, err
		}
		product, err := s.getProductByRegistryKey(ctx, scyllaProductRegistryAuthorityStore{s}, registryKey)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, err
		}
		if product.Namespace != namespace || product.NamespaceUID != namespaceUID.String() ||
			!product.CreationTimestamp.Equal(key.CreationTimestamp) {
			return nil, datastore.ErrProjectionNotReady
		}
		return product, nil
	}
	var items []*datastore.Product
	var last *categoryProductRow
	var more bool
	var scans [productNamespaceShardCount]productRegistryListingScan
	if !bounds.empty() {
		items, last, more, err = collectProductRegistryListingPage(ctx, page.Last > 0, limit,
			productNamespaceShardCount, projectionListQueryBudget-reserved, budget,
			func(ctx context.Context, shard int8, after *categoryProductRow) ([]categoryProductRow, error) {
				return readProductRegistryListingWithProgress(ctx, scyllaProductRegistryAuthorityStore{s},
					namespaceUID, shard, bounds, after, page.Last > 0, snapshot, &scans[shard], budget,
					func(ctx context.Context, position *categoryProductRow) ([]categoryProductRow, error) {
						return s.readProductRegistryListingShard(ctx, namespaceUID, shard, bounds, position, page.Last > 0, productRegistryListingBatchSize)
					})
			}, hydrate)
		if err != nil {
			return nil, err
		}
	}
	result, err := productRegistryListingPageResult(ctx, items, last, more, page, bounds,
		func(ctx context.Context, position *categoryProductRow, relation string) (bool, error) {
			return s.productRegistryExistsOutsideWindow(ctx, namespaceUID, position, relation, snapshot, budget, hydrate)
		})
	if err != nil {
		return nil, err
	}
	if err := s.mutations.injector.Inject("list-product-registry-authority", failureAfter); err != nil {
		return nil, err
	}
	after, err := s.productRegistryNamespaceListingSnapshot(ctx, namespace, namespaceUID)
	if err != nil {
		return nil, err
	}
	if err := snapshot.checkUnchanged(after); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *scyllaDatastore) productRegistryExistsOutsideWindow(
	ctx context.Context, namespaceUID gocql.UUID, position *categoryProductRow, relation string,
	snapshot productRegistryNamespaceListingSnapshot,
	budget *productRegistryListingBudget, hydrate func(context.Context, categoryProductRow) (*datastore.Product, error),
) (bool, error) {
	bounds, backward, err := productRegistryListingProbeBounds(position, relation)
	if err != nil {
		return false, err
	}
	var scans [productNamespaceShardCount]productRegistryListingScan
	return probeProductRegistryListing(ctx, productNamespaceShardCount, budget,
		func(ctx context.Context, shard int8, after *categoryProductRow) ([]categoryProductRow, error) {
			return readProductRegistryListingWithProgress(ctx, scyllaProductRegistryAuthorityStore{s},
				namespaceUID, shard, bounds, after, backward, snapshot, &scans[shard], budget,
				func(ctx context.Context, position *categoryProductRow) ([]categoryProductRow, error) {
					return s.readProductRegistryListingShard(ctx, namespaceUID, shard, bounds, position, backward, productRegistryListingBatchSize)
				})
		}, hydrate)
}

func (s *scyllaDatastore) requireActiveProductNamespaceShards(ctx context.Context, namespaceUID gocql.UUID) error {
	shards := make([]int8, productNamespaceShardCount)
	for shard := range shards {
		shards[shard] = int8(shard)
	}
	var rows []struct {
		Shard                int8   `db:"shard"`
		NamespaceState       string `db:"namespace_state"`
		FenceGeneration      int64  `db:"fence_generation"`
		LifecycleOperationID string `db:"lifecycle_operation_id"`
	}
	statement := "SELECT DISTINCT namespace_uid,shard,namespace_state,fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard IN ?"
	if err := s.session.Query(statement, nil).WithContext(ctx).Bind(namespaceUID, shards).PageSize(0).SelectRelease(&rows); err != nil {
		return fmt.Errorf("scylla: read Product Namespace shard fences: %w", err)
	}
	seen := make([]bool, productNamespaceShardCount)
	for _, row := range rows {
		if row.Shard < 0 || int(row.Shard) >= productNamespaceShardCount ||
			row.NamespaceState != "ACTIVE" || row.FenceGeneration < 1 {
			return datastore.ErrProjectionNotReady
		}
		seen[row.Shard] = true
	}
	for _, active := range seen {
		if !active {
			return datastore.ErrProjectionNotReady
		}
	}
	return nil
}

func (s *scyllaDatastore) insertProductNamespaceUIDAuthority(
	ctx context.Context,
	row *productRow,
	namespaceUID gocql.UUID,
) (bool, error) {
	if row == nil || namespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) ||
		row.Namespace == "" || row.Name == "" || row.CreationTimestamp.IsZero() {
		return false, datastore.ErrProjectionNotReady
	}
	row.NamespaceUID = namespaceUID
	row.Shard = productNamespaceShard(row.UID.String())
	target := table.New(table.Metadata{
		Name:    "products_by_namespace_uid_shard",
		Columns: strings.Split(productAuthorityResourceColumns, ","),
		PartKey: []string{"namespace_uid", "shard"},
		SortKey: []string{"creation_timestamp", "uid"},
	})
	statement, _ := target.Insert()
	if err := s.mutations.injector.Inject("insert-product-namespace-uid-authority", failureBefore); err != nil {
		return false, err
	}
	applied, err := s.executeProductMutationCAS(ctx, row, statement+" IF NOT EXISTS", productAuthorityInsertArgs(row))
	if err != nil {
		return false, productRecoveryUnavailable("write Product Namespace UID authority", err)
	}
	if applied {
		if err := s.mutations.injector.Inject("insert-product-namespace-uid-authority", failureAfter); err != nil {
			return true, err
		}
		return true, nil
	}
	var current struct {
		Namespace           string `db:"namespace"`
		Name                string `db:"name"`
		ResourceVersion     string `db:"resource_version"`
		MutationOperationID string `db:"mutation_operation_id"`
	}
	err = s.session.Query(
		"SELECT namespace,name,resource_version,mutation_operation_id FROM products_by_namespace_uid_shard "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		nil,
	).WithContext(ctx).Bind(namespaceUID, row.Shard, row.CreationTimestamp, row.UID).GetRelease(&current)
	if err != nil {
		return false, err
	}
	if current.Namespace != row.Namespace || current.Name != row.Name ||
		current.ResourceVersion != row.ResourceVersion ||
		(current.MutationOperationID != "" && current.MutationOperationID != row.MutationOperationID) {
		return false, fmt.Errorf("%w: Product authority key is already owned", datastore.ErrConflict)
	}
	return false, nil
}

func (s *scyllaDatastore) updateProductNamespaceUIDAuthority(
	ctx context.Context,
	row *productRow,
	namespaceUID gocql.UUID,
	expectedResourceVersion string,
	previousIdentity *string,
) error {
	if row == nil || namespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) ||
		row.Namespace == "" || row.Name == "" || row.CreationTimestamp.IsZero() {
		return datastore.ErrProjectionNotReady
	}
	row.NamespaceUID = namespaceUID
	row.Shard = productNamespaceShard(row.UID.String())
	const statement = "UPDATE products_by_namespace_uid_shard SET namespace=?,name=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?," +
		"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?," +
		"repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,mutation_operation_id=?,translation_source_identity=?,translation_retired=? " +
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? IF resource_version=? AND mutation_operation_id=? AND translation_source_identity=?"
	applied, err := s.executeProductMutationCAS(ctx, row, statement, []any{
		row.Namespace, row.Name, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
		row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations,
		row.OwnerReferences, row.Finalizers, row.DeletionTimestamp, row.RepositoryID,
		row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status, row.MutationOperationID, row.TranslationSourceIdentity, row.TranslationRetired,
		namespaceUID, row.Shard, row.CreationTimestamp, row.UID, expectedResourceVersion, row.MutationOperationID, previousIdentity,
	})
	if err != nil {
		return productRecoveryUnavailable("update Product Namespace UID authority", err)
	}
	if !applied {
		var currentIdentity *string
		err := s.session.Session.Query(
			"SELECT translation_source_identity FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
			namespaceUID, row.Shard, row.CreationTimestamp, row.UID,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&currentIdentity)
		if err == nil && ((previousIdentity == nil) != (currentIdentity == nil) ||
			(previousIdentity != nil && currentIdentity != nil && *previousIdentity != *currentIdentity)) {
			return datastore.ErrConflict
		}
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) updateProductNamespaceUIDAuthorityStatus(
	ctx context.Context,
	row *productRow,
	namespaceUID gocql.UUID,
	expectedResourceVersion string,
) error {
	if row == nil || namespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) {
		return datastore.ErrProjectionNotReady
	}
	shard := productNamespaceShard(row.UID.String())
	var identity *string
	err := s.session.Session.Query(
		"SELECT translation_source_identity FROM products_by_namespace_uid_shard "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, shard, row.CreationTimestamp, row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&identity)
	if err != nil {
		return err
	}
	if (identity == nil && row.TranslationSourceIdentity != "") ||
		(identity != nil && *identity != row.TranslationSourceIdentity) {
		return datastore.ErrConflict
	}
	statement := "UPDATE products_by_namespace_uid_shard SET resource_version=?,status=?,owner_references=?,mutation_operation_id=? " +
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? " +
		"IF resource_version=? AND mutation_operation_id=? AND translation_source_identity=? AND translation_retired=null"
	args := []any{
		row.ResourceVersion, row.Status, row.OwnerReferences, row.MutationOperationID,
		namespaceUID, shard, row.CreationTimestamp, row.UID, expectedResourceVersion, row.MutationOperationID, identity,
	}
	applied, err := s.executeProductMutationCAS(ctx, row, statement, args)
	if err != nil {
		return productRecoveryUnavailable("update Product Namespace UID authority status", err)
	}
	if !applied {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) deleteProductNamespaceUIDAuthority(
	ctx context.Context,
	row *productRow,
	namespaceUID gocql.UUID,
	expectedResourceVersion string,
) error {
	if row == nil || namespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) {
		return datastore.ErrProjectionNotReady
	}
	shard := productNamespaceShard(row.UID.String())
	applied, err := s.executeProductMutationCAS(ctx, row,
		"DELETE FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND mutation_operation_id=? AND translation_source_identity=? AND translation_retired=null",
		[]any{namespaceUID, shard, row.CreationTimestamp, row.UID, expectedResourceVersion, row.MutationOperationID, row.TranslationSourceIdentity},
	)
	if err != nil {
		return productRecoveryUnavailable("delete Product Namespace UID authority", err)
	}
	if !applied {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) getProductAuthorityByKey(
	ctx context.Context,
	namespaceUID gocql.UUID,
	shard int8,
	createdAt time.Time,
	uid gocql.UUID,
) (*datastore.Product, error) {
	return s.readProductAuthorityByKey(ctx, namespaceUID, shard, createdAt, uid, true)
}

func (s *scyllaDatastore) getProductAuthorityPointReadByKey(
	ctx context.Context,
	namespaceUID gocql.UUID,
	shard int8,
	createdAt time.Time,
	uid gocql.UUID,
) (*datastore.Product, error) {
	return s.readProductAuthorityByKey(ctx, namespaceUID, shard, createdAt, uid, true)
}

func (s *scyllaDatastore) readProductAuthorityByKey(
	ctx context.Context,
	namespaceUID gocql.UUID,
	shard int8,
	createdAt time.Time,
	uid gocql.UUID,
	requireActiveFence bool,
) (*datastore.Product, error) {
	statement := "SELECT " + productAuthorityColumns + " FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?"
	var row productRow
	if err := s.session.Query(statement, nil).WithContext(ctx).Bind(namespaceUID, shard, createdAt, uid).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: Product authority row is missing for namespace UID=%s uid=%s", datastore.ErrProjectionNotReady, namespaceUID, uid)
		}
		return nil, fmt.Errorf("scylla: get Product authority row: %w", err)
	}
	if row.NamespaceUID != namespaceUID || row.Shard != shard ||
		(requireActiveFence && (row.NamespaceState != "ACTIVE" || row.FenceGeneration < 1)) ||
		(!requireActiveFence && row.NamespaceState != "" && (row.NamespaceState != "ACTIVE" || row.FenceGeneration < 1)) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err := requirePublishedProductAuthority(&row); err != nil {
		return nil, err
	}
	if row.TranslationRetired != nil {
		if !*row.TranslationRetired {
			return nil, datastore.ErrRepairRequired
		}
		return nil, datastore.ErrNotFound
	}
	if row.UID != uid || !row.CreationTimestamp.Equal(createdAt) || row.Namespace == "" {
		return nil, datastore.ErrProjectionNotReady
	}
	return fromProductRow(&row), nil
}

const productsByNamespaceShard = "products_by_namespace_shard"
const productNamespaceShardCount = 64

func productNamespaceShard(uid string) int8 {
	return catalogUIDShard(uid, productNamespaceShardCount)
}

func (s *scyllaDatastore) writeProductListing(ctx context.Context, row *productRow) error {
	_, err := s.changeProductListing(ctx, row, productListingLive)
	return err
}

func (s *scyllaDatastore) deleteProductListing(ctx context.Context, row *productRow) error {
	_, err := s.changeProductListing(ctx, row, productListingRetired)
	return err
}

func (s *scyllaDatastore) UpdateProduct(ctx context.Context, p *datastore.Product, expectedResourceVersion string) error {
	if p == nil {
		return datastore.ErrInvalidArgument
	}
	return s.updateProduct(ctx, p, expectedResourceVersion)
}

func (s *scyllaDatastore) updateProduct(ctx context.Context, p *datastore.Product, expectedResourceVersion string) error {
	return s.updateProductWithParent(ctx, p, expectedResourceVersion, true)
}

func (s *scyllaDatastore) updateProductWithParent(ctx context.Context, p *datastore.Product, expectedResourceVersion string, allowParent bool) error {
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return err
	}
	if p != nil {
		if err := s.catalogParentsActive(ctx, p.Namespace, p.RepositoryID); err != nil {
			return err
		}
	}
	if p == nil {
		return fmt.Errorf("%w: product is nil", datastore.ErrInvalidArgument)
	}
	if _, err := gocql.ParseUUID(p.UID); err != nil {
		return fmt.Errorf("%w: invalid product uid %s", datastore.ErrInvalidArgument, p.UID)
	}
	existing, err := s.GetProduct(ctx, p.UID)
	if err != nil {
		return err
	}
	if existing.Namespace != p.Namespace || existing.Name != p.Name ||
		(!p.CreationTimestamp.IsZero() && !scyllaTimestampEqual(existing.CreationTimestamp, p.CreationTimestamp)) {
		return fmt.Errorf("%w: product identity is immutable", datastore.ErrConflict)
	}
	namespaceUID, parseNamespaceErr := gocql.ParseUUID(existing.NamespaceUID)
	if parseNamespaceErr != nil || namespaceUID == (gocql.UUID{}) {
		return datastore.ErrProjectionNotReady
	}
	if p.NamespaceUID != "" {
		requested, err := gocql.ParseUUID(p.NamespaceUID)
		if err != nil || requested != namespaceUID {
			return fmt.Errorf("%w: Product Namespace identity mismatch", datastore.ErrConflict)
		}
	}
	if _, err := s.requireActiveProductNamespaceShard(ctx, namespaceUID, productNamespaceShard(existing.UID)); err != nil {
		return err
	}
	head, err := s.productVariantParentHead(ctx, existing.Namespace, existing.UID, existing.NamespaceUID)
	if err != nil {
		return err
	}
	parentPhase := productVariantRelationParentUpdate
	if head != nil {
		if !allowParent {
			return datastore.ErrProjectionNotReady
		}
		if p.DeletionTimestamp != nil || existing.DeletionTimestamp != nil {
			parentPhase = productVariantRelationParentLifecycle
			if err := validateProductParentLifecycle(existing, p); err != nil {
				return err
			}
		} else {
			if p.APIVersion != existing.APIVersion || p.Kind != existing.Kind || p.RepositoryID != existing.RepositoryID {
				return datastore.ErrProjectionNotReady
			}
			if !slices.Equal(existing.OwnerReferences, p.OwnerReferences) {
				return datastore.ErrProjectionNotReady
			}
			if _, err := catalog.DecodeProductOptionKeySets(existing.Spec); err != nil {
				return datastore.ErrProjectionNotReady
			}
			if _, err := catalog.DecodeProductOptionKeySets(p.Spec); err != nil {
				return datastore.ErrProjectionNotReady
			}
		}
	}
	if err := datastore.ValidateCatalogUpdateVersion(existing.ResourceVersion, expectedResourceVersion, p.ResourceVersion); err != nil {
		return err
	}
	row := toProductRow(p)
	row.CreationTimestamp = existing.CreationTimestamp
	row.NamespaceUID = namespaceUID
	previousRow, err := s.readProductCanonicalRow(ctx, existing.Namespace, namespaceUID, existing.CreationTimestamp, row.UID)
	if err != nil {
		return err
	}
	if previousRow.ResourceVersion != existing.ResourceVersion || previousRow.MutationOperationID != "" || previousRow.TranslationRetired != nil {
		return datastore.ErrConflict
	}
	row.TranslationSourceIdentity = previousRow.TranslationSourceIdentity
	row.TranslationRetired = previousRow.TranslationRetired
	previousIdentity := &previousRow.TranslationSourceIdentity
	if head == nil || parentPhase == productVariantRelationParentUpdate {
		captured, err := s.prepareTranslationTargetSourceIdentity(ctx, row, false)
		if err != nil {
			return err
		}
		if captured == nil || *captured != previousRow.TranslationSourceIdentity {
			return datastore.ErrConflict
		}
		previousIdentity = captured
	}
	var catalogEpoch *int64
	if previousRow.RepositoryID != nil || row.RepositoryID != nil {
		catalogEpoch, err = s.productCatalogEpoch(ctx, namespaceUID)
		if err != nil {
			return err
		}
	}
	ctx = withProductParentRelationPreimage(ctx, head)
	intent, err := s.beginProductMutationIntent(ctx, "update", previousRow, row, catalogEpoch)
	if err != nil {
		return fmt.Errorf("begin Product update intent: %w", err)
	}
	ctx = productIntentContext(ctx, intent)
	row.MutationOperationID = intent.OperationID
	var reservedParent *datastore.ProductVariantRelationHead
	var pendingTarget *datastore.TranslationTargetFence
	if head != nil {
		if parentPhase == productVariantRelationParentUpdate {
			if err := bindProductTranslationMutation(row); err != nil {
				return err
			}
			payload, err := decodeProductIntentPayload(intent)
			if err != nil {
				return err
			}
			if payload.TargetGrant != nil {
				pendingTarget, err = s.beginFrozenProductTranslationTarget(ctx, payload.TargetGrant, previousRow.TranslationSourceIdentity, row)
				if err != nil {
					return err
				}
			}
			ctx = context.WithValue(ctx, productParentNextSourceIdentityKey{}, row.TranslationSourceIdentity)
		}
		candidate := *p
		candidate.NamespaceUID, candidate.CreationTimestamp = existing.NamespaceUID, existing.CreationTimestamp
		reservedParent, err = s.prepareProductVariantParentMutation(ctx, existing, &candidate, parentPhase)
		if err != nil {
			return err
		}
	}
	if err := s.reserveProductAuthorityFence(ctx, row, intent.OperationID); err != nil {
		return fmt.Errorf("reserve Product update authority: %w", err)
	}
	previousRow.FenceGeneration = row.FenceGeneration
	previousRow.MutationOperationID = intent.OperationID
	if reservedParent != nil {
		if err := s.checkProductParentRelationReservation(ctx, reservedParent); err != nil {
			return errors.Join(err, s.releaseProductAuthorityFence(ctx, row))
		}
	}
	if err := s.markProductMutationPending(ctx, previousRow, intent.OperationID); err != nil {
		return fmt.Errorf("mark Product update pending: %w", err)
	}
	if catalogEpoch != nil {
		if err := s.withProductCatalogReservation(ctx, intent, *catalogEpoch, func() error {
			current, err := s.getNamespaceUIDByName(ctx, p.Namespace)
			if err != nil {
				return err
			}
			if current != namespaceUID {
				return datastore.ErrConflict
			}
			if err := s.catalogParentsActive(ctx, p.Namespace, p.RepositoryID); err != nil {
				return err
			}
			for _, membership := range []*productRow{previousRow, row} {
				if membership == nil || membership.RepositoryID == nil ||
					(membership == row && sameProductRepository(previousRow, row)) {
					continue
				}
				if err := s.reserveProductRepositoryMembership(ctx, intent, membership); err != nil {
					return err
				}
				if err := s.writeProductRepositoryMembership(ctx, intent, membership, false); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("reserve Product repository memberships: %w", err)
		}
	}
	existingUID := mustParseUUID(existing.UID)

	err = s.mutations.executeUpdate(ctx, row.ResourceVersion,
		mutationAction{
			Step: catalogueStep("update", "Product", p.UID, "products_by_key", p.UID, "update-authoritative"),
			Apply: func(ctx context.Context) error {
				if reservedParent != nil {
					return s.updateProductParentIntentAuthority(ctx, intent, head, reservedParent, row, pendingTarget, expectedResourceVersion, previousIdentity)
				}
				return s.updateProductAuthoritative(ctx, row, expectedResourceVersion, previousIdentity)
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Product", p.UID, repositoryResourcesTable, p.UID, "converge-repository-membership"),
			Apply: func(ctx context.Context) error {
				if previousRow.RepositoryID != nil && !sameProductRepository(previousRow, row) {
					return s.writeProductRepositoryMembership(ctx, intent, previousRow, true)
				}
				return nil
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Product", p.UID, "products_by_identity", p.Namespace+"/"+p.Name, "converge-name"),
			Apply: func(ctx context.Context) error {
				return s.reserveName(ctx, "Product", "products_by_identity", row.Namespace, row.Name, existingUID, row.CreationTimestamp)
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Product", p.UID, "products_by_uid", p.UID, "converge-uid"),
			Apply: func(ctx context.Context) error {
				return s.reserveUID(ctx, "Product", "products_by_uid", row.Namespace, existingUID, row.CreationTimestamp)
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Product", p.UID, productsByNamespaceShard, p.UID, "converge-list"),
			Apply: func(ctx context.Context) error {
				return s.writeProductListing(ctx, row)
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Product", p.UID, ownerReferenceDependentsTable, p.UID, "converge-owner-references"),
			Apply: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, p.Namespace, p.RepositoryID, "Product", p.UID, p.Name, p.ResourceVersion, existing.OwnerReferences, p.OwnerReferences)
			},
		},
	)
	if err != nil {
		return fmt.Errorf("scylla: update product: %w", err)
	}
	if err := s.clearProductMutationPending(ctx, row, intent.OperationID); err != nil {
		return err
	}
	if err := s.releaseProductAuthorityFence(ctx, row); err != nil {
		return err
	}
	if err := s.finishProductMutationIntent(ctx, intent); err != nil {
		return productRecoveryUnavailable("finish Product update intent", err)
	}
	return nil
}

func (s *scyllaDatastore) UpdateProductStatus(ctx context.Context, namespace, name string, patch datastore.ProductStatusPatch) (*datastore.Product, error) {
	existing, err := s.GetProductByName(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	namespaceUID, parseNamespaceErr := gocql.ParseUUID(existing.NamespaceUID)
	if parseNamespaceErr != nil || namespaceUID == (gocql.UUID{}) {
		return nil, datastore.ErrProjectionNotReady
	}
	if _, err := s.requireActiveProductNamespaceShard(ctx, namespaceUID, productNamespaceShard(existing.UID)); err != nil {
		return nil, err
	}
	if patch.ResourceVersion != existing.ResourceVersion {
		return nil, datastore.ErrConflict
	}
	head, err := s.productVariantParentHead(ctx, existing.Namespace, existing.UID, existing.NamespaceUID)
	if err != nil {
		return nil, err
	}
	return s.updateProductStatus(ctx, existing, patch, head)
}

func (s *scyllaDatastore) updateProductStatus(ctx context.Context, existing *datastore.Product, patch datastore.ProductStatusPatch, parent *datastore.ProductVariantRelationHead) (updated *datastore.Product, retErr error) {
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return nil, err
	}
	expected := existing.ResourceVersion
	oldOwnerReferences := existing.OwnerReferences
	previous := *existing
	if err := datastore.ApplyProductStatusPatch(existing, patch); err != nil {
		return nil, err
	}
	if parent != nil {
		if validateProductVariantUnstartedRelation(parent) != nil || parent.ResourceVersion != previous.ResourceVersion {
			return nil, datastore.ErrConflict
		}
		if !slices.Equal(previous.OwnerReferences, existing.OwnerReferences) {
			return nil, datastore.ErrProjectionNotReady
		}
	}
	previousPath, err := productCategoryPath(previous.Status)
	if err != nil {
		return nil, fmt.Errorf("scylla: decode previous product category membership: %w", err)
	}
	nextPath, err := productCategoryPath(existing.Status)
	if err != nil {
		return nil, fmt.Errorf("scylla: decode next product category membership: %w", err)
	}
	if !slices.Equal(previousPath, nextPath) {
		if err := s.invalidateCategoryProductNamespaceState(ctx, existing.Namespace); err != nil {
			return nil, fmt.Errorf("scylla: invalidate category product coverage before status update: %w", err)
		}
		defer func() {
			if err := s.invalidateCategoryProductNamespaceState(ctx, existing.Namespace); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category product coverage after status update: %w", err))
			}
		}()
	}
	row := toProductRow(existing)
	namespaceUID, parseNamespaceErr := gocql.ParseUUID(existing.NamespaceUID)
	if parseNamespaceErr != nil || namespaceUID == (gocql.UUID{}) {
		return nil, datastore.ErrProjectionNotReady
	}
	previousRow, err := s.readProductCanonicalRow(ctx, previous.Namespace, namespaceUID, previous.CreationTimestamp, row.UID)
	if err != nil {
		return nil, err
	}
	if previousRow.ResourceVersion != expected || previousRow.MutationOperationID != "" || previousRow.TranslationRetired != nil {
		return nil, datastore.ErrConflict
	}
	row.NamespaceUID = namespaceUID
	row.TranslationSourceIdentity = previousRow.TranslationSourceIdentity
	row.TranslationRetired = previousRow.TranslationRetired
	ctx = withProductParentRelationPreimage(ctx, parent)
	intent, err := s.beginProductMutationIntent(ctx, "update-status", previousRow, row)
	if err != nil {
		return nil, err
	}
	ctx = productIntentContext(ctx, intent)
	row.MutationOperationID = intent.OperationID
	var head *datastore.ProductVariantRelationHead
	if parent != nil {
		head, err = s.prepareProductVariantParentStatus(ctx, &previous, existing)
		if err != nil {
			return nil, err
		}
	}
	if err := s.reserveProductAuthorityFence(ctx, row, intent.OperationID); err != nil {
		return nil, err
	}
	previousRow.FenceGeneration = row.FenceGeneration
	previousRow.MutationOperationID = intent.OperationID
	if head != nil {
		if err := s.checkProductParentRelationReservation(ctx, head); err != nil {
			return nil, errors.Join(err, s.releaseProductAuthorityFence(ctx, row))
		}
	}
	if err := s.markProductMutationPending(ctx, previousRow, intent.OperationID); err != nil {
		return nil, err
	}
	if parent == nil {
		head, err = s.prepareProductVariantParentStatus(ctx, &previous, existing)
		if err != nil {
			return nil, err
		}
	}
	authoritative := mutationAction{
		Step: catalogueStep("update-status", "Product", existing.UID, "products_by_key", existing.UID, "update-authoritative"),
		Apply: func(ctx context.Context) error {
			if head != nil {
				if err := s.mutations.injector.Inject("commit-parent-status-authority", failureBefore); err != nil {
					return err
				}
			}
			if err := commitProductRegistryMutation(ctx, scyllaProductRegistryAuthorityStore{store: s}, intent, row); err != nil {
				return err
			}
			if err := s.updateProductNamespaceUIDAuthorityStatus(ctx, row, namespaceUID, expected); err != nil {
				return err
			}
			if head != nil {
				if err := s.syncOwnerReferenceDependents(ctx, existing.Namespace, existing.RepositoryID, "Product", existing.UID, existing.Name, existing.ResourceVersion, oldOwnerReferences, existing.OwnerReferences); err != nil {
					return err
				}
				if err := s.mutations.injector.Inject("finish-parent-status-authority", failureBefore); err != nil {
					return err
				}
				ensureFence := func() error { return s.checkProductParentAuthorityFence(ctx, row) }
				if err := s.recoverProductParentRelation(ctx, intent, parent, true, ensureFence); err != nil {
					return err
				}
				if err := s.mutations.injector.Inject("update-product-namespace-authority", failureBefore); err != nil {
					return err
				}
				return s.convergeProductLegacyProjection(ctx, &productRow{ResourceVersion: expected}, row)
			}
			if err := s.mutations.injector.Inject("project-product-legacy", failureBefore); err != nil {
				return err
			}
			return s.convergeProductLegacyProjection(ctx, &productRow{ResourceVersion: expected}, row)
		},
	}
	if err := s.mutations.executeUpdate(ctx, existing.ResourceVersion, authoritative, mutationAction{
		Step: catalogueStep("update-status", "Product", existing.UID, ownerReferenceDependentsTable, existing.UID, "converge-owner-references"),
		Apply: func(ctx context.Context) error {
			if head != nil {
				return nil
			}
			return s.syncOwnerReferenceDependents(ctx, existing.Namespace, existing.RepositoryID, "Product", existing.UID, existing.Name, existing.ResourceVersion, oldOwnerReferences, existing.OwnerReferences)
		},
	}); err != nil {
		return nil, err
	}
	if err := s.clearProductMutationPending(ctx, row, intent.OperationID); err != nil {
		return nil, err
	}
	if err := s.releaseProductAuthorityFence(ctx, row); err != nil {
		return nil, err
	}
	if err := s.finishProductMutationIntent(ctx, intent); err != nil {
		return nil, productRecoveryUnavailable("finish Product status intent", err)
	}
	return existing, nil
}

func (s *scyllaDatastore) DeleteProduct(ctx context.Context, uid string) error {
	p, err := s.GetProduct(ctx, uid)
	if err != nil {
		return err
	}
	return s.deleteProductWithResourceVersion(ctx, p, p.ResourceVersion)
}

func (s *scyllaDatastore) DeleteProductWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error {
	p, err := s.GetProduct(ctx, uid)
	if err != nil {
		return err
	}
	return s.deleteProductWithResourceVersion(ctx, p, expectedResourceVersion)
}

func (s *scyllaDatastore) deleteProductWithResourceVersion(ctx context.Context, p *datastore.Product, expectedResourceVersion string) error {
	return s.deleteProductFenced(ctx, p, expectedResourceVersion)
}

func (s *scyllaDatastore) deleteProductFenced(ctx context.Context, p *datastore.Product, expectedResourceVersion string) (retErr error) {
	return s.deleteProductFencedWithParent(ctx, p, expectedResourceVersion, true)
}

func (s *scyllaDatastore) deleteProductFencedWithParent(ctx context.Context, p *datastore.Product, expectedResourceVersion string, allowParent bool) (retErr error) {
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return err
	}
	namespaceUID, err := gocql.ParseUUID(p.NamespaceUID)
	if err != nil || namespaceUID == (gocql.UUID{}) {
		return datastore.ErrProjectionNotReady
	}
	if _, err := s.requireActiveProductNamespaceShard(ctx, namespaceUID, productNamespaceShard(p.UID)); err != nil {
		return err
	}
	head, err := s.productVariantParentHead(ctx, p.Namespace, p.UID, p.NamespaceUID)
	if err != nil {
		return err
	}
	if head != nil && !allowParent {
		return datastore.ErrProjectionNotReady
	}
	if expectedResourceVersion != p.ResourceVersion {
		return datastore.ErrConflict
	}
	previousRow, err := s.readProductCanonicalRow(ctx, p.Namespace, namespaceUID, p.CreationTimestamp, mustParseUUID(p.UID))
	if err != nil {
		return err
	}
	if previousRow.ResourceVersion != p.ResourceVersion || previousRow.MutationOperationID != "" || previousRow.TranslationRetired != nil {
		return datastore.ErrConflict
	}
	previousRow.FenceGeneration, previousRow.NamespaceState, previousRow.LifecycleOperationID = 0, "", ""
	if err := s.invalidateCategoryProductNamespaceState(ctx, p.Namespace); err != nil {
		return fmt.Errorf("scylla: invalidate category product coverage before delete: %w", err)
	}
	defer func() {
		if err := s.invalidateCategoryProductNamespaceState(ctx, p.Namespace); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category product coverage after delete: %w", err))
		}
	}()
	uid := p.UID
	parsedUID := mustParseUUID(uid)
	var catalogEpoch *int64
	if previousRow.RepositoryID != nil {
		catalogEpoch, err = s.productCatalogEpoch(ctx, namespaceUID)
		if err != nil {
			return err
		}
	}
	ctx = withProductParentRelationPreimage(ctx, head)
	intent, err := s.beginProductMutationIntent(ctx, "delete", previousRow, nil, catalogEpoch)
	if err != nil {
		return fmt.Errorf("scylla: begin Product delete intent: %w", err)
	}
	ctx = productIntentContext(ctx, intent)
	var reservedParent *datastore.ProductVariantRelationHead
	if head != nil {
		reservedParent, err = s.prepareProductVariantParentMutation(ctx, p, p, productVariantRelationParentRemove)
		if err != nil {
			return err
		}
	}
	previousRow.MutationOperationID = intent.OperationID
	if err := s.reserveProductAuthorityFence(ctx, previousRow, intent.OperationID); err != nil {
		return fmt.Errorf("scylla: reserve Product delete authority: %w", err)
	}
	if reservedParent != nil {
		if err := s.checkProductParentRelationReservation(ctx, reservedParent); err != nil {
			return errors.Join(err, s.releaseProductAuthorityFence(ctx, previousRow))
		}
	}
	if err := s.markProductMutationPending(ctx, previousRow, intent.OperationID); err != nil {
		return fmt.Errorf("scylla: mark Product delete pending: %w", err)
	}
	if catalogEpoch != nil {
		if err := s.withProductCatalogReservation(ctx, intent, *catalogEpoch, func() error {
			current, err := s.getNamespaceUIDByName(ctx, p.Namespace)
			if err != nil {
				return err
			}
			if current != namespaceUID {
				return datastore.ErrConflict
			}
			if err := s.reserveProductRepositoryMembership(ctx, intent, previousRow); err != nil {
				return err
			}
			return s.writeProductRepositoryMembership(ctx, intent, previousRow, false)
		}); err != nil {
			return fmt.Errorf("scylla: reserve Product repository membership: %w", err)
		}
	}
	translationMutation, err := productRetirementClockMutation(intent, previousRow)
	if err != nil {
		return err
	}

	authoritative := mutationAction{
		Step: catalogueStep("delete", "Product", uid, "products_by_key", uid, "delete-authoritative"),
		Apply: func(ctx context.Context) error {
			applied, err := s.executeTranslationTargetCAS(ctx, translationMutation, func() (bool, error) {
				if reservedParent != nil {
					if err := s.mutations.injector.Inject("commit-parent-removal-authority", failureBefore); err != nil {
						return false, err
					}
				}
				if err := commitProductRegistryMutation(ctx, scyllaProductRegistryAuthorityStore{store: s}, intent, nil); err != nil {
					return false, err
				}
				if err := s.deleteProductNamespaceUIDAuthority(ctx, previousRow, namespaceUID, expectedResourceVersion); err != nil {
					return true, err
				}
				if err := s.retireTranslationTargetAuthoritative(ctx, "Product", p.Namespace, p.CreationTimestamp, uid, expectedResourceVersion, nil); err != nil {
					return true, err
				}
				if reservedParent != nil {
					if err := s.mutations.injector.Inject("finish-parent-removal-authority", failureBefore); err != nil {
						return true, err
					}
					ensureFence := func() error { return s.checkProductParentAuthorityFence(ctx, previousRow) }
					if err := s.recoverProductParentRelation(ctx, intent, head, true, ensureFence); err != nil {
						return true, err
					}
				}
				return true, s.mutations.injector.Inject("retire-product-canonical", failureAfter)
			})
			if err != nil {
				return err
			}
			if !applied {
				return datastore.ErrConflict
			}
			return nil
		},
	}
	projections := []mutationAction{
		{
			Step: catalogueStep("delete", "Product", uid, repositoryResourcesTable, uid, "delete-repository-membership"),
			Apply: func(ctx context.Context) error {
				if previousRow.RepositoryID == nil {
					return nil
				}
				return s.writeProductRepositoryMembership(ctx, intent, previousRow, true)
			},
		},
		{
			Step: catalogueStep("delete", "Product", uid, productsByNamespaceShard, uid, "delete-list"),
			Apply: func(ctx context.Context) error {
				return s.deleteProductListing(ctx, toProductRow(p))
			},
		},
		{
			Step: catalogueStep("delete", "Product", uid, categoryProductsByProductTable, uid, "delete-category-memberships"),
			Apply: func(ctx context.Context) error {
				return s.ReplaceCategoryProductMembership(ctx, p, nil)
			},
		},
		{
			Step: catalogueStep("delete", "Product", uid, ownerReferenceDependentsTable, uid, "delete-owner-references"),
			Apply: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, p.Namespace, p.RepositoryID, "Product", p.UID, p.Name, p.ResourceVersion, p.OwnerReferences, nil)
			},
			Compensate: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, p.Namespace, p.RepositoryID, "Product", p.UID, p.Name, p.ResourceVersion, nil, p.OwnerReferences)
			},
		},
		{
			Step: catalogueStep("delete", "Product", uid, "products_by_identity", p.Namespace+"/"+p.Name, "delete-name"),
			Apply: func(ctx context.Context) error {
				return s.releaseName(ctx, "products_by_identity", p.Namespace, p.Name, parsedUID)
			},
			Compensate: func(ctx context.Context) error {
				return s.reserveName(ctx, "Product", "products_by_identity", p.Namespace, p.Name, parsedUID, p.CreationTimestamp)
			},
		},
		{
			Step: catalogueStep("delete", "Product", uid, "products_by_uid", uid, "delete-uid"),
			Apply: func(ctx context.Context) error {
				return s.releaseUID(ctx, "products_by_uid", p.Namespace, parsedUID, p.CreationTimestamp)
			},
			Compensate: func(ctx context.Context) error {
				return s.reserveUID(ctx, "Product", "products_by_uid", p.Namespace, parsedUID, p.CreationTimestamp)
			},
		},
	}
	err = s.mutations.executeConditionalDelete(ctx, expectedResourceVersion, authoritative, projections...)
	if err != nil {
		return fmt.Errorf("scylla: delete product: %w", err)
	}
	if err := releaseDeletedProductClaims(ctx, scyllaProductCanonicalFenceStore{s}, intent, previousRow, func() error {
		return s.transitionProductIntentClaims(ctx, intent, previousRow, "RELEASED")
	}); err != nil {
		return fmt.Errorf("scylla: release Product delete claims: %w", err)
	}
	if err := s.mutations.injector.Inject("release-product-delete-claims", failureAfter); err != nil {
		return err
	}
	if err := s.releaseProductAuthorityFence(ctx, previousRow); err != nil {
		return fmt.Errorf("scylla: release Product delete authority: %w", err)
	}
	if err := s.finishProductMutationIntent(ctx, intent); err != nil {
		return productRecoveryUnavailable("finish Product delete intent", err)
	}
	return nil
}

// ── CategoryTaxonomy ──────────────────────────────────────────────────────────

func (s *scyllaDatastore) CreateCategoryTaxonomy(ctx context.Context, c *datastore.CategoryTaxonomy) error {
	if c == nil {
		return datastore.ErrInvalidArgument
	}
	return s.catalogMutation(ctx, "CategoryTaxonomy", c.Namespace, c.RepositoryID, c.UID, false, func() error { return s.createCategoryTaxonomy(ctx, c) })
}

func (s *scyllaDatastore) createCategoryTaxonomy(ctx context.Context, c *datastore.CategoryTaxonomy) (retErr error) {
	if err := s.requireCategoryTaxonomyLocatorsReady(ctx); err != nil {
		return err
	}
	if c != nil {
		if err := s.catalogParentsActive(ctx, c.Namespace, c.RepositoryID); err != nil {
			return err
		}
	}
	if c == nil || c.UID == "" || c.Namespace == "" || c.Name == "" {
		return fmt.Errorf("%w: category taxonomy uid, namespace, and name are required", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(c.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid category taxonomy uid %s", datastore.ErrInvalidArgument, c.UID)
	}
	if c.CreationTimestamp.IsZero() {
		c.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	}
	if err := s.invalidateCategoryAncestorNamespaceState(ctx, c.Namespace); err != nil {
		return fmt.Errorf("scylla: invalidate category ancestor coverage before create: %w", err)
	}
	if err := s.invalidateCategoryProductNamespaceState(ctx, c.Namespace); err != nil {
		return fmt.Errorf("scylla: invalidate category product coverage before create: %w", err)
	}
	defer func() {
		if err := s.invalidateCategoryAncestorNamespaceState(ctx, c.Namespace); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category ancestor coverage after create: %w", err))
		}
		if err := s.invalidateCategoryProductNamespaceState(ctx, c.Namespace); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category product coverage after create: %w", err))
		}
	}()
	row := toCategoryTaxonomyRow(c)
	if err := s.freezeTranslationTargetBirth(ctx, row); err != nil {
		return err
	}
	var (
		existed bool
	)
	err = s.executeCategoryCreation(ctx,
		mutationAction{
			Step: catalogueStep("create", "CategoryTaxonomy", c.UID, categoryTaxonomyNameClaimTable, c.Namespace+"/"+c.Name, "claim-name"),
			Apply: func(ctx context.Context) error {
				return s.claimCategoryTaxonomyName(ctx, categoryTaxonomyLocatorAuthorityRow{
					Namespace: row.Namespace, Name: row.Name, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
			},
			Compensate: func(ctx context.Context) error {
				return s.releaseCategoryTaxonomyNameClaim(ctx, categoryTaxonomyNameClaim{
					Namespace: row.Namespace, Name: row.Name, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
			},
		},
		mutationAction{
			Step: catalogueStep("create", "CategoryTaxonomy", c.UID, categoryTaxonomyUIDClaimTable, c.UID, "claim-uid"),
			Apply: func(ctx context.Context) error {
				return s.claimCategoryTaxonomyUID(ctx, categoryTaxonomyLocatorAuthorityRow{
					Namespace: row.Namespace, Name: row.Name, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
			},
			Compensate: func(ctx context.Context) error {
				return s.releaseCategoryTaxonomyUIDClaim(ctx, categoryTaxonomyUIDClaim{
					Namespace: row.Namespace, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
			},
		},
		mutationAction{
			Step: catalogueStep("create", "CategoryTaxonomy", c.UID, "category_taxonomies_by_namespace", c.UID, "write-authoritative"),
			Apply: func(ctx context.Context) error {
				applied, applyErr := s.insertAuthoritative(ctx, s.categoryTaxonomyTable, row)
				if applyErr != nil {
					return applyErr
				}
				if !applied {
					current, getErr := s.getCategoryTaxonomyByKey(ctx, row.Namespace, row.CreationTimestamp, uid)
					if getErr != nil {
						return getErr
					}
					if err := checkCategoryAuthorityConflict(current, c); err != nil {
						return err
					}
					existed = true
				}
				return nil
			},
		},
		mutationAction{
			Step: catalogueStep("create", "CategoryTaxonomy", c.UID, "category_taxonomies_by_name", c.Namespace+"/"+c.Name, "write-name-locator"),
			Apply: func(ctx context.Context) error {
				_, err := s.upsertCategoryTaxonomyNameLocator(ctx, categoryTaxonomyLocatorAuthorityRow{
					Namespace: row.Namespace, Name: row.Name, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
				return err
			},
			Compensate: func(ctx context.Context) error {
				_, err := s.deleteCategoryTaxonomyNameLocator(ctx, categoryTaxonomyNameLocator{
					Namespace: row.Namespace, Name: row.Name, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
				return err
			},
		},
		mutationAction{
			Step: catalogueStep("create", "CategoryTaxonomy", c.UID, "category_taxonomies_by_uid", c.UID, "write-uid-locator"),
			Apply: func(ctx context.Context) error {
				_, err := s.upsertCategoryTaxonomyUIDLocator(ctx, categoryTaxonomyLocatorAuthorityRow{
					Namespace: row.Namespace, Name: row.Name, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
				return err
			},
			Compensate: func(ctx context.Context) error {
				_, err := s.deleteCategoryTaxonomyUIDLocator(ctx, categoryTaxonomyUIDLocator{
					Namespace: row.Namespace, UID: uid, CreationTimestamp: row.CreationTimestamp,
				})
				return err
			},
		},
		mutationAction{
			Step: catalogueStep("create", "CategoryTaxonomy", c.UID, ownerReferenceDependentsTable, c.UID, "write-owner-references"),
			Apply: categoryCreateOwnerReferencesIfNew(&existed, func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "CategoryTaxonomy", c.UID, c.Name, c.ResourceVersion, nil, c.OwnerReferences)
			}),
		},
	)
	if err != nil {
		return fmt.Errorf("scylla: create category_taxonomy: %w", err)
	}
	if existed {
		return fmt.Errorf("%w: category taxonomy uid %s", datastore.ErrAlreadyExists, c.UID)
	}
	return nil
}

func (s *scyllaDatastore) getCategoryTaxonomyByKey(ctx context.Context, namespace string, creationTimestamp time.Time, uid gocql.UUID) (*datastore.CategoryTaxonomy, error) {
	const stmt = "SELECT %s FROM category_taxonomies_by_namespace WHERE namespace = ? AND creation_timestamp = ? AND uid = ?"
	cols := strings.Join(s.categoryTaxonomyTable.Metadata().Columns, ", ")
	var row categoryTaxonomyRow
	if err := s.session.Query(fmt.Sprintf(stmt, cols), nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(namespace, creationTimestamp, uid).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: category_taxonomy %s/%s", datastore.ErrNotFound, namespace, uid)
		}
		return nil, fmt.Errorf("scylla: get category_taxonomy by key: %w", err)
	}
	if err := s.checkLiveTranslationTargetUID(ctx, "CategoryTaxonomy", uid, row.TranslationRetired); err != nil {
		return nil, err
	}
	return fromCategoryTaxonomyRow(&row), nil
}

func (s *scyllaDatastore) GetCategoryTaxonomy(ctx context.Context, uid string) (*datastore.CategoryTaxonomy, error) {
	if err := s.requireCategoryTaxonomyLocatorsReady(ctx); err != nil {
		return nil, err
	}
	parsedUID, err := gocql.ParseUUID(uid)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid category_taxonomy uid %s", datastore.ErrNotFound, uid)
	}
	claim, err := s.loadCategoryTaxonomyUIDClaim(ctx, parsedUID)
	if err != nil {
		return nil, fmt.Errorf("scylla: get category_taxonomy uid claim: %w", err)
	}
	if claim == nil {
		return nil, fmt.Errorf("%w: category_taxonomy uid %s", datastore.ErrNotFound, uid)
	}
	_, found, retired, err := s.readCategoryTaxonomyIdentity(ctx, claim.Namespace, claim.CreationTimestamp, claim.UID)
	if err != nil {
		return nil, err
	}
	if !found || retired {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "CategoryTaxonomy", ResourceUID: uid, Projection: categoryTaxonomyUIDClaimTable,
			LookupKey: uid, Operation: "get", Type: datastore.FindingDangling,
		})
		return nil, fmt.Errorf("%w: category_taxonomy uid %s", datastore.ErrNotFound, uid)
	}
	category, err := s.getCategoryTaxonomyByKey(ctx, claim.Namespace, claim.CreationTimestamp, claim.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "CategoryTaxonomy", ResourceUID: uid, Projection: categoryTaxonomyUIDClaimTable,
			LookupKey: uid, Operation: "get", Type: datastore.FindingDangling,
		})
	}
	return category, err
}

func (s *scyllaDatastore) GetCategoryTaxonomyByName(ctx context.Context, namespace, name string) (*datastore.CategoryTaxonomy, error) {
	if err := s.requireCategoryTaxonomyLocatorsReady(ctx); err != nil {
		return nil, err
	}
	claim, err := s.loadCategoryTaxonomyNameClaim(ctx, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("scylla: get category_taxonomy name claim: %w", err)
	}
	if claim == nil {
		return nil, fmt.Errorf("%w: category_taxonomy %s/%s", datastore.ErrNotFound, namespace, name)
	}
	_, found, retired, err := s.readCategoryTaxonomyIdentity(ctx, claim.Namespace, claim.CreationTimestamp, claim.UID)
	if err != nil {
		return nil, err
	}
	if !found || retired {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "CategoryTaxonomy", ResourceUID: claim.UID.String(), Projection: categoryTaxonomyNameClaimTable,
			LookupKey: namespace + "/" + name, Operation: "get_by_name", Type: datastore.FindingDangling,
		})
		return nil, fmt.Errorf("%w: category_taxonomy %s/%s", datastore.ErrNotFound, namespace, name)
	}
	category, err := s.getCategoryTaxonomyByKey(ctx, namespace, claim.CreationTimestamp, claim.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "CategoryTaxonomy", ResourceUID: claim.UID.String(), Projection: categoryTaxonomyNameClaimTable,
			LookupKey: namespace + "/" + name, Operation: "get_by_name", Type: datastore.FindingDangling,
		})
		return nil, err
	}
	if err == nil && (category.Name != name || category.Namespace != namespace) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "CategoryTaxonomy", ResourceUID: claim.UID.String(), Projection: categoryTaxonomyNameClaimTable,
			LookupKey: namespace + "/" + name, Operation: "get_by_name", Type: datastore.FindingStale,
		})
		return nil, fmt.Errorf("%w: stale category taxonomy name projection %s/%s", datastore.ErrNotFound, namespace, name)
	}
	return category, err
}

func (s *scyllaDatastore) ListCategoryTaxonomies(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.CategoryTaxonomy], error) {
	page, err := page.BoundedProductPage()
	if err != nil {
		return nil, err
	}
	if err := datastore.RejectClosureCursors(page); err != nil {
		return nil, err
	}
	limit := page.Limit()
	pq := buildPaginatedSelect(s.categoryTaxonomyTable, page, "namespace", namespace, clusterKeys{TimestampCol: "creation_timestamp", IDCol: "uid"}, nil, nil)

	var rows []categoryTaxonomyRow
	if err := s.session.Query(pq.Stmt, nil).WithContext(ctx).Bind(pq.Args...).SelectRelease(&rows); err != nil {
		return nil, fmt.Errorf("scylla: list category_taxonomies: %w", err)
	}

	if page.Last > 0 {
		reverseRows(rows)
	}

	cats := make([]*datastore.CategoryTaxonomy, len(rows))
	for i := range rows {
		if err := s.checkTranslationTargetPageUID(ctx, "CategoryTaxonomy", rows[i].UID, rows[i].TranslationRetired); err != nil {
			return nil, err
		}
		cats[i] = fromCategoryTaxonomyRow(&rows[i])
	}

	return buildPageResult(cats, limit, page), nil
}

func (s *scyllaDatastore) UpdateCategoryTaxonomy(ctx context.Context, c *datastore.CategoryTaxonomy, expectedResourceVersion string) error {
	if c == nil {
		return datastore.ErrInvalidArgument
	}
	return s.catalogMutation(ctx, "CategoryTaxonomy", c.Namespace, c.RepositoryID, c.UID, false, func() error { return s.updateCategoryTaxonomy(ctx, c, expectedResourceVersion) })
}

func (s *scyllaDatastore) updateCategoryTaxonomy(ctx context.Context, c *datastore.CategoryTaxonomy, expectedResourceVersion string) (retErr error) {
	if err := s.requireCategoryTaxonomyLocatorsReady(ctx); err != nil {
		return err
	}
	if c != nil {
		if err := s.catalogParentsActive(ctx, c.Namespace, c.RepositoryID); err != nil {
			return err
		}
	}
	if c == nil {
		return fmt.Errorf("%w: category taxonomy is nil", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(c.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid category taxonomy uid %s", datastore.ErrInvalidArgument, c.UID)
	}
	var existing *datastore.CategoryTaxonomy
	if c.CreationTimestamp.IsZero() {
		existing, err = s.GetCategoryTaxonomy(ctx, c.UID)
	} else {
		existing, err = s.getCategoryTaxonomyByKey(ctx, c.Namespace, c.CreationTimestamp, uid)
	}
	if err != nil {
		return err
	}
	if existing.Namespace != c.Namespace || existing.Name != c.Name {
		return fmt.Errorf("%w: category taxonomy identity is immutable", datastore.ErrConflict)
	}
	if err := datastore.ValidateCatalogUpdateVersion(existing.ResourceVersion, expectedResourceVersion, c.ResourceVersion); err != nil {
		return err
	}
	previousRows, err := categoryAncestorRowsFor(existing)
	if err != nil {
		return err
	}
	currentRows, err := categoryAncestorRowsFor(c)
	if err != nil {
		return err
	}
	ancestorChanged := !slices.Equal(previousRows, currentRows)
	if ancestorChanged {
		if err := s.invalidateCategoryAncestorNamespaceState(ctx, c.Namespace); err != nil {
			return fmt.Errorf("scylla: invalidate category ancestor coverage before update: %w", err)
		}
		if err := s.invalidateCategoryProductNamespaceState(ctx, c.Namespace); err != nil {
			return fmt.Errorf("scylla: invalidate category product coverage before update: %w", err)
		}
		defer func() {
			if err := s.invalidateCategoryAncestorNamespaceState(ctx, c.Namespace); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category ancestor coverage after update: %w", err))
			}
			if err := s.invalidateCategoryProductNamespaceState(ctx, c.Namespace); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category product coverage after update: %w", err))
			}
		}()
	}
	row := toCategoryTaxonomyRow(c)
	row.CreationTimestamp = existing.CreationTimestamp
	existingUID := mustParseUUID(existing.UID)
	identity := categoryTaxonomyLocatorAuthorityRow{
		Namespace: row.Namespace, Name: row.Name, UID: existingUID, CreationTimestamp: row.CreationTimestamp,
	}
	if err := s.assertCategoryTaxonomyClaims(ctx, identity); err != nil {
		return err
	}

	actions := []mutationAction{
		{
			Step: catalogueStep("update", "CategoryTaxonomy", c.UID, "category_taxonomies_by_namespace", c.UID, "update-authoritative"),
			Apply: func(ctx context.Context) error {
				return s.updateCategoryTaxonomyAuthoritative(ctx, row, expectedResourceVersion)
			},
		},
		{
			Step: catalogueStep("update", "CategoryTaxonomy", c.UID, "category_taxonomies_by_name", c.Namespace+"/"+c.Name, "converge-name"),
			Apply: func(ctx context.Context) error {
				_, err := s.upsertCategoryTaxonomyNameLocator(ctx, identity)
				return err
			},
		},
		{
			Step: catalogueStep("update", "CategoryTaxonomy", c.UID, "category_taxonomies_by_uid", c.UID, "converge-uid"),
			Apply: func(ctx context.Context) error {
				_, err := s.upsertCategoryTaxonomyUIDLocator(ctx, identity)
				return err
			},
		},
		{
			Step: catalogueStep("update", "CategoryTaxonomy", c.UID, ownerReferenceDependentsTable, c.UID, "converge-owner-references"),
			Apply: func(ctx context.Context) error {
				if existing.RepositoryID != c.RepositoryID {
					if err := s.syncOwnerReferenceDependents(ctx, c.Namespace, existing.RepositoryID, "CategoryTaxonomy", c.UID, c.Name, existing.ResourceVersion, existing.OwnerReferences, nil); err != nil {
						return err
					}
					return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "CategoryTaxonomy", c.UID, c.Name, c.ResourceVersion, nil, c.OwnerReferences)
				}
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "CategoryTaxonomy", c.UID, c.Name, c.ResourceVersion, existing.OwnerReferences, c.OwnerReferences)
			},
		},
	}
	if ancestorChanged {
		obsolete := datastore.ObsoleteCategoryAncestorRows(previousRows, currentRows)
		actions = append(actions, mutationAction{
			Step: catalogueStep("update", "CategoryTaxonomy", c.UID, categoryAncestorIndexTable, c.Namespace+"/"+c.Name, "write-ancestor-index"),
			Apply: func(ctx context.Context) error {
				return s.syncCategoryAncestorRows(ctx, c, currentRows, obsolete)
			},
		})
	}
	err = s.mutations.executeUpdate(ctx, row.ResourceVersion, actions[0], actions[1:]...)
	if err != nil {
		if ancestorChanged && errors.Is(err, datastore.ErrRepairRequired) {
			datastore.CategoryAncestorIndexRepairRequiredTotal.Add(context.Background(), 1)
		}
		return fmt.Errorf("scylla: update category_taxonomies_by_namespace: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) UpdateCategoryTaxonomyStatus(ctx context.Context, namespace, name string, patch datastore.CategoryTaxonomyStatusPatch) (*datastore.CategoryTaxonomy, error) {
	existing, err := s.GetCategoryTaxonomyByName(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	if patch.ResourceVersion != existing.ResourceVersion {
		return nil, datastore.ErrConflict
	}
	var updated *datastore.CategoryTaxonomy
	err = s.withExistingNamespaceCatalogFence(ctx, existing.Namespace, true, func() error {
		current, err := s.GetCategoryTaxonomyByName(ctx, namespace, name)
		if err != nil {
			return err
		}
		if current.UID != existing.UID || !scyllaTimestampEqual(current.CreationTimestamp, existing.CreationTimestamp) {
			return datastore.ErrConflict
		}
		updated, err = s.updateCategoryTaxonomyStatus(ctx, current, patch)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *scyllaDatastore) updateCategoryTaxonomyStatus(ctx context.Context, existing *datastore.CategoryTaxonomy, patch datastore.CategoryTaxonomyStatusPatch) (updated *datastore.CategoryTaxonomy, retErr error) {
	observedResourceVersion := existing.ResourceVersion

	var previousRows []datastore.CategoryAncestorRow
	if patch.Resolved != nil {
		var err error
		previousRows, err = categoryAncestorRowsFor(existing)
		if err != nil {
			return nil, err
		}
	}

	if applyErr := datastore.ApplyCategoryTaxonomyStatusPatch(existing, patch); applyErr != nil {
		return nil, applyErr
	}
	if patch.Resolved != nil {
		currentRows, err := categoryAncestorRowsFor(existing)
		if err != nil {
			return nil, err
		}
		if !slices.Equal(previousRows, currentRows) {
			if err := s.invalidateCategoryProductNamespaceState(ctx, existing.Namespace); err != nil {
				return nil, fmt.Errorf("scylla: invalidate category product coverage before status update: %w", err)
			}
			defer func() {
				if err := s.invalidateCategoryProductNamespaceState(ctx, existing.Namespace); err != nil {
					retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category product coverage after status update: %w", err))
				}
			}()
		}
		if err := s.invalidateCategoryAncestorNamespaceState(ctx, existing.Namespace); err != nil {
			return nil, fmt.Errorf("scylla: invalidate category ancestor coverage before status update: %w", err)
		}
		defer func() {
			if err := s.invalidateCategoryAncestorNamespaceState(ctx, existing.Namespace); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category ancestor coverage after status update: %w", err))
			}
		}()
	}

	row := toCategoryTaxonomyRow(existing)
	existingUID := mustParseUUID(existing.UID)

	// Lightweight transaction (IF resource_version=?) closes the race
	// between the read above and this write: if another writer updated
	// the row concurrently, the condition fails and applied is false,
	// which we surface as ErrConflict rather than silently overwriting a
	// newer version (spec 040 FR-009).
	const updStatus = "UPDATE category_taxonomies_by_namespace SET resource_version=?, status=? " +
		"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null"
	authoritative := mutationAction{
		Step: catalogueStep("update-status", "CategoryTaxonomy", existing.UID, "category_taxonomies_by_namespace", existing.UID, "update-authoritative"),
		Apply: func(ctx context.Context) error {
			applied, err := s.session.Query(updStatus, nil).WithContext(ctx).Bind(
				row.ResourceVersion, row.Status,
				row.Namespace, row.CreationTimestamp, existingUID,
				observedResourceVersion,
			).ExecCASRelease()
			if err != nil {
				return fmt.Errorf("scylla: update category_taxonomies_by_namespace status: %w", err)
			}
			if !applied {
				return datastore.ErrConflict
			}
			return nil
		},
	}
	if patch.Resolved == nil {
		if err := authoritative.Apply(ctx); err != nil {
			return nil, err
		}
		return existing, nil
	}

	currentRows, err := categoryAncestorRowsFor(existing)
	if err != nil {
		return nil, err
	}
	obsolete := datastore.ObsoleteCategoryAncestorRows(previousRows, currentRows)
	if err := s.mutations.executeUpdate(ctx, existing.ResourceVersion, authoritative,
		mutationAction{
			Step: catalogueStep("update-status", "CategoryTaxonomy", existing.UID, categoryAncestorIndexTable, existing.Namespace+"/"+existing.Name, "write-ancestor-index"),
			Apply: func(ctx context.Context) error {
				return s.syncCategoryAncestorRows(ctx, existing, currentRows, obsolete)
			},
		},
	); err != nil {
		if errors.Is(err, datastore.ErrRepairRequired) {
			datastore.CategoryAncestorIndexRepairRequiredTotal.Add(context.Background(), 1)
		}
		return nil, err
	}
	return existing, nil
}

func (s *scyllaDatastore) DeleteCategoryTaxonomy(ctx context.Context, uid string) error {
	c, err := s.GetCategoryTaxonomy(ctx, uid)
	if err != nil {
		return err
	}
	return s.deleteCategoryTaxonomyWithResourceVersion(ctx, c, c.ResourceVersion)
}

func (s *scyllaDatastore) deleteCategoryTaxonomyWithResourceVersion(ctx context.Context, c *datastore.CategoryTaxonomy, expectedResourceVersion string) error {
	return s.catalogMutation(ctx, "CategoryTaxonomy", c.Namespace, c.RepositoryID, c.UID, true, func() error {
		return s.deleteCategoryTaxonomyFenced(ctx, c, expectedResourceVersion)
	})
}

func (s *scyllaDatastore) deleteCategoryTaxonomyFenced(ctx context.Context, c *datastore.CategoryTaxonomy, expectedResourceVersion string) (retErr error) {
	parsedUID := mustParseUUID(c.UID)
	identity := categoryTaxonomyLocatorAuthorityRow{
		Namespace: c.Namespace, Name: c.Name, UID: parsedUID, CreationTimestamp: c.CreationTimestamp,
	}
	if err := s.assertCategoryTaxonomyClaims(ctx, identity); err != nil {
		return err
	}
	if err := s.invalidateCategoryAncestorNamespaceState(ctx, c.Namespace); err != nil {
		return fmt.Errorf("scylla: invalidate category ancestor coverage before delete: %w", err)
	}
	if err := s.invalidateCategoryProductNamespaceState(ctx, c.Namespace); err != nil {
		return fmt.Errorf("scylla: invalidate category product coverage before delete: %w", err)
	}
	defer func() {
		if err := s.invalidateCategoryAncestorNamespaceState(ctx, c.Namespace); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category ancestor coverage after delete: %w", err))
		}
		if err := s.invalidateCategoryProductNamespaceState(ctx, c.Namespace); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("scylla: invalidate category product coverage after delete: %w", err))
		}
	}()

	err := s.mutations.executeConditionalDelete(ctx, expectedResourceVersion,
		mutationAction{
			Step: catalogueStep("delete", "CategoryTaxonomy", c.UID, "category_taxonomies_by_namespace", c.UID, "delete-authoritative"),
			Apply: func(ctx context.Context) error {
				return s.retireTranslationTargetAuthoritative(ctx, "CategoryTaxonomy", c.Namespace, c.CreationTimestamp, c.UID, expectedResourceVersion, nil)
			},
		},
		mutationAction{
			Step: catalogueStep("delete", "CategoryTaxonomy", c.UID, ownerReferenceDependentsTable, c.UID, "delete-owner-references"),
			Apply: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "CategoryTaxonomy", c.UID, c.Name, c.ResourceVersion, c.OwnerReferences, nil)
			},
			Compensate: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "CategoryTaxonomy", c.UID, c.Name, c.ResourceVersion, nil, c.OwnerReferences)
			},
		},
		mutationAction{
			Step: catalogueStep("delete", "CategoryTaxonomy", c.UID, categoryAncestorIndexTable, c.Namespace+"/"+c.Name, "delete-ancestor-index"),
			Apply: func(ctx context.Context) error {
				return s.removeCategoryAncestorRows(ctx, c)
			},
			Compensate: func(ctx context.Context) error {
				return s.restoreCategoryAncestorRows(ctx, c)
			},
		},
		mutationAction{
			Step: catalogueStep("delete", "CategoryTaxonomy", c.UID, categoryTaxonomyNameClaimTable, c.Namespace+"/"+c.Name, "release-name-claim"),
			Apply: func(ctx context.Context) error {
				return s.releaseCategoryTaxonomyNameClaim(ctx, categoryTaxonomyNameClaim{
					Namespace: c.Namespace, Name: c.Name, UID: parsedUID, CreationTimestamp: c.CreationTimestamp,
				})
			},
			Compensate: func(ctx context.Context) error {
				_, err := s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, identity, "", c.Namespace)
				return err
			},
		},
		mutationAction{
			Step: catalogueStep("delete", "CategoryTaxonomy", c.UID, categoryTaxonomyUIDClaimTable, c.UID, "release-uid-claim"),
			Apply: func(ctx context.Context) error {
				return s.releaseCategoryTaxonomyUIDClaim(ctx, categoryTaxonomyUIDClaim{
					Namespace: c.Namespace, UID: parsedUID, CreationTimestamp: c.CreationTimestamp,
				})
			},
			Compensate: func(ctx context.Context) error {
				_, err := s.ensureCategoryTaxonomyIdentityClaimsAndLocators(ctx, identity, "", c.Namespace)
				return err
			},
		},
	)
	if err != nil {
		return fmt.Errorf("scylla: delete category_taxonomy: %w", err)
	}
	return nil
}

// ── Collection ────────────────────────────────────────────────────────────────

func (s *scyllaDatastore) CreateCollection(ctx context.Context, c *datastore.Collection) error {
	if c == nil {
		return datastore.ErrInvalidArgument
	}
	return s.catalogMutation(ctx, "Collection", c.Namespace, c.RepositoryID, c.UID, false, func() error { return s.createCollection(ctx, c) })
}

func (s *scyllaDatastore) createCollection(ctx context.Context, c *datastore.Collection) error {
	if c != nil {
		if err := s.catalogParentsActive(ctx, c.Namespace, c.RepositoryID); err != nil {
			return err
		}
	}
	if c == nil || c.UID == "" || c.Namespace == "" || c.Name == "" {
		return fmt.Errorf("%w: collection uid, namespace, and name are required", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(c.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid collection uid %s", datastore.ErrInvalidArgument, c.UID)
	}
	if c.CreationTimestamp.IsZero() {
		c.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	}
	row := toCollectionRow(c)
	if err := s.freezeTranslationTargetBirth(ctx, row); err != nil {
		return err
	}
	var (
		existed      bool
		nameReserved bool
		uidReserved  bool
	)
	err = s.mutations.execute(ctx,
		mutationAction{
			Step: catalogueStep("create", "Collection", c.UID, "collections_by_name", c.Namespace+"/"+c.Name, "reserve-name"),
			Apply: func(ctx context.Context) error {
				var reserveErr error
				nameReserved, reserveErr = s.reserveNameOwned(ctx, "Collection", "collections_by_name", row.Namespace, row.Name, uid, row.CreationTimestamp)
				return reserveErr
			},
			Compensate: func(ctx context.Context) error {
				if !nameReserved {
					return nil
				}
				return s.releaseName(ctx, "collections_by_name", row.Namespace, row.Name, uid)
			},
		},
		mutationAction{
			Step: catalogueStep("create", "Collection", c.UID, "collections_by_uid", c.UID, "reserve-uid"),
			Apply: func(ctx context.Context) error {
				var reserveErr error
				uidReserved, reserveErr = s.reserveUIDOwned(ctx, "Collection", "collections_by_uid", row.Namespace, uid, row.CreationTimestamp)
				return reserveErr
			},
			Compensate: func(ctx context.Context) error {
				if !uidReserved {
					return nil
				}
				return s.releaseUID(ctx, "collections_by_uid", row.Namespace, uid, row.CreationTimestamp)
			},
		},
		mutationAction{
			Step: catalogueStep("create", "Collection", c.UID, "collections_by_namespace", c.UID, "write-authoritative"),
			Apply: func(ctx context.Context) error {
				applied, applyErr := s.insertAuthoritative(ctx, s.collectionTable, row)
				if applyErr != nil {
					return applyErr
				}
				if !applied {
					current, getErr := s.getCollectionByKey(ctx, row.Namespace, row.CreationTimestamp, uid)
					if getErr != nil {
						return getErr
					}
					if current.UID != c.UID || current.Name != c.Name {
						return fmt.Errorf("%w: collection uid %s already has a different authoritative row", datastore.ErrAlreadyExists, c.UID)
					}
					existed = true
				}
				return nil
			},
			Compensate: func(ctx context.Context) error {
				if existed {
					return nil
				}
				return s.deleteCollectionAuthoritative(ctx, row, row.ResourceVersion)
			},
		},
		mutationAction{
			Step: catalogueStep("create", "Collection", c.UID, ownerReferenceDependentsTable, c.UID, "write-owner-references"),
			Apply: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "Collection", c.UID, c.Name, c.ResourceVersion, nil, c.OwnerReferences)
			},
			Compensate: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "Collection", c.UID, c.Name, c.ResourceVersion, c.OwnerReferences, nil)
			},
		},
	)
	if err != nil {
		return fmt.Errorf("scylla: create collection: %w", err)
	}
	if existed {
		return fmt.Errorf("%w: collection uid %s", datastore.ErrAlreadyExists, c.UID)
	}
	return nil
}

func (s *scyllaDatastore) GetCollection(ctx context.Context, uid string) (*datastore.Collection, error) {
	parsedUID, err := gocql.ParseUUID(uid)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid collection uid %s", datastore.ErrNotFound, uid)
	}
	getUID, names := s.collectionByUIDTable.Get()
	var uidRow collectionUIDRow
	if err := s.session.Query(getUID, names).BindMap(qb.M{"uid": parsedUID}).GetRelease(&uidRow); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: collection uid %s", datastore.ErrNotFound, uid)
		}
		return nil, fmt.Errorf("scylla: get collection (uid lookup): %w", err)
	}
	collection, err := s.getCollectionByKey(ctx, uidRow.Namespace, uidRow.CreationTimestamp, uidRow.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "Collection", ResourceUID: uid, Projection: "collections_by_uid",
			LookupKey: uid, Operation: "get", Type: datastore.FindingDangling,
		})
	}
	return collection, err
}

func (s *scyllaDatastore) GetCollectionByName(ctx context.Context, namespace, name string) (*datastore.Collection, error) {
	getName, nameNames := s.collectionByNameTable.Get()
	var nameRow collectionNameRow
	if err := s.session.Query(getName, nameNames).BindMap(qb.M{"namespace": namespace, "name": name}).GetRelease(&nameRow); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: collection %s/%s", datastore.ErrNotFound, namespace, name)
		}
		return nil, fmt.Errorf("scylla: get collection by name: %w", err)
	}
	collection, err := s.getCollectionByKey(ctx, nameRow.Namespace, nameRow.CreationTimestamp, nameRow.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "Collection", ResourceUID: nameRow.UID.String(), Projection: "collections_by_name",
			LookupKey: namespace + "/" + name, Operation: "get_by_name", Type: datastore.FindingDangling,
		})
		return nil, err
	}
	if err == nil && (collection.Name != name || collection.Namespace != namespace) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "Collection", ResourceUID: nameRow.UID.String(), Projection: "collections_by_name",
			LookupKey: namespace + "/" + name, Operation: "get_by_name", Type: datastore.FindingStale,
		})
		return nil, fmt.Errorf("%w: stale collection name projection %s/%s", datastore.ErrNotFound, namespace, name)
	}
	return collection, err
}

func (s *scyllaDatastore) getCollectionByKey(ctx context.Context, namespace string, createdAt time.Time, uid gocql.UUID) (*datastore.Collection, error) {
	cols := strings.Join(s.collectionTable.Metadata().Columns, ", ")
	stmt := fmt.Sprintf(
		"SELECT %s FROM collections_by_namespace WHERE namespace = ? AND creation_timestamp = ? AND uid = ?",
		cols,
	)
	var row collectionRow
	if err := s.session.Query(stmt, nil).WithContext(ctx).Consistency(gocql.Serial).Bind(namespace, createdAt, uid).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: collection namespace=%s uid=%s", datastore.ErrNotFound, namespace, uid)
		}
		return nil, fmt.Errorf("scylla: get collection by key: %w", err)
	}
	if err := s.checkLiveTranslationTargetUID(ctx, "Collection", uid, row.TranslationRetired); err != nil {
		return nil, err
	}
	return fromCollectionRow(&row), nil
}

func (s *scyllaDatastore) ListCollections(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.Collection], error) {
	page, err := page.BoundedProductPage()
	if err != nil {
		return nil, err
	}
	limit := page.Limit()
	pq := buildPaginatedSelect(s.collectionTable, page, "namespace", namespace, collectionClusterKeys, nil, nil)

	var rows []collectionRow
	if err := s.session.Query(pq.Stmt, nil).WithContext(ctx).Bind(pq.Args...).SelectRelease(&rows); err != nil {
		return nil, fmt.Errorf("scylla: list collections: %w", err)
	}

	if page.Last > 0 {
		reverseRows(rows)
	}

	items := make([]*datastore.Collection, len(rows))
	for i := range rows {
		if err := s.checkTranslationTargetPageUID(ctx, "Collection", rows[i].UID, rows[i].TranslationRetired); err != nil {
			return nil, err
		}
		items[i] = fromCollectionRow(&rows[i])
	}

	return buildPageResult(items, limit, page), nil
}

func (s *scyllaDatastore) UpdateCollection(ctx context.Context, c *datastore.Collection, expectedResourceVersion string) error {
	if c == nil {
		return datastore.ErrInvalidArgument
	}
	return s.catalogMutation(ctx, "Collection", c.Namespace, c.RepositoryID, c.UID, false, func() error { return s.updateCollection(ctx, c, expectedResourceVersion) })
}

func (s *scyllaDatastore) updateCollection(ctx context.Context, c *datastore.Collection, expectedResourceVersion string) error {
	if c != nil {
		if err := s.catalogParentsActive(ctx, c.Namespace, c.RepositoryID); err != nil {
			return err
		}
	}
	if c == nil {
		return fmt.Errorf("%w: collection is nil", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(c.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid collection uid %s", datastore.ErrInvalidArgument, c.UID)
	}
	var existing *datastore.Collection
	if c.CreationTimestamp.IsZero() {
		existing, err = s.GetCollection(ctx, c.UID)
	} else {
		existing, err = s.getCollectionByKey(ctx, c.Namespace, c.CreationTimestamp, uid)
	}
	if err != nil {
		return err
	}
	if existing.Namespace != c.Namespace || existing.Name != c.Name {
		return fmt.Errorf("%w: collection identity is immutable", datastore.ErrConflict)
	}
	if err := datastore.ValidateCatalogUpdateVersion(existing.ResourceVersion, expectedResourceVersion, c.ResourceVersion); err != nil {
		return err
	}
	row := toCollectionRow(c)
	row.CreationTimestamp = existing.CreationTimestamp
	existingUID := mustParseUUID(existing.UID)

	err = s.mutations.executeUpdate(ctx, row.ResourceVersion,
		mutationAction{
			Step: catalogueStep("update", "Collection", c.UID, "collections_by_namespace", c.UID, "update-authoritative"),
			Apply: func(ctx context.Context) error {
				return s.updateCollectionAuthoritative(ctx, row, expectedResourceVersion)
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Collection", c.UID, "collections_by_name", c.Namespace+"/"+c.Name, "converge-name"),
			Apply: func(ctx context.Context) error {
				return s.reserveName(ctx, "Collection", "collections_by_name", row.Namespace, row.Name, existingUID, row.CreationTimestamp)
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Collection", c.UID, "collections_by_uid", c.UID, "converge-uid"),
			Apply: func(ctx context.Context) error {
				return s.reserveUID(ctx, "Collection", "collections_by_uid", row.Namespace, existingUID, row.CreationTimestamp)
			},
		},
		mutationAction{
			Step: catalogueStep("update", "Collection", c.UID, ownerReferenceDependentsTable, c.UID, "converge-owner-references"),
			Apply: func(ctx context.Context) error {
				if existing.RepositoryID != c.RepositoryID {
					if err := s.syncOwnerReferenceDependents(ctx, c.Namespace, existing.RepositoryID, "Collection", c.UID, c.Name, existing.ResourceVersion, existing.OwnerReferences, nil); err != nil {
						return err
					}
					return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "Collection", c.UID, c.Name, c.ResourceVersion, nil, c.OwnerReferences)
				}
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "Collection", c.UID, c.Name, c.ResourceVersion, existing.OwnerReferences, c.OwnerReferences)
			},
		},
	)
	if err != nil {
		return fmt.Errorf("scylla: update collections_by_namespace: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) DeleteCollection(ctx context.Context, uid string) error {
	c, err := s.GetCollection(ctx, uid)
	if err != nil {
		return err
	}
	return s.deleteCollectionWithResourceVersion(ctx, c, c.ResourceVersion)
}

func (s *scyllaDatastore) DeleteCollectionWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error {
	c, err := s.GetCollection(ctx, uid)
	if err != nil {
		return err
	}
	return s.deleteCollectionWithResourceVersion(ctx, c, expectedResourceVersion)
}

func (s *scyllaDatastore) deleteCollectionWithResourceVersion(ctx context.Context, c *datastore.Collection, expectedResourceVersion string) error {
	return s.catalogMutation(ctx, "Collection", c.Namespace, c.RepositoryID, c.UID, true, func() error {
		return s.deleteCollectionFenced(ctx, c, expectedResourceVersion)
	})
}

func (s *scyllaDatastore) deleteCollectionFenced(ctx context.Context, c *datastore.Collection, expectedResourceVersion string) error {
	uid := c.UID
	parsedUID := mustParseUUID(uid)

	authoritative := mutationAction{
		Step: catalogueStep("delete", "Collection", uid, "collections_by_namespace", uid, "delete-authoritative"),
		Apply: func(ctx context.Context) error {
			return s.retireTranslationTargetAuthoritative(ctx, "Collection", c.Namespace, c.CreationTimestamp, uid, expectedResourceVersion, nil)
		},
	}
	projections := []mutationAction{
		{
			Step: catalogueStep("delete", "Collection", uid, ownerReferenceDependentsTable, uid, "delete-owner-references"),
			Apply: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "Collection", c.UID, c.Name, c.ResourceVersion, c.OwnerReferences, nil)
			},
			Compensate: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, c.Namespace, c.RepositoryID, "Collection", c.UID, c.Name, c.ResourceVersion, nil, c.OwnerReferences)
			},
		},
		{
			Step: catalogueStep("delete", "Collection", uid, "collections_by_name", c.Namespace+"/"+c.Name, "delete-name"),
			Apply: func(ctx context.Context) error {
				return s.releaseName(ctx, "collections_by_name", c.Namespace, c.Name, parsedUID)
			},
			Compensate: func(ctx context.Context) error {
				return s.reserveName(ctx, "Collection", "collections_by_name", c.Namespace, c.Name, parsedUID, c.CreationTimestamp)
			},
		},
		{
			Step: catalogueStep("delete", "Collection", uid, "collections_by_uid", uid, "delete-uid"),
			Apply: func(ctx context.Context) error {
				return s.releaseUID(ctx, "collections_by_uid", c.Namespace, parsedUID, c.CreationTimestamp)
			},
			Compensate: func(ctx context.Context) error {
				return s.reserveUID(ctx, "Collection", "collections_by_uid", c.Namespace, parsedUID, c.CreationTimestamp)
			},
		},
	}
	err := s.mutations.executeConditionalDelete(ctx, expectedResourceVersion, authoritative, projections...)
	if err != nil {
		return fmt.Errorf("scylla: delete collection: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) ListProductsByLabelSelector(ctx context.Context, namespace string, selector catalog.LabelSelector) ([]*datastore.Product, error) {
	return listProductsByLabelSelector(ctx, s, namespace, selector)
}

func listProductsByLabelSelector(ctx context.Context, store interface {
	GetNamespaceByName(context.Context, string) (*datastore.Namespace, error)
	ListProducts(context.Context, string, datastore.PageParams) (*datastore.PageResult[datastore.Product], error)
	ProductCursorKey(context.Context) ([]byte, error)
}, namespace string, selector catalog.LabelSelector) ([]*datastore.Product, error) {
	const batchSize = 500
	parent, err := store.GetNamespaceByName(ctx, namespace)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var (
		matched []*datastore.Product
		page    = datastore.PageParams{First: batchSize, NamespaceUID: parent.UID}
	)
	for {
		result, err := store.ListProducts(ctx, namespace, page)
		if err != nil {
			return nil, err
		}
		for _, p := range result.Items {
			if catalog.MatchesLabels(&selector, p.Labels) {
				matched = append(matched, p)
			}
		}
		if !result.HasNext {
			break
		}
		if len(result.Items) == 0 {
			return nil, fmt.Errorf("%w: Product selector received an empty nonterminal page", datastore.ErrProjectionNotReady)
		}
		last := result.Items[len(result.Items)-1]
		if result.EndCursor != nil && (result.EndCursor.Inclusive || result.EndCursor.ID != last.UID ||
			!result.EndCursor.CreatedAt.Equal(last.CreationTimestamp)) {
			return nil, fmt.Errorf("%w: Product selector received a non-edge cursor", datastore.ErrProjectionNotReady)
		}
		key, err := store.ProductCursorKey(ctx)
		if err != nil {
			return nil, err
		}
		codec, err := datastore.NewProductCursorCodec(key)
		if err != nil {
			return nil, err
		}
		page.After, err = codec.Encode(productListingCursorScope(parent.UID),
			productListingCursorPositions(last.CreationTimestamp, last.UID))
		if err != nil {
			return nil, err
		}
	}
	return matched, nil
}

// ── ProductVariant ────────────────────────────────────────────────────────────

func (s *scyllaDatastore) CreateProductVariant(ctx context.Context, v *datastore.ProductVariant) error {
	if v == nil {
		return datastore.ErrInvalidArgument
	}
	return s.legacyProductVariantWrite(ctx, func(ctx context.Context) error {
		return s.catalogMutation(ctx, "ProductVariant", v.Namespace, v.RepositoryID, v.UID, false, func() error { return s.createProductVariant(ctx, v) })
	})
}

func (s *scyllaDatastore) createProductVariant(ctx context.Context, v *datastore.ProductVariant) error {
	if v != nil {
		if err := s.catalogParentsActive(ctx, v.Namespace, v.RepositoryID); err != nil {
			return err
		}
	}
	if v == nil || v.UID == "" || v.Namespace == "" || v.Name == "" {
		return fmt.Errorf("%w: product variant uid, namespace, and name are required", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(v.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid product variant uid %s", datastore.ErrInvalidArgument, v.UID)
	}
	if v.CreationTimestamp.IsZero() {
		v.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	}
	row := toProductVariantRow(v)
	if err := s.freezeTranslationTargetBirth(ctx, row); err != nil {
		return err
	}
	var (
		existed      bool
		nameReserved bool
		uidReserved  bool
		skuReserved  bool
	)
	actions := []mutationAction{
		{
			Step: catalogueStep("create", "ProductVariant", v.UID, "product_variants_by_name", v.Namespace+"/"+v.Name, "reserve-name"),
			Apply: func(ctx context.Context) error {
				var reserveErr error
				nameReserved, reserveErr = s.reserveNameOwned(ctx, "ProductVariant", "product_variants_by_name", row.Namespace, row.Name, uid, row.CreationTimestamp)
				return reserveErr
			},
			Compensate: func(ctx context.Context) error {
				if !nameReserved {
					return nil
				}
				return s.releaseName(ctx, "product_variants_by_name", row.Namespace, row.Name, uid)
			},
		},
		{
			Step: catalogueStep("create", "ProductVariant", v.UID, "product_variants_by_uid", v.UID, "reserve-uid"),
			Apply: func(ctx context.Context) error {
				var reserveErr error
				uidReserved, reserveErr = s.reserveUIDOwned(ctx, "ProductVariant", "product_variants_by_uid", row.Namespace, uid, row.CreationTimestamp)
				return reserveErr
			},
			Compensate: func(ctx context.Context) error {
				if !uidReserved {
					return nil
				}
				return s.releaseUID(ctx, "product_variants_by_uid", row.Namespace, uid, row.CreationTimestamp)
			},
		},
	}
	if row.SKU != "" {
		actions = append(actions, mutationAction{
			Step: catalogueStep("create", "ProductVariant", v.UID, "product_variants_by_sku", v.Namespace+"/"+v.SKU, "reserve-sku"),
			Apply: func(ctx context.Context) error {
				var reserveErr error
				skuReserved, reserveErr = s.reserveSKUOwned(ctx, row.Namespace, row.SKU, uid, row.CreationTimestamp)
				return reserveErr
			},
			Compensate: func(ctx context.Context) error {
				if !skuReserved {
					return nil
				}
				return s.releaseSKU(ctx, row.Namespace, row.SKU, uid)
			},
		})
	}
	actions = append(actions, mutationAction{
		Step: catalogueStep("create", "ProductVariant", v.UID, "product_variants_by_namespace", v.UID, "write-authoritative"),
		Apply: func(ctx context.Context) error {
			applied, applyErr := s.insertAuthoritative(ctx, s.productVariantByNamespaceTable, row)
			if applyErr != nil {
				return applyErr
			}
			if !applied {
				current, getErr := s.getProductVariantByKey(ctx, row.Namespace, row.CreationTimestamp, uid)
				if getErr != nil {
					return getErr
				}
				if current.UID != v.UID || current.Name != v.Name {
					return fmt.Errorf("%w: product variant uid %s already has a different authoritative row", datastore.ErrAlreadyExists, v.UID)
				}
				existed = true
			}
			return nil
		},
		Compensate: func(ctx context.Context) error {
			if existed {
				return nil
			}
			return s.deleteProductVariantAuthoritative(ctx, row, row.ResourceVersion)
		},
	})
	if row.ProductRefName != "" {
		refRow := &productVariantProductRefRow{
			Namespace: row.Namespace, ProductRefName: row.ProductRefName,
			UID: uid, CreationTimestamp: row.CreationTimestamp,
		}
		actions = append(actions, mutationAction{
			Step: catalogueStep("create", "ProductVariant", v.UID, "product_variants_by_product_ref", v.Namespace+"/"+v.ProductRefName, "write-product-ref"),
			Apply: func(ctx context.Context) error {
				return s.insertProjection(ctx, s.productVariantByProductRefTable, refRow)
			},
			Compensate: func(ctx context.Context) error {
				if existed {
					return nil
				}
				return s.deleteProductRefProjection(ctx, refRow)
			},
		})
	}
	actions = append(actions, mutationAction{
		Step: catalogueStep("create", "ProductVariant", v.UID, ownerReferenceDependentsTable, v.UID, "write-owner-references"),
		Apply: func(ctx context.Context) error {
			return s.syncOwnerReferenceDependents(ctx, v.Namespace, v.RepositoryID, "ProductVariant", v.UID, v.Name, v.ResourceVersion, nil, v.OwnerReferences)
		},
		Compensate: func(ctx context.Context) error {
			return s.syncOwnerReferenceDependents(ctx, v.Namespace, v.RepositoryID, "ProductVariant", v.UID, v.Name, v.ResourceVersion, v.OwnerReferences, nil)
		},
	})
	if err := s.mutations.execute(ctx, actions...); err != nil {
		return fmt.Errorf("scylla: create product_variant: %w", err)
	}
	if existed {
		return fmt.Errorf("%w: product variant uid %s", datastore.ErrAlreadyExists, v.UID)
	}
	return nil
}

func (s *scyllaDatastore) GetProductVariant(ctx context.Context, uid string) (*datastore.ProductVariant, error) {
	parsedUID, err := gocql.ParseUUID(uid)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid product_variant uid %s", datastore.ErrNotFound, uid)
	}
	stmt, names := s.productVariantByUIDTable.Get()
	var uidRow productVariantUIDRow
	if err := s.session.Query(stmt, names).BindMap(qb.M{"uid": parsedUID}).GetRelease(&uidRow); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: product_variant uid %s", datastore.ErrNotFound, uid)
		}
		return nil, fmt.Errorf("scylla: get product_variant (uid lookup): %w", err)
	}
	variant, err := s.getProductVariantByKey(ctx, uidRow.Namespace, uidRow.CreationTimestamp, uidRow.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "ProductVariant", ResourceUID: uid, Projection: "product_variants_by_uid",
			LookupKey: uid, Operation: "get", Type: datastore.FindingDangling,
		})
	}
	return variant, err
}

func (s *scyllaDatastore) GetProductVariantByName(ctx context.Context, namespace, name string) (*datastore.ProductVariant, error) {
	stmt, names := s.productVariantByNameTable.Get()
	var nameRow productVariantNameRow
	if err := s.session.Query(stmt, names).BindMap(qb.M{"namespace": namespace, "name": name}).GetRelease(&nameRow); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: product_variant %s/%s", datastore.ErrNotFound, namespace, name)
		}
		return nil, fmt.Errorf("scylla: get product_variant by name: %w", err)
	}
	variant, err := s.getProductVariantByKey(ctx, nameRow.Namespace, nameRow.CreationTimestamp, nameRow.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "ProductVariant", ResourceUID: nameRow.UID.String(), Projection: "product_variants_by_name",
			LookupKey: namespace + "/" + name, Operation: "get_by_name", Type: datastore.FindingDangling,
		})
		return nil, err
	}
	if err == nil && (variant.Name != name || variant.Namespace != namespace) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "ProductVariant", ResourceUID: nameRow.UID.String(), Projection: "product_variants_by_name",
			LookupKey: namespace + "/" + name, Operation: "get_by_name", Type: datastore.FindingStale,
		})
		return nil, fmt.Errorf("%w: stale product variant name projection %s/%s", datastore.ErrNotFound, namespace, name)
	}
	return variant, err
}

func (s *scyllaDatastore) GetProductVariantBySKU(ctx context.Context, namespace, sku string) (*datastore.ProductVariant, error) {
	if sku == "" {
		return nil, datastore.ErrInvalidArgument
	}
	stmt, names := s.productVariantBySKUTable.Get()
	var skuRow productVariantSKURow
	if err := s.session.Query(stmt, names).WithContext(ctx).BindMap(qb.M{"namespace": namespace, "sku": sku}).GetRelease(&skuRow); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: product_variant sku %s/%s", datastore.ErrNotFound, namespace, sku)
		}
		return nil, fmt.Errorf("scylla: get product_variant by sku: %w", err)
	}
	variant, err := s.getProductVariantByKey(ctx, skuRow.Namespace, skuRow.CreationTimestamp, skuRow.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "ProductVariant", ResourceUID: skuRow.UID.String(), Projection: "product_variants_by_sku",
			LookupKey: namespace + "/" + sku, Operation: "get_by_sku", Type: datastore.FindingDangling,
		})
		return nil, err
	}
	if err == nil && (variant.SKU != sku || variant.Namespace != namespace) {
		s.reportFinding(ctx, datastore.ProjectionFinding{
			ResourceKind: "ProductVariant", ResourceUID: skuRow.UID.String(), Projection: "product_variants_by_sku",
			LookupKey: namespace + "/" + sku, Operation: "get_by_sku", Type: datastore.FindingStale,
		})
		return nil, fmt.Errorf("%w: stale product variant sku projection %s/%s", datastore.ErrNotFound, namespace, sku)
	}
	return variant, err
}

func (s *scyllaDatastore) getProductVariantByKey(ctx context.Context, namespace string, createdAt time.Time, uid gocql.UUID) (*datastore.ProductVariant, error) {
	cols := strings.Join(s.productVariantByNamespaceTable.Metadata().Columns, ", ")
	stmt := fmt.Sprintf(
		"SELECT %s FROM product_variants_by_namespace WHERE namespace = ? AND creation_timestamp = ? AND uid = ?",
		cols,
	)
	var row productVariantRow
	if err := s.session.Query(stmt, nil).WithContext(ctx).Consistency(gocql.Serial).Bind(namespace, createdAt, uid).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: product_variant namespace=%s uid=%s", datastore.ErrNotFound, namespace, uid)
		}
		return nil, fmt.Errorf("scylla: get product_variant by key: %w", err)
	}
	if err := s.checkLiveTranslationTargetUID(ctx, "ProductVariant", uid, row.TranslationRetired); err != nil {
		return nil, err
	}
	return fromProductVariantRow(&row), nil
}

func (s *scyllaDatastore) ListProductVariants(ctx context.Context, namespace string, page datastore.PageParams) (*datastore.PageResult[datastore.ProductVariant], error) {
	page, err := page.BoundedProductPage()
	if err != nil {
		return nil, err
	}
	limit := page.Limit()
	pq := buildPaginatedSelect(s.productVariantByNamespaceTable, page, "namespace", namespace, productClusterKeys, nil, nil)

	var rows []productVariantRow
	if err := s.session.Query(pq.Stmt, nil).WithContext(ctx).Bind(pq.Args...).SelectRelease(&rows); err != nil {
		return nil, fmt.Errorf("scylla: list product_variants: %w", err)
	}

	if page.Last > 0 {
		reverseRows(rows)
	}

	items := make([]*datastore.ProductVariant, len(rows))
	for i := range rows {
		if err := s.checkTranslationTargetPageUID(ctx, "ProductVariant", rows[i].UID, rows[i].TranslationRetired); err != nil {
			return nil, err
		}
		items[i] = fromProductVariantRow(&rows[i])
	}
	return buildPageResult(items, limit, page), nil
}

func (s *scyllaDatastore) ListProductVariantsByProductRef(ctx context.Context, namespace, productRefName string) ([]*datastore.ProductVariant, error) {
	cols := strings.Join(s.productVariantByProductRefTable.Metadata().Columns, ", ")
	stmt := fmt.Sprintf(
		"SELECT %s FROM product_variants_by_product_ref WHERE namespace = ? AND product_ref_name = ?",
		cols,
	)
	var refRows []productVariantProductRefRow
	if err := s.session.Query(stmt, nil).Bind(namespace, productRefName).SelectRelease(&refRows); err != nil {
		return nil, fmt.Errorf("scylla: list product_variants by product_ref: %w", err)
	}
	result := make([]*datastore.ProductVariant, 0, len(refRows))
	for _, r := range refRows {
		v, err := s.getProductVariantByKey(ctx, r.Namespace, r.CreationTimestamp, r.UID)
		if err != nil {
			if errors.Is(err, datastore.ErrNotFound) {
				s.reportFinding(ctx, datastore.ProjectionFinding{
					ResourceKind: "ProductVariant", ResourceUID: r.UID.String(), Projection: "product_variants_by_product_ref",
					LookupKey: namespace + "/" + productRefName, Operation: "list_by_product_ref", Type: datastore.FindingDangling,
				})
				continue
			}
			return nil, err
		}
		if v.ProductRefName != productRefName {
			s.reportFinding(ctx, datastore.ProjectionFinding{
				ResourceKind: "ProductVariant", ResourceUID: r.UID.String(), Projection: "product_variants_by_product_ref",
				LookupKey: namespace + "/" + productRefName, Operation: "list_by_product_ref", Type: datastore.FindingStale,
			})
			continue
		}
		result = append(result, v)
	}
	return result, nil
}

func (s *scyllaDatastore) UpdateProductVariant(ctx context.Context, v *datastore.ProductVariant, expectedResourceVersion string) error {
	if v == nil {
		return datastore.ErrInvalidArgument
	}
	return s.legacyProductVariantWrite(ctx, func(ctx context.Context) error {
		return s.catalogMutation(ctx, "ProductVariant", v.Namespace, v.RepositoryID, v.UID, false, func() error { return s.updateProductVariant(ctx, v, expectedResourceVersion) })
	})
}

func (s *scyllaDatastore) updateProductVariant(ctx context.Context, v *datastore.ProductVariant, expectedResourceVersion string) error {
	if v != nil {
		if err := s.catalogParentsActive(ctx, v.Namespace, v.RepositoryID); err != nil {
			return err
		}
	}
	if v == nil {
		return fmt.Errorf("%w: product variant is nil", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(v.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid product variant uid %s", datastore.ErrInvalidArgument, v.UID)
	}
	var existing *datastore.ProductVariant
	if v.CreationTimestamp.IsZero() {
		existing, err = s.GetProductVariant(ctx, v.UID)
	} else {
		existing, err = s.getProductVariantByKey(ctx, v.Namespace, v.CreationTimestamp, uid)
	}
	if err != nil {
		return err
	}
	if existing.DeletionTimestamp != nil {
		return datastore.ErrConflict
	}
	if existing.Namespace != v.Namespace || existing.Name != v.Name {
		return fmt.Errorf("%w: product variant identity is immutable", datastore.ErrConflict)
	}
	if err := datastore.ValidateCatalogUpdateVersion(existing.ResourceVersion, expectedResourceVersion, v.ResourceVersion); err != nil {
		return err
	}
	if existing.SKU != "" && v.SKU != existing.SKU {
		return datastore.ErrConflict
	}
	firstSKU := existing.SKU == "" && v.SKU != ""
	if firstSKU && strings.TrimSpace(v.SKU) == "" {
		return datastore.ErrInvalidArgument
	}
	row := toProductVariantRow(v)
	row.CreationTimestamp = existing.CreationTimestamp
	existingUID := mustParseUUID(existing.UID)
	if firstSKU {
		// Reserve before publishing so only one contender can reach the CAS.
		if err := s.reserveSKU(ctx, row.Namespace, row.SKU, existingUID, row.CreationTimestamp); err != nil {
			if owner, lookup := s.GetProductVariantBySKU(ctx, row.Namespace, row.SKU); lookup == nil && owner.UID != existing.UID {
				return datastore.ErrAlreadyExists
			}
			return err
		}
	}
	skuConverged := row.SKU == ""
	productRefConverged := row.ProductRefName == ""

	projections := []mutationAction{
		{
			Step: catalogueStep("update", "ProductVariant", v.UID, "product_variants_by_name", v.Namespace+"/"+v.Name, "converge-name"),
			Apply: func(ctx context.Context) error {
				return s.reserveName(ctx, "ProductVariant", "product_variants_by_name", row.Namespace, row.Name, existingUID, row.CreationTimestamp)
			},
		},
		{
			Step: catalogueStep("update", "ProductVariant", v.UID, "product_variants_by_uid", v.UID, "converge-uid"),
			Apply: func(ctx context.Context) error {
				return s.reserveUID(ctx, "ProductVariant", "product_variants_by_uid", row.Namespace, existingUID, row.CreationTimestamp)
			},
		},
	}
	if row.SKU != "" {
		projections = append(projections, mutationAction{
			Step: catalogueStep("update", "ProductVariant", v.UID, "product_variants_by_sku", v.Namespace+"/"+v.SKU, "converge-sku"),
			Apply: func(ctx context.Context) error {
				if err := s.reserveSKU(ctx, row.Namespace, row.SKU, existingUID, row.CreationTimestamp); err != nil {
					return err
				}
				skuConverged = true
				return nil
			},
		})
	}
	if existing.SKU != "" && existing.SKU != row.SKU {
		projections = append(projections, mutationAction{
			Step: catalogueStep("update", "ProductVariant", v.UID, "product_variants_by_sku", v.Namespace+"/"+existing.SKU, "delete-old-sku"),
			Apply: func(ctx context.Context) error {
				if !skuConverged {
					return errors.New("new sku reservation has not converged")
				}
				return s.releaseSKU(ctx, row.Namespace, existing.SKU, existingUID)
			},
		})
	}
	if row.ProductRefName != "" {
		refRow := &productVariantProductRefRow{
			Namespace: row.Namespace, ProductRefName: row.ProductRefName,
			UID: existingUID, CreationTimestamp: row.CreationTimestamp,
		}
		projections = append(projections, mutationAction{
			Step: catalogueStep("update", "ProductVariant", v.UID, "product_variants_by_product_ref", v.Namespace+"/"+v.ProductRefName, "converge-product-ref"),
			Apply: func(ctx context.Context) error {
				if err := s.insertProjection(ctx, s.productVariantByProductRefTable, refRow); err != nil {
					return err
				}
				productRefConverged = true
				return nil
			},
		})
	}
	if existing.ProductRefName != "" && existing.ProductRefName != row.ProductRefName {
		oldRef := &productVariantProductRefRow{
			Namespace: row.Namespace, ProductRefName: existing.ProductRefName,
			UID: existingUID, CreationTimestamp: row.CreationTimestamp,
		}
		projections = append(projections, mutationAction{
			Step: catalogueStep("update", "ProductVariant", v.UID, "product_variants_by_product_ref", v.Namespace+"/"+existing.ProductRefName, "delete-old-product-ref"),
			Apply: func(ctx context.Context) error {
				if !productRefConverged {
					return errors.New("new product reference projection has not converged")
				}
				return s.deleteProductRefProjection(ctx, oldRef)
			},
		})
	}
	projections = append(projections, mutationAction{
		Step: catalogueStep("update", "ProductVariant", v.UID, ownerReferenceDependentsTable, v.UID, "converge-owner-references"),
		Apply: func(ctx context.Context) error {
			if existing.RepositoryID != v.RepositoryID {
				if err := s.syncOwnerReferenceDependents(ctx, v.Namespace, existing.RepositoryID, "ProductVariant", v.UID, v.Name, existing.ResourceVersion, existing.OwnerReferences, nil); err != nil {
					return err
				}
				return s.syncOwnerReferenceDependents(ctx, v.Namespace, v.RepositoryID, "ProductVariant", v.UID, v.Name, v.ResourceVersion, nil, v.OwnerReferences)
			}
			return s.syncOwnerReferenceDependents(ctx, v.Namespace, v.RepositoryID, "ProductVariant", v.UID, v.Name, v.ResourceVersion, existing.OwnerReferences, v.OwnerReferences)
		},
	})
	err = s.mutations.executeUpdate(ctx, row.ResourceVersion,
		mutationAction{
			Step: catalogueStep("update", "ProductVariant", v.UID, "product_variants_by_namespace", v.UID, "update-authoritative"),
			Apply: func(ctx context.Context) error {
				return s.updateProductVariantAuthoritative(ctx, row, expectedResourceVersion)
			},
		},
		projections...,
	)
	if err != nil {
		if firstSKU && errors.Is(err, datastore.ErrConflict) {
			// Definitively unpublished: release only this variant's reservation.
			if releaseErr := s.releaseSKU(ctx, row.Namespace, row.SKU, existingUID); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}
		return fmt.Errorf("scylla: update product_variant: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) DeleteProductVariant(ctx context.Context, uid string) error {
	return s.legacyProductVariantWrite(ctx, func(ctx context.Context) error {
		v, err := s.GetProductVariant(ctx, uid)
		if err != nil {
			return err
		}
		return s.deleteProductVariantWithResourceVersion(ctx, v, v.ResourceVersion)
	})
}

func (s *scyllaDatastore) DeleteProductVariantWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error {
	return s.legacyProductVariantWrite(ctx, func(ctx context.Context) error {
		v, err := s.GetProductVariant(ctx, uid)
		if err != nil {
			return err
		}
		return s.deleteProductVariantWithResourceVersion(ctx, v, expectedResourceVersion)
	})
}

func (s *scyllaDatastore) deleteProductVariantWithResourceVersion(ctx context.Context, v *datastore.ProductVariant, expectedResourceVersion string) error {
	return s.catalogMutation(ctx, "ProductVariant", v.Namespace, v.RepositoryID, v.UID, true, func() error {
		return s.deleteProductVariantFenced(ctx, v, expectedResourceVersion)
	})
}

func (s *scyllaDatastore) deleteProductVariantFenced(ctx context.Context, v *datastore.ProductVariant, expectedResourceVersion string) error {
	uid := v.UID
	parsedUID := mustParseUUID(uid)
	projections := []mutationAction{
		{
			Step: catalogueStep("delete", "ProductVariant", uid, ownerReferenceDependentsTable, uid, "delete-owner-references"),
			Apply: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, v.Namespace, v.RepositoryID, "ProductVariant", v.UID, v.Name, v.ResourceVersion, v.OwnerReferences, nil)
			},
			Compensate: func(ctx context.Context) error {
				return s.syncOwnerReferenceDependents(ctx, v.Namespace, v.RepositoryID, "ProductVariant", v.UID, v.Name, v.ResourceVersion, nil, v.OwnerReferences)
			},
		},
		{
			Step: catalogueStep("delete", "ProductVariant", uid, "product_variants_by_name", v.Namespace+"/"+v.Name, "delete-name"),
			Apply: func(ctx context.Context) error {
				return s.releaseName(ctx, "product_variants_by_name", v.Namespace, v.Name, parsedUID)
			},
			Compensate: func(ctx context.Context) error {
				return s.reserveName(ctx, "ProductVariant", "product_variants_by_name", v.Namespace, v.Name, parsedUID, v.CreationTimestamp)
			},
		},
		{
			Step: catalogueStep("delete", "ProductVariant", uid, "product_variants_by_uid", uid, "delete-uid"),
			Apply: func(ctx context.Context) error {
				return s.releaseUID(ctx, "product_variants_by_uid", v.Namespace, parsedUID, v.CreationTimestamp)
			},
			Compensate: func(ctx context.Context) error {
				return s.reserveUID(ctx, "ProductVariant", "product_variants_by_uid", v.Namespace, parsedUID, v.CreationTimestamp)
			},
		},
	}
	if v.SKU != "" {
		projections = append(projections, mutationAction{
			Step: catalogueStep("delete", "ProductVariant", uid, "product_variants_by_sku", v.Namespace+"/"+v.SKU, "delete-sku"),
			Apply: func(ctx context.Context) error {
				return s.releaseSKU(ctx, v.Namespace, v.SKU, parsedUID)
			},
			Compensate: func(ctx context.Context) error {
				return s.reserveSKU(ctx, v.Namespace, v.SKU, parsedUID, v.CreationTimestamp)
			},
		})
	}
	if v.ProductRefName != "" {
		refRow := &productVariantProductRefRow{
			Namespace: v.Namespace, ProductRefName: v.ProductRefName,
			UID: parsedUID, CreationTimestamp: v.CreationTimestamp,
		}
		projections = append(projections, mutationAction{
			Step: catalogueStep("delete", "ProductVariant", uid, "product_variants_by_product_ref", v.Namespace+"/"+v.ProductRefName, "delete-product-ref"),
			Apply: func(ctx context.Context) error {
				return s.deleteProductRefProjection(ctx, refRow)
			},
			Compensate: func(ctx context.Context) error {
				return s.insertProjection(ctx, s.productVariantByProductRefTable, refRow)
			},
		})
	}
	authoritative := mutationAction{
		Step: catalogueStep("delete", "ProductVariant", uid, "product_variants_by_namespace", uid, "delete-authoritative"),
		Apply: func(ctx context.Context) error {
			return s.retireTranslationTargetAuthoritative(ctx, "ProductVariant", v.Namespace, v.CreationTimestamp, uid, expectedResourceVersion, nil)
		},
	}
	err := s.mutations.executeConditionalDelete(ctx, expectedResourceVersion, authoritative, projections...)
	if err != nil {
		return fmt.Errorf("scylla: delete product_variant: %w", err)
	}
	return nil
}

func catalogueStep(operation, resourceKind, uid, projection, lookupKey, action string) datastore.MutationStep {
	return datastore.MutationStep{
		Operation:    operation,
		ResourceKind: resourceKind,
		ResourceUID:  uid,
		Projection:   projection,
		LookupKey:    lookupKey,
		Action:       action,
	}
}

// File updates already carry a separate expected-version precondition. Keep
// their existing transition semantics separate from strict catalog replacement.
func validateResourceVersionTransition(current, desired string) error {
	if current == "" || desired == "" || current == desired {
		return nil
	}
	currentVersion, currentOK := new(big.Int).SetString(current, 10)
	desiredVersion, desiredOK := new(big.Int).SetString(desired, 10)
	if !currentOK || !desiredOK || currentVersion.Sign() < 0 || desiredVersion.Sign() < 1 {
		return fmt.Errorf("%w: invalid resource version transition %q -> %q", datastore.ErrConflict, current, desired)
	}
	if desiredVersion.Cmp(new(big.Int).Add(currentVersion, big.NewInt(1))) != 0 {
		return fmt.Errorf("%w: stale resource version transition %q -> %q", datastore.ErrConflict, current, desired)
	}
	return nil
}

func (s *scyllaDatastore) insertAuthoritative(ctx context.Context, target *table.Table, row any) (bool, error) {
	if err := s.checkTranslationTargetInsert(ctx, row); err != nil {
		return false, err
	}
	if _, resource, _ := translationTargetSourceRow(row); resource != nil {
		if err := s.mutations.injector.Inject("prepare-target-source", failureBefore); err != nil {
			return false, err
		}
	}
	if _, err := s.prepareTranslationTargetSourceIdentity(ctx, row, true); err != nil {
		return false, err
	}
	pending, err := s.beginTranslationTargetCreation(ctx, row)
	if err != nil {
		return false, err
	}
	if pending != nil {
		if err := s.checkTranslationTargetInsert(ctx, row); err != nil {
			return false, err
		}
	}
	if _, resource, _ := translationTargetSourceRow(row); resource != nil {
		if err := s.mutations.injector.Inject("publish-target-source", failureBefore); err != nil {
			return false, err
		}
	}
	statement, names := target.Insert()
	applied, err := s.executeTranslationTargetCAS(ctx, translationTargetRowMutation(row, nil, true, pending), func() (bool, error) {
		return s.session.Query(statement+" IF NOT EXISTS", names).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			BindStruct(row).ExecCASRelease()
	})
	if err != nil {
		return false, err
	}
	if !applied && pending == nil {
		return false, nil
	}
	return applied, s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, nil)
}

func (s *scyllaDatastore) insertProjection(ctx context.Context, target *table.Table, row any) error {
	statement, names := target.Insert()
	return s.session.Query(statement, names).WithContext(ctx).BindStruct(row).ExecRelease()
}

func (s *scyllaDatastore) updateProductAuthoritative(ctx context.Context, row *productRow, expectedResourceVersion string, previousIdentity *string) error {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok {
		return datastore.ErrProjectionNotReady
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return err
	}
	if payload.Previous == nil {
		return datastore.ErrRepairRequired
	}
	if previousIdentity == nil || *previousIdentity != payload.Previous.TranslationSourceIdentity {
		return datastore.ErrConflict
	}
	var pending *datastore.TranslationTargetFence
	if payload.TargetGrant != nil {
		pending, err = s.beginFrozenProductTranslationTarget(ctx, payload.TargetGrant, *previousIdentity, row)
	} else {
		pending, err = s.beginProvenTranslationTargetUpdate(ctx, row, previousIdentity, expectedResourceVersion)
	}
	if err != nil {
		return err
	}
	if err := bindProductTranslationMutation(row); err != nil {
		return err
	}
	applied, err := s.executeTranslationTargetCAS(ctx, translationTargetRowMutation(row, previousIdentity, false, pending), func() (bool, error) {
		if err := s.mutations.injector.Inject("update-product-namespace-authority", failureBefore); err != nil {
			return false, err
		}
		if err := commitProductRegistryMutation(ctx, scyllaProductRegistryAuthorityStore{store: s}, intent, row); err != nil {
			return false, err
		}
		if err := s.updateProductNamespaceUIDAuthority(ctx, row, row.NamespaceUID, expectedResourceVersion, previousIdentity); err != nil {
			return true, err
		}
		if err := s.mutations.injector.Inject("project-product-legacy", failureBefore); err != nil {
			return true, err
		}
		return true, s.convergeProductLegacyProjection(ctx, &productRow{ResourceVersion: expectedResourceVersion}, row)
	})
	if err := s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, err); err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) updateCategoryTaxonomyAuthoritative(ctx context.Context, row *categoryTaxonomyRow, expectedResourceVersion string) error {
	previousIdentity, err := s.prepareTranslationTargetSourceIdentity(ctx, row, false)
	if err != nil {
		return err
	}
	pending, err := s.beginProvenTranslationTargetUpdate(ctx, row, previousIdentity, expectedResourceVersion)
	if err != nil {
		return err
	}
	const statement = "UPDATE category_taxonomies_by_namespace SET name=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?," +
		"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?," +
		"repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,parent_name=?,ancestor_path=?,translation_source_identity=? " +
		"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null AND translation_source_identity=?"
	applied, err := s.executeTranslationTargetCAS(ctx, translationTargetRowMutation(row, previousIdentity, false, pending), func() (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(
			row.Name, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
			row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations,
			row.OwnerReferences, row.Finalizers, row.DeletionTimestamp, row.RepositoryID,
			row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status,
			row.ParentName, row.AncestorPath, row.TranslationSourceIdentity, row.Namespace, row.CreationTimestamp, row.UID, expectedResourceVersion, previousIdentity,
		).ExecCASRelease()
	})
	return s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, err)
}

func (s *scyllaDatastore) updateCollectionAuthoritative(ctx context.Context, row *collectionRow, expectedResourceVersion string) error {
	previousIdentity, err := s.prepareTranslationTargetSourceIdentity(ctx, row, false)
	if err != nil {
		return err
	}
	pending, err := s.beginProvenTranslationTargetUpdate(ctx, row, previousIdentity, expectedResourceVersion)
	if err != nil {
		return err
	}
	const statement = "UPDATE collections_by_namespace SET name=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?," +
		"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?," +
		"repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,translation_source_identity=? " +
		"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null AND translation_source_identity=?"
	applied, err := s.executeTranslationTargetCAS(ctx, translationTargetRowMutation(row, previousIdentity, false, pending), func() (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(
			row.Name, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
			row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations,
			row.OwnerReferences, row.Finalizers, row.DeletionTimestamp, row.RepositoryID,
			row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status, row.TranslationSourceIdentity,
			row.Namespace, row.CreationTimestamp, row.UID, expectedResourceVersion, previousIdentity,
		).ExecCASRelease()
	})
	return s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, err)
}

func (s *scyllaDatastore) updateProductVariantAuthoritative(ctx context.Context, row *productVariantRow, expectedResourceVersion string) error {
	return s.updateProductVariantAuthoritativeFenced(ctx, row, expectedResourceVersion, nil, "", "")
}

// updateProductVariantAuthoritativeFenced replaces the authoritative row. With
// no saved fence it requires the row to carry no pending intent. With a saved
// fence it additionally requires that exact fence and intent, then installs
// nextFence and clears the intent in the same conditional write.
func (s *scyllaDatastore) updateProductVariantAuthoritativeFenced(ctx context.Context, row *productVariantRow, expectedResourceVersion string, nextFence *string, savedFence, savedIntent string) error {
	previousIdentity, err := s.prepareTranslationTargetSourceIdentity(ctx, row, false)
	if err != nil {
		return err
	}
	pending, err := s.beginProvenTranslationTargetUpdate(ctx, row, previousIdentity, expectedResourceVersion)
	if err != nil {
		return err
	}
	set := "UPDATE product_variants_by_namespace SET name=?,api_version=?,kind=?,generation=?,resource_version=?,revision=?," +
		"creation_actor=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?," +
		"repository_id=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,sku=?,product_ref_name=?,translation_source_identity=?"
	condition := " WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null AND "
	fenced := savedFence != ""
	if fenced {
		set += ",write_fence=?,mutation_intent=null"
		condition += "write_fence=? AND mutation_intent=? AND "
	} else {
		condition += "mutation_intent=null AND "
	}
	statement := set + condition + "translation_source_identity=?"
	applied, err := s.executeTranslationTargetCAS(ctx, translationTargetRowMutation(row, previousIdentity, false, pending), func() (bool, error) {
		args := []any{
			row.Name, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
			row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations,
			row.OwnerReferences, row.Finalizers, row.DeletionTimestamp, row.RepositoryID,
			row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status,
			row.SKU, row.ProductRefName, row.TranslationSourceIdentity,
		}
		if fenced {
			args = append(args, nextFence)
		}
		args = append(args, row.Namespace, row.CreationTimestamp, row.UID, expectedResourceVersion)
		if fenced {
			args = append(args, savedFence, savedIntent)
		}
		args = append(args, previousIdentity)
		return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	})
	return s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, err)
}

func (s *scyllaDatastore) deleteCollectionAuthoritative(ctx context.Context, row *collectionRow, expectedResourceVersion string) error {
	return s.rollbackTranslationTargetCreation(ctx, row, expectedResourceVersion)
}

func (s *scyllaDatastore) deleteProductVariantAuthoritative(ctx context.Context, row *productVariantRow, expectedResourceVersion string) error {
	return s.rollbackTranslationTargetCreation(ctx, row, expectedResourceVersion)
}

func (s *scyllaDatastore) deleteAuthoritative(ctx context.Context, statement string, args ...any) error {
	applied, err := s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) deleteProductRefProjection(ctx context.Context, row *productVariantProductRefRow) error {
	return s.session.Query(
		"DELETE FROM product_variants_by_product_ref WHERE namespace=? AND product_ref_name=? AND creation_timestamp=? AND uid=?",
		nil,
	).WithContext(ctx).Bind(row.Namespace, row.ProductRefName, row.CreationTimestamp, row.UID).ExecRelease()
}

// ── Namespace ─────────────────────────────────────────────────────────────────

const namespaceProjectionCleanupTimeout = 5 * time.Second

func (s *scyllaDatastore) CreateNamespace(ctx context.Context, ns *datastore.Namespace) error {
	if ns == nil {
		return fmt.Errorf("%w: namespace is nil", datastore.ErrInvalidArgument)
	}
	if ns.UID == "" {
		return fmt.Errorf("%w: namespace uid is empty", datastore.ErrInvalidArgument)
	}
	if _, err := gocql.ParseUUID(ns.UID); err != nil {
		return fmt.Errorf("%w: invalid namespace uid %s", datastore.ErrInvalidArgument, ns.UID)
	}
	datastore.NormalizeNamespaceCreateContract(ns, time.Now())
	row := toNamespaceRow(ns)

	const reserveName = "INSERT INTO namespaces_by_name (name, uid) VALUES (?, ?) IF NOT EXISTS"
	applied, err := s.session.Query(reserveName, nil).WithContext(ctx).
		Bind(row.Name, row.UID).ExecCASRelease()
	if err != nil {
		primary := fmt.Errorf("scylla: reserve namespace name: %w", err)
		reserved, resolveErr := s.resolveNamespaceNameReservation(ctx, row, primary)
		if resolveErr != nil {
			return resolveErr
		}
		if !reserved {
			return primary
		}
		applied = true
	}
	if !applied {
		return fmt.Errorf("%w: namespace name %s", datastore.ErrAlreadyExists, ns.Name)
	}

	insertByUID, names := s.namespaceByUIDTable.Insert()
	applied, err = s.session.Query(insertByUID+" IF NOT EXISTS", names).WithContext(ctx).
		BindStruct(row).ExecCASRelease()
	if err != nil {
		primary := fmt.Errorf("scylla: create namespace by uid: %w", err)
		authoritative, resolveErr := s.resolveNamespaceCreateInsert(ctx, row, primary)
		if resolveErr != nil {
			return resolveErr
		}
		return s.rollbackNamespaceCreate(ctx, row, primary, authoritative, false)
	}
	if !applied {
		primary := fmt.Errorf("%w: namespace uid %s", datastore.ErrAlreadyExists, ns.UID)
		return s.rollbackNamespaceCreate(ctx, row, primary, false, false)
	}

	if _, err := s.loadNamespaceCatalogFence(ctx, row.UID); err != nil {
		return s.rollbackNamespaceCreate(ctx, row, fmt.Errorf("scylla: initialize namespace catalog fence: %w", err), true, false)
	}
	if err := s.initializeProductNamespaceFences(ctx, row.UID); err != nil {
		return s.rollbackNamespaceCreate(ctx, row, fmt.Errorf("scylla: initialize Product Namespace fences: %w", err), true, false)
	}

	const insertIndex = "INSERT INTO namespaces_by_bucket (bucket, creation_timestamp, uid) VALUES (?, ?, ?)"
	if err := s.session.Query(insertIndex, nil).WithContext(ctx).
		Bind(namespaceBucket(row.CreationTimestamp), row.CreationTimestamp, row.UID).ExecRelease(); err != nil {
		return s.rollbackNamespaceCreate(ctx, row, fmt.Errorf("scylla: create namespace listing index: %w", err), true, true)
	}
	applied, err = s.session.Query("UPDATE namespaces_by_uid SET watch_committed=? WHERE uid=? IF EXISTS", nil).
		WithContext(ctx).Bind(true, row.UID).ExecCASRelease()
	if err != nil {
		primary := fmt.Errorf("scylla: commit namespace watch visibility: %w", err)
		committed, resolveErr := s.resolveNamespaceCreateCommit(ctx, row, primary)
		if resolveErr != nil {
			return resolveErr
		}
		if committed {
			return nil
		}
		return s.rollbackNamespaceCreate(ctx, row, primary, true, true)
	}
	if !applied {
		return s.rollbackNamespaceCreate(ctx, row,
			errors.New("scylla: commit namespace watch visibility: authoritative row disappeared"), true, true)
	}
	return nil
}

func (s *scyllaDatastore) resolveNamespaceNameReservation(
	ctx context.Context,
	row *namespaceRow,
	primary error,
) (bool, error) {
	return runNamespaceNameReservationResolution(ctx, row.Name, row.UID, primary, func(resolveCtx context.Context) (*gocql.UUID, error) {
		var state struct {
			UID gocql.UUID `db:"uid"`
		}
		err := s.session.Query("SELECT uid FROM namespaces_by_name WHERE name=?", nil).
			Consistency(gocql.LocalSerial).WithContext(resolveCtx).Bind(row.Name).GetRelease(&state)
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, nil
		}
		return &state.UID, err
	})
}

func runNamespaceNameReservationResolution(
	ctx context.Context,
	name string,
	expectedUID gocql.UUID,
	primary error,
	readUID func(context.Context) (*gocql.UUID, error),
) (bool, error) {
	resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
	defer cancel()
	uid, err := readUID(resolveCtx)
	if err != nil {
		return false, datastore.NewRepairRequiredError(datastore.MutationStep{
			Operation:    "create_namespace",
			ResourceKind: "Namespace",
			Projection:   "namespaces_by_name",
			Action:       "confirm_name_reservation",
		}, primary, fmt.Errorf("confirm Namespace name reservation: %w", err))
	}
	if uid == nil {
		return false, nil
	}
	if *uid != expectedUID {
		return false, fmt.Errorf("%w: namespace name %s", datastore.ErrAlreadyExists, name)
	}
	return true, nil
}

type namespaceCreateInsertState struct {
	Name           string `db:"name"`
	WatchCommitted *bool  `db:"watch_committed"`
}

func (s *scyllaDatastore) resolveNamespaceCreateInsert(
	ctx context.Context,
	row *namespaceRow,
	primary error,
) (bool, error) {
	return runNamespaceCreateInsertResolution(ctx, row.Name, primary, func(resolveCtx context.Context) (*namespaceCreateInsertState, error) {
		var state namespaceCreateInsertState
		err := s.session.Query("SELECT name,watch_committed FROM namespaces_by_uid WHERE uid=?", nil).
			Consistency(gocql.LocalSerial).WithContext(resolveCtx).Bind(row.UID).GetRelease(&state)
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, nil
		}
		return &state, err
	})
}

func runNamespaceCreateInsertResolution(
	ctx context.Context,
	expectedName string,
	primary error,
	readState func(context.Context) (*namespaceCreateInsertState, error),
) (bool, error) {
	resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
	defer cancel()
	state, err := readState(resolveCtx)
	if err != nil {
		return false, datastore.NewRepairRequiredError(datastore.MutationStep{
			Operation:    "create_namespace",
			ResourceKind: "Namespace",
			Projection:   "namespaces_by_uid",
			Action:       "confirm_authoritative_insert",
		}, primary, fmt.Errorf("confirm Namespace authoritative insert: %w", err))
	}
	return state != nil && state.Name == expectedName && state.WatchCommitted != nil && !*state.WatchCommitted, nil
}

func (s *scyllaDatastore) resolveNamespaceCreateCommit(
	ctx context.Context,
	row *namespaceRow,
	primary error,
) (bool, error) {
	return runNamespaceCreateCommitResolution(ctx, primary, func(resolveCtx context.Context) (*bool, error) {
		var state struct {
			WatchCommitted *bool `db:"watch_committed"`
		}
		err := s.session.Query("SELECT watch_committed FROM namespaces_by_uid WHERE uid=?", nil).
			Consistency(gocql.LocalSerial).WithContext(resolveCtx).Bind(row.UID).GetRelease(&state)
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, nil
		}
		return state.WatchCommitted, err
	})
}

func runNamespaceCreateCommitResolution(
	ctx context.Context,
	primary error,
	readMarker func(context.Context) (*bool, error),
) (bool, error) {
	resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
	defer cancel()
	committed, err := readMarker(resolveCtx)
	if err != nil {
		return false, datastore.NewRepairRequiredError(datastore.MutationStep{
			Operation:    "create_namespace",
			ResourceKind: "Namespace",
			Projection:   "namespaces_by_uid.watch_committed",
			Action:       "confirm_watch_commit",
		}, primary, fmt.Errorf("confirm namespace watch visibility: %w", err))
	}
	return committed != nil && *committed, nil
}

func (s *scyllaDatastore) rollbackNamespaceCreate(
	ctx context.Context,
	row *namespaceRow,
	primary error,
	authoritative, listing bool,
) error {
	return runNamespaceCreateRollback(ctx, primary, func(rollbackCtx context.Context) error {
		return s.cleanupNamespaceCreate(rollbackCtx, row, authoritative, listing)
	})
}

func runNamespaceCreateRollback(ctx context.Context, primary error, cleanup func(context.Context) error) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
	defer cancel()
	if err := cleanup(rollbackCtx); err != nil {
		return datastore.NewRepairRequiredError(datastore.MutationStep{
			Operation:    "create_namespace",
			ResourceKind: "Namespace",
			Projection:   "namespaces_by_uid,namespaces_by_bucket,namespaces_by_name",
			Action:       "rollback_create",
		}, primary, err)
	}
	return primary
}

func (s *scyllaDatastore) cleanupNamespaceCreate(ctx context.Context, row *namespaceRow, authoritative, listing bool) error {
	var cleanupErrors []error
	if authoritative {
		if err := s.session.Query("DELETE FROM namespaces_by_uid WHERE uid=?", nil).
			WithContext(ctx).Bind(row.UID).ExecRelease(); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("delete authoritative Namespace: %w", err))
		}
	}
	if listing {
		if err := s.session.Query("DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?", nil).
			WithContext(ctx).Bind(namespaceBucket(row.CreationTimestamp), row.CreationTimestamp, row.UID).ExecRelease(); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("delete Namespace listing projection: %w", err))
		}
	}
	const releaseName = "DELETE FROM namespaces_by_name WHERE name=? IF uid=?"
	if _, err := s.session.Query(releaseName, nil).WithContext(ctx).Bind(row.Name, row.UID).ExecCASRelease(); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("delete Namespace name projection: %w", err))
	}

	var confirmationErrors []error
	if authoritative {
		var found struct {
			UID gocql.UUID `db:"uid"`
		}
		err := s.session.Query("SELECT uid FROM namespaces_by_uid WHERE uid=?", nil).
			WithContext(ctx).Bind(row.UID).GetRelease(&found)
		if err == nil {
			confirmationErrors = append(confirmationErrors, errors.New("authoritative Namespace remains after rollback"))
		} else if !errors.Is(err, gocql.ErrNotFound) {
			confirmationErrors = append(confirmationErrors, fmt.Errorf("confirm authoritative Namespace rollback: %w", err))
		}
	}
	if listing {
		var found struct {
			UID gocql.UUID `db:"uid"`
		}
		err := s.session.Query("SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?", nil).
			WithContext(ctx).Bind(namespaceBucket(row.CreationTimestamp), row.CreationTimestamp, row.UID).GetRelease(&found)
		if err == nil {
			confirmationErrors = append(confirmationErrors, errors.New("namespace listing projection remains after rollback"))
		} else if !errors.Is(err, gocql.ErrNotFound) {
			confirmationErrors = append(confirmationErrors, fmt.Errorf("confirm Namespace listing rollback: %w", err))
		}
	}
	var foundName namespaceNameRow
	err := s.session.Query("SELECT name,uid FROM namespaces_by_name WHERE name=?", nil).
		WithContext(ctx).Bind(row.Name).GetRelease(&foundName)
	if err == nil && foundName.UID == row.UID {
		confirmationErrors = append(confirmationErrors, errors.New("namespace name projection remains after rollback"))
	} else if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		confirmationErrors = append(confirmationErrors, fmt.Errorf("confirm Namespace name rollback: %w", err))
	}
	if len(confirmationErrors) == 0 {
		return nil
	}
	return errors.Join(append(cleanupErrors, confirmationErrors...)...)
}

func (s *scyllaDatastore) GetNamespace(ctx context.Context, uidString string) (*datastore.Namespace, error) {
	uid, err := gocql.ParseUUID(uidString)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid namespace uid %s", datastore.ErrNotFound, uidString)
	}
	stmt, names := s.namespaceByUIDTable.Get()
	var row namespaceRow
	if err := s.session.Query(stmt, names).WithContext(ctx).BindMap(qb.M{"uid": uid}).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, fmt.Errorf("%w: namespace uid %s", datastore.ErrNotFound, uidString)
		}
		return nil, fmt.Errorf("scylla: get namespace: %w", err)
	}
	// A false marker is an internal create-saga row, not a committed API
	// resource. Legacy rows have a null marker and remain visible.
	if row.WatchCommitted != nil && !*row.WatchCommitted {
		return nil, fmt.Errorf("%w: namespace uid %s", datastore.ErrNotFound, uidString)
	}
	return fromNamespaceRow(&row), nil
}

func (s *scyllaDatastore) getNamespaceUIDByName(ctx context.Context, name string) (gocql.UUID, error) {
	stmt, names := s.namespaceByNameTable.Get()
	var row namespaceNameRow
	if err := s.session.Query(stmt, names).WithContext(ctx).
		BindMap(qb.M{"name": name}).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return gocql.UUID{}, fmt.Errorf("%w: namespace name %s", datastore.ErrNotFound, name)
		}
		return gocql.UUID{}, fmt.Errorf("scylla: get namespace by name: %w", err)
	}
	return row.UID, nil
}

func (s *scyllaDatastore) GetNamespaceByName(ctx context.Context, name string) (*datastore.Namespace, error) {
	uid, err := s.getNamespaceUIDByName(ctx, name)
	if err != nil {
		return nil, err
	}
	namespace, err := s.GetNamespace(ctx, uid.String())
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, fmt.Errorf("%w: namespace name %s", datastore.ErrNotFound, name)
	}
	return namespace, err
}

func (s *scyllaDatastore) ListNamespaces(ctx context.Context, page datastore.PageParams) (*datastore.PageResult[datastore.Namespace], error) {
	limit := page.Limit()
	backward := page.Last > 0
	// Fetch beyond N+1 so transient or stale projection rows cannot consume
	// the page lookahead. Fail closed if the bounded allowance is exhausted.
	const stagedScanAllowance = 1024
	rawFetchLimit := limit + 1 + stagedScanAllowance + 1
	rows := make([]namespaceIndexRow, 0, rawFetchLimit)
	for _, bucket := range namespaceBucketsForPage(page, time.Now().UTC()) {
		remaining := rawFetchLimit - len(rows)
		if remaining <= 0 {
			break
		}
		bucketPage := page
		if backward {
			bucketPage.First = 0
			bucketPage.Last = max(1, remaining-1)
		} else {
			bucketPage.First = max(1, remaining-1)
			bucketPage.Last = 0
		}
		if page.After != "" && !cursorInNamespaceBucket(page.After, bucket) {
			bucketPage.After = ""
		}
		if page.Before != "" && !cursorInNamespaceBucket(page.Before, bucket) {
			bucketPage.Before = ""
		}
		pq := buildPaginatedSelect(s.namespaceByBucketTable, bucketPage, "bucket", bucket, namespaceClusterKeys, nil, nil)
		var bucketRows []namespaceIndexRow
		if err := s.session.Query(pq.Stmt, nil).WithContext(ctx).Bind(pq.Args...).SelectRelease(&bucketRows); err != nil {
			return nil, fmt.Errorf("scylla: list namespaces bucket %s: %w", bucket, err)
		}
		rows = append(rows, bucketRows...)
		if len(rows) >= rawFetchLimit {
			rows = rows[:rawFetchLimit]
			break
		}
	}
	namespaces := make([]*datastore.Namespace, 0, len(rows))
	for _, row := range rows {
		if row.Bucket != namespaceBucket(row.CreationTimestamp) {
			continue
		}
		namespace, err := s.GetNamespace(ctx, row.UID.String())
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("scylla: hydrate listed namespace: %w", err)
		}
		if !namespace.CreationTimestamp.Equal(row.CreationTimestamp) {
			continue
		}
		namespaces = append(namespaces, namespace)
		if len(namespaces) >= limit+1 {
			break
		}
	}
	if len(namespaces) < limit+1 && len(rows) >= rawFetchLimit {
		return nil, fmt.Errorf("scylla: list namespaces exceeded invalid-row scan allowance %d", stagedScanAllowance)
	}
	if backward {
		reverseRows(namespaces)
	}

	return buildPageResult(namespaces, limit, page), nil
}

func (s *scyllaDatastore) UpdateNamespace(ctx context.Context, ns *datastore.Namespace, expectedResourceVersion string) error {
	if ns == nil {
		return datastore.ErrInvalidArgument
	}
	current, err := s.GetNamespace(ctx, ns.UID)
	if err != nil {
		return err
	}
	if current.ResourceVersion != expectedResourceVersion || current.Name != ns.Name ||
		(current.DeletionTimestamp != nil && ns.DeletionTimestamp == nil) {
		return datastore.ErrConflict
	}
	ns.Status, err = datastore.MergeNamespaceInfrastructureStatus(current, ns)
	if err != nil {
		return err
	}
	if (ns.DeletionTimestamp != nil || datastore.HasDeletionIntent(ns.Status)) &&
		current.DeletionTimestamp == nil && !datastore.HasDeletionIntent(current.Status) {
		return s.markNamespaceLifecycle(ctx, ns, expectedResourceVersion)
	}
	row := toNamespaceRow(ns)
	const statement = "UPDATE namespaces_by_uid SET api_version=?, kind=?, name=?, title=?, tier=?, generation=?, resource_version=?, revision=?, " +
		"creation_timestamp=?, creation_actor=?, update_timestamp=?, update_actor=?, labels=?, annotations=?, owner_references=?, " +
		"finalizers=?, deletion_timestamp=?, source_path=?, git_commit_sha=?, git_ref=?, spec=?, body=?, status=? " +
		"WHERE uid=? IF resource_version=?"
	applied, err := s.session.Query(statement, nil).WithContext(ctx).Bind(
		row.APIVersion, row.Kind, row.Name, row.Title, row.Tier, row.Generation, row.ResourceVersion, row.Revision,
		row.CreationTimestamp, row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations, row.OwnerReferences,
		row.Finalizers, row.DeletionTimestamp, row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status,
		row.UID, expectedResourceVersion,
	).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: update namespace: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) MarkNamespaceDeletion(ctx context.Context, ns *datastore.Namespace, expectedResourceVersion string) error {
	if ns == nil || ns.DeletionTimestamp == nil {
		return datastore.ErrInvalidArgument
	}
	return s.markNamespaceLifecycle(ctx, ns, expectedResourceVersion)
}

func (s *scyllaDatastore) markNamespaceLifecycle(ctx context.Context, ns *datastore.Namespace, expectedResourceVersion string) error {
	if ns == nil {
		return fmt.Errorf("%w: namespace is nil", datastore.ErrInvalidArgument)
	}
	fence, err := s.loadNamespaceRepositoryFence(ctx, ns.UID)
	if err != nil {
		return err
	}
	if fence.pending() > 0 {
		return datastore.ErrNamespaceNotEmpty
	}
	catalogFence, err := s.loadNamespaceCatalogFence(ctx, mustParseUUID(ns.UID))
	if err != nil {
		return err
	}
	if catalogFence.Pending != 0 {
		return datastore.ErrNamespaceNotEmpty
	}
	return s.withNamespaceCatalogFence(ctx, ns.Name, true, func() error {
		return s.markNamespaceLifecycleFenced(ctx, ns, expectedResourceVersion)
	})
}

func (s *scyllaDatastore) markNamespaceLifecycleFenced(ctx context.Context, ns *datastore.Namespace, expectedResourceVersion string) error {
	if ns == nil {
		return fmt.Errorf("%w: namespace is nil", datastore.ErrInvalidArgument)
	}
	datastore.NormalizeNamespaceContract(ns)
	if ns.UID == "" {
		return fmt.Errorf("%w: namespace uid is required", datastore.ErrInvalidArgument)
	}
	current, err := s.GetNamespace(ctx, ns.UID)
	if err != nil {
		return err
	}
	if current.ResourceVersion != expectedResourceVersion || current.Name != ns.Name {
		return datastore.ErrConflict
	}
	ns.Status, err = datastore.PreserveDeletionStatus(current.Status, ns.Status)
	if err != nil {
		return err
	}
	fence, err := s.loadNamespaceRepositoryFence(ctx, ns.UID)
	if err != nil {
		return err
	}
	if fence.DeletionTimestamp != nil {
		return datastore.ErrNamespaceNotActive
	}
	if fence.pending() > 0 {
		return datastore.ErrNamespaceNotEmpty
	}
	hasRepositories, err := datastore.NamespaceDeletionBlocked(ctx, s, ns)
	if err != nil {
		return err
	}
	if hasRepositories {
		return datastore.ErrNamespaceNotEmpty
	}

	row := toNamespaceRow(ns)
	const statement = "UPDATE namespaces_by_uid SET api_version=?, kind=?, name=?, title=?, tier=?, generation=?, resource_version=?, revision=?, " +
		"creation_timestamp=?, creation_actor=?, update_timestamp=?, update_actor=?, labels=?, annotations=?, owner_references=?, " +
		"finalizers=?, deletion_timestamp=?, source_path=?, git_commit_sha=?, git_ref=?, spec=?, body=?, status=? " +
		"WHERE uid=? IF resource_version=? AND repository_creation_epoch=? AND pending_repository_creations=? AND deletion_timestamp=?"
	applied, err := s.session.Query(statement, nil).WithContext(ctx).Bind(
		row.APIVersion, row.Kind, row.Name, row.Title, row.Tier, row.Generation, row.ResourceVersion, row.Revision,
		row.CreationTimestamp, row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations, row.OwnerReferences,
		row.Finalizers, row.DeletionTimestamp, row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status,
		row.UID, expectedResourceVersion, fence.epoch(), fence.pending(), nil,
	).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: mark namespace deletion: %w", err)
	}
	if applied {
		return nil
	}
	latestFence, fenceErr := s.loadNamespaceRepositoryFence(ctx, ns.UID)
	if fenceErr == nil {
		if latestFence.DeletionTimestamp != nil {
			return datastore.ErrNamespaceNotActive
		}
		if latestFence.pending() > 0 {
			return datastore.ErrNamespaceNotEmpty
		}
	}
	if hasRepositories, hasErr := datastore.NamespaceDeletionBlocked(ctx, s, ns); hasErr == nil && hasRepositories {
		return datastore.ErrNamespaceNotEmpty
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) DeleteNamespace(ctx context.Context, uidString string) error {
	ns, err := s.GetNamespace(ctx, uidString)
	if err != nil {
		return err
	}
	return s.deleteNamespace(ctx, ns)
}

func (s *scyllaDatastore) deleteNamespace(ctx context.Context, ns *datastore.Namespace) error {
	return s.beginNamespaceRetirement(ctx, ns, false)
}

func (s *scyllaDatastore) checkNamespaceNativeVariantChildren(ctx context.Context, ns *datastore.Namespace) error {
	// Positive native discovery blocks removal; empty discovery is not coverage.
	variants, err := s.readProductVariantMetadataPage(ctx, datastore.ProductVariantCursorScope{
		Namespace: ns.Name, NamespaceUID: ns.UID, Kind: "metadata",
	}, datastore.PageParams{First: 1})
	if errors.Is(err, datastore.ErrRepairRequired) {
		// This read-only refusal must not retain an unfinished-mutation reservation.
		return fmt.Errorf("%w: native Variant child discovery: %v", datastore.ErrProjectionNotReady, err)
	}
	if err != nil {
		return err
	}
	if len(variants.Items) > 0 {
		return datastore.ErrNamespaceNotEmpty
	}
	return nil
}

func (s *scyllaDatastore) DeleteNamespaceWithResourceVersion(ctx context.Context, uidString, expectedResourceVersion string) error {
	ns, err := s.GetNamespace(ctx, uidString)
	if err != nil {
		return err
	}
	if ns.ResourceVersion != expectedResourceVersion {
		return datastore.ErrConflict
	}
	return s.deleteNamespaceWithResourceVersion(ctx, uidString, expectedResourceVersion)
}

func (s *scyllaDatastore) deleteNamespaceWithResourceVersion(ctx context.Context, uidString, expectedResourceVersion string) error {
	ns, err := s.GetNamespace(ctx, uidString)
	if err != nil {
		return err
	}
	if ns.ResourceVersion != expectedResourceVersion || ns.DeletionTimestamp == nil ||
		!datastore.DeletionFinalizersClear(ns.Finalizers, datastore.NamespaceForegroundDeletionFinalizer) {
		return datastore.ErrConflict
	}
	return s.beginNamespaceRetirement(ctx, ns, true)
}

func (s *scyllaDatastore) resolveNamespaceDeleteCommit(
	ctx context.Context,
	uid gocql.UUID,
	primary error,
) (bool, error) {
	return runNamespaceDeleteCommitResolution(ctx, primary, func(resolveCtx context.Context) (bool, error) {
		var found struct {
			UID gocql.UUID `db:"uid"`
		}
		err := s.session.Query("SELECT uid FROM namespaces_by_uid WHERE uid=?", nil).
			Consistency(gocql.LocalSerial).WithContext(resolveCtx).Bind(uid).GetRelease(&found)
		if errors.Is(err, gocql.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	})
}

func runNamespaceDeleteCommitResolution(
	ctx context.Context,
	primary error,
	readAuthoritative func(context.Context) (bool, error),
) (bool, error) {
	resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
	defer cancel()
	exists, err := readAuthoritative(resolveCtx)
	if err != nil {
		return false, datastore.NewRepairRequiredError(datastore.MutationStep{
			Operation:    "delete_namespace",
			ResourceKind: "Namespace",
			Projection:   "namespaces_by_uid",
			Action:       "confirm_authoritative_delete",
		}, primary, fmt.Errorf("confirm authoritative namespace delete: %w", err))
	}
	return !exists, nil
}

func (s *scyllaDatastore) completeNamespaceDeleteCleanup(ctx context.Context, ns *datastore.Namespace) error {
	if err := s.deleteNamespaceIndexes(ctx, ns); err != nil {
		return datastore.NewRepairRequiredError(
			datastore.MutationStep{
				Operation:    "delete_namespace",
				ResourceKind: "Namespace",
				ResourceUID:  ns.UID,
				Projection:   "namespace_indexes",
				Action:       "delete_after_authoritative_commit",
			},
			errors.New("scylla: authoritative namespace delete committed"),
			err,
		)
	}
	return nil
}

func (s *scyllaDatastore) deleteNamespaceIndexes(ctx context.Context, ns *datastore.Namespace) error {
	return runNamespaceDeleteCleanup(ctx, func(cleanupCtx context.Context) error {
		return s.deleteNamespaceIndexesAndConfirm(cleanupCtx, ns)
	})
}

func runNamespaceDeleteCleanup(ctx context.Context, cleanup func(context.Context) error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceProjectionCleanupTimeout)
	defer cancel()
	return cleanup(cleanupCtx)
}

func (s *scyllaDatastore) deleteNamespaceIndexesAndConfirm(ctx context.Context, ns *datastore.Namespace) error {
	uid := mustParseUUID(ns.UID)
	var cleanupErrors []error
	if err := s.session.Query(
		"DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		nil,
	).WithContext(ctx).Bind(namespaceBucket(ns.CreationTimestamp), ns.CreationTimestamp, uid).ExecRelease(); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("delete namespace listing index: %w", err))
	}
	const releaseName = "DELETE FROM namespaces_by_name WHERE name=? IF uid=?"
	if _, err := s.session.Query(releaseName, nil).WithContext(ctx).
		Bind(ns.Name, uid).ExecCASRelease(); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("delete namespace name index: %w", err))
	}

	var confirmationErrors []error
	var foundListing struct {
		UID gocql.UUID `db:"uid"`
	}
	err := s.session.Query("SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?", nil).
		WithContext(ctx).Bind(namespaceBucket(ns.CreationTimestamp), ns.CreationTimestamp, uid).GetRelease(&foundListing)
	if err == nil {
		confirmationErrors = append(confirmationErrors, errors.New("namespace listing projection remains after delete"))
	} else if !errors.Is(err, gocql.ErrNotFound) {
		confirmationErrors = append(confirmationErrors, fmt.Errorf("confirm namespace listing projection delete: %w", err))
	}
	var foundName namespaceNameRow
	err = s.session.Query("SELECT name,uid FROM namespaces_by_name WHERE name=?", nil).
		WithContext(ctx).Bind(ns.Name).GetRelease(&foundName)
	if err == nil && foundName.UID == uid {
		confirmationErrors = append(confirmationErrors, errors.New("namespace name projection remains after delete"))
	} else if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		confirmationErrors = append(confirmationErrors, fmt.Errorf("confirm namespace name projection delete: %w", err))
	}
	if len(confirmationErrors) != 0 {
		return fmt.Errorf("scylla: delete namespace indexes: %w", errors.Join(append(cleanupErrors, confirmationErrors...)...))
	}
	return nil
}

const repositoryResourcesTable = "resources_by_repository"

// HasCatalogResources checks repository membership across all resource kinds,
// including File. The number of partition reads is independent of kind count.
func (s *scyllaDatastore) HasCatalogResources(ctx context.Context, repoID string) (bool, error) {
	if _, err := gocql.ParseUUID(repoID); err != nil {
		return false, datastore.ErrInvalidArgument
	}
	var ready struct {
		Ready bool `db:"ready"`
	}
	err := s.session.Query("SELECT membership_ready AS ready FROM repository_catalog_projection_state WHERE repository_id=?", nil).
		WithContext(ctx).Bind(mustParseUUID(repoID)).GetRelease(&ready)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && !ready.Ready) {
		return false, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return false, err
	}
	for shard := int8(0); shard < categoryProductShardCount; shard++ {
		var row struct {
			UID gocql.UUID `db:"uid"`
		}
		err := s.session.Query("SELECT uid FROM "+repositoryResourcesTable+" WHERE repository_id=? AND shard=? AND kind > '' LIMIT 1", nil).
			WithContext(ctx).Bind(mustParseUUID(repoID), shard).GetRelease(&row)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, gocql.ErrNotFound) {
			return false, fmt.Errorf("scylla: check repository membership: %w", err)
		}
	}
	return false, nil
}

func (s *scyllaDatastore) catalogResourceProjection(ctx context.Context, kind, uid string) (*ProjectionRecord, error) {
	record := &ProjectionRecord{Table: repositoryResourcesTable, Kind: kind, UID: uid, Shard: categoryProductShard(uid)}
	switch kind {
	case "Product":
		r, err := s.GetProduct(ctx, uid)
		if err != nil {
			return nil, err
		}
		record.RepositoryID, record.Namespace, record.Name, record.CreationTimestamp = r.RepositoryID, r.Namespace, r.Name, r.CreationTimestamp
	case "ProductVariant":
		r, err := s.GetProductVariant(ctx, uid)
		if err != nil {
			return nil, err
		}
		record.RepositoryID, record.Namespace, record.Name, record.CreationTimestamp = r.RepositoryID, r.Namespace, r.Name, r.CreationTimestamp
	case "CategoryTaxonomy":
		r, err := s.GetCategoryTaxonomy(ctx, uid)
		if err != nil {
			return nil, err
		}
		record.RepositoryID, record.Namespace, record.Name, record.CreationTimestamp = r.RepositoryID, r.Namespace, r.Name, r.CreationTimestamp
	case "Collection":
		r, err := s.GetCollection(ctx, uid)
		if err != nil {
			return nil, err
		}
		record.RepositoryID, record.Namespace, record.Name, record.CreationTimestamp = r.RepositoryID, r.Namespace, r.Name, r.CreationTimestamp
	case "File":
		r, err := s.GetFile(ctx, uid)
		if err != nil {
			return nil, err
		}
		record.RepositoryID, record.Namespace, record.Name, record.CreationTimestamp = r.RepositoryID, r.Namespace, r.Name, r.CreationTimestamp
	default:
		return nil, datastore.ErrInvalidArgument
	}
	return record, nil
}

func (s *scyllaDatastore) writeCatalogRepositoryIndex(ctx context.Context, record *ProjectionRecord) error {
	if record.Kind == "ProductVariant" || record.Kind == "Product" {
		statement, args := guardLegacyProductVariantRepositoryWrite(*record,
			"INSERT INTO "+repositoryResourcesTable+" (repository_id,shard,kind,uid,namespace,name,creation_timestamp) VALUES (?,?,?,?,?,?,?)",
			[]any{mustParseUUID(record.RepositoryID), record.Shard, record.Kind, mustParseUUID(record.UID), record.Namespace, record.Name, record.CreationTimestamp})
		statement, args = guardLegacyProductRepositoryWrite(*record, statement, args)
		applied, err := s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
		if err == nil && !applied {
			return datastore.ErrConflict
		}
		return err
	}
	return s.session.Query("INSERT INTO "+repositoryResourcesTable+" (repository_id,shard,kind,uid,namespace,name,creation_timestamp) VALUES (?,?,?,?,?,?,?)", nil).
		WithContext(ctx).Bind(mustParseUUID(record.RepositoryID), record.Shard, record.Kind, mustParseUUID(record.UID), record.Namespace, record.Name, record.CreationTimestamp).ExecRelease()
}

func (s *scyllaDatastore) deleteCatalogRepositoryIndex(ctx context.Context, record *ProjectionRecord) error {
	if record.Kind == "ProductVariant" || record.Kind == "Product" {
		statement, args := guardLegacyProductVariantRepositoryWrite(*record,
			"DELETE FROM "+repositoryResourcesTable+" WHERE repository_id=? AND shard=? AND kind=? AND uid=?",
			[]any{mustParseUUID(record.RepositoryID), record.Shard, record.Kind, mustParseUUID(record.UID)})
		statement, args = guardLegacyProductRepositoryWrite(*record, statement, args)
		applied, err := s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
		if err == nil && !applied {
			return datastore.ErrConflict
		}
		return err
	}
	return s.session.Query("DELETE FROM "+repositoryResourcesTable+" WHERE repository_id=? AND shard=? AND kind=? AND uid=?", nil).
		WithContext(ctx).Bind(mustParseUUID(record.RepositoryID), record.Shard, record.Kind, mustParseUUID(record.UID)).ExecRelease()
}

func (s *scyllaDatastore) catalogMutation(ctx context.Context, kind, namespace, repositoryID, uid string, deleting bool, operation func() error) error {
	if repositoryID == "" {
		return s.withExistingNamespaceCatalogFence(ctx, namespace, deleting, operation)
	}
	if _, err := gocql.ParseUUID(repositoryID); err != nil {
		return datastore.ErrInvalidArgument
	}
	if _, err := gocql.ParseUUID(uid); err != nil {
		return datastore.ErrInvalidArgument
	}
	return s.withNamespaceCatalogFence(ctx, namespace, deleting, func() error {
		if !deleting {
			if err := s.catalogParentsActive(ctx, namespace, repositoryID); err != nil {
				return err
			}
		}
		before, err := s.catalogResourceProjection(ctx, kind, uid)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return err
		}
		candidate := &ProjectionRecord{Table: repositoryResourcesTable, Kind: kind, RepositoryID: repositoryID, UID: uid, Namespace: namespace, Shard: categoryProductShard(uid)}
		if !deleting {
			// The conservative index entry precedes the authoritative write.
			// Failure may leave a blocker, never an invisible admitted child.
			if err := s.writeCatalogRepositoryIndex(ctx, candidate); err != nil {
				return err
			}
		}
		operationErr := operation()
		current, readErr := s.catalogResourceProjection(ctx, kind, uid)
		if readErr != nil && !errors.Is(readErr, datastore.ErrNotFound) {
			return errors.Join(operationErr, readErr)
		}
		if current != nil && current.RepositoryID == repositoryID {
			err = s.writeCatalogRepositoryIndex(ctx, current)
		} else {
			err = s.deleteCatalogRepositoryIndex(ctx, candidate)
		}
		if err == nil && before != nil && before.RepositoryID != "" && (current == nil || current.RepositoryID != before.RepositoryID) {
			err = s.deleteCatalogRepositoryIndex(ctx, before)
		}
		return errors.Join(operationErr, err)
	})
}

// Callers hold the namespace catalog reservation until the write completes.
func (s *scyllaDatastore) catalogParentsActive(ctx context.Context, namespace, repositoryID string) error {
	ns, err := s.GetNamespaceByName(ctx, namespace)
	if err != nil && (repositoryID != "" || !errors.Is(err, datastore.ErrNotFound)) {
		return err
	}
	if ns != nil && (ns.DeletionTimestamp != nil || datastore.HasDeletionIntent(ns.Status)) {
		return datastore.ErrNamespaceNotActive
	}
	if repositoryID == "" {
		return nil
	}
	repository, err := s.GetRepository(ctx, repositoryID)
	if err != nil {
		return err
	}
	if repository != nil && (repository.DeletionTimestamp != nil || datastore.HasDeletionIntent(repository.Status)) {
		return datastore.ErrConflict
	}
	if repository == nil || repository.Namespace != namespace {
		return datastore.ErrConflict
	}
	return nil
}

// ── row conversion helpers ────────────────────────────────────────────────────

func fileRowFromProductRow(r *productRow) *fileRow {
	if r == nil {
		return nil
	}
	return &fileRow{
		TranslationSourceIdentity: r.TranslationSourceIdentity, TranslationRetired: r.TranslationRetired,
		Namespace: r.Namespace, CreationTimestamp: r.CreationTimestamp, UID: r.UID, Name: r.Name,
		APIVersion: r.APIVersion, Kind: r.Kind, Generation: r.Generation, ResourceVersion: r.ResourceVersion,
		Revision: r.Revision, CreationActor: r.CreationActor, UpdateTimestamp: r.UpdateTimestamp,
		UpdateActor: r.UpdateActor, Labels: r.Labels, Annotations: r.Annotations, OwnerReferences: r.OwnerReferences,
		Finalizers: r.Finalizers, DeletionTimestamp: r.DeletionTimestamp, RepositoryID: r.RepositoryID,
		SourcePath: r.SourcePath, GitCommitSHA: r.GitCommitSHA, GitRef: r.GitRef, Spec: r.Spec, Body: r.Body, Status: r.Status,
	}
}

func collectionRowFromProductRow(r *productRow) *collectionRow {
	if r == nil {
		return nil
	}
	return &collectionRow{
		TranslationSourceIdentity: r.TranslationSourceIdentity, TranslationRetired: r.TranslationRetired,
		Namespace: r.Namespace, CreationTimestamp: r.CreationTimestamp, UID: r.UID, Name: r.Name,
		APIVersion: r.APIVersion, Kind: r.Kind, Generation: r.Generation, ResourceVersion: r.ResourceVersion,
		Revision: r.Revision, CreationActor: r.CreationActor, UpdateTimestamp: r.UpdateTimestamp,
		UpdateActor: r.UpdateActor, Labels: r.Labels, Annotations: r.Annotations, OwnerReferences: r.OwnerReferences,
		Finalizers: r.Finalizers, DeletionTimestamp: r.DeletionTimestamp, RepositoryID: r.RepositoryID,
		SourcePath: r.SourcePath, GitCommitSHA: r.GitCommitSHA, GitRef: r.GitRef, Spec: r.Spec, Body: r.Body, Status: r.Status,
	}
}

func productRowFromFileRow(r *fileRow) *productRow {
	if r == nil {
		return nil
	}
	return &productRow{
		TranslationSourceIdentity: r.TranslationSourceIdentity, TranslationRetired: r.TranslationRetired,
		Namespace: r.Namespace, CreationTimestamp: r.CreationTimestamp, UID: r.UID, Name: r.Name,
		APIVersion: r.APIVersion, Kind: r.Kind, Generation: r.Generation, ResourceVersion: r.ResourceVersion,
		Revision: r.Revision, CreationActor: r.CreationActor, UpdateTimestamp: r.UpdateTimestamp,
		UpdateActor: r.UpdateActor, Labels: r.Labels, Annotations: r.Annotations, OwnerReferences: r.OwnerReferences,
		Finalizers: r.Finalizers, DeletionTimestamp: r.DeletionTimestamp, RepositoryID: r.RepositoryID,
		SourcePath: r.SourcePath, GitCommitSHA: r.GitCommitSHA, GitRef: r.GitRef, Spec: r.Spec, Body: r.Body, Status: r.Status,
	}
}

func productRowFromCollectionRow(r *collectionRow) *productRow {
	if r == nil {
		return nil
	}
	return &productRow{
		TranslationSourceIdentity: r.TranslationSourceIdentity, TranslationRetired: r.TranslationRetired,
		Namespace: r.Namespace, CreationTimestamp: r.CreationTimestamp, UID: r.UID, Name: r.Name,
		APIVersion: r.APIVersion, Kind: r.Kind, Generation: r.Generation, ResourceVersion: r.ResourceVersion,
		Revision: r.Revision, CreationActor: r.CreationActor, UpdateTimestamp: r.UpdateTimestamp,
		UpdateActor: r.UpdateActor, Labels: r.Labels, Annotations: r.Annotations, OwnerReferences: r.OwnerReferences,
		Finalizers: r.Finalizers, DeletionTimestamp: r.DeletionTimestamp, RepositoryID: r.RepositoryID,
		SourcePath: r.SourcePath, GitCommitSHA: r.GitCommitSHA, GitRef: r.GitRef, Spec: r.Spec, Body: r.Body, Status: r.Status,
	}
}

func toProductRow(p *datastore.Product) *productRow {
	ownerReferences := ""
	if len(p.OwnerReferences) > 0 {
		ownerReferences = string(p.OwnerReferences)
	}
	spec := ""
	if len(p.Spec) > 0 {
		spec = string(p.Spec)
	}
	status := ""
	if len(p.Status) > 0 {
		status = string(p.Status)
	}
	row := &productRow{
		Namespace:         p.Namespace,
		CreationTimestamp: p.CreationTimestamp.UTC().Truncate(time.Millisecond),
		UID:               mustParseUUID(p.UID),
		Name:              p.Name,
		APIVersion:        p.APIVersion,
		Kind:              p.Kind,
		Generation:        p.Generation,
		ResourceVersion:   p.ResourceVersion,
		Revision:          p.Revision,
		CreationActor:     p.CreationActor,
		UpdateTimestamp:   p.UpdateTimestamp.UTC().Truncate(time.Millisecond),
		UpdateActor:       p.UpdateActor,
		Labels:            p.Labels,
		Annotations:       p.Annotations,
		OwnerReferences:   ownerReferences,
		Finalizers:        append([]string(nil), p.Finalizers...),
		DeletionTimestamp: p.DeletionTimestamp,
		RepositoryID:      optionalUUID(p.RepositoryID),
		SourcePath:        p.SourcePath,
		GitCommitSHA:      p.GitCommitSHA,
		GitRef:            p.GitRef,
		Spec:              spec,
		Body:              p.Body,
		Status:            status,
	}
	if p.NamespaceUID != "" {
		if namespaceUID, err := gocql.ParseUUID(p.NamespaceUID); err == nil {
			row.NamespaceUID = namespaceUID
		}
	}
	if p.DeletionTimestamp != nil {
		deletionTimestamp := p.DeletionTimestamp.UTC().Truncate(time.Millisecond)
		row.DeletionTimestamp = &deletionTimestamp
	}
	row.Shard = productNamespaceShard(row.UID.String())
	return row
}

func fromProductRow(r *productRow) *datastore.Product {
	product := &datastore.Product{
		Namespace:                r.Namespace,
		Name:                     r.Name,
		UID:                      r.UID.String(),
		APIVersion:               r.APIVersion,
		Kind:                     r.Kind,
		Generation:               r.Generation,
		ResourceVersion:          r.ResourceVersion,
		CreationTimestamp:        r.CreationTimestamp,
		Revision:                 r.Revision,
		CreationActor:            r.CreationActor,
		UpdateTimestamp:          r.UpdateTimestamp,
		UpdateActor:              r.UpdateActor,
		Labels:                   r.Labels,
		Annotations:              r.Annotations,
		OwnerReferences:          jsonOrNil(r.OwnerReferences),
		Finalizers:               append([]string(nil), r.Finalizers...),
		DeletionTimestamp:        r.DeletionTimestamp,
		RepositoryID:             uuidString(r.RepositoryID),
		SourcePath:               r.SourcePath,
		GitCommitSHA:             r.GitCommitSHA,
		GitRef:                   r.GitRef,
		Spec:                     jsonOrNil(r.Spec),
		Body:                     r.Body,
		Status:                   jsonOrNil(r.Status),
		MutationOperationID:      r.MutationOperationID,
		ProjectionSourceIdentity: r.TranslationSourceIdentity,
	}
	if r.NamespaceUID != (gocql.UUID{}) {
		product.NamespaceUID = r.NamespaceUID.String()
	}
	return product
}

func jsonOrNil(s string) []byte {
	if s == "" {
		return nil
	}
	return []byte(s)
}

func toCategoryTaxonomyRow(c *datastore.CategoryTaxonomy) *categoryTaxonomyRow {
	spec := ""
	if len(c.Spec) > 0 {
		spec = string(c.Spec)
	}
	status := ""
	if len(c.Status) > 0 {
		status = string(c.Status)
	}
	return &categoryTaxonomyRow{
		Namespace:         c.Namespace,
		Name:              c.Name,
		UID:               mustParseUUID(c.UID),
		APIVersion:        c.APIVersion,
		Kind:              c.Kind,
		Generation:        c.Generation,
		ResourceVersion:   c.ResourceVersion,
		CreationTimestamp: c.CreationTimestamp,
		Revision:          c.Revision,
		CreationActor:     c.CreationActor,
		UpdateTimestamp:   c.UpdateTimestamp,
		UpdateActor:       c.UpdateActor,
		Labels:            c.Labels,
		Annotations:       c.Annotations,
		OwnerReferences:   string(c.OwnerReferences),
		Finalizers:        append([]string(nil), c.Finalizers...),
		DeletionTimestamp: c.DeletionTimestamp,
		ParentName:        c.ParentName,
		AncestorPath:      c.AncestorPath,
		RepositoryID:      optionalUUID(c.RepositoryID),
		SourcePath:        c.SourcePath,
		GitCommitSHA:      c.GitCommitSHA,
		GitRef:            c.GitRef,
		Spec:              spec,
		Body:              c.Body,
		Status:            status,
	}
}

func fromCategoryTaxonomyRow(r *categoryTaxonomyRow) *datastore.CategoryTaxonomy {
	return &datastore.CategoryTaxonomy{
		Namespace:         r.Namespace,
		Name:              r.Name,
		UID:               r.UID.String(),
		APIVersion:        r.APIVersion,
		Kind:              r.Kind,
		Generation:        r.Generation,
		ResourceVersion:   r.ResourceVersion,
		CreationTimestamp: r.CreationTimestamp,
		Revision:          r.Revision,
		CreationActor:     r.CreationActor,
		UpdateTimestamp:   r.UpdateTimestamp,
		UpdateActor:       r.UpdateActor,
		Labels:            r.Labels,
		Annotations:       r.Annotations,
		OwnerReferences:   jsonOrNil(r.OwnerReferences),
		Finalizers:        append([]string(nil), r.Finalizers...),
		DeletionTimestamp: r.DeletionTimestamp,
		ParentName:        r.ParentName,
		AncestorPath:      r.AncestorPath,
		RepositoryID:      uuidString(r.RepositoryID),
		SourcePath:        r.SourcePath,
		GitCommitSHA:      r.GitCommitSHA,
		GitRef:            r.GitRef,
		Spec:              jsonOrNil(r.Spec),
		Body:              r.Body,
		Status:            jsonOrNil(r.Status),
	}
}

func toCollectionRow(c *datastore.Collection) *collectionRow {
	return &collectionRow{
		Namespace:         c.Namespace,
		CreationTimestamp: c.CreationTimestamp,
		UID:               mustParseUUID(c.UID),
		Name:              c.Name,
		APIVersion:        c.APIVersion,
		Kind:              c.Kind,
		Generation:        c.Generation,
		ResourceVersion:   c.ResourceVersion,
		Revision:          c.Revision,
		CreationActor:     c.CreationActor,
		UpdateTimestamp:   c.UpdateTimestamp,
		UpdateActor:       c.UpdateActor,
		Labels:            c.Labels,
		Annotations:       c.Annotations,
		OwnerReferences:   string(c.OwnerReferences),
		Finalizers:        append([]string(nil), c.Finalizers...),
		DeletionTimestamp: c.DeletionTimestamp,
		RepositoryID:      optionalUUID(c.RepositoryID),
		SourcePath:        c.SourcePath,
		GitCommitSHA:      c.GitCommitSHA,
		GitRef:            c.GitRef,
		Spec:              string(c.Spec),
		Body:              c.Body,
		Status:            string(c.Status),
	}
}

func fromCollectionRow(r *collectionRow) *datastore.Collection {
	return &datastore.Collection{
		UID:               r.UID.String(),
		Namespace:         r.Namespace,
		Name:              r.Name,
		APIVersion:        r.APIVersion,
		Kind:              r.Kind,
		Generation:        r.Generation,
		ResourceVersion:   r.ResourceVersion,
		CreationTimestamp: r.CreationTimestamp,
		Revision:          r.Revision,
		CreationActor:     r.CreationActor,
		UpdateTimestamp:   r.UpdateTimestamp,
		UpdateActor:       r.UpdateActor,
		Labels:            r.Labels,
		Annotations:       r.Annotations,
		OwnerReferences:   jsonOrNil(r.OwnerReferences),
		Finalizers:        append([]string(nil), r.Finalizers...),
		DeletionTimestamp: r.DeletionTimestamp,
		RepositoryID:      uuidString(r.RepositoryID),
		SourcePath:        r.SourcePath,
		GitCommitSHA:      r.GitCommitSHA,
		GitRef:            r.GitRef,
		Spec:              jsonOrNil(r.Spec),
		Body:              r.Body,
		Status:            jsonOrNil(r.Status),
	}
}

func toProductVariantRow(v *datastore.ProductVariant) *productVariantRow {
	return &productVariantRow{
		Namespace:         v.Namespace,
		CreationTimestamp: v.CreationTimestamp,
		UID:               mustParseUUID(v.UID),
		Name:              v.Name,
		APIVersion:        v.APIVersion,
		Kind:              v.Kind,
		Generation:        v.Generation,
		ResourceVersion:   v.ResourceVersion,
		Revision:          v.Revision,
		CreationActor:     v.CreationActor,
		UpdateTimestamp:   v.UpdateTimestamp,
		UpdateActor:       v.UpdateActor,
		Labels:            v.Labels,
		Annotations:       v.Annotations,
		OwnerReferences:   string(v.OwnerReferences),
		Finalizers:        append([]string(nil), v.Finalizers...),
		DeletionTimestamp: v.DeletionTimestamp,
		SKU:               v.SKU,
		ProductRefName:    v.ProductRefName,
		RepositoryID:      optionalUUID(v.RepositoryID),
		SourcePath:        v.SourcePath,
		GitCommitSHA:      v.GitCommitSHA,
		GitRef:            v.GitRef,
		Spec:              string(v.Spec),
		Body:              v.Body,
		Status:            string(v.Status),
	}
}

func fromProductVariantRow(r *productVariantRow) *datastore.ProductVariant {
	return &datastore.ProductVariant{
		UID:               r.UID.String(),
		Namespace:         r.Namespace,
		Name:              r.Name,
		APIVersion:        r.APIVersion,
		Kind:              r.Kind,
		Generation:        r.Generation,
		ResourceVersion:   r.ResourceVersion,
		CreationTimestamp: r.CreationTimestamp,
		Revision:          r.Revision,
		CreationActor:     r.CreationActor,
		UpdateTimestamp:   r.UpdateTimestamp,
		UpdateActor:       r.UpdateActor,
		Labels:            r.Labels,
		Annotations:       r.Annotations,
		OwnerReferences:   jsonOrNil(r.OwnerReferences),
		Finalizers:        append([]string(nil), r.Finalizers...),
		DeletionTimestamp: r.DeletionTimestamp,
		SKU:               r.SKU,
		ProductRefName:    r.ProductRefName,
		RepositoryID:      uuidString(r.RepositoryID),
		SourcePath:        r.SourcePath,
		GitCommitSHA:      r.GitCommitSHA,
		GitRef:            r.GitRef,
		Spec:              jsonOrNil(r.Spec),
		Body:              r.Body,
		Status:            jsonOrNil(r.Status),
	}
}

func mustParseUUID(s string) gocql.UUID {
	u, err := gocql.ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return u
}

func toNamespaceRow(ns *datastore.Namespace) *namespaceRow {
	datastore.NormalizeNamespaceContract(ns)
	repositoryCreationEpoch := int64(0)
	pendingRepositoryCreations := int64(0)
	watchCommitted := false
	return &namespaceRow{
		APIVersion:                 ns.APIVersion,
		Kind:                       ns.Kind,
		UID:                        mustParseUUID(ns.UID),
		Name:                       ns.Name,
		Title:                      ns.Title,
		Tier:                       string(ns.Tier),
		Generation:                 ns.Generation,
		ResourceVersion:            ns.ResourceVersion,
		Revision:                   ns.Revision,
		CreationTimestamp:          ns.CreationTimestamp,
		CreationActor:              ns.CreationActor,
		UpdateTimestamp:            ns.UpdateTimestamp,
		UpdateActor:                ns.UpdateActor,
		Labels:                     ns.Labels,
		Annotations:                ns.Annotations,
		OwnerReferences:            string(ns.OwnerReferences),
		Finalizers:                 append([]string(nil), ns.Finalizers...),
		DeletionTimestamp:          ns.DeletionTimestamp,
		SourcePath:                 ns.SourcePath,
		GitCommitSHA:               ns.GitCommitSHA,
		GitRef:                     ns.GitRef,
		Spec:                       string(ns.Spec),
		Body:                       ns.Body,
		Status:                     string(ns.Status),
		RepositoryCreationEpoch:    &repositoryCreationEpoch,
		PendingRepositoryCreations: &pendingRepositoryCreations,
		WatchCommitted:             &watchCommitted,
	}
}

func fromNamespaceRow(r *namespaceRow) *datastore.Namespace {
	namespace := &datastore.Namespace{
		APIVersion:        r.APIVersion,
		Kind:              r.Kind,
		UID:               r.UID.String(),
		Name:              r.Name,
		Title:             r.Title,
		Tier:              datastore.NamespaceTier(r.Tier),
		Generation:        r.Generation,
		ResourceVersion:   r.ResourceVersion,
		Revision:          r.Revision,
		CreationTimestamp: r.CreationTimestamp,
		CreationActor:     r.CreationActor,
		UpdateTimestamp:   r.UpdateTimestamp,
		UpdateActor:       r.UpdateActor,
		Labels:            r.Labels,
		Annotations:       r.Annotations,
		OwnerReferences:   jsonOrNil(r.OwnerReferences),
		Finalizers:        append([]string(nil), r.Finalizers...),
		DeletionTimestamp: r.DeletionTimestamp,
		SourcePath:        r.SourcePath,
		GitCommitSHA:      r.GitCommitSHA,
		GitRef:            r.GitRef,
		Spec:              jsonOrNil(r.Spec),
		Body:              r.Body,
		Status:            jsonOrNil(r.Status),
	}
	datastore.NormalizeNamespaceContract(namespace)
	return namespace
}
