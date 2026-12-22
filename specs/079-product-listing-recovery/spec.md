# Feature Specification: Safe Product Listing Recovery

**Feature Branch**: `619-product-listing-recovery`  
**Created**: 2026-12-10  
**Status**: Incomplete (alpha implementation; correctness blockers remain)
**Input**: User-approved architecture-wide redesign of PROD-3 Product namespace listing recovery

Previous core alpha and full-readiness results are historical, not evidence that
the current alpha is complete. Product/dependent-state deletion safety and
dirty-baseline recovery remain release-blocking; track T016/T017 and T028/T030.
T029 resolved a specific Namespace test-fixture conflict, not all Namespace
correctness. T025 remains open: default `make pr-ready` passed in an isolated
snapshot, but excludes Scylla-tagged integration tests and does not resolve
these blockers. Production qualification also remains open pending T026–T027.

## User Scenarios & Testing

### User Story 1 - Complete Product listings after recovery (Priority: P1)

As a catalog user, I need namespace Product listings to remain complete and correctly ordered after service restarts or interrupted Product mutations, so I can discover every committed active Product without manual projection repair.

**Why this priority**: Missing Products break catalog completeness and can make dependent resources appear unresolved.

**Independent Test**: Create a namespace with Products, interrupt a durable Product mutation between its identity and authority steps, restart the service, and verify that recovery completes the authorized mutation and paginated results contain each committed active Product exactly once in the established order.

**Acceptance Scenarios**:

1. **Given** a Namespace with committed Product authority rows, **When** listing runs after startup or mutation recovery, **Then** every active, identity-proven Product is returned exactly once in the established order directly from Product authority.
2. **Given** a listing page boundary with equal Product timestamps, **When** a client follows every cursor page, **Then** no Product is skipped or duplicated.
3. **Given** a durable Product mutation that stops between persisted steps, **When** automatic recovery resumes it, **Then** the listing reflects only the committed authoritative state without requiring an operator to rebuild a listing projection.

### User Story 2 - Preserve correct identity during concurrent changes (Priority: P1)

As a catalog user, I need Product creation, update, and deletion to remain correctly reflected while durable mutation recovery is running, so an old or delayed operation cannot hide a valid Product or make a deleted Product reappear.

**Why this priority**: Incorrect recovery can corrupt resource identity and return stale or incomplete catalog data.

**Independent Test**: Interleave durable mutation recovery with Product writes, Namespace deletion and recreation, retries, and delayed operation completion; verify that results reflect only the current Namespace incarnation and committed Product state.

**Acceptance Scenarios**:

1. **Given** a Product mutation concurrent with recovery, **When** both operations complete or retry, **Then** the final listing matches authoritative Product state.
2. **Given** a namespace is deleted and recreated with the same name, **When** recovery processes retained Product data, **Then** no Product is attached to the new namespace without proof of its incarnation.
3. **Given** a repair operation whose outcome is uncertain, **When** it resumes, **Then** it does not overwrite a newer mutation or resurrect a deleted listing entry.

### User Story 3 - Activate the new alpha data contract automatically (Priority: P2)

As a deployment operator, I need the configured Scylla keyspace to activate automatically without operator-selected keyspace switching, while preserving all existing rows and keeping unproven Product data unavailable.

**Why this priority**: The user has explicitly chosen not to support prior-alpha data or manual adjudication while the product is in alpha. Normal activation and recovery must be automated, and prior state must not be silently deleted.

**Independent Test**: Start against an unmarked populated keyspace, verify startup preserves its rows and records the active protocol marker, then verify Product operations remain closed until identity and coverage proof exists.

**Acceptance Scenarios**:

1. **Given** an unmarked keyspace with existing rows, **When** automatic activation occurs, **Then** startup preserves those rows and does not treat the activation marker as proof that Product data is ready.
2. **Given** readiness proof exists, **When** a Product is created under the current contract, **Then** it is discoverable only under its proven Namespace incarnation.

### Edge Cases

- Existing Product authority lacks immutable namespace-incarnation evidence.
- Namespace names are reused after deletion while older Product authority remains unproven.
- A namespace is deleted or recreated during a multi-page recovery.
- A create reservation, update, delete, compensation, or delayed retry races with recovery.
- Equal timestamps, deleted cursor boundaries, skewed shards, and empty namespace pages occur.
- Recovery crashes after changing one persistent structure but before advancing progress.
- An ambiguous Product exists while other namespaces remain healthy.

## Requirements

### Functional Requirements

