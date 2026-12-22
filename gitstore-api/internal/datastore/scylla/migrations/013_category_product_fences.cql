-- Product-scoped registrations bound work to an immutable category lifetime.
-- Category-scoped permanent fences protect ordered membership from stale writers.
;
CREATE TABLE IF NOT EXISTS category_product_targets_by_product (
    namespace_uid uuid,
    product_uid uuid,
    category_uid text,
    lifetime text,
    scope_token text,
    state text,
    registration_revision text,
    operation_revision bigint,
    claim_generation bigint,
    creation_timestamp timestamp,
    name text,
    cursor_category text,
    cursor_lifetime text,
    shard tinyint,
    resource_version text,
    recovery_epoch text,
    categories set<text>,
    PRIMARY KEY ((namespace_uid, product_uid), category_uid, lifetime)
);

CREATE TABLE IF NOT EXISTS category_product_fences_by_category (
    namespace text,
    category_uid text,
    shard tinyint,
    row_kind text,
    creation_timestamp timestamp,
    product_uid uuid,
    namespace_uid uuid,
    scope_token text,
    state text,
    resource_version text,
    recovery_epoch text,
    revision text,
    operation_revision bigint,
    PRIMARY KEY ((namespace, category_uid, shard), row_kind, creation_timestamp, product_uid, scope_token)
);

CREATE TABLE IF NOT EXISTS category_product_material_by_product (
    namespace_uid uuid,
    product_uid uuid,
    scope_token text,
    category_uid text,
    creation_timestamp timestamp,
    shard tinyint,
    resource_version text,
    recovery_epoch text,
    state text,
    operation_revision bigint,
    PRIMARY KEY ((namespace_uid, product_uid), scope_token, category_uid)
);
