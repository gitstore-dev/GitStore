# Datastore Resource Envelopes and Projections

[Storage groups](../storage-groups/README.md) describe where desired state,
runtime records, and payloads belong. This page describes how the datastore
represents resource envelopes and serves indexed reads.

## Authoritative envelopes

Namespace and Repository authoritative UID rows persist the complete applicable
author and system state, including raw Markdown body content. GraphQL Relay
`id` values are encoded API-boundary identifiers; datastore identity is the
resource `uid`.

Canonical datastore naming is consistent across resource kinds:

- `uid` is the resource's stable identity.
- `repository_id` references a Repository UID.
- `namespace` is the immutable Namespace name, never its UUID.
- `owner_references` contains canonical JSON.

Namespace omits parent `namespace` and `repository_id`. Direct lookups and
connection reads return the same Namespace and Repository body unchanged.
Desired-state changes advance `generation` according to each resource's
contract; status-only changes do not. Repository labels, annotations and
provenance updates advance only `resourceVersion`.

## Query projections and pagination

Namespace name lookups, Repository path mappings, and monthly listing buckets
are narrow projections containing the keys needed for an access pattern.
They hydrate the authoritative row before returning a resource. Repair
restores projections from that row without overwriting its body, desired state,
audit fields, or status.

Namespace and Repository connections use bounded keyset pagination over monthly
projections and hydrate only the requested page. They do not expose
`totalCount`: exact counting would require an unbounded historical scan.
Fetch-all-then-sort is not the pagination model.

ServiceAccount maintenance scans name authority using bounded pages and a
persisted, namespaced discovery state in the existing
`admission_discovery_states_by_id` table; this requires no schema migration.
Page bounds limit per-turn logical work, not the physical cost of Scylla's
underlying scan. For completed, non-deleting accounts with a matching UID
reservation, maintenance restores only a missing listing row. Incomplete
enrollments and stale or conflicting reservations or listing rows are retained
and reported, not automatically completed, deleted, or rewritten. Listing
reads validate the reservation and completed authority, so a delayed restore
after deletion does not become visible. This limited repair does not resolve
all ServiceAccount enrollment or projection inconsistencies.

Only a positively classified invalid nonempty paging continuation may reset
discovery to the first page after a failed read; timeouts and ambiguous or
unknown read failures retain progress. When a reset is applied and progress is
saved with an error, the worker logs
`ServiceAccount projection maintenance reset cursor; restarting discovery from the first page`.
Repeated warnings make repeated rewinds visible; investigate them for discovery
starvation.
Ordinary errors use `ServiceAccount projection maintenance failed; retrying`.

For initial alpha activation, coordinate the supporting API version across all
replicas, retain existing Scylla data, and fix forward without resetting or
manually editing discovery state.

Scylla periodically reconciles the Namespace listing buckets from committed
Namespace authority, using persisted bounded progress. It also repeatedly scans
RBAC tier authority to resume pending index repairs and restore missing UID and
role-binding lookups after completed repairs. Separate bounded passes discover
stale, dangling, malformed and conflicting lookup entries. These entries are
preserved and reported: permanent retirement markers could fence a concurrent
or future writer reusing the UID. A completed cycle means each of the three
tables was traversed, not that the data is ready or free of findings. These
workers do not certify every projection or replace
the safeguards for other resource families.

Repair does not reactivate role-index tombstones. Checking authority, the UID
lookup and tier before an `IF deleted=true` update cannot fence that update:
one repair can pause before the conditional write, another can complete the
pending repair, and a writer can remove the binding and retire its indexes
before the paused update revives the tombstone. A subsequent tier check is too
late; authority and the derived index are in separate partitions. A role
transition from R1 to R2 and back to R1 is a hypothetical ambiguity, not a
currently supported in-place `roleRef` change.

Safe future reactivation would require durable binding identity or incarnation
and a monotonic fence checked atomically with every destination mutation,
advanced or invalidated before authority transitions. It must also recover
uncertain writes, handle global UID conflicts, retire old writers in a
coordinated deployment and validate retained data. These are requirements,
not a description of a currently supported repair protocol.

Activate the RBAC repair changes as a coordinated API upgrade: stop older API
writers before starting the new version. Retain the existing data and use a
fix-forward upgrade if recovery is needed; mixed old and new RBAC writers are
not supported.

