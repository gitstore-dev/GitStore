# Data Model: ProductVariant Full Lifecycle

**Status**: Planned contract changes; not a new authored API version.
See [lifecycle storage](contracts/lifecycle-storage.md) for conditional ordering
and [pricing validation](contracts/pricing-validation.md) for exact profiles.

## Authored variant and admitted envelope

Keep ProductVariant `v1beta1`, Markdown body, pricing, optional inventory and
media shape; replace flat name/value options with the scoped keyed inline
contract in [product options](contracts/product-options.md). SKU becomes
optional; omitted/null/empty are absence, never an identity. A complete manifest
without an already-assigned SKU attempts forbidden removal; patch omission
preserves it. No server rewrite of the Git blob performs normalization.

Admitted metadata retains immutable namespace/name/UID and parent reference,
generation, opaque resource version, admitting repository/path/revision,
timestamps, owner references, finalizers and deletion timestamp. Creation
through Admin uses `<namespace>/gitstore-system`; existing resources use their
admitted provenance. Namespace and repository activity remain required.

Spec/body edits advance generation; source moves and label/annotation-only
changes do not. All persisted lifecycle changes advance resource version. A read mask,
rejected request or no-op does not fabricate a new version/event.

Add a backend-internal `write_fence` token to the authoritative variant row,
separate from public metadata/status. Every protected authoritative mutation
compares both expected resource version and its exact active operation token.
Closing/aborting an intent rotates or clears that token conditionally before
another epoch can proceed, fencing a delayed pre-commit writer without changing
authored content. Fence-only coordination changes must not fabricate public
lifecycle journal events; CDC/no-op filtering needs a focused regression.

## Status and evidence ownership

| Data | Owner / validation |
| --- | --- |
| `AdmissionAccepted`, admitted source revision | Admission; cannot be certified by a lifecycle-status caller |
| `ProductResolved`, `OptionsAccepted`, `Ready` | Lifecycle reconciler, verified by API against current evidence |
| `PricingAccepted`, `resolved.priceSet`, pricing validation evidence | API static validator/revalidator; never supplied as trusted controller compilation |
| `resolved.product`, selected-options hash | Verified Product UID, parent resource version/relevant options digest and relation-fence token |
| Repository/Product owner references | API/datastore synthesis, not caller-authored status |
| Foreign conditions/finalizers/computed summaries | Preserve ownership and values unless their owner changes them |

Add a system-only pricing evidence object to status:
`{variantUID, pricingDigest, profileID, profileDigest, checkedExpressions}`.
The full profile digest covers the CEL allowlist/limits, monetary/currency
policy and observed CEL/decimal/currency behaviour, not dependency versions. Absence of pricing/expressions has a successful structural/no-work result,
not an unavailable-CEL error or proof of a usable price.

Parent evidence contains `{parentUID, parentResourceVersion, optionsDigest,
relationFenceToken}`. UID survives same-name lookup; never rebind an established
variant to a replacement. A never-resolved variant may attach to a later-created
Product after current checks. Termination clears positive resolution, not the
blocking owner reference.

The relation token records issuance. Fresh parent/assignment/claim qualification
may retain a canonical positive token no greater than the current head epoch
when the stored semantic evidence remains current. Unrelated settled sibling
operations must not force status churn. Exact captured-head comparisons and
owned-operation guards still fence concurrent changes; the token alone is not
a serving or write lease.

Current-state reads verify pricing content/profile and bounded current parent
evidence. Stale/unknown proof suppresses positive pricing/resolution/readiness;
verified parent termination reports `ProductTerminating`. Masking does not
persist status or invent historical watch events.

## Conditional claims

| Claim | Key | Value and lifetime |
| --- | --- | --- |
| Name/UID | Existing namespace/name and UID lookup reservations | Existing identity/provenance; new UID only after final removal |
| SKU | Existing namespace/non-empty exact SKU | Variant UID and creation key; acquire before publishing first assignment; retain through termination |
| Complete combination | Namespace UID + resolved Product UID + canonical SHA-256 | Canonical bytes, exact owner Variant UID/birth/operation/token; evaluated only against verified complete keyed options |
| Blocking relationship | Product UID + variant UID | Durable ownership/guard claim, distinct from successful parent resolution |

