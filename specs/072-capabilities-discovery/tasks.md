# Tasks: Deployment Discovery and Self Access

**Inputs**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, and `quickstart.md` in `specs/072-capabilities-discovery/`.

**Execution**: These are implementation obligations, not evidence of shipped behavior. A checked task records only the evidence stated for that task; it is not proof of full feature acceptance or production qualification. Write and verify failing contract/integration tests before each implementation. Paths below identify existing owners or proposed new files. Follow the applicable component instructions before editing. Each PR is independently reviewable and includes working behavior, focused tests, documentation, generated artifacts where applicable, `graphify update .`, and the full default `make pr-ready`.

**Parallelism**: A (US3), B (US1 and US4 discovery), and D (US4 diagnostics) can start independently in separate branches/worktrees based on HEAD, using the current main checkout as the read-only authoritative source for any uncommitted planning. Starting does not require those planning changes to be committed. Before submission, the planning baseline must be committed and merged into the target base, and each code branch rebased onto it; do not submit branches that lack that baseline. Do not edit the shared main worktree from implementation branches. C (US2) depends on B; E (US4 configuration and integration) depends on A–D. `[P]` marks only tasks with independent files and no unfinished task prerequisites; it does not authorize concurrent edits of shared files.

**Shared-file integration sequence**: Develop A and D concurrently but integrate A before D. After A merges, rebase D on A and the planning baseline, reconcile authored SDL and planning pointers in `shared/schemas/admin/` and `specs/072-capabilities-discovery/contracts/admin.graphqls`, then regenerate GraphQL and applicable authorization catalogs and rerun D's tests and PR gate; never hand-merge generated output. E rebases on all A–D, reconciles authored schemas/catalogs after each predecessor integration, regenerates the affected GraphQL and authorization outputs, and reruns its tests and PR gate. B integrates independently; C rebases on B. Coordinate overlapping `gitstore-api/internal/admin/graph/resolver/`, schema and generated files without discarding predecessor behavior. D/E both add authorization actions; C extends B's discovery/configuration.

**Scope**: No new datastore, service, Git HA, or speculative compatibility machinery. Development-only memdb, rbac-local and static-users do not establish distributed-provider support; production-capable paths retain replica correctness and bounded-work requirements. Production qualification is separate from alpha PR readiness and no qualification is claimed here.

## Phase 1 — Setup

There is no shared implementation setup PR: existing contracts and tooling are the starting point. Each owner reads the scoped instructions and uses an isolated branch/worktree without overwriting existing planning changes.

## Phase 2 — Foundational prerequisites

There is no blocking shared runtime foundation. Contracts in `contracts/` are the proposed authority until the implemented fragment is promoted to runtime SDL in its owning PR. No public registration may claim an unimplemented feature.

## Phase 3 — US1: Find Published Services Before Login (P1; PR B)

**Goal**: An unauthenticated client bootstraps from the Admin-only discovery route and receives only explicitly disclosed external addresses and runtime-supported protocols, simple password login, and credential deliveries.

**Independent acceptance**: Exercise multiple origins and path-rewriting proxy, connect using returned addresses, verify disclosure suppression and direct Admin/other-path isolation; discovery remains usable after bootstrap during unrelated AuthZ/datastore readiness failure.

### Tests first

- [X] T001 [P] [US1] Add publication/config decoding and validation tests for explicit external URLs/templates, disclosure flags and limits; assert endpoint protocols, password login and credential delivery are inferred rather than configured, and the required feature floor is validated in `gitstore-api/internal/config/discovery_test.go`.
- [X] T002 [P] [US1] Add public HTTP contract tests for bootstrap-pending 503/no-store while management remains gated; after bootstrap, independently degrade datastore and AuthZ readiness and verify a valid snapshot still serves without request-time datastore access; also cover disabled/invalid states, 200/304/HEAD/OPTIONS, expiry, CORS, forged headers and redaction in `gitstore-api/internal/discovery/http_test.go`.
- [X] T003 [P] [US1] Add aggregate admission and bounded inventory tests across distinct limiter keys, saturation and independent Admin budgets in `gitstore-api/internal/discovery/limits_test.go`.
- [X] T004 [P] [US1] Add actual Git and GraphQL HTTP/WebSocket runtime capability-inference, unsupported-delivery, no-Admin route and proxy isolation tests in `tests/integration/discovery_test.go`; verify WebSocket bearer authorization is delivered through connection initialization.
- [X] T005 [P] [US1] Add parity tests for inferred provider/login and endpoint behavior, placeholder exclusion, absent A self-review, and absence of search/recommendation entries; with Admin disclosure disabled, assert all Admin endpoint aliases and protocol variants plus dependent login choices/references are suppressed in `gitstore-api/internal/discovery/registry_test.go`.

### Implementation

- [X] T006 [US1] Define and validate `api.discovery` publication, CORS/admission and explicit external-address settings using existing Viper mapping in `gitstore-api/internal/config/config.go`; reuse `AdvertisedEndpoints.Validate` and `Disclosed` from `gitstore-api/internal/config/roles.go` as disclosure authority, and do not add operator settings that duplicate runtime provider, protocol, password-login or credential-delivery behavior.
- [X] T007 [US1] Implement typed bounded registrations and infer endpoint roles/protocols, supported credential deliveries and simple password login from active endpoint/provider owners; exclude unsupported placeholders and reject duplicate or unknown references in `gitstore-api/internal/discovery/registry.go`. Do not add search terms, recommendations or generic capability selections: PR #601 is open and owns planning shared query, planner and provider search capability through this existing discovery contract, with no separate capability API or search implementation.
- [X] T008 [US1] Build canonical immutable public snapshots, deterministic revision/ETag, bounded TTL and output size, and invalidation on withdrawal or invalid configuration in `gitstore-api/internal/discovery/snapshot.go`.
- [X] T009 [US1] Implement anonymous GET/HEAD/OPTIONS and independent aggregate rate/concurrency admission with 404/503/429 no-store behavior and no credential-dependent output in `gitstore-api/internal/discovery/http.go`.
- [X] T010 [US1] Wire discovery only to the Admin listener outside AuthN/RBAC readiness wrappers but inside the bootstrap gate; keep management gated and validate the required feature floor in `gitstore-api/internal/app/`.
- [X] T011 [US1] Reuse the disclosure policy in `gitstore-api/internal/config/roles.go` to enforce `api.advertised.*.disclose` across endpoint aliases, protocol variants and dependent login references in `gitstore-api/internal/discovery/`, reject conflicts, and publish no unsupported self-review.
- [X] T012 [US1] Document explicit external URLs, path encoding, disclosure, bootstrap, cache, proxy path/method allowlisting and independently verified private listener/other paths in `docs/api-runtime-roles.md`, `docs/configuration.md` and `docs/runbooks/api-runtime-roles.md`.
- [X] T013 [US1] Run focused discovery/config/integration tests, `graphify update .`, and full default `make pr-ready` for PR B from `Makefile`.