Translation projection recovery also runs bounded, recurring turns. It discovers
namespace lifetimes from both source and index records, including records
whose Namespace is no longer present, and preserves uncertain authority.
Target material verification runs for committed Namespaces under a coverage
epoch; consumers must recheck that epoch. Index traversal itself is not a
readiness or complete-coverage proof.

### Development Category traversal

The memdb development provider serves Category descendant connections and
`children` from a single authoritative transaction snapshot per request,
including the returned envelopes. It does not rely on ancestor projection
completeness or perform separate hydration reads. Descendants follow the stored
controller-resolved paths, ordered by relative depth and name; unreconciled
categories are omitted. Pages and direct children are capped at 100.
Unknown ancestor names return an empty connection, even when descendants
retain paths from a deleted ancestor.

Each page takes a fresh snapshot: closure cursors define an exclusive position,
not a snapshot held across requests. Concurrent moves can therefore change
membership between pages. The development implementation scans the complete
namespace, checks cancellation, and retains only a bounded candidate window.
Instrumentation forwards this explicit capability only when supplied by the
provider. Providers without it, including Scylla, continue returning
`CATEGORY_DESCENDANTS_UNAVAILABLE`.

Scylla Category creation retains name and UID reservations when an authority
write may have committed but the operation fails. It does not roll back authority or
owner-reference effects that could race delayed writes. This is fail-closed
retention, not automatic recovery or a completeness guarantee; other Category
writers do not participate in the namespace mutation fence.

### Product partitions

Product envelopes reside in `products_by_namespace_uid_shard`, partitioned by
immutable `(namespace_uid, shard)` and ordered by creation timestamp and UID.
`products_by_key` is a non-authoritative compatibility projection: it is written
only after the authoritative shard mutation succeeds. Point reads resolve the
current Namespace UID and do not use that projection to establish authority.
Name and UID lookups use durable incarnation-bound Product claims, then hydrate
the shard authority; legacy lookup projections are not proof of existence.
UID claims retain the frozen identity and version of the initial compatibility
write. Recovery can recognize that exact delayed birth write; claims without
this evidence cannot authorize replacing an older projection.

Completed Product deletes release their claims before releasing shard authority.
Recovery removes an unleased original delete intent only when the released UID
claim, released or newer name claim, and matching Product retirement evidence
prove completion and the shard fences its writer. Missing, foreign or leased
evidence remains fail-closed.

Scylla-backed Product listing remains closed while the registry-authority
listing path is qualified. That path reads retained authority entries in
`product_registry_by_key`, not its derived live-listing entries. The registry
uses one physical partition; Namespace UID and shard prefixes bound listing
ranges. Completed import and source-barrier evidence, Namespace binding and
lifecycle fences, and namespace-local intent markers are checked around each
page. Returned Products still require global UID uniqueness and matching
canonical and target state. This does not enable Product mutation admission
or watches. Unrelated admin operations remain available; retained data is not
purged to establish readiness.

Completed source-barrier cleanup is accepted only with retained verification
that all shards were closed and proof that its grant was released. A newer
grant owned by another Namespace does not invalidate that old release proof.
Pending catalog work for unrelated resource kinds is not a Product listing
blocker; Namespace retirement ownership and Product-specific evidence are.

Recovery metrics sample at most 32 entries from one shard per turn. Sampled
pending counts and oldest known ages are not global queue depth or oldest age;
retry counts identify sampled intents with at least one attempt.

The registry listing path merges 64 stable UID-shard ranges using bounded
queries and hydration. Retained deletion tombstones count toward physical
scan budgets and refill positions, but never appear as Product edges.
Forward and backward API cursors still refer to live returned Products;
deleted client boundaries retain the existing inclusive-bound behavior.
Missing or pending materialization, identity mismatches and scan-budget
exhaustion fail the whole page. A tombstone-only budget-exhausted scan is not
reported as an empty successful page or a new physical continuation cursor.
Instead, bounded turns persist tombstone-only interval checkpoints in the
registry's existing progress entries. Retrying the same request resumes those
intervals, including from another API process. No live Product is skipped:
mixed batches are rediscovered normally, and namespace mutation revisions,
lifecycle fences or baseline changes invalidate the relevant checkpoints.
Namespace identity is pinned by UID and birth timestamp, not resource version,
so unrelated Namespace metadata changes do not discard scan progress.
For a stable Namespace, repeated bounded turns can therefore traverse long
retained tombstone prefixes without deleting data or changing API cursors.
Checkpoints are a renewable one-hour cache: each resumed checkpoint renews
its expiry, while abandoned cursor windows and old revisions expire
automatically. Concurrent readers reread conditional conflicts and retry
within the lookup budget, retaining the furthest proven interval rather than
overwriting newer progress. Updates compare the observed payload as well as
its version, so expiration and version reuse cannot replace a newer proof.
Expiry only forgets scan work; it cannot prove a page complete.
The TTL applies only to scan progress entries, never Product authority,
claims, mutation receipts or the registry guard.
Each turn limits authority range queries to 256 and combined checkpoint and
hydration lookups to 4096. Public listing remains closed pending complete
lifecycle, isolation and production qualification.

