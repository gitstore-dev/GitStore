# Implementation Plan: ProductVariant Full Lifecycle

**Branch**: `067-product-variant-lifecycle` | **Date**: 2026-11-23 | **Spec**: [spec.md](spec.md)
**Input**: `/specs/067-product-variant-lifecycle/spec.md`
**Status**: STORAGE-067 design approved; foundational implementation started. Native storage capability checks pass; feature and production qualification remain incomplete.

## Summary

Complete ProductVariant lifecycle parity on the existing Git-authoritative,
Admin-only resource path. Replace silent admission skips, immediate deletion,
the no-op observer and whole-family hydration with explicit admission outcomes,
guarded foreground deletion, active durable reconciliation and indexed pages.
Preserve Translation fencing and canonical authorization. Implement #467,
the optional-SKU slice of #500 and #492's keyed inline CHOICE structural slice.
Change Product option definitions, Variant selections, canonical evidence and
Product Translation descriptors together; reusable attributes remain deferred.

Preserve dependency-late authoring as a core capability: admission is not
readiness. Accept otherwise valid variants before Products and preserve
Translations before their permitted targets; conditions advertise unresolved
checks and reconciliation converges after dependencies appear without resubmission.

Deliver a dependency-free reusable transition engine under `shared/lifecycle`
because the scoped module/source review found no suitable existing engine.
Use it from API admission/lifecycle adapters and the controller, not as a second
workflow runtime. Strengthen static CEL and structural money validation using
existing libraries. **The pricing runtime contract and implementation remain
deferred**, as do declarative capability/release gates.

Cross-resource invariants require more than variant CAS. Add a scoped Product
relation guard and durable mutation intent, following existing conditional
guard/Translation-fence patterns, so attachment, parent mutation/termination,
status publication and final removal cannot race into unsafe outcomes.
Do not claim the existing in-process mutation compensation executor alone
provides durable multi-partition transactions.

## Technical Context

**Language/Version**: Go 1.27.2 (workspace/API/controller); Rust 1.99.1 minimum, edition 2021 (existing Git service).
**Primary Dependencies**: Existing gqlgen v0.17.90, cel-go v0.29.0, validator v10.30.3, shopspring/decimal v1.4.0, x/text v0.43.0 currency catalog, gocql/gocqlx, go-memdb, Pond v2.7.2, Backoff v5.0.3, LevelDB, shared observability/translation; no new third-party engine or pricing dependency.
**Storage**: Retained bare Git; Scylla production authority/conditional claims/repair indexes/shared CDC journal; memdb contract backend; existing per-replica disk-v2 controller projections, work and checkpoints.
**Testing**: Go unit/contract/race/integration fixtures, generated GraphQL/authz checks, existing Rust receive-hook tests, `make test TARGET=datastore`, full default `make pr-ready`; optional owned Scylla/capacity/chaos qualification.
**Target Platform**: Existing Linux service containers; native macOS/Linux development.
**Project Type**: Existing API, controller and singleton Git services plus one small repository-local shared Go library.
**Performance Goals**: Production: authoring p95/p99 <=2/5 s; observation <=1/3 s; ordinary convergence <=5/15 s; 10,000-variant fan-out <=60 s; 10,000-event replay p95 <=5 s; unexpected failures <0.1%.
**Constraints**: Git-authoritative manifests; no live related aggregates in resolvers; no whole-catalog/family memory recovery; UID/version/content-fenced writes; fail-closed current reads; non-overlapping Git replacement; no pricing evaluation or release engine.
**Scale/Scope**: 5,000,000 Products and 5,000,000 variants, a 10,000-variant family, 1,000 observers, 32 author clients, 5 pushes/s of up to 10 documents plus 10 mutations/s for 60 minutes; 8 KiB documents in that workload, not a universal document limit.
**Replica/Scaling Model**: At least two API and two controller actors in focused correctness fixtures; deployed equivalent topology for production qualification. Duplicate-safe controllers use independent retained checkpoints; shared Scylla CAS/guards/claims own correctness. No controller leader lease or Git replication is introduced.

