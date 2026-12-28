# Research: ProductVariant Full Lifecycle

**Date**: 2026-11-23 | **Status**: Decisions resolved for planning, not implemented.

## R1. Reuse baseline, not historical parity claims

**Decision**: Extend the existing catalog admission, strict resource-version CAS,
owner-reference projections, durable watch journal, Translation target writers
and controller disk-v2 interfaces. Add the missing variant adapters.

**Rationale/evidence**: `gitstore-api/internal/datastore/datastore.go:552-563`
already has variant CRUD, SKU lookup and namespace pages, but parent listing
returns the whole family. `gitstore-controller-manager/internal/product/reconciler.go:51-112`
provides status/completion and error-returning lookup patterns.
`gitstore-api/internal/datastore/scylla/backend.go:1736-1810,2035-2171`
already conditionally reserves names/UIDs/SKUs and uses authoritative CAS.
The metadata observer in controller startup is not lifecycle reconciliation.
`gitstore-git-service/src/git/hooks/admission_handler.rs:11-129` already uses
`AdmissionReceiptStore` and replays committed deliveries before fenced
acknowledgement. Reuse this retained-source delivery mechanism, not the older
ADR description of purely fire-and-forget callbacks.

**Alternatives considered**: New per-kind journal/queue, direct datastore access
from controllers, copying historical immediate deletion: rejected because they
violate shipped interfaces or confirmed requirements.

## R2. Small shared state-machine engine

**Decision**: Add `shared/lifecycle`, a dependency-free resource-neutral engine.
States/events/guards are data; evaluation returns allowed, denied or unevaluable
plus reasons. No I/O, persistence, mutable callbacks or automatic execution.
ProductVariant-specific definitions are shared by API/controller adapters.

**Rationale/evidence**: Scoped graph traversal plus Go/module search across
`shared`, API and controller found no reusable FSM implementation or dependency.
`go.work:1-12` shows the repository-local module pattern. Reuse the existing
manager/reconciler/status/checkpoint interfaces around the engine.

**Alternatives considered**: Add a third-party FSM, wrap CEL as the transition
engine, or add a general workflow executor: unnecessary dependencies/scope.
Migrating other resource kinds is not needed to prove reuse; a small independent
machine contract test suffices.

## R3. Cross-resource races require a scoped durable protocol

**Decision**: Use conditional Product relation heads with durable bounded intents,
conditional SKU/combination claims, and roll-forward recovery. Product
mutation/termination, child attachment and positive status publication share
the Product relation fence. Never release a reservation merely because a
request timed out. Fence obsolete intent holders at authoritative variant CAS.
This fence guards attachment and positive dependency evidence, not admission
before a parent exists. Never-attached variants use their own identity/SKU
guards and durable unresolved-parent discovery; first attachment later acquires
the current Product head. A missing parent is not an incomplete admission.

**Rationale/evidence**: `scylla/backend.go:3268-3344` has namespace/repository
catalog protection, not an atomic Product/variant dependency transaction.
`scylla/recovery.go:38-127` retries/compensates in process and returns repair
errors after committed writes; it is not itself a durable intent journal.
`scylla/rbac_guards.go:46-103` demonstrates serial/quorum conditional guard
mutations. `scylla/translation_target_fences.go:16-150` demonstrates persistent
STABLE/UPDATING heads, identity evidence and resumable write intents.
Reuse these patterns without repurposing RBAC-owned records or weakening
Translation's independent coverage/material fences.

**Alternatives considered**: Process mutexes, a read-before-write parent check,
TTL locks, or trusting child generation: insufficient across API replicas,
parent-only edits and delayed workers. Platform-wide controller leases/ADR 0018
are not prerequisites and remain out of scope.

## R4. Query-first claims and relations

**Review outcome (T001, approved at T003)**: Use a hybrid layout:
resource-sized conditional authority/reservations and database-maintained thin
ordered views for derived discovery. Do not retain the old layout merely
because it already exists, or convert claims into non-unique secondary indexes.
The source review found `product_variants_by_namespace` partitions all full
envelopes by namespace, while `_by_name` and `_by_sku` also put every namespace
reservation in one partition. Per-row CAS does not make these resource-sized
partitions. Product already uses `products_by_key` and resource-sized identity
reservations; follow that pattern for the affected Variant slice rather than
re-baselining unrelated kinds here.

