# Lifecycle, Admission and Storage Contract

**Scope**: FR-001 through FR-038, keyed options FR-045 through FR-050 and pricing-evidence integration. Proposed
implementation contract; existing behavior does not imply conformance.

## 1. Reusable engine

`shared/lifecycle` exports resource-neutral definitions, state/event keys,
named guard outcomes and immutable decisions:
`Evaluate(definition, state, event, evidence) -> decision`.
The concrete Go API is `New(Definition)` followed by
`Machine.Evaluate(state, event, Evidence)`. Construction snapshots definitions;
evaluation does not retain evidence. A proved guard denial takes precedence
over uncertainty, with declared guard order breaking ties. Reasons are fixed
codes, with the named failing guard supplied separately.
Decision contains `Allowed | Denied | Unevaluable`, next state if allowed,
and bounded reason codes. Reject duplicate/ambiguous definition transitions,
unknown states/events and absent required guard evidence.
No dependency lookups, clocks, random IDs, store writes or arbitrary effect
callbacks execute inside evaluation. Domain definitions compose lifecycle and
SKU dimensions; adapters supply current authorized evidence and commit changes.

`shared/lifecycle/productvariant` supplies immutable lifecycle and SKU machines.
Lifecycle states are Absent, Active, Terminating and Removed; SKU states are
Unassigned, Assigned and Ended for one incarnation. An unresolved admitted
source remains Active. Creation does not require positive parent resolution;
`dependencies_current` may represent freshly verified absence where permitted,
but never a lookup outage. Recreating a removed name requires new-incarnation
evidence and a fresh SKU machine, not reviving the ended SKU state.

The SKU machine evaluates effective values after transport omission handling:
preserving an assigned value uses `keep_sku`; replacement-manifest omission,
clearing and changing a value cannot transition Assigned. Its claim-availability
guard applies only to first assignment; repeat deletion/cleanup preserves both
SKU states and final removal ends the incarnation. Those deletion decisions
still require the composed lifecycle guard outcomes.

Shared source reservation checks state/event legality with the lifecycle
machine before writing the token. UPDATE/ATTACH select Update; STATUS selects
Reconcile for Active and ResumeCleanup for Terminating; TERMINATE selects
RequestDeletion; REMOVE selects CompleteDeletion. Undefined transitions return
conflict. Missing guard evidence remains unknown: a legal reservation is not
positive authorization, dependency, cleanup or publication evidence.
Metadata-only preflights use `EncodeProductVariantMutationIntent`, preserving
wire validation without constructing fictitious Active sources.
Native source-token CAS pins the exact nullable deletion timestamp, and
Namespace matching-token acknowledgements require the same captured timestamp.
Late lifecycle drift cannot acquire or acknowledge captured permission, even
with an unchanged resource version and matching pending intent. Invalid
retained work remains held, not normalized through admission.

Shared guarded publication consumes SKU decisions after current source/version,
candidate and claim checks. A declaration-free intent cannot prepare first SKU
assignment without qualified claim evidence. Native adapters retain the
declared-claim path and exact operation/fence ownership; an omitted declaration
does not turn first assignment into an ordinary update. No-SKU updates and
unchanged assigned values do not require a first-assignment claim.
Memdb may supply exact source/operation-bound atomic SKU evidence only after the
namespace/SKU index proves availability in the same exclusive publication
transaction. This preserves its guarded declaration-free assignment contract
without rewriting the saved intent or introducing a distributed memdb claim.
Forbidden reassignment is denied before that lookup.
This storage check does not assert API authorization, full candidate admission
or parent readiness. Full lifecycle/admission/controller machine integration
remains unfinished; evaluating a dimension alone cannot authorize effects.

Tests cover every spec transition, forbidden event, repeated event, uncertain
guard and a second non-variant machine. Scope does not include execution of
actions, platform-installed transitions, pricing rules or lifecycle gate CRDs.

## 2. Authoring and same-candidate validation

Use existing Git-delegating mutation and `ValidateManifest` machinery. Creation
routes implicitly to the namespace system repository; update/delete resolve
admitted source provenance. No source selector or direct authored-store write.
Use the existing Product update semantics: `spec` is replacement desired state,
except omission of `sku` in the Admin update input preserves its previous
value. An explicit null/empty SKU attempts clearing. gqlgen omitted-field
tracking must distinguish these cases before constructing the replacement blob.
Body omission preserves existing body. Full Git manifests have no patch
semantics; a missing assigned SKU is forbidden removal.
Admin omission of `inventory.managed` defaults to false and `quantity.min` to
zero, matching Git parsing; neither omission is a new validation error.

Construct a bounded effective-candidate view from all proposed changes.
Resolve same-push Product creation/option edits before validating variants,
independent of filename order; no stale stored-parent fallback for a changed
candidate parent. Structural pricing/CEL checks run before Git acceptance.
The effective candidate uses [keyed inline options](product-options.md), not
the superseded name/string-value shape. Product structural/key/choice checks and
Variant offered-key validation share the same bounded contract across paths.
Genuinely absent parent permits unresolved admission, not false completeness.
Lookups that are unavailable/unauthorized are not absence.

Admission is not readiness. Accept an otherwise valid missing-parent variant,
persist its source/identity and advertise `ProductResolved=False`/
`ProductNotFound`, unevaluated parent-dependent checks and `Ready=False`.
Do not require authors to create dependencies first, submit an ordered batch
or resubmit the variant later. This is the same dependency-late pattern as a
Translation admitted before its permitted target under spec 071. Known-invalid
input, unauthorized references, unavailable required validation and deletion
blockers retain their separate rejection/error contracts.

Prevalidation is advisory for concurrent claims; persistence repeats necessary
identity/claim/parent checks. A push deleting Product plus an existing blocking
variant is rejected atomically before ref advancement, even if the candidate
removes the child manifest. Variants must finish final removal first.

Candidate claim preflight now retains at most 64 changed Variant keys and their
authorized parent key snapshots per tree. It compares exact non-empty SKU text
and complete canonical option bytes scoped to the effective parent name against
the supplied proposed manifests, including unchanged siblings, without growing
claim maps with those siblings or enumerating stored families. Changed parent
specs override stored snapshots; no-axis, incomplete and absent-parent cases do
not acquire an invented combination policy. Separate proposed trees remain
independent. Diagnostics identify a changed submission even when the conflicting
manifest is unchanged. The committed batch preparation repeats these checks
across its bounded changed entries before any resource projection, preventing
known intra-batch conflicts from partially projecting a Product or Variant.
This advisory stage neither reserves claims nor proves namespace-wide persisted
claim availability; conditional UID/operation-owned persistence and native
lifecycle activation remain independent requirements.

Changed assigned SKUs now additionally receive bounded indexed stored-claim
preflight, shared by Git validation, the Admin manifest validator and committed
batch preparation. At most 64 changed submissions perform SKU lookups; unchanged
siblings and unassigned values do not. A positive claimant must have matching
namespace/SKU and a non-empty UID/name. A same-name claimant additionally needs
a matching current name/UID/SKU lookup; orphaned or contradictory claim evidence
is unavailable, not permission to allocate a replacement UID. Other live or
terminating owners reject with the existing `SKU_CONFLICT` diagnostic without
disclosing claimant identity. Removing a manifest does not release the stored
claim. Lookup failures, nil successes and cancellation/deadline outcomes prevent
projection; cancellation/deadline codes survive wrapped committed-admission
errors. No new read grant is required for internal uniqueness enforcement.
These advisory point reads neither reserve a claim nor remove authoritative
publication checks. Retained complete-combination availability outside supplied
manifests and full native serving-coverage certification remain unfinished.

Committed candidate preparation also checks already-loaded Variant identities
for assigned-SKU changes/clears/omissions and visible termination before any
resource projection. It reuses the same semantic checks at per-resource
admission, preserving existing reason/field diagnostics and delayed-create
winner protection. Successful name lookups must supply a UID and the requested
namespace/name; nil successes, malformed identities and non-nil not-found
results are unavailable rather than create authorization. Source lookup outages
also retain operational classification without exposing backend details.
These checks do not replace exact-version publication fences or make arbitrary
post-commit multi-resource failures transactional.

The prepared Git-delegating Variant authoring adapter also qualifies its final
typed lookup after committed admission. A nil successful result or a record
without UID/version or the exact requested namespace/name cannot be returned as
success. The existing post-receive error envelope retains the committed SHA;
accepted Git and source state remain intact. Creation and retained-source replay
fixtures verify recovery without another Git commit. This does not activate the
live authoring mutation or supply native lifecycle coverage.
The committed callback itself must identify the exact requested Kind,
namespace/name and accepted commit, including when it reports a no-op. A no-op
may retain an earlier stored source commit, not acknowledge a different callback
commit. Missing or contradictory callback results retain the post-receive
failure envelope rather than successful acknowledgement or a pre-commit
conflict.
Its spec now uses generated `ProductVariantSpecInput` rather than an untyped
map. SKU presence is carried by that model, while generated create/update body
fields retain independent presence. The existing manifest renderer still owns
patch/replacement omission behavior. Typed mapping preserves exact string money
and rejects malformed nested entries before Git; public authoring remains gated.

## 3. Outcome and authorization matrix

| Operation | Canonical authority | Failure/outcome |
| --- | --- | --- |
| Read/list/watch and parent connection | Existing variant read/list/watch and management alternatives | No protected existence, payload or cursor on denial |
| Git/Admin create/update/delete | Existing author actions plus repository Git authority | Field/path diagnostics, conflict, unavailable or accepted-but-incomplete distinguished |
| `updateProductVariantStatus` | `productVariant.status.write` | UID/name/namespace/version mismatch conflicts; reject writes to admission-owned conditions/evidence |
| `completeProductVariantDeletion` | `productVariant.purge` | Non-terminating/stale/blocked/uncertain state cannot remove |

Generate canonical actions, OPA/provider maps and controller/built-in grants
together; do not invent dotted action aliases or broaden authoring privileges.
All fields remain `/admin/graphql` only, with endpoint-scoped IDs.
Existing typed/generic watches retain per-event and bounded periodic
authorization/identity checks and stop within the existing revocation bound.

Known invalid input returns structured admission rejection. Claim/CAS races
return explicit conflict. Missing validator, lookup outage or incomplete durable
write returns an operational unavailable/repair-required outcome, not semantic
denial disguised as an invalid expression. Extend admission result propagation
to carry errors where current Allowed/Denied is insufficient. Use existing
diagnostic/report extensions and bounded response formats.

After Git ref advancement, report Git acceptance separately from failed or
incomplete projection. Never claim the ref was rejected after it moved.
Persist/recover admission work by source revision/resource; no log-only create
failure, duplicate-SKU skip or successful nil callback may hide a missing row.
Repeated admission of the same revision is idempotent.
Reuse Git's existing retained `AdmissionReceiptStore` and
`AdmissionControlHandler.replay_committed` delivery/acknowledgement fence.
Operational incomplete/repair-required responses must not prematurely
acknowledge a receipt as successfully projected. Verify lost callback/reply,
Git replacement and API replacement against retained objects/receipts; do not
add a second callback queue or claim that a process-local retry is sufficient.

Changed-path discovery is part of that delivery fence. Catalog callback
construction propagates commit/root/recursive-tree errors rather than treating
an unreadable subtree as empty or falling back to an incomplete new-side scan.
All selected ref requests are constructed before delivery, so an unavailable
required subtree prevents both partial callback delivery and receipt
acknowledgement. The shared legacy best-effort blob-decoding callers are
unchanged; receipt path walkers explicitly use checked decoding.

A native retained-repository fixture removes only its owned loose subtree
object for added subtrees, either side of modified subtrees and tree-to-blob
replacement. Root preflight still succeeds, but no callback is delivered and
the committed receipt retains its original authorization. Restoring that exact
object permits retry to deliver the complete delta and acknowledge the same
receipt. This is local retained-object fault/retry evidence, not deployed API
replacement, full lifecycle persistence or sustained-load qualification.

## 4. Backend-neutral storage operations

The active controller now reuses the unconditional metadata runner and durable
UID work. Pricing-only status precedes lifecycle point reads, preserving
malformed-money diagnosis even when lifecycle hydration fails. Focused Variant
and Product queries exclude monetary fields and Product readiness. They require
exact namespace/name, root opaque IDs, immutable Product binding, current
versions and complete option shape; only null or a root-scoped NOT_FOUND proves
absence. Nested errors, forbidden/unavailable reads and incomplete results
remain retries.

Lifecycle proposals own only ProductResolved/OptionsAccepted/Ready and the
resolved Product observation, use the Variant's own revision/generation, retain
transition times and leave admission/pricing/foreign fields to API merge.
Current API-qualified pricing/admission conditions are necessary for Ready;
SKU and authored pricing are not controller prerequisites. Even unchanged
lifecycle proposals request API-owned pricing checks. Exact UID work cannot be
retargeted by a name replacement or acknowledged by a later null name lookup.
Status acknowledgement requires the exact proposed observed Generation, not
merely any positive Generation in a matching-ID response. Older/newer authored
generations retain retryable work. Pricing-only requests without an observed
Generation preserve their existing contract; no-op and version-advancing
status replies remain supported.
Independent checkpoint fixtures retain the generation-mismatched UID retry
deadline across restart and sweep rediscovery, without quarantine or source
rewriting. A later qualified acknowledgement completes each actor's obligation;
these local fixtures do not establish deployed process-replacement behavior.

Parent-name and immutable opaque Product-UID reverse indexes now reuse the
Variant's existing disk-v2 projection. Registration conditionally matches the
active snapshot, source version and opaque identity before parent observation;
it changes neither projection content, watch cursor nor pending schedules.
Identical metadata observations preserve those derived indexes across relist.
Changed observations retain ordinary work to register new memberships.

Product list/watch carries the root opaque ID separately from metadata UID.
Its pre-publication hook composes the existing Translation handoff and records
coalesced old/new name and UID fan-out before Product cursor advancement.
Each turn visits at most 256 records, with durable progress across restart.
Initial activation queues a bounded full-projection backfill before persisting
its once-only marker, so retained sources without indexes are revisited.
Tests cover independent checkpoints, unresolved-name creation, namespace
isolation, unchanged-relist retry preservation, interrupted large-family
fan-out and actual runner watch/relist publication blocked by a closed dependent
checkpoint. The real HTTP lifecycle fixture also checks registration before
parent observation after a pricing status version advance.

First attachment, shared-machine integration and native activation remain
incomplete; this is not full deferred-resolution convergence.

Extend `ProductVariantStore` using existing Product patch/completion patterns:

```text
MarkProductVariantTerminating(uid, expectedVersion, finalizer, timestamp)
UpdateProductVariantStatus(namespace, name, exactUID, statusPatch)
CompleteProductVariantDeletion(uid, expectedVersion)
ListProductVariantsByProductUID(namespace, productUID, PageParams)
```

Status patches carry expected version/generation/revision and proposed parent
evidence; the API verifies parent UID/version/options/fence and computes pricing
evidence itself. Patch merge preserves foreign conditions/summaries/finalizers.
Both backends enforce assigned-SKU immutability and parent-reference identity
even for internal/recovery callers; API-only validation is insufficient.

The live status resolver now forwards a JSON-hidden API pricing result through
the existing guarded status patch, not an ordinary row update. Guarded memdb
persistence verifies exact spec bytes/UID/version, merges only pricing evidence,
PricingAccepted and the price summary, preserves raw foreign/lifecycle fields,
and suppresses no-ops. Pricing-only requests do not need a resolved Product.
Namespace/Repository incarnation, pending source operations and Product-head
checks still fence publication. Requested lifecycle changes require either
unresolved observations or private transaction-qualified parent evidence.
The memdb qualifier verifies the existing durable attachment/assignment,
source identity/version/spec, current Product UID/version/options and stable
relation head in one transaction. Complete positive options additionally
require exact canonical claim ownership, birth and assignment; no-axis,
incomplete and incompatible selections are distinguished without inventing
authority. Positive Ready also requires current-generation admission, options,
parent and API-owned pricing acceptance. Status cannot attach/rebind, create a
claim, change blockers or advance the relation. Missing/foreign/corrupt
assignment/claim/head evidence fails closed, concurrent writers CAS once and
unchanged results produce no event. Explicit resolved Product clearing removes
the lifecycle product/hash/evidence together, preserving raw unrelated fields.
Live GraphQL contracts now also cover complete canonical keyed selections,
truthful incomplete-selection diagnostics, raw/wrong-kind parent ID refusal,
stale generation and a relation operation started during pricing compilation.
Own source revision/generation, Repository/Product ownership, admission,
pricing and foreign fields survive qualified writes. Omitted/null outer
resolved input preserves state; nested Product null clears resolution without
releasing ownership. These fixtures use existing in-process guarded attachment
primitives, not public first attachment or native-provider qualification.

Acknowledgement checks also reject a successful datastore response that
substitutes revision, repository or owner references, in addition to the prior
identity/content/version checks. All three response faults were reproduced
before the guard change. Already-persisted pricing remains accepted and retry
at the current version reuses it without a second compilation or version.

Current parent reads now use a shared response-only status gate with sixteen
non-waiting slots and cooperative two-second contexts. `product.read`
authorization precedes the backend proof. The memdb boundary verifies the exact
source identity/version/generation/spec/status and current Namespace/Repository,
immutable binding, Product, stable head, assignment and canonical claim in one
read transaction, reusing the existing qualifier. Stale or unverified evidence
withholds Product/selection summaries and positive lifecycle conditions; verified
bound-parent termination reports `ProductTerminating`. It neither rewrites stored
status nor changes ownership, claims, blockers, heads or historical watch events.
Instrumentation forwards the proof and fails closed without backend support.
Authorization/overload/history and real source-substitution/parent-change/
complete/incomplete-option tests pass with full affected race/static suites.
The live GraphQL mutation now permits proposed positive parent observations
only after scoped Product read authorization and exact immutable-binding checks.
Detached caller-side preflight cannot manufacture qualification; guarded
persistence rechecks the source, parent/head and claims after compilation.
Live response, proof reuse/no-op, denied-read and concurrent-parent-change
tests pass. Status cannot attach or rebind.

Live Admin create/update delegate to the existing Git manifest service and
normal admission, using separate authoring actions and captured authorization.
Delete uses the shared opaque-ID/payload/outcome baseline, conditional Git
removal and the existing ExpectedUID committed-admission field. Exact
provenance, current ref and confirmed manifest absence precede guarded visible
termination; repeated termination is a no-op. Retry after a committed removal
with failed admission does not issue another Git deletion. Variant conversion
now includes DeletionTimestamp in current and historical envelopes. Lifecycle
capability gating unwraps instrumentation and refuses unsupported providers
before Git writes; only memdb's development contract is activated here.
Native public persistence/cutover and deployed equivalence remain unfinished.

Shared parent-status qualification requires explicit supported ProductVariant
and Product Kind/API-version headers. Empty or unsupported headers are repair
holds even when UID, version, head and prior evidence still match. Fresh
qualification, cached matching and merge reuse native source publication's
Product binding validator: the owner API version, authored parent name and
blocking flag must match, not just the UID. Malformed binding remains a repair
hold without changing stored ownership or status. A captured
qualification captures the Variant birth timestamp and Namespace UID. Cached
matching and merge reject changed birth, Namespace incarnation, Product
binding, indexed authored parent name, newly requested deletion or Variant
headers, even with an unchanged resource version. These are private ephemeral
qualification fields, not a new persisted evidence format. Legitimate native
STATUS reservation remains compatible; reservation ownership still requires
the existing guarded adapter. Memdb
point/page readers check those headers before reporting bound-parent
termination; unsupported data remains unknown and is never normalized by a
read. Valid positive, sibling-epoch and terminating-parent proofs keep their
existing behavior.

The native current-parent reader reuses `readProductVariantParentReadDomain`
for both API-owned and Repository-owned sources. A missing source Repository
UID selects Namespace-only qualification, not an unready or fabricated
Repository. The existing reader still requires a matching Namespace name and
nonempty version, rejects malformed/deleting status, deletion timestamps and
explicitly uncommitted metadata, and captures nullable metadata unchanged.
An assigned Repository UID additionally requires exact canonical Repository
identity and matching current metadata. Reverse snapshots still compare the
complete applicable domain.
Native positive API-owned reads and Namespace version/deletion-intent/malformed/
uncommitted cases preserve response-only semantics. This does not activate the
public native status facade or loosen source/head/claim/UID qualification.

Visible Product termination now preserves guarded head blockers and permits
negative child status and parent finalizer cleanup without allowing revival.
Both GraphQL manifest deletion and Git callback admission permit that transition
with retained Variants. Final removal retains the guarded coverage/count check;
memdb also checks the atomic legacy owner index inside the deletion transaction,
so legacy children cannot bypass that boundary. Pending operations still fence
the transition. Actual attached-parent, concurrent CAS/journal, cleanup and both
public deletion-path tests pass. native positive-status adapters, complete
cooperating Product writers and automatic recovery remain unfinished; missing
native capability returns explicit retryable unavailability.

The live completion mutation now requires exact opaque Variant ID, namespace,
name and resource version plus scoped `productVariant.purge` authorization in
both middleware and the resolver. It delegates to guarded final removal, not an
ordinary deletion writer. Live attached-incarnation removal, retained parent,
released blocker, stale/wrong-kind/scope/version, denied purge, unsupported store
and foreign-finalizer tests pass with the common completion identity corpus.
Git removal now calls guarded visible termination and retains UID, SKU,
generation and authored content until completion. Identical Git re-authoring is
also rejected while terminating. Missing Product admission cannot certify even
an empty option selection; this previously stranded the guarded unbound deletion
path through a false positive OptionsAccepted. Native termination/completion and
complete automatic controller cleanup remain unfinished.

The private native visible-termination CAS now uses the shared lifecycle merge
and exact source operation/version/token. An attached source additionally needs
its matching bound Product head with zero blocker delta. Nullable owners/status,
finalizers, deletion and frozen Translation proof are compared before changing
only the system version and visible lifecycle metadata; authored content,
generation, claims, discovery and the pending token remain unchanged.
Caller-owned settlement verifies complete idempotent termination both before
source closure and from fresh source authority before head completion.
Head-first/reserved recovery can prove an unpublished abort, retaining the
blocking attachment. Headless settlement checks the exact retained operation,
absence of Product binding and unresolved status, proves committed termination
or the unchanged pre-publication version, and closes only the captured token
with protected metadata and finalizer predicates. It neither releases assigned
claims nor guesses an outcome after the original intent is gone.
Foreign or changed protected metadata, unbound heads,
corrupt completion and stale tokens cannot certify success. Native concurrent,
null-metadata, lost-response and interrupted-operation tests pass. This supplies
neither complete domain/Translation authorization nor automatic ownership,
public native activation, retained conversion or CDC cutover.

Private native STATUS publication now merges negative/unresolved observations
and verifies a domain-separated digest over the complete merged status,
unchanged authored envelope and next version. Exact source/token/intent/version,
nullable protected fields, frozen Translation proof and existing bound Product
head fence its status/version-only CAS. Generation, authored content, foreign
fields, finalizers, SKU and pending coordination remain unchanged. It may clear
stale parent evidence, but refuses positive readiness, unqualified parent
observations and terminating sources.

Owned bound/head-first/reserved STATUS recovery proves commit or unpublished
abort using the existing relation executor. Committed status must still match
the full candidate digest, unresolved result and immutable Product binding.
Closure pins the verified source snapshot; head completion rechecks fresh closed
authority. Headless STATUS settlement requires the retained exact operation and
no Product binding. No-op aborts preserve the version; missing original intent,
corrupted source/status/binding and late closure/head writes cannot certify
success. Native races and shared contracts/static checks pass. Complete domain
guard acquisition, positive parent qualification, public adapters and automatic
recovery ownership remain activation prerequisites.

The existing response-only parent-proof interface now has a native adapter.
It reads exact new-key source/UID/birth authority, canonical Kind and immutable
Product binding, a serving stable/terminating head, current keyed parent facts,
assignment and complete conditional claim, and active namespace/repository
metadata. Permanent UID retirement is checked without falling back to legacy
Variant authority. It repeats the authority reads in reverse order, requiring
unchanged monotonic source/parent/head/domain/claim snapshots before returning
the shared qualification. This establishes a coherent read interval, not a
publication lease or domain-write permission. The attempt has a cooperative
two-second deadline; the API's existing authorization/permit gate still applies.
No-axis and complete combinations, foreign/missing/unknown claims, malformed
binding/Kind, stale source/parent, unverified coverage, known parent termination
and interleaved source/parent/head/domain/claim/UID changes are tested.
The proof changes no source, claim, head or journal data. Native races, ordinary
datastore/API races and tagged/untagged static checks pass; public native status
and authoring/retained-data activation remain separate unfinished obligations.

The private native STATUS source CAS can acquire the existing namespace
Translation mutation-clock grant. Retained ownership explicitly identifies
new-key Variant authority; cancellation never guesses between new and legacy
rows. Recovery fences the captured frozen identity and Namespace incarnation
before release, including active `translation_retired=false` rows, and retains
revoked ownership when authority is missing, malformed or belongs to a different
incarnation. Incarnation/name/proof validation precedes interpreting changed
identity as a fenced writer; cancellation pins both incarnation and name.
Invalid/no-op preflight
does not acquire a grant. Interrupted pre/post-publication recovery preserves
the actual source outcome and prevents delayed captured writes.
These source-only grants always invalidate target coverage; retained proof
fields alone cannot certify or advance target material. Full target-head and
domain qualification remain required before public activation. The retained
native owner selector requires the coordinated alpha activation already planned,
not concurrent incompatible development binaries. Native source/relation/
Translation races and tagged/untagged static checks pass; no new public API,
table, queue or operator recovery ritual is introduced.

Native Product status writes now reserve an explicitly distinguished
`PARENT_STATUS` intent on the existing relation head before acquiring the
Translation source clock. The intent pins Product scope/birth, expected/next
versions, complete source/candidate digests, frozen source permission and the
previous stable/terminating phase. It does not fabricate a Variant operation.
The source CAS pins its captured frozen permission and version; fresh SERIAL
authority, not the candidate DTO, certifies completion. Head epochs advance
without changing blockers or relationship coverage. Existing Products without
a native head retain their previous behavior.

Parent work shares the existing 64-shard pending-head view and owned recovery
dispatch. Recovery cancels the original source permission before releasing an
unpublished head, preserves a proved committed status and retains the head on
authoritative conflict. Preparation, publication and owned recovery each use a
cooperative five-second attempt bound. No expiry releases a head. Namespace
birth comes from frozen source authority, not a recreated name lookup.
Unchanged owner-reference metadata converges with bounded conditional,
monotonic writes before head completion, including missing/nullable derived
metadata; captured old publishers cannot regress newer status metadata.

The shared native maintenance worker now automatically resumes the four
distinguished parent phases from that existing pending-head view. Its separate
`VariantParentMutations` continuation uses the existing maintenance cursor
table, Version 1, logical shard 0..63 and an optional complete relation-key
bookmark. A turn pages one candidate plus thin lookahead, validates physical
keys and shard membership, and attempts at most one parent recovery under a
two-second budget. Only the selected candidate is qualified against current
authority. Malformed lookahead authority cannot block healthy selected work.
The existing qualified pending-head page contract still validates all selected
and lookahead heads; only the automatic scheduler uses thin discovery for
continuation, never as mutation permission. Recovery rereads the exact
discovered epoch/operation before dispatching to the existing guarded helper;
it never invokes Variant-owned UPDATING recovery from discovery alone.
Commit/abort proof, original publication revocation and head completion still
come from complete source authority and the existing conditional source clock,
not the view or elapsed time. Strict parent-intent decoding rejects unknown
fields, including unsupported nested scope, before automatic recovery can
change authority; unknown frozen formats remain protected.

The conditional cursor advances past individually held operations, preserving
their durable heads for the next fixed shard cycle; a protected first key,
including an invalid authoritative head, cannot starve a healthy successor.
Only invalid physical/discovery keys that cannot support safe pagination hold
the whole page. Missing, moved or malformed candidate authority is reported
without changing it while the scheduler advances to other keys.
Unknown, oversized or invalid derived continuations return repair-required and
restart at the first shard without releasing authority. Lost checkpoint
acknowledgements, competing actors and pre-recovery failures repeat exact
guarded recovery, not an unconditional unlock. Other maintenance lanes still
run when this lane reports held/error work. No table, migration, independent
runner or public API was added. This automatic resumption is not complete
Namespace/Repository/Translation/outgoing-owner cleanup, projection-domain
qualification, global coverage or public activation.

Membership-changing Product owner-reference status patches remain refused for
native heads until their cooperating projection transition is implemented.
The private native authored Product prerequisite reuses this coordination with
a distinguished `PARENT_UPDATE` phase and a separate source-clock owner selector.
It binds old/new complete envelope digests and frozen source identities, permits
only authored fields and their update provenance, and preserves status,
ownership, lifecycle metadata, birth and Repository membership. Spec/body edits
advance Generation once; metadata/provenance-only writes preserve it. Persisted
next content evidence is recomputed from the candidate before clock acquisition.
Both current and candidate option specs must pass the shared strict keyed codec
before relation ownership. The source publisher repeats that validation over
the qualified preimage and proposal; old persisted intents and captured source
callbacks cannot bypass it. Legacy/mixed/unreadable options remain gated on
explicit retained-state conversion. A refused uncommitted replay retains
ownership until guarded recovery revokes source permission and restores the
stable head over the unchanged source, preserving blockers and coverage.
The source publisher rechecks the full preimage before its version/permission
CAS; fresh source authority certifies completion. Owned recovery proves commit
or revokes original publication permission before aborting, preserving blockers
and relationship coverage. Parent phases share bounded pending-head
discovery and completion. Source-only authored writes invalidate Translation
target coverage rather than certifying material.

Private native visible Product termination and terminating finalizer cleanup
now use the same machinery with `PARENT_LIFECYCLE`, the existing metadata-only
source-clock grant and an explicit committed `TERMINATING` outcome. Initial
termination retains pre-existing finalizers and child blockers; subsequent
cleanup preserves the original deletion timestamp. Authored content,
Generation, status, ownership and domain membership cannot change through this
adapter. Completion verifies the actual source lifecycle against the chosen
commit/abort phase before advancing the head. Aborted initial termination
restores the stable head; aborted cleanup keeps it terminating and retains
its finalizers. Neither source publication nor head completion removes a child
blocker or supplies final-removal permission. All parent mutation digests use
Scylla's persisted millisecond timestamp precision so ordinary sub-millisecond
timestamps do not strand committed work.

Private native Product source retirement extends the same head and metadata-only
source-clock grant with `PARENT_REMOVE` and a retiring descriptor. Preparation
requires a terminating source with no finalizers and a serving, zero-blocker
native head. The intent retains the same version and complete envelope digest;
retirement is a source marker, not a fabricated resource update. Publication
rechecks the full preimage, positively refuses fresh legacy blocking dependents
with a bounded SERIAL read, verifies UID lifetime enrollment, and conditionally
marks the source retired using captured version/permission/timestamp/finalizers.
The extra dependent read cannot certify legacy coverage. Complete domain,
external-dependent and target-material qualification remain caller obligations;
this is not an activated removal facade.

Owned recovery reads the retained source directly, including its retirement
marker. A DTO, missing source or timeout cannot prove retirement or abort.
Completion requires the exact source incarnation/envelope, captured permission
on committed retirement and durable permanent UID retirement before publishing
`REMOVED`. Abort requires revocation of the captured source permission and no
permanent UID retirement; it returns to `TERMINATING`. Source rows and routing
remain retained for later guarded projection/domain cleanup. Interrupted source
retirement, permanent-marker/head handoff, acknowledgement loss, captured late
CAS, competing status, late legacy blockers, missing/corrupt authority,
wrong-incarnation evidence, pending discovery and UID non-reuse are covered.
Source-only retirement invalidates, never certifies, target coverage.

Ordinary Product content/termination/removal writers still refuse native heads
before target-material planning or retirement; private authored publication is
not public activation or complete projection/domain orchestration.
Namespace/Repository lifecycle ownership, full parent writers, automatic
recovery scheduling and native Variant activation remain unfinished.
The new durable phases/owner shapes require coordinated alpha activation
excluding incompatible development binaries. Native interleaving, pre/post-CAS
interruption, acknowledgement loss, late-CAS fencing, head discovery,
owner-metadata convergence and corrupted-source completion tests pass.

Each relationship page has <=250 returned/hydrated rows, 64 fixed shard
lookaheads and at most one parent proof per hydrated item, with one shared proof
when the page is already scoped to a Product. Namespace/global cursors preserve
existing scope/auth semantics and never fall back to whole-family reads.

The shared parent-page read contract accepts at most 250 ordered requests for
one namespace/parent name/UID. Memdb obtains one parent/head snapshot in one
read transaction, independently verifies each exact child source/content,
Namespace/Repository incarnation, immutable binding and status/combination
evidence, and returns ordered current/terminating/unknown outcomes. Unknown
items are not absence; callers must authorize the common parent. Neither status,
ownership, relation intents nor the watch journal is changed. The decorator
applies the shared 32-slot capacity and <=2s context, preserves earlier deadlines,
and refuses missing capabilities without a per-item fallback. The native backend
reads one shared Namespace UID/head/Product snapshot, reuses the parent/head for
each exact child frame, reverses child proofs in reverse item order, then verifies
the shared Product/head/Namespace UID. The shared snapshot pair encloses every
child's source/domain/UID/claim checks. Semantic child uncertainty yields an
ordered unknown item; shared authority drift discards all results with an error.
Captured page tests cover parent/head/domain/source/UID/combination changes,
independent sibling qualification and stale status. Bounds and cancellation
are checked before storage. The Product-scoped GraphQL page now authorizes one
`product.read` decision on the common namespace/name before one bounded shared
proof call. Private gqlgen-configured response annotations retain exact request
identity/version/generation/spec/status digests and the GraphQL operation
identity. Status fields reuse only matching in-operation outcomes; foreign
parent items, missing capability, overload, denied authorization, malformed
result lengths and backend errors remain unknown without per-item fallback.
Changed response content is unknown; another operation obtains fresh individual
proof. The existing resolver 16-slot/2s budget encloses authorization and the
page proof. This is not a serving activation or a cross-request freshness lease.

Private native metadata reads and full source hydration require the supported
Variant kind/API version, explicitly false retirement and <=4096-byte frozen
Translation identity with matching Namespace UID, nonempty write token and no
cancellation/invalidation. Unknown or invalid evidence is `ErrRepairRequired`,
not an empty page or absence proof. Valid active pending discovery keeps the
existing intent/fence checks. This does not certify conversion/coverage or enable
public native paging.

The Admin `Product.productVariants` bridge delegates through
`ProductVariantPageStore.ListProductVariantsByProductUID` with the resolved
Product's exact UID, bounds page parameters before storage and preserves the
backend's item cursors in edges and page info. Unsupported capabilities remain
`ErrProjectionNotReady`; absent scoped item cursors remain `ErrRepairRequired`.
There is no authored-name family or legacy-keyset fallback. Native public paging
and complete serving activation remain unfinished.

