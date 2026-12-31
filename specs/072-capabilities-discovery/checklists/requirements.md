# Specification Quality Checklist: Deployment Discovery and Self Access

**Purpose**: Validate specification completeness and quality before proceeding to planning

**Created**: 2026-11-20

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
- [ ] Feature meets measurable outcomes defined in Success Criteria
- [x] No implementation details leak into specification

## Notes

- The 2026-12-30 discovery/configuration audit verifies T001–T003/T005–T011
  with a failing-before/passing-after Git trailing-slash template fix,
  focused config/discovery/app races, subsequently approved full config/discovery
  races and vet/staticcheck for config/discovery/app. Independent read-only
  review found no significant issues. T055's ADR preservation is also verified.
  T004's owned deployment/proxy acceptance and T013's full-default readiness
  remain open; no opt-in skip or local fixture is treated as deployed proof.

- Deployment reachability is resolved: discovery requires an Admin process; a proxy may expose only its discovery path while keeping Admin GraphQL private. Deployments without an Admin process do not provide discovery. See [plan research](../plan.md#phase-0--research).
- Disclosure flags remain authoritative, including Admin aliases and dependent login references. The operator owns proxy allowlisting and direct-listener isolation; bootstrap-pending discovery remains unavailable even though post-bootstrap AuthZ/datastore readiness alone does not invalidate a valid snapshot.
- Existing API/protocol names, error extension paths, and repository-mandated capacity commands are contract constraints and source evidence, not a prescribed implementation stack or new wire schema. User-visible stories explain their purpose; exact response fields and transport remain planning work.
- Coverage: Story 1 and SC-001 cover FR-001 through FR-005 and FR-020; Story 2 and SC-002 cover FR-006 through FR-010; Story 4 covers FR-018 and FR-019; Story 3 and SC-003 cover FR-013 through FR-017. FR-011 records the exclusion of search/capability implementation from this feature. FR-012 and FR-021 are covered by rollout/cache edge cases, PR-001, and SC-005; FR-022 is an implementation documentation deliverable.
- PR-001 through PR-007 and SC-005 through SC-007 define replica, isolation, bounded-load, overload, and recovery acceptance. Numeric targets are explicitly proposed and unmeasured. New discovery/self-review capacity probes are not represented as already implemented.
- The original specification-readiness review changed no application code.
  The integrated branch now contains implementation, but that is not evidence
  of complete feature acceptance or production qualification. The measurable
  outcomes item remains open pending the final integrated checks and applicable
  qualification; other checked items assess specification quality only.
- Revalidated for explicit pre-registration: Story 2, FR-008/FR-023/FR-024, and SC-002 require operator-configured client identity and registration-specific grants/scopes/callbacks/resource target. Provider metadata is a client reference, not evidence that a specific registration can use an issuer-advertised flow. RFC 7591 and client metadata fields do not become usable bootstrap methods merely by appearing in provider metadata.
- Revalidated for FR-025/SC-008: initial delivery must follow existing contract-family conventions, including versioned self-review requests, and include normal-path convention/no-effect/parity checks. The plan must promote rather than permanently duplicate proposed SDL; generated-source freshness is not treated as semantic conformance.
- Corrected top-level contract coverage: apiVersion/kind/metadata on all new root object types; exclusive spec/status or direct-body placement; #40 Condition/resolved new status types; softwareVersion distinct from contract apiVersion; existing decision evidence reused under resolved. Computed projections must not fabricate persisted metadata or reconciliation facts. Structural AST validation is required in addition to SDL syntax validation.
- Shared ObjectMeta/ObjectMetaInput reuse and no new query Payload types are explicit gates. Self-review queries return a direct ordered list; computed metadata can be null without inventing stored facts or introducing another metadata schema.
- FR-026 derives batch scope from safely resolved targets and canonical action definitions; no explicit scope/Boolean sentinel or expanding per-kind selector union. Acceptance covers same-scope cross-kind success, ID/path parity, mixed/unknown scope rejection and namespace-incarnation races before one capture.
- Issue #40 is open; its status shape informs the convention but completion of its broader catalog-frontmatter initiative is not a prerequisite. Existing Admin `ObjectMeta` and `Condition` are reusable.
- Selector simplification removes name/create and tier/visibility inputs; missing proposal facts produce REVIEW_CONTEXT_REQUIRED, never a fabricated decision. #589 supplies descriptive query arguments/direct returns. FR-027/SC-009 describe runtime-derived endpoint protocols and credential-delivery bindings referencing shared login profiles, with handler/scheme/audience and WebSocket init compatibility fixtures; only external addresses and disclosure choices are duplicated as explicit publication configuration.

- **Pending T005/T007 behavior:** do not configure or advertise search terms, recommendations or generic optional capability selections. PR #601 is open and owns planning shared query, planner and provider search capability through the existing Spec 072 discovery contract. No separate capability API or search implementation is included; recommendations remain provisional and unadvertised until their owning contracts exist.

- The 2026-12-31 alignment reopened T001, T006, T007 and T021 because the previous explicit endpoint/password-binding configuration model does not prove runtime inference or snapshot-output parity. Preserve the existing Admin disclosure, unsupported-placeholder exclusion, OIDC freshness and bearer/WebSocket connection-init tests; no unchecked acceptance task is complete without new evidence.

- Review cleanup: direct versioned input list, no key/check wrapper; namespacePath versus inNamespace distinguishes resource/context; targetRef reuses CatalogObjectReference instead of loose namespace/ID/name fields. Indexed errors preserve batch correlation.

- Integrated reconciliation (2026-12-29): configuration tasks T044/T045 and
  T047–T049 have unchanged implementation/contract coverage with existing
  passing verification evidence. T050 remains implemented. T017 is now verified
  by final integrated OIDC/Git/GraphQL/both-WebSocket-protocol race checks after
  integrating lower commit `fc79caad` and main's squash commit. At source
  `0e947fb9e7f17529f20c60b61eb1caa6266e952e`, on 2026-12-29,
  `CAPABILITIES_DISCOVERY_TEST_RUN=0 TMPDIR="$PWD/.gitstore/t046/test-scratch" make test build _check-licenses _check-credentials`
  failed in the startup mock using default port 50051. The complete recipes
  passed at 23:34:27–23:45:41 CET only with
  `CAPABILITIES_DISCOVERY_TEST_RUN=0 GIT_GRPC_PORT=0 TMPDIR="$PWD/.gitstore/t046/test-scratch" make test build _check-licenses _check-credentials`.
  This preserves the mock's early-Git-failure path without accepting a shared
  default-port listener; it does not exercise successful TCP readiness or a
  real deployment and is not an unmodified-default pass. No further default-port
  run was attempted because safe isolation from shared resources was unverified.
  Logs record timestamps/output, not the environment prefix; exact commands
  are taken from the executed tool requests.
  Normal-path schema/registry/drift checks verify T051, and
  final configuration/authorization/API-reference review verifies T052.
  The owned T046 integration/lifecycle probes are opt-in and skip unless
  explicitly selected; they were not executed by that command. Actual deployed
  metadata expiry/recovery is unverified. Rust fmt/clippy subsequently passed
  according to separately supplied review evidence, not a rerun here.
  T024/T029/T037/T038 are independently verified against the integrated source
  and already observed passing schema/order, generation-freshness, authorization,
  redaction, digest/deadline/bounds, absence/no-effect and admission tests.
  T029's authoritative `me` is in `shared/schemas/admin/auth.graphqls:158–159`,
  with the planning pointer and generated fields present.
  T025 subsequently passed its normal resolver-package race selection after
  correcting a misplaced test-function boundary. It now explicitly rejects
  subject/group overrides on `me` and in literal/variable review inputs before
  directory, capability, capture, pin or namespace-read effects, alongside the
  authenticated/anonymous/malformed/expired and trusted UserDir cases.
  Opaque Namespace/Product reference regressions and existing operation parity
  checks passed in the standard resolver package. A new real OPA operation-bound
  principal/full-snapshot comparison is component/SPI evidence only, not deployed
  T056 qualification.
  Clause-by-clause source/test verification also closes T026/T028/T030–T034
  and T039–T041. These are implementation/component obligations; T027's
  separately specified integrated acceptance and the full-default readiness
  tasks remain open.
  T013/T023/T036/T043/T046/T053 remain open for their exact readiness or deployed
  obligations. No unmodified-default readiness pass is claimed.
  See [the task reconciliation](../tasks.md#integrated-evidence-reconciliation-2026-12-29)
  for exact remaining obligations; no unrun test is represented as passing.
