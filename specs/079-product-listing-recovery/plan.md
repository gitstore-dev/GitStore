# Implementation Plan: Safe Product Listing Recovery

**Branch**: `619-product-listing-recovery` | **Date**: 2026-12-10 | **Spec**: [spec.md](spec.md)
**Input**: User-approved architecture-wide redesign in `specs/079-product-listing-recovery/spec.md`

## Summary

Make Product listing read the full Product authority rows directly, ordered by immutable creation timestamp and UID within the existing 64 UID shards. Bind every Product and lookup claim to an immutable Namespace UID. Persist mutation intents and claim generations so cross-partition identity work resumes automatically after failure. Use the single unversioned `gitstore` schema baseline; do not define versioned keyspace generations or prior-alpha compatibility.

## Technical Context

**Language/Version**: Go 1.26 (API and controller modules; verify exact module/container versions during implementation)  
**Primary Dependencies**: Existing gocql/gocqlx, Scylla CDC, GraphQL and shared watch-journal components; no new dependency expected  
**Storage**: ScyllaDB for production-capable API state; MemDB for development and datastore contracts  
**Storage Access/Recovery**: Full Product authority is partitioned by immutable Namespace UID and fixed shard, ordered by creation timestamp and UID. Name/UID uniqueness claims remain distinct authority and use operation/generation tokens. A durable, bounded recovery worker resumes intents; Product listing itself has no separately repaired projection. Materialized views are not selected without evidence that build/readiness and failure convergence satisfy the same contract. Record and test the exact ScyllaDB build; no pre-GA version is assumed immutable.
**Testing**: Go datastore contracts, API/controller tests, isolated Scylla LWT/CDC integration and failure injection; full default `make pr-ready`  
**Target Platform**: Linux server deployments; local development on supported Go platforms  
**Project Type**: Multi-module Go API/controller service with ScyllaDB datastore  
**Performance Goals**: At 5,000,000 Products and two API replicas, target 20 paginated list requests/second for 30 minutes at page size 250, p95 ≤1s, p99 ≤3s, and internal error rate <0.1%, with zero omissions, duplicates, or cross-namespace results. Recover 1,000 pending mutation intents within 5 minutes after the datastore is healthy. These are alpha capacity targets to verify, not production qualification claims.  
**Constraints**: Bounded 64-shard pagination and work queues; no whole-catalog memory rebuild; fail closed on identity uncertainty; do not automatically delete or rewrite existing data
**Scale/Scope**: Product namespace listing, lookup claims, mutation recovery, Namespace lifecycle fencing, Product watch/CDC and affected dependent writers; no Git-service change
**Deployment/Provider Scope**: Production-capable Scylla API and controller list/watch path; MemDB remains development/test only, with shared ordering/pagination contracts but no distributed-state obligation
**Replica/Scaling Model**: API replicas share durable Scylla authority, claim state, intent progress and leases/CAS. Controller uses the existing durable watch journal and disk checkpoint contract. Production correctness requires multi-actor tests; local MemDB remains exempt. Git stays singleton-only and is out of scope.
**Activation/Compatibility**: The target alpha contract has one unversioned `gitstore` baseline and no prior-version keyspace compatibility. Startup automatically validates applied migration checksums, applies compatible pending migrations when enabled, validates the current Product schema, and records the protocol marker for the configured keyspace. The marker is not data-readiness proof. Existing rows remain in place; Product reads and mutations stay closed until identity, coverage, and freshness proofs are established. No retained-keyspace setting or routine operator keyspace switch is required.

### Unversioned alpha schema baseline

The active development default is `gitstore`. There are no supported
`gitstore_v1`, `gitstore_v2`, or `gitstore_v3` generations. Explicit overrides
remain supported for isolated deployments and tests; a different name alone
does not establish schema compatibility. Preserve existing data, and fail
closed rather than treating an incompatible migration ledger as an upgrade.