| Access pattern | Classification and proposed mechanism | Alternatives / reason |
| --- | --- | --- |
| Exact admitted envelope | Resource-sized `product_variants_by_key`, preserving namespace/creation/UID identity and internal write fence | Existing full namespace partition retains shared Paxos contention; an index cannot change the base partition |
| Name identity | Resource-sized conditional identity reservation | Global/local indexes and views do not prevent competing same-name owners |
| UID identity/address | Retain resource-sized `_by_uid` reservation/locator and exact creation identity | A nullable derived lookup is not proof UID reuse is safe |
| Assigned nonempty SKU | Resource-sized conditional claim, scoped by namespace UID; absence has no row | Keep existing exact matching, not the current wide physical partition; never use an index as uniqueness authority |
| Complete combination | Resource-sized conditional canonical claim with retained bytes/owner/operation | Neither a uniqueness scan nor a database secondary index enforces this contract |
| Namespace metadata/list | Synchronous thin materialized view over a 64-shard bucket column | A secondary-index filter alone does not provide the required creation/UID keyset order; manual double writes add avoidable recovery |
| Global metadata/list | Separate synchronous thin view over 64 global UID shards | Merging namespace-scoped buckets requires catalogue-sized namespace enumeration; fixed global shards bound work independently of namespace count |
| Unresolved parent-name discovery | Synchronous thin materialized view using a separately encoded parent-name/shard bucket | Must include never-attached Variants and cannot be replaced by resolved UID membership |
| Resolved Product-UID pages | Synchronous thin materialized view using the verified parent-UID/shard bucket | Derived public membership is not the pending-blocker authority |
| Pending blockers/head | Explicit conditional Product head, durable intent and relation ownership | Views/indexes cannot serialize Product deletion against an attachment not yet committed |
| Pending mutation discovery | Synchronous thin view over the durable operation's pending bucket, with non-visible reservations represented before claims can escape | A process-local retry or a view of only successfully admitted rows misses interrupted creation |
| Pending relation-head discovery | Separate synchronous thin view over 64 global Product-UID shards, maintained by head CAS | A head-first crash before Variant source reservation has no Variant pending entry; recovering it must not require a Product/Namespace catalogue scan |
| Name/SKU claim inventory | Independent synchronous thin views over 64 global owner-UID shards, maintained with claim reservation/deletion | Source/head discovery misses claim-only crashes and reservations arriving after source closure; removing committed claims from discovery would reopen that window |
| Existing Repository/Namespace/Translation guards | Preserve their owning authority, fences and coverage protocols | Do not repurpose RBAC/Translation heads or require all of #605 |
| Pricing revalidation | Existing controller disk-v2 work and metadata sweep | No new table family, API pricing daemon, queue or synthetic profile event |

Use the full immutable base key in each view primary key and a **single**
additional encoded bucket column per view. This satisfies Scylla's documented
one-non-base-key-column restriction while allowing descending creation/UID
keyset pagination. Bucket encoding must be versioned and unambiguous and
written atomically with the corresponding authoritative state; a view cannot
extract fields from JSON or invent verified parent identity.

The private claim inventory includes both provisional and committed name/SKU
claims. Each reservation writes `pv-claim-v1/<shard>` atomically with its exact
owner tuple; the shard is CRC32 over all 16 Variant UID bytes modulo 64.
Both views contain only namespace UID/key/bucket. Per-shard pages use ascending
namespace UID/key continuation and return at most 250 fresh claim owners plus
one verified lookahead, without source hydration or namespace enumeration.
This trades a bounded recurring inventory scan for durable discovery even
after settlement: a pending-only queue would require an additional reviewed
promotion/late-reservation protocol. It does not grant operation ownership or
permit compensation against an absent source/locator.

