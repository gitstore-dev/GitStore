-- Original ProductVariant authority.
;
CREATE TABLE IF NOT EXISTS product_variants_by_namespace (
    namespace            text,
    creation_timestamp   timestamp,
    uid                  uuid,
    name                 text,
    api_version          text,
    kind                 text,
    generation           bigint,
    resource_version     text,
    revision             text,
    creation_actor       text,
    update_timestamp     timestamp,
    update_actor         text,
    labels               map<text, text>,
    annotations          map<text, text>,
    owner_references     text,
    finalizers           list<text>,
    deletion_timestamp   timestamp,
    translation_source_identity text,
    translation_retired  boolean,
    repository_id        uuid,
    source_path          text,
    git_commit_sha       text,
    git_ref              text,
    spec                 text,
    body                 text,
    status               text,
    sku                  text,
    product_ref_name     text,
    write_fence          text,
    mutation_intent      text,
    PRIMARY KEY ((namespace), creation_timestamp, uid)
) WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC)
  AND cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'}
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_variants_by_name (
    namespace          text,
    name               text,
    uid                uuid,
    creation_timestamp timestamp,
    PRIMARY KEY ((namespace), name)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_variants_by_uid (
    uid                uuid,
    namespace          text,
    creation_timestamp timestamp,
    namespace_uid      uuid,
    initial_name       text,
    initial_operation_id text,
    initial_write_fence text,
    PRIMARY KEY (uid)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_variants_by_sku (
    namespace          text,
    sku                text,
    uid                uuid,
    creation_timestamp timestamp,
    PRIMARY KEY ((namespace), sku)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_variants_by_product_ref (
    namespace          text,
    product_ref_name   text,
    uid                uuid,
    creation_timestamp timestamp,
    PRIMARY KEY ((namespace, product_ref_name), creation_timestamp, uid)
) WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC)
  AND gc_grace_seconds = 864000;

-- Shadow lifecycle layout. Conversion and verified cutover are separate.
;
CREATE TABLE IF NOT EXISTS product_variants_by_key (
    namespace text,
    namespace_uid uuid,
    creation_timestamp timestamp,
    uid uuid,
    name text,
    api_version text,
    kind text,
    generation bigint,
    resource_version text,
    revision text,
    creation_actor text,
    update_timestamp timestamp,
    update_actor text,
    labels map<text, text>,
    annotations map<text, text>,
    owner_references text,
    finalizers list<text>,
    deletion_timestamp timestamp,
    repository_id uuid,
    source_path text,
    git_commit_sha text,
    git_ref text,
    spec text,
    body text,
    status text,
    sku text,
    product_ref_name text,
    translation_source_identity text,
    translation_retired boolean,
    write_fence text,
    mutation_intent text,
    combination_hash text,
    namespace_bucket text,
    parent_name_bucket text,
    parent_uid_bucket text,
    pending_bucket text,
    global_bucket text,
    PRIMARY KEY ((namespace, creation_timestamp, uid))
) WITH gc_grace_seconds = 864000
  AND cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'};

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variants_by_namespace_v2 AS
    SELECT namespace, creation_timestamp, uid, namespace_bucket FROM product_variants_by_key
    WHERE namespace IS NOT NULL AND creation_timestamp IS NOT NULL AND uid IS NOT NULL AND namespace_bucket IS NOT NULL
    PRIMARY KEY ((namespace_bucket), creation_timestamp, uid, namespace)
    WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC, namespace DESC)
    AND synchronous_updates = true;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variants_by_parent_name AS
    SELECT namespace, creation_timestamp, uid, parent_name_bucket FROM product_variants_by_key
    WHERE namespace IS NOT NULL AND creation_timestamp IS NOT NULL AND uid IS NOT NULL AND parent_name_bucket IS NOT NULL
    PRIMARY KEY ((parent_name_bucket), creation_timestamp, uid, namespace)
    WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC, namespace DESC)
    AND synchronous_updates = true;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variants_by_product_uid AS
    SELECT namespace, creation_timestamp, uid, parent_uid_bucket FROM product_variants_by_key
    WHERE namespace IS NOT NULL AND creation_timestamp IS NOT NULL AND uid IS NOT NULL AND parent_uid_bucket IS NOT NULL
    PRIMARY KEY ((parent_uid_bucket), creation_timestamp, uid, namespace)
    WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC, namespace DESC)
    AND synchronous_updates = true;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variants_by_pending AS
    SELECT namespace, creation_timestamp, uid, pending_bucket FROM product_variants_by_key
    WHERE namespace IS NOT NULL AND creation_timestamp IS NOT NULL AND uid IS NOT NULL AND pending_bucket IS NOT NULL
    PRIMARY KEY ((pending_bucket), creation_timestamp, uid, namespace)
    WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC, namespace DESC)
    AND synchronous_updates = true;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variants_by_global AS
    SELECT namespace, creation_timestamp, uid, global_bucket FROM product_variants_by_key
    WHERE namespace IS NOT NULL AND creation_timestamp IS NOT NULL AND uid IS NOT NULL AND global_bucket IS NOT NULL
    PRIMARY KEY ((global_bucket), creation_timestamp, uid, namespace)
    WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC, namespace DESC)
    AND synchronous_updates = true;