## Phase 4 — US2: Choose a Supported Login Flow (P1; PR C, after B)

**Goal**: Publish only validated, client-compatible OIDC flows and credential bindings, with pre-registration as the baseline.

**Independent acceptance**: Exercise password-only, OIDC-only and mixed profiles, including provider-supported but registration-disabled device flow, expired metadata and incompatible token audiences.

### Tests first

- [X] T014 [P] [US2] Add metadata fetcher tests for pinned issuer, DNS/dial/rebinding and private-address validation, local-development exceptions, zero redirects, body/time bounds, retries, queue/workers, cancellation and recovery in `gitstore-api/internal/discovery/metadata_test.go`.
- [X] T015 [P] [US2] Add profile tests for operator-configured pre-registered client identity and registration-specific grants/scopes, PKCE/callback constraints, public versus confidential clients, independent RFC 8707 resource targets, and cases where issuer-wide metadata advertises a grant that the registration does not support in `gitstore-api/internal/discovery/profiles_test.go`.
- [X] T016 [P] [US2] Add expiry/304, stale observation, unrelated-provider availability and no remote fetch on request tests in `gitstore-api/internal/discovery/profiles_test.go` and `gitstore-api/internal/discovery/http_test.go`.
- [X] T017 [P] [US2] Test real OIDC Bearer delivery to Git and GraphQL HTTP/WebSocket, incompatible scheme/audience and rejection of OIDC token as Basic password in `gitstore-api/internal/githttp/handler_test.go` and `gitstore-api/internal/app/server_websocket_test.go`.

### Implementation

- [X] T018 [US2] Extend explicit pre-registered client profiles, including operator-configured client identity, accepted grants/scopes, callbacks and resource target, and approved metadata destination configuration separately from the verifier audience in `gitstore-api/internal/config/discovery.go`.
- [X] T019 [US2] Implement allowlisted OIDC metadata fetch and validation with two workers, one queued/in-flight item per provider, three-second deadline, 256 KiB body, five-minute refresh plus jitter, bounded retries and 15-minute validity in `gitstore-api/internal/discovery/metadata.go`.
- [X] T020 [US2] Derive flow availability only when fresh provider metadata, operator-configured registration-specific grants/scopes/callbacks/resource target, and actual endpoint/token delivery are compatible; never treat issuer-wide grants as proof of client eligibility or expose DCR/CIMD metadata as usable registration methods in `gitstore-api/internal/discovery/registry.go`.
- [X] T021 [US2] Integrate OIDC observation freshness/expiry and runtime-derived endpoint credential deliveries with snapshot/cache semantics; metadata may make a configured registration flow unavailable but never enables a grant or expands configured publication in `gitstore-api/internal/discovery/snapshot.go` and `gitstore-api/internal/discovery/registry.go`.
- [X] T022 [US2] Document provider metadata, public client registration, device/PKCE, credential transport and resource/audience prerequisites without secrets in `docs/configuration.md` and `docs/authorization.md`.
- [X] T023 [US2] Run focused metadata/profile/transport tests, `graphify update .`, and full default `make pr-ready` for PR C from `Makefile`.

T017 covers local HTTP listeners, the configured OIDC verifier and Git
smart-HTTP authentication, using a stub Git backend. WebSocket checks assert
the current `graphql-transport-ws` rejection close and the `graphql-ws`
unauthorized payload; distinct upgrade and init subjects verify the init
identity. After integrating finalized lower commit `f8cbe587`, the complete
OIDC/WebSocket selection passed with `-race -count=1` across the OIDC provider,
application and Git HTTP packages, including both WebSocket protocols,
upgrade/init identity, wrong audience/scheme and Basic-password rejection.
This is not deployed qualification. The full default readiness gate passed on
2027-01-02; installed-tool equivalents must not reinstall staticcheck.

## Phase 5 — US3: Check My Access in a Store Context (P1; PR A)

**Goal**: Authenticated callers review their own access using trusted identity and the selected provider's authoritative evaluation, without arbitrary-subject review privileges.

**Independent acceptance**: Compare group-based decisions and actual operations for users in two namespaces; ordinary self-review works while arbitrary review still requires its existing grant and preserves hypothetical semantics.

### Tests first

- [X] T024 [P] [US3] Add schema/convention tests for direct ordered review list, versioned envelopes, shared metadata/reference/status types, selector modes, defaults and negative drift mutations in `gitstore-api/internal/admin/graph/resolver/self_access_schema_test.go`.
- [X] T025 [P] [US3] Add identity tests for authenticated, anonymous, malformed and expired principals, trusted UserDir groups and rejection of subject/group overrides in `gitstore-api/internal/admin/graph/resolver/self_identity_test.go`.
- [X] T026 [P] [US3] Add batch tests for 1–32 ordered checks, indexed errors, ten-second shared deadline, one authoritative scope/capture, ID/path parity, mixed/unknown scopes and namespace incarnation races in `gitstore-api/internal/admin/graph/resolver/self_access_review_test.go`.
- [X] T027 [P] [US3] Add provider and operation parity tests for unsupported/unavailable policy, context-required creates, no leaked targets, actual authorization recheck and existing arbitrary-review/hypothetical regression in `tests/integration/self_access_review_test.go`.
- [X] T028 [P] [US3] Add invalid-envelope no-effects, direct Go caller validation and operation/review context parity tests in `gitstore-api/internal/admin/graph/resolver/self_access_contract_test.go`.

