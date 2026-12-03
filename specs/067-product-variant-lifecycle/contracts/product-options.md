# Keyed Inline Product Options

**Scope**: FR-045 through FR-050, the structural slice of #492.
The structural authoring shape is implemented in typed Go models, JSON schemas,
GraphQL definitions/converters and source parsing. Source uses `Choice` while
GraphQL maps explicitly to `CHOICE`. Product Translation descriptors address
owned inline and choice titles by exact keys; old flat paths are not aliases.
Private canonical encoding and native conditional ownership/inventory/publication
primitives also exist. These changes do not activate the public native lifecycle
facade, certify retained-state conversion or complete domain execution. Local
shape/membership validation does not establish current authorized parent evidence
or readiness; writer-fence orchestration and full activation remain separate gates.
Enabled Translation controller startup now coalesces the existing durable
bounded full-source revalidation, including sources behind a retained sweep
cursor. Retries/quarantine and target bindings remain intact; old descriptor
evidence is recomputed without silent path retargeting. This does not certify
native target coverage or enable public Translation routes.
The actual JSON schemas compile in the existing Draft 2020-12 test runner and
share the parser's structural source corpus. Inline/choice title patterns spell
out Unicode whitespace rather than relying on engine-dependent `\S` semantics.
Duplicate keys and aggregate choices remain semantic checks; valid local
selections do not require a parent read.

## Selected structure

Product owns local option bindings. Each has a stable `key` and an `inline`
definition containing `title`, authored `dataType: Choice` and keyed `values`.
Each choice contains `key` and `title`. Variant selections contain only
`optionKey` and `valueKey`, resolved through that variant's Product.

```yaml
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: personalized-tee
  namespace: acme-store
spec:
  title: Personalized T-Shirt
  options:
  - key: color
    inline:
      title: Color
      dataType: Choice
      values:
      - key: white
        title: White
      - key: black
        title: Black
  - key: size
    inline:
      title: Size
      dataType: Choice
      values:
      - key: m
        title: Medium
---
```

```yaml
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: personalized-tee-black-m
  namespace: acme-store
spec:
  title: Personalized T-Shirt - Black, Medium
  productRef:
    name: personalized-tee
  selectedOptions:
  - optionKey: color
    valueKey: black
  - optionKey: size
    valueKey: m
---
```

SKU remains optional under the separate SKU contract. The structure supports
independent/dependency-late authoring: key grammar/duplicate checks are local;
offered-key checks wait for an absent Product, not a resubmitted Variant.
Actual variants are authored explicitly; do not generate a Cartesian product.

