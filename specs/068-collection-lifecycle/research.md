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

### Keep the physical membership design evidence-gated

**Decision**: Compare the live-scan baseline, inverted/secondary label index,
controller-maintained membership projection, and external search on the same
dataset, offered workload, topology, and correctness verifier before selecting
the production design. Record a documented selection and implement the selected
design within this feature. Live scanning is a comparison baseline only unless
it independently satisfies all required bounded evaluation and traversal
contracts.

**Rationale**: The constitution and FR-027–FR-029 require query-first
mechanism-neutral design and same-objective evidence. No current evidence
justifies a physical table, index, view, cursor encoding, or external service.

**Alternatives considered**: Prescribing a design from #480 or historical
design 035 would substitute analogy for measurements. Choosing by table count,
assumed database behavior, or a short diagnostic run would not meet the
evidence gate.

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