### Implementation

- [X] T029 [US3] Promote only implemented `me` and self-review SDL from `specs/072-capabilities-discovery/contracts/admin.graphqls` to `shared/schemas/admin/auth.graphqls`, replacing promoted planning fragments with pointers and regenerating GraphQL sources.
- [X] T030 [US3] Add an optional provider-owned self-review capability describing supported action/selector combinations and explicit unsupported/unavailable results without fallback in `gitstore-api/internal/auth/types.go` and `gitstore-api/internal/auth/provider/`.
- [X] T031 [US3] Implement authenticated `me` and selector-only ordered self-review using trusted principal and UserDir, existing action catalog and owning evaluation/context builders in `gitstore-api/internal/admin/graph/resolver/access_review.go` and `gitstore-api/internal/admin/graph/resolver/auth.resolvers.go`.
- [X] T032 [US3] Resolve all checks to cluster or one authoritative Namespace incarnation before a single capture, recheck incarnation, reuse `CatalogObjectReference`, and return context-required rather than invent missing mutation facts in `gitstore-api/internal/admin/graph/resolver/access_review.go`.
- [X] T033 [US3] Preserve existing `accessReview(review: ...)` reviewer gate, hypothetical behavior and error/admission extensions while restricting any bypass to self-review in `gitstore-api/internal/admin/graph/resolver/access_review.go`.
- [X] T034 [US3] Classify every new operation/input family and enforce envelope, placement, status, generated-source, invalid-input/no-effect and negative drift checks in the normal test path under `gitstore-api/internal/admin/graph/resolver/`.
- [X] T035 [US3] Document trusted identity, UserDir, advisory decisions, selector limits, provider support and context-required results in `docs/authorization.md` and `docs/api-reference.md`.
- [X] T036 [US3] Run focused resolver/provider/integration tests, `graphify update .`, and full default `make pr-ready` for PR A from `Makefile`.

## Phase 6 — US4: Diagnose Configuration (P2; PR D then E)

**Goal**: Protect bounded diagnostics in D and separately protect allowlisted configuration in E. Search, recommendation and optional capability publication are not part of this implementation.

**Independent acceptance**: Vary operator grants and missing/disabled configuration; test diagnostics without B/C and verify distinct denied versus missing states without disclosure.

### PR D — protected diagnostics (independent of A–C)

- [X] T037 [P] [US4] Add diagnostics contract tests for explicit/wildcard grants, deny-before-probe, redaction, digest, deadlines, bounded results and absent publication/provider observations in `gitstore-api/internal/admin/graph/resolver/deployment_diagnostics_test.go`.
- [X] T038 [P] [US4] Add schema classification, invalid-envelope/no-effects, negative drift and preserved error/admission extension tests for diagnostics in `gitstore-api/internal/admin/graph/resolver/deployment_diagnostics_contract_test.go`.
- [X] T039 [US4] Add only `deployment.diagnostics.read` and static action validation in `shared/schemas/authorization-actions.json`, then run `make generate TARGET=authz` and include generated outputs.
- [X] T040 [US4] Promote only diagnostics SDL from `specs/072-capabilities-discovery/contracts/admin.graphqls` to `shared/schemas/admin/`, replace the planning fragment with a pointer and regenerate GraphQL sources.
- [X] T041 [US4] Implement authorized bounded health, build/schema identity and existing provider-registry diagnostics, authorizing before probes and reporting absent B/C observations as unknown rather than inventing them in `gitstore-api/internal/admin/graph/resolver/deployment_diagnostics.go`.
- [X] T042 [US4] Document diagnostics permission, bounded/redacted fields and unsupported observations in `docs/authorization.md` and `docs/api-reference.md`.
- [X] T043 [US4] Run focused diagnostics/auth/schema tests, `graphify update .`, and full default `make pr-ready` for PR D from `Makefile`.

### PR E — protected configuration and integrated completion (after A–D)

- [X] T044 [P] [US4] Add configuration tests for separate grants, denial before collection, redaction, missing/disabled states, bounds and preserved extensions in `gitstore-api/internal/admin/graph/resolver/deployment_configuration_test.go`.
- [X] T045 [P] [US4] Add configuration envelope/classification, no-effects and negative drift tests in `gitstore-api/internal/admin/graph/resolver/deployment_configuration_contract_test.go`.
- [X] T046 [P] [US4] Add integrated tests for selected-provider self-review advertisement, supported/unsupported selectors, B/C observations in D, public/protected isolation and end-to-end flows in `tests/integration/capabilities_discovery_test.go`.
- [X] T047 [US4] Add only `deployment.configuration.read` and its static validation in `shared/schemas/authorization-actions.json`, then run `make generate TARGET=authz` and include generated outputs.
- [X] T048 [US4] Promote only configuration SDL from `specs/072-capabilities-discovery/contracts/admin.graphqls` to `shared/schemas/admin/`, replace the planning fragment with a pointer and regenerate GraphQL sources.
- [X] T049 [US4] Implement bounded allowlisted configuration state and presence indicators with authorization before collection, independent of diagnostics permission, in `gitstore-api/internal/admin/graph/resolver/deployment_configuration.go`.
- [X] T050 [US4] Connect A provider support to B's inferred discovery description and D diagnostics to real B/C observations without fabricating state in `gitstore-api/internal/discovery/` and `gitstore-api/internal/admin/graph/resolver/`.
- [X] T051 [US4] Verify all new root operations/input families are classified and enforce shared type, status, context, registry-to-implementation and negative drift checks in the normal test path under `gitstore-api/internal/admin/graph/resolver/`.
- [X] T052 [US4] Document configuration permission, safe fields, integrated discovery and operator/client use in `docs/configuration.md`, `docs/authorization.md` and `docs/api-reference.md`.
- [X] T053 [US4] Run focused integrated authorization, discovery and schema tests, `graphify update .`, and full default `make pr-ready` for PR E from `Makefile`.

