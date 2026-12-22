# Tasks: Safe Product Listing Recovery

**Input**: Design documents in `specs/079-product-listing-recovery/`
**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`, `contracts/product-listing.md`, `quickstart.md`

**Provider scope**: Scylla-backed API and controller listing path are production-capable. MemDB remains development/test-only; preserve its ordering and pagination contract without adding distributed-state requirements.

**Test-first**: The plan requires failing contract, migration, LWT, interruption, replay, and activation tests before the corresponding implementation.

## Phase 1: Setup

**Purpose**: Reuse the current Go modules and isolated Scylla fixtures; do not create a new service, dependency, or test deployment.

- [X] T001 Extend the isolated Scylla fixtures to record the exact server image/build and use task-owned keyspaces in `gitstore-api/internal/datastore/scylla/backend_test.go` and `gitstore-api/internal/datastore/scylla/migration_test.go`

## Phase 2: Foundational

**Purpose**: Establish the schema and shared identity contract required by all user stories.

- [X] T002 Add failing migration tests for the Product authority, Namespace shard fence, durable intent and claim-generation schema, and retained prior-keyspace isolation in `gitstore-api/internal/datastore/scylla/migration_test.go`
- [X] T003 Fold full Product authority rows, Namespace-UID/shard fences, durable mutation intents, and generation-fenced name/UID claims into the grouped effective Product baseline in `gitstore-api/internal/datastore/scylla/migrations/005_product.cql`; use the complete fresh-keyspace bundle recorded in `plan.md`, not a future incremental `023_product_authority_listing.cql`
- [X] T004 Add failing backend-neutral tests for immutable Namespace UID ownership and operation-token identity in `gitstore-api/internal/datastore/product_listing_contract_test.go`
- [X] T005 Add Namespace UID and mutation-operation identity fields to the shared Product/datastore contract in `gitstore-api/internal/datastore/datastore.go`

**Checkpoint**: Fresh test keyspaces expose the new schema, while the existing keyspace remains untouched; shared types can represent the new identity contract.

## Phase 3: User Story 1 - Complete Product listings after recovery (Priority: P1)

**Goal**: List complete Product authority directly in deterministic order, with bounded cursors and no separately repaired listing projection.

**Independent Test**: Traverse all pages across equal timestamps and multiple shards, then compare exactly-once results with authoritative Product rows; verify namespace isolation, deleted cursor boundaries, and explicit errors for unproven completeness.

### Tests for User Story 1

- [X] T006 [US1] Add backend-neutral tests for Namespace-UID-bound cursors, tie-break ordering, both pagination directions, and page-boundary completeness in `gitstore-api/internal/datastore/product_listing_contract_test.go`
- [X] T007 [US1] Add Scylla and GraphQL tests for direct authority pagination, all 64 shards, equal timestamps, bounded fan-out, incomplete readiness, exact result-set verification, authorized Namespace scope, and denied cross-Namespace/diagnostic disclosure in `gitstore-api/internal/datastore/scylla/product_listing_authority_test.go` and `gitstore-api/internal/admin/graph/resolver/product_listing_authorization_test.go`

### Implementation for User Story 1

- [X] T008 [US1] Store and query the complete Product authority by Namespace UID, stable shard, creation timestamp, and UID; route `ListProducts` and point reads through authoritative rows and return explicit retryable errors when identity or completeness is unproven in `gitstore-api/internal/datastore/scylla/backend.go`
- [X] T009 [P] [US1] Preserve the shared ordering, cursor validation, and bounded pagination contract in the development MemDB backend in `gitstore-api/internal/datastore/memdb/backend.go` and `gitstore-api/internal/datastore/memdb/schema.go`
- [X] T010 [US1] Publish Product CDC events from the authoritative rows with the before/after image required by the durable watch journal in `gitstore-api/internal/datastore/scylla/catalog_cdc.go`
- [X] T011 [US1] Verify cursor-before-list bootstrap, full-page enumeration, bounded replay, and fail-closed relisting against the new authority source in `gitstore-controller-manager/internal/listwatch/graphql_listwatcher.go`, `gitstore-controller-manager/internal/listwatch/runner.go`, and `gitstore-controller-manager/tests/contract/product_listwatcher_test.go`

**Checkpoint**: User Story 1 returns the complete ordered authority set with no list-projection rebuild or success-shaped partial response.

## Phase 4: User Story 2 - Preserve correct identity during concurrent changes (Priority: P1)

**Goal**: Make every Product mutation and dependent identity change recoverable, generation-fenced, and isolated from deleted or recreated Namespace incarnations.

**Independent Test**: Interrupt each mutation phase, race recovery with stale and delayed writers, delete/recreate a Namespace under the same name, then verify authoritative listings and lookup claims contain only the current committed state.

### Tests for User Story 2

- [X] T012 [US2] Add failing interruption, duplicate-execution, lost-acknowledgement, late-response, claim-generation, conflicting-owner, and finite page/concurrency/retry/progress-bound tests for Product create/update/status/delete in `gitstore-api/internal/datastore/scylla/product_mutation_recovery_test.go`
- [X] T013 [US2] Add failing tests using two independent Scylla-backed datastore/API instances sharing one keyspace for Namespace shard retirement races with Product and dependent translation/parent-status writes in `gitstore-api/internal/datastore/scylla/product_namespace_fence_test.go`
  - Two independent datastore instances exercise simultaneous Product create/delete, Translation-target and status races, plus deterministic paused Product create, target update, and bound parent-status commits against shard retirement. The latter verifies the retained fence, recovered Namespace and certified listing.
  - Real Translation create/update writers and retirement barriers, old-incarnation rejection after name reuse, and retired-shard rejection are covered across separate instances. Native Scylla tests passed on the test server reporting release `3.0.8`; deployed multi-replica qualification remains T027.

### Implementation for User Story 2

- [X] T014 [US2] Persist Product name/UID claim generations and idempotent mutation intents with bounded discovery, CAS ownership, retry state, and sanitized conflict classes in `gitstore-api/internal/datastore/scylla/product_mutation_recovery.go`
- [X] T015 [US2] Make Product create, update, status update, delete, compensation, and lookup validation use the persisted intent and generation-fenced claims in `gitstore-api/internal/datastore/scylla/backend.go`
- [ ] T016 [US2] Require the same Namespace-UID/shard lifecycle fence for translation and parent-status Product writers, and validate or clean UID-scoped dependent state in `gitstore-api/internal/datastore/scylla/translation_targets.go`
  - Product Translation and parent lifecycle/status mutations use covered Product intents and the Namespace-UID/shard fence; generic parent relation recovery delegates to those intents and checks canonical authority or the exact retirement receipt.
  - Translation target evidence validates canonical Product identity; dependent Translation and parent relation tests cover Namespace retirement, name reuse, stale writers, interrupted recovery and unchanged active listings.
  - The automatic protocol marker does not exclude old writers; deployments must operationally exclude them. An unowned Product clock is unsupported or corrupt, remains untouched by recovery, and cannot certify coverage without an operation ID; see the clock ownership proof in `contracts/product-listing.md`.
- [ ] T017 [US2] Initialize all 64 Namespace shard fences before activation and retire them resumably before releasing a Namespace name in `gitstore-api/internal/datastore/scylla/backend.go`
  - The final `DeleteNamespace` conflict in `TestScylla_DeletionIntentAndGuardedCompletionAcrossReplicas` was a stale fixture version after an aborted retirement intentionally advanced the Namespace version. T029 records the focused repair and native evidence; this does not establish complete Namespace correctness or resolve T028.
- [X] T018 [US2] Run bounded startup/resume and recurring pending-intent verification with duplicate-safe multi-replica execution, active shard coverage/readiness, age/depth/retry metrics, and fail-closed handling when drift lacks an authorizing intent in `gitstore-api/internal/app/product_mutation_recovery.go`, `gitstore-api/internal/app/server.go`, and `gitstore-api/internal/datastore/scylla/product_mutation_recovery.go`

**Checkpoint**: All Product writers share the durable identity fence; restart and retry converge without manual repair or stale Namespace attachment.

## Phase 5: User Story 3 - Activate the new alpha data contract automatically (Priority: P2)

**Goal**: Automatically activate the configured keyspace while preserving existing rows, and keep Product operations closed until identity and recovery proofs are established.

**Independent Test**: Start against an unmarked populated keyspace, verify startup preserves its rows and records the current protocol marker, then verify the marker alone does not open Product operations.

### Tests for User Story 3

- [X] T019 [US3] Add migration and startup tests proving default activation accepts populated compatible data without rewriting existing rows in `gitstore-api/internal/datastore/scylla/product_alpha_activation_integration_test.go` and `gitstore-api/internal/datastore/scylla/product_alpha_startup_preflight_integration_test.go`
- [X] T020 [US3] Add startup/readiness tests that reject incompatible writers and keep Product listing unavailable until schema, Namespace fences, CDC source, and mutation recovery are ready in `gitstore-api/internal/app/server_test.go`
  - The automatic marker rejects incompatible protocol state but cannot fence a process that ignores it; operational writer exclusion remains required.

### Implementation for User Story 3

- [X] T021 [US3] Keep the unversioned `gitstore` default and support explicit isolated-test/deployment keyspace overrides in `gitstore-api/internal/config/config.go`
- [X] T022 [US3] Automatically record protocol activation after migration and schema validation without treating the marker as Product readiness proof in `gitstore-api/internal/datastore/scylla/backend.go`
- [X] T023 [US3] Document automatic activation, preservation of existing rows, readiness gates, fix-forward recovery, and unsupported downgrade in `docs/architecture/datastore-resource-storage.md` and `docs/runbooks/scylla-projection-repair.md`
- [ ] T024 [US3] Close the feature specification only after alpha correctness blockers and T025 are complete in `specs/079-product-listing-recovery/spec.md`

**Checkpoint**: Activation is automatic and data-preserving; unproven Product data remains unavailable to active reads and mutations.

## Phase 6: Polish and Alpha PR Readiness

- [ ] T025 Run the focused datastore, Scylla integration, controller list/watch, and configuration tests; then run `make lint`, `git diff --check`, full default `make pr-ready`, and `graphify update .` using the selectors and workflow in `Makefile`
  - [ ] After a reviewed Product admission proof opens the gate, run the native app startup and claim-drift tests in `gitstore-api/internal/app/product_mutation_recovery_native_integration_test.go` against an owned Scylla fixture. Preserve Product create, point-read and list success assertions; show readiness before deleting the UID claim and fail-closed detection afterward using the replacement for the retired dirty-worker check.
  - [ ] Replace the obsolete dirty-round native test in `gitstore-api/internal/datastore/scylla/product_mutation_dirty_round_integration_test.go` with coverage of its supported cross-replica recovery and drift-detection guarantees before the full native suite is considered passing.
  - Native Scylla 3.0.8 tests on `127.0.0.1:19079` verified that incompatible legacy migration history is rejected before schema writes, preserving the schema inventory and migration ledger; a fresh explicitly configured `gitstore_v2` keyspace also migrated successfully. This is focused test evidence, not deployed qualification.
  - On 2026-12-18, focused native Scylla tests on release `3.0.8` initially failed because older fixtures did not establish coordinated activation and recovery readiness; after updating the fixtures, the listing, Namespace-retirement, CDC, activation, dependent-writer, and live controller-bridge checks passed.
  - Full default `make pr-ready` passed in an isolated snapshot matching the source tree after those fixture changes. Focused datastore, controller and configuration tests, `git diff --check`, and `graphify update .` also passed; graph extraction reported missing optional Terraform/HCL parsers.
  - These 2026-12-18 results are historical evidence from an isolated snapshot, not validation of the current final code/test batch. T025 validation was still outstanding at that time; see the 2026-12-19 entries below. T025 remains open because the final Scylla correctness blockers are unresolved.
  - On 2026-12-19, focused native tests on the recovery lead's batch passed the Product contract group (16 cases), `TestScylla_CatalogAdmissionsWaitForNamespaceFence` (count 3), partitioned listing/CAS, and focused Category membership/release cases. The batch included test fixtures and a dependent-state fix; hashes were `category_product_index.go` fdf1488b, `backend_test.go` cfcab3db, `contract_test.go` d7e54280, `scylla_test.go` 5653120f, and `docs/products/product-spec.md` 4032462c. The forward-only orphan race remains release-blocking. The Namespace conflict was unresolved at this point; its later fixture diagnosis is recorded under T029.
  - The no-failfast Scylla run was on the isolated snapshot before the final test changes (`backend_test.go` 385dc29f at run start), not this batch. It timed out after 60 minutes in migration setup; its failures are not full-suite results. The snapshot's later synchronized `backend_test.go` hash d1b4d97b is also not the batch hash above.
  - After this status amendment on 2026-12-19, final-tree `make lint`, `git diff --check`, and `graphify update .` passed. Graph update rebuilt 37,972 nodes and warned that the optional Terraform/HCL parser is unavailable.
  - Full default `make pr-ready` passed on 2026-12-19 in an isolated snapshot synchronized with the current code/test batch. The final status-only edits to these spec artifacts followed that run. The default target does not run Scylla-tagged integration tests, so this pass cannot resolve T016/T017 or establish full alpha correctness.
  - Keep T025 open until T028/T029/T030 are resolved and the required focused Scylla correctness checks pass on the final batch; do not treat default `make pr-ready` alone as alpha completion or PR readiness.
  - The dirty-round source, tests, and architecture text changed by the later baseline experiment were restored from the recorded pre-change `pr-ready-snapshot`. No native validation was run after restoration because the available owned Scylla fixtures could not start within memory limits; no shared fixture was reused.

## Deferred Production Qualification

These are separate production gates, not prerequisites for alpha PR readiness.

- [ ] T026 Add the smallest sustained `product/listing` capacity scenario using the retained 5,000,000-Product dataset and 250-item pages; verify 20 requests/second for 30 minutes, p95 ≤1s, p99 ≤3s, error rate <0.1%, and zero omissions, duplicates, or cross-Namespace results in `tests/capacity/`
  - The original retained 5M UID/Namespace-UID-bearing ownership-tied data reference is unavailable. A deployed run also requires a proven exclusive owner window, adequate resources and headroom, and credential/config evidence.
- [ ] T027 Qualify two-replica deployed recovery of 1,000 pending intents within 5 minutes, exact Scylla build, relevant fault/chaos cases, and protocol/readiness behavior before making production claims; follow evidence and ownership rules in `tests/capacity/README.md`
  - A fresh isolated owned fixture may be usable, but a deployed run still requires a proven exclusive owner window, adequate resources and headroom, and credential/config evidence.

## Dependencies and Execution Order

- Setup T001 precedes all Scylla integration work.
- Foundational T002 precedes T003; T004 precedes T005. Complete the foundation before story implementation.
- User Story 1 tests T006-T007 precede T008-T011. T008 supplies the authority source used by T010-T011.
- User Story 2 depends on User Story 1's authority layout. Tests T012-T013 precede T014-T018; Namespace retirement and all Product/dependent writers must use the same fence before declaring the story complete.
- User Story 3 depends on User Story 2's recovery/readiness path. Tests T019-T020 precede T021-T024.
- T025 follows all alpha implementation tasks. T026-T027 remain deferred production qualification and do not block T025.

## Parallel Opportunities

- **User Story 1**: Run T006 and T007 together after the foundation; the MemDB contract and Scylla integration tests use separate files.
- **User Story 2**: Run T012 and T013 together after User Story 1; Product mutation and Namespace/dependent-writer tests use separate files.
- **User Story 3**: Run T019 and T020 together after User Story 2; keyspace activation and startup-readiness tests use separate files.
- **Foundation**: T002 and T004 can run in parallel after T001 because they cover separate migration and shared-contract test files.

## Implementation Strategy

Deliver the ordered authority listing first as the MVP, then add durable claims, writer fencing, and restartable recovery, and finally activate the fresh keyspace contract. Keep capacity, soak, deployed two-replica recovery, and chaos evidence as explicit production gates; do not report them as passed from local tests.

## Phase 7: Alpha Correctness Follow-up

These release-blocking correctness items must be resolved before closing T016,
T017, T024, or T025. They do not replace the separate production gates T026–T027.

- [ ] T028 Establish complete, bounded deletion/ownership evidence for the forward-only Product/dependent-state orphan race; preserve newer owners, add a deterministic regression, and document whether the original incident cause is established in `gitstore-api/internal/datastore/scylla/category_product_index.go` and its focused tests
  - An owned native Scylla fixture (`2026.1.15-0.20261012.e56847478575`, advertised CQL release `3.0.8`) with two matching coordinated datastore replicas reproduced the protocol counterexample deterministically. Replica A created a Product and category membership, capturing the forward `INSERT ... IF NOT EXISTS` arguments and UID-claim generation 1. In the delayed-first variant, the forward row was removed while retaining its reverse row to simulate the forward request not yet having applied; the lost-acknowledgment variant retained the initially applied forward row.
  - Replica B then returned successful Product deletion. Both membership rows were absent, the UID claim advanced to generation 2 and `RELEASED`, and the Product point read returned `ErrNotFound`. Replaying the captured old forward conditional INSERT applied in both variants, leaving forward-only material after acknowledged deletion. This tests delayed protocol statements, not a fresh API retry that revalidates claims or a deployed physical network outage. No incompatible-writer assumption was needed: both datastore replicas used the same coordinated protocol.
  - Product authority, coverage and worker-lease generations cannot revoke that already-issued statement: its predicate checks only forward-row existence or resource version, not the Product's current generation or lease. The counterexample therefore survives any lease handover that leaves that SQL admissible; actual elapsed lease expiration was not separately exercised.
  - A native conditional batch attempting to combine the Product shard-fence update with the category-forward INSERT was rejected with `BATCH with conditions cannot span multiple tables (potentially executed: false)`. Existing Product fences are effective for same-partition authority writes but cannot atomically fence this different-table forward write.
  - A candidate mechanism would need bounded target preregistration under the Product fence, durable per-target retirement/generation predicates that reject delayed INSERTs and UPDATEs, and compatible writer, reader and recovery paths across replicas, lost acknowledgments, lease handover and UID reuse. Such an end-to-end mechanism and its mixed-writer activation contract are not established; no partial locking or unbounded scan workaround was implemented.
  - The task-owned temporary counterexample tests were removed after recording this evidence; no passing committed test enshrines unsafe orphan creation. The independently tested failed-forward-DELETE CAS guard remains: retained forward material causes a retryable error without deleting the reverse evidence. Complete deletion correctness remains a release blocker, and the original reported projection-not-ready incident cause remains unproven.
  - Subsequent candidate fencing code adds per-lifetime registration and permanent guards; an owned native test passed interrupted 129-target retirement through `CLOSED` and UID-claim release on another replica. This evidence does not establish full T028 completion or explain the original incident. Two simultaneous recoverers and actual UID reincarnation remain untested; Docker was unavailable for further native tests.
  - Permanent `ABSENT`/`RETIRED` forward guards create a separate unresolved listing-liveness blocker. Category reads scan physical guards before filtering and must honor finite query and lookup budgets. Enough historical guards before the next live Product exhaust those budgets and return `ErrProjectionNotReady` without a continuation cursor; retry repeats the same prefix. More than 4096 lifetime guards on one logical timestamp/UID group also exhausts the physical-row budget. The focused `TestCategoryProductPageErrorsAndWorkBudgets` passes and demonstrates bounded failure with simulated stale rows, not native history or successful recovery. Retiring guards is required to reject delayed writes, so deleting them or returning a partial page is not a valid fix. A bounded, crash-safe way to separate enumerable live material from permanent fencing, with stale-write and recovery proof, remains required.
- [X] T029 Diagnose and resolve the final Namespace `DeleteNamespace` ResourceVersion conflict in `TestScylla_DeletionIntentAndGuardedCompletionAcrossReplicas`, preserving the intended lifecycle/CAS contract and a focused native regression
  - Proven fixture cause: the earlier expected `ErrNamespaceNotEmpty` retirement abort intentionally advances the Namespace ResourceVersion to fence initial and recovery deletes in `abortNamespaceRetirement` / `fenceNamespaceRetirementVersion`. The test reused its pre-abort version at final completion.
  - The fixture now reloads the exact Namespace after the blocked attempt, asserts that its version advanced, and explicitly asserts `ErrConflict` for the stale version. The existing final completion still requires success with the refreshed version; no production Namespace behavior or retained deployment data was changed.
  - The exact native test passed once in 9.05s, then twice in 10.54s and 7.14s on a separate owned fixture. `TestCategoryProductZeroMembershipDeletionSurvivesRestart` and `TestCategoryProductDeletionDoesNotReleaseClaimsBeforeMembershipCleanup` also passed twice. The validated `backend_test.go` blob is `5cdd550a8a6f2be18093fe93682d787011eafdaf`; `category_product_index.go` remains `fdf1488b8dd17ddd9c8dbd0bda56781e8512870e`.
  - This resolves only the reported final-conflict fixture failure. It does not qualify all Namespace retirement paths, close T017, establish full CRUD/deletion correctness, or resolve the forward-only orphan blocker T028.

- [ ] T030 Rework slow Product dirty-baseline recovery without weakening freshness or drift detection; require rollback- and untracked-drift-safe evidence before certification
  - Publication ordering now transitions both intent-owned claims to LIVE before clearing the authority marker. This has not been validated against Scylla; interruption, takeover, delayed-writer and concurrent-list tests remain necessary. The admission gate remains closed.
  - Supported-writer terminal race correction: claim acquisition serially checks the frozen predecessor's exact durable intent key (the name claim uses its prior owner UID's queue shard). Any retained intent, including COMPLETE, blocks generation advancement until removal after both terminal claim publications. COMPLETE recovery only retires that queue row, without reacquiring authority or claims; existing generation/operation CAS predicates reject delayed grants. Focused unit tests cover interrupted publication, retained COMPLETE, read failure, prior-owner shard selection and delayed frozen snapshots; a native two-instance regression covers interruption before/after COMPLETE and a delayed original finisher. This correction does not prove the remaining admission/certification invariants or enable Product admission.
    - Validation: the normal Scylla package unit suite and focused `-race` claim tests passed. The native regression compiled with the `scylla` build tag but was not executed; no external database or shared deployment was accessed.
  - The unverified dirty-round source/test/doc edits were restored to the recorded pre-change snapshot; its v2 checkpoint and scan-start freshness behavior are back in place. No v3 `certified_at` compatibility or post-scan freshness code from the experiment remains.
  - Counterexample evidence remains unresolved, not passing qualification: a baseline with `baseline_at=1000` can be rejected at 1300 and accepted again after a wall-clock rollback to 1050; cross-replica clock skew has the same risk. Separately, raw deletion of authority and claims after their scan pages can evade revision replay and leave no rows for later claim scans. No atomic snapshot or universal mutation-capture proof currently closes this gap.
  - The targeted dirty-round test selection passed in the recorded pre-change snapshot (0.982s) and again in the live tree after the other lead's Category core types stabilized (0.436s). Earlier live compile attempts failed during that in-progress edit. Native tests remain outstanding: owned fixture startup attempts failed for insufficient memory; no fixture was reused and no retained state was accessed.
  - On 2026-12-20, read-only schema and implementation review confirmed that Product authority has CDC, but name and UID claim tables do not (`migrations/005_product.cql`). Product CDC feeds the resource watch journal, not a dirty-round certification fence (`catalog_cdc.go`). Coverage revisions and retained dirty records are atomically published with managed mutation intents (`product_mutation_coverage.go`), but out-of-band CQL does not participate. For a concrete missed-drift schedule, scan a valid authority row and its claims, delete both claims without a managed intent before their respective scan pages, and leave the authority row: those pages encounter no claim rows, the coverage revision does not change, and replay has no record. Product listing's authority hydration does not check those claims (`backend.go`, `product_mutation_drift_store.go`, `product_mutation_dirty_readiness.go`). A later recurring sweep may detect the violation; no immediate detection is established.
  - `TestProductDirtyCertificateGateFailsClosedForMockedPostScanDeletions` uses an in-memory counterexample to exercise the dirty-round state machine and the fail-closed admission gate. Its unchanged snapshot and zero replay calls follow from fixture construction, not verification of real deletions, CQL, CDC or a change barrier. `TestProductDirtyCertificateGateFailsClosedWithoutReadingClock` asserts that the gate does not read the mocked clock; it does not verify rollback or skew handling. `TestProductDirtyCertificateGateFailsClosedForReadAndWriteEntrypoints` checks the hard gate on those entrypoints. None provides the missing T030 proof.
  - Candidate requiring an end-to-end proof, not an implemented fix: durably retain bounded scan cursors and every intervening identity mutation from a verified starting frontier; replay contiguous per-shard records through a proven closing frontier before publishing, and pin the records needed by in-flight rounds until durable certified progress makes them unnecessary. Coordinate admission/backpressure with the existing dirty-log limit; sustained overload must fail closed rather than promise unconditional progress. Use a datastore-owned monotonic certificate generation and durable invalidation, not replica wall clocks, for fencing and stale-worker rejection. Such a generation alone cannot establish elapsed freshness or detect untracked writes.
  - The candidate additionally needs either datastore-enforced exclusion/fencing of every authority and claim writer, including delayed requests and repair paths, or complete mutation capture with a demonstrably gap-free synchronous read/certification barrier covering all three tables, stream generations, retention, deletion and restart. Existing Product-only asynchronous watch CDC supplies neither that coverage nor an atomic present-time barrier; CDC added to the claim tables alone would still leave the interval between a consumed frontier and a listing read. Requiring a real-time expiry additionally needs a proven trusted time/lease authority and clock assumptions, or a different contract that does not infer elapsed time from logical epochs. Preserve existing data during any activation and fail closed on missing frontier, retention gap, stale epoch or unproved writer. This architectural work and its interruption, >300-second scan, concurrent-write, untracked-delete, rollback/skew and retained-state tests remain open; no speculative implementation or native validation was performed in this review.
  - CDC feasibility review: the Product source is only `products_by_namespace_uid_shard`, configured with full pre/postimages and a 14-day CDC-log TTL; neither name nor UID claim table is CDC-enabled, and the Product consumer publishes watch-journal events rather than dirty-round evidence. The shared reader polls per-table/per-stream windows, persists progress as streams are consumed, applies a confidence window, and bounds restart catch-up by log retention; it has generation discovery but no synchronous all-stream drain/close-barrier API. A multi-table reader would still have separate table progress with no atomic cross-table frontier. Adding CDC to all three tables could expose changes but cannot prove a quiescent instant: writes can race after an observed frontier and before certificate/read admission, while raw CQL shares the unrestricted runtime principal and bypasses application locks. Changes older than the CDC TTL cannot be recovered from CDC after an outage. Under the stated threat model, neither the existing nor a CDC-only design is an enforced end-to-end barrier; no safe change was found to enable certification.
  - Threat-model review: FR-003 limits *automatic repair* to drift authorized by a matching durable intent; it does not exclude other identity violations from detection. FR-007 and PR-007 require unproven completeness and any active-store identity invariant violation to remain unavailable/visible and fail closed; FR-011 permits exceptional integrity decisions, not silent success. The plan similarly says an unapproved claim conflict must fail closed. Fresh-store activation and incompatible-writer exclusion are specified, but the spec does not exclude raw out-of-band writes or storage corruption from PR-007. Assuming those cannot occur would narrow that stated guarantee unless explicitly approved; the spec has not been changed to do so. Even under an approved closed-writer model, prove that all supported writes, delayed requests, recovery and repair preserve the invariant across partial failures and restarts; it cannot be assumed from intent publication alone.
  - Options remain conditional: (1) a closed, enforced writer boundary plus a proven invariant-preserving protocol could use existing durable revision/log state without necessarily adding CDC or schema, but needs complete writer/repair authorization and fencing, safe initial-state proof, durable replay/retention and a clock-independent readiness proof; it does not automatically cover storage corruption or privileged out-of-band changes. (2) To cover changes outside that boundary, require a storage primitive or architecture that atomically exposes or fences every authority and claim change to certification/readers; gap-detecting CDC for all three tables plus durable frontiers and retention is only a candidate, and an asynchronous frontier without a proven synchronous barrier cannot provide that guarantee. Neither the required barrier nor an appropriate alternative has been demonstrated on the supported Scylla build. Logical epochs alone are not time, and a replica-local timeout or a post-scan timestamp cannot establish rollback-safe expiry. No minimum schema addition is asserted without the protocol and database capability proof; retained data must not be reinterpreted or discarded.

T028 and T030 remain blockers for completion of T016/T017 and therefore T024 and T025; resolving the specific T029 fixture failure does not remove those blockers.
