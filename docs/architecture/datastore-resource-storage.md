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
ordinary enrollments and conflicting reservations or listing rows are retained
and reported, not automatically completed, deleted, or rewritten. Local
configuration-managed enrollment resumes using an incarnation token shared
between its authority and UID reservation. UID reservations are permanent
identity claims, not repairable projections; deletion retains them to prevent
UID reuse. Existing completed accounts remain readable after the incremental
schema upgrade. Listing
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

### Product partitions

Product envelopes reside in `products_by_key`, with the complete
`(namespace, creation_timestamp, uid)` key forming one partition.
`products_by_identity` reserves names in resource-sized partitions;
`products_by_uid` locates an envelope.

`products_by_namespace_shard` contains listing keys across 64 stable shards.
The initial ordered window from every shard is fetched in one non-paged CQL
request with a per-partition limit, rather than 64 separate requests. Shard-local
refills retain their own bounded cursors; this does not scan all Product rows.
Forward and backward pages merge ordered shards and hydrate a window of at
most 16 rows, with budgets of at most 256 projection queries and 4096 envelope
lookups. Missing or mismatched rows are skipped within those budgets. Errors
or budget exhaustion fail the page rather than returning partial success.

Both backends retain a default Product page size of 100 and enforce a maximum
of 250 in either direction before query sizing or merge allocation. Negative
sizes are rejected.

### ProductVariant partitions

ProductVariant envelopes reside in `product_variants_by_key`. The complete
`(namespace, creation_timestamp, uid)` key forms one resource-sized partition;
namespace listings are not the authority for CRUD, status or deletion.
Name, UID, SKU, combination, lifecycle and relation reservations remain
independent coordination state, not disposable listing projections.

Database-managed views provide namespace, global, parent-name, parent-UID and
pending discovery. Ordered pages use bounded shard reads and authoritative
hydration. The 64 discovery shards bound fan-out, not physical partition size:
skew, tombstones, historical growth and read amplification still require
capacity qualification.

## Authoritative CDC and durable watches

Full-image Product CDC watches `products_by_key`. Every resource transition
in a bounded multi-row CDC frame must enter the shared durable watch journal
before the source position is checkpointed.

ProductVariant watch CDC consumes `product_variants_by_key` only. Its private
automatic-repair consumer reads the same authoritative CDC log independently;
it neither consumes GraphQL journal events nor shares their checkpoints.

The pinned CDC reader's shutdown handling cancels the generation fetcher as
well as stream workers on cancellation or consumer error. This prevents a
queued-generation deadlock during reader replacement. Native and container
API builds use the same local module, with standalone race regressions for
these shutdown paths.

## Automatic repair and readiness

Scylla APIs automatically start the generic repair scheduler and private
change-feed workers during normal server startup. There is no repair-enable
setting, bootstrap marker or operator activation command. ProductVariant is
the registered family; this does not imply that every resource family has an
adapter or that every ProductVariant inconsistency can be repaired.

The scheduler performs bounded forward, reverse and claim discovery, retains
unresolved candidates, and repeats verification. Pending work is durable before
page advancement; effects must be guarded and idempotent before acknowledgement.
`repair_checkpoints_by_family` is non-expiring authoritative coordination,
separate from the watch journal. The `ProductVariant` record holds discovery,
pending work and coverage/catch-up evidence; the independently leased
`repair-cdc:ProductVariant` record holds private reader generations and cursors.
Generation pruning affects only that private record. Lease fences reject
replaced checkpoint owners, and checkpoint-version checks reject concurrent
updates; feed liveness comes from the durable frontier described below. Resource
mutations must independently check current UID, version, reservation and
lifecycle fences.

The private feed verifies table/schema identity, actual CDC retention and stream
inventory. Missing generations, expired stream positions, topology changes or
unavailable metadata invalidate coverage. Generation transitions are
conservatively reverified because surviving metadata cannot prove uninterrupted
intermediate history. Restart recovery establishes a new
read boundary before scheduling bounded verification. Fresh completion from
every inventoried stream and complete adapter verification are necessary but
not sufficient for readiness. An async feed failure also blocks local readiness
when durable invalidation is unavailable; successful invalidation resets scan
cursors and all source catch-up evidence.
Once every stream is caught up, unchanged empty polls advance durable private
cursors without rewriting family catch-up evidence. An identical private
frontier skips the checkpoint rewrite only after lease validation. New events,
invalidations and restarts still require durable work and fresh stream completion;
these optimizations do not establish or renew coverage.

Coverage evidence requires durable proof revalidated by each API replica, not
just a saved cursor, successful view build or empty backlog. Replica-local
revalidation of a still-fresh cycle preserves its shared proof and verification
timestamp; it cannot extend coverage freshness or replace a new verification
cycle.
Checkpoint leases do not fence independent data partitions, and empty-family
verification does not certify populated catalogues or a deployed multi-replica
service.

### Private feed liveness

Replicas trust ProductVariant coverage only while the private feed is provably
consuming authoritative changes. Liveness comes from the durable CDC frontier,
never from lease state: every stream in the current generation must have a
saved cursor no older than 2 minutes, the private reader must be on that
generation, and no private change may be pending. Otherwise readiness and
coverage-dependent reads fail closed with `ErrProjectionNotReady`, and API roles
that depend on this family return HTTP 503 from `/ready`.

A cursor records the CDC time its query window covered, not when its write
committed. A delayed lease renewal can revive an expired lease at the same
fence, but it cannot make the frontier fresher. A crashed holder or stalled
consumer cannot advance it either. The lease only prevents duplicate work, and
fences still reject a replaced owner's writes.

