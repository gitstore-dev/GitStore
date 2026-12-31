# Implementation Plan: Deployment Discovery and Self Access

**Branch**: `codex/072-capabilities-discovery` | **Date**: 2026-11-20 | **Spec**: [spec.md](spec.md)

**Input**: `specs/072-capabilities-discovery/spec.md`; issues #307 and #472.

## Summary

Add public `GET /.well-known/gitstore` on the existing Admin listener and additive authenticated Admin GraphQL `me`, self-access reviews, deployment diagnostics and configuration inspection. Once Admin bootstrap completes, public discovery is independent of authentication/authorization or datastore readiness alone. Discovery requires an Admin process; operators may expose only the discovery path via a proxy while keeping the direct listener and Admin GraphQL private. Do not construct the Admin schema on the Storefront listener.

Build one typed public snapshot from explicitly published external URLs and disclosure choices, fresh provider metadata references and implemented provider/endpoint behavior. Infer simple password login, enabled endpoint protocols, and accepted credential-delivery mechanisms from active providers and endpoint handlers; do not duplicate them as operator discovery settings. Configure only the pre-registered client identity and registration-specific facts that issuer metadata cannot reveal, separately from issuer metadata and verifier audience behavior. Issuer-wide metadata is necessary reference information, not proof that a particular registration supports a flow. GitStore executes no client registration or delegated login exchange. Do not configure search terms, recommendations or generic capability selections. PR #601 is open and owns planning shared query, planner and provider search capability through this specification's existing discovery contract; it adds no separate capability API or search implementation, and recommendations remain provisional/unadvertised until their owning contracts exist.

Reuse canonical authorization actions, authoritative validation captures, existing decision evidence under self-review status.resolved, error diagnostic extensions and extensions.admission. All new top-level GraphQL objects carry apiVersion/kind/metadata. Body fields are either spec/status or direct fields when neither is defined; new status types follow #40 shared Condition/resolved conventions. Preserve arbitrary-subject accessReview authorization and hypothetical semantics against the current direct-return schema. No runtime code or deployed qualification is delivered by this planning change.

## Technical Context

**Language/Version**: Go 1.27.2 (`gitstore-api/go.mod`); existing JavaScript k6/shell tooling; no Rust changes.

**Primary Dependencies**: Existing gqlgen 0.17.90, Gin 1.12.0, go-oidc 3.21.0, oauth2 0.37.0, Viper 1.21.0, validator 10.30.3, OPA 1.22.2, gqlparser, Zap and shared observability; no new runtime dependency.

**Storage**: Operator publication config and bounded replaceable metadata cache; existing memdb/Scylla resources/RBAC capture stores. No new datastore or secret cache.

**Testing**: Go contracts/unit tests, gqlparser SDL validation, backend-neutral integration, owned Scylla two-replica acceptance and existing endpoint-split connected oracle.

**Target Platform**: Existing Linux API containers and local Go runtime.

**Project Type**: Existing API service/shared schemas.

**Performance Goals**: Discovery p95 <=250 ms/p99 <=1 s; review p95 <=1 s/p99 <=2 s; unexpected errors <1% outside injected faults, preserving stricter existing gates.

**Constraints**: <=16 providers, <=16 endpoints, <=32 client profiles total, <=32 checks per one-scope batch; <=256 KiB public document/provider fetch; no request-time remote metadata fetch or catalogue scan.

**Scale/Scope**: Retained >=5,000,000 products and >=10,000 categories; 100 discovery reads/s and 20 review requests/s for 30 minutes with existing connected authoring/push/watch load; five minutes at double new rates, 30 seconds overload recovery.

**Replica/Scaling Model**: Production qualification uses two APIs/two existing controllers and a common publication configuration; staged activation protects actual mixed-version fleets, not a prerequisite for each alpha PR or development-only provider. Provider caches are observations, not policy/publication authority. Git remains singleton-only, retained storage and non-overlapping replacement; no HA/autoscaling scope.

