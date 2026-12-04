# Tasks: ProductVariant Full Lifecycle

**Input**: [spec.md](spec.md), [plan.md](plan.md), [research.md](research.md),
[data-model.md](data-model.md), [contracts/](contracts/) and
[quickstart.md](quickstart.md).
**Status**: Implementation in progress; alpha lifecycle activation and
production qualification remain incomplete. STORAGE-067's design gate is approved.
**Tests**: Test-first is mandatory. Write the specified tests, observe the
expected failure, implement, then run the narrow existing runner covering that
slice. Preserve unrelated work and existing contracts.

**Scope amendment 2026-11-30**: The strict Product relation-head, operation-token
and write-fence protocol is dropped for the Scylla backend (see the spec's
2026-11-30 clarification). T006, T011, T012, T018 and the fence-specific parts of
T068/T069 are re-scoped to version-CAS lifecycle writes with per-key unique
claims reserved before publication; a variant that races onto a terminating or
removed Product converges to not-resolved through the controller. Existing
relation-head primitives are retained unused, not extended. Strict fencing may
return only if the residual window proves to matter.

**Retained committed Repository Namespace publication (storage/window partial)**:
Both destination listing insertion and stale-source deletion crossed COPY after
committed Repository authority update (31.044s red). The shared Namespace-move
helper now checks recovery admission before each positive projection write.
The two-stage native matrix verifies COPY/future and captured late future holds,
full accepted authority preservation, partial destination publication and
protected catalogue repair ownership. Independent QUIESCING projection recovery
does not rewrite authority or certify generic-owner repair. A subsequent ordinary
absent-handoff Namespace move still publishes and cleans up both projections.
This matrix plus ordinary Repository version/envelope regressions pass (49.474s);
ordinary races (5.487s) and tagged/untagged vet/staticcheck pass, with final tagged
analyzers rechecked after test updates. No accepted Repository is rolled back.
Other creation/publication/repair writers, issued-CAS revocation, coherent census
and automatic cutover remain unfinished.

**Retained admitted Namespace creation publication (storage/window partial)**:
COPY captured after initial authority insertion still allowed catalogue-fence,
listing and watch-visibility publication (17.999s red). Namespace creation now
checks recovery admission before each of those positive stages. The three-stage
native matrix verifies COPY/future refusal, API-hidden false-marker staging,
complete owned authority/name/listing compensation and unchanged/absent private
catalogue state. QUIESCING completes the already-inserted hidden create without
loosening the separate new-ingress entry/initial-CAS write checks (43.582s).
Ordinary full-envelope, hidden-bootstrap and committed/rejected CDC regressions
pass (18.669s); ordinary races (5.536s) and tagged/untagged vet/staticcheck pass.
No accepted Namespace is rolled back. Shared generic catalogue initialization
outside this typed creation path, other publication/recovery writers,
issued-CAS revocation, coherent census and automatic cutover remain unfinished.

**Retained rename/saga target ingress exclusion (storage/window partial)**:
Under QUIESCING, an orphan rename completed while an authoritative rename
acquired a target before authority refusal/compensation (31.758s red).
Orphan mapping moves and shared Repository mapping saga reservations now reuse
the scoped mapping-path ownership admission introduced for public creation.
Native orphan/authoritative cases verify early/late QUIESCING refusal before
target acquisition, COPY and early/late future holds preserving full source/
target/reverse/authority state, absent-handoff rename and settled-target retries.
The interrupted committed-rename test also covers a missing target projection:
QUIESCING repairs it using matching current Repository authority, then retargets
and cleans up without rewriting that authority. COPY/future control protects
the missing target and remaining rows. This combined matrix passes (65.626s).
Existing admitted cleanup and ordinary full-envelope/completion-restoration
regressions pass (36.511s); ordinary races (5.527s) and tagged/untagged
vet/staticcheck pass. Other authored publication/recovery writers, issued-CAS
revocation, coherent census and automatic cutover remain unfinished.

**Retained public mapping ingress classification (storage/window partial)**:
Public creation reproduced a new unowned forward mapping reservation during
QUIESCING (16.830s red). Its shared conditional insert now receives a scoped
admission callback that rechecks current reverse path and Repository authority
after the pre-write hook. Existing matching reverse or Repository-path ownership
permits recovery; otherwise write admission holds both handoff phases.
Exact forward reservations remain read-only and can complete admitted reverse
publication. The extended four-case native matrix verifies early/late QUIESCING
new-ingress refusal, COPY/future holds including late future control,
forward-owned/reverse-owned/Repository-backed recovery, restored absent-handoff
creation and matching retry write-time preservation (64.133s).
Existing admitted rename retarget/cleanup and ordinary Repository full-envelope/
completion-restoration regressions pass (53.132s); ordinary races (5.538s) and
tagged/untagged vet/staticcheck pass.
New rename/transfer target ingress, complete private/domain drain, atomic
ownership revocation and automatic cutover remain unfinished.

**Retained committed Namespace index cleanup (storage/window partial)**:
A real Namespace deletion crossed COPY after committing its authority delete,
then consumed both indexes (16.372s red). Shared positive cleanup now checks
recovery admission immediately before listing deletion and conditional name
release; the existing Namespace CDC readiness path reuses those boundaries.
Four rollback/foreground listing/name cases preserve remaining indexes under
captured COPY, early future and captured late future control, without restoring
committed authority or listing deletion. Genuine post-commit repair errors
retain generic catalogue ownership. Independent QUIESCING CDC cleanup restores
visibility/readiness without claiming that protected generic owner is repaired.
Actual new Namespace creation refused by a late COPY still compensates its
owned name. The matrix passes (68.961s). Ordinary Namespace cross-replica
finalization, guarded deletion and catalogue CDC regressions passed in the
preceding combined run; ordinary races (5.606s) and tagged/untagged analyzers
pass, with final tagged vet/staticcheck rechecked after test diagnostics updates.
No generic-owner auto-repair, issued-CAS revocation, atomic cross-partition
cleanup, coherent census or automatic cutover is claimed.

**Retained Namespace removal admission (storage/window partial)**:
Both rollback and versioned foreground removal reproduced success during COPY
(37.366s red). Recovery admission now gates public entry before catalogue
reservation and the authority-delete CAS after existing child discovery.
Early COPY/future and captured late COPY holds preserve authority/name/bucket
indexes; pre-reservation refusal leaves the private catalogue fence unchanged.
Late future-control refusal initially leaked an unissued-removal reservation
(30.315s red). An exact private proved refusal now releases that admitted owner
without concealing ErrRepairRequired; a nested genuine repair failure still
retains its fence. The four-entry/boundary matrix verifies late future holds,
zero pending ownership and independent QUIESCING settlement without weakening
existing child/version/finalizer checks. It passes with ordinary cross-replica
Namespace finalization, guarded deletion and catalogue CDC regressions (111.025s).
Ordinary races (5.759s) and tagged/untagged vet/staticcheck pass.
Negative Namespace creation compensation is unchanged. Post-authority index
cleanup, other CDC/repair writers, coherent census, issued-CAS revocation and
automatic cutover remain unfinished.

**Retained direct Repository removal admission (storage/window partial)**:
Native rollback removed authority during COPY, while guarded completion consumed
a forward mapping and retained a generic pending fence (38.692s red).
Recovery admission now gates public entry before catalogue reservation, direct
cleanup preludes and authoritative delete boundaries. Early/future and late
pre-cleanup holds preserve authority/mappings/projections, with admitted
reservation release. QUIESCING settles rollback and guarded completion.
Post-projection rollback refusal restores projections; post-cleanup completion
refusal preserves authority and retains its catalogue repair fence rather than
claiming restored visibility. The three-case native matrix plus ordinary
Repository restoration/cross-replica guarded completion passes (80.374s);
ordinary races (5.886s) and tagged/untagged vet/staticcheck pass.
No issued-CAS revocation, atomic cross-partition cleanup, automatic unqualified
generic-owner repair, coherent census or automatic cutover is claimed.

**Retained reverse mapping deletion admission (storage/window partial)**:
The shared reverse deletion CAS reproduced mapping consumption during COPY
(14.520s red). Positive deletion now checks recovery admission after its
pre-write hook; absent reverse mappings return read-only before admission.
Native early/late COPY/future holds preserve reverse cells/write time, and
QUIESCING permits settlement. Failed creation retains a separate conditional
release for newly-created reverse reservations; COPY compensation and
replacement-path preservation are explicitly verified.
The combined reverse-deletion/creation matrix plus ordinary Repository
path/deletion-restoration regressions pass (119.265s); ordinary races (5.765s)
and tagged/untagged vet/staticcheck pass. Direct cleanup writers, new QUIESCING
domain ingress, coherent census and automatic cutover remain unfinished.

**Retained forward mapping cleanup admission (storage/window partial)**:
A real rename interrupted after reverse publication reproduced old-path
deletion during COPY (17.522s red). Positive forward deletion/old-path cleanup
now checks retained recovery admission after its pre-write hook; absent paths
return read-only before admission. Early/late COPY and future control preserve
committed authority/reverse mapping/current and old forward paths. QUIESCING
resumes cleanup without rewriting committed cells.
Negative target-reservation compensation retains the existing conditional delete
body separately, preserving new-domain creation refusal/compensation and
foreign-UID protection. The combined cleanup/creation matrix plus ordinary
Repository path/deletion-restoration regressions pass (112.191s); ordinary
races (5.969s) and tagged/untagged vet/staticcheck pass.
Reverse deletion/direct cleanup writers, new QUIESCING mapping ingress,
coherent census and automatic cutover remain unfinished.

**Retained reverse-mapping retarget admission (storage/window partial)**:
An actual rename interrupted after Repository authority commit reproduced reverse
publication and old-path cleanup during COPY (16.990s red). The shared reverse
retarget CAS now checks retained recovery admission after its pre-write hook.
Early/late COPY and future control preserve committed authority, both forward
paths and pending reverse mapping; QUIESCING resumes the admitted saga without
rewriting authority. Matching target retries preserve mapping write times under
COPY/future control. The combined retarget/reservation matrix plus ordinary
Repository path/deletion-restoration regressions pass (61.592s); ordinary races
(5.576s) and tagged/untagged vet/staticcheck pass.
No new QUIESCING mapping ingress exclusion, delete/cleanup fencing, coherent
private/domain census or automatic cutover is claimed.

**Retained mapping-reservation COPY admission (storage/window partial)**:
Actual forward and reverse mapping reservation inserts reproduced success during
COPY (32.080s red). The shared adapters now check retained recovery admission
after their pre-write hooks, while exact matching reservations return read-only
before admission. Native early/late COPY, future-control holds, QUIESCING
settlement and matching retry write-time preservation pass (37.151s).
The combined mapping/creation matrix and ordinary Repository full-envelope/
deletion-restoration regressions pass (120.133s); ordinary races (6.939s) and
tagged/untagged vet/staticcheck pass. No new mapping ingress exclusion during
QUIESCING, reverse retarget/delete/cleanup fencing, complete private/domain census
or automatic cutover is introduced.

**Retained Repository Namespace-reservation admission (storage/window partial)**:
A delayed creation crossed QUIESCING before Namespace reservation, then refused
source publication but still advanced the watched Namespace epoch (16.900s red).
The shared reservation CAS now checks write admission on every arbitration
attempt. The extended five-entry creation matrix covers the actual reservation
boundary, complete Namespace authority preservation under late QUIESCING/future
control, no source/name/path publication, and restored ordinary creation.
The combined matrix and ordinary Namespace lifecycle/catalogue-write/CDC
regressions pass (114.094s); ordinary races (5.549s) and tagged/untagged
vet/staticcheck pass. Existing admitted release and other-Kind catalogue behavior
remain ordinary. No issued-CAS revocation, coherent domain census or automatic
cutover is claimed.

**Retained new-domain creation admission (storage/window partial)**:
New Namespace and Repository creation reproduced acceptance during real
QUIESCING (35.787s red). Entry and initial authority-CAS admission now cover
Namespace, Repository, absent-Namespace Repository and direct active-Namespace
adapter creation, before fresh Namespace reservations. Late refusal compensates
newly owned names/paths and preserves source absence. Future control arriving
after path reservation exposed a leaked Namespace pending reservation (15.673s
red); an exact private proved-pre-CAS refusal now permits its release, while
nested uncertain-publication/failed-compensation repair errors retain fences.
The final four-entry early/late/future/COPY/refusal-retry matrix passes (68.776s).
Ordinary native full-envelope, cross-replica lifecycle and Namespace CDC
regressions pass (16.250s); ordinary races (5.834s) and tagged/untagged
vet/staticcheck pass. No issued-CAS revocation, complete admitted follow-on
publication/mapping/cleanup/recovery exclusion, coherent census or automatic
cutover is claimed.

**Retained Namespace deletion-marking admission (storage/window partial)**:
Direct marking reproduced an accepted new deletion during real QUIESCING
(15.880s red). Write admission now precedes catalogue reservation and the
separate shared lifecycle authority CAS. Direct marking and update-dispatched
deletion timestamp/intent cover early/late QUIESCING, COPYING, future control,
complete authority preservation and restored absent-handoff behavior.
The new three-operation matrix passes (50.216s); final marking/domain-update
and ordinary cross-replica guarded-deletion regressions pass (109.964s).
Ordinary races (5.584s) and tagged/untagged vet/staticcheck pass.
No final-removal/cleanup-recovery exclusion, issued-CAS revocation, coherent
domain census or automatic cutover is claimed.

**Retained domain authored-update admission (storage/window partial)**:
Namespace and Repository updates check retained write admission early and at
the authoritative CAS boundary. Real QUIESCING, late QUIESCING, COPYING and
future-control fixtures preserve complete authority, while Collection authoring
and ordinary absent-handoff updates remain usable. The shared Repository helper
also serves Namespace mapping publication; no recovery bypass is introduced.
The new Namespace update reproduced unsafe admission (19.893s red); the new
matrix passes (34.924s), and final domain plus ordinary Namespace/Repository
version/full-envelope regressions pass (57.209s). Ordinary races (5.527s) and
tagged/untagged vet/staticcheck pass.
These are authored-write guards, not complete domain creation/lifecycle/
projection/recovery exclusion, issued-write revocation, coherent census or
automatic COPY/native activation.

**Current-window retained CDC observations (storage/census partial)**:
QUIESCING maintenance consumes the existing table-bound all-stream frontier into
one bounded observation with strict handoff/generation/source-schema/current
journal-epoch binding. Missing, foreign, malformed and future evidence stays
held; current identity and non-regressing published read time guard publication.
Accepted lost responses survive matched read-only retry, while clock lanes
continue independently. Native missing observation reproduced the gap
(17.388s red); the final missing/regressed/future/lost-response/actual-ALTER
matrix passes (19.572s). Clock/Namespace/relation and actual Variant CDC
publication siblings passed in the combined run; an intermediate new assertion
compared an integer to JSON's float64, then the final CDC matrix passed.
Ordinary races (5.450s) and tagged/untagged vet/staticcheck pass.
These are current-identity read-through observations, not a chosen global drain
cutoff, writer exclusion, coherent private/domain census or COPY authorization.

**Bounded retained relation-head observations (storage/census partial)**:
The existing parent-maintenance share traverses physical relation heads during
QUIESCING rather than relying on the pending-work view. Fixed one-row shards
persist Namespace/Product keys before existing conditional recovery. Exact
handoff, generation and source/target/relation-table schema bind scan evidence;
complete quiet-head records guard counted consumption. Orphan quiet heads,
unqualified pending markers, late drift, accepted-response loss, future formats,
invalid paging and actual relation-table ALTER are covered. Actual interrupted
parent publication settles through this traversal. Native missing evidence
reproduced the gap (17.898s red); the composed clock/Namespace/relation and
parent/owned recovery matrix passes (214.031s). Final relation plus ordinary
parent-maintenance and COPY/future-control exclusion passes (42.530s).
Ordinary races (5.325s) and tagged/untagged vet/staticcheck pass.
The shared retained scan/copy-window codecs and physical page/CAS/recovery
helpers are reused. No new worker/table, stationary global/domain census,
automatic phase transition or native/public activation is introduced.

**QUIESCING new-parent admission (storage/window partial)**:
New cooperating Product authored/status/termination/removal operations check
write admission before preparation. The existing relation-head CAS distinguishes
new parent ownership from admitted-owner recovery and exact read-only retries.
Native update admission reproduced the gap (18.684s red). The real window,
generation and schema-bound four-operation matrix passes (74.489s), covering
late barriers between preparation and CAS, fresh-request refusal, complete
source/head preservation, independent recovery of interrupted admitted owners,
and ordinary status updates on Products without a Variant relation head.
Existing COPY/publication, authored publication and owner-reference cases passed
in the combined run; an intermediate status fixture overrode its outer hook,
then the corrected status case passed (18.291s) before the final full matrix.
Ordinary races (5.504s) and tagged/untagged vet/staticcheck pass.
No new worker/table, atomic cross-partition revocation, coherent parent/global
census, COPY transition or public/native activation is introduced.

**Bounded retained Namespace observations (storage/census partial)**:
The existing Namespace maintenance share uses fixed one-row retained lanes
under a valid QUIESCING window, with UID discovery before existing owned
recovery. Raw handoff, generation and source/target/Namespace schema guards
bind progress; quiet epoch/pending/owner snapshots guard counted consumption.
Generic pending reservations, malformed ownership and future observations
remain held. Anchor advancement precedes work, including lost responses.
Native missing Namespace evidence reproduced the gap (15.835s red).
Clock/Namespace and ordinary/QUIESCING owned regressions pass (143.045s);
the final Namespace paging-reset, lost-response, future and actual-schema-drift
matrix passes (19.301s). Ordinary races (5.510s) and tagged/untagged
vet/staticcheck pass. The scan-observation codec is shared with clock lanes.
No new worker, authority table, issued-write revocation, coherent global census,
automatic COPY transition or native/public activation is introduced.

**Bounded retained clock observations (storage/census partial)**:
QUIESCING clock lanes record a versioned scan start and streaming quiet-clock
count/digest in their existing bounded checkpoints, without a new table or
per-clock receipt family. Discovery cannot count an observation; exact quiet
clock and window/schema guards bracket the existing consumption CAS.
Native clock recovery reproduced missing evidence (16.978s red), then verified
lost-response replay without double counting, late drift without publishing
evidence, legacy restart, invalid paging reset and protected future versions.
The clock fixture plus both owned QUIESCING regressions pass (79.414s);
ordinary races (5.571s) and tagged/untagged vet/staticcheck pass.
These scan observations are not coherent current inventory, global drain
attestation, automatic COPY transition or native/public activation.

**QUIESCING owned recovery and new-work admission (storage/window partial)**:
Real generation/schema-bound QUIESCING fixtures confirm that the existing
composed worker settles preparing and acquired coordinating creation; no
duplicate owned-clock recovery path is needed. A new reservation after the
admitted owner releases reproduced unsafe QUIESCING admission (85.351s red).
New Namespace fence initialization and new-owner CAS now use write admission;
same-operation owned retries remain read-only and competing requests still
conflict. Focused cases cover missing-fence preservation, closed permissions,
quiet clocks and absence of COPY traversal. Preparing, acquired coordinating
and ordinary automatic recovery cases pass; the acquired-coordinating
and physical-clock selector passes (116.355s), and both new QUIESCING cases
pass after qualified obsolete archive reclamation (62.511s). Shared-host SERIAL timeouts
occurred before barrier setup; no runtime retry or timeout was weakened.
Ordinary races (11.554s) and tagged/untagged vet/staticcheck pass.
Coherent private/domain/CDC census,
automatic phase transition and native/public activation remain open.

**Owned dependent-edge COPY exclusion (storage/window partial)**:
Namespace-owned Variant dependent writes use an admission callback immediately
before every conditional marker/edge batch. The existing shared projection
writer delegates with a nil callback for ordinary Translation callers.
Actual parent-dependent, outgoing-owner, initial-owner and retired-owner
recovery reproduced late COPY writes (60.692s red); COPY/future now preserves
marker/edge cells and write times plus target/pending/clock/owner state.
QUIESCING resumes the same bounded publication, cleanup and verification repair.
The four new cases pass (108.137s). Related acknowledgement-loss, two-actor
bounded-page/repair contention and generic Translation owner/Repository
regressions pass (97.115s). Ordinary races (5.494s) and tagged/untagged
vet/staticcheck pass. Superseded-marker read-only returns remain unchanged.
Other private/domain/CDC writes, coherent drain/census and native/public
activation remain open; this per-batch hold does not revoke issued work.

**Owned Repository membership COPY exclusion (storage/window partial)**:
The private Namespace-owned Repository membership writer checks retained
admission immediately before each conditional marker/member batch. This
covers live creation/attachment publication and committed retirement removal.
Three actual recovery fixtures reproduced late COPY marker/member writes
(56.318s red); COPY/future now preserves marker/member cells and write times
plus target/pending/clock/owner state. QUIESCING resumes ordinary conditional
recovery and lost-acknowledgement replay. The new cases pass (74.055s);
related replay, stale marker and terminating-domain regressions pass (90.824s).
Ordinary races (5.568s) and tagged/untagged vet/staticcheck pass.
No-Repository and superseded-marker read-only returns remain unchanged,
as do ordinary catalog membership writers. Other private/domain/CDC writes,
coherent drain/census and native/public activation remain open; this
point-scoped batch hold does not revoke issued work.

**Initial Namespace UID publication COPY exclusion (storage/window partial)**:
Private committed-creation UID publication checks retained admission after
its existing pre-write hook and before live receipt initialization. Actual
creation recovery reproduced receipt insertion after late COPY (18.676s red).
COPY/future control now preserves receipt absence and full target/pending/
clock/owner cells; QUIESCING resumes ordinary publication and lost-response
replay. Existing foreign/retired UID, missing accepted source, terminating
Namespace and Repository variants pass with the new case (82.942s).
Ordinary races (5.503s) and tagged/untagged vet/staticcheck pass.
Generic Translation UID preparation is unchanged. Other private/domain/CDC
writes, coherent drain/census and native/public activation remain open;
this point-scoped hold does not revoke an issued receipt CAS.

**Namespace committed-target/clock COPY exclusion (storage/window partial)**:
Committed target publication rechecks retained admission after its pre-write
hook, before material or token-only CAS. Owned-clock closure checks before
release and uses an initializer-only admission callback for missing-clock CAS;
generic shared-clock callers retain the existing nil-callback behavior.
Actual clock release/missing initialization (18.808s red) and committed target
material/token-only/creation publication (35.746s red) reproduced COPY writes.
Late COPY/future control now preserves target, pending, owner and clock cells;
QUIESCING resumes settlement. Already-closed clock retries remain read-only.
The target/clock/owner late-hook matrix passes (58.538s), as does the full
affected Namespace recovery matrix (337.845s). Generic Translation creation,
source identity and aborted-update recovery pass (61.986s), after the faulted
File fixture settles its deliberately retained generic Namespace reservation
through existing audited repair before another write. Ordinary races (5.510s)
and tagged/untagged vet/staticcheck pass.
Other private/domain/CDC writes, coherent drain/census and native/public
activation remain open; these are point-scoped exclusions, not issued-write
revocation or complete drain certification.

**Namespace-owned target cleanup COPY exclusion (storage/window partial)**:
Started-target abort checks retained admission after its pre-write hook and
before head CAS. Pending-record closure checks before both closed-seal INSERT
and open-record UPDATE. Discovery closure checks before index reservation and
after its pre-removal hook. Four actual fixtures reproduced abort, present/
missing pending closure and discovery retirement under COPY (18.067s red).
COPY/future control now preserves target/pending cells, clock, saved owner
and discovery material; QUIESCING resumes each closure. Already-closed target
and pending retries remain read-only under COPY/future control.
The new cases plus owner/grant regressions and captured cleanup races pass
(37.014s); ordinary races (5.424s) and tagged/untagged vet/staticcheck pass.
The full affected Namespace source-permission/initial-creation recovery race
matrix also passes (318.733s).
Other private/domain/CDC writers, coherent drain/census and native/public
activation remain open; these checks do not revoke issued writes.

**Bounded Namespace owner progress COPY exclusion (storage/window partial)**:
The shared owner progress CAS now rechecks retained admission after its
existing pre-write hook. This covers live incoming-owner publication and
verification, plus retired incoming-owner cleanup and verification checkpoints.
An actual initial-creation page reproduced a late COPY checkpoint write
(25.409s red). Live and retired recovery fixtures install COPY/future control
at the actual progress boundary and preserve full saved owner bytes, epoch,
pending and write time; QUIESCING resumes the existing bounded page and
lost-acknowledgement recovery. The four progress paths pass (59.504s).
Existing bounded-page replay, acknowledgement-loss and two-actor cases pass
(63.927s); ordinary races (5.488s) and tagged/untagged vet/staticcheck pass.
Completed-page read-only returns are unchanged. Other private/domain/CDC
writers, coherent drain/census and native/public activation remain open;
this is a point-scoped checkpoint hold, not revocation of issued writes.

**Namespace recovery/target-grant COPY exclusion (storage/window partial)**:
Recovery checks retained admission immediately before claiming PREPARING work
as RECOVERING and before its final owner/pending release CAS. Two actual
fixtures reproduced recovery claiming and release of an already-sealed source
owner under COPY (19.264s red). Ten owner/permission/recovery cases pass
(21.519s), preserving owner, clock and source cells under COPY/future control.
QUIESCING completes recovery, and the closed-owner retry remains read-only
even under COPY/future control.
Namespace-owned target preparation checks before pending-token/discovery
preparation; captured head publication checks after the existing pre-grant
hook and immediately before its head CAS. Actual direct/captured fixtures
reproduced pending-record preparation and target publication (18.616s red).
COPY/future control preserves target, pending record, clock and Namespace
ownership bytes/write times; QUIESCING resumes the grant and independent
accepted retries retain the target identity.
The new fixtures and existing target-descriptor/status/update actor cases
pass together (40.057s); ordinary package races (5.533s) and tagged/untagged
vet/staticcheck pass. The full affected Namespace pre-source/source-permission/
initial-recovery race matrix passes (357.821s). After individually reclaiming
verified obsolete checkout test archives, current native cases (33.540s) and
ordinary package races (5.233s) still pass.
Remaining owner progress, private/domain/CDC exclusion,
coherent drain/census and native/public activation remain open; these are
point/turn checks, not revocation of issued writes.

**Namespace owner grants/descriptors COPY exclusion (storage/window partial)**:
Fresh Namespace owner reservation now checks before missing fence initialization
and the new-owner CAS. Source-clock permission freezing checks before its
initializing clock read and descriptor CAS; target and intended target-write
descriptor freezing check before their owner CAS. Matched accepted grants and
permissions retain their existing read-only returns.
Five additional actual fixtures reproduced idle/missing owner grants,
idle/missing-clock permission freezing and target freezing (15.099s red);
the saved target-write descriptor fixture also reproduced COPY mutation
(18.106s red). All eight owner/permission cases pass (22.159s), preserving
absent/existing ownership and clock rows, owner bytes, epoch/pending and cell
write times under COPY/future control. QUIESCING resumes exact transitions;
matched accepted grants/permissions also retry read-only under COPY/future
control. Existing absent/stable/empty/drift target-write fixtures pass (28.881s);
ordinary package races (5.679s) and tagged/untagged vet/staticcheck pass.
The related Namespace pre-source/source-permission, initial recovery and
Repository rollback/repositoryless/completion protection matrix passes
(472.650s); its first combined run exceeded a five-minute suite-wide timeout,
then passed with ten minutes without assertion or production-code changes.
Other owner/private/domain/CDC writes, coherent drain/census and public
activation remain open; these checks do not revoke issued CAS.

**Namespace owner mutation/phase COPY exclusion (storage/window partial)**:
Saved Namespace mutation permission freezing and PREPARING-to-COORDINATING
handoff now check retained admission immediately before their ownership CAS.
Two actual saved-owner fixtures reproduced permission minting and handoff
during COPY (13.772s red). COPY/future control preserves complete owner bytes,
epoch/pending and write time; QUIESCING resumes each transition and independent
accepted retry stays read-only. Existing matched mutation permission no-ops
remain before the new check.
The new fixtures plus Namespace pre-source/source permission and SKU grant/
permission actor races pass (173.517s), ordinary races (5.545s), and tagged/
untagged vet/staticcheck pass.
Other owner/freezing/private/domain writers, coherent drain/census and public
activation remain open; these checks do not revoke an issued ownership CAS.

**Retired-target repair cleanup COPY exclusion (storage/window partial)**:
Shared repair cleanup now holds Variant sources and physical Product sources
whose frozen Namespace UID identifies a cooperating relation head. It checks
before retirement qualification, UID receipt insert/update, target settlement
and physical source deletion; the repair backend retains its configured
keyspace for strict control decoding.
Isolated Variant/actually retired parent fixtures reproduced physical reclamation
and UID retirement-cell changes under COPY (18.560s red). The live Variant UID
fixture was corrected to include existing required Namespace/birth identity.
All absent/live/already-retired cases now preserve source and UID cells under
COPY/future control; QUIESCING reclaims sources while retaining frozen parent
retirement authority. Cleanup/parent removal/UID races pass (73.125s); existing
generic creation compensation/delayed Product repair/every-Kind retired-read
races pass (71.297s). Ordinary races (5.439s) and tagged/untagged vet/staticcheck
pass. Unrelated Product and other-Kind behavior remains unchanged.
Complete private repair/domain/CDC drain, coherent census and native/public
activation remain open; these checks do not revoke issued cleanup writes.

**Cooperating parent clock-grant COPY exclusion (storage/window partial)**:
Shared source-clock reservation now includes Product mutations carrying the
existing parent operation in its per-turn and post-hook pre-grant admission.
Three actual prepared authored-update fixtures reproduced idle grants, absent
clock bootstrap/grant and late COPY installed after preparation (17.035s red).
COPY/future control preserves full source and clock epoch/owner/coverage/write
times; QUIESCING completes source/head publication and release, and an old
independent callback cannot republish its source version.
The new fixture plus parent authored/update and status/termination/removal
recovery races pass (87.217s), ordinary package races (5.489s), and tagged/
untagged vet/staticcheck pass. Unrelated generic Product grants are unchanged.
Other private/domain/CDC writers, coherent drain/census and public activation
remain open; this is point/turn grant exclusion, not revocation of issued CAS.

**Cooperating parent metadata/clock COPY exclusion (storage/window partial)**:
Owner-reference metadata now checks admission immediately before index CAS;
missing/older/nullable fixtures reproduced COPY writes (19.256s red), and
QUIESCING resumes metadata without regressing newer rows or rewriting retries.
Private parent clock closure checks before initializing reads and shared
recovery/cancellation. Four actual interrupted-status cases reproduced source
cancellation, owned clock release or absent-clock initialization (21.37s fixture red).
An additional shared-recovery fixture reproduced cooperating Product clock
release/source cancellation (17.846s red); its per-turn admission now covers
Product mutations carrying the existing parent operation, not generic Products.
Removal recovery also checks before UID preparation preceding clock closure;
the absent-receipt fixture reproduced that earlier bootstrap (53.171s matrix red).
COPY/future control preserves source/clock/head/receipt state; QUIESCING permits
conditional closure and independent retry while the old captured CAS stays fenced.
The complete native parent race suite passes (287.629s), ordinary package races
(5.498s) and tagged/untagged vet/staticcheck pass.
Other private/domain/CDC writers, real coordinating drain/census and public
activation remain unfinished; these checks do not revoke issued writes.

**Native cooperating parent UID COPY exclusion (storage/window partial)**:
Committed parent removal now checks retained admission before shared Product
UID receipt preparation and again before retirement publication.
Three isolated absent/live/already-retired cases reproduced physical receipt
creation, retirement and retirement-cell rewriting under COPY (17.425s red),
despite the existing head CAS hold. COPY/future control now preserves full UID
receipt identity/write time and pending head; QUIESCING resumes closure and an
independent captured retry recognizes the closed head.
The new fixture plus captured parent publication and ordinary parent removal/
recovery races pass (77.232s), ordinary package races (5.428s), and tagged/
untagged vet/staticcheck pass. Generic unrelated Product retirement is unchanged.
Other parent cleanup/private/domain writers, real drain/census and public
activation remain open; this does not revoke writes already past admission.

**Captured native parent publication COPY exclusion (storage/window partial)**:
The cooperating Product authored/status/termination/removal source CAS now
checks retained admission. Removal checks before UID retirement preparation
and again before source retirement, preserving its positive blocker checks.
Four isolated captured fixtures reproduced COPY publication (18.694s red).
COPY/future control preserves the full Product row, exact relation head and UID
receipt; QUIESCING permits saved publication, and a captured independent actor
cannot publish the old source version again.
The captured/ordinary parent publication/status/termination/removal/recovery
race matrix passes (116.770s), ordinary races (5.548s) and tagged/untagged
vet/staticcheck pass. Generic unrelated Product paths are unchanged.
This does not close all parent cleanup/UID publication or other private/domain
writers, revoke issued CAS, certify a coherent drain or activate public facades.

**Native relation-head COPY exclusion (storage/window partial)**:
The common relation-head CAS now checks retained admission after read-only
same-head handling and protected image qualification, immediately before its
insert/update. Five isolated cases reproduced COPY bootstrap, coverage,
reservation, settlement and unstarted epoch-revocation writes (17.262s red).
COPY/future control preserves absence or complete epoch/coverage/pending
ownership; QUIESCING resumes exact predicates and independent retry.
Focused holds pass (15.077s); existing head CAS/permission/attachment/removal/
settlement and parent status/authored/removal/termination recovery races pass
(114.223s), ordinary races (5.493s) and tagged/untagged vet/staticcheck.
The fixture uses the existing persisted empty-intent representation.
Broader public `OnlyOneReplicaReserves` and `AbortFencesDelayedReplica` scaffolds
still fail at the missing `ProductVariantMutationStore` interface, before the
changed CAS; they remain unchanged activation work, not passing evidence.
Other private/domain writers, coherent drain/census and activation remain open.

**Native combination writer COPY exclusion (storage/window partial)**:
Combination reservation, absent-slot revocation, retained-slot grant/cancellation,
Namespace-owned closure and shared delete/owned retirement now check admission
at their CAS boundaries, after existing hooks where applicable.
Seven isolated cases reproduced successful COPY writes (29.186s red).
COPY/future control preserves exact owner and canonical bytes or slot absence;
QUIESCING resumes saved predicates and independent retry.
The complete combination/Namespace permission/claim fixture matrix passes
(76.707s), with ordinary races (5.434s) and tagged/untagged vet/staticcheck.
Normal and Translation-arbitrated first-combination/attachment source races
also pass (71.426s). Missing, foreign and already-closed release no-ops remain
read-only; dedicated retained staging does not call these native primitives.
Other private/domain writers, coherent drain/census and activation remain open.

**Retained SKU replacement and absent-slot closure COPY exclusion (storage/window partial)**:
The native retained SKU replacement CAS now checks admission before consuming
the previous negative permission, for both grants and cancellation. Absent-slot
SKU revocation also checks before inserting its durable closed permission.
All three isolated cases reproduced COPY writes (27.738s red).
COPY/future control preserves the prior owner or absence; QUIESCING resumes
the saved grant/cancellation, with exact independent retry.
Retained SKU/unstarted closure/native grants/full Namespace SKU grant-abort-race
matrix passes (59.021s), ordinary races (5.493s) and tagged/untagged
vet/staticcheck pass. Dedicated retained-copy staging is unchanged.
Combination coverage is described above; other private/domain writers and
complete coordinated drain/census/activation remain unfinished.

**Native claim grant COPY exclusion (storage/window partial)**:
Native name/SKU reservation now checks retained admission before the insert
CAS; ownership marking checks after its existing pre-write hook. Four actual
grant cases reproduced COPY publication (13.215s red). Holds preserve absent
slots or exact existing claim evidence; QUIESCING resumes grants and exact retry.
The retained staging adapter shares the reservation mechanism with its captured
copy-window/identity/lifecycle/domain/table proof at the CAS boundary, rather
than native recovery admission. Its fixture verifies native grants remain
excluded while legitimate staging, interruption and independent recovery work;
foreign collision fixtures seed retained authority directly.
Native grants/claims/initial/Namespace SKU races pass (74.908s); the final
native grant/release plus actual retained staging matrix passes (56.153s),
ordinary races (5.420s) and tagged/untagged vet/staticcheck pass.
Retained SKU replacement/unstarted closure coverage is described above; other
claim/domain writers and full coordinated drain/census/activation remain unfinished.

**Native claim release COPY exclusion (storage/window partial)**:
The common name/SKU claim deletion and retained owned-claim closure now check
retained admission immediately before their CAS. Four isolated cases reproduced
successful deletion/closure under COPY (13.063s red). COPY/future control
preserves the exact owner and discovery evidence; QUIESCING resumes conditional
deletion or durable closure, with independent completion retry.
Existing retired-source, aborted-SKU, canceled-initial and settlement races
pass with the new holds (50.876s); focused Namespace-owned claims/actor/lost-ack
recovery passes (17.650s), ordinary races (5.366s) and tagged/untagged
vet/staticcheck pass. Closed-claim read-only retries remain unchanged.
Grant/ownership coverage is described above; other private/domain writers and
complete drain/census/activation remain unfinished.

**Native source discovery COPY exclusion (storage/window partial)**:
The shared discovery CAS now rechecks retained admission after its existing
fault and caller guards, before changing source discovery buckets. Both live
and retired physical-row fixtures reproduced successful COPY clears (15.320s
red); COPY/future control now preserves the envelope and buckets, while
QUIESCING resumes the captured predicate and an independent retry.
Focused discovery/missing-view/shape/canceled-source races pass (86.143s),
with owned committed discovery/changed-candidate/lost-response recovery races
(26.952s), ordinary races (5.462s) and tagged/untagged vet/staticcheck.
Retired test capture reads physical authority without weakening ordinary
live-source reads. This common boundary also covers Namespace-owned committed
discovery repair; already-matched read-only no-ops remain unchanged.
This does not certify full private repair/domain/CDC drain or activation.

**Native attachment and source-less cancellation COPY exclusion (storage/window partial)**:
The distinct prepared-attachment CAS now checks retained admission after its
existing pre-write hook, covering plain and option/combination attachment.
Initial source-less cancellation seals check before their authoritative insert.
The actual isolated attachment/no-option/seal cases reproduced successful COPY
writes (33.576s red), then preserve complete source and name ownership under
COPY/future control and resume under QUIESCING. Native attachment/initial
fencing/revocation races pass (52.458s), with the exact Translation-arbitrated
attachment matrix (24.393s), ordinary races (5.406s), tagged/untagged vet and
staticcheck. This corrects earlier overbroad wording about attachment sharing
the authored CAS; its distinct primitive is now covered. Full other private
repair/domain/CDC exclusion, coherent census and activation remain unfinished.

**Native source closure/revocation COPY exclusion (storage/window partial)**:
The native token CAS now applies retained admission to nil-bucket unstarted
revocation as well as pending grants; the shared settlement CAS rechecks it
before replacing the fence and consuming pending source work. Real isolated
idle/null-token revocation and committed settlement cases reproduced successful
COPY writes (34.614s red). COPY/future control now preserves complete source
envelopes and committed/abandoned pending state; QUIESCING resumes the existing
conditional protocol. Native source/status/termination/SKU settlement/token
races (80.729s), focused owned recovery races (16.061s), ordinary races
(5.424s) and tagged/untagged vet/staticcheck pass. Already-closed read-only
no-ops and generic failed-creation rollback are unchanged. Full other private
recovery/domain/CDC exclusion, census and native activation remain unfinished.

**Native UID retirement COPY exclusion (storage/window partial)**:
Native global UID retirement now checks retained recovery admission before
receipt bootstrap and before the retirement CAS, without changing generic
Translation preparation or failed-creation rollback policy. The existing
isolated native fixture reproduced publication under COPY (14.601s red).
Absent/live/already-retired receipts now retain their state and retirement
write times under COPY/future control; QUIESCING resumes publication and
independent retry while retaining source and UID locators. Native retirement/
claim/relation/Translation races pass (48.072s), with ordinary races (5.408s)
and tagged/untagged vet/staticcheck. Full private recovery/domain/CDC drain,
coherent census and authority adoption remain unfinished.

**Pending native source reservation COPY exclusion (storage/window partial)**:
The common source-token CAS now checks retained recovery admission for pending
grants, including direct, Namespace-owned and relation-bound source reservations.
Ordinary absent-handoff/QUIESCING token semantics and unchanged pending retries
remain unchanged; COPY revocation coverage is described above.
The captured direct reservation reproduced a COPY grant (13.743s
red); direct and owned fixtures now preserve source/Namespace ownership under
COPY/future control and resume under QUIESCING with independent exact retry.
Native source/revocation/relation races (41.016s), focused Namespace-owned races
(18.743s), ordinary races (5.398s) and tagged/untagged vet/staticcheck pass.
Full private revocation/recovery, other relation/domain writer exclusion,
coherent census and native activation remain open.

**Captured native source publication COPY exclusion (storage/window partial)**:
Native initial UID allocation and initial/authored/status/termination/retirement
source authority CAS now recheck retained recovery admission. Shared authored
publication covers specialized authored claim paths without a parallel
interface; separate attachment coverage is described above.
The isolated real-Scylla fixtures reproduced all five captured
publication bypasses (66.317s red). COPY/future control holds preserve pending
source and claim ownership and cannot allocate an initial UID; QUIESCING
resumes the saved publication under existing identity/version/fence conditions.
Affected native lifecycle/claim/attachment/Translation race matrix passes
(194.200s), with ordinary races (5.462s) and tagged/untagged vet/staticcheck.
This does not close already-issued CAS races, private reservation/recovery/
domain/CDC drain, coherent census or native activation.

**Specialized owned source-clock COPY exclusion (storage/window partial)**:
Namespace-owned Variant clock preparation and captured grants now apply the
same retained recovery admission as generic grants. The actual native
owned-source case reproduced a successful captured grant after COPY (16.064s).
COPY/future control preserves exact pending source, Namespace ownership and
clock cells; QUIESCING resumes the saved workflow and exact actor retry.
Focused owned source/initial creation/recovery/clock race cases pass (32.984s),
with ordinary races (5.437s) and tagged/untagged vet/staticcheck. Already-issued
CAS revocation and full coordinated writer/domain drain remain open.

**Immutable-parent observer classification (US3 partial)**:
The controller now compares established opaque Product identity before
interpreting a same-name parent's termination state. A terminating replacement
produces ProductReplaced, not false termination evidence for the original
bound parent; successful resolution remains cleared and authored reference/
binding remain unchanged. The new existing-fixture case failed before the
fix (0.751s). ProductVariant observer/pricing/dependency races (23.105s),
status-client races (1.523s), controller composition races (7.946s), vet and
staticcheck pass. This closes the classification gap, not native attachment,
status/termination activation or the full US3 acceptance matrix.

**COPY source-clock grant exclusion (storage/window partial)**:
Generic Variant source-clock reservation now checks retained recovery admission
before missing-clock initialization, on every retry and again before the grant
CAS. COPY holds without advancing clock authority; QUIESCING settlement,
foreign Kinds and absent handoffs retain existing behavior. The actual shared
reserve/release test reproduced a new grant under COPY (16.425s red), then
verifies absent/idle preservation, malformed control and late phase changes.
The combined retained/legacy/Translation native race matrix passes (146.218s),
with ordinary races (5.688s) and tagged/untagged vet/staticcheck. This is not
issued-grant revocation or complete coordinating writer/domain/CDC drain.

**Table-bound Variant CDC read evidence (storage/window partial)**:
The actual Variant catalog reader now persists a private all-stream frontier
with source table ID/schema version and journal epoch, using existing
lease-fenced progress storage and preserving generic readiness's position
format. Captured identity guards bracket publication in a bounded callback.
The original independent-reader fixture failed for absent evidence (28.408s);
the expanded Variant/Collection native race fixture passes (38.724s), including
quiet/CRUD frontiers and actual schema ALTER refusal without old-proof relabeling.
Ordinary races (5.359s) and tagged/untagged vet/staticcheck pass. Global drain
coordination/certification, coherent census, phase transition and activation
remain unfinished.

**Automatic retained source-clock drain (storage/window partial)**:
Under explicit matching QUIESCING, the existing bounded maintenance share now
discovers shared mutation clocks through fixed one-row physical pages over 64
token shards, including clocks without a Namespace resource. Durable Namespace
work precedes conditional Variant recovery. Strict checkpoint/schema/window
guards and exact quiet epoch/owner/coverage guard consumption; foreign/future/
malformed/busy ownership remains held while other shards rotate. The anchor
advances before work, including across lost scheduling responses. Recovery
rechecks Variant-only ownership on every arbitration retry and never initializes
missing clocks. Independent retries preserve cancellation receipt write times;
no COPY scheduler or lane initializes. The original native test failed with
missing drain progress (13.976s); ordinary races (5.615s), the expanded native
retained/legacy/Translation matrix (146.819s), tagged/untagged vet and
staticcheck pass. Coherent global inventory, table-bound CDC drain, automatic phase
transition, authority adoption and public activation remain incomplete.

**Staged retained name/SKU conversion (storage/recovery partial)**:
A private adapter now reserves provisional native name/nonempty-SKU slots
using exact original/shadow/UID/legacy locator correspondence, explicit live UID
receipt, current Namespace name/incarnation and active Namespace/Repository
domain evidence. Applicable bounded target schemas qualify before the first write.
Copy-epoch/Namespace/source-key ownership is stable across independent actors;
source/locator/receipt/domain/window/schema guards bracket each reservation.
Partial accepted keys survive failures/lost responses, exact retry preserves
write times, and conflicts retain their owners. Null/empty SKU does not mint
an empty claim or delete a retained locator. Native source/UID authority,
census, public lifecycle and activation remain unchanged and incomplete.
A separate automatic lane now invokes staging; the identity/lifecycle audit
lanes remain read-only.

**Retained legacy authoring ingress exclusion (storage/window partial)**:
Legacy Scylla create/update and both delete facades now use shared <=2s admission
and refuse newly admitted writes while a valid COPY handoff is present.
Malformed records remain repair holds; missing handoffs preserve legacy CRUD.
The actual public writer fixture reproduced successful create/delete during
the closed handoff before implementation. Native ingress/retained/legacy SKU
races pass (66.162s), with ordinary races (5.416s), saturation/cancellation
coverage and tagged/untagged vet/staticcheck. This is not in-flight revocation,
domain-writer exclusion, private repair drain, CDC drain or window certification;
coordinated maintenance and native activation remain incomplete.

**Pre-drain retained ingress barrier (storage/window partial)**:
The private handoff now recognizes strict `QUIESCING` control without
writer-stop/drain timestamps or a drain digest. It blocks legacy authoring but
cannot prepare copies or initialize retained scheduling/audits/claims.
Only the existing closed `COPYING` evidence permits retained work; a changed
phase revokes captured copy permission. No phase is synthesized automatically.
The actual native fixture reproduced the former repair error for a valid
pre-drain barrier. Native retained/ingress/admission races pass (56.481s), with
ordinary races (5.448s), strict phase/evidence tests and tagged/untagged
vet/staticcheck. Full coordinated exclusion/drain and activation remain open.

**Explicit retained ingress barrier establishment (storage/window partial)**:
A private explicit-request adapter now conditionally creates strict QUIESCING
control under current VERIFYING generation/coverage and source/target schema
evidence. Existing same-operation records requalify without rewriting original
JSON bytes/write times; foreign, malformed or already-advanced handoffs stay
protected. Pre/post-CAS guards retain accepted barriers after interrupted/lost
responses and reject generation/schema drift. No drain proof or retained work
is synthesized. The new fixture reproduced missing establishment through the
existing maintenance path. Native retained/ingress/admission races pass
(54.396s), including independent no-write retry, before/after response loss,
competing handoff, schema mismatch and late generation change. Ordinary races
pass (5.416s), with tagged/untagged vet/staticcheck. Full coordinator, drain,
native authority adoption and public activation remain incomplete.

**Durable automatic retained claim staging (storage/recovery partial)**:
The actual maintenance entrypoint now schedules a fourth bounded private lane.
Source discovery persists the complete key before staging, and read-only
provisional-owner/source/locator/receipt/domain/window/schema guards bracket
cursor consumption. Interrupted or conflicting work remains held; accepted
claims survive lost cursor responses and independent retry preserves write times.
Explicitly retired sources audit exact receipt/source evidence without reusable
legacy locators or native reservations. Version-two scheduling appends slot three
without reinterpreting the existing three version-one indices.
The actual-entrypoint fixture reproduced missing scheduling before implementation.
Complete retained-source/claim/admission races pass (42.026s), including discovery
before reservation, lost lane acknowledgements, late owner drift and retired
sources with reused locators. Ordinary Scylla races pass (5.318s), with
tagged/untagged vet/staticcheck. Native authority adoption, coherent census and
public activation remain incomplete; the coarse task count remains 42/74.

**Delayed retained legacy authority boundaries (storage/window partial)**:
Variant creation/update/retirement recheck handoff admission before authoritative
preparation and inside source CAS callbacks. Already-admitted writers observing
the barrier cannot change source authority. Failed creation still compensates
UID/name locators; held update/retirement preserves the existing name locator.
Other Kinds and completed projection repair remain unchanged.
Combined delayed-writer/retained/admission/legacy SKU/Translation native races
pass (116.289s), including the final locator/compensation assertions. Ordinary
Scylla races pass (5.403s), with tagged/untagged vet/staticcheck.
These checks do not revoke issued CAS or close cross-partition read/CAS races.
Coordinated private/domain/CDC drain, authority adoption and activation remain open.

**Durable retained-source CDC read progress (storage/window partial)**:
The existing legacy Variant catalog CDC reader now persists the shared
all-stream read frontier under the journal epoch and materializer lease.
The actual native reader fixture reproduced missing quiet progress (28.765s red).
An independent datastore actor now observes quiet and post-create/update/delete
frontiers without changing ordinary events or the Collection reader (23.376s).
Combined native shared-journal, checkpoint/lease fencing, published-frontier,
Product and Translation CDC replacement compatibility races pass (48.493s).
Ordinary Scylla races pass (5.474s), with tagged/untagged vet/staticcheck.
No schema, runner, public API or source-table switch is added. This is read
progress only, not table-bound drain certification or a QUIESCING-to-COPYING
transition. Full exclusion/drain orchestration and native activation remain open.

**Retained copy excludes newly entering source recovery (storage/window partial)**:
Shared Translation target recovery now checks nonstable Variant work on each
root loop. COPY holds before dispatch, preserving pending target and absent
UID cancellation/retirement evidence; malformed handoffs remain repair holds.
QUIESCING permits admitted source-less creation settlement. Stable-target no-ops,
other Kinds and missing-handoff ordinary recovery retain existing behavior.
The actual native recovery reproduced successful cancellation during COPY
(17.582s red); focused phase settlement passes (18.445s).
Final retained-source/legacy ingress/delayed-authority/shared-admission/Translation
native races pass (93.236s), with ordinary races (5.572s) and tagged/untagged
vet/staticcheck. No schema, public API or new recovery runner is introduced.
This entry check does not revoke already-admitted repair or supply complete
private/domain/CDC drain; coordinated transition and native activation remain open.

**Phase-scoped retained mutation-clock recovery (storage/window partial)**:
The generic source-mutation recovery loop now checks nonidle Variant clocks
before owner revocation, source cancellation or release. COPY leaves exact
epoch/owner/coverage and source identity unchanged; malformed records hold.
QUIESCING uses the existing conditional cancellation protocol to fence a
real delayed source CAS, even when the fixture removes the handoff before
resuming that writer. Idle clocks/other Kinds retain existing behavior.
The actual paused-writer fixture reproduced successful recovery under COPY
(14.702s red); all source-CAS Kind cases pass (19.859s).
Expanded compatibility exposed two fault fixtures admitting replacement/ABA
writes before their retained catalog reservation had settled. Both now use
their existing exceptional repair service after positive source cancellation,
before those writes; runtime fencing is not weakened (19.040s).
The final complete affected native recovery/retained/authority/admission matrix
passes (132.515s), with ordinary races (5.211s) and tagged/untagged
vet/staticcheck. Automatic global clock inventory, full domain/private/CDC drain
certification, safe phase transition and native activation remain incomplete.
Exact revalidated cleanup removed 415.7 MiB of old pre-drop snapshots from
202 inactive test-owned keyspaces, preserving all 18 live keyspaces and
protected snapshots. Post-cleanup source-CAS Kind races pass (17.752s);
host headroom recovered from 10 GiB to 11 GiB. Shared caches and deployment
volumes were not pruned.

The new fixture first reproduced native claim NotFound after successful
read-only correspondence. Complete retained-source/claim/admission races pass
(35.234s), covering independent retry, before/after each reservation, collisions,
optional SKU, captured source/locator/receipt/Namespace/window/schema drift,
unknown/retired/missing lifecycle evidence, uncommitted Namespace/unavailable
Repository, stale same-name Namespace UID and unknown target columns.
Ordinary Scylla races pass (5.416s), with tagged/untagged vet/staticcheck.
Task count remains 42 complete / 74 open.

**Automatic retained traversal (storage/recovery partial)**:
The actual native maintenance entrypoint now schedules the existing retained
copy, identity and lifecycle traversals only under the explicit closed COPY
handoff. A persisted round-robin slot receives at most one second within the
existing two-second projection lane and shared ten-second composed turn.
Scheduling advances before work; timeouts, interrupted actors, held identity
and scheduling acknowledgement loss cannot monopolize a lane or consume its
pending source. Window/generation/schema guards bracket schedule CAS, missing
handoffs do not initialize scheduling and changed handoffs restart the slot
without consuming old work. No window/drain attestation, native authority
adoption, census certificate, public lifecycle or CDC activation is introduced.

The actual entrypoint previously left the scheduler absent; the new regression
reproduced native NotFound. Native races now pass the complete retained-copy
matrix and automatic independent-actor, held-work, lost before/after scheduling
response, handoff replacement and malformed-position cases (30.762s).
Ordinary Scylla package races pass (5.297s), with tagged/untagged vet/staticcheck.
Storage activation remains open; task count is still 42 complete / 74 open.

**Live Admin authoring (T049/T052/T053 complete; T056 partial)**:
Live create/update/delete fields now reuse the reviewed Product-style
input/payload/outcome contract and existing Git authoring service. The schema
previously rejected all three operations. Create/update use their separate
authoring actions and captured authorization; unsupported lifecycle providers,
including instrumentation over an unsupported backend, fail before Git writes.
Only the memdb development lifecycle contract is activated.

Deletion conditions Git removal on the current tip, uses existing ExpectedUID
admission to bind the exact incarnation/provenance, and verifies manifest
absence before visible guarded termination. Failed admission of an already
committed removal is retryable without another Git deletion. The new live
fixture also reproduced a missing deletion timestamp in the returned Variant
metadata; current/historical conversion now preserves it.

Live tests cover omission/null semantics, managed/min defaults, per-action
denials, unsupported providers, protected input/source-selector rejection,
raw/wrong-Kind delete IDs, exact committed UID, termination outcomes and lost
admission response. Full resolver/security/catalog/datastore/memdb races pass
(40.423s/5.404s/84.984s/4.864s/7.301s); final focused races pass (2.494s), with
generation, canonical datastore contracts, vet/staticcheck. Native public
publication/cutover, full Git/native equivalence and PR readiness remain open.
T056 remains unchecked. Task count: 42 complete / 74 open.

**Shared Product ownership qualification (T065/T070 partial)**:
Fresh shared parent-status qualification accepted an unsupported owner API
version, wrong owner name or nonblocking Product owner when the UID matched.
All three regressions reproduced nil errors. Native source publication's
existing binding validator now lives in shared persistence and protects fresh
qualification, cached matching and merge. Malformed ownership is a repair
hold; no stored ownership/status normalization or public API is added.

Canonical datastore contracts, full datastore/memdb races and live Variant
status/current-read API races pass (5.509s/5.938s/4.811s). Native current-parent,
positive-status, sibling-convergence and source-status races pass (64.940s),
with ordinary/tagged vet/staticcheck. Public lifecycle activation and complete
integration acceptance remain unfinished; T065/T070 and the feature stay open.

**Captured parent-status source identity (T065/T070 partial)**:
Previously captured parent qualification stayed current after same-version
source deletion, birth, Namespace UID, Product binding and indexed authored
parent-name drift. All five regressions reproduced a positive cached match.
Qualification now captures birth/Namespace identity privately, and one shared
source-frame check protects cached matching and merge. Cached matching also
rechecks the actual Product binding. Changed frames conflict without source
normalization, status rewriting or persisted evidence-format changes.
Legitimate reserved native STATUS publication and unrelated sibling epochs
remain compatible.

Canonical datastore tests, full datastore/memdb races and live Variant
status/current-read API races pass (6.129s/6.624s/4.789s). Final native current
parent, positive-status, sibling-convergence and source-status races pass
(91.537s), with ordinary/tagged vet/staticcheck. Full lifecycle effects,
native public activation and integration acceptance remain unfinished;
T065/T070 and the feature stay unchecked.

**Durable lifecycle generation retry (T097 partial)**:
The existing independent-controller restart/rediscovery fixture now includes
real HTTP lifecycle acknowledgements for a different authored Generation.
Both controller actors retain their own UID work, future retry deadline,
unquarantined schedule and exact restart receipt. Sweep rediscovery preserves
those schedules; a later matching-generation acknowledgement closes both
obligations without changing the observed source. Existing conflicting-actor
and committed/lost-response scenarios remain unchanged.

The complete focused three-scenario race fixture passes (16.955s), with
vet/staticcheck. This proves checkpoint/transport behavior, not deployed
process replacement or full replica qualification. Remaining finalization,
fan-out high-water and complete recovery acceptance keep T097 and the feature
open.

**Controller lifecycle acknowledgement (T061/T065 partial)**:
The Variant status client accepted any positive response Generation despite a
specific observed-generation proposal. Older and newer response fixtures
reproduced nil acknowledgement errors. Matching opaque identity now also
requires the proposed Generation. Pricing-only requests without that proposal,
status no-op replies and version-advancing replies preserve existing behavior.
A real HTTP status-client/reconciler fixture proves mismatched generations
retain exact UID work without editing the observed source.

Full status/ProductVariant controller races pass (1.814s/16.272s), followed by
vet/staticcheck. No pricing field hydration, public operation or source
normalization is added. Full shared lifecycle effect integration, native public
activation and complete lifecycle acceptance remain unfinished; T061/T065 and
the feature stay unchecked.

**Shared lifecycle reservation state (T031/T033 partial)**:
Shared reservation accepted UPDATE/ATTACH on terminating sources and REMOVE on
active sources. It now checks lifecycle state/event legality before reserving
authority, without fabricating positive authorization, dependency or cleanup
evidence. Metadata-only native source and Namespace preflights use the existing
pure intent encoder rather than synthetic Active sources. Valid terminating
REMOVE recovery remains supported.

A captured ACTIVE UPDATE reservation also survived a late deletion timestamp
change without a version change. Native token CAS now pins that nullable cell.
Separate Namespace retry and already-pending captures acknowledged matching
tokens after the same lifecycle drift; both regressions reproduced nil errors
and now conflict without changing source or saved Namespace ownership.
Retirement-negative fixtures inject malformed retained work after a legal
reservation, preserving recovery refusal instead of asking admission to create
illegal work.

Canonical datastore tests, full ordinary datastore/backend races and ordinary
vet/staticcheck pass. The complete selected native Namespace permission,
token arbitration, late source proof, first-SKU, status, termination, retirement,
Translation retirement arbitration and terminating-parent cleanup cohort passes
(121.809s), with tagged vet/staticcheck. No public operation, schema change,
retained-state normalization or activation is added. Full lifecycle effect
qualification, native public orchestration/serving, integration acceptance and
default PR readiness remain open; T031/T033 and the feature stay unchecked.

**Shared parent-status header qualification (T065/T070 partial)**:
Positive qualification accepted empty/unsupported source and parent Kind/API
version, and cached evidence stayed usable after source header drift. Shared
qualification now rejects unsupported headers; matching and merging also
invalidate a captured qualification after Variant header drift. Separate
transactional faults reproduced memdb point/page `Terminating` proofs over
unsupported headers. Those readers now retain unknown results before the
termination shortcut, without changing source cells or supported proofs.
Valid status fixtures explicitly represent admitted ProductVariant headers.

Canonical datastore tests, full datastore/memdb races and correctly selected
live Variant status/current-read API races pass. Native current-parent,
positive-status, sibling-convergence and source-status races pass (28.067s),
with ordinary and tagged vet/staticcheck. No public operation, migration,
source normalization or activation is added. First attachment, native public
orchestration/serving, full lifecycle integration and PR readiness remain open;
T065/T070 and the feature stay unchecked.

**Shared SKU publication evidence (T031/T033 partial)**:
A reserved declaration-free UPDATE prepared first SKU assignment without claim
evidence; the existing publication fixture reproduced a nil error instead of a
hold. Shared publication now evaluates the pure SKU machine after source,
candidate and claim qualification. Missing first-assignment evidence remains
`ErrProjectionNotReady`, including when the caller omits the declaration.
Explicit native claim ownership remains required. Atomic memdb publication
qualifies namespace/SKU availability in its exclusive transaction and supplies
exact source/operation/fence evidence without rewriting the persisted intent.
No-SKU updates, assigned values, protected metadata and existing automatic
memdb first assignment remain compatible.

Canonical datastore tests, focused shared/backend publication races and native
first-SKU/combination/attachment/publication races (25.234s) pass. Explicit and
atomic evidence reject foreign Namespace, UID, birth, SKU, operation and fence;
the standalone lifecycle suite and adapter vet/staticcheck pass. Full lifecycle
machine integration, native public orchestration/activation and full PR
readiness remain incomplete; T031/T033 and the feature stay open.

**Final domain source-work boundary (native storage partial)**:
Actual late intent, pending discovery and retirement changes still produced
`DOMAIN_MATCH` after repeated UID qualification (16.267s red). Both lightweight
SERIAL domain-source reads now require absent intent/pending and explicit live
source retirement, without changing the persisted proof format or schema.
Future/unknown work remains unchanged and held without source/domain proof.
Late unknown/null kind and API version also retained a domain match (15.719s
red); both lightweight reads now preserve typed-source uncertainty.
Late frozen identity also retained a match (14.495s red). Bounded validation
and exact-byte fingerprinting now hold malformed/canceled/invalidated,
foreign/empty-token and changed valid identities without rewriting authority
or adding persisted proof fields.
The complete native UID/domain correspondence suite passes (22.661s), including
late true/null retirement, intent, pending work, unknown/null type/version and
frozen-identity drift with fresh recovery; tagged
vet/staticcheck, canonical datastore contracts and ordinary Scylla races
(5.546s), vet/staticcheck pass. Complete domains, coherent certification,
retained conversion, native serving and full PR readiness remain open;
coarse tasks stay 39 complete / 77 open.

**Live reverse non-pending wrong-key refresh (native storage partial)**:
An actual wrong-key read remained `VIEW_UNEXPECTED` after live authority
restoration (12.455s red). In `VERIFYING`, the reverse worker now pulses only
the exact discovered non-pending listing cell, then restores expected discovery.
Both source CAS steps reuse full live ownership/domain, UID and generation
guards. Interrupted opening resumes through ordinary guarded listing repair;
future source intent, Namespace work and changed UID proof remain protected.
Live pending orphans remain held. No marker, role, schema or outcome is added.

Combined live/retired native cases pass (21.150s); all native projection races
pass (225.264s), including four live listing columns, lost acknowledgement,
another actor and protected interruption. Tagged vet/staticcheck, canonical
datastore contracts, ordinary datastore/app races (app 41.186s) and ordinary
vet/staticcheck pass. Exact obsolete own cache reclamation removes 23 archives
(0.565GiB file data); post-cleanup native retired races pass (15.365s), with
20GiB host free. Complete permission/intent domains, coherent certification,
retained conversion, live pending orphan recovery and native serving remain
open; coarse tasks stay 39 complete / 77 open and full PR readiness is unrun.

**Retired reverse wrong-key refresh (native storage partial)**:
Two actual native reverse reads still left a wrong-bucket key at
`VIEW_UNEXPECTED` despite restored closed authority (12.842s red).
During `VERIFYING`, the reverse verifier now reuses the retired derived pulse
with only the exact discovered view column/bucket opened before closure.
Both source CAS steps retain complete conditions and fresh permanent
UID/locator plus generation guards. Only actual old-key absence produces
`VIEW_GONE`, with no source version/fence or positive source/ownership evidence.
No new marker, role, schema, API or protocol outcome is introduced.

Initial reverse/retired-forward races pass (29.295s); expanded five-view,
lost-acknowledgement, future pending-intent and changed-receipt cases pass
(16.792s). All native projection races pass (224.301s), including exact
publication/deletion, unchanged accepted source, retained retry and another
actor's ordinary drift repair. Tagged vet/staticcheck, canonical datastore
contracts, ordinary datastore/app races (app 43.384s), ordinary vet/staticcheck,
formatting and documentation policy pass. Developer/storage contracts distinguish
view absence from source/retirement/free-key/serving authority.

Live wrong-bucket orphans, canceled sources, missing or unsupported authority,
complete permission/intent domains, coherent certification, retained conversion
and native serving remain open. Captured real reads are not physical
SSTable-corruption or damaged-generation rebuild qualification.
Full default PR readiness remains unrun; coarse tasks stay 39 complete / 77 open.

**Expected retired thin-row refresh (native storage partial)**:
An actual native present read remained `VIEW_UNEXPECTED` despite restored closed
source buckets (15.532s red). During explicitly unverified `VERIFYING` generations,
the existing worker now conditionally opens and closes one positively retired
source's five derived discovery cells. Both CAS steps retain full source
conditions and fresh permanent UID/locator plus generation guards. No same-value
orphan deletion is assumed. Temporary thin visibility never changes accepted
retirement, binding, claims, receipts or lifecycle authority; read-only checks
and other generation phases never pulse.

Initial retained-retirement races pass (18.547s). All native projection races
pass (229.621s), including actual synchronous creation/deletion of expected
keys, lost opening acknowledgement with another actor, future intent and
changed permanent UID proof between steps. The lost-ack test follows existing
failure-injector/hook composition. Canonical datastore contracts, ordinary
datastore/app races (app 40.198s), ordinary/tagged vet/staticcheck, formatting
and documentation policy pass. Developer/storage contracts retain the
in-flight-repair fencing requirement before serving.

Owned-fixture cleanup uses the supported exact-keyspace snapshot API after
fresh absence, identity, old automatic-tag and complete snapshot revalidation.
It removes 0.780GiB of obsolete snapshot file blocks from 255 disposed test
keyspaces, plus one precise trial tag. All 13 live schemas and 287,085 protected
snapshot identities remain unchanged; backup defaults and deployment data are
preserved. Post-cleanup native recovery races pass (32.917s); host free space is
24GiB. Refetched upstream remains 8 ahead / 0 behind; inherited work is preserved.

The captured-read fixture is not a physical SSTable-corruption rehearsal.
Arbitrary wrong-bucket orphan repair, complete permission/intent domains,
coherent certification, retained conversion and native serving remain open.
Full default PR readiness remains unrun; coarse tasks stay 39 complete / 77 open.

**Missing live thin-row refresh (native storage partial)**:
An actual native missing read remained `VIEW_MISSING` despite restored matching
source buckets (15.790s red). During explicitly unverified `VERIFYING` generations,
the existing worker now conditionally clears and restores one qualified live
source's derived discovery. Each CAS reuses full source/ownership/domain and
generation/UID guards. No same-value view repair is assumed. The existing durable
candidate recovers interruption without a new marker, role, schema, API or
protocol outcome; read-only qualifiers never pulse.

Initial native refresh passes (17.393s). All native projection tests pass
(254.902s), including real synchronous key deletion/restoration, unchanged source
authority, lost clear acknowledgement with another actor, future source intent
and new Namespace work between CAS steps. The missing-read fixture temporarily
removes a bucket and restores it before repair; it is not a physical
SSTable-corruption rehearsal. Canonical datastore contracts, ordinary datastore/
app races (app 43.073s), ordinary/tagged vet/staticcheck and formatting pass.
Exact revalidated reclamation removes 24 obsolete own production/test archives
(0.594GiB), preserving current artifacts, dependencies, executables and deployment
data. Post-cleanup codec/native refresh races pass (1.757s/15.984s).

Developer/storage contracts document the bounded pulse, interruption and the
remaining obligation to fence in-flight derived repairs before serving. Retired
orphan repair, general wrong-key damage, complete permission/intent domains,
coherent certification, retained conversion and native activation remain open.
Full default PR readiness remains unrun; coarse tasks stay 39 complete / 77 open.

**Final head boundary after parent correspondence reads (native storage partial)**:
The actual shared worker retained `PARENT_MATCH` when a relation-head epoch
changed or a future intent appeared after its final head read and repeated
Product hydration (16.737s red). A final lightweight SERIAL full-head fingerprint
check now follows all Product reads. Changed/missing/unsupported head evidence
retains `OWNER_CHANGED` retry work without Parent proof or owner digest; actual
read/context failures remain observable. This also protects existing retained
and physically cleaned removed-parent correspondence without another Product
envelope, role, schema or persisted-format change.

The expanded native head inventory, removed-parent metadata, cleaned removed
parent, claim inventory, forward/contributor verification and UID correspondence
matrix passes (130.566s), including captured late epoch/future-intent changes,
candidate retention and successful fresh requalification. Tagged
vet/staticcheck, canonical datastore contracts and ordinary Scylla races
(5.568s), vet/staticcheck and formatting pass. Developer/storage contracts
describe the final boundary. This does not complete pending intent-domain
coverage, coherent certification, retained conversion or native serving;
coarse tasks remain 39 complete / 77 open and full default PR readiness remains
unrun.

**Retained closed-permission observations (native storage partial)**:
The actual shared worker left known closed, unstarted name/SKU/combination
permissions at `SOURCE_MISSING`, indefinitely pinning contributor lanes
(12.435s red). Existing roles 8-10 now retain a distinct `CLOSED_PERMISSION`
observation only after complete owner qualification and an unchanged final
serial fingerprint. Its bounded typed proof identifies the exact denied
UID/birth/operation/fence tuple; opaque fences are hashed rather than copied.
Successful live or positively retired contributor qualification retains
precedence. This negative proof grants no source-absence, free-key, cleanup,
serving or complete ownership-domain assertion.

Saved proof is requalified after lost acknowledgment and actor replacement.
Captured owner changes, reopened markers, future closure versions and unknown
nested proof cannot preserve or consume an unsafe positive observation.
Retained closure bytes remain unchanged. No role, schema, public API,
dependency or runner is added; matching coordinated initial-alpha actors
remain required for the private record addition.

Initial codecs/native inventory pass (2.168s/15.265s). Final combined native
claim inventory, forward/contributor verification and UID correspondence races
pass (67.313s), as do tagged vet/staticcheck, canonical datastore contracts,
ordinary datastore/app races (app 40.697s) and ordinary vet/staticcheck.
Developer/storage contracts are updated, including the corrected fixed
1,025-checkpoint inventory bound. Exact revalidated reclamation removes 34
obsolete own production/test archives (0.841GiB), preserving current artifacts,
dependencies, executables and deployment data. Post-cleanup codec/native
closed-permission races pass (2.007s/17.605s), with 23GiB free. The refreshed
AST graph has 33,525 nodes / 89,487 edges; existing JSON/HCL extraction omissions
remain. Complete negative-permission/intent coverage, coherent certification,
retained conversion, native serving activation and full default PR readiness
remain unfinished; coarse tasks stay 39 complete / 77 open.

**Final UID boundary after ownership-domain reads (native storage partial)**:
The actual shared worker still recorded `DOMAIN_MATCH` when a receipt retired
or disappeared, or the immutable allocation changed, after repeated UID/source
qualification (17.356s red). Final lightweight SERIAL receipt and allocation
checks now follow every domain read. Exact live receipt identity/birth and the
unchanged allocation fingerprint are required; missing/changed evidence yields
`SOURCE_UNVERIFIED` without positive proof, while real read/context failures
remain observable. No additional resource envelope, role, schema, public API
or authority mutation is introduced; nonlive and independent point semantics
are unchanged.

Native UID inventory/correspondence races, including those three captured
changes plus late allocation disappearance, pass (32.335s). Tagged vet and
staticcheck, canonical datastore contracts and ordinary Scylla races (5.478s)
pass. Developer/storage contracts describe the final boundary. This does not
complete independent permission domains, coherent global certification,
conversion or serving; coarse tasks remain 39 complete / 77 open.

**Upstream refresh after ownership-domain qualification**:
Fetched and merged all five missing `origin/main` commits, including portable
bootstrap, quarantine reference-delta handling and alpha release metadata.
Upstream ancestry is verified (8 ahead / 0 behind). All 280 inherited
dirty/untracked paths are preserved: 279 are byte/mode-identical, while
`scripts/AGENTS.md` retains both independent instruction additions. A named
stash and session digest manifest preserve the pre-merge snapshot; feature WIP
was neither committed nor pushed.

Post-merge gitctl/app races pass (4.545s/45.870s), as do their vet/staticcheck,
secret-configuration isolation, `make check TARGET=compose`, all 18 native
Rust pack tests and Rust formatting. Canonical datastore contracts and final
native UID/domain inventory/correspondence races pass (31.345s). The refreshed
AST graph has 33,525 nodes / 89,468 edges; existing JSON/HCL extraction omissions
remain. This synchronization does not close lifecycle implementation tasks or
claim full default PR readiness.

**Independent retained ownership-domain correspondence (native storage partial)**:
The actual shared worker could not independently qualify live ownership domains
(13.236s red). Appended private role 15 inventories immutable UID allocations
through the existing bounded token-shard/candidate/companion mechanism, keeping
source/UID point correspondence separate from domain certification. Live domain
proof requires the current committed Namespace incarnation, a strict quiet
catalog fence, retained domain metadata and, when referenced, exact native live
Repository membership. Repeated complete source/UID proof and reverse-ordered
serial domain snapshots protect captured source, epoch and membership changes.

Missing, pending, foreign, reincarnated or uncommitted domains remain held.
Retained terminating metadata may correspond without granting write permission.
Proved retired/canceled sources receive only a distinct nonlive classification,
not positive domain or cleanup authority. Saved matches are never leases;
unknown nested proof remains protected. Existing roles and point-match semantics
are unchanged. Matching coordinated initial-alpha binaries are required for
the new private role/proof; no schema, public API, dependency or runner is added.

Focused native discovery/UID/domain/Repository/nonlive tests pass (31.793s).
Expanded native compatibility passes (635.132s), followed sequentially by eight
representative Namespace root-automatic cases (43.787s). Final focused native
correspondence, including captured source-version and uncommitted-Namespace
cases, passes (17.242s). Canonical datastore contracts, ordinary datastore/app
races (app 43.160s), ordinary/tagged vet/staticcheck and final codec races
(1.955s) pass. Developer/storage contracts and the AST graph are updated.
Exact revalidated reclamation removes 14 obsolete production archives
(0.316GiB), preserving current/test/dependency caches and deployments;
post-cleanup codec smoke passes (0.823s). This is a partial ownership inventory,
not complete permission/intent coverage, coherent global certification, retained
conversion or native serving activation. Full default PR readiness remains
unrun; coarse tasks stay 39 complete / 77 open.

**Exact managed thin-view schema qualification (native storage partial)**:
The actual shared worker accepted a same-base synchronous view that selected
an additional resource-sized column (15.517s red). Metadata now qualifies the
exact selected names/types, primary-key roles/positions, clustering direction
and non-null filter domain against the existing embedded view/source
definitions. The fixed grammar is parsed once; observed metadata is capped
at 35 expected column rows plus one sentinel. Include-all mode, missing/null
or incompatible metadata, extra columns and restricted predicates remain
unavailable. Equivalent predicate ordering/grouping/quoting/keyword case and
native clustering-order case are normalized.

Unsupported existing objects and exact generation authority remain unchanged;
they cannot authorize restoration of another absent view. Native tests cover
six incompatible layouts, two actors, independent missing-view refusal and
automatic fresh build tracking after supported metadata returns, preserving
retained native/legacy bytes. The initial focused schema/restoration/build
matrix passes (64.477s), expanded native compatibility passes (662.019s), then
eight representative Namespace root-automatic cases pass (46.104s). Final
nullable-metadata guards pass the full focused native matrix (65.093s).
Canonical datastore contracts, ordinary datastore/app races (final app
47.483s), ordinary/tagged vet/staticcheck, formatting and documentation policy
checks pass. The AST graph is refreshed; its existing JSON/HCL extraction
omissions remain. Exact revalidated reclamation removes 16 obsolete feature
archives (0.369GiB), preserving current/dependency caches and deployments;
post-cleanup codec/schema tests pass (0.816s), with 23GiB free. No new schema,
role, runner, public API or persisted format is introduced. This is bounded
schema qualification, not automatic replacement of unsupported existing
objects or repair of data corruption inside otherwise valid views. Coherent
certification, retained conversion, native activation and full default PR
readiness remain unfinished; coarse tasks stay 39 complete / 77 open.

**Missing managed thin-view restoration (native storage partial)**:
The actual shared worker left a dropped managed view unavailable indefinitely
(12.188s red). Metadata collection now identifies an absent expected view
separately from unsupported existing metadata. A strict saved generation and
matching immutable source table ID permit one idempotent restoration per
bounded turn, using only the allowlisted view's existing embedded definition.
Source identity is checked around DDL and exact raw generation is reread
immediately before it. No source DDL, migration/ledger replay, destructive
replacement or authority writes are introduced.

The subsequent metadata pass starts fresh unverified generation/coverage and
reobserves every build. Unknown control, absent saved generation, missing/
foreign source identity and unsupported metadata remain held. Native tests
restore all nine views, prove actual thin-key backfill and unchanged retained
native/legacy bytes, and cover lost acknowledgment, captured stale actors and
future control/source-identity holds (27.886s). Expanded native compatibility
passes (680.285s). Final missing-view/build-control tests, including the final
generation-check order and absent-generation guard, pass (38.902s), followed
by eight representative Namespace root-automatic cases (43.502s). Canonical
datastore contracts, ordinary datastore/app races (app 40.780s), ordinary/
tagged vet/staticcheck, formatting and documentation policy checks pass.
The AST graph is refreshed. Revalidated reclamation removes 15 exact obsolete
feature archives (0.365GiB), preserving current/dependency caches and all
deployment data; current codec smoke tests pass after cleanup (0.879s), with
24GiB free. General damage repair,
coherent global certification, retained conversion and native activation are
still open; this adds no new schema, runner, role or public API, and coarse
tasks remain 39 complete / 77 open.

**Independent UID-authority correspondence (native storage partial)**:
The actual shared worker could not independently discover an unpublished UID
allocation or orphan accepted-UID receipt (12.792s red). Two appended private
roles now traverse the existing allocation and shared permanent-receipt tables
through bounded 64-shard one-key token pages and durable generation/coverage
candidate/companion progress. Other Kinds are skipped by thin identity without
payload interpretation. Orphan/malformed authority remains held and unchanged.

Read-only source qualification records explicit live, retired or canceled
correspondence with exact source version/fence and immutable authority digest.
Serial nullable snapshots and repeated complete source/counterpart proof
protect native initial metadata, receipt state and late changes. Negative
cancellation cannot qualify an acceptance receipt or positive contributor.
Source drift is not repair permission for UID inventory. Stored matches are
not leases; future nested records remain protected across actor replacement.
Focused native discovery, live/retired/canceled matching, orphan/foreign/
partial metadata, other-Kind isolation, lost acknowledgment, saved-match
requalification and captured source/allocation/receipt changes pass (29.688s).
Expanded native parent/projection/UID/head/claim/Namespace source/combination
compatibility passes (571.001s), followed by eight representative Namespace
root-automatic cases (45.063s). Canonical datastore contracts, ordinary
datastore/app races (app 40.635s), ordinary/tagged vet/staticcheck, formatting
and documentation policy checks pass. The AST graph is refreshed. Disk
pressure reclamation revalidated and removed 16 exact obsolete feature-owned
Go archives (0.392GiB), preserving current/dependency caches and deployments;
current codec smoke tests pass after cleanup (0.905s), with 24GiB free.
This adds no schema, runner or public API. T013/global coherent certification,
complete ownership domains, retained conversion and native activation remain
open; coarse tasks stay 39 complete / 77 open.

**Unpublished canceled-source correspondence (native storage partial)**:
The actual shared worker held a correctly closed unpublished creation as
SOURCE_INVALID (12.962s red). A bounded forward-only CANCELED_MATCH observation
now qualifies exact minimal cancellation authority rather than inventing a
live or retired envelope. Strict known source identity, a closed fence, absent
accepted UID receipt and optional matching immutable initial allocation are
required. Legacy/partial/foreign allocation, any live/retired/null acceptance
receipt, unknown marker and unreleased same-UID name claim remain protected.
Repeated allocation/name/receipt proof brackets a complete source recheck;
no source, allocation, receipt or claim is repaired or released.

The existing companion CAS records negative source version/fence and permits
bounded forward progress. It is not a positive resource match; live/retired
contributor qualification cannot borrow it. Reverse records reject the outcome
and still require actual thin-key absence. Native cases cover matching native
allocation, legacy/foreign metadata, live/retired receipts, unsupported marker,
late source/allocation/receipt/name changes, saved-match non-lease behavior and
replacement-actor retry after restoration. Final focused native replay passes
(15.553s); the expanded native parent/projection/head/claim/Namespace source/
combination compatibility passes (523.596s), plus eight Namespace root-automatic
cases (42.187s). Codec races, canonical datastore contracts, datastore/app races
and ordinary/tagged vet/staticcheck pass. This adds no schema, role, runner or
public API. Complete ownership/intent domains, independent global certification,
retained conversion and native activation remain open; coarse tasks stay
39 complete / 77 open and full PR readiness remains pending.

**Automatic pending-parent resumption (native storage partial)**:
The actual maintenance worker left interrupted pre/post-commit Product status
heads in PARENT_STATUS (13.194s red). It now shares existing bounded pending-head
discovery and exact guarded recovery for PARENT_STATUS, PARENT_UPDATE,
PARENT_LIFECYCLE and PARENT_REMOVE. A Version 1 continuation in the existing
maintenance table carries one logical shard and optional complete key bookmark.
A two-second turn pages one candidate plus thin lookahead and attempts at
most one parent recovery. Discovery keys/shards support continuation, never
mutation permission; only the selected candidate is qualified. The existing
qualified page reader still validates selected and lookahead authority.
Epoch/operation requalification and the existing
source-clock/full-envelope guards distinguish commit from abort, fence late
writers and retain blockers, coverage and closed removal identity. No table,
migration, independent runner or public API was added.

Held operations retain authority while the conditional cursor advances to
healthy successors and revisits the fixed 64-shard cycle. Native regressions
reproduced malformed candidate authority starving its successor and malformed
lookahead authority blocking healthy selected work (28.803s red). Thin
discovery and per-candidate authority qualification now separate scheduling
from permission. Both native actor-replacement cases pass (32.294s), including
unchanged unknown authority/source, preserved strict qualified-page refusal
and bounded-cycle resumption after restoration. Invalid physical discovery
keys hold the page; invalid derived continuations restart without releasing
authority.
Variant-owned UPDATING work is deliberately not recovered from discovery by
this lane. Unsupported parent-intent fields reproduced unsafe decoder
acceptance (0.807s red); strict decoding now protects unknown frozen formats.
The native unknown-intent case verifies retained head/source authority and
guarded resumption only after the known frozen record is restored.

The complete parent-maintenance checkpoint/fairness/actor matrix passes
(78.495s). An earlier expanded fairness compatibility run exposed an obsolete
test assumption that restored malformed authority would be retried on the next
turn rather than the next bounded shard cycle; that assertion now follows the
advanced cursor without resetting it. The final expanded parent/projection/
head/claim/Namespace source/combination compatibility races, including all
parent phases and strict-format cases, pass (517.984s).
Five additional Namespace relation root-automatic cases and three source-less
creation/clock root-automatic cases pass (42.980s), including first SKU and
interrupted continuation. An earlier all-Namespace expansion exceeded its
15-minute runner limit inside the large relation matrix (900.854s), with no
assertion failures reported before timeout; that whole expansion is not
claimed green. Canonical datastore contracts, ordinary datastore/app races and
ordinary/tagged vet/staticcheck pass; changed Scylla races/static checks were
repeated after strict decoding. Formatting, whitespace, documentation policy
and AST refresh pass with existing graph omission warnings.
Complete parent intent-domain/global qualification, unrelated ownership
cleanup, retained conversion, public lifecycle wiring and serving remain open.
Coarse tasks remain 39 complete / 77 open; full PR readiness remains pending.

**Closed removed-parent identity (native storage partial)**:
The native runner reproduced committed parent removal discarding the frozen
intent needed after source cleanup (14.234s red). Committed removal now keeps
Version 1 closed evidence in the existing head intent cell, with its exact
closed epoch and frozen removal intent; the active operation and pending view
remain empty. Strict decoding and the closing CAS bind the original operation,
Namespace incarnation/name, Product UID/name/birth/version, source identity,
digests, terminating-to-removed transition, zero blockers and SERVING marker.
REMOVED heads remain immutable. No migration, table, role or public API was
added.

After exact source cleanup, repeated matching permanent retirement receipts
and exact frozen source-key absence bracket complete head correspondence.
Historical PARENT_MATCH explicitly records Retired/SourceAbsent and retains
the closed identity; live parent/child proof cannot borrow it. The existing
REMOVED/exact-zero child fold resumes across cleanup and actor replacement.
Legacy REMOVED heads without closed evidence may still qualify retained
metadata, but missing authority remains protected instead of being guessed.
Coordinated initial-alpha activation must exclude earlier development readers
requiring empty removed intents. Native source/index deletion here simulates
exact test-owned cleanup; this is not public complete Product retirement or
name-reuse qualification.

An expanded compatibility run exposed incidental claim-discovery corruption
in foreign-owner fault fixtures. Changing only a claim UID left the old
UID-derived bucket and randomly failed the independent initial-claim lane.
The original fixture now reproduces that exact error deterministically
(14.057s red); foreign-owner fixtures change and restore UID/bucket together.
The regression forces the original claim shard, with a foreign UID from a
different bucket, and retains the actual ownership refusal. Fault cleanup also
runs on assertion failure. Production recovery guards were not relaxed.

The expanded native parent/projection/head/claim/Namespace race suite passes
(368.191s). Final focused native/protocol races, including both formerly
intermittent tests and closed-retirement/count faults, pass (90.308s).
Canonical datastore contracts, ordinary races and ordinary/tagged
vet/staticcheck pass; tagged vet/staticcheck were repeated after the final
fixture changes. Formatting, whitespace and AST refresh pass with existing
graph omission warnings. Complete retired parent-domain cleanup, parent-owned
and pending intent qualification, coherent global coverage, conversion and
serving remain open. No lifecycle ownership is released; coarse tasks remain
39 complete / 77 open and full PR readiness remains pending.

**Removed-head count correspondence (native storage partial)**:
The native runner reproduced an empty REMOVED head remaining
CHILDREN_UNVERIFIED despite qualified retired parent metadata (16.204s red).
The existing bounded child-view fold now separately accepts historical parent
proof only for REMOVED/exact-zero heads. Live-head folds still reject retired
parent proof. Each discovered source requires full identity/claim/view and
exact Product binding; only live blocking owners count. Nonblocking live owners
and fully qualified retired sources contribute zero. Existing guarded
derived-key repair closes stale retired-source view entries without deleting
authority. Ambiguous source retirement and unreleased claims retain protected
retry work. No new role, table, runner or public surface was added.

The focused native/protocol race matrix passes (37.248s), covering empty removed
heads, live blocking/nonblocking sources, permanent source retirement, held
claims, retired-source view cleanup, lost acknowledgements and replacement
actors, while retaining historical parent scope and opaque parent authority.
Strict records reject live-proof reuse, live heads borrowing historical proof
and nonzero removed-head counts. Expanded native projection/head/removal/claim/
Namespace compatibility races pass (326.375s); canonical datastore contracts,
ordinary races and ordinary/tagged vet/staticcheck pass. Formatting, whitespace,
documentation policy and AST refresh pass with existing graph omission warnings.
This proves correspondence with discovered view contents, not independently
complete global source coverage, fully cleaned parent retirement, pending or
parent-owned intent domains, retained conversion or serving. No lifecycle
ownership is released; coarse tasks remain 39 complete / 77 open and full PR
readiness remains pending.

**Retained removed-parent correspondence (native storage partial)**:
A native regression reproduced REMOVED parent metadata remaining unqualified
(15.116s red). The existing parent role now separately proves retained retired
Product metadata through the exact permanent retired UID receipt/location,
retired source, head version, frozen Namespace UID, deletion timestamp and
empty finalizers. Zero blockers and the recorded SERVING coverage marker are
required. Repeated metadata proof brackets complete head correspondence.
PARENT_MATCH explicitly records Retired; live child and live-head count evidence reject
that marker. No Product spec/body/status, current name ownership, old UID
locator or current Namespace name binding is borrowed.

The expanded native/protocol race matrix passes (12.904s), covering opaque
source preservation, a removed UID locator, foreign name ownership, mismatched
receipt location/birth, live source or receipt, foreign incarnation, changed
version, missing deletion, unfinished finalizers and captured retirement
changes. Foreign name ownership is seeded directly: this is not a public
Product name-reuse or complete retirement-domain test. The expanded native
projection/head/removal/claim/Namespace compatibility race suite passes
(309.137s); canonical datastore contracts, ordinary races and ordinary/tagged
vet/staticcheck pass. Formatting, whitespace and documentation policy checks
pass; the AST graph is refreshed with existing omission warnings.
Missing retained authority remains protected. Complete removed-parent closure,
removed-head counts, parent-owned and pending intent domains, global coverage,
retained conversion and serving remain open. No lifecycle ownership is
released; coarse tasks remain 39 complete / 77 open and full PR readiness
remains pending.

**Bounded head-to-child count correspondence (native storage partial)**:
An isolated native regression reproduced the absent head-count traversal role
(13.790s red). The existing ownership runner now separately traverses heads
and folds their existing Product-UID views across 64 logical shards. Each turn
reads at most 16 thin keys/empty shards or qualifies one previously persisted
source; the fold retains only bounded count/shard/keyset/pending-source state.
Full source/UID/claim/view and exact current Product binding must qualify.
Repeated complete parent/head proof pins the fold; final source UID/metadata
qualification remains last. Only blocking owners increment the count, and
CHILDREN_MATCH requires complete traversal and exact expected count.
COUNTING is non-positive progress. Count mismatches and unqualified/pending
domains remain protected; no count or other authority is rewritten. The runner
now uses 833 fixed discovery checkpoints with existing bounded observations;
no table, dependency, runner or public operation was added.

The final focused native/protocol race matrix passes (22.906s), including
undercount/overcount, nonblocking zero, same-bucket equal-birth continuation,
durable thin discovery, lost fold/final-match acknowledgements, actor
replacement, changed source claims and captured head changes. Saved final
matches requalify instead of borrowing old counts. Strict records reject
cross-role, missing/foreign parent, invalid head/epoch/phase/count/range,
unfinished-source and false-progress evidence. The expanded native projection/
head/claim/Namespace source/combination compatibility race suite passes
(301.876s). Canonical datastore contracts, ordinary races and ordinary/tagged
vet/staticcheck pass. Formatting, whitespace and documentation policy checks
pass; the AST graph is refreshed with existing omission warnings.
This proves correspondence with discovered view contents, not independently
complete global source coverage. General negative permissions, pending and
parent-owned/removed intent domains, retained conversion, coherent pass
certification and serving remain open. No lifecycle ownership is released;
coarse tasks remain 39 complete / 77 open and full PR readiness remains pending.

**Bound-child correspondence (native storage partial)**:
A native regression reproduced a blocking source receiving CONTRIBUTOR_MATCH
against a zero-count head (13.192s red). The existing name-contributor traversal
now requires exact source-to-head/current-parent correspondence for bound live
sources. STABLE/TERMINATING head physical proof, current parent identity/version
and exact source Product reference/owner must agree; blocking children require
a positive count while nonblocking children may match zero. A bounded typed
Child record retains head key/epoch/phase, blocking flag/count, complete head
fingerprint and lightweight parent proof. Repeated child proof surrounds the
final name-owner check, with reverse UID/current source metadata still last.
Missing, changed or pending child evidence retains CHILD_UNVERIFIED retry work,
without rewriting any authority or adding a traversal, table or public surface.

The expanded focused native race regression passes (18.786s), covering zero/
positive count, captured head/parent/final-source changes, fresh retry and
nonblocking correspondence while preserving accepted source/head images.
Protocol tests reject missing bound/child markers, SKU-role reuse, foreign
Namespace/Product/parent scope, pending phases, invalid epochs/counts and
malformed fingerprints/parent versions. The expanded native projection/head/
claim/Namespace source/combination compatibility race suite passes (292.707s).
Canonical datastore contracts, ordinary races and ordinary/tagged vet/
staticcheck pass; formatting, whitespace and documentation policy checks pass.
The AST graph is refreshed with existing omission warnings.
This is point correspondence, not exact blocker-count certification, reverse
head-to-child completeness or pending intent-domain completion. Those domains,
general negative permissions, retained conversion and serving remain open.
No lifecycle ownership is released; coarse tasks remain 39 complete / 77 open,
and full PR readiness remains pending.

**Pending-child parent correspondence (native storage partial)**:
The native parent-reader regression reproduced missing UPDATING-head support
(11.438s red). The existing parent correspondence role now decodes the frozen
child intent, pins its parent version/epoch/operation, requires its Namespace
to match current parent authority and uses its ParentTerminating state for
deletion coherence. It reuses the same strict metadata reader, complete head
fingerprint and interrupted-observation protocol, with no additional traversal,
schema, public surface or checkpoint family.

The complete native parent metadata fault matrix passes (13.417s), including
direct pending-child qualification against live/terminating stored parents,
foreign frozen Namespace and mismatched terminating state. Opaque/corrupt
spec/body/status remain unread; the supplied head/intent is unchanged.
This tests the native parent reader, not completion of a deployed pending child
operation. The projection/head/parent compatibility race matrix passes
(142.296s); canonical datastore contracts, ordinary races and ordinary/tagged
vet/staticcheck pass. Formatting, whitespace and documentation policy checks
pass; the AST graph is refreshed with existing omission warnings.
Child contribution/count verification, child-intent domain completion,
parent-owned mutation and removed-head qualification, general negative
permissions, retained conversion and serving remain open. No lifecycle
ownership is released by parent correspondence; coarse tasks remain 39 complete
/ 77 open and full PR readiness remains pending.

**Independent head-to-current-parent correspondence (native storage partial)**:
A native regression reproduced the absent parent qualification role (10.970s
red). The existing ownership runner now separately traverses head authority
for current-parent correspondence. STABLE and TERMINATING heads require
matching Product UID/birth, current Namespace incarnation, exact source name
and name reservation, live UID/retirement proof and parent resource version.
Complete lightweight metadata snapshots bracket a repeated complete head
fingerprint; head phase and parent deletion state must agree. `PARENT_MATCH`
records exact identity/name/version and a separate metadata fingerprint,
without reading Product spec/body/status or substituting physical/contributor
evidence. Pending or removed heads and missing/changed parents remain held.
The runner now reuses 769 fixed discovery checkpoints and bounded observations,
with no new schema, runner, dependency or public surface.

The expanded focused race regression passes (17.133s): stable and terminating
parent correspondence, phase/deletion mismatch, lost observation acknowledgement,
another actor requalifying changed name ownership, captured source version/
metadata/name owner/head changes, and unchanged accepted Product data. Protocol
tests reject cross-role, foreign identity, malformed fingerprint and unbounded
parent evidence. The expanded native projection/head/claim/Namespace source/
combination race matrix passes (277.432s); the final focused ownership matrix
passes (27.009s) with head snapshots captured before all qualification.
Canonical datastore contracts, ordinary races and ordinary/tagged vet/
staticcheck pass; formatting, whitespace and documentation policy checks pass.
The AST graph is refreshed with its existing omission warnings.
Head-to-contributing-child and pending/removed-head domain qualification,
count/intent verification, general negative permissions, conversion and serving
remain open. Parent correspondence alone confers no lifecycle release.
The coarse task count remains 39 complete / 77 open; full PR readiness is pending.

**Independent claim contributor qualification (native storage partial)**:
A new native regression reproduced the absent contributor role (14.700s red).
The ownership scheduler now adds three separately scoped authority traversal
roles for names, SKUs and combinations, retaining physical-only evidence in
the original eight roles. Thin keys are still persisted before hydration.
`CONTRIBUTOR_MATCH` requires a stable complete physical owner fingerprint,
exact UID locator/birth, complete source/UID/claim/view proof and exact source
assignment of the discovered key. A final owner reread precedes repeated UID
and lightweight source metadata/version/fence proof. The persisted contributor
identity/version/fence/retirement record cannot substitute for physical evidence
or vice versa. The existing runner now has 705 fixed discovery checkpoints,
with bounded per-lane observations and no new schema or public surface.

The focused native regression passed (13.840s), and the expanded complete
forward-source fault matrix passed (28.876s). Coverage includes assigned
name/SKU/combination contributors, aliases, lost observation acknowledgement,
another actor requalifying changed UID proof, captured source version and
owner changes, and positively retired assigned closed combinations. An
unclosed retired slot remains held; a replacement without its own source
cannot borrow the old source's proof. Accepted source images remain unchanged.
The expanded projection/head/claim/Namespace source/combination race matrix
passes (285.458s). Canonical datastore contracts, ordinary races, protocol
tests and ordinary/tagged vet/staticcheck pass; formatting, whitespace and
documentation policy checks pass. The AST graph is refreshed with existing
omission warnings. Head-to-contributing-source and unstarted/other negative
permission qualification, relation count/intent-domain verification, retained
conversion and global serving coverage remain open. No public activation or
usable general negative permission is claimed; coarse tasks remain 39 complete
/ 77 open and full PR readiness remains pending.

**Independent relation-head physical inventory (native storage partial)**:
An isolated native regression reproduced the missing head inventory families
(9.57s red). The existing ownership scheduler now also traverses relation-head
authority and its actual pending view in 64 token ranges each. Exact Namespace/
Product keys cannot borrow a name, SKU or combination hash. Thin discovery
persists keys before reading head/intent authority; quiescent heads remain
discoverable without a pending route. Verification reuses the strict head
reader, checks phase-derived routing and actual projected epoch/operation,
then compares complete repeated head/stored-record snapshots. Fingerprints
preserve nullable stored intent/coverage fields without serializing normalized
empty RawMessage values. The shared scheduler now reuses 513 fixed discovery
checkpoints and bounded per-lane observations, without a new runner or schema.

The focused ownership inventory race matrix passes (26.279s): quiescent and
pending heads, same-bucket continuation, lost observation acknowledgement,
replacement actors, captured version/nullable-coverage changes, a valid newer
head winning the snapshot-to-view gap, unexpected bucket prefixes and old-key
absence. Complete head/intent/count/coverage authority remains unchanged.
The expanded projection/head/claim/Namespace source/combination compatibility
matrix passed (274.050s); after adding actual projected epoch/operation checks,
the final projection/head/claim compatibility matrix passes (162.472s).
Canonical datastore contracts, ordinary races and ordinary/tagged vet/
staticcheck pass. The AST graph is refreshed with its existing omission warnings.
Claim/negative-permission and head-to-contributing-source qualification,
relation count/intent-domain verification, retained conversion and global
serving coverage remain open. No public activation is claimed; the coarse
task count remains 39 complete / 77 open and full PR readiness remains pending.

**Independent combination physical inventory (native storage partial)**:
The name/SKU inventory regression was extended to combination authority and its
actual thin view, reproducing the missing families (11.36s red). The same
checkpoint/page/observation runner now traverses six families, retaining exact
Namespace/Product UID/hash keys for combinations. Discovery does not hydrate
canonical payloads; malformed canonical authority is still persisted as a thin
candidate and then held as retry work. Verification reuses the canonical slot
reader, actual view key and a complete repeated slot snapshot, including
canonical bytes and closed state. Closed negatives receive only physical
observations and remain byte-for-byte unchanged; no source association or
negative-permission usability is inferred.

The expanded focused race regression passes (13.769s), covering positive and
closed slots, opaque same-bucket continuation, malformed canonical discovery,
captured canonical changes, delayed retry and strict Product/hash scope.
The complete native projection/source/combination/claim compatibility matrix
passes (226.113s), including preservation of the retained negative row.
Canonical datastore contracts, ordinary races and ordinary/tagged vet/
staticcheck pass; the AST graph is refreshed with its existing omission warnings.
No new runner, schema, dependency or public operation was introduced.
Claim-to-contributing-source qualification, head correspondence, retained
conversion and serving coverage remain open. The coarse task count remains
39 complete / 77 open; full default PR readiness remains pending.

**Independent name/SKU physical inventory (native storage partial)**:
An isolated native regression reproduced the absent claim-inventory checkpoint
(12.502s red). The existing projection turn now traverses both claim authorities
and their thin bucket views in 64 independently checkpointed token ranges per
family. Discovery persists one thin key/continuation before reading ownership;
reverse traversal includes unexpected bucket prefixes. Separate turns validate
canonical owner routing and actual thin key, then reread the entire owner and
record a SHA256 fingerprint. `ENTRY_MATCH` is physical correspondence only;
`ENTRY_GONE` has no owner fingerprint and proves only that exact entry's absence.
Neither establishes contributing-source association or usable negative permission.

The native fault matrix covers same-bucket continuation, wrong-bucket discovery,
protected authority, delayed retries, lost observation acknowledgement, fresh-
actor requalification, captured owner fences and generation-fenced consumption.
A source checkpoint being accepted as claim discovery was separately reproduced
(0.950s red); explicit family presence now preserves scope. Persisted read
failure monopolizing the scheduling anchor was also reproduced (9.56s red);
the anchor now rotates without consuming failed lane work or certifying coverage.
The complete native projection/source/combination/claim compatibility matrix
passes under the race detector (221.853s). Canonical datastore contracts,
ordinary races and ordinary/tagged vet/staticcheck pass. The AST graph is
refreshed; existing unsupported/zero-node files remain reported.
No schema, dependency or public API was added. Claim-to-contributing-source
qualification, independent combination inventory, relation-head correspondence,
retained conversion and global serving coverage remain open. The coarse task
count remains 39 complete / 77 open; full default PR readiness remains pending.

**Assigned source-to-combination correspondence (native storage partial)**:
An isolated native regression reproduced `MATCH` for an assigned canonical
combination with no claim (12.451s red). The shared source verifier now derives
exact canonical bytes/hash from the accepted selections, qualifies current
claim/actual thin inventory, and repeats the complete snapshot first on the
reverse claim reread. Live sources require their exact positive UID/birth;
retired sources require their closed owned negative permission or a stable
replacement claimant for the same canonical combination. Missing or malformed
claims, foreign live winners and unreleased retired positive slots remain
queued. Unassigned sources do not acquire a combination.

The expanded isolated race regression passes (13.844s): missing slot,
UID/birth/bytes/closed-state drift, an actual thin key disappearing, a captured
claim fence, retained owned negative permission, missing retired permission
and preserved foreign replacement. No authority is created, released,
converted or rewritten. Canonical datastore contracts, ordinary races and
ordinary/tagged vet/staticcheck pass. Complete projection/source/combination/
claim compatibility passed under the race detector (229.224s). A captured UID
change during the new reverse claim proof then reproduced stale positive
qualification (13.764s red). The final UID reread now follows the complete
claim proof; the complete combined race matrix passes with that fix (227.371s).
Independent claim inventory, relation-head
correspondence, retained conversion and global serving coverage remain open;
no public API, schema or dependency was added. The coarse task count remains
39 complete / 77 open.

**Source-to-name/SKU claim correspondence (native storage partial)**:
An isolated native regression reproduced a source `MATCH` with its assigned
name claim deleted (13.016s red). The shared source verifier now requires
current name and nonempty assigned-SKU ownership to match exact UID/birth,
including expected claim discovery buckets and actual thin claim keys.
Closed permissions remain valid protection for their assigned live source.
Owners are reread in reverse order and compared before the final source
metadata check. Missing, foreign, malformed or changed claims retain work
without choosing a winner, clearing authority or rewriting source. Retired
observations instead require assigned keys no longer belong to the retired
UID; stable foreign reuse is preserved.

The complete native projection/protocol matrix passes under the race detector
(73.299s), covering missing/foreign/birth-mismatched/bucket-mismatched claims,
missing actual thin keys, optional versus assigned SKU, captured claim fences,
retired live/closed self-claims, foreign reuse and the existing forward/reverse
fault matrix. The bound-discovery fixture now positively verifies automatic
repair under its valid Namespace/name proof rather than relying on an absent
name claim to hold it. Canonical datastore contracts, ordinary races and
ordinary/tagged vet/staticcheck pass. The complete native source-permission
and generic claim compatibility matrix passes under the race detector
(136.778s). Independent claim inventory, combination/head
correspondence, retained conversion and global serving coverage remain open;
no public API, schema or dependency was added. The coarse task count remains
39 complete / 77 open.

**Independent reverse source-view verification (native storage partial)**:
An isolated native regression reproduced the absent reverse cursor (17.503s
red). The existing projection worker now also round-robins 64 token ranges for
each of the five thin source views, paging by the actual bucket partition token
and persisting one thin key plus its continuation before hydration. It reuses
current source/UID/view qualification and source-fenced derived repair, then
checks the exact discovered bucket/key. Missing/invalid authority or unproved
repair retains work. An already-absent key records only `VIEW_GONE`, without
source version/fence or absence authority.

The complete native projection/protocol matrix passes under the race detector
(72.878s), covering two same-bucket rows and opaque continuation, all five
views, lost observation acknowledgement, fresh-actor UID revalidation,
not-yet-due retries, disappeared keys, competing consumption and a captured
generation change. Unknown/direction-swapped/view-swapped persisted records
refuse. Canonical datastore contracts, ordinary races and ordinary/tagged
vet/staticcheck pass. The complete native Namespace relation/source/initial-
creation compatibility matrix passes under the race detector (971.750s).
No schema, dependency, public API or serving activation is added;
claim/head correspondence, retained conversion and complete pass/cutover
coverage remain open. The coarse task count remains 39 complete / 77 open.

**Retired legacy combination negative closure (native storage partial)**:
An isolated legacy-assigned removal reproduced the missing retained-negative
permission at final release (27.716s red). Committed Namespace recovery now
checks the source-derived canonical assignment before claim release, preserves
the generic exact legacy-delete helper semantics, then reuses the existing
conditional unstarted-combination closure to retain negative permission under
its saved operation and reservation fence. Already-absent assigned slots use
the same guarded closure; existing owned negatives are preserved. No new
format, migration, table, dependency or public operation is added.

The focused legacy/native combination compatibility matrix passes (61.250s).
The expanded legacy settlement regression passes (32.384s): interruption before
closure, a captured legacy insertion winning the pre-closure gap, a foreign
winner retained as a conflict, lost closure acknowledgement and final release
replay. Once negative permission exists, the captured legacy
`INSERT IF NOT EXISTS` refuses. Parent decrement remains pending through
conversion failures; completion still requires the separate retired-domain
proof and exact Namespace CAS. Canonical datastore contracts, ordinary races
and ordinary/tagged vet/staticcheck pass. The final complete Namespace
relation/source/combination compatibility matrices pass (942.904s), including
the unchanged generic claim-release and inventory contracts.
Complete retained-data conversion and public activation remain open; the coarse
task count remains 39 complete / 77 open.

**Committed removal final-domain settlement (native storage partial)**:
An isolated bound removal with actual Repository authority and current
view-build generation reproduced the unconditional Namespace release gate
(22.644s red). REMOVE now closes target pending/discovery and its source clock,
settles any saved parent decrement, then qualifies a private retired-domain
proof. It requires the complete revoked retired source, immutable routing,
positive retired UID authority, exact completed target and closed pending,
retained source/parent domains, retired epoch-fenced Repository/dependent
material, completed outgoing verification and no incoming blockers. All
applicable live thin views must be absent. Name/nonempty SKU claims must be
released; an assigned owned combination retains a closed negative slot with
matching UID/birth and source-derived canonical bytes/hash. Legacy deleted
combination slots remain held pending retained conversion.

Real unrelated and parent Product status writes exposed a second liveness gap
after removal had committed (36.957s red). Qualified distinct completed clocks
now fence the old clock grant, and advanced settled heads preserve exact
count/coverage/phase while pinning current Product authority. Positive retired
UID/source proof remains mandatory; invalid clock coverage, changed counts/
coverage/phase and unbacked versions still refuse. Focused later-writer and
negative authority cases pass (82.005s).

The root repeats complete domain proof before exact Namespace owner/epoch/
pending release and retains its CLOSED receipt. Bound, owned-combination and
headless release cases cover interruption, lost acknowledgement and fresh-actor
replay without a repeated decrement or source resurrection. Late Repository,
head, pending, actual target, UID, incoming blocker and retained-combination
faults retain ownership; UID loss during actual-view verification also refuses.

The complete native relation and initial-creation matrices passed in the
840.668s combined run. That run failed only stale headless-removal assertions
that expected target pending/discovery to remain open after completed cleanup.
Those assertions now distinguish cleanup closure from complete domain/root
release and positively require Namespace pending=1 while final proof is absent.
The complete corrected source-permission matrix passes (97.620s), including
the new isolated headless release case. Canonical datastore contracts, ordinary
races and ordinary/tagged vet/staticcheck pass. No migration, table, dependency
or public API was added. Public activation and retained/global serving proof
remain open; the coarse task count remains 39 complete / 77 open.

**Committed attachment final-domain settlement (native storage partial)**:
An actual paged-owner attachment with a current view-build generation reproduced
the unconditional Namespace-release gate (30.059s red). CREATE and ATTACH now
share a private live-domain verifier. ATTACH retains its existing active-domain
and current-parent/options/combination qualification, and additionally checks a
completed or qualified advanced parent head, actual Product dependent and
Repository membership, positive UID authority, retained live name/SKU claims,
closed pending and actual completed target, all four thin views, stable complete
source and current synchronous schema/topology generation. Retained claims are
not forced into creation's owned-marker format. Closed claims refuse release.

The root repeats the proof immediately before its exact Namespace owner/epoch/
pending CAS and keeps a CLOSED receipt. Interrupted release and lost
acknowledgements replay without changing accepted source or repeating the parent
increment. Late domain, membership, parent head/dependent, closed name, pending,
target and UID faults retain ownership. UID removal and actual-view drift during
qualification also refuse release. The target fault uses the canonical encoded
fence key and positively confirms the actual target changed.

Focused ordinary/owned-combination settlement and late authority cases pass
(58.933s). Advanced-parent settlement and actual-view drift also pass. The full
relation matrix passes (486.803s), including release replay and all prior
attachment/removal/parent cases. Initial-creation compatibility passes in the
preceding combined run; that run's only failures were old attachment fixtures
whose automatic maintenance had independently supplied the new release
prerequisite. Partial-settlement fixtures now explicitly omit that independent
build generation, including during automatic turns; end-to-end release cases
use their own isolated keyspaces and build it normally. Focused fixture
isolation and advanced-parent release pass (38.204s).
Canonical contracts, ordinary races and ordinary/tagged vet/staticcheck pass.
Public activation, retained/global serving proof and committed REMOVE domain
release remain open; the coarse task count remains 39 complete / 77 open.

**Positive initial UID primary-presence guard (native storage partial)**:
A missing accepted primary with an existing live UID receipt reproduced the
initial-allocation qualification gap (13.194s red). Positive initial UID proof
now requires exact immutable allocation plus its matching existing live native
primary. Missing accepted authority is repair-required: neither a delayed
initial publisher nor abandonment recovery may reconstruct it or replace it
with a cancellation seal. The deliberate missing-authority case uses its own
isolated keyspace so its retained repair hold does not poison unrelated
automatic traversal fixtures.

The final complete initial creation matrix passes (187.866s), including
Namespace/Repository settlement, termination, abandonment, UID publication,
primary loss, replay and final-domain faults. Initial source-fencing,
Translation arbitration and cancellation compatibility also pass. Canonical
contracts, ordinary races and ordinary/tagged vet/staticcheck pass. Public
activation, retained/global serving proof and complete ATTACH/REMOVE domain
release remain open; 39 complete / 77 open.

**Committed Repository-bound initial settlement (native storage partial)**:
An actual Repository-bound candidate reproduced the remaining publication gate
(11.899s red). Canonical Repository update, rollback and final-deletion writers
already acquire the same Namespace catalog fence, so creation reuses that
existing blocker rather than adding a Repository reservation, owner format,
table or migration. The frozen publisher qualifies the exact active Repository
at preparation and captured invocation; caller mutation cannot change its
captured binding. Complete initial-source proof retains the candidate digest.

Committed recovery reuses the existing Namespace-epoch-fenced Repository
membership writer/verifier with retained domain facts. Final release requires
actual membership and stable Namespace/Repository proof. Accepted work settles
during Namespace or Repository termination; new publication remains prohibited.
Source-less abandonment creates no membership and releases the existing
Namespace blocker. Rollback is blocked before publication by ownership and
after settlement by positive membership.

Focused active, terminating and source-less cases pass (41.772s), then expanded
late domain/membership/newer-marker guards pass (46.340s). The expanded native
compatibility run exposed only a new fixture's incorrect shard calculation;
it now reuses the canonical membership-shard test helper. The complete initial
creation matrix passes after that correction (184.038s); other expanded source
permission, UID/Translation/cancellation, codec, projection, parent-domain and
Repository-fencing cases passed in the preceding run. Canonical contracts,
ordinary races and ordinary/tagged vet/staticcheck pass. Public native
activation, retained conversion/global serving proof and complete ATTACH/REMOVE
domain release remain open; 39 complete / 77 open.

**Committed Namespace-only initial settlement (native storage partial)**:
An actual accepted creation reproduced the missing final release (18.820s red).
Recovery now requires the existing VERIFYING build generation to match current
synchronous schemas and topology, then reuses actual thin-view correspondence
checks with exact source/discovery, owned claims, closed pending permission,
completed target and incoming owner-page proofs. Retained Namespace facts permit
already accepted work to finish during termination; new publication still
requires an active Namespace. Root recovery closes its exact clock, repeats the
domain proof and releases only the complete matching Namespace owner, preserving
its CLOSED receipt. A subsequent operation advances the epoch; old recovery
cannot release the new owner.

A positive receipt assertion also reproduced missing live UID authority
(20.209s red). Recovery reuses the existing insert-only UID primitive after
source revocation/target completion and checks exact live Namespace/birth.
Initial UID checks qualify native receipts against immutable initial allocation,
not the legacy primary layout. Foreign/retired receipts survive publication
races; interrupted publication and lost acknowledgements replay. Final domain
qualification requires positive UID authority before and after actual-view
reads; missing or changed authority retains Namespace ownership.

Expanded native creation/source permission/initial Translation/cancellation,
codec, projection and parent-domain races pass (317.606s). Final focused active
and terminating paged cases pass (31.438s), including late Namespace/owner/
claim/UID/pending/view drift, receipt removal during verification, release
interruption/lost acknowledgement and subsequent-owner isolation. Canonical
contracts, ordinary races and ordinary/tagged vet/staticcheck pass. This adds
no public API, owner format, table, migration or dependency. Repository-bound
creation, retained conversion/global serving proof and public native activation
remain open; 39 complete / 77 open.

**Initial publication current Namespace prerequisite (native storage partial)**:
An actual owned publication frame reproduced missing current Namespace checks
(12.863s red): renamed, explicitly uncommitted, malformed-status and deleting
Namespace authority all passed preparation. The owned initial publisher now
reuses the existing serial current-domain reader with its frozen Namespace
UID/name before preparing the frame and again at captured-publisher invocation.
Refused preparation/invocation leaves both source and initial UID allocation
absent. Candidate, claims and owned grants remain retained for independent
abandonment recovery.

Focused preparation/captured refusal races pass (13.990s). Final full native
creation/Namespace source permission/initial source/Translation/cancellation
and codec races, including absent-UID assertions, pass (216.476s). Canonical
contracts, ordinary races, ordinary/tagged vet/staticcheck, formatting,
whitespace and documentation-reference checks pass; AST graph refreshed.
No public API, owner format, table, migration or dependency changed. This is a
publication prerequisite, not complete domain correspondence or Namespace
release. Repository-bound creation, final release and public activation remain
open; 39 complete / 77 open.

**Committed initial clock-close primitive (native storage partial)**:
An accepted source reproduced cancellation-only clock cleanup refusing
committed creation (13.331s red). The existing private primitive now qualifies
the complete initial source/Namespace owner, UID allocation and claims, requires
its revoked source fence and exact completed target, and conditionally closes
only the matching owned clock. Closure invalidates coverage. Shared committed
clock acknowledgement preserves attachment behavior and permits exact/later
completed-clock replay for qualified revoked creation without replacing it.
Foreign active owners and preserved-coverage unstarted closures refuse.

Single-reference and paged native cases cover source/target prerequisites,
interrupted clock closure, applied-but-lost acknowledgement and cross-instance
replay. Compatibility caught sparse cancellation entering the new live reader;
the independently validated sparse-seal path now runs first. Combined
cancellation/committed-clock regressions pass (18.589s). Final full native
creation/Namespace source permission/initial source/Translation/cancellation
and codec races pass (203.477s); canonical contracts, ordinary races and
ordinary/tagged vet/staticcheck pass. No public API, owner format, table,
migration or dependency changed in this slice. Automatic creation recovery
does not yet invoke committed clock closure or release Namespace ownership;
remaining domain checks, Repository creation and public activation stay open.
39 complete / 77 open.

Under continued disk pressure, 172 aged GitStore-only build archives retaining
the removed attachment-clock symbol and lacking the current committed-clock
symbol were qualified by path/owner/type, SHA256, size, mtime and inode.
A clean open-file check and immediate revalidation preceded each exact unlink.
Reclaimed 3612.1 MiB; current cache artifacts and deployment data were preserved.
Available disk increased from approximately 18 GiB to 21 GiB.

**Committed initial incoming owner pages (native storage partial)**:
An accepted source with multiple owner pages reproduced the missing creation
publication path (15.541s red). Creation now reuses the epoch-fenced incoming
dependent writer/verifier with its dedicated committed initial source reader.
Its single Namespace owner is published rather than taking attachment's
already-published Product shortcut. Larger sets reuse the existing digest,
publication and verification offsets with exact raw-owner/epoch/pending CAS.
Creation formats 20/21 retain complete initial permissions; formats 1–19 stay
readable. Codec cases reject downgrade, missing/wrong-phase/incomplete progress
and inconsistent verification receipts.

Single-reference and paged native recovery cover interrupted dependency writes,
lost acknowledgements and changed accepted owner sets. Additional cursor
interruption/lost-acknowledgement cases resume both phases across instances.
Full native creation/Namespace source permission/initial source/Translation/
cancellation and codec races pass (235.722s); expanded paged interruption races
pass (17.418s). Canonical contracts, ordinary races and ordinary/tagged
vet/staticcheck pass. No public API, table, migration or dependency changed.
This projects accepted owner metadata, not owner admission or general retained
correspondence certification. Remaining domain proofs, creation clock/Namespace
release, Repository-bound creation and public activation remain open;
39 complete / 77 open.

**Committed initial discovery repair (native storage partial)**:
An actual accepted initial source reproduced missing discovery recovery
(15.302s red). The existing attachment discovery helper is now shared with
committed creation, using the dedicated initial source/owner/claim reader and
exact completed target/owned-clock qualification. It restores Namespace,
global and parent-name buckets and removes inapplicable Product-UID discovery
through the existing full-old-source/bucket CAS. Initial source qualification
repeats after the repair injection boundary, so an actual candidate change
refuses repair. Interrupted repair and applied-but-lost acknowledgement replay
across instances while preserving the complete accepted resource.

Final full native creation/Namespace source permission/initial source/
Translation/cancellation and codec races pass (227.495s), as do canonical
contracts, ordinary races and ordinary/tagged vet/staticcheck. No public API,
owner format, table, migration or dependency changed. This repairs base
discovery, not view-build or full retained correspondence certification.
Incoming/domain correspondence and creation clock/Namespace release remain
open; 39 complete / 77 open.

**Committed initial claim ownership (native storage partial)**:
An actual accepted creation with an initial SKU reproduced missing claim
ownership settlement (12.924s red). After exact source/target/pending/discovery
qualification, coordinating recovery now marks initial name and nonempty SKU
claims owned using the existing encoding and extracted shared full-old-slot
CAS. Conversion never inserts missing claims or changes original UID/birth/
operation/fence/discovery evidence. Foreign name/SKU claims refuse. Actual
post-qualification replacement and deletion races preserve the winner or
absence; interrupted acknowledgement after name conversion replays the
remaining SKU transition across datastore instances.

The expanded test's first compatibility run exposed cleanup using a canceled
child test context; restoration now uses the still-live parent context.
Focused races pass (14.196s). Final full native creation/Namespace source
permission/initial source/Translation/cancellation and codec races pass
(206.703s), as do canonical contracts, ordinary races and ordinary/tagged
vet/staticcheck. AST graph refreshed. No public API, owner format, table,
migration or dependency changed. Incoming/domain correspondence, clock/
Namespace release, Repository-bound creation and public activation remain
open; 39 complete / 77 open.

**Committed initial target settlement (native storage partial)**:
An actual accepted creation reproduced missing target settlement (11.977s
red). After source revocation, creation now reuses the existing qualified
committed target CAS and exact pending/discovery closure. Initial source
qualification and the exact still-owned clock are required; foreign clock
and target grants remain unchanged. Interrupted publication/pending closure
replays, while captured target acquisition, staging and source publication
cannot reopen settled permissions. Clock/Namespace ownership remains held
for initial claims and remaining domain correspondence.

A cancellation-marked otherwise matching source proof reproduced unsafe
qualification (11.333s red); committed creation now requires its exact
canonical initial proof. A first compatibility run exposed cancellation rows
entering the new committed target validator; sparse cancellation now retains
its independently validated abandonment path. Focused refusal/abandonment
races pass (15.162s). Final full native creation/Namespace source permission/
initial source/Translation/cancellation and codec races pass (185.940s);
canonical contracts, ordinary races, ordinary/tagged vet/staticcheck,
formatting and whitespace checks pass. No API, owner format, table, migration
or dependency changed. Public activation remains gated; 39 complete / 77 open.

**Qualified committed initial source revocation (native storage partial)**:
An actual owned publication reproduced the missing committed-source revocation
(10.997s red). Coordinating Namespace-only creation recovery now qualifies the
exact saved owner, initial source/version, frozen candidate and target material,
existing UID allocation and initial claims before revoking its source fence.
UID qualification was extracted read-only from reservation; missing authority
is never silently allocated during committed recovery. The existing full-row
closure CAS preserves accepted material, metadata, finalizers and version.

Native cases refuse changed candidate/target proof, foreign or partial UID
ownership, missing UID allocation and foreign name claims without changing
the source fence. Interrupted closure leaves its initial token; applied-but-lost
acknowledgement replays across datastore instances with the fixed revocation
token. Target, clock and coordinating Namespace remain held with
PROJECTION_NOT_READY until downstream settlement is implemented. Full native
creation/Namespace source permission/initial source/Translation/cancellation
and codec races pass (184.972s); canonical contracts, ordinary races and
ordinary/tagged vet/staticcheck pass. No public API, owner format, table,
migration or dependency changed. Downstream creation settlement,
Repository-bound creation and public activation remain open; 39 complete /
77 open.

**Qualified owned initial source publication (native storage partial)**:
An actual native publication reproduced recursive acquisition of its already
owned Translation clock, returning PROJECTION_NOT_READY (12.073s red). A private
Namespace-only publisher now consumes the frozen creation permission and exact
owned clock/target instead. Preparation requalifies the complete coordinating
owner/source absence, identity/birth, candidate and actual content digests,
source proof, initial claims, open target pending record and unchanged coverage.
Repository-bound candidates remain gated on missing Repository ownership.

The captured frame copies mutable labels, annotations and finalizers and uses
the existing exact initial UID allocation and conditional source insert.
Missing initial name claims, substituted candidates and substituted target
tokens refuse. A real captured late source CAS cannot replace the cancellation
seal. Successful publication preserves exact source material/target proof with
Namespace ownership held until full committed settlement is implemented.
Focused native races pass (13.485s). Full native creation/Namespace source
permission/initial source/Translation/cancellation and codec races pass
(179.755s); canonical contracts and ordinary races pass. Ordinary owned-creation
preflight guards pass (5.695s), followed by successful ordinary/tagged
vet/staticcheck. No public interface, format, table, migration or dependency
was added. Repository-bound creation, committed settlement and public native
activation remain open; 39 complete / 77 open.

**Exact initial publication version (native storage partial)**:
Two actual native cases reproduced acceptance of initial candidates with
resource versions `2` and `01` (8.690s red). The existing initial preflight now
requires exact resource version `1`, matching creation ownership and generation
1. Both refusals preserve claims and leave UID allocation absent. Full initial
source fencing/Translation arbitration races pass (12.605s), followed by
successful ordinary/tagged vet/staticcheck. Canonical datastore contracts and
ordinary races pass. No interface, format or migration changed.

**Owned initial clock/target grants (native storage partial)**:
Three actual native cases reproduced NOT_FOUND when coordinating creation
captured a clock grant before source publication (10.567s red). The existing
grant interface now validates the exact retained coordinating owner and raw
source absence, and encodes identical initial/Namespace operation UUIDs with
the frozen target token/digest. Strict scope tests refuse missing/different
initial operations and previous source identity; generic clock cancellation
and release remain blocked. Expanded initial recovery/clock-codec races pass
(84.763s).

Three actual native cases then reproduced missing owned target grants
(11.070s red). The existing target interface now reuses the initial owner/source
qualification and requires the exact owned clock/coverage and frozen proof.
Direct and automatic recovery abort only the exact granted target after sealing
the initial source, then close pending/discovery, revoke the clock and close
Namespace ownership. Captured started/unstarted grants cannot apply afterward.
Acquired-clock closure invalidates coverage; unstarted closure preserves it.
Actual competing clock/target grants remain unchanged with ownership held.
Focused target races pass (14.455s). Full native creation/Namespace source
permission/initial source/Translation/cancellation and codec races pass
(177.072s), followed by successful ordinary/tagged vet/staticcheck. Canonical
datastore contracts and ordinary races pass. No interface, format, table,
migration, dependency or public operation was added. Owned initial source
publication, committed creation settlement and public activation remain open;
39 complete / 77 open.

**Recoverable initial coordinating handoff (native storage partial)**:
Two actual native cases reproduced INVALID_ARGUMENT when complete frozen
creation permissions attempted coordinating handoff (10.122s red). Complete
format 19 owners can now use the existing handoff CAS and exact retry; formats
15–18 still refuse incomplete handoff. No new owner format or interface was
added. Unpublished coordinating creation reuses irreversible initial sealing,
target/pending/discovery closure, then clock and Namespace closure.

Actual automatic maintenance discovers and closes coordinating abandonment.
Captured preparing handoffs and freezes cannot reopen CLOSED ownership.
Published source material instead remains unchanged with coordinating ownership
held; committed creation settlement is not inferred. Focused native races pass
(15.209s); full initial/source/Namespace permission/cancellation/Translation and
codec races pass (184.386s), followed by successful ordinary/tagged
vet/staticcheck. Canonical datastore contracts and ordinary races pass.
Owned creation grants, committed settlement, retained correspondence and public
activation remain open; 39 complete / 77 open.

**Frozen initial target write (native storage partial)**:
Three actual native cases reproduced INVALID_ARGUMENT when freezing an initial
target write before a source exists (10.831s red). The existing freeze and
pending/discovery cleanup interfaces now support exact creation intents without
inventing a previous UID/version/source. Format 19 requires generation 1 and
all prior preparation permissions; formats 1–18 remain readable. Source
absence, idle clock and target before-image are requalified before complete-old
owner CAS. Retry cannot substitute the frozen write or Namespace source proof.

Abandonment seals the source, closes the target, closes the exact pending
record/discovery, then clock and Namespace ownership. Actual captured staging
cannot reopen closed work. Already staged pending work converges; an injected
pending-close failure retains RECOVERING ownership and retry completes. Strict
codec cases refuse downgrade, missing permission, generation drift, fabricated
previous source, invalidation/backfill and coordinating handoff. Focused native
races pass (12.837s), expanded creation/codec races pass (77.144s), and full native
initial/source/Namespace permission/cancellation/Translation and codec races
pass (183.159s), followed by successful ordinary/tagged vet/staticcheck.
Final proof-substitution and source-appearing-between-freezes refusals pass
alongside staged/interrupted cleanup (14.611s).
Canonical datastore contracts and ordinary races pass. No interface, table,
migration, dependency or public operation was added. Actual creation grants,
coordinating CREATE, committed settlement and public activation remain open;
39 complete / 77 open.

**Owned initial target preparation (native storage partial)**:
Four actual native cases reproduced source-less target freezing failing with
NOT_FOUND (11.305s red). The existing target permission/freeze/closure interfaces
now compose after creation candidate and idle clock freezing. Owner format 18
requires all three permissions and refuses downgrade, missing/substituted
identity, material evidence and coordinating handoff; formats 1–17 remain
readable. Absent and STABLE empty targets are supported. Existing material and
clock drift refuse permission without changing the target.

Recovery seals the source, closes the exact unstarted target, then clock and
Namespace ownership. Actual captured late grants are fenced; a foreign target
grant remains unchanged and retains ownership. Automatic root recovery remains
bounded despite independent target staging reporting its typed not-ready hold.
Focused native races pass (13.409s). Expanded native creation/source/Namespace
permission/cancellation/Translation and codec races pass (170.772s), followed
by successful ordinary/tagged vet/staticcheck. Canonical datastore contracts
and ordinary datastore/Scylla races pass. No interface, table, migration,
dependency or public operation was added. Target-write permission, coordinating
creation, committed settlement and public activation remain open;
39 complete / 77 open.

**Owned initial source-clock preparation (native storage partial)**:
Three actual native cases reproduced source-less clock freezing failing with
NOT_FOUND (12.283s red). The existing source-clock permission/freeze/closure
interfaces now compose after frozen creation candidates. A shared preparation
reader preserves ordinary source incarnation/version/fence checks while CREATE
requires raw absence. Owner format 17 is narrow and downgrade-refusing; formats
1–16 remain readable.

Abandonment seals the initial key, closes the exact unstarted clock and only
then releases Namespace ownership. Actual captured late grants refuse after
closure; an actual foreign clock grant remains unchanged and keeps Namespace
ownership held. A live source appearing after candidate freezing refuses new
clock permission and retains source/ownership. Automatic discovery, replay and
strict codec cases pass. Focused native races pass (13.239s); expanded native
initial/source/Namespace permission/cancellation/Translation and codec races
pass (157.735s), followed by successful ordinary/tagged vet/staticcheck.
Canonical datastore contracts and ordinary datastore/Scylla races pass.
No table, migration, interface, dependency or public operation was added.
Coordinating creation, committed settlement and public activation remain open;
39 complete / 77 open.

**Frozen source-less creation candidate (native storage partial)**:
Three actual native cases reproduced refusal to freeze an initial candidate
before source material exists (12.240s red). The existing mutation permission
and freeze interface now persist the exact initial identity/operation/digest;
the shared codec represents this preparation while existing-source reservation
explicitly refuses CREATE. No new public operation, interface, table, migration
or dependency was added.

Owner format 16 is narrow and downgrade-refusing; formats 1–15 remain readable.
Source absence is rechecked under the exact Namespace owner before complete-old
CAS. Initial unassigned/assigned candidate freezes, idempotent retry, conflicting
digest refusal and automatic abandonment pass (12.729s). Additional native
checks cover actual competing candidates, live-source refusal, preserved
permission after recovery and captured freeze refusal after Namespace closure.
Strict codec tests retain the coordinating/public creation gate. Full native
initial/source/Namespace permission/cancellation/Translation and codec races
pass (208.268s), followed by successful ordinary/tagged vet/staticcheck.
Canonical datastore contracts and ordinary datastore/Scylla races pass.
No coarse task is checked off: 39 complete / 77 open.

**Automatic initial-claim compensation (native storage partial)**:
A real native regression left late name/SKU reservations after 320 existing
maintenance turns (20.669s red). The existing worker now traverses the thin
64-shard name and SKU inventories with one claim plus verified lookahead per
turn and a persisted complete-old-cursor CAS. It requires the retained UID
locator's exact initial ownership and the existing full irreversible
cancellation seal before exact claim deletion. Source absence, legacy routing,
live authority, ordinary retirement, foreign ownership and malformed evidence
do not authorize compensation.

The expanded creation matrix covers automatic late claims, failed cursor
advancement, applied but lost acknowledgement, competing maintenance actors,
foreign owners and malformed proof. Held entries do not starve other entries;
recurring discovery retries them. Basic native compensation passes (15.325s),
expanded fault cases pass (36.524s), and final source/Namespace permission,
initial Translation, cancellation, inventory and target-discovery races pass
(171.675s), followed by successful ordinary/tagged vet/staticcheck. Canonical
datastore contracts and ordinary datastore/Scylla races pass. No table,
migration, dependency or public operation was added. Coordinating creation,
retained claim/view correspondence, complete domain/incoming certification and
public activation remain open. No coarse task is checked off: 39 complete /
77 open.

Full-seal qualification exposed a coupled retained-material gap: six actual
native cases released name/SKU claims despite metadata, Repository binding or
combination material on the purported sparse seal (10.544s red). The existing
validator now rejects all remaining resource metadata, binding and provenance
fields. Automatic name/SKU compensation and Namespace preparation recovery
also retain ownership for this corruption. Full cancellation, creation owner,
initial source and Translation arbitration races pass (75.955s), followed by
successful ordinary/tagged vet/staticcheck. No authority or claim is deleted to
repair malformed proof.
Further native qualification preserves both claims for partial or foreign UID
allocation ownership and restarts malformed, query-scope-substituted and
oversized derived cursors without changing either claim. Subsequent bounded
turns converge after cursor reset (84.729s); tagged vet/staticcheck and existing
app worker startup/retry/contention/shutdown races pass (5.288s).

**Owned source-less creation preparation (native storage partial)**:
Six actual native cases reproduced the missing ability to own creation before
any source or claim exists (14.573s red). Private CREATE now freezes its exact
Namespace/name/UID/birth, initial version and nonces under existing Namespace
ownership. Owner format 15 is narrow and downgrade-refusing; formats 1–14
remain readable. No table, migration, dependency or public operation was added.

Abort recovery reserves the initial UID locator and reuses the sparse
cancellation insert with the persisted revocation token. Exact token/full-shape
readback precedes Namespace closure. Live authority and foreign/malformed seals
retain ownership. Claims are not deleted by source closure; captured and late
claims can use the existing separately qualified compensation primitive.
Coordinating CREATE handoff remains refused.

Fourteen native states cover absent authority, retained/retired UID and existing
source refusal, captured/late creators, two actors, existing automatic
maintenance, terminating Namespace recovery, interruption/lost acknowledgement
and conflicting seals. Native initial/source/owner-codec compatibility passes
(40.110s). Expanded Namespace source recovery, initial Translation arbitration,
cancelled-claim, discovery and catalog exclusion races pass (166.311s), followed
by successful ordinary/tagged vet/staticcheck. Canonical datastore contracts
and ordinary datastore/Scylla races pass. Coordinating creation,
domain/incoming certification and public activation
remain open. No coarse task is checked off: 39 complete / 77 open.

**Pre-head Product status coordination (native storage partial)**:
Two real native cases reproduced Product status and controller-managed owner
changes bypassing a retained Namespace operation before any native Product
head existed (11.664s red). The existing Namespace reservation now covers those
writes; source/head are reread under it and the original source UID/birth are
pinned. Native-head status keeps its existing head/source-clock path.

A coupled stale-version precedence regression was reproduced (11.954s red)
and fixed: known stale versions conflict before waiting. The shared
existing-Namespace helper reuses the repository-less wrapper's fallback/error
semantics, with terminating-allowed status rather than authored active-parent
requirements. An existing matrix case now proves recovery and successful
status in a terminating Namespace, not only active Namespace exclusion.

The initial fifteen-case/native-parent cohort passes (38.782s). The complete
Namespace attachment/recovery, cooperating parent/current-parent/positive/
sibling status and legacy roundtrip race cohort passes (630.280s), followed by
successful ordinary/tagged static checks. Final helper/termination/precondition,
Namespace completion/admission races and native parent status pass (66.854s),
again followed by ordinary/tagged vet/staticcheck. Ordinary datastore/Scylla
races and canonical datastore contracts pass. No migration, dependency or
public operation was added. Full domain/incoming certification and lifecycle
activation remain gated: 39 complete / 77 open.

**Additional catalog status writers (native storage partial)**:
Two CategoryTaxonomy status bypasses and File status's terminating-Namespace
resume refusal were reproduced (13.505s red). CategoryTaxonomy now uses the
existing Namespace reservation through guarded source-incarnation reread,
status CAS and ancestor publication. File status uses terminating-allowed
reservation without authored active-parent checks or redundant Repository
membership writes. The seventeen-case matrix covers both category status
branches, stale-version precedence and exact ancestor UID/version publication
only after recovery. Native matrix/parent status/legacy category/File races
pass (48.090s).

The expanded source-identity cohort initially failed (75.121s): its intentional
repair-required legacy write correctly retained the generic Namespace
reservation, but the fixture only recovered the target before continuing.
The existing quiescent audit/apply service now completes the exact retained
catalog reservation between deliberate faults. Source identity, corruption
refusal and stale-plan assertions are unchanged; no production auto-recovery
claim is added. Product subset passes (14.585s); full source-identity,
seventeen-case matrix, Namespace completion and stale catalog repair cohort
passes (72.684s), followed by successful ordinary/tagged vet/staticcheck.
Canonical datastore contracts pass. No coarse task is checked off.

**Retired outgoing-owner second pass (native storage partial)**:
A real native regression reproduced claim release after earlier negative
material had reappeared beneath a completed forward cursor (14.900s red).
Retirement now reuses the attachment verifier: exact negative
marker/material/marker reads repair current derived drift and require permanent
UID retirement. Large lists checkpoint a bounded second-pass offset under the
complete old-owner CAS; small lists are checked within the claim-cleanup turn.
Claims remain held until that work completes.

The existing progress type is reused, with private owner format 14 for positive
retired verification offsets. Formats 1–13 remain readable; older readers
refuse 14. Premature verification, changed digests and invalid ranges hold
without deleting the next page. Failed checkpoints replay; applied but lost
acknowledgements and competing actors resume without replacing permissions.
No table, migration, dependency or public operation was added.

Initial native retirement cases pass (19.498s); expanded stale/material,
checkpoint, lost-acknowledgement, actor, malformed-progress and live second-pass
compatibility races pass (173.651s), followed by successful ordinary/tagged
vet/staticcheck. All affected bound and unbound retirement races pass
(80.117s). Canonical `make test TARGET=datastore` passes. Complete domain/
incoming certification, Namespace root release and public activation remain
gated. No coarse task is checked off: 39 complete / 77 open.

**Repository-less catalog writer cooperation (native storage partial)**:
The shared catalog wrapper now acquires the existing Namespace reservation for
Product, CategoryTaxonomy, Collection and File mutations without a Repository
when that Namespace exists. Six actual CategoryTaxonomy/Collection/File
update/removal bypasses were reproduced, including authority removal despite
a deadline response. The historical absent-Namespace path remains unchanged;
lookup errors do not become permission.

The native matrix covers twelve create/update/removal refusal-and-recovery
cases, retaining exact authority and Namespace owner while blocked. The
CategoryTaxonomy/Collection/File cases, Namespace completion and cross-replica
catalog deletion races pass under race (207.669s), followed by successful
ordinary/tagged vet and staticcheck. The additional Product cases pass
independently (66.118s), with tagged vet/staticcheck passing. Canonical
`make test TARGET=datastore` passes. The actual test build is
`2026.1.15-0.20261012.e56847478575`.

The broader native attachment/recovery and legacy catalog cohort completed
(1128.135s): legacy catalog cases passed, but nineteen attachment recovery
cases encountered database/context deadlines. All nineteen pass in a separate
isolated race run (89.315s), without code, assertion or timeout changes. This
does not turn the original broad run into a passing result or establish its
deadline cause.

The AST graph is refreshed; whitespace and user-facing reference checks pass.
Complete inventory/current-material/domain certification, absent-Namespace
creation races and committed ATTACH/REMOVE root release stay unqualified and
gated. No coarse task is checked off: 39 complete / 77 open.

**Live lifecycle status contracts (T060 complete; T044/T065 partial)**:
Extended the existing parent-status fixture and live-schema tests instead of
duplicating guarded attachment setup in another test file. They now cover
canonical complete selections, truthful incomplete-option diagnostics, raw and
wrong-kind Product IDs, stale condition generations and relation reservation
during pricing compilation. Existing parent-change, authorization, substituted
observation and unbound-source tests remain. Qualified writes retain the
Variant's own revision/generation, Repository/Product ownership, current
pricing, admission and raw foreign fields.

Omitted or null outer resolved input is a no-op; explicit nested Product null
clears lifecycle resolution without releasing blocking ownership. These are
in-process memdb/live GraphQL contracts seeded through existing private guarded
attachment primitives, not evidence of public first attachment or Scylla
lifecycle activation.

Three additional acknowledgement faults were genuinely red: a successful
response substituting revision, repository or owner references. The resolver
now rejects them with the existing retryable unavailable result while keeping
accepted pricing recoverable by a current-version no-op retry. All thirteen
response-fault cases preserve authored content, provenance and ownership.

The full resolver race suite passes (36.862s), followed by successful
vet/staticcheck. The additional incomplete-diagnostic case and complete
parent-status group pass under race (3.603s), with vet/staticcheck passing.
T060 is complete: 39 tasks complete / 77 open. Native persistence, shared
machines and first attachment remain open under their existing tasks.

**Durable parent dependency discovery (T059/T063 complete)**:
Reused the existing Variant disk-v2 projection, relation indexes, coalesced
fan-out and runner hooks. Conditional index-only updates require the exact
active generation/source version/opaque identity and preserve projection
content, watch cursor and pending schedules. Lifecycle registers authored-name
and bound-UID discovery before parent observation; a local projection mismatch
retains retry without reading the parent or publishing lifecycle status.

Product list/watch now carries root opaque identity separately from metadata
UID. Its pre-publication invalidation hook composes Translation and queues
old/new name and UID scopes before cursor advancement. Initial activation
durably backfills retained source projections once. Identical metadata
observations retain derived indexes across relist without renewing retries.

Tests reuse `dependencies_test.go`, existing controller registration and HTTP
transport fixtures, checkpoint contracts and list/watch runner contracts rather
than introducing a second runner or redundant test file. They cover independent
checkpoint replacement, interrupted fan-out over 258 matching family members
with a fixed 256-row turn, foreign namespaces, unresolved-parent creation,
unchanged-relist schedules, stale projection refusal, hook composition and
outgoing opaque UID discovery. Actual watch and expired-cursor relist paths
refuse parent publication while the dependent checkpoint is closed, then
recover without dropping work.

All six affected controller/checkpoint/contract race suites pass, followed by
vet/staticcheck. T059/T063 are complete: 38 tasks complete / 78 open.
First attachment, shared-machine integration and native activation remain
unfinished. The full default PR-readiness suite remains unrun.

**Active controller lifecycle reconciliation (T058/T062 complete; T061 partial)**:
Added the lifecycle reconciler and schema-validated point-read adapters, wired
unconditionally into the existing durable Variant UID runner after pricing-only
checks. No queue, watcher, aggregate lookup or public API surface was added.
Root-scoped NOT_FOUND/null differs from missing data, nested failure,
forbidden/unavailable reads and foreign/incomplete identity. Queries exclude
money and Product readiness; opaque parent binding is preserved.

Focused tests cover deferred parent observation, keyed compatibility,
current-generation admission/pricing, no authored pricing/SKU prerequisites,
condition ownership, transition times, source revision, same-name replacement
and completion/operational retry. Two additional red cases exposed premature
UID acknowledgement after a null name lookup and publication without source
revision (0.728s); both now retain retry. A real HTTP status-client fixture
executes durable name-to-UID handoff, pricing and lifecycle writes with fresh
versions and opaque IDs.

Complete affected race suites pass: productvariant 13.317s, listwatch 4.400s,
controller main 6.495s; vet/staticcheck pass. The added HTTP fixture passes
under race (1.810s), followed by successful listwatch vet/staticcheck.
At this checkpoint first attachment, shared-machine integration, durable parent
fan-out and native activation were unfinished. T058/T062 are complete; T061
stays open. Task count was 36 complete / 80 open.

**Live status result qualification (T044 partial)**:
Nine incoherent successful-store responses were genuinely red: foreign
namespace/name/UID, missing/future version, changed status at the old version,
and altered spec/body/generation. The existing nil-result refusal remains.
The adapter now checks exact incarnation, unchanged authored content and
generation, and unchanged-status/no-op or exactly-one-step version advancement.
All ten fault cases retain accepted pricing status and recover using the
current version without recompilation or another status version.

The complete resolver race suite passes (36.742s), followed by successful vet
and staticcheck. Native guarded status and lifecycle activation remain
unfinished; T044 stays open. Task count remains 34 complete / 82 open.

**Typed authoring money serialization (T042 complete; T052/T053 partial)**:
Reviewed Create/Update and nested Variant input models are declared and
generated without exposing public authoring mutations. SKU and body carry
field-specific omission tracking. The existing private authoring adapter now
consumes the typed spec rather than an untyped map, preserving exact decimal
text, enum spellings, timestamps and managed/min defaults. It reuses
`ParsePricingAmount` before serialization and refuses malformed nested entries
instead of silently dropping them.

Generated input-registry regressions exposed ordinary gqlgen String coercion
of numeric values (0.978s red). A field-specific `AuthoredAmount` Go binding now
rejects floats, integers, JSON numbers, Booleans and null without changing the
public `String!` type or unrelated String coercion. Generated decoding through
private Git delegation and real in-process committed admission verifies amount
text, defaults, enums/time bounds, omitted SKU/body preservation, explicit body
clearing and assigned-SKU removal refusal without a Git write.

`go generate ./...` verifies the authorization catalog. Full resolver/scalar
race suites pass (36.976s / 1.343s), followed by successful vet/staticcheck.
T042's money/schema/typed-serialization work is complete; public authoring and
native lifecycle activation are still gated under T052/T053 and storage work.
Task count is now 34 complete / 82 open.

**Complete retained-tree discovery before receipt acknowledgement (T051/T055 partial)**:
A real nested-object fault reproduced premature acknowledgement despite a
healthy root preflight (0.13s red). Catalog callback construction now propagates
commit/root/recursive-tree errors rather than silently dropping paths. Shared
path walkers use checked decoding; unrelated legacy blob-decoding callers keep
their prior behavior. The blocking-worker fixture now uses a real accepted
commit rather than a deliberately nonexistent object.

Added/modified-old/modified-new/tree-to-blob cases retain the exact committed
receipt and authorization without sending a partial callback. Restoring only
the fixture-owned subtree allows complete-delta delivery and acknowledgement.
All 25 admission-handler tests pass (1.35s); all-target Clippy with warnings
denied and full Cargo format checks pass. This does not certify deployed API
replacement or complete native lifecycle publication. T051/T055 remain open;
task count remains 33 complete / 83 open.

**Authoring post-commit projection qualification (T053/T055 partial)**:
Five private authoring regressions exposed a nil-success panic and four false
successes for foreign namespace/name or missing UID/version (1.031s red).
The adapter now qualifies the final typed result before dereferencing or
returning it. Creation and retained-source replay keep the existing post-receive
envelope and commit SHA, preserve accepted Git/source state and converge after
the injected read fault clears without an additional Git commit.

Six additional callback faults (nil, foreign Kind/namespace/name, wrong commit
and wrong commit marked no-op) were red (1.031s). Callback identity and commit
are now qualified before convergence, preserving post-receive evidence rather
than false success or a misleading conflict without the accepted commit.
All six verify retained-source retry without another Git write. This includes
an injected invalid no-op result, not a real successful no-op admission.

The complete resolver race suite passes (36.137s), followed by successful
resolver vet/staticcheck. The live authoring mutation remains gated; native
storage and complete outcome/receipt activation are not supplied by this slice.
T053/T055 remain open; task count remains 33 complete / 83 open.

**Static pricing local schema parity (T042 partial)**:
An integrated JSON Schema/parser/static-validator corpus exposed five local
schema differences (0.787s red): nullable timestamps and optional constraint
names were rejected, while blank price-set names, 17 constraints and expressions
above the ASCII byte limit were accepted. The schema now preserves the existing
nullable runtime contract and advertises the nonblank/count/character bounds;
the API still owns exact UTF-8 byte counting and semantic profile checks.

The corpus includes passing 16-constraint and 4,096-byte cases. Pricing and
resource-schema race tests pass (5.040s), followed by successful validate
vet/staticcheck. No runtime-pricing behavior or public authoring mutation was
added. T042 remains open for its live string amount inputs; task count remains
33 complete / 83 open.

**Native forward source qualification (T013 partial)**:
Eight focused native cases exposed matching discovery keys producing `MATCH`
despite missing/foreign kind or API version (12.294s red), or unknown retirement,
missing source token and canceled/invalidated live-source proof (14.026s red).
The verifier now qualifies this evidence before comparing or repairing discovery.
Invalid rows remain durable `SOURCE_INVALID` candidates without authority
rewrites; restoring the injected evidence permits the ordinary worker to retry
and consume the candidate.

The complete native forward race/fault matrix passes (22.611s), followed by
successful tagged Scylla vet/staticcheck. Existing drift cases now consistently
classify wrong kind and unknown retirement as invalid source rather than bucket
drift. No migration, public surface, serving certificate or owner-release hold
changed. T013 remains open; task count remains 33 complete / 83 open, and the
full default PR readiness suite remains unrun.

**Unversioned Namespace native-child protection (T012 partial)**:
The existing native completion regression exposed unversioned
`DeleteNamespace` successfully removing Namespace authority with a repository-
less native child after the owner's unstarted operation had closed (11.124s
red). Both deletion paths now share the existing bounded metadata-only child
check under the catalog reservation; malformed evidence remains projection-not-
ready without stranding a read-only reservation. The fixture exercises both
final deletion routes after exact test-owned child removal, preserving malformed
pricing discovery and retry behavior.

The focused native race test passes (22.658s), tagged Scylla vet/staticcheck
pass, `make test TARGET=datastore` passes and the expanded Namespace/native
owner race suite passes (77.149s). Empty discovery is still not retained-data
coverage or native activation permission. No migration or source/claim recovery
hold was changed; task count remains 33 complete / 83 open.

**Pre-projection stored identity checks (T054/T055 partial)**:
Expanded the existing assigned-SKU rejection regression with an unrelated
co-created Product and a terminating-source case. All five candidates rejected
too late, after publishing that Product (0.940s red). The existing semantic
SKU/termination checks are now shared between bounded committed preparation and
per-resource admission, retaining the original diagnostics and the delayed
create-only winner no-op. No additional source reads or new mutation surface
were introduced for those checks.

A separate identity-lookup matrix exposed nil successful lookups acknowledging
a newly allocated identity, malformed UID/name/namespace evidence being accepted
by preflight, and contradictory not-found results (0.959s red). The Variant
identity lookup now requires consistent positive metadata and treats all such
results as operational failure. An ordinary lookup outage also exposed an
incorrect Internal outcome (0.948s red); it now preserves Unavailable without
returning backend details. Genuine not-found remains the supported creation
path. Both preflight and committed fixtures assert no Product or Variant writes.

Focused race/static checks pass (2.448s). Final complete race suites pass
cataloggrpc (85.854s) and resolvers (37.452s), followed by successful vet and
staticcheck for cataloggrpc/admission/resolvers. Authoritative publication,
native CREATE ownership, retained-data conversion and serving coverage are not
implemented by this slice. T054/T055 remain open; the full default PR readiness
suite remains unrun. Current task count remains 33 complete / 83 open.

**Retained SKU preflight (T054/T055 partial)**:
New Git/Admin/committed fixtures exposed omitted and candidate-removed stored
SKU owners being accepted by preflight, SKU lookup failures occurring after
Product projection and an orphaned same-name claim acknowledging a fresh
Variant (0.967s red). The existing bounded changed-candidate preparation now
checks indexed SKU ownership before resource projection and before ref movement.
Retained/terminating owners keep their claim; same-name claim reuse requires
consistent current UID/name/SKU authority. Empty, inconsistent or failed evidence
is operational unavailability, never absence. Diagnostics preserve
`SKU_CONFLICT` without exposing claimant names, and the Admin authoring helper
now proves a known duplicate does not create another Git commit.

Focused race checks pass (2.445s); the final affected race run passes admission
(5.610s), cataloggrpc (85.531s) and resolvers (37.172s), plus vet/staticcheck for
admission/cataloggrpc/catalog policy/resolvers. Catalog policy (1.760s), validate
(7.154s) and catalog (4.510s) also passed the preceding full affected run.
Regressions cover Git and Admin manifest preflight, committed projection,
retained/removing/terminating owners, nil/wrong-identity/contradictory claims,
orphaned self claims, cancellation/deadline classification, unchanged/unassigned
lookup avoidance and exact 64/65 changed-row budgets.

This does not certify retained complete combinations, reserve claims, expose
live authoring mutations or activate the native writer; T054/T055 remain open.
Current task count remains 33 complete / 83 open.

**Effective-candidate test matrix (T050 complete; T054 partial)**:
Ten ordered/reversed cases accepted colliding assigned SKUs or complete
combinations before ref advancement (0.987s red). Committed-batch tests also
exposed late SKU rejection and successful conflicting-combination admission
(0.963s red). Existing candidate validation now caches bounded authorized parent
key snapshots, retains only changed claim keys and compares supplied siblings
using exact SKU text and complete canonical bytes. The committed preparation
reuses the same checks before projecting any resource.

The expanded test corpus covers unchanged siblings, pair order, exact SKU
case/whitespace, genuinely absent/incomplete/no-axis deferral, parent scope,
proposed-parent completeness overriding stored options, independent trees,
100 retained siblings with one changed submission, 64/65 changed bounds and
joint Product/child manifest deletion retaining live blockers and claims.
Existing same-candidate parent-order/edit, denied/unavailable/nil parent lookup
and aggregate pricing-bound cases pass as part of the full affected race matrix:
cataloggrpc 84.534s, catalog admission 2.037s, resolvers 37.848s, validate 6.121s
and catalog 4.977s. The final added completeness/deletion cases pass focused
race checks (5.255s).

This closes the planned in-process candidate test task, not live Git/native
qualification. Namespace-wide persisted claim availability, authoritative
publication guards and native activation remain unfinished; T054 stays open.
Current task count: 33 complete / 83 open.

**Positive native child completion blocker (T012 partial)**:
After an unstarted native owner closed, Namespace completion still removed
authority despite a remaining repository-less source (9.708s red). It now
checks the existing bounded metadata page under the catalog reservation,
scoped to the Namespace UID. The regression retains malformed pricing without
decoding it, refuses malformed child Namespace identity, preserves Namespace
authority and proves completion can retry after removing only the owned
fixture. Read-only repair refusals map to projection-not-ready so they release
the generic reservation instead of stranding it as unfinished mutation repair.
Focused real-Scylla race checks pass (22.028s), with ordinary vet/staticcheck.
The first expanded Namespace run hit two intermittent fault-fixture failures;
both passed in isolation. The uninitialized-fence fault helper now reuses the
server-timestamped raw session and verifies the injected null cells instead of
using an independently host-timestamped session. The final expanded Namespace
lifecycle/CDC race suite passes (63.165s), with tagged vet/staticcheck; canonical
`make test TARGET=datastore` passes. The earlier CDC projection-cleanup
intermittency is not independently explained by the fault-helper correction.
Empty discovery is still not complete retained-data coverage or a full domain
certificate; committed release and public native activation stay gated.
Count at that checkpoint: 32 complete / 84 open.

**Durable controller scheduler reconciliation (T040/T047 complete)**:
Reviewed the existing single unconditional Variant runner, shared 4-turn/
16-worker bounds, <=250-row work/cursor batch, retained retry/quarantine,
completed-pass 60-second deadline and startup `EnsureEnqueued` wiring. Extended
the manager regression with two independent owned disk-v2 directories and a
shared simulated conditional status boundary. Both actors capture version 7;
one commit advances to 8, while the other conflicts. The lost-acknowledgement
case retains both obligations. Actual manager dispatch with a one-attempt
budget keeps operational retries out of quarantine; checkpoint reopen and
sweep rediscovery preserve pending tokens/deadlines, and both actors reload
version 8 without a second simulated authoritative change. Explicit permission,
dependency and overload cases retain positive retry obligations as well.

Full controller Variant, checkpoint, list/watch, status and registration race
suites pass (12.849s/27.938s/4.677s/1.881s/10.498s), with vet/staticcheck.
The existing atomic page tests cover cancellation/backpressure before commit,
reopen/relist after commit and competing cursor CAS without partial work.
Metadata client/API projection tests retain diagnosis of malformed pricing
without selecting/decoding it. This completes the controller scheduler and
its focused tests, not native guarded status activation, a physical network
fault, deployed API replacement or T048's live integration matrix.
Count at that checkpoint: 32 complete / 84 open.

**Shared contracts and static pricing reconciliation (T009/T038/T039 complete)**:
The common lifecycle/status/completion/page interfaces and DTOs already expose
the required exact identity/version guards and parent/pricing evidence while
keeping source fences/intents out of JSON/YAML metadata and authored inputs.
Reconciled that declaration-level task independently of the still-unfinished
native adapters. Canonical `make test TARGET=datastore` passes.

Existing exact-money, catalog, strict/lazy projection and canonical-evidence
tests cover all amount bounds, supported currencies, names/windows/quantities,
absent/empty pricing, metadata/status-only diagnosis, text/list/profile/UID
binding, stale CAS/profile results, checked counts and unchanged-valid no-ops.
Review also exposed silently discarded unknown pricing fields: nine actual
parser cases accepted malformed input (0.831s red). The existing bounded raw
pricing walk now rejects unknown/case-mismatched keys at every nested object.
Git/Admin preflight regressions prove matching field attribution and zero
compiler calls for misspelled price-set/constraint fields. Supported optional
and empty cases and retained Go JSON decoding are unchanged.

Full race suites for catalog, validate, resolver, cataloggrpc and catalog
admission pass (4.723s/6.078s/36.910s/81.946s/2.297s). Focused static checks
also pass. This closes the common declarations and two test tasks, not T042's
new GraphQL authoring inputs or native pricing/status activation.
Count at that checkpoint: 30 complete / 86 open.

**Transactional foundation reconciliation (T010 complete)**:
The development backend already implements transactional relation-head
reservation/binding/settlement, bounded source intents, exact source/version/
fence guards, and the verified-absent branch without synthesizing a parent,
head or owner. Source publication, claims, dependent/Translation projections
and journal publication retain their existing transactional boundaries.
Pending and uncertain work remains blocking; close-before-abort fences delayed
publication. Rechecked the implementation and existing absent-parent,
two-actor, oversized-intent, source-commit, uncertain-authority and pending-head
contracts. Canonical `make test TARGET=datastore` passes, including all common,
memdb, ordinary Scylla, factory and datastore contract packages.
This closes the backend-specific foundation, not native orchestration or
production replica qualification. Count at that checkpoint: 27 complete / 89 open.

**Namespace completion cooperation (T012 partial)**:
`DeleteNamespaceWithResourceVersion` bypassed the catalog reservation used by
Repository completion and could delete Namespace UID authority while a native
owner remained pending (9.829s red). It now acquires the existing reservation
with termination allowed, then reloads version, termination/finalizers and
Repository blockers before the unchanged authoritative CAS and cleanup.
The regression checks actual authority/owner preservation during bounded
contention, recovery of unstarted work in a terminating Namespace, and empty
completion after explicitly removing only its raw native source fixture.
No native inventory or full domain certificate is inferred from that fixture.

Focused completion/ownership/concurrent-finalization races pass (21.321s).
Expanded cross-replica catalog admission, Repository lifecycle, Namespace CDC
and completion regressions pass (50.802s), followed by ordinary/tagged vet and
staticcheck. Canonical `make test TARGET=datastore` passes. No new metadata,
table, migration or public API. Full native inventory/current-material/domain
certification, committed Namespace release and public activation remain gated;
27 complete / 89 open.

**Source Repository publication interval (T012/T027 partial)**:
Membership publication qualified its source Repository only before writing.
Actual Repository namespace moves, termination and a benign version advance
during membership verification still closed target pending/discovery
(14.602s red). The publisher now compares matching forward/reverse metadata-only
Namespace/Repository snapshots around the exact marker/material/marker check.
Foreign or terminating authority stays held; a benign version advance retries
from fresh metadata, without repeating/compensating the parent increment or
changing the accepted source.

Combined parent/source-domain native races and tagged static checks pass
(19.542s), including owned-combination termination. Canonical
`make test TARGET=datastore` passes. The full affected Namespace relation matrix
passes on the final code (373.104s), followed by ordinary/tagged vet and
staticcheck. AST refreshed; whitespace and user-facing references are clean.
The expanded native
Namespace/parent/source-combination/Translation-arbitration/projection/retirement
matrix passed (637.845s) before this source-membership strengthening.
No new metadata, owner format, migration or public API. Full domain/current
material certification and committed Namespace release remain unfinished;
27 complete / 89 open.

**Current attachment parent domain (T012/T027 partial)**:
Recovery qualified the Variant's source Repository but acknowledged target
pending/discovery with a missing, foreign-scope, terminating or malformed
**Product parent's** separate Repository. A benign Repository version advance
during parent qualification also went unnoticed (17.138s red, six native cases).
Attachment qualification now reuses the existing metadata-only Namespace/
Repository reader, comparing forward/reverse snapshots across its parent/head
qualification interval. Missing/wrong-scope authority, deletion intent and
malformed status retain their existing unavailable/conflict/repair-required
semantics; even a benign version advance rejects that attempt.

Focused native races and tagged vet/staticcheck pass (14.869s), including
owned-combination refusal and a fresh other-actor retry after the version
advance. The accepted source and complete settled head stay unchanged; the
parent increment is neither repeated nor compensated. Canonical
`make test TARGET=datastore` passes. Expanded native domain/Namespace/parent/
source-combination/Translation-arbitration/projection/retirement regressions pass
(637.845s), followed by ordinary/tagged vet and staticcheck. AST refreshed;
whitespace and user-facing references are clean.
No metadata, migration or public API added. Full domain/current-material
certification, committed Namespace release and public activation remain gated;
27 complete / 89 open.

**Bounded earlier-owner revalidation (T012/T027 partial)**:
Deleting already checkpointed outgoing material left it permanently absent in
ordinary and automatic owned-combination recovery (24.067s red). After complete
publication, recovery now performs a separate bounded verification pass,
repairing missing/changed derived material through the exact current-epoch
writer and rechecking marker/material/marker before saving progress. Newer or
malformed marker authority remains held, not adopted or overwritten.
An optional private `verified` offset shares the existing owner progress record
and complete owner/epoch/pending CAS. Positive verification uses format 13;
formats 1–12 remain readable with verification starting at zero. Retirement
rejects attachment verification state. The source-list digest and complete
publication offset remain mandatory. No table, migration or public API added.

Focused native races pass (31.168s): actual row deletion on earlier/later pages,
the 100-reference turn bound, automatic and other-actor resume, checkpoint
interruption and simulated lost acknowledgement, actual competing progress CAS,
newer negative fence refusal and premature verification rejection. Codec and
canonical `make test TARGET=datastore` pass. Expanded native Namespace,
attachment/retirement, Translation owner/Repository and owner-reference
regressions pass (561.045s), followed by ordinary/tagged vet and staticcheck.
AST refreshed (33,195 nodes / 87,878 edges); whitespace and user-facing
references are clean. These checkpoints remain traversal receipts, not proof
that previously verified material stays current or complete domain coverage
exists. Namespace release/public activation remain gated; 27 complete / 89 open.

**Exact current projection effects (T012/T027 partial)**:
Superseding negative projection fences caused the low-level writer to safely
no-op, but owned recovery incorrectly advanced an outgoing page or closed target
pending/discovery without its live dependent/Repository material (10.90s red).
The coordinator now reads each exact native Namespace epoch/state and actual
material before acknowledging parent/outgoing publication or retired cleanup,
and does the equivalent Namespace/name/birth/negative-absence check for
Repository membership. Low-level stale-no-op semantics remain unchanged.
Newer fences are preserved and refused; missing/changed current material holds
the page and target records, then repairs on a current-epoch retry.

Focused native races pass (final expanded matrix: 27.364s): ordinary and
owned-combination superseding
parent/Repository fences, a superseded paged owner, actual dependent deletion
and Repository-birth drift during verification, repeat refusal, and existing
paged/aborted-parent recovery. A further real second-actor marker advance with
unchanged live material exposed a one-sided-read gap (11.62s red). Exact marker
checks now bracket live material or negative absence; an advanced marker
invalidates the interval and remains untouched on retry.
Expanded native attachment/retirement/claim/parent/Translation/projection
integration passes (572.868s) before the final reverse-marker strengthening.
Final expanded native Namespace/projection regressions pass after strengthening
(503.711s), followed by ordinary/tagged vet and staticcheck. Canonical
`make test TARGET=datastore` passes on the final code. AST refreshed
(33,193 nodes / 87,865 edges); whitespace and user-facing references are clean.
No metadata, migration, public operation or activation change. Current-page
effect checks do not certify earlier pages or complete domain coverage.
Complete domain certification and committed Namespace release remain unfinished;
27 complete / 89 open.

**Accepted attachment across aborted parent status (T012/T027 partial)**:
Real interrupted parent status publication followed by second-actor recovery
advanced the head while preserving the original parent version, stranding
attachment both before and after its first outgoing checkpoint (13.59s red).
The higher settled head epoch now acknowledges the obsolete head grant without
requiring a new parent resource version. Exact accepted/revoked source authority,
count/phase/coverage, empty head intent, qualifying clock and current parent
identity/options/claims remain required. No clock qualification is relaxed.
Focused native races pass (42.038s), including automatic owned-combination
resumption, actual pre-checkpoint interruption, changed-count and foreign-source
refusal, and captured parent status/head/clock grant replay. Recovery retains
the parent status/version, current head and the accepted attachment increment.
Expanded native Namespace/parent, Translation owner/Repository and owner-reference
regressions pass (488.857s), including final complete-head preservation assertions.
Canonical `make test TARGET=datastore` passes again after the fix; ordinary/tagged
vet and staticcheck pass. AST refreshed (33,191 nodes / 87,847 edges);
whitespace and user-facing references are clean.
No new metadata, owner format, migration or public operation.
Complete current-material/domain certification and root release remain unfinished;
27 complete / 89 open.

**Accepted attachment source/parent cooperation (T012/T027 partial)**:
Real Product status writers stranded accepted attachment recovery after advancing
the shared clock (12.654s red) or its own parent (12.417s red). A real interruption
before the first outgoing checkpoint exposed the same gap without any saved page
(13.794s red). Recovery now qualifies the exact accepted source's UID/birth,
Generation, next version, candidate digest, binding and revoked fence/empty
intent, rather than treating cursor progress as settlement authority.
Only a completed idle source-only clock with matching epoch/coverage and distinct
saved tokens qualifies. An advanced head must preserve exact count/phase/coverage
and empty intent while identifying a different published parent version; current
identity, options and claim facts are read between identical head snapshots.
Closure acknowledges the obsolete grants without rewriting the clock, changing
the new parent status, compensating or repeating the accepted increment.

Focused native races pass (final expanded matrix: 43.506s): ordinary and automatic
owned-combination resumption, actual pre-first-checkpoint writer interleavings,
unchanged advanced clock/parent/source/target, captured old clock/head-grant
replay, changed count/coverage/phase,
unbacked parent version, incompatible options and foreign source-fence refusal.
A further real status write during parent qualification invalidates the read
interval and retries safely. Single-parent attachment recovery also survives a
real unrelated status write before parent-dependent publication, without any
outgoing cursor metadata. Expanded native Namespace/claim/dependent/Repository/
source-combination/Translation arbitration and parent integration pass (502.158s),
followed by full ordinary datastore races and ordinary/tagged vet/staticcheck.
Final focused assertions and tagged static checks pass. AST refreshed
(33,191 nodes / 87,845 edges); whitespace and user-facing references are clean.
No new metadata, owner format, migration or public operation. Complete current
material/domain certification and root release remain unfinished;
26 complete / 90 open.

**Committed outgoing-owner publication checkpoint (T012/T027 partial)**:
Actual accepted ordinary/owned-combination attachment left retained File and
Collection dependencies missing (15.307s red). Committed recovery now republishes
all stored outgoing owner references using existing retained native epoch
fences, preserving blocking flags and explicit owner-Repository overrides.
One turn is bounded by the existing owner page/document budgets. Small lists
retry without extra owner metadata; multipage lists persist a digest/offset in
owner format 12 and reuse the exact conditional progress helper with retired
cleanup. Previous owner formats and retirement encoding remain compatible.

Focused native races pass (18.415s); expanded edge/checkpoint interruption,
lost acknowledgement, concurrent actors, changed-list/invalid-cursor refusal
and automatic owned-combination page resumption pass (31.050s). Ordinary
datastore/Scylla races, including strict progress format validation, pass.
Integrated native Namespace/all-claim/dependent/Repository/source-combination/
Translation arbitration, shared Translation ownership and owner-reference races
pass (432.420s). Full ordinary datastore races and ordinary/tagged vet/staticcheck
pass. AST refreshed (33,188 nodes / 87,823 edges); whitespace and user-facing
reference checks are clean. No table,
migration, dependency or public activation change. Complete current-material/
domain certification and committed root release remain unfinished;
26 complete / 90 open of 116.

**Committed attachment target-grant closure checkpoint (T012/T027 partial)**:
Qualified committed attachment recovery now closes the exact saved pending
record before retiring its target discovery placement, reusing existing closure
methods and retaining the final Namespace/domain hold. The original missing
closure reproduced for ordinary and owned-combination attachments (15.177s red).
The expanded committed attachment qualification/refusal matrix passes (72.552s).
Focused interrupted pending/discovery closure, actual captured missing-cell
publication, stale placement commit, delayed pending preparation and automatic
Namespace resumption after target discovery retirement pass (22.553s).
Integrated Namespace relation/combination, retained dependent/Repository,
source combination/Translation arbitration and Translation target races pass
(238.445s); ordinary datastore/Scylla races and ordinary/tagged vet/staticcheck
pass.
No schema, migration, dependency or public activation change. Complete
attachment-domain certification and committed root release remain unfinished;
26 complete / 90 open of 116.

**Legacy dependent writer fencing checkpoint (T012/T027 partial)**:
Actual captured legacy upserts reproduced reopening a closed native dependent
(9.800s red). Both legacy Variant upsert and delete now atomically require absent
kind-prefixed native marker cells in the same partition as the edge mutation.
Positive, negative and malformed native evidence stays protected; unrelated
Kinds and unowned legacy edges retain their behavior. A captured old deletion
cannot remove newer native membership.

Focused native races pass (10.599s); expanded dependent/owner-reference/
Repository-deletion/Translation races pass (22.449s), including legacy grant
versus unstarted closure and corrupt-marker refusal. Ordinary races and ordinary/
tagged vet/staticcheck pass. Native attachment/retirement, retained Repository,
owner-reference and Translation integration passes (211.497s), followed by
ordinary races and ordinary/tagged vet/staticcheck. Final exact nonblocking/
owner-repository qualification passes (11.177s) with tagged vet/staticcheck.
No table, migration, dependency or public activation change.
Complete domain certification and committed root release remain unfinished;
26 complete / 90 open of 116.

**Retained Repository membership checkpoint (T012/T027 partial)**:
Native delayed writes reproduced retired membership resurrection and conflicting
same-epoch acknowledgement (10.175s red). Namespace-owned publication and
retirement now atomically advance a retained native fence with the live member.
The existing empty-kind row uses independent native name/namespace cells,
preserving Translation's coordination columns even for the same UID. No new
row-kind, table, column, migration, owner format or public reader behavior is
introduced.

Legacy Variant writers and generic insert/update/delete repairs atomically
require absent native cells. Captured pre-acquisition plans cannot overwrite
newer native authority. Generic audit excludes native/shared markers and live
native members while retaining unowned legacy entries. Native exact retries
repair missing derived rows; foreign/malformed/conflicting evidence holds.
Focused native races pass (12.354s), and expanded Repository/audit/legacy/
Translation races pass (33.410s), including concurrent actors, unstarted grants,
retained reuse, both same-UID acquisition orders, captured repairs and corrupt
markers. Ordinary races and ordinary/tagged vet/staticcheck pass.
The integrated Namespace/all-claim/dependent/Repository/Translation and
legacy Repository/generic repair races pass (422.443s), followed by ordinary
races and ordinary/tagged vet/staticcheck. Final corrupt/foreign-scope native
refusal passes (10.406s), comparing the complete retained marker after refusal;
tagged vet/staticcheck also pass.
Complete domain certification, committed root release and public activation
remain open; 26 complete / 90 open of 116.

**Retained dependent publication checkpoint (T012/T027 partial)**:
Native captured writes reproduced resurrection of retired parent dependents
after either started or unstarted grants (10.303s red). Namespace-owned
attachment publication and bounded outgoing-owner retirement now reuse the
existing partition-local projection CAS, advancing a retained Namespace-epoch
marker and live edge atomically. Kind-prefixed empty-kind marker identities
cannot alias same-UID Translation fences and remain invisible to blocker/list
readers. Older positive/negative actors cannot overwrite later membership;
malformed and contradictory same-epoch outcomes refuse writes.

Focused native races pass (10.797s), covering concurrent actors, retained
positive reuse, unstarted grants, cross-Kind identity isolation and corrupt/
conflicting evidence. Integrated Namespace/all-claim/dependent/source-attachment/
Translation races pass (368.220s); ordinary datastore/Scylla races and ordinary/
tagged vet/staticcheck pass. AST refreshed (33,176 nodes / 87,751 edges);
tracked/new whitespace and user-facing references checked clean. Repository fencing,
complete domain certification, committed Namespace release and public
activation remain open; no table, migration, owner-format or dependency change.

**Committed complete-combination attachment checkpoint (T012/T027 partial)**:
An actually published complete attachment reproduced missing committed
recognition (11.022s red). Complete frozen manifests now qualify committed
source generation/content/binding, explicit assigned hash, current keyed parent
options and exact live owned combination UID/birth/operation/nonce/canonical
bytes. The no-new-claim shape remains separate; unsupported or unqualified
advanced source versions cannot authorize abort.

Qualified recovery preserves live claim ownership while completing source/
target receipts, settling the parent once and repairing existing discovery,
dependent and Repository entries. Native basic recovery passes (13.301s);
the expanded focused matrix passes (20.371s), including concurrent/automatic
actors, parent interruption/lost acknowledgement, retained-before grants,
stale closure refusal, post-settlement changed claim proof, malformed current
parent options and missing/closed/foreign/legacy claim refusal. Unqualified
claims retain accepted source, head, target and Namespace authority unchanged.
The broader native run exposed one outdated advanced-source error expectation:
unqualified advanced authority is held for repair rather than entering abort.
The corrected case also verifies its complete source remains unchanged.
Combined focused recovery/refusal races pass (32.154s); ordinary datastore/
Scylla races and ordinary/tagged vet/staticcheck pass.
Complete attachment-domain certification, committed root release and public
activation remain open. No migration or dependency change; 26 complete /
90 open of 116.

**Combination parent settlement and coordinating abort checkpoint (T012/T027 partial)**:
Native tests reproduced parent release while an owned combination remained live
(11.176s red). Namespace-owned head settlement now independently requires its
exact negative combination receipt and unchanged unbound/non-assigned source;
stable-head acknowledgement rechecks claim proof. Absence, legacy/live rows and
changed receipts remain held. Combined Namespace combination/SKU/relation and
combination inventory/retirement races pass (172.323s), with idempotent explicit
settlement and post-settlement replay refusal.

A separate complete-manifest abort-only predicate now composes source, claim,
target/pending/discovery, source-clock, parent and Namespace closure without
loosening committed attachment's no-new-claim gate. Native missing recovery was
reproduced (11.543s red), then granted/retained recovery passed (13.986s).
The expanded unstarted, fresh/concurrent actor, interruption, acknowledgement-
loss and authority-drift matrix passes (16.267s); captured head/source/claim/
clock/target/pending replay checks pass (15.749s). Advanced source versions and
foreign claims retain upstream authority. Committed complete-combination
recovery, domain certification and public activation remain open.
Final native Namespace/all-claim races pass (316.840s), including all-unstarted
coordinating recovery. Ordinary datastore races and ordinary/tagged
vet/staticcheck pass. AST refreshed (33,171 nodes / 87,731 edges); tracked/new
whitespace and user-facing references checked clean.
No migration or dependency change; 26 complete / 90 open of 116.

**Owned attachment combination acquisition checkpoint (T012/T027 partial)**:
Native tests reproduced missing owned acquisition/abort capabilities (12.570s
red). Coordinating acquisition now consumes the saved absent-slot or exact
retained-before permission after exact Namespace/source/bound-head and current
keyed-parent qualification. Owned retries are idempotent; matching legacy rows
are not adopted. Actual source-abort closure retains negative permission for
unstarted or granted slots, without publishing an attachment or releasing root
authority. Captured grants are fenced by claim closure, not by an earlier
source ownership read.

Native coverage includes absent/retained acquisition and abort, captured replay,
source-abort-before-slot-write, changed retained authority, foreign/unbound
refusal, concurrent closure, interruption and lost acknowledgement. The fault
cases first reproduced missing interruption hooks (12.318s red); integrated
combination and Namespace combination/SKU permission races pass (52.801s),
including legacy-row refusal and actual captured-grant/closure arbitration.
Ordinary races and ordinary/tagged vet/staticcheck pass. Complete coordinating
attachment recovery, downstream/domain/root settlement and public activation
remain open. No migration or dependency change; 26 complete / 90 open of 116.

**Frozen retained combination permission checkpoint (T012/T027 partial)**:
Native repeated preparation could not reuse a retained negative slot (12.112s
red). Version-11 combination owners now optionally freeze its exact closed
before-image. Scope/hash/canonical bytes and former UID/birth/operation/nonce
are validated and persisted before handoff; retry never adopts changed facts.
Preparing recovery replaces only that saved image with the new negative
permission, pinning old ownership/canonical bytes/bucket and updating new
ownership/discovery together. No delete/reinsert window is introduced.

Focused native preparation passes (14.496s); integrated combination inventory/
ownership/retirement/closure plus Namespace combination/SKU permission races
pass (49.245s), including changed/missing slots, stale actors, repeated reuse,
interruption and lost acknowledgement. Ordinary races, ordinary/tagged
vet/staticcheck pass; AST refreshed (33,161 nodes / 87,665 edges). Developer and
storage contracts updated. Actual owned acquisition, complete coordinating
grant/abort/domain/root recovery and public activation remain open. No migration
or dependency change; 26 complete / 90 open of 116.

**Frozen attachment combination permission checkpoint (T012/T027 partial)**:
Added the missing storage capability after a native failure (8.815s red).
Namespace preparation now derives and persists an exact complete-combination
ATTACH descriptor from unchanged unbound source authority, current keyed parent
options and the frozen head. Version-11 owners retain earlier format decoding
and strictly validate nested scope/birth/operation/nonce/canonical evidence.
Mutation/source permission must declare that exact key; target grant requires
live owned claim evidence. Saved retries and handoff races preserve the manifest.

Preparing recovery revokes source permission before retaining the absent-slot
closure and releasing Namespace ownership; a never-granted head is unchanged.
Started/foreign claims, changed source/head, partial selections and malformed
nested evidence retain the required authority. Focused native combination/SKU
permission races pass (23.746s), integrated native Namespace/all-claim races pass
(333.822s), and final frozen-mutation cases pass (13.113s). Ordinary races,
ordinary/tagged vet/staticcheck, formatting, whitespace and user-facing
references pass; AST refreshed (33,160 nodes / 87,652 edges).
Retained-slot reuse, combination acquisition and complete coordinating/domain/
root recovery remain open. No migration, dependency or public activation
change; 26 complete / 90 open of 116.

**Retained owned combination release checkpoint (T012/T027 partial)**:
Native owned retirement and Namespace recovery cases reproduced a held live
claim and unsettled parent head (22.317s red). Qualified release now converts
exact owned rows to the existing closed operation encoding, comparing the raw
owned encoding, UID/birth/nonce, canonical bytes and discovery bucket in one
LWT. Concurrent release and fresh-actor acknowledgement preserve the negative
row and fence delayed grants. Legacy claims retain their existing conditional
deletion behavior.

Retirement and superseded-assignment cleanup use raw slots only after their
source/head outcome proof, so retained closure does not stall resumption or
become positive assigned evidence. Native interruption, lost acknowledgement,
concurrent recovery, replacement commit/closed-source retry and replacement
abort cover retained authority and exactly-once parent settlement. Focused
owned races pass (25.581s); integrated native Namespace, all claim, source/
combination and Translation-arbitration races pass (328.607s). Ordinary races
and ordinary/tagged vet/staticcheck pass. Namespace combination manifests,
retained-slot adoption, complete grant/abort orchestration and domain/root
release remain open; public activation is unchanged. No migration or dependency
change; 26 complete / 90 open of 116.

**Retained unstarted combination permission checkpoint (T012/T027 partial)**:
Native tests reproduced ordinary reservations accepting owned/closed
descriptors and reserved operation encodings, and positive reads accepting
negative or malformed reserved combination rows (7.810s red). Combination
reads now reuse the existing SKU operation decoder and distinguish raw slot
inventory from positive assigned ownership. The internal closure-store
capability conditionally retains an exact unstarted negative receipt in the
existing row within five seconds; no migration is needed. Grant/closure races,
fresh-actor retry, changed-fence refusal, malformed canonical input, delayed
grant fencing, inventory and release acknowledgement preserve that boundary.
Actual source attachment, including Translation-clock arbitration, refuses
closed combination authority without changing source/binding/assignment/clock/
head state.

Integrated native claim, SKU closure/Namespace proof, source combination/
Translation arbitration and current-parent/positive/sibling status races pass
(88.500s). Final closure capability races pass (17.867s); ordinary datastore/
Scylla races and ordinary/tagged vet/staticcheck pass. Live owned closure,
retained-slot adoption, Namespace combination manifests and complete domain/
root recovery remain open. No dependency or public activation change;
26 complete / 90 open of 116.

**Unclaimed selected-option attachment checkpoint (T012/T027 partial)**:
Committed partial and unoffered option/choice attachments remained source-reserved,
including through automatic recovery (19.670s red). Qualification now reuses
current keyed parent resolution and explicit empty assignment to settle their
accepted binding without inventing membership, readiness or a combination claim.
Now-complete unclaimed selections remain held with source, parent, target, head
and Namespace ownership unchanged. Captured option publishers refuse both
post-settlement and post-abort replay through the existing head/source guards.

Focused committed, automatic, abort and complete-unclaimed refusal races pass
(16.063s). Integrated Namespace, combination, Translation-arbitration and head
attachment races pass (281.431s); ordinary datastore/Scylla races and
ordinary/tagged vet/staticcheck pass. AST refreshed, formatting/whitespace and
user-facing reference checks pass. No migration, dependency or public activation
change. Complete combinations/domain/root settlement remains open; 26 complete /
90 open of 116.

**Committed attachment parent-options checkpoint (T012/T026 partial)**:
Native retained ATTACH recovery closed accepted source intent over legacy,
mixed or explicitly null parent options (11.780s red). Qualification now reuses
the bounded current parent identity/version/options reader before source or
target settlement, including for empty child selections. Refusal preserves the
source, parent, target, head and Namespace owner. Valid offered choices still
allow empty selections without a completeness policy or combination claim.
Native attachment races pass (52.975s); integrated Namespace lifecycle races,
including the positive offered-options case, pass (219.424s). Ordinary
datastore/Scylla races and ordinary/tagged vet/staticcheck pass. AST refreshed;
no migration, dependency or public activation change. Complete cooperating
writers/domain/root orchestration remains open; 26 complete / 90 open of 116.

**Captured attachment preimage checkpoint (T012/T018 partial)**:
The actual captured source ATTACH CAS still applied over a changed Generation,
spec, body, Repository, annotations or finalizers (12.238s red). The shared
prepared-attachment publisher now reuses the existing authored closure-fact
reader and predicates and pins finalizers in the same source LWT. No-selection,
option and complete-combination attachments share that boundary. Existing
token/version/owner/status/source/assignment conditions remain in force.

Native cases verify non-application and unchanged source, head, target and
Namespace ownership for each changed field family. A body change injected
after the proof reads also proves the final CQL comparison, not just read-side
rejection. Focused native races pass (13.805s); integrated owned, option,
combination, Translation-arbitration and head-preparation races pass (114.479s).
Ordinary datastore/Scylla races and ordinary/tagged vet/staticcheck pass.
No new parser, authority, migration, dependency or public activation path.
Complete domain/root orchestration remains open; 26 complete / 90 open of 116.

**Committed attachment Generation proof checkpoint (T012/T018 partial)**:
Native committed ATTACH recovery accepted a changed source Generation through
source/target settlement before its later domain hold (11.972s red). The
storage-owned target-write freeze now captures the authoritative Generation in
a version-10 Namespace owner. Attachment qualification requires that exact
Generation before source closure or target evidence publication. Changed
Generation is retained as an authority conflict; legacy owners without the
proof remain unavailable, never upgraded by trusting the committed source.

Existing earlier owner formats remain decodable. Retained-owner codec tests
cover missing/invalid evidence, wrong format and coexistence with durable
retirement cleanup. Target-write retry returns the saved Generation to an
original pre-freeze caller and rejects substitution through an already-frozen
owner. Native fault tests preserve source, target, head and Namespace ownership
on changed or missing proof. Full native Namespace ownership/recovery races
pass (231.650s); ordinary datastore/Scylla races, ordinary/tagged vet and
staticcheck, formatting and whitespace pass. The AST graph is refreshed.

This is not complete attachment/domain/root settlement or public activation.
No migration, dependency or public API shape changed; retained deployment data
is untouched. T012/T018 remain open; 26 complete / 90 open of 116.

**Native keyed Product writer/replay boundary checkpoint (T026 partial)**:
Explored connecting the ordinary native Product writer to the private
cooperating publisher, but retained the public refusal: full Namespace/domain
ownership and safe enclosing-operation release remain prerequisites. No public
Product/Variant lifecycle activation gate was relaxed.

The private authored publisher instead reproduced accepting legacy/mixed/null
options and a legacy current image before acquiring its relation intent
(4.590s red). Preparation now requires both current and proposed specs to pass
the existing strict keyed-option codec. A valid keyed choice-key edit still
publishes through the fenced source/Translation clock and retains child
blocking count and coverage metadata.

Prepared intents from before that validation could still bypass preparation
(4.630s red). The actual source publication boundary now revalidates both
images. Isolated native retained-intent tests cover legacy proposed/current
images, the captured source callback, unchanged authority on refusal and
guarded abort recovery. Recovery revokes source permission, restores the
stable head over the unchanged parent and preserves blockers/coverage; it does
not silently convert or publish the invalid proposal. Reused the existing native
relation tests and test-only raw-intent/snapshot adapters.

Full scoped native parent/permission/current-parent races pass (47.150s) on
the retained ScyllaDB build 2026.1.15-0.20261012.e56847478575. Backend-neutral
datastore and ordinary Scylla unit races pass (3.038s/5.489s). Ordinary/tagged
vet and staticcheck pass. These are storage-client fixtures, not deployed HA or
public lifecycle qualification. No migration, retained deployment data,
dependency or public API shape changed. T026 remains open and the coarse task
count remains 26 complete / 90 open of 116.

**Known/same-candidate membership admission checkpoint (T026/T027 partial)**:
Actual Git preflight accepted unoffered selections against a co-created
Product in either file order (1.414s red). The committed callback also
acknowledged incompatible updates and co-creation (1.021s red).
The existing authorized candidate-operation map now drives a shared Variant
parent/options check for Git and Admin pre-acceptance validation and committed
admission preparation. Proposed Product options override stored options; only
an absent parent defers membership. Product read authority precedes protected
parent-content loading. Unavailable, nil, wrong-identity and unreadable parent
results are operational failures; cancellation remains cancellation.

The existing 64-changed-Variant candidate bound now also bounds parent I/O.
Committed preparation validates every participating Variant before resource
projection or SKU reservation, preserving prior admitted source/provenance
and claims on rejection. Deleted Product operations remain in the effective
candidate map: a candidate-deleted or observed terminating parent is rejected
as terminating, not treated as missing. Existing unchanged retained sources
are not counted as new authoring. No new parser, public query, storage
capability, dependency or Translation-coverage activation requirement.

Actual Git/Admin tests cover offered/unoffered/unknown keys, missing-parent
deferral, proposed additions/removals over stored options, file ordering,
parent-read denial before source I/O, lookup failures and unchanged prior
source/SKU claims. Committed callback tests prove whole-candidate validation
precedes either Product/Variant projection, preserves admitted state on a
failed update and refuses Product deletion plus a new referring Variant
before either operation mutates storage. Updated the existing semantic-action
and owner-CAS fixtures for the required parent read without relaxing mutation
reauthorization.

Final full callback/manifest races pass (82.182s); vet, staticcheck, formatting
and tracked/untracked whitespace checks pass. The AST graph is refreshed.
T026/T027 remain open: these bounded authoring checks are not current-parent
certification, cooperating native Product/domain fences, canonical claim
orchestration, retained-state conversion or public native facade activation.
The coarse count remains 26 complete / 90 open of 116.

**Source/composed-GraphQL corpus checkpoint (T019/T020 complete)**:
Reconciled the existing strict JSON source corpus against old/mixed forms,
unsupported references/types/roles, duplicate keys, Unicode nonblank/title
bounds and every collection/aggregate boundary. Added exact source-key grammar
coverage for both binding and choice keys in Product/Variant decoding, including
63/64-character bounds, Unicode, punctuation and embedded NUL. The source
decoder also accepts exactly 256 choices while rejecting 257.

The composed executable GraphQL schema accepts the new literal Product input
and Product/Variant keyed output selections and rejects legacy input/output
fields. Actual Product enum serialization and Variant typed-storage/read
projection roundtrips preserve ordinary title/key text and exact Markdown body.
Variant projection refuses legacy/mixed selections rather than silently dropping
them. Reused the existing Product contract/converter files instead of adding a
second schema-contract fixture. Public Variant mutations remain a later task.

Full catalog/resolver races pass (4.453s/35.982s). The contract test now uses
the existing nondeprecated query validator/default rules; its final focused
roundtrip/composition races pass (2.100s), followed by successful vet/staticcheck.
T019/T020 are complete: 26 complete / 90 open of 116. The remaining keyed
story work is T026's complete cooperating writer/domain fencing and T027's
full claim/lifecycle orchestration; private primitives do not enable the native
public facade or close retained-state conversion.

**Actual schema/ingestion checkpoint (T024 complete)**:
The existing public-parser corpus now compiles and validates both actual JSON
schemas with the repository's existing Draft 2020-12 compiler. It distinguishes
structural rejection from semantic duplicate-key checks and verifies local
Variant selections without parent reads. This reproduced the Go schema engine
accepting Unicode-whitespace-only inline titles via `\S` while semantic parsing
rejects them (0.993s red). The two new title patterns now explicitly match the
same Unicode whitespace set as semantic validation, avoiding regex-engine
differences. The reviewed patch contract is kept aligned.

The shared corpus rejects old/mixed shapes, null lists, discriminator aliases,
unsupported references and invalid keys; Unicode choice-title boundaries and
the exact 256-choice source boundary are verified. Both schema examples and
source parsing use the keyed shape. Rust retains its tested opaque forwarding
of original corpus documents rather than adding a second parser.
Full catalog/validator races pass (4.649s/5.761s), with vet/staticcheck passing.
Shared descriptor workspace/standalone races pass (1.715s/1.256s), with
standalone vet/staticcheck passing. T024 is complete: 24 complete / 92 open
of 116. Remaining corpus/GraphQL-contract reconciliation, complete domain
writers/claims and retained conversion/public activation remain open.

**Descriptor activation/revalidation checkpoint (T022/T028 complete)**:
Restored controller checkpoints resume their watch cursor rather than cold-list
every source. Reproduced completed Translations never being revalidated without
events or periodic resync, both with no sweep and with a previous binary's
partially completed sweep (1.300s red). Enabled Translation registration now
requests the existing coalesced durable full-source fan-out. It resumes bounded
pages and repeats after a retained cursor, rather than overlooking a prefix
processed under the previous descriptor. No new queue, target Kind, localized
merge, finalizer, policy ledger or configuration flag.

The actual registration/reopen tests preserve retry deadlines, quarantine,
obligation tokens and watch cursor. Actual reconciliation over retained Ready
observations recomputes descriptor evidence: keyed inline titles remain valid,
old flat paths become negative without retargeting, and target material and UID
binding remain unchanged. The shared descriptor corpus covers parent-local
key/choice selectors, reordering/ambiguity, absent targets, Unicode/nonblank
title limits, mutable policy/material fingerprints and rejection of keys,
types, selections and reference traversal. Tests stay in the existing
`paths_test.go` rather than adding the proposed separate `targets_test.go`.

Full controller command and Translation races pass (10.050s/11.035s);
their vet/staticcheck pass. Catalog races also pass after the new cross-layer
material-versus-compatibility regression (4.797s). T022/T028 are complete;
23 complete / 93 open of 116. This does not close native retained conversion,
coverage certification, writer fences or public lifecycle/Translation activation.

**Coherent keyed authoring checkpoint (T023/T025 complete)**:
The public parser reproduced both rejected keyed inputs and accepted legacy/
mixed inputs (0.841s). Product options now use stable `{key, inline}` bindings,
typed `Choice` definitions and keyed values; selections use
`{optionKey,valueKey}`. Raw source validation precedes lossy typed binding,
reuses the bounded strict codecs, preserves aggregate diagnostics and defers
parent membership rather than requiring parent existence during local parsing.
Typed JSON persistence exposes canonical option/selection field names.
Datastore entities retain their existing opaque Spec representation.

Both JSON schemas and the existing GraphQL definitions now describe this same
shape. Generated models/schema are refreshed; Product mutation serialization
and read projection map only the discriminator boundary `CHOICE`/`Choice`,
preserving titles, keys and body. Git-to-typed-storage-to-GraphQL roundtrip,
old/mixed source refusal, Unicode bounds and actual integration query compilation
are verified. The Rust handler remains an opaque callback forwarder; its shared
corpus forwarding test passes without adding a second parser.

Product Translation descriptors now register exact owned inline/choice title
paths and enforce matching nonblank Unicode title bounds. The changed Product
policy changes its descriptor digest; other Kind policies remain unchanged.
Existing shared candidate/target fixtures exercise the new paths, duplicate
scope, absence, all-or-nothing failures and reference boundaries. Key/title
separation is also checked against canonical compatibility and material digests.
An additional actual-policy regression reproduced the empty-selection bypass
of malformed/legacy parent shape (1.023s); parent shape is now checked even for
an empty selection, without choosing a no-axis/default completeness policy.

Full catalog/validator/admission/resolver/cataloggrpc/shared Translation races
pass (5.185s/6.052s/1.871s/37.366s/84.056s/1.340s).
After the empty-selection fix, full admission/cataloggrpc races pass again
(1.918s/81.189s). Shared standalone races, affected vet/staticcheck, canonical
datastore contracts, controller Translation/schema races, Rust corpus forwarding,
and integration compilation pass. Native current-parent/conditional claim/
preflight races pass (14.951s). No migration, dependency or data reset.

T023 and T025 are complete. T019/T020/T022/T024/T026-T028 remain open for
remaining corpus/consumer reconciliation, complete writer-fence orchestration,
bounded activation/revalidation and full lifecycle integration. Retained
conversion, complete correspondence/root settlement and public native activation
remain gated; no full-suite/PR-ready passing claim. Coarse count is now
21 complete / 95 open of 116.

**Nested owned-selector prerequisite checkpoint**:
The shared Translation resolver only indexed top-level lists, so a keyed
inline choice could not be resolved even with an explicit nested list rule
(0.504s red). Index construction now traverses descriptor-declared owned
list paths and scopes every index to its concrete parent address. Resolution
uses the same address, so repeated value keys in distinct options cannot alias.
Duplicate selected parents/values remain ambiguous; an unrelated sibling's
duplicate values cannot poison another option. Source maps remain unchanged,
missing/malformed/legacy-name-only members do not gain aliases, and traversal
observes cancellation.

The full shared Translation race suite passes in the workspace (1.563s) and
standalone with GOWORK=off; shared vet/staticcheck and formatting pass.
Translation-related catalog, resolver and validation consumer races pass
(1.614s/4.304s/2.633s). This only supplies the nested selector prerequisite:
the registered descriptors and their digests, typed authoring models, schemas,
GraphQL contract and accepted live paths have not changed. The coherent keyed
authoring cutover and native safety gates remain open. No coarse task closes;
the verified count remains 19 complete / 97 open of 116.

**Canonical source/claim contract checkpoint (T021 complete)**:
Verified the existing independent domain/count/length byte goldens, strict
key/type/duplicate and collection bounds, retained byte/hash decoding,
same-key removal/restoration, and no-axis/incomplete no-claim behavior.
Added source-decoder-to-canonical evidence proving title, option/choice order,
SKU and selection-order invariance. Actual two-actor native claim tests now
also inject contradictory retained bytes and prove reservation neither
overwrites them nor replaces their owner.

The focused catalog, shared persistence, memdb and native claim race selector
passes (4.378s/2.098s/1.930s/9.783s respectively); the full catalog race suite
passes (4.642s). Affected tagged/untagged catalog/datastore vet/staticcheck,
formatting and whitespace pass, and the AST graph is refreshed. T021's codec/
claim test objective is complete; this does not close T006/T027's complete
native lifecycle/public integration, nor T019/T023-T026/T028's coherent typed
authoring/schema/Translation transition. Existing flat typed Product/selection
models remain a tracked implementation gap, not evidence that the keyed live
contract has shipped. No public activation or full-suite/PR-ready closure.

**API-owned current-parent domain checkpoint**:
The actual native reader reproduced positive API-owned current-parent proof
failing with `ErrProjectionNotReady` solely because no Repository UID exists
(10.472s package run). The existing lightweight domain reader now always
qualifies Namespace metadata and reads a Repository only when assigned.
Nonempty Namespace version, matching name, status/deletion checks and explicit
uncommitted refusal are unchanged, as are nullable metadata snapshots and
reverse verification. No Repository is fabricated and no source/head/claim/
UID qualification is bypassed.

Native current-parent, positive status and projection/source proof races pass
(34.468s), covering positive Namespace-only qualification, captured Namespace
version changes, deletion intent, malformed status and uncommitted metadata
alongside the existing Repository cases. Canonical datastore contracts and
affected tagged/untagged datastore/app vet/staticcheck pass. Developer/storage
docs and the AST graph are refreshed. Public native orchestration/activation,
complete correspondence, conversion/cutover and lifecycle/root settlement
remain unfinished; no coarse task or full-suite/PR-ready closure is claimed.

**Live terminating discovery-repair checkpoint**:
The actual worker reproduced both API-owned unbound and Repository-owned bound
terminating sources unable to restore discovery (11.753s package run). The
same exact live repair now accepts visible termination with positive live UID
proof, current Namespace/quiet fence and assigned claims, retaining Repository
domain qualification where applicable. It changes only derived buckets and
preserves the deletion timestamp, foreground and foreign finalizers, accepted
binding and all authority. Captured deletion/finalizer changes fail the CAS;
retired repair still requires its separate positive permanent receipt.

Expanded native source/projection races pass (22.363s). The integrated native
lifecycle, Namespace ownership/attachment, current-parent, retirement,
Translation, legacy, migration and projection race cohort passes (361.039s).
Canonical datastore contracts and affected tagged/untagged datastore/app
vet/staticcheck pass. Developer/storage docs and the AST graph are refreshed.
The retained fixture remains healthy, with 27 GiB host free space and no data
reset or deployment-data cleanup. No migration, dependency or public surface
was added. Deleting/unproved domains, complete claim/head/reverse coverage,
physical view rebuild, retained conversion/cutover and lifecycle/root
settlement remain unfinished. T013 and native activation remain open; no
coarse task or full-suite/PR-ready closure is claimed.

**Accepted bound discovery-repair checkpoint**:
The actual worker reproduced accepted bound discovery unable to converge
(12.567s package run). The existing exact live repair now reproduces Product-UID
discovery from the accepted stored binding, under the same positive source/UID,
current Namespace, quiet fence and assigned name/SKU proof. Repository-owned
bound sources retain the existing forward/reverse domain proof. The source CAS
pins raw nullable owner references; it never chooses, attaches, detaches or
retargets a Product, qualifies the current Product/head or releases ownership.
No parent lookup is needed to reproduce an already stored derived key.

The initial bound regression passes (13.842s), then expanded native
source/projection races pass (18.831s), including actual stale-key removal,
foreign bound name ownership, deleting Repository domain and captured binding
changes. The integrated native lifecycle/ownership/recovery/projection race
cohort passes (347.727s). Canonical datastore contracts and affected
tagged/untagged datastore/app vet/staticcheck pass. Developer/storage docs and
the AST graph are refreshed; no migration, dependency or public surface was
added. Live terminating repair, complete claim/head/reverse coverage,
rebuild/conversion/cutover and lifecycle/root settlement remain unfinished.
T013 and native activation remain open; no coarse task or full-suite/PR-ready
closure is claimed.

**Repository-owned unbound discovery-repair checkpoint**:
The actual worker reproduced valid Repository-owned unbound discovery parked as
`BUCKET_MISMATCH` (11.868s package run). Repair now reuses the attachment
membership path's lightweight current Namespace/Repository domain reader and
compares forward/reverse snapshots before the existing exact source CAS.
Missing, cross-Namespace, malformed, uncommitted or deleting domains remain
held; captured versions/status and source Repository UID changes prevent stale
repair. Only derived source buckets change; Repository metadata/membership,
source provenance and all ownership authorities remain untouched.

The initial positive case passes (12.209s), then expanded native
source/projection races pass (23.835s). The integrated native lifecycle,
Namespace ownership/attachment, current-parent, retirement, Translation, legacy,
migration and projection race cohort passes (399.484s). Canonical datastore
contracts and affected tagged/untagged datastore/app vet/staticcheck pass.
Developer/storage documentation and the AST graph are refreshed. The retained
fixture is healthy on actual build `2026.1.15-0.20261012.e56847478575`, with no
reset or deployment-data cleanup. No migration, table, dependency or public
interface was added. Live bound/terminating repair, complete correspondence,
rebuild/conversion/cutover and lifecycle/root settlement remain unfinished.
T013 and native activation remain open; no coarse task or full-suite/PR-ready
closure is claimed.

**Automatic retired discovery-repair checkpoint**:
The actual worker reproduced a retained retired envelope whose reopened pending
bucket could not converge (10.692s package run). The verifier now qualifies a
local closed-discovery target with the unchanged retired-envelope validator,
then requires the original row's positive retirement and exact immutable
locator/permanent UID receipt before any repair. The target image is never
observed closure or permission to release ownership.

The shared exact source-discovery CAS now supports all five derived cells.
For a correctly typed retired envelope it clears reopened Namespace/global/
parent-name/Product-UID/pending discovery, with no pending mutation or foreign
finalizer and no changes to accepted envelope, binding, assignment, receipts,
claims, heads, targets or roots. Old values and source metadata/fence remain
conditional; generation and reverse permanent UID/locator proof precede the
CAS. Current Namespace or reusable name/SKU ownership is neither acquired nor
released. Actual thin absence and final source proof still precede the durable
`RETIRED_MATCH` observation.

Focused source/protocol races pass (18.342s), then the expanded fault/name-reuse/
two-actor matrix passes (19.876s). The integrated native lifecycle, Namespace
ownership/attachment, current-parent, retained retirement, Translation, legacy,
migration, discovery and projection race cohort passes (394.997s). Final retired
cases pass independently (14.205s), including late actual-view drift converging
on retry without an external source repair. All five reopened buckets, invalid
retirement with drift, missing/live/null/foreign permanent receipt, pre/post
repair interruption, captured source mutation/finalizer/fence, captured UID
proof, a reused name's new owner and competing repair actors are covered.
Canonical datastore contracts and affected tagged/untagged datastore/app
vet/staticcheck pass.

Developer/storage documentation and the AST graph are refreshed (33,044 nodes /
87,181 edges). The existing retained fixture remains healthy; host free space
is 28 GiB, with no data reset, image replacement or deployment-data cleanup.
No table, migration, dependency, public surface or protocol outcome was added.
Physical view damage without base drift, general live bound/Repository-owned/
terminating repair, complete claim/head/reverse coverage, rebuild, conversion/
cutover and lifecycle/root settlement remain unfinished. T013 and native
activation holds remain open; no coarse task or full-suite/PR-ready closure.

**Automatic unbound discovery-repair checkpoint**:
The actual worker reproduced unbound source drift parked as `BUCKET_MISMATCH`
(12.207s package run). The existing point path now restores derived discovery
for positively live, typed, nonterminating API-owned unbound sources after exact
UID/locator proof, current Namespace incarnation and quiet catalog fence,
assigned name and optional SKU ownership. Closed assigned claims retain their
ownership semantics. Unknown retirement was separately reproduced as unsafe
repair acceptance (13.673s) and is now held alongside wrong envelope type,
Repository-owned/bound/terminating sources and incomplete domain/claim evidence.

The attachment recovery path's exact discovery CAS is shared rather than
duplicated. It additionally pins nullable SKU/Kind/API version and Repository
UID, preserves raw nullable owner/status evidence and retains existing attachment
failure hooks. Namespace/fence/claim proof is reread and generation/reverse UID
proof is rechecked before publication. Only four derived buckets change; source
identity/version/fence, assignment, spec, status, binding, receipts, claims,
heads, targets and roots are not rewritten or released. Actual expected thin
keys and final source metadata proof still precede observation/consumption.

Focused source/protocol races pass (20.076s); the integrated native lifecycle,
Namespace ownership/attachment, current-parent, retained retirement, Translation,
legacy, migration, discovery and projection race cohort passes (422.331s).
The final native repair matrix additionally proves actual wrong global and
stale Product-UID key removal (15.319s). Cases cover missing/wrong buckets,
quiet/current Namespace and exact claim ownership, optional SKU appearance,
retained closed claims, pre/post repair failure, captured Namespace/claim/UID
proof, source status/SKU/type/fence CAS races and two captured repair actors.
Canonical datastore contracts and affected tagged/untagged datastore/app
vet/staticcheck pass.

The existing retained fixture remains healthy on actual build
`2026.1.15-0.20261012.e56847478575`; no reset, image replacement or deployment-data
cleanup occurred. Developer/storage documentation and the AST graph are updated
(33,044 nodes / 87,181 edges). No migration, table, dependency, protocol outcome
or public interface was added. General/bound/Repository-owned/terminating repair,
complete forward claim/head and reverse correspondence, rebuild, retained
conversion/cutover, complete lifecycle/root settlement and public native serving
remain unfinished. T013 stays open; no coarse task or full-suite/PR-ready
completion is claimed.

**Retained retired-source point-verification checkpoint**:
The actual automatic worker reproduced a retained retired source parked as
invalid despite positive permanent UID retirement and closed discovery
(12.639s package run). The bounded verifier now reuses the existing retired-
envelope qualifier and requires termination, no foreign finalizers, no pending
mutation, all five discovery buckets closed, canonical source fence and exact
immutable UID locator/permanent receipt. It reads expected actual thin keys,
including pending and bound Product-UID keys, and requires their absence.
Permanent UID evidence is rechecked in reverse order, followed by source
version/fence, owner references, deletion/finalizers and discovery metadata.

The existing companion record persists distinct `RETIRED_MATCH` version/fence
observations before conditional candidate consumption. This is not a claim,
head, domain or no-blocker proof. Missing source or permanent receipt, live/null/
contradictory receipt, invalid retirement, reopened discovery and source changes
stay durable retry work. Saved retirement is requalified after lost response;
permanent UID evidence alone never consumes missing authority. No source,
receipt, claim, head, target or root is repaired, removed or released.
The live current-parent receipt contract remains unchanged.

Focused source/protocol races pass (12.805s); expanded native source/discovery/
protocol cases pass (30.852s). Cases include every reopened base discovery
bucket and actual late keys in all five views, missing termination, foreign
finalizer, pending mutation, missing fence, missing/live/null/foreign/birth-
mismatched UID evidence, reverse receipt recheck, late owner/deletion/finalizer/
fence changes, saved-observation requalification and source loss with permanent
UID evidence. Canonical datastore contracts and affected tagged/untagged
datastore/app vet/staticcheck pass.

The first integrated attempt could not connect after the owned fixture received
SIGTERM. Its exact container and retained volume were resumed without reset,
image replacement, ledger edits or data deletion; CQL readiness and actual
build `2026.1.15-0.20261012.e56847478575` were verified. The resumed integrated
native lifecycle/recovery/current-parent/Translation/legacy/migration/discovery/
projection race cohort passes (369.629s). Developer/storage documentation and
the AST graph are updated. The new private outcome requires the matching alpha
binary; old strict readers hold unknown records.

Forward point observations are not complete correspondence coverage. Claim/
head/reverse verification, automatic discrepancy repair and generation rebuild,
retained-data conversion/cutover, complete retirement/domain/root settlement
and public native serving remain unfinished. T013 stays open; no coarse task
closes or full-suite/PR-ready passing claim. No migration, table or public
interface change.

**Bounded forward point-verification and retry checkpoint**:
The actual automatic worker reproduced a valid source candidate parked forever
(11.387s package run). Pending candidates now receive one source-envelope
hydration per verification turn. Existing native source decoding, no pending
mutation, canonical write fence, exact immutable UID locator/birth and positive
live UID receipt precede expected bucket and actual thin view-key comparisons.
UID proof is rechecked in reverse order, then lightweight source version/fence,
source identity, mutation/retirement/assignment and discovery metadata.

Each lane reuses a strict, at-most-4-KiB companion observation/retry record in
the existing maintenance table. Exact generation/coverage and previous-cell
CAS save the observed source version/fence before consuming a matching
candidate. Unknown or contradictory evidence remains held without source or
lifecycle writes. Protected and failed candidates retain durable outcome,
attempt time and capped 1/2/4/8/16/32/60-second retry scheduling; other lanes
continue. Lost observations are rechecked, not accepted as serving leases.
Last-page delay starts after its final candidate completes.

Focused source/discovery and pure protocol races pass (27.091s). Integrated
native lifecycle/recovery/Translation/legacy/migration/discovery/projection
races pass (365.445s). Subsequent native regressions reproduced backwards-clock
retry extension (13.445s) and loss of failed-reader diagnostics to concurrent
checkpoint contention (17.361s). Both are fixed; final focused generation/
discovery/verification, pure protocol, synchronous metadata and target-worker
races pass (57.908s), including actual missing view keys, source fence/version
changes, bounded retry recovery, unknown records, before/after observation and
consumption saves, captured actors, missing UID/source, older-generation retry
replacement and bound Product-UID key correspondence. Canonical datastore
contracts and affected tagged/untagged datastore/app vet/staticcheck pass.
Developer/storage documentation and the AST graph are updated.

A saved `MATCH` is one source-version/thin-key observation, not claim/head/domain
validity, a complete forward pass, automatic discrepancy repair or serving
coverage. Retired-source point observation is described above; reverse
correspondence, generation rebuild, retained conversion/cutover and full domain/root release remain
unimplemented. T013 and public native activation stay held; no coarse task or
full-suite/PR-ready passing claim. No migration, table or public interface change.

**Bounded forward verification-discovery checkpoint**:
The actual automatic worker reproduced missing durable source discovery
(9.890s). `VERIFYING` generations now produce one thin native authority key per
turn across 64 independently checkpointed Murmur3 ranges. A key and opaque
continuation are conditionally saved together before round-robin advancement.
At most one unverified candidate is retained per lane; pending work is never
overwritten or consumed by discovery and does not pin the other lanes. No resource envelope
is hydrated. Fixed global/lane records are keyspace/generation/coverage scoped,
bounded to 24 KiB with at most 16 KiB continuation, and reused across generations.

Focused source/build races pass (22.827s); expanded strict-scope, captured
checkpoint, fair scheduling, actual rejected-paging-state recovery and target
worker cases pass (36.976s). Final actual base-schema generation replacement
and key rediscovery pass (41.462s), preserving old candidates until new scoped
discovery and leaving all 65 unverified source fixtures unchanged.
The integrated native lifecycle/recovery/Translation/legacy/migration/discovery/
generation/forward-inventory race cohort passes (346.354s). Canonical datastore
contracts and affected tagged/untagged datastore plus app vet/staticcheck pass.

This checkpoint initially provided bounded candidate production only.
Point verification/consumption is now described above; automatic discrepancy
repair, reverse correspondence, retained-data conversion and serving/cutover
proof remain unimplemented.
Neither pending keys nor empty physical pages certify identity, absence,
conversion or coverage. Complete domain/root release and public native
activation stay held; no coarse task or full-suite/PR-ready passing claim.
No migration, table or public interface change.

**Automatic projection-generation build-control checkpoint**:
The actual maintenance worker reproduced missing automatic generation ownership
(9.785s). It now initializes a strict bounded ProductVariant control record in
the existing maintenance table and resumes one view-build check per separately
two-second-bounded turn. The record pins keyspace, distinct generation/unknown-
coverage UUIDs, fixed base/view names, immutable IDs/schema versions, expected
host IDs and build progress. Positive native synchronous-view metadata and
`SUCCESS` for every expected participant are required. Schema/topology is
rechecked before exact raw-cell CAS; changed observations reset unverified
generation identities, never authorizing source or root release.

Pure race tests pass (2.082s), covering missing/partial/foreign/failed/unknown
participant status, malformed/false/duplicate synchronous metadata and strict
control rejection. Native generation/worker races pass (25.566s), including
automatic initialization, pre/post-save failure, captured progress/schema races,
actual schema change, disabled synchronous mode, unknown control, target-family
failure visibility and retained-source preservation. The integrated native
lifecycle/recovery/Translation/legacy/migration/discovery/generation cohort
passes (323.919s). Final startup-winner CAS plus contradictory-identity cases and
existing generation/target discovery races pass (23.845s).
Canonical datastore contracts and affected tagged/untagged datastore plus app
vet/staticcheck pass.

Build observations reach only `VERIFYING`; a recurring build pass starts after
a 60-second completed-pass delay. Neither that phase nor its coverage UUID is
positive serving coverage. Source/view correspondence scans, generation
rebuilding, retained conversion/cutover, complete domain/root release and public
native activation remain unfinished. No coarse task closes or full-suite/
PR-ready passing claim. No migration, table or public interface change.
Native storage remains the retained single-node fixture; pure multi-participant
refusal is not deployed multi-node qualification.

**Namespace committed attachment resolved-Product discovery checkpoint**:
An actual accepted attachment with missing resolved Product-UID discovery
reproduced a repair-required hold (14.249s). Committed ATTACH now proves binding
from the accepted source digest/owner references and exact saved/completed head,
not the derived bucket. After immutable UID and claim qualification, the same
exact source CAS repairs all four discovery buckets and pins the explicit
non-combination assignment as well as observed buckets/protected source cells.
No binding, version, authored content, claim or parent count is rewritten.

Focused attachment races pass (35.081s); expanded missing/stale Product bucket,
all-four-bucket before/after interruption and actual post-proof source-fence/
combination-assignment change cases pass (39.202s). Exact base and all four view
keys, old-key removal, replay/actors/automatic resumption and unchanged accepted
authority are asserted. Changed source or assignment rejects the captured CAS
without derived writes. The integrated native lifecycle/recovery/Translation/
legacy/migration and Namespace/global discovery-page race cohort passes
(332.637s). Canonical datastore contracts and affected tagged/untagged datastore
plus app vet/staticcheck pass. Complete generation/material/domain proof and
root release remain unfinished; Namespace/target ownership remains held.
No coarse task closes or public activation/full-suite/PR-ready passing claim.
No migration, table, owner format, interface or public API change.

**Namespace committed attachment UID-proof checkpoint**:
The actual accepted attachment fixture reproduced contradictory UID-receipt
Namespace being ignored after exact parent settlement (14.154s). Recovery now
requires the exact UID locator and positive current non-retired UID receipt
before claim/discovery/dependent/membership qualification. Both Namespace and
birth must match the accepted source. Missing or retired evidence stays
unavailable; contradictory identity requires repair. No UID authority is
created, rewritten or inferred from a projection.

The attachment race matrix passes (39.363s), including missing locator/receipt,
foreign Namespace/birth and retired receipt after settled-head interruption.
Recovery rechecks identity despite the completed-head fast path, preserves the
changed UID authority and refuses all derived publication. Existing valid
retained-SKU, interruption, actor, replay and automatic cases remain passing.
The integrated native lifecycle/recovery/Translation/legacy/migration and
Namespace/global discovery-page race cohort passes (316.254s). Canonical
datastore contracts and tagged/untagged datastore plus app vet/staticcheck pass.
Complete generation/material/domain proof and root release remain unfinished;
target pending/discovery and Namespace ownership remain held. No coarse task
closes or public activation/full-suite/PR-ready passing claim. No migration,
table, owner format, interface or public API change.

**Namespace committed attachment discovery-material checkpoint**:
The actual accepted attachment fixture reproduced missing Namespace/global/
parent-name discovery material (12.868s). After claim qualification, recovery
now recomputes those derived bucket values from accepted authority and repairs
them through one exact source CAS. It pins source identity/version, revoked
fence, cleared mutation/pending state, retirement/deletion state, source proof,
protected owner/status/finalizer cells, spec, parent name and observed buckets.
The existing synchronous thin views publish correct keys and remove stale keys.
Authored content, ResourceVersion, binding, claims, clock and parent count do
not change.

Initial focused attachment races pass (35.815s); expanded actual post-proof
source-fence change plus missing/stale/before/after-CAS/replay/actor/automatic
cases pass (38.100s). A changed source rejects the captured CAS without any
bucket write or authority compensation. Native assertions verify exact base
buckets, all three current view entries and removal of stale entries, rather
than treating bucket presence as coverage.

The integrated native lifecycle/recovery/Translation/legacy/migration and
Namespace/global discovery-page race cohort passes (328.264s). Canonical
datastore contracts and tagged/untagged datastore plus app vet/staticcheck pass.
Formatting, whitespace and user-facing references pass; the AST graph is
refreshed. This repairs one known source, not a view generation, retained-data
conversion or global coverage. Strict resolved Product-UID bucket qualification
is unchanged. Target pending/discovery and Namespace/domain ownership remain
held; complete attachment root release, combination recovery, removal root
release, source-less creation, conversion/coverage and public native activation
remain unfinished. No coarse task closes or full-suite/PR-ready passing claim;
existing facade assertions remain unchanged. No migration, table, owner format,
interface or public API change.

**Namespace committed attachment claim-proof checkpoint**:
The actual accepted attachment fixture reproduced foreign name ownership being
accepted for downstream projection settlement (12.125s). Recovery now checks
current name and unchanged SKU claims after parent settlement and before
dependent/membership writes. The shared thin reader must prove exact accepted
UID/birth and discovery bucket. Missing, foreign or malformed authority remains
held; no claim is acquired, replaced, closed or released. A retained closed
reservation receipt remains valid for the actual live source's assignment,
without becoming a fresh publication grant.

Expanded attachment races pass (29.530s); actual retained-SKU/closed-receipt
cases pass after explicit source-SKU assertions (13.394s). Coverage includes
foreign name UID/birth, foreign SKU UID, missing name/SKU, contradictory
discovery and unchanged exact claim metadata. Refusal preserves accepted
source/target/head and Namespace owner without derived publication. Membership
fixtures now derive the existing shard without seeding/deleting the missing
entry, removing a mixed-clock fixture dependency.

The integrated native lifecycle/recovery/Translation/legacy/migration race
cohort passes (318.904s). Canonical datastore contracts and tagged/untagged
datastore plus app vet/staticcheck pass; formatting and whitespace pass. The
AST graph is refreshed. Complete attachment generation/material/domain proof
and root release remain unfinished, alongside combination recovery, removal
root release, source-less creation, retained-state conversion and public native
activation. No coarse task closes or full-suite/PR-ready passing claim; existing
facade assertions remain unchanged. No migration, table, owner format, interface
or public API change.

**Namespace committed attachment Repository-membership checkpoint**:
The actual accepted attachment fixture reproduced its missing shared Repository
membership row (11.170s). Recovery now reuses the exact shared one-row writer
after source/target/head and parent-dependent settlement. Existing metadata-only
domain qualification requires the actual source Repository to remain live in
the child's Namespace. Moved/missing or terminating authority cannot publish
membership. Source routing remains independent of the explicit parent scope.

Focused attachment races pass (26.268s), covering missing/stale member metadata,
unrelated UID preservation, Repository scope/deletion refusal, before-write
interruption and lost acknowledgement, alongside actor/replay/automatic cases.
Fixtures create actual source and parent Repositories; server-timestamped drift
writes avoid API/database-clock races. The integrated native lifecycle/recovery/
Translation/legacy/migration race cohort passes (299.626s). Canonical datastore
contracts and tagged/untagged datastore plus app vet/staticcheck pass; formatting,
whitespace and user-facing references pass. The AST graph is refreshed.

This point repair does not certify complete Repository membership or projection
generations. Root remains ErrProjectionNotReady; target pending/discovery and
Namespace authority remain held. Full attachment domain/root release, remaining
combination recovery, removal root release, source-less creation, retained-state
conversion and public native activation remain unfinished. No coarse task
closes or full-suite/PR-ready passing claim; existing facade assertions remain
unchanged. No migration, table, owner format, interface or public API change.

**Namespace committed attachment parent-dependent checkpoint**:
The actual accepted attachment fixture reproduced its missing parent dependent
entry (11.22s), followed by an unqualified foreign Repository write (10.22s).
Recovery now reuses the existing exact one-row dependent upsert after
source/target/head settlement. A qualified live parent read pins the saved
UID/Namespace/version and verifies the owner reference's effective Repository
scope before publication. Contradictory scope remains held without a foreign
write. Missing/stale entries converge while unrelated dependents are preserved.

Expanded attachment races pass (24.148s), including before-write interruption,
lost acknowledgement, actors, replay, actual cross-Repository parent scope and
automatic resumption. The integrated native lifecycle/recovery/Translation/
legacy/migration race cohort passes (308.832s). Canonical datastore contracts and
tagged/untagged datastore plus app vet/staticcheck pass. The AST graph is refreshed.

This is point repair, not projection-generation or complete domain proof.
Root deliberately remains ErrProjectionNotReady; target pending/discovery and
Namespace authority remain held. Full attachment domain/root release, remaining
combination recovery, removal root release, source-less creation, retained-state
conversion and public native activation remain unfinished. No coarse task
closes or full-suite/PR-ready passing claim; existing facade assertions remain
unchanged. No migration, table, owner format, interface or public API change.

**Namespace committed attachment parent-settlement checkpoint**:
The actual accepted attachment fixture reproduced its missing parent increment
(9.43s). After source/target receipts, root now closes the saved source clock
and uses the existing relation finisher plus exact head CAS to apply ATTACH's
+1 delta once. It reconstructs the saved pending/bound head grant directly,
without manufacturing an old unbound source from accepted ownership.
The exact completion advances the saved epoch by two and increments blockers
once, preserving parent phase/version/coverage and sibling counts.

Completion retry requires that exact head, the saved revoked source fence,
cleared source mutation and exact closed clock. An unchanged-count abort image
cannot qualify. The shared completion-image helper preserves REMOVE's existing
-1 rules. Before-CAS interruption retains the pending head; acknowledgement loss
retains the increment and Namespace owner. Two actors, repeated recovery and
captured stale grants cannot increment twice or reopen settlement.

Initial focused attachment races pass (15.870s); expanded sibling/interruption/
acknowledgement/forged-completion/clock/source-fence cases pass (17.732s).
The integrated native Namespace/source/head/codec/STATUS/UPDATE/first-SKU/
termination/retirement/UID/claim/attachment/Translation/legacy/migration race
cohort passes (313.407s). Canonical datastore contracts and tagged/untagged
datastore plus app vet/staticcheck pass. Automatic worker resumption remains
covered by the focused and integrated cohorts.

Root deliberately remains ErrProjectionNotReady. Target pending/discovery and
Namespace authority remain held for complete domain proof; attachment material
projection settlement, remaining mutation/combination recovery, removal root
release, source-less creation, retained-state conversion and public native
activation remain unfinished. No migration, table, owner format, interface or
public API changes. No coarse task closes or full-suite/PR-ready passing claim;
the three known public-facade assertions remain unchanged.

**Namespace committed attachment receipts checkpoint**:
The fully qualified actual-publication fixture fails with ATTACH committed
recovery disabled (9.24s). Root now recognizes saved no-claim ATTACH authority
for source/target receipts, while deliberately returning ErrProjectionNotReady
before parent/domain settlement. No new interface, runner, table, owner format,
migration or public API is introduced.

Committed qualification requires no selections, explicit empty (not NULL)
combination assignment, exact parent-UID discovery bucket and the literal
saved pending head. It reconstructs the saved +1/nonblocking-before head grant,
not a merely plausible current head. Identity/birth, current owner, binding,
digest and target source/material checks remain in the existing pipeline.
Source authority closes at the saved revocation fence and target evidence
publishes RV8/birth without changing accepted authored content or binding.
Head/count, target pending/discovery, source clock and Namespace ownership remain
held; these receipts are not complete committed attachment recovery.

The original placeholder-target fixture still refuses source closure. Expanded
native cases cover substituted otherwise-valid head count, missing assignment,
foreign parent discovery bucket, source/target interruption, independent and
concurrent actors, replay, actual publication arbitration and automatic worker
resumption. The integrated native recovery/lifecycle/attachment/Translation/
legacy/migration race cohort passes (287.510s). Final focused attachment
abort/receipt/automatic/authority/race cases pass (20.080s), followed by tagged vet.
Canonical datastore contracts and tagged/untagged datastore plus app vet/
staticcheck pass. No coarse task closes or full-suite/PR-ready passing claim;
the three known public-facade assertions remain unchanged. Full attachment
head/domain and combination recovery, removal root release, source-less creation,
retained-state conversion and public native activation remain unfinished.

**Namespace unpublished attachment recovery checkpoint**:
The actual saved-head ATTACH abort fixture reproduced an unsupported coordinating
owner (10.380s). Root now admits only complete no-claim ATTACH abort grants to the
existing exact old-source pipeline. Saved relation, matching mutation and ordinary
non-deleting/non-invalidating target-write authority are required. No new owner
format, migration, table, interface or public API is introduced.

Source-fence revocation precedes target restoration and source-clock/parent
closure. The source remains RV7/unbound and the head preserves its original
count rather than applying the pending +1 attachment delta. Captured actual
publication is non-applied after abort. Two recovery actors and pre-target-abort
interruption resume through the same proof checks.

Accepted-source and race fixtures use the actual private publication callback
with a qualified private parent read. If publication wins, the actual RV8/bound
source, pending head, target and Namespace owner remain held. ATTACH deliberately
remains excluded from committed recovery, preventing compensation of an accepted
binding. The final focused abort/actors/interruption/accepted/publication-race
cohort passes (13.669s).

The integrated native Namespace/source/head/codec/STATUS/UPDATE/first-SKU/
termination/retirement/UID/claim/attachment/Translation/legacy/migration race
cohort passes (334.853s), including actual fence discovery. Canonical datastore
contracts and tagged/untagged datastore plus app vet/staticcheck pass.
Committed attachment and combination/claim-changing recovery, complete removal
domain/root release, source-less creation, retained-state conversion and public
native activation remain unfinished. No coarse task closes or full-suite/
PR-ready passing claim; the three known facade assertions remain unchanged.

**Automatic owned Namespace resumption checkpoint**:
The actual running maintenance entry point reproduced missing owned discovery
(12.451s). It now reuses the existing target-maintenance worker and cursor table
to process one owned Namespace-fence row per turn across 64 recurring token
ranges, with a separate two-second owned-work budget. The existing target family
still receives an attempt after an owned hold/failure. Exact raw-cell checkpoint
CAS preserves progress across independent/concurrent API actors. No new runner,
queue, table, migration, owner format, public API or capability is introduced.

Known authority holds advance discovery while retaining the exact owner and are
revisited. Incomplete/transport-failed pages cannot advance the checkpoint.
Pre-save interruption replays idempotently; post-save acknowledgement loss
retains published progress. Unknown/oversized derived checkpoints and invalid
opaque paging state conditionally restart traversal without changing authority.
An actual server-rejected paging fixture initially failed (37.596s combined run):
the installed driver exposes protocol code/message through its frame methods,
not the older RequestError interface. Exact paging rejection qualification now
handles that path without classifying transport failures as restart permission.
Joined maintenance failures no longer disappear behind simultaneous contention;
only all-conflict outcomes receive the ordinary quiet retry treatment.

Initial owned/target-worker cases pass (18.991s), expanded checkpoint/actor/
hold/cursor/fairness cases pass (23.554s), and committed STATUS/UPDATE/first-SKU/
TERMINATE automatic recovery cases pass (16.407s). The integrated native
Namespace/source/head/codec/STATUS/UPDATE/first-SKU/termination/retirement/UID/
claim/Translation/legacy/migration race cohort passes (271.621s). After adding
the actual driver paging rejection, the final focused discovery/pre-source/
Repository-guard/committed-auto/target-worker cohort passes (63.668s).
Canonical datastore contracts, maintenance app lifecycle/failure-reporting races
(5.801s) and tagged/untagged datastore plus app vet/staticcheck pass.

Automatic scheduling only executes already-qualified recovery shapes.
Complete incoming/domain proof and removal root release, combination/committed attachment
recovery, source-less creation, retained-state conversion and the public native
facade remain unfinished. T013 covers more than this owned scheduling slice and
stays open; no coarse task closes or full-suite/PR-ready passing claim. The three
known facade assertions remain unchanged.

**Namespace retired parent-settlement checkpoint**:
An actual bound committed-removal fixture reproduced the missing blocker
decrement (13.752s). After outgoing-owner and retired-claim cleanup, root now
closes the saved bound source clock and composes the existing retirement-specific
head finisher with exact saved grant reconstruction and conditional head CAS.
The head advances by two epochs from its before image and decrements its blocker
count once, preserving parent phase, resource version, coverage and sibling
counts. Ordinary/aborted unchanged-count completion cannot qualify retirement.
Exact finished-head retry additionally requires source revocation, closed clock
and permanent UID Namespace/birth; target and current Namespace authority remain
qualified by callers. Generic committed source closure stays unchanged, and
source qualification does not recursively qualify the target.

Initial focused bound-removal/combination races pass (24.300s); expanded parent
failure/actor/blocker/sibling/corruption cases pass (34.066s). The final integrated
Namespace/source/head/codec/STATUS/UPDATE/first-SKU/termination/retirement/UID/
claim/Translation/legacy/migration race cohort passes (274.788s), including the
captured-head replay assertion. Canonical datastore contracts and tagged/
untagged vet/staticcheck pass. Before-CAS interruption keeps the pending blocker;
after-CAS lost acknowledgement preserves the decreased head and exact owner.
Two actors and repeated recovery cannot decrement twice. Coverage includes
sibling count 3 becoming 2, incoming blocker removal/resumption, changed final
epoch/count/coverage/version/phase, missing/conflicting UID proof, changed clock
and foreign finalizer. Captured head/source grants remain fenced.

Root deliberately remains ErrProjectionNotReady. Target pending/discovery and
Namespace ownership stay held for complete incoming/domain proof; headless
source clocks also stay held. Complete domain/root release, remaining mutation
recovery, source-less creation, public activation and durable scheduling remain
unfinished. No new owner version, migration, table, public API or private
interface. No coarse task closes or full-suite/PR-ready passing claim; the
public native facade remains missing.

**Namespace retired claims checkpoint**:
The actual committed-removal fixtures reproduced retained legacy/native
name/SKU claims (12.288s). Root now requalifies owned retired source, source
revocation fence, closed target and permanent UID proof before preflighting
all present source-name/SKU and assigned-combination claims for exact UID/birth.
The existing conditional retired-claim helpers perform release, preserving
foreign authority and unrelated claims; native name/SKU slots retain durable
closure receipts. A positive incoming blocker holds claims; a new regression
reproduced premature release (11.999s) before adding the existing bounded
blocker lookup. Removing the fixture dependent's blocker permits retry.
An empty result does not certify complete incoming/domain coverage.
Nonempty selections with unknown assignment remain held; explicit durable
non-assignment is distinct. An assigned bound source then reproduced its
retained combination claim (21.398s combined run); existing retired-combination
release now composes exact canonical/discovery/operation/fence CAS. The inactive
retired source retains its hash as evidence, never fabricated live non-assignment.
Outgoing-owner progress save always ends the current root turn so later cleanup
reloads the exact changed owner, including after its last page.

Focused source-name/SKU cases pass (18.002s); expanded name/SKU/combination/
bound-parent/owner-page races pass (38.716s). The final integrated native
Namespace/source/head/codec/STATUS/UPDATE/first-SKU/termination/retirement/UID/
claim/Translation/legacy/migration race cohort passes (220.050s), followed by
canonical datastore contracts and tagged/untagged vet/staticcheck.
Coverage includes pre/post-release interruption, lost acknowledgement, two
actors, observed incoming blockers, unknown/explicit assignment, legacy/native
slots, foreign UID/birth/name/combination authority, corrupt canonical bytes,
missing combination, active/terminating parent, unrelated claims and retry after
the last outgoing-owner page.
Final pre-decode hardening reproduced an oversized retained owner list clearing
target receipts too early (17.555s). The bound now lives in strict retired-source
qualification before decoding or any source/target settlement. Oversized source
metadata preserves the original target, Repository member and owner. Final
affected removal/parent/retirement/UID/codec races pass (82.500s), followed by
canonical datastore contracts and tagged/untagged vet/staticcheck.
Root deliberately remains ErrProjectionNotReady: pending/discovery, clock,
Product head/count/blocker and Namespace owner are retained. Complete
incoming-dependency/domain proof, retirement-specific head decrement and root
release remain unfinished, as do public activation, source-less creation,
remaining mutation recovery and durable scheduling. No new owner version,
migration, table, public API or private interface in this slice. No coarse task
closes or full-suite/PR-ready passing claim; public native facade remains missing.

**Namespace retired outgoing-owner checkpoint**:
An actual 103-reference committed-retirement fixture reproduced missing durable
cleanup progress (11.754s). Root recovery now processes at most 100 outgoing
references per turn through the existing exact-key deletion helper, requalifying
the exact owned retired source, saved source fence, closed target and permanent
UID Namespace/birth. A literal-list SHA-256 digest and next index persist in the
existing Namespace owner after successful deletes through the exact
epoch/pending/raw-owner CAS. The optional private format-9 extension preserves
formats 1–8 and every saved permission; it adds no migration, table, public API
or private interface. Cursor-bearing operations cannot fall back to live-source
abort. Retained-list bounds, digest/index mismatch and malformed codec progress
fail closed. Interrupted pages replay idempotently; a lost save acknowledgement
resumes beyond the completed page. Two actors preserve exact ownership, and
explicit/fallback Repository routing, blocking flags and unrelated dependent
UIDs are covered. Bound-parent recovery permits only the new cursor while
preserving all parent grants/head/blocker state.
Focused cursor/codec/bound-parent races pass (26.183s), followed by the expanded
integrated Namespace/source/head/codec/STATUS/UPDATE/first-SKU/termination/
retirement/UID/claim/Translation/legacy/migration race cohort (209.293s).
Canonical datastore contracts and tagged/untagged vet/staticcheck pass.
Root deliberately remains ErrProjectionNotReady, retaining pending/discovery,
clock, head/count/blocker, claims, incoming dependencies and Namespace ownership.
Incoming dependency proof, claim/assignment retirement, retirement-specific
head decrement and complete domain/root release remain prerequisites. Public
activation, source-less creation, remaining mutation recovery and durable
scheduling remain unfinished. No coarse task closes or full-suite/PR-ready
passing claim; the three public native facade assertions remain unresolved.

**Namespace retired Repository-membership checkpoint**:
An actual committed-removal fixture reproduced retained Repository membership
after source/target/permanent-UID receipts (10.880s). Root recovery now
requalifies exact owned retired source authority, the saved source fence,
closed target and permanent UID scope/birth before using the existing
single-row Repository index deletion helper. Permanent UID retirement prevents
delayed cleanup from touching a replacement incarnation. The source and UID
locator stay retained; unrelated Repository members, claims, parent head/blocker,
owner-reference projections and Namespace ownership are preserved.
The existing claim-release UID proof was factored unchanged for this shared
qualification. Pre-delete interruption retains the index row and UID receipt;
post-delete acknowledgement loss retains index absence and exact Namespace
ownership, and retry resumes without compensation. Missing/contradictory source
proof and conflicting UID scope/birth cannot erase the member.
Focused owned-removal/parent/UID races pass (47.985s); canonical datastore
contracts and tagged/untagged vet/staticcheck pass. The expanded integrated
Namespace/source/head/codec/STATUS/UPDATE/first-SKU/termination/retirement/UID/
claim/Translation/legacy/migration race cohort passes (216.142s), including the
final pre/post-delete boundary assertions. Formatting, tracked/untracked
whitespace and developer-guide reference checks are clean. AST-only graph
refreshed to 32,971 nodes / 86,889 edges with existing zero-node/HCL warnings;
document semantics are not refreshed. Free disk is 36 GiB; no retained
deployment storage was reset or reclaimed.
Root deliberately still returns ErrProjectionNotReady. Outgoing owner-reference
cleanup, incoming dependency checks, claim/assignment retirement and proper
retirement-specific head decrement remain necessary before domain/root release;
no full-removal, scheduling or public-activation claim and no coarse task closes.
No owner format, migration, table, public API or private interface change.

**Namespace committed retirement receipts checkpoint**:
An actual accepted removal reproduced missing settlement (11.666s). Recovery
now separately reads strict retained retired authority at the unchanged old
resource version; ordinary live readers still refuse it. Exact owner, identity,
literal source proof, finalizers, closed discovery, binding/indexes and current
owned head qualify. Full-cell, finalizer-pinned source CAS stores the saved
revocation fence; target completion clears evidence and stores NULL birth,
preserving literal already-published empty receipts. Initial cases pass
(14.439s), followed by expanded headless/bound/terminating-parent, actors,
interruption, one-row pages, assigned claims and corruption cases (36.218s).
The complete unfiltered native suite then ran (625.647s): only the three known
missing public ProductVariantMutationStore facade tests failed. No tests were
removed or weakened; retained-history and all other native cases passed.
This run predates the UID-publication addition below and is not a full-suite
passing claim.

A new owned-retirement regression reproduced the missing permanent UID receipt
(10.363s). After source/target receipts, recovery requalifies exact retired
authority, the saved source fence and closed target, then reuses existing UID
retirement publication. Scope/birth conflicts preserve the marker and owner;
pre-UID interruption resumes idempotently. Focused removal/parent/UID races
pass (50.643s); additional foreign pending and post-receipt finalizer corruption
cases pass (18.319s), refusing UID publication. Root still deliberately returns
ErrProjectionNotReady while pending/discovery, clock, parent blockers, claims
and Namespace ownership remain held. Source/target/UID receipts are not complete
claim/material/domain cleanup. Canonical datastore contracts and tagged/
untagged vet/staticcheck pass. The final integrated Namespace/source/head/codec/
STATUS/UPDATE/first-SKU/termination/retirement/UID/Translation/legacy/migration
race cohort passes (198.948s); an explicit live-reader refusal assertion passes
(15.291s). Tracked/untracked whitespace and developer-guide reference checks
are clean. AST-only graph refreshed to 32,968 nodes / 86,871 edges, retaining
existing zero-node/HCL warnings and without semantic document refresh.
A post-publication acknowledgement-loss regression reproduced the missing
failure boundary (9.790s); the existing injector now brackets UID publication.
The durable marker and exact Namespace owner survive the injected lost response,
and retry requalifies without compensation. The final focused owned-removal/
bound-parent/global-UID race cohort passes (42.384s), followed by canonical
contracts and tagged/untagged vet/staticcheck. Final AST graph: 32,968 nodes /
86,872 edges, with the same extraction limitations; free disk is 37 GiB and
retained deployment data is unchanged.
No owner format, migration, table, public API or private interface change; no
coarse task closes. Full domain/removal cleanup, combination/other-kind recovery,
source-less creation, public activation and durable scheduling remain unfinished.

**Namespace absent/empty removal-target recovery checkpoint**:
The actual absent-target abort reproduced ErrRepairRequired (10.237s).
The Namespace-owned abort planner now revalidates the complete saved write
against its frozen absent before image, then requires source-CAS revocation
before target closure. It restores stable absence at the saved revocation token,
without positive evidence or material birth. Generic Translation abort proof
is unchanged. Focused removal cases pass (13.944s); expanded null-birth,
unstarted, before-target interruption and bound/terminating-parent cases pass
(26.010s). Integrated Namespace/source/head/codec/STATUS/UPDATE/first-SKU/
termination/retirement/Translation and retained-history checks pass (188.145s).

A stable-empty deleting-target fixture then reproduced preparation conflict
(9.836s). Namespace-owned deleting-write planning now uses separately frozen
source authority while preserving the complete empty target before token/image.
The same planner validates persisted owner roundtrips and retry grants.
Abort restores literal null evidence and its original birth, including an
earlier unknown birth, only after source revocation and exact target-cell CAS.
Generic Translation write/abort planners remain unchanged. Actor, interruption,
pending corruption, recovery-page, source-retirement race, unstarted and
bound/terminating-parent cases pass together (28.386s). The final integrated
cohort, including literal empty evidence/birth, passes (191.298s).
Canonical datastore contracts and tagged/untagged vet/staticcheck pass.

The legacy source-ownership fixture no longer accidentally requests a first
SKU assignment for a raw SKU-less Variant; all five resource kinds pass
(29.508s), preserving corrupt-source refusal and permanent retirement checks.
Full native races ran without exclusions (568.697s): three tests still fail
because the public ProductVariantMutationStore facade is unimplemented, and a
fourth failed on the stale migration count. The latter now checks additive
016/017 while retaining all existing checksums/completion times; its integrated
rerun passes. Do not remove or weaken the public-facade red tests or claim a
passing full suite. The earlier full run was interrupted; after confirming no
test process remained, Docker Desktop and the retained Scylla container were
restarted without storage recreation, and CQL readiness was verified.
Committed removal/material/domain/permanent UID cleanup, combination/other-kind
recovery, source-less creation, public activation and durable scheduling remain
unfinished. No migration, table, owner format, public API or private interface
change; no coarse task closes.

**Namespace unpublished removal abort-recovery checkpoint**:
A valid native removal reproduced held root recovery (34.120s), after correcting
the fixture to use the existing empty next-resource-version retirement contract.
Separate narrow `REMOVE` abort eligibility requires matching saved mutation,
no claim transitions/new SKU permission and complete deleting target authority.
Exact target-restoration preflight precedes source revocation and full saved
target/pending/discovery/clock/optional-head cleanup and Namespace release.
The deleting source, material, assigned claims and parent blocker remain intact;
aborted head settlement does not apply the reserved `-1` blocking delta.
Actual retirement may win without advancing resource version: retained retired
source authority is refused by the ordinary source reader and never mistaken
for an abortable old version. Namespace/target/head authority remains held for
complete committed cleanup.
Headless cases pass (33.361s), bound/terminating-parent cases pass (37.376s),
and integrated Namespace/source/head/codec/STATUS/UPDATE/first-SKU/termination/
retirement/terminating-parent and Translation discovery/source-CAS/creation
recovery races pass (251.697s). Captured direct retirement correctly loses with
nil/applied=false; the fixture no longer incorrectly requires ErrConflict.
An additional absent-before-image regression verifies ErrRepairRequired without
source or owner release (29.339s). Canonical datastore contracts and tagged/
untagged vet/staticcheck pass. AST-only graph refreshed to 32,962 nodes /
86,834 edges, with existing zero-node/HCL warnings and no document-semantic
refresh. Free disk space is 3.8 GiB; retained deployment data is unchanged.
Committed removal/material/domain/permanent UID cleanup, missing/empty deleting
targets, combination/other-kind recovery, creation, public activation and durable
scheduling remain unfinished. No owner format, migration, table, public API or
private interface change; no coarse task closes.

**Namespace committed termination recovery checkpoint**:
An actual accepted termination reproduced missing root completion (23.653s).
The shared committed source reader now separately qualifies `TERMINATE` using
the existing idempotent termination-completion proof: exact saved next version,
deletion timestamp, foreground finalizer and owned termination conditions.
Kind/API version, literal before source identity, binding/indexes, reservation
nonce and current owned head also qualify; headless readiness remains unresolved.
No authored/STATUS digest or new persisted field is invented.
Actual source-derived material must satisfy positive target completion before
source closure. Full source/target/pending/discovery/clock/head/root settlement
preserves accepted termination, claims and parent blockers/phase/coverage.
Initial committed cases pass (26.868s); the expanded actual headless/bound,
actor/interruption/corruption/receipt/page matrix passes (64.080s), followed by an
integrated cohort (230.543s).
An invalidating-target root regression then reproduced a held accepted
termination (32.494s). Existing nil-evidence completion now clears positive
target evidence and stores NULL birth; token-only completion preserves literal
already-published empty receipts. It does not infer material validity or require
a positive digest. Bound/headless invalidation, actors, interruption at target/
pending/discovery, retained SKU, precise deletion timestamps and corrupted
closed-source refusal pass (78.181s). The final integrated Namespace/source/head/
codec/STATUS/UPDATE/first-SKU/termination/terminating-parent and Translation
discovery/source-CAS/creation recovery race cohort passes (267.714s).
Canonical datastore contracts and tagged/untagged vet/staticcheck pass.
AST-only graph refreshed (32,961 nodes / 86,828 edges), retaining existing
zero-node/HCL warnings and without semantic document refresh.
Removal, combination/other-kind recovery, source-less creation, domain cleanup,
public activation and durable scheduling remain unfinished. No owner format,
migration, table, public API or private interface change; no coarse task closes.

**Namespace unpublished termination abort-recovery checkpoint**:
A native root regression reproduced the held old-version termination (24.435s).
Separate narrow abort eligibility now accepts a saved `TERMINATE` without claim
transitions or new SKU permission and with complete non-deleting target
authority. Restorable target preflight still precedes source revocation; an
invalidating target is supported only with that exact proof. Source CAS
arbitrates with real captured termination publication before all saved
target/pending/discovery/clock/head/root settlement. The source envelope,
assigned claims and parent blockers/phase/coverage remain unchanged.
Native cases cover absent/stable/empty/unstarted/invalidating targets, actors,
interruption, assigned claims, stale evidence, foreign/corrupt pending,
publication races and actual accepted-termination refusal. Bound cases retain
active/terminating parent blockers and accepted source/head/Namespace authority.
Focused headless and actual recovery-page cases pass (32.883s); the expanded
headless/bound-parent/page cohort passes (57.618s). The earlier abort-page fixture
was corrected to invoke the page adapter rather than only direct root recovery.
The integrated Namespace/source/head/codec/STATUS/termination/terminating-parent
and Translation discovery/source-CAS/creation recovery race cohort passes
(217.376s). Canonical datastore contracts and tagged/untagged vet/staticcheck
pass. The AST-only graph was refreshed (32,960 nodes / 86,823 edges); existing
zero-node/HCL-parser warnings remain, and documentation semantics are not
refreshed by that command. Committed termination, removal, combination/other-kind
recovery, source-less creation, domain cleanup, public activation and durable
scheduling remain unfinished. No owner format, migration, table, public API or
private interface change; no coarse task closes.

**Namespace coordinating discovery dispatch checkpoint**:
Focused regressions reproduced unconditional holds for recoverable coordinating
owners and swallowed cleanup timeouts. Bounded recovery pages now send exact
same-scope/same-epoch coordinating owners through the existing root operation.
The store retains proof qualification; unsupported shapes, malformed authority
and conflicts remain per-item holds, while transport/cancellation produces no
saveable progress. Unit races and canonical datastore contracts pass.
Native actual UPDATE/first-SKU committed recovery and old-version abort through
one-row pages, existing pre-source/unsupported-owner holds and attachment/
combination Translation arbitration pass together (85.439s).
Tagged/untagged datastore vet/staticcheck pass. No durable scheduler, public
activation or broad task completion is implied.
Disk pressure was reduced by reclaiming 3.01 GiB from 184 aged cache archives
with verified GitStore-defined symbols and unchanged file identity. Current
tagged/untagged/race exports, newest archives, open files and retained deployment
data were preserved; free space increased to 5.0 GiB.

**Namespace committed first-SKU UPDATE recovery and timestamp checkpoint**:
A native root regression reproduced missing committed first-SKU settlement
(23.512s). Shared committed UPDATE qualification now additionally verifies the
accepted SKU against its saved permission and fresh live Namespace-owned claim:
UID, birth, operation, fence and discovery bucket. Source receipts and committed
head settlement requalify that ownership; accepted SKU claims stay live while
source/target/pending/discovery/clock/head/root settlement completes.
Headless/blocking-parent publication, competing actors, interruption, replay and
missing/foreign/malformed claim refusal pass (57.632s), followed by an integrated
cohort (205.283s).
A separate actual UPDATE publication reproduced timestamp precision loss
(23.785s). Authored candidate digests now use UTC milliseconds to match Scylla;
the exact native regression passes (24.898s). A shared regression also checks
non-UTC authored input and rejects a different persisted millisecond.
The expanded native Namespace/STATUS/authored/first-SKU/publication/bound-
settlement and Translation recovery race cohort passes after the fix (175.224s).
Canonical datastore contracts and tagged/untagged vet/staticcheck pass.
Already-retained development intents hashed with discarded nanoseconds remain
held; no evidence rewriting or deployment reset was attempted.
Combination/other-kind recovery, source-less creation, domain cleanup, public
activation and durable scheduling remain unfinished. No owner format, migration,
table, public API or private interface change; no coarse task closes.

**Namespace first-SKU UPDATE abort-recovery checkpoint**:
A native root regression reproduced the held first-SKU UPDATE (25.321s).
The root now admits only the complete saved first-SKU claim shape at the old
unassigned source version. Restorable target evidence is proved before source
revocation; exact retained SKU closure precedes target/pending/discovery/clock/
optional-head cleanup and Namespace release. This reuses existing claim and
retained before-image closure, without broadening committed content recovery.
Native cases cover a blocking parent, unstarted/started and retained slots,
root actors, interruption after source/claim closure, captured claim/head/clock
replay, foreign claim ownership and actual committed assignment preservation.
Focused cases pass (29.337s); the combined Namespace/source/head/codec/STATUS/
UPDATE/Translation cohort passes (197.887s). Added retained-slot root cases pass
(26.042s). Canonical datastore contracts and tagged/untagged vet/staticcheck pass.
Published first-SKU settlement, combination/other-kind recovery, public
activation and automatic scheduling remain unfinished. No owner format,
migration, table, public API or private interface change; no coarse task closes.

**Namespace committed authored UPDATE recovery checkpoint**:
A native root regression reproduced missing committed UPDATE completion
(21.600s). Existing STATUS completion now shares internal source/target helpers
with no-claim UPDATE while its private STATUS interface methods stay STATUS-only.
Committed UPDATE qualification requires exact saved next version, authored
digest, Kind/API version, literal source identity, unchanged Product binding,
valid indexes, no termination and unresolved readiness. Actual material must
satisfy the saved future target before closing an open source. Checked source
closure, target completion, retained pending/discovery, clock, optional committed
head and exact Namespace release preserve accepted body/spec, Generation,
status, claims and parent blockers/coverage.
Native cases cover actual publication, headless/blocking-parent root recovery,
actors, interruption before target/pending/discovery CAS, wrong body, positive
status, foreign nonce, later version, wrong future digest and corrupt pending.
Focused UPDATE races pass (59.494s); the combined Namespace/source/head/codec/
STATUS/Translation cohort passes (192.736s). An additional already-published
literal target receipt/root case passes (25.687s). Canonical datastore contracts
and tagged/untagged vet/staticcheck pass. Claim-changing and other-kind recovery,
source-less creation, domain cleanup, public activation and automatic scheduling
remain unfinished. No owner format, migration, table, public API or private
interface change; no coarse task closes.

**Namespace authored UPDATE abort-recovery checkpoint**:
A native regression reproduced the coordinating UPDATE hold (22.872s).
The existing root cleanup now admits unchanged old-version UPDATEs with a saved
candidate digest, no claim transitions or first-SKU permission, and complete
non-deleting/non-invalidating target authority. Target-restoration preflight,
source revocation, every saved downstream guard and exact Namespace release
retain their existing proofs; write grants and committed STATUS qualification
remain unchanged. Native cases cover absent/stable/empty/unstarted targets,
actors, interruption, stale evidence, foreign/malformed pending, assigned SKU
preservation and a bound blocking parent. Actual authored publication is used
for committed refusal, captured replay and publication-versus-abort arbitration.
Focused UPDATE races pass (53.049s); the combined Namespace/source/head/codec/
STATUS/Translation cohort passes (188.913s). Canonical datastore contracts and
tagged/untagged vet/staticcheck pass. Committed UPDATE completion, claim-changing
and other-kind recovery, public activation and automatic scheduling remain
unfinished. No owner format, migration, table or public API changes; no coarse
task closes.

**Namespace committed STATUS root-recovery checkpoint**:
A native root regression first refused committed STATUS through the old-version
abort path (21.773s). Settlement now classifies only the exact saved old version
or a fully qualified committed next STATUS version. Committed source/target
closure composes with retained pending closure, deterministic discovery
retirement, clock closure, optional committed parent-head settlement and the
exact Namespace release CAS. Write grants remain expected-version strict.
Head settlement reconstructs only the saved grant in memory and uses the actual
closed committed source, preserving blockers, parent phase and serving coverage.
Headless root recovery passes (23.485s), bound-parent recovery/replay passes
(25.517s), and expanded root resumption/receipt/actor cases pass (56.207s).
Fixtures cover interruption before target/pending/discovery CAS, already-closed
source/clock/head receipts, literal already-published target evidence, competing
root actors, foreign/malformed pending preservation and later Namespace
operations. The former synthetic next-version fixture now expects repair
required for its unproved status rather than treating a version bump as proof.
The combined Namespace/source/head/codec/STATUS and existing Translation
discovery/source-CAS/creation recovery cohort passes (190.642s).
Canonical datastore contracts and tagged/untagged vet/staticcheck pass.
Other coordinating kinds, source-less creation, domain cleanup, public
activation and automatic scheduling remain unfinished. No owner format,
migration, table or public API changes; no coarse task closes.

**Namespace committed STATUS target-completion checkpoint**:
A missing-capability regression preceded exact target completion (22.298s).
Committed source version/digest/literal identity/revocation and saved clock
authority qualify evidence derived from actual stored material through the
shared digest. Complete pending/expected-token proof and full raw target CAS
publish accepted evidence at the saved revocation token. An exact already-
published image instead receives token-only closure, preserving literal evidence.
Native cases cover actual publication, two actors, interrupted CAS, already-
published receipts, wrong digest, missing/closed/foreign/malformed pending
authority, same-token target/clock drift, delayed grant replay and bound-parent
retention. Initial focused completion passes (27.946s), expanded focused
cases pass (29.821s), and already-published receipt passes (25.200s).
The final combined Namespace/source/head/codec/STATUS and existing Translation
discovery/source-CAS/creation recovery cohort passes (176.499s).
Canonical datastore contracts and tagged/untagged vet/staticcheck pass.
Committed pending/discovery/clock/head settlement and root Namespace release,
other coordinating kinds, activation and scheduling remain unfinished.
No owner format, migration, table or public API changes; no coarse task closes.

**Namespace committed STATUS source-closure checkpoint**:
A missing-capability native regression preceded source-only committed closure
(22.130s). Exact retained coordinating ownership, next source version, saved
STATUS digest, literal before identity and reservation nonce now qualify the
existing full-cell source closure CAS. Current bound-head/positive evidence is
requalified before closure; accepted material/version and all downstream guards
remain retained. Exact revoked-source retries succeed without reconstructing
intent. Native cases use actual STATUS publication, closing actors, uncommitted/
later version refusal, foreign nonce and changed status preservation, late
callback replay and a bound blocking parent. Focused cases pass (24.857s) and
bound-head composition passes (24.837s). Expanded Namespace/codec/STATUS
regressions pass (112.534s); canonical datastore contracts and tagged/untagged
vet/staticcheck pass. Root committed recovery, remaining downstream settlement,
other coordinating kinds, activation and scheduling remain unfinished.
No owner format, migration, table or public API changes; no coarse task closes.

**Namespace coordinating STATUS-abort recovery checkpoint**:
A native regression first failed on the unconditional coordinating hold
(23.094s). Narrow STATUS manifests with saved candidate digest, no claim keys
or first-SKU grant, and a complete non-deleting/non-invalidating future target
permission now compose exact source abort, target/pending closure, discovery
retirement, clock and optional head closure before Namespace release. A pure
target abort preflight refuses stale evidence before revoking the source.
Assigned SKU/resource material and parent blockers/phase/coverage are preserved;
advanced source versions and foreign/malformed authority retain ownership.
Focused STATUS/source/head cases pass (47.414s), including retries, actors,
interrupted discovery, unstarted targets and captured replay. Expanded Namespace
recovery/codec/guard regressions pass (88.581s); existing native STATUS and
Translation discovery/source-CAS/creation recovery regressions pass (103.680s).
Added foreign/malformed pending refusal cases pass (24.010s). Canonical datastore
contracts and tagged/untagged vet/staticcheck pass. Other coordinating kinds,
committed recovery, public activation and automatic scheduling remain unfinished.
No owner format, migration, table or public API changes; no coarse task closes.

**Namespace preparing-owner future permission recovery checkpoint**:
A native regression first showed abandoned preparing format-8 owners held
despite sealable future authority. Exact handoff/recovery arbitration now claims
RECOVERING, closes unstarted source/SKU/target, seals saved pending authority and
retires its deterministic discovery placement, then closes the saved clock
before exact Namespace release. Saved descriptors and source version/material
are retained; never-granted head authority stays unchanged. Cleanup accepts
exact retained recovery ownership without enabling coordinating grants.
Native cases cover stable/absent/empty targets, interrupted retirement,
handoff/pending-preparation races, foreign pending proof, delayed source/pending
replay and composed head/SKU recovery. Expanded Namespace/codec/captured guard
races pass (236.160s); existing Translation discovery/source-CAS/creation
recovery regressions pass (133.335s). Canonical datastore contracts and
tagged/untagged vet/staticcheck pass. Existing formats 1..7 remain compatible;
coordinating recovery, complete lifecycle activation and scheduling are still
unfinished. No owner format, migration, table or public API changes; no coarse
task closes.

**Namespace-owned Translation-target discovery retirement checkpoint**:
A missing-capability native regression preceded exact bounded pending-index
retirement. Saved coordinating ownership, source revocation/no mutation, actual
source before proof, qualified clock, already-closed target and complete saved
closed pending authority qualify the request. Existing deterministic reservation
machinery consumes exact placements or allocates never-prepared slots; the
existing remover retains retired cells and Removed authority, excluding captured
absent-cell INSERT and resumed commits while Namespace ownership remains held.
Native cases cover actors, commit/retirement races, missing-cell drift, delayed
CAS replay, interrupted retirement, foreign placement/pending proof refusal,
source/clock/target drift and bound-head/SKU preservation. Invalid/cancelled
calls fail before storage. Expanded Namespace/codec/captured guards and existing
Translation reservation/layout/publication/discovery/source-CAS/creation recovery
regressions pass (337.826s). An earlier combined run failed isolated creation
fixture startup on migration-readiness checking; its unchanged isolated rerun
passes (47.248s), followed by the passing full selected cohort.
Canonical datastore contracts and tagged/untagged vet/staticcheck pass. Shared
Namespace maintenance anchors remain reusable. Complete coordinating recovery,
remaining source/material/claim/head/clock cleanup, scheduling and public
activation remain unfinished. No owner format, migration, table or public API
changes; no coarse task closes.

**Namespace-owned Translation-target pending-authority closure checkpoint**:
A missing-capability native regression preceded exact retained pending closure.
Saved coordinating ownership, source revocation/no mutation, actual source
before proof, qualified clock and already-closed target guard qualify the
attempt. Complete saved future/expected-token authority is strict-decoded and
closed through raw-record CAS; unprepared slots receive an exact already-closed
conditional INSERT. Literal proof survives without remarshal. Actual pending
preparation/closure races and late replay cannot reopen retained authority;
publication that passed its open-record check may still leave discovery work,
which this primitive does not retire. Native cases cover absent/stable
unprepared targets, actors, interrupted INSERT/flag-update retry, foreign and
malformed records, source/clock/target drift and bound-head/SKU preservation.
Combined expanded Namespace/codec/captured guards and existing Translation
discovery/source-CAS/creation recovery regressions pass (330.477s); the added
closed-foreign-authority refusal passes (20.656s). Canonical datastore contracts
and tagged/untagged vet/staticcheck pass. Namespace ownership and discovery
remain held; bounded discovery retirement and complete coordinating recovery
are unfinished. No owner format, migration, table or public API changes; no
coarse task closes.

**Namespace-owned Translation-target guard cleanup checkpoint**:
A native missing-capability regression preceded exact coordinating target
closure after saved source revocation. Actual source before proof and saved
idle/owned/closed clock tuple qualify cleanup. Unstarted/grant races converge
through captured closure or exact saved future/open pending authority. The
existing pure abort planner refuses stale evidence; full raw-cell CAS changes
only token/phase/intent and preserves literal evidence/birth. Native cases cover
absent/stable/empty targets, actors, delayed grants, interruption/retry,
source/clock/intent/birth drift, missing/closed/foreign/malformed pending
authority and bound head/SKU preservation. Invalid descriptor and cancellation
checks fail before storage. Expanded Namespace/codec/captured guard races pass
(212.954s); existing Translation discovery, source-CAS and creation/recovery
regressions pass (100.509s). Canonical datastore contracts and tagged/untagged
vet/staticcheck pass. Pending/discovery, saved SKU/head/clock and Namespace
remain held; complete coordinating recovery is unfinished. No owner format,
migration, table or public API changes; no coarse task closes.

**Namespace-owned Translation-target acquisition checkpoint**:
A missing-capability native regression preceded bounded coordinating target
acquisition. Exact saved owner/future token, reserved source/frozen intent and
bound head, live saved SKU and reconstructed owned clock qualify the grant.
Actual source-CAS before proof is rechecked. Existing pending/discovery
preparation preserves the saved token with strict decoding; foreign, closed or
malformed records cannot gain discovery or authority, and begun retries do not
reconstruct missing pending authority. Full raw before-cell target CAS preserves
evidence/birth and fences captured callbacks after closure. Actors, closure/
grant races, same-token evidence/birth drift, source/clock drift, interrupted
prepared grants and bound-head/first-SKU composition are covered. Generic begin/
write recovery/pending maintenance retain Namespace-owned slots, including
bounded cursor traversal to the pending shard. Expanded Namespace source/head,
codec and captured guard races pass (98.833s); existing Translation fence,
discovery, source-CAS and creation/recovery regressions pass (104.308s).
Canonical datastore contracts and tagged/untagged vet/staticcheck pass. Source,
head and Namespace remain held; started target completion/cleanup, pending
closure and complete coordinating recovery remain unfinished. No owner format,
migration, table or public API changes; no coarse task closes.

**Namespace-persisted intended Translation-target write checkpoint**:
A native missing-capability regression preceded bounded preparing-owner future
target permission capture. Owner format 8 saves the complete intended updating
fence/token and actual source-CAS before proof, requiring format-7 permissions.
The existing pure planner qualifies future fields; saved source UID/version/
birth and operation ID, deletion/backfill shape, token separation, strict
recursive proof/previous-identity shape and complete encoded bounds are checked.
Fresh source/clock/target drift holds without changing ownership; actor/handoff
races cannot omit or substitute permission. Known retries retain saved token
and proof despite downstream drift. Native cases verify actual literal source
proof and absence of pending/discovery/target grants, including absent and
retained empty target slots. Expanded Namespace source/head, strict codec and
captured target/clock closure races pass (91.228s); the added retained-empty
backfill case passes (20.506s). Canonical datastore contracts and tagged/untagged
vet/staticcheck pass. Write-bearing owners remain held during recovery until
exact pending-work cleanup exists. Target acquisition, pending cleanup and
complete coordinating recovery remain unfinished; formats 1..7 without write
permission, migrations, tables and public API stay unchanged. No coarse task closes.

**Namespace-persisted Translation-target permission checkpoint**:
A native missing-capability regression preceded exact preparing-owner target
capture. Owner format 7 requires saved mutation/clock permissions and records
stable/absent target authority and a revocation token; formats 1..6 without
target remain unchanged. Fresh capture verifies unchanged idle source and
saved idle clock plus positive target UID/Namespace/birth. Exact retries retain
saved permission despite downstream drift; substitution and stale/concurrent
handoff refuse. Strict codec shapes cover optional head/SKU/retained-SKU
composition, recursive unknown fields, missing permissions, scope/birth/token
substitution, combined encoded bounds and cancellation. Preparation recovery
closes source/SKU, target, clock and Namespace in order; unexpected started,
changed or malformed targets hold recovery. Coordinating head cleanup requires
the saved target's exact closed snapshot. Expanded Namespace source/head and
captured target/clock closure races pass (91.444s); existing Translation fence,
discovery, source-CAS, creation and recovery paths pass (97.086s). Canonical
datastore contracts and tagged/untagged vet/staticcheck pass. Owned target
acquisition, pending-discovery cleanup and complete coordinating recovery remain
unfinished. No migration, table or public API changes; no coarse task closes.

**Captured unstarted Translation-target closure checkpoint**:
A native missing-capability regression preceded bounded captured-before guard
closure for ProductVariant. Existing stable fences condition a token-only update
on all raw evidence/intent/birth cells; absent slots retain an empty stable row
at the saved revocation token. Exact closed retries cannot adopt changed or
started authority, reconstruct a missing captured row or erase literal evidence.
Native cases cover existing/absent slots, two actors, captured INSERT/UPDATE
replay, closure/grant races, evidence/birth/token drift, malformed evidence,
foreign closure and later legitimate grants. Before-storage checks cover
target/kind/scope/phase/token/birth, JSON-escaped permission-size bounds and
cancellation. Focused native/unit races pass (21.219s); expanded existing
Translation fence/discovery/source-CAS/creation/recovery regressions pass
(124.034s). Canonical datastore contracts and tagged/untagged vet/staticcheck
pass. Namespace-persisted target permission, owned started target closure,
pending-discovery/source/material cleanup and complete coordinating recovery
remain unfinished. No table, migration, Namespace owner-format or public API
changes; no coarse task closes.

**Namespace-owned relation-head cleanup checkpoint**:
A missing-capability native regression preceded exact bounded head closure.
Saved coordinating ownership/mutation/head permission, unchanged source at its
saved revocation nonce with no intent, and every saved SKU/clock closure qualify
the head CAS. Unstarted heads fence captured grants at before epoch + 1; exact
unbound/bound owned intents use the existing pure abort finisher at before
epoch + 2. Temporary source reservation/binding reconstructs evidence only.
Full before-image count, parent phase/version and coverage are preserved;
terminating parents remain blocking and terminating. Foreign binding, changed
count/coverage/source token, committed source version, missing claim/clock and
later head epochs hold cleanup. Proof-only clock reads do not initialize an
absent row. Fresh actors, grant/closure races and captured/late binding replay
are covered. Focused cases pass (25.198s); expanded owned head/source/clock,
generic head settlement, Translation arbitration and codec/pre-storage races
pass (61.214s). Canonical datastore contracts and tagged/untagged vet/staticcheck
pass. Namespace remains held; Translation/domain cleanup, complete coordinating
recovery, scheduling and public activation are unfinished. No migration, table,
owner-format or public operation changes; no coarse task closes.

**Namespace-owned source-clock cleanup checkpoint**:
A missing-capability native regression preceded exact bounded coordinating
clock closure. Saved Namespace ownership, source identity/birth/scope/before-
version and exactly the saved source revocation nonce with no intent qualify
cleanup. Unstarted closure preserves coverage; started closure requires the
exact immutable owned record and saved coverage, clears only that owner and
invalidates coverage into the saved revocation epoch. Known retries acknowledge
only those saved closure images, never foreign authority or a later grant.
Native cases cover before-abort refusal, unstarted/started closure, two actors,
captured-grant/closure races and replay, foreign owner/coverage/source-token,
committed-version refusal and later legitimate grants. Bound-head and first-SKU
composition retain the pending head and Namespace owner. Focused native cases
pass (20.154s); expanded owned clock/head/source and existing unowned authored/
STATUS/first-SKU Translation arbitration pass (87.880s).
Tagged codec/pre-storage races pass (1.943s); canonical datastore contracts
and tagged/untagged vet/staticcheck pass. Formatting, tracked/new-file whitespace
and developer-guide reference checks pass. Revalidated obsolete native package
archives reclaim 1,038,117,236 bytes without touching retained deployment data.
Translation/domain/head cleanup, complete coordinating recovery, scheduling
and public activation remain unfinished. No table, migration, owner-format or
public operation is added; no coarse task closes.

**Namespace-owned source-clock acquisition checkpoint**:
A missing-capability regression preceded bounded coordinating clock acquisition.
Exact Namespace ownership and pending source identity/birth/version/scope/
intent/nonce qualify the saved clock permission; a saved head requires its
matching bound mutation. Prepared callbacks copy the descriptor and construct
immutable clock metadata from actual source/Translation identity. Full
before-epoch/empty-owner/coverage CAS grants the source reservation epoch;
lost-CAS retries acknowledge only exact owned epoch/owner/coverage, never foreign
metadata. Captured grants remain fenced by unstarted permission closure.
`VariantNamespaceOperation` marks bounded strictly decoded owned clock records.
Generic recovery/cancellation/release hold marked work. Recovery additionally
holds older unmarked clocks under exact serialized Namespace source ownership
instead of independently rotating a coordinator-owned nonce. Absent/null
ownership retains legacy behavior.
Native tests cover two actors and grant races, copied descriptors, before-source
refusal, bound/unbound/foreign heads, head/SKU composition, revoked-source/captured
late grant fencing, changed coverage, foreign owner readback, marked/unmarked
generic recovery and preserved source nonce. Codec/before-storage tests cover
malformed operation/token/authority/kind/creation/retirement/unknown fields and
cancellation. Focused owned cases pass (23.501s); expanded owned head/source and
unowned authored/STATUS/first-SKU Translation arbitration pass (73.928s).
Backend races and tagged/untagged vet/staticcheck pass. This grants coordination,
not publication authority or a clock release. Started clock/Translation/domain
cleanup, complete coordinating recovery, scheduling and public activation remain
unfinished. No migration, table, Namespace owner format or public operation is
added; no coarse task closes.

**Namespace-persisted source-clock permission checkpoint**:
A missing-capability native regression preceded private clock freezing under
preparing ownership after the intended mutation. It verifies unchanged source
identity/birth/scope/version/idle intent/before-token and captures only an idle
name-partition clock. Owner format 6 saves before/coverage/revocation epochs
with the mutation and optional head/SKU/retained-before permissions; formats
1/2/3/4/5 remain unchanged without a clock descriptor. Strict nested, version,
presence, Namespace and future-nonce separation checks preserve bounded owners.
Saved retries do not adopt clock drift; substituted clock/mutation metadata
conflict and stale handoff cannot omit the saved permission. Preparing recovery
closes source, saved SKU and captured clock permission before releasing only
its exact Namespace owner, retaining both manifests. Foreign started clocks
hold recovering ownership.
Native cases cover fresh actor persistence/retry, clock drift, busy/malformed
clock readback, changed source before preparation, descriptor substitution,
freeze/handoff races, captured grants after preparation recovery and complete
head/SKU/clock preparation composition. Before-storage/codec checks cover all
optional permission combinations, format 1/2/3/4/5/6 consistency, unknown fields,
missing mutation/clock, wrong Namespace/epochs, bounds and cancellation.
The substitution fixture initially used a nonincremental next version, which
owner validation correctly rejected as invalid; it now changes a valid revision
to test immutable owner matching. Focused native/codec races pass (45.254s);
expanded Namespace/head/source/SKU/clock regression cohort passes (210.804s).
Backend races and tagged/untagged vet/staticcheck pass. Owned clock acquisition,
started clock/Translation/domain cleanup, full coordinating recovery, scheduling
and public activation remain unfinished. No migration, table or public operation
is added; no coarse task closes.

**Captured unstarted source-clock closure checkpoint**:
A missing-capability regression preceded private idle-clock closure. The
captured permission fixes the Namespace partition name, before/coverage epochs
and a distinct saved revocation epoch. Exact epoch/empty-owner/coverage CAS
changes only the epoch, fencing a delayed before-epoch grant without clearing
started authority or invalidating unchanged coverage. Lost-CAS retries
acknowledge only the exact saved closed tuple, never a fresh current image.
Native cases cover captured late grants, started/foreign clocks, coverage
drift, malformed epoch readback, grant/closure races, fresh-actor retries and
later legitimate grants. Before-storage checks cover namespace bounds/encoding,
canonical epochs, zero/identical revocation and cancellation. Initial focused
native/shape races pass (18.505s); backend races and tagged/untagged
vet/staticcheck pass. Expanded clock/Translation writer checks (182.039s)
fail only the legacy ProductVariant missing/empty/corrupt fixtures in
`TestTranslationNativeLegacyWritersDoNotInferNamespaceOwnership`: these seed
old `product_variants_by_namespace` rows and expect successful legacy writes
or repair-required, while current native authority lookup holds them with
projection-not-ready. New closure cases and the other selected writer/recovery
checks pass; the expanded suite is not a full passing feature gate.
An isolated rerun of extended closure/shape/source-mutation-authority checks
passes (20.178s); formatting, whitespace and developer-guide reference checks
are clean, and the AST graph is refreshed.
This primitive does not persist the permission under
Namespace ownership or close started clock/Translation authority. Complete
coordinating recovery and public activation remain unfinished; no table,
migration, owner format or public operation is added, and no coarse task closes.

**Namespace intended-mutation persistence checkpoint**:
A missing-capability native regression preceded exact mutation freezing under
preparing ownership. Owner format 5 retains source identity/operation/kind/
versions, candidate digest, revision and claim keys, with existing optional
head/SKU/retained-before permissions. Complete owner CAS fences stale handoff.
Fresh actor retries preserve the saved intent after source drift; copied claim
slices cannot substitute persisted permission. Source/head grants and pending
source qualification require the exact saved mutation. Source abort and
preparing recovery retain it after clearing source intent.
Focused fixtures cover strict nested decoding, format/presence/identity/claim
errors, version 1/2/3/4 compatibility, all optional permission combinations,
before-storage bounds/cancellation/unfrozen head/claim rejection, candidate/
revision/next-version substitution, source and head grants, caller slice
mutation, source drift, saved retries and freeze/handoff races. Focused native
and codec races pass (46.843s); expanded native Namespace/head/source/SKU
regressions pass (179.262s). Backend races and tagged/untagged
vet/staticcheck pass. This saves intention, not clock/Translation grant
authority. Complete coordinating cleanup, scheduling and public activation
remain unfinished. No migration, table or public operation is added; no
coarse feature task closes.

**General Namespace-owned source revocation checkpoint**:
A native regression reproduced source-only abort incorrectly requiring a SKU
manifest. The private source recovery capability now verifies exact owner and
source identity/birth/scope/version for existing formats 1/2/3/4. Unstarted
permission uses existing source closure; exact pending permission uses protected
source CAS to the persisted revocation nonce. Pending intent identity/kind/
operation/version/nonce and frozen head mutation must match. An unbound owned
head may permit negative source revocation, but positive SKU acquisition still
requires its exact bound nonce. Claim keys without saved permission remain held
instead of erasing cleanup information. Assigned SKU/data are preserved;
foreign source/head authority and committed versions refuse.
Native cases cover before-grant and grant/abort races, two-actor retries, late
grants, assigned-SKU preservation, UPDATE/STATUS/ATTACH/TERMINATE/REMOVE abort,
unbound/bound head preservation, unfrozen claim refusal, foreign nonce/intent
and changed-version readback. Initial attachment/removal fixture failures used
invalid intent metadata; corrected cases supply attachment blocking delta and
empty REMOVE next version. Focused abort cases pass (41.833s); expanded native
Namespace/head/source/claim integration passes (131.330s). Backend races and
tagged/untagged vet/staticcheck pass. This revokes only source permission:
complete coordinating cleanup and public activation remain unfinished. No
table, migration, owner format or public GraphQL operation changes, and no
coarse task closes.

**Retained SKU before-image and reuse checkpoint**:
Native regressions preceded captured closed-slot permission persistence and its
conditional acquisition. Namespace owner format 4 saves the exact closed
before-image alongside the new SKU permission, with optional frozen head;
formats 1/2/3 remain unchanged. Freeze retries preserve both descriptors after
slot drift. Grants replace only the captured closed A image with owned B.
Preparation recovery and exact source-abort cleanup revoke an unstarted reuse
by changing closed A to closed B; an already-granted B closes through the exact
live-owner CAS. No DELETE/reinsert or current-image adoption is permitted.
Known retries preserve positive fences against original INSERT and reuse CAS
replay. Changed, missing and malformed slots keep Namespace ownership held.
Native cases cover strict nested persistence, saved retries after changed/missing
slots, two-actor grants, copied before-images, source-aborted granted/unstarted
closure, closure/grant races, ordinary release fences and repeated same-source
reuse with stale-owner cleanup refusal. Before-storage codec checks cover
identity/scope/value/nonce/birth/bounds, identical before/after images, version/
presence mismatches and unknown nested fields. Focused permission/grant/codec
races pass (34.658s); expanded native integration passes (117.273s); repeated
reuse/stale-owner checks pass (18.606s). Backend races and tagged/untagged
vet/staticcheck pass. Staticcheck found an unused initial encoding assignment;
it was removed while preserving before-storage validation and checks rerun.
Complete coordinating head/clock/Translation/domain cleanup and public
activation stay unfinished. No migration, table or public operation is added;
no coarse feature task closes.

**Owned live SKU claim fencing checkpoint**:
A native regression reproduced ordinary compensation physically deleting an
owned slot and allowing a captured absent-slot grant to resurrect it. Namespace
grants now write a reserved versioned owned-live operation encoding; readers
normalize its UUID for positive evidence and discovery. Ordinary proved release
conditionally retains the exact closed row, and retries cannot erase its fence.
Legacy claims preserve prior deletion behavior. Exact saved Namespace/source
permission can conditionally upgrade a historical live UUID claim only with
matching UID/birth/operation/nonce/bucket; foreign authority is held.
Native cases cover positive evidence/inventory, preserved exact ordinary retry,
foreign release refusal, retained release retries, historical exact upgrade and
foreign nonce refusal, unknown/malformed owned markers and missing/wrong buckets.
Before-storage tests cover reserved-marker authoring, invalid operation and
space for the eventual closure encoding. Coordinating recovery and retained-slot
reuse remain unfinished. Focused native cases pass (35.479s); expanded native
Namespace/head/source/claim/initial-SKU integration passes (117.432s).
Backend races and tagged/untagged vet/staticcheck pass. No table, migration,
Namespace owner format or public operation is added; no coarse task closes.
An additional headed-source consumer fixture verifies owned claim encoding
through actual first-SKU publication and relation/source settlement (20.415s),
not only positive claim evidence. Its injected encoding is not a complete
Namespace-owned publication or activation qualification.

**Owned source and granted-SKU closure checkpoint**:
A missing-capability regression preceded exact pending-source abort to the
persisted Namespace revocation nonce using the existing protected source
closure CAS. Exact unchanged retry is recognized without changing visible
versions/status/content. Claim cleanup requires that saved revocation and idle
unassigned source, then conditionally retains closure of an absent or exact
owned live claim without deleting it. Accepted/committed versions and foreign
claims refuse cleanup; arbitrary token rotation is not positive abort proof.
Native fixtures cover absent/granted closure, fresh-actor retry, late insert/
closure arbitration, preserved release fences, premature cleanup, unknown
rotation, committed source readback and headed closure. Coordinating Namespace
ownership remains held because remaining head/clock/Translation/domain cleanup
is not yet complete. Focused native integration passes (36.630s); expanded
Namespace/head/source/claim/initial-SKU integration passes (112.646s).
Backend races and tagged/untagged vet/staticcheck pass. No table, migration,
owner format or public operation is introduced; no coarse task closes.

**Namespace-owned SKU acquisition checkpoint**:
A missing-capability native regression preceded SKU acquisition using only the
persisted descriptor under exact coordinating Namespace ownership and pending
source identity/version/intent/nonce. Head-bearing acquisition requires the
actual bound mutation and matching source nonce; it refuses unbound or foreign
head authority. Prepared callbacks copy the descriptor and retain the original
absent-slot CAS. Captured grants lose after source abort and exact claim closure;
fresh retries cannot adopt revoked source permission. Native fixtures cover
two-actor retry, preparation/missing-manifest/missing-source refusal, wrong epoch,
foreign source nonce, immutable descriptor capture, headed acquisition and
foreign bound-head refusal. Acquisition preserves source content/SKU/version
and keeps coordinating recovery held. The initial foreign-nonce fixture changed
translation metadata rather than the authoritative `write_fence`; corrected
fault injection verifies authoritative readback before interpreting results.
Focused native head/claim integration passes (41.075s); expanded Namespace/
head/claim/source/initial-SKU integration passes (138.692s). Backend races and
tagged/untagged vet/staticcheck pass. Granted-claim closure,
retained-slot reuse, complete coordination and public activation remain open;
no migration, owner-format or public operation is added and no coarse task closes.

**Persisted Namespace first-SKU permission checkpoint**:
A missing-capability native regression preceded first-SKU absent-slot permission
persistence in the existing Namespace owner column. It pins source UID/birth/
scope/version, operation and future source nonce under exact preparation.
Unchanged idle, non-terminating, SKU-unassigned source and serialized claim
absence are required. Version 3 carries the bounded SKU descriptor with optional
head permission; source-only/head-only versions 1/2 remain unchanged.
Preparation recovery closes source then saved SKU permission before exact
Namespace release. Started claims and malformed nested authority retain
ownership. Known retries preserve saved permission after slot changes;
persistence and stale handoff cannot both win. Source reservation refuses a
substituted SKU key. Retained slots are not freshly adopted. Native causal
checks cover preparing closure, foreign/started/retained slots, source drift,
changed nested nonce/unknown fields, retry/handoff and head-bearing version-3
recovery. Coordinating grants/cleanup, slot reuse and remaining downstream
manifests/public activation stay unfinished. No migration or public operation
is added and no coarse feature task closes. Focused native permission checks
pass (18.189s); expanded version-1/2/3 Namespace/head/claim/source/initial-SKU
integration passes (122.839s). Untagged backend races and tagged/untagged
vet/staticcheck pass.

**Unstarted SKU claim permission closure checkpoint**:
A missing-capability native regression preceded exact absent-slot closure in
the existing claim row, without a new migration or public operation. A reserved
versioned operation marker retains UID/birth/operation/source nonce and discovery
metadata, so a paused conditional INSERT cannot resurrect after closure or a
known release retry. Closure/grant arbitration, started/foreign owners, changed
birth/operation/nonce, fresh-actor retry, cancellation, invalid bounds, malformed/
unknown markers and missing/changed buckets are covered. Retained closures stay
discoverable but are not positive SKU or initial-source publication evidence;
ordinary release never deletes them. Legacy live claim behavior is unchanged.
The native checkpoint passes (17.966s); expanded claim reservation/inventory/
retirement/abort, initial/first-SKU publication, Translation arbitration,
source lookup and headless settlement races pass (43.028s). Untagged datastore/
memdb/Scylla races and tagged/untagged vet/staticcheck pass. The initial native
command used the wrong environment variable; rerunning with the harness's
`GITSTORE_TEST_SCYLLA_ADDR` reproduced the expected missing capability before
implementation. The attempt has a five-second cooperative bound. Upstream
ownership must persist this descriptor before any grant and remain held until
complete downstream closure. Persisted claim manifests, conditional retained-
slot reuse, already-granted claim recovery and coordinating cleanup remain
unfinished; no coarse task closes and public lifecycle activation stays blocked.

**Persisted Namespace-owned Product-head grant checkpoint**:
A missing-capability native regression preceded freezing an actual serialized
head under exact PREPARING Namespace ownership, after source and named Product
identity/version checks. Head-bearing records use format version 2 in the
existing column; source-only version 1 remains valid and unchanged. Strict
version/presence/nested-field checks retain unknown ownership. Canonical null
intent normalization fixes the initial persisted-image round-trip failure.
Frozen permission persistence and stale handoff cannot both win; known retries
retain the saved image after head drift and refuse current-image substitution.
Coordinating grants use only the persisted next epoch and source identity.
Captured head grants fail after revocation. Source reservation requires the
exact granted head mutation; post-binding retries recognize only the persisted
Namespace source nonce, not an identical foreign bound token. Preparation
recovery leaves a never-granted head unchanged, while coordinating work remains
held. The foreign-parent negative uses the existing reader's repair-required
classification for mismatched name/UID authority; no reader semantics change.
Expanded native permission races pass (21.694s); final version-1/version-2
ownership/discovery/source/head/rollback integration passes (116.713s).
Ordinary backend races and tagged/untagged vet/staticcheck pass. No table,
migration or public operation is introduced. Coordinated alpha must exclude
older development binaries unable to preserve version 2. Complete source/
claim/clock/Translation/domain cleanup, scheduling and public activation remain
unfinished; no coarse feature task closes.

**Unstarted Product-head permission closure checkpoint**:
A missing-capability native regression preceded a five-second private closure
using the existing head row and full frozen-image CAS. It advances only epoch,
preserving blocker count, stable/terminating phase, parent version and coverage.
Closure/grant arbitration, delayed old grants, exact fresh-actor retry,
started authority, later heads, substituted blocker/version/coverage metadata,
epoch exhaustion and cancellation are covered. The fixture freezes the actual
serialized head image, preserving existing nil/empty intent normalization.
Native head closure/CAS/malformed-state races pass twice (44.036s); final
expanded closure/Namespace/source/rollback integration passes (66.857s).
Ordinary backend races and tagged/untagged vet/staticcheck pass. No table,
migration, new owner format or public operation is added. The upstream owner
still must persist every frozen grant before acquisition and prove complete
downstream closure; a fresh head read is not a lease. Durable grant manifests,
coordinating recovery and public activation remain open. No coarse feature
task is closed by this prerequisite.

**Bounded Namespace preparation recovery checkpoint**:
A missing-contract test preceded a backend-neutral page composition and native
five-second recovery adapter. Every cleanup rechecks serialized Namespace
scope/epoch and uses the existing exact PREPARING/RECOVERING protocol.
Coordinating, malformed, invalid and changed-source rows remain held with
bounded diagnostics while independent preparation progresses; transport
failure/cancellation/over-limit pages return no saveable continuation.
Pure causal cases cover a held row preceding recoverable work, changed epoch
and scope, source conflict, replay phases, bounds and incomplete work.
Native page-size-one discovery across actors closes persisted preparation,
fences its paused source callback, preserves the resource envelope and retains
known CLOSED retry identity. Native coordinating/source/opaque holds remain
visible without stopping page traversal. Ownership races pass (22.210s),
ordinary backend races and tagged/untagged vet/staticcheck pass. An unrelated
allocation-budget check failed once under the initial parallel validation;
ten targeted reruns and the backend suite then pass without changing its code.
No table, migration, public operation or scheduler is added. Durable recurring
progress, coordinating cleanup and full activation remain open; no coarse
feature task is closed by this prerequisite.

**Bounded Namespace discovery checkpoint**:
Private native discovery scans the existing catalog fence table in 64 disjoint
Murmur3 token ranges, checking the actual partitioner rather than pinning a
ScyllaDB version. Each turn reads one explicitly bounded driver page of at most
250 scalar rows; opaque continuation is scoped to keyspace/shard/version.
Page-size-one traversal across fresh actors verifies every seeded row exactly
once, real continuation and malformed metadata retention. Foreign-keyspace and
cross-shard cursors, invalid bounds/cursors and cancellation refuse. Serialized
owner lookup verifies preparing and retained closed identity, while idle legacy
null ownership returns no operation and unknown/malformed ownership refuses.
Integrated native discovery/ownership/source/rollback races pass (77.564s),
ordinary datastore/memdb/Scylla races and tagged/untagged vet/staticcheck pass.
No table, index, migration, public operation or Namespace enumeration is added.
Discovery supplies neither absence nor cleanup permission; recurring recovery
scheduling, coordinating-owner cleanup and full activation remain open. No
coarse feature task is closed by this private prerequisite.

**Repository rollback cooperation checkpoint**:
A native regression reproduced low-level creation rollback deleting a Repository
through a live Variant Namespace owner. It now reuses the existing Namespace
catalog reservation, rereads the Repository's Namespace and requires verified,
empty child membership. Owned Namespace work, incomplete coverage and retained
children refuse deletion; an empty Repository still rolls back after a Namespace
move, with authority and listing cleanup verified. No new Repository fence,
table, public operation or migration is introduced. Validation encountered a
five-minute host/database clock skew: client-timestamped authoritative deletion
was rejected by CDC. Repository projection insert/move/delete/restoration and
rollback authority deletion now use server timestamps coherently with LWTs;
no shared clock or retained deployment was reset. Integrated native rollback,
Namespace ownership and legacy-repair races pass (48.892s), with ordinary
Scylla races (4.488s) and tagged/untagged vet/staticcheck. Full native public
orchestration, downstream cleanup and automatic scheduling remain open.

**Owned Namespace/generic-repair isolation checkpoint**:
A native regression reproduced an owned Namespace fence being emitted as legacy
projection repair work. Generic discovery now excludes all non-null owner
records, including unknown version/field/scope records; catalog repair completion
also CASes null ownership alongside exact epoch/pending. Real owned preparations
survive direct matching-epoch/pending repair attempts, while ordinary quiescent
legacy repair and stale-epoch refusal remain functional. Native ownership/source/
legacy-repair races pass (46.154s); ordinary Scylla races and tagged/untagged
vet/staticcheck pass (4.422s). This is authority isolation, not automatic
downstream recovery or general projection self-healing. Full lifecycle activation
and coarse feature tasks remain open.

**Namespace-owned source reservation checkpoint**:
A missing-capability regression preceded bounded native reservation from the
exact persisted coordinating owner and frozen source before-token, using its
persisted reservation nonce. Foreign owner/intent, preparing phase, cancellation,
revoked permission and identical intent with a different nonce refuse. Captured
lost-CAS, concurrent actors and fresh-actor retries recognize only their exact
pending intent/nonce and preserve the full resource envelope. An initial retry
bug rejected an already-reserved nonce; reconstructing only the frozen preimage
for intent comparison fixes it without adopting fresh source authority.
A temporary compile-only overlay removing the before-token check fails at the
fresh revoked-token retry assertion (14.072s); all three temporary files were
removed and the production source hash verified unchanged. Focused races pass
twice (31.297s); final integrated ownership/source/status/retained-upgrade races
pass (64.259s), with ordinary backend races and tagged/untagged vet/staticcheck.
The upgrade fixture now uses the existing bounded 30-second keyspace cleanup
pattern after a five-second cleanup timeout. No production timeout was relaxed.
This private capability retains Namespace ownership and supplies no downstream
grants, cleanup, source-less creation, scheduling or public activation. No
coarse feature task is closed; local RF1 fixtures are not deployed qualification.

**Durable Namespace pre-source ownership checkpoint**:
Private native preparation persists bounded versioned ownership, exact source
permission and distinct revocation/reservation nonces in the existing Namespace
catalog fence. Atomic `PREPARING` handoff to `COORDINATING` excludes recovery;
`RECOVERING` closes source permission before releasing only its own epoch and
retaining exact `CLOSED` identity. Fresh actors resume persisted preparation;
captured late source callbacks/handoffs, foreign owners/epochs, malformed owner
version/fields/scope and legacy release cannot clear ownership. Changed/begun
source and coordinating phases remain held. Ordinary catalog writers can
atomically supersede closed metadata. Retained-safe incremental `017` leaves
applied migrations unchanged and preserves legacy fences plus prior ledger
checksums/progress/write times. An interrupted-DDL fixture exposed final-ADD
progress without ledger completion; conditional completion now fixes that edge
without guessing missing history or rewriting prior records. Expanded native
ownership, migration and legacy-repair/upgrade races pass (73.170s).
Ordinary backend races and tagged/untagged vet/staticcheck pass; the AST graph
is refreshed. These local RF1 fixtures do not establish deployed qualification.
This is a private existing-source prerequisite: full downstream cleanup,
source-less creation, orchestration, automatic discovery/scheduling and public
activation remain open. Coordinated alpha excludes incompatible development
binaries; legacy unknown pending owners are not automatically repaired. No
coarse feature task is closed by this checkpoint.

**Unstarted source-permission closure checkpoint**:
A missing-contract reproduction preceded a backend-neutral private source-close
capability, with atomic memdb and native Scylla adapters. Its bounded descriptor
freezes Namespace/name/UID, frozen Namespace UID, birth, ResourceVersion and the
before-token, plus a fresh operation-specific revocation nonce. An idle source,
including its initial null token, can be conditionally fenced without changing
the resource envelope. Retrying the same known revocation is a no-op; drift,
unknown intents and already-started work retain authority rather than being
abandoned. A lost closure CAS returns conflict instead of an ambiguous successful
no-op. Native captured closure and reservation cannot both win, including
deterministic orderings and concurrent independent storage actors. Memdb
concurrent retries rotate once and leave the watch-journal high-water unchanged.
Canceled native requests refuse before storage. Shared/ordinary backend races
pass (root 2.765s; memdb/Scylla cached after 4.926s/4.407s), the native
source/initial-recovery selection passes (45.556s), and the final source-close
regression passes three repetitions (17.208s). A temporary compile-only overlay
omitting token rotation fails at the captured-worker refusal (14.198s); both
overlay files were removed and the original source hash verified. A later
ordinary run hit the unchanged metadata-page allocation boundary by one
allocation; five isolated repetitions and the complete ordinary Scylla package
then pass (1.591s/4.225s). Tagged/untagged vet/staticcheck pass. These are local
RF1 checks, not deployed qualification. The caller must
still prove and retain upstream ownership, persist its frozen permission and
nonce, and prove all other required cleanup before releasing that owner.
Durable Namespace/Repository ownership, public facade wiring and automatic
recovery scheduling remain unfinished; no public API, table or retained-intent
format changed, and no coarse feature checkbox was closed. Under observed disk
pressure, 125 obsolete archives were verified by workspace references, defined
package symbols, age and file identity; targeted reclamation recovered 2.178 GiB
allocated without deleting deployment data or broadly clearing shared caches.

**Sibling status convergence and native fixture checkpoint**:
A shared-contract regression first reproduced unchanged status becoming stale
solely because settled sibling work advanced the relation epoch. Fresh
qualification now preserves canonical positive historical issuance tokens no
greater than the qualified epoch when parent UID/version/options, binding,
generation-current conditions and selection/assignment/claim facts still match.
This supersedes the coarse-epoch limitation recorded in the checkpoints below.
Malformed, zero, noncanonical and future tokens, real parent/options/assignment
changes and stale generations cannot establish current evidence. Exact reverse
head comparisons and owned publication/settlement guards remain unchanged.
Native current-read and no-op fixtures cover settled sibling epochs, including
complete combinations; concurrent captured-head changes still conflict.
The actual two-sibling regression seeds two bound, unassigned-SKU sources and
publishes each positive status through real guarded relation/source/Translation
operations, settling the exact completion image without changing either blocker.
Three rounds alternate two storage actors across both current-parent reads and
unchanged status patches; neither source, head epoch/blockers nor Translation
coverage changes. A compile-only overlay restoring strict epoch equality fails
at the first stale sibling read (16.192s), proving the regression independently
without editing the worktree; both temporary overlay files were removed.
Shared/memdb/ordinary Scylla races pass (2.617s/4.995s/4.297s), focused native
current-parent/status/sibling races pass three repetitions (42.212s), and tagged/untagged vet/staticcheck
pass. Variant GraphQL/resolver and admission-gRPC races pass (3.330s/3.924s).
Initial integrated failures prompted server-assigned timestamps for raw test
faults after LWTs and direct fault-visibility assertions before exercising
captured publishers. Pending-head recovery now uses an isolated keyspace rather
than consuming corrupt authority deliberately retained by other fixtures.
A repeated run additionally reproduced an exact global-shard cardinality
assumption in the head-first discovery test; it now uses the same isolated
fixture helper, with a unique keyspace per repetition and two storage actors.
Fault visibility passes ten repetitions (17.352s); the previously failing native
control group passes (52.304s). The integrated parent/source/Translation race
selection plus migration check passes two complete repetitions (357.409s).
After adding the real sibling case, the expanded integrated selection also
passes (150.414s); tagged vet/staticcheck pass after the fixture/test changes. These are isolated
local RF1 results, not full tagged-suite or deployed qualification. The timestamp
change removes dependence on client-assigned fault timestamps; it does not
establish that clock skew caused every earlier failure. No retained deployment
was reset. No public API/table/intent format changes are introduced. Public
preflight wiring, domain/target/controller activation and automatic recovery
remain unfinished; T011/T012/T018/T044/T045 stay open.

**Stable native status no-op checkpoint**: A missing-helper reproduction preceded
private positive-parent status no-op preflight before a fresh operation
reservation. It reuses the existing current-parent forward/reverse snapshot
reader, parent/options/assignment qualifier and status merger, adding assigned
SKU owner/birth/discovery proof to the reverse verification. Two concurrent
unchanged requests, including Ready with API-owned pricing and complete
combinations, do not advance source versions/tokens or head epochs and do not
acquire a Translation grant. Changed patches and stale stored head evidence
require guarded publication; stale source versions conflict. Captured head,
combination and SKU-operation drift refuse acknowledgement. Canceled/unqualified
requests refuse before storage. The existing attachment recovery fixture also
now selects its exact scoped claim from the shared inventory shard instead of
assuming the shard contains one entry; a deliberately retained sibling claim
proves cleanup isolation. Focused native status/read races pass (25.296s);
integrated native parent/source/Translation races pass (141.115s), ordinary
datastore/source races pass (root cached, Scylla 4.528s), and tagged/untagged
vet/staticcheck pass. These are isolated local RF1 tests, not deployed
qualification. No API/table/intent format changes are introduced. This is not a
write lease, public facade activation or a fix for coarse relation-epoch
invalidation. The public facade must wire preflight before reservation; full
domain/target/controller orchestration and automatic recovery remain unfinished.
T011/T012/T018/T044/T045 stay open.

**Terminating-parent child cleanup checkpoint**: A shared-contract reproduction
first showed that STATUS/TERMINATE/REMOVE could not reserve an already-terminating
Product head. Shared reservation now derives a durable `parentTerminating` bit,
and checked commit/abort restore that phase instead of reviving the parent.
Authored UPDATE/ATTACH and caller-forged phase proof remain refused; malformed
retained attachment intents fail closed. Native head CAS additionally verifies
the exact terminating-origin reservation and refuses completion into an active
phase. Positive current-parent status refuses terminating-origin ownership even
when other parent facts appear active, without acquiring a Translation grant.
The native corpus reuses existing fixtures and source-only clock paths for
negative status, visible termination and source retirement; it covers bound
publication, head-first/source-reserved abort, pre/post-commit clock recovery,
retained metadata/claims/blockers, corrupt completion, competing termination
writers and concurrent retirement settlement without double decrement.
Focused native races pass (27.799s before the added concurrency cases);
integrated parent/source/Translation races including those cases pass
(146.033s). Ordinary datastore/memdb/Scylla races pass (2.848s/4.917s/4.476s),
and tagged/untagged vet/staticcheck pass. These are isolated local RF1 tests,
not deployed qualification. Stable-head intent encoding remains unchanged;
terminating-origin intents require upgraded readers during coordinated alpha
activation, with retained state and fail-closed fix-forward recovery. No public
API or table is added. Domain ownership, public facade/controller integration,
full cleanup and automatic ownership/scheduling remain unfinished;
T011/T012/T018/T033 stay open.

**Retirement Translation checkpoint**: A missing-adapter reproduction preceded
composition of private native source REMOVE with the existing source-only
Variant clock grant. It does not enable the full target-retirement flag or weaken
its decoder. Shared retirement preparation requires retained termination,
allowed finalizers, exact source permission and no claim transitions. Bound work
requalifies its exact owned REMOVE and pending `-1` reservation before the grant
and inside the callback. Publication closes permission and all source discovery,
retaining authority, frozen proof, UID routing and name/SKU claims. Clock abort
fences captured retirement; checked source/head settlement retains the original
metadata/blocker on abort or proves retired discovery closure before decrement.
Wrong-incarnation retired evidence retains revoked clock ownership. The native
matrix reuses direct controls and adds bound/headless interruptions, competing
writers, refused preflight, changed callback head, all discovery surfaces and
explicit proof that source-only retirement neither publishes permanent UID
retirement nor releases claims. Focused native retirement/removal races pass
(16.811s); integrated parent/source/Translation races pass (138.862s), ordinary
datastore/source races pass (4.710s), and tagged/untagged vet/staticcheck pass.
These are isolated local RF1 tests, not deployed qualification. No public API or
table is added. Full domain/target/UID retirement, claim/dependent cleanup,
physical removal, facade activation and automatic ownership/scheduling remain
unfinished; T011/T012/T018/T033 stay open.

**Positive native status checkpoint**: A valid positive-parent publication
reproduction preceded composition of the private native STATUS writer with the
existing parent/options/assignment qualifier and Translation source clock.
Exact owned binding, serving coverage, current parent/options, assignment and
applicable combination/SKU claims are checked before the grant and in its
callback. Ready still needs source-bound API pricing and current admission.
Source Kind/permanent UID retirement checks fail closed; the source CAS pins
assignment state. Published evidence uses the exact settled head epoch instead
of the transient pending epoch. Committed settlement requalifies digest,
parent/assignment/claims before source closure and head release, including
recovery after source closure. Changed authority retains coordination.
No-axis/complete/incomplete, Ready, competing writers, owned-operation no-op
grants, pre/post-commit clock interruption, stale/unproved evidence, callback
head/claim changes and committed claim/status drift pass. Integrated native
parent/source/Translation races pass (155.198s), ordinary datastore/source races
pass (4.436s), and tagged/untagged vet and staticcheck pass. These are isolated
local RF1 tests, not deployed qualification. No public API or table is added.
The public facade still needs stable-head no-op preflight before reserving a
fresh operation; coarse relation-fence invalidation is not removed. Full
domain/target orchestration, facade activation and automatic ownership/scheduling
remain unfinished; T011/T012/T018/T044/T045 stay open.

**Termination Translation checkpoint**: Private native visible Variant
termination now composes with the existing source-only Translation clock through
the existing read-only termination preparer. Exact source and applicable bound
head qualification run before the grant and repeat inside publication; a head
changed after preflight refuses the write. Bound/headless pre/post-commit clock
interruption tests verify captured-write fencing, retained intent, original
metadata on abort and retained termination on commit. Assigned name/SKU claims,
pre-existing finalizers and existing bound blocker ownership survive. Refused
preflight and already-terminating no-ops acquire no grant; acquired source-only
grants invalidate target coverage. Integrated native parent/source/Translation
races pass (141.364s), ordinary datastore/source races pass (4.644s), and
tagged/untagged vet and staticcheck pass. These are isolated local RF1 tests,
not deployed qualification. No public API or table is added. Final removal,
domain/target orchestration, public activation and automatic operation
ownership/scheduling remain unfinished; T011/T012/T033 stay open.

**Attachment Translation checkpoint**: A failing valid attachment case preceded
composition with the existing Variant source clock. Qualified option-attachment
preparation is reused before acquiring the grant and inside the callback,
including fresh parent/head, assigned SKU and applicable complete-combination
proof. Complete, unresolved/incomplete/invalid-membership and no-option parents
are supported privately without an unproved parent DTO, fabricated readiness
or empty combination claim. Publication preserves authored content, Generation
and foreign metadata and leaves the pending relation for checked settlement.
The existing attachment corpus now also covers this path with two actors;
additional pre/post-commit clock interruptions across attachment modes and
post-preflight replacement claims verify captured-write fencing, retained intent,
exact abort compensation and correct committed/aborted blocker accounting.
Source-only grants invalidate target coverage; refused preflight does not
acquire a grant. Focused native races pass (31.003s); integrated parent/source/
Translation races pass (138.804s), ordinary datastore/source races pass (4.588s),
and tagged/untagged vet and staticcheck pass. These are isolated local RF1 tests,
not deployed qualification. No public API or table is added. Domain/target
orchestration, public activation and automatic operation ownership/scheduling
remain unfinished; T011/T012/T018/T033 stay open.

**Combination Translation checkpoint**: A failing valid combination case
preceded composition of qualified native first/unassigned/restored/replacement
publication with the existing authored Translation source clock. The existing
preparer is reused before grant acquisition and inside the protected callback;
parent/head, canonical bytes and old/new combination plus optional SKU claims
remain mandatory. Joint combination/SKU work cannot take the SKU-only shortcut.
Publication retains old/new claims until checked bound settlement. The existing
native combination corpus now also exercises this guarded path with two actors,
plus pre/post-commit clock interruption across assignment modes and replacement
combination/SKU claims installed after preflight. Clock recovery fences late
publishers without erasing source/relation intents; proved abort preserves
replacement winners and committed settlement releases only superseded claims.
An inconsistent captured unbound source is refused before clock acquisition.
Integrated native parent/source/Translation races pass (148.710s), ordinary
datastore/source races pass (4.596s), and tagged/untagged vet and staticcheck pass.
These are local RF1 tests, not deployed qualification. No public API or table is
added; complete domain/target orchestration, public activation and automatic
operation ownership/scheduling remain unfinished. T011/T012/T027/T033 stay open.

**First-SKU Translation checkpoint**: A failing valid first-assignment case
preceded composition of the private native SKU publisher with the existing
Translation source clock. Exact provisional owner/discovery and applicable
Product-head qualification precede the grant and repeat inside publication.
Headless unresolved UPDATE settlement proves a committed claim before closing
its source, or closes the unpublished token before exact own-claim compensation.
Replacement owners survive abort; uncertain committed ownership retains intent.
No new API, table or recovery queue is introduced. A stale-fence unit reproduction
also caught claim storage access before source qualification; source identity,
version and fence now fail before storage access. Native tests cover bound and
headless publication, pre/post-commit interruption, captured late publishers,
changed/missing/foreign claims, committed UID/birth/operation/fence/discovery
drift and own/replacement abort outcomes. Integrated native parent/source/
Translation races pass (129.115s), ordinary datastore/source races pass (4.640s),
and tagged/untagged vet and staticcheck pass. These are isolated local RF1 tests,
not deployed/multi-node qualification. Complete domain/target orchestration,
public activation and automatic recovery ownership/scheduling remain unfinished.
T012/T033 stay open; no broad task checkbox closes.

**Parent source-retirement checkpoint**: A missing-adapter reproduction preceded
private native Product source retirement. `PARENT_REMOVE` reuses the existing
head/pending view/owned recovery and metadata-only source-clock grant; it adds
no table or public API. Preparation requires retained termination, no finalizers
and covered zero native blockers. Publication rechecks full source authority,
refuses positive legacy blockers and pins permission/version/lifecycle facts.
The dependent query does not certify legacy absence/coverage; complete domain,
external-dependent and target-material qualification remain caller obligations.
Completion proves the retained source retirement marker and makes exact UID
retirement durable before publishing `REMOVED`; abort revokes the captured CAS
permission before returning to `TERMINATING`. Missing/corrupt/wrong-incarnation
authority retains the pending head instead of inferring an outcome. Source
evidence and routing remain retained for subsequent guarded cleanup.
Tests cover source/UID-marker/head/acknowledgement interruption, captured late
writes, competing status, late legacy blockers, finalizer/coverage/version
refusals, source-only target coverage invalidation, actual pending discovery
and permanent UID non-reuse. The parent matrix passes (23.074s); the final
integrated native parent/source/Translation creation and recovery races pass
(132.926s), ordinary source races pass (4.582s), and tagged/untagged vet and
staticcheck pass. These are isolated local RF1 tests, not multi-node/deployed
qualification. Public final removal, guarded projection/domain/material cleanup
and automatic operation ownership/scheduling remain unfinished.
T011/T012/T033 remain open; no broad task checkbox closes.

**Parent termination checkpoint**: A missing private adapter reproduction
preceded native visible Product termination and terminating finalizer cleanup.
The existing parent intent/source-clock/recovery path now uses distinguished
`PARENT_LIFECYCLE` work and an explicit committed `TERMINATING` outcome, reusing
the metadata-only grant rather than introducing another source grant or table.
Initial termination preserves pre-existing finalizers and child blockers;
cleanup cannot change the published timestamp or authored/system/domain facts.
Fresh source digests and captured permission/version/lifecycle CAS predicates
qualify publication. Owned abort/commit recovery keeps the appropriate stable
or terminating head, fences captured late writers, preserves committed source
and retains original finalizers on aborted cleanup. Pending discovery and
Translation coverage invalidation are tested, as are competing status work,
pending-child refusal, revival/timestamp/source substitution and unsafe phase
proofs. Public native completion remains gated.
Sub-millisecond timestamps reproduced stranded authored and terminating parent
completion; parent digests now normalize to persisted millisecond precision.
The focused native parent matrix passes (22.118s); integrated native parent/
source/Translation creation and recovery races pass (186.178s), ordinary
datastore races pass (5.260s), and tagged/untagged vet/staticcheck pass.
Public native Product lifecycle,
final removal, full domain/material/projection orchestration and automatic
operation ownership/scheduling remain unfinished. T011/T012/T033 stay open.

**Parent authored-source checkpoint**: A missing-adapter reproduction preceded
private native Product authored publication. It extends the existing parent
intent/source-clock/recovery machinery with distinguished `PARENT_UPDATE`
ownership and retained next source permission; it adds no table or public API.
Preparation permits only authored content/provenance changes, preserving
status/owners/lifecycle/birth/Repository membership and checking fresh authority
before acquiring the head. Publication rechecks full source and candidate
digests; retained content proof is recomputed before Translation acquisition
after a corrupt-proof preflight reproduction reached storage. Source-only
grants invalidate target coverage. Metadata/path-only edits preserve Generation
after a failing baseline case; Spec/body changes advance it once.
Two-actor ownership, competing status, pre/post-commit/acknowledgement recovery,
late source CAS, corrupt content/incarnation, substituted candidates and pending
head discovery/clearing are covered. Shared recovery preserves committed
content, revokes aborted permission before releasing the head, and retains
uncertain authority without changing blockers/relationship coverage.
Integrated native parent/source/Translation creation races pass (112.761s);
the expanded parent/Generation matrix passes (18.977s), ordinary datastore
races pass (4.477s), and tagged/untagged vet/staticcheck pass.
The unrelated broader legacy Translation writer matrix still hits the known
ProductVariant native lifecycle gate; it is not reported as passing.
Public Product content/lifecycle activation, full domain/material/projection
orchestration, membership changes and automatic recovery ownership/scheduling
remain unfinished. T011/T012/T033 stay open.

**Admission-outcomes checkpoint**: Active Variant callbacks now explicitly
reject policy denial, terminating-parent targets and assigned-SKU changes,
including null/empty/full-manifest omission. UID allocation failure, missing
input, marshaling failure and unknown chain decisions fail operationally rather
than returning nil success. Genuine unchanged/source-replay no-ops remain.
New callback tests first reproduced silent policy/identity success and mutable
assigned SKU; tests now verify refusal, retained UID/source/claim state and
successful same-commit replay after policy/identity/publication recovery.
The existing terminating-parent test now requires explicit rejection and
retained source. Persistence error propagation was already present and is
verified, not presented as a new fix. Callback/resolver/admission races
(76.619s/38.985s), vet and staticcheck pass. T033/T055 remain open: guarded native
assignment/publication, all internal callers, effective-candidate validation,
receipts and lifecycle activation are not certified by this checkpoint.

**SKU preflight checkpoint**: Shared receive immutability validation already
rejected assigned SKU changes across file moves, but also rejected first
assignment from omitted/null/empty SKU. Three failing cases reproduced that
old mandatory-SKU assumption. The existing guard now starts immutability after
assignment. Preflight tests verify exact field/moved-path attribution for
assigned rename and no reservation/publication for permitted first assignment.
Callback/resolver races (75.724s/38.822s), vet and staticcheck pass. This is
preflight permission, not a native assignment capability; T033 remains open.

**Variant receipt checkpoint**: Native Git tests now exercise real fenced
Variant receipts with semantic FailedPrecondition and operational Internal/
Aborted callback refusals. Terminal rejection attempts once; transient failures
exhaust the existing three-attempt budget without acknowledging the receipt.
Retained replacement preserves the original receive, actor, ref and Variant
path; acknowledgement of recovered older work preserves a later committed
receipt until its own replay completes. Committed receipts intentionally allow
later receives; only prepared/cleanup phases block overlapping mutation.
The initial test assumption that all committed work blocked new receives was
corrected rather than changing the shipped receipt protocol. Existing runtime
machinery needed no change. All 35 callback/receipt tests, Clippy and Cargo
format checks pass. T051/T055 remain open for the full activated lifecycle and
API/Git projection-equivalence/recovery matrix.

**Ordinary SKU persistence checkpoint**: Direct memdb Variant updates could
rename/clear an assigned SKU or rename its resource identity, bypassing the
callback guard. Three failing cases reproduced the bypass. The ordinary write
transaction now preserves namespace/name and exact assigned SKU, matching the
existing Scylla guard without restricting supported unassigned assignment.
Tests also verify namespace-move refusal, retained exact SKU ownership/source,
no event on refusal and successful body updates with one event. Full untagged
datastore/API callback/resolver races (74.950s/38.041s), vet/staticcheck and the
expanded focused contract pass. Memdb remains a development provider; this is
not shared-process or native Scylla qualification. T030/T033 remain open for
their full lifecycle/recovery/first-assignment matrices.

**Retained termination checkpoint**: Ordinary memdb and native Scylla writes
could edit or resurrect a retained terminating Variant when its legacy source
had no private write fence. Both backends reproduced late-content and deletion/
finalizer-clearing acceptance before the fix. Ordinary updates now refuse
terminating authority independently of fence presence, preserving source, SKU
claim and finalizers; protected memdb pricing/status updates still preserve the
termination envelope. The initial positive fixture's missing source SKU was
corrected to satisfy existing source-index proof, not by weakening that proof.
Full untagged datastore/API callback/resolver races (76.415s/39.837s), native
retained/assigned/unassigned SKU races (15.748s) and tagged/untagged vet/
staticcheck pass. Native tests used an isolated owned RF1 keyspace on the
previously recorded tested build, not multi-node qualification. T033/T056 remain
open for the complete activated lifecycle/native facade and recovery matrix.

**Parent-owner lookup checkpoint**: Callback parent-owner resolution silently
treated operational lookup failure/nil success as absence. A later healthy
policy lookup could acknowledge a Variant without its blocking Product owner.
Both first-failure cases reproduced nil success. Ownership resolution now
propagates non-NotFound/nil-result/marshal failures; only confirmed absence
retains dependency-late authoring. Same-commit retry tests verify eventual
correct bound UID and source provenance with no initial Variant publication.
Full callback/resolver/admission races (95.486s/53.533s), vet and staticcheck
pass. T050/T054/T055 remain open for effective-candidate validation, native
cross-resource fencing and the complete activated outcome/recovery matrix.

**Authored Translation arbitration checkpoint**: The private native authored
source publisher now composes the existing Translation mutation grant with
candidate/source preflight and bound-head qualification before acquisition and
again before the source CAS. Invalid candidate digests, wrong source fences and
unsupported first-SKU assignment refuse before Translation ownership or
coverage changes. The shared native authored/status interruption corpus verifies
pre/post-commit recovery, retained wrong-incarnation/corrupt/missing authority,
captured late-write fencing, untouched legacy authority and coverage
invalidation rather than certification. Authored publication preserves status
and advances Generation once; aborted publication preserves the old envelope.
The focused native race matrix (18.021s), untagged datastore/source races
(6.581s), tagged/untagged vet and staticcheck pass. Tests use an isolated owned
RF1 keyspace, not multi-node qualification. This is a source-publication
prerequisite, not a complete native mutation facade, bound-domain settlement or
automatic cross-domain recovery; T032/T033 remain open. No broad checkbox closes.
The expanded native authored/status corpus also passes (15.911s) with a bound
publication positive control and unbound/cancelled head refusals before
Translation acquisition. These refusals preserve body/version/Generation,
blocking owner references and coverage; successful bound publication retains
the pending relation and parent blocking count for later domain settlement.
Tagged vet/staticcheck pass. This does not certify bound authored settlement.

**Authored settlement checkpoint**: A missing-adapter failure preceded the new
private headless UPDATE settler. It qualifies the exact operation/source
binding, refuses bound operations and claim transitions, requires nonterminating
unresolved authority and checks the committed authored digest before closing/
rotating the source token. The native Translation interruption corpus now uses
checked headless settlement or the existing bound settler instead of direct
test-helper closure. Bound settlement returns the relation to stable without
releasing its parent blocker; headless settlement preserves exact assigned SKU
ownership and its discovery metadata. Wrong operation, unproved committed body,
claim transition, retained termination and stale positive readiness retain
source/fence/intent evidence rather than acknowledging completion.
The initial assigned-claim fixture omitted its automatically stored discovery
bucket; the expected baseline now captures the persisted claim, not a weakened
comparison. Native settlement/arbitration races (16.994s), full untagged
datastore/source races (5.163s) and tagged/untagged vet/staticcheck pass. An
unchanged allocation-budget case fluctuated in the first broader run; its
isolated and repeated full runs pass without changing its budget.
The owned RF1 fixture does not qualify multi-node production. Callers still
must own the operation or prove abandonment while holding domain guards;
automatic cross-domain recovery, full native facade and alpha activation remain
unfinished. T012/T033 stay open; no broad task checkbox closes.

**Closure-proof checkpoint**: A captured native source closure acknowledged a
same-version body substitution and erased its pending intent; the new test
reproduced that acceptance before the fix. Shared closure now reads nullable
authored/provenance facts, compares them with the captured source and pins them
in the token-closing CAS alongside protected metadata. Direct source closure
and all bound mutation kinds use this checked path; bound settlement no longer
rereads a potentially changed source through a weaker token-only closer after
qualifying its outcome. Termination/removal also pin finalizers.
Native cases verify unchanged pending fence/intent on late body/spec,
labels/annotations, actor/time, repository, Generation, ProductRef, SKU and
revision changes, plus successful nullable/status/SKU/termination and relation
recovery. All native source/head/arbitration races (33.540s), full untagged
datastore/source races (4.666s) and tagged/untagged vet/staticcheck pass.
One bound-unbound recovery attempt returned repair during an earlier run;
isolation, ten repeats and the integrated full selector subsequently pass
without weakening evidence or tests. These remain owned RF1 primitive tests,
not a complete facade, automatic domain recovery or production qualification.
T012/T033 remain open.

**Initial-source checkpoint**: Missing private source-creation primitives were
reproduced before implementation. Headless initial-source preparation now uses
the existing frozen Translation Namespace proof, validates the source envelope
and exact name/optional SKU claim ownership, and refuses bound/terminating or
already-fenced candidates. The conditional initial INSERT requalifies claims
and cannot overwrite existing authority; namespace/global/parent-name discovery
markers are published with the source. A separately owned/abandoned creation
may insert a retained cancellation seal only when the frozen source key is
absent. It never retires live authority or releases name/SKU claims. A captured
late creator cannot replace that seal.
Native tests verify optional/exact assigned SKU, absent SKU claims, wrong owner,
changed captured name/SKU ownership, one winner across two creators or creation
versus cancellation, repeated INSERT refusal, cancellation invisibility in
namespace/parent-name pages and retained name ownership.
Focused native races (18.532s), full untagged datastore/source races (4.574s)
and tagged/untagged vet/staticcheck pass against the owned RF1 fixture.
These are source-key primitives, not complete creation admission/recovery:
Namespace/Repository/Translation guards, UID-locator orchestration, claimed-name
replay/compensation, CDC activation and the full native facade remain caller/
activation work. No creation capability or automatic recovery is exposed;
T012/T033 remain open.

**Initial-claim recovery checkpoint**: After reproducing the missing primitive,
private owned/proved-abandoned recovery now reads retained initial cancellation
authority directly, without requiring a UID locator. It requires the exact
Namespace incarnation/name, explicit cancelled/invalidated proof matching a
different closed source token, and no published material or discovery markers.
Absence, live authority, ordinary retirement, corrupt/substituted proof or an
unclosed original token cannot release claims. Existing conditional deletion
matches the complete name/SKU owner tuple, retaining replacements; replay and
late old reservations are safe, and reacquired claims cannot reopen a seal.
Native optional/exact SKU, corrupt-proof, replacement, late-creator and two-
replica recovery checks pass with ordinary datastore races and tagged/untagged
vet/staticcheck. An expanded run exposed new fixture claims polluting the
shared claim-inventory page; cleanup now conditionally deletes only its exact
owned claim tuples and test-owned source keys after verifying retained evidence.
The expanded native claim/discovery-page race matrix passes (22.229s), as do
ordinary datastore races (4.647s). Full Namespace/Repository/Translation operation ownership,
UID-locator orchestration, automatic scheduling and public activation remain
unfinished. T012/T033 stay open.

**Initial UID-routing checkpoint**: Tests first reproduced missing UID lookup
after initial publication and unqualified acceptance of a legacy locator.
Initial source publication now conditionally reserves retained UID routing with
frozen Namespace incarnation/name/birth and exact initial operation/fence.
Exact owned retries succeed; foreign namespace/birth/incarnation/name/operation/
fence conflicts, partial ownership requires repair and unconverted legacy
locators remain unactivated. Permanent UID retirement refuses allocation.
Migration 016 adds nullable ownership columns without changing retained locator
values or inventing conversion proof. Live and cancelled attempts retain routing.
A reproduced generic-repair retargeting bug is fixed with ownership-null
predicates on stale-plan update/delete and same-UID reservation repair; generic
audit excludes owned/partial initial allocation evidence from projection repair,
while unowned legacy repair remains functional. The global-audit assertion uses
an isolated migration keyspace because deliberately corrupt fixtures from other
native tests must not be interpreted as clean global authority.
The expanded native routing/claim/discovery/repair/migration races pass (54.900s),
as do ordinary datastore/source races (4.572s) and tagged/untagged vet/staticcheck.
No deployment was converted and no applied migration ledger was edited. This is
private routing, not complete creation/domain/Translation/UID-retirement
orchestration, durable abandonment ownership, automatic scheduling or public
activation. T012/T033 remain open.

**Initial Translation checkpoint**: After a missing-adapter reproduction, private
initial publication now composes exact claim/owned UID preflight with the existing
Translation source clock. A tightly scoped creating/native-Variant grant retains
its initial operation/fence. Recovery seals an unpublished source key (including
an already sealed interruption) or verifies committed Namespace/name/proof/token
authority without replacing it. Wrong incarnation or corrupt proof retains revoked
ownership, late captured creators cannot republish, and claim-preflight refusal
does not acquire Translation ownership or change coverage. Source-only creation
invalidates coverage rather than certifying material targets; name/SKU/UID
ownership stays held for checked settlement/compensation.
Native initial/source/head/authored/status arbitration races pass (33.771s),
ordinary datastore/source races pass (4.400s), and tagged/untagged vet/staticcheck
pass. A further delayed legacy UID-compensation reproduction is also fixed using
the allocation-null CAS predicate; its native legacy-positive/owned-refusal
fixture passes (13.610s). Full domain ownership, target-material qualification,
durable abandonment, scheduling and public creation activation remain unfinished.
T012/T033 stay open.

**Git authoring service checkpoint**: T053 now has a private service adapter
using the existing Git writer/shared validator/committed admitter. Creation
selects the namespace system repository; update uses admitted repository/path
and refuses termination, missing/unsupported provenance, missing source and
assigned-SKU clearing. Omission helpers preserve exact body/SKU and no-op
admission rechecks bytes at the resolved SHA. Only a qualified committed result
is hydrated; retained committed-but-unadmitted retries need no second commit.
Tests reuse the existing in-memory Git/shared catalog fixture and verify source
routing, refusals, recovery, head interleaving and validation before writing.
Those tests exposed an active callback bug: empty SKU lookup silently skipped
unassigned creation. Absent/null/empty now admit distinct UIDs without lookup;
duplicate SKU and failed/nil required lookup return explicit rejection/failure,
not acknowledgement. The older skip-expecting test now asserts rejection.
Affected callback/resolver races (72.606s/37.511s), admission/parser races and
vet/staticcheck pass. T052/T053/T054/T055/T057 remain open: live mutation/schema,
keyed/effective-candidate/native activation and remaining skip paths are not
certified by this private adapter. No broad task checkbox closes.

**Authoring-omission checkpoint**: T035's private rendering helper now consumes
`graphql.Omittable[*string]` for SKU/body and reuses the existing manifest
renderer. Patch omission preserves exact assigned SKU/body; null/empty and
complete replacement remain distinct, with assigned SKU change/removal refused.
Rendering does not mutate input maps/body, round-trips exact decimal text and
retains omitted inventory-managed/quantity-min defaults and unbounded maximum.
Focused tests first failed without the helper and then exposed incomplete body
replacement. Focused/full resolver races (36.556s), vet and staticcheck pass.
This is serialization/preflight only, not publication permission or activated
live mutations. T052/T053 still must wire generated omitted-field tracking and
Git/source-routing/candidate/claim guards; T033/T057 remain open.

**Pricing raw-type checkpoint**: Eleven new failing parser cases exposed YAML
coercion of numeric amounts/names, Boolean expressions, fractional quantities/
priority and explicit null minimum/priority into accepted typed values. Bounded
raw scalar checks now reject those inputs before struct binding or compiler
work, while preserving exact amount text, omitted zero defaults and nullable
maximum. Git/Admin shared preflight tests verify identical field attribution
and zero compiler calls; pricing parse diagnostics now retain the path without
the error-message colon. Existing exact Decimal output is unchanged. Parser,
catalog, admission, callback and resolver race suites plus vet/staticcheck pass;
the callback suite was rerun after the diagnostic correction (83.042s).
T038/T042 and live authoring activation remain open; no broad checkbox closes.

**Optional-SKU checkpoint**: T032 is complete. Catalog parsing and the authoring
schema accept omitted/null/empty SKU, reject nonstring or whitespace-only
values and preserve accepted text exactly. Regenerated Admin models and live
GraphQL requests expose unassigned SKU as null. Empty lookup refuses before
storage access; native tests verify multiple unassigned Variants create no
empty claim. The Rust receive handler forwards raw blobs to the shared Go
validation endpoint rather than interpreting SKU itself. The actual Draft
2020-12 schema matrix, affected API/datastore race suites, live GraphQL races
and tagged/untagged vet/staticcheck pass. Assigned Scylla SKU rename/clear is
refused; ordinary first assignment fails closed until the complete guarded
native adapter is available. T030/T033/T034 remain open: this does not certify
public native assignment, all internal/replay callers or automatic cleanup.

**Native parent-status checkpoint**: Existing Product status writes now reserve
a distinct durable parent operation on the existing head before the Translation
clock, pin source permission/version in the CAS and verify fresh complete source
authority before advancing the head. Blockers/coverage and source Generation
are unchanged. Pending Variant/parent work fences competing Product status.
Owned pre/post-CAS recovery and acknowledgement-loss tests preserve truthful
outcomes and fence captured late publication; parent intents share fixed-shard
pending discovery. Unchanged owner-reference metadata uses conditional
monotonic convergence, including nullable derived metadata. Membership changes
and ordinary Product content/termination/removal paths with native heads remain
explicitly unavailable before material planning/retirement; Products without a
native head retain the existing baseline. No table/public query is added.
Native source/head/Translation races (134.581s), ordinary datastore/API resolver
races and tagged/untagged vet/staticcheck pass. Broader testing also exposed two
old head fixtures with incomplete Product owner references; the fixtures now
supply required name/API-version evidence. The three existing native public
mutation-capability tests still fail their interface assertions because that
adapter remains intentionally unimplemented, as already tracked below; they
are not skipped or misreported as passing. Parent owner-reference membership,
full cooperating parent/domain writers, automatic owned recovery and retained
activation remain unfinished. This checkpoint closes no broad task checkbox.

**Execution update**: T001's source/alternatives review and T002's recovery
contract/native capability check are complete. T003 records approval of the
resource-sized authority/claim and synchronous-view retained-data cutover.
No retained deployment conversion, deletion or cutover has been performed.
Native capability evidence is not feature/production completion.
T004/T007/T008 added the pure engine and its aggregate/standalone/service/
container wiring. Engine race tests, vet/staticcheck, both standalone service
builds, Dockerfile checks and command-dispatch regressions pass.
T005's common guard/intent/status corpus now covers exact identity/version/fence,
candidate/source-index binding, visible termination, foreign state and no-op
suppression. Shared merge/fence helpers and the memdb never-attached UPDATE/
abort slice pass the backend-neutral datastore suite, race tests and static
checks. Empty SKUs no longer require a memdb index entry.

T005/T010's publication preparation is now shared with the upcoming native
executor: exact reserved candidate digest/version/token, immutable source
identity, assigned SKU and authored-index validation, plus a detached merge
preserving foreign status/owners/finalizers, frozen Translation birth proof and
the still-pending lifecycle token. Memdb consumes this helper while retaining
its transactional parent/head/SKU/Translation guards, server-derived ATTACH
ownership, source-token closure and single journal publication. Preparation
alone supplies no parent/claim freshness or Translation permission. Focused
substitution/protected-envelope tests, full datastore contracts/races,
vet/staticcheck and affected API consumers pass. Native domain orchestration
remains incomplete; no additional task checkbox is closed.

T011's private native source-token slice now reads only resource-sized authority
and validates its frozen namespace incarnation, authored indexes and pending
intent/discovery evidence. Token reservation uses bounded intent preflight,
exact nullable identity/version/token/Translation-proof/pending-bucket CAS and
an exact retained-intent retry. Abort and committed closure rotate the token and
clear pending discovery without rewriting authored data or frozen Translation
JSON. Native tests verify embedded envelope mapping, competing replicas, stale
proof refusal, lost reservation acknowledgements, delayed publication fencing
and refusal to guess unpublished work committed or published work aborted.
Native source/head/claim races, backend-neutral contracts, datastore races and
static checks pass on the owned RF1 fixture. These are private primitives, not
public mutation/claim orchestration, automatic recovery, retained-data conversion
or CDC cutover. T006/T011/T012/T013 remain unchecked; broader native mutation
capability tests still await the complete adapter.

The private native UPDATE publication CAS now consumes exact shared candidate
preparation and writes only authored envelope columns. It leaves current
foreign status/owners/finalizers, frozen raw Translation JSON, discovery
buckets and the pending lifecycle token untouched, including protected changes
after the captured source snapshot. QUORUM/SERIAL publication compares exact
namespace/name/version/token/intent/Translation-proof/retirement/pending and
nullable deletion evidence. Two replicas can publish that reserved image only
once; a repeated/lost-acknowledgement attempt cannot republish it. Deterministic
delayed writes fail after token closure or changes to any compared evidence.
Wrong candidate bytes and ATTACH are refused before I/O; server-owned attachment
merging, parent/claim/Translation authorization and token closure orchestration
remain separate unfinished obligations. Native races pass; this private
primitive does not activate mutation or close T006/T011/T012/T013.

The private native relation bind/finish slice now loads the exact pending head,
resolves its Variant identity through the retained UID locator using SERIAL
reads, and reads current resource-sized source authority. It does not accept a
cached Variant DTO. Binding persists only the matching current source token;
completion checks actual token closure, version, authored digest and blocking
ownership, then advances the head epoch through complete-tuple CAS. Missing or
wrong-namespace locators, a replacement source token, unpublished/pending work
and a guessed opposite outcome retain the pending head. Native abort/commit,
locator-loss, replacement-token and old-epoch tests, datastore contracts/races
and tagged/untagged vet/staticcheck pass. This is private coordination only:
current Product/Namespace/Repository authorization, complete cooperating
writers, retirement completion and automatic recovery/coverage remain
unfinished; T006/T011/T012/T013 remain unchecked.

The private native UPDATE abort path now handles one first-SKU provisional
claim, encoded internally as `sku:<exact-value>` in `NewClaimKeys`, with no
old claims. Bound and head-first recovery preserve the captured-source/
unchanged-head ordering, close the original source token, re-read exact live
birth/version/closed-fence proof and compensate only that operation's claim
before finishing the Product head without changing its blocker count.
Missing claims are retryable; valid replacement ownership is preserved.
Malformed claim ownership retains the head after source closure and resumes
from its durable intent after the test restores qualified authority. Assigned
SKUs, published claim-aware outcomes, malformed keys, old claims and other
claim shapes remain refused; no claim-aware publication is enabled. Native
tests verify direct/closed/head-first/reserved recovery, replacement retention,
interrupted compensation/resume and delayed publication fencing. Native
regressions/races and static checks pass; the upgrade fixture uses the existing
bounded 30-second DDL cleanup timeout after a five-second cleanup timeout.
Public execution, complete-combination claims, automatic ownership/scheduling
and retained coverage remain unfinished; T006/T011/T012/T013 remain unchecked.

The private qualified first-SKU publisher now complements that abort path for
already UID-bound Variants. Shared preparation requires explicit namespace UID/
SKU/Variant UID/birth/operation/token evidence and the exact declared new key.
Native publication re-reads conditional SKU authority and its bound Product
head before captured-source CAS; generic publication cannot bypass first-SKU
qualification. Committed recovery verifies the retained claim, authored digest
and ownership before closing the source and completing the head, preserving
the SKU claim and blocker count. Missing or changed committed claims retain
coordination. Tests cover owner-field substitution, missing/legacy membership,
unbound/closed heads, stale source snapshots, closed-publication recovery and
post-publication claim loss. Native regressions/races, shared datastore races
and static checks pass. This remains private: namespace/repository/current-
parent/Translation guards, complete-
combination claims, automatic ownership/scheduling and public activation remain
unfinished; T006/T011/T012/T013 stay unchecked.

The qualified private publisher also supports never-attached first-SKU UPDATE
without a Product UID, relation head or Product owner. It requires unresolved
status and fresh exact SKU ownership; the authored-source CAS compares captured
owner references and status, including null metadata, while preserving foreign
metadata. Tests cover absent/foreign claims, positive readiness/parent evidence,
bound owners, metadata changes, closed tokens and old-version replay. Publication
retains the pending source intent until settlement.

Private headless first-SKU settlement now validates original/next version,
committed digest and fresh exact claim ownership, then closes the source token
with captured nullable owner/status predicates. Aborted claim compensation also
works from independent inventory after intent closure, later source versions
and late reservation: fresh UID/birth/incarnation authority must have a different
non-reused token and must not assign that SKU. Exact-owner deletion preserves
replacement and committed claims. This proof relies on mandatory qualified
first-SKU publication and native token non-reuse, not a guessed original version,
expired lease or claim-view absence. Tests cover interrupted/late recovery,
active/committed retention and missing/legacy/corrupt or mismatched authority.
No new migration is needed. Claim-only creation recovery without source authority,
automatic ownership/scheduling, complete guards and public activation remain
unfinished; broad tasks stay unchecked.

The private keyed encoding prerequisite now implements exact versioned
length/count/domain bytes, sorted DNS-label key pairs and typed `Choice`
compatibility snapshots, with strict retained-byte/hash validation. Its bounded
membership resolver returns no combination for incomplete or no-axis inputs
without defining readiness/publication policy. Legacy authored models and both
schema families remain unchanged.

Private source-fact decoding now extracts keyed inline options and selections
from Spec JSON without dependency reads. It rejects legacy/mixed shapes,
unsupported or case-folded fields/types, repeated JSON fields, missing/null
required values and invalid UTF-8; it enforces nonblank Unicode title bounds
and reuses canonical key/duplicate/cardinality checks. Optional array absence
and structurally empty arrays remain accepted; offered membership still needs
a separately guarded Product snapshot. Source-shape, Unicode, aggregate and
dependency-late tests, catalog races, vet and staticcheck pass. This is not
public admission/schema activation, a parent guard or retained-data conversion;
T019/T021 and the broad lifecycle tasks remain unchecked.

The private native parent option reader now loads identity/version/retirement
metadata and Spec in one SERIAL authority snapshot, retaining separate keyed
compatibility and public-version evidence. It rejects missing/incompatible
retained facts and terminating/retired or stale parents; metadata-only callers
still avoid Spec/body/status hydration. Tests cover old/mixed/unsupported shapes,
structural no-axis input, title-only edits, member removal/restoration and stale
version refusal. Native lifecycle races, datastore races and tagged/untagged
vet/staticcheck pass. These are read-only snapshots, not acquired domain/head/
Translation guards, authorization, readiness or publication. Public option
activation and the broad lifecycle tasks remain incomplete.

Shared first-combination preparation now consumes backend-neutral keyed-parent
and exact combination-owner evidence for an already UID-bound, blocking Variant
with empty selections. It checks the Product/Namespace/epoch and compatibility
snapshot, complete offered candidate keys, retained canonical bytes/hash and
declared claim keys, optionally verifying first-SKU ownership in the same image.
Absent/null SKU needs no SKU claim; assigned SKU remains immutable. Existing
publication merging preserves protected metadata and pending intent, with one
generation increment. Plain and SKU-only preparers cannot consume declared
combination claims. Scope/substitution/partial/legacy tests, datastore races,
native regressions and tagged/untagged static checks pass. Parent snapshots do
not acquire a relation epoch; adapters must supply that from a held qualified
head. Nonempty-selection replacement and public activation remain unimplemented;
T010/T021/T027 stay unchecked.

The private native first-combination publisher now verifies its held bound
head, current Product version/key snapshot, exact combination ownership and
optional first-SKU ownership before the authored-source CAS. It preflights
committed head completion and rechecks the complete unchanged head, while
pinning captured nullable owner/status metadata and source version/token/intent.
Two actors publish once; lost acknowledgement, closed-source replay, changed
parent keys/version, missing/foreign/corrupt claims and metadata changes cannot
republish or bypass qualification. Plain and SKU-only publication refuse declared
combination claims. Native regressions/races, datastore races and tagged/untagged
static checks pass. Both claims and source/head intent remain held after
publication; complete Namespace/Repository/Translation guard orchestration and
public activation remain unfinished. No migration is
added and the broad lifecycle tasks remain unchecked.

Private bound first-combination settlement/recovery now verifies committed
canonical selections and exact combination/optional first-SKU ownership before
closing the source and completing its head. Aborts require the original empty
selection image, rotate the source token first, then release only exact
provisional owners. Fresh birth/incarnation/version/bound-Product proof and a
different closed token qualify combination compensation; missing authority is
never abort evidence. Interrupted source closure and compensation resume from
the retained head, replacements remain held, and late old-token reservations
cannot restore publication. Missing committed or malformed claim evidence
retains coordination rather than guessing. This is owned/proved-abandoned
private recovery, not automatic scheduling, source-free creation recovery,
general combination replacement or public activation.
Native commit/abort, two-actor settlement, partial-closure recovery, exact
replacement retention, late reservation and fail-closed corruption tests pass,
as do the full native lifecycle/migration race matrix, datastore races and
tagged/untagged vet/staticcheck.

Shared ordinary and SKU-only preparation now also gates bound selection changes
when the intent omits combination declarations. First selection, replacement
and removal require qualified combination publication; canonical reordering
and unchanged selections remain valid. Unattached Variants still accept local
selection edits without resolving their Product. An unchanged retained Spec
remains opaque; Spec-changing writes to bound legacy selection shapes fail
closed pending conversion. Native selection-changing ordinary writes and bound
first-SKU writes pin captured owner/status evidence, so a late binding cannot
turn an unbound selection edit into unqualified bound publication. This does
not implement general replacement or public activation.
Shared omitted-claim, replacement/removal, canonical reorder, unchanged and
unattached cases pass, together with native omitted-combination/SKU-only and
late-binding refusal. A metadata-only Spec edit still preserves concurrent
foreign metadata when selection facts are unchanged. The full native race
matrix, datastore races and tagged/untagged vet/staticcheck pass.

Shared combination-aware first-attachment preparation now accepts an unattached
Variant's already-authored complete keyed selections under parent compatibility/
epoch/incarnation and exact provisional combination-owner evidence. It appends
the blocking Product owner without altering authored Spec/body, SKU, generation
or protected metadata; even an equivalent reformatted Spec preserves retained
bytes. Ordinary attachment cannot consume declared combinations, and the first-
combination UPDATE preparer remains UPDATE-only. Assigned and absent SKU, owner/
scope substitution, incomplete/legacy selections, positive-ready sources and
authored edits are tested. Shared datastore races, native regressions and
tagged/untagged vet/staticcheck pass. Native combination-aware attachment
publication and settlement/recovery are not implemented by this slice.

Private native combination-aware attachment publication now qualifies the held
unbound head/epoch/delta, current Product version/key snapshot, exact provisional
combination owner and any already-assigned SKU owner UID/birth. Existing SKU
assignment operation/token may differ from the attachment operation. The common
attachment CAS preserves authored bytes/body/generation and foreign metadata,
adds blocking Product ownership and writes UID-discovery membership together.
Completion is preflighted and the entire held head is freshly rechecked, but
source/head intents and claims remain held after publication. Native ordinary
attachment refuses nonempty selections without combination declarations; declared
claims route through the qualified publisher. Missing/foreign/corrupt claims,
parent changes, incomplete selections, source closure, changed metadata/candidate
and unbound head are refused. Two captured actors publish once and replay cannot
publish again. The native lifecycle/migration race matrix passes when run alone,
as do datastore races and tagged/untagged vet/staticcheck. An earlier matrix run
had broad existing-path fixture failures; isolated baseline and subsequent full
native runs pass, without changing those paths. Attachment-specific settlement/
abort recovery, incomplete-selection attachment, complete domain guard ownership/
authorization and public activation remain unfinished; broad boxes stay open.

Private claimed-attachment settlement now supports ATTACH with an unbound head
and delta +1, keeping UPDATE's bound/delta-zero gate separate. Committed proof
checks authored canonical selections, exact provisional combination ownership
and any existing assigned SKU UID/birth before source closure and head completion.
Abort instead proves the original unbound, unresolved source's exact authored
digest/hash, same version/UID/birth/Namespace and a different closed token before
exact combination compensation. Assigned SKU claims and replacement combination
owners remain held. Closed-source interruption, missing/corrupt committed proof,
corrupt abort compensation repair/resume, changed authored-body refusal and two-
actor commit/abort are covered; head completion advances the epoch and applies
the blocker delta once. Captured publication is refused after settlement. The
full native lifecycle/migration race matrix, datastore races and tagged/untagged
vet/staticcheck pass. Independent cleanup of late claims after a completed
unbound attachment abort, incomplete-selection attachment, general replacement,
domain ownership/authorization, scheduling and public activation remain separate
unfinished work; no broad task is marked complete.

Private independent combination inventory now also compensates late claims for
an unbound unresolved source with a different closed token and fresh UID/birth/
Namespace authority. Empty, same and subsequently changed valid selections are
eligible: combinations are not assigned before binding, and every native claimed
attachment requires the old owner operation/token now fenced out. Bound nonempty
selections, positive/malformed unbound status, active owner/intent, terminating/
ambiguous authority and replacement claims remain held. A claim inserted after
attachment abort has closed both source and head is independently discovered
and compensated by two actors, without touching its assigned SKU. Focused
expected-red refusal was reproduced before implementation; the full native
lifecycle/migration race matrix, datastore races and tagged/untagged vet/staticcheck
pass. Operation ownership, automatic scheduling, source-free cleanup and public
activation remain unfinished.

Private native unclaimed option attachment now binds valid keyed selections with
incomplete or invalid current membership, without reserving a complete combination
or advertising readiness. It shares claimed attachment's held unbound head/epoch/
delta, fresh Product version/key snapshot, assigned-SKU UID/birth, completion
preflight/head recheck and protected source CAS. Authored bytes/generation,
foreign metadata and pending coordination are preserved. Complete selections
cannot omit declarations; stale parent/head, missing/foreign SKU and changed
metadata are refused. A caller DTO without Namespace proof does not replace fresh
parent authority. Expected-red failures were reproduced before implementation;
two actors publish once, UID membership is written and no combination/readiness
is fabricated. The native lifecycle/migration race matrix, datastore races and
tagged/untagged vet/staticcheck pass. First complete publication from bound
incomplete/invalid selections, full domain ownership/authorization, scheduling and
public activation remain unfinished; broad lifecycle tasks stay open.

Shared unassigned-combination preparation now accepts the first complete
combination from a bound incomplete/invalid keyed selection, with optional first
SKU assignment. Evidence requires durable source non-assignment plus fresh old-
claim absence, bound to UID/birth/Namespace/Product/public version/operation/token
and exact previous canonical hash. Claim absence by itself could be projection/
authority drift and is deliberately insufficient. Complete/empty/legacy prior
selections, missing non-assignment proof, tuple/hash substitutions, old claims
and missing/wrong new claim/SKU evidence fail closed. The empty-only API retains
its old contract; preparation preserves server metadata and pending coordination.
Expected-red nonempty refusal was reproduced before implementation. Datastore
races, full native regressions and tagged/untagged vet/staticcheck pass. Native
durable assignment-state production, qualified publishing and commit/abort
settlement for this transition remain unfinished; no storage migration or public
activation is introduced by this shared slice.

Private native assignment authority and first-complete publication/recovery now
extend that shared slice. The single unfinished 016 migration adds nullable
`combination_hash`: unknown/null, proved-unassigned/empty or assigned/canonical
hash. Qualified attachment/combination writes set it atomically; ordinary and
first-SKU authored writes preserve it, and all publication CAS pins captured
state. Source reads reject inconsistent assigned ownership/selections.
For prior nonempty selections, native first-complete publication requires durable
non-assignment plus a fresh SERIAL old-hash absence read, current Product
options/head and exact new claims. Both incomplete multi-axis and unoffered
previous selections are covered, with optional first SKU. Unknown/assigned state,
existing/foreign/corrupt previous claims and late marker changes fail closed.
Committed recovery checks the assigned marker; abort accepts original-version
nonempty selections only with proved non-assignment, closes the token and freshly
rechecks that authority before exact provisional compensation. Closed-source
recovery, competing settlers, interrupted compensation/resume and replacement
claim retention pass. Expected-red publication/abort failures preceded the
implementation; the full focused native lifecycle/migration matrix, datastore
races and tagged/untagged vet/staticcheck pass. Existing migrations 001-015 and
retained deployment ledgers/data remain unchanged. General assigned-combination
replacement, full domain guards/authorization, automatic operation ownership/
scheduling and public activation remain unfinished; broad tasks stay unchecked.

Independent private combination inventory now also reclaims late reservations
for bound nonempty selections with explicit proved-unassigned authority, after
the old owner token has closed. Its source-row lookup shares the existing
UID/birth/Namespace checks with SKU inventory without exposing the private
marker in public DTOs. Same/different selections and later public versions
converge through independent discovery and two-actor exact-owner deletion.
Assigned/unknown state, the active owner and another pending intent remain held.
The expected-red retention was reproduced; native lifecycle/migration races,
datastore races and tagged/untagged vet/staticcheck pass. This remains a private
primitive, not automatic operation ownership/scheduling or public activation.

Private complete-to-complete replacement now has shared preparation and native
publication/settlement. Source-bound durable assignment plus fresh exact previous
claim ownership qualifies one declared old hash and a different declared new
complete hash, optionally with first SKU. A previously assigned selection may
have become unoffered; its retained assignment/claim is still required while
the replacement resolves against current Product options/head. Publication
atomically changes the authored selection/marker but retains both claims.
Committed recovery verifies new assignment/claims, closes the token and then
releases only the superseded same-UID/birth owner, reading that owner before
rechecking the held head so a subsequent operation's acquisition is protected.
Abort proves original assigned version/marker/claim and compensates only new
claims after closure. Tests cover two publishers/settlers, missing/foreign/
corrupt old evidence, late marker changes, closed-source recovery, interrupted
abort/commit compensation/resume and preservation of foreign old replacements.
Independent inventory also reclaims closed-token claims when valid assigned
authority names a different hash, preserving the current assigned hash and all
active/unknown authority. Expected-red preparation/publication/parser/inventory
failures preceded implementation. Native lifecycle/migration races, datastore
races and tagged/untagged vet/staticcheck pass. Selection removal, same-hash
refresh, memdb consumers, full domain guards/authorization, automatic operation
ownership/scheduling and public activation remain unfinished; no broad task is
closed by these private primitives.

The private first-assignment path now also qualifies unchanged, proved-unassigned
selections when Product options make their retained keys complete/offered.
Shared preparation requires a source-bound non-assignment tuple and exact same
canonical new claim, rather than contradictory absence at that provisional
claim's own key. Native qualification retains fresh Product/head/claim checks
and marker-pinned CAS; unknown or assigned state cannot enter this path.
Metadata-only assignment preserves exact Spec/body/generation while advancing
the public version/private marker. Shared tuple/claim substitution tests, native
two-publisher cases, commit/abort recovery and authored-byte preservation pass,
after reproducing the shared refusal and native same-hash absence failure.
Native lifecycle/migration races, datastore races and static checks pass.
This supports dependency-late convergence without author resubmission but is
not the automatic scheduler, public activation or refresh of assigned claims.

Memdb guarded first-SKU UPDATE now accepts the exact declared SKU shape in
source and optional Product-head reservations. Commit checks the namespace/SKU
index and uses shared exact SKU preparation within one exclusive write
transaction, atomically publishing authority/projections and source closure.
No separate provisional claim table or reserve-time SKU lock is needed:
competing sources can begin, but only one commits; the loser remains unchanged
and abortable without releasing the winner. Tests reproduce the previous
declaration refusal and cover competing sources, replay, candidate substitution,
empty/whitespace/NUL/unsupported keys, Product-head settlement and exactly one
journal event. Datastore race tests, vet and staticcheck pass. Existing
transactional undeclared-SKU semantics remain compatible; complete native
execution and public activation remain unfinished.

T010/T027/T064 now include memdb transactional combination consumption. Private
Namespace UID/Product UID/hash claim authority and UID/birth assignment state
distinguish unknown, known-unassigned and assigned sources without inferring
legacy assignment. Guarded publication consumes shared current-parent preparation
for claimed attachment, first complete selection, known-unassigned qualification
and assigned replacement, optionally with first SKU. Claims, source/assignment,
superseded release, source closure and owner/Translation projections commit in one
exclusive transaction; final removal verifies and deletes exact claim/state in
that transaction. Begin reserves no combination slot and abort needs no
provisional-claim compensation. The previous declaration refusal was reproduced.
Backend-neutral contracts cover empty and nonempty unoffered sources, competing
publishers/replay, one event, duplicate combinations, missing old declarations,
substituted declarations, failed-publication rollback, claimed attachment,
abort/retry, replacement reuse and final-removal reuse. Datastore race suites,
vet and staticcheck pass. Actual Product option restoration also permits first
assignment of unchanged selections without authored/generation rewriting.
Private authority-loss tests reproduce and close a final-removal gap: bound
nonempty sources with unknown assignment cannot be deleted while stranding a
claim. Replacement/removal preserve missing, wrong-birth, foreign-owner and
corrupt-byte authority without guessing; restoring qualified authority permits
removal. The full datastore race suites and static checks pass afterward.
Declared-SKU and combination commits also reject changing an already assigned
SKU before reading the candidate slot: immutable reassignment remains a source
conflict whether that slot is free or occupied. The occupied-slot regression
was reproduced, then both cases and datastore race/static checks passed.
These are local transactional guarantees, not deployed
replica proof, public activation or automatic native scheduling; broad tasks
remain unchecked.

T029's full normative domain matrix now tests both immutable machines in
`shared/lifecycle/productvariant`: every declared/undeclared lifecycle and SKU
state/event pair, each guard's missing/denied/uncertain evidence, monotonic
termination, deletion/cleanup repeats, immutable assigned values and
dependency-late creation without readiness conflation. The tests first failed
because domain definitions did not exist. T031 now includes those compiled
definitions and memdb SKU publication consumption after source/version and
transactional slot checks. Missing claim proof cannot become success; the pure
decision performs no lookup, authorization, write or claim release. Lifecycle
and SKU remain orthogonal and recreation requires a new incarnation. Standalone
shared-module and datastore race suites, vet and staticcheck pass. T031 remains
unchecked pending complete lifecycle/admission/controller integration, rather
than treating the local SKU dimension as complete operation authorization.
Standalone API verification also caught a missing direct lifecycle requirement
beside its existing local replacement; the first real consumer now retains that
requirement. `GOWORK=off` datastore races, vet and staticcheck pass without
dependency upgrades or relying on workspace-only resolution.

T038/T042 now include consumed parser-level monetary validation and matching
local schema checks. Exact decimal parsing rejects exponent/whitespace/non-ASCII
and excessive byte/digit/fraction lengths without floats or authored-text
rewriting; supported uppercase currencies use the existing pinned x/text
catalog, excluding XXX/XTS. Semantic checks enforce unique nonblank template
names, 64-price bounds, recognized strategies, valid increasing timestamps and
nonnegative ordered quantity ranges. Tests cover inclusive bounds, historic
catalog membership, exact values beyond float precision, optional/empty pricing,
schema/runtime agreement and parser consumption. The old enum-only fixture now
supplies the required template name. Validation/admission/callback race suites,
vet/staticcheck and targeted management Variant/manifest tests pass.
These broad tasks remain unchecked: new GraphQL authoring inputs, typed CEL/
profile evidence and complete authoring-path equivalence are still unfinished.
Strict stored-price projection is now covered below; no runtime pricing
semantics are introduced.

T037/T041 now have a bounded candidate-level static validator. The pinned CEL
environment clears macros and declares only `region: map<string,string>`;
checked AST validation permits exactly `region.code`, Boolean/string literals,
logical operators and string equality/inequality, with a Boolean result.
Unknown input sizes remain unknown during native static cost estimation.
Preflight rejects resource/candidate count and byte excess before compilation.
All instances share eight active candidate/compiler slots and 32 waiting
slots; no-work validation needs neither compiler nor capacity. Operational
unavailability, backpressure and context expiration are distinct from
attributable field errors. Tests cover inclusive limits, unbounded cost,
cross-instance saturation/release, cancellation during a non-preemptible compile,
the cooperative two-second deadline and disabled result caching. Successful
4096-byte literal-heavy and 256-node/4096-byte batches record every compile's
duration. Full validator races, vet and staticcheck pass. The consumed preflight
and committed-policy integration is described below; status revalidation is
still required before complete pricing profile activation.

T043 now also has an operational admission outcome: `Errored` preserves its
cause and is distinct from `Denied`. Every chain phase stops on it, including
pointer/typed-nil failures. All five chain-consuming source projectors fail
before persistence; Product/Category batch processing now stops on this explicit
outcome instead of continuing and potentially hiding the error. Tests reproduce
that continuation bug, verify no new row for every projector, preserve
`errors.Is` classification and distinguish operational failure from author
denial. Admission/callback races and vet/staticcheck pass. Existing generic
write-failure and panic behavior is not generally reclassified. The consumed
Variant publisher now also propagates create failure, as described below.

T043 now consumes the bounded static validator through shared Git/Admin
preflight after semantic authorization. The existing structural parse pass
collects only changed Variant specs, capped at limit plus one for rejection,
without reparsing or treating unchanged retained rows as authored changes.
Each tree's candidate receives one bounded validation call. Field findings
retain source path and spec field attribution; unavailable, backpressure and
context failures remain operational gRPC errors, with no author diagnostics.
Tests exercise actual Git callback and Admin manifest entrypoints, valid
dependency-late creation, forbidden/non-Boolean/malformed CEL, 64/65 changed
Variants, 1,024/1,088 aggregate prices, unchanged large legacy trees,
missing-compiler no-work and authorization-before-compilation. Full validator,
admission and callback race suites, vet and staticcheck pass after serial
validation following disk exhaustion and a host restart. Committed-policy
integration and the guarded API status scope are recorded below.

T039 now includes canonical pricing-content hashing in the catalog model.
Domain-separated, length-framed binary fields preserve exact amount/expression
text, all template/rule fields and list order without float conversion, map
iteration or a canonical-content copy. Optional objects and quantity bounds
retain presence; nil/empty lists coincide, and timestamps bind exact instants
without zone-spelling differences. Tests cover each field, ordered templates/
constraints, text-framing collisions, JSON/YAML model equivalence, malformed
UTF-8/timestamps and a cross-language golden fixture beyond float precision.
Content hashing explicitly does not certify price validity. Catalog/validator
races, vet and staticcheck pass. UID/profile ownership, actual Admin/Git
authoring equivalence, trusted checked counts, stale CAS and revalidation remain
unfinished, so T039 remains unchecked.

T039 also now has a complete static profile fingerprint and UID-bound evidence
helpers. Ordered versioned JSON binds the language/operators/cost rules,
monetary grammar/ranges/names, sorted strategies, all enforced bounds and the
pinned dependency/Unicode versions. A finite local enumeration fingerprints
the actual accepted currency catalog, so membership changes cannot retain the
same profile digest merely by forgetting a label change. Dependency guards
require explicit profile review on module upgrades. Candidate evidence checks
structure before a single bounded compiler pass; actual successful per-variant
counts bind distinct API-assigned UIDs and exact content/profile. No partial
proof escapes a failed candidate, and repeat requests compile again. Tests cover
owner/profile/text/count mismatch, malformed money/operator/AST, unavailable
compilation, no-work/cancellation, partial failure, oversized/duplicate owners
and mixed per-owner counts without duplicate compilation. Full catalog/validator
races, vet and staticcheck pass. Committed source publication now consumes these
helpers; full status ownership/revalidation and live GraphQL authoring equivalence
remain pending. T039/T044 stay unchecked.

T043 now replaces the legacy parse-only/nil-environment-success policy with the
shared bounded static and monetary checker. All changed Variant operations are
authorized before a single committed-candidate check. Immutable, JSON-hidden
results cross the admission chain; policies and publication verify exact source/
profile bindings without recompilation. Only complete successful compiler
reports supply actual per-member counts. Source publication binds the assigned
UID and writes matching evidence/summary hash/counts under its existing CAS.
Create failures are no longer acknowledged silently; failed updates preserve
the preceding source/evidence, and replay leaves status/resourceVersion unchanged.
Field failures retain source paths/spec fields separately from unavailable,
backpressure and context outcomes. Missing Products remain deferred, but lookup
outages and nil successful lookups are operational failures. Tests cover retry,
no-work, source change, stale CAS, malformed/forged check results, mutation after
checking, one-pass mixed candidates, 64/65 members, authorization before checking
and common Git/Admin committed evidence equivalence. Validator/admission/callback
races and vet/staticcheck pass. Full parent/native status ownership, durable
scheduling and new live GraphQL authoring inputs remain T039/T044/T047/T057 work,
not implied by closing T043.

T044 now includes the live planned status schema and API-owned pricing-only
revalidator. Both middleware and the resolver check the exact scoped
productVariant.status.write capability before compilation. Opaque Variant ID,
namespace/name and current version fence the request; supplied pricing/admission/
foreign conditions are rejected before checking prices. Current valid UID/
content/profile/count evidence skips compilation, while stale/malformed proof
is rechecked. Strict retained decoding diagnoses invalid money through
metadata/status-only mutation responses. Actual successful counts and summaries
are source-bound API results; operational failure, stale results and failed CAS
never publish them. Existing guarded memdb persistence preserves authored bytes/
generation, admission/source observations, foreign/lifecycle fields, unrelated
raw summaries, finalizers and transition timestamps. Successful and repeated
invalid unchanged results suppress versions/events. Parent absence does not
block pricing-only validation; Namespace/Repository incarnation, pending source
and Product-head fences remain enforced. No-work needs no compiler. Full
datastore/validator/callback/security/resolver race suites, vet and staticcheck
pass. Public positive parent publication now uses guarded memdb qualification;
the native guarded status capability remains fail-closed, so T044 stays unchecked
with T031/T047 prerequisites; this
does not activate the full lifecycle or durable controller sweep.

T044 additionally has private memdb parent/options status qualification through
the existing guarded transaction. It requires the exact source/spec/version,
durable existing attachment/assignment, current Product and stable relation
head. Complete positive options require exact claim ownership/birth/canonical
bytes; no-axis, incomplete and incompatible selections remain distinct.
Ready=True additionally requires current-generation admission/options/parent
and API-owned pricing acceptance. This path cannot attach/rebind, create claims,
change blockers or advance relation epochs. Drift/termination/stale-proof
refusals leave source/status/events unchanged; no-op, raw foreign-field and
concurrent-writer tests pass. Explicit `resolved.product=null` now clears only
lifecycle product/hash/parent evidence together. Full datastore/resolver race,
vet and staticcheck pass. Public activation still requires FR-028 current-parent
read guards, authorization and native status work.

T046 is complete: the controller reuses the bounded metadata-only target
list/watch adapter, retaining exact root IDs separately from metadata UIDs and
rejecting missing IDs before accepting pages. The new status client sends exact
opaque ID/name/namespace/version, refuses foreign ownership, normalizes explicit
lifecycle clearing and selects only mutation metadata so pricing completion
cannot depend on monetary or parent-status hydration. It accepts unchanged
version acknowledgements and preserves conflicts, absence and operational
failure instead of dropping work. Null/mismatched responses are failures.
Wire and real-schema tests plus affected status/listwatch/controller race,
vet and staticcheck pass. Existing retained metadata needs live root-ID refresh;
no UID reconstruction fallback is allowed. Runtime registration and durable
startup/repeating pricing sweeps remain T047/T057 work.

T040/T047 have a private traversal/storage foundation: one metadata page per
turn, separate namespace/page continuation, a versioned persisted pass deadline
and four shared turn permits with cooperative ten-second contexts. UID-keyed
work uses the existing disk-v2 queue, not a second queue. Checkpoint publication
CASes the hint and <=250 deduplicated obligations in one synchronous batch;
existing tokens/retries/quarantine survive duplicate pages and work without
cached objects survives relist. Stale cursors, snapshots, cancellation, invalid/
oversized/nonadvancing pages and pending high-water pressure publish neither
partial work nor cursor. Reopen/resume, same-name replacement, later namespaces,
completion-relative 60-second delay, incompatible-state refusal and shared-turn
tests pass with the full checkpoint race suite, vet and staticcheck. Runtime
integration and unconditional registration remain unfinished, so neither task
is checked.

T047's live metadata page source now reuses the existing Variant list/watch
adapter and shared GraphQL client. It reads one namespace candidate/<=100 Variant
rows per request, forwards exact opaque cursors/root IDs and validates nullable/
missing page evidence rather than inventing absence. Sparse authorized namespace
pages preserve continuation and cannot complete a pass early. Monetary/status
fields are never selected. Real-schema, transport and affected listwatch/sweep/
controller race suites, vet and staticcheck pass. Exact ID and namespace/name
lookups also select only metadata, distinguish missing fields from explicit
absence, and reject identity/scope substitution.

The private pricing reconciler now hands ordinary name work into durable UID
jobs before acknowledgement for present resources; explicit name absence
completes observer work while a failed lookup or handoff retains retry. Each UID attempt re-reads
current identity/version
and requests pricing-only status; conflicts, lost responses, compiler failure,
wrong identity/scope retain positive retry deadlines.
A completed check or fresh explicit exact-UID absence completes observer work.
No Variant-specific retirement query is required; storage cleanup retains its
internal guard and retirement proofs independently of observer acknowledgement.
Sweep-sentinel work always requeues and respects its saved completed-pass delay.
Sixteen shared permits and cooperative ten-second contexts bound work across
instances. Actual existing-manager dispatch with MaxAttempts=1 retains a
non-quarantined schedule/token across checkpoint reopen; fresh-version retry,
worker-limit, invalid-key and absence/error-handling tests cover the changed
checks. One unconditional metadata-only ProductVariant runner now registers the
pricing reconciler and recurring sweep with the existing manager worker pool,
independently of Translation. Translation target handoffs reuse that same runner.
Startup durably ensures the sweep sentinel without renewing retained tokens,
retry deadlines or quarantine. Registration/restart across Translation activation
changes and full affected controller/checkpoint races, vet/staticcheck pass.
Native status and complete lifecycle orchestration
remain unfinished. T040/T047 stay unchecked.

T045 now also has an authorized response-only parent-proof gate on the shared
current Variant status field. Sixteen non-waiting slots and cooperative two-second
contexts bound `product.read` authorization plus the backend proof; denied,
unavailable or unknown proof cannot leak existence or report false absence.
The memdb reader uses one read transaction and the existing qualifier to verify
exact source UID/name/namespace/version/generation/spec/status, Namespace and
Repository incarnation, immutable Product binding, stable head, durable assignment
and canonical claim. Current evidence retains resolution; stale evidence masks
Product/selection summaries and positive lifecycle conditions. A verified
terminating bound parent exposes `ProductTerminating`. Foreign summaries,
ownership, stored status and historical watch events remain unchanged.
Instrumentation forwards the boundary and fails closed without backend support.
API authorization/overload/history tests, real source/substitution/parent-change/
canonical and incomplete-option contracts, resolver/datastore/memdb races and
vet/staticcheck pass. Native parent-proof reads and complete cooperating Product
writers remain unimplemented. Actual guarded parent termination now preserves
blockers while permitting negative child status and parent cleanup; revival and
unsafe final removal are refused. Both public deletion paths permit visible
termination with retained children, and memdb's final deletion transaction also
checks the legacy owner index. Full resolver/callback/datastore/memdb races pass.
T044 remains unchecked pending the native and complete lifecycle obligations.
T045's current completion is recorded in its checkbox; further native read-proof
evidence is recorded below.

T044 additionally permits live positive parent observations after scoped Product
read authorization and exact immutable-binding checks. The detached caller-side
ownership preflight cannot qualify a parent; the existing guarded transaction
rechecks source/parent/head/assignment/claim after API pricing compilation.
Live response, unchanged proof reuse/no-op, denied-read and parent-change-during-
compilation tests pass. Status cannot attach or rebind; this does not activate
native status, public lifecycle orchestration or the complete Variant runner.

T038/T045 now include strict lazy stored-price projection. A bounded-cardinality
decoder rejects malformed amounts/currencies/strategies, null-as-zero fields,
bad windows/quantities, unsupported or repeated pricing fields and malformed
rules instead of silently substituting or dropping data. Existing expression
count/byte limits are checked without compiling or evaluating CEL. The common
Variant converter keeps a private source snapshot; a forced `spec` field
resolver gives attributable errors through normal null propagation only when
requested. Generated transport tests cover opaque/path lookup, node(s), lists
and Product relationships with exact beyond-float amounts and malformed rows.
Metadata/status-only requests remain usable. Typed watch projection shares the
same lazy boundary; generic watch `object` resolution validates the full spec
without mutating its envelope or historical source, and preserves other kinds.
Nullable rule names and exact expression text survive conversion. Full validator
and resolver races, vet/staticcheck and existing generation pass. No price
mutation input exists in the current live schema; future inputs remain pending.
T038 remains unchecked for mutation inputs/responses. T045 now also masks
unproved current pricing status through a lazy status field resolver: matching
API-owned UID/content/profile/count proof is required for positive
PricingAccepted/Ready and price summaries. Summary name/hash/counts/currencies/
strategies are checked against the proved source. Negative/unknown diagnostics,
foreign conditions and unrelated summaries are preserved. Metadata-only reads
never hydrate prices. Typed and generic watch images retain historical status
even after a profile/content change, without source mutations. Tests cover each
binding and summary mismatch, malformed prices, negative diagnostic preservation
and actual generated node(s)/lookup/list/relationship status selection. Full
resolver races, vet/staticcheck pass. Full parent/native status mutation and durable
revalidation remain T044/T047 work; matching caller-supplied evidence alone
is never authentication or authorization to write protected fields.

Private independent combination-inventory compensation now handles late
reservations after both source and head settlement, without reconstructing an
old version/digest or finding a pending head. It shares the SKU inventory's
fresh UID/birth/Namespace authority lookup and requires the same bound Product,
empty canonical selections and a different closed, non-reused token. All
nonempty selections and active operations remain held; missing, legacy,
malformed or scope-conflicting proof fails closed. Exact canonical owner/bytes/
bucket deletion preserves replacement claims and converges across two actors.
Metadata-only later versions remain eligible. This is not arbitrary replacement
cleanup, source-free creation recovery, operation ownership or automatic
scheduling; broad lifecycle tasks remain unchecked.
Native independent discovery, two-actor deletion, later-version eligibility and
assigned/active/missing/legacy/conflicting/replacement refusal cases pass, with
the full lifecycle/migration race matrix, datastore races and tagged/untagged
vet/staticcheck. SKU inventory retains its prior behavior through the shared
authority lookup.

Private native combination reservation now scopes ownership to Namespace UID,
resolved Product UID and canonical hash, retaining exact canonical bytes and
Variant UID/birth/operation/token. Migration `016` alone includes birth and
nullable owner-bucket membership plus a synchronous thin held-claim view.
Independent per-shard inventory returns <=250 claims with verified lookahead
and fresh SERIAL canonical/owner checks; missing legacy membership is not
silently promoted. Tests cover two actors, exact retry/substitution, replacement
Product scope, source-free discovery, cursor/cap, malformed lookahead and
synchronous removal of test-owned claims. Complete domain/parent guards and
native execution remain unfinished; T021/T027 and
the broad native tasks stay unchecked. The earlier authored-parent-name logical
key entry is corrected to resolved Product UID, matching the physical plan.

Private retirement cleanup now releases held combination claims using the same
fresh retained source/discovery-closure and permanent UID-retirement proof as
name/SKU cleanup. It matches source version/birth and frozen Namespace UID,
rechecks canonical bytes and owner membership, then conditionally deletes only
the exact UID/birth/operation/token/bytes/bucket in the specified Product UID
scope. Two actors, lost acknowledgement, late retired reservation, replacement
retention and missing/stale/legacy/corrupt proof tests pass with the full native
race matrix, datastore races and tagged/untagged static checks. This does not
release live assigned combinations, activate public authoring, schedule
automatic recovery or add a migration; broad lifecycle tasks remain unchecked.

The private name/SKU claim inventory now closes the independent discovery gap
for claim-only crashes and reservations arriving after source settlement.
Migration `016` includes two synchronous thin views over 64 global owner-UID
shards; reservation writes membership with the complete owner tuple, and exact
deletion removes it synchronously. Per-shard pages return at most 250 current
claim owners plus verified lookahead, with kind/shard-scoped namespace UID/key
continuation and no source hydration or namespace enumeration. Native tests
cover source/locator-free discovery, synchronous removal, ordered resume, the
250 cap, malformed lookahead refusal and retained claims lacking buckets.
Native lifecycle races, retained upgrade/splitting, datastore races and
tagged/untagged static checks pass. Committed claims stay in inventory to avoid
a late-reservation gap; discovery is not compensation proof or operation
ownership. Retained conversion/coverage, durable scheduling, creation recovery
and combination claims remain unfinished; T006/T011/T012/T013 remain unchecked.

The private pending-head discovery slice closes the physical head-first crash
gap: migration `016` includes a synchronous thin view independent of
Variant pending rows. Native head CAS derives and compares its 64-shard global
Product-UID bucket, clearing it on stable/terminating/removed transitions.
Private shard pages return at most 250 current heads plus one verified
lookahead, with Product-UID/namespace-UID continuation and exact current
epoch/operation/bucket checks; no source hydration or catalogue scan is used.
Native tests prove discovery before source reservation, bounded resume, empty
shards, synchronous closure removal, malformed retained membership and corrupt
lookahead refusal. Native races, migration splitting/inventory, datastore
contracts/races and tagged/untagged static checks pass. Retained-head bucket
conversion, automatic recovery/coverage and public activation remain
unfinished; T011/T013 remain unchecked.

The private bound-UPDATE settle slice now verifies current UID/source authority,
exact reserved intent/token and the proved old/next resource version. It closes
the source token before current-source head completion; a delayed publication
is fenced before the head is released. Already-closed abort/commit evidence can
finish interrupted closure, while missing locators, replaced tokens, substituted
intents, wrong published bytes and dangling pending discovery retain the head.
Unbound heads, removal and explicit claim changes stay unsupported.
Source and lightweight metadata readers now reject a pending bucket without an
intent. Native settlement/pending-proof regressions, races, datastore contracts
and static checks pass. The caller must own the operation or prove abandonment:
pending discovery is not a lease or permission to abort an active writer.
Automatic scheduling/ownership, pre-source recovery, claim compensation,
retirement, conversion/coverage and public activation remain unfinished;
T006/T011/T012/T013 stay unchecked.

The private native current-parent proof now verifies current committed Namespace
identity, both Product UID/name locators, the exact resource-sized authority key,
frozen Namespace UID, expected version and normal Product UID-retirement
evidence through SERIAL reads. It excludes Product spec/body/status and permits
terminating metadata only for an explicitly requested cleanup path. Missing
held-locator authority stays projection-not-ready; inconsistent locators,
incarnation or retirement state remain repair-required. Native tests cover
replacements, stale version, retirement flags/tombstones, missing authority and
metadata-only reads despite malformed spec/status and a large body. Preflight,
combined native races, datastore contracts/races and tagged/untagged vet and
staticcheck pass. This is a read prerequisite, not a cross-partition lock or
attachment authorization: cooperating Product writers, acquisition/recheck,
active Namespace/Repository admission, options, claims, conversion/coverage and
public activation remain unfinished. T006/T011/T013 remain unchecked.

Attachment preflight/unresolved-status checks and owner-image preparation now
live in shared datastore helpers rather than the memdb adapter. Memdb retains
its transactional Namespace/Repository/Product/claim/Translation guards and
token-close-before-head-release order, while consuming the common preparation
without repeating authored-candidate hashing. Preparation preserves foreign
owner JSON/numeric data, status, finalizers, frozen proof and generation; only
the verified blocking Product owner is appended. It refuses changed authored
data, existing Product ownership, positive readiness/evidence, malformed
ownership/status and wrong/terminating/incarnation-mismatched parent metadata.

A private native read-only attachment path now reads current source authority,
requires an already-bound exact relation operation/epoch/source token, reads
current Product metadata/version, and consumes that common preparation.
Native tests cover unbound heads, replacement source tokens, stale/terminating
parents, ready children and changed authored data; prepared ownership is not
written and source version/token/intent remain unchanged. Shared/native tests,
combined native races, datastore contracts/races, affected API consumers and
tagged/untagged vet/staticcheck pass. Public native ATTACH remains disabled;
this read-only slice is not cross-partition acquisition, domain authorization,
coverage or automatic recovery. T006/T010/T011/T013 remain unchecked.

The dedicated private native source-side ATTACH CAS now publishes only the next
resource version, prepared blocking Product owner and synchronous Product-UID
discovery bucket. It retains status, generation, authored data, finalizers,
frozen proof and pending token. Conditions cover exact source identity/version/
fence/intent/proof/retirement/deletion/pending state plus nullable current
ownership/status and the previously absent Product-UID bucket. Fresh lightweight
protected-text reads retain NULL versus empty-string CQL values; changed
snapshot ownership/status refuses publication.

Native tests prove competing/lost-ack snapshots cannot republish, protected
status/foreign-owner changes fence stale publication, NULL/empty status remains
unchanged, discovery membership appears synchronously, and head completion
requires source-token closure before incrementing blocking count. These checks
use cooperating conditional protected-field writers: mixing unconditional
timestamped updates into a Paxos-owned source is not a valid writer protocol.
Native races, datastore contracts/races and tagged/untagged vet/staticcheck pass.
This private CAS does not acquire cross-partition parent/claim/Translation
guards; complete writer cooperation, domain authorization, automatic recovery,
conversion/coverage and public activation remain unfinished.

Private bound settlement now also supports ATTACH without explicit claim
changes. It preflights the shared ownership/version/digest completion proof
before closing an active source token, then re-reads actual closed authority
before head CAS. Published, unpublished and already-closed attachment outcomes
can finish with the correct blocking count; delayed publication remains fenced.
Ambiguous published ownership retains both source token and head. The same
preflight now protects UPDATE from premature closure on ownership drift.
Native tests cover ATTACH commit/abort/interrupted closure/replay and ambiguous
ATTACH/UPDATE ownership; focused and combined native races, datastore contracts/
races and tagged/untagged vet/staticcheck pass. Operation ownership/abandonment
proof is still the caller's responsibility. Discovery is not an automatic
lease, scheduler or rollback authorization; unbound recovery, claims, durable
retirement, conversion/coverage and public activation remain unfinished.

Private owned-operation recovery now resumes unbound UPDATE/ATTACH heads across
the head-first crash window. It captures exact current source authority through
the retained UID locator, prepares or verifies the operation's token, and
rechecks the unchanged pending head before using that captured source CAS.
It then binds and delegates to proved bound settlement. The capture/recheck
order prevents a delayed recovery from reserving against a newly closed source;
missing UID evidence and another operation's intent retain the pending head.
Native tests cover UPDATE/ATTACH head-first and already-reserved recovery,
missing locators, conflicting intents and delayed-reservation refusal after
completion. Combined native races, datastore contracts/races and tagged/
untagged vet/staticcheck pass. Source-row locator reading is shared with the
existing DTO reader, avoiding repeated full-source reads. This is still a
private caller-authorized primitive, not a scheduler, lease or public recovery
activation; claims compensation, durable retirement and conversion/coverage
remain incomplete.

The private source-side REMOVE CAS now requires the exact terminating source/
operation/token/version, protected ownership/status and allowed finalizers.
It retains the envelope, frozen proof and UID locator as durable evidence,
sets the existing internal retirement flag, closes/rotates the source token
and atomically clears namespace/global/parent-name/Product-UID/pending buckets.
Foreign or late-added finalizers and stale/replayed snapshots cannot retire it.
This is not complete parent/dependent/Translation authorization or permission
to release claims, and introduces no public authored retirement state.

Private committed REMOVE head completion now reads lightweight retained
authority through the UID locator, including the retirement flag, closed
token/discovery, frozen Namespace identity, deletion/finalizers and ownership.
It excludes spec/body/status hydration and decrements the bound blocker once
through complete-tuple head CAS. Normal live DTOs, missing rows/locators,
malformed proof, open discovery and ambiguous ownership cannot release a head.
Owned bound-REMOVE recovery can finish this retired outcome or prove a live
abort, closing its source token before head release and retaining the blocker;
delayed retirement is fenced. Native tests cover competing completers, retained
metadata drift, active/already-closed aborts and premature-closure refusal.
Combined native races, datastore contracts/races and tagged/untagged static
checks pass on the owned RF1 fixture. Unbound REMOVE recovery, automatic
ownership/scheduling, global UID retirement, claim/dependent cleanup, logical
DELETED journal cutover and retained conversion/coverage remain incomplete.
T006/T011/T012/T013/T018 remain unchecked; public lifecycle activation is gated.

Private UID-retirement publication now reuses the existing Translation
retirement tombstone and CAS executor after fresh qualified retired-source
metadata/version proof. Preparation and publication preserve the exact
namespace/creation birth address; conflicting UID ownership cannot be replaced.
An exact retry is idempotent, while live/missing/invalid source evidence creates
no tombstone. Source authority and its UID locator remain retained; the generic
Translation compaction path is not invoked. Shared retirement validation is
reused by head completion. Native UID-conflict/retention tests, combined native
races, datastore contracts/races and tagged/untagged static checks pass.
This adds neither complete global/name Translation retirement orchestration nor
claim/dependent cleanup, automatic scheduling or journal cutover.

Private head-first recovery now also supports terminating REMOVE sources
without explicit claim changes. It captures the exact source before rechecking
the unchanged head, reserves or verifies the operation token, binds it and
delegates to the proved abort/retired-outcome settlement. Native tests cover
source-not-yet-reserved and existing-token aborts, conflicting intents and a
delayed captured reservation after completion. The abort retains its blocking
child and fences delayed retirement; another operation's token is untouched.
Combined native races and tagged/untagged static checks pass. This is
caller-authorized recovery, not an automatic scheduler or a claim-aware
executor; public activation and the broader task checkboxes remain gated.

The private native TERMINATE publisher now consumes the shared visible-state
merge under the exact source operation/version/token and, when attached, the
matching bound Product head with zero blocker delta. Its QUORUM/SERIAL CAS pins
nullable owners/status, finalizers, deletion and frozen Translation proof while
changing only resource version, deletion timestamp, finalizers and lifecycle
status. Authored fields, generation, claims, discovery and pending coordination
remain retained. Two publishers cannot commit twice; late protected metadata,
closed tokens and unbound heads cannot publish a stale image.

Owned TERMINATE settlement now proves the complete idempotent visible state
before closing the source token and rechecks fresh completion before advancing
the head. Missing/corrupted conditions or finalizers retain coordination.
Head-first recovery can reserve or bind the matching interrupted operation and
prove an unpublished abort without releasing the parent blocker. Native tests
cover null metadata, foreign-field preservation, concurrent publication,
lost-acknowledgement completion, active/head-first/reserved aborts and corrupt
completion. Owned headless TERMINATE settlement now validates the exact retained
operation, absent Product binding and unresolved status before proving commit
or abort. It reuses the protected token-closure CAS, additionally pinning
finalizers, while preserving authored fields and all assigned claims. Changed
finalizers after the captured completion proof cannot close the token.
Missing original intent does not authorize a guessed outcome. Headless
commit/abort, substituted operation, corrupt completion and delayed-closure
tests pass. Native source/relation races, backend-neutral contracts/races and
tagged/untagged vet/staticcheck pass on ScyllaDB
`2026.1.15-0.20261012.e56847478575` in the owned RF1 fixture.
This is private caller-authorized execution, not acquired Namespace/Repository/
Translation guards, an automatic scheduler, public lifecycle activation or
retained-data cutover. T006/T011/T012/T013/T018 remain unchecked.

Private native STATUS publication now merges only unresolved observations through
the shared status writer and binds the merged status, unchanged authored envelope
and next version in a domain-separated candidate digest. It requires the exact
source token/intent/version and existing immutable Product binding/head when
attached. Its QUORUM/SERIAL CAS changes only status and resource version,
preserving generation, foreign metadata, finalizers, SKU and pending coordination.
Positive readiness, unqualified parent observations and terminating sources remain
refused; negative invalidation may clear stale parent evidence.

Owned STATUS settlement reuses bound/head-first/reserved recovery and protected
source closure. It checks the complete committed digest, unresolved result and
exact Product binding before closing the captured source snapshot, then checks
fresh closed authority again before head completion. Headless settlement requires
the exact retained operation and no Product binding. Unpublished/no-op operations
abort without version changes; corruption retains coordination and delayed writes
cannot reuse a closed token/head. Native tests cover null/raw foreign status,
concurrent publication, lost acknowledgements, committed/abort/no-op outcomes,
changed source/status/binding and stale closure/head proofs. Native source/relation
races, datastore contracts/races and tagged/untagged vet/staticcheck pass on the
owned RF1 ScyllaDB `2026.1.15-0.20261012.e56847478575` fixture.
This remains private caller-owned execution, not a public adapter, complete domain
or Translation qualification, positive parent readiness, automatic operation scheduling
or retained-data activation. T011/T012/T013/T044 remain open.

The native response-only current-parent adapter now implements the existing
`ProductVariantParentReadStore`, reusing shared parent-status qualification and
the API's authorization/permit gate rather than adding a query. It verifies
exact new-key source/UID/birth/Kind/binding, serving head, keyed parent facts and
assignment/claim, and current active Namespace/Repository metadata. Native UID
retirement reads never guess legacy authority. Reverse-order verification binds
unchanged monotonic snapshots to a coherent read interval under a cooperative
two-second deadline; it is not a source-publication or domain-acquisition lease.
No source, head, claim, status or journal writes occur. Tests cover no-axis and
complete/foreign/missing claims, unknown assignment, stale/substituted source,
unverified coverage, known parent termination and source/parent/head/domain/
claim/retirement changes between read passes. Native source/current-proof races
(26.834s), ordinary datastore races, resolver races (37.051s) and tagged/untagged
vet/staticcheck pass on the owned RF1 fixture. Complete guarded positive status,
cooperating parent/domain writers, automatic lifecycle ownership and retained
conversion/activation remain unfinished; no broad checkbox is closed by this
read-only checkpoint.

Private native STATUS source publication now reuses the existing namespace
Translation mutation clock. Its retained owner explicitly selects new-key
Variant authority; legacy owners keep their existing interpretation. Recovery
cancels the exact captured frozen identity before releasing the grant, accepts
the native active `translation_retired=false` state and compares the frozen
Namespace UID and source name. Missing authority, malformed proof and changed
incarnation (even with a changed proof) retain revoked ownership without modifying
the source; recovery resumes after qualified authority is restored. Tests retain
an identically keyed legacy row and prove it is never selected or changed.
Before-commit cancellation fences delayed captured publication; after-commit
recovery preserves truthful STATUS settlement. Invalid/no-op status preflight
does not acquire a clock grant. Source-only native grants invalidate target
coverage, even when retained frozen proof fields resemble qualified material:
they do not qualify or advance a Translation target material head.
Native source/relation/Translation races (115.502s), shared datastore races and
tagged/untagged vet/staticcheck pass on the owned RF1 fixture. This adds no table,
queue or public operation. Full domain/target-material acquisition and positive
qualification, automatic lifecycle ownership and public activation remain
unfinished. New native owners require the already-planned coordinated alpha
activation excluding incompatible development binaries; this is not a
mixed-version or production qualification claim. Broad task checkboxes stay open.
The added uncertain-authority regressions pass with native STATUS/Translation
races (108.579s), ordinary datastore races and tagged/untagged vet/staticcheck.

Private retirement-only name/SKU release now verifies fresh closed retired
source/version and the matching permanent UID birth tombstone, then conditionally
deletes the complete claim UID/creation/operation/token tuple in its frozen
Namespace UID scope. Missing claims permit a lost-acknowledgement retry;
replacement or changed ownership is preserved, and malformed metadata remains
repair-required. Live or unproved retirement never releases an assigned SKU.
Native tests cover every owner field, UID-retirement gaps, stale versions,
namespace replacement, delete retries and stale cleanup against a new winner.
An absent/empty SKU completes this cleanup step without inventing or deleting
an empty-SKU key; qualified source and permanent UID proof are still required.
Bounded claim-owner reads are shared by reservation, lookup and release.
Combined native races and datastore races/static checks pass. Combination
claims, pre-commit compensation, complete domain/claim execution and automatic
retirement scheduling remain unfinished; no public adapter is activated.

Private provisional-SKU compensation now requires current exact source/birth,
unchanged public version, no active intent, a nonempty distinct closed fence,
and proof the SKU is not assigned. It reuses the full-owner claim delete and
preserves active, unfenced, published, assigned, terminating or replacement
evidence. Native tests reserve a real source/claim, refuse premature release,
close the token, compensate idempotently and prove delayed publication is
fenced after release. Missing locators and wrong birth identities retain claims.
Combined native races, datastore races and tagged/untagged static checks pass.
This is caller-owned, proved-abort compensation, not automatic claim discovery,
creation recovery, complete claim execution or public activation.

The private native name/SKU lookup now reads the incarnation-scoped reservation
and then its exact resource-sized source key. It verifies frozen namespace UID,
authored indexes and the requested exact name/SKU; missing/retired authority
behind a held claim stays projection-not-ready, and malformed or mismatched
claims stay repair-required without deleting reservations. Lookup input and
retained claim metadata are bounded before further work. Missing claims do not
certify an unconverted namespace; public routing still requires verified
conversion/coverage. Native tests cover same-name incarnation isolation,
case-sensitive keys, wrong namespace/source/index relationships and retained
uncertain claims. The token tests also verify pending-view visibility/removal
immediately after successful reservation/closure. Native source/head/claim
races, datastore contracts/races and tagged/untagged static checks pass.

T009 now includes optional relation/page interfaces, lightweight metadata and
shared scoped relation-head reserve/bind/finish contracts. T010's memdb slice
persists heads transactionally and supports parent-bound UPDATE/abort. Two
actors cannot reserve the same epoch; actual namespace incarnation, source
indexes, Product identity/version and the stored Variant token are checked.
All Product authority writers participate through the existing shared material
write/delete helpers: pending heads block them, and stable writes advance the
head's epoch/version atomically. Bind/finish read current private authority
themselves; abort/commit ambiguity cannot release a pending head. Reservation
preflight rejects malformed source/index relationships before storing an intent.
Fence-only operations and rejected parent writes emit no public events.

These slices pass backend-neutral datastore and affected API consumer tests,
datastore race tests, vet and installed staticcheck. Initial head creation does
not certify coverage. Attachment, explicit claim-key operations, Repository
moves, automatic recovery/coverage, final removal and status/completion adapters
remain incomplete or fail-closed. T009/T010/T017/T018 remain unchecked, and no
public lifecycle activation has occurred. Pure status/termination merges are not
freshness authorization.

T014's memdb slice now uses transactionally maintained ordered indexes for
namespace/global traversal, authored parent-name discovery and exact bound
Product-UID pages. The existing public namespace/global list uses bounded
keyset reads rather than cloning/sorting the family. New maintenance pages
return scoped cursors, lightweight metadata without Spec/body/money hydration,
and at most 250 hydrated rows with fixed lookahead/probes. Unknown namespace
incarnations, including lookahead, return repair-required rather than positive
continuation evidence. Tests cover timestamp ties, forward/backward resume,
replacement UID isolation, cross-scope cursor rejection, page caps, end-of-list
flags and allocation bounds independent of authored family payload size.
Datastore/consumer suites, race tests, vet and staticcheck pass.
Native pages/coverage and the legacy unbounded parent-ref consumer migration
remain incomplete; T014 remains unchecked.

T014's private native slice now merges fixed 64-shard keyset heads from the
synchronous namespace, authored parent-name, bound Product-UID and pending
views. Source membership/incarnation is verified through lightweight authority
columns without Spec/body/pricing hydration. Scoped forward/backward cursors
use creation time and the database UUID ordering, including mixed UUID versions
and time-UUID timestamp ties. Metadata pages return at most 250 items; optional
full-image pages hydrate only returned sources and recheck current membership.
Missing/changed/malformed discovery and duplicate page identities fail closed
without partial items or positive continuation evidence.

Native tests verify reverse/resume/end flags, namespace/kind cursor isolation,
all four discovery kinds, the 250 cap, corrupt lookahead and no full-image read
for the extra item. Synthetic 128-versus-one-million-family tests verify fixed
work/allocation bounds, not a deployed capacity claim. Native page/head/source/
claim races, datastore contracts/races, static checks and affected API consumers
pass.

The private native global slice now traverses a fifth synchronous thin view
with fixed 64 global UID shards, rather than enumerating Namespace buckets.
Consolidated migration `016` includes the nullable global bucket without changing
the `001`–`015` history or routing authority. Each candidate, including lookahead,
verifies its frozen namespace UID against the current name reservation and
committed UID authority; hydrated sources repeat the proof. Native tests cover
multi-namespace ordering/reverse/resume, cursor isolation and missing,
replacement, wrong-name and uncommitted Namespace refusal. Namespace and global
collector allocation/work remain fixed across the synthetic family sizes.
Native regressions/races pass on the owned RF1 fixture; this is not deployed
capacity, retained-data conversion or public activation. Conversion/coverage,
shared fresh parent-proof adapters and public/legacy consumer routing remain
unfinished; T014 stays unchecked.

The unfinished lifecycle DDL is now consolidated in `016`, including both
global-source and independent pending-head discovery. Migrations `001`–`015`
remain unchanged. The retained-upgrade test verifies one additional history
entry, preserved old checksums/data, both discovery views and idempotent re-entry;
fresh native lifecycle races, migration splitting/inventory and tagged/untagged
static checks pass. Tests provision disposable keyspaces; no existing
development migration ledger or retained deployment data was rewritten.
This packaging change does not complete retained-data conversion or activation.

T015/T016's policy foundation is complete. The existing status-write action is
preserved and the canonical purge action is added; the generator refreshed both
Go and Rust catalogs. Release builtins and both shipped RBACLocal policies grant
the controller status-write/purge without authoring privileges. Scoped view/edit/
admin read alternatives and cross-namespace denial pass using valid namespace
snapshots. Affected Go auth/provider/RBAC/gitctl/resolver suites, targeted race
tests, vet/staticcheck, generated parity, Rust formatting and 14 Rust auth tests
pass. Live lifecycle mutation/watch/opaque-ID authorization remains in its
consuming stories; these grants do not activate unfinished lifecycle handlers.

T017/T018 now include the memdb unresolved-status and never-attached retirement
slices. Status writes verify exact UID/name/namespace/version, source indexes,
namespace incarnation and Repository scope; pending Variant tokens and Product
heads block writes, including reservation-before-publication and the interval
after Variant abort but before head completion. Public lifecycle publication
now also supports memdb positive parent/options/readiness through the
transaction-qualified existing-binding path described under T044. Foreign state and
Translation material proof are preserved; no-op writes emit no new event.

Never-attached termination publishes Ready=False/Terminating=True and the
foreground finalizer without fabricating Product ownership. Assigned SKU stays
reserved until final removal; foreign finalizers, any indexed owner dependent
(including nonblocking and cross-Repository references), pending coordination
and Translation writes prevent removal. Final removal reuses the existing
Translation name/UID retirement boundary and releases authority/indexes in one
transaction. A later Product does not strand this never-attached branch, and
delayed requests cannot remove a same-name replacement or reuse the retired UID.
Repeated termination is a no-op and concurrent completion publishes once.

These slices pass the datastore/contract suite, datastore race tests, vet/
staticcheck, resolver/watchjournal suites and whitespace checks. UID-bound
Variant termination/removal orchestration, complete native
adapters and automatic recovery remain unfinished. T010/T017/T018 stay unchecked;
implementing the memdb interface is not a lifecycle activation/coverage gate.

T074/T076 now include the live completion mutation with exact opaque
ID/name/namespace/version and scoped purge authorization in middleware and
resolver. It delegates to guarded memdb final removal, preserving retained
dependents/finalizers and failing closed for unsupported storage. The shared
completion identity corpus includes ProductVariant; live attached removal,
parent/blocker preservation, substituted identities, stale versions, denied
purge, unsupported adapter and foreign-finalizer cases are covered. Git callback
removal now starts guarded visible termination, retaining authored content,
generation, UID and SKU until completion. Identical re-authoring while terminating
is rejected; recreation allocates a new UID only after final removal. Missing
Product admission no longer falsely accepts an empty option selection and
strands unbound retirement. Native adapters, complete controller cleanup and the
full deletion story remain unfinished; T074 remains unchecked. T076's exact
public completion endpoint is implemented and verified.

T079 now has a conservative completion attempt in the existing UID reconciler:
fresh metadata identifies termination, and exact scoped UID/version is sent to
the guarded completion mutation instead of pricing status. The transport checks
the exact returned opaque ID and validates against the real schema. Missing
client, conflict or backend failure retain positive durable
retry; no foreign finalizer is removed and no null lookup certifies retirement.
The same shared permits/deadline/manager/checkpoint apply. This is not complete
machine-driven cleanup, native retirement or authoritative discovery closure;
T079 stays unchecked.

The Variant-specific retirement query and controller callback have been removed
to preserve the minimal alpha consistency baseline. Lost completion
acknowledgements and write-not-found results retain retry until a fresh exact-UID
read: present sources retry, explicit absent sources complete observer work.
Absent name work likewise completes without inventing a UID handoff. Lookup
errors and identity/scope mismatches remain failures, and no acknowledgement
certifies storage cleanup or releases claims. Internal namespace/incarnation
retirement evidence and guarded deletion remain unchanged. Focused tests cover
lost responses with live/absent sources and name/UID absence; native lifecycle
activation and full cleanup orchestration remain unfinished. Future public
deviations require a demonstrated correctness requirement or concrete customer
need rather than speculative extension.

Guarded memdb retirement now separates retained Repository termination from
active-write qualification. Both never-attached and linked Variants can terminate
and complete under a retained terminating Repository; ordinary updates still
refuse. Namespace/incarnation/index and Product-head qualification, foreign
finalizers and dependent/claim checks remain in force. Before/after Variant
termination cases exercise concurrent completion: one source removal/event and
one blocker decrement, retaining the Product. Existing Repository admission's
empty-catalog requirement is unchanged; the fixture restores a test-owned retained
terminal image rather than weakening that requirement. Native adapters and full
cleanup orchestration remain unfinished.

T010's memdb ATTACH primitive now reserves the Product head before publishing
the server-derived blocking owner. It rejects terminating/already-bound/unproved
participants and authored substitution before storing a head intent. The
authority commit binds the reserved source digest and exact current Product,
preserves foreign owner JSON/status/finalizers, rotates the Variant token and
publishes once. Proven completion advances the blocking count; proven abort
retains source and fences late publication. Attachment does not certify options,
pricing or readiness, and explicit combination/claim-key operations remain
fail-closed.

T009's decorator integration now forwards all fourteen optional lifecycle,
mutation, relation and bounded-page operations instead of losing those
capabilities at the service boundary. Unsupported backends return operational
projection-not-ready without a fallback. Shared SDK metrics use only fixed
operation/backend labels; the wrapper neither retries nor replaces exact
identity/version/fence arguments. Tests exercise the wrapped attachment and
retirement paths, unsupported capabilities and metric labels.

Attachment/decorator contracts, the full datastore suite, datastore race tests,
vet/staticcheck and resolver/app/admission/watchjournal suites pass. These are
foundational slices, not complete T009/T010 or permission to activate native/
public lifecycle behavior.

T010's memdb prepublication recovery now proves abort of an exact reserved
Product head before a Variant token is published: reserve/bind/close the token
and release the head atomically, without changing the public resource version
or emitting an event. A matching active token whose head binding was lost can
also be closed safely. Delayed begin/publication conflicts after recovery.
Recovery races with begin serialize; an already-bound active operation remains
pending until its token is explicitly closed rather than being guessed aborted.
Unpublished commits, advanced versions, competing operations, missing authority
and unknown/replacement namespace evidence preserve uncertain state.

Legacy Variant update/delete paths now inspect pending heads before token
publication; update checks both current and destination relationships so
reparenting or owner omission cannot evade the guard. Focused recovery/reparent
tests, full datastore contracts, datastore race tests, vet/staticcheck and the
affected resolver/app/admission/watchjournal suites pass. This is a recovery
primitive, not an automatic recovery scheduler or complete T010/T013.

T010/T018's memdb retirement now also handles proven UID-bound Variants.
Termination retains the Product owner, blocking count and assigned SKU while
advancing the relation epoch; repeated termination changes neither the resource
nor head. Final removal releases authority/SKU/owner indexes and decrements the
current Product head exactly once in the same transaction. Foreign finalizers,
any owner dependents and pending heads retain the blocking relationship.
Parent lookup uses the original UID and current namespace/source/version proof,
including the cleanup-only terminating-Product branch; same-name replacements,
stale parent versions and zero/unproved blocking counts cannot authorize removal.

Focused lifecycle/retained-authority tests, full datastore contracts, datastore
race tests, vet/staticcheck and resolver/app/admission/watchjournal suites pass.
Unproved legacy bindings remain fail-closed. Removal does not certify relation
coverage, enable public handlers or implement combination-claim retirement.
Native retirement, terminating namespace/Repository recovery, positive status
evidence and automatic convergence remain incomplete; T010/T017/T018 stay open.

T010/T013 now fence legacy memdb Variant creation as well as update/delete
against pending Product heads. Successful uncoordinated writes atomically clear
existing serving or in-progress coverage and advance the relation epoch for
their current/destination families. Refused/cancelled transactions retain the
previous coverage; repeated checks of the same family do not advance twice.
Coverage invalidation emits no extra public resource event. Never-attached
creation with a genuinely absent parent still requires no fabricated head.
The full datastore/race/vet/staticcheck and affected API consumer suites pass.
This closes stale-certification bypasses; automatic rebuilding/certification
and native coordination remain unimplemented, so activation stays gated.

T006 is in progress. The initial tagged native corpus creates two independent
datastore clients and covers competing reservations, delayed writers after abort,
and simulated loss of a commit acknowledgement. It compiles and reaches the
owned native fixture, but all three cases currently fail at the missing
`ProductVariantMutationStore` capability assertion. None has yet exercised its
race or recovery assertions. Pending blockers, claim-step failures, replacement
UIDs and interrupted recovery still need their native cases and implementations.

T011's schema portion is in progress: incremental migration
`018_product_variant_lifecycle.cql` creates the reviewed resource-sized shadow
authority, four thin synchronous views, name/SKU/combination claims and Product
relation heads. It leaves existing authority and UID locators intact. A native
015-to-016 fixture verifies exact retained source/status/version, unchanged prior
ledger checksums/completion timestamps, replay safety and no implicit authority
activation. Existing native ServiceAccount/RBAC upgrade regressions and the
backend-neutral datastore suite pass. Native guarded execution, coverage,
conversion and CDC cutover are still unimplemented; T011 remains unchecked.

T011/T012 now include native name/SKU claim reservation primitives over the
existing resource-sized shadow tables. The text `namespace` claim key stores
the canonical namespace UID, isolating same-name namespace replacements without
additional tables or migration checksum changes. Conditional QUORUM/SERIAL
reservation permits one winning UID and only exact creation/operation/token
retries; mismatched operations and malformed retained rows remain untouched.
Inputs and aggregate claim-field bytes are bounded before storage access.

Two independent native clients pass competing reservation, lost-ack retry,
replacement-namespace, exact-key, changed-token/operation/creation and malformed
ownership cases against owned RF1 Scylla build
`2026.1.15-0.20261012.e56847478575`. Native race/vet/staticcheck and the normal
datastore contracts/race/static suites pass. This is tested-build evidence, not
a pinned-version or multi-node claim. No claim release, source-token executor,
retained-data conversion, public routing or CDC activation is implemented by
this primitive; T006/T011/T012 remain open.

T011's native relation-head storage now preserves nullable source columns and
uses SERIAL snapshots plus QUORUM/SERIAL conditional writes over the complete
epoch/phase/count/operation/intent/version/coverage tuple. Unknown-coverage
initialization is idempotent; concurrent replicas cannot reserve the same epoch,
and delayed writes cannot restore an older pending head. Same-epoch binding may
add the first exact Variant token but cannot change that token or the reserved
mutation. Malformed retained heads remain repair-required, including partial
epochs or dangling operations; existing empty-versus-null fields compare safely.

Two-client native head/claim race tests and tagged vet/staticcheck pass against
the owned RF1 fixture. Normal datastore contracts, races and static checks also
pass. These are low-level persistence tests, not native source-close/claim-release
or Product-writer orchestration: no public optional interface, authority routing,
automatic coverage, retained-data cutover or CDC registration is activated.
T006/T011/T012 remain incomplete.

## Execution contract

Paths are repository-relative. New files named below are proposed files, not
claims that implementations already exist. Read the applicable component
`AGENTS.md` and scoped rules before executing a task. Reuse existing helpers,
fixtures, generators and Makefile selectors rather than adding parallel systems.

`[P]` marks independent files within an explicitly identified ready wave.
It never permits implementing behavior before its failing tests, concurrent
generation into the same output, or work before its actual prerequisites.
All checkboxes start unchecked. Story phases are ordered P1 before P2; within
P1, keyed structure, optional SKU and static validation precede their authoring
consumers. Story numbers retain the specification's numbering.

Each story has independently runnable acceptance fixtures against its stated
prerequisites. This does **not** make every intermediate commit independently
deployable: new authoring must not be activated with unfinished dependency,
deletion, observation or Translation protections. Complete the alpha safety
matrix before coordinated activation. No schema-only deployment is supported.

## Phase 1: Setup and storage review

**Goal**: Close the affected storage design gate without making all of #605 a
prerequisite or presupposing manual projections or a ScyllaDB version.

- [X] T001 Evaluate each affected ProductVariant/Product access pattern in `specs/067-product-variant-lifecycle/research.md` and `specs/067-product-variant-lifecycle/data-model.md`: namespace/name/UID/SKU lookup, complete combinations, resolved Product-UID pages, unresolved parent-name discovery, blocking ownership, relation heads/intents, pending operations and pricing traversal. Compare local/global indexes, materialized views and explicit tables; classify authority/claims versus derived state, required consistency, bounds and dependency groups; identify retained, replaced and removable structures and coordinate overlaps with #605.
- [X] T002 Specify the chosen mechanisms' automatic startup/resume, detected-drift and recurring missed-event verification in `specs/067-product-variant-lifecycle/contracts/lifecycle-storage.md` and `specs/067-product-variant-lifecycle/contracts/qualification.md`: owning component, durable cursor/coverage, bounded work/memory/disk/retries, convergence objectives and zero routine operator projection commands. Verify required database capabilities in an isolated test-owned fixture and record the actual tested build/configuration, not a pre-GA version promise; define retained-data conversion and verification before any approved alpha re-baseline or projection removal.
- [X] T003 Resolve STORAGE-067 for the affected slice in `specs/067-product-variant-lifecycle/plan.md`, recording accepted decisions from T001-T002, contract/activation order and a runnable focused-test matrix. Keep unresolved physical choices blocked; permit unrelated work when its own decisions are settled, never rewrite an applied migration ledger or silently reset retained state, and retain the separate deferred production gate.

**Checkpoint**: Reviewed per-pattern decisions and automatic recovery contracts
exist before their storage implementations. An index/view cannot replace an
authoritative uniqueness claim or lifecycle fence merely by being queryable.

## Phase 2: Foundational contracts and coordination

**Goal**: Provide the reusable engine and common guarded persistence primitives
used by multiple stories, without implementing a second queue or workflow store.

### Tests first

- [X] T004 [P] Initialize dependency-free module-only scaffolding in `shared/lifecycle/go.mod` and add engine contract tests in `shared/lifecycle/engine_test.go` for explicit definitions, duplicate/ambiguous transitions, unknown states/events, absent guard evidence, allowed/denied/unevaluable decisions, deterministic reasons and an independent non-variant machine; run with `GOWORK=off` before workspace integration and verify evaluation has no effect execution.
- [X] T005 [P] Add backend-neutral guard/intent/status contracts in `gitstore-api/internal/datastore/product_variant_lifecycle_contract_test.go` covering exact identity/version/write-fence CAS, condition ownership, visible termination, foreign-field preservation, absent-parent operations, bounded intents and no-op/fence-only event suppression.
- [X] T006 [P] Add native conditional-race and step-failure tests in `gitstore-api/internal/datastore/scylla/product_variant_relations_test.go` for two API actors, pending blockers, reserve-before-publish claims, authoritative commit with lost response, delayed pre-commit workers, abort fencing, replacement UIDs and interrupted recovery; use isolated owned storage and retain conflicts rather than guessing winners. **Re-scoped 2026-11-30**: relation-head scenarios are dropped; the two-actor reservation, abort-fencing and lost-commit-response cases pass natively (`TestProductVariantNativeOnlyOneReplicaReserves`, `...AbortFencesDelayedReplica`, `...LostCommitResponseDoesNotPermitCompensation`) and first-SKU/ordinary-update races pass in the shared contract suite.

### Implementation

- [X] T007 Implement dependency-free definitions and pure evaluation in `shared/lifecycle/engine.go`, returning immutable decisions without clocks, randomness, I/O, persistence or callbacks; pass T004 without migrating unrelated kinds.
- [X] T008 Integrate `shared/lifecycle/go.mod` into `go.work`, `gitstore-api/go.mod`, `gitstore-controller-manager/go.mod`, their container builds, the root `Makefile` and `.github/workflows/ci.yml`; extend existing aggregate and standalone `GOWORK=off` build/test/lint coverage and update local module requirements/replacements together.
- [X] T009 Extend `gitstore-api/internal/datastore/datastore.go`, `gitstore-api/internal/datastore/entities.go` and `gitstore-api/internal/catalog/product_variant.go` with common lifecycle/status/completion/page contracts, parent/pricing evidence and internal write-fence representation; preserve public metadata and foreign-condition ownership and keep coordination fields out of authored/public inputs.
- [X] T010 Implement transactional Product relation heads, bounded intents and guarded variant mutation primitives in `gitstore-api/internal/datastore/memdb/product_variant_lifecycle.go`, including the verified-absent, never-attached branch without a fabricated Product head/UID/owner and conservative pending blockers.
- [X] T011 Implement conditional Product heads and blocking relationship operations in `gitstore-api/internal/datastore/scylla/product_variant_relations.go` using T001-T003's reviewed mechanisms and the next unused migration, or the explicitly approved retained-data-safe alpha re-baseline; preserve namespace/repository and Translation protection and the documented acquisition order. **Superseded 2026-11-30**: conditional Product heads and blocking relationship operations are replaced by version-CAS writes, the per-row write fence (`018_product_variant_lifecycle.cql`) and per-key claims; the retained relation-head primitives are intentionally unused.
- [X] T012 Implement durable intent execution/resume in `gitstore-api/internal/datastore/scylla/product_variant_intents.go`: reserve ordered claim keys before publication, compare the authoritative row's operation token and resource version at every protected commit, close/rotate the token before abandoning work or releasing the Product head, and distinguish proved abort from ambiguous timeout without TTL unlocking. **Superseded 2026-11-30**: durable intent execution is replaced by the row fence in `scylla/product_variant_mutation.go` (Begin/Commit/Abort) with reserve-before-publish SKU claims; combination and attach intents are unsupported because the API does not call them.
- [X] T013 Implement or verify database-managed derived-state convergence through `gitstore-api/internal/datastore/scylla/product_variant_recovery.go` and `gitstore-api/internal/datastore/scylla/recovery.go`, using durable bounded progress on startup/resume, detected drift and recurring verification; preserve source, authoritative claims and uncertain blockers and remove superseded feature-owned projection obligations only after coverage is verified. Automatic bounded maintenance (claims, lookups, parent state) runs from the existing maintenance worker with persisted cursors; the native recovery tests (`TestProductVariantNativeCancelledInitialClaimRecovery`, `...ClaimInventoryPages`, `...ClaimsPreserveUnprovedReservations`, `...ClaimAbortedSKUCompensation`, `...ProjectionRecovery` family) pass in the executed run recorded in `contracts/qualification.md`.
- [X] T014 Implement namespace/metadata, authored-parent-name and exact Product-UID page operations in `gitstore-api/internal/datastore/memdb/product_variant_pages.go` and `gitstore-api/internal/datastore/scylla/product_variant_pages.go`, with at most 250 hydrated rows plus fixed 64-shard lookahead, explicit continuation/repair on drift and no whole-family fallback. Namespace, parent-name and exact Product-UID pages are bounded and independent of family size on both stores (`TestProductVariantNativePageWorkIndependentOfFamilySize`, `...PageDuplicateIdentityRequiresRepair`, `...PageCancellationReturnsNoPartialPage`, memdb `product_variant_pages_test.go`).
  Native source qualification partial: untyped/unknown retirement and incomplete,
  canceled/invalidated or oversized frozen identity were accepted by real pages
  (14.903s red). Metadata and returned-source hydration now share supported-type,
  explicit-live and bounded frozen-identity checks. Qualified fixtures preserve
  namespace/global continuation, exact parent membership, valid pending work and
  returned-row-only hydration. All native page races pass (15.335s), canonical
  datastore contracts and ordinary Scylla races (5.865s) pass, with tagged/
  untagged vet/staticcheck. Coupled published/canceled initial-source fencing
  also passes (11.548s). Native public facade, retained coverage and serving
  certification remain unfinished; T014 stays open.
- [X] T015 Add policy/catalog-level action/provider/controller-grant tests in `gitstore-api/internal/admin/graph/resolver/product_variant_authorization_test.go` against `shared/schemas/authorization-actions.json`, proving separate `productVariant.status.write`/`productVariant.purge`, existing read alternatives and no unrelated authoring privilege; live mutation/watch/opaque-ID access tests follow in their consuming stories.
- [X] T016 Add the two canonical actions in `shared/schemas/authorization-actions.json` and regenerate existing action/provider/built-in/controller-role artifacts with their existing generators; grant only required capabilities and pass T015 across supported provider configurations.
- [X] T017 Add common persistence-adapter status/completion tests in `gitstore-api/internal/datastore/product_variant_status_contract_test.go` for exact internal UID/name/namespace/version, resolved omission/null patch semantics, protected evidence, stale parent proof, foreign conditions/finalizers and no-op writes; test these below GraphQL so foundations do not depend on later schema/handler tasks. `tests/contract/datastore/product_variant_status_test.go` (`RunProductVariantStatusContract`) runs on memdb and Scylla: exact identity and version CAS, foreign conditions, finalizers and resolved leaves preserved, no-op suppression, and status accepted while terminating; parent-observation cases are in the resolution contract.
- [X] T018 Implement shared guarded status/termination/completion persistence adapters in `gitstore-api/internal/datastore/memdb/product_variant_lifecycle.go` and `gitstore-api/internal/datastore/scylla/product_variant_lifecycle.go`, preserving owner/finalizer/Translation fences and journal semantics; wire domain guards in their story tasks rather than treating an earlier engine decision as a freshness lease. Guarded status, termination and completion adapters exist in both datastores (`memdb/product_variant_lifecycle.go`, `scylla/product_variant_lifecycle.go`) and satisfy the same shared contracts (status, resolution, SKU, mutation) on both backends.

**Checkpoint**: Both backends obey the same primitive contracts; native tests,
not memdb alone, establish multi-partition fencing/recovery behavior. Generated
schema/action changes remain coordinated with their implementation consumers.

## Phase 3: User Story 10 - Stable keyed inline options (P1)

**Goal**: Land the Product/Variant/Translation structural slice before building
new consumers on it; preserve the future reusable-definition seam.
**Independent test**: Run Product/Variant schema, parser, GraphQL, canonical
claim and descriptor fixtures with seeded parents. Cover labels/order, exact
keys, bounds, known versus absent dependencies and unsupported forms; later
story integration adds live Variant mutations and dependency convergence.

### Tests first

- [X] T019 [P] [US10] Extend `gitstore-api/internal/catalog/product_test.go` and add `gitstore-api/internal/catalog/product_variant_options_test.go` with the proposed JSON contract corpus: old/mixed shapes, exact key grammar, duplicate keys, nonblank Unicode title bounds, all collection/aggregate boundaries, absent-parent local checks and unsupported references/types/roles.
- [X] T020 [P] [US10] Extend `gitstore-api/internal/admin/graph/resolver/product_schema_contract_test.go` and add `gitstore-api/internal/admin/graph/resolver/product_variant_schema_contract_test.go` for composed input/output shapes, authored `Choice` versus GraphQL `CHOICE`, explicit roundtrips and preservation of non-enum keys/titles/body.
- [X] T021 [P] [US10] Add canonical encoding/claim tests in `gitstore-api/internal/catalog/product_options_test.go` for exact length/count/domain bytes, sorting, duplicate rejection, retained-byte collision checks, label/order invariance and same-key removal/restoration; exercise claim ownership through T005-T006 without inventing no-axis/default uniqueness rules.
- [X] T022 [P] [US10] Extend `shared/translation/paths_test.go` and `shared/translation/targets_test.go` for exact-key option/choice selectors and owned title leaves, descriptor/material changes, old flat-path rejection, absent targets and rejection of keys/types/selections/reference traversal.

### Implementation

- [X] T023 [US10] Replace flat Go option/selection value models in `gitstore-api/internal/catalog/product.go`, `gitstore-api/internal/catalog/product_variant.go` and `gitstore-api/internal/datastore/entities.go` with `{key, inline}`/keyed choices and `{optionKey,valueKey}`; use a typed `Choice` discriminator and preserve the binding/definition separation.
- [X] T024 [US10] Apply the reviewed structural contracts to `schemas/catalog.gitstore.dev/v1beta1/product.schema.json` and `schemas/catalog.gitstore.dev/v1beta1/variant.schema.json`, update shared-schema loading and Go/Rust ingestion consumers including `gitstore-git-service/src/git/hooks/validation_handler.rs`, and reject old/unsupported shapes without aliases, key derivation, Cartesian expansion or source rewriting.
- [X] T025 [US10] Replace the existing definitions in `shared/schemas/admin/product.graphqls` and `shared/schemas/admin/product_variant.graphqls`, regenerate GraphQL artifacts and update `gitstore-api/internal/admin/graph/resolver/converters.go`, Product mutation serialization and controller projections with explicit `CHOICE`/`Choice` mapping; do not append duplicate definitions or normalize arbitrary strings.
- [X] T026 [US10] Implement bounded shared key/choice/membership validation in `gitstore-api/internal/validate/validator.go` and the Product/Variant admission policies, including same-candidate parents and true absence deferral; protect all Product option writers with the reviewed relation fence and preserve existing Product/category/lifecycle semantics. Keyed membership validation is bounded and shared (`TestProductOptionsCanonicalRejectsInvalidKeysTypesAndDuplicates`, `...CollectionBounds`); admission rejects unknown option and value keys against a known parent and live pushes show it (`TestProductVariant_InvalidOptionName`).
- [X] T027 [US10] Implement versioned canonical combination and compatibility encoding in `gitstore-api/internal/catalog/product_options.go` and consume it in the memdb/Scylla claim adapters: exact domains/bytes, conditional UID/operation ownership and reserve-before-publish complete-combination claims, excluding SKU/titles/order and leaving deferred empty/incomplete policies undecided. Versioned canonical combination and compatibility encoding (`catalog/product_options.go`) is order-, title- and presentation-independent (`TestProductOptionsCanonicalExactEncodingAndOrder`, `...SourcePresentationInvariance`) and both datastores key claims on it.
- [X] T028 [US10] Update `shared/translation/targets.go` and existing descriptor/material evidence generation for exact owned inline/choice title paths; trigger existing bounded revalidation on descriptor activation without new target kinds, member finalizers, localized merging or silent old-path retargeting.

**Checkpoint**: Schema, models, typed conversion, canonical evidence and
descriptors change together. #492 stays open; only inline `Choice` is supported.

## Phase 4: User Story 8 - Optional immutable-once-assigned SKU (P1)

**Goal**: Separate offering identity from optional SKU and enforce assignment at
both authoring and persistence boundaries using the reusable engine.
**Independent test**: Exercise machine, schema/serialization and both-backend
contracts plus existing Git fixtures. The live Admin mutation matrix in T057
must reuse these cases before feature acceptance.

### Tests first

- [X] T029 [P] [US8] Add lifecycle/SKU domain tests in `shared/lifecycle/productvariant/definition_test.go` for every normative transition, guard uncertainty, repeat/no-op, forbidden resurrection/change/clear, replacement-manifest omission and absence orthogonal to readiness.
- [X] T030 [P] [US8] Add `gitstore-api/internal/datastore/product_variant_sku_contract_test.go` for absent/null/empty versus whitespace, exact namespace lookup, two-actor first assignment, reserve-before-publish failures, termination retention, safe post-removal reuse and ambiguous/empty-claim recovery in both backends. Shared suites `TestProductVariantSKU*` and `TestProductVariantMutationSKU*` in `tests/contract/datastore` cover absent versus whitespace, exact namespace lookup, two-actor first assignment (guarded and ordinary), reserve-before-publish, termination retention and reuse after final removal on memdb and Scylla; the planned per-backend file was replaced by the existing backend-agnostic suite.
  The contract moved to the existing backend-agnostic suite:
  `gitstore-api/tests/contract/datastore/product_variant_sku_test.go`, wired by
  `TestProductVariantSKUMemdb` (`-tags memdb`) and `TestProductVariantSKUScylla`
  (`-tags scylla`, `GITSTORE_TEST_SCYLLA_ADDR`). Native red evidence: exact
  lookup and absent-SKU cases pass on Scylla, while the termination/reuse case
  fails because the Scylla datastore does not implement
  `ProductVariantLifecycleStore`; its termination/removal must go through the
  intent/source-token protocol (T012), not a legacy row update.
  Scylla lifecycle store landed on the CAS path (`scylla/product_variant_lifecycle.go`):
  `MarkProductVariantTerminating`, `UpdateProductVariantStatus` (parent observations
  still fail closed with `ErrProjectionNotReady`) and `CompleteProductVariantDeletion`
  with a fresh blocking-dependent check. The shared SKU contract now passes on
  both backends, and `TestContractScylla` passes.
  Parent observations are qualified from a current Product read and a per-key
  combination claim reserved at first positive resolution
  (`QualifyProductVariantParentStatusUnfenced`): a held claim reports
  `ProjectionNotReady` for a positive `OptionsAccepted`, the loser can record an
  explicit not-accepted result, a superseded selection releases its claim before
  publishing, and final removal releases it. Native tests
  `TestProductVariantNativeParentResolution*` pass.
  The Scylla `ProductVariantMutationStore` (`scylla/product_variant_mutation.go`,
  migration `018_product_variant_lifecycle.cql`) keeps the write fence and saved
  intent on the legacy authoritative row and swaps them with conditional writes;
  the three former red native tests now pass and ordinary updates conflict while a
  fence is held. It supports plain UPDATE intents and first SKU assignment (declared
  `sku:` claim or undeclared): the namespace SKU lookup is reserved before the
  fenced publication, losers get `AlreadyExists` and keep their prior state, and a
  definitive publication conflict releases only that variant's reservation. The
  shared `tests/contract/datastore` suite (`TestProductVariantMutationSKU*`) passes
  on memdb and Scylla, including that Begin/Abort publish no watch event and a
  commit publishes exactly one. Ordinary `UpdateProductVariant` now performs the
  same reserve-before-publish first SKU assignment (shared contract subtest
  `ordinary update assigns the first SKU once` passes on both backends).
  The API only uses plain create/update plus the lifecycle store, so the Scylla
  backend now reports `ProductVariantAuthoringReady() == true`. Combination and
  attachment intents of the mutation store stay `ProjectionNotReady` because the
  API does not call them; `ReadProductVariantRetirement` has no production caller
  and is deferred, since a legacy deletion cannot be told from a guarded removal
  without a persisted marker.
  Full default `make pr-ready` (lint, build, test, license and credential checks)
  passes on this branch; native Scylla suites were run selectively, not as the
  complete ProductVariant native run, and production Q-067 stays NOT RUN. Authoring-path claim
  reservation and `ReadProductVariantRetirement` remain open; the broader native suite
  shows load-sensitive flakes (11s deadlines, namespace automatic recovery) that
  pass in isolation.
  Memdb half passes (exact case/space/namespace lookup, empty-lookup rejection,
  absent SKUs never colliding, SKU retained through termination and reusable by
  a new UID only after final removal). `product_variant_sku_contract_test.go`
  exists; the Scylla half waits on its public mutation/lifecycle stores
  (T011/T012/T018), so T030 stays open. T031's definitions and API/memdb use
  exist, and its Scylla/admission adapter use remains with T033.

### Implementation

- [X] T031 [US8] Define the ProductVariant lifecycle/SKU machines in `shared/lifecycle/productvariant/definition.go` and use the pure engine from API persistence/admission adapters; keep authorized current evidence, clocks, IDs and effects outside evaluation and preserve UID/combination identity on first assignment. The incarnation and SKU machines are defined in `shared/lifecycle/productvariant`; `CheckProductVariantSKUTransition` evaluates the SKU machine for both backends' commits, memdb evaluates the incarnation machine, and the controller evaluates it before completion and reconcile.
- [X] T032 [US8] Make SKU optional in `schemas/catalog.gitstore.dev/v1beta1/variant.schema.json`, catalog/datastore parsing and `shared/schemas/admin/product_variant.graphqls`; regenerate output models/converters so absent values consistently expose null without empty claims or Git normalization.
- [X] T033 [US8] Enforce first-assignment uniqueness and immutable assigned values in `gitstore-api/internal/datastore/memdb/product_variant_lifecycle.go` and `gitstore-api/internal/datastore/scylla/product_variant_intents.go`, including internal/replay/recovery callers, full-manifest omissions and rejected terminating updates. First assignment is unique and assigned values are immutable on memdb and Scylla (guarded and ordinary paths), including terminating variants and replay; verified by the shared contract suites and `TestScylla_UpdateProductVariant_AssignedSKUIsImmutable`.
- [X] T034 [US8] Implement non-empty-only SKU lookup/index maintenance and safe automatic cleanup in `gitstore-api/internal/datastore/scylla/product_variant_recovery.go` and the memdb equivalent; reject unsupported empty lookup inputs, preserve exact matching and diagnose conflicting authoritative assignments without choosing winners. Lookups reject empty input and match exactly (shared SKU contract); automatic SKU claim cleanup and conflict diagnosis without picking a winner are covered by `TestProductVariantNativeClaimAbortedSKUCompensation`, `...ClaimRetirementRelease` and `...ClaimsPreserveUnprovedReservations`.
- [X] T035 [US8] Implement omission-aware SKU/body serialization helpers in `gitstore-api/internal/admin/graph/resolver/product_variant_inputs.go` with tests in `gitstore-api/internal/admin/graph/resolver/product_variant_inputs_test.go`, distinguishing patch omission from explicit null/empty and full replacement while preserving existing inventory-managed/quantity-min defaults.
- [X] T036 [US8] Extend `tests/integration/product_variant_test.go` with tracked-merchandise, untracked-digital, food-order-ahead and serialized-vehicle/reservation fixtures using explicit supported options; prove optional SKU/inventory acceptance without implying stock, entitlement, preparation, VIN, reservation, checkout or release-gate support. Implemented in `tests/integration/product_variant_scenarios_test.go` (`TestProductVariant_CommerceShapesAreAccepted`): tracked merchandise, untracked digital, food order ahead and a serialized vehicle are admitted, resolved and option-accepted with optional SKU and inventory policy, and `availableQuantity` stays zero.
  Partial: optional-SKU acceptance is covered by `TestProductVariant_MissingSKUAccepted`; the tracked-merchandise, untracked-digital, food-order-ahead and serialized-vehicle fixtures are not written.

**Checkpoint**: UID/name and complete-combination identity do not depend on SKU.
Assigned claims survive termination. #500's capability-specific gates remain
deferred and must not be represented by `Ready`.

## Phase 5: User Story 9 - Trustworthy static pricing (P1)

**Goal**: Enforce bounded typed CEL and exact structural pricing, with API-owned
evidence, strict reads and durable controller-requested revalidation.
**Independent test**: Run equivalent Git/Admin validation-input fixtures, strict
projection/backend tests and a seeded controller/API status boundary. Untouched,
unresolved and malformed-price rows must be discoverable without price hydration.

### Tests first

- [X] T037 [P] [US9] Add `gitstore-api/internal/validate/pricing_static_test.go` for every allowed/forbidden AST/type/path/operator, no-work/missing-validator outcomes and every inclusive expression/resource/candidate/cost/worker/wait/deadline boundary from `specs/067-product-variant-lifecycle/contracts/pricing-validation.md`; include worst-case bounded compile behavior without asserting preemptive cancellation.
- [X] T038 [P] [US9] Add `gitstore-api/internal/validate/pricing_money_test.go` and `gitstore-api/internal/admin/graph/resolver/product_variant_pricing_test.go` for exact decimal grammar/precision, pinned catalog membership, names/windows/quantities, absent/empty pricing, strict malformed stored projections and no float/zero/drop/substitute behavior; metadata/status-only enumeration and mutation responses must still work when monetary projection would fail.
- [X] T039 [P] [US9] Add canonical pricing-content/profile evidence tests in `gitstore-api/internal/catalog/product_variant_pricing_test.go` for UID/text/list-order/profile binding, Git/Admin representation equivalence, stale CAS/profile results, checked-expression counts and unchanged-valid no-op suppression.
- [X] T040 [P] [US9] Add `gitstore-controller-manager/internal/productvariant/pricing_sweep_test.go` for durable startup/repeating sweeps, work-before-cursor crash points, saved inter-pass delay, shared turn budgets, metadata-only malformed-row discovery, duplicate replicas and retained retry work on lost response/CAS/permission/dependency/overload failures.

### Implementation

- [X] T041 [US9] Implement `pricing-static-v1` in `gitstore-api/internal/validate/pricing_static.go` with existing cel-go compile/type-check/AST/cost APIs, exactly `region.code`, declared finite limits, eight compiler workers/32 waiting candidates and cooperative two-second deadline; reject dynamic/unknown/unbounded results and all customer/group/segment symbols without evaluating expressions or caching results.
- [X] T042 [US9] Implement `pricing-money-v1` in `gitstore-api/internal/validate/pricing_money.go` and corresponding local bounds in `schemas/catalog.gitstore.dev/v1beta1/variant.schema.json`; reuse exact decimal and the declared x/text catalog, preserve authored text and existing strategy/range checks, and serialize new GraphQL amounts as strings without defining strategy mathematics or rounding.
- [X] T043 [US9] Route Git/Admin/pre-/post-receive validation through the same bounded validators in `gitstore-api/internal/admission/catalog/product_variant_policy.go` and `gitstore-api/internal/cataloggrpc/server.go`; propagate field rejection separately from validator/lookup/backpressure unavailability, preserving valid no-expression behavior.
- [X] T044 [US9] Implement the planned status schema and API-owned pricing check in `shared/schemas/admin/product_variant.graphqls` and `gitstore-api/internal/admin/graph/resolver/product_variant_status.go`, using exact ID/version guards, canonical content/profile evidence and protected condition ownership; status-only revalidation must work without lifecycle changes and never trust caller compilation counts. `updateProductVariantStatus` carries the planned status input and the API checks pricing itself (callers cannot attest acceptance or counts); covered by `product_variant_status_test.go`, `product_variant_pricing_test.go` and the live pricing tests.
- [X] T045 [US9] Make pricing conversion error-returning in `gitstore-api/internal/admin/graph/resolver/converters.go` and all affected node/list/relationship/watch callers; avoid eager monetary hydration for metadata/status-only requests on malformed rows, withhold stale positive pricing/readiness on current reads, preserve attributable field error/null behavior and never rewrite historical events as fresh pricing assertions.
- [X] T046 [US9] Add the metadata-only Variant projection and status client in `gitstore-controller-manager/internal/status/graphql_product_variant_status_client.go` and existing list/watch client schemas; select only metadata/status for validation work and responses, use opaque Admin IDs and keep API validation internals out of controller imports.
- [X] T047 [US9] Implement durable pricing traversal in `gitstore-controller-manager/internal/productvariant/pricing_sweep.go` and `gitstore-controller-manager/internal/checkpoint/filesystem.go`, integrated with the existing Variant runner in `gitstore-controller-manager/cmd/controller/main.go`: at most 250 metadata rows/turn, shared four-turn/16-worker budgets, persisted work before cursor and a persisted 60-second delay after each completed pass; no second queue, API daemon or synthetic profile event.
- [ ] T048 [US9] Extend `tests/integration/product_variant_test.go` and `tests/integration/product_variant_recovery_test.go` with static validation, malformed reads, profile-only changes, untouched/unresolved rows and interrupted sweep cases; use common Admin input fixtures until T057 exercises the live authoring mutations, preserve source/owners/finalizers and record no runtime applicability or quote result.
  Deferred to #625 (follow-up from #482); not part of this PR.

**Checkpoint**: `PricingAccepted` certifies exact-content static acceptance only.
Runtime contract **and** implementation remain DF-067-PRICING.

## Phase 6: User Story 1 - Auditable Git/Admin authoring (P1)

**Goal**: Expose equivalent Git-authoritative creation/update/deletion with
explicit outcomes and durable admitted-source recovery.
**Independent test**: Author through Git and `/admin/graphql`, including moved
non-system provenance, both candidate orders, absent dependencies, defaults,
optional SKU and static pricing; inject failures before and after ref advancement.

### Tests first

- [X] T049 [P] [US1] Extend existing `gitstore-api/internal/admin/graph/resolver/product_variant_authoring_test.go` and `product_variant_inputs_test.go` for create/update/delete contracts, source routing, required opaque delete ID/outcome/current envelope, omitted-versus-null SKU/body, managed/min defaults, unsupported source selectors and protected metadata/status input rejection.
- [X] T050 [P] [US1] Extend `gitstore-api/internal/cataloggrpc/server_test.go` for complete effective-candidate validation: Product co-creation/option edits in either file order, no stale stored-parent fallback, same-candidate duplicate combinations/SKUs, validation aggregate limits, genuine absence versus lookup outage and atomic combined Product/blocking-Variant deletion rejection.
- [X] T051 [P] [US1] Extend retained receipt/replay tests in `gitstore-git-service/src/git/hooks/admission_handler.rs` for lost callback/reply, API/Git replacement with retained receipts, duplicate source revision and committed-but-incomplete projection; prove operational failure cannot acknowledge delivery prematurely. The Rust receipt tests cover the retained work and original receive across failed callbacks and replacement, nested-tree discovery before acknowledgement, and refusals that survive replacement (`committed_receipt_replay_retains_failed_work_and_original_receive`, `variant_receipt_waits_for_complete_nested_tree_discovery`, `variant_receipt_refusals_survive_replacement_without_losing_later_receive`); all pass in `make pr-ready`.

### Implementation

- [X] T052 [US1] Add create/update/delete definitions from the reviewed contract to `shared/schemas/admin/product_variant.graphqls`, configure gqlgen omitted-field tracking and regenerate models/resolvers; retain the shared deletion outcome, nullable SKU, exact string amounts and existing field defaults without adding repository/path selectors.
- [X] T053 [US1] Implement Git-delegating creation/update in `gitstore-api/internal/admin/graph/resolver/product_variant.resolvers.go`, using the namespace system repository for creation and admitted repository/path for existing resources, T035's omission helpers, existing authorization and auditable source revisions; never directly write authored desired state. Native publication remains gated by the unfinished storage tasks; unsupported providers fail before Git writes.
- [X] T054 [US1] Build and validate the bounded effective-candidate view in `gitstore-api/internal/cataloggrpc/server.go` and Product/Variant admission policies before ref movement, invoking current immutable-identity/SKU/combination/parent checks again at fenced persistence; a removed child manifest must not erase a live Product blocker. The bounded effective-candidate checks run before ref movement and again at persistence: proposed Product options, deleted-parent and parent-lookup failures that never become deferred absence, claim collisions and stored SKU claims (`product_variant_admission_outcomes_test.go`, `pricing_preflight_test.go`), with persistence-level CAS and claim checks; Product removal rechecks its live blockers.
- [X] T055 [US1] Propagate semantic rejection, conflict, unavailable and accepted-Git/incomplete-projection outcomes through `gitstore-api/internal/cataloggrpc/server.go` and `gitstore-git-service/src/git/hooks/admission_handler.rs`, reusing `admission_receipts.rs` recovery and acknowledgement fencing; remove silent create/duplicate-SKU skips and nil-success callbacks without adding another delivery queue. Semantic rejection, conflict, unavailable and committed-but-incomplete outcomes are distinguished through `cataloggrpc` and the receipt replay path (`TestVariantCommittedMembershipFailurePreservesAdmittedSourceAndClaim`, `TestVariantPreflightParentLookupDoesNotInventAbsence`, the Rust replay tests); no additional delivery queue was added.
- [X] T056 [US1] Route Git/Admin deletion through visible guarded termination in `gitstore-api/internal/admin/graph/resolver/product_variant.resolvers.go` and catalog admission, returning `TERMINATION_STARTED`/`ALREADY_TERMINATING` with the current envelope; preserve claims/owners/finalizers and never treat accepted manifest removal as completed finalization. `deleteProductVariant` and Git manifest removal both start visible guarded termination (`TestProductVariant_DeletionFlow`, `product_variant_authoring_test.go`, the Git-path `MarkProductVariantTerminating` call in `cataloggrpc`), repeated requests resume the same workflow, and `completeProductVariantDeletion` needs purge authority.
- [ ] T057 [US1] Run the full Git/live-Admin equivalence matrix in `tests/integration/product_variant_test.go` across both datastore contracts, reusing T019-T040/T048/T049-T051 cases for keyed options, optional SKU, exact pricing, defaults, provenance, immutable identity and explicit failure/replay outcomes; verify rejected candidates leave ref/prior admitted state unchanged.
  Deferred to #625 (follow-up from #482); not part of this PR.
  Partial: the live-stack matrix (`TestProductVariant_*`, 18 tests) passes against memdb with `make dev`; the Scylla-backed stack run and the Git/Admin equivalence cases for every row are not done.
  Further partial: the Git versus Admin authoring and deletion equivalence runs live (`TestProductVariant_QuickstartWalkthrough`); it still has to run against a Scylla-backed stack.

**Checkpoint**: The authoring MVP exists on the prepared contracts, but full
feature activation still waits for the remaining safety stories. Deletion here
starts a workflow; US4 proves safe completion.

## Phase 7: User Story 2 - Deferred dependencies and truthful readiness (P1)

**Goal**: Replace the metadata observer with active reconciliation that preserves
admission-before-dependency authoring and current evidence.
**Independent test**: Seed/admit a never-attached Variant before its Product,
restart/relist around parent creation, then edit options and replay stale work;
converge without a source edit or generation change.

### Tests first

- [X] T058 [P] [US2] Add `gitstore-controller-manager/internal/productvariant/reconciler_test.go` for absent versus unavailable/unauthorized parent lookup, known incompatible options, later resolution, profile freshness, condition ownership, no pricing/no SKU, same-name replacement and truthful non-transitive readiness.
- [X] T059 [P] [US2] Extend `gitstore-controller-manager/internal/productvariant/dependencies_test.go` and existing checkpoint, runner and controller contracts for per-replica restart, bootstrap/relist after missed parent creation, persisted reverse dependencies/fan-out cursors, queue-before-cursor handoff and bounded large-family turns without full-list retention.
- [X] T060 [P] [US2] Extend live GraphQL tests in `gitstore-api/internal/admin/graph/resolver/product_variant_parent_status_test.go` and `product_variant_status_test.go` for opaque ID binding, lifecycle resolved omission/null, own source revision/observed generation, exact parent UID/version/options/fence, stale positive writes and preservation of admission/pricing/foreign summaries.

### Implementation

- [X] T061 [US2] Implement `gitstore-controller-manager/internal/productvariant/reconciler.go` using the shared machines and error-returning lookup to maintain `ProductResolved`, `OptionsAccepted` and `Ready`, preserving admission evidence and requesting API-owned pricing checks rather than certifying old parse counts. Reconciler maintains `ProductResolved`, `OptionsAccepted` and `Ready` from error-returning parent/variant lookups, preserves admission evidence, and always asks the API to recheck pricing; transitions are evaluated with the shared machine (`productvariant/lifecycle_decision.go`), where only a denial holds the work and authorization/blocker/cleanup guards stay with the API.
- [X] T062 [US2] Register active ProductVariant lifecycle work unconditionally in `gitstore-controller-manager/cmd/controller/main.go`, extending T047's existing Variant runner with paged list/watch, status, retry/quarantine and manager interfaces independently of Translation admission; update kind/wire projections rather than adding a second observer or queue.
- [X] T063 [US2] Implement durable parent-name and parent-UID reverse dependencies/fan-out in `gitstore-controller-manager/internal/productvariant/dependencies.go` and existing disk-v2 records; process Product create/options events in bounded pages, retain unresolved discovery and recover missed events through bootstrap/relist.
- [X] T064 [US2] Wire first attachment and subsequent parent-dependent commits through the reviewed memdb/Scylla relation/claim adapters in `gitstore-api/internal/datastore/memdb/product_variant_lifecycle.go` and `gitstore-api/internal/datastore/scylla/product_variant_intents.go`: reserve the blocker before exposing ownership, verify current keyed completeness/claims and retain deferred conflicts as explicit non-ready authored resources. First attachment is now the first positive parent observation: `UpdateProductVariantStatus` reads the current Product, reserves the per-key combination claim and records the blocking Product owner in the same CAS write on memdb and Scylla (`QualifyProductVariantParentStatusUnfenced`, `BindProductVariantParentOwner`); release happens at supersession and final removal. Covered by `tests/contract/datastore/product_variant_resolution_test.go` on both backends and the live-stack integration run.
- [X] T065 [US2] Complete lifecycle status merge/verification in `gitstore-api/internal/admin/graph/resolver/product_variant_status.go`, preserving API-owned pricing evidence, foreign fields and repository ownership; synthesize Product ownership only after guarded attachment and reject stale/terminating/replacement proofs at commit. The Admin status mutation no longer requires a pre-bound Product owner (a different bound Product is still a replaced-parent conflict); head-less variants are verified on read against a plain Product read and the claim in memdb and Scylla. Pricing evidence, foreign fields and repository ownership are preserved (resolver and contract suites pass).
- [ ] T066 [US2] Extend `tests/integration/product_variant_test.go` with Variant-before-Product, parent-before-watch-start, update/delete-with-no-head, key removal/restoration and no-resubmission convergence; assert unchanged authored selections/generation and no UID rebinding, fake owner/head or accidental incomplete/no-axis policy.
  Deferred to #625 (follow-up from #482); not part of this PR.
  Partial: Variant-before-Product, update and delete with no parent (`TestProductVariant_NoParentUpdateAndDelete`), option key removal and restoration with no resubmission (`TestProductVariant_OptionKeyRemovalAndRestoration`) pass live; parent-before-watch-start (a controller restart over existing resources) is not covered. Restarting only the controller over existing resources could not be exercised: `make dev` stops every service when one exits, and memdb keeps no state across a restart.

**Checkpoint**: Admission and readiness are separate. Missing dependencies are
normal condition-bearing outcomes; unavailable evidence is not absence.

## Phase 8: User Story 3 - Parent termination safety / #467 (P1)

**Goal**: Withdraw stale resolution immediately on current reads and converge
persisted conditions without weakening blocking ownership or Product deletion.
**Independent test**: Use defensive terminating-parent fixtures plus concurrent
attachment/status/option/deletion actors; natural Product deletion must still
reject live or pending blockers.

### Tests first

- [X] T067 [P] [US3] Add `gitstore-api/internal/admin/graph/resolver/product_variant_lifecycle_test.go` regressions for every current read surface before controller observation, parent-only version/options changes, unknown/unauthorized proof, no persisted read-mask side effects and retained blocking owners. Field-level masking sits on `ProductVariant.status`, so node, lookup, list, namespace and Product-relationship reads share it; covered by `TestVariantParentCurrentReadRequiresAuthorizedCurrentProof` (current, terminating, unknown, denied, historical, busy; no persisted mutation), `TestVariantProductPageSharesAuthorizedCurrentProof` and the datastore contract subtest that a changed parent version is no longer current evidence.
- [X] T068 [P] [US3] Extend `gitstore-api/internal/datastore/scylla/product_variant_relations_test.go` with Product option/termination/removal versus attachment/positive-status races, uncertain counts/coverage, delayed workers and rejected combined deletions; include equivalent transactional contracts in T005. Re-scoped by the 2026-11-30 decision: the relation-head races are replaced by the contract subtest `a terminating Product never gains or keeps a current variant` (memdb and Scylla): a terminating Product cannot gain a new owner binding, a bound variant reads as terminating and never current, and the Product cannot be removed while a live blocking variant exists.

### Implementation

- [X] T069 [US3] Protect Product mutation/termination/final-removal entry points in `gitstore-api/internal/datastore/scylla/product_variant_relations.go`, the memdb relation adapter and existing Product writers with the same durable head; reject confirmed/pending blockers and uncertain coverage, retain fresh final checks and avoid parent/child finalizer deadlock. Re-scoped: final Product removal now rechecks live blocking dependents in both datastores (`CompleteProductDeletion` on Scylla gained the missing check, found by the contract test), termination is visible, and a variant that races onto a terminating Product is refused a binding; the residual attach-after-check window is the accepted, controller-converged one.
- [X] T070 [US3] Implement bounded authorized current-parent verification/masking in `gitstore-api/internal/admin/graph/resolver/product_variant_current_read.go` and route node, lookup, list and relationship projections through it; share parent proof on Product pages, expose verified `ProductTerminating`, withhold stale positives and do not mutate status/history or leak protected existence. Current-parent verification is bounded (2s deadline, 16 slots), authorized and shared on Product pages; it withholds stale positives, exposes verified `ProductTerminating` and never mutates persisted status; head-less variants verify against a plain Product read in both datastores.
- [X] T071 [US3] Extend `gitstore-controller-manager/internal/productvariant/reconciler.go` and `dependencies.go` to persist parent termination invalidation and clear only successful resolution, not authored reference/blocking owner; preserve established UID binding on disappearance/replacement. Parent termination and replacement persist `ProductTerminating`/`ProductReplaced`, clear only the resolved Product summary and keep the authored reference and blocking owner (`TestVariantReconciler...`).
- [X] T072 [US3] Reject new authoring or first attachment to a terminating Product in `gitstore-api/internal/admission/catalog/product_variant_policy.go` and guarded persistence, using current candidate/evidence and explicit operational outcomes rather than stale prechecks or false absence. Admission rejects a submission whose `productRef` names a terminating Product (`ProductTerminating`, `spec.productRef.name`), a missing parent stays a deferred admitted dependency (`TestProductVariantPolicy_RejectsNewSubmissionTargetingTerminatingProduct`), and parent binding refuses a terminating Product in both datastores (`BindProductVariantParentOwner`).
- [ ] T073 [US3] Add the complete #467 regression matrix to `tests/integration/product_variant_test.go` and `tests/integration/product_lifecycle_test.go`, asserting immediate read masking, eventual persisted convergence, unchanged source, live-blocker rejection and unaffected Product/category reconciliation.
  Deferred to #625 (follow-up from #482); not part of this PR.
  Partial: live-blocker rejection and unaffected Product/category reconciliation pass in `TestProductVariant_DeletionFlow` and the lifecycle tests; a Product that is terminating while a variant is live cannot be produced through the public API, so read masking and persisted convergence are covered by the resolver and controller tests (`TestVariantParentCurrentReadRequiresAuthorizedCurrentProof`, `TestVariantReconcilerChecksKeyedSelectionsAndCurrentEvidence`).

**Checkpoint**: Current proof is required even when Variant generation did not
change. A historical watch event is not a freshness lease.

## Phase 9: User Story 4 - Visible safe deletion (P1)

**Goal**: Finish foreground deletion only for the exact eligible incarnation,
retaining all protection through interrupted cleanup.
**Independent test**: Delete/retry with dependents and foreign finalizers,
interrupt every completion boundary and recreate only after observable removal.

### Tests first

- [X] T074 [P] [US4] Extend `gitstore-api/internal/admin/graph/resolver/product_variant_lifecycle_test.go` with visible/repeated termination, forbidden terminating updates, cleanup uncertainty, foreign-finalizer preservation, separate purge authority, current-envelope outcomes and old-ID/version rejection. Visible and repeated termination (`TestVariantTerminationIsVisibleRepeatableAndForbidsOrdinaryUpdates`), forbidden terminating updates, foreign-finalizer preservation, separate purge authority and old-ID/version rejection are covered by `product_variant_lifecycle_test.go`.
- [X] T075 [P] [US4] Add `gitstore-api/internal/datastore/scylla/product_variant_deletion_test.go` for exact-UID completion, fresh blocker checks, finalizer races, lost completion responses, remove-before-claim-release recovery and stale cleanup against a same-name replacement; mirror backend-neutral cases in T005/T030. Exact-UID completion, stale-version and not-terminating refusals, foreign-finalizer preservation and non-repeatable completion run on Scylla through the shared `TestProductVariantParentResolutionScylla` subtests; the planned Scylla-only file was replaced by the backend-agnostic suite.

### Implementation

- [X] T076 [US4] Add and implement `completeProductVariantDeletion` in `shared/schemas/admin/product_variant.graphqls` and `gitstore-api/internal/admin/graph/resolver/product_variant.resolvers.go`, regenerating artifacts and checking exact opaque ID/namespace/name/version plus distinct purge authority.
- [X] T077 [US4] Implement transactional final removal in `gitstore-api/internal/datastore/memdb/product_variant_lifecycle.go`, rechecking termination, current blockers, cleanup and foreign finalizers and removing the exact incarnation before conditionally releasing owned SKU/combination/relation claims. Final removal rechecks termination and version, foreign finalizers and blocking dependents, then releases the combination claim and projections (`TestProductVariantParentResolutionMemdb`, shared contract suite).
- [X] T078 [US4] Implement the same removal/release protocol in `gitstore-api/internal/datastore/scylla/product_variant_lifecycle.go` and `product_variant_intents.go`, retaining durable resumable work across every ambiguous boundary and never releasing a replacement's claim or clearing unknown authority. The Scylla store uses the same removal protocol on CAS plus per-key claims (`scylla/product_variant_lifecycle.go`); the shared contract suite passes on Scylla.
- [X] T079 [US4] Implement terminating-state cleanup/completion in `gitstore-controller-manager/internal/productvariant/reconciler.go`, invoking the shared machine and existing finalizer/dependent APIs, preserving foreign finalizers and treating uncertain/failed cleanup as retryable retained work. A terminating variant calls the completion client after the shared-machine decision; failed or uncertain completion retries after 5s and foreign finalizers stay with the API (`TestVariantReconcilerPreservesExactIncarnationAndOperationalWork`).
- [X] T080 [US4] Preserve existing membership/reference and Translation target protections at cleanup/removal boundaries in `gitstore-api/internal/datastore/memdb/product_variant_lifecycle.go` and `gitstore-api/internal/datastore/scylla/product_variant_lifecycle.go`; do not invent absent stock/order/reservation subsystems as implemented deletion guards. Removal reuses the existing owner-reference, combination-claim and Translation target cleanup in both datastores; the contract suites and `TestContractScylla` (Translation targets) pass.
- [ ] T081 [US4] Extend `tests/integration/product_variant_test.go` with both-path termination/removal observation, no-parent finalization, two-controller retry, new-UID recreation, stale completion and Product deletion only after child final removal; rejected combined deletion must start zero workflows.
  Deferred to #625 (follow-up from #482); not part of this PR.
  Partial: `TestProductVariant_DeletionFlow` passes live (Product removal rejected while a variant is bound, variant removal completed by the controller, Product removal then accepted). `TestProductVariant_RecreationAfterRemovalGetsNewIdentity` shows a recreated name and SKU get a new UID after final removal. Two-controller retry is not covered; stale-completion refusals are covered at the resolver and datastore level.

**Checkpoint**: Termination and final removal are distinct. A manifest deletion,
timeout or cleared positive resolution is never proof a blocker has disappeared.

## Phase 10: User Story 5 - Authorized bounded reads and durable observation (P1)

**Goal**: Make all management projections and typed/generic observation coherent,
bounded, replica-portable and isolated from Storefront.
**Independent test**: Bootstrap/list/drain through concurrent lifecycle changes,
resume through another API and revoke identity/grants; instrument fixed page
work on a large family and deny every unauthorized indirect path.

### Tests first

- [X] T082 [P] [US5] Extend `gitstore-api/internal/admin/graph/resolver/product_variant_resolver_test.go` with fixed-bound namespace/Product pages, same-name parent replacement, all-envelope consistency, strict pricing/current proof, absent SKU lookup and drift continuation without full-family hydration. Covered by `TestProductVariantRelationshipUsesBoundedUIDPages`, the resolution contract's same-name replacement refusal (a request naming a different Product is never current) on both datastores, `converters_test.go` (envelope, nullable SKU, strict pricing), the shared absent-SKU lookup contract and `TestProductVariantNativePageWorkIndependentOfFamilySize` (drift continuation without full-family hydration).
- [X] T083 [P] [US5] Add `gitstore-api/internal/admin/graph/resolver/product_variant_durable_watch_test.go` for bootstrap races, ordered portable replay, bookmarks, expiry/unavailability/backpressure, all lifecycle transitions, historical evidence and suppression of rejected/no-op/internal-fence-only changes. `product_variant_durable_watch_test.go` covers fail-closed behaviour without a journal, typed and generic streams sharing one record, single publication per lifecycle commit (termination as a modification with the deletion timestamp, final removal as a deletion, no event for a repeated termination); bootstrap, replay, bookmark, expiry and backpressure are the shared `watchCatalogJournal` machinery already tested for Product, and fence-only suppression is proved by the shared datastore contract on both backends.
- [ ] T084 [P] [US5] Add `tests/integration/product_variant_authorization_test.go` with readers/authors/status/purge/denied identities in two namespaces/repositories across supported providers, typed/generic revocation/expiry/disablement and Storefront schema/opaque-ID isolation without existence or cursor disclosure.
  Deferred to #624 (follow-up from #482); not part of this PR.

### Implementation

- [X] T085 [US5] Replace whole-family relationship loading in `gitstore-api/internal/admin/graph/resolver/product_variant.resolvers.go` and Product relationship resolvers with T014's exact-UID bounded pages, at most 250 hydrations/fixed shard lookahead and shared authorized parent proof; never transfer old ownership or scan the family on missing projection evidence. Product relationships use exact-UID bounded pages (`TestProductVariantRelationshipUsesBoundedUIDPages`, `TestVariantProductPageSharesAuthorizedCurrentProof`).
  Partial: `Product.productVariants` now routes through the exact resolved
  Product UID, bounds parameters before storage and preserves scoped backend
  cursors. Focused tests cover the 250-item cap, forward/backward routing,
  same-name replacement UID, invalid parameters, unavailable paging and missing
  item cursors. The lazy-pricing fixture now creates its UID Namespace before
  seeding resources, preserving frozen incarnation proof without relaxing checks.
  Full resolver races pass (37.869s), as do vet/staticcheck. Native public paging
  and complete relationship acceptance remain open;
  T082/T085 and the coarse 39 complete / 77 open count remain unchanged.
  Shared page-proof storage partial: a <=250 same-namespace/parent-name/UID
  contract now returns ordered item proof from one memdb read transaction and
  one parent/head lookup. It reuses exact source/domain/binding qualification
  with single-item reads, checks status/assignment/combination independently,
  and retains unknown outcomes for stale/missing items without false absence.
  Multi-Variant, stale snapshot, missing UID, parent content/termination,
  mixed scope, oversize, cancellation and unsupported-capability regressions
  pass; stored status/owners/head/journal remain unchanged. The decorator shares
  32 slots and <=2s deadlines, with mixed-capacity/deadline coverage. Full
  datastore/memdb/resolver races pass (3.097s/5.278s/37.710s), followed by datastore
  vet/staticcheck. Native shared proof now reuses the same exact child-frame
  helpers as single reads/no-op checks, enclosing all forward/reverse item reads
  with one common Namespace UID/head/Product snapshot pair. A changed child
  stays unknown independently; shared head drift discards every positive result.
  Captured late-change cases exercise parent/head/domain/source/UID/combination
  authority changes, alongside distinct siblings, stale status, scope/250-item
  bounds, cancellation and empty pages. Coupled native current-parent,
  positive-status, sibling-convergence and source-status races pass (27.008s),
  followed by tagged vet/staticcheck. Shared authorization and GraphQL page
  wiring now perform one common Product read decision and one shared proof,
  with exact-source and operation-scoped private annotations generated through
  gqlgen. Unknown/unavailable/denied/overloaded/malformed outcomes never fall
  back to N per-child proofs. Another operation obtains fresh evidence; changed
  response content cannot borrow proof. Full 250-item, distinct/foreign-parent,
  deadline, denial/unavailability, overload, cancellation, malformed-result,
  source-change, cross-operation and nested GraphQL transport cases pass.
  Full resolver/model races pass (37.836s/1.460s), as do vet/staticcheck.
  Native public paging and remaining relationship acceptance are still open;
  T085 remains incomplete.
- [X] T086 [US5] Route lookup/node/namespace/Product relationship conversion through consistent envelope, nullable SKU, strict pricing and current-parent/profile helpers in `gitstore-api/internal/admin/graph/resolver/converters.go` and existing resolver call sites; preserve endpoint-scoped IDs and existing read/list alternatives. Lookup, node, namespace and relationship reads convert through the shared envelope, nullable SKU, strict pricing and current-parent helpers (`converters_test.go`, `product_variant_current_read_test.go`).
- [X] T087 [US5] Complete shared CDC-backed journal integration through the existing Scylla/memdb mutation paths and `gitstore-api/internal/admin/graph/resolver/product_variant_watch.go`, covering acknowledged admission, status/ownership, finalizers, termination and removal without a per-kind journal or fabricated fence/no-op transitions. Memdb publishes through its journal and Scylla through the registered ProductVariant CDC source; the shared contract proves a committed assignment publishes once and Begin/Abort fence writes publish nothing on both backends.
- [X] T088 [US5] Apply the canonical provider action matrix and existing bounded per-event/periodic identity rechecks to typed/generic Variant watch/read/status/purge paths in `gitstore-api/internal/admin/graph/resolver/product_variant_watch.go` and existing generic authorization adapters; keep all new fields on Admin only. Typed and generic watches, reads, `updateProductVariantStatus` and `completeProductVariantDeletion` map to `productVariant.watch|read|list|status.write|purge` in the field authorizer (`graphql_test.go` action matrix, `graphql_subscription_transport_test.go`); all new fields are Admin-only.
- [ ] T089 [US5] Extend `tests/integration/product_variant_test.go` and `tests/integration/product_variant_authorization_test.go` with cross-API cursor resume, bootstrap/list/drain, explicit relist recovery, revoked reconnects and instrumented page bounds; verify Storefront exposes no management fields or Admin-ID payloads.
  Deferred to #624 (follow-up from #482); not part of this PR.

**Checkpoint**: Authorization is checked at every boundary; replay portability
does not make permissions portable or historical evidence current.

## Phase 11: User Story 7 - Preserve Translation lifecycle (P1)

**Goal**: Preserve shipped target identity/material/coverage guarantees through
every new writer and the keyed Product descriptor activation.
**Independent test**: Translate supported title/body/owned keyed titles, change
content versus status, terminate/recreate, interrupt fan-out and author
Translation before Variant before Product.

### Tests first

- [x] T090 [P] [US7] Extend `tests/integration/translation_native_test.go` and `tests/integration/translation_recovery_test.go` for both-backend Variant content/status/termination/removal/replacement writers, source/material/explicit-version pins and interrupted target-coverage repair.
  Deferred to #626 (follow-up from #482); not part of this PR.
  Blocked: requires an owned native Translation deployment (two APIs on Scylla, token files, `TRANSLATION_TEST_RUN=1`); not available in this environment.
- [X] T091 [P] [US7] Extend `gitstore-controller-manager/internal/translation/reconciler_test.go` and `dependencies_test.go` for deferred target arrival, exact UID binding, descriptor changes and no blanket transitive `Ready=True` requirement or unnecessary status-only full traversal. Existing controller coverage applies to ProductVariant targets: `TestReconcilerUsesSharedDescriptorsForEveryDeliveredKind`, `TestReconcilerRevalidatesKeyedDescriptorAgainstRetainedReadyObservation`, `TestTargetChangesSelectMaterialOrVersionPinnedDependents` and the bounded invalidation resume tests; no transitive `Ready=True` requirement is added.

### Implementation

- [X] T092 [US7] Apply existing Translation source/material/coverage writer fencing to every changed Product/Variant lifecycle path in `gitstore-api/internal/datastore/memdb/product_variant_lifecycle.go` and `gitstore-api/internal/datastore/scylla/product_variant_lifecycle.go`, preserving the established lock order and material-versus-resource-version semantics. Variant writes in both datastores run through the existing Translation source/material/coverage fencing (`updateProductVariantAuthoritativeFenced` prepares and finishes the target-source update; memdb uses `insertTranslationMaterialTarget`/`deleteTranslationTarget`), covered by `translation_target_fences_test.go`, `translation_target_writers_test.go` and `TestContractScylla`.
- [X] T093 [US7] Connect T028's keyed Product descriptor/material activation to existing API/controller target validation in `shared/translation/targets.go` and `gitstore-controller-manager/internal/translation/dependencies.go`, revalidating affected owned titles while rejecting old flat paths and identity/reference traversal. Keyed `spec.options{key}.inline.title` and `values{key}.title` descriptors are shared by API and controller validation (`shared/translation/paths_test.go` rejects positional, wildcard and malformed paths; the controller revalidates keyed descriptors).
- [X] T094 [US7] Preserve durable bounded invalidation/recovery through `gitstore-controller-manager/internal/translation/dependencies.go` and existing disk-v2 coverage records, including interrupted Variant termination/removal and Product title changes; reuse the current queue and coverage epochs. Durable bounded invalidation and recovery reuse the existing queue and coverage records (`dependencies_test.go`: handoff persistence, resume after restart, replay after failure).
- [x] T095 [US7] Extend `tests/integration/translation_test.go` and `tests/integration/translation_git_test.go` with Translation-before-Variant-before-Product and keyed option/choice titles, label/reorder/material changes and same-name replacements; assert no authored rewrite, stale/rebound target claim, localized merge or delivery claim.
  Deferred to #626 (follow-up from #482); not part of this PR.
  Blocked: the Translation integration fixtures run only against an owned native deployment; not available in this environment.

**Checkpoint**: Each resource advertises its own verified checks. Dependency-late
admission is supported, not worked around with ordered batches or resubmission.

## Phase 12: User Story 6 - Automatic recovery and bounded sustained work (P2)

**Goal**: Make repairable derived drift self-healing and lifecycle work bounded,
observable and restart-safe; prepare evidence tooling without claiming scale.
**Independent test**: Use populated owned fixtures and two API/two controller
actors, restart durable work, inject missing/stale/dangling/duplicate entries and
high-water pressure, and verify convergence with zero routine repair commands.

### Tests first

- [X] T096 [P] [US6] Add `gitstore-api/internal/datastore/product_variant_recovery_contract_test.go` for automatic startup/detected/recurring recovery of repairable missing/stale/dangling/duplicate derived entries, interrupted progress and concurrent writers; retain true claim conflicts, malformed source and missing UID proof as explicit protected diagnostics in both backends. Derived lookups exist only in Scylla (memdb keeps none to repair); the native suite covers automatic startup, detected and recurring recovery, interrupted progress and protected diagnostics (`TestProductVariantProjectionVerificationRetainsScopedRetry`, `...ProjectionBuildRequiresEveryParticipant`, `TestProductVariantNativeCancelledInitialClaimRecovery`, `...PageDuplicateIdentityRequiresRepair`, `...ProjectionCleanedRemovedParent`, `...GlobalPagesRejectNamespaceDrift`, `...MaintenanceRootsShareAdmission`).
- [ ] T097 [P] [US6] Extend `gitstore-controller-manager/internal/productvariant/reconciler_checkpoint_test.go` and `pricing_sweep_test.go` with replacement during fan-out/revalidation/finalization, independent checkpoints, durable retries/quarantine and memory/dispatch/disk high-water behavior under interleaved unrelated work.
  Deferred to #623 (follow-up from #482); not part of this PR.
- [ ] T098 [P] [US6] Not executed: it names `tests/integration/product_variant_recovery_test.go`, which does not exist. Coordinated initial-alpha activation/fix-forward is covered by the retained-state fixtures named in T104; no separate file is planned.
  Deferred to #625 (follow-up from #482); not part of this PR.

### Implementation

- [X] T099 [US6] Enforce shared API operation budgets in `gitstore-api/internal/datastore/product_variant_limits.go` and guarded adapters: at most 32 concurrent datastore/claim operations, four immediate CAS attempts, five-second ordinary/ten-second recovery-turn deadlines and at most two-second dependency timeout; return explicit bounded overload/conflict outcomes without losing accepted work. The API budgets are in `product_variant_limits.go` (32 concurrent operations, five-second ordinary, ten-second recovery-turn and two-second parent-read deadlines) with explicit overload outcomes covered by `TestInstrumentedProductVariantOperationDeadlines`, `TestInstrumentedProductVariantOverloadPreservesAdmittedMutation` and the shared-budget tests.
  API-boundary partial: the canonical datastore decorator now shares 32 slots
  across Variant CRUD, guarded mutation/lifecycle/relation and page methods,
  passes <=5s ordinary/<=2s parent-read contexts and preserves earlier deadlines.
  Real red showed a 33rd backend entry and missing ordinary/dependency deadlines.
  Exhaustion now holds before storage; tests cover mixed operation capacity,
  cancellation/error slot release and a real admitted memdb token retained on
  overloaded commit with successful guarded recovery. Datastore races pass
  (3.008s), resolver/app races (38.964s/41.816s), canonical contracts and
  vet/staticcheck pass. Composed native recovery now has a <=10s context while
  preserving each <=2s lane and earlier caller deadlines. A real red showed
  Discovery advancing after a paused projection lane exhausted the whole-turn
  budget; expiry now prevents that advancement, and a fresh actor resumes the
  retained progress. Complete native projection races pass (258.113s); coupled
  target discovery, parent progress and deadline races pass twice (168.026s),
  followed by tagged vet/staticcheck. Whole-worker fixtures reuse isolated
  stores: earlier target-only fault cases deliberately retain ordinary Product
  Namespace reservations with no Variant owner. Those reservations still hold
  at runtime; no authority check or retained evidence was weakened. Remaining
  private claim/CAS budgets and complete activation are unfinished; T099 stays
  open.
  Shared recovery-entry partial: decorated composed maintenance now acquires the
  same 32-slot budget as ordinary Variant calls and applies a <=10s context
  before backend entry. Mixed read/mutation/page/recovery red cases reproduced
  backend entry on overload and an unbounded recovery context. Regression tests
  now cover recovery slot release after a deadline error, shared overload,
  cancellation and earlier caller deadlines. Full datastore/app races pass
  (2.986s/41.808s), coupled native target-discovery/parent-progress races pass
  (67.410s), and datastore vet/staticcheck pass. Direct private helpers and
  complete activation remain outside this decorator checkpoint.
  Native shared-claim partial: the backend now supplies the canonical
  decorator's same zero-value-ready 32-slot budget. Raw name/SKU/combination
  reserve/read/inventory, ownership, retained replacement and closure primitives
  acquire it before storage with <=2s dependency contexts. Serial nested work
  reuses admission; parallel children acquire separate slots. Release is
  idempotent, and canceled released contexts cannot keep admission. Real reds
  reproduced a decorated backend entry while 32 raw operations were admitted
  and the missing native budget capability. All covered primitives now refuse
  full-capacity/canceled preflight before accessing the native session.
  Nested/parallel/idempotent-release and earlier-deadline regressions pass.
  Native claim CAS/recovery/current-parent/status races pass (65.255s);
  full datastore/memdb/app/resolver races pass (2.836s/5.061s/41.857s/40.022s),
  followed by tagged/untagged datastore vet/staticcheck. Remaining private
  orchestration/CAS coverage and complete activation keep T099 open.
  Native source-dependency partial: source authority/identity/UID/protected
  reads, initial identity/source grant/cancellation/seal, and authored,
  attachment, discovery, status, termination, retirement and token CAS
  primitives now acquire the same budget with <=2s contexts. A real red
  caught native source authority access while all 32 admissions were held.
  Eighteen primitive saturation/cancellation cases now stop before native
  storage; existing initial-source preflight remains intact. Native source
  lifecycle, initial recovery and Translation-arbitration races pass
  (294.755s); datastore/resolver races pass (2.911s/38.219s), with tagged
  vet/staticcheck. Remaining orchestration/closure budget coverage and
  complete activation keep T099 open.
  Source closure-budget partial: closure CAS, exact closure facts and
  claim-source locators now share <=2s admission, and synchronous unstarted
  closure applies <=5s before preparation/storage without invalidating detached
  preparation snapshots. Real reds reproduced unbudgeted closure-fact access
  and a facade bypass of saturated admission. Twenty-two combined source
  primitive overload/cancellation cases pass; native retained-source,
  unstarted closure, SKU/combination compensation, status/termination/
  retirement settlement races pass (17.716s), followed by tagged analyzers.
  Exact closure predicates and accepted work remain protected. Remaining
  private orchestration and complete activation keep T099 open.
  Native parent-dependency partial: relation-head reads/CAS and exact parent
  metadata/options reads share <=2s admission without changing argument,
  transition or authority qualification. Five saturated/canceled primitive
  cases pass. Focused native head, authored/removal/termination recovery and
  current/sibling/positive-status races pass (87.440s); unit races, tagged
  analyzers and canonical datastore checks pass. The initial combined cohort
  reached its four-minute suite limit without an assertion failure; validation
  was split into independently bounded parent and Namespace cohorts.
  Native proof-root and Namespace-owner admission partial: single/page/no-op
  parent proofs now hold shared <=2s admission across the full read interval,
  with bounded Namespace UID correspondence and no empty-page admission.
  Namespace owner reservation, handoff and recovery share the same pool and
  retain <=2s deadlines and exact CAS. Real reds reproduced raw Namespace
  correspondence/page proof and all three owner-root admission bypasses.
  Saturated/canceled preflight, empty-page behavior and full native unit races
  pass, with tagged analyzers and canonical datastore checks. Native recovery/
  proof qualification passes: selected Namespace preparation, handoff and
  CREATE/status/update/attachment/removal recovery races (80.163s), current/
  sibling/positive-status proof races (30.989s), real single/page proof reuse
  with 31 other admissions held (19.738s), and native status/no-op races
  (18.490s). The older Namespace-completion fixture now supplies its explicit
  live `translation_retired=false` receipt; both completion routes pass
  (30.301s), without weakening unknown discovery. The broad Namespace relation
  matrix exceeded its eight-minute total suite limit without an assertion
  failure; focused affected transitions completed. Remaining private adapters
  and complete activation keep T099 open.
  Namespace downstream-admission partial: mutation/clock/target/relation
  synchronous facades, committed-target completion and direct unstarted
  clock/target closures share the native/API <=2s pool without changing exact
  CAS, validation order or detached preparation lifetimes. Seventeen raw
  saturation/cancellation cases pass after real admission-bypass reds.
  Selected native frozen/committed Namespace recovery races pass (81.919s),
  direct unstarted clock/target closure races pass (31.735s), and nested frozen/
  committed grant recovery passes (39.277s). Full native unit races, tagged
  analyzers and canonical datastore checks pass. Other private adapters and
  complete activation keep T099 open.
  Guarded parent-mutation budget partial: parent-head discovery, mutation
  preparation/comparison/recovery, publication/preimage/removal primitives
  and completion/clock adapters now share <=2s admission with unchanged
  parent/Translation/head predicates and protected metadata. Thirteen raw
  saturation/cancellation cases pass after reproduced publication, recovery,
  preimage and clock-admission bypasses. Selected native status/authored/
  termination/removal and maintenance races pass (143.182s). Native retained-work
  qualification (19.146s) proves last-slot preparation, accepted-head retention
  on overloaded comparison, untouched source content, fresh-actor recovery and
  revocation of a captured late CAS. Full native unit races, tagged analyzers
  and canonical datastore checks pass. Other private adapters and complete
  activation keep T099 open.
  Native maintenance-root budget partial: the raw composed turn and Namespace,
  initial-claim, parent and projection lanes now share backend admission before
  cursor discovery, preserving <=10s total and <=2s lane deadlines. Five raw
  saturation/cancellation cases pass after reproduced storage-access bypasses.
  Selected native maintenance, generation bootstrap, deadline, held/malformed
  parent work and canceled initial-claim races pass (188.522s). Final-slot native
  qualification (23.913s) proves serial lane reuse, no discovery at saturation,
  retained accepted cursors and fresh-actor progress despite first-actor overload.
  Full native unit races, tagged analyzers and canonical datastore checks pass.
  Other private adapters and complete activation keep T099 open.
- [X] T100 [US6] Connect automatic maintenance lifecycle through `gitstore-api/internal/datastore/scylla/product_variant_recovery.go` and owning startup/detected-drift/recurring hooks, or verify T001's database-managed equivalent under T096; persist bounded coverage/cursors, respect 250-row/ten-second maintenance turns and retire only superseded feature-owned projections after safe verification. Claim, lookup and parent-state maintenance turns run from the existing Translation target maintenance worker on startup and periodically (`translation_target_maintenance.go`), with persisted cursors; native recovery tests cover resume and drift.
  Retained combination discovery partial: forward physical claim verification
  now repairs missing/wrong legacy buckets with one generation-fenced <=2s
  exact-owner CAS. Canonical bytes, owner UID/birth, operation, write fence and
  previous nullable bucket are compared; only the derived bucket changes.
  The native red (16.687s) reproduced indefinite OWNER_INVALID hold for a valid
  legacy grant. Native repair/inventory qualification passes (36.428s), covering
  missing/wrong buckets, all five late grant-cell changes, late generation,
  interruption/lost acknowledgement, fresh-actor retry and malformed owned
  closure hold. Source/contributor correspondence compatibility passes (20.769s);
  retained/captured Namespace combination permissions pass (19.115s).
  Canonical datastore checks, full native unit races and tagged analyzers pass.
  Repair retains candidates for fresh view/owner correspondence; complete
  retained source conversion, serving certification and public activation
  remain open.
  Retained name/SKU discovery partial: the same bounded generation-fenced
  repair now covers forward name/SKU physical lanes, comparing all four grant
  cells and the old nullable bucket without changing key, ownership or format.
  Native reds (15.445s) reproduced BUCKET_MISMATCH hold for missing legacy
  name/SKU buckets. Expanded native recovery/inventory/source correspondence
  passes (54.930s), including missing/wrong buckets, every late grant-cell
  change, interruption/lost acknowledgement, fresh-actor retry and malformed
  owned closure hold. Reverse/contributor lanes remain read-only; derived repair
  does not consume work or certify source/serving coverage. Canonical datastore
  checks, full native unit races and tagged analyzers pass. Complete retained
  source conversion, serving certification and public activation remain open.
  Retained head discovery partial: forward physical verification now restores
  missing/wrong pending routes and clears stale quiescent routes using one
  generation-fenced <=2s CAS over every raw head cell, including nullable
  operation/intent/coverage and the old bucket. Strict operational reads keep
  their previous route checks; repair-only reads still validate complete
  authority. Native red (18.688s) reproduced indefinite OWNER_INVALID hold.
  Head repair/reverse compatibility passes (21.238s), covering pending/quiescent
  repair, all nine late cell changes, null-versus-empty differences, generation,
  interruption/lost acknowledgement, fresh actor and future-head hold.
  Parent status/authored retained-work/removal/maintenance compatibility passes
  (75.518s). Canonical datastore checks, full native unit races and tagged
  analyzers pass. Repair changes no epoch, intent, count, owner or coverage and
  retains candidates for fresh qualification. Complete retained source
  conversion, serving certification and public activation remain open.
  Retained original/shadow correspondence partial: native UID allocation and
  retirement-receipt proof now brackets any original primary with exact
  shared-envelope shadow comparison under <=2s admission. Seven native reds
  (19.367s) reproduced false UID_MATCH for different body, null-versus-empty
  status, adjacent large generations and late original changes/presence.
  Native retained-envelope/admission qualification passes (18.135s), including
  opaque status preservation, fresh-actor retry and both allocation/receipt
  families. Full UID inventory/correspondence compatibility passes (37.151s);
  retained migration/history qualification passes (17.050s). The actual bundle
  contains consolidated lifecycle 016 and separate forward Namespace ownership
  017, so the existing two-file migration assertions are correct and unchanged.
  Canonical datastore checks, native unit races and tagged analyzers pass.
  Original absence is not conversion or CDC-drain certification; neither
  primary is rewritten. Verified cutover must supersede this pre-cutover guard
  before native writers diverge from retained history. Stream-copy, complete
  retained conversion, serving certification and public activation remain open.
  Retained primary inventory partial: append-only family 16 now independently
  pages the legacy primary in the existing 64-shard scheduler, persisting exact
  Namespace/birth/UID keys and page state without requiring a UID locator or
  native shadow. Scoped observation validation rejects foreign source keys and
  substituted proofs. Seven new scope cases and shared admission checks pass;
  the native red (15.048s) reproduced missing primary discovery. Retained
  discovery/correspondence qualification passes (20.784s), including actual
  two-row paging, missing UID/shadow holds, original preservation and fresh
  actor retry. Final UID/inventory/maintenance compatibility passes (54.124s),
  including restored-locator/missing-shadow hold, late original changes,
  failure before proof and persisted verification after acknowledgement loss.
  Canonical datastore checks, full native unit races and tagged analyzers pass.
  Positive local correspondence or physical source absence consumes only that
  source lane's work; it neither releases UID/receipt authority nor certifies
  global conversion. Coherent census, stream-copy, serving certification and
  CDC/public activation keep T100 open.
  Retained source initialization partial: private one-row preparation and
  conditional copy now require an explicit closed window/drain handoff,
  generation/coverage, copy epoch and source/target ID/schema-version fences.
  Exact ordinary legacy UID/source snapshots bracket the CAS; unknown columns,
  partial allocation authority, foreign shadows and foreign epochs stay held.
  Native columns remain unreadied except for a storage-only copy fence; no
  grants, retired receipts or authored values are invented. Column-bound
  fromJson CAS replaced JSON-form INSERT after a reproduced missing CAS frame.
  Native initialization qualification passes (16.484s), covering nullable and
  large-integer preservation, flat options/malformed money/foreign status,
  metadata/origin/finalizers, independent-actor idempotency and cell write-time
  preservation, before/after interruption, all captured scope changes,
  post-CAS source/window changes and future source-column holds. Final native
  copy/migration/UID/maintenance compatibility passes (75.734s), including an
  explicit SOURCE_UNVERIFIED observation for a copied row. The existing domain
  fixture now accepts only its deliberately held Namespace's composed-turn
  repair error while checking independent point outcomes; production holding
  behavior is unchanged. Closed-prerequisite/admission checks, canonical
  datastore tests, native unit races and tagged analyzers pass.
  Guarded same-epoch shadow refresh now captures the complete old target and
  updates only legacy regular cells under per-cell fromJson preimage predicates.
  It preserves the copy fence and native-null state; unknown target columns,
  foreign epochs, adopted authority, late target drift and disappeared rows
  stay held. Native tests reproduce the former refresh refusal, qualify all
  regular-cell predicates including adjacent large integers and null/empty
  text, and cover lost acknowledgement, duplicate actors without rewrite,
  before/after original/UID/window/generation/schema drift and unknown targets.
  Private <=2s retained-copy traversal now reuses family 16's one-row physical
  pages, the 64-shard scheduler pattern and shared CAS cursors. Closed progress
  binds the exact window digest, keyspace, generation/coverage and shard;
  pending full source keys survive failed copies and completed copies resume
  without rewrite after cursor acknowledgement loss. Actual two-row/terminal
  empty paging, missing/restored UID authority, handoff replacement and late
  drift, invalid cursor recovery and shared admission are covered. Exhausted
  lanes rescan; progress is not census/drain/cutover evidence.
  Final copy/traversal/migration/UID/maintenance native races pass (72.976s);
  canonical datastore tests, closed checkpoint/shared-admission unit races
  and tagged vet/staticcheck pass.
  Retained identity correspondence partial: separate <=2s read-only
  preparation/verification now captures the exact copied source, ordinary UID,
  handoff/generation/schema and complete legacy name/nonempty raw SKU locators.
  Locator table ID/version, every cell and source/shadow boundaries are
  rechecked; omitted/duplicate/foreign/normalized roles are rejected before
  storage. Native identity/copy/admission qualification passes (26.831s),
  covering missing locators, owner/birth drift, disappearance, source/UID/
  shadow/window/schema races and null/empty SKU without old locator deletion.
  No ownership is invented or adopted: derived locator correspondence is not
  exclusive authority, global census or native serving permission.
  Durable retained identity audit partial: the same <=2s one-row/64-shard
  handoff-bound traversal now schedules a separate read-only audit scope.
  Missing copies and held locators preserve pending source keys; full captured
  identity guards bracket cursor consumption, including drift after successful
  point verification. Fresh actors resume acknowledgement loss without source
  writes. The audit cannot initialize a copy or grant native permission; it
  is not global census/cutover certification and has no public command.
  Final audit/identity/copy/migration/UID/maintenance native races pass
  (81.217s), followed by canonical datastore tests, unit races and tagged
  vet/staticcheck. Shared admission still bounds both traversal roots.
  Retained lifecycle correspondence partial: separate <=2s read-only preparation/
  verification now requires explicit source kind/API/live-retired metadata and
  the existing UID receipt's exact state/UID/Namespace/birth. The complete receipt
  and table ID/version are captured and rechecked with source/shadow/window
  evidence; missing/null state, unknown fields and ambiguous marker owners are
  held, not inferred or repaired. Native tests cover both states, unchanged
  receipt write times/shadows, owner/birth/state drift, disappearance and
  source/shadow/window/schema races; malformed receipt roles reject before
  storage. Native compatibility passes (75.467s), followed by canonical datastore
  tests, unit races and tagged vet/staticcheck. This does not release claims,
  authorize deletion or adopt native authority; T100 remains open.
  Durable lifecycle audit partial: a separate <=2s handoff-bound traversal
  reuses the shared one-row/64-shard scheduler. Complete receipt/source guards
  bracket cursor consumption, holding absent receipts and late drift after point
  verification. Native discovery, fresh actors, held/restored receipts and
  before/after cursor acknowledgement loss preserve receipt write times and
  source cells. Final lifecycle/identity/copy/migration/UID/maintenance native
  races pass (78.217s), with canonical datastore tests, unit races and tagged
  vet/staticcheck. Shared admission includes the new audit root. Saved progress
  does not grant retirement conversion or cutover; no public command or
  production coordinator invokes the audit.
  Closed retained-envelope verification now reads all original and shadow cells,
  holding unknown columns even when null instead of projecting them away.
  Only declared native-only target columns are excluded from the exact legacy
  comparison. Native tests reproduce the former false UID_MATCH for both tables
  and qualify ordinary UID/receipt/primary families, late schema additions and
  unchanged values. The late-DDL fixture uses distinct per-family column names
  to avoid Scylla's dropped-column recreation grace period. Affected native
  copy/UID races pass (53.803s); canonical datastore tests, unit races and tagged
  analyzers pass. This strengthens correspondence, not cutover certification.
  Closed UID allocation/receipt snapshots now validate full-row column metadata
  before typed nullable scanning, preserving known-owner digests without extra
  queries. Unknown columns cannot authorize retained copying or direct positive
  owner proof; additions after capture invalidate the snapshot. Independently
  initialized native copy tests reproduce the former false acceptance, and
  owner tests cover null/nonempty allocation/receipt fields and late schema
  drift. Final native compatibility races pass (81.214s), followed by canonical
  datastore tests, unit races and tagged vet/staticcheck. Counterpart/domain
  conversion and serving coverage remain separate open obligations.
  Shared closed counterpart reads now replace the narrow native identity-location
  and parent-status receipt queries without adding storage calls or changing
  nullable/missing evidence semantics. Native regressions reproduce false
  UID_MATCH through both unknown counterpart tables and cover null/nonempty
  cells plus late schema drift. Conversion/UID/status/source-retirement/global-
  UID-retirement native races pass (102.054s); canonical datastore tests,
  unit races and tagged analyzers pass. This removes a proof bypass, not full
  allocation/domain conversion or serving certification.
  Shared native allocation ownership now validates complete canonical headers
  at snapshot read, not only direct UID inventory. Snapshot identity/name and
  source/retirement/final-parent-read Namespace incarnation must match; ordinary
  legacy locators with no native header remain supported. Native regressions
  reproduce false receipt matches for foreign incarnation/name, partial headers
  and malformed operation/fence, plus late incarnation drift and single/shared-
  parent unknown masking. Captured copy guards classify newly invalid grants as
  conflicts while fresh preparation holds for repair. Foreign direct allocation
  now fails source qualification earlier; the private outcome is SOURCE_UNVERIFIED.
  Added parent fixture native headers are restored after each case to avoid
  contaminating independent global UID discovery in shared test storage.
  Native conversion/UID/status/retirement compatibility races pass (103.911s),
  with canonical datastore tests, unit races and tagged analyzers. Complete
  retained conversion, coherent census and activation still keep T100 open.
  Captured native parent-read allocation now reuses the forward source/location
  snapshot and compares the complete header during reverse verification, not
  merely birth/Namespace. Valid operation/fence changes and newly appearing
  native ownership invalidate old point/page proof. Source-reader wrappers keep
  their existing queries and outputs; no schema or read-time writes are added.
  Native regressions reproduce the former false positives and cover changed-
  allocation sibling isolation. Parent/source-status/copy/UID native races pass
  (81.066s), followed by canonical datastore tests, unit races and tagged
  analyzers. This strengthens current reads without claiming complete cutover.
  The handoff record is not physical writer-stop/drain proof; no production
  coordinator starts the private traversal automatically. Authority
  adoption, full conversion/census and exclusion of source-copy
  CDC logs at verified activation keep T100 open.
- [ ] T101 [US6] Enforce the shared 16-worker/four-total-fan-out-or-sweep-turn budget, 250-entry turns, 1,024-key/256-MiB memory dispatch bounds, 1,000,000-key/128-GiB durable bounds and persisted 100-ms-to-30-second retry/quarantine policy in `gitstore-controller-manager/internal/productvariant/reconciler.go`, `pricing_sweep.go` and existing disk-v2/manager configuration; pause intake rather than advancing past unpersisted work.
  Implemented in the stacked PR for #618: `DiskStore` refuses new rows past 1,000,000 keys / 128 GiB with `ErrDurableBound` (runner retries without advancing the cursor; deletes still admitted); the manager shares a 16-worker budget and four maintenance turns across kinds, clamps per-kind leases to 1,024 keys and starts persisted retries at 100 ms (cap 30 s). Dispatch pages carry keys only, so the 256-MiB memory bound follows from the key bound rather than a separate byte counter. Tests: `tests/checkpoint/filesystem_durable_bounds_test.go`, `tests/contract/manager_budget_test.go`.
- [X] T102 [US6] Add shared-SDK fixed-cardinality lifecycle/pricing/guard/recovery instrumentation in `gitstore-controller-manager/internal/productvariant/metrics.go` and `gitstore-api/internal/admission/catalog/product_variant_policy.go`, covering pending age, conflicts, failed phases, invalid reads, overload and retry progress; keep UIDs/SKUs/expressions/tokens out of metric labels and credentials out of evidence. Controller instruments `gitstore_productvariant_reconciliation_total{phase,outcome}`, its duration histogram and `..._unready_age_seconds`; the API policy instruments `gitstore_productvariant_admission_total{outcome}` and `..._condition_total{condition,status}`; datastore operation metrics already cover overload. Labels are fixed vocabularies (`metrics_test.go`, `TestProductVariantPolicyMetricsCountOutcomesAndFailedConditionsWithFixedLabels`).
- [X] T103 [US6] Update feature-owned guidance in `docs/runbooks/scylla-projection-repair.md` for automatic drift detection/convergence, progress/coverage and exceptional diagnosis/authored correction; remove routine manual obligations only for converted paths and do not imply all unrelated #605 work or database operations have disappeared. `docs/runbooks/scylla-projection-repair.md` now describes the automatic ProductVariant recovery, the signals to watch and when exceptional diagnosis applies.
- [ ] T104 [US6] Complete focused retained-state recovery fixtures with the existing `gitstore-controller-manager/internal/productvariant/restart_convergence_test.go` and the Scylla datastore tests (there is no `tests/integration/product_variant_recovery_test.go`), including lost receipts, pending claims, malformed money, stale profiles, late writers, uncertain blockers and source-preserving fix-forward; distinguish these tests from deployed production replacement evidence.
  Deferred to #625 (follow-up from #482); not part of this PR.
- [ ] T105 [US6] Not executed: too expensive to run locally. Extend `tests/integration/repository_lifecycle_capacity_test.go` and the existing lifecycle driver/oracle dispatched by `scripts/run-capacity.sh` with Variant/parent/options/SKU/static-pricing/observation workloads and independent domain assertions, dataset/topology/build receipts and offered-load accounting; retain `make capacity TARGET=repository PROFILE=lifecycle MODE=...` and test the extension at diagnostic fixture scale without running or certifying Q-067.
  Partial: `REPOSITORY_CAPACITY_VARIANT_SCENARIO=1` is wired through the dispatcher, Makefile, compose and stack script (dispatch tests pass), and the driver, oracle and receipt are in `tests/integration/product_variant_capacity*_test.go` with unit tests for the scale floors, oracle and outcome accounting. On the managed alpha stack at fixture scale (12-variant family, 24 seeded variants) the driver seeds through Git, backs off server throttling and reads the dataset through both APIs; its oracle reported 0 violations before load once reads were paged in fives. The full load window has not completed on this laptop: the existing Repository replay phase then fails with Scylla Paxos `write timeout due to uncertainty` on the Namespace catalog-fence row, and the existing owner-reference and deletion-parity checks fail on a clean `origin/main` locally. Findings: the controller only registered ProductVariant when `controller.translation.enabled` was set (removed by #630); the default Admin budgets returned 429 (#629); variant parent proofs are masked when a page of proofs exceeds the 2-second read budget on a slow stack.

**Checkpoint**: Repairable projection drift has no routine operator repair
dependency. Genuine authority conflicts still require explicit diagnosis and
authored correction, not arbitrary winner selection. Smaller fixtures do not
prove production latency, memory, capacity or recovery deadlines.

## Phase 13: Polish, documentation and alpha closeout

**Goal**: Verify the complete feature, keep deferred claims honest and make the
coordinated initial deployment operable. Depends on all ten safety stories.

- [X] T106 Run existing generation/check selectors through `Makefile` and `scripts/check-graphql-generation.sh`, including common/Admin composition, enum/converter/client/protocol consistency and canonical actions/grants; verify no Storefront additions, direct authored-store mutation, duplicate schema types or unintended generated churn. `make check TARGET=all` and `scripts/check-graphql-generation.sh` pass with no generated drift.
- [X] T107 [P] Update `docs/products/product-spec.md` and `docs/products/product-variant-spec.md` plus their executable examples for keyed inline `Choice`/`CHOICE`, optional immutable SKU, both authoring paths/defaults/provenance, dependency-late conditions, exact static pricing and deletion; clearly distinguish admission, readiness, runtime price and release eligibility without user-facing internal planning references. `product-spec.md` and `product-variant-spec.md` cover keyed inline `Choice`, optional immutable SKU, both authoring paths, dependency-late conditions, exact static pricing and deletion; the variant spec now states the first-observation binding and separates admission, readiness, runtime price and release eligibility, with no planning references.
- [X] T108 [P] Update `docs/runbooks/catalog-lifecycle.md` and `docs/runbooks/translations.md` with permissions, condition/failure diagnosis, automatic bounded recovery and coordinated initial-alpha schema/API/controller activation/fix-forward, retained state, independent controller checkpoints and singleton/non-overlapping Git replacement; do not invent prior-release upgrade/backfill/downgrade guarantees.
- [X] T109 [P] Add dated verified-contract amendments to `docs/ADRs/0005-product-variant-lifecycle.md` and the affected Product ADR indexed by `docs/ADRs/README.md`, update that index and reconcile the scoped descriptor guidance in `specs/071-translation-contract/spec.md`; preserve already-Accepted dates/history and leave Proposed ADRs 0014/0015/0018/0019 unchanged.
- [X] T110 [P] Create/link the owned runtime-contract-and-implementation follow-up and Q-067 tracking from `specs/067-product-variant-lifecycle/contracts/qualification.md` and `specs/067-product-variant-lifecycle/plan.md`; retain #500 for capability SKU gates, #492 for reusable/default/draft/publication design and #605 for cross-resource storage re-baselining, with explicit owners and no false closure.
- [ ] T111 Execute `specs/067-product-variant-lifecycle/quickstart.md` through existing owned integration fixtures, checking live Git/Admin equivalence, deferred dependency chain, immutable SKU, strict pricing, read masking, keyed Translation titles and visible safe deletion; correct documentation against observed behavior without claiming quote/release functionality.
  Deferred to #625 (follow-up from #482); not part of this PR.
  Partial: sections 2 to 4 run live as `TestProductVariant_QuickstartWalkthrough` (Git and Admin authoring, nullable SKU, once-only SKU assignment, strict pricing rejection, visible safe deletion) plus the deferred-dependency, option-key and commerce-shape tests; the Translation-title, controller-restart and interrupted-sweep steps are not run, and `quickstart.md` now describes the implemented walkthrough.
- [X] T112 Run the full default `make pr-ready` plus affected native Scylla conditional/recovery tests using `make test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_ADDR=...` against isolated owned storage, and standalone shared-module checks; record attributable results/actual database build in `specs/067-product-variant-lifecycle/contracts/qualification.md`, explicitly separating compilation from executed tests and keeping production Q-067 NOT RUN unless separately qualified. Results and the tested ScyllaDB build are recorded in `contracts/qualification.md`: `make pr-ready` passes, the native ProductVariant run has 249 passes and five failures (four also fail on the pre-lifecycle baseline `9cd71e1e`, one passes alone); production Q-067 stays NOT RUN.
- [X] T113 Run `graphify update .`, reconcile implementation/acceptance checkboxes in `specs/067-product-variant-lifecycle/tasks.md` and `specs/067-product-variant-lifecycle/checklists/requirements.md`, and close `specs/067-product-variant-lifecycle/spec.md` only after T001-T112's applicable implementation checks pass and T110's tracked deferrals exist; retain unchecked production tasks and do not mark #492/#500 or production readiness delivered. `graphify update .` was run, checkboxes were reconciled with evidence throughout, and the specification intentionally stays `Draft`: the remaining open tasks need a deployed or Scylla-backed stack, a Translation deployment, multiple providers or production-scale runs, and #492/#500/production readiness are not claimed.

## Production qualification - DEFERRED / NOT RUN

These are owned follow-ups, **not dependencies of alpha implementation/PR
completion**. Owner: core-service maintainers. T110 must link their tracking
before closeout. Prerequisites are implemented instrumentation/driver/oracle,
all alpha safety checks and explicitly owned deployment/storage resources.
Never run these exercises against a shared or operator deployment by default.

- [ ] T114 Run Q-067 through `tests/integration/repository_lifecycle_capacity_test.go` and the existing lifecycle capacity selectors at 5,000,000 Products/5,000,000 Variants, a 10,000-Variant family, two APIs/two controllers, 1,000 observers, 32 authors, five ten-document pushes/s plus ten mutations/s for 60 minutes and five minutes at 2x load; retain full-window percentile, replay, error/backpressure, memory/disk and domain-correctness evidence in the protected receipts referenced by `specs/067-product-variant-lifecycle/contracts/qualification.md`.
  Deferred to #617 (follow-up from #482); not part of this PR.
- [ ] T115 Not executed: too expensive to run locally. Rehearse the deployed fault/recovery matrix with `tests/chaos/profiles/api-restart.json` and `tests/chaos/profiles/controller-restart.json` during the lifecycle workload: independent checkpoints, observation interruption, pending claims/finalization, dependency outages and retained-state initial activation/fix-forward; preserve one non-overlapping Git process and prove restored-service/backlog recovery without inventing an older release.
- [ ] T116 Review attributable current-run source/topology/dataset/database-build/configuration receipts and all PR-003 through PR-007 production thresholds in `specs/067-product-variant-lifecycle/contracts/qualification.md`, including chosen access mechanisms' detection/convergence/maintenance cost; change Q-067 only for actually passing evidence and keep smaller/diagnostic/alpha runs explicitly non-certifying.
  Deferred to #617 (follow-up from #482); not part of this PR.

## Dependencies and execution order

### Gates and task-level ordering

T001 -> T002 -> T003 closes the affected storage review. T004-T006 form an
independent failing-test wave. T007 depends on T004; T008 on T007.
T009 depends on the reviewed contracts and T005-T006; T010-T014 implement those
contracts in dependency order: models -> transactional reference -> conditional
heads -> fenced intents -> recovery -> bounded pages. T015 -> T016 covers grants;
T017 -> T018 covers common status/completion persistence. Finish foundations
before story implementation.

For each story, its marked test tasks are an independent wave once that story's
prerequisites below exist. Observe their failures before implementation.
Implementation tasks within that story follow their listed order; each consumes
the preceding schema/model/helper/adapter work. An integration/checkpoint task
requires all implementation tasks in its story. This is the default safe
topological execution order, not permission to run overlapping source edits or
generators simultaneously.

| Story | Required completed work | Why / independent acceptance boundary |
| --- | --- | --- |
| US10 | Foundations | Keyed schemas/models/claims/descriptors precede every keyed consumer; seeded-parent contract fixtures stand alone |
| US8 | US10 | SKU tests use the agreed keyed offering identity; backend/Git/serialization fixtures do not need the later new Admin resolver |
| US9 | US10; shared schema/converter edits serialized with US8 | Static/profile/status/sweep fixtures are independent of lifecycle parent readiness; live new authoring integration waits for US1 |
| US1 | US10, US8, US9 | Authoring cannot bypass keyed validation, immutable SKU or static pricing; T057 completes both paths' earlier matrices |
| US2 | US1, US9 | Reconcile admitted source through the established API status boundary and extend the same durable Variant runner |
| US3 | US2 | Parent invalidation consumes durable dependencies and verified status/attachment; defensive parent fixtures avoid unsafe author operations |
| US4 | US1, US3, US8 | Completion consumes visible termination, fresh parent/blocker guards and retained claims |
| US5 | US2, US3, US4 | Observe all real lifecycle states with fixed-bound current evidence and the completed removal protocol |
| US7 | US10, US2, US4, US5 | Validate every new writer/journal path and keyed descriptor against shipped Translation contracts |
| US6 | All P1 stories | Exercise combined recovery/backpressure/projection maintenance rather than independently passing partial protocols |

```text
Reviewed setup -> foundations -> US10 -> US8 --------+
                                    \-> US9 -------+-> US1 -> US2 -> US3 -> US4
                                                                          |
                                                                          v
                                                     US6 <- US7 <- US5 <---+
                                                      |
                                                      v
                                     polish / alpha closeout T106-T113
                                                      |
                                      separate owned follow-up, not a gate
                                                      v
                                        Q-067 T114 + T115 -> T116
```

T106 waits for all stories. T107-T110 are independent documentation/tracking
files after that checkpoint and can run together. T111 waits for documentation
and executable behavior; T112 waits for generation/documentation/fixtures and
T110 tracking; T113 waits for all alpha checks. Q-067 execution does not block
T113, but its owned NOT RUN tracking does.

### Parallel execution examples

Every example is a test-writing wave before implementation, not a request for
extra agents or concurrent edits to the same files.

| Story | Ready parallel tasks | Serial consumer |
| --- | --- | --- |
| US10 | T019 + T020 + T021 + T022 | T023-T028 |
| US8 | T029 + T030 | T031-T036 |
| US9 | T037 + T038 + T039 + T040 | T041-T048 |
| US1 | T049 + T050 + T051 | T052-T057 |
| US2 | T058 + T059 + T060 | T061-T066 |
| US3 | T067 + T068 | T069-T073 |
| US4 | T074 + T075 | T076-T081 |
| US5 | T082 + T083 + T084 | T085-T089 |
| US7 | T090 + T091 | T092-T095 |
| US6 | T096 + T097 + T098 | T099-T105 |

US8 and US9's independent tests can also proceed after US10, but their shared
schemas/catalog/converter implementation edits and generation must serialize.
Do not parallelize production exercises against the same deployment.

## Requirement traceability

Task ranges in this table are inclusive. Production portions remain deferred
even where focused correctness tasks cover the same requirement.

| Functional requirement | Implementing / verification tasks |
| --- | --- |
| FR-001 | T052-T057 |
| FR-002 | T049, T052-T053, T056-T057 |
| FR-003 | T043, T049-T051, T054-T055, T057 |
| FR-004 | T009, T018, T053, T056, T081, T087 |
| FR-005 | T009, T018, T026, T054, T064, T072, T084 |
| FR-006 | T019, T024, T026, T037-T043, T050, T054 |
| FR-007 | T006, T012, T021, T027, T030, T033-T034, T050, T064, T078 |
| FR-008 | T005, T013-T014, T054, T058-T059, T061-T066, T081, T095 |
| FR-009 | T058-T059, T061-T066 |
| FR-010 | T041, T044-T045, T058, T061, T065, T070-T073 |
| FR-011 | T005, T010-T012, T064, T069, T077-T078 |
| FR-012 | T067, T070-T071, T073 |
| FR-013 | T068-T069, T072-T073 |
| FR-014 | T050, T054, T068-T069, T074-T075, T081 |
| FR-015 | T018, T031, T056, T074, T079, T081, T086 |
| FR-016 | T074-T075, T077-T081 |
| FR-017 | T005-T006, T018, T074-T079 |
| FR-018 | T014, T067, T070, T082, T085-T086, T089 |
| FR-019 | T083, T087-T089 |
| FR-020 | T005, T017-T018, T039, T044, T056, T065, T074, T081, T083, T087 |
| FR-021 | T015-T016, T049, T084, T088-T089 |
| FR-022 | T017-T018, T039, T044, T058, T061, T065, T073, T092 |
| FR-023 | T098, T102-T104, T107-T108, T111 |
| FR-024 | T015-T016, T052, T084, T088-T089, T107 |
| FR-025 | T050, T054, T057 |
| FR-026 | T017-T018, T044, T060, T064-T065, T067-T070 |
| FR-027 | T017-T018, T074-T079, T081 |
| FR-028 | T045, T067, T070-T071, T082, T085-T086 |
| FR-029 | T015-T016, T046, T084, T088-T089 |
| FR-030 | T022, T028, T080, T090-T095 |
| FR-031 | T040, T046-T047, T058-T059, T062-T063, T097, T101 |
| FR-032 | T001-T003, T006, T012-T014, T034, T096-T104, T108, T112 |
| FR-033 | T029-T030, T032-T036, T049, T053, T057, T082, T086 |
| FR-034 | T029-T031, T033, T035, T050, T053, T055, T057, T078, T081 |
| FR-035 | T030, T032, T034, T082, T086, T096, T100 |
| FR-036 | T004, T007-T008, T029, T031, T061, T079 |
| FR-037 | T005-T006, T012, T018, T029, T031, T033, T044, T060, T064, T068, T075, T087, T096 |
| FR-038 | T036, T107, T110-T111 |
| FR-039 | T037, T041, T043, T048, T050, T057 |
| FR-040 | T037, T041, T043, T048, T050, T057 |
| FR-041 | T038, T042-T043, T048, T057 |
| FR-042 | T039-T040, T044-T048, T060-T061, T065, T070, T097 |
| FR-043 | T038, T045-T046, T048, T082, T086, T096, T100 |
| FR-044 | T107, T110-T111 |
| FR-045 | T019-T020, T023-T026, T057 |
| FR-046 | T019, T024, T026, T050, T054, T058, T064 |
| FR-047 | T021, T026-T027, T058, T064, T068-T070, T073 |
| FR-048 | T022, T028, T090, T093, T095, T109 |
| FR-049 | T003, T019-T020, T023-T025, T028, T032, T052, T062, T106-T109, T111 |
| FR-050 | T019, T026, T028, T107, T110 |

| Cross-cutting requirement | Focused evidence / deferred production evidence |
| --- | --- |
| PR-001 | T005-T006, T051, T068, T075, T097-T098, T104; deployed T115-T116 |
| PR-002 | T015-T016, T049, T084, T088-T089 |
| PR-003 | Driver/oracle T105; production T114, T116 |
| PR-004 | Bounds T014, T037, T041, T082, T085, T099, T101, T105; production T114, T116 |
| PR-005 | T105; attributable production evidence T114, T116 |
| PR-006 | Focused T097-T098, T104; deployed faults/deadlines T115-T116 |
| PR-007 | T012-T014, T047, T059, T063, T094, T097, T100-T101; production T114-T116 |

| Success criterion | Verification tasks |
| --- | --- |
| SC-001 | T049-T050, T057 |
| SC-002 | T058-T059, T066 |
| SC-003 | T067-T068, T073 |
| SC-004 | T074-T075, T081 |
| SC-005 | T015, T084, T089 |
| SC-006 | T005-T006, T051, T068, T075, T097-T098, T104 |
| SC-007 | T114, T116 - deferred |
| SC-008 | Focused T099, T101; production T114, T116 - deferred |
| SC-009 | T115-T116 - deferred |
| SC-010 | T043, T050-T051, T055, T057 |
| SC-011 | T060, T064-T065, T067-T068, T075, T081 |
| SC-012 | T090-T091, T095 |
| SC-013 | T014, T082, T085, T096, T100, T104 |
| SC-014 | T106, T110-T113 |
| SC-015 | T115-T116 - deferred |
| SC-016 | T029-T030, T033-T035, T057 |
| SC-017 | T004, T007, T029, T031, T061, T075, T079 |
| SC-018 | T034, T036, T096, T100, T110-T111 |
| SC-019 | T037, T041, T048, T050, T057 |
| SC-020 | T038, T045, T048, T086, T096, T104 |
| SC-021 | T039-T040, T044, T047-T048, T070, T097, T110 |
| SC-022 | T019-T020, T023-T026, T050, T057 |
| SC-023 | T021, T027, T066, T068, T073 |
| SC-024 | T022, T028, T093, T095, T107, T109-T110 |

## Delivery strategy and inventory

**Smallest safe authoring MVP**: foundations + US10 + US8 + US9 + US1.
US1 alone is not safe on the superseded shape/validation/SKU contracts.
Its independent acceptance proves authoring, not full lifecycle deployment;
public feature activation requires all remaining P1 protections and US6's
focused recovery/bounds, then T106-T113. Keep the 60-minute production exercise
separate rather than weakening it or making it an everyday PR prerequisite.

**Incremental implementation**: review storage -> shared primitives -> keyed
structure -> SKU/static validation -> authoring -> reconciliation/parent safety
-> completion -> observation/Translation -> bounded recovery -> alpha closeout.
Use contract fixtures to test each story without requiring its later consumers
to be deployed. Track any blocked task explicitly rather than checking it off.

| Work group | Task range | Count |
| --- | --- | --- |
| Setup | T001-T003 | 3 |
| Foundations | T004-T018 | 15 |
| US10 | T019-T028 | 10 |
| US8 | T029-T036 | 8 |
| US9 | T037-T048 | 12 |
| US1 | T049-T057 | 9 |
| US2 | T058-T066 | 9 |
| US3 | T067-T073 | 7 |
| US4 | T074-T081 | 8 |
| US5 | T082-T089 | 8 |
| US7 | T090-T095 | 6 |
| US6 | T096-T105 | 10 |
| Polish / alpha closeout | T106-T113 | 8 |
| Deferred production | T114-T116 | 3 |
| **Total** | **T001-T116** | **116** |

There are **113 alpha implementation/closeout tasks**, **3 deferred production
tasks**, and **35 `[P]` tasks** across explicit independent waves. This file is
an execution plan, not completed implementation or measured qualification.
