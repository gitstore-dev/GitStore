# Implementation Plan: Collection Lifecycle

**Branch**: `pr-484-068-collection-lifecycle` | **Date**: 2026-12-10 | **Spec**: [spec.md](spec.md)

**Input**: `specs/068-collection-lifecycle/spec.md`

## Summary

Complete Collection lifecycle parity across Git admission, GraphQL authoring,
controller reconciliation, durable observation, and foreground deletion.
Materialize selector membership and counts asynchronously, and serve authorized
evaluation-pinned traversals. Reuse existing API, controller, watch-journal,
checkpoint, and projection infrastructure where its contract fits. The
production membership access pattern is a **controller-owned versioned
membership table** (selected after the evidence review recorded in
[storage-decision.md](storage-decision.md); see research.md): the Collection
reconciler derives membership and writes it through a bounded controller-only
API mutation, bucketed pages are pinned to published evaluation numbers, and
the table converges automatically with no operator repair. Protect applied
migration history; the derived table starts empty and is backfilled.

## Technical Context

- **Language/Version**: Go 1.27.2 for API and controller manager; Rust 1.99.1 for the existing Git service admission hook.
- **Primary Dependencies**: Existing gqlgen, datastore backends, shared durable watch journal, generic controller/list-watch/checkpoint machinery, and pinned worker/retry libraries. No new runtime service or dependency is selected before the evidence gate.
- **Storage**: Git remains the canonical authored source. ScyllaDB is the production datastore; memdb remains a development/contract backend. Membership evaluation and pinned traversal are logical contracts; the physical access pattern is the controller-owned versioned membership table selected in research.md (evidence: #359, storage-decision.md).
- **Storage Access/Recovery**: Keep authoritative resources, identity/owner claims, lifecycle fences, and rebuildable membership projections distinct. Counts and routine pages must not run live selector scans. Require bounded durable evaluation, automatic startup/resume/drift convergence, and independently verified membership/counts. Record the actual tested ScyllaDB build/configuration. Use retained-data conversion or an explicitly approved fresh keyspace; do not rewrite applied migration history or reset retained data implicitly.
- **Testing**: Go unit, contract, integration, and focused concurrency/recovery tests; GraphQL generation and schema checks; existing Rust admission tests only if Git-hook behavior changes. Run the full default `make pr-ready` before implementation delivery. Capacity/soak and chaos are separate opt-in production qualification.
- **Target Platform**: Existing Linux API/controller/Git-service deployments and native development environments.
- **Project Type**: Cross-service lifecycle feature in the existing Go API and controller manager, with the singleton Rust Git service as the admission boundary; no new service is presumed.
- **Performance Goals**: Production qualification targets in the spec: 5,000,000 Products and 10,000 Collections; 60-minute sustained workload; membership page p95/p99 <=150/500 ms; freshness p95/p99 <=5/15 seconds; transition visibility p95/p99 <=1/3 seconds; bounded recovery and cleanup. These are not implementation-PR gates.
- **Constraints**: Product-only `targetRef` Resource-type descriptor with only `apiVersion` and `kind`; selector-defined membership; empty selector means zero; no Product ownership through membership; no resolver-side aggregate queries; no unbounded scans, queues, partitions, or process-local production state; explicit authorization and freshness; no Git HA or overlapping Git writers.
- **Scale/Scope**: Same-namespace Products across authorized repositories; selectors include positive and negative operators and hot-label fan-out. The declared production dataset, load, isolation namespace, and thresholds are specified in PR-001–PR-007.
- **Deployment/Provider Scope**: Production-capable API/controller providers require durable, replica-safe behavior. Development memdb and other declared local/test providers remain exempt from distributed-state guarantees while retaining useful in-process concurrency coverage. Do not treat development tests as production qualification.
- **Replica/Scaling Model**: Production qualification uses at least two API and two controller replicas with independent process-local state. Implement through shared durable contracts and conditional writes, not a feature-wide leader assumption. The Git service remains exactly one active process; replacement must retain repository storage and never overlap.
- **Activation/Compatibility**: For initial unreleased alpha, use a coordinated maintenance window excluding incompatible binaries, preserve retained state, and recover by fix-forward. Do not imply rolling compatibility or downgrade support without evidence. Document a supported version window before any released rolling-deployment claim.
- **Authentication/Authorization**: Use configured pluggable providers at authoring, read, membership, cursor, watch, status, and final-removal boundaries. Enforce complete membership scope before exposing counts/pages; do not leak resource existence or identities.
- **Load/Backpressure Model**: Define finite bounds for admission, observation, evaluation, fan-out, retries, retained snapshots, cleanup, and repair. Report overload explicitly; accepted work must remain recoverable.
- **Capacity Profile**: Implement `TARGET=collection PROFILE=lifecycle MODE=<diagnostic|alpha|production>` in the existing `make capacity` family, reusing current collectors. Diagnostic and reduced-scale runs cannot certify production readiness.
- **Fault Profile**: Reuse the existing `api-restart`, `controller-restart`, and `api-pause-5s` chaos profiles against one explicitly owned target with `CHAOS_CONFIRM=1`; run as production qualification, not ordinary PR validation.

## Constitution Check

**Pre-research gate: PASS.** The specification sets observable contracts and
explicitly leaves physical storage open for evidence. No constitutional
exception or new service is presumed.

| Principle / gate | Design disposition |
|---|---|
| Test-first | Add focused failing contract and race/recovery tests before implementation for each changed boundary. |
| API/contract-first | Define typed GraphQL, admission, observation, datastore, cursor, and deletion-fence contracts before handlers or controller consumers. |
| Core-service boundary | API owns authoring/admission and authorized reads; controller owns derived membership/status; Git hook acceptance is not API-admission completion. Preserve the existing journal and Git singleton contract. |
| Replica safety | Production APIs/controllers use durable observation, CAS/fencing, idempotent work, and independent checkpoints. Verify shared-code races in focused tests; qualify deployed guarantees separately. |
| Multi-user security | Enforce configured authorization on authoring, full-scope membership, counts, cursors, observations, status, and deletion. |
| Capacity and repeatable evidence | Add the Collection profile to the existing capacity family. Run full declared load/soak and chaos only for production qualification. |
| Bounded work | Specify finite page, worker, batch, queue, retry, retention, fan-out, and repair limits; overload and incomplete freshness remain visible. |
| Observability | Expose admission diagnostics, evaluation generation/input boundary/freshness, backlog, failures, cleanup progress, and recovery readiness with bounded-cardinality telemetry. |
| Incremental delivery | Coordinate initial alpha activation with retained-state handling and fix-forward recovery; do not claim unsupported mixed-version or downgrade behavior. |
| Simplicity | Reuse the existing watch journal, generic controller runner, disk checkpoints, status ownership, projection and repair patterns where they fit; justify additions with the evidence gate. |
| Storage/operator cost | Compare the four required alternatives on the same workload. Do not select by table count or presumed performance. Automatic bounded drift recovery must require zero routine operator projection repair. |

**Post-design gate: PASS with a required evidence gate.** Lifecycle outcomes,
interfaces, migration safeguards, and qualification boundaries are defined.
The physical membership design was selected after the comparable evidence was
reviewed (research.md, storage-decision.md). Its unmeasured costs (write
amplification, TTL tombstones, bulk catch-up) stay explicit delivery and
qualification items.

### Verification Scope

- **Implementation/PR readiness**: focused tests for authoring parity,
  mutation timing, authorization, asynchronous evaluation, count correctness,
  snapshot paging, attachment/removal races, retry/replay, and retained-data
  handling; generated GraphQL checks; full default `make pr-ready`.
- **Production qualification**: deployed multi-replica, security, sustained
  capacity, soak, and fault-recovery evidence from PR-001–PR-007, including the
  independent membership/count verifier. These gates are required before
  production claims, not for every implementation PR.
- **Known limits**: a Git push acceptance is not proof that its asynchronous
  admission callback completed. A GraphQL mutation reports its own admitted
  revision but does not wait for membership evaluation. Neither path may
  misrepresent a prior revision or incomplete evaluation as current success.

## Delivery Sequence and Decision Gates

1. Define the shared schema, admission/GraphQL, durable-observation, status,
   cursor, and deletion contracts; write failing tests for the specified
   lifecycle and concurrency boundaries.
2. Implement the minimal bounded Collection controller and label-aware Product
   observation needed to establish evaluation correctness. Keep this diagnostic
   slice separate from any unselected production storage layout.
3. Measure the live-scan comparison baseline, inverted/secondary label index,
   controller-maintained membership projection, and external-search candidate
   against the same dataset and objectives. Record workload receipts, results,
   limits, and disqualifications in the decision artifact before selecting.
   The live-scan baseline is not an eligible production end state unless it
   independently meets every bounded evaluation and pinned-traversal contract.
4. Implement the selected production access pattern, repair/rebuild path,
   bounded backpressure, retained-data migration/activation, and documentation.
   Reconcile ADR 0007 and flip its status/index in the implementing delivery
   when its core decision is in force. Do not accept ADR 0018 unless its own
   core decision is implemented.
5. Complete focused PR checks and `make pr-ready`; run the larger deployed
   qualification separately before making corresponding production claims.

## Project Structure

### Documentation (this feature)

```text
specs/068-collection-lifecycle/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
└── contracts/
    ├── authoring-and-observation.md
    ├── graphql.md
    ├── membership-and-traversal.md
    ├── deletion-fence.md
    └── storage-evidence.md
```

### Source Code (repository root)

```text
shared/schemas/admin/                 # GraphQL Collection/Product contracts
gitstore-api/internal/admin/graph/    # typed models, converters, resolvers
gitstore-api/internal/cataloggrpc/    # admission and lifecycle API boundary
gitstore-api/internal/datastore/      # backend-neutral contracts
gitstore-api/internal/datastore/{memdb,scylla}/
gitstore-controller-manager/internal/ # reconciliation, list/watch, checkpoints
gitstore-controller-manager/cmd/controller/
tests/capacity/                       # existing capacity family and profile
tests/chaos/                          # existing owned-target fault profiles
docs/collections/                     # reference and recovery guidance
docs/ADRs/                            # ADR 0007 reconciliation and index
```

**Structure Decision**: Extend existing API, datastore, controller, capacity,
and chaos components. Keep public contracts backend-neutral and share the
durable resource-watch journal; do not add a per-kind journal, feature-specific
public Make target, or new service absent measured justification.

## Complexity Tracking

No constitutional violations or additional projects are proposed.
