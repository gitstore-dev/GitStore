-- Product authority is ordered within an immutable Namespace incarnation.
-- Namespace state is a static partition fence checked by every authority LWT
-- the prior keyspace remains a separate retained object;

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
    namespace_state     text static,
    fence_generation    bigint static,
    lifecycle_operation_id text static,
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
    PRIMARY KEY ((uid))
) WITH gc_grace_seconds = 864000;

-- Active intents occupy a fixed queue-shard partition and are removed only
-- after all authorized claim and authority transitions have been confirmed;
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
    phase                       text,
    attempt                     int,
    next_attempt_at             timestamp,
    lease_epoch                 bigint,
    last_error_class            text,
    PRIMARY KEY ((queue_shard), operation_id)
) WITH CLUSTERING ORDER BY (operation_id ASC)
  AND gc_grace_seconds = 864000;
