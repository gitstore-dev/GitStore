# Static Pricing Validation Contract

**Scope**: FR-039 through FR-044. This defines admission/read safety, **not the
pricing runtime contract**. The API parser now implements the monetary
structure below, with matching local schema bounds. A separately tested
candidate validator implements typed CEL, AST/cost bounds, process-wide
backpressure and cooperative deadlines. Git/Admin shared preflight now consumes
it after authorization, once per candidate's changed Variant set. Committed
Git/Admin admission now shares one bounded candidate check, carries immutable
in-process results through the policy chain and publishes UID-bound evidence
with the source write. Protected status mutation/revalidation remains pending.
Canonical pricing-content hashing and strict lazy
stored-price projection are implemented separately. Profile fingerprinting and
UID/content/count-bound candidate evidence helpers are tested and consumed by
committed source publication and current reads. Unified status evidence ownership/
revalidation and public GraphQL authoring mutation activation remain unfinished.
Reviewed typed authoring inputs are declared and generated, and the private
Git-delegating adapter consumes them. No public create/update mutation is
activated by those input definitions. This is not complete pricing profile
activation.

## Versioned profile: `pricing-static-v1`

The profile digest includes permitted AST/operators/paths, all limits, money
grammar, the supported currency catalog and digests of observed dependency
behaviour: a fixed expression corpus compiled through the CEL validator and a
fixed amount corpus parsed through the decimal parser. It records behaviour,
not module versions, so dependency updates that preserve acceptance keep stored
evidence valid. Disable macros/extensions/custom functions.

| Element | Static acceptance |
| --- | --- |
| Root variables | `region`, declared `map<string,string>`; no customer or segment root |
| Allowed paths | Exactly `region.code`; AST validation rejects other selections, computed indexing and whole-map use |
| Values/operators | Boolean literals, string literals, parentheses, `!`, `&&`, `||`, string `==`/`!=` |
| Result | Compile/type-check must prove Boolean, not `dyn` or another type |
| Forbidden | Other identifiers/functions/operators, comprehensions/macros, object construction, remote calls, time access and execution |

Examples `true`, `region.code == "US"` and
`region.code == "US" || region.code == "CA"` are statically accepted.
`customer.group == "vip"`, `customer.segment == "vip"`,
`42`, `cart.total > 10`, `region.typo == "US"`, `size(region.code) > 0`
and `"true"` are rejected by type or profile checks.

UserDir/RBAC's `system:customers` classification is an authorization identity,
not a merchandising segment. Specs [065](../../065-kratos-user-directory/spec.md)
and [066](../../066-git-backed-rbac/spec.md) do not supply VIP-style pricing
groups. Customer segments and their pricing symbols remain deferred; do not
rename the obsolete group field to a segment field or expose authorization
groups as pricing eligibility inputs.

The region declaration is **not a promise of runtime variables or their
meanings**. A future runtime must separately review context compatibility.
Historical customer-group examples are obsolete, not compatibility requirements.
General parse-only CEL previously
accepted outside this allowlist requires audit/authored correction before
activation. Expanding it requires an explicitly versioned profile change.

Call CEL compile/check, inspect the AST and output type, and perform bounded
static cost estimation. Never build/evaluate a CEL program to validate a
sample cart. Unknown/unbounded maximum cost is an explicit rejection, not an
invented runtime input-size assumption. Static comparisons whose estimated cost
cannot be bounded may therefore be rejected even if their types are Boolean.

## Enforced initial limits

All numeric maxima are inclusive. Count candidate additions/updates before
compilation; rejected oversized candidates do not move the Git ref.

| Limit | Maximum |
| --- | --- |
| UTF-8 expression bytes | 4,096 |
| Parser recursion / AST depth | 32 / 32 |
| AST nodes per expression | 256 |
| Constraints per price | 16 |
| Prices / expressions per variant | 64 / 128 |
| Aggregate expression bytes per variant | 256 KiB |
| Changed variants per candidate | 64 |
| Prices / expressions per candidate | 1,024 / 2,048 |
| Aggregate expression bytes per candidate | 2 MiB |
| Estimated static maximum cost | 1,000/expression; 100,000/candidate |
| Admission compile concurrency | 8/API process, with at most 32 waiting candidates |
| Cooperative validation deadline | 2 seconds/candidate, within the outer authoring deadline |
| Validation-result cache | Disabled; zero retained entries |

