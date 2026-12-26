# Tasks: Collection Lifecycle

**Input**: Design documents in `specs/068-collection-lifecycle/`
**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`, `contracts/`

**Tests**: Test-first is required by the plan and project constitution. Add focused failing tests before implementation at each changed boundary.

**Delivery constraint**: Deliver the work as focused, independently reviewable PRs. Do not accumulate the feature in one branch or PR. If a proposed slice spans unrelated subsystems or becomes too large to review, split it while preserving the dependencies below. No new service, public Make target, Git HA, global lease framework, or production storage choice is assumed.

## Focused PR boundaries

| PR slice | Tasks | Scope |
|---|---:|---|
| A. Target type and authoring contract | T002, T004–T007 | Rewrite the incorrect frontmatter contract; define a type-only Product target; align documentation and Go validation. |
| B. GraphQL read/create/update | T003, T008–T011 | Typed Collection contract (T003 moves here: it cannot pass before T009), round-trip conversion, and Git-backed create/update admission. |
| C1. Collection watch source | T012–T014 | Collection watch source on the existing durable journal, with memdb parity. |
| C2. Product label observation | T015 | Typed Product label observation in the controller. |
| D1. Status and count contract | T016, T019, T020 | Guarded controller status update and the complete-evaluation/count contract. |
| D2. Collection reconciler | T017, T018, T021 | Bounded asynchronous reconciliation, durable scheduling, and recovery. |
| E1. Capacity tooling | T022, T023 | Collection profile in the existing capacity family and the independent verifier. |
| E2. Evidence decision | T024, T025 | Compare all candidates on the same workload and record a reviewed storage decision before production storage changes. |
| F1. Membership table and datastore | T026 | Next migration, datastore interface, Scylla and memdb implementation of the bucketed versioned rows, pinned reads, TTL expiry and interrupted-attempt convergence; no API surface yet. |
| F2. Controller-only membership write | T026a | Bounded, authorized controller-only mutation that applies membership batches and publishes the evaluation number with the guarded status write. |
| F3a. Membership cleanup on delete | T026b | Drop a Collection's membership rows when it is deleted (after the delete, never before a conflicted one). |
| F3a2. Abandoned-attempt rollback | T026b | `applyCollectionMembership` rolls back rows an unpublished earlier attempt left (delete rows with `since`, reopen rows with `until`, both between the published evaluation and the new attempt), so the reconciler diffs against the published state; idempotent, runs only after an abort. After G1/G2. |
| F3b. Controller membership maintenance | T026b | Reconciler writes and converges membership (startup, drift, recurring sweep, backfill), reports rows written per mutation, and fans out only to Collections whose selector mentions the changed label key. |
| G1. Pinned page access and cursors | T027–T029 | Evaluation-pinned page access and cursor encoding. |
| G2. `Collection.products` connection | T030–T032 | Connection type, authorization before count/page selection, expiry, and invalidation. |
| H1. Attachment/removal fence | T036 | Shared conditional fence reusing existing owner-reference structures. |
| H2. Foreground deletion | T033–T035, T037 | GraphQL termination outcome and finalizer cleanup. |
| I. Authorization closure | T038–T041 | Verify and close authorization gaps across the completed Collection surfaces; authorization checks are also required in each earlier PR. |
| J. Docs and readiness | T042–T044 | User/operator guidance, ADR reconciliation at implementation time, and ordinary PR readiness. |
| Q. Qualification | T045–T051 | Separately tracked production qualification evidence; not code PRs. |

These are delivery boundaries, not a requirement to use one long-lived feature branch. Merge each slice before beginning work that depends on it.

## Phase 1: Setup

**Purpose**: Make the focused delivery sequence executable without adding new infrastructure.

- [x] T001 Update `specs/068-collection-lifecycle/quickstart.md` with the PR boundaries above, prerequisites between slices, and the focused verification commands for each slice.

## Phase 2: Foundational

**Purpose**: Reuse the existing admission, authorization, datastore, durable watch journal, generic controller, status-CAS, and checkpoint infrastructure. No separate foundation PR or new runtime dependency is required; the shared contract work is in US1 and the durable observation prerequisites are in US5.

## Phase 3: User Story 1 — Authors manage Collections through one lifecycle (Priority: P1)

**Goal**: Align the authored target declaration and support equivalent Git and GraphQL create/update behavior without losing provenance or claiming evaluation completion.

**Independent Test**: Author equivalent valid and invalid Collections through Git and GraphQL; verify target-type validation, admitted revision, original repository/path on update, and exact mutation outcome.

- [ ] T002 [P] [US1] Add failing frontmatter and JSON-schema contract cases in `gitstore-api/internal/validate/validator_test.go` and `gitstore-api/internal/validate/schema_contract_test.go` proving `targetRef` accepts only `apiVersion` and `kind`, only Product is supported, omission means Product, and `selector` may coexist with the target declaration.
- [ ] T003 [P] [US1] Add failing GraphQL schema contract cases in `gitstore-api/internal/admin/graph/resolver/collection_schema_contract_test.go` for target input/output and Collection spec round-tripping.
- [ ] T004 [US1] Rewrite `schemas/catalog.gitstore.dev/v1beta1/collection.schema.json` so `spec.targetRef` describes a Resource type using only `apiVersion` and `kind`; remove manual single-Product membership and selector exclusivity rather than preserving the incorrect schema shape.
- [ ] T005 [US1] Replace the Collection use of `ObjectReference` in `gitstore-api/internal/catalog/collection.go` with a type-only target model, and update `gitstore-api/internal/validate/validator.go` to reject unsupported kinds, API versions, and extra fields according to the authored contract.
- [ ] T006 [P] [US1] Rewrite the `targetRef` section of `docs/collections/collection-spec.md` to explain that it constrains selector resource type, defaults to Product when omitted, and never creates explicit membership.
- [ ] T007 [US1] Align `specs/068-collection-lifecycle/contracts/graphql.md` and `specs/068-collection-lifecycle/contracts/authoring-and-observation.md` with the type-only target model; explain why `CatalogObjectReference` is unsuitable because `name` is required, and remove the compatibility gate and all instance-reference fields from the proposal.
- [ ] T008 [US1] Add failing round-trip and mutation contract tests in `gitstore-api/internal/admin/graph/resolver/converters_test.go` and `gitstore-api/internal/admin/graph/resolver/service_mutations_test.go` for target conversion, create/update parity, own-revision admission, body preservation, and conflict behavior.
- [ ] T009 [US1] Add `CollectionTargetType` and `CollectionTargetTypeInput` with only `apiVersion` and `kind` to `shared/schemas/admin/collection.graphqls`, expose the target consistently on Collection spec input/output, and add create/update input and payload types following existing resource conventions.
- [ ] T010 [US1] Implement target conversion and Collection read/write mapping in `gitstore-api/internal/admin/graph/resolver/converters.go` and `gitstore-api/internal/admin/graph/resolver/collection.resolvers.go`; regenerate gqlgen sources with the repository API generation command.
- [ ] T011 [US1] Implement Git-backed Collection create/update mutations in `gitstore-api/internal/admin/graph/resolver/collection.resolvers.go` and `gitstore-api/internal/admin/graph/resolver/service.go`, preserving omitted-body semantics and admitted provenance, enforcing compare-and-set, and returning only the request's own admitted revision.

## Phase 4: User Story 5 — Consumers securely observe and resume Collection changes (Priority: P1; prerequisite to US2)

**Goal**: Reuse the durable journal for Collection lifecycle changes and make Product label changes available to reconciliation across controller replacement.

**Independent Test**: Bootstrap Collection observation during concurrent writes, resume through another API instance, and verify Product label changes are delivered after controller restart without a list-to-watch gap.

- [x] T012 [P] [US5] (Collection tests landed in C1; the Product-label observation test is `gitstore-controller-manager/internal/listwatch/product_labels_test.go`, landed with C2/T015.) Add failing Collection list/watch bootstrap, bookmark, expiry, and cross-replica tests in `gitstore-api/internal/admin/graph/resolver/collection_durable_watch_test.go` and `gitstore-api/internal/datastore/scylla/collection_cdc_test.go`, plus Product-label observation and memdb journal contract tests in `gitstore-controller-manager/internal/product/graphql_client_test.go` and `gitstore-api/internal/datastore/memdb/collection_watch_test.go`.
- [x] T013 [US5] Register the authoritative Collection table as a source in `gitstore-api/internal/datastore/scylla/catalog_cdc.go` and verify Collection events use the shared resource-watch journal in `gitstore-api/internal/datastore/scylla/collection_cdc_test.go`.
- [x] T014 [US5] Implement Collection watch parity for the development/contract backend in `gitstore-api/internal/datastore/memdb/collection_watch.go` and `gitstore-api/internal/datastore/memdb/collection_watch_test.go`. (Parity already existed in `namespace_watch.go`/`backend.go`; C1 only added the contract test.)
- [x] T015 [US5] Extend typed Product observation with labels and relevant identity/version/final-deletion facts in `gitstore-controller-manager/internal/listwatch/graphql_listwatcher.go` (the typed Product list/watch lives there, not in `internal/product`) and verify them in `gitstore-controller-manager/internal/listwatch/product_labels_test.go`; do not introduce a process-local event fan-out.

## Phase 5: User Story 2 — Merchandisers receive converged membership and counts (Priority: P1)

**Goal**: Reconcile selector membership asynchronously, publish a complete count and evaluation status, and recover accepted work after replay or restart.

**Independent Test**: Exercise every selector operator, missing-key semantics, label changes entering/leaving matches, duplicate/reordered events, and restart recovery; compare completed member counts with an independent expected result.

- [x] T016 [P] [US2] (Status-patch and publication tests landed in D1 under `gitstore-api/internal/datastore/`; the controller evaluator tests landed in D2.) Add failing evaluator and publication tests in `gitstore-controller-manager/internal/collection/reconciler_test.go` and `gitstore-api/internal/datastore/collection_membership_test.go` for all selector operators, empty selectors, negative-only selectors, same-push Product/Collection changes, complete counts, status-field preservation, CAS conflicts, and stale concurrent results.
- [x] T017 [US2] Implement the Collection reconciler in `gitstore-controller-manager/internal/collection/reconciler.go` using the existing `types.Reconciler`, `manager.Manager`, bounded workers, and disk checkpoint patterns.
- [x] T018 [US2] (Landed in `internal/collection/products.go` and the `cmd/controller/main.go` wiring: a durable per-namespace related key and coalesced fan-out on the existing disk-store machinery, so no separate `observer.go` was needed.) Persist Product/Collection invalidations and bounded fan-out progress; advance observation cursors only after work is durably scheduled.
- [x] T019 [US2] Add a controller-owned Collection status update surface (the dedicated `updateCollectionStatus` mutation; `updateResourceStatus` is reserved for custom resources), guarded by current UID/resource version and preserving conditions and resolved fields owned by other writers.
- [x] T020 [US2] Define the backend-neutral complete-evaluation and `status.resolved.memberCount` contract in `gitstore-api/internal/datastore/collection_membership.go` and implement its development/contract behavior in `gitstore-api/internal/datastore/memdb/collection_membership.go`.
- [x] T021 [US2] (Controller-side tests live in `internal/collection/reconciler_test.go` and `products_test.go`; the API-side tests landed in D1.) Add replay, interruption, stale-writer, zero-member, and status-ownership tests in `gitstore-controller-manager/internal/collection/reconciler_test.go` and `gitstore-api/internal/datastore/collection_membership_test.go`; ensure no resolver performs a live aggregate query.

## Phase 6: User Story 7 — Teams select and operate membership storage with evidence (Priority: P2; gate for production traversal)

**Goal**: Compare all specified candidates under equivalent conditions, record an evidence-backed decision, then implement only the selected production access pattern.

**Independent Test**: Run all candidates on the same acknowledged dataset and workload with an independent membership/count verifier; review correctness, latency, freshness, resource use, bounds, repair, and migration evidence before accepting a design.

- [x] T022 [P] [US7] Add failing selector/profile dispatch tests in `tests/capacity/` for `TARGET=collection PROFILE=lifecycle MODE=diagnostic|alpha|production`, then wire that pair into the existing capacity selector family in `Makefile`, `tests/capacity/profiles/collection-lifecycle.js`, and `tests/capacity/README.md`; do not add a feature-specific public Make target.
- [x] T023 [US7] (Live-scan and controller-projection are measured; the inverted-index (diagnostic in-memory posting-list server in `tests/integration/cmd/collection-index-candidate`) and external-search (Meilisearch over REST) candidates are measured when their endpoints are configured; otherwise they record an explicit `unavailable` result that the verifier reports and a production run rejects.) Implement same-dataset live-scan, inverted/secondary-index, controller-projection, and external-search comparison runners in `tests/capacity/profiles/collection-lifecycle.js` plus an independent selector/membership/count verifier in `tests/capacity/verifiers/collection-lifecycle.sh`, reusing existing collectors.
- [x] T024 [US7] (Executed at 24/200/5,000 Products and recorded in `storage-decision.md`; reviewed and approved with #717.) Execute and review the four candidate comparisons against the workload in `specs/068-collection-lifecycle/contracts/storage-evidence.md`, then record workload identity, results, limitations, and disqualifications in `specs/068-collection-lifecycle/storage-decision.md` without storing credentials or private runtime evidence.
- [x] T025 [US7] (Selected: controller-owned versioned membership table; see research.md.) After the evidence review, update `specs/068-collection-lifecycle/research.md` and `specs/068-collection-lifecycle/plan.md` with the selected access patterns, derivation owner, boundedness, authorization scope, automatic drift recovery, migration/activation, and fix-forward decision.
- [x] T026 [US7] Add failing selected-design storage, drift-recovery, and migration tests in `gitstore-api/internal/datastore/collection_membership_test.go` and `gitstore-api/internal/datastore/scylla/collection_membership_test.go` before implementing only the evidence-selected production membership storage in `gitstore-api/internal/datastore/scylla/collection_membership.go` and its next incremental migration under `gitstore-api/internal/datastore/scylla/migrations/`; include retained-data conversion or explicitly approved fresh-keyspace activation, verification, interruption recovery, and bounded automatic repair without editing applied migration history.
- [x] T026a [US7] (F2) Add failing authorization, bounded-batch and idempotency tests, then add a controller-only membership-apply mutation (new action in the action vocabulary and the controller role in `config/policy.yaml`, `policy.yaml.example` and `rbac/builtins.go`, pinned in the shipped-policy grants test) that writes bounded batches of rows tagged with an allocated evaluation number.
- [x] T026b [US7] (F3, delivered in parts: F3a, done: membership cleanup on Collection delete; F3a2, done: server-side rollback of an abandoned attempt in `applyCollectionMembership`; F3b, done: the reconciler, which reads published members through `Collection.products`; the one API addition is the read-only `status.membershipAttempt` the controller needs to allocate the next attempt) Add failing convergence tests (restart, replay, drift, aborted attempt, Product label change, selector change), then make the Collection reconciler derive membership into the table from the durable Product projection, publish evaluation number and count together, converge automatically at startup/resume/drift/recurring sweep, and fan out through a controller-local label-key index; record rows written per Product mutation and per evaluation.

## Phase 7: User Story 3 — Readers page a stable, authorized membership result (Priority: P1; requires T025–T026)

**Goal**: Serve bounded pages from one complete evaluation with explicit freshness and cursors bound to identity, namespace, evaluation, ordering, and authorized scope.

**Independent Test**: Continue forward/backward pages across API instances while Product labels and the selector change; verify no duplicate/omitted members, evaluation switching, authorization leak, or silent restart.

- [x] T027 [P] [US3] Add failing traversal contract tests in `gitstore-api/internal/admin/graph/resolver/collection_membership_test.go` for page bounds, both directions, stable ordering, pending/stale/failed state, and evaluation pinning.
- [x] T028 [US3] Add backend-neutral evaluation-pinned page access in `gitstore-api/internal/datastore/collection_membership.go` and implement it for memdb and the evidence-selected Scylla access pattern, enforcing the 250-member page limit.
- [x] T029 [US3] Add Collection-specific cursor encoding and validation in `gitstore-api/internal/admin/graph/resolver/collection_cursor.go`, binding Collection UID, namespace, evaluation, order position, and authorized scope with explicit expiry/error behavior.
- [x] T030 [US3] Replace `Collection.products`'s generic `ProductConnection` with `CollectionProductsConnection` in `shared/schemas/admin/collection.graphqls` and implement explicit state/evaluation metadata in `gitstore-api/internal/admin/graph/resolver/collection.resolvers.go`.
- [x] T031 [US3] Enforce complete membership authorization before count/page selection in `gitstore-api/internal/admin/graph/resolver/collection.resolvers.go`; fail closed for partial scopes and never filter unauthorized rows after pagination.
- [x] T032 [US3] Verify cross-replica continuation, cursor expiry, authorization revocation, Collection deletion invalidation, and unsafe Product-removal invalidation in `gitstore-api/internal/admin/graph/resolver/collection_membership_test.go` and `gitstore-api/internal/admin/graph/resolver/collection_durable_watch_test.go`.

## Phase 8: User Story 4 — Operators delete Collections safely without deleting Products (Priority: P1)

**Goal**: Implement foreground, finalizer-governed Collection termination with retryable derived-state cleanup and a fence against dependent attachment racing final removal.

**Independent Test**: Delete a populated Collection through Git and GraphQL, interrupt cleanup, retry deletion, race dependent attachment against final removal, and verify Products and unrelated finalizers remain unchanged.

- [x] T033 [P] [US4] Add failing termination and attachment/removal race tests in `gitstore-api/internal/admin/graph/resolver/collection_deletion_test.go` and `gitstore-controller-manager/internal/collection/deletion_test.go`.
- [x] T034 [US4] Add `deleteCollection` and its shared `ResourceDeletionOutcome` payload to `shared/schemas/admin/collection.graphqls` and implement the Git-backed request in `gitstore-api/internal/admin/graph/resolver/collection.resolvers.go`, returning termination-started/already-terminating without waiting for final removal.
- [x] T035 [US4] Implement retryable Collection-owned membership/evaluation cleanup and finalizer completion in `gitstore-controller-manager/internal/collection/deletion.go`, preserving unrelated finalizers and rejecting updates while terminating.
- [x] T036 [US4] Implement a shared conditional attachment/removal fence for blocking dependents in `gitstore-api/internal/datastore/owner_reference_fence.go`, `gitstore-api/internal/datastore/scylla/owner_references.go`, `gitstore-api/internal/datastore/memdb/owner_reference_fence.go`, and `gitstore-controller-manager/internal/collection/deletion.go`; do not add a global lease framework. H1 delivers the datastore primitive (`CloseOwner`, `ReleaseOwnerFence`, fenced attachment in the owner-reference sync) with Scylla and memdb parity; the controller consumer in `deletion.go` lands with H2 (T035).
- [x] T037 [US4] Verify restart/replay cleanup, fresh final blocker checks, repository/namespace owner protection, name reuse with a new UID, and no Product mutation in `gitstore-controller-manager/internal/collection/deletion_test.go` and `gitstore-api/internal/admin/graph/resolver/collection_deletion_test.go`.

## Phase 9: User Story 6 — Teams receive least-privilege Collection access (Priority: P1)

**Goal**: Enforce configured provider authorization at every read, authoring, watch, status, cursor, count, and final-removal boundary.

**Independent Test**: Exercise reader, author, controller, and denied identities across namespaces and repositories; denied requests disclose no payload/count/cursor and change no protected state.

- [x] T038 [P] [US6] Add the Collection authorization matrix in `gitstore-api/internal/admin/graph/resolver/collection_authorization_test.go` for lookup, list, watch, mutation, status, count, and membership-page access.
- [x] T039 [US6] Enforce distinct read/author/watch/controller/final-removal actions in `gitstore-api/internal/admin/graph/resolver/collection.resolvers.go` and `gitstore-api/internal/admin/graph/resolver/watch_authorization.go` using configured providers and existing authorization catalogs.
- [x] T040 [US6] Verify denied and revoked access yields no protected payload, count, cursor, or side effect in `gitstore-api/internal/admin/graph/resolver/collection_authorization_test.go`, including cursor continuation after revocation.
- [x] T041 [US6] Verify controller-only status/finalizer authority and status-field preservation in `gitstore-api/internal/admin/graph/resolver/collection_status_test.go` across memdb contract tests and the shared production write path.

## Phase 10: Polish and cross-cutting delivery

**Purpose**: Keep operational guidance, decision records, PR checks, and production claims scoped to evidence actually collected.

- [ ] T042 [P] Update `docs/collections/collection-spec.md`, `docs/runbooks/catalog-lifecycle.md`, and `tests/capacity/README.md` with supported authoring, evaluation freshness, bounded recovery, and capacity selector guidance; keep private run IDs and experiment diaries out of runbooks.
- [ ] T043 In the PR that implements ADR 0007's core decision, reconcile `docs/ADRs/0007-collection-lifecycle.md`, change its status/date only when the decision is in force, and update `docs/ADRs/README.md` in that same PR; leave ADR 0018 Proposed unless its separate core decision is implemented.
- [ ] T044 Run focused checks for each PR slice and the full default `make pr-ready` as documented in `specs/068-collection-lifecycle/quickstart.md`; record only the checks actually run in the corresponding PR description.
- [ ] T045 Run PR-001 replica-safety qualification against an explicitly owned deployment with at least two API and two controller replicas, concurrent writes, stale writers, replay, and rolling replacement; replace the singleton Git service only with retained storage and no overlapping writers, and record attributable results in `specs/068-collection-lifecycle/qualification/replica-safety.md`.
- [ ] T046 Run PR-002 multi-user qualification against an explicitly owned deployment with reader, author, controller, and denied identities across two namespaces and differently authorized repositories; record count, node, cursor-replay, revocation, and controller-write outcomes in `specs/068-collection-lifecycle/qualification/multi-user-security.md`.
- [ ] T047 Run PR-003 capacity qualification with 5,000,000 Products, 10,000 Collections, 20 labels/Product, positive and negative 1–8-term selectors, one all-member Collection, and a 1,000-Collection hot label; sustain the specified 60-minute workload from `specs/068-collection-lifecycle/spec.md` and record topology, cardinalities, p50/p95/p99/max membership volume, offered/accepted/rejected/late/retried counts, and thresholds in `specs/068-collection-lifecycle/qualification/capacity.md`.
- [ ] T048 Run PR-004 backpressure qualification for finite admission, observation, evaluation, fan-out, snapshot, cleanup, retry, and repair limits; verify unexpected errors below 0.1%, warmed memory growth below 10%, CPU p95 below 80%, and healthy-namespace objectives during hot-label load, recording results in `specs/068-collection-lifecycle/qualification/backpressure.md`.
- [ ] T049 Run PR-005 capacity-evidence qualification with the independent verifier and same-dataset candidate comparison; record the source/config identity, acknowledged dataset, actual topology, offered load, verifier outcome, and all threshold results in `specs/068-collection-lifecycle/qualification/evidence-summary.md`.
- [ ] T050 Run PR-006 fault-recovery qualification with `make chaos CHAOS_PROFILE=api-restart`, `controller-restart`, and `api-pause-5s` against one explicitly owned target with `CHAOS_CONFIRM=1`; verify readiness within 30 seconds, accepted-work convergence within 5 minutes, and cold rebuild within 30 minutes, recording results in `specs/068-collection-lifecycle/qualification/fault-recovery.md`.
- [ ] T051 Run PR-007 freshness/integrity qualification for page latency p95/p99 <=150/500 ms, membership freshness <=5/15 seconds, durable transition visibility <=1/3 seconds, 10,000-transition replay p95 <=5 seconds, burst drain within 5 minutes, and broad-Collection cleanup within 5 minutes; record percentiles and fault/rebuild windows separately in `specs/068-collection-lifecycle/qualification/freshness-integrity.md`.

## Dependencies and execution order

- T001 is planning setup and has no code prerequisites.
- PR A precedes PR B. PR B establishes admitted Collection state; PR C1/C2 establish durable Product/Collection input for reconciliation.
- PR D1 depends on PR B and C1; PR D2 depends on C2 and D1. Complete evaluation and count tests before storage comparison.
- PR E1 depends on PR D2; E2 depends on E1. The decision in T025 is a hard gate: do not make production storage changes or implement production pinned traversal before evidence is reviewed.
- PR F1 depends on PR E2, F2 on F1 and F3 on F2. PR G1 depends on PR F1 and G2 on G1. PR H1 depends on PR D2 and PR F1; H2 on H1 and must remove the selected design's derived state safely.
- PR I closes the cross-surface authorization matrix; authorization checks and focused tests remain required in every earlier PR, not deferred to this phase.
- PR J documentation/ADR changes accompany the implementation that makes them accurate. Production qualification in T045–T051 follows implementation and is separate from ordinary PR readiness.
- The evidence gate (US7) appears before US3 despite its P2 label because FR-027–FR-029 prohibit selecting or shipping a production traversal layout without that evidence.

## Parallel opportunities

- In PR A, T002, T003, and T006 touch separate test/schema/doc files and can start in parallel; implementation T004–T005 follows the tests.
- In PR C, T013 and T014 can proceed independently; T015 is a separate Product-observation path.
- In PR D, selector test cases and the guarded status contract can be developed in parallel after the Collection event input contract is fixed.
- In PR E, workload/verifier implementation can be split by candidate only if every candidate uses the same acknowledged dataset, limits, and independent correctness oracle.
- In PR H, GraphQL deletion contract tests and controller cleanup tests can be prepared in parallel; the shared attachment/removal fence must be integrated before finalization is considered complete.

## Implementation strategy

1. **MVP**: Complete PR A and PR B for type-only target authoring and Git/GraphQL create/update parity. Do not imply membership is ready or deletion is complete.
2. **Lifecycle foundation**: Complete PR C and PR D for durable observations and independently observable asynchronous evaluation/counts.
3. **Evidence before production layout**: Complete PR E, review the written candidate decision, then implement PR F. A diagnostic live scan is not an eligible production fallback unless it meets every bounded and pinned-traversal contract.
4. **Read and deletion surfaces**: Complete PR G and PR H as separate focused PRs, preserving authorization and cross-replica behavior.
5. **Close and qualify**: Complete PR I and PR J. Run ordinary `make pr-ready` before landing implementation slices; perform T045–T051 before corresponding production claims.