### Integrated evidence reconciliation (2026-12-29)

T044, T045 and T049 are supported by the existing passing
`TestDeploymentConfiguration*` results: independent and wildcard grants,
deny-before-observation, expired credentials/provider errors, redaction,
conditions and missing/disabled states, bounded concurrent collection and
deadlines, schema/envelope negative drift, invalid-query no-effects and
preserved admission extensions. These configuration tests and implementation
remain unchanged from the integrated configuration baseline.

T047 and T048 have committed authorization catalogs and GraphQL generated
outputs in `7a4a9be4`; the existing verification evidence includes authorization
catalog verification and passing configuration schema/grant contracts. The
planning SDL now points to the authoritative shared schema. These are
configuration-slice completions, not a claim that the latest integrated branch
passed the full default suite. T050 retains its completed provider-bound floor
and actual publication/metadata observation wiring; deployed qualification is
still outstanding.

The clause-by-clause audit against source `0e947fb9` and its already observed
passing tests additionally verifies:

- **T024:** `self_access_schema_test.go` verifies direct list/envelope types,
  shared metadata/reference/status types, selector `oneOf`, defaults and
  negative AST mutations. `TestSelfAccessReviewsUseTrustedDirectoryGroupsAndOneCaptureInInputOrder`
  also verifies actual output order. All these tests passed in the final-tree
  normal resolver package run.
- **T029:** `shared/schemas/admin/auth.graphqls:3–57` owns the implemented
  self-review types, and its `extend type Query` at lines 158–159 owns `me`.
  `shared/schemas/admin/schema.graphqls` supplies the base Query. Planning
  `contracts/admin.graphqls:1–2` points to the authoritative auth SDL.
  Generated auth resolvers, `CurrentUser`/review models and root fields exist;
  commit `66018f01` changed SDL, pointer and generated sources together.
  The successful final-tree `_check-generated` recipe reran `go generate ./...`
  and compared Admin/Storefront snapshots without drift. Schema and real
  resolver tests passed; this is not inferred from generated files alone.
- **T037:** passing `TestDeploymentDiagnostics*` cases cover explicit/wildcard
  grants, denial before health/provider observations, sensitive-message and
  identifier redaction, bounded components/providers, overall/per-probe
  deadlines and standalone unknown/null observations. Standalone digest
  stability and `TestDeploymentDiagnosticsReportsActualAdminSchemaDigest`
  cover the digest obligation.
- **T038:** passing diagnostics contract cases classify the singleton/shared
  status types, reject invalid input arguments and projection drift without
  authorization/probe effects, and preserve typed errors and actual GraphQL
  admission extension paths.

**T025 is now verified:** after correcting the misplaced test-function boundary,
the normal resolver package passed both identity tests with `-race -count=1`.
Missing/anonymous/malformed/expired/trusted principals are covered. The real
local GraphQL handler verifies trusted UserDir groups replace forged groups and
rejects subject/group arguments on `me`, literal review inputs and variable
review inputs before directory, capability, capture, pin or namespace-read
effects. This closes the earlier audit's explicit override-coverage gap.
T013/T023/T036/T043/T046/T053 were open at that point.

The same final-tree standard resolver-package race selection passed opaque
Namespace and Product `targetRef.uid` regressions, both Product selector modes,
incarnation/hidden-target safeguards, selected-provider cases, actual OPA
operation/review parity and protected diagnostics/configuration cases.
Two pre-existing product-list parity assertions were aligned with the corrected
opaque Namespace reference contract; their ordinary-operation/log assertions
then passed unchanged. The new operation-bound OPA test compares the actual
normalized principal, full policy snapshot, catalog/builtin digests and tier/Git
revisions using existing provider evidence, without a timestamp or public API
addition. This is local component/SPI proof, not deployed T056 qualification.
Application, configuration, discovery, auth, local-RBAC, OPA and RBAC package
races and the catalog generator/parity/freshness checks also passed after the
dependency reconciliation and user-requested catalog regrouping.

**T039–T041 are now verified:** the canonical/generated diagnostics action and
static grant validation passed the already executed authorization generator
recipe and final generator/parity/freshness checks. The planning SDL points to
the authoritative diagnostics SDL. That SDL and all generated Admin sources
are unchanged from `0e947fb9`, whose successful generated-source check is
recorded above. Current standard-package diagnostics contract tests passed.
Implementation inspection confirms authorization precedes probes, three-second
overall and bounded per-probe work, bounded/redacted provider and health
summaries, actual build/schema identity, and null/unknown absent publication
or metadata observations. Passing standalone and real-observation diagnostics
tests cover both paths. This does not claim deployed qualification;
T004/T027 remain open.

The remaining independently verified self-review implementation clauses are:

- **T026:** passing single-check, input-order/indexed-error, maximum-32/shared
  deadline/capture, ID/path Product, mixed/unknown-scope and namespace/target
  incarnation cases in `self_access_review_test.go` cover the whole batch
  obligation. The implementation uses one ten-second batch context.
- **T028:** `self_access_contract_test.go` passes real HTTP invalid-envelope
  no-effects and direct-Go validation cases. Existing real-operation parity
  fixtures and the new operation-bound full-snapshot test in
  `self_access_review_test.go` supply the context-parity clause using the same
  resolver/provider fixtures rather than a duplicate integration harness.