Measure each compile's duration; check context before/after each bounded compile
and before acceptance. cel-go `Compile` is not context-preemptible: the deadline
is cooperative, not a false hard wall-clock guarantee. Input/AST/worker bounds
limit an in-flight compile; tests must establish acceptable worst-case behavior
for the pinned profile before activation. Oversubscription returns explicit
backpressure rather than unbounded goroutines.

No expressions means no compiler invocation. Absent CEL/profile is operational
unavailability only when that validation is required. Invalid source/profile
violations are field-specific author errors, not retryable lookup outages.

## Monetary profile: `pricing-money-v1`

Use the exact grammar `^[+-]?[0-9]+(\.[0-9]+)?$`, <=36 ASCII bytes,
<=34 total digits and <=8 fractional digits. Require all bounds simultaneously.
No exponent notation, whitespace, bare decimal point, NaN or infinity.
Parse with existing shopspring/decimal, without float conversion or rounding.
Preserve exact numeric value and Git-authored text; GraphQL Decimal output may
use its existing canonical exact representation, not promise lexical identity.

Signed numbers are structurally decimal data; acceptance does not decide which
strategies may use them or their percentage/tier meanings.

Currency is exactly three uppercase ASCII letters, accepted by the x/text
`currency.ParseISO` CLDR catalog, excluding `XXX` and `XTS`. Record the CLDR
version and a digest of the accepted code set in the profile. Do not silently uppercase, fetch a live
catalog or imply this supported historic catalog covers every current ISO code.
Currency additions/removals are a profile migration, never a deployment-time
network lookup.

Require non-empty unique template names in each named price set, recognized
current strategy spellings, valid supplied timestamps with strictly increasing
endpoints, nonnegative quantity bounds and `max >= min`. Preserve nullable/
unbounded endpoints. Optional absent pricing and empty price/constraint lists
remain structurally admissible. This does not assign `All`/`Any` empty-list
truth values or certify any time/quantity/currency coverage.

JSON Schema handles local shape/grammar/bounds; the shared API semantic
validator handles uniqueness, catalog membership and cross-field checks.
The schema accepts null/omitted timestamp endpoints and optional constraint
names consistently with parsing, rejects blank price-set names and limits each
price to 16 constraints. Its 4,096-character expression bound is a local upper
bound, not a substitute for the API's 4,096-UTF-8-byte limit. A shared
schema/parser/static-validator corpus covers nullable values and both sides of
the inclusive count and ASCII expression bounds.
Before YAML struct binding, the parser checks authored pricing scalar types:
amounts, names, currency/strategy/operator identifiers and expressions must be
text, not coerced numbers/Booleans. Quantity bounds and priority require integer
scalars; explicit null is not an omitted minimum/priority default. Nullable
maximum and optional constraint-name semantics remain unchanged. These checks
run before compiler work through both Git and Admin shared preflight and retain
exact field attribution.
Unknown or case-mismatched fields in pricing, price-set, template, quantity,
strategy, eligibility and constraint objects are rejected before YAML binding
can silently discard them. This preserves the JSON Schema field contract in
both API validation entry points; it does not change retained Go JSON decoding.
Git parsing, pre-receive, post-receive and Admin validation invoke equivalent
rules. New GraphQL amount inputs are strings so the authored grammar is checked
before serialization; existing Decimal output remains exact.

The amount field keeps GraphQL `String!`. Its field-specific Go
`AuthoredAmount` binding rejects numeric, Boolean and null representations
instead of accepting gqlgen's ordinary String coercion of numbers. This does
not change String coercion on unrelated fields or introduce a public scalar.
The typed manifest adapter reuses `ParsePricingAmount` before serialization,
then the shared manifest/candidate validators repeat complete validation.
It preserves exact amount text, maps Inventory/Eligibility enum spellings,
retains timestamp instants and uses generated managed/min defaults. Omission
tracking is limited to SKU and create/update body fields.

Generated-registry tests exercise these inputs without exposing authoring
mutations. The private round trip covers generated decoding, real in-process
Git delegation/committed admission, retained SKU/body on omitted updates,
explicit body clearing, immutable assigned-SKU refusal and rejection rather
than dropping malformed price/strategy/constraint entries. This is not live
mutation or native production lifecycle activation.