**Authentication/Authorization**: Anonymous public discovery without implicit credential processing; normal Admin authentication for `me`. Runtime-supported simple password login and endpoint protocol/delivery capabilities are inferred from the active provider/handler registrations; external URLs and `api.advertised.*.disclose` remain explicit. An optional self-review provider interface promises authoritative evidence or unsupported. RBAC uses trusted enriched identity and validation-start `Authorize`. Add cluster actions `deployment.diagnostics.read` and `deployment.configuration.read` with explicit grants, never implicit role-management grants.

**Load/Backpressure Model**: Existing Admin admission budgets; proposed separate public discovery budget (128 in flight, aggregate 200 requests/s, burst 400 per replica). Existing bounded per-key limiter machinery does not itself enforce that aggregate budget; the discovery slice must implement and test the aggregate limit. Sequential <=32-check batches share a ten-second deadline. Metadata: two workers total, one queued/in-flight item/provider, three-second fetch, zero redirects, refresh every five minutes with <=30-second jitter, validity 15 minutes, retry delays 5/15/30 seconds capped at 30 seconds until success restores normal refresh. With at most 16 providers, readiness recovery is bounded by the 30-second retry wait, up to three seconds for an in-progress fetch to observe failure, and a worst-case queue drain of ceil(16/2) × 3 seconds: 57 seconds total, within the <=60-second target.

**Capacity Profile**: Extend `api/endpoint-split` through the existing Make interface; new probes are implementation work. See [operations contract](contracts/operations.md).

**Fault Profile**: Existing owned `api-restart` and `identity-restart`, retaining their stricter 30-second recovery gates; controlled metadata timeout/expiry fixture with <=60-second recovery after dependency readiness.

## Constitution Check

Pre-research: **PASS for planning**. Post-design: **PASS for design**. Neither is an implementation or production-evidence pass; no waiver is requested.

| Gate | Design and required evidence |
| --- | --- |
| Test-first | Contract, security, concurrency and fault tests fail before each runtime slice. |
| API/contract-first | Public HTTP, additive SDL, error/configuration, rollout and load contracts in `contracts/`; no new RPC/persisted contract. |
| Core-service boundary | API changes only; controllers and singleton Git participate in connected evidence. Optional clients use API/front door. |
| Replica safety | Staged activation, readiness, mixed binary/configuration cases and two direct API probes. Runtime fleet membership is not inferred. |
| Multi-user security | Trusted identity, one-scope capture, selector-only context, explicit insufficient-context/provider states, redaction/no-store. |
| Production capacity | Full retained baseline and sustained connected workload; no catalogue scan/live related-resource aggregates. |
| Repeatable evidence | Existing Make selectors and source/config/topology/dataset receipts plus domain verifier. Diagnostics are not acceptance. |
| Bounded work | Numeric bounds and overload/resource gates in operations contract. |
| Observability | Shared SDK instruments: request class/outcome, refresh/cache state, active work, floor mismatch and recovery; finite labels and no subject/URL/token labels. |
| Incremental delivery | Additive schema; code rollout before advertisements; independent clients; no Git replacement required. |
| Simplicity | One public transport, no DCR executor/distributed discovery store/new service. Optional AuthZ interface avoids falsely claiming every provider supports reviews. |

Unverified baseline paths remain explicit: Storefront is a placeholder, the reference OIDC profile is confidential authorization-code only, generic AuthZ lacks authoritative self-review, and no membership coordinator exists. New features stay unavailable until their contracts/tests are implemented.

## Project Structure

### Documentation (this feature)

```text
specs/072-capabilities-discovery/
  spec.md, plan.md, research.md, data-model.md, quickstart.md
  checklists/requirements.md
  contracts/discovery.md
  contracts/admin.graphqls
  contracts/authorization.md
  contracts/operations.md
```

### Source Code (repository root)