The contiguous grouped effective migration bundle consists of `001_infra.cql`,
`002_namespace.cql`, `003_repository.cql`, `004_category_taxonomy.cql`,
`005_product.cql`, `006_product_variant.cql`, `007_collection.cql`,
`008_file.cql`, `009_service_account.cql`, `010_rbac.cql`,
`011_translation.cql`, and `012_admission_report.cql`: 92 tables and 9 views,
with no `ALTER` statements. Product authority, shard fences, claims and intents
belong to the effective `005_product.cql` baseline, not a future incremental
`023_product_authority_listing.cql`.

Startup completes the applied-migration checksum preflight before applying
pending migrations. Incompatible migration history fails before schema writes;
it is not an in-place upgrade or automatic conversion path. Focused native
tests verified rejection without changes to the schema inventory or migration
ledger on Scylla 3.0.8; deployed production qualification remains separate.

**Topology constraint**: Git service is stateful and singleton-only (one active
process per deployment). Sharding and placement-aware routing are not
implemented; separate volumes do not establish support. Do not introduce
multi-Git requirements unless implementing those capabilities is explicitly
approved feature scope. API/controller replica requirements apply to
production-capable contracts. Development-only profiles/providers are explicitly
exempt; useful in-process memdb concurrency tests still verify shared-code
risks without establishing a distributed memdb contract.

**Authentication/Authorization**: Preserve existing GraphQL authorization and namespace isolation; resolve namespace name to current UID before listing/lookup and do not expose cross-namespace recovery details.
**Load/Backpressure Model**: Sustain 20 paginated list requests/second with 250-item pages; bound pending intent pages, retries, worker concurrency, leases and timeouts. Use the 5,000,000-Product dataset and full-result correctness verifier.
**Capacity Profile**: Reuse the retained 5,000,000-Product dataset and `product/lifecycle` fixtures where applicable. The existing profile is a focused create/read/delete cross-replica check, not sustained pagination; add the smallest `product/listing` scenario with the stated rate/latency/error targets and a full-dataset omission/duplicate/namespace verifier.
**Fault Profile**: Reuse owned Scylla/API fault fixtures for LWT uncertainty, process interruption, stale retries, CDC replay, and Namespace retirement. Deployed chaos remains a production gate.

## Constitution Check

*GATE: Must pass before Phase 0 research. Re-check after Phase 1 design.*

- **Test-First**: Contracts and failing tests are identified before implementation.
- **API/Contract-First**: GraphQL, gRPC, datastore, event, and error semantics are defined first.
- **Core-Service Boundary**: Impact on API, controller manager, and Git service is explicit.
- **Replica Safety**: Verify affected production API/controller contracts with multiple actors and qualify deployed guarantees with at least two replicas; name unverified paths. Development-only providers have no distributed-state/failover/rolling-upgrade gate. Preserve useful in-process concurrency tests. Git stays singleton-only.
- **Multi-User Security**: AuthN/AuthZ enforcement and namespace/repository isolation are explicit.
- **Production Capacity**: Plans address 5,000,000-product scale and sustained Git push load where applicable.
- **Repeatable Evidence**: Load-bearing plans use `make capacity` for offered-load evidence and `make chaos` for declared failure/recovery scenarios; a tool exit code alone never substitutes for domain correctness verification.
- **Bounded Work**: Queries, queues, workers, retries, payloads, and partitions have explicit bounds.
- **Observability**: Logs, metrics, readiness, saturation, and recovery signals are designed.
- **Incremental Delivery**: Use one unversioned alpha schema baseline; do not invent prior-release keyspace generations, compatibility, or downgrade behavior. Preserve existing data and fail closed on incompatible migration history. Git replacements must never overlap.
- **Simplicity**: Added complexity is justified by measured or contractual production needs.
- **Storage/Operator Cost**: Query-first is mechanism-neutral; justify indexes/views/tables per access pattern. Require zero routine operator projection repair and bounded startup/resume plus recurring detection of pending intents. Repair claims or dependent state only when a matching durable intent authorizes the transition; otherwise fail closed and expose the conflict. Do not assume a fixed pre-GA ScyllaDB version.

### Gate Evaluation