Existing claims without a bucket require verified retained-data conversion;
an exact reservation retry returns projection-not-ready instead of silently
adding one. Conversion, view-build and coverage are required before a completed
inventory can certify completeness. Missing or malformed current authority
fails the page without partial items; concurrent deletion may therefore require
a bounded retry. Durable automatic scheduling and creation recovery remain
unfinished.

Private claim-aware recovery currently supports only aborting a first-SKU
UPDATE with one internal `sku:<exact-value>` new key and no old keys.
The existing source/head capture and recheck protocol applies to unbound
recovery; bound settlement first proves the original live/unassigned version,
then closes the source token before compensating its exact UID/birth/operation/
token claim. A valid replacement is not this operation's acquisition and is
preserved while the aborted head can finish. Malformed ownership retains the
head after closure; the durable intent permits retry after qualified authority
is restored. No assigned SKU, committed claim-aware outcome or other claim
shape is accepted by this slice. Full claim-aware publication and automatic
operation ownership/scheduling remain prerequisites, not delivered behavior.

The complementary private publisher is now implemented for first-SKU UPDATE
on an already UID-bound Variant. Shared preparation consumes explicit exact
conditional-owner evidence; native storage supplies it through fresh SERIAL
claim reads and checks the bound Product-head operation before captured-source
publication CAS. First-SKU publication cannot use the ordinary native writer.
Committed recovery verifies claim ownership, candidate digest and retained
blocking ownership before source closure/head completion, keeping the SKU
claim and blocker count. This narrows the earlier publication refusal only
for that qualified private path. Namespace/repository/current-parent/Translation
guards, complete-combination claims, automatic
ownership/scheduling and public activation remain prerequisites.

The same qualified private writer now supports never-attached first-SKU UPDATE
without Product-head acquisition or fabricated UID/ownership. Fresh exact SKU
ownership and unresolved status are mandatory; captured nullable owner/status
cells are compared in the authored-source CAS and foreign metadata is retained.
Null metadata, stale snapshots, late metadata changes and closed tokens are
covered by native tests. Private headless settlement now verifies original/next
version, committed digest and exact current claim ownership before protected
source closure. Independent inventory supplies owner identity, not an original
execution version/digest. Fresh UID/birth/incarnation authority with a different
non-reused token and no assignment of that SKU instead proves an old reservation
unusable: mandatory qualified first-SKU publication cannot consume it with a new
source token, and delayed publication fails the old-token CAS. This supports
interrupted compensation, later source versions and late reservation without
another migration; assigned and replacement claims remain untouched. Source-free
creation recovery, automatic ownership/scheduling and public execution are still
unimplemented.

The private keyed canonical prerequisite now implements exact versioned
combination/compatibility bytes using bounded typed key snapshots. Incomplete
and no-axis inputs gain no incidental claim/readiness policy, and retained
canonical bytes must agree with their hash/domain/order. Native reservation
uses resolved Product UID, correcting the stale authored-name logical scope,
and compares exact Variant UID/birth/op/token plus canonical payload on retry.
The same unshipped `016` includes birth and synchronous thin held-claim bucket
discovery. Fixed-shard pages use fresh SERIAL ownership/canonical lookahead and
no source/head dependency; legacy missing membership stays unconverted.
Publication/compensation, memdb consumers, complete domain guards and authoring
schema activation remain unimplemented.

The incremental global discovery slice uses `pv-global-v1/<shard>` over the
same resource-sized authority, not a second envelope or manual projection.
Global readers verify each source's frozen namespace incarnation against the
current name reservation and committed Namespace UID authority using lightweight
SERIAL reads; full-image hydration repeats this proof. Missing, replacement,
wrong-name or uncommitted Namespace evidence fails the entire page, including
lookahead. Namespace proofs are not cached as an unrestricted freshness lease.
Consolidated migration `016` includes the nullable bucket and fifth thin
synchronous view. The unshipped feature's former `017`/`018` files are folded
into `016`; migrations `001`–`015` remain unchanged. Retained rows need verified
bucket conversion and view-build/coverage checks before global absence or
completeness can be used.