At the canonical API datastore decorator, all Variant CRUD, mutation/lifecycle/
relation, page operations and composed recovery turns share a per-instance
32-call capacity. Ordinary
backend contexts are capped at five seconds and current-parent reads at two
seconds, without extending caller deadlines. Capacity exhaustion returns wrapped
`ErrProjectionNotReady` before backend entry; cancellation and backend errors
return capacity. An already-admitted mutation retains its exact token/source
when a later commit is overloaded and can recover when capacity returns.
Native exposes one per-backend budget to canonical decorators and direct
name/SKU/combination reserve/read/inventory, ownership, retained replacement
and closure primitives. These claim primitives acquire the same 32-slot budget
and <=2s context before storage, preserving earlier caller deadlines. Serial
nested operations reuse admission; concurrent branches require additional
capacity rather than treating inherited context as an unlimited permission.
Release is idempotent and cancels the admitted context. Canceled/overloaded
preflight does not touch the native session or alter retained source/claim
authority. Remaining private orchestration/CAS budget coverage is unfinished.
Source authority/identity/UID/protected reads, initial identity/source grants,
cancellation/sealing, and authored/attachment/discovery/status/termination/
retirement/token CAS primitives now use the same admission and <=2s dependency
context. Saturation/cancellation tests cover preflight before the native session,
including initial and retained lifecycle paths. Initial recovery and complete
source/Translation-arbitration race cohorts preserve existing retained-state
and protected-envelope behavior. Source closure CAS, exact closure facts and
claim-source locator reads now use the same <=2s admission; the synchronous
unstarted closure acquires a <=5s ordinary budget before preparation/storage.
Detached test preparation does not acquire a scoped context that would expire
on returning its closure; invocation obtains fresh bounded primitive admission.
Exact protected/authored closure predicates remain unchanged. Remaining private
orchestration coverage is still separate work.
Native relation-head reads and CAS, exact parent metadata/options and Namespace
UID correspondence reads now use shared <=2s admission. Single, page and no-op
parent proof roots hold one shared slot across their full bounded read interval,
without changing detached proof-frame lifetimes; empty pages do no work.
Namespace owner reservation, handoff and recovery acquire that same backend
admission before authority/CAS, preserving the existing <=2s reservation deadline
and exact durable-owner predicates. Other private adapters and native serving
activation remain separate acceptance work.
The remaining synchronous Namespace mutation/clock/target/relation facades,
committed-target completion and direct unstarted source-clock/target closure
now also share <=2s admission. Existing preflight predicates remain before
storage; detached read-only preparation lifetimes are unchanged. Seventeen
raw-facade saturation/cancellation cases and native frozen/committed recovery
and unstarted-grant closure races qualify this slice, not full serving activation.
Guarded Product parent-head discovery, mutation preparation/comparison/recovery,
publication/preimage/removal primitives and completion/clock adapters now share
<=2s admission. Parent, Translation and relation-head predicates remain exact.
Preparation can reuse the last backend slot; overloaded comparison retains
accepted head ownership and untouched source content. A fresh actor can recover
that head and revoke a previously captured publication CAS before releasing it.
The native composed maintenance root now holds shared <=10s admission; its
Namespace, initial-claim, parent and projection roots each use <=2s admission,
including before cursor discovery. Existing lane deadlines, continuation and
fail-closed authority qualification remain unchanged. Serial lane work borrows
the admitted root rather than requiring additional slots. Saturation starts no
discovery and preserves existing cursors; another backend actor can resume them.
Forward physical combination verification now repairs missing/wrong legacy
claim buckets under current generation/coverage and <=2s shared admission.
One conditional update compares canonical bytes, owner UID/birth, operation,
write fence and previous nullable bucket. It changes only the derived bucket,
never grant format, source content or ownership. An attempted repair retains
the candidate as OWNER_CHANGED; a later interval must qualify the actual view
and unchanged owner before consuming it. Late owner/generation changes and
interrupted/lost acknowledgements retain resumable work. Malformed owned/closed
authority remains held. This is derived-index conversion, not complete retained
source conversion or global serving certification.
The same generation-fenced repair now covers forward name/SKU physical lanes.
Their conditional update compares UID/birth, operation, write fence and the
previous nullable bucket, preserves the exact namespace/key and owner format,
and retains candidates for fresh owner/view proof. Reverse and contributor
lanes remain read-only; discovering a misrouted entry does not authorize release.
Forward physical head verification also restores missing/wrong pending routes
and clears stale routes on valid quiescent authority under <=2s shared admission
and the current generation. One CAS compares epoch, phase, count, raw nullable
operation/intent/coverage, resource version and old bucket, changing only the
derived route. It neither advances epochs nor consumes work or certifies parent,
source, count or serving coverage. Strict operational reads retain their former
bucket checks; the repair-only reader still fully validates head authority.
Unknown/future heads remain held. Fresh head/view qualification follows repair.
Pre-cutover UID allocation/retirement-receipt correspondence now brackets any
retained original `product_variants_by_namespace` row with exact shared-envelope
comparison against `product_variants_by_key`. Both bounded reads share <=2s
admission. The legacy table's canonical column metadata supplies the entire
envelope, excluding only new native authority/discovery fields. JSON decoding
preserves integer tokens and nullable storage cells; accepted spec/body/status
text is not normalized. A present mismatch yields `SOURCE_MISMATCH`; a late
original change, appearance or disappearance yields `SOURCE_UNVERIFIED` and no
UID witness. Neither primary is rewritten. Original absence is not evidence of
complete conversion or writer/CDC drain. This remains a pre-cutover guard:
implemented serving certification must explicitly supersede legacy-authority
comparison before native writers can diverge from preserved historical rows.
Bounded stream-copy, global correspondence/cutover and CDC/public activation
remain unimplemented.
Independent pre-cutover legacy-primary discovery now occupies append-only
physical family 16 in the existing 64-shard scheduler. One-row token pages read
`product_variants_by_namespace` without joining through native shadows or UID
locators. Its persisted key binds Namespace, millisecond birth and UID; other
families reject those source-key fields. Exact original/native correspondence
and native UID qualification produce a separately scoped UID witness whose
owner digest includes the whole original envelope. Missing UID authority is
`SOURCE_UNVERIFIED`, not `ENTRY_GONE`; a restored locator with no shadow remains
`SOURCE_MISSING`. Original disappearance may consume only that physical work,
not allocation/receipt authority or global absence. Late source changes,
read failure and acknowledgement loss preserve resumable work; both primaries
remain untouched. Existing checkpoints, retry delays, generation fences and
<=2s shared admission apply. This is local inventory/correspondence, not a
coherent global census, stream-copy, writer drain or serving certificate.
Private one-row retained-source initialization is now implemented in
`product_variant_retained_sources.go`, separately from automatic inventory.
Preparation, conditional initialization and refresh share <=2s backend admission.
The closed `ProductVariantRetainedCopy` handoff record binds keyspace,
generation/coverage, copy epoch, COPY-only phase, writer-stop/drain timestamps,
drain-receipt digest and both source/target table IDs and Scylla schema versions.
No missing/default record is synthesized. This record is a trusted coordination
prerequisite, not runtime proof of writer exclusion or CDC/journal drain;
production coordination remains unimplemented.

The initializer captures the complete original row and its ordinary unowned
legacy UID locator, holds partial/native allocation authority and unknown
source columns, and rechecks original/locator/window/generation/schema before
and after conditional insertion. Per-cell `fromJson` expressions in a
column-bound `INSERT ... IF NOT EXISTS` preserve raw nullable cells, integer
tokens, opaque authored text, metadata and origin. The JSON-form INSERT did not
provide usable CAS evidence in the native fixture and is not used.
Conditional cell binding and conflict refusal are qualified on Scylla
2026.1.15-0.20261012.e56847478575, not assumed for every released build.

Only the copy-epoch-derived storage fence is new; native Namespace, binding,
intent and discovery fields remain null. Grants, UID allocation/retirement
evidence, source values and existing journal data are not rewritten. An exact
same-epoch shadow permits idempotent resume without changing cell write times.
A same-epoch shadow with all native authority/discovery fields still null can
refresh its legacy regular cells to the newly captured original. Preparation
captures the complete old target, rejects unknown target columns and compares
the key, copy fence and native-null fields. The UPDATE compares every old
regular cell with per-cell `fromJson` predicates, preserving null/empty text,
exact integer tokens and opaque authored values; it cannot recreate a vanished
target. Copy ownership and unreadied fields are not rewritten. The same
original/UID/window/generation/schema guards bracket refresh CAS.
Foreign shadows/epochs and post-capture changes are held. Interruption or a
post-CAS scope change preserves an unreadied shadow and the original authority,
not rollback or reset. A copied row still produces SOURCE_UNVERIFIED in native
UID verification. Native refresh tests cover every target regular cell,
large-integer and null/empty conflicts, before/after scope drift, lost
acknowledgement, disappeared targets, unknown target columns and independent
actors observing an identical completed refresh without changing write times.
Authority adoption, full conversion, coherent census,
window orchestration and CDC/public activation remain incomplete. New-table CDC
copy entries must be excluded by the eventual verified activation protocol.
Private retained-copy traversal now reuses family 16's one-row physical token
pages and shared maintenance CAS cursors. Its <=2s root schedules 64 shards,
persisting a full source key before a later copy turn. The closed checkpoint
binds the exact handoff digest, keyspace, generation/coverage and shard.
Copy/refresh must use that same handoff; original/UID/window/generation/schema
guards bracket source-work consumption. Failed copies retain pending work;
an acknowledged or acknowledgement-lost completed cursor CAS can resume
without rewriting a copied row. Held sources do not prevent scheduling other
shards, and invalid paging state restarts bounded discovery.
Exhausted lanes rescan after one minute, while a changed handoff restarts
scheduling and invalidates old-window lane progress. Neither scheduling,
exhaustion nor a consumed source is positive census, drain or cutover evidence.
The existing native projection maintenance hook now invokes a separately
persisted round-robin copy/identity/lifecycle/claims slot only under the closed COPY
handoff. Its one-second share remains inside the existing two-second projection
lane and shared ten-second composed turn. Scheduling advances before work;
interruption, held source evidence and scheduling acknowledgement loss retain
lane candidates without monopolizing the scheduler. Full window/generation/
schema guards bracket schedule CAS. Missing handoffs do not initialize a
scheduler; changed handoffs restart its slot without consuming old-window work.
This does not supply window orchestration, writer/CDC drain or serving proof.
Public legacy ProductVariant create/update and both delete facades now acquire
shared <=2s backend admission before checking the retained COPY handoff.
A present valid record refuses new authoring before catalog fencing or source
preparation; malformed/future records and failed reads hold rather than imply
absence. Missing handoffs preserve legacy CRUD. This is ingress exclusion only:
already-admitted writes, private recovery, domain writers and CDC still require
coordinated exclusion/drain before the handoff can be treated as quiescent.
The same strict private control now admits an ingress-only `QUIESCING` phase.
It retains canonical keyspace/generation/coverage/epoch and source/target schema
identities, but requires zero quiescence/drain timestamps and an empty drain
digest. Legacy ingress remains held; copy-window reads and guards refuse this
phase before source preparation or copy/identity/lifecycle/claim cursor initialization.
Only `COPYING` accepts the existing closed writer-stop/drain evidence and permits
retained work. A phase change invalidates captured copy permission through the
exact raw-handoff guard. No phase is automatically created, no drain proof is
inferred, and the coordinating writer/domain/CDC exclusion remains unfinished.
Explicit barrier establishment now uses the existing conditional maintenance
cursor insertion under shared <=2s admission. The requested strict `QUIESCING`
record must bind the current VERIFYING generation/coverage and exact source/
target IDs/schema versions. Generation/schema/absent-handoff guards bracket CAS;
post-CAS exact control guards detect drift without removing an accepted barrier.
Existing same-operation semantic records, even with different JSON whitespace,
are requalified without rewriting their original bytes/write times. Foreign,
malformed or already-advanced handoffs remain protected. Interrupted and lost
responses retain any accepted barrier for independent retry. This is explicit
ingress establishment, not drain attestation or automatic conversion.
Namespace and Repository authored metadata updates apply retained write
admission before proceeding and again immediately before authority CAS.
Both QUIESCING and COPYING hold new updates; malformed or future control is
repair-required. The shared Repository authority helper also gates Namespace
mapping publication requiring an authority rewrite; already-committed matching
mapping recognition remains read-only. No recovery-admission bypass is added.
Collection authoring remains available, as do ordinary domain updates without
a retained handoff. This covers authored authority boundaries, not all domain
creation, lifecycle, projection or recovery writes, issued-CAS revocation or a
coherent domain census.
Committed Repository Namespace projection moves apply recovery admission after
their pre-write hooks, before destination INSERT and stale-source DELETE.
COPY/future control holds remaining projections while preserving accepted
authority, including a destination insert already committed before cleanup
refusal. The genuine post-authority repair error retains catalogue ownership.
Independent QUIESCING projection recovery completes visibility without rewriting
authority or certifying repair of the protected generic owner. Absent-handoff
Namespace moves and ordinary Repository version/envelope behavior remain intact.
Other creation/publication/repair writers, atomic ownership revocation and
coherent drain remain separate obligations.
Namespace deletion marking also uses retained write admission before its
catalogue reservation and at the shared lifecycle authority CAS. The direct
marking entry and UpdateNamespace deletion-timestamp/intent dispatch share the
late boundary; QUIESCING/COPYING and future control preserve complete Namespace
authority. Absent-handoff marking remains ordinary. Final removal, cleanup
recovery and complete domain exclusion are separate obligations.
New Namespace and Repository creation applies write admission at entry and at
the initial authority CAS. Active-Namespace Repository creation checks before
its Namespace reservation, including direct adapter entry; the existing
absent-Namespace path is also held. Late refusal conditionally compensates the
attempt's newly owned name/path without deleting pre-owned reservations.
An explicit private Repository refusal distinguishes an unissued authority CAS
with successful path compensation from uncertain publication or compensation
failure. The former releases its admitted Namespace reservation even when the
control is future-format repair-required; the latter retains the repair fence.
The generic reservation executor recognizes only the exact proved refusal,
not a nested refusal wrapped by a real compensation failure.
The shared Repository Namespace-reservation CAS now checks retained write
admission on every arbitration attempt after its pre-write boundary. Late
QUIESCING and future control preserve the complete watched Namespace authority,
including Repository epoch/pending cells; no reservation is acquired or needs
compensation at this boundary. Already-admitted release remains ordinary.
Absent-handoff creation, full envelopes, lifecycle coordination and Namespace
CDC remain ordinary. Already-issued CAS, admitted follow-on publication,
mapping/cleanup/recovery writes and coherent domain drain remain separate scope.
Admitted Namespace creation now checks recovery admission after its positive
stage hooks and before catalogue-fence initialization, listing insert and
watch_committed promotion. A valid QUIESCING barrier permits completion of the
already-inserted false-marker authority; COPY/future control refuses publication
and invokes existing negative creation compensation for owned authority/name/
listing. The staged row remains hidden from API/bootstrap reads, so no accepted
Namespace is rolled back. Previously initialized empty catalogue state is
preserved, and a refusal before initialization does not mint it. Initial entry/
authority write admission still excludes new creation during QUIESCING.
Generic initialization outside this typed creation path, other publication/
recovery writers and coherent drain remain separate obligations.
Shared forward and reverse Repository mapping reservation adapters recheck
retained recovery admission after their pre-write hooks and before conditional
inserts. COPY and future control preserve missing/pre-existing mapping cells.
An exact existing reservation returns read-only before admission, without
rewriting nullable row fields or their write times; this remains usable under
QUIESCING, COPY and future control. QUIESCING reservation recovery remains
available, and ordinary absent-handoff paths retain their existing conditional
claim/compensation semantics. The shared reverse retarget CAS also checks
recovery admission after its pre-write hook. Actual interrupted rename recovery
with committed Repository authority and old reverse mapping remains held under
COPY/future control without clearing either forward path or rewriting authority.
QUIESCING resumes its existing conditional saga, while a reverse mapping already
at the target remains read-only. These are reservation/retarget-CAS guards, not
new mapping ingress exclusion during QUIESCING, complete private/domain census
or cutover authorization.
Public Namespace mapping creation now classifies a nonmatching forward
reservation at its pre-CAS admission boundary. Exact current reverse ownership
or a Repository authority row at the requested path admits recovery; absent or
different ownership uses retained write admission instead. QUIESCING therefore
holds a new unowned first reservation, including a barrier captured after entry.
An exact existing forward reservation returns read-only before that admission
and permits admitted reverse completion. Reverse-owned and Repository-backed
missing mappings recover during QUIESCING, while COPY/future control holds any
required insert. Complete matching retries preserve mapping write times under
QUIESCING/COPY/future control. Ordinary absent-handoff new mapping creation
remains available. These are current point observations, not atomic ownership
revocation or coherent drain certification.
Orphan mapping moves and Repository mapping saga target reservations now share
the same scoped path admission. Early and captured late QUIESCING refuse a new
unowned target before its conditional insert, including an authoritative rename
that would otherwise acquire and compensate a target after authority refusal.
Owned matching target reservations remain read-only. A Repository authority row
already at the target permits missing target projection repair during QUIESCING,
then ordinary admitted reverse retarget and old-path cleanup without rewriting
committed authority. COPY/future control holds required target insertion and
preserves full authority/mapping state. Absent-handoff rename and exact settled
target retries remain ordinary. Other authored publication/recovery writers,
issued-CAS revocation and coherent drain remain separate scope.
Positive forward mapping deletion and old-path cleanup now check recovery
admission after their pre-write boundary and before the shared conditional CAS.
An already-absent path returns read-only before admission. Actual post-retarget
rename cleanup remains held under COPY/future control with committed authority,
current reverse mapping and both forward paths preserved; QUIESCING resumes it.
Existing negative target-reservation compensation uses the same conditional
delete body without the positive-cleanup admission gate, retaining refused
creation compensation and foreign-UID protection. Positive reverse mapping
deletion applies the same recovery admission after its pre-write hook, with
already-absent rows returning read-only before admission. Failed Repository
creation conditionally releases only its newly-created reverse reservation
through the existing compensation path, including under COPY; replacement
namespace/name ownership remains protected. These guards do not fence every
direct cleanup writer or all new QUIESCING domain ingress.
Repository rollback removal and guarded completion now check retained recovery
admission before catalogue reservation, before direct cleanup and at the
respective authoritative delete boundaries. COPY/future control observed before
cleanup preserves full authority/mapping/projection state without acquiring a
new catalogue reservation; late pre-cleanup refusal releases an admitted one.
QUIESCING and absent-handoff behavior remain ordinary. Rollback authority
refusal after projection cleanup restores those projections. Completion
authority refusal after cleanup preserves the authoritative row and retains
its catalogue repair fence when COPY prevents safe visibility restoration.
No issued-CAS revocation, atomic cross-partition removal, automatic repair of
unqualified generic pending owners or coherent drain certification is implied.
Namespace rollback and versioned foreground removal check recovery admission
after their public pre-reservation boundary and after child discovery immediately
before the authoritative delete CAS. Early COPY/future control preserves complete
Namespace authority, name/bucket indexes and private catalogue fence. A captured
late pre-reservation refusal leaves that fence unchanged; a late authority
refusal preserves authority/indexes and releases its admitted catalogue owner.
An exact private Namespace removal refusal proves no authority/index write was
issued, allowing the existing executor to release under future-format control.
A genuine repair-required wrapper around that refusal does not authorize release.
QUIESCING preserves existing empty-child removal without weakening native child
discovery, Repository emptiness, version or finalizer checks. Negative creation
compensation is unchanged.
Shared post-authority Namespace index cleanup also checks recovery admission
after its listing and name pre-write hooks, immediately before each delete.
The same helper serves ordinary removal and Namespace CDC deletion readiness.
COPY/future control holds remaining indexes without undoing committed authority
or listing deletion; the genuine post-commit repair error retains the catalogue
owner. Native checks preserve partial visibility under early COPY/future and
captured late future control, with independent QUIESCING CDC cleanup restoring
deletion readiness. Visibility recovery does not certify an unqualified generic
catalogue owner: its private pending fence remains protected. Negative Namespace
creation compensation retains its separate conditional name release under COPY.
Other CDC/repair writers, issued-CAS revocation, atomic cross-partition removal
and a coherent global drain remain separate obligations.
New Namespace-owned Variant reservations use write admission before missing
Namespace-fence initialization and immediately before the new-owner CAS.
Both QUIESCING and COPYING refuse new work; malformed control remains a repair
hold. Existing-owner same-operation retries remain read-only, and competing
requests retain their ordinary ownership conflict. The existing composed
maintenance worker, not another clock recovery path, settles admitted preparing
and acquired coordinating creation under a real generation/schema-bound
QUIESCING barrier. Closed-owner permissions and missing-fence absence remain
protected from new reservations. COPY traversal remains absent. These cases
do not establish a coherent private/domain/CDC census or automatic phase transition.
Legacy Variant insert/update/retirement now recheck handoff admission before
authoritative preparation and inside the source CAS callback. Writers admitted
before the barrier stop when it is observed at either delayed boundary.
Negative creation compensation remains allowed, while held update/retirement
retains the legacy name locator; completed projection repair is unchanged.
Other Kinds are unaffected. These cross-partition checks cannot revoke
already-issued CAS or prove complete writer/private-repair/domain/CDC drain.
The shared `RecoverTranslationTargetWrite` loop now checks each nonstable
Variant target against the retained handoff. `COPYING` holds before source
recovery dispatch; malformed control remains repair-required. `QUIESCING`
allows existing work to settle, while absent handoffs preserve ordinary recovery.
Stable target no-ops and other Kinds do not consult the Variant barrier.
Native source-less creation recovery confirms no pending-target consumption or
UID cancellation/retirement receipt under COPY, followed by successful QUIESCING
settlement. This is root-entry exclusion, not revocation of already-admitted
recovery, closure of cross-partition races or a complete private-writer drain proof.
The generic `recoverTranslationTargetMutation` loop now applies the same phase
check to nonidle Variant clocks before revoking their owner. COPY preserves
epoch/owner/coverage and source identity; malformed records hold. QUIESCING
permits the existing conditional source cancellation and clock release.
The real two-actor paused-CAS test confirms that a successfully revoked writer
still fails its old source CAS after the handoff is removed by the fixture;
the handoff read is not the only rejection mechanism. Idle clocks and other
Kinds retain ordinary behavior. This supplies phase-scoped per-clock recovery,
not coherent drain certification or cutover.
Generic source-clock reservation now applies COPY-only retained admission for
Variant mutations before clock initialization, on every arbitration retry and
again at the idle-clock grant boundary. A closed COPY preserves absent clocks
and existing epoch/owner/coverage; malformed control remains repair-required.
QUIESCING settlement, ordinary other-Kind grants and absent-handoff behavior
are unchanged. The actual shared reserve/release fixture reproduced admission
under COPY, and verifies late COPY/future control installed at the pre-grant
fault boundary cannot mint ownership. This is point-scoped grant exclusion,
not revocation of issued grants or complete coordinating writer/domain drain.
The specialized Namespace-owned source-clock adapter now checks the same
retained recovery admission before preparation and inside its captured grant
closure. A late COPY/future record cannot acquire the saved permission.
The native owned-source fixture proves exact pending source/Namespace owner/
clock preservation, followed by QUIESCING resumption and independent matching
grant retry. This closes that separate grant path, not the complete coordinating
writer/domain drain.
Native initial-source insertion and UID allocation, shared authored-source
publication (including specialized authored claim variants), status,
termination and retirement now check retained recovery admission immediately
before their respective authority CAS. Captured callbacks observing COPY or
future control cannot publish or allocate an initial UID. Pending source and
claim ownership are preserved; QUIESCING resumes publication under the existing
identity/version/fence conditions. The isolated native fixtures exercise
creation, authored update, status, termination and retirement, including two
captured competing authors and protected-envelope preservation.
This is point-scoped publication exclusion, not revocation of CAS already past
the check or a complete private reservation/recovery/domain/CDC drain proof.
The common native source-token CAS also applies retained admission when
granting a pending bucket. It covers direct, Namespace-owned and relation-bound
source reservations; unchanged pending retries remain read-only.
Actual captured direct and owned reservations hold
under COPY/future control with unchanged source and Namespace ownership.
QUIESCING resumes the saved permission; a second actor recognizes the accepted
token instead of minting another. This is pending-source grant exclusion, not
complete private revocation/recovery, relation/domain writer exclusion or drain
certification.
Native `publishProductVariantUIDRetirement` also checks retained recovery
admission before receipt bootstrap and before its retirement CAS. COPY/future
control cannot create an absent receipt, flip a live receipt or rewrite an
already-retired retirement cell. Actual isolated fixtures compare receipt
state and write times before QUIESCING resumption and independent retry;
retained source and UID locators remain intact. The shared generic Translation
preparation helper and failed-creation rollback policy are unchanged.
This is native retirement publication exclusion, not a complete UID census,
private-recovery drain or authority-adoption certificate.
The native token CAS now also checks admission for nil-bucket unstarted
revocation, and the shared source settlement CAS checks it before clearing
mutation intent/pending work and replacing its fence. COPY/future control
preserves both idle and null-token sources and committed/abandoned pending
settlement. QUIESCING permits captured writes to resume under existing exact
source predicates. The isolated native fixtures retain complete source envelopes
through holds and verify conditional revocation/settlement afterward.
No-op already-closed reads and generic failed-creation rollback policy are
unchanged. This still does not close every private recovery/domain writer or
certify a coherent drain.
The distinct prepared-parent-attachment CAS now checks retained admission after
the existing `publish-variant-attachment-source` hook, covering plain and
option/combination attachment paths. The source-less initial cancellation seal
also checks before its source insert. Real captured fixtures refuse COPY/future
control without changing the source, binding or name ownership; QUIESCING
allows the existing attachment or cancellation protocol to resume.
This extends point-scoped publication exclusion; it does not establish a
complete private repair/domain/CDC drain.
The shared `compareProductVariantSourceDiscovery` CAS now rechecks retained
admission after its existing fault injection and caller ownership guard,
immediately before the discovery update. This holds live/retired view repair
and Namespace-owned committed discovery writes under COPY/future control.
Physical-row fixtures preserve envelope and bucket values through holds,
then resume the captured predicate and independent retry under QUIESCING.
Already-matched read-only no-ops remain unchanged. Retained staging uses its
separate copy adapter; this native repair check does not authorize conversion
or certify complete private repair/domain/CDC drain.
The common native name/SKU claim release path checks retained admission before
its conditional delete, and `closeProductVariantLiveClaim` checks before
publishing retained owned-claim closure. COPY/future control preserves exact
owner identity, birth, operation, fence and discovery bucket. QUIESCING permits
existing retirement, aborted-SKU and canceled-initial recovery, including
Namespace-owned retirement and independent lost-response retry.
Already-closed claim reads remain no-ops; this does not gate all claim grants
or ownership marking by itself, prove a coherent claim census or certify complete
drain.
Native name/SKU insert and ownership-marking CAS now check retained admission,
with ownership checked after its existing `own-variant-claim` hook.
The shared reservation mechanism accepts an internal admission callback:
ordinary native callers use retained recovery admission, while the retained
staging adapter passes its captured copy-window/identity/lifecycle/domain/table
proof. That proof is checked immediately before insertion as well as around
the staging turn. COPY/future control excludes native grants without preventing
qualified retained staging; neither path bypasses its phase-specific evidence.
Actual staging tests cover provisional ownership, partial work, lost responses,
collisions and excluded native grants. QUIESCING permits native resumption.
Retained SKU replacement and unstarted revocation coverage follows below;
this does not close every claim/domain writer or certify full drain/activation.
The native retained-SKU CAS checks admission before replacing the previous
negative permission with a new owned grant or closed cancellation.
`CloseProductVariantUnstartedSKUClaim` checks before inserting an absent-slot
closed permission. COPY/future control preserves the old identity, operation,
fence and bucket or keeps the slot absent. QUIESCING resumes the existing
conditional protocol; actual isolated grant/cancellation/absent-slot fixtures
verify preservation and independent completion retry. Full Namespace SKU
grant, abort, retained-slot and late-grant races remain passing.
Dedicated retained-copy staging is unaffected. Combination coverage follows;
other private/domain writers still require exclusion, and these point checks
do not revoke issued CAS or certify a coherent drain.
Native combination reservations, absent-slot closure, retained-slot
grant/cancellation, Namespace-owned closure and shared release now check
retained recovery admission immediately before their CAS. Existing
`close-owned-variant-retained-combination` and `close-owned-variant-combination`
hooks run before admission. COPY/future control preserves canonical bytes,
exact identity/birth/operation/fence/bucket or absence; QUIESCING resumes the
saved predicate and exact retry. Isolated native fixtures exercise all seven
effects, including actual Namespace-owned closure. Missing, foreign and
already-closed shared release no-ops remain read-only.
Normal/Translation-arbitrated source combination and attachment flows remain
usable. Dedicated retained-copy staging does not call these native primitives.
This supplies point-scoped combination exclusion, not revocation of issued
CAS, full other private/domain writer drain, coherent census or activation.
`compareProductVariantRelationHead` checks retained recovery admission after
same-head no-op handling and protected-row qualification, immediately before
its insert/update CAS. COPY/future control preserves absence or exact
epoch/phase/count/operation/intent/version/coverage/pending ownership.
Isolated bootstrap, coverage, reservation, settlement and unstarted revocation
fixtures verify holds followed by QUIESCING resumption and independent retry.
Existing relation and parent status/authored/removal/termination recovery
remains usable; already-matched heads return without a write.
This is relation-head write exclusion, not revocation of issued CAS, complete
domain drain, coherent census or native/public activation.
New cooperating parent authored/status/termination/removal operations now
check retained write admission before preparing source identity or ownership.
The shared relation-head CAS also uses write admission when transitioning
from a quiet head into a new parent operation; pending-owner continuation
still uses recovery admission and matched-head retries return without a write.
Real generation/schema-bound QUIESCING fixtures establish the barrier after
preparation but before ownership CAS, then refuse fresh preparation as well.
Complete quiet-parent source/head snapshots remain unchanged, while a second
actor recovers an admitted owner after publication was interrupted.
Products without a Variant relation head preserve ordinary status behavior.
These admissions are not atomic cross-partition revocation or global census.
Native cooperating Product authored/status/termination/removal publication
checks retained recovery admission before its source CAS. Removal checks before
shared Product UID retirement preparation and again before source retirement,
without weakening its positive blocker qualification.
Actual captured fixtures preserve the complete Product row, relation head and
UID receipt under COPY/future control, then publish under QUIESCING. A second
captured actor cannot republish the old version. Existing ordinary native
parent lifecycle/publication and recovery remains usable.
Generic unrelated Product operations are unchanged. This does not fence every
parent cleanup/UID effect, revoke issued CAS, certify complete private/domain
drain or coherent census, or activate native/public facades.
Committed cooperating parent removal now checks retained recovery admission
before shared Product UID receipt preparation and again before permanent UID
retirement. Actual isolated absent/live/already-retired fixtures reproduced
receipt creation, retirement and retirement-cell rewriting despite rejected
head settlement. COPY/future control preserves full receipt identity and write
time plus the pending relation head; QUIESCING resumes UID retirement and head
closure, and an independent captured retry recognizes the closed head.
Generic unrelated Product retirement is unchanged. These are point-scoped
helper admissions, not revocation of issued writes or complete parent/domain
drain certification.
Cooperating parent owner-reference metadata now checks retained recovery
admission immediately before each shared index CAS. Missing, older and nullable
derived rows remain unchanged under COPY/future control; QUIESCING restores
metadata without regressing newer rows or rewriting matched retries.
Private parent clock settlement checks before its initializing read and shared
recovery/cancellation dispatch. Actual interrupted status fixtures cover owned
aborted/committed, idle-abort and absent-clock states, preserving full Product
source and clock ownership/coverage under COPY. Shared clock recovery also holds
nonidle Product mutations carrying a cooperating parent operation; generic
unrelated Product recovery is unchanged. QUIESCING permits existing source
revocation and head closure, and the captured old publication stays fenced.
Removal recovery separately checks before receipt preparation ahead of clock
closure, preserving an absent receipt instead of bootstrapping it during COPY.
These are scoped turn/point admissions, not revocation of work already past a
check or complete parent/domain/CDC drain certification.
Shared source-clock reservation now applies the same per-turn and pre-grant
admission to Product mutations carrying the existing cooperating parent
operation. Actual prepared authored-update fixtures reproduced idle grants,
absent-clock initialization/grant and late COPY installed at the pre-grant hook.
COPY/future control preserves the full Product source and clock epoch/owner/
coverage/write times; QUIESCING completes the captured publication and head
closure, and an independent old callback cannot republish its source version.
Unrelated generic Product reservations remain unchanged. These checks are
scoped grant exclusions, not revocation of already-issued CAS or complete
parent ingress/domain/CDC drain certification.
Shared `CleanupRetiredTargetRows` now applies retained recovery admission to
Variant rows and to physical Product sources whose frozen Namespace UID and
Product UID identify a cooperating relation head. Checks precede retirement
qualification, UID insert/update, target-head settlement and physical source
DELETE. The repair store carries its configured keyspace so control decoding
uses the real session identity, rather than an empty synthetic backend.
Isolated retired legacy Variant and actually retired cooperating parent fixtures
preserve source, UID identity/write times and frozen parent authority under
COPY/future control; QUIESCING permits reclamation without deleting the closed
parent record. Missing/live/already-retired UID states are covered; live receipts
retain their required Namespace/birth identity. Existing generic creation
compensation, delayed Product/repair retirement and every-Kind retired reads pass.
Unrelated generic Product and other-Kind cleanup is unchanged. This is scoped
physical-cleanup exclusion, not revocation of issued writes or complete domain/
private-repair/CDC drain or native/public activation.
`FreezeProductVariantNamespaceMutation` now checks retained recovery admission
after existing matched-permission no-op/source qualification and before the
owner CAS. `AdvanceProductVariantNamespaceOperation` checks before its
PREPARING-to-COORDINATING CAS. Actual saved-owner fixtures reproduced mutation
permission minting and phase handoff during COPY. COPY/future control preserves
full ownership bytes, epoch/pending and write time; QUIESCING resumes each exact
transition, and independent retry does not rewrite accepted permission.
`ReserveProductVariantNamespaceOperation` also checks before missing fence
initialization and its new-owner CAS, preserving matched accepted read-only
returns. `FreezeProductVariantNamespaceSourceClock` checks before its potentially
initializing clock read and again before descriptor CAS;
`FreezeProductVariantNamespaceTarget` checks before target-descriptor CAS.
`FreezeProductVariantNamespaceTargetWrite` also checks before persisting its
intended target token, source proof and generation into ownership.
Five additional actual fixtures reproduced idle/missing owner grants,
idle/missing-clock descriptor freezing and target descriptor freezing during
COPY. COPY/future control preserves absent/existing owner and clock rows,
complete owner bytes, epoch/pending and cell write times. QUIESCING resumes each
transition and independent retry does not rewrite accepted material.
An actual saved target-write fixture also reproduced descriptor mutation during
COPY and now preserves ownership. Already-accepted grants and mutation/clock/
target/intended-write permissions retain read-only retries under COPY/future
control without changing ownership or clock cells.
Recovery checks retained admission before PREPARING-to-RECOVERING ownership
claim and final owner/pending release. Actual preparing and already-sealed
source fixtures reproduced COPY ownership writes; both now preserve full
owner/clock/source cells under COPY/future control. QUIESCING resumes recovery,
while an already-closed owner's public retry remains read-only under either
control state.
Namespace target preparation checks before `prepareTranslationTargetPendingToken`;
its captured grant checks after the existing pre-grant hook and before head
CAS. Actual direct/captured fixtures reproduced pending-record preparation and
target-head publication during COPY. COPY/future control preserves target,
pending record, clock and owner state/write times; QUIESCING resumes the grant
and independent retries preserve the accepted target identity.
Started Namespace target abort also checks admission after its pre-write hook
and before head CAS. Pending closure checks before closed-seal insertion and
open-record closure; discovery closure checks before index reservation and
after its pre-removal hook. Actual started-target, present/missing pending and
discovery fixtures reproduced COPY writes and now preserve target, pending,
clock, owner and discovery material under COPY/future control. QUIESCING
resumes closure, and already-closed target/pending retries remain read-only
under either control state. These checks do not revoke issued cleanup writes.
Committed Namespace target publication checks retained admission after
`publish-owned-status-target` and before either material or token-only head
CAS. Actual status and initial-creation recovery fixtures install COPY/future
control at that boundary and preserve target, pending, owner and clock cells.
Owned-clock closure checks before release CAS, including after the creation
clock hook. Its initial and failed-CAS rereads use an initializer-only admission
callback so missing/all-null clock bootstrap is held without blocking an
already-closed read-only retry. Generic clock readers use the unchanged
nil-callback loader. Actual owned/missing-clock fixtures preserve clock state
or absence under COPY/future control; QUIESCING resumes ordinary conditional
settlement. These checks do not certify global drain or revoke issued CAS.
Private committed-creation UID publication also checks retained admission
after `publish-owned-variant-initial-uid`, before live receipt initialization.
An actual recovery fixture reproduced late COPY receipt insertion; COPY/future
control now preserves absence plus target/pending/clock/owner material and cell
write times. QUIESCING resumes publication and lost-acknowledgement replay,
while existing foreign/retired receipt and missing accepted-source checks
remain in force. Generic Translation receipt preparation is unchanged;
this boundary hold neither revokes issued CAS nor certifies a global census.
The private Namespace-owned Repository membership writer checks retained
admission before every conditional marker/member batch. Actual committed
creation, attachment and retirement recovery fixtures reproduced late COPY
publication/removal. COPY/future control now preserves marker/member cells and
write times plus target/pending/clock/owner state. QUIESCING resumes the same
conditional batch and lost-acknowledgement replay. No-Repository and superseded
marker read-only returns remain unchanged; ordinary catalog membership writers
are unaffected. This point-scoped batch exclusion is not issued-work revocation
or a complete domain/CDC drain.
Namespace-owned Variant dependent writes similarly use an admission callback
before every conditional marker/edge batch, including live publication,
retired cleanup and material repair during bounded verification. The shared
projection writer's existing entry point delegates with a nil callback for
ordinary Translation callers. Actual parent-dependent, outgoing-owner,
initial-owner and retired-owner recovery fixtures reproduced late COPY writes;
COPY/future control now preserves marker/edge cells and write times plus
target/pending/clock/owner state. QUIESCING resumes existing bounded recovery,
acknowledgement-loss replay and two-actor verification repair. Superseded-marker
read-only returns are unchanged. This does not revoke issued batches or certify
complete domain/CDC drain.
The shared bounded owner progress CAS also checks retained admission after
its pre-write hook. Live incoming-owner publication/verification and retired
cleanup/verification checkpoints now hold if COPY/future control arrives at
that boundary. Actual live and retired recovery pages preserve saved owner
bytes, epoch/pending and write time while QUIESCING resumes existing bounded
progress and lost-acknowledgement replay. Completed-page read-only returns are
unchanged. This does not exclude all private/domain/CDC writers or certify a
coherent drain.
Other owner/freezing/domain writers and coherent drain certification remain
open; these are point-scoped grant/permission/phase exclusions, not revocation
of issued CAS or native/public activation.
The existing retained maintenance share now dispatches QUIESCING to a private
physical clock traversal instead of initializing COPY scheduling. Its fixed
one-row Murmur3 pages cover 64 shards of the shared mutation-clock table without
depending on Namespace resources. Namespace discovery persists before recovery;
strict checkpoints bind raw handoff digest, generation/coverage and clock table
identity/version alongside the existing source/target schema guards.
Only Variant recovery is admitted on every arbitration retry; unknown fields,
malformed clocks, pending other Kinds and specialized busy owners stay protected.
The shared recovery protocol is reused without initializing missing clock rows.
Window/generation/table guards bracket revocation and cancellation; exact quiet
epoch/owner/coverage guards bracket consumption. The anchor advances before
work, including across a lost scheduling response; held or timed-out lanes
cannot monopolize scheduling. Exhausted lanes rescan. The real composed-worker fixture verifies source-less creation
cancellation, independent lost-response retry without receipt rewrite, late
owner drift, protected foreign/future ownership and absent COPY lanes.
Each shard now carries versioned quiet-observation count/digest and scan-start
metadata. The rolling digest binds its predecessor, exact handoff, clock table
identity/version, shard, Namespace and observed quiet epoch/coverage. Count and
digest advance only in the existing guarded consumption CAS; lost responses
and independent retry cannot count accepted work twice. A recurring scan,
legacy pre-observation progress or rejected paging state starts fresh evidence.
Future observation versions and malformed/partial evidence remain repair holds.
The bounded record does not grow with Namespace count or create another table.
This progress is not a stationary global inventory, table-bound CDC drain,
phase transition, serving coverage or native authority adoption.
During valid QUIESCING, the existing Namespace maintenance share now uses
separate fixed-64-shard retained progress rather than its unbound ordinary
cursor. One-row Namespace-fence discovery persists UID selection before work,
including fences without a Namespace resource. Exact window, generation,
source/target schema and Namespace-fence ID/version guards bracket progress.
The existing owned recovery is reused; generic pending reservations, malformed
owners and future observations remain held. Quiet epoch/pending/owner snapshots
guard counted consumption and independent lost-response retry. The anchor
advances before work, so held lanes do not monopolize discovery. Namespace schema
drift restarts derived observations without changing fence authority. Ordinary
absent-handoff maintenance retains its existing cursor and recovery semantics.
This does not establish stationary domain census, revoke issued writes, create
another worker or automatically advance the retained handoff.
During QUIESCING, the existing parent-maintenance share now traverses the
physical relation-head table in fixed one-row token shards rather than its
pending-work view. Bounded per-shard checkpoints reuse retained scan timing,
count/digest and copy-window codecs; they bind the exact handoff, generation,
source/target schema and relation-table ID/version. Namespace/Product selectors
persist before existing conditional relation recovery, including quiet heads
without corresponding resources. Exact complete quiet-head records guard
consumption; malformed heads and unqualified pending markers remain held.
Scheduling advances before lane work, including lost responses. Independent
retries do not count accepted consumption twice. Invalid paging resets scan
observations and schema changes restart derived progress; future observations
remain protected. Actual interrupted parent publication settles through this
same physical traversal. COPY does not initialize or advance these checkpoints,
and absent-handoff parent maintenance retains its ordinary cursor.
This is interval-bound relation inventory, not stationary parent/domain/global
census, issued-write revocation, phase transition or native/public activation.
The existing legacy ProductVariant catalog CDC reader now enables the shared
`sourceReadProgress` callback. The minimum safe all-stream frontier, including
quiet windows, persists through `ResourceCDCProgress` with the current journal
epoch after eligible publication/source checkpointing. Existing materializer
lease fencing protects the durable write. Native tests observe initial quiet
progress and progress after create/update/delete from an independent datastore
actor, preserving ordinary event payloads. This is journal-epoch-bound source
read evidence, not a table-identity-bound drain receipt, writer exclusion,
copy-window transition or native CDC activation.
The Variant reader now also writes a separate private all-stream frontier
through the same lease-fenced progress store. Its bounded JSON position binds
version, source keyspace/table, table ID, Scylla schema version and journal epoch;
the stored update time is the sequencer's published read-through frontier.
Generic readiness keeps its original epoch-only position format. Captured
table/journal guards bracket publication under a two-second callback budget;
schema/epoch drift returns watch discontinuity without rebinding old evidence.
An independent native actor observes quiet and create/update/delete progress.
Actual source-table ALTER stops the reader while retaining the old schema-bound
position. This supplies point-qualifiable CDC evidence, not global writer drain,
a stationary census, automatic phase transition or native source activation.
The existing QUIESCING maintenance share now consumes this table-bound frontier
into one bounded retained CDC observation. The strict record binds its exact raw
handoff digest, generation/coverage, source table identity/version, current
journal epoch and published all-stream read-through time. Missing progress or
foreign source/journal identity stays non-ready; malformed/future frontier or
observation formats remain held. Full current window/schema/epoch qualification
and non-regressing published progress guard the cursor CAS. Accepted lost
responses survive independent read-only retry. Clock drain still advances when
CDC evidence is missing or held. This neither chooses a global drain cutoff nor
attests writer exclusion, coherent private/domain census or permission for COPY.
Native tests cover actual two-row paging and a terminal empty
page, missing/restored UID locators, independent actors, handoff replacement,
late handoff drift and before/after cursor acknowledgement loss.