- **FR-001**: The system MUST provide complete, ordered, cursor-paginated Product listings for each active namespace after recovery completes.
- **FR-002**: The system MUST make Product identity mutations and any dependent lookup-state convergence resumable after process interruption and MUST bound work, memory, retries, and progress per recovery unit.
- **FR-003**: The system MUST automatically converge recoverable Product lookup or dependent-state drift authorized by a matching durable mutation intent without routine operator repair. Product listing completeness MUST come from authoritative Product rows, not a separately repaired listing projection.
- **FR-004**: Recovery MUST preserve Product and namespace identity across create, update, delete, retry, compensation, and namespace deletion/recreation.
- **FR-005**: Alpha activation MUST automatically record the current protocol for the configured keyspace after applied migration history and current schema validation succeed. Activation MUST preserve existing rows in place and MUST NOT require an operator-selected retained-keyspace setting.
- **FR-006**: The system MUST NOT migrate, reinterpret, adjudicate, or reassign prior-alpha Product records as part of this feature. New active records MUST carry sufficient immutable identity to distinguish Namespace incarnations.
- **FR-007**: The system MUST expose an explicit retryable unavailable or incomplete result rather than return a success-shaped partial listing while the affected listing is not proven complete.
- **FR-008**: Existing Product ordering, cursor behavior, authorization, and namespace isolation MUST remain compatible.
- **FR-009**: Migration and activation MUST preserve existing data, reject incompatible migration history and schema before exposing the datastore, exclude incompatible mixed writers, and use documented fix-forward recovery; downgrades are unsupported unless separately proven.
- **FR-010**: Existing data MUST NOT be automatically purged, copied, or rewritten during activation; any later retention or deletion policy is outside this feature.
- **FR-011**: Normal activation, startup, interruption recovery, drift detection, and projection convergence MUST require zero routine operator repair commands. Operator action is limited to exceptional failures that cannot be resolved without an explicit data-integrity decision.

### Production Requirements

Declare affected profiles/providers. The production-capable Scylla-backed API and controller listing path are in scope. MemDB remains a development/test provider and is exempt from distributed failover requirements, while shared ordering and pagination behavior must remain covered by local contract tests.

- **PR-001 Replica Safety**: Concurrent production API/controller actors MUST observe one durable recovery state and must not allow stale workers or delayed writers to publish obsolete listing state. The development MemDB provider has no distributed-state or failover contract.
- **PR-002 Multi-User Security**: Namespace isolation MUST be preserved during normal listing, recovery, and diagnostics. Diagnostics MUST NOT disclose Product contents across namespaces.
- **PR-003 Capacity**: The design MUST support the repository's declared 5,000,000-Product production dataset without whole-catalog in-memory recovery or unbounded namespace scans.
- **PR-004 Backpressure**: Recovery MUST use bounded pages, concurrency, retries, and timeouts; overload or active-store identity conflicts MUST be explicit and MUST NOT be reported as successful completeness.
- **PR-005 Capacity Evidence**: Reuse existing Product lifecycle and five-million-Product retained-dataset fixtures where applicable. Because the current `product/lifecycle` profile does not measure sustained paginated listing, define the smallest justified listing extension during planning. Production capacity claims require a correctness verifier that detects omissions, duplicates, stale incarnations, and unbounded work.
- **PR-006 Fault Recovery**: Existing owned restart/failure-injection scenarios MUST cover interrupted repair, lost responses, retries, and delayed writes. Deployed chaos or capacity qualification is a separate production gate.
- **PR-007 Recovery Integrity**: Recovery MUST never silently omit an active Product, attach data to a different namespace incarnation, or resurrect an explicitly deleted Product. Any active-store identity invariant violation MUST remain visible and fail closed.

Initial unreleased-alpha activation may use a coordinated maintenance window that excludes incompatible binaries, preserves existing data, and uses fix-forward recovery. The implementation MUST NOT claim rolling compatibility or introduce prior-release migration/downgrade guarantees without evidence.

### Key Entities

- **Namespace incarnation**: A particular lifetime of a namespace, distinct from another namespace later created with the same name.
- **Product authority**: The retained authoritative Product state and its proven namespace ownership.
- **Product listing**: Ordered discovery of active Products within one immutable Namespace incarnation.
- **Recovery operation**: Durable bounded progress and ownership state for completing Product identity mutations and reconciling dependent lookup state.
- **Unproven prior-alpha data**: Existing Product records without current immutable identity evidence; preserve them, but do not expose or mutate them as active Products unless the current proof gates succeed.

## Success Criteria

### Measurable Outcomes

- **SC-001 (Implementation/PR readiness)**: After recovery completes, tests over every page boundary return 100% of identity-proven active Products exactly once and in the established order.
- **SC-002 (Implementation/PR readiness)**: Injected interruptions at every durable recovery phase resume to the same complete result without operator projection repair.
- **SC-003 (Implementation/PR readiness)**: Concurrent mutation, retry, deletion, and namespace-recreation tests produce zero stale or cross-incarnation Product entries.
- **SC-004 (Implementation/PR readiness)**: Recovery tests enforce explicit finite limits for page size, concurrent work, retries, and persisted progress at the declared dataset envelope.
- **SC-005 (Implementation/PR readiness)**: The prior-alpha store remains unchanged and is not consulted by active Product listing or recovery paths after activation.
- **SC-006 (Production qualification)**: At the declared production dataset and multi-actor topology, recovery demonstrates bounded convergence and correctness; this remains a production gate and is not implied by local development-provider tests.
- **SC-007 (Production qualification)**: Coordinated initial-alpha activation preserves retained data, excludes incompatible writers, and reaches verified readiness before listing traffic is enabled.
- **SC-008 (Implementation/PR readiness)**: Normal startup, detection, resume, and recovery complete without an operator executing a projection-repair runbook.