## Evidence, ownership and legacy reads

API-owned evidence binds variant UID, SHA-256 of deterministic exact pricing
content, profile ID/full digest and successful type-checked expression count.
Digest serialization is versioned canonical field encoding preserving amount/
expression text and list order; no float or map-order-dependent hashes.
Null/absent optional pricing fields follow the admitted model representation,
with golden equivalence tests across both authoring paths.

The implemented content digest is SHA-256 over
`product-variant-pricing-v1` plus a NUL and the following binary fields. Presence
is one byte (`0`/`1`); lengths, list counts and integers are big-endian uint64.
Signed values use their two's-complement uint64 representation. Text is
length-prefixed exact UTF-8; invalid UTF-8 or unrepresentable timestamps return
an attributable error rather than replacement text or a partial digest.

1. Pricing presence, then price-set presence when pricing exists.
2. Set name and price count, followed by templates in source order.
3. Each template: name, currency, amount text, priority, optional from/until
   timestamps, optional quantity, optional strategy and optional eligibility.
4. Present timestamps: Unix seconds and nanoseconds, binding the exact instant
   independently of offset spelling. Present quantity: minimum, maximum
   presence and its value when present. Present strategy: type text.
5. Present eligibility: operator, constraint count and each constraint's name
   and expression text in source order.

Optional object presence is retained; nil/empty admitted lists both encode zero
elements. This helper streams into the hash without a canonical-content copy;
it does not assert monetary validity, current profile, UID ownership or trusted
compilation counts. The full fixture has a cross-language golden encoding,
including nanosecond timestamps and an amount beyond float precision.

The implemented profile fingerprint is SHA-256 over
`product-variant-pricing-profile-v1` plus a NUL and the ordered JSON descriptor
emitted by `encoding/json.Marshal` (including its default HTML escaping).
Descriptor fields are ID, CEL version, money profile, decimal-library version,
currency module version, currency policy, actual currency-catalog digest,
Unicode version, amount grammar, ordered rule list, sorted strategy list and
ordered named numeric limits. These bind the declared language/AST/cost rules,
no-work/error behavior, exact money/range/name checks and every finite profile
bound, including workers, waiting candidates, deadline and zero retained
validation results. Currency membership is independently fingerprinted as
SHA-256 over `pricing-currency-catalog-v1` plus a NUL and all accepted uppercase
three-ASCII-byte codes in lexical order. This finite enumeration is local, not
a live currency lookup. Dependency tests require profile review on pinned
CEL/decimal/currency-version changes. Static fingerprint reuse is not a cache
of validation results.

The candidate evidence helper validates all structure before compiling once
under one shared two-second deadline. Per-variant counts increase only after
successful checks; no evidence escapes any member's failed/partial candidate.
API-assigned distinct nonblank UIDs bind returned content/profile/count records.
Binding comparison checks exact owner/content/current profile and bounded
expression count without compilation. It is not authentication of supplied
status and cannot replace protected ownership, current-version CAS or authoring
integration. Helpers do not themselves write status. The committed adapter now
authorizes all changed Variant operations before one candidate check and hands
only immutable successful results to its policies. Policy/source handoff
rechecks exact content/profile; persisted records bind the API-assigned UID.
Malformed or incomplete successful compiler reports cannot mint evidence.
No partial candidate evidence escapes a failed check, and no check result is
cached across requests. Zero-expression candidates still need no compiler.

The committed source write stores matching evidence and summary hash/counts
together under its existing resource-version CAS. A create failure is retryable,
not an acknowledged callback; update conflicts preserve the previous source and
evidence. Same-source replay does not publish an extra status version or event.
Post-commit field failures retain source path/field diagnostics separately from
operational unavailability, backpressure and context failures. Parent lookup
outages are operational, whereas a genuinely absent Product remains deferred.
The source adapter does not replace the protected status boundary. The live
status mutation now checks `productVariant.status.write` before compilation,
requires exact opaque Variant ID/name/namespace/version, and supplies a separate
API-owned pricing result to guarded persistence. Matching current evidence
avoids recompilation; absent/stale/malformed/foreign-profile evidence is checked
again. The result binds the exact stored spec bytes, including failed checks,
and preserves authored content, admission/lifecycle/foreign conditions and raw
unrelated summaries. Invalid retained pricing is persisted as a negative
diagnosis; compiler/backpressure/context failures publish nothing. Condition
transitions and unchanged results retain no-op/version/event semantics.