Private retained name/SKU staging now composes exact copied-envelope and legacy
locator correspondence with an explicit live UID receipt, current Namespace
name/incarnation and active Namespace/Repository domain evidence. Before any
reservation, applicable target table identities/versions and bounded seven-column
types/key roles qualify the resource-sized native claim shape; unknown columns
remain held even when null. Every conditional reservation requalifies source,
locator, receipt, domain, handoff/generation and target-schema evidence.
The ordinary provisional claim owner derives its operation UUID from the copy
epoch, Namespace UID and full source key, retaining the copy fence. Name precedes
the optional nonempty raw SKU. Lost responses or later-key failure preserve
earlier reservations, and exact independent-actor retry does not rewrite them.
Foreign/closed/owned conflicts remain protected. Null/empty SKU never reserves an
empty key or deletes a retained locator; unknown/retired disposition and missing
domain/receipt evidence refuse before reservation. No source/UID/receipt
authority is changed, and no native assignment/census/serving permission is produced.
A fourth private automatic traversal now invokes staging after durable source-key
discovery. Exact provisional name/SKU ownership and captured source/locator/
receipt/domain/window/schema evidence bracket cursor consumption through a
read-only guard; the guard never repeats reservation. Failed staging or late
claim drift holds pending work. Lost cursor responses preserve accepted claims,
and independent retry retains write times. Explicitly retired sources instead
audit exact receipt/source evidence without reusable legacy locator ownership or
native claim reservations. Unknown disposition remains held.
Version-two scheduling appends slot three while preserving copy/identity/lifecycle
indices zero through two. Valid version-one positions upgrade on the next
guarded schedule CAS; invalid old positions remain refused.
Complete guarded conversion and ownership/scheduling remain prerequisites.

Retained UID/receipt and independent-primary verification now reads `SELECT JSON *`
from both originals and shadows. The original must contain exactly the declared
legacy columns; the shadow must contain that same envelope plus exactly the
declared native-only columns. Only those known native columns are removed from
the legacy comparison. Unknown cells, including nulls, cannot be silently
projected away to produce UID_MATCH. Existing nullable/opaque/integer matching
is preserved, and schema additions after the first captured comparison produce
SOURCE_UNVERIFIED rather than positive authority. Native tests cover original
and shadow unknown null/nonempty cells plus late schema drift across ordinary
UID, receipt and independent-primary families, without rewriting source values.
The shared allocation/receipt snapshot reader now uses full-row column metadata
and exactly mapped typed destinations, preserving null owner fields and the
existing snapshot/digest representation without an extra query. The seven-column
UID allocation and five-column receipt shapes reject undeclared columns even
when null. Retained copying receives a repair hold; direct owner verification
reports OWNER_INVALID, and a later column addition reports OWNER_CHANGED.
Native tests cover null/nonempty unknown allocation/receipt cells, late schema
drift and unchanged shadows, alongside missing locators and existing live/
retired owner qualification. Native identity-location and parent-status receipt
readers now reuse that same closed reader without extra queries or snapshot
representation changes. Unknown counterpart columns therefore invalidate
source qualification rather than producing a positive proof through selected
location/receipt fields. Native tests reproduce both bypass directions and
qualify null/nonempty unknown fields plus additions after the initial proof;
current-parent status, source retirement and global UID retirement remain
compatible. These are closed row-shape checks, not complete allocation ownership,
domain conversion or serving coverage.
Native allocation-header validation is now shared at snapshot read rather than
only in direct UID inventory. All four native fields must be absent for an
ordinary legacy locator, or present with nonzero Namespace UID, valid name and
canonical nonzero operation/fence UUIDs. Identity snapshots require the declared
name; source and retained-retirement metadata require matching frozen Namespace
incarnation. Projection source UID guards and final parent-read location checks
repeat this scope check without extra queries. A receipt cannot borrow an
otherwise well-formed foreign incarnation/name or partial allocation header.
New native tests reproduce those false receipt matches, cover late incarnation
drift, and exercise single/shared-parent read masking for foreign or partial
allocation while preserving legacy unowned locators. Previously captured copy
guards map newly invalid allocation metadata to conflict; fresh preparation
still returns a repair hold. Direct foreign allocation now fails source UID
qualification before positive source proof, yielding SOURCE_UNVERIFIED rather
than the later SOURCE_MISMATCH diagnostic. No ownership is repaired or invented.
Native current-parent frames now retain the complete allocation snapshot from
the existing forward source/location reads. Reverse verification compares that
same snapshot after rechecking source and receipt; birth/Namespace correspondence
alone cannot hide a changed valid operation/fence or legacy-to-owned transition.
The ordinary source-reader wrapper still returns the same source and performs
the same queries. Native tests reproduce formerly positive stale proofs for all
three transitions and qualify single/shared-page unknown outcomes, including a
changed allocation beside an independently qualified sibling. No schema, public
API, storage call or read-time write is added; complete conversion and serving
coverage remain separate.

Private retained identity correspondence is now separately prepared and
rechecked under <=2s shared admission. It requires an exact same-epoch
unreadied shadow, original/ordinary UID/window/generation/schema stability,
and complete legacy name plus nonempty raw SKU locator snapshots. Each locator
pins table ID/version, Namespace, key, UID and birth; unknown columns remain
held even when null. Source and copied-target checks bracket locator reads.
Verification rejects omitted/duplicate/foreign roles and normalized SKU keys
before storage, then repeats the complete captured proof across interruption.
No source, locator, claim, UID or journal value is written.
Native tests cover missing name/SKU rows, both locator owner/birth changes,
disappearance, source/UID/shadow/window/schema races, exact opaque SKU and
optional null/empty SKU without deleting old locators. A matching legacy lookup
is still derived correspondence, not exclusive accepted ownership, a native
grant or a census/cutover certificate. Independent source/domain coverage and
retained reservation/retirement conversion remain required before adoption.
The private `ProductVariantRetainedIdentityTraversal` lane now persists that
read-only audit through the same <=2s one-row token scheduler and closed
handoff-bound CAS checkpoints as copying, under a separate scope.
Discovery precedes a later candidate check; missing copies and held locators
preserve pending keys, without preventing other-shard scheduling.
Complete identity guards run before/after cursor CAS as well as around point
verification, so late locator/schema/source/shadow drift cannot silently
consume pending work. Before/after cursor acknowledgement loss resumes with
no native source writes. The audit cannot create a missing copy, adopt
ownership or substitute for complete census/serving proof. Production
coordination remains unimplemented; this adds no public maintenance command.

Private retained lifecycle correspondence separately requires explicit
`translation_retired`, ProductVariant kind and the catalog v1beta1 API version
on an exact copied source. The existing shared UID receipt must explicitly
match live/retired state, kind, UID, Namespace and birth. Its complete five-cell
envelope and table ID/version are captured; source/UID/shadow/window/generation/
schema guards bracket receipt reads and repeat across verification interruption.
Missing/null state, unknown fields or ambiguous owner metadata remain held,
including permanent UID markers with no Namespace/birth. No receipt is repaired,
retirement minted, claim released, deletion authorized or native authority adopted.
Native tests qualify live and retired correspondence, unchanged receipt write
times and shadows, missing/mismatched owner metadata, state disagreement,
disappearance and source/shadow/window/receipt-schema drift. Closed malformed
receipt rejection precedes storage reads. Lifecycle correspondence is not a
complete retirement/conversion, census or serving certificate.
The private `ProductVariantRetainedLifecycleTraversal` scope reuses the existing
<=2s one-row, 64-shard scheduler and exact-handoff CAS checkpoints for resumable
read-only auditing. Its callback requires lifecycle correspondence and repeats
complete receipt/source/shadow/window guards at cursor consumption. Missing
receipts preserve pending work; late receipt drift after successful point
verification cannot consume that key. Native tests exercise physical discovery,
fresh-actor consumption, held/restored receipts and before/after cursor
acknowledgement loss, with unchanged receipt write times and source values.
No production coordinator invokes this audit, and consumed keys do not certify
global retirement conversion, authority adoption or cutover.

The composed native maintenance entry point caps its context at ten seconds
while retaining the existing two-second Namespace, initial-claim, parent and
projection lanes. Its decorated entry point acquires shared API capacity and
applies a ten-second context before backend entry, preserving earlier caller
deadlines and returning overload without starting storage work. Once the
whole-turn context expires, later discovery does not
advance. Durable work/progress remains retained for another actor's fresh turn.

Memdb's guarded first-SKU UPDATE accepts exactly one declared `sku:<value>` and
no old keys, with source and optional Product-head reservation using the same
shape. Commit reads namespace/SKU availability and consumes shared exact SKU
preparation inside one exclusive write transaction before inserting authority,
updating owner/Translation projections and closing the source token. That
transaction provides reserve-before-publication atomicity without a separate
provisional claim table. Begin/head reservation alone does not reserve the SKU;
competing sources may both begin, but only one can commit the namespace slot.
The losing source remains unchanged and abortable, and abort cannot remove a
winner's claim. Only the successful commit publishes a journal event. This does
not expose unproved native orchestration.

Memdb combination publication uses private transactional claim authority keyed by
Namespace UID/Product UID/hash and per-Variant UID/birth assignment state.
Absent assignment state is unknown, not proof of non-assignment. Unclaimed
attachment records known non-assignment; complete/offered selections require a
declared claim before attachment. The guarded transaction consumes shared
preparation for claimed attachment, first complete assignment, known-unassigned
qualification and assigned replacement, with an optional first SKU on UPDATE.
It reads current Product/options/head and exact old ownership before atomically
publishing the new claim, source and assignment, releasing a superseded claim,
updating owner/Translation projections and closing the source. Begin reserves no
combination slot. Final removal verifies UID/birth/canonical claim ownership and
deletes that claim and assignment in the same transaction as authority.
Unknown assignment on a bound nonempty source blocks final removal rather than
stranding a claim. Foreign/corrupt ownership also retains authority; exceptional
authority recovery is not inferred from absence or arbitrary winner selection.
No separately committed provisional claims or routine projection repair are
needed for these memdb-only tables. Conflicts and aborts retain accepted content
and assigned claims; failed publication emits no journal event. This does not
establish distributed memdb availability or activate the public lifecycle.

## 5. Conditional write ordering and dependency fencing

Use a persistent Product relation head plus conditional claims as specified in
[data-model.md](../data-model.md). Existing namespace/repository fences and
Translation source/material fences still apply. Acquire these in one documented
order: namespace/repository protection, Product relation head, variant mutation
intent, then deterministically ordered claim keys/Translation target writes.
Do not wait while holding one lock for an earlier-order lock. Conflicts release
only proved pre-commit acquisitions or return resumable pending work.

1. Read the exact current identities/versions and reserve a conditional bounded
   operation intent. Serialize critical parent-dependent writers with the
   Product head `STABLE -> UPDATING` CAS. Record epoch, expected/next variant
   version and an authored-candidate digest, without retaining its body in the
   intent. Bind the exact source, classification, denormalized lookup fields,
   provenance and update metadata; exclude server-owned status/lifecycle fields.
   The initial digest uses SHA-256 with domain `product-variant-mutation-v1`.
   Do not depend on a request's process-local lock.
2. Verify active parent/namespace/repository and required evidence under that
   head. For attachment, reserve the blocking relation before exposing the
   child/owner reference; count pending reservations conservatively. Product
   deletion sees this pending blocker even before variant authority commits.
3. Reserve non-empty SKU/new complete combination before authored authority is
   committed. Claims use exact owner UID/operation and conditional ownership.
   Never publish first-assigned SKU and only then attempt reservation.
4. Persist the exact variant change by resource-version AND internal
   `write_fence` CAS, verifying its reserved candidate digest and that SKU/
   Product-reference lookup fields match the authored spec. Preserve source and
   Translation fences.
   Publish/repair thin indexes and owner projections idempotently; keep
   the operation pending and reads fail closed until required projections and
   evidence are coherent. The existing journal remains the observation source.
5. Commit relation-head counts/phase/evidence and mark intent complete. Release
   superseded complete-combination claims only after new authority/claims are
   safe; never release an assigned SKU except after final removal.

The sequence above covers attachment and other parent-dependent writes, not a
universal live-parent admission precondition. For a never-attached variant whose
parent is verified absent:

1. Apply namespace/repository, identity, local shape, SKU and static pricing
   checks. Reserve the variant's own fenced intent/name/UID and any non-empty
   SKU claim without acquiring or fabricating a nonexistent Product head.
2. Persist the admitted unresolved variant, Repository ownership and durable
   parent-name discovery/work. Do not invent a Product UID/owner, complete-option
   proof or positive readiness. Complete this admission normally; absence alone
   must not leave the Git receipt perpetually pending.
3. Variant bootstrap/relist and parent creation enqueue resolution. If the
   Product appeared during admission, the variant's initial reconcile also
   observes it. The eventual attachment uses steps 1-5 above, rechecking current
   UID/options, claims and termination; discovered conflicts remain explicit and
   non-ready without deleting or rewriting the admitted variant.

The unresolved branch also permits guarded updates and deletion of that
never-attached variant; a missing Product head must not strand finalization.
An already UID-bound variant never uses absence to discard ownership or rebind.

Parent option writes, termination and removal use the same head, including
Product writers touched outside the variant package. A positive status update
is conditional on parent identity/options/version and the stable fence observed;
fresh reads recheck evidence after parent-only changes. Termination cannot
begin with a confirmed live/pending blocking relation. Defensive legacy
terminating-parent fixtures still invalidate resolution without dropping their
blockers.

Recovery resumes the same operation, verifies actual authoritative UID/version
and either rolls forward or proves no commit occurred before releasing claims.
An ambiguous timeout is never proof of abort. Before changing epoch or unblocking
an abandoned operation, durably advance/close the variant intent/version so a
delayed holder cannot later succeed with its old CAS. Lost intent/coverage is
repair-required, not permission to guess. Never use an expired TTL as a fence.
Failure injection covers every pre/post step, including authoritative commit
followed by lost response and stale compensation against a replacement UID.

Concretely, the authoritative variant row carries an internal operation token.
Reservation and recovery change it conditionally; all subsequent protected
row writes require the exact token in addition to public resource version.
An abort closes/rotates this token before releasing the parent head, even
when no public version changed. A delayed worker must not be able to pass a
separate intent check and then commit with resource-version-only CAS.
Internal fence-only changes do not count as public lifecycle transitions.

The private native initial-source path qualifies exact name and optional SKU
owners before inserting headless authority with `IF NOT EXISTS`. Cancellation
also uses `IF NOT EXISTS` at the same frozen Namespace/name/UID/birth: it cannot
replace live authority. Its retained sparse seal has a fresh token and explicit
cancelled/invalidated Translation proof, but is not a public resource or ordinary
retirement/UID-tombstone evidence. Never remove this seal while a delayed creator
could still execute.

Owned/proved-abandoned initial-claim recovery requires a fresh matching seal,
including Namespace incarnation/name, matching closed source/proof token and
absence of published material or discovery markers. Source absence, live or
ordinary retired material, malformed proof and an unchanged old token retain
claims. Conditional deletion matches the exact UID/birth/operation/fence; a
replacement owner is retained. Replay and bounded inventory compensation of a
late original reservation reuse that proof; reacquiring a claim cannot overwrite
the sealed source key. These private primitives require caller-held domain and
Translation guards. Initial publication now conditionally reserves the retained
UID locator with frozen Namespace incarnation/name and exact creation operation/
fence, in addition to namespace/birth. An exact owned retry is valid; retained
legacy locators require verified conversion, partial ownership is repair-required
and foreign scope/operation is a conflict. Permanent UID retirement refuses new
allocation. Locator ownership survives successful publication and cancellation;
neither claim compensation nor ordinary generic projection repair may remove or
retarget it. Nullable additive columns do not assign ownership to retained rows.
This is not public creation/admission activation or complete UID-retirement
orchestration.

Source-less preparation now has durable Namespace ownership: private `CREATE`
records freeze Namespace incarnation, exact name/UID/birth, initial version,
operation and reservation/revocation nonces before any source or claim exists.
Version 15 encodes this narrower shape; formats 1–14 remain readable and older
readers refuse 15. Noninitial versions, prior source tokens, lower-version
encodings, attached permissions and coordinating handoff are refused. Existing
source keys, retained UID routes and permanent UID retirement refuse reservation
without retaining Namespace ownership. New preparation still requires active,
committed Namespace authority.

The existing mutation-freeze interface now also persists a source-less CREATE
candidate. Owner format 16 requires its exact identity/operation and bounded
candidate digest, with empty expected version, initial next version `1`, no
parent permission and no old/new claim transitions. Formats 1–15 remain
readable; older readers refuse 16 and downgrade/missing-permission shapes fail
closed. The shared intent codec can represent this preparation, but ordinary
existing-source reservation explicitly refuses CREATE. It is not a source
mutation or a public creation operation.

Freezing rereads the source key under the exact pending Namespace owner and
refuses any existing row, including a seal. Complete-old-owner CAS selects one
candidate; retries with the old preparation recover the stored permission but
cannot replace it. Recovery retains the frozen candidate while sealing the
initial key and closing ownership; captured freeze requests then conflict.
This adds neither coordinating CREATE permissions nor committed-creation
settlement.

Source-less preparation can subsequently freeze the existing idle source-clock
permission. Format 17 requires both the frozen candidate and exact clock
Namespace/epoch/coverage/revocation fields; formats 1–16 remain readable.
Missing fields, downgrade and coordinating shapes fail closed. The existing
preparation-source reader is shared with ordinary mutation/clock freezing:
CREATE requires raw source absence, while other mutation kinds retain their
exact source-incarnation/version/fence/intent checks. A source appearing between
candidate and clock freezing refuses the new permission.

Preparing recovery inserts/verifies the cancellation seal, then closes the
exact unstarted source-clock permission before Namespace closure. Replay uses
the same revocation epoch. A captured grant cannot apply after closure.
Another actor's actual clock grant remains intact and keeps Namespace ownership
held; sealing the initial source key is not permission to erase that grant.
Existing bounded maintenance also discovers and closes idle-clock preparation.
Coordinating clock grants and creation publication are not enabled.

Initial preparation can then freeze the existing Translation target permission.
Owner format 18 requires candidate, clock and target permissions; formats 1–17
remain readable. The target must use the canonical ProductVariant API/Kind and
exact Namespace incarnation/name. Its before-image is absent or STABLE without
material evidence. Existing material, substituted identity, missing permissions,
downgrade and coordinating shapes fail closed. Freezing rechecks the exact idle
clock epoch/coverage and raw source absence under the pending owner.

Abandonment seals the source, closes the exact unstarted target permission,
then the clock and Namespace owner. Actual delayed target and clock grants
cannot apply after closure. Another actor's target grant remains unchanged and
holds Namespace ownership; clock drift refuses target freezing and retains
recovery ownership. Bounded automatic Namespace traversal converges despite an
independent staged target returning its typed not-ready hold. This does not
grant a target write, coordinating CREATE or committed publication.

The existing target-write freeze interface can now persist an initial CREATE
write. Format 19 requires all preparation permissions and initial generation
`1`; formats 1–18 remain readable. Its intent has no previous UID or expected
version and is neither deleting, invalidating nor backfilling. Its exact source
proof contains the Namespace with no previous source identity. The freeze
rechecks source absence, idle clock and complete target before-image, and the
complete-old-owner CAS makes retry immutable. Invalid/substituted proof and
write intents refuse without granting publication.

Preparing recovery closes the exact pending record and retires its bounded
discovery after sealing the source and closing the target, but before clock
and Namespace release. Both absent and already staged pending records converge;
interruption retains RECOVERING ownership. Captured staging refuses after
closure. Cleanup requalifies the full immutable source seal and exact idle or
closed clock; it cannot clear a foreign clock owner.

Complete format 19 permissions also allow the existing coordinating handoff
CAS; formats 15–18 still refuse it. Retry recovers the exact stored operation
and captured handoffs cannot reopen closed ownership. Unpublished coordinating
CREATE reuses the same irreversible seal, target/pending/discovery and clock
closure path, including automatic discovery. A live source refuses cancellation
and remains intact with coordinating ownership held: this is abandonment
recovery, not committed creation settlement.

The existing clock and target grant interfaces can now acquire these frozen
initial permissions before source publication. Both require the exact retained
coordinating owner (epoch, pending count and full owner image) and raw source
absence. The creation clock encodes the same initial and Namespace operation
UUID, has no previous source identity and derives its next identity from the
frozen target token/digest. Strict decoding refuses missing/different initial
operations or fabricated previous sources. Generic clock cancellation/release
still refuses Namespace-owned work. The target grant requires that exact owned
clock and unchanged coverage, plus its frozen before-image and source proof.

Unpublished coordinating recovery seals the source before conditionally aborting
the exact started target or closing its unstarted permission. Pending and
discovery closure precede clock revocation and Namespace release. Actual
captured clock/target grants cannot apply after closure. Closing an acquired
clock advances coverage to its revocation epoch, never certifies material;
closing an unstarted clock preserves prior coverage. Foreign clock/target grants
remain unchanged and keep coordinating ownership held. The same bounded worker
handles started and unstarted abandonment automatically. This adds no format,
table, migration or public operation.

Private source publication now consumes the exact owned grants
instead of recursively reserving the already owned Translation clock. Before
returning a captured CAS it requalifies the complete coordinating owner and raw
source absence, frozen identity/birth/candidate digest, actual target content
digest and token, initial claims, exact owned clock/coverage and the exact open
target/pending record. Resource version/generation remain initial `1`.
Repository-bound candidates reuse the already-held Namespace catalog fence:
Repository update, rollback and final deletion all acquire that same fence.
Publication qualifies the frozen Repository UID in its exact active Namespace
before preparing and invoking the captured publisher. The candidate digest
pins Repository binding, and the callback captures its immutable value.
Source-less abandonment has no Repository projection to undo; its retained
Namespace ownership is the existing lifecycle blocker.

The captured frame copies mutable labels, annotations and finalizers and uses
the existing initial UID allocation and conditional source insert. Abandonment
still seals that immutable key first, so an actual delayed captured source CAS
cannot recreate it. Successful source publication preserves its frozen target
proof and remains under coordinating ownership; cancellation refuses live
authority rather than inventing committed creation settlement. No public
native creation activation is implied.

Initial owned publication also reuses the existing current-domain reader for
its frozen Namespace incarnation. It serially checks the UID-keyed Namespace
name, resource version, watch-commit metadata, status and deletion timestamp.
The same qualification runs before preparing the source frame and again at
captured-publisher invocation. Namespace mismatch, an explicitly uncommitted
Namespace, malformed status or deletion refuses before initial UID allocation
or source publication. No new domain authority, lookup table or public
interface is introduced. This is a publication prerequisite, not complete
domain correspondence or permission for final Namespace release; abandoned
creation still uses its separate irreversible-seal recovery.

Coordinating recovery can now revoke the exact accepted initial
source without interpreting it as an abandoned creation. It reuses the saved
source reader's complete Namespace owner/epoch/pending-image check, then requires
initial version/generation, unresolved headless status, no deletion/intent,
the original or fixed revocation fence, frozen candidate digest and exact
target token/content material. The retained UID allocation must already match
Namespace incarnation, birth, name, operation and initial fence. Qualification
is read-only and never recreates missing allocation authority. Initial name/SKU
claims retain their exact ownership and discovery requirements. The stored
source proof must be the exact canonical initial identity; cancellation flags
or other substituted proof state cannot be ignored while accepting live
creation material.

The existing protected full-row closure CAS pins authored material, metadata,
status, owners, finalizers and old source proof while changing only the write
fence. Interrupted closure retries and lost acknowledgements reuse the fixed
revocation token. Substituted candidate/target proof, foreign or partial UID
ownership, missing allocation and foreign claims refuse without revoking the
source.

Creation now reuses the existing committed target completion and exact
pending/discovery closure protocol after source revocation. This branch uses
the dedicated committed initial source qualification, not the existing-source
previous-image proof or mutation intent. The clock must match its exact owned
creation epoch, complete owner image and coverage, or a qualified committed
closure after source revocation. An unstarted idle grant, foreign owner or
preserved-coverage unstarted closure does not qualify initial target settlement.
Full target CAS publishes the actual accepted initial material with the retained
target revocation token. It cannot replace another target grant.

Interruption before target publication or after applied publication but before
pending closure replays safely. Exact completed material is idempotent; closed
pending work prevents captured staging, and the revocation token prevents
captured acquisition. Pending and discovery closure do not release clock or
Namespace ownership. Recovery still returns PROJECTION_NOT_READY until initial
claims and the remaining incoming/domain correspondence are settled.
Sparse cancellation rows continue through their independently validated
abandonment path rather than being mistaken for committed source authority.

After exact target/pending/discovery closure, coordinating creation requalifies
its committed source, complete Namespace owner, target material and owned clock
before marking initial name and nonempty SKU claims owned. This reuses the
existing owned-claim encoding and shared full-old-slot CAS. UID, birth,
operation, initial fence and discovery bucket remain identical. Unlike claim
reservation, ownership conversion never inserts a missing slot. Missing or
replaced claims between qualification and CAS stay missing or unchanged.
An interrupted/lost-acknowledgement name transition replays before the remaining
SKU transition; already owned exact claims are idempotent.
Committed discovery recovery now shares the existing attachment repair helper
and full-old-source/bucket CAS, using the dedicated initial source reader for
CREATE. Exact Namespace/global/parent-name buckets are derived from accepted
authority; an unresolved initial source has no Product-UID or pending bucket.
Missing/substituted discovery is repaired without changing any authored
resource field, version or source fence. The initial candidate/claim/full-owner
qualification repeats after the repair injection boundary, so changed accepted
material cannot authorize the captured repair. Interrupted and applied-but-lost
acknowledgement cases replay across instances. This restores base discovery
columns; it does not certify view build or complete retained-data correspondence.

Initial incoming owner publication now reuses the existing epoch-fenced
dependent writer/verifier and bounded owner-page progress. CREATE uses its
dedicated committed initial source qualification and must publish even a single
accepted owner reference; attachment's single-Product shortcut does not apply.
Each publication/verification page is bounded by the existing owner-dependent
page size. Larger sets persist the raw accepted owner-reference digest and
publication/verification offsets through the exact old Namespace owner,
epoch and pending-count CAS. A successful progress CAS forces an owner reload
before later work; clock ownership excludes this derived progress.

Formats 20/21 retain complete format 19 initial permissions and add the existing
owner-publication record, respectively without/with positive verification
progress. Readers preserve formats 1–19 and reject downgraded, missing,
wrong-phase, incomplete or inconsistent progress. A changed accepted owner set
cannot reuse an earlier digest. Failure before cursor advancement and applied
but lost acknowledgement replay publication and verification across datastore
instances. This projects accepted metadata; it does not add owner existence or
admission qualification, certify general retained-data coverage, or release
clock/Namespace ownership by itself. Public native activation is unchanged.

The existing private clock-close primitive now distinguishes committed initial
material from sparse cancellation. Its dedicated initial reader requalifies
the complete saved Namespace owner, frozen candidate/target proof, UID
allocation and claims. Accepted source authority must already carry its frozen
revocation fence, and the target must match completed accepted material.
Cancellation still uses its independently validated sparse seal, never an
initial live resource interpreted as cancellation.

The clock CAS pins the exact creation epoch, complete clock owner and original
coverage before setting both epoch and coverage to the frozen revocation epoch.
Interrupted closure leaves the grant; an applied-but-lost acknowledgement
replays across instances. A qualified revoked initial source can acknowledge
its completed clock or a distinct subsequently completed clock without
overwriting it. A foreign active owner and an unstarted-style closure retaining
old coverage refuse. Closed-clock replay permits the existing source/target/
claim/discovery/incoming recovery checks to continue; it certifies neither
current material coverage nor remaining domain correspondence.
Automatic creation recovery now completes its new-source domain
proof before invoking committed clock closure. The existing projection build
generation must be VERIFYING, with current synchronous schema identities and
host topology matching its captured values. This is a prerequisite, never
positive source correspondence or general retained-data coverage.