**Authentication/Authorization**: Existing pluggable providers and canonical action catalog; Admin IDs at external boundaries and raw UIDs only inside storage. Authoring remains subject to Git and namespace/repository policy. Separate `productVariant.status.write` from `productVariant.purge`; preserve read/list/watch alternatives and bounded watch revocation. Read masking must not disclose unauthorized parent existence.

**Load/Backpressure Model**: Defaults and hard bounds are in [qualification](contracts/qualification.md) and [static pricing](contracts/pricing-validation.md). Bounded CPU admission workers, conditional claim attempts and durable disk work; overload is explicit before acceptance, while already-accepted work remains recoverable.

**Capacity Profile**: Extend existing `make capacity TARGET=repository PROFILE=lifecycle MODE=<diagnostic|alpha|production>` and its driver/oracle, not a new public target/profile family. Retain protected current-run source/topology/dataset/revision receipts. Existing scenario success is not variant qualification until its domain verifier covers this feature.

**Fault Profile**: Extend existing `tests/chaos/profiles/api-restart.json` and `controller-restart.json` under explicitly owned deployments, with observation interruption, pending claims, parent fan-out, finalization and dependency outages. Restore service/backlog convergence within 60 seconds after restoration at the declared envelope. Never run faults from ordinary plan/PR checks.

## Constitution Check

Pre-research evaluation: **PASS as a design gate**, with existing runtime gaps
recorded rather than waived. Post-design evaluation: **STORAGE DESIGN PASS**
under constitution 4.1.0 following T001-T003 and explicit approval of the hybrid
layout and retained-data conversion. Other design gates are unchanged; design
acceptance is not executed feature/recovery/performance evidence.

| Principle/gate | Pre-design obligation | Post-design disposition |
| --- | --- | --- |
| I Test-first | New behavior must fail before implementation | Per-slice unit/contract/race/failure matrices below; preserve existing suites |
| II API-first | Review wire, storage, errors and grants first | Admin schema fragment, storage/lifecycle and pricing contracts accompany this plan |
| III Versioning | Document schema and persisted/inter-service activation semantics | Initial unreleased contract needs no MAJOR bump; coordinated initial deployment/fix-forward, retained state and future released-contract SemVer |
| IV Observability | Explain failure, backpressure and recovery | Fixed-cardinality SDK signals and attributable protected diagnostics; no credentials/expressions in metrics |
| V Story-driven | All ten stories trace to acceptance | Delivery/traceability matrix below; tasks generated separately |
| VI Independent deployment | Version overlap only within a documented safe window | Initial maintenance window stops incompatible development binaries; API contracts precede controller activation; concurrent replicas remain correct; Git never overlaps |
| VII Simplicity | Reuse existing machinery first | Small pure shared engine; reuse journal, repair tools and manager; new guard/claim/page indexes justified by explicit races/queries |
| VIII Replica safety | CAS alone cannot coordinate parent/child races | Durable relation guard/intent, conditional claims, failure-after-each-step and two-actor tests |
| IX Multi-user security | Pluggable auth at every boundary | Canonical grants, Admin-only IDs, watch revocation and no-existence-disclosure tests |
| X Capacity/bounded work | No unbounded requests or recovery | Fixed page/shard/worker/pending/disk budgets; attributable opt-in production gates |
| Storage/operator cost | Mechanism-neutral access and zero routine projection work | Approved affected Variant slice: resource-sized authority/claims, synchronous thin discovery views, explicit guards and automatic generation/coverage recovery; #605 retains unrelated kinds; no fixed pre-GA ScyllaDB version |

No constitutional exception is requested. Existing unsafe variant paths must
be replaced before feature activation; known unsafe deployment behavior cannot be
deferred as a capacity follow-up.
The storage review is not a claim that the entire #605 initiative must finish
before unrelated lifecycle work. Claims/guards remain correctness obligations;
discovery/list projections were selected by the R4 access-pattern review, not
merely because this plan named candidates.