The live status adapter also qualifies the returned namespace/name/UID,
authored spec/body/generation and resource-version transition. An unchanged
version requires unchanged status; a changed version must advance exactly
once. Missing or incoherent successful store results become retryable
`PRODUCT_VARIANT_STATUS_UNAVAILABLE` without rolling back accepted status.
Live-schema fault tests verify recovery using the current version and existing
proof without a second compilation or status version.

The guarded memdb adapter supports this pricing-only path without Product
readiness/existence, while retaining Namespace/Repository incarnation,
source-intent and Product-head guards. Generated GraphQL transport tests cover
metadata/status-only diagnosis of malformed money, stale CAS/profile/UID,
authorization-before-compilation, no-work, operational failures, positive proof
reuse and repeated static rejection. Live positive parent publication now uses
scoped Product read authorization, exact existing binding and transaction-private
parent/head/claim qualification after compilation. A changed parent refuses
publication without changing the source. The native guarded status/retirement
adapters and complete lifecycle orchestration remain
unfinished. No ordinary
whole-row writer substitutes for those capabilities.

The private native STATUS prerequisite now publishes only unresolved/negative
merged status under exact source and optional bound-head fencing, with a
domain-separated complete candidate digest. Owned bound/head-first/headless
settlement verifies committed status before protected source closure and again
before head completion. Corrupt status/source/binding and delayed writes retain
coordination. Native races and datastore/static checks pass. This is not the
public pricing adapter or guarded positive-parent publication. Its private
source CAS now reuses the namespace Translation clock, with exact new-key
authority cancellation, captured-write fencing and interrupted commit/release
recovery. Source-only grants invalidate target coverage rather than treating
retained proof as current material; invalid/no-op preflight acquires no grant.
Complete domain/target-material acquisition, positive qualification and full
orchestration remain required. Native source/Translation races and static checks
pass; public activation remains disabled.

The controller status client and metadata-only paged list/watch projection now
run through one unconditional ProductVariant runner, independently of Translation.
Translation target handoffs reuse it; no duplicate metadata observer is registered.
The pricing reconciler and persisted recurring sweep use the existing manager
worker pool and checkpoint. Startup ensures the sentinel without replacing
retained tokens, retry deadlines or quarantine. Registration/restart, checkpoint
reopen and affected controller race/static checks pass; full lifecycle
orchestration remains unfinished.
Fresh UID lookup now carries the termination flag. Terminating work invokes
guarded completion instead of compiling/publishing pricing; the client requires
an exact returned opaque ID before reporting success. Conflict, unavailable
completion and missing client retain positive retry. A failed completion result
is retried after refreshing the exact UID; explicit source absence completes
observer work, not storage cleanup. This shares the same
sixteen permits, cooperative attempt deadline, manager and disk queue. Metadata
termination, completion transport/schema and reconciler refusal tests pass.
The alpha runtime follows the existing controller absence baseline rather than
exposing a Variant-specific retirement query. A lost completion acknowledgement
retains retry until the next exact-UID read: a present source is retried and an
explicit absent source completes observer work. Lookup failures, malformed
responses and identity/scope substitutions remain retryable. Durable internal
retirement evidence still protects guarded claim, owner-index and blocker
cleanup; observer acknowledgement does not manufacture that proof.
Full cleanup orchestration and native public adapters remain unfinished.
Discovery retains the opaque root `id`
separately from `metadata.uid`; pricing requests use that exact root ID and
name/namespace/version, never derive an ID from cache UID text. The stream
reuses the existing 100-row paged adapter and journal bootstrap, rejecting a
missing root ID before page/cursor acceptance. The client preserves CAS,
missing-source and operational errors, refuses foreign conditions/summaries,
and maps explicit lifecycle clearing to `resolved: {product: null}`. Successful
mutation responses select only matching ID/metadata, accepting unchanged
versions without hydrating monetary or parent-status fields. A completed
negative pricing check is successful work, not an operational failure.
Missing/malformed or mismatched responses do not acknowledge work. Schema and transport tests,
affected status/listwatch/controller race suites, vet and staticcheck pass.
Private durable traversal and UID-job execution now use the existing disk queue,
metadata-only live pages/lookups and guarded status client. Name-work handoff
persists the UID obligation first; every UID attempt refreshes current version.
Operational failures retain a positive disk retry deadline rather than generic
quarantine, including across actual manager dispatch and checkpoint reopen.
Explicit source absence completes observer work; lookup errors retain retry.
Shared sixteen-worker/four-turn
limits bound the private core, and sweep work always retains its continuation.
The unconditional runner and durable startup/repeating sweep
are active; native authority and complete lifecycle
orchestration remain unfinished. Retained metadata
snapshots lacking root IDs must be refreshed from the live metadata source before
guarded validation work; the client deliberately has no decoded-UID fallback.