The existing forward verifier's actual thin-view checker is shared rather than
reimplemented. Initial settlement checks the exact Namespace/global/parent-name
keys, expected base discovery, owned name/nonempty-SKU claims, positive live UID
authority, exact closed pending permission and completed target. Recovery
publishes the live UID receipt through the existing insert-only primitive after
source revocation and target completion. It rechecks exact Namespace/birth and
live state; matching acknowledgement replays, while foreign and retired
receipts survive unchanged. Native initial checks qualify positive receipts
against the immutable initial allocation, not the legacy source table.
Positive receipts additionally require the matching existing live native
primary. Missing accepted authority is repair-required: initial reservation
cannot recreate it or reinterpret it as permission for a cancellation seal.
Incoming verification rechecks the
accepted owner-set digest and complete persisted page offsets; small owner
sets receive bounded actual dependent verification. The complete saved owner,
initial UID allocation, candidate/target proof and source row are requalified
around those reads. Changed source or Namespace/Repository domain facts refuse.

Repository-bound accepted creation reuses the existing Namespace-epoch-fenced
membership writer and verifier before release. It publishes the actual child
entry under its retained live marker; interrupted publication and lost
acknowledgement replay. A newer/retired marker cannot be overwritten by the
old creation. Final domain proof checks exact membership and retained Repository
facts alongside Namespace facts. Repository rollback is blocked by Namespace
ownership before settlement and by positive child membership after settlement;
no separate Repository reservation, owner format or schema is introduced.

Retained-domain facts are shared with current-parent reads, whose existing
active-domain wrapper still rejects deletion. Creation settlement deliberately
permits otherwise exact retained domains during termination: this finishes
already accepted authority and its blocking projections while Namespace
ownership still prevents final removal. New publication retains its separate
nondeleting-domain prerequisite. Missing, renamed, uncommitted or malformed
Namespace authority or moved/malformed Repository authority cannot qualify
settlement.

After exact clock closure, the domain/source/claim/pending/incoming/view and
generation proofs repeat before the existing complete-old-owner Namespace CAS.
It preserves the epoch and closed operation receipt while changing pending
from one to zero. Failure before release retains ownership; applied-but-lost
acknowledgement replays through the closed receipt. Late Namespace, owner-set,
claim, UID, pending and actual-view drift refuse release without rewriting accepted
resource authority. This is bounded settlement of a new
unresolved creation, not retained layout conversion, complete global
correspondence or serving certification. Public activation remains gated.

Preparing recovery reserves the exact initial UID route, then reuses the sparse
seal insert with the frozen revocation token. It reads back that exact token and
validates the full cancellation shape before closing the Namespace owner.
It does not overwrite live material, accept another cancellation token, delete
claims or invent ordinary retirement evidence. Failure before insertion retries;
applied but lost acknowledgement reuses the same seal. The retained route
preserves initial operation/fence ownership for independent compensation of a
captured or later claim; a delayed initial CAS cannot recreate the source.
The existing bounded Namespace maintenance scope discovers source-less work,
including recovery after Namespace termination.

Automatic initial-claim compensation now reuses the existing maintenance worker,
thin name/SKU inventory and conditional maintenance cursor table. Each turn reads
one claim with verified lookahead; recurring traversal covers all 64 name shards
then all 64 SKU shards. Before compensation, a SERIAL UID-locator read must match
the claim's Namespace incarnation, birth, initial operation and initial fence.
The existing release primitive independently revalidates the full irreversible
cancellation seal and exact claim CAS. This irreversible proof permits recovery
after Namespace ownership closes, including late original reservations; missing
or live authority is not permission. Legacy allocation without ownership,
different operations, ordinary retirement and owned/closed claims are preserved.
Partial locators and malformed seals remain held and observable.
The sparse-seal validator also rejects retained revision/actor/timestamp
metadata, labels, annotations, finalizers, deletion state, Repository UID,
source/Git provenance and combination material. These fields cannot be
silently treated as absent resource authority. The same check protects both
Namespace preparation closure and independent name/SKU compensation.

Complete-old-cursor CAS persists progress across replicas and replacement.
Interrupted advancement replays; lost acknowledgement and competing actors
resume without replacing another cursor. Per-entry holds still permit cursor
advancement and other work, with recurring traversal retrying held entries.
Malformed cursor state resets discovery, never authority. This is bounded
discovery/compensation, not retained layout conversion or complete claim/view
correspondence certification. Committed creation can settle under the separate
new-source proof above, including its exact Repository when bound. Public native
creation still requires implementation.

Private initial source publication also uses the existing Translation namespace
mutation clock, with a creation-only native-authority grant retaining the exact
initial operation/fence. Claim and UID-allocation preflight precede the grant.
Initial source preflight requires exact generation `1` and resource version `1`,
matching the frozen creation permission. Later/noncanonical versions refuse
before UID allocation without changing claims.
Recovery closes an unpublished source key with the same retained cancellation
seal; a committed source must retain its exact frozen Namespace/name/proof and
creation token. Corrupt evidence retains revoked clock ownership rather than
unlocking. Both source publication and clock recovery preserve claims/UID routing,
and source-only grants invalidate target coverage. This supplies neither target
material qualification nor permission to skip Namespace/Repository ownership.

Private native authored first-SKU UPDATE now composes with the same Translation
source-clock path for headless unresolved and already bound work. Preparation
checks the captured source identity/version/token before claim reads and the
declared provisional SKU owner/discovery evidence before clock acquisition.
The protected callback repeats claim and applicable Product-head qualification.
Missing/foreign claims do not acquire a clock grant; ownership changed after
preflight prevents publication. Recovery fences the old source permission and
never treats a revoked captured publisher as a successful assignment.

Headless UPDATE settlement accepts exactly one declared new SKU claim, not
arbitrary claim transitions. A committed assignment must retain the candidate
digest, assigned SKU and exact UID/birth/operation/fence/discovery evidence before
closing its source intent. Drift or uncertainty retains pending authority. A
proved abort first closes the old source token, then conditionally releases only
its provisional claim; a replacement winner survives. Interrupted publication,
commit acknowledgement, pre/post-clock recovery, invalid source preflight,
claim ownership/discovery drift and both compensation outcomes are tested.
Source-only grants invalidate, never certify, target coverage. Full
Namespace/Repository ownership, current-parent/target qualification, public
native lifecycle activation and automatic scheduling remain unfinished.

The same authored source-clock adapter now composes the existing qualified
first-combination, explicitly unassigned/restored-selection and assigned
replacement publishers. A declared combination routes through canonical
membership/claim qualification, not the SKU-only publisher when both claims are
present. Preparation and the protected callback each verify current parent
options/version, exact bound head/token, canonical bytes, new combination and
optional SKU ownership, plus the old assigned claim for replacement. No claims
are released by source publication. Existing bound settlement closes the source
before compensating a proved abort, or retains committed claims and conditionally
releases superseded assignment. Source-clock recovery fences captured late
publishers without erasing the relation intent or changing blocker counts.
Two-actor publication, pre/post-commit interruption across assignment modes,
post-preflight combination/SKU replacement and reserve-before-publish refusals
are tested. Preflight refusal leaves the clock/coverage unchanged; acquired
source-only grants invalidate coverage. This does not supply complete domain
ownership, target material, public orchestration or automatic scheduling.

The private backend-neutral source-close capability also handles recovery before
the source mutation has started. A bounded descriptor freezes exact
Namespace/name/UID, frozen Namespace UID, birth, ResourceVersion and the original
source token, together with a fresh operation-specific revocation nonce.
An idle source, including its initial null token, can then be conditionally
rotated without changing visible metadata, content, status, resource version or
generation. A matching already-closed nonce is a no-op; changed identity/birth,
scope/version/token or any pending intent refuses this unstarted-operation path.
The native CAS retains all existing source-token authority guards, so a captured
reservation and closure cannot both win. A lost closure CAS returns conflict,
never an ambiguous successful no-op; only the exact known closed nonce can
establish an unchanged result. Atomic memdb closure preserves its
watch-journal high-water.

The upstream owner must already have persisted the frozen source permission and
nonce, remain positively owned throughout closure, and prove every other
required cleanup before release. This low-level source capability neither
supplies that ownership nor permits a check-owner-then-write-source lease. It
does not abandon a begun source operation, release a head/claim/domain owner,
certify target cleanup or schedule recovery. Complete Namespace/Repository
ownership and public native orchestration remain unfinished. No table, public
API or retained-intent format is changed by this source-revocation primitive.

The private native Namespace preparation capability now persists that permission
in the existing `namespace_catalog_fences_by_uid` row. The unreleased
`002_namespace.cql` migration (formerly `018_product_variant_lifecycle.cql`) also adds nullable
`owner_operation` without rewriting applied `016` or earlier history. Existing epoch/pending values and
all prior ledger checksums/progress/write timestamps survive forward upgrade;
null legacy ownership is not synthesized. Exact unfinished ledger progress and
column/type proof recover an interrupted ADD, including ledger completion when
the recovered addition is the file's final statement.

Versioned bounded ownership freezes the source UID/name/Namespace/birth/version,
before-token, fresh revocation nonce and distinct future reservation nonce,
alongside the Namespace epoch, mutation kind and operation ID. `PREPARING`
atomically advances either to `COORDINATING` or `RECOVERING`. Every downstream
Repository/head/claim/clock acquisition must follow the coordinating handoff.
Recovery closes the frozen source permission before releasing only its exact
Namespace owner, retaining a `CLOSED` record for known retry identity. A later
legitimate reservation atomically supersedes that closed record; legacy release
requires null ownership. Foreign owner/epoch, unknown record version/fields,
scope mismatches and changed/begun source authority refuse release. Coordinating
ownership stays held because downstream recovery is not yet implemented.

The private Namespace capability now also reserves the existing source from its
persisted permission, under a five-second cooperative attempt bound. It requires
the exact `COORDINATING` owner record and matching source identity/version,
operation ID and mutation kind, and consumes only the frozen before-token using
the persisted reservation nonce. The token CAS, not an earlier owner read,
fences a paused worker after source revocation. Retries cannot adopt a freshly
revoked token or an identical intent carrying another nonce; only the exact
pending intent and persisted nonce establish a known reservation. Captured
lost-CAS and concurrent fresh actors converge on that same reservation without
changing visible metadata/content/status/version/generation. Changed intents
and canceled requests refuse. Namespace remains held even after successful
reservation; this capability does not acquire Repository/head/claim/clock guards,
authorize publication or certify downstream cleanup.

Generic projection repair excludes every Namespace fence with non-null
`owner_operation`, including unknown formats and retained closed records.
Legacy catalog repair completion conditions its CAS on null ownership as well
as exact epoch/pending. A direct or stale-shaped plan cannot bypass lifecycle
ownership. Generic repair neither interprets an owned record nor proves its
operation complete; only the owned recovery protocol can do that. Legacy null
ownership retains the existing quiescent repair behavior.

Native low-level Repository deletion used by creation rollback now cooperates
with the existing Namespace catalog reservation. It rereads Repository authority
under that reservation and rejects a changed Namespace, unverified membership
coverage or retained children. It cannot bypass a live Variant Namespace owner.
The existing Repository update/final-deletion paths already use this guard;
no separate Repository fence table is added for rollback. Namespace moves and
rollback listing cleanup use coherent server timestamps alongside lifecycle
LWTs, avoiding client-clock CDC stream rejection on authoritative deletion.
This does not replace full source/head/claim/Translation cleanup or discovery.

Versioned Namespace completion and unversioned Namespace removal both check
the existing bounded native metadata page under the catalog reservation, scoped
to the exact Namespace UID. A
positively discovered child blocks completion even without a Repository link;
neither pricing nor body is selected or decoded. Malformed child identity
returns projection-not-ready before any mutation, allowing the generic
reservation to release rather than stranding it as unfinished mutation repair.
The native regression covers an unstarted owner closing during termination,
a remaining repository-less child with malformed retained pricing, malformed
child Namespace authority, and successful completion after removing only the
test-owned source. Empty discovery is not retained-data conversion/coverage
proof: complete native inventory, domain certification and public activation
remain separate unfinished gates.

Private `ProductVariantNamespaceDiscoveryStore` now provides bounded discovery
over the existing Namespace catalog fence table, without another table, index
or migration. `ListProductVariantNamespaceFences` uses 64 disjoint inclusive
signed Murmur3 token ranges and verifies the deployment's actual partitioner;
this is a capability requirement, not a pinned ScyllaDB version. Each turn
reads one driver page of at most 250 scalar `uid,epoch,pending` rows under a
five-second cooperative bound. Explicit driver paging on the initial turn as
well as resumptions prevents automatic multi-page hydration; opaque continuation
avoids skipping equal-token partitions and is bound to keyspace/shard/version.
Invalid bounds, malformed or foreign cursors and canceled requests refuse.
Pages retain idle, held and malformed scalar metadata for independent checking,
without enumerating Namespace resources or hydrating owner/source blobs.

`GetProductVariantNamespaceOperation` separately performs the existing serialized
authority read and strict owner validation. Known preparing and closed operations
retain exact identity; idle legacy null ownership returns no operation, while
unknown ownership or malformed/pending legacy state requires repair and remains
held. Discovery does not prove absence, authorize release or provide scheduling.
Changes behind a cursor require recurring traversal; durable verification and
coordinating-owner cleanup remain prerequisite work.

`ProductVariantNamespaceRecoveryStore.RecoverProductVariantNamespaceFences`
composes one bounded discovery page with serialized ownership lookup and the
existing exact pre-source recovery protocol. The native adapter bounds the
complete turn to five seconds and returns at most 250 per-row results.
Discovery metadata never grants cleanup: Namespace scope and epoch must still
match the serialized owner before `PREPARING`/`RECOVERING` closure is attempted.
Current `COORDINATING` ownership remains held; opaque/malformed ownership,
invalid scalar metadata and changed source authority remain visible as
per-row diagnostics. Held rows do not pin independent discovery progress.
Idle/closed rows need no recovery. Transport failure, cancellation and
over-limit/nonadvancing discovery return no saveable continuation; an earlier
completed closure remains durable and retryable by exact owner identity.

Page success is not verification of the whole catalog or absence proof.
Consumers must preserve continuation and recur over held/missed rows; this
private turn does not register automatic scheduling, implement coordinating
cleanup, certify released-version rollout compatibility or activate public
native lifecycle operations.

Private `ProductVariantRelationPermissionStore.CloseProductVariantUnstartedRelation`
closes a frozen, unstarted Product-head grant under a five-second native attempt
bound. It accepts only validated stable/terminating head images with no intent
or operation ID and advances the existing epoch by one through the same complete
head-row CAS used for grants. Blocking count, phase, parent ResourceVersion and
coverage metadata remain unchanged. The old captured head grant and closure
cannot both win. Exact revoked-image retry is idempotent across actors;
started/changed heads, substituted blocker/version/coverage metadata, malformed
authority and exhausted epochs refuse without clearing ownership.

The caller must persist the complete frozen image under upstream ownership
before every possible head grant; a check-then-fresh-read is not that permission.
Closing the image does not authorize adopting a newer epoch, releasing source/
claim/clock/Translation authority or releasing Namespace ownership. This
primitive adds no table/migration, owner format or public operation. Persisted
downstream grant manifests and complete coordinating recovery remain unfinished.

Private `ProductVariantNamespaceRelationStore` now persists and consumes the
frozen Product-head permission. `FreezeProductVariantNamespaceRelation` requires
exact `PREPARING` Namespace ownership, unchanged idle source permission and an
actual serialized head matching the supplied image. Namespace scope, existing
immutable binding and the current named Product UID/version are verified.
The saved image omits active coordination and preserves epoch, blockers,
stable/terminating phase, parent version and coverage. Its conditional owner-row
write and stale handoff cannot both win. Exact retries preserve the original
image after head drift and refuse attempts to replace it with current authority.

Source-only owner records retain format version 1; head-bearing records use
version 2 in the same existing column. Decode requires matching version/presence,
strict nested fields and canonical no-intent normalization. Unknown or malformed
records remain held. No applied migration or retained version-1 owner is rewritten.
Older development binaries that cannot preserve version 2 must be excluded
during coordinated alpha activation; this is not a released-version rollout
compatibility claim.

`ReserveProductVariantNamespaceRelation` requires that exact coordinating owner
and the saved head's next epoch, operation/kind/source identity and source
version. The actual head CAS consumes the frozen image; an earlier owner read
does not permit a newer head grant. Captured grants and fresh retries refuse
after head revocation. Namespace source reservation additionally requires the
same actual owned head mutation and rejects a substituted bound nonce.
Known head-grant retries after source binding compare the exact immutable
intent/head metadata and persisted Namespace reservation nonce.

Each native operation has a five-second cooperative attempt bound. Preparation
recovery does not mutate a never-granted head, and coordinating ownership remains
held until all downstream source/claim/clock/Translation/domain cleanup is proved.
These adapters add no table, migration or public operation; complete grant
manifests, scheduling and public lifecycle activation remain unfinished.

Private `ProductVariantSKUClaimClosureStore` revokes only a captured absent-slot
SKU INSERT permission. The upstream owner must freeze its exact Namespace UID,
case/whitespace-preserving SKU, Variant UID/birth, operation ID and future source
nonce before any grant. `CloseProductVariantUnstartedSKUClaim` conditionally
inserts a retained closure into the existing claim row. A positive retained row,
not a physical DELETE/tombstone, is required because an old `IF NOT EXISTS`
could otherwise resurrect after upstream release.

The closed operation encoding reserves `pv-claim-closed/v1/<canonical UUID>`;
ordinary grant callers cannot author this reserved namespace. Closed rows retain
the source nonce and derived discovery bucket. Decode verifies the version,
operation UUID and exact bucket; unknown formats or missing/changed discovery
metadata hold. Inventory explicitly exposes closed state, while ordinary source
lookup, initial claim qualification and SKU publication do not accept it as a
live claim. Release helpers acknowledge the exact closure without deleting it.
Started/live claims and foreign identities refuse this unstarted closure, and
only exact UID/birth/operation/nonce retries acknowledge the saved result.
Closure and the absent-slot grant cannot both win. The private native attempt
has a five-second cooperative bound, including serialized retry verification.

This prerequisite adds no table, migration, public operation or Namespace owner
format. Legacy live claims retain their existing reservation/release behavior.
It does not persist grant manifests, close already-granted authority, authorize
fresh adoption/reuse of a retained slot, prove complete downstream cleanup or
release coordinating Namespace ownership. A frozen conditional slot transition
is required before reuse, not deletion plus a fresh INSERT. Coordinated alpha
activation must exclude development binaries that cannot preserve the marker.
Complete coordinating recovery and public activation remain open.

`ProductVariantCombinationClaimClosureStore` supplies the corresponding
unstarted combination primitive. Its descriptor pins Namespace/Product UIDs,
canonical nonempty combination bytes/hash, Variant UID/birth, operation UUID
and source nonce. A five-second conditional INSERT stores the existing
`pv-claim-closed/v1/` encoding in the combination row's `operation_id`;
there is no new column or migration. Invalid canonical evidence fails before
insertion. Exact closure retry and conditional-release acknowledgement preserve
the row, while an existing live or foreign owner refuses closure. Closure and
the absent-slot grant cannot both succeed.

The shared SKU operation decoder validates reserved owned/closed combination
encodings, exact nonzero operation UUID and discovery bucket. Raw bounded
inventory retains the normalized identity and negative state; the positive
combination reader returns projection-not-ready for closed rows. Thus actual
source attachment and positive status consumers cannot treat closed permission
as assigned authority. Unknown or malformed reserved encodings require repair.
Ordinary reservations reject reserved encodings and owned/closed descriptors.
Qualified release conditionally converts live owned combinations to retained
closed receipts instead of deleting them. Its LWT pins canonical bytes, exact
UID/birth/nonce/bucket and the stored owned operation encoding, not the normalized
operation ID. Byte-budget validation includes the eventual closed prefix.
Concurrent release and lost-response retry converge to the same negative row;
delayed absent-slot grants remain fenced. Legacy live rows retain exact
conditional deletion behavior.

Retirement claim cleanup and superseded-assignment recovery read raw slots only
after proving their retired or newly assigned source outcome. They requalify
the exact UID/birth and source/head authority before acknowledging an owned
closure, allowing interrupted cleanup to finish without treating that row as
positive ownership. Namespace recovery preserves the receipt, applies the
parent decrement once and retains its final domain/root hold. Replacement abort
preserves the still-assigned old claim.

Complete attachment domain/root certification remains a prerequisite.
Activation excludes incompatible development
binaries. Public lifecycle activation and domain/root settlement remain held.

`ProductVariantNamespaceCombinationClaimStore` freezes a complete-combination
ATTACH permission under exact `PREPARING` ownership.
It derives canonical bytes/hash from the accepted unbound source and current
keyed parent options, requires explicit non-assignment and unresolved readiness,
and compares the current Product head with its already-frozen before-image.
Source identity/birth/version/scope/before-token and non-termination must match.
The permission derives Variant identity, operation and future source nonce from
storage ownership, not caller-authored claim data.

Version 11 in the existing Namespace owner column adds the descriptor and an
optional exact retained closed before-image. Older
formats remain unchanged for owners without it. Strict decode validates its
head/scope/birth/operation/nonce, canonical bytes and nested fields, including
owners before or after mutation permission freezes. Known retry returns saved
permission rather than adopting changed facts. Descriptor persistence and
stale handoff arbitrate on the entire prior owner record.

For retained slots, the before-image pins identical scope/hash/canonical bytes
and exact former Variant UID/birth/operation/nonce. It is not the new permission
itself. Strict decoding rejects orphaned, mismatched or unknown nested evidence.
Known retries keep that saved image after slot changes. Preparing recovery
conditionally replaces only that closed image with the new permission's
retained closure, comparing former ownership, canonical bytes and discovery
bucket and updating the new ownership/bucket together. It never uses physical
deletion followed by insertion.

Interrupted and acknowledgement-lost transitions resume from the same
Namespace/source ownership; an exact new closure acknowledges the completed
CAS. Changed or missing slots remain held, and stale closure cannot overwrite
a newer image. Repeated preparation can reuse retained negative slots without
operator intervention. Preparation alone does not acquire live combination authority.

Mutation freezing and pending/source reservation must declare exactly the saved
new combination key, with no old keys. Target acquisition requires exact live
owned claim evidence. Preparing recovery first revokes source permission, then
closes the saved absent-slot permission using retained negative authority,
before Namespace release. It does not alter a never-granted head. A started or
foreign row refuses closure and retains Namespace pending ownership.

`ReserveProductVariantNamespaceCombinationClaim` consumes that descriptor in a
five-second cooperative attempt. Exact `COORDINATING` Namespace ownership and
the unchanged unbound, non-terminating source at the frozen version must match.
The source must remain explicitly combination-unassigned with unresolved
readiness, and declare the exact pending mutation, combination key and source
nonce. The actual bound head must carry that same mutation/nonce and an
attachment's positive blocker delta. Current keyed parent options must still
resolve to the saved complete canonical combination.

Preparation copies canonical bytes and optional before-image. The captured
grant inserts an owned operation marker into the absent slot, or conditionally
replaces only the frozen closed image with the new owned identity/nonce/bucket.
Exact live retry acknowledges; foreign, changed or matching unmarked legacy
rows are not adopted. Acquiring permission does not publish the attachment.

`ProductVariantNamespaceCombinationClaimRecoveryStore` closes saved combination
permission only after proving the exact revoked source nonce and absent source
intent under the same Namespace owner. It closes absent unstarted permission,
transitions the exact retained before-image to the new closure, or conditionally
changes the exact live owned row to its closed encoding. Started closure pins
canonical bytes and complete UID/birth/operation/nonce/bucket, never deleting
the row. Exact negative retries and concurrent actors acknowledge the same
receipt after interruption or lost acknowledgement. A captured grant may run
after source revocation but before claim closure; once closure acknowledges,
the captured absent-slot or retained-before grant cannot recreate permission.
Changed or missing retained authority, foreign claims, legacy started rows and
committed/assigned source outcomes remain held.

Namespace-owned Product-head settlement independently qualifies the saved
combination permission before acknowledging either a pending or already-stable
head. Abort requires unchanged unbound, non-terminating source authority,
explicit non-assignment and the exact owned closed receipt, including canonical
bytes and UID/birth/operation/nonce. Absence, live/legacy ownership and changed
receipts retain the head. Only after claim closure can explicit settlement
restore the unchanged blocker count; fresh actors retry without advancing its
settled epoch again. A stable head alone does not replace claim proof or permit
Namespace release. The committed branch requires the exact positive owned
assignment instead.

`productVariantNamespaceCombinationRecovery` separately admits only
complete frozen combination ATTACH manifests with their exact mutation/new key,
saved head, source generation, source clock and target/write permissions.
The no-new-claim attachment shape remains separate. Only unchanged pre-commit
authority qualifies for abort; advanced versions require the full committed
source proof and cannot substitute for or authorize compensation.

Coordinating abort first revokes the source and closes the saved combination
permission, then closes target, pending/discovery and source-clock grants.
Exact negative claim evidence is required before parent settlement and
Namespace release. Unstarted grants, retained slots and fresh-actor retries use
the same persisted permissions. Interrupted and acknowledgement-lost closure
retain upstream authority until cleanup resumes. After root release, captured
head/source/claim/clock/target/pending grants cannot reopen their permissions.
Foreign claim authority and unqualified source versions retain the parent and
Namespace. Incomplete manifests still refuse coordinating recovery.

Committed complete-combination qualification requires the storage-frozen source
generation, accepted next version/content/binding and explicit assigned hash.
Current parent options must still resolve to the saved canonical combination.
The positive claim must be live and owned with exact saved Variant UID/birth,
operation, source nonce and canonical bytes; missing, closed, foreign and legacy
unmarked claims are not reconstructed or adopted.

Only that proof permits committed source/target receipt completion, parent
settlement and existing discovery/dependent/Repository publication. Recovery
preserves the positive combination claim, including a retained-before grant;
former closure actors cannot overwrite it. Fresh/concurrent/automatic actors
and interrupted or acknowledgement-lost parent settlement requalify the same
authority. Changed claim proof after a stable head retains the accepted source,
blocker, target receipts and Namespace owner rather than compensating them.
Committed Namespace release additionally requires the live-domain proof below;
combination qualification alone is insufficient. No UPDATE/replacement
combination manifest is supported here.
No table, migration or public
operation is added; activation excludes incompatible development binaries.

After qualified attachment discovery/dependent/Repository publication, recovery
closes the exact saved target-pending record and then retires its exact discovery
placement through the existing closure methods. Source/clock and stable target
receipts are requalified; pending closure compares the complete saved record.
Missing discovery material receives a retained negative cell, fencing an actual
captured publication grant rather than merely hiding its reservation. An old
pending preparation or placement commit cannot reopen closed permission.
Interruption before either closure retains Namespace ownership and resumes on
a fresh actor. Independent Namespace discovery continues automatic recovery
after target discovery retirement; source/target/head receipts and live claims
remain unchanged. These closures do not certify the full attachment domain or
release the committed Namespace owner.

Private dependent publication and outgoing-owner retirement now reuse the
partition-local conditional-batch projection mechanism. Their monotonic version
is the persisted Namespace operation epoch, not caller-authored source metadata.
The existing empty-kind marker row stores the epoch and retired flag in the
existing projection-fence columns; its dependent identity is
`ProductVariant:<uid>`, distinct from a same-UID Translation marker. The marker
and live edge mutation advance atomically. Retained negative permission fences
even a never-executed old positive grant; older positive and negative writers
cannot replace newer live membership. Exact outcome retries can repair derived
material without reopening an older epoch, and malformed or conflicting
same-epoch evidence refuses writes. Marker rows remain excluded from blocker
existence and paginated dependent results.

The actual legacy `upsertOwnerReferenceDependent` and
`deleteOwnerReferenceDependent` mutations conditionally require absent native
marker cells for `ProductVariant`. The null-cell guard and live edge mutation
share one partition-local conditional batch, including captured writes prepared
before native acquisition. Once a positive, negative or malformed native marker
exists, legacy mutation refuses rather than replacing or deleting it. A legacy
grant racing unstarted native closure either precedes the retained negative
receipt and is removed, or loses that atomic guard. The resolved owner repository
and blocking flag identify the exact guarded partition; unrelated Kinds and
unowned legacy edges retain their previous behavior.

Both committed attachment publication and bounded retired-owner cleanup use
this mechanism after their existing source/target/head/retirement qualification.
The cleanup cursor advances only after the edge and retained fence are saved.
This closes the dependent-write replay prerequisite; complete domain
certification and committed Namespace release remain gated.
There is no new table, migration or public operation.

Committed attachment publication now also covers retained outgoing references
other than its Product parent, using the same positive epoch-fenced dependent
writer and exact reference Repository/blocking scope. A turn performs at most
`MaxOwnerDependentPageSize` owner writes and refuses a list above the existing
document byte budget. Small lists need no extra persisted state: exact retries
are idempotent. Larger lists pin the complete stored owner-reference digest and
next offset in `ownerPublication` on the existing Namespace owner record.

Owner format 12 admits that progress only for a generation-proved ATTACH in
COORDINATING or CLOSED, with the existing complete source/clock/target/head and
optional combination manifest. Earlier formats remain readable; retired
verification reuses its existing progress field as described below.
Positive publication and retired cleanup share
conditional progress persistence: the complete old owner, epoch and pending
count arbitrate checkpoint advancement; subsequent work reloads the changed
owner. Invalid/unknown progress and changed source lists hold without skipping
the next page or compensating accepted attachment state. An interrupted or
lost-acknowledgement edge/checkpoint write is retryable, including on another
actor or through automatic Namespace recovery.

Settled Product status writers may advance the shared source clock or this
attachment's parent head while Namespace ownership remains held, including an
aborted status write recovered before publication.
Recognition uses retained **source authority**, not an outgoing traversal
checkpoint: the exact namespace/name/UID/birth, frozen Generation, next resource
version, candidate digest and bound Product UID must still match, the source
fence must equal the operation's revocation fence and its intent must be empty.
This binds acknowledgement to the accepted, no-longer-replayable source image.

An advanced source clock must be idle with matching epoch/coverage and cannot
reuse the frozen before/acquisition/revocation tokens. Its different epoch
fences the old clock-acquisition CAS; it is not rewritten or treated as target
coverage. An advanced parent head must have a higher coordination epoch and a
nonempty resource version, retain exactly the committed blocker count,
phase and coverage, and have no owner or pending intent. Its epoch fences the old
head grant even if an aborted writer preserves the parent resource version.
Before accepting current parent material, recovery reads the exact
live parent identity/version and keyed options and checks assignment/claim facts
between identical head snapshots. Parent dependent publication similarly pins
the current parent version and verifies the head again before publication.
Attachment qualification additionally uses the shared metadata-only current
domain reader for the Namespace and the **parent's** Repository, independently
of the Variant's source Repository membership check. Missing or wrong-scope
authority is unavailable; deletion intent remains a conflict; malformed
status remains repair-required. Forward and reverse domain snapshots must
match across the parent/head qualification interval, including versions,
status, deletion state and Namespace commitment. A benign Repository version
advance holds that attempt; a fresh actor can then resume against the stable
new metadata without compensating the accepted source or parent increment.
Native regressions reproduce premature target pending/discovery closure for
missing, foreign-scope, terminating and malformed parent Repositories, an
interleaved metadata advance, and owned-combination recovery. These point
checks do not certify complete domain coverage or authorize Namespace release.
Head closure acknowledges the obsolete grant without another counter mutation.
Neither acknowledgement substitutes for complete domain certification.

Namespace deletion completion now cooperates with the same retained catalog
ownership as Repository lifecycle completion. It acquires the existing
terminating-allowed reservation and reloads Namespace version, termination,
finalizers and Repository blockers before the existing UID delete CAS and
projection/CDC cleanup. A bounded attempt cannot delete Namespace authority
while a native owner is pending. This includes retained work discovered in an
already-terminating Namespace; unstarted source recovery can finish there
without losing its owner or source. The native regression reproduces the actual
authority deletion, then proves refusal, exact owner preservation, recovery and
ordinary empty completion after explicit removal of its raw test-owned source
fixture. Cross-replica completion/admission, Repository lifecycle and Namespace
CDC regressions preserve their existing behavior. This is mutual exclusion,
not native child-inventory coverage or complete domain/root certification.

The shared catalog mutation wrapper now also acquires the existing Namespace
reservation for repository-less Product, CategoryTaxonomy, Collection and File
create/update/removal when Namespace authority resolves. Previously the empty
Repository UID bypassed Namespace coordination entirely. Real native tests
reproduced successful updates/removals beneath an exact retained Namespace
owner, including a removal that changed authority despite returning a deadline
error. The regression matrix requires all twelve kind/action combinations to
refuse within the caller's bound, preserve authority and the exact operation,
then succeed after unstarted-owner recovery. The absent-Namespace legacy path
is preserved, while lookup errors propagate rather than authorize a write.
These checks qualify writer exclusion/recovery on the tested Scylla build,
not the absent-Namespace/creation interval, complete inventory, earlier-page
domain certification or committed ATTACH/REMOVE root release.

Pre-head Product status now uses that same existing-Namespace reservation.
Both status-only and controller-managed owner-reference changes previously
bypassed retained Namespace ownership when no native Product relation head
existed. The wrapper rereads source/head after acquisition, pins the initially
observed UID/birth and retains the existing source version CAS. An already
stale version conflicts before waiting rather than becoming a deadline error.
Native-head status retains its separate proven head/source-clock protocol and
can still compose with an owned Variant operation.

The shared existing-Namespace helper preserves the absent-Namespace legacy
path and lookup-error propagation. Status uses its terminating-allowed mode,
without introducing authored active-parent checks or Repository membership
writes. The native regression holds status without modifying authority during
ownership, then recovers unstarted work in a now-terminating Namespace and
successfully resumes status. CategoryTaxonomy status now holds the same guard
through its source-incarnation reread, status CAS and ancestor-index publication.
File status also uses terminating-allowed reservation instead of authored
active-parent policy. The seventeen-case matrix includes both CategoryTaxonomy
status branches, proving no ancestor material appears while blocked and the
exact descendant UID/version appears after recovery.
This closes another writer-cooperation gap, not complete inventory/domain
certification or public native lifecycle activation.

The existing Translation source-identity fault fixture now completes the
audited generic Namespace reservation after each intentionally repair-required
legacy write, using the existing quiescent repair service. Target recovery alone
does not authorize clearing a generic Namespace reservation. Exact source,
material-identity, corruption-refusal and stale-repair assertions remain; this
is test-owned quiescent maintenance, not automatic generic-writer recovery or a
new production guarantee.

Owned parent/outgoing-dependent and Repository publication/cleanup now also
qualifies each acknowledged effect through exact current marker and material
reads. The dependent marker must retain this operation's exact Namespace epoch
and live/retired state; live material must contain the accepted child's exact
name/resource version, or be absent for retirement. Repository marker scope,
epoch and state must match, with exact Namespace/name/birth for live membership
or absent retired material. Identical exact marker checks bracket the material
read, including negative absence; a marker advance rejects the interval even if
the material itself still matches. Live source-Repository membership publication
additionally brackets that interval with matching current Namespace/Repository
metadata snapshots, read in forward/reverse order. A Repository move, deletion
intent or even a benign version advance during publication cannot close target
pending/discovery merely because its derived membership still matches. This
preserves foreign authority; a fresh stable benign version retries normally.
Native tests inject all three changes during actual membership verification,
including owned-combination termination, and preserve the accepted source and
settled parent head. The generic low-level fenced writers retain
their safe stale-no-op behavior, but the coordinator cannot treat a no-op against a
newer marker as publication or cleanup evidence. A contradictory marker holds
without modification; current derived drift must be repaired and reverified
under the exact epoch before acknowledging the affected checkpoint or closing
target pending/discovery.