Readiness is bounded-staleness: changes older than the 2-minute bound have been
seen, newer ones may not have been. The bound covers the lease TTL, the CDC
confidence window and clock skew, and it assumes NTP-synchronized clocks. After
a holder crash, every replica reports not ready once the frontier ages past the
bound. A successor takes a higher fence and resumes from the saved cursors
within CDC retention, so no change is skipped. See
[Private Repair Feed Liveness](../implementation/043-private-repair-feed-liveness.md)
for the design rationale.

Bounded repair and private CDC workers always run, with no enablement switch.
Memdb providers and unrelated repair families are unaffected. Feed liveness
does not qualify populated recovery, production Git-service/AuthN/AuthZ
integration, sustained load or a deployed multi-replica service.

### ProductVariant writes

Scylla ProductVariant create, update, status, termination and removal each run
as one owned Namespace catalog operation: reserve the Namespace fence, freeze
the name, SKU, combination, relation-head, source-clock and translation-target
permissions, advance, reserve them, publish one CAS on `product_variants_by_key`,
then drive owned recovery to close the operation and verify the published
source. The claim tables `product_variant_names_by_key` and
`product_variant_skus_by_key` are the only name and SKU authority;
`product_variants_by_uid` remains the UID locator. SKU is optional, unique per
Namespace when present, never reserved when empty and immutable once assigned.

A writer that fails after its commit point reports success once owned recovery
proves its frozen candidate committed; one that fails earlier is aborted and
releases every guard. Once the variant's write token is revoked, recovery
recognizes that an advanced Product relation or translation clock has already
fenced the old reservation, without overwriting the newer state. Recovery of a
committed attachment briefly retries its proof if a Product writer is settling.
A writer process that dies mid-operation leaves an owned operation that API
maintenance completes or aborts; no operator action is needed.

An authored update of a resolved variant withdraws its parent resolution in
the same CAS: `status.resolved` product and selection, and the parent evidence,
are removed and True `Ready`, `ProductResolved` and `OptionsAccepted`
conditions become `Unknown` with reason `SourceUpdated`. The controller's next
parent observation re-resolves it. The first observation of an unbound variant
binds its Product owner (owned ATTACH) and then publishes status (owned
STATUS); a bound variant without a combination claim acquires a released
combination through an owned UPDATE before its status is published. Each
binding, status and removal advances the parent's relation head.

Writes require the ProductVariant projection domain generation to be
verifying; the maintenance turn establishes it and re-verifies an expired
generation in place, falling back to building only when a view regresses.
Scylla does not implement the two-phase `ProductVariantMutationStore`
(Begin/Commit/Abort); see issue #696.

### Current ProductVariant recovery limits

Verification of retained data written before the owned protocol can report
`UID_UNVERIFIED` and remain not ready; do not add isolated receipts to force
readiness. Ownerless Namespace catalog reservations left by earlier builds or
by other kinds' unowned writers are not recovered automatically; preserve them.

Repair rewrites the five `*_bucket` columns of `product_variants_by_key`
through guarded CAS and never drops or recreates a view. Native tests prove
that a null-then-restore toggle regenerates the discovery view rows, that a
view entry without a base row stays `SOURCE_MISSING` (a retained conflict that
keeps coverage not ready), that the private repair feed ignores bucket-only
base writes (so repair does not trigger itself), and that forward and reverse
scans report no false positive around the toggle's tombstones. The tombstone
check runs within `gc_grace` (10 days); behaviour after tombstone expiry is
not exercised. Such toggles still appear in the GraphQL watch journal as
events with identical before and after images.

Missing allowlisted views can be recreated and their builds checked. Existing
views containing dangling entries do not have a qualified rebuild procedure.
Direct materialized-view deletion, synthetic source writes, or an unfenced
drop/recreate are not supported recovery. Anti-entropy repair does not prove
view reconstruction. Preserve authority and coordination state and keep the
affected deployment unqualified until these gaps are resolved.

See [projection recovery](../runbooks/scylla-projection-repair.md#automatic-productvariant-recovery)
for operational signals and safe diagnosis.

## Namespace catalog fences

Catalog and parent lifecycle mutations share a non-expiring, exact-epoch
reservation in `namespace_catalog_fences_by_uid`. Coordination writes do not
produce Namespace CDC. Repository creation retains its independent Namespace
counter.

The fence row also counts the Namespace's live ProductVariants (`variants`).
Only the release of an owned ProductVariant operation changes it, in the same
LWT that frees the fence: a committed creation adds one, a committed removal
subtracts one, and every other outcome leaves it unchanged. Because the
operation holds the fence exclusively until that release, the count is exact
whenever the fence is free. Namespace deletion holds the fence and reads the
count with serial consistency, so it decides at once whether ProductVariants
remain. It does not wait for discovery views or repair coverage.

Ambiguous outcomes retain the catalog reservation. Repair requires quiescent
writers and the audited epoch and pending value; a stale repair plan cannot
clear a newer holder. See [projection repair](../runbooks/scylla-projection-repair.md)
for operational safeguards.

## Schema compatibility

The consolidated baseline includes the Namespace and Product schemas in
`002_namespace.cql` and `005_product.cql`, the resource-keyed ProductVariant
schema in `006_product_variant.cql`, and authoritative repair checkpoints in
`001_infra.cql`. Its migration history is
incompatible with the previous baseline and incremental files, even when the
effective table definitions match. Schema validation rejects incompatible
histories; it does not reset data, transfer it automatically, or rewrite the
migration ledger. A nonempty keyspace without recorded migration history is
also rejected. Preserve existing keyspaces and follow the
[upgrade guidance](../runbooks/upgrades.md#scylla-schemas-and-projections).

Binaries using the previous Product, ProductVariant or Namespace-fence schema
cannot be mixed with these writers. Bounded partitions, pagination and reader
shutdown do not by themselves establish old-schema rolling compatibility or
production capacity acceptance.