Canonical complete combinations use versioned `optionKey`/`valueKey` pairs
as specified in [product options](contracts/product-options.md#canonical-combinations-and-freshness).
Reject repeated option keys. Do not use labels, SKU, JSON object iteration order or translated text.
Hash collisions fail closed on canonical-byte mismatch.

Private catalog key snapshots now implement both versioned encodings and strict
canonical-byte/hash decoding. The bounded membership resolver yields no claim
for incomplete/no-axis inputs and does not activate a readiness or publication
policy. It does not replace the still-legacy authored models or schema inputs.
Private native combination reservation/inventory uses the resolved Product UID
scope above, exact Variant birth/op/token ownership and fresh canonical checks.
The unshipped `016` adds nullable `claim_bucket`, `creation_timestamp` and the
synchronous thin `product_variant_combinations_by_bucket` view over all held
claims. Fixed-shard pages are <=250 plus verified lookahead. Legacy missing
membership/birth requires verified conversion, not implicit reservation repair.
Public guarded publication, claim compensation and memdb integration remain
unfinished.

Use verified completeness under the keyed inline option contract; do not infer it
from SKU presence or from an absent parent. This plan adds neither a minimum
axis count nor an empty-combination exemption/singleton rule. No-axis/default
and incomplete-draft policy remains with #492; do not introduce new admission,
readiness or uniqueness behavior for those cases through an incidental hash
or claim implementation. Conflicts found on deferred resolution retain authored
resources and explicit non-ready diagnostics.

## Product-owned keyed definitions

Product options become `{key, inline}` bindings; the inline value contains
`title`, authored `dataType: Choice` and `values: [{key, title}]`. GraphQL
exposes `CHOICE`, with explicit typed conversion/serialization as in #549,
not global string normalization. Variant selections
are `{optionKey, valueKey}`. These owned values have no independent resource
UID, owner reference, finalizer or datastore table. Product CRUD and its
resource envelope remain authoritative.

Titles/order are presentation, not combination identity. Key removal/addition
is not an automatic rename; affected selected keys stay authored and compatibility
is reevaluated under the same Product relation fence. Parent compatibility
evidence includes the versioned offered-key digest; Translation material
evidence separately includes the affected presentation content/descriptor.
The future reusable-definition seam changes the definition source, not these
Variant selection keys; no shared-reference resolution is implemented now.

## Product relation head and durable intent

Add a one-row-per-Product-identity conditional relation head:
`{namespaceUID, productUID, epoch, phase, blockingCount, operationID, intent}`.
Phases are `STABLE`, `UPDATING`, `TERMINATING`, `REMOVED`.
The head stores no unbounded child collection; child ownership/paging is
separately sharded. `blockingCount` is an internal guard summary maintained
conditionally with durable intent, not a resolver-computed business aggregate.
Uncertain count/coverage/pending intent blocks deletion.

The bounded intent records operation type, exact parent and variant identities,
expected/next versions, old/new claim keys, source revision, an authored-candidate
SHA-256 digest, step progress and enough evidence for idempotent roll-forward or
proved pre-commit abort. Authored commits verify the candidate digest as well as
the current version/token; holding a token is not permission to substitute a
different body, spec, classification or Git provenance. The digest excludes
server-owned lifecycle/status fields, which are preserved independently. Lookup
fields must agree with the source's exact SKU and Product reference.
Each intent is <=64 KiB. No TTL grants permission for another writer; recovery
must finish/fence the old operation before another epoch proceeds.
Repeated or abandoned work is found via bounded pending-operation indexes.

Attachment and positive parent-dependent status serialize their critical steps
against the parent head. Product option mutation/termination/removal uses the same head so a
read-before-write check cannot race attachment or positive-status publication.
An otherwise valid never-attached variant with an absent Product is persisted
without a Product head, Product owner or verified combination claim. Retain its
authored parent name, Repository owner, applicable SKU claim and durable
parent-name discovery/work entry; conditions advertise unresolved/not ready.
It is a successful admission, not a failed callback awaiting a nonexistent head.
Its first resolution follows the full guarded attachment path. Losing positive
resolution on an already UID-bound variant never converts it to this branch or
permits rebinding to a replacement. No new attachment to a terminating identity
is allowed.

## Scylla and memdb layout

The T001 review recommends replacing the namespace-wide Variant authority and
name/SKU reservation partitions with resource-sized authority/claims, retaining
the resource-sized UID locator, and using database-maintained ordered thin views
for discovery. See [R4](research.md#r4-query-first-claims-and-relations) for the
per-pattern alternatives and native capability evidence. This revises the
earlier assumption that all five physical Variant tables should remain.
The retained-data cutover design was approved at T003; no live table is changed.

The structures below describe logical access contracts, not a requirement to
add a manual table for every query. Under constitution 4.1.0 and the alpha re-baseline in
[#605](https://github.com/gitstore-dev/GitStore/issues/605), evaluate database
indexes/views and explicit tables per access pattern and dependency group.
Distinguish authoritative claims/guards from derived discovery/list structures.
Do not assume a fixed ScyllaDB version or keep redundant projections by default.
Settle each affected slice's decision and automatic recovery before implementing
it; completion of the entire cross-resource re-baseline is not an implicit
prerequisite for unrelated lifecycle work.

Use the next unused incremental migration unless implementing an explicitly
reviewed alpha re-baseline with retained-data conversion and verification.
Never silently change an applied migration ledger or reset an existing keyspace.

| Planned table/access pattern | Bounded key/layout |
| --- | --- |
| `product_variants_by_key` | Proposed resource-sized authority, preserving the existing complete namespace/creation/UID identity; exact version/write-fence CAS |
| Name/SKU/complete-combination claims | Resource-sized conditional claim partitions; canonical bytes and exact owner/operation; UID locator retained |
| Name/SKU claim inventory | Separate synchronous thin views over 64 global owner-UID shards; namespace UID/key continuation and fresh claim-owner reads |
| Resolved Product-UID pages | Proposed synchronous thin view; 64 encoded Product-UID/shard buckets and creation/UID keyset order |
| Blocking relationship ownership | Conditional reservation/intent authority, distinct from the derived resolved-member view |
| `product_variant_relation_heads_by_product` | Resource-sized partition `(namespace_uid,product_uid)`; single conditional head/intent |
| Pending relation operations | Proposed synchronous pending-bucket view over durable intents, including non-visible creation reservations; never only admitted rows |
| Head-first pending operations | Separate synchronous pending-head view, 64 global Product-UID shards; discovers operations before Variant source reservation |
| Unresolved parent-name and namespace listings | Proposed separate synchronous thin views with 64 encoded buckets, including never-attached Variants; no whole-family fallback |
| Global metadata/list | Separate synchronous thin view over 64 global UID shards; no namespace catalogue enumeration |
| Pricing revalidation traversal | Existing controller disk-v2 work and fan-out cursor records, extended with durable namespace/page/pass progress and validation-only work reasons; no second queue |

The shadow name/SKU tables in migration `016` use a text column named
`namespace`; its claim-key value is the canonical namespace UID string, **not**
the namespace's display name. Authority and locator rows retain their existing
namespace-name field separately. This encoding gives name/SKU claims
incarnation-scoped, resource-sized partitions without changing an applied
migration. Retained-data conversion must derive and verify the namespace UID
from authority; it must not blindly copy a legacy namespace-name claim key.
Claim reservation binds the exact Variant UID, millisecond creation identity,
operation ID and write token. An exact retry is idempotent; a different owner
or operation cannot replace the retained reservation, and malformed ownership
remains repair-required. This low-level reservation is not authoring activation
or permission to compensate before the authoritative token is closed.

Name/SKU claims carry nullable `claim_bucket`, written by reservation CAS.
`product_variant_names_by_bucket` and `product_variant_skus_by_bucket` project
only namespace UID/key/bucket and retain all claimed rows until exact deletion,
including committed owners. Their bucket is `pv-claim-v1/<shard>` using CRC32
over all 16 Variant UID bytes modulo 64. Private pages recheck current owner,
birth/operation/token validity and derived bucket, including the lookahead;
continuations are scoped to claim kind and shard. They do not hydrate source,
require a current Namespace, or authorize claim release. Retained claims lacking
membership are not silently converted by retries; view-build/coverage and
automatic operation ownership/scheduling remain activation prerequisites.

Private native UPDATE publication writes only authored envelope columns through
exact resource/version/token/intent/frozen-proof/retirement/pending/deletion CAS.
Protected status, ownership, finalizers and raw frozen Translation evidence
remain in place; publication retains the pending token until the owning
adapter closes it. The primitive refuses ATTACH rather than inventing
server-owned relationship metadata. Parent/claim/Translation authorization and
acknowledgement recovery must be supplied by the complete guarded adapter
before public activation.

Private native relation binding/completion resolves the Variant UID locator and
reads current exact source authority, not a supplied DTO. The pending head
operation/epoch and frozen namespace UID bind that source to its relationship.
Finish requires closed source-token evidence and the actual expected outcome,
preserves uncertain operations on locator/source drift, and advances the epoch
with complete-tuple CAS. These primitives do not replace current parent/domain
authorization or cooperating writer acquisition order; full retirement orchestration,
conversion/coverage and public routing remain separate activation requirements.

Private native parent proof reads current committed Namespace identity, both
Product UID/name locators and exact resource-sized Product authority metadata
through SERIAL reads. It verifies frozen Namespace incarnation, resource
version and existing UID-retirement evidence without hydrating spec/body/status.
Missing held-locator authority is not positive absence; inconsistent locators
or retired evidence fail closed. Terminating metadata is available only when
explicitly requested for cleanup. These reads do not lock multiple partitions,
authorize attachment or certify options/readiness; the complete adapter must
coordinate Product writers and recheck current evidence after acquisition.

Private source retirement retains its envelope and UID locator, marks the
existing internal `translation_retired` flag, closes/rotates the mutation token
and clears every discovery bucket through one exact terminating REMOVE CAS.
Protected ownership/status, finalizers, frozen proof and bucket snapshots fence
stale retirement. It is neither a public authored retirement state nor complete
parent/dependent/Translation removal authorization.

Committed REMOVE completion uses explicit fresh retirement evidence, never a
normal source DTO or row absence. Native evidence reads only retained identity/
version/fence, frozen Namespace proof, ownership, deletion/finalizers and physical
retirement/discovery state through the UID locator; authored spec/body/status
are not hydrated. The bound head's expected version, old blocking owner and
closed token must match before decrementing once and advancing its epoch.
Owned bound recovery can finish this outcome or prove a live abort that retains
the blocker and closes its token before head release. Missing or ambiguous
evidence leaves the operation pending. Global UID retirement, claims/dependents,
unbound REMOVE recovery, automatic scheduling and DELETED journal cutover still
belong to the complete adapter and conversion/coverage activation gate.

Private UID-retirement publication uses existing
`translation_target_tombstones_by_uid` authority after fresh qualified retired
metadata/version proof. Both preparation and publication condition the exact
namespace/creation birth address; conflicting ownership is retained. The
permanent flag is retryable without compacting source or UID locators. It does
not settle the name/material Translation head or release claims/dependents;
complete guarded retirement/recovery and journal cutover remain gated.

Head-first recovery additionally accepts terminating REMOVE sources without
explicit claims. The same captured-source/unchanged-head order prevents a
delayed recovery from reopening a source token after another actor completes.
Existing owned tokens are verified and bound, never replaced; conflicting
intents retain the head. Recovery then uses proved settlement, preserving the
blocking child on abort. Caller ownership/abandonment proof, complete claim
execution and automatic scheduling remain separate requirements.

Private name/SKU release requires fresh qualified retired source/version and
an exact permanent UID-retirement birth record. Retained metadata includes SKU
without authored hydration. Claim deletion compares UID, creation timestamp,
operation and token under the frozen Namespace UID; absent claims are retryable,
while replacement/changed/malformed ownership is never removed. Reservation,
lookup and release share the bounded owner reader. This is retirement-only,
and a missing/empty SKU is a proved no-claim step, never an empty-key delete,
not permission to compensate an assigned live SKU or complete combination
claims; guarded execution and automatic work scheduling remain gated.

Private provisional-SKU compensation uses current exact live source/birth and
unchanged version, requiring no active intent, a distinct nonempty closed token
and an unassigned SKU. It then reuses exact-owner conditional deletion. Active,
published, unfenced, terminating and replacement evidence cannot be compensated.
Closing the token before release fences a delayed authored publication even
when the public version never changed. Caller ownership/abandonment permission,
automatic claim discovery and complete intent orchestration remain separate.

Shared attachment preparation preserves the source's status, finalizers, frozen
proof, generation and foreign owner JSON, appending only the verified blocking
Product owner. It refuses an already-bound or positively resolved/ready child,
changed authored data and mismatched/terminating parent metadata. Memdb uses
these helpers inside its existing guarded transaction. Private native
read-only preparation additionally requires current source authority and an
already-bound exact head operation/epoch/token, then current Product metadata
at the head's expected version. It writes neither ownership nor version/token
closure. A separate private source-side ATTACH CAS publishes only resource
version, that prepared owner image and Product-UID bucket. Exact nullable
ownership/status evidence additionally fences publication; those protected
fields cannot be overwritten by a stale image. Status, generation, finalizers,
authored data, frozen proof and pending token remain unchanged. Head completion
requires actual published ownership and subsequent source-token closure.
Complete domain acquisition, cooperating conditional writers and public
activation remain separate requirements.

Private bound UPDATE/ATTACH settlement verifies current source token/intent, namespace
incarnation and old/next version, including the reserved digest for published
data. It closes the source token before completing the head, or finishes an
already-closed proved outcome. Shared ownership/version/digest completion is
preflighted before closing an active token; actual closed authority is still
re-read before head completion. Ambiguous published ownership retains both
the active source token and pending head. Unbound heads and
explicit claim changes require the complete recovery adapter. Discovery alone
does not authorize abort: the caller must own the operation or prove abandonment.
Source and metadata readers reject dangling pending buckets without an intent,
rather than treating such authority as a completed operation. Automatic
ownership/scheduling, pre-source recovery and public activation are not supplied
by this primitive.

Private recovery can now resume an unbound UPDATE/ATTACH head by capturing the
exact source snapshot through its UID locator, preparing/verifying that
operation's token, then rechecking the unchanged pending head before source
CAS. It binds the token and delegates to bound settlement. Missing or conflicting
source evidence retains the head. A delayed source reservation uses its original
snapshot and cannot resurrect an intent after closure. Operation ownership/
abandonment permission and automatic scheduling are not supplied by discovery.

Private UPDATE abort recovery also supports exactly one provisional first-SKU
key: `NewClaimKeys=["sku:<exact-value>"]`, with `OldClaimKeys` empty. It requires
an unassigned live source at the original version, closes its original token,
then verifies fresh birth/version/closed-fence evidence before exact-owner
compensation and head completion. Valid replacement claims remain untouched;
malformed ownership retains the closed-source pending head for resumable work.
Head-first recovery applies the same captured-source/unchanged-head protocol
before binding. Assigned SKUs and committed claim-aware outcomes are refused;
this does not enable claim-aware publication or automatic abandonment.

The subsequent private qualified first-SKU publisher supports already
UID-bound UPDATE operations. Shared preparation requires exact namespace UID,
SKU, Variant UID, birth timestamp, operation and active-token claim evidence,
and retains all protected envelope fields. Native publication freshly reads
conditional SKU ownership and the bound Product-head intent, then publishes
through the existing captured-source CAS. Ordinary native publication refuses
an unproved first-SKU transition. Committed recovery requalifies the retained
claim before source closure/head completion and never releases it; malformed,
missing or replacement ownership retains coordination. This does not supply
namespace/repository/current-parent/Translation guards or automatic operation
ownership.

The qualified private publisher also supports a never-attached first-SKU UPDATE
with no Product UID/epoch or Product owner. Unresolved status and fresh exact
SKU ownership are required; captured owner references/status, including null
cells, join the authored publication CAS without replacing foreign metadata.
No Product head or owner is fabricated. Publication keeps its source intent
pending until private headless settlement verifies original/next version,
committed digest and exact current claim ownership, then conditionally closes
the source using captured nullable owner/status metadata. Aborted/late claim
inventory recovery uses fresh exact UID/birth/incarnation authority: a different
non-reused token and no assignment of that SKU prove the old claim cannot be used
by a delayed qualified publisher. Exact owner-tuple deletion preserves replacement
and committed ownership even across later source versions. This needs no extra
table or retained execution receipt. Source-free creation recovery, automatic
ownership/scheduling and public activation remain incomplete.

Migration `016` includes nullable head `pending_bucket` and
`product_variant_relation_heads_by_pending`. Updating heads use
`pv-relation-pending-v1/<shard>` with the all-byte Product UID hash; all other
phases clear the bucket atomically with their head transition. Bucket is part
of the native conditional snapshot and malformed retained membership fails
closed. The view includes both base key columns and only that one additional
key column; epoch/operation are thin projected metadata. Private shard pages
use exact Product UID/namespace UID keyset continuation, at most 250 current
heads plus one verified lookahead, and no source hydration or catalogue scan.
Retained updating heads without buckets require conversion and independent
authority verification before coverage can certify discovery completeness.

Each proposed view includes all immutable base-key columns and exactly one
additional encoded bucket column in its primary key. Projection generation,
coverage and rebuild progress are persisted separately from resource authority.
Views do not authorize uniqueness, release claims or prove absence of pending
blockers. Unknown or rebuilding coverage cannot produce a complete-list claim.

Retire the old `_by_namespace`, `_by_name`, `_by_sku` and `_by_product_ref` paths
only after verified retained-data conversion and cutover; retain their data until
explicitly approved cleanup. Preserve `_by_uid` identity and all existing
Namespace/Repository/Translation authority. Do not apply a fresh-keyspace reset
or silently amend migrations `001`-`015`.

The staged discovery encoding uses CRC32 over all 16 UID bytes modulo 64,
with two-digit shard suffixes. Namespace and pending buckets are
`pv-namespace-v1/<namespaceUID>/<shard>` and
`pv-pending-v1/<namespaceUID>/<shard>`. Authored-parent-name buckets are
`pv-parent-name-v1/<namespaceUID>/<base64url(parentName)>/<shard>` using unpadded
UTF-8 bytes; bound Product-UID buckets are
`pv-product-uid-v1/<namespaceUID>/<productUID>/<shard>`. The encoding is exact
and incarnation-scoped; it performs no case folding or display-name rebinding.
Conversion and guarded writers must use the same encoding and verify source
membership before coverage can enable readers.

Migration `016` includes `global_bucket` and the shadow
`product_variants_by_global` view. Global buckets use `pv-global-v1/<shard>`
with the same all-byte UID hash; their scope has empty namespace/namespace UID
and metadata kind. Global rows retain their namespace name and frozen UID.
Readers verify current name-to-UID ownership and committed Namespace authority
per candidate, including lookahead, and repeat the proof on hydrated sources.
They cannot transfer old-incarnation membership to a same-name replacement.
Retained rows lacking global buckets do not certify absence: conversion,
global view build and coverage remain activation prerequisites.

Each list fetches only requested-page candidates plus fixed shard lookahead,
not all members. A page <=250 hydrates <=250 variants; parent proof is shared
within a Product page where possible and otherwise at most one per item.
Missing/stale index rows trigger explicit repair/continuation, not silent
whole-family fallback.

The unresolved-parent discovery entry is durable before admission completion
is acknowledged. Parent creation and variant bootstrap/relist both discover it;
a missed create event cannot strand an admitted variant. Reuse an existing
parent-name projection only if it includes never-attached variants and supports
bounded pages, not only resolved Product UID members.

memdb implements the same behavioral contract in transactions, including
failure/retry and concurrency tests. It does not substitute for Scylla
multi-partition conditional/recovery evidence. New authoritative watch changes
continue through the shared CDC-backed journal; no per-kind journal is added.

Any retained derived projection must converge automatically on startup/resume,
detected drift and bounded recurring verification, without routine operator
audits/repair or catalogue-sized RAM. Reuse existing maintenance logic and
durable work/cursors behind the owning API/controller boundary, or verified
database-managed maintenance. Preserve true authority/claim conflicts for
explicit diagnostics rather than inventing a winner; manual tools are
diagnostic/exceptional facilities, not the normal recovery mechanism.

## State machines

The spec's lifecycle/SKU tables are normative:
`Absent -> Active -> Terminating -> Removed`, with recreation creating a new
incarnation; SKU is `Unassigned -> Assigned(value)` with no change/clear
transition. Readiness is an orthogonal reversible observation, not an authored
retirement or publication state. Reuse of the same event/value can be a no-op;
stale UID/version or unevaluable guards cannot become success.

Admission and readiness are separate: `Active` includes unresolved resources.
Creating the dependency later changes observed conditions/ownership through
reconciliation, not the variant's authored source or generation.

## Recovery and initial deployment

Coverage includes claims, parent UID evidence, relation counts/projections,
Translation target coverage and pricing-profile evidence. Bounded resumable
recovery/revalidation records cursor/epoch/phase; an old receipt is not current
coverage. There is no supported prior-release baseline requiring a general
upgrade/backfill program. Initial deployment preserves authoritative and pending
state; incompatible downgrades are unsupported and failures are fixed forward.
Retain conflicts and malformed records for explicit authored correction;
never select an arbitrary winner, synthesize zero money, rebind by name, or
rewrite source. Unknown intents/reservations remain conservative blockers.
Final removal closes the exact incarnation before releasing claims; delayed
cleanup cannot release a replacement's claim.
