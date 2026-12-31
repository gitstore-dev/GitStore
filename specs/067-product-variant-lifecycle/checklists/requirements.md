# Specification Quality Checklist: ProductVariant Full Lifecycle

**Purpose**: Validate specification completeness and quality before proceeding to planning

**Created**: 2026-10-09

**Updated**: 2026-11-23

**Feature**: [spec.md](../spec.md)

## Content Quality

- [x] No implementation details (languages, frameworks, APIs)
- [x] Focused on user value and business needs
- [x] Written for non-technical stakeholders
- [x] All mandatory sections completed

## Requirement Completeness

- [x] No [NEEDS CLARIFICATION] markers remain
- [x] Requirements are testable and unambiguous
- [x] Success criteria are measurable
- [x] Success criteria are technology-agnostic (no implementation details)
- [x] All acceptance scenarios are defined
- [x] Edge cases are identified
- [x] Scope is clearly bounded
- [x] Dependencies and assumptions identified

## Feature Readiness

- [x] All functional requirements have clear acceptance criteria
- [x] User scenarios cover primary flows
- [x] Feature meets measurable outcomes defined in Success Criteria
- [x] No implementation details leak into specification

## Notes

- Review iteration 8 (2026-11-23): added Story 10, FR-045 through FR-050 and SC-022 through SC-024 for #492's keyed inline CHOICE structural slice, matching planned Product/Variant schema contracts, canonical evidence and Translation descriptors. Reusable attributes and remaining draft/default/publication design stay deferred. Initial-alpha, dependency-late admission and deferred segmentation/runtime pricing remain unchanged; no runtime implementation is claimed.
- The named Git/Admin operations, condition values, shared concurrency/freshness boundaries, existing durable-work contracts and capacity/chaos commands are required product or repository acceptance contracts, not new implementation prescriptions. No language, framework, new storage layout or controller algorithm is selected.
- The user confirmed atomic rejection of combined Product/variant deletion and fail-closed current-state reads. Both decisions are recorded under Clarifications; historical replay remains evidence, not a current-readiness lease.
- Admission and readiness are distinct: a variant can precede its Product and a Translation can precede its permitted target. Conditions expose unresolved checks; dependency arrival/bootstrap/recovery drives convergence without an author edit. This does not bypass known-invalid rejection, authorization, owning-container requirements or UID/deletion guards.
- #467 is covered by Story 3, FR-012/013/028 and SC-003/011, including reads before controller observation. Withholding resolved parent state must not remove blocking ownership or mutate stored status.
- FR-001 through FR-007 map to Stories 1/2; FR-008 through FR-014 to Stories 2/3; FR-015 through FR-017 to Stories 4/5; FR-018 through FR-021 to Story 5; FR-022 through FR-024 to Stories 2/3/5/6 and the scope boundaries.
- FR-025/026/028 map to Stories 2/3; FR-027 to Story 4; FR-029 to Story 5; FR-030 to Story 7; FR-031/032 to Stories 2/6. These cover candidate validation, identity/version-bound writes, read freshness, authorization revocation, Translation preservation, active reconciliation and initial deployment/populated-state recovery.
- The runtime baseline explicitly identifies missing mutations/reconciliation, immediate deletion, condition-only semantic validation, silent admission skips, combination-claim gaps and unbounded nested hydration. Existing durable watches, SKU reservations, ownership and Translation fencing are preserved, not reimplemented.
- Implementation outcomes are SC-001 through SC-006, SC-010 through SC-014 and SC-016 through SC-024, including focused concurrency/recovery, optional-SKU transitions/repair, CEL/pricing, keyed inline schema/identity/Translation validation and the full default `make pr-ready`. Production outcomes are SC-007 through SC-009 and SC-015; sustained-load, full deployed fault/replacement and populated-state recovery qualification may be explicitly deferred with owners/follow-ups, not reported as passing.
- ADR 0005 remains Accepted. The implementing plan must include reconciliation of outdated wording/index claims and spec closeout after verified implementation; this documentation-only refresh does not change ADR status or claim runtime delivery.
- Scope preserves existing pricing/inventory/media data while excluding their unimplemented runtime subsystems, publication work, and Git replication.
- Story 8, FR-033 through FR-038, the two state tables and SC-016 through SC-018 cover optional-SKU manifests/Admin inputs and nullable reads, absent-value semantics, non-empty uniqueness/lookup, first-assignment immutability, concurrency/retry, final-removal claim release and legacy repair. Full replacement omission differs explicitly from patch omission; no silent normalization or SKU migration override is introduced.
- FR-036/037 require reuse of a suitable existing engine or delivery of a reusable resource-neutral engine, deterministic guarded decisions, non-variant contract coverage and integration with existing authorized CAS/claim/finalizer/durable-work boundaries. No new workflow store, queue or migration of unrelated resource kinds is required.
- FR-045 through FR-050 scope stable keyed inline CHOICE definitions/selections here. FR-006/007 preserve #492's remaining reusable/type/role, no-axis/default and incomplete-draft/release-selection design. SKU and titles are never option identity; no incidental empty-combination policy is imposed.
- FR-045 and SC-022 follow merged #549: authored `Choice`, GraphQL `CHOICE`, explicit typed roundtrips and non-enum preservation. No new legacy alias or global case folding is introduced.
- #500's four catalog examples are validation/documentation scenarios, not specialized runtime implementations. Declarative capability/release gates remain an explicit tracked handoff to Proposed ADRs 0014/0015; the reusable transition engine does not implement those proposals or justify closing all of #500.
- Story 9, FR-039 through FR-044 and SC-019 through SC-021 cover Boolean type-checking under a versioned static profile, finite validation budgets/cache keys, exact decimals/currency/name/range checks, safe legacy reads and content/profile-bound evidence. FR-006/010 distinguish structural pricing validity from price applicability and preserve pricing absence without requiring CEL.
- Existing strategy, time-window ordering and quantity-range checks are preserved, not reported as missing. Parsed-expression counts must not claim compilation; malformed stored amounts must not become zero. Planning records profile/grammar/catalog/limit values and compatible activation before implementation.
- The runtime contract itself, not only its implementation, is deferred: context binding, evaluation/errors, empty `All`/`Any`, selection/ties/stacking, strategy-specific sign/percentage/tiering, currency rounding and quote reproducibility need a separate owned tracked design. Structural acceptance does not decide them; no pricing engine is added to the lifecycle-engine requirement.
- Items marked incomplete require spec updates before `/speckit.clarify` or `/speckit.plan`.
