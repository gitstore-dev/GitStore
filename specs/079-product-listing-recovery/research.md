# Research: Safe Product Listing Recovery

## Decision Summary

Use the ordered Product authority records as the Product namespace listing source; do not retain a second application-maintained Product listing projection. Key every new Product by immutable Namespace UID and one of the existing 64 stable UID shards, with creation timestamp and Product UID as the ordered clustering key. Co-locate a static per-shard lifecycle fence with those rows and condition each Product authority mutation on that fence.

Keep Product name and UID claims as durable identity authority, not rebuildable caches. Make multi-table mutations recoverable through durable, idempotent mutation intents with generation/operation tokens. An automatic bounded worker resumes incomplete intents and cleans dependent lookup state. A claim is never recreated merely because an authority scan did not find it; only a matching durable intent can authorize a claim transition.

Use one unversioned Scylla schema baseline with the active keyspace default `gitstore`. There are no supported versioned keyspace generations or prior-alpha compatibility paths. Preserve existing data and fail closed on incompatible migration history rather than silently rewriting it.

## Historical Pre-Redesign Data Flow and Failure

Before this redesign, the Scylla Product baseline in `gitstore-api/internal/datastore/scylla/migrations/005_product.cql` stored the full Product in `products_by_key`, keyed by `(namespace, creation_timestamp, uid)`. It separately stored name and UID reservations in `products_by_identity` and `products_by_uid`, and ordered keys in `products_by_namespace_shard`. The following failure analysis describes that prior schema, not the grouped unversioned baseline.

`CreateProduct` in `scylla/backend.go` reserves name and UID, writes the listing row, then writes Product authority. `UpdateProduct` writes authority and then converges the name, UID, and listing rows. `UpdateProductStatus` mutates authority; deletion retires authority before deleting listing and releasing claims. `GetProduct`, `GetProductByName`, and `ListProducts` traverse the UID claim, name claim, and listing table respectively before reading Product authority. `catalog_cdc.go` publishes Product watch events from `products_by_key`.

`mutationExecutor` in `scylla/recovery.go` holds completed steps in process memory and compensates or returns repair-required errors. It is not a durable restart queue. A service restart can therefore leave cross-partition work incomplete for the CLI audit/repair path. Namespace deletion in `backend.go` checks selected child kinds, deletes namespace authority, then cleans namespace indexes; it does not prove a complete Product inventory.

## Access-Pattern Decisions

### Ordered namespace listing

**Decision:** Product rows are the ordered authority, not a separate listing entry. Use a partition key composed of `(namespace_uid, shard)` and order by immutable `(creation_timestamp, uid)`. Preserve the existing fixed 64-way shard fan-out and bounded merge pagination. Store the complete Product envelope in the same row used by `GetProduct` and the CDC source.

**Rationale:** List completeness no longer depends on a second Product write, repair fence, or projection rebuild. Namespace UID prevents same-name recreation from reading an older incarnation. Every authority writer can share the same per-partition lifecycle condition. The 64-way merge remains bounded by configured page and per-shard limits.

**Alternatives considered:**

- **Keep `products_by_namespace_shard` as a derived table:** rejected because create, update, and delete currently mutate authority and listing in separate partitions and require conflict-safe repair.
- **ScyllaDB materialized view:** viable for query shaping, but still a separate view. The 2026.1 CQL reference limits a view key to all base-table key columns plus at most one non-key column, and `synchronous_updates` defaults to false. A packed namespace-UID/shard key might fit, but the exact ordered pagination, view-build readiness, failure convergence, and deployed-build behavior have not been qualified. It is not simpler than making the queried row authoritative.
- **Secondary index/SAI:** not selected for the exact bounded, ordered, 64-shard keyset contract; a predicate index alone does not establish that query contract.

### Product lookup and uniqueness

**Decision:** Keep name and UID claims separate because the list authority key does not support both point-lookups. Treat those rows as identity claims with owner UID, Namespace UID, immutable creation identity, monotonically advanced claim generation, operation token, and explicit pending/active/retired states. Readers validate a claim against the authority row and token, failing closed on mismatch.

