---
paths:
  - "gitstore-api/internal/datastore/scylla/**"
  - "gitstore-api/internal/datastore/memdb/**"
---

# Scylla schema migrations (`gitstore-api/internal/datastore/scylla/migrations`)

`gocqlx/migrate` applies the embedded `*.cql` files in lexical order and records
each file's name and checksum in `gocqlx_migrate`. Startup completes an
applied-checksum preflight before applying migrations and refuses incompatible
recorded history. This does not require alpha designs to preserve old schemas
or provide compatibility, conversion, activation settings or rollout machinery.

Alpha storage may be re-baselined to fix or simplify the design, including
editing migration files and removing redundant tables. Document breaking
changes. Never silently modify an applied migration ledger, delete existing
deployment data or reset a keyspace; destructive actions require explicit
authorization. The grouped baseline below is not a requirement to preserve
every table forever.

## Baseline

The current grouped baseline contains exactly the twelve files below, defining
92 tables and 9 materialized views with no `ALTER` statements. Later schema
additions have been folded into their owning resource or infrastructure group.

This bundle is incompatible with the former applied migration history. Existing
stores are not automatically converted; do not imply otherwise.

| File                        | Contents                                                                                                                                  |
|-----------------------------|-------------------------------------------------------------------------------------------------------------------------------------------|
| `001_infra.cql`             | Shared resource watch journal (`resource_watch_clock`, `resource_watch_events`), `owner_reference_dependents`, `auth_session_revocations` |
| `002_namespace.cql`         | `namespaces_by_*`, `namespace_mappings*`                                                                                                  |
| `003_repository.cql`        | `repositories_by_*`                                                                                                                       |
| `004_category_taxonomy.cql` | `category_taxonomies_by_*`                                                                                                                |
| `005_product.cql`           | `products_by_*`                                                                                                                           |
| `006_product_variant.cql`   | `product_variants_by_*`                                                                                                                   |
| `007_collection.cql`        | `collections_by_*`                                                                                                                        |
| `008_file.cql`              | `files_by_*`                                                                                                                              |
| `009_service_account.cql`   | `service_accounts_by_*`, `service_account_assertion_replays`                                                                              |
| `010_rbac.cql`              | RBAC authority and lookup tables                                                                                                         |
| `011_translation.cql`       | Translation authority, lookup and recovery tables                                                                                        |
| `012_admission_report.cql`  | Admission reports, discovery state and supporting recovery tables                                                                        |

"One file per resource group" describes this baseline only.

## Conventions

- Tables are named `<plural resource>_by_<key>`.
- Each kind has one authoritative table holding the full resource envelope;
  the others are narrow lookup/list projections.
  - Namespace is cluster-scoped, so its authoritative table is `namespaces_by_uid`.
  - Repository's list projection `repositories_by_namespace` is partitioned by
    `(namespace, bucket)` to bound partition size, so its single authoritative
    row is `repositories_by_uid`.
  - Product uses `products_by_namespace_uid_shard`, partitioned by immutable
    `(namespace_uid, shard)`, with 64 stable UID shards and durable incarnation-
    bound name and UID claims. Listings read shard authority directly;
    `products_by_key` is a non-authoritative compatibility projection.
  - Other namespaced catalog kinds use `<plural>_by_namespace`, keyed
    `((namespace), creation_timestamp, uid)`, with `_by_uid` as a lookup.
- A watched kind enables full-image CDC
  (`cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'}`)
  on its authoritative table only, and is registered as a source in
  `catalog_cdc.go` (namespaced catalog kinds) or its own runner (Namespace,
  Repository). Watched kinds share the `resource_watch_*` journal; never add a
  per-kind journal table. Controller leases belong in their own table, not in
  `resource_watch_clock`.
- Query-first is mechanism-neutral. Evaluate materialized views, global/local
  secondary indexes and explicit query tables per access pattern, independently
  or with their dependencies. Justify consistency, ordering, fan-out, partition
  size, write amplification, memory/disk and operator cost; do not assume manual
  projections are faster or database-managed structures supply uniqueness.
- Separate rebuildable projections from authority, reservations/claims, fences,
  intents and retirement evidence. Automatic repair must use verified authority
  and conditional identity/version/fence checks, never arbitrary conflict
  resolution or a stale projection as proof that no blocker exists.
- Require zero routine operator projection maintenance. Reuse existing
  audit/repair logic behind bounded, durable automatic startup/resume, detected-
  drift and recurring verification paths, or database-managed convergence.
  Missing, stale, dangling and duplicate derived entries must recover without
  manual commands or restart rituals. Keep progress, backpressure and readiness
  observable; block unsafe reads/writes while evidence is incomplete.
- Prefer bounded pages and persisted progress/work over catalogue-sized memory
  indexes; additional disk is acceptable when it reduces memory/operational cost.
  Diagnostics and exceptional recovery tools may remain, but are not the normal
  convergence path. Preserve true authoritative conflicts and alert rather than
  silently deleting a winner or accepted data.
- Do not assume a fixed ScyllaDB version before GA. A design may select required
  database capabilities and revise the tested build; record exact build/config
  in reproducible checks. Do not claim all-version compatibility or relax
  correctness to retain an incidental development image version.
- `gocqlx/migrate` splits files on `;` and silently skips any statement that
  starts with `--`. End a comment block that precedes a statement with `;`, and
  never put `;` inside a comment line. `TestMigrationStatementsSurviveGocqlxSplitting`
  enforces this.
