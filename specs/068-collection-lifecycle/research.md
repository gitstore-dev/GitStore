# Research: Collection Lifecycle

**Date**: 2026-12-10
**Feature**: [spec.md](spec.md)

This research resolves planning unknowns from the current implementation and
the updated constitution. The physical membership design remains an explicit
measurement gate, not an unresolved spec choice or a preselected technology.

## Decisions

### Separate Git acceptance, admission, and evaluation

**Decision**: Treat the Git service hook's `Accept` response as evidence that
the asynchronous admission callback was launched, not that API admission
completed. The callback is not joined, but may complete before or after the
hook returns. GraphQL mutations have a different contract: return after their
own revision is admitted, expose current lifecycle state, and do not wait for
membership evaluation.

**Rationale**: Git push admission is asynchronous and later failures must be
observable against the committed revision. GraphQL must not claim another
writer's revision or confuse admission with controller convergence.

**Alternatives considered**: Waiting for all evaluation before GraphQL returns
would couple authoring latency to unbounded catalog work and contradict FR-006.
Treating hook acceptance as admission success would hide post-commit rejection.

### Align GraphQL with the authored Collection contract

**Decision**: Add typed Collection authoring and mutation contracts consistent
with the frontmatter contract, including Product-only `spec.targetRef` in input,
read, and observation surfaces. Preserve it across GraphQL updates. This is a
typed API gap; current evidence does not show that datastore persistence drops
the marshaled authored spec.

**Rationale**: Existing GraphQL output/conversion omits `targetRef` and
Collection is currently read-only in the schema. Planning must close that
surface gap without introducing manual single-Product membership.

Model `targetRef` as a Resource-type descriptor with only `apiVersion` and
`kind`, not as an object reference. `CatalogObjectReference` is unsuitable
because its required `name` identifies an individual Resource. The existing
JSON schema's instance-reference fields and manual-membership semantics are
incorrect and must be replaced, not supported through a compatibility layer.
The descriptor may coexist with `selector`; omission continues to imply
Product.

**Alternatives considered**: Silently omitting the field on reads/updates is
not safe. Broadening `targetRef` to arbitrary kinds or using it for explicit
membership conflicts with FR-003 and FR-008.

### Reuse durable observation and controller mechanisms selectively

**Decision**: Extend the existing shared durable watch-journal and generic
controller/list-watch/checkpoint patterns. Product input observation must
include labels and relevant identity/version/deletion facts. Reuse Category's
bounded projection, readiness, repair, and paging patterns only where their
contracts fit.

**Rationale**: Product observation is already durable and paged, and Category
products demonstrate useful bounded projection practices. The existing typed
Product observation lacks labels, Collection has only metadata observation,
and Category hierarchy-derived relationships do not solve arbitrary,
negative-predicate selector fan-out or evaluation-pinned snapshots.

**Alternatives considered**: A per-kind watch journal duplicates established
durability machinery. Copying Category's index wholesale would assume a
bounded hierarchy relationship where selector matches may fan out across many
Collections.

### Serve membership from a controller-owned versioned membership table

**Decision** (selected after review of [storage-decision.md](storage-decision.md)):
the Collection reconciler owns a derived, versioned membership read model in
Scylla; `status.resolved.memberCount` stays the count. Routine counts and pages
never run live selector scans. Live scan is the rejected baseline; an in-memory
inverted index and external search were not selected.

- **Access patterns**: (1) count: `status.resolved.memberCount` at the published
  evaluation; (2) forward/backward pages of at most 250 Products for one
  Collection pinned to one published evaluation, ordered by Product UID
  (identity). No reverse "Collections containing Product X" lookup is needed
  (no Product ownership through membership).
- **Shape**: rows keyed `(collection_uid, bucket, product_uid)` where `bucket`
  is a fixed prefix of the Product UID (256 buckets), so partitions stay
  bounded (about members/256) and traversal order is `(bucket, uid)`. Each row
  carries `since` and `until` evaluation numbers; a traversal pinned to
  evaluation E reads rows with `since <= E` and `until` unset or `> E`.
  Removed rows are rewritten with `until` and a TTL equal to the cursor
  retention window plus margin, so retention needs no sweep.
- **Derivation owner**: only the Collection reconciler derives membership, from
  the controller's durable Product projection. It writes batches through a
  bounded controller-only API mutation (the controller never opens Scylla), then
  publishes the evaluation number and count with the guarded status write. The
  API never derives and resolvers never scan.
- **Publication and interruption**: evaluation numbers are allocated by status
  CAS and rows carry that number, so rows of an unpublished attempt are
  invisible to readers (they pin only published numbers). The next attempt
  starts from the published state: `applyCollectionMembership` rolls back the
  rows of unpublished earlier attempts (delete `since`, reopen `until`, both
  strictly between the published evaluation and the new attempt) in bounded
  steps, and publication is refused until the rollback is complete.
- **Boundedness**: bucketed partitions; bounded batch size and work per
  reconcile; removed rows expire by TTL; the existing durable checkpointed
  scheduling is reused. Fan-out from a Product label change must target only
  Collections whose selector mentions an affected label key (a controller-local
  label-key index) instead of every Collection in the namespace.
- **Authorization**: complete-membership authorization is checked before count
  or page selection (the existing T031 rule); rows hold UIDs only and carry no
  visibility, so a cursor binds the evaluation, ordering position and
  authorized scope and fails closed on change.
- **Automatic drift recovery**: the table is derived, never authority. Startup,
  resume, detected drift and a recurring bounded sweep recompute expected
  membership and converge the table. Loss of the table is rebuilt from
  evaluation 1. There is no `gitctl` audit or repair obligation and no
  operator step.
