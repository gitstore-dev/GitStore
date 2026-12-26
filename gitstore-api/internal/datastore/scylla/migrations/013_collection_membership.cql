-- Controller-derived Collection membership (spec 068). A rebuildable read model, never authority.
-- The Collection reconciler derives it from the Product projection and rewrites it from evaluation 1 when it is empty or drifted.
-- A row is a member for evaluations in [since, until). A removed row is rewritten with until and a TTL, so it expires without a sweep or repair job;

CREATE TABLE IF NOT EXISTS collection_members_by_collection (
    collection_uid text,
    bucket         smallint,
    product_uid    text,
    since          bigint,
    until          bigint,
    PRIMARY KEY ((collection_uid, bucket), product_uid, since)
) WITH gc_grace_seconds = 864000;