Migration `016` includes head `pending_bucket` and a separate synchronous thin
pending-head view. The bucket uses `pv-relation-pending-v1/<shard>` with CRC32
over all 16 Product UID bytes modulo 64; updating heads carry it and stable,
terminating or removed heads clear it through the same complete-tuple CAS.
This covers the acquisition-order crash window before any Variant source
reservation exists. Private per-shard keyset reads return at most 250 heads
plus one verified lookahead, ordered by Product UID/namespace UID, and recheck
current head epoch/operation/bucket. The view discovers work, not authorization
to release a head. Native source-absent discovery/resume/closure and corrupt
lookahead tests pass on the owned RF1 build; automatic recovery, retained-head
bucket conversion and coverage remain unfinished activation requirements.

The private native parent-read prerequisite preserves Product authority and
locator tables. Current committed Namespace proof, both UID/name locators and
exact Product authority metadata use SERIAL reads, including normal Product
retirement evidence. Native tests prove that malformed spec/status and large
body data need not be hydrated to verify parent identity/version. Missing or
inconsistent held-locator evidence fails closed. The reader is not a
cross-partition transaction or freshness lease: guarded acquisition/recheck,
cooperating Product writers and complete domain authorization remain necessary
before attachment or public mutation activation.

Attachment image preparation is shared with memdb rather than independently
reimplemented in the native adapter. It retains foreign owner JSON/numeric
data and all protected status/finalizer/proof/generation fields, adding only
the verified blocking Product owner to an unresolved child with unchanged
authored data. Private native preparation reads current source and already-bound
head/token plus current Product metadata/version. Native tests verify stale and
unbound evidence refusal and that no prepared ownership/version is published.
This avoids divergent preparation rules without activating public native ATTACH or
pretending read-only evidence replaces writer acquisition/domain authorization.

The dedicated private ATTACH source CAS now writes only resource version,
prepared owner references and the synchronous Product-UID discovery bucket.
It compares source/version/token/proof/retirement/pending/deletion evidence and
exact nullable ownership/status metadata, preserving all other envelope fields.
Native tests cover stale protected-field snapshots, NULL/empty status, replay,
synchronous discovery and token-closure-before-head-completion. Protected-field
interleavings use conditional writers; unconditional client-timestamp writes
mixed into a Paxos-owned source can defeat cell timestamp ordering and are not
a valid activation protocol. Conversion and every cooperating writer must
preserve the reviewed conditional authority protocol. This source primitive
does not supply cross-partition acquisition or complete domain authorization.

Bound settlement now supports UPDATE and ATTACH without explicit claim changes.
An in-memory shared completion preflight verifies the actual published/aborted
ownership/version/digest before an active token is closed; this is not synthetic
storage evidence. Completion still reads actual closed source authority before
head CAS. Native tests cover ATTACH publication/abort/already-closed outcomes,
delayed publication refusal and retained active tokens/heads on ambiguous
ATTACH or UPDATE ownership. Ownership/abandonment permission and automatic
scheduling remain separate requirements; discovery never supplies them.

Private head-first recovery now captures source authority through the retained
UID locator, prepares/verifies the operation token, and rechecks the unchanged
head before source CAS. Using that captured source snapshot rather than
re-reading at reservation prevents resurrection after another actor closes the
operation. Native UPDATE/ATTACH tests cover source-not-yet-reserved and existing
token recovery, missing locators, conflicting intents and delayed CAS refusal.
The existing DTO reader shares the raw-row locator helper, keeping work bounded
without duplicate full-source reads. This supplies a recovery primitive, not
ownership/abandonment permission, automatic scheduling or claim compensation.

Private removal now separates durable source retirement from head/claim release.
An exact terminating REMOVE CAS retains source and UID-address evidence, closes
the token and synchronously removes discovery. A lightweight current retired
metadata reader and explicit shared completion proof permit one bound-head
decrement without authored hydration or guessing from absence. Native tests
cover stale/late-finalizer retirement, competing head completion, retained
metadata drift and owned active/already-closed abort recovery. Ambiguous
ownership prevents premature token closure; a delayed retirement CAS fails
after abort closes the token. These private cooperating-writer checks do not
implement global UID retirement, claim/dependent cleanup, automatic scheduling,
unbound REMOVE recovery or the retained CDC/journal cutover.