- **T030–T032:** inspected `SelfAccessReviewProvider` and `selfAccessReviews`
  describe optional finite provider-owned cases, use only the selected provider,
  preserve ingress principal/UserDir membership, resolve canonical selectors
  and one scope before capture, and revalidate namespace/target incarnation.
  Unsupported/unavailable/context-required and pinned-proof cases pass without
  fallback or invented proposal facts. The implementation is factored into
  `self_access_review.go`, not duplicated in legacy `access_review.go`.
- **T033:** the separate normal-package `TestAccessReview*` race selection
  passed the existing reviewer gate (including self-target no-bypass), trusted
  directory, real denial/hypothetical, unavailable/no-fallback and envelope
  regressions. Shared diagnostics/configuration admission-extension cases also
  pass; the arbitrary-review implementation and security classification are
  unchanged by these fixes.
- **T034:** normal-package self-review schema classification/negative-drift,
  envelope/no-effect and transient status tests pass. All generated Admin
  sources remain byte-identical to the previously verified `0e947fb9` sources.

T027's separately specified integrated acceptance remains open and is not
inferred from these component passes; T036's full-default readiness is verified
below.

**Integrated readiness closeout (2027-01-02):** T013, T036 and T053 are
complete on integrated base `e4443ded58f54f028c7e36a079c7a2756d30f9c5`.
Focused config/discovery/app/resolver/OPA tests and the selected integration
package passed; integration scenarios requiring an owned deployment were
skipped and remain separate under T004/T027. `graphify update .` and the full
default `make pr-ready` passed. This does not claim deployed T004/T027 or
production qualification.

T046 acceptance (2027-01-02): the exclusively owned two-API, singleton-Git
and Scylla run `15d4e47d4838491da8fd5a1c3d5103d1` passed with cleanup complete.
Its attested source revision was `70ddc11640f2a8feff5448a4782d547e2c5cc4d6`,
source snapshot SHA-256 was
`204f006ac1edb2c884289a7e7bc0e80931a4e5438cd614d3b8dae82f3e0427d9`,
and its reused immutable image was
`sha256:0fdd5f990f0cbf1d9beac996f7647a126f4312f17e7661489f3216fe77b3f307`.
The private runtime receipt records `capabilities-discovery` as passed. Its
pass predicate requires both the protected discovery and metadata lifecycle
tests to run and pass, with no skipped tests; individual test output was not
retained on success. The protected test exercises both the advertised
`product.list/inNamespace` selector and valid but unsupported
`categoryTaxonomy.list/inNamespace`; the lifecycle test exercises actual
fifteen-minute metadata expiry and recovery. This is not T004, T027, controller,
mixed-version or production qualification.
On the same code revision, focused prerequisite, metadata-control, process
metric, OIDC, discovery-stability and rolling-baseline tests, and the OPA
product-list self-review test, also passed locally under the race detector.

Remaining obligations and historical T046 attempt:

- **T046 (historical, superseded by the pass above):** the prior obligation was
  to run the latest probe and its gate/metric/control-origin regressions,
  including race checks, against an exclusively owned, ready two-API deployment
  with actual distinct process identities, selected-provider grants and matching
  OIDC metadata. The finalized lower commit `fc79caad` is integrated, with
  `discoveryUri`, registered-client `callbacks`, verifier-derived issuer and
  lowercase configuration and public discovery enums. Focused probe regressions pass under race
  detection. An actual isolated local attempt used a task-owned Scylla instance
  and singleton current-source native Git service, two native API processes
  with distinct metric identities, and a loopback OIDC fixture. The first
  discovery configuration was invalid because its resource target was not a
  URI. After correcting the fixture, restarting API A and reading the surviving
  endpoint/setup credentials were permission-denied. The combined probe and
  actual expiry/recovery therefore did not execute; all owned runtime resources
  were cleaned up. The optional lifecycle driver verifies its issuer belongs to
  both APIs before controlling it, observes failed refresh with retained fresh
  metadata, waits the real fifteen-minute expiry, verifies protected diagnostics
  and public withdrawal on both processes, and restores/revalidates metadata.
  The successful run above supplied the control origin and the
  thirty-five-minute test timeout. The failed
  refresh/recovery observation stages allow seven minutes: a refresh can be
  scheduled 5m30s away, followed by its 3s fetch deadline, up to 40s of sequential
  bounded API observations and polling overhead. Production metadata validity,
  refresh/retry policy and Scylla timeouts are unchanged.
- **T053:** execute the focused integrated authorization/discovery/schema and
  race checks and full default `make pr-ready` on the final integrated branch.
  Completed 2027-01-02: focused integrated authorization/discovery/schema
  checks, `graphify update .`, and the default `make pr-ready` passed on
  `e4443ded`. The earlier default-port failure below is historical and is not
  treated as the final readiness result. Owned-deployment acceptance remains
  separate under T004/T027; no production qualification is claimed.
- **T023:** focused metadata/profile/transport and race checks pass after the
  final lower merge. The full default readiness gate passed on 2027-01-02.
  T017 is verified; this does not claim deployed qualification.

Go access was subsequently restored and the final integrated focused checks
passed. The earlier T046 attempt remained blocked by runtime/credential
permission gates; the separate successful owned run above did not access the
denied credentials.
Earlier native lint execution was denied; subsequent Rust fmt/clippy success
was supplied by the separate reviewer, not rerun here. Go formatting reports pre-existing
drift in `converters_test.go` and `namespace_capacity_test.go`; installed
staticcheck and vet pass across all eight normal Go modules. Do not report
unexecuted stages as passes. Real mixed-version rollout and retained load remain
the separately scoped T056–T058 production qualification.

### Discovery/configuration task audit (2026-12-30)

This audit starts from committed `fe30d559` in the assigned configuration
worktree. The prior configuration model had committed implementation and
additional local regressions; a Git-template fix passed focused
config/discovery/app races and the subsequently approved expanded validation.
Independent read-only review found no significant issues in the eight audit
files. These are implementation/component results, not deployed qualification.
The 2026-12-31 artifact update narrows the operator-configured surface and
reopens T001, T005, T006, T007, T010 and T021: previous evidence for explicit
endpoint/password bindings and search selections does not establish the
required inferred behavior or absence of unsupported discovery entries.