### STORAGE-067 accepted design and test handoff

The user approved resource-sized Variant authority/name/SKU claim partitions,
retained UID identity, synchronous thin namespace/parent-name/Product-UID/
pending views, and coordinated resumable retained-data conversion. Conditional
combination claims, Product heads/intents and pending blocker ownership remain
explicit authority. Existing Namespace/Repository/Translation guards and the
shared CDC journal remain in force. See R4 and storage-contract section 8 for
alternatives, native capability evidence, automatic verification/generation
rebuild, view topology constraints and preserved-state cutover.

Global traversal extends that discovery design with the migration `016`
global bucket/view over the same authority. Fixed 64 global shards avoid
catalogue-sized namespace enumeration; readers recheck current committed
Namespace incarnation using bounded lightweight SERIAL proof. Include global
bucket conversion, view-build verification and coverage before enabling this
private page path or using global absence evidence.

The head-first acquisition window also requires independent pending-head
discovery: migration `016` includes a synchronous thin view with 64 global
Product-UID shards and bounded per-shard keyset pages. Native head CAS sets or
clears its derived bucket with the phase transition and compares it on retry.
Include retained-head bucket conversion and independent authority/coverage
verification; the Variant pending view alone cannot discover a crash before
source reservation. Discovery does not authorize rollback or blocker release.

The unshipped lifecycle DDL is consolidated in `016`; `001`–`015` remain
unchanged. Disposable test keyspaces use the consolidated bundle. A keyspace
that recorded an earlier development checksum needs an explicitly approved
fresh keyspace or retained-data conversion, never an edited migration ledger
or implicit reseeding.

Independent name/SKU claim inventory also lives in `016`: two synchronous thin
views use 64 global owner-UID buckets, written with reservation CAS and removed
with exact claim deletion. Inventory retains committed claims so late
reservations remain discoverable after source settlement. Private per-shard
pages return at most 250 current owners plus verified lookahead and use scoped
namespace UID/key continuation, without source hydration or namespace scans.
Retained claim conversion, view-build/coverage and durable automatic ownership/
scheduling must precede completeness or activation claims; discovery alone
cannot compensate a reservation.

The private first-SKU UPDATE abort adapter now composes source closure,
fresh exact provisional-claim compensation and Product-head completion.
It handles bound and captured-source head-first recovery, preserves valid
replacement claims and retains malformed ownership for resumable work.
Assigned/published claim-aware outcomes and other claim shapes remain refused;
complete claim-aware publication and automatic operation ownership/scheduling
are still required before lifecycle activation.

The private first-SKU publication counterpart now qualifies fresh exact SKU
ownership and the bound Product-head operation, consumes explicit shared claim
evidence and reuses captured-source publication CAS. Committed recovery
requalifies the claim and preserves it through source closure/head completion.
Ordinary native publication cannot bypass first-SKU qualification. This does
not activate the public facade or supply namespace/repository/current-parent/
Translation guards or complete-combination claims.

The qualified private writer also accepts never-attached first-SKU UPDATE
with no Product UID/head/owner. It requires unresolved status, preserves foreign
metadata and compares exact captured owner/status cells in the publication CAS,
including null cells. Private headless settlement verifies original/next version,
committed digest and exact current claim ownership before protected token closure.
Independent inventory can then compensate an aborted or late claim from fresh
UID/birth/incarnation authority with a different non-reused token and no assignment
of that SKU. Qualified first-SKU publication prevents use of that old owner token;
no guessed original version or additional migration is needed. Source-free
creation recovery, automatic ownership/scheduling and public execution still
require implementation.

The private keyed codec prerequisite now implements exact domain/count/length
encodings, typed Choice key snapshots, bounded membership and strict retained
canonical/hash validation. It emits no combination for incomplete/no-axis
inputs without changing authored schemas or deferred publication policy.
Private native combination reservation scopes exact UID/birth/op/token
ownership to Namespace UID + resolved Product UID + canonical hash. Only
unshipped `016` is extended with birth and synchronous owner-bucket discovery;
per-shard inventory returns <=250 plus fresh verified lookahead. Reservation
does not silently repair legacy membership. Complete guarded publication,
compensation, memdb integration and public activation remain outstanding.