Checks are point reads per effect within the existing owner-page bound, not a
new inventory or a retained coverage certificate.
After outgoing publication finishes, a bounded second pass revalidates the
complete pinned owner-reference list before target pending/discovery closure.
Each turn verifies at most `MaxOwnerDependentPageSize` references with the same
marker/material/marker interval. Missing or changed derived material is repaired
using the exact current-epoch writer, then verified again. Contradictory newer
or malformed markers are not repaired or adopted as this operation's evidence.

Paged attachments retain the second pass's `verified` offset in
`ownerPublication`; small lists need no additional persisted state. Format 13
requires positive verification progress; formats 1–12 remain readable, with
legacy publication progress beginning verification at zero. Progress requires
`0 <= verified <= next`; runtime additionally requires full publication and the
unchanged complete source-list digest before verification starts. Retirement
cleanup cannot contain attachment verification state. The same complete
owner/epoch/pending CAS persists either pass, with a reload after each save.
Interruption before saving repeats a bounded verification page; a simulated
lost acknowledgement resumes from the actual saved offset. Competing actors
cannot overwrite the winning receipt. This private format follows the existing
coordinated initial-alpha activation requirement; incompatible development
binaries remain excluded.

Native regressions remove actual material on both an earlier checkpointed page
and a later page. Ordinary and automatic owned-combination recovery repair the
first without touching the later page in that turn; another actor resumes the
remaining offset. Verification checkpoint interruption, simulated lost
acknowledgement, an actual competing checkpoint, premature verification and a
newer negative fence are covered. The accepted source and parent increment are
not compensated. Completing the second pass is still traversal progress, not
proof that previously verified material remains current, complete domain
certification or permission to release Namespace ownership.

Native tests reproduce both premature target pending closure and owner-page
advancement after superseding negative fences. Ordinary and owned-combination
recovery must preserve those fences, the accepted source and parent count.
Faults between marker qualification and material read additionally remove a
parent/outgoing dependent or alter Repository birth; no page/target closure is
acknowledged, and the next current-epoch turn repairs the derived row.
Additional interleavings advance a parent-dependent or Repository marker on
another actor while preserving identical live material. The reverse marker
check must refuse closure and preserve the higher fence on retry.

These source-qualified paths also resume after interruption before the **first**
outgoing checkpoint; no cursor receipt or additional owner format is required.
Tests interrupt the actual checkpoint write, run a second actor's real status
update, and resume ordinary and owned-combination attachments, including through
automatic Namespace recovery. A further real status write between parent
material and head verification invalidates that read interval and safely retries.
The abort cases interrupt a real second actor's status write before source
publication, capture its original source CAS, and recover the parent operation
on the other actor. Attachment recovery then preserves the unchanged parent
version and the complete newer settled head; the captured parent source CAS
remains refused before and after attachment recovery.
Changed source fence, head count/coverage/phase, unbacked head resource version
or incompatible current options retain ownership without publishing the next
page or compensating accepted state. Native advances outside this qualified
source/head shape, including unproved clock coverage, remain held rather than
guessed complete.

Outgoing publication finishes before target pending/discovery closure. Neither
the saved offset nor an obsolete-write acknowledgement proves current complete
domain material. Committed Namespace release requires a separate complete
live-domain proof; public activation is unchanged.

The private CREATE and ATTACH roots share that verifier without broadening the
generic committed-source predicates to CREATE. ATTACH retains its active
Namespace/Repository prerequisites. Its current projection-build control must be
VERIFYING with the same synchronous schemas and topology. The verifier combines
the exact revoked committed source and repaired discovery, positive live UID
receipt and immutable locator, retained name/nonempty SKU claims, closed exact
pending record, actual completed target, epoch-fenced Repository membership,
owner-set digest and completed incoming publication/verification progress.
Retained name/SKU claims keep their existing accepted representation; they are
not required to gain an initial-creation owned marker, but a closed slot refuses.
Canonical Namespace marking and Repository lifecycle writers acquire the same
Namespace catalog reservation, excluding a new domain-termination transition
under the retained ATTACH owner. The active-domain requirement is therefore
preserved rather than broadened speculatively; native parent lifecycle
activation must retain its separately required outer domain coordination.

The parent must have the expected completed head or a qualified advanced settled
head backed by the existing fresh options/combination/source-clock proof. Its
actual epoch-fenced Product dependent must match. Actual thin-view checks include
the attached Product-UID view as well as Namespace/global/parent-name material.
Full source, positive UID, exact claim images, source domain and parent head are
rechecked around those reads; completed target and current build generation are
revalidated before success. The root repeats the proof immediately before the
full-old-owner Namespace epoch/pending CAS and retains a CLOSED receipt.
Interruption before release and a lost acknowledgement replay without source
changes or a repeated parent increment.

Late source/domain/claim/head/UID/pending/target or actual-view drift retains
Namespace ownership rather than compensating accepted attachment. This is
private settlement, not retained layout conversion, global serving
correspondence or public activation.

Committed REMOVE now has a private retired-domain verifier after target
pending/discovery and source-clock closure. Its current VERIFYING build
generation must match synchronous schemas and topology. The verifier qualifies
the full revoked retired source, immutable locator, positive retired UID
receipt, actual completed target and exact closed pending permission. It checks
retained Namespace/Repository identity, retired epoch-fenced Repository
membership and outgoing owner progress, no incoming blockers, and actual
absence of every applicable live thin view. Name/nonempty SKU claims must be
absent. An assigned combination must retain a closed owned negative slot, exact
UID/birth and source-derived canonical bytes/hash. For an exact legacy slot,
the existing release helper preserves its delete semantics; committed Namespace
recovery then reuses `CloseProductVariantUnstartedCombinationClaim` to insert
negative permission only if absent, using its current retained operation and
reservation fence. An already-absent assigned slot follows the same qualified
negative closure. Existing closed owned slots remain unchanged.

Source-derived canonical assignment is checked before releasing any claims.
The existing retired-source, target, positive UID, incoming blocker and exact
Namespace-owner prerequisites still apply. A legacy grant may win the gap
between release and conditional negative insertion; recovery requalifies and
conditionally releases only the same retired UID/birth rather than guessing it
closed. A foreign winner is preserved and conflicts. The final verifier never
treats absence as captured-grant fencing. Before/after closure failures replay,
and a captured legacy `INSERT IF NOT EXISTS` refuses once the retained negative
slot exists. No new permission format, table, migration or public operation is
introduced; this is retirement settlement, not full retained-data conversion.

A bound removal must have the expected completed decrement or a qualified
advanced settled parent head with the same count, coverage and phase. A newer
head additionally pins actual current Product authority; the final verifier
also checks retained parent domain and actual retired Product dependent. The
exact committed revoked retired source and positive retired UID receipt fence
obsolete publication. A distinct completed Namespace source clock can therefore
acknowledge the old clock grant without requiring unrelated or parent Product
status writers to remain idle. An active clock, changed count/coverage/phase,
unbacked parent version or unproved clock coverage still refuses. Headless
removal closes its clock and uses the same final domain proof without a head.

Source/UID, claims, domains, parent and blocker evidence are rechecked around
actual-view reads; target, completed clock and build generation are revalidated
before success. The root repeats the proof immediately before exact
owner/epoch/pending release and retains its CLOSED receipt. Interrupted release,
lost acknowledgement and fresh-actor replay cannot resurrect source material or
repeat the decrement. Late Repository, head, pending, target, UID, incoming
dependent or retained-combination drift retains Namespace ownership. This
remains private recovery, not retained/global serving certification or public
activation.

Private Repository membership uses the same partition-local conditional-batch
principle without another row namespace, table or migration. The existing
`resources_by_repository` empty-kind row retains native namespace scope and a
`pv-membership/v1/<canonical positive Namespace epoch>/<live|retired>` name.
Translation's coordination-version and retired columns remain independently
owned. Both protocols conditionally acquire only their own absent cells and
preserve the other's evidence, including same-UID resources.

Native publication/retirement advances its retained marker and inserts/deletes
only the `ProductVariant` member atomically. Exact outcome retry can repair
missing derived material. Older positive and negative writers are obsolete,
not authority to replace newer membership; contradictory same-epoch outcomes,
unknown encodings and changed namespace scope refuse. Existing catalog
existence queries already exclude empty-kind rows, so no public reader or
resource-kind naming behavior changes.

Legacy Variant membership writes and all three generic repair mutations include
an atomic absent-native-cells guard in that same partition. A source/plan read
captured before native acquisition cannot bypass a later positive or negative
marker. Generic audit recognizes native/shared markers, validates their
encoding and excludes native members; unowned legacy members remain in scope.
Retired UID proof, current committed source/target qualification and Namespace
ownership still precede native writes. Complete domain certification and
committed root release remain separate unfinished work; a higher fence or
stable head is not that certificate. Coordinated alpha activation must exclude
development writers or repair implementations that ignore native marker cells.

`ProductVariantNamespaceSKUClaimStore` now freezes a first-SKU slot
permission under exact `PREPARING` ownership. It verifies unchanged source
identity/birth/version/scope/before-token, an idle non-terminating source with no
SKU, and serialized claim absence or the exact retained closed before-image.
Existing live claims refuse; a retained slot is frozen, never freshly adopted.
The saved descriptor derives operation ID and future source nonce from the
Namespace owner, never caller-authored claim identity. Known retries preserve
it after slot changes. Persistence and stale handoff arbitrate on the complete
same owner record; handoff cannot omit saved permission.

Absent-slot SKU-bearing owner records use version 3 in the existing column,
with or without a frozen head. Version 4 adds the retained closed before-image.
Versions 1 and 2 remain unchanged when no SKU permission is present.
Strict decoding validates presence, nested fields and exact source/
operation/nonce ownership. Namespace source reservation must declare exactly
the saved new SKU key and no old claim keys. Preparing recovery closes source
permission first, then revokes the saved slot permission, then the Namespace owner.
Unexpected started claims or unknown/mismatched metadata retain ownership;
head-bearing recovery still preserves a never-granted head.

This is a bounded one-claim manifest, not complete downstream orchestration.
Complete coordinating recovery, clock/Translation/domain cleanup, scheduling
and public activation remain unfinished.
No table, migration or public operation is added. Coordinated alpha activation
must exclude binaries unable to preserve claim-bearing owner formats and markers.

`ReserveProductVariantNamespaceSKUClaim` consumes the saved descriptor under a
five-second cooperative attempt. It verifies exact `COORDINATING` Namespace
ownership, a still-unassigned non-terminating source at the frozen version and
the exact pending source nonce/mutation/new SKU key. A frozen head additionally
requires its actual owned bound mutation and the same source nonce; headless
permission does not admit a bound source or fabricated parent identity.

Preparation copies the descriptor so caller mutation cannot substitute a SKU.
The claim CAS remains the original absent-slot INSERT or the exact frozen
closed-before replacement, never fresh adoption of source permission or claim
authority. A captured grant loses after
exact claim closure; current-source/head retries refuse revoked or substituted
nonces. A successful acquisition does not publish source content/version/SKU,
certify source-less creation or perform granted-claim compensation. Physical
claim deletion is still not a valid abandonment certificate for these grants:
the complete recovery protocol must close every granted/possible permission
before Namespace release. Coordinating cleanup remains held, as do public
activation.

`ProductVariantNamespaceSourceRecoveryStore` revokes source-only, head-only and
SKU-bearing permissions under the existing owner formats without releasing
Namespace coordination. `ProductVariantNamespaceSKUClaimRecoveryStore` embeds
that capability and adds claim closure.

`AbortProductVariantNamespaceSource` verifies the exact coordinating owner and
source identity/birth/scope/version. An unchanged unstarted source at the frozen
before-token uses existing source permission closure; a racing grant conflicts
and retries from the same saved owner. A pending source must have the owner's
exact operation/kind/identity/version/nonce. Its declared claim keys must match
saved SKU permission; otherwise nonempty claim keys remain held rather than
erasing unrecorded cleanup authority. A saved head must have the exact owned
mutation and an empty or matching source binding. Positive SKU acquisition
continues to require the matching bound nonce, not an unbound head.

Pending abort uses the existing protected source closure CAS with the persisted
`Source.RevocationFence`, preserving authored fields, status, generation,
resource version and already-assigned claims. Only the same source at that
known closed nonce with no intent is an unchanged retry. Foreign source/head
nonce or intent and changed/committed versions refuse. First-SKU-bearing
permission still requires an unassigned non-terminating source. Source abort
does not mutate or certify head, claim, clock, Translation or domain cleanup,
and coordinating Namespace recovery remains held.

`CloseProductVariantNamespaceSKUClaim` additionally requires that exact saved
source revocation, not an arbitrary new token or a still-pending source. An
absent claim uses retained unstarted closure. An exact live claim conditionally
changes only its operation encoding to the retained closed format, pinning
UID/birth/operation/source nonce and discovery bucket. Known closed retries do
not delete the row. Foreign owners, malformed metadata and committed sources
remain held. If an absent-slot grant races the close, a bounded conflicting
attempt retries from serialized authority; it never deletes a winner.

Thus a delayed grant cannot recreate the claim after source abort and owned
claim closure, including after ordinary release acknowledgement. This does not
close head/clock/Translation/domain permissions, authorize Namespace release or
permit fresh retained-slot adoption. The overall coordinating recovery method
continues to hold. The private attempts are cooperatively bounded to five
seconds and add no table, migration, owner format or public operation.

Namespace-owned live SKU rows encode `operation_id` as
`pv-claim-owned/v1/<canonical nonzero operation UUID>`. Readers normalize the
underlying operation ID, preserving positive SKU/source evidence and discovery.
Unknown reserved versions, malformed operation identities and missing/wrong
discovery buckets hold. Ordinary reservations cannot author either reserved
owned or closed encoding, or downgrade an exact owned retry. Bounds include
space for the eventual retained closed encoding.

Ordinary proved release conditionally converts an exact live owned row to
`pv-claim-closed/v1/<operation UUID>`, pinning its complete ownership and bucket.
It never physically deletes the row, including on exact release retry. Thus a
captured absent-slot INSERT remains fenced after ordinary compensation. Legacy
live UUID claims retain their existing release behavior. Owned claim closure
uses the actual stored operation representation in its conditional predicate.

For a historical version-3 Namespace acquisition that wrote a live plain UUID,
the saved Namespace/source/head proof and exact UID/birth/operation/nonce/bucket
allow only a conditional upgrade to the owned encoding. A changed or foreign
row cannot be adopted, and a captured legacy release predicate loses after
the upgrade. This is neither bulk claim conversion nor fresh retained-slot
reuse. Coordinated initial alpha activation excludes incompatible development
binaries; applied migrations, Namespace owner formats and public APIs are
unchanged. Complete coordinating recovery remains held.

Retained reuse stores `SKUClaimBefore` with `SKUClaimPermission` in Namespace
owner format 4, optionally alongside a frozen head. The old descriptor pins
Namespace UID/exact SKU, Variant UID/birth, normalized operation UUID, nonce and
the derived discovery bucket. It must differ from the new claim image. Nested
unknown fields, incompatible format/presence, mismatched slot identity, empty
nonce, malformed UID/operation/birth and oversized complete owner records hold.
Formats 1/2/3 are unchanged when no before-image is present.

The prepared grant copies both descriptors and conditionally replaces only the
saved `closed A` row with `owned B`, pinning A's full ownership/bucket in the
predicate and writing B's identity/birth/operation/nonce/bucket. No DELETE or
absent-slot INSERT is allowed for reuse. Exact live-B retry is acknowledged;
changed, missing or malformed A is never re-read as a new permission.

Preparing recovery changes `closed A` directly to `closed B` before Namespace
release, revoking a possible unstarted reuse CAS. Coordinating claim cleanup
does the same only after the exact persisted source revocation; if B was already
granted, it closes the exact live B row instead. Closure/grant races conflict
and retry against the saved owner rather than replacing a foreign image.
Known closed-B retries preserve the row. Both a delayed A absent-slot INSERT
and a delayed B reuse CAS remain fenced after ordinary release acknowledgement.
Missing or changed slots retain Namespace ownership. This closes only the
source/claim slice, not head/clock/Translation/domain cleanup or public activation.

`ProductVariantNamespaceMutationStore.FreezeProductVariantNamespaceMutation`
persists the exact intended mutation under `PREPARING` ownership before handoff.
The complete owner-row CAS and stale handoff cannot both win. Source identity,
birth, Namespace UID, version, idle intent and before-token must still match.
A bound source requires its already-frozen head; nonempty claim keys require
the saved SKU permission rather than unrecorded future cleanup authority.
Operation/kind/identity/expected version must match the owner, and parent UID/
next epoch and claim keys must match its saved downstream descriptors.
Existing intent validation supplies shape, version and size bounds.

The native adapter copies the validated intent, including claim-key slices,
and retains candidate digest, revision and next version. Exact fresh-actor
freeze retries preserve the saved manifest after source drift; changed intent
or incompatible owner metadata cannot replace it. Later source and head grants
and pending-source revocation must match the complete manifest, not only the
source/operation identity. Preparing recovery and source abort retain it after
the source copy is cleared, so later cleanup does not lose intended mutation
metadata. This records intention, not clock or Translation grant authority.

Records with `MutationPermission` use owner format 5 in the existing column,
optionally with source-only, head, SKU or retained-SKU before-image permissions.
Formats 1/2/3/4 retain their prior encoding when no mutation is saved. Strict
version/presence/nested-field and permission consistency checks hold malformed
records; the complete owner remains bounded. Private attempts have the existing
five-second cooperative bound. No table, migration or public operation is added.
Coordinated alpha activation excludes incompatible development binaries.
Complete coordinating clock/Translation/domain cleanup, scheduling and public
lifecycle activation remain unfinished.

`ProductVariantSourceClockClosureStore.CloseProductVariantUnstartedSourceClock`
revokes only a captured idle source-clock grant. Its permission saves the
Namespace partition name, before epoch, coverage epoch and a distinct canonical
nonzero revocation epoch. The source mutation clock is partitioned by name,
including pre-birth arbitration; source lifetime remains independently proved.
The upstream owner must persist the permission before every possible grant.

The native five-second attempt conditionally replaces only the saved before
epoch while requiring empty ownership and exact coverage. It does not merely
clear ownership, which would reopen a captured before-epoch grant. A lost CAS
acknowledges only the exact saved revocation epoch with empty ownership and
unchanged coverage. Changed/started/foreign clocks conflict; malformed authority
requires repair and remains held. Exact fresh-actor retries retain the result.
Closure and the captured grant cannot both win, while later legitimate grants
remain possible. Coverage is not invalidated by fencing an unstarted grant.

This prerequisite adds no table, migration, Namespace owner format or public
operation. Started clock/Translation cleanup and complete coordinating recovery remain
unfinished. It is not authority to adopt a new clock image or release Namespace
ownership.

`ProductVariantNamespaceSourceClockStore.FreezeProductVariantNamespaceSourceClock`
persists the idle-clock permission under exact `PREPARING` ownership after
`MutationPermission` has been saved. It verifies unchanged source identity,
birth, Namespace UID, version, idle mutation and frozen before-token, then
captures the existing name-partition clock only if its owner is empty.
Namespace owner CAS and stale handoff cannot both win. A lost attempt retries
from the exact saved owner; known retries preserve the original descriptor
after clock drift rather than adopting a current epoch or owner.
Changed clock or mutation descriptors conflict. Busy/malformed clock and
changed source authority refuse without persisting invented permission.

Clock-bearing owner format 6 requires both `SourceClockPermission` and
`MutationPermission`, preserving optional head/SKU/retained-before descriptors.
Clock Namespace must equal the source partition name. Before, coverage and
revocation epochs are canonical; the nonzero revocation epoch is distinct
from the before epoch, and neither before nor revocation may substitute the
future source reservation nonce. Complete owner bounds and strict nested/
version/presence checks remain enforced. Versions 1/2/3/4/5 keep their previous
encoding when no clock permission is saved.

Preparation recovery closes the frozen source permission, any saved SKU
permission, and then the captured clock permission before exact Namespace
release. Both manifests remain in the retained closed owner. A started/changed
clock holds `RECOVERING` ownership rather than clearing foreign work.
Coordinating owners remain held. Preparation alone does not grant a clock;
started clock/Translation/domain cleanup and public lifecycle scheduling remain
unfinished. Attempts retain the five-second cooperative bound.
No table or migration is added. Coordinated alpha activation excludes
development binaries that cannot preserve format 6.

`ReserveProductVariantNamespaceSourceClock` consumes saved permission only under
exact `COORDINATING` Namespace ownership. Existing source identity/birth/scope/
version and its exact pending mutation/nonce must match; a saved head requires
the actual matching owned mutation bound to that nonce. Missing source grant,
unbound/foreign head or substituted owner metadata refuse.

Preparation constructs one bounded clock-owner record from the actual source,
retaining Namespace UID/name, Kind/name/API version, UID/birth and exact previous
Translation identity. Its cancellation token and future clock epoch are the
Namespace reservation nonce; `VariantNamespaceOperation` pins the operation ID.
The prepared attempt copies the clock descriptor and immutable encoded owner.
The same-row CAS consumes exact saved before epoch, empty owner and coverage
epoch; it cannot adopt changed coverage or a newer clock image. Captured
closure and grant cannot both win. A lost-CAS retry acknowledges only the exact
owned epoch/owner/coverage tuple. Fresh calls additionally requalify source/head
authority, so revoked source or foreign binding cannot acknowledge an old grant.

Owned clock markers require canonical nonzero operation/token UUIDs, Variant
source authority, non-creation/non-retirement shape and strict known fields.
Generic clock recovery, cancellation and release hold marked work rather than
erasing Namespace proof or choosing an independent source revocation nonce.
For older unmarked Variant-authority clocks, generic recovery also checks the
serialized Namespace owner and holds matching source UID/birth/partition/nonce
ownership. Legacy absent/null ownership retains existing recovery behavior.
Unknown Namespace ownership remains held.

This is a five-second bounded coordination grant, not source publication
authority, a clock release or completion of coordinating recovery.
Translation/domain cleanup, scheduling and public activation
remain unfinished. No migration, table, Namespace owner format or public
operation is added. Coordinated alpha activation excludes development binaries
that cannot preserve the owned clock marker.

`ProductVariantNamespaceSourceClockRecoveryStore.CloseProductVariantNamespaceSourceClock`
requires exact `COORDINATING` Namespace ownership with saved mutation/clock
permissions, unchanged source identity/birth/scope/before-version and an idle
source at exactly its saved revocation nonce. A pending mutation, arbitrary token
rotation or committed next version is not abort proof. The complete attempt is
cooperatively bounded to five seconds.

An exact unstarted before-epoch/empty-owner/saved-coverage clock uses captured
unstarted closure and preserves coverage. An exact started reservation-epoch/
owned-record/saved-coverage clock conditionally replaces epoch and coverage with
the saved revocation epoch and clears only that owner. The immutable expected
record is reconstructed from the same actual source/Translation identity used by
grant preparation; it does not adopt current clock metadata. Started closure
invalidates prior coverage, following the existing unproved source-write clock
contract. Only the saved revocation epoch, empty owner and either saved before
coverage or saved revocation coverage establish a closed retry. A foreign owner,
changed coverage/epoch or later legitimate grant remains untouched.

Captured grant and closure CASs arbitrate on saved authority; a grant that wins
before closure can then be closed as exact started work. A conflicted closure
retries under the same saved owner rather than rotating permission. Two fresh
actors converge on the same closure, and captured grants cannot replay afterward.
Bound-head and first-SKU composition preserve the pending head and Namespace
owner after source/SKU/clock closure. This capability does not certify
Translation/domain/head cleanup, release Namespace ownership or enable complete
coordinating recovery. No owner-format, migration, table or public API changes
are introduced.

`ProductVariantNamespaceRelationRecoveryStore.CloseProductVariantNamespaceRelation`
requires the exact saved `COORDINATING` owner, relation/mutation permissions and
unchanged source at its saved revocation nonce with no intent. Each saved SKU
permission must have its exact closed owner; each saved clock permission must
have one of its saved closed epoch/coverage images. A saved target permission
must have its exact stable revocation snapshot before head closure.
Missing claim evidence holds
cleanup. Missing/malformed clock evidence requires repair and is never
initialized by this proof-only read. The complete attempt has the existing
five-second cooperative bound.

The exact never-granted head closes at saved epoch + 1. A started head must
match the full reconstructed unbound or bound owned intent, including the
reservation nonce and current source's blocking binding. Pure reservation/binding
on a temporary source copy reconstructs evidence only; it makes no source write.
The existing pure abort finisher and full head CAS close started work at saved
epoch + 2, preserving blocker count, parent phase/version and coverage.
Terminating parents stay terminating; abort does not apply attachment/removal
deltas. Only those complete saved fenced snapshots establish known retries.
Changed counts/coverage/binding, committed source versions, foreign source
tokens and later head epochs refuse without altering authority.

Concurrent actors converge on the same closure. Captured pre-grant callbacks
either lose to unstarted closure or leave exact begun work that a retry closes;
captured grants and late binding cannot restore a closed head. Source/SKU/clock/
head closure still retains Namespace ownership and does not prove
Translation/domain cleanup, abandonment scheduling or complete coordinating
recovery. No table, migration, persisted owner-format or public operation is
added.

`ProductVariantTranslationTargetClosureStore.CloseProductVariantUnstartedTranslationTarget`
consumes a bounded `ProductVariantTranslationTargetPermission`: ProductVariant
target key, captured stable fence or explicit absent slot, and a distinct saved
canonical nonzero revocation token. Full encoded permission is bounded by
`MaxProductVariantIntentBytes`; stable evidence/birth and target scope must be
valid before storage. The upstream owner must persist the descriptor before any
target grant and remain held throughout closure.

For an existing stable fence, serialized full-row qualification and conditional
token-only update preserve the exact evidence, intent and nullable birth cells.
For an absent slot, conditional INSERT retains a stable empty fence at the
saved revocation token; it does not synthesize positive target evidence or
delete a row that a delayed INSERT could recreate. Only that exact resulting
stable snapshot acknowledges retries. Started work, changed evidence/birth,
foreign tokens/closure descriptors and malformed authority refuse. A missing
previously captured row is not reconstructed from stale evidence.

Captured INSERT/UPDATE grants race atomically with closure and cannot replay
afterward. Two actors converge on the saved closure. Later writers may consume
the new token normally; old permission then refuses. The complete attempt has
the existing five-second cooperative bound. This is only target-guard fencing:
pending target intents/discovery cells, source/material cleanup,
started owned target closure and complete
coordinating recovery remain unfinished. No table, migration, Namespace owner
format or public API is changed.

`ProductVariantNamespaceTargetStore.FreezeProductVariantNamespaceTarget`
requires an exact `PREPARING` Namespace owner with saved mutation and clock
permissions. Fresh freezing verifies the idle unchanged authoritative source
identity/birth/scope/version/token and saved idle clock epoch/coverage. It derives
the target key from the actual source and captures only absent or valid stable
target authority; positive evidence must match source UID/Namespace/birth.
One exact owner-row CAS saves the descriptor and generated revocation token
without granting target authority.

Persisted owner format 7 requires target, clock and mutation permissions and
preserves optional head/SKU/retained-SKU descriptors. Encodings without target
permission remain unchanged through formats 1..6. Strict recursive decoding,
scope/token/birth qualification and complete-owner encoded size bounds apply.
Target before/revocation tokens cannot substitute the source reservation nonce.
Exact retries retain the saved permission even after downstream drift;
descriptor substitution, stale handoff and concurrent handoff cannot replace or
omit the permission. Cancellation and invalid preparation fail before storage.

Preparation recovery without intended target-write permission first closes
source and saved SKU permission, then the
saved target guard, then saved clock permission before exact Namespace release.
Started, malformed or changed target authority retains `RECOVERING` ownership
and does not alter the target. Head/SKU/clock/target preparation composes without
granting or altering the saved head. Coordinating head cleanup additionally
requires the exact target closure; it cannot infer closure from absent target
authority. No target write/pending-discovery grant is introduced, and full
coordinating recovery remains held. This uses the existing owner column and
preserves applied migration ledgers; incompatible development binaries remain
excluded during coordinated alpha activation.

`ProductVariantNamespaceTargetWriteStore.FreezeProductVariantNamespaceTargetWrite`
extends preparing ownership with the exact intended future target fence and
generated write token. Fresh freezing requires saved target/mutation/clock
permissions, unchanged idle source identity/birth/scope/version/token, the saved
idle clock and exact captured target before-image. The intent ID is the saved
operation ID; source UID/version/birth and deletion/backfill shape are qualified.
Source-CAS proof is serialized from the actual source's private before identity,
not adopted from caller metadata. A supplied proof must match it exactly.

Owner format 8 requires all format-7 permissions plus `targetWritePermission`.
The future updating fence must exactly match the existing pure planner applied
to saved before authority and intended fields, except for its persisted token.
That canonical nonzero token differs from before, revocation and source
reservation tokens. Strict recursive shape checks include the proof document
and its serialized previous identity, Namespace scope, complete-owner encoded
bounds and target-intent bounds. Encodings without write permission remain
unchanged through formats 1..7.

The exact owner-row CAS arbitrates against handoff and other preparing actors.
Known retries return the saved token/proof even after downstream drift; intent
or descriptor substitution and stale handoff refuse. Fresh source/clock/target
drift does not alter saved ownership. Absent and retained empty target slots
save backfill-shaped intent without inventing positive evidence. No pending
record, discovery cell, target grant, source write or publication authority is
created. Abandoned preparing owners seal future pending/discovery authority
before release through the recovery contract below. Coordinating owners remain
held with `ErrProjectionNotReady` until complete cleanup is proven; this does not
enable coordinating recovery or change a migration, table or public API.

`ProductVariantNamespaceTargetWriteStore.ReserveProductVariantNamespaceTarget`
requires exact persisted `COORDINATING` ownership and format-8 permission.
Source must have the saved reservation nonce and exact frozen mutation, with
its saved head bound when present. Each saved SKU must have its exact live
owned claim. The source clock must have saved reservation epoch, reconstructed
owned JSON and unchanged coverage. Actual source before proof must match the
intended target's saved proof; unchanged version alone is insufficient.

Fresh target authority must match captured stable/absent before or the exact
already-begun future fence. Existing target pending/discovery preparation runs
with strict token preservation and recursive record decoding; it never adopts
another pending token or publishes discovery for foreign/closed/malformed
records. A known begun fence with missing pending authority requires repair
without reconstructing that authority. Interrupted prepared grants resume at the
saved token under the same qualified owner.

Captured grants use the full raw target name/token/phase/evidence/intent/birth
before-image CAS, or conditional absent-slot INSERT. Only the complete saved
begun fence acknowledges retry. Before evidence/birth changes cannot win under
the same token. Closure and captured grant arbitrate on the same saved guard;
a closure winner excludes delayed grants, while a grant winner requires separate
started cleanup. Two actors converge on the identical begun token and record.
Generic target begin, write recovery and pending maintenance hold the matching
Namespace-owned target slot rather than consuming or discarding its work.

Acquisition is cooperatively bounded to five seconds and preserves source
version/intent, blocker head and Namespace ownership. It grants no source
publication or target completion. Saved ownership format, tables and migrations
remain unchanged; exact started target/pending/source/material cleanup and
complete coordinating recovery are still required.

`ProductVariantNamespaceTargetRecoveryStore.CloseProductVariantNamespaceTarget`
requires exact saved `COORDINATING` or `RECOVERING` ownership with target/write
permissions, unchanged source at its saved revocation nonce with no mutation, and literal
actual source before proof matching the saved intent. The source clock must
match the saved idle before tuple, exact reconstructed owned reservation tuple
or exact saved closed tuple; foreign clock evidence holds cleanup.

The complete saved stable revocation snapshot acknowledges retries. Exact
unstarted before authority uses captured target closure; a grant that wins that
CAS is retried through started cleanup within two bounded passes. Started
authority must match the complete saved future fence and its strict-decoded open
pending record, including expected before token. Missing pending authority
requires repair without reconstruction; closed/foreign authority conflicts and
malformed authority requires repair.

The existing pure abort planner validates restoration before replacing its token
with the saved revocation token. Full raw before-cell CAS changes only token,
phase and intent; literal evidence and nullable birth remain untouched. Evidence
older than the intended source version remains held rather than fabricating
new positive evidence or weakening abort validation. Exact closed retries,
two actors, interrupted CAS retry and captured grant replay are covered, along
with source/clock/intent/birth/pending drift refusal and bound-head/SKU
composition. Cancellation and invalid descriptors fail before storage; the
attempt uses the existing five-second cooperative bound.

Target guard closure does not close pending/discovery authority, saved SKU,
source clock, blocker head or Namespace ownership. Complete coordinating
recovery remains held until those permissions are independently closed. No
owner format, migration, table or public API changes.

`ProductVariantNamespaceTargetPendingRecoveryStore.CloseProductVariantNamespaceTargetPending`
requires the same exact coordinating or recovery owner, saved source
revocation/no mutation, actual source before proof and qualified idle/owned/closed clock as target guard
cleanup. The target must already be the complete saved stable revocation
snapshot; this method cannot close an open target on the caller's behalf.

The saved future fence and expected before token determine the complete pending
record. Strict recursive decoding rejects malformed authority; any different
record conflicts, including already-closed foreign authority. An exact existing
open record is closed by CAS on its literal raw document and `closed=false`,
without remarshal or proof substitution. Exact closed records acknowledge retry.
If no record exists, conditional INSERT retains that exact descriptor already
closed, so a delayed open INSERT cannot resurrect its saved target permission.
Missing authority is sealed from persisted owner permission, not inferred from
an absent discovery page or fabricated from current material.

Two bounded passes arbitrate against pending preparation and closing actors;
the complete attempt has the existing five-second cooperative bound.
Cancellation/invalid descriptors fail before storage. Native fixtures cover
unprepared stable/absent target slots, interrupted INSERT/flag-update retry,
two actors, actual pending preparation/closure races, literal proof preservation,
source/clock/target drift and foreign/malformed pending authority refusal.
Bound-head/SKU composition retains unrelated guards.

Only pending authority is closed. The existing discovery reservation is retained;
a preparer that passed its open-record check before closure may publish a late
cell. Namespace ownership remains held until independent discovery retirement,
remaining saved permission closure and complete recovery. No owner
format, migration, table or public API changes.

`ProductVariantNamespaceTargetDiscoveryRecoveryStore.CloseProductVariantNamespaceTargetDiscovery`
requires exact saved coordinating or recovery ownership, unchanged revoked source/no
mutation, actual source before proof and qualified clock. The target must
already match its complete saved closed guard, and strict-decoded pending
authority must be closed and equal to the complete saved future fence and
expected before token. Missing pending proof requires repair; foreign/open
proof conflicts and malformed proof requires repair. It does not close those
permissions on the caller's behalf.

The existing pending-index key, deterministic operation-ID token/entry and
canonical saved record size determine the reservation request. The bounded
reservation helper consumes an existing exact placement or allocates a
never-prepared slot before retirement; it cannot adopt a foreign reservation.
The existing index remover retains a retired cell and Removed reservation.
It does not physically delete that cell, so captured absent-cell INSERT and
commit callbacks cannot recreate work while Namespace ownership remains held.
Missing cells receive retirement rather than certifying cleanup from absence.
Retries recover interrupted reservation/retirement through existing bounded
index machinery, with the existing five-second cooperative attempt bound.

Native fixtures cover existing and never-prepared placements, exact retries,
closing actors, commit/retirement races, missing-cell drift, captured absent-cell
CAS replay, interrupted retirement, foreign placement refusal and bound-head/
SKU composition. Invalid/cancelled calls fail before storage; source/clock/
target and foreign/malformed pending proof refuse without altering authority.
Shared Namespace maintenance anchors remain reusable and are not removed.