Private permanent UID publication reuses the existing Translation retirement
tombstone, preparation and CAS executor rather than adding a second UID
authority. Fresh qualified retired metadata and expected source version precede
birth-address-conditioned publication. Native tests prove conflicting UID
births are not overwritten, unproved sources create no tombstone and retries
retain source/locators. Generic Translation retirement compaction is not safe
to reuse here: source evidence is still needed for Variant head/claim recovery.
Complete target-head retirement, claim cleanup and automatic recovery remain
separate orchestration work.

The existing head-first source-capture protocol now also covers terminating
REMOVE operations without explicit claims. Native tests verify a crash before
source reservation, an existing owned token, a conflicting token and delayed
reservation after abort completion. Binding and settlement reuse the same
proofs as bound removal; recovery does not remove a live child or decrement
its blocker on abort. This extends the owned-operation primitive, not automatic
ownership/scheduling or the claim-aware retirement executor.

Retirement-only name/SKU release now composes fresh closed source/version proof
with the exact permanent UID-retirement birth address before full-owner CAS
deletion. It does not reuse an unconditional projection delete or infer removal
from a timeout. Native tests cover UID/creation/operation/token substitution,
retirement gaps, retries, namespace replacement and a new claim winner after
release. A shared bounded owner reader keeps reservation, lookup and failed-CAS
inspection consistent. Complete combination-claim execution, pre-commit
compensation and automatic scheduling remain separate work.
The optional-SKU branch is a no-op only after qualified source/permanent UID
proof; it never fabricates an empty-SKU claim key or deletes a malformed one.

Proved-abort SKU compensation reuses the exact-owner delete but has a separate
live-source proof: same birth/version, no active intent, a distinct nonempty
closed fence and no assignment of the claimed SKU. Native tests verify active
refusal, token closure before compensation, lost-delete retry and delayed
publication fencing, plus ambiguous/assigned/terminating/replacement refusal.
This does not interpret transport uncertainty as abort or implement automatic
claim discovery and creation recovery.

Reserve complete combinations independently of SKU. Use length-prefixed UTF-8
`optionKey`/`valueKey` pairs sorted by option key for versioned canonical hashing;
reject duplicate option keys before hashing. Retain canonical bytes beside a SHA-256
claim hash and reject a hash/bytes mismatch rather than merging identities.

Unresolved candidates do not claim verified completeness; resolve through the
same parent fence/claim path. Conflicting deferred resolutions remain non-ready
without silently removing either authored variant. Do not invent an
empty-combination or incomplete-draft uniqueness policy.

**Rationale**: Name-based deferred lookup and UID-bound established ownership
are different access patterns. Lists must not hydrate an entire family.
The claim implementation must not impose a minimum axis count or decide an
empty-combination exemption/singleton policy reserved to #492.
See `datastore/datastore.go:559` and the existing per-parent projection update
in `scylla/backend.go:2110-2142`.

**Alternatives considered**: Local secondary indexes preserve base-partition
scope and do not solve the namespace-wide authority/claim issue. Global indexes
remain useful for future equality-only searches but are not the ordered-page
or uniqueness contract here. Fully manual thin projections can satisfy the
contract only with automatic verification/recovery, but duplicate maintenance
that the tested view capabilities can perform. No performance superiority is
claimed from this choice. Keeping old name/value identities is superseded by
R9, rather than a second later combination rewrite.

**Capability evidence (T002)**: The native
`TestProductVariantStorageCapabilities` passed against
`2026.1.15-0.20261012.e56847478575`, image digest
`sha256:e15660595e31d7391ad62930096f837010a68512bf238140b74b113b187191fb`.
It verifies backfill from pre-existing rows, positive view-build status,
`synchronous_updates=true`, conditional version/write-fence updates on a base
with four thin views, immediate old/new membership and delete visibility, and
multi-page ordered traversal. This is a tested build, not a pre-GA version
commitment or a production/replica-recovery pass.

The private native global-page regression also passes on that owned RF1 build:
multi-namespace database-order traversal, reverse/resume, source hydration and
Namespace drift refusal. The synthetic collector checks fixed work/allocation
for both namespace and global scopes at 128 versus one million rows; this is
algorithm evidence, not deployed capacity or public activation.