- **T001 (reopened):** `TestDiscoveryTOMLPublication` covers the prior
  Viper/password-binding decoding model. `TestDiscoveryTOMLPublicationValidation`
  covers encoded external Admin/WS URLs, Git templates, invalid/duplicate IDs
  and references, disclosure conflicts, CORS and TTL/admission limits. Keep
  external-address/disclosure and feature-floor validation coverage, and verify
  that provider/protocol/password-delivery behavior is inferred.
- **T002:** existing HTTP/snapshot tests cover canonical 200/304/HEAD/OPTIONS,
  expiry/revalidation, disabled/invalid no-store states, CORS, forged headers
  and credential/redaction invariance. Real Admin bootstrap tests keep
  management gated. Readiness is now independently degraded for datastore,
  AuthZ and both; discovery remains 200 without datastore readiness access
  or authorization callbacks.
- **T003:** existing HTTP aggregate tests now vary actual remote addresses,
  forwarded addresses, authorization and cookies across exhausted admission.
  Concurrency saturation and metadata-preserved admission tests pass.
  Inventory tests bound every public/owner collection and ensure invalid
  inventories return 503/no-store; the existing oversized document test
  covers the 256-KiB output bound. A real `NewServer` routing fixture verifies
  management requests do not consume discovery admission and exhausted
  discovery does not change management responses. These tests reuse
  `http_test.go`, `registry_test.go` and `app/discovery_test.go`, rather than
  creating a duplicate `limits_test.go`.
- **T005:** existing tests cover configured owner selections and disclosure
  behavior but do not establish the minimal inferred configuration contract.
  Remove search/recommendation entries from the discovery contract and test
  that they are absent; do not implement search or add another capability API.
  PR #601 is open and owns planning shared query, planner and provider search
  capability through this specification's existing discovery contract.
  Recommendations remain provisional and unadvertised until their owning
  contracts exist. Absent selected-provider self-review is explicitly absent.
  HTTP/WS and an extra Admin endpoint alias disappear with disclosure disabled,
  including dependent login references, while eligible Git publication remains.
- **T006/T007/T010/T021 (reopened):** prior typed Viper settings and
  `validateConfigAt` include a local capability floor and explicit
  protocol/password-delivery configuration. Keep CORS/admission limits,
  publication addresses and disclosure authority; remove duplicated runtime
  declarations while retaining the configured floor. Rework and test inferred
  output and snapshot parity before checking these tasks.
- **T008/T009:** inspected canonical immutable snapshot construction and the
  aggregate handler. Passing snapshot/HTTP cases verify revision/strong ETag,
  bounded TTL/bytes, concurrent withdrawal/invalid reload, anonymous methods
  and independent rate/concurrency 404/503/429 no-store behavior.
- **T010/T011:** `NewServer` mounts the public wrapper only for Admin, outside
  management readiness/authentication and inside bootstrap. Keep the tested
  Admin bootstrap/non-Admin boundary and the configured floor. Config and
  registry reuse the advertised disclosure authority,
  suppress aliases and dependent login references, reject identity aliases
  and never advertise absent provider capability.

The new positive encoded-URL/template test initially failed:
`endpoint conflicts with advertised disclosure`. The owner template builder
already trimmed trailing slashes from the configured Git base, but registry
validation compared against the untrimmed advertised URI. The surgical fix
normalizes only the Git expected base identically; alias protections,
explicit disclosure, encoded prefixes and all other protocols are unchanged.
The focused config/discovery/app race selection then passed all three packages.

The original expanded validation was initially denied before execution.
After explicit reauthorization and a successful original prerequisite check,
the same combined command passed on 2026-12-30, exit code 0:
`go test -race ./gitstore-api/internal/config ./gitstore-api/internal/discovery -count=1`
(config 3.208s; discovery 6.358s), followed by `go vet` and the existing installed
`staticcheck` for config, discovery and app. No separately denied T046
credentials, deployment, logs or scratch were accessed.
This is not an exact default `make pr-ready` pass.

**Earlier T004 status:** its existing owned deployment, password HTTP/WS/Git,
proxy-isolation and no-Admin probes were inspected, not executed.
`63c83198` separately adds passing isolated password HTTP/WebSocket and
loopback proxy allowlist race tests using real handlers/providers. An opt-in
skip or local routing fixture cannot establish native/deployed acceptance.
T013's focused integrated and full-default readiness checks were completed on
2027-01-02; deployed acceptance remains separately tracked under T004/T027.

**T004 deployed acceptance (2027-01-02):** Owned run
`0847dfbef67c411d862fb735bc35deec` recorded named, non-skipped passes for
`TestDiscoveryOwnedDeployment` and `TestDiscoveryOwnedNoAdmin`, plus
`TestDiscoveryOwnedProxyIsolation` against five Admin listeners. The retained
runtime receipt records the transport and proxy stages separately; the runner
requires each named test to run and pass with no skips, but does not retain
individual successful test output. The transport fixture used its owned
non-system `catalog` repository and admin identity: the test requires a Git
upload-pack advertisement with valid Basic credentials and rejects an invalid
password. It validates the advertised HTTP Bearer, Git Basic and WebSocket
init-Bearer bindings, authenticates HTTP with a password-derived Bearer token,
and requires a WebSocket connection acknowledgement for that token in
`connection_init`. Invalid init credentials and upgrade-only credentials must
not produce an acknowledgement; this deployed test does not execute a
WebSocket operation after acknowledgement. The proxy test checks public path
and method isolation and direct-listener inaccessibility; the no-Admin test
checks the discovery path returns 404 on a non-Admin listener. The source
revision was `8b05aa721ee94e83fc78841d66bcf3856478d79f`, with source snapshot
SHA-256 `b132e7d4f185bc975f95d9bc1b1a6c5405faaa099adb676234d7a7885b327acb`.
The discovery test and inspected runtime discovery/transport files are
identical to the follow-up base. This evidence does not establish production
qualification. A later pinned-source T004/T027 attempt reused an older image
and was refused by artifact verification; a fresh-build attempt then stopped at
the 20-GiB host-disk guard before creating deployment resources. Both receipts
were preserved. Do not lower the disk floor or claim acceptance from these
attempts.