This closes only pending discovery permission. It does not release Namespace
ownership or certify complete source/material/claim/head/clock cleanup,
source-less creation, recovery scheduling or public activation. Complete
coordinating recovery remains separate. No owner format, migration, table or public
API changes.

`RecoverProductVariantNamespaceOperation` now completes abandoned `PREPARING`
format-8 owners without intended grants. Its exact owner-row CAS first claims
`RECOVERING` against coordinating handoff. It closes unstarted source/SKU and
target permission, seals the saved future pending record, retires its
deterministic discovery placement, then closes the saved idle clock before
the exact Namespace release CAS. The complete future descriptor remains in
closed ownership. The never-granted relation head stays unchanged.

Target cleanup source qualification accepts exact retained recovery ownership
without weakening coordinating-only grant qualification. Phase changes alone
cannot grant source/clock/target authority. Source version/material and actual
before proof remain unchanged; source revocation and retained target/pending/
clock closures exclude original source/target grants after Namespace release.
Foreign or started authority is preserved and retains recovery ownership;
interrupted cleanup resumes from exact retained permissions. No absent
discovery page certifies cleanup.

Native fixtures cover stable/absent/empty targets, interrupted retirement,
recovery/handoff and pending preparation races, foreign pending authority,
retained descriptor/source version, captured source/pending replay and head/SKU
composition. Existing formats 1..7 preserve their recovery behavior. This is
preparation recovery only; coordinating cleanup requires its own complete proof.
No owner format, migration, table or public API changes.

`RecoverProductVariantNamespaceOperation` additionally completes a narrowly
qualified coordinating `STATUS` abort. The saved STATUS manifest must contain
a candidate digest and no old/new claim keys; no first-SKU permission may be
present. The complete format-8 target intent must be neither deleting nor
invalidating. Native STATUS publication writes only resource version/status,
not claim or assignment authority, so no domain reconstruction is inferred.

Before source revocation, the pure target abort planner must restore the saved
future grant to the exact closed target image. This also covers a captured grant
that races recovery; stale before evidence refuses without touching the source.
Exact source abort then excludes publication at the old version. Target closure,
retained pending closure, deterministic discovery retirement, clock closure and
optional head closure must all succeed before the shared exact owner release
CAS. Parent phase/blockers/coverage and assigned claims remain unchanged.

Interrupted cleanup retains coordinating ownership and exact retries resume;
closing actors may conflict and retry the retained closed owner. Foreign or
malformed pending authority retains ownership and is not overwritten. An
already-advanced source version refuses abort and preserves accepted material;
committed STATUS instead follows the separately qualified completion path;
other coordinating mutation kinds remain unimplemented.
Fixtures exercise absent/stable/empty and unstarted targets, two actors,
interrupted discovery, saved SKU preservation, bound-head/source/clock/target
replay, stale evidence, advanced source material and foreign/malformed pending
authority. No owner format, migration, table or public API changes.

`ProductVariantNamespaceSourceRecoveryStore.CloseProductVariantNamespaceStatusSource`
closes only a proved committed STATUS source under exact coordinating ownership.
It requires the narrow saved format-8 STATUS manifest, reads exactly the
manifest's next source version without substituting the persisted permission,
and verifies Kind/API version, literal source-identity proof and candidate
digest. An open source must retain the reservation nonce and complete saved
mutation; the current owned/bound head and positive status evidence are
requalified before the existing full-cell source closure CAS.

Closure sets only the saved revocation nonce and clears mutation/pending-source
authority. Published STATUS/resource version, authored material, assignment,
claims and parent head remain unchanged. Retried closed sources must still
match the exact owner/version/digest/before identity; their receipt does not
certify any other guard. Uncommitted/later source versions, foreign nonces,
altered status and invalid/cancelled descriptors refuse. Native fixtures use
actual STATUS publication, two closing actors, late callback replay and a bound
blocking parent, and verify retained coordinating ownership and target/head
authority. This primitive does not itself complete committed
target/clock/pending/head settlement or Namespace release.
No owner format, migration, table or public API changes.

`ProductVariantNamespaceTargetRecoveryStore.CompleteProductVariantNamespaceStatusTarget`
requires the exact committed STATUS source receipt: saved owner, next source
version, candidate digest, literal source identity, revocation nonce and no
mutation. The saved idle/owned/closed source-clock tuple must still qualify.
The shared material digest hashes actual stored spec/body bytes; derived
UID/Namespace/name/version/generation/revision evidence must satisfy the saved
future target's pure completion plan. Caller-supplied intent digest is not proof
of current material by itself.

Strict-decoded pending authority must contain the complete saved future fence
and expected before token. Missing/malformed authority requires repair; foreign
authority conflicts. A begun target requires open pending authority. Full
raw-cell CAS publishes the accepted source evidence and birth while replacing
the saved future token with its revocation token. An exact already-published
completion image, including an exact closed pending record, instead receives
token-only CAS so literal accepted evidence/birth remain unchanged.
Exact revoked-image retries succeed, including interrupted attempts and closing
actors. Same-token evidence drift, foreign clocks and wrong material digest
refuse without changing target or releasing Namespace ownership.

Native fixtures cover actual STATUS publication/source closure, begun and
already-published completion, literal evidence, interrupted CAS, two actors,
wrong digest, missing/closed/foreign/malformed pending authority, clock/target
drift, captured grant replay and a retained bound blocking parent. Invalid/
cancelled inputs fail before storage. Pending/discovery, clock, head and
Namespace release remain independently qualified steps.

Root `RecoverProductVariantNamespaceOperation` first reads the saved old source
version. Only a coordinating narrow STATUS manifest may instead qualify its
exact committed next version with the saved status digest and literal source
identity. Grants continue to require the original expected version; settlement
does not manufacture new write authority. The old-version path retains its
abort preflight and source CAS arbitration. The committed path closes the source
and completes the target, then both paths close retained pending authority,
retire discovery, close the clock, settle any saved head and perform the exact
Namespace owner release CAS.

Committed head qualification reconstructs only the saved bound grant using
STATUS's unchanged binding and original expected version in a memory copy.
Authoritative committed source material/version remain unchanged.
`FinishProductVariantRelation` receives the actual closed committed source;
blockers, parent phase and coverage remain unchanged while the head epoch
advances beyond captured grants. Exact already-closed head/clock receipts allow
root resumption without reopening authority.

Native root fixtures cover headless and blocking-parent STATUS, competing
actors, interruption before target/pending/discovery CAS, already-closed source,
target/clock/head receipts, literal already-published target evidence, foreign/
malformed pending refusal, later Namespace operations and captured replay.
Invalid pending authority retains the exact coordinating owner and is not
overwritten; accepted STATUS survives partial cleanup. No owner format,
migration, table or public API changes.

The same root cleanup now admits uncommitted authored UPDATEs with a saved
candidate digest, no old/new claim keys or first-SKU permission, and complete
non-deleting/non-invalidating future target authority. Only the exact saved old
source version qualifies for abort; a next UPDATE version instead requires the
distinct committed authored proof below. Arbitrary version bumps authorize
neither path.
The pure target-restoration preflight still precedes source revocation.
Source abort/full-cell CAS then excludes captured authored publication before
target/pending/discovery/clock/optional-head closure and exact Namespace release.

UPDATE abort fixtures cover absent/stable/empty and unstarted targets, independent
root actors, interrupted discovery, stale before evidence, foreign/malformed
pending authority and a bound parent with a retained blocker. A real authored
publication with an unproved future material digest retains source/ownership.
Concurrent publication versus abort admits either source-CAS winner without
discarding accepted material. Captured authored and target grants cannot revive
an aborted operation; assigned SKU claims and the entire old source envelope
remain unchanged. This reuses the saved owner format and existing private
interfaces.

Committed no-claim UPDATEs share the existing internal source/target completion
helpers; the STATUS-only private interface methods remain STATUS-only. The
settlement reader additionally accepts UPDATE only after exact saved owner,
next version, Kind/API version, literal source identity, Product binding and
authored candidate digest qualification. A nonterminating source, valid source
indexes and unresolved readiness are required. Positive readiness needs separate
parent/pricing evidence and is not inferred from an authored digest.

`ProductVariantMutationDigest` normalizes authored update timestamps to UTC
milliseconds, the precision persisted by Scylla. Candidate and stored source
therefore retain the same proof across timestamp encoding, including authored
sub-millisecond timestamps and non-UTC offsets; a different persisted
millisecond still changes the digest. The digest domain and owner formats do
not change. Retained development intents created with a lost nanosecond-based
digest cannot be reconstructed from their millisecond source. They remain held
for explicitly reviewed fix-forward handling during coordinated alpha
activation; do not rewrite their saved digest or invent discarded precision.

Before closing an open UPDATE source, the shared source-derived target plan must
match the complete saved future intent, including actual spec/body digest.
Full-source CAS closes only the saved operation/nonce. Exact closed-source
receipts requalify authored material/binding/readiness. The ordinary complete
target raw-CAS/token-only receipt path then publishes accepted
version/generation/revision evidence; pending/discovery, clock and optional
committed head settle before exact Namespace release. Parent blockers/phase/
coverage and the complete accepted source envelope remain unchanged.

Native cases use actual authored publication for headless and blocking-parent
root completion, two recovering actors, interruption before target/pending/
discovery CAS and captured replay. Changed body, positive readiness, foreign
nonce, later source version, wrong future digest and foreign/malformed pending
authority retain Namespace ownership and do not overwrite accepted material
or unproved authority. Claim-changing and other-kind recovery remain held.
No new public API, private interface, owner format, migration or table.

Root abort additionally accepts first-SKU UPDATE only with a saved candidate
digest, no old claim keys, exactly one new `sku:<saved value>` key, its complete
saved SKU permission and non-deleting/non-invalidating target permission.
The unchanged old-version source must still be unassigned for abort.
Target-restoration preflight precedes source revocation; exact
`CloseProductVariantNamespaceSKUClaim` then retains the closed claim receipt
before target/pending/discovery/clock/optional-head cleanup and Namespace release.

An unstarted slot receives a positive closed row, fencing captured delayed
acquisition. Existing retained before-image replacement uses the same saved
conditional permission, including after interrupted closure. An already-live
foreign owner conflicts without being overwritten. Assigned source SKU, advanced
versions and unsupported claim shapes cannot enter this abort path.
Native bound-parent cases cover started/unstarted and retained slots, competing
root actors, interruption after source/claim closure, captured claim/head/clock
replay, foreign claim ownership and actual committed first-SKU publication
preservation when the saved future material proof is incomplete. Blocker counts/
phase/coverage remain unchanged; accepted material and foreign authority are
retained.

Committed first-SKU UPDATE instead enters shared authored completion only after
the accepted SKU matches its saved permission and fresh exact live claim.
UID/birth/operation/write fence, Namespace-owned claim form and valid discovery
bucket must all match; missing/closed/foreign/corrupt authority cannot qualify.
The committed source reader repeats this proof for closed-source receipts and
downstream completion. Committed head settlement additionally requalifies live
claim ownership rather than requiring the closed claim used by abort.

The shared complete source/target/pending/discovery/clock/head/root path then
preserves the assigned source and live claim; it never compensates or closes
accepted SKU ownership. Native cases cover headless and blocking-parent
publication, two recovering actors, interrupted completion with retained claim,
exact retries, captured source/head/clock replay and missing/foreign/malformed
claim refusal before source closure. No public API, private interface, owner
format, migration or table changes. Automatic scheduling, combination and
other-kind recovery remain unfinished.

`RecoverProductVariantNamespaceFencePage` dispatches a same-scope, same-epoch
coordinating owner to `RecoverProductVariantNamespaceOperation` rather than
unconditionally returning projection-not-ready. The store still owns all
mutation-shape, material and guard proofs; discovery alone authorizes nothing.
Unsupported shapes, source conflicts and malformed authority retain per-item
holds while bounded discovery advances. Transport/cancellation failures return
no saveable page, so interrupted cleanup retries from retained authority.
Already-closed owners remain no-ops. Native pages exercise actual committed
authored UPDATE, committed first-SKU UPDATE and old-version abort; unsupported
coordinating legacy owners remain held. This is a private bounded adapter, not
durable automatic scheduling or public lifecycle activation.

Root coordinating abort additionally admits `TERMINATE` with its exact saved
old-version source, matching mutation permission, no old/new claim keys, no new
SKU permission and complete non-deleting target intent. This is separate from
committed recovery eligibility: it does not require an authored/status digest
for an unpublished termination. A next-version termination instead requires
the completion proof below. An invalidating target may be aborted only when
the same pure restoration preflight proves its exact saved before image.

Existing source abort/full-cell CAS excludes captured termination publication.
Target/pending/discovery/clock/optional-head settlement and exact Namespace
release then preserve the complete old source, assigned claims and parent
phase/blockers/coverage. A terminating parent retains its blocker. Missing,
foreign or malformed authority and stale before evidence remain held.
`REMOVE`, permanent UID retirement and material/domain
cleanup are not admitted by this eligibility.

Native cases cover absent/stable/empty/unstarted and invalidating targets,
interrupted cleanup, competing actors, captured publication versus abort,
retained assigned SKU, stale evidence, foreign/corrupt pending and actual
accepted-termination refusal. Bound cases verify active/terminating parent
preservation, captured grants and accepted source/head/Namespace retention.
No owner format, migration, table, public API or private interface change.

Committed `TERMINATE` shares internal committed settlement, without broadening
the STATUS-only private interface methods.
`readProductVariantNamespaceCommittedSource` reuses
`validateProductVariantTerminationCompletion`: exact saved next source version,
deletion timestamp, foreground finalizer and termination status that remains
unchanged under the existing pure termination merger. It additionally checks
Kind/API version, exact literal before source-identity proof, immutable Product
binding and source indexes; a headless source must remain unresolved.

The open source must retain its saved reservation nonce and exact mutation,
with current owned/bound parent proof. Before source closure, the saved
complete future target plan must qualify; positive completion requires actual
source spec/body to satisfy its saved material digest. No authored or
STATUS digest is substituted for termination proof. Existing full-cell closure
then retains accepted deletion time, finalizers, status, material, generation
and version. Closed-source reads repeat termination qualification. The existing
target completion/receipt, pending/discovery, clock, optional committed parent
head and Namespace release steps preserve claims and parent blockers, including
a terminating parent's phase and coverage.

An invalidating termination target uses the existing nil-evidence completion
plan instead of publishing positive source-derived evidence. It does not infer
material validity or require a positive source digest. Shared full-cell CAS
clears target evidence and persists a NULL birth, not a zero-valued timestamp;
already-published empty receipts instead use token-only CAS, preserving literal
evidence and nullable birth cells. Exact closed empty targets qualify all
remaining pending/discovery/clock/head/root settlement normally.

Native cases use actual headless/bound publication, root actors, interruption,
published-target receipts, precise deletion timestamps, assigned SKU retention,
bounded recovery pages and captured replay. Missing deletion/finalizer,
inconsistent readiness, changed material, foreign nonce, later version and
foreign/corrupt pending authority retain ownership. A corrupted closed-source
receipt also refuses resumption. Invalidating cases additionally cover actors,
interruption before target/pending/discovery CAS, a bound parent, literal
already-published null evidence and absence of a positive digest. This is not
final removal or permanent UID retirement. No owner format,
migration, table, public API or private interface change.

Unpublished `REMOVE` has separate abort-only root eligibility: matching saved
mutation, no old/new claim keys or SKU permission, and complete deleting target
authority. Its mutation has no next resource version, following the existing
retirement contract. The pure target-restoration preflight still must prove the
exact saved before image before revoking the source. A frozen absent before
image is restorable only through the Namespace-owned removal path: the complete
saved future write must revalidate against that image, source CAS revocation
must exclude captured retirement before target closure, and full target-cell
CAS returns to stable absence at the saved revocation token. It creates no
positive evidence or target birth and does not relax generic Translation abort
proof.

An existing stable empty target is also admissible only through the
Namespace-owned deleting-write planner. Frozen Namespace/source authority
supplies ownership independently of positive target evidence; the target's
complete before token/image still qualifies capture and every reservation
CAS. The saved future write preserves its exact prior birth, including an
unknown earlier birth, instead of assigning the source's birth. Abort
revalidates that plan, revokes the source first, and closes the exact target
with token/phase changes only, preserving literal null evidence and birth.
No positive material evidence is synthesized, and generic Translation write/
abort planners remain unchanged. Stale or contradictory before evidence
remains held.

Existing full-cell source abort excludes captured retirement; target/pending/
discovery/clock/optional-head cleanup and exact Namespace release then preserve
the entire terminating source, assigned claims and parent blocker. Aborted
parent settlement does not apply the reserved `-1` blocking delta and preserves
active/terminating parent phase and coverage.

An actual source-retirement CAS instead sets retained retirement authority and
rotates the token without incrementing resource version. The ordinary source
reader refuses that row, so root abort preserves it and retains Namespace,
target and parent authority. Neither a matching old resource version nor a
missing public source proves abort. Concurrent source retirement versus abort
admits either CAS winner without reviving or deleting accepted retirement.

Committed `REMOVE` settlement reads retained raw authority through a separate
strict retirement qualifier; ordinary live reads still refuse it. Exact owner
epoch/raw image, source UID/birth/Namespace/name, unchanged old resource version,
Kind/API version and literal saved source proof qualify. Retirement requires
closed mutation/discovery cells, a rotated nonempty fence, deletion timestamp
and allowed finalizers. Binding/indexes, the saved owned head and headless
unresolved readiness also qualify, including on closed-source retries.
Full-source CAS pins finalizers and all captured authored/protected metadata
while changing only the retirement fence to the saved revocation fence.
The existing nil-evidence target completion clears evidence and stores NULL
birth; token-only completion preserves literal already-published empty receipts.

After these source/target receipts, root requalifies the exact owned retired
source, saved source revocation fence and closed target, then reuses permanent
UID retirement publication. The UID locator and expected unchanged version
must agree; the existing marker must retain the exact Namespace/birth.
Conflicting UID scope/birth is never overwritten. Interruption before UID
publication leaves no retired receipt; retries requalify source finalizers and
target pending authority. Existing receipt publication remains idempotent.
A lost post-publication acknowledgement retains the durable UID marker and
Namespace owner; retry requalifies and resumes without compensation.

Root recovery deliberately remains `ErrProjectionNotReady`.
Receipts alone cannot release pending/discovery, clock, head/blocker, claims or
Namespace ownership: they are not complete claim/material/domain cleanup.
The separately qualified stages below settle derived entries, claims and the
bound head/clock, but not complete domain/root authority. Missing authority, substituted
proof, wrong Kind/later version, reused reservation fence, unclosed discovery
and foreign finalizers refuse settlement without clearing target authority.
Captured retirement cannot republish after source receipt closure.

Retired Repository-membership cleanup now follows those receipts. It rechecks
the exact owned retired source, saved source revocation fence, closed target
and permanent UID Namespace/birth before using the existing single-row
`resources_by_repository` deletion helper. The key uses authoritative
Repository UID, existing fixed shard, kind and retired source UID; permanent
UID retirement prevents a delayed delete from erasing a replacement's entry.
Unrelated members are preserved, and both retained source authority and its
UID locator remain available for subsequent cleanup. Pre-delete interruption
retains the member and UID receipt; a lost post-delete acknowledgement retains
the absence and exact Namespace owner. Retry is idempotent.
This only clears one derived index entry, not full domain/root authority.

Outgoing owner-reference cleanup follows through the existing exact dependent
key helper, requalifying owned retired source, saved source fence, closed target
and permanent UID Namespace/birth. Each root turn processes at most
`MaxOwnerDependentPageSize` (100) retained owner references, using each reference's
explicit Repository UID or the source fallback and exact blocking flag.
The existing Namespace owner optionally persists `retiredOwnerCleanup` with the
SHA-256 of the literal retained owner list and its next array index. The private
codec advances to format 9 only when this progress exists; formats 1–8 remain
readable. Progress requires complete saved REMOVE grants and COORDINATING or
CLOSED phase, a lowercase 64-hex digest and a positive bounded index.
Strict retired-source qualification byte-bounds the retained list before source
decoding or any source/target receipt publication, not merely at page deletion.
Oversized metadata retains the original target, Repository member and Namespace
owner. Digest disagreement or an
index beyond the retained list refuses deletion. Cursor-bearing operations
always require committed retirement qualification, never old-version abort.

Only successful page deletions precede the same-epoch, pending=1, exact raw
owner-image CAS that saves progress; other saved grants remain unchanged.
Before-save interruption repeats idempotent deletes, while after-save lost
acknowledgement resumes from the saved index. A concurrent CAS loser retains
ownership; no stale in-memory owner is used for later guard release.
Unrelated dependent UIDs, retained source/UID locator, incoming dependencies,
claims, head/count/blocker and Namespace authority remain. Completed cursor
progress is not general protection against late uncooperating legacy writes.
Saving a page now ends that root turn even when it reaches the last reference;
later cleanup must reload the changed raw owner.

After the forward outgoing pass, the shared attachment verifier performs a
bounded second pass over retired effects before claim cleanup. Exact negative
marker/material/marker checks under the same Namespace epoch require permanent
UID retirement and repair reappearing derived material with the existing
retired writer. A newer or malformed marker stays held, not replaced.

Large lists checkpoint at most `MaxOwnerDependentPageSize` references per turn
in the existing `retiredOwnerCleanup.verified` offset. Owner format 14 requires
a positive verification offset bounded by the completed forward offset;
earlier formats cannot carry it, and older readers fail closed on format 14.
Source-list digest and complete forward completion are rechecked before work.
Premature verification, invalid ranges or a changed list refuse rather than
resetting progress. The same complete-old-owner/epoch/pending CAS saves each
verification page and ends that turn. A failed checkpoint replays, an applied
but unacknowledged checkpoint resumes, and another actor can continue without
overwriting saved permissions. Small lists are rechecked in the claim-cleanup
turn without another persisted verification page.

The native stale-first-page regression reproduced claim release while an
earlier derived dependent still existed. It now repairs that entry and retains
claims until the backward pass completes. Failed/lost checkpoint, competing
actor and premature-progress cases are covered, alongside existing live
publication and bound/unbound retirement contracts. These traversal receipts
are not complete current-material/domain certification; committed REMOVE
Namespace release remains held.

After an empty or fully verified outgoing list, retired claim cleanup
requalifies owned source, revocation fence, closed target and permanent UID
proof. The existing bounded incoming-blocker lookup holds claim cleanup when
positive; an empty projection result is not certification of complete domain
coverage or permission for complete domain/root release. A nonempty selection with
unknown (`NULL`) assignment stays held, while explicit empty assignment and
no-selection sources may proceed. A nonempty assigned hash is already checked
against the source's binding and canonical selections by strict source decoding.

All present name/SKU and assigned-combination claims are preflighted for the
retired source UID and exact birth before any release. Foreign ownership or
malformed authority stays held. Existing retired-claim helpers recheck retained
retirement/UID evidence, then conditionally close native name/SKU slots or
delete legacy slots and the exact canonical combination claim at the captured
operation/fence/discovery image. Missing slots after permanent retirement allow
idempotent retry, not cancellation of a live source. Name/SKU closure receipts
retain their original identity; unrelated claims are not touched.
The inactive retired source retains its assigned hash as evidence rather than
being rewritten into fabricated live non-assignment. Before/after-release
injection covers interruption and acknowledgement loss, including combination
release followed by a still-held name claim. Two actors can resume without
compensation.

After retired claim cleanup, bound-source recovery closes its saved source
clock and settles the parent through `FinishProductVariantRelationRetirement`
with strict retained retirement evidence. It reconstructs the exact saved
pending/bound head grant and uses the existing conditional head CAS, applying
the committed REMOVE delta of -1 rather than ordinary or aborted completion.
The final head is the saved before image with epoch +2 and blocker count -1.
Parent phase, resource version, coverage and all sibling blockers are preserved;
the operation and intent are cleared. Saved zero blockers or exhausted epochs
cannot qualify a completion.

Lost-acknowledgement retries recognize that exact final head or a qualified
later settled writer with the same count/coverage/phase, not an abort-shaped
unchanged-count completion. Advanced heads pin fresh matching parent authority.
Strict retired-source qualification additionally requires the saved source
revocation fence, no source mutation, a qualified completed source clock and
permanent UID Namespace/birth. Callers still
qualify the closed target and exact current Namespace owner. Source qualification
does not recurse through target qualification. Generic committed source closure
and non-REMOVE head settlement retain their existing qualification paths.
Pre-CAS interruption preserves the pending blocker; post-CAS acknowledgement loss
preserves the decreased head and exact Namespace owner. Two actors can resume,
and repeated recovery cannot decrement again. Captured relation and source
publication grants remain fenced.

Native cases additionally cover sibling count 3 becoming 2, observed incoming
blocker hold/resumption, later completed epochs and changed count/coverage/version/phase,
missing or conflicting UID receipt, changed clock and foreign finalizer.
These checks alone do not certify complete incoming/domain coverage. Separate
retired-domain proof qualifies target pending/discovery, headless clock closure
and exact Namespace release; incomplete proof still returns
`ErrProjectionNotReady`.

Native cases cover headless/bound and terminating parents, root actors,
interruption, one-row discovery, retained SKU, saved absent/empty before images,
stale evidence,
foreign/corrupt pending authority, captured replay and actual retirement
arbitration. A 103-reference fixture additionally covers two bounded turns,
explicit/fallback Repository routing, blocking/nonblocking references, two actors,
before/after-progress-save failure, changed list, invalid digest/index and attempted
live-source substitution. Retired claim cases cover legacy/native slots,
unrelated claims, unknown/explicit non-assignment, incoming blocker removal,
foreign UID/birth/name/combination ownership, corrupt owner/canonical bytes,
already-absent combination, active/terminating parent and retry after the last
outgoing-owner page. Final private domain settlement additionally covers bound
and headless removal, retained owned combinations, real later Product status
writers, final-release faults and lost acknowledgements. Retained conversion
and public activation remain incomplete; no migration, table, public API or
private interface change.

Unpublished ATTACH recovery reuses the coordinating old-source abort pipeline
only with a saved relation grant, matching mutation kind, no old/new claim keys
or SKU grant, and a complete non-deleting, non-invalidating target write.
Exact old-version qualification and source-fence revocation precede target
restoration and source-clock/parent closure. The reconstructed pending head's
ATTACH delta is +1, but aborted settlement restores its saved blocker
count. It does not publish a Product binding or change source ResourceVersion.

Native cases use the actual private source-publication CAS with qualified
parent authority, not a fabricated committed source. Coverage includes old
unbound abort, two recovery actors, interruption before target abort, accepted
source retention and an actual publication/recovery race. Captured publication
after abort is non-applied. If publication wins, old-source recovery cannot
compensate the real RV8/bound source.

Committed no-selection ATTACH now qualifies explicit empty (not NULL)
combination assignment, exact parent-UID discovery bucket and the literal saved
pending head, including before count, version, coverage and the bound source
fence. The grant's delta is +1 and `WasBlocking` is false. Digest, immutable
identity/binding, source birth, raw Namespace owner and target source proof
remain checked by the existing committed pipeline. A substituted otherwise
valid pending head is not the saved grant. Selection-bearing attachments remain
unsupported by this qualification.

Matching target material permits source revocation and target completion at the
accepted RV8/birth through the existing conditional helpers. Root deliberately
returns `ErrProjectionNotReady` after the parent settlement below; target pending/
discovery and Namespace authority remain held for complete domain proof. Wrong target digest,
unknown assignment or changed head authority cannot close accepted source
authority. Interrupted target publication, independent/concurrent actors and
repeated recovery preserve the accepted source envelope/binding and never take
old-version compensation. The existing maintenance worker also resumes these
qualified recovery stages automatically while retaining the Namespace hold.
Captured publication remains non-applied.

Target-write freezing now retains the authoritative source Generation in the
version-10 Namespace owner. This is storage-derived, not authored input.
Committed ATTACH must preserve that exact Generation before source closure or
target evidence publication. Changed Generation returns `ErrRepairRequired`;
a retained owner without frozen Generation returns `ErrProjectionNotReady`.
Neither path rewrites the source, target or head, invents missing evidence from
the committed source, or releases Namespace ownership. Earlier owner formats
remain decodable for their existing recovery paths; complete attachment
activation still requires retained-state conversion and domain/root proof.

Committed ATTACH also obtains the current parent options through the existing
bounded UID/name/birth/Namespace/version-qualified reader before source closure.
Empty child selections do not bypass the strict keyed parent codec. Legacy,
mixed and explicitly null options return `ErrRepairRequired` without changing
the source intent, target, head or Namespace owner. Valid nonempty offered
choices remain compatible with empty selections: this adds no completeness
policy or combination reservation. This snapshot check does not replace
cooperating Product/domain writers or complete root settlement.

The same committed no-claim path now handles locally valid partial selections
and unoffered option/choice keys, matching private option-attachment publication.
It decodes the current keyed parent and source selections and requires explicit
empty assignment. `ResolveProductVariantOptionKeys` must not produce a complete
combination. Binding settlement preserves authored keys and unresolved status;
membership failures are not readiness evidence. A now-complete selection stays
held rather than closing an unclaimed operation. Native cases cover committed
and automatic partial recovery, unknown option/choice keys, captured publication
after settlement/abort, and a complete-unclaimed refusal preserving every owner.
Complete-combination reservation/recovery and full domain/root release remain
unimplemented by this path.

After source/target receipts, committed ATTACH closes its saved source clock and
reconstructs the saved pending/bound head grant directly, without fabricating an
old unbound source from accepted ownership. The existing relation finisher applies
the committed +1 delta through exact head CAS. The completion is the saved before
image with epoch +2 and blocker count +1; phase, version, coverage and sibling
blockers are preserved. Overflow or exhausted epochs cannot qualify completion.
The same bounded completion-image helper preserves REMOVE's existing -1 rules.

Retry accepts only that exact attachment completion backed by the saved revoked
source fence, no source mutation and exact closed source clock. A same-epoch
unchanged-count abort image cannot qualify. Before-CAS interruption leaves the
pending grant; after-CAS acknowledgement loss preserves the increment and
Namespace owner. Two actors and repeated recovery cannot increment twice, and
captured head grants cannot reopen settlement. Native cases also cover sibling
count 3 becoming 4, a substituted abort image, changed clock and foreign source
fence without compensation. Target pending/discovery and Namespace ownership
remain held: this is not complete domain/root settlement.

After parent settlement and before any derived publication, committed
no-selection ATTACH requires the exact UID locator and a positive current live
UID receipt. The existing thin readers must prove the accepted Namespace and
birth; locator birth is compared explicitly with the accepted source.
Missing locator/receipt or retired/unknown receipt returns
`ErrProjectionNotReady`; contradictory Namespace/birth returns
`ErrRepairRequired`. This is read-only qualification, not permission to rebuild
immutable identity from source or projection evidence.

Native cases corrupt the locator or receipt only after exact parent settlement
and before discovery repair. Repeated recovery must requalify identity despite
the completed-head fast path, preserve the changed UID authority, and publish
no discovery, dependent or Repository membership entry. Valid evidence
continues through the existing interrupted/actor/replay/automatic cases.

It then qualifies its existing name claim and, when nonempty, its
unchanged SKU claim through the shared thin claim reader. Both must hold the
accepted source's exact UID/birth and current UID discovery bucket. Missing
claims/buckets return `ErrProjectionNotReady`; foreign UID or birth returns
`ErrConflict`; a contradictory bucket or malformed claim returns
`ErrRepairRequired`. These are authority checks, not permission to reconstruct
a claim from a view or choose a competing winner.

An owned closed reservation receipt still retains the assigned claim when the
actual live source matches its UID/birth. It is not a fresh publication grant.
Qualification makes at most two claim reads and does not change claim owner,
operation, fence, closed state or discovery. Native cases cover no-SKU and
retained-SKU attachments, a retained closed SKU receipt, foreign name UID/birth,
foreign SKU UID, missing name/SKU and contradictory name discovery. Refusal
preserves accepted source/target/head and Namespace ownership, without publishing
dependent or Repository membership entries. Complete domain coverage remains
unproved.

After claim qualification, committed no-selection ATTACH recomputes its
Namespace, global, parent-name and resolved Product-UID discovery buckets using the existing
`variantDiscoveryBucket` layouts. Missing or stale derived values are replaced
through one exact source CAS, not by accepting a view as authority. It rechecks
committed source/closed-target proof and pins Namespace UID, identity/version,
revoked fence, cleared mutation/pending state, retirement/deletion state,
source proof, protected owner/status/finalizer cells, spec, parent name,
explicit non-combination assignment and all
observed discovery buckets. CAS contention returns conflict. No authored
envelope, ResourceVersion, binding, claim, clock or parent counter changes.

Existing synchronous thin views publish the corrected keys and remove the old
known keys. Correct source buckets alone do not certify view-build completion
or global coverage; a damaged view generation still requires the separate
automatic generation lifecycle. Resolved Product-UID discovery is derived from
the independently qualified accepted binding, not used as binding authority.
The saved mutation, accepted source digest/owner references and exact saved or
completed head must qualify even when the bucket is absent or points elsewhere.
Native cases verify exact base buckets and all four view entries, disappearance
of stale entries, before-CAS interruption, post-CAS acknowledgement loss,
actor/replay/automatic resumption and actual source-fence or combination-assignment
changes after qualification but before CAS. These preserve the changed authority and
leaves the repair unapplied. Namespace/domain ownership remains held.

After parent settlement, committed no-selection ATTACH restores the exact
`owner_reference_dependents` row with the existing one-row upsert. It requalifies
the committed source, revoked fence, cleared mutation, exact completed head and
closed target. The qualified parent metadata reader checks the saved UID,
Namespace and exact parent version without accepting a terminating parent.
The owner reference's explicit Repository scope, or source-Repository fallback,
must equal the authoritative parent's Repository scope before publication.
Contradictory scope returns `ErrRepairRequired` without a foreign-scope write.

The upsert publishes the accepted child's Kind, UID, name, resource version and
blocking flag. It repairs a missing or stale exact entry without deleting or
rewriting another dependent UID. Before/after failure injection covers
interruption and lost acknowledgement; actors, replay and automatic worker
resumption reuse the same checks. Native fixtures create the actual parent
Repository and exercise a parent scope distinct from the source Repository.
Accepted source content, target receipts, settled blocker and Namespace owner
remain unchanged. This point repair does not establish global projection
generation coverage or permit target pending/discovery or root release.

Committed no-selection ATTACH also restores its exact shared
`resources_by_repository` row through `writeCatalogRepositoryIndex`, using
accepted source Kind/UID, Namespace/name/birth and the existing UID shard.
Source revocation, cleared mutation and closed target are requalified first.
The existing metadata-only Namespace/Repository domain reader verifies current
identity, version and absence of deletion intent; missing or moved Repository
authority remains unavailable, while terminating authority returns conflict.
API-owned sources require no Repository membership row.

The source Repository is independent of the explicit parent-owner scope.
Native fixtures create both actual Repositories, repair missing/stale member
metadata, preserve an unrelated member UID and exercise before-write
interruption and lost acknowledgement. Missing-membership fixtures derive the
existing UID shard without first inserting/deleting a row, avoiding dependence
on API-host/database timestamp ordering. Accepted source, target, head and Namespace owner
remain unchanged. This one-row repair does not establish Repository-wide
coverage or authorize complete domain/root release.

Full committed attachment and claim-changing/combination recovery remain unfinished.
No owner format, table, migration, interface or public API change is needed.

The existing `RecoverTranslationTargetMaintenanceTurn` worker now also executes
one owned Namespace-fence recovery row per turn with a separate two-second
budget. It attempts existing target recovery even when the owned family reports
a hold or failure, unless the caller context itself is finished. No new app
runner, queue, table, migration or public capability is introduced.
The existing maintenance cursor table stores a distinct `NamespaceCatalog` scope
under its existing root. Its private version-1 checkpoint contains the current
token-range shard and the opaque, keyspace-bound driver continuation. Conditional
cursor publication uses the exact previous raw cell. Independent API actors
resume from stored progress, and a CAS loser does not overwrite the winner.