**Rationale:** `products_by_identity` and `products_by_uid` reserve uniqueness; they cannot be rebuilt from a partial scan without risking a false reservation or overwriting an in-flight create. Persist the mutation intent before claim/authority changes, then make every step idempotent and conditional on its observed generation. Recovery resumes only that intent. Retired claim generations prevent delayed retries from replacing newer ownership; claim keys include Namespace UID so old claims cannot attach to a recreated namespace.

### Writer and Namespace lifecycle coordination

**Decision:** Store an ACTIVE/RETIRED static fence in each `(namespace_uid, shard)` Product authority partition. Product create, update, status, delete, translation/parent-status, and recovery writes must be conditional LWTs in that partition and include the active fence. Namespace creation initializes all fixed shards before publishing the Namespace as active. Deletion marks the Namespace terminating, retires each shard resumably, drains/cleans Product state and dependent indexes, then releases the name.

**Rationale:** This serializes a Product mutation against retirement within one partition. Partial retirement is safe because the Namespace remains terminating and readers fail closed; an operation that wins before a shard fence is included in cleanup, while a later operation fails its condition. A recreated Namespace receives a new UID and never reads old partitions. Cross-table index writes must be UID-scoped, validated against current authority by consumers, and automatically garbage-collected; they are not proof that the listing is complete.

### Durable mutation recovery

**Decision:** Replace process-local-only compensation as the recovery authority with persisted Product mutation intents, bounded sharded discovery, retry ownership/leases or duplicate-safe CAS execution, and automatic startup/resume plus recurring verification. Delete/unpublish a pending intent only after all claim and authority transitions are confirmed. Surface pending age, retries, conflict, and incomplete readiness.

**Rationale:** Existing `mutationExecutor.execute` and `executeUpdate` do not persist progress. `repair.go` can inform reusable actions and diagnostics but must not be a manual-only recovery path. Uncertain claim or authority outcomes require readback and retry; no winner is selected from conflicting data.

## ScyllaDB Capability Evidence

ScyllaDB 2026.1 documentation states that `IF` conditional statements have linearizable semantics, conditional batches execute atomically, and a regular-row condition may evaluate static-row cells in the same partition:

- [Lightweight Transactions](https://docs.scylladb.com/manual/branch-2026.1/features/lwt.md)
- [BATCH](https://docs.scylladb.com/manual/branch-2026.1/cql/dml/batch.md)

The BATCH reference explicitly limits atomicity/isolation to operations belonging to the same partition. The materialized-view references document server-maintained views, the one-additional-key-column constraint, and `synchronous_updates=false` by default:

- [Materialized Views](https://docs.scylladb.com/manual/branch-2026.1/features/materialized-views.md)
- [CQL Materialized View Reference](https://docs.scylladb.com/manual/branch-2026.1/cql/mv.md)

These are documentation guarantees, not qualification of GitStore's proposed schema. Before implementing production behavior, tests must run against and record the exact ScyllaDB build and verify static-row LWT conditions, duplicate/late acknowledgements, full-image CDC, keyset paging, and crash recovery.

## Unversioned Alpha Baseline and Activation Gap

`ScyllaConfig.Keyspace` is the active keyspace and defaults to the unversioned name `gitstore`. No `gitstore_v1`, `gitstore_v2`, or `gitstore_v3` keyspace generations exist as supported history. Explicit overrides select another configured keyspace; they do not imply schema compatibility. The grouped effective bundle in `plan.md` folds Product authority into `005_product.cql`; it is not a future incremental migration.

Startup completes the applied-checksum preflight before migration application and rejects incompatible migration history before schema writes. After current schema validation, it records the active protocol marker automatically. This is not an in-place conversion or prior-version compatibility path. Existing rows remain in place, and the marker does not establish Product data readiness; identity, coverage, and freshness proofs continue to gate Product reads and mutations.

## Deferred Qualification

- Record the exact ScyllaDB image/build and test configuration; do not promise compatibility with every pre-GA release.
- Reuse the retained 5,000,000-Product dataset asset and `product/lifecycle` setup where suitable. That existing profile checks cross-replica create/read/delete behavior but does not measure sustained paginated listing; add only the smallest justified listing scenario and correctness verifier.
- Production multi-replica, sustained-load, chaos, and deployment activation evidence remain separate production gates, not prerequisites for alpha PR readiness.