**T027 owned acceptance (2027-01-02; prior failed attempt):** Run
`alpha-ffc3340e840c4ea3907c84b2f20bdeef` used pinned source
`8916851290af45016d57795d190e679e43e58a35`. Discovery transport,
proxy-isolation and the five-Admin-listener vantage check passed. The normal
and trusted-groups self-review cases both failed at the omitted-target
`namespace.create` check: expected `UNSUPPORTED_CAPABILITY` with
`REVIEW_CONTEXT_REQUIRED`, received `NOT_FOUND`. The retained test diagnostic
contains the assertion mismatch but not the GraphQL error body, so this is not
accepted T027 evidence. Runner cleanup completed; the receipt, diagnostic,
image and Scylla volume were retained.

**T027 owned acceptance (2027-01-02; accepted):** Run
`alpha-8fd836fe429441f5b5db7e172a3d0510` used clean source revision
`12f77870eccc188e21b298d7f4293cbd09d748a0` with snapshot SHA-256
`f1984b63466adbc855e3e4a09e73b7b78ff7358a154ceef897ca84d69f1a2c92`.
The owned two-API, singleton-Git and Scylla acceptance passed discovery
transport, proxy isolation, the five-Admin-listener vantage check, normal
self-review, unsupported-capability self-review, and unavailable-provider
self-review. The runner reported cleanup complete; no run-owned container or
network remained, and the owner-labeled Scylla volume and receipt were retained.
This closes T027 alpha acceptance only; it does not qualify production capacity,
rolling replacement, or fault recovery.

### Main-reconciled validation evidence (2026-12-29)

The source tested was `0e947fb9e7f17529f20c60b61eb1caa6266e952e`, which merges
main's squash commit while retaining the already validated integrated tree.
Earlier validation of older integrated revisions is not evidence that this
revision passed with unmodified defaults.

The default-port attempt, 23:28:41–23:31:57 CET, used exactly:

```sh
CAPABILITIES_DISCOVERY_TEST_RUN=0 TMPDIR="$PWD/.gitstore/t046/test-scratch" make test build _check-licenses _check-credentials
```

It failed in `scripts/test-make-workflow-dispatch.sh`, with
`127.0.0.1:50051`, `unexpected Go invocation in mocked enrollment/startup` and
`api 1 exited before API readiness`. The remaining recipes did not execute.
Evidence: `.gitstore/t046/main-0dfe-default-readiness.log`.

The isolated-port attempt, 23:34:27–23:45:41 CET, used exactly:

```sh
CAPABILITIES_DISCOVERY_TEST_RUN=0 GIT_GRPC_PORT=0 TMPDIR="$PWD/.gitstore/t046/test-scratch" make test build _check-licenses _check-credentials
```

All selected test/build/license/credential recipes passed.
Evidence: `.gitstore/t046/main-0dfe-isolated-default-readiness.log`.
These logs contain timestamps and command output, not the invoking command or
environment prefix; the exact invocations above come from the executed tool
requests. Neither invocation explicitly set `CARGO_NET_OFFLINE`.

The TCP loop is reached indirectly: `Makefile`'s default `test` recipe invokes
`scripts/test-make-workflow-dispatch.sh`, which runs a child `make dev` for an
early-Git-failure fixture. That fixture puts mocked `go`, `cargo` and `curl`
first on `PATH`; `cargo` exits 7 and `curl` exits 1. The child API branch runs
the existing `/dev/tcp/127.0.0.1/$GIT_GRPC_PORT` readiness loop before launching
the mocked API. Port 0 prevents that probe from accepting an unrelated listener
on the default port; the failure branch instead observes the mocked Git exit
status. This still exercises early-startup failure handling, but does not
exercise successful TCP readiness or a real native deployment. Other selected
test/build/check recipes remained enabled; no tests, timeouts or production
source were changed. This is a complete recipe run with a test environment
override, **not an unmodified-default pass**.

A further default-port run was not attempted: its preflight is not isolated
from shared listeners, and safe execution cannot be established without probing
or changing shared resources. Leave that limitation explicit.

Normal-path schema classification, shared type/status/context, registry and
negative-drift tests passed; T051 is verified. Owned T046 integration/lifecycle
probes were explicitly unselected and did not execute. Actual deployed
expiry/recovery was unverified at that point. Final review of `docs/configuration.md`,
`docs/authorization.md` and `docs/api-reference.md` confirms the configuration
permission and redacted fields, client/operator links, provider-derived
self-review floor, derived Discovery URI, client-owned callbacks and lowercase
configuration contracts; T052 is verified. T023/T046/T053 were open at that point.

## Phase 7 — Final completion and deferred production qualification

- [X] T054 After A–D and all alpha implementation obligations pass, close `specs/072-capabilities-discovery/spec.md` in E and reconcile #307 and #472 with the Admin-process prerequisite; do not claim production certification.
- [X] T055 Preserve accepted `docs/ADRs/0012-admin-storefront-graphql-endpoints.md` and proposed `docs/ADRs/0019-app-installation-and-platform-capabilities.md`; static discovery does not implement the latter's App installation/grant core decision. If a PR actually implements the core decision of a currently proposed ADR, its implementer must change that ADR to `Accepted (YYYY-MM-DD)` with the true implementation date in that same PR and update `docs/ADRs/README.md` where required.
- [ ] T056 Extend existing `api/endpoint-split` capacity scenario, preflight, verifier and connected driver under `tests/capacity/` and `tests/integration/` with bounded discovery and 1-/32-review probes, documented selectors, source/config/topology/dataset receipts and domain-correctness oracles before corresponding production claims.
- [ ] T057 Before production claims, execute owned two-API/two-controller/singleton-Git connected workload and retained dataset, baseline/double-rate/recovery latency and resource gates, recording attributable results under `tests/capacity/` per `specs/072-capabilities-discovery/contracts/operations.md`.
- [ ] T058 Before production claims, qualify owned API/identity restart and controlled metadata expiry/recovery, policy invalidation and applicable real mixed-version floor/withdrawal/TTL rollback using existing `tests/capacity/` and `specs/072-capabilities-discovery/contracts/operations.md`; do not treat unexecuted cases as passes.

