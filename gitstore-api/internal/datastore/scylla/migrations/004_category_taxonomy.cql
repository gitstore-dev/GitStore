-- CategoryTaxonomy authority and CDC watch source.
;
CREATE TABLE IF NOT EXISTS category_taxonomies_by_namespace (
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
    repository_id        uuid,
    source_path          text,
    git_commit_sha       text,
    git_ref              text,
    spec                 text,
    body                 text,
    status               text,
    parent_name          text,
    ancestor_path        text,
    translation_retired  boolean,
    translation_source_identity text,
    PRIMARY KEY ((namespace), creation_timestamp, uid)
) WITH cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'}
  AND CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC)
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_taxonomies_by_name (
    namespace          text,
    name               text,
    uid                uuid,
    creation_timestamp timestamp,
    PRIMARY KEY ((namespace), name)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_ancestor_index (
    namespace        text,
    ancestor         text,
    depth            tinyint,
    descendant       text,
    descendant_uid   uuid,
    resource_version text,
    PRIMARY KEY ((namespace, ancestor), depth, descendant)
) WITH CLUSTERING ORDER BY (depth ASC, descendant ASC)
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_products_by_category (
    namespace text,
    category_uid text,
    shard tinyint,
    creation_timestamp timestamp,
    product_uid uuid,
    resource_version text,
    recovery_epoch text,
    PRIMARY KEY ((namespace, category_uid, shard), creation_timestamp, product_uid)
) WITH CLUSTERING ORDER BY (creation_timestamp DESC, product_uid DESC)
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_products_by_product (
    namespace text,
    product_uid uuid,
    category_uid text,
    shard tinyint,
    resource_version text,
    recovery_epoch text,
    PRIMARY KEY ((namespace, product_uid), category_uid)
) WITH CLUSTERING ORDER BY (category_uid ASC)
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_product_projection_state (
    projection text PRIMARY KEY,
    ready boolean
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_ancestor_index_recovery_by_id (
    id            text PRIMARY KEY,
    namespace     text,
    namespace_uid uuid,
    epoch         text,
    revision      text,
    phase         text,
    paging_state  blob,
    ready         boolean
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_product_index_recovery_by_id (
    id            text PRIMARY KEY,
    namespace     text,
    namespace_uid uuid,
    epoch         text,
    revision      text,
    phase         text,
    paging_state  blob,
    ready         boolean
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_taxonomy_name_claims_by_key (
    namespace          text,
    name               text,
    uid                uuid,
    creation_timestamp timestamp,
    seen_epoch         text,
    PRIMARY KEY ((namespace), name)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_taxonomy_uid_claims_by_uid (
    uid                uuid PRIMARY KEY,
    namespace          text,
    creation_timestamp timestamp,
    seen_epoch         text
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_taxonomy_locator_recovery_by_id (
    id            text PRIMARY KEY,
    epoch         text,
    revision      text,
    phase         text,
    paging_state  blob,
    ready         boolean
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_mutation_fences_by_namespace (
    namespace text PRIMARY KEY,
    epoch bigint,
    phase text,
    owner text
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_taxonomies_by_uid (
    uid                uuid,
    namespace          text,
    creation_timestamp timestamp,
    PRIMARY KEY (uid)
) WITH gc_grace_seconds = 864000;