Both backends retain a default Product page size of 100 and enforce a maximum
of 250 in either direction before query sizing or merge allocation. Negative
sizes are rejected.

## Product CDC and durable watches

Full-image Product CDC watches `products_by_namespace_uid_shard`; canonical
projection writes do not publish events. Every resource transition
in a bounded multi-row CDC frame must enter the shared durable watch journal
before the source position is checkpointed. Product readiness also requires a
current Product-specific read frontier in the active journal epoch; a fresh
bookmark from another source is not sufficient.

The pinned CDC reader's shutdown handling cancels the generation fetcher as
well as stream workers on cancellation or consumer error. This prevents a
queued-generation deadlock during reader replacement. Native and container
API builds use the same local module, with standalone race regressions for
these shutdown paths.

## Namespace catalog fences

Catalog and parent lifecycle mutations share a non-expiring, exact-epoch
reservation in `namespace_catalog_fences_by_uid`. Coordination writes do not
produce Namespace CDC. Repository creation retains its independent Namespace
counter.

Product mutations instead hold an operation-specific shard fence. A
same-table, same-partition conditional batch checks the captured static fence
generation and operation together with the Product row's resource version.
Namespace retirement advances and retires these fences before the Namespace
identity can be replaced. The generic catalog reservation remains
non-expiring for other resource kinds; expiring it alone cannot fence their
cross-partition writers.

Completed Namespace retirements retain one permanent closure record per
operation. These records let recovery safely remove arbitrarily delayed
retirement markers; they must not be purged while the keyspace remains active.

Ambiguous outcomes retain the catalog reservation. Repair requires quiescent
writers and the audited epoch and pending value; a stale repair plan cannot
clear a newer holder. See [projection repair](../runbooks/scylla-projection-repair.md)
for operational safeguards.

## Schema compatibility

The Scylla schema is a grouped fresh-keyspace baseline: `001_infra.cql`,
`002_namespace.cql`, `003_repository.cql`, `004_category_taxonomy.cql`,
`005_product.cql`, `006_product_variant.cql`, `007_collection.cql`,
`008_file.cql`, `009_service_account.cql`, `010_rbac.cql`,
`011_translation.cql` and `012_admission_report.cql`. These twelve files
define 92 tables and 9 materialized views without `ALTER` statements. Resource
and infrastructure groups include their later schema additions.
The incremental `013_category_product_fences.cql` adds separate forward
and reverse per-lifetime guard tables and a Product target registry. The
scope token is the immutable Product UID claim birth identity, not a later
mutation or claim generation. Guard retirement requires permanent rows and
conditional writers that never reopen `RETIRED` rows; the schema alone does
not enforce that protocol. Reverse guards also retain retired placeholders
permanently to reject delayed inserts and updates. The registry's current desired
category set bounds ordinary replacement work, while retirement of permanent
targets requires paged progress.

Product authority targets one unversioned `gitstore` schema baseline. There
are no supported `gitstore_v1`, `gitstore_v2`, or `gitstore_v3` keyspace
generations or prior-alpha compatibility window. Explicit keyspace overrides
select another configured keyspace; a different name does not imply a
compatible schema.

The API automatically validates applied migration history, applies compatible
pending migrations when enabled, validates the current Product schema, and
records the active protocol marker. The marker is not a data-readiness
certificate. Existing rows are not deleted, copied, or rewritten during
activation. Scylla's public Product listing path remains hard-closed and
returns a retryable not-ready result; marker creation does not enable listing.
Product mutations have a separate admission gate, so activation alone does not
establish their availability. Incompatible migration history, schema, or
activation markers prevent startup. Bounded partitions, pagination, and reader
shutdown do not establish compatibility or production capacity acceptance.
