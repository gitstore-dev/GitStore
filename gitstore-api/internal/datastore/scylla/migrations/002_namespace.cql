-- Cluster-scoped authority and CDC watch source.
;
CREATE TABLE IF NOT EXISTS namespaces_by_uid (
    uid                  uuid PRIMARY KEY,
    name                 text,
    api_version          text,
    kind                 text,
    generation           bigint,
    resource_version     text,
    revision             text,
    creation_timestamp   timestamp,
    creation_actor       text,
    update_timestamp     timestamp,
    update_actor         text,
    labels               map<text, text>,
    annotations          map<text, text>,
    owner_references     text,
    finalizers           list<text>,
    deletion_timestamp   timestamp,
    source_path          text,
    git_commit_sha       text,
    git_ref              text,
    spec                 text,
    body                 text,
    status               text,
    title                text,
    tier                 text,
    watch_committed      boolean,
    repository_creation_epoch    bigint,
    pending_repository_creations bigint
) WITH cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'}
  AND gc_grace_seconds = 864000;

-- Coordination is not a resource change and must not generate CDC.
-- Fence epochs have no TTL and ambiguous holders require offline repair.
;
CREATE TABLE IF NOT EXISTS namespace_catalog_fences_by_uid (
    uid             uuid PRIMARY KEY,
    epoch           bigint,
    pending         bigint,
    owner_operation text
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS namespaces_by_name (
    name text PRIMARY KEY,
    uid  uuid
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS namespaces_by_bucket (
    bucket               text,
    creation_timestamp   timestamp,
    uid                  uuid,
    PRIMARY KEY ((bucket), creation_timestamp, uid)
) WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC)
  AND gc_grace_seconds = 864000;

-- Forward mapping maintained by the repository mapping saga.
;
CREATE TABLE IF NOT EXISTS namespace_mappings (
    namespace      text,
    name           text,
    repository_id  uuid,
    PRIMARY KEY ((namespace), name)
) WITH gc_grace_seconds = 864000;

-- Reverse mapping, reconciled with namespace_mappings by repair.go.
;
CREATE TABLE IF NOT EXISTS namespace_mappings_by_repository (
    repository_id uuid PRIMARY KEY,
    namespace     text,
    name          text
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS namespace_bucket_projection_states_by_id (
    id           text PRIMARY KEY,
    version      text,
    phase        text,
    paging_state blob
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS namespace_retirement_closures_by_operation (
    namespace_uid uuid,
    operation_id text,
    PRIMARY KEY ((namespace_uid, operation_id))
);
