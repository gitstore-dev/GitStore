---
paths:
  - "gitstore-api/internal/datastore/scylla/**"
  - "gitstore-api/internal/datastore/memdb/**"
---

# Scylla schema migrations (`gitstore-api/internal/datastore/scylla/migrations`)

`gocqlx/migrate` applies the embedded `*.cql` files in lexical order and records
each file's name and checksum in `gocqlx_migrate`. The runner refuses a keyspace
whose recorded history no longer matches.

Alpha storage may be re-baselined to fix or simplify the design, including
editing migration files and removing redundant tables, under an explicitly
reviewed baseline change. Document breaking changes and preserve existing
deployment data. Do not silently modify an applied migration ledger, delete
data or reset a keyspace; destructive actions require explicit authorization.
Do not assume retained stores can use an incompatible baseline: the runner
rejects mismatched history. The bundle below describes the current schema, not
a requirement to preserve every table forever.

## Baseline

`001`–`012` consolidate the previous per-resource baseline and its incremental
migrations into the current schema. Existing histories from that bundle are
incompatible; rolling across the rebaseline is unsupported. Preserve the old
keyspace and its data. There is no automatic data transfer across the baseline.

| File                        | Contents                                                                                                                                  |
|-----------------------------|-------------------------------------------------------------------------------------------------------------------------------------------|
| `001_infra.cql`             | Shared resource watch journal (`resource_watch_clock`, `resource_watch_events`), `owner_reference_dependents`, `auth_session_revocations`, authoritative `repair_checkpoints_by_family` |
| `002_namespace.cql`         | `namespaces_by_*`, `namespace_mappings*`                                                                                                  |
| `003_repository.cql`        | `repositories_by_*`                                                                                                                       |
| `004_category_taxonomy.cql` | `category_taxonomies_by_*`                                                                                                                |
| `005_product.cql`           | `products_by_*`                                                                                                                           |
| `006_product_variant.cql`   | Resource-keyed ProductVariant authority, discovery views, name/SKU/combination claims and relation coordination |
| `007_collection.cql`        | `collections_by_*`                                                                                                                        |
| `008_file.cql`              | `files_by_*`                                                                                                                              |
| `009_service_account.cql`   | `service_accounts_by_*`, `service_account_assertion_replays`                                                                              |
| `010_rbac.cql`              | RBAC resources, indexes and lifecycle tables                                                                                               |
| `011_translation.cql`       | Translation resources, claims and projections                                                                                              |
| `012_admission_report.cql`  | Admission reports and discovery                                                                                                            |

New schema changes follow the baseline as incremental migrations. The runner
also rejects a nonempty keyspace with no recorded migration history.
ProductVariant managed-view recovery uses a separate current-schema contract,
not migration files. Update the contract with schema changes and verify both
migrated and recreated views against Scylla.

The current alpha baseline redefines `006_product_variant.cql` around
`product_variants_by_key` and adds authoritative repair checkpoints to `001`.
Previously recorded versions of those files are incompatible; reject them
without rewriting their ledger or altering accepted data. There is no automatic
transfer, mixed-version rolling compatibility or reset procedure. A fresh
keyspace is an option for new deployments, not an automatic-repair activation
gate. Update the storage architecture and upgrade runbook with baseline changes.

## Conventions

- Tables are named `<plural resource>_by_<key>`.
- Each kind has one authoritative table holding the full resource envelope;
  the others are narrow lookup/list projections.
  - Namespace is cluster-scoped, so its authoritative table is `namespaces_by_uid`.
  - Repository's list projection `repositories_by_namespace` is partitioned by
    `(namespace, bucket)` to bound partition size, so its single authoritative
    row is `repositories_by_uid`.
  - Product uses `products_by_key`, keyed by the complete resource identity
    `((namespace, creation_timestamp, uid))`, with resource-sized name
    reservations and thin 64-shard namespace listings.
  - ProductVariant uses `product_variants_by_key`, keyed by
    `((namespace, creation_timestamp, uid))`, as the authoritative resource
    envelope and CDC source. Ordinary Scylla mutations remain gated with
    `ErrProjectionNotReady` until the owned writer protocol is complete;
    individual recovery primitives do not qualify usable CRUD.
    Namespace/global/parent/pending discovery uses managed
    views; claims, relation heads, fences and retirement proof remain separate
    coordination authority. The 64 discovery shards bound fan-out, not physical
    partition growth.
  - Other namespaced catalog kinds use `<plural>_by_namespace`, keyed
    `((namespace), creation_timestamp, uid)`, with `_by_uid` as a lookup.
- A watched kind enables full-image CDC
  (`cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'}`)
  on its authoritative table only, and is registered as a source in
  `catalog_cdc.go` (namespaced catalog kinds) or its own runner (Namespace,
  Repository). Watched kinds share the `resource_watch_*` journal; never add a
  per-kind journal table. Controller leases belong in their own table, not in
  `resource_watch_clock`.
- Private automatic-repair CDC independently consumes authority, not GraphQL
  journal events/checkpoints. Generic and private-source progress belongs in
  non-expiring `repair_checkpoints_by_family`, with leases/fences and checkpoint
  CAS; it must not become a derived projection requiring its own repair.
  Keep root family scan/coverage/source evidence separate from the independently
  leased private CDC family record; generation pruning may clear only private
  reader cursors, never root pending work or catch-up inventory.
  Startup is automatic without a feature flag or provenance marker. Gaps reset
  scan and all-stream catch-up evidence; saved progress and view builds cannot
  certify coverage without current adapter proofs.
  Private-feed liveness is proven from the fenced, content-timestamped stream
  cursors in the private record (bounded lag, matching generation, no pending
  changes), never from lease holder/fence/expiry: the renewal CAS can revive an
  expired lease at the same fence. Do not add schema or lease mechanics to
  infer liveness. Repair/CDC continue without an activation switch.
  Empty-family startup checks do not prove crash-safe liveness.
- Missing allowlisted ProductVariant views may be recreated and checked, but
  do not claim recovery of existing dangling-corrupt views without an exclusive
  DDL/serving protocol and fresh post-build CDC/scan proof. Direct view deletion,
  synthetic source writes and uncoordinated drop/recreate are not safe substitutes.
  Populated UID-birth/claim qualification of retained data remains incomplete:
  never weaken authority proof or add isolated receipts around a writer to
  force readiness. ProductVariant name/SKU locators are the owned claim tables;
  do not reintroduce unowned `product_variants_by_name`/`_by_sku` tables.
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