```text
gitstore-api/internal/
  config/                  # explicit external publication and pre-registered client settings
  discovery/               # proposed typed snapshot/registry/fetcher/HTTP handler
  auth/                    # optional review interface, adapters and generated actions
  admin/graph/resolver/     # me, self-review and protected views
  app/                     # independent public route, lifecycle and readiness
  health/                  # reuse bounded health functions, no HTTP-to-self
shared/schemas/
  admin/                   # additive authenticated SDL
  authorization-actions.json
tests/integration/         # provider/backend/replica contracts
tests/capacity/            # extend endpoint-split family
docs/                      # update operator/client/auth docs with implementation
```

**Structure Decision**: A cohesive API-internal discovery package; existing owners retain config/auth/health/telemetry/test responsibilities. No new service, shared runtime module, database or migration.

## Phase 0 — Research

Recorded in [research.md](research.md): bootstrap/cache/proxy authority, pre-registered client configuration, device/resource prerequisites, provider lifecycle, fleet rollout, self-review/provider gaps and diagnostics authorization. The discovery deployment-scope decision is resolved below.

[#472](https://github.com/gitstore-dev/GitStore/issues/472) requires one pre-login surface shared by Admin, Storefront and third-party clients, but does not state which role hosts it. ADR 0012 and `docs/api-runtime-roles.md` allow private Admin and independent Storefront roles. The selected scope requires an Admin process for discovery: a proxy may route only discovery publicly without exposing Admin GraphQL, and deployments without an Admin process do not offer discovery.

## Phase 1 — Design and Contracts

Complete in [data-model.md](data-model.md) and `contracts/`. [Quickstart](quickstart.md) distinguishes proposed post-implementation procedures from current checks. Agent context references this plan through canonical `AGENTS.md`, preserving `CLAUDE.md`/`GEMINI.md` symlinks. For older Spec Kit scripts rejecting `codex/`, use `SPECIFY_FEATURE=072-capabilities-discovery`; do not rename the branch or change tooling here.

Design validation must cover actual query variables, shared envelopes/metadata, direct query returns with descriptive arguments, three @oneOf selector modes, conditions/resolved, and no batch scope/per-kind union/resource-specific create input. Runtime scope/partial-context and endpoint credential compatibility remain implementation gates. Runtime-derived password login and endpoint protocol/delivery behavior are not claims of this artifact update; each remains subject to implementation and handler/provider parity tests. Search and recommendations are not implemented or advertised by this feature; PR #601 owns planning shared query, planner and provider search capability through this existing contract.

| Spec coverage | Owning design contract |
| --- | --- |
| FR-001–012, FR-020–021 | `contracts/discovery.md`, metadata/data model, fleet/cache operations |
| FR-013–017, FR-019 | `contracts/admin.graphqls`, `contracts/authorization.md` |
| FR-018 | Protected diagnostics and configuration views |
| FR-022 | Each owning implementation slice's operator/client documentation and release sequence |
| FR-023–024 | Operator-configured pre-registration and independent resource target |
| FR-025, SC-008 | Initial contract classification, versioned transient inputs, no-effect rejection and normal-path drift gates |
| FR-026 | Fixed action-based target modes, derived single-scope capture, mixed/indeterminate-scope rejection |
| FR-027, SC-009 | Endpoint credential bindings linked to shared login profiles; actual handler/scheme/audience compatibility |
| PR-001–007, SC-001–008 | `contracts/operations.md`, source/flow/review/replica/convention correctness oracles |

## Phase 2 — Independently Reviewable Implementation PRs

These are delivery boundaries, not completed work. Each PR ships working behavior, focused tests and supported user/operator documentation; no catalog-only, configuration-only or tests-only prerequisite. Existing [spec 066](../066-git-backed-rbac/spec.md) is closed for correctness; its production acceptance remains #451, not an already-passed prerequisite. Independent main-based PR [#589](https://github.com/gitstore-dev/GitStore/pull/589) is merged: current `accessReview(review: ...)` returns `SubjectAccessReview` directly. Base the self-review slice on that schema; retain its reviewer permission, authoritative evaluation, hypothetical behavior and regression tests, not the removed query argument/payload shape. Issue #40 remains open; its documented status vocabulary is a convention, not a prerequisite to complete the whole catalog-frontmatter initiative. Existing `ObjectMeta` and `Condition` are already in the Admin schema.

1. **Self identity and authoritative self-review (A; independent of B).** Deliver `me`, selector-only self-review, trusted identity and group handling, one-scope capture, optional provider support and explicit unsupported/context-required outcomes. Use the existing canonical action catalog and owning context/evaluation paths; generate only if this slice actually changes the catalog. Only self-review bypasses the arbitrary-subject review-action gate; existing arbitrary review still requires it. Include the provider-owned capability description needed to tell supported from unsupported self-review; it must not claim action/selector combinations the adapter cannot evaluate. A implements no public discovery advertisement by itself: integration after B publishes only when the selected adapter supports it. Tests: authenticated/anonymous/expired identities; rejected subject/group overrides; group-based operation parity and `hypothetical=false`; no borrowed privileges; existing arbitrary-review gate/hypothetical regression; 1–32 ordered checks, shared ten-second deadline, mixed/indeterminate scope rejection, indexed failures, no disclosure, incarnation races, and provider-unavailable/unsupported cases. Document client semantics and scope limits. Owns FR-013–017, FR-019, FR-026, SC-003 and relevant FR-025/SC-008. Keep this as one bounded, useful batch slice: splitting out a temporary single-check API or unauthoritative provider stub would add a disposable contract or an unusable PR; implement internal substeps within A instead.
2. **Public discovery baseline (B; independent of A).** Deliver the enabled/disabled Admin-only bootstrap route with explicitly configured external URLs and disclosure choices, independent bounded admission and canonical snapshots/cache. Infer simple password login, enabled endpoint protocols, and accepted credential deliveries from the active provider/endpoint handlers; do not add duplicate operator discovery settings for them. Describe OIDC metadata from enabled providers and retain only operator-owned pre-registered client inputs that issuer metadata cannot reveal. No Admin process means no discovery route. Honor `api.advertised.*.disclose`, including suppression of private Admin URL, aliases and dependent login choices; reject conflicting disclosure configuration. Validate the configured required feature floor on every serving replica. B's registry parity tests cover only implemented runtime behavior and explicitly verify that absent A is not advertised; after A and B, E tests their supported-provider integration. Do not implement or advertise search terms, recommendations or generic optional capability selections; PR #601 owns their planning through the existing discovery contract. Tests: no discovery without Admin; disclosed/undisclosed endpoint flags, Admin alias and dependent login suppression, conflicting configuration rejection; operator-controlled proxy allowlisting only discovery and public inaccessibility of both direct Admin listener and other Admin paths; pending bootstrap 503/no-store with management still gated; post-bootstrap datastore/AuthZ readiness failure without request-time datastore access; proxy prefixes/forged headers, placeholder exclusion, CORS, private-data redaction, invalid/disabled config, aggregate throttling across distinct limiter keys, bounds, 200/304/HEAD/expiry and each inferred password/protocol/delivery capability against its actual Git/GraphQL HTTP/WebSocket transport/provider, including unsupported combinations. Document bootstrap, disclosure flags, proxy isolation, publication, caching and safe deployment. Owns FR-001–005, FR-006/027 password and endpoint behavior, FR-011 exclusion, FR-012, FR-020–021 and their relevant SC-001/005/007/009.
3. **OIDC metadata and endpoint credential bindings (C; depends on B).** Deliver validated provider metadata references, bounded refresh/freshness and compatible operator-configured pre-registered client profiles as an end-to-end usable extension to B. Configure client identity and registration-specific accepted grants, scopes, callbacks, client authentication, and resource target explicitly; provider-wide metadata cannot establish registration-specific eligibility. Do not advertise DCR/CIMD as usable bootstrap methods merely because metadata lists them. The fetcher tests approved DNS/dial destinations and rebinding, private addresses/local-dev exceptions, zero redirects, body/time/worker/queue/retry bounds, stale expiry, shutdown and recovery; route tests verify flow availability only when provider metadata, registration configuration, and actual endpoint delivery are all compatible. Test real Git and GraphQL HTTP/WebSocket delivery, connection-init authorization, audience mismatch and rejected Basic-token conversion. Document actual provider and client prerequisites. Owns FR-006–010, FR-023–024, FR-027, SC-002/009 and relevant FR-022.
4. **Protected deployment diagnostics (D; independent of A–C).** Deliver bounded health, build/schema identity and provider-plane identifiers available from the existing registry behind `deployment.diagnostics.read`; add only that action and its static validation, and run `make generate TARGET=authz` in this PR. Without B/C, publication revision and metadata-refresh observations are absent or safely unknown; D must not import or fabricate their implementations. When B/C exist, E integrates and tests their real observations. Test explicit grants/wildcard behavior, denial before probes, forbidden redaction, absent publication/provider observations, schema digest, timeout/bounds and error/admission extension preservation. Document supported diagnostics. Owns the diagnostics portion of FR-018/SC-004 and its FR-025/SC-008 tests.
5. **Protected configuration and integrated completion (E; after D; final completion also requires A–C).** Deliver allowlisted configuration presence/state behind `deployment.configuration.read`; add that action and static validation, and regenerate the catalog in this PR. Reuse D's protected-view conventions without making diagnostic authorization imply configuration access. Test separate grants, denial before collection, forbidden redaction, missing/disabled states, bounds and preserved extensions; document supported configuration inspection. Integrate A's provider capability with B's advertisements and D's diagnostics with B/C observations; verify selected-provider support, absent/available observations, full-feature conventions and end-to-end flows. Owns the configuration portion of FR-018/SC-004 and its FR-025/SC-008 tests. Close spec 072 and reconcile #307/#472 in this final useful alpha PR only after A–D and all implementation obligations pass; #472 closure reflects the selected Admin-process prerequisite and does not claim non-Admin discovery. Apply the ADR lifecycle below.

FR-022 belongs to every slice: A documents self-review; B bootstrap/publication/cache and rollout; C provider/client prerequisites; D diagnostics; E configuration and final integrated operator/client guidance. FR-025/SC-008 belong to each slice introducing applicable GraphQL operations or inputs (A, D, E), with shared context, generation, no-effect and negative drift tests shipped there; B/C carry their own transport and credential-delivery parity tests. B owns runtime inference and parity for password login/protocol/delivery capabilities; C owns OIDC metadata freshness and registration-specific flow eligibility, including unsupported Basic-token conversion, WebSocket init and incompatible endpoint-token requirements. Search implementation and generic capability configuration are out of scope; recommendations remain provisional/unadvertised until their owning contracts exist. All slices classify applicable new operation/input families in the normal test path. Promote only the SDL implemented in that PR into the runtime schema, replacing that fragment of the planning SDL with a pointer in the same PR; never maintain two authoritative copies or expose unimplemented fields. Each PR runs focused checks and full default `make pr-ready`; run `graphify update .` after runtime code changes. Neither capacity/soak/chaos nor a deployed mixed-version rehearsal blocks every alpha PR. After E, production claims require the separate owned connected replica, rollout, load and fault qualification in `contracts/operations.md` (PR-001–007 and SC-005–007); spec closure is not production certification. Dependency-ordered implementation tasks are recorded in [tasks.md](tasks.md); this planning baseline does not claim their execution.

### Prevent Convention and Behavioral Drift in the Initial Feature

Remove batch scope and Boolean sentinels. Target has only id, namespacePath and inNamespace context; no name/create branches or tier/visibility inputs. Action definitions determine kind/scope. Omitted target is allowed only for registered cluster actions requiring no individual resource. For creation/context checks lacking relevant proposal facts, return explicit context-required rather than fabricate a definitive decision. Existing-resource resolution delegates to owning helpers.

Resolve all check scopes as CLUSTER or one authoritative Namespace incarnation before one capture. Reject mixed/unknown scopes wholesale without leaking inaccessible facts. Recheck namespace identity/version after capture. Test same-scope cross-kind checks, ID/path parity, cluster-only actions, mixed namespaces, unresolved IDs, context-required cases and recreation races.

Use shared ObjectMeta/ObjectMetaInput with no parallel metadata contract; computed metadata may be null without changing persisted contracts. Follow merged #589: selfAccessReviews(reviews:...) returns an ordered direct list, no input-named query argument/batch wrapper/Payload. Base implementation on the current direct-return accessReview; do not restore its removed wrapper. AST gates enforce these conventions.

FR-025/SC-008 are release obligations, not deferred cleanup. Extend existing schema contract suites so every new operation/input family has a reviewed classification; enforce every top-level apiVersion/kind/metadata envelope, exclusive spec/status versus direct-body placement, #40 Condition/resolved status shape, defaults/nullability, shared type references, omitted/valid/invalid envelopes, direct Go callers and no effects on rejection. A projection label cannot exempt a top-level object. Add deliberate negative mutations proving missing metadata/discriminators/defaults, sibling body fields outside spec/status, incompatible status shapes, ignored validation or changed operation/review parity fail the relevant check. Generated-source freshness alone cannot catch semantically inconsistent SDL.

Share executable context builders between operations and reviews and typed descriptors between feature owners and discovery; do not copy switch tables, action strings, query-term lists, flow prerequisites or schema snapshots. Public addresses/client registration policy remain explicit operator configuration, but unsupported/unknown references fail validation. Promote each implemented SDL fragment to `shared/schemas/admin` and replace that fragment of the planning copy with a pointer in the same PR. Validate first-party consumers/examples with the owning schema. All applicable gates run through existing default tests and `make pr-ready`, and changes to contracts, producers and local consumers ship together. This is scoped to preventing drift introduced by this feature, not a repository-wide cleanup project.

### ADR Lifecycle and Completion

ADR 0012 is already Accepted; preserve its listener/schema isolation. ADR 0019's App installation/grant system remains Proposed and is not implemented by static discovery registration. Its proposed active-binding discovery constraint matters to any future App-backed registrations: never present prepared or ungranted App capabilities as active; this feature does not implement App activation or claim it exists. No Proposed ADR is accepted here. If a dedicated discovery ADR is introduced, keep it Proposed until its core decision is in force and include dated acceptance and any required index update in the PR that first implements that decision; do not postpone an earlier core-decision flip to E. E closes the spec after implementation evidence exists, independently of deferred production qualification.

## Complexity Tracking

No constitution violations. Operator-controlled capability-floor rollout is an explicit deployment prerequisite, not process-local consensus. Optional OAuth descriptors preserve interoperability without credential or registration lifecycle management inside GitStore.

### Review Result Identity and Correlation

Use reviews: [SelfSubjectAccessReviewInput!]! directly. Remove the unreturned key and check wrapper; preserve input order and list length, including null failures with indexed GraphQL errors. Keep namespacePath for the established resource selector and rename namespace-only context to inNamespace. The latter selects a Namespace context rather than a child resource.

Normalize resolved targets into spec.targetRef using the existing CatalogObjectReference type; no separate namespace/resourceId/resourceName output fields or new reference schema. Use actual source UID/version, not Relay input IDs. A namespace context reference identifies that Namespace; omitted cluster context has null reference. Captured scope remains internal/evidenced and still enforces one Namespace incarnation or cluster per batch. Contract gates assert type reuse, reference normalization, no check/key wrappers and selector-mode applicability.