Follow the enum boundary established by [#549](https://github.com/gitstore-dev/GitStore/pull/549):
frontmatter/JSON Schema uses UpperCamelCase `Choice`; GraphQL uses
`ProductOptionDataType.CHOICE`. Typed ingestion and explicit GraphQL projection/
mutation serialization map between them, including Git/Admin roundtrips.
The new discriminator has no legacy spellings to preserve: do not introduce
case-folding aliases. Existing enum compatibility elsewhere remains unchanged.
Option/value keys, titles, arbitrary values and Markdown are not enum-normalized.

Only the inline source is supported here. `definitionRef`, `valueKeys`, other
data types, swatches/File presentation, attribute facts and buyer-input roles
are rejected as unsupported fields/types, not accepted as unresolved promises.
This does not create an AttributeDefinition resource or its storage/actions.

## Identity, bounds and change behavior

Keys are case-sensitive, exact lowercase DNS-label strings, 1..63 ASCII bytes:
`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`. Never derive or normalize keys from
titles, SKU, translations or list position. Option keys are unique per Product;
choice keys are unique per inline definition; selections have unique option
keys even before their Product exists. Duplicate titles are allowed.

Initial bounds: <=32 option bindings/Product, <=256 choices/inline definition,
<=4,096 total choices/Product and <=32 selections/Variant. Titles are required
nonblank text of <=200 Unicode code points. JSON Schema enforces local shape
and lengths; shared semantic validation also enforces key uniqueness, nonblank
titles and the aggregate choice ceiling. Existing lower document/candidate
limits still apply. No new Cartesian expansion or per-variant family scan.

Product options, values and Variant selections may be empty at the structural
layer. This alone neither certifies readiness nor defines no-axis/default,
incomplete-draft or release-selection policy. Those remaining #492 decisions
must not be encoded accidentally through `minItems`, hashes or claims.

An option member's identity is `(Product UID, optionKey)`; a choice is scoped
under that option key. Editing a title or reordering members preserves identity.
Changing a key is removal plus addition, not a server-managed rename. Removed
keys strand affected selections, which remain authored and become non-ready
under the lifecycle contract; restoring the same compatible keys allows
reconciliation to recover. Reusing the same key within one Product UID denotes
the same authored member identity, not a fresh incarnation. Do not invent
member UIDs/tombstones or claim to detect a human change of meaning.

The Product relation fence protects option edits against attachment/status
races. Field removal is not resource deletion: no finalizer for each list
member, cascade removal of Variants, or server rewrite of selections. A new
Product UID never inherits an established variant's binding.

## Canonical combinations and freshness

After required completeness/compatibility checks, sort `(optionKey,valueKey)`
pairs by exact option-key bytes and reject repeated option keys. Encode the
domain `product-variant-options-v2`, pair count and each component with unsigned
32-bit big-endian byte lengths/counts. Precisely, with `lp(s) =
u32be(len(UTF8(s))) || UTF8(s)`, encode `lp(domain) || u32be(pairCount)`,
then `lp(optionKey) || lp(valueKey)` for each sorted pair. Hash with SHA-256 and
retain canonical bytes alongside the claim. Labels, translations, array order and SKU are not
hash inputs. Claims are scoped to Namespace UID and the verified resolved Product
UID, with exact owner Variant UID/birth/operation/token checks. Do not acquire a
combination claim against an absent parent or inherit one across replacement
Product UIDs.

For compatibility evidence use domain `product-options-compatibility-v1`:
`lp(domain) || u32be(optionCount)`, then each sorted option's `lp(optionKey) ||
lp("Choice") || u32be(choiceCount)` followed by its sorted `lp(valueKey)` values.
The type token comes from the typed discriminator, not raw transport casing;
titles and source wrappers are excluded. Parent
UID/version/fence evidence remains required at the appropriate commit/read
boundaries. Title-only edits do not change combination identity; they still
change Product material/source evidence and invalidate affected Translations.
Do not silently treat an old name/value hash as the keyed format.

The private native option reader pins strict keyed facts and Product metadata
to the same SERIAL authority row/version. It retains a compatibility hash
separately from Product UID/version and frozen Namespace proof, and excludes
body/status and presentation from the resulting snapshot. A title-only edit
may preserve compatibility while invalidating an old version pin; restoring
keys also requires current source evidence. Incompatible retained shapes fail
closed rather than being guessed. The lightweight metadata-only reader remains
unchanged. Callers must still acquire the domain, relation and Translation
guards needed for publication; this read is neither authorization nor readiness.

Shared preparation supports a first complete combination from empty selections
on an already UID-bound, blocking Variant. Storage supplies keyed parent evidence
with a separately qualified relation epoch and exact combination ownership;
plain and SKU-only preparation cannot consume a declared combination claim.
The internal new-key list is `combination:<canonical-hash>`, optionally followed
by `sku:<exact-value>` for a first assignment. No old claims, replacement of
nonempty selections or no-axis/default publication is enabled by this slice.
Missing/null/empty SKU does not require a claim. Preparation preserves protected
metadata and the pending source token/intent; it neither commits nor settles
claims and is not native publication or public authoring activation.

The private native first-combination publisher consumes fresh exact claim
ownership and a version-pinned Product key snapshot under the bound held head.
It rechecks that head and conditionally writes the prepared authored fields,
pinning captured owner/status and source version/token/intent. Plain and SKU-only
publishers cannot consume declared combination claims. A successful write
retains both claims and pending coordination until qualified joint settlement;
source closure fences an old captured publisher. This is not automatic recovery,
complete Namespace/Repository/Translation guard orchestration or public activation.

Private bound first-combination settlement verifies the committed canonical
selection hash/bytes and exact held combination and optional first-SKU owner
before closing the source and completing the head. Abort requires the original
empty-selection image; source-token closure precedes exact-owner compensation.
Combination compensation freshly checks UID/birth, Namespace incarnation,
original version, bound Product and a different closed source token. Missing
committed or malformed evidence retains coordination. Head-first recovery
resumes closure/compensation, preserves replacements and reclaims late old-token
reservations. These paths still require operation ownership or proved
abandonment and domain guards; they do not schedule automatic recovery, authorize
source-free creation cleanup or enable replacement of nonempty selections.

Ordinary and SKU-only preparation cannot bypass this qualification by omitting
combination keys: a UID-bound Variant's canonical selections must remain
unchanged without combination evidence. Reordering is allowed; first selection,
replacement and removal are refused. Unattached authored selection edits remain
dependency-independent. An unchanged retained Spec may remain opaque, while
Spec-changing bound legacy selections require conversion rather than guessed
keys. Native selection-changing ordinary and first-SKU publication pins captured
owner/status evidence so late binding cannot bypass the selection gate.

Independent private claim-inventory compensation may reclaim a late reservation
after source/head settlement from fresh same-UID/birth/Namespace authority with a
different closed token. A bound Variant must still reference that Product with
empty selections, explicit durable non-assignment or a valid assigned marker for
a different hash. Bound nonempty selections with unknown state or assignment to
the inventoried hash remain held. An unbound source
must have unresolved status and valid keyed selection facts, but its selections
may be empty, unchanged or subsequently edited: no combination is assigned before
binding, and every native claimed attachment needs the exact owner operation/
token that has been fenced out. Replacement claims and active operations remain
held, including when the public version advances. Missing or malformed evidence
never permits cleanup. This path is not operation ownership or an automatic
recovery scheduler.

Shared combination-aware first-attachment preparation binds already-authored
complete selections on an unattached Variant using parent key compatibility,
relation epoch/Namespace identity and exact provisional combination ownership.
It adds a blocking Product owner while retaining authored Spec bytes/body,
generation, SKU and protected metadata. Equivalent formatting is not an
authored rewrite. Missing/null/empty SKU needs no new claim; an assigned SKU
cannot change during attachment. Incomplete/legacy selections, claimed-scope
substitutions, already-bound/positive-ready sources and authored edits fail
closed.

The private native claimed-attachment publisher verifies the held unbound head
with delta +1, fresh Product version/key snapshot and exact combination claim.
An assigned SKU additionally needs a fresh owner matching the Variant UID/birth;
its earlier assignment operation/token need not match the attachment operation.
It preflights committed completion, rechecks the whole held head and uses the
captured source/token/protected-metadata CAS to append ownership and UID-bucket
membership, preserving authored bytes/generation. Ordinary native attachment
cannot bypass combination proof by omitting declarations for a currently complete
selection.
Publication retains the source/head intents and claims. Attachment-specific joint
settlement checks the committed canonical selection/claim and existing assigned
SKU UID/birth before closing the source and completing delta +1. Abort proves the
original unbound, unresolved authored digest/hash at the original version, then
requires a different closed token before exact combination compensation. It never
compensates the earlier assigned SKU. Replacement combination owners survive;
missing/corrupt commit proof retains coordination, and interrupted post-closure
compensation can resume after evidence repair. Independently inventoried claims
arriving after a completed unbound abort use the closed-token/unresolved-source
proof above without reopening the old head; assigned SKU is untouched.
Private native unclaimed attachment supports valid keyed selections that are
incomplete or not offered by the current Product. It verifies the held unbound
head/epoch/delta, fresh Product version/options and any existing assigned SKU
UID/birth, then preflights completion and rechecks the held head before the same
protected source CAS. It adds UID ownership/discovery without acquiring a complete
combination, rewriting authored selections or advertising readiness. Current
complete selections still require declared/exact combination evidence; stale
parent/head, missing/foreign SKU and changed protected metadata cannot publish.
The parent snapshot comes from authority, not an unproved caller DTO.

Shared unassigned-combination preparation supports the first complete selection
from an already-bound incomplete/invalid keyed selection, optionally with first
SKU assignment. It requires durable source non-assignment proof and fresh old-
claim absence, bound to UID/birth/Namespace/Product/version/operation/token and
the exact previous canonical selection hash. Missing claim authority alone does
not prove non-assignment; an assigned claim may have drifted. Complete or legacy
prior selections and missing/substituted evidence fail closed. The empty-only
preparer retains its original contract.

Private native authority now retains nullable `combination_hash` in the unfinished
016 migration: null means unknown/legacy, empty means proved unassigned and a
canonical hash means assigned. Qualified attachment and first-combination writes
publish it atomically; ordinary and first-SKU authored writes preserve it. Their
CAS compares the captured nullable state. A nonempty marker requires bound
ownership and matching strict keyed selections; inconsistent authority fails
closed rather than being inferred from claim presence or absence.

The private native first-complete publisher requires the empty marker for prior
nonempty selections, a fresh SERIAL absence read of their exact canonical hash,
current parent options/head and the exact new combination/optional first-SKU
claims. Incomplete and unoffered previous selections qualify; unknown or assigned
authority, existing/corrupt previous claims and a late marker change cannot
publish. Committed settlement additionally requires the assigned marker matching
the new hash. Abort accepts original-version nonempty selections only with durable
non-assignment, then closes the token before fresh exact-owner compensation.
Interrupted compensation resumes without releasing replacement owners; unknown
or assigned authority remains held. No original authored digest is reconstructed:
the unchanged original version, durable non-assignment and closed non-reused token
prove that this operation's provisional claim cannot publish.

Private complete-to-complete replacement preparation additionally requires
source-bound durable assignment evidence and fresh ownership of the exact old
canonical claim. The old owner must match Variant UID/birth/Namespace/Product;
its original operation/token may differ from the new operation. The intent
declares exactly one old combination and the different new complete combination,
optionally followed by a first-SKU claim. A prior selection need not remain
offered by today's Product: its durable assigned identity is retained while the
replacement must pass current options/head checks. Missing/substituted assignment
proof, missing/foreign/corrupt old claims and same-hash or incomplete replacements
fail closed. Native publication atomically replaces authored selections and the
assignment marker while retaining both claims and pending coordination.

Replacement settlement verifies the committed new marker/claim/SKU before source
closure. Only then may it release a superseded same-UID/birth claim, rechecking
the held head after reading that claim so a subsequent operation's acquisition
cannot become its cleanup target. Missing old claims are retryable and foreign
replacement owners survive. Abort verifies original-version assigned authority
and its retained old claim, closes the token and compensates only the new claim/
first SKU; it never releases the assigned old combination. Interrupted cleanup
resumes from the held intent. Independent inventory may later reclaim a closed
old-token reservation when valid authority proves a different hash is assigned;
the current assigned hash and active/unknown authority remain protected.

Private first assignment of unchanged selections covers the dependency-late
case where an attached but unassigned selection becomes complete/offered after
Product edits. It requires source-bound durable non-assignment, fresh current
Product/head and an exact new claim for those same canonical bytes. This path
does not require absence at the new claim's own key: that key is already held
provisionally by this operation. Unknown or assigned authority cannot qualify.
With no authored edit it preserves exact Spec/body and generation; the public
version and private assignment state advance. The usual first-combination
commit/abort settlement applies without deleting accepted content or requiring
authors to resubmit selections.

The memdb adapter consumes these shared publication modes inside its exclusive
write transaction. Private claim rows retain exact Namespace/Product/hash,
canonical bytes and Variant UID/birth/operation/token; a private UID/birth
assignment row distinguishes unknown, known-unassigned and assigned sources.
Unclaimed incomplete/unoffered attachment records non-assignment, while complete
offered attachment requires the exact declared combination. Publication checks
current Product/head/options, writes claim/source/assignment and releases an old
claim atomically with source closure and owner/Translation projection updates.
Final removal verifies and releases the current exact claim in that transaction.
Failed or aborted work cannot release another source's assignment or publish an
event. Competing publishers, nonempty unoffered sources, actual Product-key
restoration with unchanged authored selection/generation, missing old declarations,
substituted claims, claimed attachment, abort/retry, replacement and final-removal
reuse pass backend-neutral contracts and race tests. Private authority-loss,
foreign-owner and corrupt-byte tests verify that replacement/removal retain
accepted sources and ambiguous claims; restored qualified authority permits
removal. Unknown assignment on a bound nonempty source cannot be treated as
claim-free deletion. This transactional backend
does not need native-style provisional-claim settlement.

Complete domain guard/authorization orchestration, selection removal, refresh of
an already-assigned same-hash claim, automatic recovery ownership/scheduling and
public activation remain unfinished. These private primitives do not advertise
readiness.

## Product and Variant schema contracts

- [product-schema.patch.json](product-schema.patch.json): RFC 6902 patch against
  `schemas/catalog.gitstore.dev/v1beta1/product.schema.json`.
- [variant-schema.patch.json](variant-schema.patch.json): matching patch against
  `schemas/catalog.gitstore.dev/v1beta1/variant.schema.json`.
- [product-options.graphqls](product-options.graphqls): replacement definitions
  for existing Product option input/output and Variant selection output, plus
  new inline/choice types.
- [admin.graphqls](admin.graphqls): Variant authoring selection input.

The patches specify this structural slice only, not the separate SKU/pricing
schema changes. Apply to temporary copies/in memory for review; do not patch
the live schemas during planning. The GraphQL replacements replace, rather
than extend alongside, old definitions with the same names. Existing Product
mutations, grants, envelope, category/lifecycle and reference contracts remain.

Implementation changes both schema families, Go catalog/datastore/wire models,
Go/Rust ingestion and validation, GraphQL generation/converters, controller
projections, combination evidence, examples and fixtures together. Reject old
`name`/`value` option shapes after activation; do not add dual-format guessing,
implicit key generation or server-authored conversion of Git content.

No supported released baseline is assumed. Audit development fixtures/source
for authored correction before enabling this shape; retained incompatible
rows must not gain positive compatibility evidence or be silently dropped.
Use coordinated activation/fix-forward, not a prior-release migration program.

## Translation alignment

Update the existing Product target descriptor explicitly:

| Purpose | Selection identity / eligible text |
| --- | --- |
| Option binding list | `spec.options` selects exact `key` |
| Owned option title | `spec.options{color}.inline.title` |
| Choice list | `spec.options{}.inline.values` selects exact `key` |
| Owned choice title | `spec.options{color}.inline.values{black}.title` |

Keys, data type, offered membership and Variant selections are not translatable.
Keep Product/Variant title/body support and all source/material/coverage fences.
Advance descriptor/material evidence and revalidate affected Translations;
old `spec.options{color}.title` does not silently retarget to the new leaf.
This scoped contract supersedes the older Product name-selector/flat-title row
in spec 071 when implemented, not its unrelated target or lifecycle guarantees.
An absent permitted target remains admissible unresolved. No reference traversal,
new target kind, localized merging, precedence or fallback is introduced.

## Reusable-attribute handoff

Keep the binding wrapper separate from its definition content. A future #492
design may replace `inline` with `definitionRef` plus explicit offered
`valueKeys`, retaining the binding key and equivalent choice keys. That
extraction should preserve Variant selections and combination identity when
meaning/keys are preserved. This is a compatibility seam, not a supported
reference form or promise of automatic extraction. Translation ownership/path
changes still need that design's explicit authored retargeting/override rules.

#492 remains open for reusable definitions, reference resolution and UID-aware
shared dependencies, other types/cardinality/roles, no-axis/default/incomplete
and publication policy, DAG/deletion semantics, swatches/media, ProductType,
extensions and release/localization reproducibility. This slice does not
accept those proposed ADRs or close the issue.
