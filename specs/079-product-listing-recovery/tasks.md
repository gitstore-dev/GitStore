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
- [X] T003 Add migration `023_product_authority_listing.cql` for full Product authority rows, Namespace-UID/shard fences, durable mutation intents, and generation-fenced name/UID claims in `gitstore-api/internal/datastore/scylla/migrations/023_product_authority_listing.cql`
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

- [ ] T008 [US1] Store and query the complete Product authority by Namespace UID, stable shard, creation timestamp, and UID; route `ListProducts` and point reads through authoritative rows and return explicit retryable errors when identity or completeness is unproven in `gitstore-api/internal/datastore/scylla/backend.go`
- [ ] T009 [P] [US1] Preserve the shared ordering, cursor validation, and bounded pagination contract in the development MemDB backend in `gitstore-api/internal/datastore/memdb/backend.go` and `gitstore-api/internal/datastore/memdb/schema.go`
- [ ] T010 [US1] Publish Product CDC events from the authoritative rows with the before/after image required by the durable watch journal in `gitstore-api/internal/datastore/scylla/catalog_cdc.go`
- [ ] T011 [US1] Verify cursor-before-list bootstrap, full-page enumeration, bounded replay, and fail-closed relisting against the new authority source in `gitstore-controller-manager/internal/listwatch/graphql_listwatcher.go`, `gitstore-controller-manager/internal/listwatch/runner.go`, and `gitstore-controller-manager/tests/contract/product_listwatcher_test.go`

**Checkpoint**: User Story 1 returns the complete ordered authority set with no list-projection rebuild or success-shaped partial response.

## Phase 4: User Story 2 - Preserve correct identity during concurrent changes (Priority: P1)

**Goal**: Make every Product mutation and dependent identity change recoverable, generation-fenced, and isolated from deleted or recreated Namespace incarnations.

**Independent Test**: Interrupt each mutation phase, race recovery with stale and delayed writers, delete/recreate a Namespace under the same name, then verify authoritative listings and lookup claims contain only the current committed state.

### Tests for User Story 2

- [ ] T012 [US2] Add failing interruption, duplicate-execution, lost-acknowledgement, late-response, claim-generation, conflicting-owner, and finite page/concurrency/retry/progress-bound tests for Product create/update/status/delete in `gitstore-api/internal/datastore/scylla/product_mutation_recovery_test.go`
- [ ] T013 [US2] Add failing tests using two independent Scylla-backed datastore/API instances sharing one keyspace for Namespace shard retirement races with Product and dependent translation/parent-status writes in `gitstore-api/internal/datastore/scylla/product_namespace_fence_test.go`

### Implementation for User Story 2

- [ ] T014 [US2] Persist Product name/UID claim generations and idempotent mutation intents with bounded discovery, CAS ownership, retry state, and sanitized conflict classes in `gitstore-api/internal/datastore/scylla/product_mutation_recovery.go`
- [ ] T015 [US2] Make Product create, update, status update, delete, compensation, and lookup validation use the persisted intent and generation-fenced claims in `gitstore-api/internal/datastore/scylla/backend.go`
- [ ] T016 [US2] Require the same Namespace-UID/shard lifecycle fence for translation and parent-status Product writers, and validate or clean UID-scoped dependent state in `gitstore-api/internal/datastore/scylla/translation_targets.go`
- [ ] T017 [US2] Initialize all 64 Namespace shard fences before activation and retire them resumably before releasing a Namespace name in `gitstore-api/internal/datastore/scylla/backend.go`
- [ ] T018 [US2] Run bounded startup/resume and recurring pending-intent verification with duplicate-safe multi-replica execution, active shard coverage/readiness, age/depth/retry metrics, and fail-closed handling when drift lacks an authorizing intent in `gitstore-api/internal/app/product_mutation_recovery.go`, `gitstore-api/internal/app/server.go`, and `gitstore-api/internal/datastore/scylla/product_mutation_recovery.go`

**Checkpoint**: All Product writers share the durable identity fence; restart and retry converge without manual repair or stale Namespace attachment.

## Phase 5: User Story 3 - Activate the new alpha data contract automatically (Priority: P2)

**Goal**: Activate a fresh keyspace contract, preserve the prior store outside active paths, and enable listing only after schema and recovery readiness.

**Independent Test**: Seed a prior-alpha keyspace, activate the new generation, and verify that the old keyspace is unchanged and never used by active reads, writes, CDC, or recovery.

### Tests for User Story 3

- [ ] T019 [US3] Add failing configuration and migration tests proving the fresh active keyspace is selected and the prior keyspace remains unchanged and unreferenced in `gitstore-api/internal/datastore/scylla/migration_test.go` and `gitstore-api/internal/config/config_test.go`
- [ ] T020 [US3] Add startup/readiness tests that reject incompatible writers and keep Product listing unavailable until schema, Namespace fences, CDC source, and mutation recovery are ready in `gitstore-api/internal/app/server_test.go`

### Implementation for User Story 3

- [ ] T021 [US3] Set the new development default keyspace generation and preserve explicit configuration overrides in `gitstore-api/internal/config/config.go`
- [ ] T022 [US3] Gate activation and listing readiness on schema validation and recovery readiness without reading, writing, migrating, or purging the retained prior keyspace in `gitstore-api/internal/app/server.go` and `gitstore-api/internal/datastore/scylla/backend.go`
- [ ] T023 [US3] Document coordinated activation, incompatible-writer exclusion, retained-store handling, fix-forward recovery, and unsupported downgrade in `docs/architecture/datastore-resource-storage.md` and `docs/runbooks/scylla-projection-repair.md`
- [ ] T024 [US3] Close the implemented feature specification in `specs/079-product-listing-recovery/spec.md` in the same PR that first makes its core contract effective

**Checkpoint**: Fresh-store activation is explicit and fail-closed; old data remains preserved but is outside the active runtime.

## Phase 6: Polish and Alpha PR Readiness

- [ ] T025 Run the focused datastore, Scylla integration, controller list/watch, and configuration tests; then run `make lint`, `git diff --check`, full default `make pr-ready`, and `graphify update .` using the selectors and workflow in `Makefile`

## Deferred Production Qualification

These are separate production gates, not prerequisites for alpha PR readiness.

- [ ] T026 Add the smallest sustained `product/listing` capacity scenario using the retained 5,000,000-Product dataset and 250-item pages; verify 20 requests/second for 30 minutes, p95 ≤1s, p99 ≤3s, error rate <0.1%, and zero omissions, duplicates, or cross-Namespace results in `tests/capacity/`
- [ ] T027 Qualify two-replica deployed recovery of 1,000 pending intents within 5 minutes, exact Scylla build, relevant fault/chaos cases, and coordinated activation readiness before making production claims; follow evidence and ownership rules in `tests/capacity/README.md`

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