- **Migration/activation**: one new incremental migration adds the table; no
  applied migration is edited. No retained authoritative data is converted:
  membership is derived, so the table starts empty and the reconciler backfills
  it automatically. Activation uses the alpha coordinated maintenance window
  and fix-forward recovery; no rolling-compatibility claim.

**Rationale**: the evidence shows the live scan is quadratic (58.6 s average per
5,000-Product traversal) and cannot satisfy bounded evaluation or pinned
traversal, while a stored, versioned membership gives indexed bounded pages and
pinned continuations with count and pages from one evaluation. The controller
already owns asynchronous derivation and per-mutation freshness was 1.5-4 s.
This design needs no second consistency plane and applies the caller's
authorization in the API.

**Not selected**: the in-memory inverted index (not durable, no recovery);
external search (fast, but adds a second consistency/authorization plane and an
operational dependency, with consistency lag unmeasured). External search is
to be revisited if GitStore later needs product search, query syntax or
recommendations, which could share the index (noted on #471, #601, #37, #284,
#272 and #29).

**Known risks carried into delivery**: write amplification, TTL tombstones,
storage growth and bulk-load catch-up (201-351 s at 5,000 Products) were not
measured at scale; F must report rows written per Product mutation and per
evaluation, and the Q slice must qualify them. Ordering by Product UID narrows
the contract's "creation-time/identity ordering" to identity; time-bucketed
partitions would be unbounded under bulk import, so G1 updates that wording.
This adds one Scylla table, which must stay self-converging (#605/#683: no
repair-dependent table and no `gitctl` obligation) and must not touch the
Collection locator tables.

**Alternatives considered**: live scan (disqualified); inverted index durable
table (per-label-pair postings: higher write amplification per Product
mutation, joins at read time); Scylla secondary index on label maps (not
evidenced); external search (deferred).

### Preserve state and automatic repair across migration

**Decision**: For Scylla changes, plan retained-data conversion or explicitly
approved fresh-keyspace activation, verification, and recovery. Keep already
applied migration history immutable absent explicit checksum-change approval.
Require durable, bounded automatic projection convergence at startup/resume,
detected drift, and recurring verification; manual audit/repair remains
diagnostic or exceptional recovery only.

**Rationale**: The migration rule and constitution prohibit silent data reset,
checksum edits, manual-only recovery, and treating unverified projections as
authority. Alpha re-baselining is allowed only with an explicit retained-state
contract.

**Alternatives considered**: Rewriting applied migrations, implicitly reseeding
a keyspace, or making operators run a repair command as normal activation are
not acceptable.

### Fence Collection finalization against concurrent dependent attachment

**Decision**: Use foreground, finalizer-governed deletion and an equivalent
shared concurrency fence for blocking-dependent attachment and final removal.
Termination rejects new attachments and drains/rejects in-flight attachments
before the final blocker check, or a stronger equivalent protects both sides.
Do not add a global lease/fencing framework as a prerequisite.

**Rationale**: A separate dependent read followed by unfenced final removal
cannot establish that no blocker attached between the two operations. Existing
Variant relation-reservation patterns provide relevant scoped precedent, but do
not prove Collection safety by themselves.

**Alternatives considered**: Background/orphan deletion is explicitly out of
scope. A global controller-lease system is not required by this feature and
would expand beyond the demonstrated invariant.

### Separate implementation readiness from production qualification

**Decision**: Require focused changed-risk tests and the normal default
`make pr-ready` for implementation delivery. Require deployed multi-replica,
capacity, soak, and chaos evidence before the corresponding production claims.
Use coordinated unreleased-alpha activation with retained state and fix-forward
recovery; do not claim rolling compatibility or downgrade support without
evidence.

**Rationale**: This preserves correctness gates without making a full production
rehearsal a prerequisite of each implementation PR.

**Alternatives considered**: Treating the capacity runner's implementation as
proof of production capacity, or requiring a full deployed mixed-version
rehearsal for every PR, conflicts with the constitution's qualification split.

## ADR disposition

- ADR 0007 is Proposed and contains conflicting live-scan, snapshot, mutation,
  and deletion statements. Reconcile it and update its status plus the ADR
  index in the implementing delivery when the core materialization decision
  takes effect.
- ADR 0017 is Accepted; materialized aggregates belong in asynchronously
  maintained `status.resolved`, not live GraphQL resolver queries.
- ADR 0018 remains Proposed. Collection must implement its own demonstrated
  attachment/removal fence; do not claim or require platform-wide leases.

## Evidence sources

- `specs/068-collection-lifecycle/spec.md` (FR-006, FR-009–FR-020, FR-027–FR-033; PR-001–PR-007)
- `specs/AGENTS.md` and `.specify/memory/constitution.md`
- `.claude/rules/scylla-migrations.md`
- `gitstore-git-service/src/git/hooks/admission_handler.rs`
- `shared/schemas/admin/collection.graphqls`
- `gitstore-api/internal/admin/graph/resolver/converters.go`
- `gitstore-controller-manager/internal/listwatch/graphql_listwatcher.go`
- `gitstore-controller-manager/internal/categorytaxonomy/products.go`
- `gitstore-api/internal/datastore/scylla/category_product_index.go`
- `gitstore-api/internal/datastore/product_variant_relations.go`
- `docs/ADRs/0007-collection-lifecycle.md`, `docs/ADRs/0017-aggregate-fields-via-async-materialization.md`, `docs/ADRs/0018-controller-ownership-concurrency-and-fencing.md`, and `docs/ADRs/README.md`
