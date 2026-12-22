-- Resource-sized envelope partitions and 64-shard namespace listings.
;
CREATE TABLE IF NOT EXISTS products_by_key (
    namespace            text,
    namespace_uid        uuid,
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
    translation_retired boolean,
    translation_source_identity text,
    product_retirement_identity text,
    product_retirement_operation text,
    product_retirement_name_generation bigint,
    product_retirement_uid_generation bigint,
    product_retirement_epoch bigint,
    product_retirement_owner text,
    PRIMARY KEY ((namespace, creation_timestamp, uid))
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS products_by_identity (
    namespace          text,
    name               text,
    uid                uuid,
    creation_timestamp timestamp,
    PRIMARY KEY ((namespace, name))
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS products_by_namespace_shard (
    namespace          text,
    shard              tinyint,
    creation_timestamp timestamp,
    uid                uuid,
    repair_owner_operation uuid static,
    PRIMARY KEY ((namespace, shard), creation_timestamp, uid)
) WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC)
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS products_by_uid (
    uid                uuid,
    namespace          text,
    creation_timestamp timestamp,
    PRIMARY KEY (uid)
) WITH gc_grace_seconds = 864000;

-- Product authority is partitioned by immutable Namespace UID and shard.
-- Its full resource image is the only Product CDC source.
;
CREATE TABLE IF NOT EXISTS products_by_namespace_uid_shard (
    namespace_uid        uuid,
    shard                tinyint,
    creation_timestamp   timestamp,
    uid                  uuid,
    namespace            text,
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
    mutation_operation_id text,
    namespace_state      text static,
    fence_generation     bigint static,
    lifecycle_operation_id text static,
    product_worker_operation_id text static,
    product_worker_lease_owner text static,
    product_name_claim_generation bigint static,
    product_uid_claim_generation bigint static,
    translation_source_identity text,
    translation_retired boolean,
    product_retirement_identity text,
    product_retirement_operation text,
    product_retirement_name_generation bigint,
    product_retirement_uid_generation bigint,
    product_retirement_epoch bigint,
    product_retirement_owner text,
    PRIMARY KEY ((namespace_uid, shard), creation_timestamp, uid)
) WITH CLUSTERING ORDER BY (creation_timestamp DESC, uid DESC)
  AND cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'}
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_name_claims_by_key (
    namespace_uid       uuid,
    claim_shard         tinyint,
    normalized_name     text,
    owner_uid           uuid,
    creation_timestamp  timestamp,
    generation          bigint,
    operation_id        text,
    state               text,
    lease_epoch         bigint,
    lease_owner         text,
    PRIMARY KEY ((namespace_uid, claim_shard), normalized_name)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_uid_claims_by_uid (
    uid                 uuid,
    namespace_uid       uuid,
    name                text,
    creation_timestamp  timestamp,
    generation          bigint,
    operation_id        text,
    state               text,
    lease_epoch         bigint,
    lease_owner         text,
    birth_projection_identity text,
    birth_projection_version text,
    PRIMARY KEY ((uid))
) WITH gc_grace_seconds = 864000;

-- Bounded queue retaining recovery and conditional-claim fencing evidence.
;
CREATE TABLE IF NOT EXISTS product_mutation_intents_by_shard (
    queue_shard                 tinyint,
    operation_id                text,
    namespace_uid               uuid,
    product_shard               tinyint,
    product_uid                 uuid,
    creation_timestamp          timestamp,
    operation                   text,
    expected_resource_version   text,
    target_resource_version     text,
    name_claim_generation       bigint,
    uid_claim_generation        bigint,
    authority_fence_generation  bigint,
    phase                       text,
    attempt                     int,
    next_attempt_at             timestamp,
    lease_epoch                 bigint,
    last_error_class            text,
    intent_payload              text,
    lease_owner                 text,
    lease_expires_at            timestamp,
    coverage_generation         uuid,
    coverage_revision           bigint,
    coverage_verified_revision  bigint,
    dirty_enabled               boolean,
    dirty_retired_revision      bigint,
    lifecycle_gate_generation   uuid,
    lifecycle_gate_epoch        bigint,
    lifecycle_gate_operation    text,
    PRIMARY KEY ((queue_shard), operation_id)
) WITH CLUSTERING ORDER BY (operation_id ASC)
  AND gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_mutation_recovery_cursors_by_shard (
    queue_shard          tinyint,
    cursor_operation_id  text,
    revision             bigint,
    PRIMARY KEY (queue_shard)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_listing_projection_states_by_id (
    id           text PRIMARY KEY,
    version      text,
    paging_state blob
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_listing_repair_operations_by_job (
    job                text,
    operation          uuid,
    namespace_uid      uuid,
    namespace          text,
    creation_timestamp timestamp,
    uid                uuid,
    name               text,
    resource_version   text,
    fence_epoch        bigint,
    previous_gate      uuid,
    retired_gate       uuid,
    phase              text,
    PRIMARY KEY ((job), operation)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_listing_deferred_by_job (
    job                text,
    namespace          text,
    creation_timestamp timestamp,
    uid                uuid,
    name               text,
    resource_version   text,
    PRIMARY KEY ((job), namespace, creation_timestamp, uid)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS product_namespace_lifecycle_gate_by_id (
    gate_id text PRIMARY KEY,
    generation uuid,
    epoch bigint,
    namespace_uid uuid,
    operation_id text
);
