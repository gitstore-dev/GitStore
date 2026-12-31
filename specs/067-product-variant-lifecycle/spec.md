# Feature Specification: ProductVariant Full Lifecycle

**Feature Branch**: `067-product-variant-lifecycle`

**Created**: 2026-10-09

**Updated**: 2026-11-30

**Status**: In progress (implemented and merged in #482; Q-067 production qualification and deployed recovery tasks open)

**Input**: Complete ProductVariant lifecycle parity with Namespace, Repository, Product, and CategoryTaxonomy: Git push and Git-delegating GraphQL mutations, validation and admission, controller reconciliation, owner references, and finalizer-governed deletion. Include [#467](https://github.com/gitstore-dev/GitStore/issues/467), the optional-SKU slice of [#500](https://github.com/gitstore-dev/GitStore/issues/500), an explicit reusable state-machine contract, and the keyed inline-CHOICE structural slice of [#492](https://github.com/gitstore-dev/GitStore/issues/492) across Product, Variant and Translation contracts.

## Clarifications

### Session 2026-10-09

- Use the next globally unused feature number, `067`, rather than the command's per-short-name `001`, because the existing planning scripts resolve feature directories by numeric prefix.
- Reject new submissions containing invalid selected options or pricing expressions. If a later parent change invalidates an existing variant, retain that variant and mark it not ready.

### Session 2026-11-23

- Refresh this existing feature against the current shipped contracts and confirmed runtime gaps; specification changes do not implement those gaps or certify runtime readiness.
- A push proposing deletion of both a Product and a still-existing blocking variant is rejected as a whole before either deletion starts. Authors delete variants first, wait for final removal, then delete the Product. No partial termination outcome is introduced.
- Current-state reads fail closed: stale positive parent resolution or readiness is withheld when current parent evidence cannot be verified. Persisted observations converge asynchronously; historical watch events are not promises of current readiness.
- ProductVariant already participates in durable resource observation and Translation target support. Extend those integrations rather than replace them or treat them as deferred capabilities.
- Scope #500's optional-SKU authoring, lookup, uniqueness, immutable-assignment and recovery contracts into this feature. SKU may be assigned once after admission without one; an admitted non-empty SKU cannot subsequently be changed or cleared. This intentionally replaces warning-only handling, not merely its documentation.
- Specify the lifecycle and SKU state machines. Implementation MUST reuse a suitable existing state-machine engine; if none exists, deliver a reusable engine rather than variant-specific transition logic. Reuse existing persistence, admission and reconciliation boundaries rather than introducing a second workflow runtime.
- Pull #492's keyed inline CHOICE structure into this feature: Product-local `{key, inline}` option bindings, keyed choice objects and Variant `{optionKey, valueKey}` selections. Update planned Product/Variant schemas and Product Translation descriptors together. Keep reusable definitions/references, other types and remaining no-axis/incomplete/publication policy with #492; no full-issue-closeout claim.
- Include typed, bounded CEL admission validation, structural pricing checks, truthful validation evidence and safe reads of malformed legacy pricing. Defer the pricing runtime contract itself, not just its implementation: this feature does not select prices, evaluate cart eligibility or settle strategy/rounding semantics.
- Target an initial alpha release with no supported previously released baseline. Allow coordinated deployment and fix-forward only; do not require a legacy-release migration/backfill program, compatibility preparation release or MAJOR bump for unreleased schema changes. Preserve persistent state, bounded recovery and concurrent-replica correctness.
- Customer authorization groups from specs 065/066 are not pricing segments. Remove obsolete VIP/customer-group pricing examples; customer segments and their CEL symbols remain deferred, not renamed into the static profile.
- Dependency-late authoring is a core capability: accept otherwise valid variants before Products and preserve Translations before their permitted targets. Conditions distinguish admission from readiness; dependency creation drives reconciliation without requiring a new author edit. Dependency fencing must protect attachment/readiness, not make missing dependencies an admission-order requirement.
- This expansion is planning-only. Live Product/Variant schemas, parsers and APIs change together during implementation, not as isolated schema edits now.

### Session 2026-11-30

- Relax the cross-partition attach-versus-Product-termination guarantee. Variant writes remain version-CAS guarded with per-key unique claims (name, SKU, canonical combination) reserved before publication, but no multi-partition Product relation head, operation token or write-fence protocol is required. A variant that races onto a Product that starts terminating or is removed converges asynchronously to `ProductResolved=False` (`ProductTerminating` or missing parent) and not ready; the defensive recovery already required by FR-012 covers it. Reads keep failing closed under FR-028.
- Product termination still rejects live blocking variants and final Product removal still performs a fresh blocking-dependent check. The residual window is a variant attaching between that check and removal; it is bounded by controller convergence, detected as a missing or replaced parent, and never silently retained as resolved. Strict relation-head fencing is deferred and may be reinstated if the window proves to matter in practice.
- Uniqueness, immutability and duplicate-safety guarantees for SKU and combination claims, UID/version CAS, foreground deletion, finalizers and ownership are unchanged.

## Current Runtime Baseline

The following gaps were confirmed during the 2026-11-23 source and focused-test
review. This is the implementation starting point, not the desired contract.

| Area | Existing behavior to preserve or replace | Required outcome |
| --- | --- | --- |
| Authoring API | Variant queries and typed watches exist, but variant authoring and dedicated status/completion mutations do not | Deliver the Git-delegating Admin mutation and controller contracts |
| Reconciliation | The variant observer used by Translation has a no-op reconciler, not a variant lifecycle reconciler | Resolve later-created parents, reevaluate options, maintain readiness and complete deletion without another author edit |
| Deletion | Git admission directly removes variants; the current deletion test expects immediate absence | Replace immediate removal with visible termination and guarded finalization |
| Validation | Invalid options/pricing produce failed conditions without denial; parent lookup errors resemble absence and unavailable pricing validation may be skipped | Reject known invalid submissions and distinguish operational unavailability from a verified missing parent |
| Admission outcomes | Duplicate-SKU creation can be silently skipped and creation persistence failures can be logged without propagating failure | Report conflicts and incomplete/failed admission explicitly, including after Git acceptance |
| Uniqueness and relationships | Datastore SKU reservations exist; canonical selected-options claims do not. Nested Product-to-variant pagination hydrates the whole family before slicing | Preserve SKU safety, add combination uniqueness, and bound relationship work to the requested page |
| Shared integrations | Durable typed/generic observation, owner-reference projections, version checks and Translation target fencing already exist | Preserve their contracts across every new lifecycle writer and recovery path |
| SKU and transitions | Non-empty SKU reservations exist, but optionality is not a consistent end-to-end contract. The scoped graph/source review did not identify a reusable state-machine engine | Verify reuse during planning; deliver optional SKU and guarded immutable assignment using an existing suitable engine or a new reusable one |
| CEL and pricing | CEL checks syntax only, treats a nil environment as success and counts parsed expressions as compiled. Invalid decimal text can become a zero-valued Admin amount. Existing structural checks already reject unknown strategies, reversed validity windows and inverted quantity ranges | Add typed/bounded admission checks, exact monetary validation and fail-closed read/evidence handling; do not imply a pricing runtime exists |
| Option structure | Product options use `name`/flat string values, Variant selections use `name`/`value`, and Translation selects option `name` | Move the scoped contracts together to stable keys, owned inline CHOICE definitions, choice titles and matching Translation descriptors; reusable resources remain deferred |

Representative evidence:
[variant admission](../../gitstore-api/internal/cataloggrpc/server.go),
[validation policy](../../gitstore-api/internal/admission/catalog/product_variant_policy.go),
[variant resolvers](../../gitstore-api/internal/admin/graph/resolver/product_variant.resolvers.go),
[controller registration](../../gitstore-controller-manager/cmd/controller/main.go),
and [existing admission regressions](../../gitstore-api/internal/cataloggrpc/server_test.go).
Tests asserting older behavior must be updated, not treated as proof of the new
contract.

## Admission Is Not Readiness

GitStore accepts desired state independently of the arrival order of supported
catalog dependencies. A ProductVariant may precede its Product, just as a
Translation may precede its permitted target under spec 071 FR-014. This enables
independent authoring rather than requiring a manually sorted deployment.

An admitted unresolved resource retains its identity, source revision and
durable work. Conditions advertise which dependency-dependent checks remain
unevaluated and withhold `Ready=True`; absence is not failed admission or a
reason to keep a successfully persisted Git callback unacknowledged. Dependency
creation, bootstrap/relist and restart recovery must discover the resource and
reevaluate it without resubmission or rewriting its desired state.

This does not accept known-invalid input or bypass authorization, active owning
namespace/repository requirements, claims or deletion safety. Unavailable proof
is not verified absence. Each kind defines its own readiness checks; referencing
another object does not introduce a blanket transitive `Ready=True` prerequisite.

## Delivery and Verification Stages

**Implementation/PR readiness** requires focused correctness tests for the
changed paths, the full default `make pr-ready`, reviewed contracts, executable
authoring examples, and initial deployment/recovery documentation. Focused tests must cover
both datastore contracts, concurrent API/controller actors, stale and duplicate
work, dependency failure, populated-state recovery/repair, Translation
invalidation, authorization revocation, optional-SKU transitions, CEL/pricing
validation and malformed-price reads, and the endpoint boundary. Known unsafe
deployment or data-loss paths block implementation readiness.

**Production qualification** additionally requires the declared dataset,
sustained-load/soak, overload and full deployed fault/replacement exercises below.
These may remain explicitly deferred for alpha delivery; each deferred gate
must have an owner and tracked follow-up before feature closeout. Deferred or
failed evidence is not a pass and must not support production claims. No
complete deployed mixed-version rehearsal or production-scale run is required
for this specification-only update or every implementation PR.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Authors manage variants through one auditable lifecycle (Priority: P1)

A catalog author creates, updates, or requests deletion of a ProductVariant through a Git push or a management mutation. Both entry points produce the same authored history, validation decisions, admitted identity, and lifecycle outcome. A mutation is not a second source of desired state.

**Why this priority**: ProductVariant represents a sellable offering, whether or not a merchant assigns a SKU. Inconsistent write paths can admit contradictory product, option, or pricing information.

**Independent Test**: Create and update equivalent variants through each entry point, including a variant authored at a non-default path. Compare their desired state, revision, validation outcomes, and identity behavior.

**Acceptance Scenarios**:

1. **Given** an authorized author and active namespace/repository, **When** a valid variant is created through either entry point, **Then** it has one immutable UID, an admitted revision, repository ownership, and visible admission status.
2. **Given** a variant admitted from a user-chosen repository and path, **When** the author updates it through a management mutation, **Then** the original source is updated, not copied to another repository or path.
3. **Given** an existing variant, **When** its spec or Markdown body changes, **Then** its UID remains stable and its generation advances; a path-only move or labels/annotations-only change preserves generation while advancing resource version.
4. **Given** an invalid submission, an unauthorized submission, or a failed Git write, **When** either entry point processes it, **Then** the author receives an explicit failure and no successful admitted variant change is reported.
5. **Given** a proposed in-place parent-product change or cross-namespace reference, **When** it is submitted, **Then** it is rejected; changing the parent requires deleting the old variant and creating a new one.
6. **Given** concurrent submissions for the same identity, namespace SKU, or parent/selected-options combination, **When** they compete, **Then** at most one conflicting claim succeeds and the others receive explicit conflict outcomes.
7. **Given** a duplicate-SKU conflict or a persistence/validation-dependency failure, **When** admission cannot complete, **Then** the affected resource and source revision have an explicit rejected, failed, or recoverably incomplete outcome; logging and silently skipping the variant is not success.
8. **Given** equivalent Git/Admin input omitting `inventory.managed` or `quantity.min` within supplied objects, **When** it is admitted, **Then** both paths retain the existing false/zero defaults rather than making these fields newly mandatory.

---

### User Story 2 - Variants resolve their parent and remain truthfully ready (Priority: P1)

An author can push a Product and its variants together, or supply a missing Product later. The system converges the variants without requiring another variant edit. Readiness reflects the current admitted variant and parent, not the order in which resources happened to arrive.

**Why this priority**: Single-pass catalog authoring and trustworthy readiness are necessary for safe downstream use of the sellable offering.

**Independent Test**: Submit variants before and alongside their Product, then change the Product's options. Verify automatic resolution, option reevaluation, and eventual recovery without rewriting the variants.

**Acceptance Scenarios**:

1. **Given** a valid variant whose named Product is absent, **When** admission completes, **Then** the variant is retained with `ProductResolved=False`, reason `ProductNotFound`, and `Ready=False`, rather than being rejected merely because the parent is not yet present.
2. **Given** a Product and its variants in one push, **When** they are processed in any order, **Then** every valid variant eventually resolves the admitted Product UID and acquires the correct blocking Product owner reference.
3. **Given** a known Product, **When** a new variant submission contains an unknown option key, unoffered value key or invalid pricing expression, **Then** the submission is rejected and the previously admitted variant, if any, remains unchanged.
4. **Given** an admitted variant, **When** its parent's options change incompatibly, **Then** the variant remains present with failed option compatibility and `Ready=False`; restoring compatible options restores readiness automatically.
5. **Given** an unresolved variant and a lookup outage, **When** reconciliation cannot determine whether the Product exists, **Then** it reports an operational failure and retries, rather than presenting the outage as `ProductNotFound` or successful resolution.
6. **Given** two controllers processing duplicate or stale work, **When** a newer variant or Product version already exists, **Then** stale results cannot restore obsolete resolved data, readiness, or ownership.
7. **Given** a Product is created or its options change in the same candidate as a variant, **When** validation runs, **Then** it checks the proposed Product options regardless of file order and rejects an incompatible new variant before accepting the Git change.
8. **Given** a parent changes after a variant's last successful reconciliation, **When** a current-state read cannot verify that observation against the current parent identity and relevant version/content, **Then** it withholds positive resolution/readiness without rewriting stored status; reconciliation later persists the actual outcome.
9. **Given** a never-attached variant admitted before its Product, **When** admission, update or deletion runs without a Product relation head, **Then** the variant's own fenced workflow remains usable and a successful admission completes normally. If the Product appears before watch startup or during process replacement, durable discovery/bootstrap still triggers guarded resolution without another variant edit or generation change.

---

### User Story 3 - Parent termination cannot remain successfully resolved (Priority: P1)

An operator inspecting a variant must never be told that a terminating Product is an available parent. This closes #467 while preserving the existing rule that blocking variants prevent Product deletion; decoupling readiness does not mean deleting the variant or dropping its ownership protection.

**Why this priority**: Stale resolution misrepresents parent availability and can undermine deletion safety if corrected by removing the wrong relationship.

**Independent Test**: Seed a defensive race/legacy fixture containing a terminating Product and a still-linked variant. Read before the controller receives the transition and verify fail-closed resolution, then observe persisted convergence before Product removal. Repeat after controller replacement and with a stale reconciliation result.

**Acceptance Scenarios**:

1. **Given** a linked variant whose Product has a deletion timestamp, **When** the Product transition is observed or recovered after restart, **Then** the variant becomes `ProductResolved=False` with reason `ProductTerminating`, becomes `Ready=False`, and no longer exposes that Product as successfully resolved.
2. **Given** that same variant, **When** its resolution is invalidated, **Then** its authored parent reference and existing blocking Product owner reference remain intact and the Product cannot be finally removed while the blocker remains.
3. **Given** a terminating Product, **When** a new variant submission attempts to target it, **Then** admission rejects the submission and creates no new blocking relationship.
4. **Given** an already-admitted unresolved variant, **When** its named Product is discovered to be terminating, **Then** it remains unresolved with reason `ProductTerminating` and acquires no new Product owner reference.
5. **Given** a Product with a live blocking variant, **When** ordinary Product deletion is requested, **Then** the request is still rejected; this feature does not introduce cascading deletion to make the request succeed.
6. **Given** an old Product identity has disappeared and a Product with the same name is later created, **When** a previously linked variant is reconciled, **Then** it is not silently transferred to the replacement UID; the author must delete and recreate it. A variant that has never resolved may resolve the new Product normally.
7. **Given** stored positive resolution for a now-terminating Product, **When** any current-state variant read occurs before reconciliation, **Then** the response withholds the resolved Product and positive readiness while preserving authored references and stored blocking ownership. An uncertain lookup yields an unavailable/unknown observation, never `ProductNotFound`.

---

### User Story 4 - Variant deletion is visible, safe, and recoverable (Priority: P1)

An author removes a variant through either authoring path. The variant becomes visibly terminating while cleanup runs, and is permanently removed only when deletion protections are satisfied. The operator can see why deletion is waiting.

**Why this priority**: Immediate projection removal bypasses finalizers, loses lifecycle evidence, and can release Product deletion protection prematurely.

**Independent Test**: Request variant deletion with and without a blocking dependent or an additional finalizer. Replace a controller during cleanup, retry deletion, and verify that parent deletion becomes eligible only after the variant is safely removed.

**Acceptance Scenarios**:

1. **Given** an eligible variant, **When** its manifest is deleted through a push or management mutation, **Then** the admitted record first exposes a deletion timestamp, foreground-deletion finalizer, and terminating state.
2. **Given** a terminating variant, **When** an author repeats deletion, **Then** the response identifies the already-started workflow rather than producing a competing deletion or a false not-found result.
3. **Given** a blocking dependent or uncompleted finalizer, **When** cleanup runs, **Then** the variant remains readable as terminating, stays not ready, and retains the ownership needed to protect its parent.
4. **Given** cleanup and all finalizers are complete and a fresh dependent check finds no blocker, **When** deletion finishes, **Then** the variant is removed exactly once and its final removal is observable separately from termination.
5. **Given** a deleted variant name, **When** the author recreates it after final removal, **Then** the new variant receives a new UID; recreation before final removal is rejected.
6. **Given** one push proposes deleting both a variant and its Product, **When** the variant still exists, **Then** the entire push is rejected before the Git change or either termination is accepted. The author removes the variant separately, waits for cleanup and final removal, then retries Product deletion.
7. **Given** a completion request for an old variant incarnation, **When** its name now belongs to a new UID or its resource version has advanced, **Then** completion fails without changing the new/current resource.
8. **Given** an eligible variant deletion, **When** its Admin mutation returns, **Then** it returns the current terminating envelope and the shared mandatory outcome `TERMINATION_STARTED` or `ALREADY_TERMINATING`.

---

### User Story 5 - Authorized consumers can read and resume the complete lifecycle (Priority: P1)

Management clients and controllers can look up variants, page them by namespace or parent, and resume change observation through another service replica. Every read consistently distinguishes unresolved, ready, terminating, and finally deleted resources.

**Why this priority**: Reconciliation and operators need a complete, secure view of lifecycle transitions, not a process-local approximation.

**Independent Test**: Bootstrap a paged list and change stream, perform all lifecycle transitions, and resume from a saved cursor on another replica. Repeat with insufficient permissions and an expired cursor.

**Acceptance Scenarios**:

1. **Given** an authorized reader, **When** it uses identifier lookup, namespace listing, node lookup, or a Product's variant relationship, **Then** it receives consistent lifecycle metadata and status within the same authorized scope.
2. **Given** creates, updates, status changes, and deletions during list bootstrap, **When** a consumer finishes listing and drains changes, **Then** it obtains a complete view without missing acknowledged transitions.
3. **Given** a retained observation cursor, **When** the consumer reconnects through another replica, **Then** it resumes subsequent ordered changes; expiry or unavailable continuity yields an explicit recovery outcome.
4. **Given** an unauthorized or cross-namespace caller, **When** it requests any variant read, relationship, observation, or mutation surface, **Then** it receives no protected payload, existence disclosure, or usable cursor.
5. **Given** an author without lifecycle-system privileges, **When** it attempts to set status, ownership, finalizers, deletion timestamp, or identity/version fields, **Then** the write is rejected.
6. **Given** a controller permitted to report status but not permanently remove resources, **When** it attempts final deletion, **Then** the operation is denied independently of its status permission.
7. **Given** an open typed or generic variant watch, **When** its grant is revoked or its identity expires or is disabled, **Then** delivery stops within the existing authorization-revocation bound on either API replica and a reconnect cannot reuse the revoked authority.
8. **Given** a Product with a large variant family, **When** a reader requests one page, **Then** lookup/hydration work is bounded by the page contract rather than the whole family, and a same-name replacement Product does not inherit the previous UID's linked variants.
9. **Given** variant management fields or an Admin variant ID, **When** they are submitted through Storefront, **Then** no management state or lifecycle operation is exposed; new variant mutations and subscriptions remain on `/admin/graphql`.

---

### User Story 6 - Operators recover safely under sustained catalog work (Priority: P2)

Operators can replace service processes, sustain catalog changes, and diagnose delayed resolution or deletion without losing acknowledged work or allowing one large Product family to starve unrelated variants.

**Why this priority**: Lifecycle parity must hold during real load and failures, not only for one resource on one process.

**Independent Test**: For implementation readiness, exercise bounded concurrent actors, interrupted durable work and populated-state recovery/repair fixtures. Production qualification additionally runs the declared workload with two API and two controller instances, process replacement and dependency interruption.

**Acceptance Scenarios**:

1. **Given** sustained authoring and observation, **When** an API or controller process is replaced or compatible versions overlap, **Then** accepted work survives, stale work cannot overwrite newer state, and lifecycle outcomes remain correct.
2. **Given** work exceeds configured capacity, **When** overload protection activates, **Then** callers receive explicit retryable outcomes, accepted work is recoverable, and unrelated healthy consumers keep progressing.
3. **Given** an interrupted parent reevaluation or deletion workflow, **When** dependencies recover, **Then** work resumes without a new author edit and meets the declared recovery deadline.
4. **Given** an operator investigating a stuck variant, **When** they inspect status and operational evidence, **Then** they can identify the resource, revision, failing phase, retry state, and authorization decision without exposing credentials.
5. **Given** a recovery fixture containing duplicate combinations, incomplete ownership or malformed data, **When** bounded repair/revalidation runs, **Then** it reports affected identities, retains their source and deletion protection, and prevents unverified positive readiness without choosing an arbitrary winner or silently deleting data.
6. **Given** interrupted deployment or recovery, **When** processing resumes, **Then** accepted work remains resumable and protected; incompatible development binaries remain stopped, and a failed deployment is fixed forward rather than downgraded. No legacy-release backfill program is required.

---

### User Story 7 - Existing Translations follow variant lifecycle changes (Priority: P1)

A catalog author can continue translating a variant's supported presentation
fields while the variant is edited, terminated or replaced. Lifecycle work
must not leave a Translation falsely ready or attach it to a new incarnation.

**Why this priority**: ProductVariant is already a supported Translation target.
Its new lifecycle writers must preserve that shipped dependency contract.

**Independent Test**: Resolve Translations against a variant, edit its title/body,
perform status-only changes, terminate and recreate it, and interrupt dependency
fan-out. Check freshness and identity-bound resolution without applying any
localized content to the variant.

**Acceptance Scenarios**:

1. **Given** a Translation resolved against a variant, **When** eligible source content changes, **Then** existing target fencing and durable invalidation withdraw stale readiness and trigger revalidation; source and Translation content are not merged or rewritten.
2. **Given** a Translation bound to a variant UID, **When** that variant terminates, is finally removed or is replaced under the same name, **Then** stale target resolution is withheld and the replacement UID is not silently substituted.
3. **Given** a status-only variant change, **When** target dependency handling runs, **Then** it preserves existing material-versus-resource-version-pin semantics and avoids unnecessary full dependent traversal.
4. **Given** lifecycle processing interrupted during invalidation, **When** another process resumes, **Then** target writer/freshness protections and durable fan-out recover without losing accepted work or claiming that localized delivery exists.
5. **Given** an otherwise valid Translation referencing an absent ProductVariant, followed later by that variant and then its Product, **When** the resources arrive separately and reconciliation runs, **Then** each source is retained and each kind's conditions reflect its own verified checks without resubmission. Variant lifecycle work preserves the existing Translation target contract and does not add a blanket dependency-Ready requirement.

---

### User Story 8 - Authors assign optional SKUs without changing variant identity (Priority: P1)

An author can manage a variant without a merchant SKU, assign one later when
needed, and rely on that assignment remaining stable. Inventory is an optional
capability, not an implied property of every offering.

**Why this priority**: Requiring a stock-control identifier for every offering
excludes legitimate catalog uses; mutable or conflicting assignments undermine
integrations and lookup safety.

**Independent Test**: Exercise both authoring paths and datastore contracts with
absent and assigned SKUs, competing assignments, deletion/recreation and
interrupted processing. Run the transition engine's contract tests with both
variant transitions and a minimal non-variant machine.

**Acceptance Scenarios**:

1. **Given** several otherwise valid variants with distinct valid combinations, **When** they are admitted without SKU, **Then** all retain independent UID/name/combination identities, none reserves an empty SKU, and absence alone does not prevent readiness.
2. **Given** an active variant without SKU, **When** an authorized author assigns an available non-empty SKU, **Then** its UID, parent and selected-option identity stay unchanged, its generation/version advance normally, and namespace SKU lookup finds that variant.
3. **Given** an assigned SKU, **When** an author changes or clears it through either path, including by removing it from a replacement manifest, **Then** the submission is rejected without changing the prior resource or releasing its claim. Repeating the same value is allowed without a fabricated assignment transition.
4. **Given** concurrent first assignments of one SKU to different variants, **When** they compete or processing is retried after interruption, **Then** at most one assignment succeeds, failed attempts retain their prior state, and recovery cannot expose an assigned SKU without its matching claim.
5. **Given** a terminating variant with an assigned SKU, **When** another variant requests that SKU or the terminating variant receives an assignment/update, **Then** both are rejected; only safe final removal releases the claim, after which a new variant may acquire it.
6. **Given** tracked merchandise with an assigned SKU and untracked digital, food order-ahead or serialized vehicle/reservation examples without one, **When** core catalog validation runs, **Then** otherwise valid variants can be admitted without assuming stock, entitlement, preparation, VIN, reservation or checkout support. Any future capability-specific SKU requirement is identified as a separate gate, not a universal admission rule.
7. **Given** the same state/event/guard evidence or a forbidden transition in a second resource-neutral machine, **When** the reusable engine evaluates it, **Then** it returns the same explicit decision without side effects; integration tests separately prove authorized, version-fenced persistence and safe retry for variant transitions.

---

### User Story 9 - Authors receive trustworthy pricing validation, not a quoted price (Priority: P1)

An author receives consistent field-specific feedback for malformed pricing or
unsupported CEL expressions before changing Git. A reader can distinguish
validated catalog configuration from an evaluated, currently applicable price.

**Why this priority**: Syntax-only success and silently substituted zero amounts
can misrepresent an offering even before a pricing runtime is delivered.

**Independent Test**: Exercise both authoring paths with typed CEL expressions,
invalid identifiers/types/results, validation-limit boundaries and malformed
amounts. Seed legacy malformed data and outdated validation evidence in both
backends; verify safe reads and recovery without evaluating a cart or quote.

**Acceptance Scenarios**:

1. **Given** eligibility expressions `true`, `42`, an undeclared identifier or an invalid function argument type, **When** admission checks them against the active declared validation profile, **Then** the valid Boolean expression passes and the others receive field-specific rejection; parsing alone is not success.
2. **Given** expressions exceeding a declared length, count, nesting or static-cost bound, **When** either authoring path validates them, **Then** the request fails explicitly within its validation budget and leaves previously admitted state unchanged. An unavailable validator/profile produces an operational failure, never `PricingAccepted=True`.
3. **Given** malformed decimal text, an unsupported currency code, missing/duplicate price names or invalid structural ranges, **When** they are authored, **Then** admission rejects the affected fields consistently. Valid decimal values retain exact numeric value without floating-point conversion, rounding or rewriting Git.
4. **Given** legacy stored malformed amounts or structurally invalid pricing, **When** an authorized client reads the variant through any current-state surface, **Then** it receives an attributable error rather than a zero/substitute price or positive pricing/readiness claim; bounded audit identifies the resource for authored correction without deleting its source or blockers.
5. **Given** pricing content or its validation profile changes while validation/status work is in flight, **When** an old result is reused or persisted, **Then** stale evidence cannot establish positive pricing/readiness. Bounded durable revalidation converges without a new author edit; a parse-only count is never advertised as successful compilation.
6. **Given** absent pricing, an empty price collection or structurally valid but currently unassessed rules, **When** catalog validation succeeds, **Then** no result asserts that a price is applicable, a price set covers a currency/quantity/time, or a quote/release is eligible. Empty eligibility combinations retain no certified runtime truth value.
7. **Given** an active pricing-profile change with no variant edit or parent event, **When** startup/repeating durable validation traversal runs or resumes after replacement, **Then** untouched variants reach the API static validator, including unresolved variants and malformed-price fixtures. Work is durable before cursor advancement; operational errors retry, failed static checks remain explicit, and unchanged valid evidence emits no fabricated transition.

---

### User Story 10 - Authors use stable keyed inline options ready for future reuse (Priority: P1)

An author defines Product-local CHOICE axes with stable option/choice keys and
mutable titles. Variants select keys through their Product, so presentation
edits and reordering do not rename a combination. The binding wrapper separates
owned definition content from identity for later reusable-attribute design.

**Why this priority**: Building new uniqueness, freshness and Translation paths
on the old flat shape would require another cross-resource rewrite.

**Independent Test**: Exercise proposed Product/Variant JSON and GraphQL
contracts together, same-candidate/dependency-late validation, label/reorder
edits, key removal/restoration, canonical claims and keyed Translation paths.

**Acceptance Scenarios**:

1. **Given** a Product authored with `{key, inline: {title, dataType: Choice, values: [{key, title}]}}`, **When** Git or Admin authors it and a Variant with `{optionKey, valueKey}`, **Then** both paths preserve the same keyed structure and apply identical structural/semantic checks. GraphQL uses `CHOICE`, explicitly mapping to/from authored `Choice` under #549's enum boundary.
2. **Given** stable keys, **When** titles or option/choice order change, **Then** Variant selections and canonical combination identity remain unchanged; presentation changes still invalidate affected Translation material evidence.
3. **Given** malformed/duplicate keys, unsupported sources/types or exceeded option/choice limits, **When** submitted, **Then** admission rejects locally with attributable diagnostics even if the Product dependency is absent. Unknown offered selections are checked against a known/same-candidate Product or deferred until it exists.
4. **Given** an existing selection whose key is removed or changed, **When** the Product is reconciled, **Then** the Variant remains authored with explicit failed compatibility and cannot gain stale readiness. Restoring compatible keys permits recovery without a Variant edit; no list-member finalizer or server rename rewrites Git.
5. **Given** Product option and choice title Translations, **When** paths use `spec.options{color}.inline.title` or `spec.options{color}.inline.values{black}.title`, **Then** exact `key` descriptors resolve only owned text. Keys/selections remain ineligible, old flat-title paths do not silently retarget, and absent permitted targets remain admissible unresolved.
6. **Given** a future proposed extraction preserving binding/choice keys and meaning, **When** reviewers assess this structure, **Then** Variant selection shape does not need to change, but reusable resolution and Translation ownership/retargeting are still separately designed. This feature rejects `definitionRef`/`valueKeys`, does not instantiate Cartesian variants and does not settle remaining #492 policies.

### Edge Cases

- Missing parent is a supported unresolved state; an unreadable or unavailable parent is an operational error, not evidence of absence.
- A Product can be admitted after its variants, and parent option changes can arrive while variant resolution is in flight.
- A terminating Product plus a live variant is a defensive recovery case, not permission to weaken the existing Product deletion precondition.
- Existing variants invalidated by parent changes stay stored; new submissions with known invalid options or pricing are rejected.
- Differently ordered equivalent complete keyed combinations follow the same per-parent uniqueness rule. No-axis/default variants, incomplete drafts and future release-selection uniqueness remain #492 design decisions, not consequences of omitting SKU.
- Moving a source file preserves identity; renaming the resource is guarded deletion plus creation, not an in-place identity edit.
- Re-adding a manifest while the prior variant is terminating cannot cancel deletion or resurrect its UID.
- An old resolved parent UID cannot be replaced by a same-name Product merely because a stale event or name lookup found it.
- Finalizers owned by another component are preserved; a cleanup error or uncertain dependent lookup blocks final removal.
- Interrupted post-acceptance processing must remain visibly incomplete and recoverable, not silently appear admitted.
- Slow observers, expired cursors, status-only changes, repeated no-op work, and resume on another replica must have explicit, consistent outcomes.
- Repository or namespace termination must not permit new variants or bypass existing owner-deletion protections.
- A same-candidate Product option edit must not validate a new variant against the old stored Product or depend on filename ordering.
- A parent may change between variant status calculation and persistence; matching the variant's generation alone is not proof of parent freshness.
- Current-state read masking must not mutate persisted status, fabricate watch transitions or reinterpret historical replay as current readiness.
- Permission revocation applies to already-open typed/generic watches, not only new requests.
- Legacy duplicate combinations and ambiguous parent-UID bindings require explicit diagnostics/repair; name lookup is not permission to rebind an old variant.
- New lifecycle writers must retain Translation target fencing and coverage guarantees, including after interrupted writes, recovery and fix-forward deployment.
- Omitted, null and empty SKU values represent absence, not three reservable identities; whitespace-only SKU is invalid and non-empty values are not silently trimmed or case-folded.
- Omitting SKU in a patch-style mutation preserves the current value; explicitly clearing it, or omitting it from a complete replacement manifest, attempts removal and is rejected after assignment.
- A Git revert cannot clear or change an admitted SKU. Deleting and recreating a variant is a new UID and must still wait for final removal before reusing its claim.
- Legacy rows without SKU must not collide on an empty index key; ambiguous/conflicting legacy non-empty assignments require diagnostics and repair, not an arbitrary winner.
- A syntactically valid CEL expression can still contain undeclared names, invalid calls or a non-Boolean result; validation must not evaluate it using a fabricated cart.
- Validator/profile unavailability differs from a rejected expression. Absence of pricing or expressions requires no CEL evaluation and must not be reported as a compiler outage.
- Malformed stored amounts must not turn into zero, null-as-success, rounded values or an apparently valid price. Repair never rewrites Git-authored amounts server-side.
- Validation evidence must expire logically when its pricing content or active profile changes, including across rolling versions; unchanged variant generation alone is insufficient proof.
- Equal priorities, overlapping windows/quantity bands, signed amounts, percentage meanings, currency rounding and empty `All`/`Any` combinations do not acquire execution semantics from structural acceptance.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: Git MUST remain the canonical source of ProductVariant desired state. Authorized Git pushes and GraphQL create, update, and delete mutations MUST traverse equivalent validation and admission; mutations MUST NOT directly persist authored desired state.
- **FR-002**: Admin MUST provide `createProductVariant`, `updateProductVariant` and `deleteProductVariant`. Creation MUST use the namespace's `gitstore-system` repository. Updates and deletion MUST use the existing variant's admitted repository and source-path provenance, including non-system repositories and moved files. Mutation inputs MUST NOT add repository/path selectors. Deletion MUST accept the standard opaque Admin resource ID and return the current terminating variant envelope plus mandatory shared `ResourceDeletionOutcome`, using `TERMINATION_STARTED` or `ALREADY_TERMINATING`, not a legacy `deletedIdentifier`.
- **FR-003**: Both authoring paths MUST report validation, authorization, uniqueness conflict, Git-write, and admission failures explicitly using existing bounded admission diagnostics and response-reporting conventions. A known invalid submission MUST NOT replace previously admitted state or be reported as successful admission. Silent skipping, log-only persistence errors and successful callbacks with an unreported missing projection MUST NOT count as admission success. If processing is interrupted after a Git change is accepted, Git acceptance and the incomplete admission outcome MUST be distinguishable, attributable to the resource/source revision, and recoverable without claiming the ref was rejected or inventing projection success.
- **FR-004**: ProductVariant identity MUST be namespace-scoped and independent of file path. Mutable spec/body changes advance generation; provenance-only and labels/annotations-only changes do not. Every persisted lifecycle change advances resource version, and delete/recreate assigns a new UID.
- **FR-005**: Namespace, identity, and parent-product reference MUST NOT be changed in place. Namespace and repository MUST be active for new admissions. Cross-namespace parent references and user-authored system metadata/status MUST be rejected.
- **FR-006**: Validation MUST preserve pricing, optional inventory policy, media references and Markdown body except for optional-SKU changes in FR-033/034, stronger pricing validation in FR-039 through FR-043 and the explicit keyed-option replacement in FR-045 through FR-050. Malformed documents, unknown option keys/unoffered value keys against a known or same-candidate parent, structurally invalid pricing and invalid pricing expressions MUST be rejected with field-specific reasons rather than admitted with failed conditions alone. Unavailable required pricing validation or parent lookup MUST produce operational failures, not skipped validation, successful checks or a false missing-parent result. This does not define #492's remaining incomplete-draft admission model.
- **FR-007**: Non-empty SKU values MUST be unique within a namespace on creation and first assignment; absence MUST NOT create a claim. Canonically equivalent complete keyed selected-options combinations MUST be unique per parent within a namespace, independent of ordering, titles, translations and SKU. Missing-parent deferral MUST NOT certify combination uniqueness or positive readiness before completeness and conflicts can be checked; conflicts discovered on resolution MUST remain explicit and non-ready. Concurrent submissions MUST NOT create competing successful claims; create/update conflicts MUST be explicit and MUST preserve prior admitted state/claims. Terminating variants retain applicable claims until safe final removal. No-axis/default, incomplete-draft and release-selection policy remains deferred; stable keys are scoped by FR-045 through FR-050.
- **FR-008**: A missing Product MUST NOT alone prevent successful admission of an otherwise valid variant, require an ordered submission or leave its completed admission perpetually pending. A never-attached variant MUST persist without requiring or fabricating a Product relation head, Product UID or blocking Product owner. It MUST retain source/identity, Repository ownership, applicable SKU claims and durable parent-name discovery/work, remain unresolved/not ready and support authorized update/deletion. Later Product creation and bootstrap/relist/recovery MUST trigger guarded resolution without a new variant edit or generation change. Same-namespace, non-terminating identity/options/claims MUST be verified before attachment/readiness; discovered conflicts remain explicit and non-ready. An already UID-bound variant MUST NOT use absence to discard ownership or rebind.
- **FR-009**: Reconciliation MUST respond to variant and relevant Product changes, recover pending work after restart, reevaluate option compatibility, and maintain generation-aware conditions and resolved summaries without requiring a new author edit.
- **FR-010**: `Ready=True` MUST require successful admission, current parent resolution, compatible selected options, structurally valid pricing with current validation evidence under FR-042, and a non-terminating variant. Unevaluated or failed required checks MUST NOT count as success. Pricing absence alone MUST NOT block readiness, and readiness MUST NOT certify an applicable price, quote, stock or release eligibility. Parent changes invalidating an existing variant MUST clear readiness without deleting or rewriting authored desired state.
- **FR-011**: System-managed owner references MUST identify the admitting Repository and, once resolved, the Product UID. Both relationships MUST preserve the existing blocking deletion-safety contract. Product ownership MUST NOT be reassigned to a replacement UID with the same name for an already-linked variant.
- **FR-012**: When a Product is terminating, every existing linked variant MUST converge to `ProductResolved=False` with reason `ProductTerminating`, clear its successfully resolved Product summary, and become not ready before parent removal is required. Current-state reads MUST already withhold stale positive resolution/readiness under FR-028 while this persisted convergence is pending. The authored parent reference and existing blocking ownership MUST remain intact. This is the acceptance requirement for #467.
- **FR-013**: New submissions targeting a terminating Product MUST be rejected. Already-admitted unresolved variants MUST NOT establish a new relationship to it; they MUST expose `ProductTerminating` and remain not ready.
- **FR-014**: Product deletion MUST continue rejecting live blocking variants, and final Product removal MUST continue performing a fresh blocking-dependent check. A push deleting a Product and any still-existing blocking variant MUST be rejected as a whole before Git acceptance or either termination starts; proposed manifest removal does not release a live blocker. Authors MUST be able to delete variants separately, wait for safe final removal, and retry Product deletion. This feature MUST NOT introduce partial batch termination, cascade-delete variants, remove owner references to evade that check, or create a Product-finalizer/variant-finalizer deadlock.
- **FR-015**: Variant deletion through either authoring path MUST enter a visible terminating state with deletion timestamp and foreground-deletion finalizer before permanent removal. A terminating variant MUST remain available to authorized management reads and MUST NOT be considered ready or accept ordinary desired-state updates.
- **FR-016**: Finalization MUST complete applicable existing membership/reference cleanup, preserve other components' finalizers, and verify blocking dependents at the removal boundary. Cleanup errors or uncertain lookups MUST prevent final removal. No nonexistent runtime subsystem may be treated as an implemented deletion guard.
- **FR-017**: Deletion, cleanup, status updates, and final removal MUST be duplicate-safe and reject stale concurrent writes. A blocking variant relationship MUST remain effective until safe variant removal, except for the bounded attach-after-final-check window accepted in the 2026-11-30 clarification, which MUST converge to a not-resolved variant; repeated deletion MUST resume or identify the same workflow. Final-removal authority MUST be separate from ordinary authoring and status authority.
- **FR-018**: Individual lookup, namespace connections, global node lookup, and the Product-to-variant connection MUST expose consistent desired state, provenance, status, owner references, finalizers, and deletion timestamp. Listings and relationships MUST use bounded indexed pagination and hydration without loading an entire namespace or Product family for one page, including freshness checks. Parent relationships MUST respect the resolved Product UID and MUST NOT transfer old linked variants to a same-name replacement.
- **FR-019**: ProductVariants MUST support the established durable resource-observation contract through typed and generic watches: gap-free bootstrap/list/drain, namespace and selector scoping, replica-portable opaque cursors, ordered replay, bookmarks, bounded delivery, and explicit expiry/unavailability recovery.
- **FR-020**: Every acknowledged admission, desired-state change, status/ownership change, termination/finalizer change, and final removal MUST be observable. Termination and final removal MUST remain distinct; failed requests and no-ops MUST NOT fabricate successful changes.
- **FR-021**: All variant entry points, including nested relationships, node lookup, typed/generic watches, status writes, and final deletion, MUST enforce configured pluggable authentication and authorization before exposing protected state. Human, service, and controller identities MUST remain namespace/repository isolated and least-privilege.
- **FR-022**: Reconciliation MUST preserve admission-owned evidence and unrelated computed summaries. Condition ownership MUST explicitly allow the lifecycle controller to reevaluate `ProductResolved`, `OptionsAccepted` and `Ready` after parent changes while retaining truthful admission/pricing evidence. Pricing revalidation under FR-042 MUST have explicit ownership of `PricingAccepted` and its content/profile evidence through the shared static validator; ordinary lifecycle work MUST NOT recertify pricing from old conditions or parse counts. Existing parent-category reconciliation and Product deletion behavior MUST remain correct; related counts or sums MUST be materialized asynchronously and MUST NOT be computed through live datastore aggregate queries on a read request.
- **FR-023**: Operators MUST receive attributable, credential-safe evidence of admission failure, unresolved or terminating parents, incompatible options, watch recovery, overload, cleanup blockers, and retry progress. Documentation MUST describe both authoring paths, condition meanings, finalization, permissions, rollout, and recovery.
- **FR-024**: Variant queries, relationships, mutations, node lookup and typed/generic watches MUST remain Admin-only current-catalog management surfaces at `/admin/graphql`, using the existing endpoint-scoped identifier contract. Storefront MUST NOT expose variant management fields, status or lifecycle operations and MUST reject Admin identifiers without revealing management state. Admission/readiness MUST NOT publish an offer or mutate immutable release/publication state. Product retirement semantics remain unchanged; this feature adds no independently authored variant retirement state.
- **FR-025**: Pre-acceptance validation MUST evaluate all rules decidable from the complete proposed candidate, including Product co-creation, parent option changes and conflicting variant combinations, independently of document order. Only a genuinely absent proposed parent permits missing-parent deferral. No same-candidate edit may bypass known-invalid rejection by consulting only the previously stored Product.
- **FR-026**: Admin MUST provide the dedicated `updateProductVariantStatus` contract with required resource-version CAS and the common `conditions`, `observedGeneration`, `lastAppliedRevision` and kind-specific `resolved` semantics. Successful reconciliation MUST identify the variant generation and its own applied source revision, plus the observed parent UID and relevant version/content evidence. Parent changes MUST invalidate obsolete positive results even when the variant generation is unchanged. Status and owner-reference changes MUST be concurrency-safe. Stale work MUST NOT restore obsolete positive resolution; a relationship that races onto a terminating or replaced Product converges to not-resolved under FR-012 rather than being prevented by a cross-partition fence.
- **FR-027**: Admin MUST provide `completeProductVariantDeletion`, bound to the exact opaque variant ID, namespace, name and expected resource version. A mismatched UID, stale version, non-terminating resource, unfinished foreign finalizer, cleanup failure or uncertain/live blocking dependent MUST prevent final removal. Retrying completion MUST never target a replacement incarnation. Completion uses distinct final-removal authority, not ordinary status authority.
- **FR-028**: Every current-state variant read surface MUST verify positive readiness/resolution against current variant and parent evidence using bounded, authorized lookups. A verified terminating parent MUST withhold the resolved Product and expose `ProductResolved=False`/`ProductTerminating` with no positive `Ready`; missing, replaced, incompatible or stale evidence MUST likewise withhold positive claims. Unavailable or unauthorized proof MUST fail closed without leaking parent existence or reporting false absence. Response masking MUST NOT change stored status, discard owner references, emit synthetic journal transitions or treat a stored observation as a freshness lease. Watch replay remains historical evidence and MUST NOT be rewritten or advertised as proof of current readiness.
- **FR-029**: New operations MUST use the finite canonical authorization catalog, including `productVariant.status.write` and distinct `productVariant.purge`, and preserve existing read/list/watch and management-read/list alternatives. Shipped controller and built-in role grants MUST be updated together with action generation and provider coverage, granting only required capabilities. Open typed/generic watches MUST preserve the existing bounded identity/permission rechecks and fail-closed revocation behavior across API replicas. No provider, default policy or controller identity may gain unrelated authoring authority.
- **FR-030**: Every new or changed variant lifecycle writer MUST preserve the existing Translation target source-identity, material/version fencing, coverage and invalidation contracts in both datastore backends. Content changes, termination, removal and replacement MUST withdraw stale Translation resolution and trigger bounded durable dependency work. Status-only changes MUST preserve material-versus-explicit-resource-version-pin semantics. Supported title/body translation and non-translatable selection/reference identities remain unchanged. This feature MUST NOT implement localized application, fallback or release/publication delivery.
- **FR-031**: ProductVariant MUST have an active lifecycle reconciler independent of whether Translation admission is enabled; a metadata observer is not lifecycle reconciliation. It MUST reuse the established paged list/watch, durable per-replica checkpoint/work, status and manager contracts. Pending work, parent indexes, bounded fan-out cursors, retry deadlines and quarantine MUST survive replacement, and lookup I/O errors MUST remain errors rather than absence. Production recovery MUST NOT require loading the entire variant catalog or family into process memory.
- **FR-032**: Initial alpha deployment MUST document coordinated schema/API/controller activation and fix-forward recovery, with no supported prior-release upgrade or downgrade path assumed. Persistent source, accepted revisions, authoritative lifecycle state, claims, pending intents, finalizers and checkpoints MUST be preserved; applied migration history MUST NOT be rewritten or implicitly reseeded. Bounded resumable recovery/repair MUST preserve canonical combination claims, immutable parent-UID evidence, owner-reference projections and Translation target coverage. Conflicts, invalid data or ambiguous bindings encountered during recovery MUST be reported and retained without arbitrary winner selection, automatic deletion, name-only rebinding or unverified positive readiness. No legacy-release audit/backfill or compatibility-release machinery is required solely for hypothetical deployments.
  Recovery under FR-032 MUST automatically converge repairable derived drift on startup/resume, when detected and through bounded recurring verification for missed events, with zero routine operator projection commands. Claims/coordination authority and genuine authoritative conflicts are not disposable projections. Select indexes/views/tables per access contract under constitution 4.1.0; #605 tracks cross-resource alpha re-baselining, not an immutable table layout or ScyllaDB version.
- **FR-033**: ProductVariant authoring schemas, Git and Admin validation/mutation inputs, datastore contracts and Admin read/node/list/watch surfaces MUST permit an absent SKU; the Admin output field MUST be nullable. Omitted, null and empty values MUST have absent-SKU semantics and MUST NOT acquire an empty-value reservation. Reads MUST expose absence consistently as null without rewriting Git content. Whitespace-only values MUST be rejected; non-empty matching MUST retain the existing namespace-scoped case/exact-value semantics without silent normalization. Patch omission preserves the existing value; explicit null/empty clears an unassigned value only. Complete replacement manifests are evaluated as complete desired state. UID/name and selected-option combination identity MUST NOT depend on SKU.
- **FR-034**: The SKU state machine below MUST be enforced consistently before Git acceptance and at admission/persistence on creation and update, including replays, reverts, repair and management mutations. A non-empty SKU admitted at creation or first assignment MUST NOT change or be removed during that UID's lifetime; rejection MUST preserve prior desired state and claims. Assignment MUST use the existing claim/reservation mechanism with concurrency fencing and recoverable failure handling; no successful admitted assignment may be exposed without its unique claim. Termination retains the claim until safe final removal. No SKU migration/override authority is introduced.
- **FR-035**: Namespace SKU lookup/index/search semantics MUST index only non-empty assigned values, enforce existing authorization, and return no arbitrary SKU-less variant for an absent/empty lookup. Unsupported empty lookup inputs MUST return an explicit validation outcome, not scan for SKU-less resources. UID/name lookup MUST continue to find variants without SKU. Both datastore backends and bounded recovery/repair MUST preserve valid existing assignments, remove invalid empty-value claims safely and diagnose ambiguous/conflicting assignments without choosing winners. Initial deployment MUST NOT run incompatible development writers; no prior-release SKU migration is required.
- **FR-036**: Implementation MUST reuse a suitable existing state-machine engine if one exists; otherwise it MUST deliver a reusable, resource-neutral engine and use it for the lifecycle and SKU transition contracts below. The engine MUST support explicit states/events, guarded transitions and allowed/denied/unevaluable decisions with attributable reasons, reject undeclared transitions, and deterministically evaluate supplied evidence without storage, network calls or authored-content mutation. Resource-specific definitions and authorized persistence adapters MUST remain separate from engine evaluation. Existing status, finalizers, CAS, claims, durable work and watch contracts remain authoritative; no second state store, queue or workflow runtime is introduced. Contract tests MUST demonstrate reuse with a minimal non-variant machine, without migrating unrelated resource kinds.
- **FR-037**: Transition adapters MUST enforce authentication/authorization, resource UID/version CAS and relevant parent/claim evidence at the commit boundary, not trust an earlier engine decision as a freshness lease. Unevaluable guards MUST fail closed with explicit retryable operational outcomes, not successful transitions or false absence. Duplicate/stale events, concurrent API/controller actors and interrupted writes MUST preserve monotonic termination, immutable assignments, existing finalizers and recoverable acknowledged work. Rejected/no-op transitions MUST NOT fabricate generation, status or journal changes.
- **FR-038**: Core admission/readiness MUST NOT require SKU or inventory solely because a resource is a ProductVariant. Documentation and executable fixtures MUST cover tracked merchandise, untracked digital goods, food order-ahead and serialized vehicle/reservation examples without implementing those specialized workflows. The #500 handoff MUST identify declarative SKU requirements for selected capabilities, channels, integrations or workflow profiles through the proposed `ReleaseEligible`/lifecycle-gate seam, with identity/material/policy-bound freshness and fail-closed required checks. This feature MUST NOT implement that gate registry/evaluator, certify release eligibility from `Ready`, mutate a release/publication, or claim to close #500's deferred gate acceptance criterion.
- **FR-039**: Every authored pricing eligibility expression MUST parse and type-check against an explicit versioned admission validation profile with a Boolean result; undeclared identifiers, unsupported functions, invalid argument types and non-Boolean or unproved dynamic result types MUST be rejected. The profile MUST declare its allowed variables and types, functions, CEL language/library compatibility and validation rules before implementation, and MUST be identical for equivalent Git and Admin inputs. Validation MUST NOT execute expressions, fabricate cart/customer facts or perform remote lookups/functions. A missing required validator/profile MUST fail closed as an operational error. No-pricing/no-expression cases MUST remain valid without invoking CEL. This profile defines static acceptance only, not a promised runtime cart schema.
- **FR-040**: Planning MUST declare finite, enforced bounds for expression bytes, expression/price counts per resource and candidate, parse nesting/AST size, static expression cost, total validation work, deadlines and any validation cache before implementation. Each limit MUST have within-limit, boundary and over-limit acceptance tests; over-limit authoring MUST fail explicitly without replacing prior admitted state. A cache entry MUST cover exact expression/pricing content, profile identity/version and all declared validation inputs; stale or cross-profile results MUST NOT be reused. Runtime evaluation cost/error semantics remain deferred under FR-044.
- **FR-041**: Pricing admission MUST validate amounts as finite exact decimal strings without binary floating-point conversion, using a documented grammar and finite length/precision bounds declared before implementation. Currency codes MUST match a documented versioned supported ISO 4217 catalog, not merely be non-empty. Every supplied price template MUST have a non-empty name unique within its price set. Preserve required fields, recognized strategy spellings, strictly ordered validity endpoints and `quantity.max >= min`; supplied quantity bounds MUST be non-negative. Schema, parser and Admin validation MUST agree on these structural rules and reject invalid fields before Git acceptance. Acceptance MUST NOT silently round, normalize or rewrite authored monetary data. Signed-decimal acceptance does not define strategy-specific sign/percentage semantics; absent pricing and empty price collections remain structurally admissible without claiming coverage or applicability.
- **FR-042**: `PricingAccepted=True` MUST certify only successful structural pricing validation and static Boolean CEL checking for the exact admitted pricing content under the active validation profile, never execution or applicability. Successful compilation summaries MUST count successfully type-checked expressions, not merely parsed expressions; existing `compiledExpressions` documentation/compatibility MUST be reconciled without implying execution. Evidence MUST be bound to the variant UID, pricing content and validation-profile identity/version, with stale-write protection under the existing status CAS contract. Current-state reads MUST withhold positive pricing/readiness when evidence is stale or unverifiable, without mutating stored status. Bounded durable controller traversal on startup and repeating passes MUST request API-owned revalidation through the status boundary, reaching untouched or unresolved variants after profile changes without an authored edit or synthetic profile-change event. Work/cursor ordering, retry and replacement MUST preserve pending checks; malformed monetary fields MUST NOT prevent metadata-only discovery. Preserve admission-owned evidence, exclude incompatible writers/readers during activation and never trust an old generation-only result or fabricate an event for an unchanged valid result.
- **FR-043**: All current-state Admin variant projections, including node/list/relationship surfaces, MUST reject malformed stored monetary/structural pricing with an explicit field-attributable error through existing error-reporting conventions; error/null propagation MUST NOT be presented as a successful substitute price or positive pricing/readiness. Converters MUST NOT silently turn malformed amounts into zero, drop invalid rules, round them or supply a replacement currency. Existing repair/revalidation paths MUST diagnose invalid pricing and outdated profile evidence in both backends, retain source/ownership/finalizers and support resumable repair through authored correction; this does not require a legacy-release migration program. Historical watch payloads remain historical evidence, not certified current prices, and any typed monetary projection MUST likewise avoid silent coercion.
- **FR-044**: The pricing runtime contract and its implementation MUST remain deferred to a separately reviewed, tracked follow-up with an owner before implementation closeout. That follow-up MUST decide runtime context/variable compatibility, eligibility `All`/`Any` and empty-constraint truth values, missing/error inputs, deterministic priority ties/overlap/stacking, applicable-price absence/coverage, strategy-specific sign/percentage/tiering behavior, currency scale/rounding, time/quantity boundaries, evaluation budgets and reproducibility. This feature MUST NOT choose those semantics, deliver quote/cart/checkout evaluation or use the reusable lifecycle state-machine engine as a pricing engine. Documentation MUST distinguish structural acceptance, static CEL checking, lifecycle readiness and future evaluated prices.
- **FR-045**: Product options MUST become Product-owned bindings with stable `key` and exactly one supported source, `inline`. Inline definitions MUST contain a title, authored `dataType: Choice` and keyed choice objects with titles. Follow #549: GraphQL exposes enum `CHOICE`, with explicit typed ingestion/projection and mutation serialization to canonical UpperCamelCase frontmatter. Do not case-fold keys, labels or arbitrary values, invent legacy aliases for this new discriminator or change existing enum compatibility elsewhere. ProductVariant selections MUST use `optionKey`/`valueKey` through the parent Product. Keys remain separate from mutable labels, translations, SKU and list order. This replaces old option `name`/string-values and selection `name`/`value` shapes; no key derivation or dual-format guessing is permitted.
- **FR-046**: Shared Git/Admin validation MUST enforce declared finite key/title/axis/choice/selection bounds, unique Product option keys, unique choice keys within each definition and unique selection option keys. Known/same-candidate Products MUST validate offered membership; missing Products retain FR-008's deferred checks. Empty collections at the structural layer MUST NOT silently decide no-axis/default, incomplete-draft or release-selection policy. Variants remain explicitly authored, never automatically Cartesian-expanded.
- **FR-047**: Keys MUST have documented Product-UID/member scope and removal/reuse semantics. Title edits/reordering MUST preserve selection and canonical combination identity; changing/removing a key MUST NOT rewrite dependent authored selections or use resource finalizers for list-member removal. Compatibility/freshness and claims MUST use exact keyed evidence and the existing parent fence; invalidated Variants stay present and non-ready, and restoring compatible keys permits reconciliation recovery. A new Product UID MUST NOT inherit established bindings.
- **FR-048**: Product Translation descriptors MUST select option and inline choice lists by exact `key` and permit only the owned title leaves `spec.options{KEY}.inline.title` and `spec.options{KEY}.inline.values{KEY}.title`, alongside existing Product title/body. Keys/types/membership/Variant selections remain non-translatable; reference traversal remains forbidden. Descriptor/material evidence and affected Translation revalidation MUST change with the Product schema; old flat-title paths MUST NOT silently retarget. Missing-target admission and existing source/coverage/UID fences remain intact; no localized application or new target kind is added.
- **FR-049**: Implementation MUST change Product/Variant authored schemas, Admin inputs/outputs, catalog/datastore/wire models, ingestion/validation, generated converters, controller projections, canonical evidence, Translation descriptors and examples/tests together. Unrelated Product lifecycle/category, endpoints, authorization and deletion contracts remain unchanged. Planning MUST provide executable proposed schema contracts, not modify live runtime schemas in isolation. Activation follows the initial-alpha coordinated/fix-forward policy, with explicit authored correction for incompatible development content and no automatic source rewrite or hypothetical prior-release migration program.
- **FR-050**: The inline binding/definition split MUST leave a future extraction seam that can preserve Variant selection shape and keys when meaning is preserved. `AttributeDefinition`, `definitionRef`/`valueKeys` resolution, other data types/cardinality/roles, shared-dependency DAG/lifecycle, swatches/media, ProductType/extensions, remaining draft/default and publication/localization design MUST stay with #492. Unsupported sources/types MUST be rejected rather than advertised as unresolved implemented support. #492 remains open; this slice neither accepts its broader proposed ADRs nor implements reusable attributes.

### State-Machine Contract

These are orthogonal state dimensions of one variant incarnation, not a new
author-editable status enum. Existing conditions, metadata and claims remain
the persisted evidence. A permitted transition still requires the other
dimension's guards and all existing admission/deletion preconditions.

| Lifecycle state | Event | Required guard | Outcome |
| --- | --- | --- | --- |
| Absent | Admit creation | Authorized valid candidate; fresh identity/claim checks | Active with a new UID and SKU Unassigned or Assigned |
| Active | Update or reconcile | Valid candidate/current dependency evidence and version fence | Active; readiness may change, UID is preserved |
| Active | Request deletion | Existing deletion preconditions and version fence | Terminating; readiness withdrawn and finalizer/claims retained |
| Terminating | Repeat deletion or resume cleanup | Same incarnation and authorized current work | Terminating; resume safely or report already terminating |
| Terminating | Complete deletion | Fresh no-blocker proof, completed cleanup/finalizers and UID/version fence | Removed; release claims only with safe final removal |
| Terminating | Ordinary desired-state update or SKU assignment | Never allowed | Reject; do not resurrect or clear deletion evidence |
| Removed | Recreate same name | Final removal completed; new admission checks | A new incarnation in Active, with a new UID; never restore the old one |

| SKU state | Event | Required guard | Outcome |
| --- | --- | --- | --- |
| Unassigned | Admit without SKU or update without assignment | Valid candidate; Active for updates | Unassigned; no SKU claim |
| Unassigned | Assign non-empty SKU | Creation or Active update; authorized, available namespace claim and version fence | Assigned(value); stable UID/combination identity |
| Assigned(value) | Submit the same value or patch without SKU field | Active and otherwise valid update | Assigned(value); no new assignment or claim |
| Assigned(value) | Clear, omit from replacement, or submit another value | Never allowed for the same UID | Reject; retain value and claim |
| Unassigned or Assigned(value) | Terminate or retry cleanup | Lifecycle deletion guards | Preserve SKU state and any claim while Terminating |
| Unassigned or Assigned(value) | Final removal | Lifecycle completion guards | End this incarnation; release its claim if present |

Every undeclared transition is denied. A guard whose dependency proof is
unavailable is unevaluable, not satisfied. An idempotent retry may report the
already-achieved outcome only after verifying the same UID and current evidence.
Readiness is derived and reversible; termination is monotonic. The engine does
not perform release transitions or implement the proposed lifecycle-gate system.
An unresolved admitted variant is `Active`, not an absent or failed resource;
creation guards do not require positive parent resolution. Parent evidence is
required for guarded attachment and positive readiness, not to accept a
supported missing-parent reference.

### Production Requirements *(mandatory for core-service or load-bearing changes)*

PR-001/002/004/006/007 retain their correctness, isolation and bounded-work
obligations at implementation scale. PR-003/005, production-load percentile and
recovery deadlines, and complete deployed fault/replacement
rehearsals are production qualification, not substitutes for focused tests or
the default PR suite. Their thresholds are unchanged when qualification is
deferred.

- **PR-001 Replica Safety**: Verify each affected admission, observation, ownership, status, and deletion path with at least two API and two controller replicas, including simultaneous writes and process replacement. Any supported compatible-version overlap MUST preserve those guarantees; initial alpha deployment may instead stop incompatible development binaries in a maintenance window, with downgrades unsupported. Future upgrade paths MUST define safe version windows before claiming rolling-upgrade support. Git remains exactly one active process using retained storage; replacement MUST be non-overlapping and may involve downtime.
- **PR-002 Multi-User Security**: Run the full access matrix for readers, authors, status writers, deletion-completion identities, and unauthorized subjects in at least two namespaces and repositories, across supported authentication-provider configurations. No unauthorized payload, existence signal, cursor, or lifecycle write is permitted.
- **PR-003 Capacity**: The production envelope is at least 5,000,000 Products and 5,000,000 ProductVariants, including one Product with 10,000 variants, 1,000 concurrent variant observers, and 32 concurrent author clients. Sustain at least 5 Git pushes/second with up to 10 changed variant documents per push plus 10 management mutations/second for 60 minutes. Each document is at most 8 KiB in this workload and includes parent/options, two pricing rules with eligibility expressions, inventory policy, media references, and body content. Alternate creates, updates, deletions, parent-option changes, and rejected submissions, with both absent and assigned SKUs, competing first assignments, and rejected SKU changes/removals. These are acceptance-workload bounds, not new general resource-size limits.
- **PR-004 Latency and Backpressure**: Under PR-003, successful authoring acknowledgements MUST achieve p95 <=2 seconds and p99 <=5 seconds; change visibility p95 <=1 second and p99 <=3 seconds; ordinary parent/readiness convergence p95 <=5 seconds and p99 <=15 seconds. A 10,000-variant parent change MUST converge within 60 seconds without starving unrelated work. Lists use at most 250 items per page. Planning MUST declare finite concurrency, pending-work, retry, timeout, and memory/disk budgets before implementation; the 60-minute run MUST stay within them. Five minutes at twice the offered load MUST produce explicit backpressure rather than lost accepted work or unbounded growth.
- **PR-005 Capacity Evidence**: Extend the existing `make capacity TARGET=repository PROFILE=lifecycle MODE=<diagnostic|alpha|production>` scenario, not a new public command family, with actual variant and parent work. Evidence MUST identify current-run fixtures, acknowledged revisions, full dataset counts, topology, workload, rejected versus unexpected failures, and measured outcomes. The correctness verifier MUST check UID stability, ownership, option/SKU uniqueness, immutable assigned SKUs, absence of empty-value claims, #467 conditions, blocker safety, and watch continuity. Production requires all PR-003/004 thresholds, 10,000-event replay p95 <=5 seconds, and an unexpected-operation failure rate below 0.1%; diagnostic or smaller runs cannot certify production readiness.
- **PR-006 Fault Recovery**: Reuse `make chaos CHAOS_PROFILE=tests/chaos/profiles/controller-restart.json` and `make chaos CHAOS_PROFILE=tests/chaos/profiles/api-restart.json` against explicitly owned targets while the lifecycle workload runs. Include observation interruption, interrupted SKU assignment/claim handling, interrupted finalization, and dependency unavailability in the same acceptance exercise. Service readiness and pending lifecycle convergence MUST recover within 60 seconds after dependencies are restored; no acknowledged work may be lost and no resource may be removed with a live blocker.
- **PR-007 Recovery Integrity**: Repeated delivery, stale cursors, lost process-local state, and replacement during parent fan-out MUST lead either to safe resume or explicit relisting/recovery. Once normal offered load resumes after overload, the accepted backlog MUST drain within 60 seconds without duplicate external effects. Evidence MUST distinguish verified replica-safe paths from pre-existing gaps rather than claim blanket high availability.

### Key Entities

- **ProductVariant**: The namespace-scoped sellable offering, with authored parent reference, selected options, optional merchant SKU, pricing, optional inventory policy, media references, descriptive body, immutable UID, and Git provenance.
- **Parent Product**: The non-sellable grouping resource whose identity, termination, and declared options determine whether a variant can resolve and be ready.
- **Ownership relationship**: A system-maintained link to a specific Repository or Product identity that protects that owner from deletion; it is distinct from a successful resolved-summary field.
- **Variant lifecycle state**: Admission, resolution/readiness, termination, cleanup, and final removal, with current-generation conditions, deletion timestamp, and finalizers.
- **Durable change observation**: An authorized sequence of admitted variant transitions that can be resumed across service replicas or explicitly recovered when continuity is unavailable.
- **Dependency evidence and claims**: Identity/version-bound parent observations, namespace SKU and parent/option-combination claims, and Translation target evidence; none may be inferred solely from unchanged variant generation.
- **SKU assignment**: Unassigned or Assigned(value) for one variant UID; absence has no claim, first assignment reserves a namespace value, and final removal ends that reservation.
- **Transition definition and decision**: Resource-neutral states/events/guards and deterministic allowed/denied/unevaluable outcomes, applied through existing authorized, version-fenced persistence rather than a parallel workflow store.
- **Pricing validation profile and evidence**: A versioned static identifier/type/function/rule/limit contract and content-bound validation result; neither is an evaluated price or a promised runtime cart contract.
- **Product option binding and owned choice**: A stable Product-local binding key, an owned inline CHOICE definition and keyed choices with mutable titles; these are value objects, not new resources or capability facts.

## Success Criteria *(mandatory)*

### Implementation/PR Readiness Outcomes

- **SC-001**: In the acceptance matrix, 100% of valid equivalent authoring operations produce equivalent desired state and auditable revisions; 100% of invalid or unauthorized submissions return explicit failure with no successful invalid change.
- **SC-002**: In all co-creation, deferred-parent, duplicate-delivery, and parent-option-change cases, variants converge without a second author edit, and no variant is reported ready with a missing/terminating parent or invalid required checks.
- **SC-003**: In 100% of #467 regression cases, current-state reads withhold positive resolution/readiness immediately upon verifying parent termination, including before controller observation, and persisted status converges before parent removal while retaining blocking ownership. Unverifiable evidence never produces a positive claim.
- **SC-004**: Across deletion, recreation, and concurrency tests, zero Products or variants are removed while a live blocker or unfinished finalizer remains; all eligible variants expose termination before final removal, and every completed recreation uses a new identity.
- **SC-005**: The complete access matrix produces zero unauthorized disclosures or lifecycle changes, including indirect relationship access and resumed observations.
- **SC-006**: Focused concurrent-actor and recovery fixtures exercise two API and two controller actors, stale results and compatible-version boundaries, with zero lost acknowledged transitions, duplicate external effects or stale-state reversions. These fixtures do not certify physical process replacement under production load.
- **SC-010**: All admission-failure regressions, including duplicate SKU/combination, persistence failure and unavailable validation dependencies, produce an explicit attributable outcome with zero silent-success skips. A rejected combined Product/variant deletion starts zero termination workflows and leaves the Git ref unchanged.
- **SC-011**: All stale status/completion requests are rejected without affecting a new/current incarnation; all parent-only changes invalidate obsolete positive evidence even when variant generation is unchanged.
- **SC-012**: Across the Translation content/status/termination/replacement and interrupted-fan-out matrix, zero stale or rebound positive target claims escape the existing freshness checks and zero target or Translation authored content is rewritten.
- **SC-013**: In large-family fixtures, requesting a fixed-size relationship page has a fixed documented lookup/hydration bound independent of family size. Interrupted populated-store audit/repair resumes without losing source, blockers or accepted work; every discovered conflict has an explicit non-ready diagnostic.
- **SC-014**: The full default `make pr-ready`, focused new-contract regressions and executable documentation checks pass before implementation closeout. Deferred production gates are recorded with owners and follow-ups, not counted as passes.
- **SC-016**: Across both authoring paths and datastore backends, 100% of absent/null/empty SKU cases avoid empty claims and expose consistent absent reads; valid first assignments preserve UID/combination identity. All changed/cleared assigned SKUs are rejected, and concurrent/retried assignments produce zero duplicate successful namespace claims.
- **SC-017**: Every declared lifecycle/SKU transition and forbidden/unevaluable case has a focused contract test. The same engine passes a minimal non-variant machine contract; stale, unauthorized, interrupted and repeated transition fixtures cause zero unsafe state/claim changes or fabricated events.
- **SC-018**: Populated-store fixtures preserve all unambiguous admitted non-empty SKUs, report every seeded ambiguous/conflicting assignment and safely resume empty-claim cleanup. All four FR-038 catalog examples pass their stated core validation without implying unsupported inventory/workflows; the deferred #500 gate criterion has an explicit tracked handoff and is not reported delivered.
- **SC-019**: Across equivalent Git and Admin submissions, 100% of seeded syntax/type/unknown-identifier/non-Boolean and over-limit CEL failures receive explicit field-specific rejection without changing prior admitted state; unavailable required validation produces zero successful pricing claims. Every declared validation bound is exercised at its boundary.
- **SC-020**: Across both backend contracts and all affected read projections, malformed decimal/currency/name/range fixtures produce zero silent zero/substitute prices or positive pricing/readiness claims. Valid decimal fixtures retain exact numeric value; existing source, ownership and finalizers survive interrupted audit/correction.
- **SC-021**: Pricing-content/profile changes, stale concurrent results and incompatible-version fixtures produce zero stale positive validation/readiness claims; bounded revalidation recovers without author edits. Acceptance evidence and updated documentation explicitly distinguish static acceptance from runtime pricing, with an owned tracked runtime-contract follow-up rather than an implementation claim.
- **SC-022**: The Product/Variant contract validation corpus covers keyed inline acceptance and old/mixed shapes, malformed/duplicate keys, unsupported sources/types and bounds, with shape checks in schemas and uniqueness/aggregate checks in shared semantic admission. Git/Admin roundtrips map authored `Choice` to/from GraphQL `CHOICE`, preserving non-enum values, effective keyed state and missing-parent deferral.
- **SC-023**: Title/reorder fixtures preserve Variant selections and canonical combination identity; key removal/restoration, same-candidate changes, stale concurrent writes and same-name Product replacement produce zero silent rewrites, unintended rebindings or unsafe claim releases.
- **SC-024**: Product option/choice title Translation fixtures use exact key descriptors and preserve target source/coverage fencing through label changes, descriptor activation and deferred target arrival. Keys/selections/reference traversal remain rejected; #492's reusable/draft/publication handoff is documented without claiming those capabilities.

### Production Qualification Outcomes

- **SC-007**: At the production dataset and 60-minute workload, authors and observers meet PR-004 response/visibility targets, ordinary readiness converges within its stated percentiles, and the largest declared Product family converges within 60 seconds.
- **SC-008**: Under normal load, unexpected failures stay below 0.1%; during overload all accepted work remains recoverable, declared resource budgets remain respected, and the backlog clears within 60 seconds after normal load returns.
- **SC-009**: Every declared recovery exercise restores service and pending lifecycle progress within 60 seconds after dependency restoration, with zero lost accepted work and zero unsafe removals.
- **SC-015**: With two serving API and two controller instances on the declared dataset, deployed process replacement, recovery against populated storage and the documented deployment/fix-forward path preserve acknowledged transitions, identity/claim safety, Translation freshness and the declared latency/recovery bounds. This does not require inventing a prior release or downgrade target; future claimed mixed-version upgrade paths require their own qualification.

## Assumptions and Scope Boundaries

- This is specification work, not an assertion that current code already satisfies lifecycle parity or that production gates have passed. The capacity envelope is a planning baseline for this feature, not a measured result.
- [ADR 0005](../../docs/ADRs/0005-product-variant-lifecycle.md), [Product lifecycle](../055-product-lifecycle/spec.md), [ProductVariant catalog model](../024-product-variant/spec.md), and [the current variant reference](../../docs/products/product-variant-spec.md) supply the baseline. Later Product deletion safety takes precedence over older suggestions that parent deletion can simply orphan variants.
- The confirmed combined-deletion rule in FR-014 takes precedence over older same-push wording that treats proposed variant manifest removal as releasing a live Product blocker. The implementing contracts and documentation must make the required variant-first cleanup sequence consistent.
- The current [Admin boundary](../070-admin-storefront-split/spec.md), [Translation contract](../071-translation-contract/spec.md), [canonical authorization vocabulary](../064-authz-action-vocabulary/spec.md) and [Git-backed RBAC](../066-git-backed-rbac/spec.md) supply shared integration requirements; their planning or deferred production status is not a blanket claim that every path is production-qualified.
- GraphQL routing follows the newer Product convention: implicit system repository for creation and admitted provenance for existing resources. This intentionally replaces ADR 0005's older suggestion of a caller-selected repository.
- The confirmed validation decision supersedes the current behavior that admits invalid options/pricing with failed conditions. Missing-parent deferral remains supported; it is not permission to ignore known invalid data.
- Existing condition names, including `OptionsAccepted`, are retained where possible. The ADR's option-compatibility wording does not by itself require a second synonymous condition.
- #500's core optional-SKU slice is in scope, including hard immutability after creation/first non-empty assignment, nullable Admin reads, non-empty-only indexes/claims and recovery. This supersedes older required-SKU or warning-only immutability wording in the unreleased baseline contracts; implementation must reconcile those documents with verified behavior. SKU reassignment/migration is separate scope.
- [#492](https://github.com/gitstore-dev/GitStore/issues/492) supplies the scoped stable-keyed inline CHOICE structure now adopted by FR-045 through FR-050. Reusable definitions/references, other types, no-axis/default variants, incomplete drafts and future release-selection policy remain deferred there. No keys are derived from SKU or presentation, and this slice does not close #492.
- Reuse or creation of a reusable state-machine engine and integration of the explicit lifecycle/SKU contract are in scope. Planning must verify engine availability and record the reuse decision; this specification does not claim that such an engine is already shipped. Only ProductVariant integration and a small resource-neutral reuse test are required, not migration of every resource.
- Variants with an unresolved parent are retained rather than automatically deleted. Product termination invalidates availability, not identity or deletion protection. Parent deletion is pure-block, never cascade.
- Full media materialization, stock availability calculation, inventory Reservations/Allocations, carts, checkout, orders, new Collection controllers, and release/publication implementation are out of scope. Existing cleanup integrations must remain correct; missing runtime subsystems must be documented rather than simulated or silently advertised as implemented.
- Existing authored pricing, inventory, and media data must be preserved; this feature does not add a pricing runtime or claim that admitting an inventory policy establishes available stock.
- CEL static validation and structural pricing safeguards in FR-039 through FR-043 are in scope. Implementation planning must record the active validation profile, monetary grammar/currency catalog, finite validation budgets, compatibility activation and legacy-data recovery. The existing CEL dependency must be reused; the lifecycle engine remains separate and resource-neutral.
- The static pricing profile MUST NOT expose customer authorization groups as merchandising segments or invent customer-segment symbols. Obsolete `customer.group`/VIP examples are not compatibility requirements. Customer segmentation and any associated pricing-context contract remain deferred; retaining region-only static checks does not promise a runtime region context.
- The pricing runtime contract itself remains deferred under FR-044: this spec does not settle selection/stacking, ties/overlap, strategy-specific signed/percentage/tiered calculations, empty eligibility truth values, runtime cart fields/errors, rounding or quote reproducibility. Existing ordered validity and quantity-range structural checks remain enforced, but structural acceptance is not evidence that a rule applies or an offering has a purchasable price. A tracked owner/follow-up is required before implementation closeout, not completion of that separate design.
- #500's declarative capability-specific SKU release-gate acceptance criterion remains a tracked dependency on the proposed [ADR 0014 publication seam](../../docs/ADRs/0014-catalog-release-and-publication.md) and [ADR 0015 lifecycle gates](../../docs/ADRs/0015-resource-lifecycle-hooks.md). Future applicable required gates must demand SKU, and absent SKU alone must not block eligibility where no gate requires it; neither outcome is certified by this feature's `Ready`. No generic gate registry, remote extension execution, workflow profiles or release engine is pulled into this slice, and #500 must not be closed as fully implemented on this slice alone.
- Translation dependency preservation and the keyed Product inline-title descriptor expansion are in scope. These supersede only the old flat Product-option descriptor shape from spec 071; localized merging/fallback, reusable-definition targets and publication snapshots remain out of scope.
- No new public storefront surface, variant retirement state, broad refactoring of other resource kinds, Git replication, repository sharding, or zero-downtime Git failover is included.
- Implementation planning must identify remaining gaps in current variant admission, reads, durable observation, reconciliation, ownership, and finalization, reusing the established contracts rather than copying older incomplete behavior.
- Planning and tasks must include runtime-gap regressions, optional-SKU consistency, the keyed Product/Variant/Translation contract slice, transition-engine reuse/creation, schema setup, bounded recovery/repair and coordinated initial activation, canonical authorization/grants, authoring/operational documentation and tracked #492/#500 handoffs. No supported released baseline or automatic MAJOR bump is implied by unreleased contract changes. ADR 0005 is already Accepted: do not flip or backdate it. Reconcile stale routing/deletion/SKU/option wording with verified behavior, use dated amendments/index updates for affected Accepted ADRs and close this spec only after implementation readiness. Referencing Proposed ADRs 0014/0015 does not accept or implement them.