The private native parent-reader prerequisite verifies current Namespace
incarnation, Product UID/name locators, exact authority metadata/version and
existing UID-retirement evidence without Product spec/body/status hydration.
It does not lock those partitions or authorize attachment. Complete guarded
acquisition/recheck and cooperating Product writers remain activation
requirements, alongside active admission, options/claims and coverage.

Memdb and private native read-only attachment preparation now share
unresolved-status, source/parent and protected-owner-image rules. The native
path requires current source and already-bound exact head/token before current
parent metadata/version proof, but does not publish ownership, close a token
or advertise readiness. The dedicated private source-side ATTACH CAS now writes
version/owner/Product-UID bucket with exact nullable protected-field fencing,
retaining pending-token closure order. Complete public native ATTACH remains
gated on domain acquisition, cooperating conditional writers, recovery and
conversion/coverage.

Private bound UPDATE/ATTACH settlement now preflights actual ownership/version/
digest before token closure and reads actual closed authority before head
completion. Ambiguous outcomes retain the owned token and head. Automatic
operation ownership/scheduling, unbound recovery, explicit claims and durable
retirement are still incomplete; this is not public recovery activation.
Private owned-operation recovery now handles the unbound head-first source
window using source-snapshot capture before fresh unchanged-head proof and
that same captured source CAS. It binds and delegates to proved settlement;
discovery does not confer operation ownership or automatic scheduling.

Private source REMOVE now retains authority/UID locators as retirement evidence
and closes the token while clearing discovery through exact guarded CAS.
Committed bound-head completion reads lightweight actual retired metadata,
not live DTOs or absence, and decrements once through head CAS. Owned bound
recovery handles this outcome and proved live aborts, fencing delayed retirement
before releasing the head. Complete parent/dependent/Translation authorization,
global UID retirement, claim/dependent cleanup, unbound REMOVE recovery,
automatic scheduling and logical DELETED journal cutover remain activation
requirements alongside conversion/coverage.

Private permanent Variant UID publication now uses existing Translation
tombstones after fresh qualified retired-source/version proof, conditioning the
namespace/creation birth address and retaining authority/locators. It does not
invoke generic source compaction or settle the name/material Translation head.
Integrating it with guarded removal, claims/dependents and automatic recovery
still belongs to the complete adapter before activation.

Private head-first recovery now includes terminating REMOVE sources without
explicit claim changes, using the same captured-source/unchanged-head ordering,
owned-token binding and proved settlement. Aborts retain the child blocker and
fence delayed source work. Complete claim execution and automatic recovery
ownership/scheduling remain activation requirements.

Private retirement-only name/SKU cleanup now checks fresh retired source/version
and matching permanent UID birth evidence before complete-owner conditional
claim deletion. Exact retries tolerate a missing claim without deleting a new
winner or a replacement Namespace's claim. The bounded owner reader is shared
with reservation and lookup. Complete combination claims, pre-commit
compensation, domain orchestration and automatic scheduling remain gated.
Missing/empty SKUs finish cleanup without issuing an empty-key claim delete.

Private provisional-SKU compensation now accepts only current same-birth/version
live source with no active intent, a distinct closed token and an unused SKU,
then reuses exact-owner claim deletion. Active/assigned/ambiguous evidence is
retained; closure-before-release fences delayed publication. Automatic claim
discovery, creation recovery and complete claim execution remain gated.

Implement incremental schema and conversion first, then verify correspondence,
view build/coverage and the retained CDC/journal boundary before enabling new
writers; API contracts precede controller activation. No applied ledger rewrite,
reset, silent source normalization or automatic old-authority deletion is
approved. Broader #605 work is not a dependency. Deferred follow-ups: #616 (pricing runtime contract and implementation), #617 (Q-067 production qualification), #500 (SKU gates), #492 (options).

