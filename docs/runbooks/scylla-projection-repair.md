# Scylla Projection Audit and Repair

Use this runbook when GitStore reports projection-write, compensation, dangling,
stale, duplicate, or missing-projection signals. Run the commands from
`gitstore-api/` with credentials supplied through environment variables. Command
output is JSON and never includes the configured password.

## Incident quick start

From `gitstore-api/`, configure the Scylla connection as shown in
[Audit](#2-audit), then capture a read-only audit:

```bash
go run ./cmd/server gitctl scylla-projection-audit > projection-audit.json
jq '{findings: (.findings | length), actions: (.actions | length), retiredTargetRows: (.retiredTargetRows | length)}' projection-audit.json
jq '.findings[] | select(.repairable == false)' projection-audit.json
```

| Symptom or check | Action and verification |
| --- | --- |
| `gitstore_datastore_compensation_failures_total` increases, or projection write failures or findings persist | Record the metric labels and inspect the audit. Review a [dry run](#3-dry-run) before any [confirmed repair](#4-apply); then [verify](#5-verify) with a fresh audit and affected reads. |
| `RBAC projection maintenance unavailable` or ServiceAccount maintenance warnings persist in API logs | Preserve authority and conflicting rows; follow [RBAC](#rbac-lookup-maintenance) or [ServiceAccount](#serviceaccount-listing-maintenance) guidance and escalate persistent conflicts. A completed scan is not proof of consistency. |
| `Translation projection maintenance unavailable`, or target proof is repair-required | Use the [bounded Translation audit](translations.md#incident-quick-start) for the current Namespace UID. Inspect the warning and audit; follow its recovery and verification steps without reconstructing authority. |
| GraphQL returns `CATEGORY_DESCENDANTS_UNAVAILABLE` | On Scylla, descendant filters and `Category.children` are unavailable; use unfiltered Category reads. An audit cannot enable them. |
| `Category.products` returns retryable `PROJECTION_NOT_READY` | Allow automatic recovery to run, inspect API logs and Scylla health, then retry the affected read; see [membership recovery](#category-products-membership). |

## Safety invariants

- Keep `gc_grace_seconds` at the default 10 days.
- Complete Scylla anti-entropy repair within 7 days, leaving at least three days
  of safety margin before tombstone garbage collection.
- Keep partitions below the 100 MiB hard ceiling. Treat 10 MiB as the soft
  target for hot partitions.
- Keep the existing general-purpose compaction strategy until table-level
  measurements justify a change. Do not use TWCS for Repository, Namespace,
  mapping, or catalogue tables because they receive updates and explicit
  deletes.
- Projection repair does not replace Scylla anti-entropy repair. Run both.
- Confirmed projection and Translation repair requires the automatically
  persisted Product activation marker to match the active keyspace and current
  protocol. Missing, corrupt, incompatible or unreadable markers block repair
  before any writes. Audit and dry-run inspection remain read-only and do not
  require activation. Do not create or edit the marker manually; resolve
  activation failures using the [upgrade procedure](upgrades.md).

## 1. Triage

1. Alert immediately on any increase in
   `gitstore_datastore_compensation_failures_total`.
2. Investigate sustained increases in
   `gitstore_datastore_projection_write_failures_total` and
   `gitstore_datastore_projection_findings_total`.
3. Record the affected `operation`, `resource_kind`, `projection`, and
   `finding_type` labels. Resource names and UIDs are intentionally present only
   in structured logs, not metric labels.
4. Check `system.large_partitions`, table tombstone warnings, read latency, and
   compaction backlog. A partition above 100 MiB is an incident; a hot
   partition above 10 MiB requires capacity review.
5. For category subtree filters, watch
   `gitstore_category_ancestor_index_writes_total{result}` (`applied`,
   `skipped_newer`, `failed`) and
   `gitstore_category_ancestor_index_repair_required_total`.
6. Confirm the last successful cluster repair completed less than seven days
   ago. If not, prioritize anti-entropy repair before reducing
   `gc_grace_seconds` or changing compaction.

## 2. Audit

Configure the active deployment's target without putting the password on the
command line; replace the example keyspace when the deployment uses another:

```bash
export GITSTORE_API__DATASTORE__SCYLLA__HOSTS=scylla-1:9042,scylla-2:9042
export GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE=gitstore
export GITSTORE_API__DATASTORE__SCYLLA__USERNAME=gitstore_operator
export GITSTORE_API__DATASTORE__SCYLLA__PASSWORD='<from-secret-manager>'

go run ./cmd/server gitctl scylla-projection-audit > projection-audit.json
jq '{findings: (.findings | length), actions: (.actions | length), retiredTargetRows: (.retiredTargetRows | length)}' projection-audit.json
```

The Scylla driver fetches audit rows in 1,000-row pages and has no fixed
100,000-row ceiling. The audit retains comparison indexes for the selected
keyspace, so operator memory still scales with resource and projection count.
Run large audits from a controlled operator host and monitor both client memory
and coordinator latency.

The audit compares authoritative rows with Namespace, Repository, mapping, and
catalogue query projections, including the CategoryTaxonomy
`category_ancestor_index` and Category.products membership projections (see
[Category ancestor index](#category-ancestor-index)). Findings are deterministic:

- `missing`: an authoritative row requires a projection that is absent;
- `dangling`: a projection owner has no live authoritative row, or a retained
  physical target row belongs to a permanently retired UID;
- `stale`: the projection key or values disagree with the authoritative row;
- `duplicate`: the correct projection exists and an extra projection points to
  the same resource.

`repairable:false` means a valid competing authoritative resource claims the
same unique key, the projection participates in an in-flight write
reservation, a Product listing lacks the required mutation-fenced proof, or a
Category ancestor row requires an unsafe insertion or deletion. Do not delete
or overwrite it online. Resolve authoritative
conflicts first; investigate reservation findings against mutation logs before
performing any manual cleanup.

### Retired target rows

A delayed write can reintroduce a physical Product, ProductVariant,
CategoryTaxonomy, Collection or File row after UID retirement. Point reads
continue to return not found. Raw namespace pages fail with repair-required
rather than return that retired resource or truncate pagination.

Interrupted deletion can also leave a private source retirement marker before
permanent UID retirement is published. A prepared UID claim by itself does not
prove deletion: a failed version check leaves the source live.

Review `retiredTargetRows` in the audit and dry-run output. For non-Product
targets, confirmed repair rechecks permanent UID retirement or the exact source
retirement marker with a SERIAL read. It publishes permanent UID retirement
before conditionally deleting only the exact namespace/creation-timestamp/UID
keys and cleaning lookup reservations. It never removes UID claims or deletes
an active resource based on an ordinary missing lookup.

Product deletion retains a payload-free retirement marker to prevent delayed
writes from recreating the deleted projection. Do not remove it. The repair
command reports other retired Product rows as non-repairable and does not clean
them; preserve the evidence and escalate persistent failures for expert
recovery. Unrelated safe projection actions may still be applied, but repair
reports a blocked result while these findings remain. Missing
retirement authority or an I/O failure stops repair; do not bypass that check
with manual cleanup. Re-audit after repair and retry the affected namespace page.

### ServiceAccount listing maintenance

The API scans ServiceAccount name authority using bounded, persisted pages. Its
namespaced progress state uses the existing `admission_discovery_states_by_id`
table; this repair requires no schema migration. Page size bounds logical work
per turn, not the physical cost of the underlying Scylla scan.

Maintenance restores only a missing listing row when the account is completed,
is not deleting, and its UID reservation matches. Incomplete enrollments and
stale or conflicting reservations or listing rows are retained and reported;
they are not automatically completed, deleted, or rewritten. Listing reads
validate the reservation and completed authority, so a delayed restore after
deletion stays hidden. This maintenance does not resolve all ServiceAccount
enrollment or projection inconsistencies.

During initial alpha activation, coordinate deployment of the supporting API
version across all API replicas before relying on maintenance. Retain the
existing Scylla data. If a sweep is interrupted or reports conflicts, keep the
state and authority intact and fix forward; do not reset or manually edit
discovery state, or treat a completed sweep as a consistency/readiness
certificate. The sweep is recurring; it does not certify projection health.

Only a positively classified invalid nonempty paging continuation may reset
discovery to the first page after a failed read. Timeouts and ambiguous or
unknown read failures retain progress. When a reset is confirmed as applied,
the worker logs `ServiceAccount projection maintenance reset cursor; restarting discovery from the first page`.
Each such reset produces this warning, making repeated rewinds visible.
Investigate repeated reset warnings for discovery starvation.

Investigate repeated `ServiceAccount projection maintenance retained conflicts`
or `ServiceAccount projection maintenance failed; retrying` warnings, and
nonzero conflict counts in sweep-complete logs. Use aggregate scanned, repaired,
conflict, and progress observations to track operation; do not add
ServiceAccount names or UIDs to metric labels. Preserve authority and conflicting
rows; do not infer UID ownership from listing data.

The retry warning includes a finite safe `error_category`: `incompatible_state`
means a confirmed schema, envelope, or configuration incompatibility;
`permission_denied` means an authorization denial was reliably identified; and
`transient` means the failure was transient or could not be classified. Not
every failure can be reliably classified, and `transient` does not guarantee
that a retry will succeed. The field does not expose raw database errors or
resource names or UIDs. For persistent `transient` warnings, investigate using
available operational evidence. Preserve discovery progress and authority; do
not reset or manually edit discovery state or make destructive changes based
only on this category. The category alone does not confirm that the issue is
resolved.

### RBAC lookup maintenance

The API repeatedly scans RBAC tier authority and both lookup tables in bounded,
persisted pages. It resumes pending repairs and restores missing lookups. Stale,
dangling, malformed or conflicting rows are preserved and reported in the
`RBAC projection maintenance unavailable` warning; other rows on the page are
still attempted. Investigate persistent warnings without deleting or overwriting
lookup owners or retirement markers, and seek expert recovery. Automatic
retirement is not safe with the current permanent tombstones and UID reuse
rules. Repair also refuses to reactivate role-index tombstones: a delayed
conditional update can revive an index after the binding was removed, even
when earlier authority and tier checks passed. Do not manually reactivate these
rows. A completed traversal means only that the tables were scanned, not that
the data is consistent or ready. Coordinate upgrades by stopping old API writers
before starting the new version, retain data, and recover by fixing forward
rather than running mixed writer versions.

### Product listing maintenance

Product listing reads authoritative shards, not a repairable list projection.
Scylla-backed Product listings and watches remain unavailable until complete
mutation recovery coverage can be proven; a short or empty scan is not proof.
Check `/ready/product-listing` for Product readiness. Other admin operations
remain available. Detected unproven identity drift withdraws shared readiness
until a fresh verification succeeds. Do not repair Product listings or infer
ownership from legacy rows. Preserve conflicting records and seek expert recovery.

Current API code still requires Product activation settings, and automatic
recovery is incomplete. Preserve existing data; do not delete it.

### Bounded Translation maintenance

The API automatically and repeatedly repairs Translation source indexes,
discovering namespace lifetimes from source rows, reservations and cells as
well as current Namespaces. Conflicting or missing authority is reported, not
reconstructed from a projection. Completed index traversal is not a
consistency certificate. A separate automatic target-maintenance worker does
not run target-source coverage verification. Target
coverage audit/repair is available through the bounded Translation commands in
the [Translation runbook](translations.md#bounded-maintenance), but is not a
rollout gate.

The Translation worker also scans native ProductVariant authority in independent
one-row, persisted recovery lanes. It repairs missing or stale listing-bucket
columns only for settled live rows with matching stable target heads, verified
material, UID receipts and claims. Failed candidates remain pending for retry;
other shards and Translation index maintenance continue. A blocked candidate is
reported in the maintenance-unavailable warning with its lane, namespace, UID
and creation time; missing authority remains an unhealthy state, not vacancy.
The retained candidate blocks further discovery within that shard until it can
be positively verified. This does not create
missing heads, repair vacancies or certify historical target coverage. Missing
authority, unknown retirement state and missing heads remain repair-required.
Keep the manual diagnostic paths until broader automatic coverage is verified.

Backfill preserves public source metadata, body and status; missing original
namespace birth authority fails closed and must not be inferred from its name.
Permanently retired UIDs are excluded, including retained cancellation markers
and delayed physical replays. An unfinished retirement without permanent proof
blocks the page instead of being treated as absence.

The target scope reaches Verified only after a complete verification pass under
one coverage epoch. Proved material updates, fenced births and retirement made
through participating writers preserve coverage; unproved or invalidating
writes through that protocol restart repair. Legacy writers can bypass the
mutation clock, leaving saved Verified progress apparently current. A matching
epoch is not fresh fleet evidence and does not replace individual positive
proof checks or attest older API replicas. Positive material reads normally
require the source resource version to match the stable fence. A Product
status-only advance can instead pass the
[material reproof](translations.md#product-status-only-version-mismatch);
other unproved version advances fail closed. This check does not
attest the writer fleet. The API does not automatically run this
target-source audit. Even after a manual pass, missing-target absence checks
fail closed with repair-required after stable coverage and vacancy
observations; a target created in the same push is not exempt. Pending proved
heads remain unavailable for positive material reads even when covered. An
unproved source grant blocks verification; recovery fences that exact grant
and returns a conflict so the next turn reloads it. Proved grants are not
canceled. A malformed grant fails
closed and needs investigation. Translation admission remains enabled; it is
not a fleet-wide writer gate. Follow the [Translation rollout procedure](translations.md#coordinated-target-recovery-rollout)
for non-overlapping fleet replacement, retained data and migration precautions.
Do not treat maintenance results or successful admission as a substitute for
writer exclusion and rollout checks.

### Category ancestor index

The `category_ancestor_index` projection is maintained from each category's
`status.resolved.path` whenever a status write or final removal happens. It has
one row per ancestor/descendant pair. Rows are written with the category's
resource version, so concurrent replicas converge to the higher version and an
older write is skipped.

The API performs automatic, bounded recovery of this index from authoritative
category status and separately sweeps index rows for stale entries. Progress is
durable, so recovery resumes after a restart; routine operator audits or repairs
are not required.

The recurring sweep pages through the namespace catalog, each namespace's
category records, and the full ancestor-index table. Each Scylla page is limited
to eight rows, with paging progress saved durably. A completed index sweep is
followed by a one-minute pause before the next cycle. These background scans are
separate from filtered requests, which remain scoped to one ancestor partition.

On Scylla, Category descendant filters and `Category.children` remain
unavailable because the provider cannot yet establish mutation-fenced snapshot
readiness. They return `CATEGORY_DESCENDANTS_UNAVAILABLE`; unfiltered Category
reads are unaffected. Do not use a successful audit or repair result to enable
these reads.

### Category products membership

Do not treat a completed Category membership sweep as proof that Product
mutation recovery is complete. Keep traffic disabled while Product readiness is
unavailable and investigate persistent readiness failures.

The API automatically recovers Category.products membership from authoritative
Product status, with Category status paths checked for freshness. Recovery
resumes through durable paging state, enumerates the sharded Product namespace
listing, hydrates each candidate from its authoritative Product row, and streams
both membership tables to remove stale or orphaned rows. Application work is
limited to eight Product or projection rows per turn; this does not hard-bound
total scan time or Scylla's physical I/O.

Category.products reads fail closed with retryable `PROJECTION_NOT_READY`
responses until the namespace's first complete recovery. Product category-path
and Category resolved-path changes invalidate that namespace's coverage. After
the initial-alpha migration, coordinate deployment of the supporting API
version across all replicas and retain the existing Scylla data; wait for the
automatic recovery sweep before routing Category.products traffic. Progress is
durable and resumes after restart. A completed sweep is not a lasting health
certificate; recovery repeats after a one-minute pause. Use the audit for
diagnosis, not to manually set readiness or edit recovery state.

Suggested dashboard panels and alerts:

| Signal | Use |
|---|---|
| `rate(gitstore_category_ancestor_index_writes_total{result="applied"}[5m])` | Panel: index write throughput; follows category reconciliation volume |
| `rate(gitstore_category_ancestor_index_writes_total{result="skipped_newer"}[5m])` | Panel: writes dropped because a newer version was already stored. Non-zero is normal under concurrent replicas |
| `increase(gitstore_category_ancestor_index_writes_total{result="failed"}[10m]) > 0` | Alert (warning): index writes are failing after retry |
| `increase(gitstore_category_ancestor_index_repair_required_total[10m]) > 0` | Alert (warning): a mutation's index update failed; automatic recovery retries reconciliation. If filtered reads remain unavailable, inspect API logs and Scylla health |
| `increase(gitstore_admission_rejections_total{kind="CategoryTaxonomy",phase="POST_RECEIVE"}[15m]) > 0` | Alert (warning): a commit passed the Git check but was rejected on admission; the last accepted generation is kept and `AdmissionAccepted=False` |

Scylla descendant filtering remains unavailable even after a completed recovery
or audit. Unfiltered category listings remain available. Categories with
`status.resolved = null` have no ancestor rows by design and are not findings.

## 3. Dry run

```bash
go run ./cmd/server gitctl scylla-projection-repair --dry-run > projection-repair-plan.json
jq '.findings[] | select(.repairable == false)' projection-repair-plan.json
jq '.actions[] | {type,kind,uid,table: (.after.table // .before.table)}' projection-repair-plan.json
jq '.retiredTargetRows // [] | .[] | {kind,uid,namespace,creationTimestamp}' projection-repair-plan.json
```

Review every unrepairable finding and compare the plan with recent mutation
logs. Preserve the audit and plan as incident evidence.

## 4. Apply

Quiesce Repository creates, updates and deletions, and Namespace deletion before
applying a repair plan. This is required because successful Repository repair
also clears retained Namespace/repository fence reservations after the
post-repair audit is clean. Then run:

```bash
go run ./cmd/server gitctl scylla-projection-repair --confirm > projection-repair-result.json
jq '{plannedActions,appliedActions,remaining: (.verification.findings | length)}' projection-repair-result.json
jq '{blockedFindings,blockedActions,originalPlan}' projection-repair-result.json
```

Apply is confirmation-gated. It checks the authoritative resource version (or
continued absence for dangling owners, or permanent retirement for
[retired target rows](#retired-target-rows)), uses identity-conditional deletes and
updates, and uses `IF NOT EXISTS` inserts. A conditional miss or concurrent
writer is an error; it is never silently skipped. Re-audit and generate a fresh
plan rather than replaying a stale plan. Repository writes that
return `ErrRepairRequired` intentionally retain their Namespace fence
reservation until this verified repair completion step.

When findings cannot be repaired, the command applies only independently safe
actions, exits nonzero and reports the original plan, blocked findings and
blocked actions alongside the post-repair audit. Related identity conflicts
block dependent actions; retained fence completion, enrollment and retired-row
cleanup wait for a clean plan. Investigate the blockers and re-audit; a partial
apply does not establish readiness or a successful full repair.

## 5. Verify

Successful apply includes an empty post-repair verification plan. Independently
verify:

```bash
go run ./cmd/server gitctl scylla-projection-audit | tee projection-audit-after.json
jq -e '(.findings | length) == 0 and (.actions | length) == 0' projection-audit-after.json
```

Also exercise direct UID lookup, path lookup, reverse mapping, and a bounded
page for affected resource kinds. Confirm finding and repair-backlog alerts
return to baseline.

## 6. Rollback and failed apply

The tool does not overwrite a valid competing owner and does not emit a blind
inverse plan. If apply stops:

1. Keep the partial JSON result and application logs.
2. Do not manually restore stale projection values over a newer authoritative
   version.
3. Re-run audit; the authoritative rows remain the source of truth and produce
   a new convergence plan.
4. If an operator mistake changed authoritative data outside this tool, restore
   that data from the approved snapshot/backup first, then audit and repair
   projections.
5. Escalate any conditional mutation failure that persists after writers are
   quiesced, or any non-empty post-repair verification.

## 7. ProductVariant automatic recovery

ProductVariant claims, lookups and parent state recover without operator
commands. The API runs bounded, durable maintenance turns alongside the Translation
target maintenance worker, resumes them after a restart and repeats them
periodically:

- **Claims.** SKU and combination claims reserved for a variant are verified
  against the authoritative variant row. A claim for an incarnation that was
  never published is closed, and a claim held by a live variant is never
  released or reassigned.
- **Lookups.** Namespace, parent-name and Product-UID listings are
  rebuilt from the authoritative rows under a persisted cursor. Missing, stale,
  dangling and duplicate entries converge; a true conflict between two live
  variants is reported and left in place.
- **Parent state.** A variant whose Product is replaced or removed is not resolved
  again until the controller observes the new Product, and reads withhold the
  stale positive result meanwhile.

No routine audit or repair command is needed. Watch these signals instead:

- `gitstore_productvariant_reconciliation_total{phase,outcome}` and its
  duration histogram show controller progress. A sustained rise in
  `conflict`, `unavailable` or `denied` outcomes needs investigation.
- `gitstore_productvariant_unready_age_seconds` shows how long variants stay
  not ready. A long tail with `ProductNotFound` is an authoring gap, not a fault.
- `gitstore_productvariant_admission_total` and
  `gitstore_productvariant_admission_condition_total` show admission decisions
  and failed checks without any resource identity in the labels.
- A variant that stays `Terminating` is waiting for a blocking dependent, a
  foreign finalizer or an unavailable dependency. Resolve that cause and let
  the controller retry; never remove the foreground-deletion finalizer by hand.

Use the audit and repair commands in this runbook only to diagnose a finding
that automatic recovery has not resolved after several maintenance periods, and
correct authored Git content rather than deleting a claim.

## 8. Capacity and compaction follow-up

Review partition size, tombstones, pending compactions, and read/write latency
before changing compaction. Prefer measured table-specific changes; never adopt
TWCS for update/delete-heavy projection tables.

Run diagnostic capacity checks only in a dedicated, preloaded fixture from the
repository root:

```bash
make capacity TARGET=scylla PROFILE=soak MODE=diagnostic \
  SCYLLA_TEST_ADDR=127.0.0.1:9042
```

The current test does not verify its observed preloaded Product count, so the
dispatcher refuses alpha/production evidence. Projection audit verifies
consistency, not dataset size. See the
[capacity guide](../../tests/capacity/README.md) for setup and
[the open scale-verification gate](../development/production-readiness-testing.md#scylla-diagnostic-pattern-and-open-scale-verification-gate).