### Alpha closeout evidence (2027-01-02)

The owned T027 acceptance passed on the source revision recorded above, and the
full default `make pr-ready` gate passed from this closeout worktree. The
specification is marked alpha complete; issues #307 and #472 were already
closed, and this closeout confirms discovery requires an Admin process (a
deployment without one has no discovery endpoint). T056–T058 remain deferred
production-qualification obligations; no production certification is claimed.

### ADR preservation evidence (2026-12-30)

At `63c83198`, ADR 0012 remains `Accepted (2026-11-05)` and ADR 0019 remains
`Proposed`. Both ADRs and `docs/ADRs/README.md` have identical Git blobs to
the PR base `ccff5229`; no ADR was changed or newly accepted. The Admin-only
discovery mount in `app/server.go` and exact-path wrapper in `app/discovery.go`
preserve listener/schema isolation. Static registration does not implement
App installation, grants or activation. T055 is verified independently of
the then-unexecuted T046 and T056–T058 qualification obligations.

## Dependencies, acceptance and delivery

- **A / US3**, **B / US1 and US4 discovery**, and **D / US4 diagnostics** are independent deliverable slices. Each starts with its own failing tests and ends with its own documentation and PR gate. B must test A absent; D must work with B/C absent.
- **C / US2** follows B; its independent test is login/profile and endpoint-binding behavior on the B baseline. **E / US4 configuration** follows A–D, completes their integration, and closes the spec only after its own gate.
- US4 discovery registrations are owned by B (T005/T007), diagnostics by D (T037–T043), configuration and integration by E (T044–T053); do not duplicate them as an independent sixth PR.
- Parallel example: in separate worktrees start A's T024–T028, B's T001–T005 and D's T037–T038; within each set the marked tests use distinct files. Integrate A before D and regenerate after rebasing as specified above. C's tests begin once B is available; E's tests begin once A–D are available.
- MVP is B's independently usable public discovery baseline; A and D may ship in parallel. C and E extend it without claiming unsupported capabilities. Alpha PRs require their focused checks and default `make pr-ready`, not deferred load/soak/chaos or full deployed mixed-version rehearsal. T056–T058 are explicit separate qualification obligations, not prerequisites for every alpha PR.

### Retained acceptance notes (2026-12-31)

The source configuration worktree, based on
`e9e69636481ffa2506a838a6bc7e06b47abfa7b6`, recorded the following historical
fixture results. The retained raw evidence was not independently inspected for
this follow-up; these reports do not by themselves close acceptance tasks.

- **T004:** An owned two-API, singleton-Git and Scylla fixture reported passes
  for `TestDiscoveryOwnedDeployment` and `TestDiscoveryOwnedNoAdmin`. The Git
  probe read the namespace system repository, not a normal catalog repository,
  and did not exercise controller reconciliation. A previous attempt received
  a Git 403 before namespace authorization converged; the cause was not
  established. Independent public-proxy/direct-listener isolation remains
  pending. The recorded fixture source snapshot SHA-256 was
  `b968196631dbc64da4872f9fb764c5d48b151253da5166b346a04eeec3289bb5`,
  with tracked diff SHA-256
  `4532667b4b37f158e77b02cee7eec0b9ceed93007b504b1562e7639834335935`.
- **T027:** An owned two-API, singleton-Git and Scylla self-review attempt
  timed out waiting for the first admitted Role's lifecycle to appear on both
  replicas. The fixture had no controller process; the cause was not
  established and no self-review acceptance was claimed. The recorded source
  snapshot SHA-256 was
  `3d8ffc4e9dc29540d7d1e81600b6fc01bff3f6cc504ff188fd263d2474832850`,
  with tracked diff SHA-256
  `f2d38e34c8f107802884bfc511bb5e1a769b69aec318d840bd3733298ebc9767`.
- **T046:** A two-API, singleton-Git and Scylla fixture first reported a
  metadata lifecycle pass but a protected-probe failure with
  `AUTHORIZATION_UNAVAILABLE`; it had no controller process. After provisioning
  the namespace system repository, the source notes report a fresh fixture
  passing both protected discovery and metadata lifecycle probes with the
  fifteen-minute freshness period. Its recorded source snapshot SHA-256 was
  `426e1005044a8f444a289d768df0483cedb2133a6f9fb6544b45d090ca6663b9`,
  with tracked diff SHA-256
  `fd4aaef55b33da96451336ab976a8b41f22f63cf03dcdd982cf49f14507ab856`.
  This does not establish controller, mixed-version or production qualification.

The source notes also report component checks for T001, T005–T007, T010 and
T021, and earlier PR-C/E readiness checks for T023 and T053. A full, unmodified
`make pr-ready` was subsequently reported as passing on the source configuration
worktree, not on this reconstructed current-main tree. T004, T027 and T046
were open at that earlier point pending verification of their complete stated
scope; T056–T058 remain separate production-qualification obligations.

### Final integrated-tree readiness evidence (2026-12-31)

On code head `4e1f291f`, local full default `make pr-ready` passed; the focused
metadata/profile/transport and diagnostics/auth/schema packages passed in that
run. `graphify update .` on the same checkout exited 0 (48/48 uncached code
files; topology unchanged; nonblocking zero-node and missing `tree_sitter_hcl`
warnings). Owned integration tests were skipped, so T013, T036, T053, T004,
T027, T046 and T054 were open at that point. This evidence is for the final
integrated tree only; it is not attributed to historical PR #741 or #735.