CREATE TABLE IF NOT EXISTS product_variant_names_by_key (
    namespace text,
    name text,
    uid uuid,
    creation_timestamp timestamp,
    operation_id text,
    write_fence text,
    claim_bucket text,
    PRIMARY KEY ((namespace, name))
) WITH gc_grace_seconds = 864000;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variant_names_by_bucket AS
    SELECT namespace, name, claim_bucket FROM product_variant_names_by_key
    WHERE namespace IS NOT NULL AND name IS NOT NULL AND claim_bucket IS NOT NULL
    PRIMARY KEY ((claim_bucket), namespace, name)
    WITH CLUSTERING ORDER BY (namespace ASC, name ASC)
    AND synchronous_updates = true;

CREATE TABLE IF NOT EXISTS product_variant_skus_by_key (
    namespace text,
    sku text,
    uid uuid,
    creation_timestamp timestamp,
    operation_id text,
    write_fence text,
    claim_bucket text,
    PRIMARY KEY ((namespace, sku))
) WITH gc_grace_seconds = 864000;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variant_skus_by_bucket AS
    SELECT namespace, sku, claim_bucket FROM product_variant_skus_by_key
    WHERE namespace IS NOT NULL AND sku IS NOT NULL AND claim_bucket IS NOT NULL
    PRIMARY KEY ((claim_bucket), namespace, sku)
    WITH CLUSTERING ORDER BY (namespace ASC, sku ASC)
    AND synchronous_updates = true;

CREATE TABLE IF NOT EXISTS product_variant_combinations_by_key (
    namespace_uid uuid,
    product_uid uuid,
    combination_hash text,
    canonical_bytes blob,
    variant_uid uuid,
    creation_timestamp timestamp,
    operation_id text,
    write_fence text,
    claim_bucket text,
    PRIMARY KEY ((namespace_uid, product_uid, combination_hash))
) WITH gc_grace_seconds = 864000;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variant_combinations_by_bucket AS
    SELECT namespace_uid, product_uid, combination_hash, claim_bucket
    FROM product_variant_combinations_by_key
    WHERE namespace_uid IS NOT NULL AND product_uid IS NOT NULL AND combination_hash IS NOT NULL AND claim_bucket IS NOT NULL
    PRIMARY KEY ((claim_bucket), namespace_uid, product_uid, combination_hash)
    WITH CLUSTERING ORDER BY (namespace_uid ASC, product_uid ASC, combination_hash ASC)
    AND synchronous_updates = true;

CREATE TABLE IF NOT EXISTS product_variant_relation_heads_by_product (
    namespace_uid uuid,
    product_uid uuid,
    epoch bigint,
    phase text,
    blocking_count bigint,
    operation_id text,
    intent text,
    resource_version text,
    coverage_epoch text,
    coverage_phase text,
    pending_bucket text,
    PRIMARY KEY ((namespace_uid, product_uid))
) WITH gc_grace_seconds = 864000;

CREATE MATERIALIZED VIEW IF NOT EXISTS product_variant_relation_heads_by_pending AS
    SELECT namespace_uid, product_uid, pending_bucket, epoch, operation_id
    FROM product_variant_relation_heads_by_product
    WHERE namespace_uid IS NOT NULL AND product_uid IS NOT NULL AND pending_bucket IS NOT NULL
    PRIMARY KEY ((pending_bucket), product_uid, namespace_uid)
    WITH CLUSTERING ORDER BY (product_uid ASC, namespace_uid ASC)
    AND synchronous_updates = true;
