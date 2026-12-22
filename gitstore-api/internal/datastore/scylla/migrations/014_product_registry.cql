-- Shadow registry. It is not authoritative until import, dependent fencing,
-- reader cutover and CDC cutover are complete.
;
CREATE TABLE IF NOT EXISTS product_registry_by_key (
    registry_id       text,
    entry_kind        text,
    entry_key         text,
    version           bigint,
    payload           blob,
    tombstone         boolean,
    fence_generation  bigint,
    fence_owner       uuid,
    fence_phase       text,
    PRIMARY KEY ((registry_id), entry_kind, entry_key)
) WITH CLUSTERING ORDER BY (entry_kind ASC, entry_key ASC)
  AND gc_grace_seconds = 864000;