| Focused command | Evidence state |
| --- | --- |
| API: `go test -tags scylla ./internal/datastore/scylla -run '^TestProductVariantStorageCapabilities$' -count=1 -v`, with `GITSTORE_TEST_SCYLLA_ADDR` set to owned storage | PASS on recorded build/configuration in qualification contract |
| `cd shared/lifecycle && GOWORK=off go test -race ./...` | T004/T007 test-first engine implementation |
| API: `go test ./internal/datastore/... -run 'ProductVariant.*(Lifecycle\|Status\|SKU)'` | T005/T017 and consuming contracts; NOT RUN until implemented |
| API: `go test -tags scylla ./internal/datastore/scylla -run 'ProductVariant.*(Relations\|Intents\|Recovery)' -count=1`, on owned storage | T006/T011-T013 races, lost responses, delayed workers and automatic rebuild; NOT RUN until implemented |
| `make test TARGET=datastore DATASTORE=memdb`, then `DATASTORE=scylla` with owned `SCYLLA_TEST_ADDR` | Backend regression gate after implementation |
| `make pr-ready` | Full alpha readiness gate; not replaced by capacity runs |

Runnable commands for planned tests are selectors, not evidence that those
tests already exist or passed. Production Q-067 remains DEFERRED / NOT RUN.

## Verification Scope

**PR readiness**: Write and observe failing tests first. Cover the changed
admission/CEL/money, engine, SKU/combination, status/parent-fence, deletion,
authorization/revocation, list/watch, Translation and deployment/recovery boundaries.
Exercise two API/controller actors and interrupted mutations in focused
fixtures. Run generated-source checks, scoped suites and the full default
`make pr-ready`. A deployment-scale soak or full old/new process rehearsal is
not a per-slice prerequisite. Do not execute runtime suites merely to validate
this documentation-only plan.

**Production qualification**: All SC-007/008/009/015 and PR-003 through PR-007
load/deployed portions remain **NOT RUN / DEFERRED**, owned by core-service
maintainers and tracked as Q-067 in [qualification](contracts/qualification.md).
The full dataset/60-minute run, five-minute 2x overload, live cross-replica
replay, deployed faults and documented replacement/fix-forward recovery must pass before any
production claim. Diagnostic/alpha receipts cannot stand in for these gates.

## Project Structure

### Documentation (this feature)

```text
specs/067-product-variant-lifecycle/
  spec.md
  plan.md
  research.md
  data-model.md
  quickstart.md
  checklists/requirements.md
  contracts/
    admin.graphqls
    lifecycle-storage.md
    pricing-validation.md
    product-options.md
    product-options.graphqls
    product-schema.patch.json
    variant-schema.patch.json
    qualification.md
```

Implementation work is tracked separately in [tasks.md](tasks.md), generated
after this planning command. Its first gate resolves STORAGE-067 before affected
storage implementation.

### Source Code (repository root)

```text
shared/lifecycle/                                  # proposed pure Go module
shared/schemas/admin/product_variant.graphqls       # author/status/completion
shared/schemas/admin/product.graphqls               # keyed inline option input/output
shared/schemas/authorization-actions.json           # generated canonical grants
schemas/catalog.gitstore.dev/v1beta1/variant.schema.json # optional SKU/price shape
schemas/catalog.gitstore.dev/v1beta1/product.schema.json # keyed inline CHOICE bindings
shared/translation/                                # keyed Product/choice title descriptors
gitstore-git-service/src/git/hooks/                 # reuse durable admission receipts
gitstore-api/internal/catalog/                     # variant evidence and shape
gitstore-api/internal/validate/                    # shared static pricing checks
gitstore-api/internal/admission/catalog/            # reject/error propagation
gitstore-api/internal/cataloggrpc/                  # candidate and Git admission
gitstore-api/internal/admin/graph/resolver/          # Git delegation/strict reads
gitstore-api/internal/datastore/                    # backend-neutral contracts
gitstore-api/internal/datastore/{memdb,scylla}/      # guards/claims/pages/repair
gitstore-controller-manager/internal/productvariant/ # proposed kind adapter
gitstore-controller-manager/internal/{listwatch,checkpoint,cache,status,manager}/
gitstore-controller-manager/cmd/controller/         # unconditional registration
tests/integration/                                 # extend variant fixtures
tests/capacity/                                     # extend existing lifecycle
docs/products/                                     # author/reference updates
docs/ADRs/                                         # 0005 amendment/index closeout
```