- **Test-First / API-First**: Pass in design; implementation tasks begin with pagination, identity-claim, mutation-intent, CDC and activation contract tests.
- **Core-Service Boundary**: API datastore owns durable mutation recovery and Scylla state; controller retains the existing list/watch and checkpoint contracts; Git service is unchanged.
- **Replica Safety**: Pass by design intent, not yet implementation evidence. All Product writes use partition-local CAS/fences; intent recovery uses shared durable state and duplicate-safe operations. Multi-instance correctness is an alpha PR check; deployed two-replica qualification remains a production gate.
- **Multi-User Security**: Pass; all lookup/list/recovery reads are scoped by Namespace UID and existing authorization boundaries.
- **Production Capacity / Bounded Work**: Pass by design intent. The 5M dataset, page fan-out, pending work, retries, and memory bounds require measured tests; no full catalogue in-memory rebuild.
- **Observability**: Required for intent depth/age, retry/conflict classes, active Namespace shard coverage, readiness and recovery throughput; payloads and cross-namespace identifiers are not logged.
- **Incremental Delivery**: The baseline is unversioned `gitstore`; no prior-keyspace compatibility is promised. Automatic activation records protocol metadata only; identity and coverage proofs independently gate Product reads and mutations.
- **Simplicity**: Removing the Product listing projection is simpler than coordinating and repairing two authority/list tables. Name/UID claims and durable intents remain because lookup and uniqueness require them.
- **Storage/Operator Cost**: Pass only if intent/claim recovery is automatic, durable, bounded, and tested. A manual audit/repair command may remain exceptional diagnostics, never the routine path.

## Verification Scope

Separate the smallest PR correctness checks from production qualification.
Identify changed concurrency, authorization, migration, replay and recovery
risks and reuse existing tests where they cover those boundaries. Do not add
a complete deployed mixed-version or capacity rehearsal to every feature.

The development profile (memdb, rbac-local, static-users AuthN/UserDir and the
development notification sink such as MailSlurper) and other declared
development/test providers have no replica-safety requirement. Mark that gate
N/A with the local contract, not as passed. Tests using multiple in-process
handlers/reconcilers remain useful for races, isolation, CAS, idempotency and
retry; label their boundaries. Shared production code and production-capable
providers retain focused correctness checks and production qualification.

- **PR readiness**: Focused MemDB/Scylla contracts, LWT/claim/intent concurrency and interruption tests, CDC/list/watch replay tests, unversioned-baseline and activation-readiness tests, documentation, `make lint`, and full default `make pr-ready`.
- **Production qualification**: Opt-in 5M capacity/soak, two-replica deployed API/controller recovery, owned Scylla restart/chaos, and activation readiness evidence before production claims. These do not block alpha PR readiness if correctness is locally demonstrated.

Deferred qualification does not block an alpha implementation PR and is not
a passing result. Known data-loss or unsafe-compatibility paths still block.

## Project Structure

### Documentation (this feature)

```mermaid
%%{init: {"treeView": {"showIcons": true}} }%%
treeView-beta
    specs/
        079-product-listing-recovery/
            plan.md ## this file; generated by speckit-plan
            research.md ## Phase 0 output
            data-model.md ## Phase 1 output
            quickstart.md ## Phase 1 output
            contracts/ ## Phase 1 output
            tasks.md ## generated later by speckit-tasks
```

### Source Code (repository root)
```mermaid
%%{init: {"treeView": {"showIcons": true}} }%%
treeView-beta
    gitstore-api/
        internal/datastore/scylla/ ## Product authority, claims, intents, migrations and CDC
        internal/datastore/memdb/ ## backend-neutral list contract
        internal/app/ ## bounded recovery worker and readiness
    gitstore-controller-manager/
        internal/listwatch/ ## bootstrap/replay behavior
    docs/
        architecture/
        runbooks/
```

**Structure Decision**: Keep the implementation in existing API datastore/application modules and the established controller list/watch package. Store design/contract artifacts in this feature directory. Update the existing architecture and operational docs; do not add a new service or feature-specific overlay.

## Complexity Tracking

> **Fill ONLY if Constitution Check has violations that must be justified**

| Violation | Why Needed | Simpler Alternative Rejected Because |
|-----------|------------|-------------------------------------|