All 64 shards recur, including idle, held, malformed and Namespace-less fence
rows. A per-item authority hold is reported but does not stall the traversal;
unknown owner versions and conflicting authority retain their exact fence.
Transport or incomplete-page errors return before checkpoint publication.
Pre-checkpoint interruption replays idempotently; post-checkpoint acknowledgement
loss preserves its durable progress. Oversized or invalid derived checkpoints
and rejected paging continuations conditionally restart traversal from shard 0,
without touching lifecycle authority. Actual driver protocol error code/message
qualification distinguishes paging rejection from transport failure.

Native worker-entry cases cover prepared owners, alternating actors, concurrent
actors, pre/post-checkpoint failure, held authority and target-family fairness,
unknown/oversized checkpoints, malformed paging and server-rejected opaque driver
state. Real committed STATUS, no-claim and first-SKU UPDATE, and TERMINATE owners
also resume automatically, retaining their existing source/claim/head/target
checks. An interrupted coordinating page preserves its checkpoint and owner;
retry resumes exact completion. Application lifecycle tests preserve startup,
retry and stop-before-store-close. Joined repair, projection or transport failure
cannot be hidden by a simultaneous ordinary contention result.

This prerequisite requires an existing authoritative Variant source and does
not cover source-less creation, full domain cleanup, retained-state conversion
or public activation. Automatic scheduling does not enable unsupported recovery
shapes. Coordinated alpha activation must exclude incompatible
development binaries that do not preserve owner metadata. Legacy unknown
pending fences remain held; this is not completion of the re-baseline/automatic
repair tracked in #605.

The existing target worker also bootstraps ProductVariant projection build
control, with a separate two-second budget and exact raw-cell CAS in
`translation_target_maintenance_cursors_by_namespace` under scope
`ProductVariantProjection`. This record is protected generation authority,
not a resettable discovery cursor. The strict version-one record is at most
64 KiB, keyspace-bound, and pins distinct generation/unknown-coverage UUIDs,
the nine expected source/claim/head view names, base/view IDs and schema
versions, sorted expected host IDs, build index and last completed observation.
Unknown versions/fields, invalid scope, contradictory identities, unsupported
phase or malformed/oversized control remain held without replacement.

Metadata collection selects only the fixed five bases and nine views and
requires positive native synchronous-view metadata. Each turn checks one
view's `system_distributed.view_build_status` rows; every expected host must
have `SUCCESS`. Empty, partial, foreign-only, failed or unknown status cannot
advance. Topology and build-status metadata are capped at 250 participants;
oversized or incomplete evidence stays unavailable. No resource envelope is
hydrated. Schema/topology is rechecked after build evidence and before the
conditional progress write. A changed schema/topology restarts unverified
generation/coverage identities; a captured old worker cannot overwrite the
new record or another actor's progress. Interrupted and acknowledgement-lost
checkpoints resume without losing the saved generation.

View qualification also requires the exact thin layout from the existing
embedded view and source-table definitions: selected column names/types,
partition/clustering roles and positions, clustering direction and the
non-null predicate domain. Definitions are parsed once from the fixed shipped
grammar; unknown definitions fail closed rather than becoming another schema
manifest. Native clustering-order keyword case and semantically equivalent
predicate ordering, grouping, quoting and keyword case are normalized.
Include-all mode, extra/missing columns, changed types/key layout and
additional or restricted predicates are unsupported.

One metadata query selects only column descriptors for the nine allowlisted
views, capped at their expected total plus one sentinel row (36 in this
layout), with bounded paging. No resource envelope is hydrated. Missing,
extra, duplicate or unrecognized column evidence cannot seed generation/build
progress. Unsupported existing metadata retains both the observed object and
exact saved control, and prevents another absent view from authorizing DDL.
Correct supported metadata resumes the existing fresh-generation/build
protocol. This is bounded schema qualification, not automatic alteration or
replacement of an unsupported existing object. Native tests exercise
extra-column/include-all views, changed clustering direction and positions,
wrong partition keys and restricted filter domains, including two actors,
an independently absent view and retained native/legacy bytes. Focused
metadata cases additionally cover missing columns, incompatible types and
static-column ambiguity.

All nine observations reach `VERIFYING`, never `SERVING`. A recurring build
pass begins 60 seconds after completing the previous pass; the timestamp is
only scheduling, not a serving lease. Clock regression does not extend it.
The existing owned Namespace and ordinary target work still receive attempts
when projection work holds; independent failures remain joined and observable.
Native tests cover automatic initialization, actual schema-version change,
stale/concurrent actors, pre/post-save failure, unsupported synchronous mode,
malformed authority and retained-source preservation. Multi-host status refusal
is a focused pure test, not deployed topology qualification.

This is build-control tracking, not serving certification. Complete coherent
correspondence, general damaged-generation repair, retained-data conversion
and serving/cutover proof from section 8 remain unfinished. No resource is
copied or activated; no root or target hold is released. No table, migration or
public capability is added.

An otherwise supported metadata read distinguishes a missing expected managed
view from malformed or unsupported existing metadata. With a strict saved
generation, bounded maintenance may restore one missing view per turn only
when its source table retains the saved immutable table ID. The source ID is
rechecked before and after the idempotent create. Exact raw generation
authority is rechecked immediately before DDL. Other expected view metadata
must remain positively supported; unknown control, missing/reincarnated source
identity, or absent generation cannot authorize restoration.

The statement comes from the existing embedded lifecycle migration and must
name one of the nine allowlisted thin views. Only its exact
`CREATE MATERIALIZED VIEW IF NOT EXISTS` statement runs. No source DDL,
migration execution or ledger rewrite occurs; no existing view/table is
dropped or altered. A non-view object occupying the name is retained. The
existing two-second component budget and worker retry cadence apply. A
successful create or lost acknowledgement does not update generation
authority or grant coverage in that turn.

The next full metadata read detects the replacement view ID and starts fresh
unverified generation/coverage identities through the existing build-control
CAS. Every expected participant build is reobserved before `VERIFYING`.
Captured older actors cannot overwrite replacement generation authority;
concurrent creation is idempotent and interruption remains retryable.
Native cases recreate all nine views and verify retained native/legacy bytes,
actual global thin-key backfill, lost acknowledgement, stale actors, unknown
control and foreign saved source identity. This is absent managed-view
restoration only, not detection/repair of arbitrary corruption in existing
views, retained-data conversion, journal cutover or serving permission.

While the generation is `VERIFYING`, the same bounded worker also produces
forward authority candidates. A single global checkpoint and 64 fixed lane
checkpoints reuse the existing maintenance table under
`ProductVariantProjectionForward` and its `/00` through `/63` scopes. Each
strict version-one checkpoint is at most 24 KiB and pins keyspace, generation,
coverage and lane. Lane continuation is bounded to 16 KiB, with at most one
pending `(Namespace,birth,UID)` key. Source, claim, head and target authority are
never written by discovery.

One server-side page selects only native authority primary-key columns, with
page size one, automatic paging disabled and the exact Murmur3 token interval.
No resource envelope is hydrated. Candidate and opaque continuation are saved
atomically by exact previous-cell CAS before round-robin discovery advances.
A pending candidate is not overwritten by discovery and blocks further keys
in that lane until its verifier handles it, without pinning the other
63 lanes. Empty physical traversal is revisited after a one-minute delay and
never certifies absence or conversion. Incomplete/transport work yields no
advancing lane checkpoint; protected per-lane holds do not starve other lanes.

Saving progress rechecks the current `VERIFYING` generation/coverage.
New generation discovery starts at the beginning and conditionally reuses the
fixed lane rows rather than accumulating rows per generation. An old captured
worker cannot overwrite a newer checkpoint; old-generation keys are not reused
as positive proof. Server-rejected derived paging state restarts only when the
lane has no pending candidate. Unknown versions/scope and malformed protected
candidate metadata remain held.

Native tests discover actual thin rows with deliberately unverified resource
envelopes, prove one durable candidate per occupied lane, retain work after
before/after-save failure, arbitrate captured actors, recover actual rejected
paging state and rediscover keys after an actual base-schema version change.
Discovery leaves all source rows untouched. Candidate production alone is not
a forward correspondence pass.

The same worker now also verifies a pending source candidate in a separately
bounded turn, hydrating at most one authoritative envelope. A strict version-one
companion checkpoint under each lane's `/verification` scope stores at most
4 KiB: keyspace, generation, coverage, lane and exact candidate, last observation,
bounded outcome and retry level/due time, or observed resource version/write
fence. The 64 fixed companion rows reuse the existing maintenance table and
root across candidates and generations; no per-pass record accumulation or new
table is introduced. Unknown versions/fields, invalid scope, malformed retry
or unproved match stay held.

Point verification requires the existing native source decoder, the canonical
ProductVariant kind/API version, an explicit retirement state, a nonempty
frozen source token, no canceled/invalidated live-source proof, no pending
source mutation, a canonical nonzero write fence, the exact immutable UID
locator/birth and a positive current live UID receipt. It compares the
expected Namespace/global/parent-name buckets and, for an accepted bound source,
resolved Product-UID bucket. An unbound source must not have a Product-UID
bucket. Each expected complete thin view key is read from the actual view.
It rechecks UID receipt/locator in reverse order and then lightweight source
version, write fence, source identity, owner references, deletion timestamp,
finalizers, repository, SKU, envelope type, retirement/mutation/assignment and
discovery fields. Disagreement in that final recheck prevents the captured
version's positive observation.

These envelope/source-proof checks precede discovery comparison, including when
all thin keys already match. Invalid evidence records `SOURCE_INVALID`, retains
the candidate for bounded retry and leaves accepted authority unchanged.
Repairing only the test-injected evidence permits ordinary retry to converge;
matching buckets cannot bypass source qualification.

`MATCH` records the observed source resource version/fence, not claim/head/
domain validity or complete live coverage. The observation is saved by exact
previous-cell CAS before conditionally clearing the original pending candidate;
generation/coverage is checked before each save. A competing or newer checkpoint
cannot be overwritten. Lost observation acknowledgement leaves the candidate
durable; a saved match is always rechecked on retry, not used as a lease.
Lost consumption acknowledgement does not recreate work. If the last physical
page had completed, its next-pass delay starts when its candidate completes.

Missing/invalid source, unsettled retirement, pending mutation, unfenced
authority, missing/contradictory UID proof, bucket/view disagreement and changed source stay
unconsumed. A durable companion outcome and capped exponential backoff
(1, 2, 4, 8, 16, 32, 60 seconds) precede further scheduling. One verification
attempt occurs per selected lane/turn; failure remains retained rather than
exhausting retries and dropping work. A persisted due time prevents early
reads and other lanes continue. A backwards clock forces rechecking rather
than extending a saved delay. Read failures remain observable errors even
when retry persistence loses a concurrent CAS; protected evidence holds are
visible in their durable outcome. Accepted source fields, UID receipts, claims,
heads, targets and roots are unchanged; limited derived-bucket repair is
described below.

Native tests cover matching thin keys, actual missing view keys after a
concurrent bucket change, protected retries and eventual resumption, capped
backoff, unknown records, before/after observation and consumption writes,
captured actors, actual source fence/version change, missing UID receipt and
missing source, retry clock regression, older-generation retry replacement and
bound Product-UID key correspondence. These are point observations, not a complete
forward pass or general discrepancy repair. Complete retirement settlement,
claim/head verification, reverse correspondence, rebuild, retained conversion
and serving proof remain unimplemented. T013 and root/activation holds stay open.

For live sources the verifier repairs a narrowly qualified class of discrepancies:
positively nonretired, correctly typed sources, including visible termination.
It requires the existing current Namespace incarnation
reader, a valid quiet Namespace catalog fence and exact assigned name plus
optional SKU claim ownership by UID/birth. Source translation identity must be
uncanceled, uninvalidated and have a write token. Missing/contradictory claims,
unknown retirement and pending Namespace work stay durable
`BUCKET_MISMATCH` work. A positively decoded
closed claim is retained ownership evidence for its exact assigned resource,
not a free reservation.

Repository-owned sources additionally reuse
`readProductVariantParentReadDomain`, already used for attachment Repository
membership publication. The existing lightweight reader requires current
Namespace/Repository metadata with nonempty versions, matching Namespace,
no explicit uncommitted Namespace and no deletion timestamp or deletion intent.
Missing or malformed domain metadata remains held. Forward Namespace/Repository
metadata collection is compared exactly with a reverse-order reread before the
source CAS, including versions, nullable status/deletion and Namespace commit
state. Source Repository UID remains conditional. Neither Repository authority,
Repository membership indexes nor ownership is repaired or acquired by this
derived-discovery path.

Repair reuses the attachment recovery path's extracted source-discovery CAS.
The source is still hydrated once; protected owner/status and nullable
SKU/Kind/API-version cells are read without a second envelope hydration.
Namespace/fence/claim proof is reread immediately before publication; generation
and reverse UID proof are rechecked. The CAS pins complete source key,
Namespace UID, name, resource version, write fence, source identity/retirement,
mutation/pending state, deletion/finalizers, owner/status/spec, parent reference,
assignment hash, Repository UID, raw nullable SKU/Kind/API version and old
discovery buckets. Only the four derived discovery cells change. Unbound
Product-UID discovery is cleared; bound Product-UID discovery is derived from
the accepted stored owner UID already used by the point verifier. The exact
source CAS pins that binding, including raw nullable owner references, before
publishing any derived key. This does not select a Product, attach/detach or
retarget a source, qualify the current Product/head, or grant permission to
release a claim/head/root. No parent-head lookup is needed to reproduce a
stored source's derived key; complete correspondence remains a separate hold.

For an explicitly `VERIFYING` generation, a live source with matching derived
buckets but `VIEW_MISSING` may receive one bounded clear/restore refresh.
Read-only qualification and other generation phases never perform this pulse.
Both steps reuse the same complete conditional source-discovery CAS and fresh
Namespace/fence/claim/Repository plus generation/UID qualification. The first
clears only that source's discovery cells; the second restores its exact
expected values, including only an already stored Product-UID binding.
A same-value source write is not assumed to repair missing view data.
Actual synchronous thin keys are checked again after restoration, followed by
the ordinary repeated claim/source proof before recording `MATCH`.

The already persisted candidate owns interruption recovery: a lost first-CAS
acknowledgement leaves derived drift that another actor repairs through the
existing path. No new marker, role, table, schema, API or protocol outcome is
introduced. A changed source/future intent cannot be overwritten by the second
CAS; new Namespace/domain work prevents restoration until it can be qualified.
Only derived cells may remain changed after an interrupted pulse.
Serving activation must fence in-flight refreshes with other derived repairs;
sampled generation checks are not a cross-partition lease.
The native regression captures an actual missing read by removing a bucket,
then restores it before repair to exercise matching-source refresh. Native
checks observe the pulse's real view deletions and restored keys, unchanged
authority, lost acknowledgement/actor replacement, a future source intent and
new Namespace work between steps. This is not a physical SSTable-corruption
rehearsal, retired-orphan cleanup or serving/global-coverage certification.

Visible termination retains those same discovery keys while its UID receipt is
positively live. The source deletion timestamp and every finalizer remain
conditional and unchanged, including the foreground and foreign finalizers.
Repair does not revive the source, complete deletion, consume blockers or
substitute a permanent receipt for the live receipt. Captured deletion/finalizer
changes fail closed and retain the candidate. Repository-owned terminating
sources retain the same current nondeleting Namespace/Repository domain proof;
deleting domains still require their separate owned lifecycle recovery.

The synchronous views restore expected thin keys and remove old bucket keys.
The ordinary actual-view and final lightweight source proof still precede
`MATCH` observation and candidate consumption. Failed proof/CAS cannot overwrite
newer source values; an interrupted refresh may leave only protected derived
drift. Read/write failures retain observable durable retry.
Interruption before repair, applied repair with lost acknowledgement and two
captured repair actors resume through the existing candidate protocol.
Native cases additionally cover actual stale-key removal, optional SKU
appearance, closed assigned claims, changed claim/fence/UID proof and captured
source status/SKU/type/write-fence changes. No new table, migration, protocol
outcome or public surface is introduced. This is not general repair, complete
claim/head correspondence, reverse traversal, retained conversion or serving
certification; all existing coverage and root-release holds remain.

Unpublished initial-source cancellation seals receive a distinct forward-only
`CANCELED_MATCH` negative point observation. They remain kindless closed slots,
not live or retired resource envelopes. The verifier reuses exact minimal
cancellation validation, requires a canonical closed fence and strictly
decodes the known canceled/invalidated source identity without unknown fields
or additional identity material. Non-null discovery, mutation, binding,
resource, ownership or accepted envelope fields do not qualify.

Any permanent UID acceptance receipt, including live, retired or nullable
state, contradicts unpublished cancellation. Optional retained immutable UID
allocation must exactly match Namespace/name/birth and the native initial
operation/fence tuple; legacy, partial or foreign metadata remains held.
The same-UID name claim must no longer own the name. Foreign name ownership
is preserved. Repeated allocation/name snapshots and accepted-receipt absence
bracket complete source correspondence; late source, allocation, receipt or
name-claim changes produce protected retry, not a match. No source, UID
allocation, receipt or claim is repaired, released or deleted by this proof.

The existing companion CAS records the canceled source version/fence and
conditionally consumes its forward candidate. Bounded retry, lost-acknowledgment
requalification and actor replacement retain their existing semantics.
`matched()` deliberately excludes this outcome: live/retired contributor roles
cannot borrow negative source evidence. Reverse observation decoding rejects
`CANCELED_MATCH`; reverse traversal must independently find its actual thin key
gone, otherwise it remains `VIEW_UNEXPECTED`. This proof does not establish
complete SKU/combination, Namespace/Repository/Translation/outgoing-owner
closure, legacy conversion or serving coverage. The additive private outcome
requires the matching coordinated initial-alpha binary; older readers retain
unknown records rather than silently accepting them. No table, migration,
runner, role or public API is added.

Independent immutable UID allocation and permanent acceptance-receipt
inventory appends private claim-recovery roles 13 and 14 without renumbering
earlier roles. Both reuse the existing 64 Murmur3 token-range shards, one-key
server paging, fixed cursor bounds, durable candidate/companion CAS, retry,
generation/coverage guards and recurring discovery. Allocation discovery reads
only `uid`; shared receipt discovery reads only `kind,uid`, with composite
partition-token bounds rather than unbounded filtering. Valid other-Kind keys
complete as `ENTRY_OUT_OF_SCOPE` without reading or changing their payload.
This additional private format requires the matching coordinated initial-alpha
binary; unknown roles or nested proof fields remain held.

Each ProductVariant candidate is requalified independently of source/name
discovery. Serial allocation/receipt snapshots capture nullable stored fields.
Namespace/birth must be valid; a partially populated or malformed native
initial tuple is not a legacy locator. A complete native tuple must retain its
canonical initial operation/fence, Namespace incarnation and initial name.
The existing exact source qualifier runs in read-only mode: discovery drift
must converge through its own forward repair, not through UID inventory.
Missing sources remain `SOURCE_MISSING`; conflicting, busy or otherwise
unproved sources retain the work without a source proof or owner fingerprint.
No missing source or missing discovery key grants release or reconstruction.

Repeated authority reads bracket repeated complete source correspondence,
including counterpart allocation/acceptance evidence. `UID_MATCH` records the
authority fingerprint and exact source identity/version/fence with a separate
`MATCH`, `RETIRED_MATCH` or `CANCELED_MATCH` source classification. Acceptance
receipt state must match live/retired source state. An unpublished canceled
source can qualify only its exact native allocation, never any acceptance
receipt. The cancellation classification remains negative evidence and cannot
be borrowed by positive contributor/counting roles. Changed authority, a late
acceptance receipt or changed source retains the candidate without proof.

Companion persistence and conditional candidate consumption preserve
lost-acknowledgment replay and actor replacement; even a stored terminal
observation is requalified rather than used as a lease. Neither source nor
allocation, receipt, claim or guard is repaired, released or deleted by this
inventory. It establishes individual correspondence, not complete ownership
domains, a coherent quiesced global census, legacy conversion, journal cutover
or serving permission. No schema, runner or public API is added.

Independent live ownership-domain correspondence appends private role 15 over
the same immutable UID allocation table, preserving roles 0-14 and their
point-proof semantics. It reuses fixed 64-shard one-key token discovery and
the existing candidate/companion, retry and generation/coverage protocol.
This additional private role/proof requires the matching coordinated
initial-alpha binary; older binaries must not participate. It adds no table,
migration, runner or public API.

The read-only UID/source qualifier first establishes exact accepted source
correspondence. A live source additionally needs its current committed
Namespace incarnation, a strict quiet catalog fence and retained Namespace/
Repository metadata. A Repository-owned source requires its exact native live
membership row and monotonic marker; the marker epoch must be positive and no
greater than the Namespace catalog epoch. Legacy membership without native
permission, absent/foreign domains, closed membership, pending or malformed
catalog ownership and unproved source discovery remain held.

Lightweight source scope, Namespace identity/fence, retained metadata and
membership are read in forward then reverse order around another complete
read-only UID/source qualification. Both lightweight source reads require
`mutation_intent` and `pending_bucket` to be `NULL`, and
`translation_retired` to be explicitly false, with the exact supported
ProductVariant kind/API version. Unknown/null kind or API version cannot
retain a domain match after earlier typed-source qualification.
Each read also validates the frozen Translation identity within 4KiB: valid
JSON, matching Namespace UID, nonempty token and no canceled/invalidated flags.
Its exact-byte SHA256 joins the private snapshot fingerprint, not the persisted
proof shape. Invalid identity retains `DOMAIN_UNVERIFIED`; a changed valid
identity yields `DOMAIN_CHANGED`. Raw token bytes are neither persisted in the
domain observation nor repaired. Matching initial-alpha actors requalify opaque
fingerprints; no table, schema, role or hydration increase is added.
Late pending/future work or a
true/unknown source retirement cannot extend an earlier live UID/source
observation through domain reads, even with unchanged source version/fence.
It retains `DOMAIN_UNVERIFIED` without positive source/domain proof or digest,
preserving all captured work. Restored proof permits ordinary fresh
qualification; no persisted proof format or schema changes.
Source/UID, Namespace epoch/owner and
metadata/membership snapshots must remain equal. After all domain reads,
lightweight SERIAL reads requalify the exact live acceptance receipt and
immutable allocation fingerprint without another resource envelope. Late
retirement, missing receipt/allocation or changed allocation produces
`SOURCE_UNVERIFIED` with no positive source/domain proof or fingerprint;
transport/context failure remains observable as `READ_FAILED`.
`DOMAIN_MATCH` records the
live source proof, Namespace/Repository identities and epochs plus their
combined snapshot fingerprint. `DOMAIN_UNVERIFIED`/`DOMAIN_CHANGED` carry no
positive proof or digest. Current local UID matches remain useful even while
this independent role holds. No source, UID, receipt, membership or owner cell
is repaired or released by this role.

Exactly proved retired/canceled source state completes as `DOMAIN_NOT_LIVE`
with that explicit source classification and no live-domain proof. This does
not certify retired permission cleanup. Retained terminating Namespace/
Repository metadata may still correspond to a live accepted source; the role
does not grant new-write permission or conflate correspondence with active
parent-read eligibility. Native tests cover actual discovery, missing/pending/
reincarnated Namespace evidence, late Namespace epochs, Repository metadata
without native membership, closed/future membership epochs, foreign
Repository scope, lost acknowledgement and saved-match non-lease behavior.
Captured receipt retirement/disappearance and allocation change/disappearance
after the repeated UID/source qualification cannot extend its earlier proof
through the domain reads.
Strict records reject wrong roles, missing/negative/foreign epochs, closed
source state masquerading as live and unknown nested proof fields. Complete
independent permission-domain coverage, coherent quiesced certification,
retained conversion and serving activation remain unfinished.

Retained retired sources now receive a distinct `RETIRED_MATCH` point
observation. Positive source retirement, termination, no foreign finalizers and
no pending mutation qualify the retained envelope. Exact immutable locator and
positive permanent UID receipt
must match Namespace and birth; a missing, live, null, foreign or mismatched
receipt cannot qualify. Live current-parent readers still require the opposite
positive live state through the same receipt reader.

For derived drift, the verifier uses a local closed-discovery target image with
the existing `productVariantRetiredSource` qualifier, without weakening that
qualifier or using the target image as observed closure. The original source
and its exact old buckets remain the CAS input. A correctly typed envelope and
positive permanent UID proof are required before the shared exact CAS clears
all five discovery cells, including pending when `mutation_intent` is `NULL`.
Generation and reverse permanent UID/locator proof are checked before the CAS.
Original lifecycle/version/fence/assignment, spec/status/ownership, raw nullable
type/SKU, Repository UID and all old discovery values remain conditional.
No accepted envelope field, binding, receipt or ownership authority changes.

The retired incarnation does not need to own a current Namespace/name/SKU slot;
they can have disappeared or been reused after its permanent retirement. Repair
never acquires or frees such a slot. Missing or contradictory permanent UID
proof, missing source, unknown mutation or incomplete retirement remains held.
The source is hydrated once, and only successful exact repair plus actual
view absence and final source checks can produce a retired observation.
Interruption before/after repair, captured source mutation/finalizer/fence,
captured UID receipt, reused name ownership and competing repair actors have
native regression cases. All existing candidate/observation retry semantics
and general coverage/settlement/serving holds remain.

Forward retired correspondence reads the actual expected Namespace/global/
parent-name, bound Product-UID and pending thin keys and requires each to be
absent. An unrepaired observed key remains durable `VIEW_UNEXPECTED` retry work,
never permission to rewrite authority. This checks only expected keys; reverse
traversal is still required to find wrong-bucket entries. Permanent receipt
and locator are rechecked in reverse order, followed by exact lightweight
source proof including owner references, deletion timestamp and finalizers.
Changes observed in that final proof retain the candidate without a match.

For an explicitly `VERIFYING` generation, repair-enabled qualification can
refresh an expected orphan key when the captured retired source's buckets are
already closed. A same-value null write is not assumed to remove orphan view
data. Two complete conditional source-discovery CAS steps first open the
expected Namespace/global/parent-name/stored Product-UID and pending buckets,
then close all five. Both recheck generation and exact permanent UID/locator
proof; source identity/version/fence, retirement, pending intent, lifecycle,
assignment, owner/status/spec, nullable type/SKU, Repository UID and old buckets
remain conditional. No receipt, claim, binding or accepted retirement changes.
Temporary derived visibility is not resource revival or permission to acquire
reused Namespace/name/SKU slots.

The existing persisted candidate owns interruption: a lost opening
acknowledgement leaves only derived drift, which another actor closes through
ordinary retired repair. A future source intent or changed permanent UID proof
cannot be overwritten by the closing CAS. Actual expected-key absence and
repeated claim/source qualification still precede `RETIRED_MATCH`.
Read-only qualification and other generation phases never perform this pulse.
Serving activation must fence it with other in-flight derived repairs; sampled
generation checks are not a cross-partition lease. No marker, role, schema,
public API or protocol outcome is added.

Native cases capture an actual present thin read by opening its bucket and
restore the closed source before repair. They observe real synchronous creation
and deletion of all five expected thin keys, unchanged retirement authority,
lost acknowledgement with another actor, future source intent and changed
permanent UID proof between steps. This is not a physical SSTable-corruption
rehearsal, arbitrary wrong-bucket orphan repair or global/serving certification.

For a positively qualified live source in `VERIFYING`, the reverse verifier
can refresh an exact non-pending wrong-bucket key after both actual reverse
reads. It preserves the other captured expected listing cells, conditionally
opens only the whitelisted discovered cell, then conditionally restores expected
discovery. Both steps reuse ordinary live repair's repeated Namespace
incarnation, quiescent catalog fence, name/SKU ownership and applicable
Repository-domain proof plus fresh generation and live permanent UID/locator
guards. Complete source/version/fence/intent/lifecycle/assignment and old
discovery conditions remain unchanged.

Lost opening acknowledgement leaves ordinary listing-bucket drift for the
existing durable candidate and another actor's guarded repair. Future source
intent, new Namespace work or changed permanent UID proof blocks restoration
without overwriting authority. A live pending key is deliberately excluded:
an interrupted unowned pending pulse would look like protected mutation work.
Canceled, missing or unqualified sources never pulse. Only a final actual
old-key absence yields `VIEW_GONE`, without source version/fence or positive
source, ownership or serving proof. No marker, role, schema or protocol outcome
is added; serving still requires in-flight-repair fencing and coherent census.

Native cases cover all four non-pending columns, lost acknowledgement with
another actor, future source intent, new Namespace work, changed UID receipt
and a held live pending orphan. Captured actual reads are not physical
SSTable-corruption or damaged-generation rebuild qualification.

The reverse verifier can additionally refresh an exact discovered wrong-bucket
key of a positively qualified retained retired source, only in `VERIFYING`.
After both actual reverse-key reads and complete source/claim/retirement
qualification, it reuses the retired pulse with only the discovered view's
whitelisted discovery column set to the candidate's bounded bucket value.
The two full conditional source CAS steps open that one derived key and close
discovery; fresh generation and permanent UID/locator proof guard both.
Every accepted source, retirement, binding, receipt and ownership value remains
unchanged. No new candidate marker, role, table, schema or protocol outcome is
needed.

A final actual read must prove that exact old key absent before `VIEW_GONE`
can consume the original candidate. The observation carries no source resource
version/fence and is not positive retirement, source absence, free-key,
ownership-domain or serving coverage. If the key remains, `VIEW_UNEXPECTED`
retains retry work. Interrupted opening leaves only derived drift for the same
candidate; another actor closes it through ordinary retired repair.
Changed source/future intent or permanent UID proof cannot be overwritten.
Live pending orphans, canceled sources, missing source and unsupported
authority remain held; permanent UID proof alone cannot authorize a pulse.
Serving activation still has to fence in-flight derived repairs.

Native reverse regressions capture two real wrong-key reads and restore closed
authority before each classification. All five view columns are exercised,
along with lost opening acknowledgement on another actor, future intent in
pending discovery and changed permanent UID proof. Actual pulse publication
and exact old-key deletion are observed, with unchanged accepted authority.
This is not a physical SSTable-corruption rehearsal or a complete rebuild of
damaged generations.

The same bounded companion CAS persists observed resource version/fence before
candidate consumption. Lost acknowledgement always requalifies retirement;
neither a saved `RETIRED_MATCH` nor a permanent UID receipt alone can consume a
missing source. Retry, unknown-record protection, generation fencing and
completed-lane scheduling are unchanged. The additive private outcome requires
the matching initial-alpha binary; older version-one readers hold it as unknown
rather than manufacturing compatibility. No new table, migration or public API
is introduced.

Native cases cover settled retained retirement, automatic closure of every reopened
base discovery bucket, actual late keys in all five thin views, missing termination, foreign
finalizer, pending mutation, missing fence, missing/live/null/foreign/birth-
mismatched UID receipt, receipt recheck, late owner/deletion/finalizer/fence
changes, lost observation acknowledgement and source loss with permanent UID
evidence. Source/receipt/claim/head/target/root authority is never repaired or
released by correspondence. A point observation does not complete retirement,
prove no blockers, certify complete coverage or activate native serving.

Private native `STATUS` publication now also supports positive current-parent
evidence. The exact owned/bound STATUS relation, serving coverage, immutable
binding, current parent/options, durable assignment and applicable combination
and assigned SKU ownership qualify the existing backend-neutral status merger.
Permanent UID retirement and wrong source Kind are refused. No-axis parents,
complete combinations and incomplete selections retain their existing semantics;
Ready still requires API-owned, source-digest-bound pricing and current admission.
The source CAS additionally pins the captured assignment hash. Qualification
runs before the source-clock grant and repeats in its callback.

The owned pending head excludes cooperating parent changes. Its exact completion
image supplies newly published parent fence tokens, so evidence matches the stable
head after settlement rather than becoming immediately stale. This is not a
serving-head read lease or permission to expose the pending source. Repeating an
unchanged patch within that owned operation skips the clock. The future public
facade must invoke the private stable-head no-op preflight before reserving
another operation.

The existing token is historical issuance evidence, not a requirement that every
sibling remain at the same shared head epoch. Fresh qualification preserves a
stored canonical positive decimal token no greater than the qualified head epoch
only when the parent UID/version/options digest, immutable binding, resolved
parent, generation-current positive conditions and selected hash still match
current assignment/claim facts. Malformed, zero, noncanonical and future tokens
cannot establish current evidence. Settled sibling work alone therefore neither
masks otherwise-current status nor makes the merger republish it. Current
snapshot collection and reverse verification still compare the exact head;
changes during collection conflict. Owned publication and settlement retain
their exact operation/epoch guards. Older strict readers may conservatively mask
historical tokens; coordinated alpha activation excludes incompatible
development binaries rather than promising mixed-development-version serving.

That read-only preflight requires current stored positive-parent evidence and
reuses the existing current-parent snapshot reader, backend-neutral qualifier
and status merger. It additionally qualifies the assigned SKU's exact owner,
birth and discovery evidence. The forward authority snapshots are rechecked
in reverse order, including SKU ownership, before acknowledging an unchanged
patch. The source, parent/options, assignment, combination, domain, UID and name
locator must remain consistent across that common interval. The operation has
the current reader's bounded timeout and makes no source/head/clock write.
Two concurrent unchanged requests preserve ResourceVersion, source fence, head
epoch and Translation coverage. Changed patches or semantically stale stored
parent evidence return no no-op proof and must take the fully guarded publication path; stale
source versions conflict. A captured preflight is not a serving or write lease:
later head, combination or SKU-owner changes invalidate it. Ready continues to
require API-owned source-bound pricing through the same status merger. This
private helper adds neither a public status bypass nor mutation permission.

Committed settlement verifies the merged status/authored-source digest and
requalifies current parent, assignment and claim evidence both before closing the
source and before releasing the head. Changed authority retains coordination.
The same checks support recovery after source closure. Clock recovery fences
captured writes without erasing source/relation intents; proved abort preserves
prior status and all outcomes preserve foreign metadata, assigned SKU and blocker
ownership. Native races cover competing writers, Ready/pricing, no-op grants,
pre/post-commit interruption, stale/unproved evidence, post-preflight changes and
committed claim/status drift. A two-sibling fixture also publishes each bound
Variant's positive status through actual source/head/Translation operations,
then alternates two storage actors across unchanged patches. Current-parent
reads remain qualified and no-op reconciliation preserves both sources, the
shared head/blockers and Translation coverage; it does not exercise public
controller scheduling. Public status activation, complete domain/target
qualification and automatic scheduling remain unfinished.

Private native source `REMOVE` also composes through the existing source-only
Variant clock grant, not the full `Retiring` target-material transition. The
shared retirement preparer requires retained visible termination, allowed
finalizers, exact identity/version/fence and no claim transitions. A bound
operation additionally proves its exact owned REMOVE relation and pending `-1`
reservation before clock acquisition and again in the callback. Unattached
retirement still requires unresolved status and never fabricates a Product head.

The existing source CAS publishes the internal retired marker, closes/rotates
permission and clears all source-discovery membership, retaining authority,
frozen proof, UID routing and assigned name/SKU claims. Source-only grants
invalidate target coverage. Recovery of a committed source retains that marker;
wrong-incarnation authority retains revoked clock ownership even when marked
retired. Recovery before commit fences captured publishers, leaving the source
intent for checked abort. Checked bound settlement proves retained retirement
and discovery closure before decrementing the blocker, or closes an aborted
source and retains its blocker. Full target-material/name retirement, permanent
UID retirement, claim/dependent cleanup and physical authority removal are
separate guarded steps and are not certified by this grant.