**Structure Decision**: The engine is the only new shared module. Add it to the
workspace, API/controller local requirements/replacements, build containers and
existing aggregate build/test/lint/standalone `GOWORK=off` checks together.
Static pricing stays API-owned; do not make controllers import API internals or
compile/evaluate prices themselves. New source paths above are planned, not
claims that those packages already exist.
Pricing revalidation scheduling extends the existing ProductVariant controller's
durable work and paged sweep cursors. The API status boundary owns static checks;
there is no new API background daemon, queue or profile-change watch stream.

## Phase 0: Research Decisions

[research.md](research.md) records the source evidence, decisions, alternatives,
compatibility breaks and finite profiles. No unresolved research placeholder
remains. The static validation profile is deliberately separate from a future
runtime context contract. Profile expansion is an explicit version change,
not an implicit adoption of the proposed pricing runtime.
T001-T003 amended the storage decisions under constitution 4.1.0 before their
implementation; earlier research did not prove manual query tables superior to
database indexes or views for every discovery/list path.

## Phase 1: Data Model and Contracts

- [data-model.md](data-model.md): variant envelope, evidence, claims, guard/intent,
  bounded relationship/recovery indexes, lifecycle/SKU state transitions.
- [contracts/admin.graphqls](contracts/admin.graphqls): schema fragment extending
  the existing Admin schema, including shared-input reuse and patch semantics.
- [contracts/product-options.md](contracts/product-options.md): keyed inline
  contract, bounds, key lifetime, canonical evidence, Translation alignment and
  the reusable-definition handoff. Its JSON schema patches and GraphQL
  replacements are validated in memory, not applied to live runtime schemas.
- [contracts/lifecycle-storage.md](contracts/lifecycle-storage.md): engine,
  candidate/admission, authorization/errors, parent fencing, reads/deletion,
  durable observation and initial deployment/fix-forward recovery.
- [contracts/pricing-validation.md](contracts/pricing-validation.md): exact
  static profile/limits/money/catalog/evidence and deferred runtime boundary.
- [contracts/qualification.md](contracts/qualification.md): work budgets,
  test/evidence gates and owned follow-ups.
- [quickstart.md](quickstart.md): implementation-time examples and verification,
  not an instruction to treat planned mutations as currently available.

Update the agent context using the required script, then preserve canonical
`AGENTS.md`/symlinks and keep detailed technology here rather than growing root
guidance. Point the root planning reference at this plan.

## Phase 2: Implementation Sequencing and Test-First Handoff

This is sequencing for subsequent task generation, not execution.