The tablet-enabled fixture warns that views require RF-rack-valid topology.
That constraint and asynchronous initial build completion must be reflected in
activation/topology validation; accepting the DDL alone is insufficient.
`system.local.release_version` is CQL compatibility (`3.0.8` on this fixture),
not the Scylla build identity. System-distributed build metadata has its own
replication settings; the single-node probe uses `ONE` for that metadata only,
not weaker consistency for authoritative claims or resource CAS.

Sources: [materialized view primary keys and synchronous updates](https://docs.scylladb.com/manual/stable/cql/mv.html),
the native capability regression, current migration `006`, and the resource-sized
Product layout in migration `005`. See the proposed automatic verification and
retained-data cutover in the lifecycle storage contract. Physical cutover
was approved at T003; no migration or deployed data was changed by this review.

## R5. Versioned static CEL profile, not a runtime schema

**Decision**: Adopt the conservative `pricing-static-v1` profile in
[pricing-validation.md](contracts/pricing-validation.md), using cel-go v0.29.0
`Compile`, Boolean output and a strict AST/path/function allowlist.
Allow only `region.code` as a static string path. Do not declare a customer
root, customer groups or customer segments. No `Program`, `Eval` or fabricated
customer/cart is needed.

**Rationale/evidence**: `admission/catalog/product_variant_policy.go:160-179`
only parses, and nil environment succeeds. Historical examples use region
and customer-group paths in `specs/024-product-variant/quickstart.md:63-67`,
but retaining the latter would preserve obsolete behavior. UserDir's
`system:customers` profile classification is an authorization group, not a
VIP-style merchandising segment
(`specs/065-kratos-user-directory/contracts/user-directory.md:108-115`);
spec 066 inherits the UserDir group model. The user confirmed that customer
segments remain deferred, so neither group nor invented segment symbols
belong in this feature's static pricing profile.
`cataloggrpc/server.go:4101-4124` calls parsed expressions compiled.
Local `go doc` research verified cel-go compile/parser-limit/cost APIs from the
pinned dependency. A restricted profile makes bounded static work reviewable
without deciding future cart/eligibility runtime behavior.

**Alternatives considered**: Untyped arbitrary cart maps, syntax-only success,
executing example carts, treating authorization groups as pricing segments,
renaming `customer.group` to an undesigned segment field, or adopting proposed
runtime context now: rejected.
Previously accepted parse-only expressions outside this profile are a deliberate
breaking authoring change: audit and authored correction precede activation.
No result says the future runtime will support even the allowed region path.

## R6. Exact money and a reproducible currency catalog

**Decision**: Use existing shopspring/decimal v1.4.0, explicit decimal grammar/
size bounds, price-name uniqueness, nonnegative quantity bounds and existing
strategy/window/range validation. Use the existing x/text v0.43.0
`currency.ParseISO` CLDR 32 catalog with uppercase prevalidation and explicit
XXX/XTS exclusion. Pin catalog identity in the validation profile.

**Rationale/evidence**: `catalog/product_variant.go:47-76` stores amount as
string with required-only validation. `validate/validator.go:252-287` already
checks strategies/window ordering/max-min. `admin/graph/resolver/converters.go:1037-1054`
ignores decimal parse failure, leaving a zero value. Existing dependencies
are pinned in `gitstore-api/go.mod:27-38,173-175`.
The pinned currency list is a supported catalog, not a claim of up-to-date ISO
coverage: historical codes may exist and newly introduced ones may be absent.

**Alternatives considered**: Float money, silently uppercasing currencies,
fetching live ISO data during admission, or choosing currency rounding and
strategy mathematics: rejected. Catalog/profile updates require versioned
compatibility and revalidation.

## R7. Honest evidence and strict reads

**Decision**: Bind parent evidence to UID/version/material/fence, and pricing
evidence to UID/exact pricing-content digest/full validation-profile identity.
API-owned static revalidation updates `PricingAccepted`; controllers request it
through their dedicated status contract, never attest compilation themselves.
Strict conversion returns attributable errors; no zero/substitute values.

Scheduling reuses ProductVariant's durable disk-v2 queue and paged traversal.
Resume validation sweeps on startup, persist page progress only after UID-bound
work is durable, and start another pass after a persisted 60-second delay.
The status boundary checks the current API profile even without lifecycle
changes; profile changes therefore reach untouched variants without a new edit.
Use metadata-only enumeration and status responses so malformed prices do not
prevent discovery. Existing CAS/retry/no-op behavior handles duplicate replicas
and lost replies. No new API daemon, profile watch stream or queue is needed.

**Rationale**: Variant generation does not change on every parent/profile edit.
Existing `status.resolved.priceSet` is a summary, not an evaluated price.
Preserve Translation title/body source identity and material-versus-explicit-
resource-version pin semantics on all changed writers.
Dependency-late admission is an intentional authoring capability, shared with
Translation's absent-target contract (spec 071 FR-014). Conditions advertise
which checks remain unresolved; dependency creation drives reconciliation
without rewriting or resubmitting the dependent resource.

**Alternatives considered**: Preserve old positive conditions until eventual
reconciliation, trust controller-supplied compilation counts, or rewrite watch
history as current state: rejected.

## R8. Initial alpha deployment and limited deferrals

**Decision**: Target an initial release without a supported prior-release
baseline. Use coordinated schema/API/controller activation, allowing a maintenance
window with incompatible development binaries stopped. Retain persistent source,
authority, claims, intents and checkpoints; recover safely or fix forward.
Downgrades are unsupported. Do not add a legacy-release audit/backfill program,
compatibility preparation release or mandatory MAJOR bump for unreleased changes.

**Rationale**: The user confirmed there is no supported released baseline.
Nullable SKU output and stricter expression/money/name checks change the
development contract, but do not require migrating hypothetical released
clients. Constitution III/VI still require documented deployment semantics,
safe replica overlap where supported and SemVer against future released contracts.
ADR 0005 is already Accepted (`docs/ADRs/README.md:62`); amend historical
discrepancies in the implementation/index, not its acceptance date.

**Alternatives considered**: Rewrite applied CQL, reseed deployment data,
pretend every development version may overlap, or make production soak block every PR:
rejected. Deferred ledger entries DF-067-PRICING, DF-067-GATES and Q-067
remain visible; no runtime-contract design is hidden in static validation.

## R9. Adopt keyed inline CHOICE structure before reusable attributes

**Decision**: Adopt #492's Product-local `{key, inline}` binding, typed inline
CHOICE definition, keyed choice titles and Variant `optionKey`/`valueKey`
selections. Add planned Product/Variant JSON schema patches and coordinated
GraphQL replacements. Update Product Translation descriptors to select keys
and owned inline/choice titles. Planning only; live schemas are unchanged.
Follow merged #549's boundary: authored `Choice`, GraphQL enum `CHOICE`,
explicit typed parser/projection/mutation conversion and no case-folding of
keys, titles or arbitrary values. This new field has no legacy aliases;
preserve existing enum compatibility elsewhere.

**Rationale/evidence**: #492 explicitly separates local binding identity from
definition source. Existing `product.schema.json` uses flat name/string values;
`shared/schemas/admin/product.graphqls` repeats that shape. Translation's
`shared/translation/targets.go:162-164` explicitly selects option `name`, while
spec 071's authored-resource contract already identifies future keyed inline
title paths. Moving the structure, selectors and canonical evidence together
avoids building new lifecycle enforcement on an immediately obsolete identity.
No released baseline requires dual-format support.

**Alternatives considered**: A schema-only runtime edit would break parsers,
converters and Translation descriptors. Flat keys without an inline definition
wrapper would require another shape change for reuse. Implementing referenced
definitions now would pull in new resources, resolution, ownership/freshness,
shared-dependency and publication design beyond this slice. All are rejected.

**Boundary**: Key/label separation and the extraction seam are chosen here;
actual AttributeDefinition/references, other types/cardinality/roles, remaining
draft/default/publication policy and localization ownership remain with #492.
No automatic extraction or absence-based support for unknown sources is claimed.