`PricingAccepted=True` means structural validation plus static checking,
including successful no-work validation when pricing is absent. It never means
eligible price, coverage, quote or release readiness. `compiledExpressions`
counts actually type-checked expressions only under matching evidence.
Controllers cannot supply trusted compilation counts or change admission-owned
pricing evidence; the API revalidator computes it during status work.

Price/profile changes invalidate positive evidence immediately on current
reads. Content events and the controller's durable startup/repeating metadata
sweep request API-owned checks through the existing status boundary, as defined
in [lifecycle storage](lifecycle-storage.md#pricing-revalidation-scheduling-and-recovery).
The sweep includes untouched variants and survives restart; it does not depend
on a new author edit, parent readiness or a synthetic profile-change event.
Use existing CAS to reject stale writes. Preserve original admission/source observations and other
condition owners. Bounded repair/revalidation diagnoses old-profile, invalid amounts/currency/
names/ranges without changing Git or dropping deletion protections.
This is defensive recovery, not a required prior-release migration program.

Strict typed converters return attributable field/resource errors for malformed
stored prices, including node/list/relationship/watch conversions. Never
silently produce zero, default currency/strategy, drop a rule or turn null into
success. Use existing GraphQL error/null propagation while preserving error
attribution and not certifying the remainder as an applicable price.

The implemented boundary resolves `ProductVariant.spec` lazily from a private,
JSON-hidden source snapshot shared by lookup, node(s), list, relationship and
typed watch projections. A malformed price fails that non-null field through
normal GraphQL propagation; metadata/status-only requests do not decode prices.
Generic `WatchEvent.object` is likewise a field resolver: selecting it requests
the entire JSON object, while event metadata alone remains usable. Its Variant
spec error is nullable at `object`; resolution clones the envelope rather than
mutating a shared or historical event. Other kinds keep their existing object.
Stored decoding bounds list cardinality before hydrating items, checks existing
expression-count/byte limits without compilation and rejects null/default
substitution, unknown/duplicate pricing fields and invalid UTF-8. Existing Go
field casing and authored lower-camel casing are supported. Nullable rule names
and expression text are preserved; valid decimals never pass through floats.
Current `status` resolution separately checks UID/content/profile/count-bound
API-owned evidence without compilation. Positive `PricingAccepted`/`Ready`
conditions are masked to False with `PricingValidationRequired` and the price
summary is withheld when proof is absent, malformed or stale. Summary
name/hash/compiled count/price count/currencies/strategies must also match the
proved source. Negative/unknown diagnostics, foreign conditions and unrelated
summaries remain unchanged. The check is lazy at `status`, so metadata-only
enumeration never hydrates pricing. Both typed and generic historical watch
images bypass current-proof masking and retain the recorded status; resolution
does not mutate source or persist synthetic events. This consumes binding
comparison for reads, alongside committed-source evidence publication. Protected
status mutation and durable revalidation are still unfinished.

## Explicitly deferred: DF-067-PRICING

Both **runtime contract and implementation** need a separate owned tracked
design before they can be claimed. That design, not this profile, must decide:
runtime inputs/context compatibility and missing/error handling; `All`/`Any`
including empty constraints; time/quantity execution boundaries; selection,
ties, overlapping/stacking rules and no-applicable-price outcomes; strategy-
specific sign/percentage/tiering mathematics; currency scale/rounding; evaluation
budgets, deterministic snapshots and quote reproducibility.

No quote/cart/checkout endpoint, evaluator or pricing state machine is delivered
here. The lifecycle engine stays independent; no accepted static profile is
evidence of a shipped runtime or applicable price.