| Slice | Stories / requirements | Tests first and deliverable |
| --- | --- | --- |
| A Contracts and preparation | All; FR-001 through FR-005, FR-021/024/029/036/037 | Engine transitions/non-variant reuse; Admin/schema/action/provider boundaries, Git/Admin omitted-field defaults; add shared module integration and compatible optional evidence fields |
| A2 Keyed inline foundation | US1/2/7/10; FR-045 through FR-050 | Product/Variant JSON and GraphQL corpus, #549 authored `Choice`/GraphQL `CHOICE` parser/projection/mutation roundtrips and non-enum preservation, same-candidate/deferred checks, key/title/order/remove/restore and bounds, keyed Translation descriptor/freshness; coordinated structure before keyed consumers |
| B Static validation and safe reads | US1/9; FR-003/006/010/022/039 through FR-044 | Boolean/static bounds/money/catalog/legacy error/CAS-profile tests; common API validation and attributable operational errors |
| C Claims, guards and bounded storage | US1/2/5/6/8/10; FR-004/005/007/008/011/017/018/025/026/028/032 through FR-035/047 | Both-backend keyed claims, absent-parent admission/update/deletion without a Product head, later guarded attachment, parent/variant races and step-failure tests; no new #492 empty/no-axis policy; incremental schema and bounded recovery/coverage repair |
| D Git-authoritative authoring | US1/4/8; FR-001/002/003/014/015/025/033/034 | Candidate order independence, missing versus unavailable, combined deletion rejection, assigned-SKU revert and Git/persistence-failure tests; reuse retained Git admission receipts/replay for interrupted callbacks |
| E Reconcile and finalize | US2/3/4/6; FR-008 through FR-017/022/026/027/031/037/042 | Two-actor parent termination/replacement, dependency-late resolution, profile-only revalidation of untouched variants, durable sweep/work restart and page-handoff failure tests, foreign finalizer and old-UID completion; active reconciler independent of Translation |
| F Observe and preserve Translation | US5/7; FR-018 through FR-021/024/028/029/030/043 | Fixed-bound hydration, bootstrap/replay/revocation, endpoint boundary, Translation-before-variant-before-Product ordering and material/version/termination fencing tests |
| G Activate and document | US6/8/9; FR-023/032/035/038/044 | Coordinated initial deployment, retained-state recovery/fix-forward, incompatible development binaries stopped, executable docs and full `make pr-ready`; tracked deferred designs and qualification |

Storage preparation precedes activation of new authoring. Engine integration
does not authorize deferring datastore enforcement. Controller status and final
removal go live only after their API/grants/backend contracts are available.
Slice A2 is a prerequisite of C/D/E/F's keyed consumers, irrespective of label
ordering. Its schema/model/descriptor changes land together, not as unsupported
live schema edits during this planning turn.
Every slice retains its own narrowly scoped test selector and all dependent
call sites; feature-wide readiness requires the complete matrix.

### Explicit documentation and ADR closeout work

In the implementing change, update Product and ProductVariant reference/examples and the
operator rollout/recovery documentation. Reconcile ADR 0005's routing,
combined-deletion, SKU/option and #467 claims with a dated amendment and index update,
not a backdated acceptance flip or silent rewrite of its historical body.
ADR 0005 is already Accepted. Leave Proposed ADRs 0014/0015/0018/0019 unchanged:
this scoped engine does not implement their core decisions. Close spec 067 only
after implementation-readiness evidence and tracked deferrals exist.
Reconcile affected Product ADR/reference and spec 071 descriptor guidance
without silently rewriting historical acceptance or claiming reusable
attributes; preserve unrelated Product/Translation contracts.

### Deferred work ledger

| ID | Owner | Disposition |
| --- | --- | --- |
| DF-067-PRICING | Catalog/pricing maintainers | Runtime contract AND implementation deferred; create/link a follow-up before implementation closeout, covering FR-044 |
| DF-067-GATES | Catalog/extension maintainers | #500 remains open for declarative capability-specific SKU release gates; no release eligibility delivery in this slice |
| DF-067-OPTIONS | Catalog maintainers | Keyed inline CHOICE structure scoped here; #492 stays open for reusable definitions/references, other types/roles, remaining incomplete/no-axis and release/localization policy |
| Q-067 | Core-service maintainers | Production qualification deferred; attach owned attributable evidence before claims, as defined in the qualification contract |
| STORAGE-067 | API/catalog maintainers | Design accepted by T001-T003 and explicit user approval; implementation/recovery tests remain required; unrelated #605 and Q-067 remain independent |

## Complexity Tracking

No constitution violations. Two additions have direct contractual justification:
the pure engine is explicitly requested and tested for reuse; new conditional
claim/guard and UID-page indexes enforce cross-partition races and bounded
queries that existing SKU reservations/name-only relationships cannot satisfy.
No new service, broker, general extension registry or pricing engine is planned.