Native races reuse the direct retirement corpus and add bound/unattached clock
commit/abort, competing actors, unbound-head refusal, post-preflight head changes,
retired-incarnation corruption, all discovery surfaces and retained claim checks.
The existing full-retirement grant decoder remains unchanged. Complete domain
ownership, public removal activation and automatic scheduling remain unfinished.

Child lifecycle reservations may also start from a `TERMINATING` Product head,
but only for `STATUS`, `TERMINATE` or `REMOVE`. Reservation derives the internal
`parentTerminating` bit from current head authority; callers cannot supply it.
The bit survives binding and retained-intent decoding. Authored UPDATE and
ATTACH are refused, including malformed retained intents that combine either
kind with the terminating-parent bit. STATUS under this head remains unresolved:
positive current-parent publication refuses the retained phase even when the
other parent facts appear active.

Native head CAS replays the shared reservation against the exact prior
terminating snapshot before admitting the child operation. It also refuses
completion into a phase inconsistent with that operation's captured origin.
Checked commit and abort both restore `TERMINATING`, never `STABLE`; status and
visible termination retain the blocker, while committed retained-source
retirement alone decrements it after proving discovery closure. Head-first and
source-reserved abort recovery preserve the same phase. Competing termination
writers and retirement settlement cannot double-publish or double-decrement.
These operations reuse source-only Translation arbitration; clock cancellation
does not replace checked source/head settlement.

The optional bit is omitted for ordinary stable-head reservations, so existing
retained stable intents remain readable with their previous meaning. New
terminating-parent intents require upgraded readers; older strict decoders must
fail closed rather than restore a stable head. Coordinated unreleased alpha
activation must exclude incompatible development binaries and preserve pending
authority for fix-forward recovery. No table or public API is added. Domain
ownership, facade/controller integration and automatic scheduling remain gates.

Native `TERMINATE` publication composes through a timestamp-qualified private
source-clock adapter. The existing termination preparer runs before grant
acquisition and repeats in the protected callback, requiring exact source
identity/version/token, no claim transitions and either unresolved headless
authority or the existing bound operation. A head changed after preflight
prevents publication. Already-terminating no-ops skip clock acquisition.
Interrupted clock recovery fences the captured source CAS but leaves its
source/relation intent for checked settlement. Proved commit retains termination;
proved abort retains the original timestamp/finalizers/version. Both outcomes
preserve assigned name/SKU claims and existing bound blocker ownership.
Source-only grants invalidate target coverage; refused preflight leaves coverage
unchanged. Native races cover bound/headless commit, abort and competing writers.
Public final removal, full domain/target orchestration and automatic recovery
scheduling remain unfinished.

Native `ATTACH` publication also composes through this source-clock adapter.
The shared final source CAS reuses the closure-fact reader and conditional
predicates to pin the full captured authored preimage, including Generation,
spec/body, Repository, annotations and provenance, and additionally pins
finalizers. This applies to no-selection, option and complete-combination
attachment paths. Protected owner/status cells, tokens, assignment and source
identity remain compared. A changed captured row is non-applied without
rewriting source, target, head or Namespace ownership; the final CQL predicates
also refuse changes interleaved after the proof reads.
The existing option-attachment preparer runs before acquiring the clock and
again in the protected callback. It derives fresh parent/options proof from
the exact bound head operation, requires its pending `+1` blocker reservation,
checks assigned SKU ownership and the complete combination when applicable,
and preserves authored bytes, Generation, foreign status/owners and existing
SKU assignment. Complete, unresolved/incomplete/invalid-membership and no-axis
parents use the same path without fabricated readiness or an empty combination
claim. Publication writes binding and assignment together but retains the
pending source/head. Interrupted source-clock recovery fences captured writers
without completing that relation. Checked settlement then retains a proved
binding and counts its blocker, or closes an unpublished source before exact
claim compensation and returns to zero blockers. Replacement claims survive.
Two-actor publication, pre/post-commit clock interruption across these modes,
post-preflight replacement, refused claims/head/parent/candidate and coverage
invalidation are covered by native races. Domain/target orchestration, public
activation and automatic ownership/scheduling remain separate prerequisites.

The private native first-SKU path also permits bounded post-closure inventory
compensation without reconstructing the original version/digest. Fresh conditional
claim ownership must match the inventory tuple; fresh authority must match the
UID, birth and Namespace incarnation, have a different non-reused token and not
assign that SKU. Mandatory qualified first-SKU publication cannot consume that
old owner with a new token, and a delayed original publisher fails its token CAS.
Delete only the exact claim owner. Active, assigned and replacement claims remain
held; absent, retired, legacy or corrupt authority requires other verified recovery
evidence. This is not operation ownership or authorization and does not implement
source-free creation recovery or automatic scheduling.

Private first-combination abort compensation is narrower: the source must
remain live at the original version with empty selections, the same UID/birth,
frozen Namespace and bound Product, and a different closed, non-reused token.
This fences the original qualified publisher before exact canonical
owner/bytes/bucket deletion. Missing authority, a new material version, assigned
selections or an active intent is not abort proof. Recovery uses the retained
operation head; independent inventory recovery after arbitrary later updates
and source-free creation recovery are not implemented by this primitive.

Private combination-aware first-attachment publication checks fresh held head,
parent options/version and combination ownership, plus any existing assigned SKU
owner UID/birth. It preserves authored authority and protected metadata while
conditionally adding the blocking owner and UID-discovery bucket. Source/head
intents and claims remain held. Existing bound UPDATE settlement/compensation
does not supply attachment abort proof: its unpublished source is unbound with
nonempty authored selections, not bound with empty selections. Private attachment
settlement separately verifies committed canonical/claim evidence and any assigned
SKU UID/birth. Abort verifies the original unresolved, unbound authored digest/hash
and original version, then closes the source before exact provisional combination
release and head completion. Fresh compensation rechecks UID/birth/Namespace,
authored digest/hash and the different closed token; it preserves assigned SKU
and replacement combination ownership. Closed-source interruptions can resume;
late claims after head completion use the independent inventory proof below.
Full domain ownership and automatic scheduling remain prerequisites for public
activation.

Private native unclaimed option attachment uses the same head/parent snapshot,
assigned-SKU proof, completion preflight/head recheck and protected source CAS for
incomplete or invalid membership. Local keyed facts must be valid; a complete
selection cannot omit its combination declaration. This binds Product UID and
discovery while retaining authored selection bytes and unresolved status, not a
readiness/default policy. Shared first-complete preparation for bound incomplete/
invalid selections now requires both durable source non-assignment and fresh
claim absence bound to the original source tuple/canonical hash; claim loss alone
is not non-assignment proof.

Private native `combination_hash` authority distinguishes unknown/null from
proved-unassigned/empty and assigned/canonical-hash state. Qualified attachment
and first-combination publication set it atomically; other authored writes
preserve it, and publication CAS pins its captured nullable value. Assigned
authority requires matching bound keyed selections. For first-complete
publication from nonempty incomplete/invalid selections, native qualification
requires the empty marker plus a fresh SERIAL absence read of the previous
canonical claim, alongside current parent/head and new claim/SKU proofs.
Committed settlement requires the newly assigned marker. Abort requires the
original version and durable non-assignment before closing the source token;
fresh compensation rechecks those facts, UID/birth/Namespace/Product and a
different closed token before deleting only the exact provisional owner.
Unknown/assigned prior authority and missing committed assignment evidence retain
coordination. Interrupted compensation resumes and replacement owners survive.
This first-complete path alone does not enable assigned-selection replacement,
automatic scheduling or public activation.

Private complete-to-complete replacement uses the same held-head/source CAS,
plus durable source-assignment proof bound to the original version/operation/
token and a fresh exact old canonical owner matching Variant UID/birth/scope.
One declared old combination and a different declared new complete combination
are required; optional first SKU keeps its normal evidence requirements. Native
publication sets the new marker atomically and retains the old claim. Committed
settlement verifies new assignment/claims, closes the source and only then
conditionally removes the old same-UID/birth owner. It reads ownership before
rechecking the held head, protecting a later operation's newly acquired claim.
Missing old claims and foreign replacements permit safe completion without
deleting a winner. Abort proves the original assigned marker/version and retained
old claim, closes the token and compensates only provisional new claims. Both
paths resume interrupted compensation; uncertain/corrupt authority retains the
head. Selection removal, same-hash refresh, complete domain authorization and
automatic recovery ownership/scheduling remain unfinished.

Unchanged previously unassigned selections have a separate private qualification
path when fresh Product options now make them complete. Source-bound durable
non-assignment plus exact new claim ownership replaces the different-hash
transition's absence proof: the same key cannot be both absent and provisionally
reserved. Exact previous/new canonical bytes must agree, current parent/head
qualification still applies and unknown/assigned source state is refused.
Metadata-only first assignment preserves authored bytes/body/generation while
advancing public version and the private marker. Existing commit/abort recovery
retains the claim only for proved commit; it does not refresh already-assigned
claims, advertise readiness or implement automatic reconciliation scheduling.

Independent held-claim inventory has a separate conservative compensation path:
fresh UID/birth/Namespace authority requires a different closed, non-reused token.
Bound authority must still reference the claim's Product with empty selections
or an explicit marker proving non-assignment to this hash: proved-unassigned or
valid assignment to a different canonical hash. Unknown nonempty authority and
assignment to this hash remain held; claim absence never substitutes for authority.
Unbound authority must have unresolved status and valid keyed selection facts;
its selections may be empty or nonempty, even after subsequent edits. No
combination is assigned before binding, and every native claimed attachment
requires the exact owner operation/token now fenced out. Later public versions
need no old digest or operation head. Unproved bound nonempty selections, active intents,
terminating sources, positive unbound status and ambiguous authority remain held.
Exact canonical owner/bytes/bucket deletion preserves replacement ownership and
does not touch assigned SKU. This does not authorize arbitrary assigned-selection
replacement, source-free cleanup or automatic scheduling.

Private combination cleanup after retirement requires both fresh retained
source retirement/discovery closure and permanent UID retirement, with matching
birth, public version and frozen Namespace incarnation. Only then may it
release a specified physical Product UID/hash claim owned by that Variant,
including an old reservation arriving late. Fresh canonical bytes/hash and
owner membership must be valid; the conditional delete compares exact
UID/birth/operation/token/bytes/bucket. Repeated or concurrent deletion converges
to absence, while replacement ownership and malformed/legacy claims are
preserved. Source absence, lease expiry and a missing view entry are not
retirement evidence. This private primitive supplies neither live-update
compensation nor automatic discovery ownership/dispatch.

## 6. Reconcile, delete and observe

Register ProductVariant unconditionally, not behind Translation admission.
Use `PagedListWatcher`, error-returning lookup, `DiskStore`, existing manager,
status client, retry/quarantine and per-replica durable reverse dependency
indexes/fan-out cursors. Parent create/options/termination events enqueue bounded
child pages, including never-attached variants indexed by authored parent name.
Bootstrap/relist enqueues unresolved variants even if their parent's creation
event predates the watch. Missing dependencies are normal condition-bearing
reconcile outcomes, not permanently failed admissions.

### Pricing revalidation scheduling and recovery

The existing ProductVariant controller owns scheduling; the API owns validation.
Extend its disk-v2 work/cursor records and existing worker budget, not an API
daemon, second queue or process-local-only timer:

The traversal core now persists a versioned namespace/page cursor and completed
pass deadline in existing disk-v2 hints. A bounded checkpoint commit CASes that
hint together with at most 250 UID-keyed obligations in the existing work queue,
deduplicating rows without resetting prior tokens/retries/quarantine. Stale
turns, active snapshots, invalid pages, pending high-water pressure and
cancellation cannot publish partial cursor/work. Snapshot replacement preserves
UID work without requiring a cached source projection. The core shares four
turn permits per process and supplies a cooperative ten-second context to each
metadata turn. Reopen/relist, same-name replacement, namespace/page continuation,
saved completion-relative 60-second delay, backpressure, stale/concurrent
cursor and shared-turn tests pass with the full checkpoint race suite.
These are local traversal/storage results, not native API write activation or
deployed recovery qualification. The existing Variant list/watch adapter now supplies
live namespace and Variant metadata pages through the shared GraphQL client:
one namespace candidate and <=100 Variant rows per request, exact opaque
cursors/root IDs and no spec/status selection or decoding. Missing/null page evidence,
nonadvancing cursors, unknown identity and query/permission failures cannot be
treated as completed empty pages. Sparse authorization-filtered namespace pages
advance their opaque continuation instead of falsely finishing the pass.
Exact ID and namespace/name lookups use the same metadata-only projection,
distinguishing explicit null from missing or malformed response evidence.
Explicit null is observable absence and completes observer work as for other
Kinds; it is not a storage retirement certificate.

The private UID-job reconciler now durably hands ordinary name work into the
existing queue before acknowledgement for a present source. Explicit absent
name/UID lookup completes observer work; failed lookups or UID handoff and a
sweep targeting another checkpoint cannot acknowledge or misroute live work.
Each UID attempt refreshes exact identity and version before a pricing-only
status request, and refuses replacement IDs or
cross-namespace results. Conflict, lost response and unavailable validation
return positive retry deadlines rather than exhausting the manager's generic
quarantine budget. After a failed write, the next attempt refreshes the exact UID:
explicit absence completes observer work, while a present source is retried.
No separate retirement API is required, and acknowledgement never substitutes
for guarded storage cleanup or releases claims. Sweep-sentinel work always requeues so
ongoing traversal and its completed-pass delay cannot be acknowledged away.
Sixteen shared per-process permits and cooperative ten-second contexts bound
attempts across reconciler instances; four traversal permits remain separate.
Actual manager dispatch with a one-attempt budget preserves a non-quarantined
retry schedule/token across checkpoint reopen. Fresh-version retry, worker-limit,
invalid-key and absence/error-handling tests cover these paths.
Two actual controller managers with independent owned disk-v2 directories now
exercise concurrent UID work against a shared simulated conditional status
boundary. Both read the same old version; one conditional update commits and
the other conflicts. A second case commits that update but simulates losing
its acknowledgement. Each manager retains its own retry instead of consuming
a one-attempt quarantine budget. Both checkpoints are closed and reopened;
rediscovery preserves pending tokens/deadlines, both managers refresh the current
UID/version, and retries converge without another simulated authoritative change.
This proves local manager/checkpoint integration, not two deployed APIs, a real
network outage or native status-write safety.

The unconditional runner, startup/resume scheduling and existing-pool wiring
are implemented and covered by T040/T047. Native guarded status, complete
lifecycle orchestration and the live integration matrix remain unfinished under
their API/storage and T048 tasks.

1. Startup/bootstrap and recovery resume a durable validation sweep over the
   controller's authorized namespaces and paginated variant metadata. A complete
   pass is repeated after a persisted 60-second delay; this is a delay between
   passes, not a promise to scan the entire catalog in 60 seconds. Content events
   also enqueue ordinary variant work. Profile activation needs no authored edit
   or invented profile-change watch event: the next sweep reaches unchanged rows.
2. Scan <=250 metadata entries per turn with <=4 concurrent sweep turns within
   the existing worker pool. Persist UID-bound validation work before advancing
   the page/namespace cursor. Yield at pending/disk high-water bounds and resume;
   never accumulate a full catalog or discard work to advance the cursor.
3. Each job obtains a current version and calls authorized
   `updateProductVariantStatus` with exact identity/version and no lifecycle
   changes when only revalidation is needed. The API checks content/profile
   evidence and runs the shared static validator on a mismatch. Controllers
   neither compile prices nor attest `PricingAccepted`. Enumeration and mutation
   responses select matching identity/metadata, not monetary or parent-status
   fields that could prevent independent pricing work from completing.
4. Persist the resulting positive or failed pricing condition without changing
   authored content or unrelated conditions. A completed API check or explicit
   observable source absence finishes observer work; absence does not certify
   storage retirement. CAS conflict, permission/dependency failure,
   overload or lost response retains durable retry work. An unchanged valid
   result is a no-op, not a new version/event. Changed pricing conditions trigger
   normal lifecycle reconciliation.
5. Replacement resumes saved cursor/work before relying on future events.
   Duplicate sweeps on separate controller replicas are safe under existing CAS
   and idempotency. Current reads mask stale profile evidence immediately while
   the bounded sweep catches up; no production bulk-revalidation timing is
   claimed without qualification.

Deletion enters visible termination with the existing foreground finalizer;
return `TERMINATION_STARTED` or `ALREADY_TERMINATING` and current envelope.
Keep SKU/combination claims, parent ownership and foreign finalizers until
cleanup is proved. Completion verifies exact UID/version, all foreign
finalizers/cleanup, fresh no-dependent proof and coherent guards. Remove the
incarnation before conditionally releasing its claims; no delayed request
can affect a same-name replacement.

Use the existing typed/generic durable journal for every acknowledged state
change. Bootstrap/list/drain, replay/bookmarks, expiry/backpressure, no-op
suppression and replica-portable cursors retain their shared contracts.
Current reads fail closed on parent/pricing freshness; historical replay is
not rewritten as a current readiness assertion.

All new writers preserve existing Translation target birth/source identity,
material/version pins, coverage epochs and bounded dependency invalidation.
Content, termination/removal/replacement and status-only writes retain their
distinct material/resource-version semantics. No localized merging or delivery.
Preserve Translation-before-variant and variant-before-Product authoring.
Each resource advertises its own required checks; this does not add a blanket
requirement that every referenced resource must itself have `Ready=True`.
Product option-schema activation also updates the exact-key owned-title
descriptors and material evidence in [product options](product-options.md#translation-alignment).
No title alias or selection rewrite stands in for descriptor revalidation.

## 7. Initial alpha deployment and recovery

There is no supported previously released baseline to migrate. This feature
does not require legacy-release backfill, a preparation release or a client
migration program. Changes to the unreleased schema do not themselves require
a MAJOR version bump; semantic-versioning obligations apply to subsequent
changes against a released contract.

1. A coordinated maintenance window is supported. Stop incompatible development
   binaries, apply the schema and canonical grants, deploy the matching API,
   then enable controller work and authoring. Verify image/config identity and
   focused read/write/replay smoke contracts; no capability registry is added.
2. Preserve Git source, accepted revisions, authoritative lifecycle state,
   claims, pending intents, finalizers and separate controller checkpoints.
   Git replacement remains singleton-only and non-overlapping. Bounded recovery
   and revalidation remain required; malformed or conflicting data fails closed
   and is diagnosed rather than silently deleted or assigned an arbitrary winner.
3. Downgrades to incompatible development binaries are unsupported. If deployment
   fails, pause affected work, retain persistent state and fix forward. Do not
   drop guards or accepted work to make an older binary run.

Crash recovery and concurrent API/controller correctness remain implementation
requirements. Future supported upgrade paths must document compatibility
windows and rollback behavior before claiming rolling-upgrade support; an
initial alpha release does not require rehearsing a nonexistent prior release.

## 8. Proposed hybrid storage activation and automatic convergence

**Review state**: T001 alternatives and T002 native capability checks completed;
T003 approved the hybrid layout and retained-data cutover design. This section defines
implementation obligations, not implemented automatic recovery.

Use resource-sized Variant authority/name/SKU/combination reservations and
database-maintained synchronous thin namespace, parent-name, resolved-UID and
pending-discovery views. Preserve explicit Product relation heads, pending
blockers, immutable UID identity and all existing Namespace/Repository/
Translation guards. A database view remains derived even when synchronous.
View bucket columns are internal, versioned and updated in the same conditional
authoritative mutation as their meaning.

### Recovery ownership and coverage

The API's owning datastore/maintenance lifecycle owns storage coverage; reuse
existing maintenance entry points and conditional work, not the pricing
controller's queue or a new service. Persist a bounded projection-generation
control record with the exact base/view schema identities, state, generation,
coverage epoch, continuation and verification outcome. Concurrent API replicas
CAS this record; stale workers cannot publish completion for a newer generation.
Rebuild names are unique per generation and idempotently recoverable.

Startup resumes pending work and verifies schema identity and positive build
completion for the expected topology before admitting writers or certifying
list/bootstrap coverage. A successful DDL request or one observed row is not
proof that initial backfill completed. Build metadata must cover every required
participant for that generation; absent/failed/unavailable evidence leaves
coverage unknown. Tablet/RF/rack constraints must pass capability checks.

Normal reads hydrate and verify authoritative identities rather than trusting a
view as authority. Detected disagreement durably invalidates the affected
coverage and schedules recovery, returning explicit unavailable/repair progress
where completeness cannot be proved. Missing rows cannot be inferred merely
from an empty view or treated as absence of blockers.

Bounded recurring verification visits both authority and derived key entries:
forward checks find missing entries; reverse checks find stale/dangling/
duplicate entries. Resume global token ranges and per-view shard/key cursors
from persisted progress, without namespace-wide comparison maps. Every turn
has at most 250 candidates, 250 authority hydrations and a ten-second deadline;
at most four maintenance turns share the datastore's operation budget.
Page thin keys/metadata rather than batches of full JSON envelopes, retain at
most one hydrated envelope per worker, and bound each intent/control record to
64 KiB. Persist retry work instead of retaining an unbounded in-memory backlog;
use persisted exponential retry delays of one to 60 seconds with at most eight
attempts per turn. Persistent failure remains visible work, not permission to
discard it or require a manual projection command.
Persist progress only after discrepancy/retry work is durable. Start the next
pass 60 seconds after completing a pass, not once per 60 seconds regardless of
catalog size. Unavailable authority is not permission to delete or choose an
owner.

**Private implementation scope**: Source-authority traversal and independent
reverse traversal of its five thin views now reuse the bounded durable
checkpoint/observation path. Each reverse view has 64 token ranges over its
actual bucket partition key, one pending thin key per lane, and a shared
round-robin anchor. Exact bucket/source routing, immutable UID evidence and
actual key presence are rechecked before a source match is recorded. A
disappeared derived key receives `VIEW_GONE` without source version/fence
evidence; it proves neither source absence nor serving coverage. Missing or
invalid authority and unproved repairs remain durable retries. Forward/reverse
records are direction/view/shard/generation scoped and cannot substitute for
each other. These are individual observations, not a complete global pass or
cutover certificate. Live source observations additionally check exact
name/assigned-SKU ownership and actual thin claim keys, repeating the owners in
reverse order before final source qualification. Retired observations require
those keys no longer belong to the retired UID, preserving unchanged foreign
replacement owners. No claim is created, deleted or reassigned by verification.
The final UID reread follows the complete reverse claim proof, so a UID receipt
changed during claim qualification cannot produce a positive observation.
Assigned combinations additionally require exact source-derived canonical
bytes/hash, actual thin inventory and stable complete claim snapshots. Live
sources require their exact positive UID/birth claimant; retired sources
require an exact owned negative permission or a stable canonical replacement
claimant. Missing slots or unclosed retired positive claims remain held; an
unassigned source does not acquire a combination by observation.
Independent ownership physical inventory now separately traverses name/SKU/
combination/head authorities and their four thin views using 64 actual
partition-token ranges per family, including unexpected bucket prefixes.
Each lane persists one thin
key and its continuation before ownership hydration. Separate observation
turns validate expected owner bucket and actual thin key, reread the complete
owner unchanged and record a SHA256 fingerprint. Combination keys additionally
retain exact Namespace/Product UID/hash scope and their fingerprint includes
canonical bytes and the complete owner, including closed state. Malformed
canonical bytes remain discoverable as thin keys and retained retry work;
closed slots are not converted or treated as usable negative permission.
Head keys retain exact Namespace/Product identity without borrowing a claim
value or combination hash. The existing strict head reader validates phase,
intent and pending route; the actual pending view's epoch/operation must agree
with the captured head, and the complete nullable stored record is repeated and
fingerprinted. Quiescent heads are discovered in base authority without a
pending route. Missing or malformed heads, wrong routes, changed metadata and
unproved view payloads remain retry work; no head count, intent, epoch or
coverage authority is rewritten. Physical head correspondence proves neither
parent/child contribution, blocking-count accuracy, intent-domain completion
nor serving readiness.
`ENTRY_MATCH` proves only physical correspondence; `ENTRY_GONE` has no owner
fingerprint and proves only
that exact discovered entry's absence. Neither certifies a contributing source
or usable negative permission. Missing/malformed owner, bucket/key mismatch and
captured owner changes retain durable delayed retry work; no claim is repaired
or cleared. The existing generation/coverage CAS prevents consuming old work,
and replacement actors recheck rather than trust saved observations.
Three additional, independently scoped authority traversal roles qualify name,
SKU and combination contributors without substituting physical `ENTRY_MATCH`
evidence. Each first requalifies the complete physical fingerprint, reads the
owner's exact UID locator/birth and reuses complete source/UID/assigned-claim/
actual-view qualification. The discovered claim must be assigned by that source:
the exact name/SKU or the bound Product UID and source-derived canonical
combination. A complete final owner reread precedes a repeated reverse UID proof
and lightweight exact source metadata/version/fence comparison. No second
resource envelope is hydrated. `CONTRIBUTOR_MATCH` records the source identity,
resource version, fence and retirement state with the owner fingerprint.
Only an assigned, closed combination with complete positively retired source
proof receives retired contributor evidence. A replacement combination owner
without its own source cannot borrow the previous retired source's proof.
Aliases, missing source, ambiguous UID, captured source/owner changes and
unproved/unknown negative permissions remain delayed retry work, without
deleting or converting claim authority. Lost acknowledgement or another actor
always repeats contributor qualification before consuming the candidate.
Physical roles cannot assert contributor outcomes and contributor roles cannot
finish with plain physical matches.

If contributor qualification cannot establish a source/assignment, the same
role may instead record `CLOSED_PERMISSION` for a known native closed owner.
This is a distinct negative-permission classification, not `CONTRIBUTOR_MATCH`.
The complete physical fingerprint must still match, including canonical
combination bytes when applicable. Repeated exact owner reads bracket the
negative observation; unknown/future closure encoding, malformed owner/key,
changed owner and actual transport/context failures remain held/observable.
Full positively retired combination contributor proof retains precedence.

The separately typed `ClosedPermission` contains canonical denied UID,
millisecond birth, canonical operation ID and SHA256 of the opaque write
fence. The complete owner fingerprint remains separately pinned; an opaque
permission is not duplicated into bounded control records. Strict decoding
allows this proof/outcome only in contributor roles 8-10, without a contributor,
parent, UID or domain assertion. It introduces no role, table, runner or public
API. Matching coordinated initial-alpha binaries are required; unknown proof
must remain protected across actor replacement.

An unstarted retained permission need not have an allocated/accepted source.
This observation does not assert source absence, source retirement, absence of
contributors, a free key or permission to delete/reuse anything. It cannot
replace independently qualified source/contributor or global domain coverage.
Like all terminal observations, it is requalified before consuming a candidate;
lost acknowledgement never makes saved negative proof a lease.

The existing name-contributor traversal additionally qualifies each live bound
source against its exact head and current parent, without another catalogue
scan. The head must have unchanged complete physical correspondence and be
STABLE or TERMINATING. Parent Namespace/name/UID/version and the source's exact
Product reference/owner must agree. Blocking children require a positive head
BlockingCount; nonblocking children may match zero. The observation records
Bound and a separately typed Child proof containing relation key, epoch, phase,
blocking flag/count, complete head fingerprint and lightweight Parent proof.
Child proof cannot be attached to SKU/combination or retired contributor
evidence; its Namespace/Product scope and all nested parent fields are strictly
decoded. Initial and repeated child/head/parent proofs must match around the
final name-owner check; reverse source UID and lightweight metadata proof remain
last. Missing, changed or pending child evidence retains CHILD_UNVERIFIED retry
work with no positive proof or owner digest. No authority is modified. This is
point source-to-head correspondence, not exact blocker-count certification,
reverse head-to-child completeness or pending intent-domain completion.
A separately scoped head-authority role additionally qualifies current parents
for STABLE, TERMINATING and child-operation UPDATING heads. UPDATING qualification
decodes the exact frozen child intent, requiring its Namespace to match current
parent authority and using its captured ParentTerminating state for deletion
coherence. The typed decoder also pins the parent version, epoch and operation.
It locates the Product by UID/birth and exact
source name, then reuses strict Namespace incarnation, name reservation, live
UID/retirement and current parent-version qualification. The complete repeated
lightweight metadata snapshots bracket a fresh complete head fingerprint
check, and a final SERIAL complete head fingerprint check follows every Product
read. Changed, missing or newly unsupported head/intent evidence yields
`OWNER_CHANGED` with no Parent proof or owner digest; transport/context failures
yield observable `READ_FAILED` work. Phase and parent deletion state must agree.
`PARENT_MATCH` records the
exact parent identity/name/version and metadata digest, not a second resource
envelope. No Product spec, body or status is read. Parent, physical and claim
contributor records cannot substitute across roles. Missing or changed parents
and parent-owned mutation phases retain protected retry work.
Replacement actors repeat even an acknowledged parent match before consuming saved work.
This does not prove child contribution, count accuracy, pending intent-domain
completion, retired-parent closure or permission to delete.

For REMOVED heads, that parent role instead qualifies retained retired Product
metadata using its exact permanent retired UID receipt and source location.
The source must remain retired, match the head's version and frozen Namespace
UID, have a deletion timestamp and no finalizers; the head must have zero
blockers and its recorded SERVING coverage marker. No current name reservation,
old UID locator or live Namespace name binding is borrowed, and no Product
spec/body/status is read. Repeated matching metadata proofs bracket the complete
head check. PARENT_MATCH carries an explicit Retired marker; live child and
live-head count records reject that marker. Missing retained authority without
exact closed removal evidence remains protected. This metadata correspondence
does not certify complete retired parent-domain cleanup, child counts, global
coverage or permission to discard data.

Native committed parent removal retains a versioned closed record in the
existing head intent cell: Version 1, exact closed Epoch and the frozen Removal
intent. The active OperationID and pending bucket are empty. Strict decoding
pins the canonical operation, Namespace incarnation/name, Product UID/name/birth/
version, source identity, digests, terminating-to-removed transition, zero count
and SERVING coverage marker. The closing CAS requires this exact frozen intent
from the preceding PARENT_REMOVE head; closed authority cannot be substituted
from another operation, and REMOVED heads remain immutable.

After physical source cleanup, the parent role requires that closed record,
the exact matching permanent retired UID receipt and repeated absence of the
exact frozen source key around a complete head fingerprint check. PARENT_MATCH
retains the historical name/version and explicitly marks Retired/SourceAbsent,
with the closed evidence digest instead of a current Product metadata digest.
SourceAbsent without Retired is rejected. This evidence may qualify the
separately scoped REMOVED/exact-zero child fold but never live parent/child
proof. Foreign receipt location/birth, live retirement state, changed closed
authority and reappearing sources retain protected retry work. An older
REMOVED head with no closed record can still qualify retained source metadata;
once that authority is missing it remains protected, not automatically
reconstructed. No migration, table, role or public API was added; coordinated
initial-alpha activation must exclude earlier development readers requiring
empty REMOVED intents. Namespace/Repository/Translation and other ownership
cleanup, coherent global coverage and serving remain separate obligations.

A further independent head-authority role folds the existing Product-UID view's
64 logical shards with durable parent/head fingerprint, expected/observed
blocker count, shard, keyset cursor and pending thin source. Each discovery turn
reads at most 16 thin keys or empty shards, with no source hydration. A later
turn qualifies at most one full source, including UID/claim/actual-view
proof and exact Product binding. It then repeats parent/head proof and
finally current source UID/metadata, counting only live blocking owners. Partial
progress and source consumption share the existing observation CAS; a lost
acknowledgement cannot double-count a source. Exact continuation includes the
Namespace tie-breaker after creation timestamp and UID.

REMOVED count folds require explicitly retired Parent evidence and exact zero
expected/observed blockers. Live heads reject retired Parent evidence; removed
heads cannot borrow live Parent proof. Every discovered source still needs full
identity/claim/view and exact historical Product binding. Live blocking owners
under a removed head are discrepancies; nonblocking live owners and fully
qualified retired sources contribute zero. A retired source needs permanent
UID retirement and released name/SKU claims; ambiguous retirement or unreleased
claims retain protected retry work. Existing guarded derived-key repair closes
stale retired-source view entries without deleting authority.

COUNTING is unfinished, non-positive progress with no owner digest or retry
delay. CHILDREN_MATCH requires complete traversal, exact expected count and a
fresh unchanged parent/head proof. It cannot replace physical, parent-only or
source-contributor evidence. An interrupted final match starts a new fold;
changed head/parent metadata restarts partial work. Missing or unproved sources,
misbound view entries and count mismatches retain CHILDREN_UNVERIFIED work,
with bounded backoff and no authority repair. The observation decoder pins all
roles, head keys, epochs/phases/counts, child shard/bucket/UID and nested parent
scope. This establishes count correspondence only for discovered view contents.
Independent source-to-view coverage and coherent final verification remain
required before it can support absence, deletion or serving permission.
The same claim scheduler now uses 1,025 fixed
discovery checkpoints plus at most one bounded companion per lane under the
existing projection deadline/budget, with no new authority schema.
Complete negative-permission domain coverage and independently covered reverse
head-to-child completeness,
parent-mutation and complete removed-head domain qualification,
pending intent-domain verification, retained
conversion, coherent pass completion, replacement generation rebuild and
serving remain unfinished.

Database-managed updates/backfill handle normal view maintenance. A confirmed
inconsistent view generation is rebuilt automatically into a new thin view
from verified base authority, with durable `BUILDING -> VERIFYING -> SERVING`
progress. Verify build completion and resume bounded correspondence checks;
switch the serving generation by CAS only after required coverage is proved.
Quiesce affected writes for final verification/cutover when a moving baseline
cannot be proved safely; return explicit backpressure rather than silently
omitting accepted resources. Retire only proved superseded derived generations,
never claim/head/intent authority. A crash or retry resumes the recorded
generation; an expired timeout does not confer completion or unlock authority.
No operator audit/repair/restart ritual is the routine convergence path.

Allow only one replacement generation per projection family at a time; reclaim
proved retired derived generations before starting another. Check available
space against the measured serving-plus-replacement footprint and database
watermarks before building. Unknown capacity or storage pressure pauses rebuild
with explicit degraded coverage instead of creating successive full copies or
deleting retained authority. Resume progress once capacity is available. Bound
cleanup by the same maintenance budget and exact owned generation identities.

Detection takes at most the next successful complete verification pass plus
its saved inter-pass delay; expose oldest unverified/retry age and measured
pass/rebuild duration. Large-catalog duration, database-builder memory/disk,
recovery under offered load and topology changes require Q-067 evidence; the
small capability fixture does not establish those bounds. Authority conflicts,
missing source or ambiguous UID proof remain explicit protected failures.

### Approved retained-data cutover design

Use an incremental migration for new structures, without editing applied
checksums. During the coordinated initial-alpha maintenance window, stop
incompatible API/controller writers and Git receive/admission, drain old CDC
into the retained shared journal and save its progress. Stream-copy authority,
reservation ownership and retirement/intent evidence in bounded resumable
turns, preserving identity, versions, timestamps, source, status, finalizers and
Translation fields. Verify exact source/target correspondence and all claims,
build new views, and persist the cutover/coverage marker before enabling the
matching API/controller and new authoritative CDC source. Preserve existing
journal history/cursors; do not emit source-copy rows as newly admitted changes.

No automatic flat-option-to-key conversion, SKU normalization, zero-money
substitution or source rewrite is allowed. Incompatible authored content needs
explicit authored correction and cannot receive positive compatibility/
pricing evidence; preserve its blockers and metadata discovery meanwhile.
Unknown/conflicting authority stops conversion rather than choosing a winner.
Failure before activation resumes the conversion; failure after activation
retains the new authority and fixes forward. Old tables/data are not dropped
until verified cutover and separately approved cleanup. No fresh keyspace or
data reset is authorized by implementation of this proposal.
