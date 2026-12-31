# Scylla Projection Recovery, Audit and Repair

ProductVariant recovery starts automatically; audits and confirmed repairs are
incident tools, not recurring activation steps. Use this runbook for sustained
repair-not-ready, projection-write, compensation, dangling, stale, duplicate or
missing-projection signals. Run diagnostic commands from
`gitstore-api/` with credentials supplied through environment variables. Command
output is JSON and never includes the configured password.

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
- Application projection recovery does not replace the Scylla anti-entropy
  repair schedule.

## Automatic ProductVariant recovery

Normal Scylla API startup runs the generic repair scheduler and a private
ProductVariant CDC consumer without an enablement setting or manual command.
The authority is `product_variants_by_key`; discovery views and existing
reservations are not substitutes for its resource envelope.

Scylla ProductVariant readiness and coverage-dependent reads require fresh
verified coverage and a live private feed. The feed is live only while every CDC
stream's saved cursor is less than 2 minutes old; a held lease is not evidence.
Otherwise affected API roles return HTTP 503 from `/ready`, and
coverage-dependent ProductVariant reads return `ErrProjectionNotReady`. After the
feed owner crashes, another API replica takes over within about 30 seconds and
resumes from the saved cursors, so readiness returns automatically. Keep NTP
synchronized on API and Scylla hosts; clock skew counts against the 2-minute
bound. Memdb providers and unrelated repair families are unaffected. Preserve
existing data and do not reset checkpoints or storage to force readiness.

Recovery retains bounded pending work and resumable progress in
`repair_checkpoints_by_family`, independently of GraphQL watch-journal retention
and checkpoints. Missing/expired CDC continuity, table/schema changes, stream
topology changes and metadata failures invalidate coverage. Restart recovery
automatically establishes a new read boundary, catches up every stream and
requires fresh bounded forward/reverse/claim verification. Do not delete
checkpoints or manually declare a scan complete. Generation transitions are
conservatively reverified when surviving metadata cannot prove complete history.

Replica restarts and local revalidation do not renew shared coverage freshness.
Expired proof requires another complete verification cycle, not additional
replicas or repeated readiness checks.

Monitor the API readiness probe and these SDK-derived metrics, labelled only
by registered `family`:

| Signal | Interpretation |
| --- | --- |
| `gitstore_repair_coverage_ready` | `0` includes a stale private-feed frontier (no stream cursor within 2 minutes); a successful view build or empty backlog is insufficient |
| `gitstore_repair_backlog_items` | Durable pending repair and feed work; sustained growth requires diagnosis |
| `gitstore_repair_progress_age_seconds` | Age of the latest checkpoint update, not proof that a full scan completed |
| `gitstore_repair_coverage_age_seconds` | Age of verified coverage; stale evidence cannot establish readiness |
| `gitstore_repair_retries`, `gitstore_repair_conflicts` | Retained retries/conflicts; preserve the corresponding authority and reservations |

Investigate `automatic repair turn failed` and
`private repair change feed stopped; retrying` logs alongside Scylla availability,
permissions, CDC metadata and view-build status. Async feed failures latch local
not-ready even when durable invalidation fails. Successful invalidation resets
scan and source catch-up evidence; traffic requiring verified discovery must
require fresh proof, all-stream completion and a fresh private-feed frontier.
A `private feed liveness cannot be proven` reason names the stale stream lag or
missing generation; check that some API replica holds the feed and that its CDC
queries succeed. Normal lease contention with another API replica is expected.

### ProductVariant alpha limitations

Scylla ProductVariant create, update, status and delete run as owned Namespace
catalog operations. An interrupted writer, including a crashed API process, is
completed or aborted by the next maintenance turn; expect a briefly busy
Namespace (`PROJECTION_NOT_READY` or a conflict that clients retry), not a
repair task. Writes also wait for the ProductVariant projection domain to be
verified, which the maintenance turn establishes after startup. Namespace
deletion does not: it reads the live ProductVariant count on the Namespace
catalog fence.

Retained data written before the owned protocol can still report
`UID_UNVERIFIED`. An ownerless namespace catalog reservation left by an
earlier build is not recovered automatically; a UID receipt alone does not
resolve it. Preserve the reservation and accepted data rather than clearing
coordination state.

Recovery can recreate missing allowlisted views, but there is no qualified
rebuild of an existing view containing dangling entries. Direct view-row deletion,
synthetic source updates and uncoordinated drop/recreate are not supported
remedies. Cluster anti-entropy repair is not evidence that a view was rebuilt.
Preserve data and keep the affected path unqualified; escalate persistent
findings rather than repeatedly applying an audit plan or resetting storage.
The general confirmed-repair command below does not bypass these ProductVariant
limits.

Populated recovery, production
Git-service/AuthN/AuthZ integration, independently deployed replicas and
sustained load also remain unqualified.
The 64 discovery shards bound fan-out, not partition size.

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

Configure the target without putting the password on the command line:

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

`repairable:false` means either a valid competing authoritative resource claims
the same unique key or the projection participates in an in-flight write
reservation. Do not delete or overwrite it online. Resolve authoritative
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

Review `retiredTargetRows` in the audit and dry-run output. Confirmed repair
rechecks permanent UID retirement or the exact source retirement marker with
a SERIAL read. It publishes permanent UID retirement before conditionally
deleting only the exact namespace/creation-timestamp/UID keys and cleaning lookup
reservations. It never removes UID claims or deletes an active resource based
on an ordinary missing lookup. Missing retirement authority or an I/O failure
stops repair; do not bypass that check with manual cleanup. Re-audit after
repair and retry the affected namespace page.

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

### Bounded Translation maintenance

Use `--kind Translation --namespace-uid <uid>` for a namespace lifetime rather
than the unbounded general projection comparison. The default
`--audit-scope indexes` traverses Translation sources, reservations and cells;
its terminal Scanned phase is traversal history, not a consistency certificate.
`--audit-scope targets` repairs and verifies material proof for all five target
kinds. Both scopes accept `--page-size 1..256` and a positive `--timeout`.
Set `NAMESPACE_UID` to the current Namespace UID, not its name.

```bash
go run ./cmd/server gitctl scylla-projection-audit \
  --kind Translation --audit-scope targets --namespace-uid "$NAMESPACE_UID" \
  --page-size 256 --timeout 1m
go run ./cmd/server gitctl scylla-projection-repair --confirm \
  --kind Translation --audit-scope targets --namespace-uid "$NAMESPACE_UID" \
  --page-size 256 --timeout 1m
```

Audit and `--dry-run` only preview the next bounded page; they do not initialize
progress or repair records. Confirmed repair performs one server-resumed turn.
Repeat confirmed turns as needed. A conflict or uncertain response requires
reloading persisted progress, not supplying a cursor or replaying an old plan.
Backfill preserves public source metadata, body and status; missing original
namespace birth authority fails closed and must not be inferred from its name.
Permanently retired UIDs are excluded, including retained cancellation markers
and delayed physical replays. An unfinished retirement without permanent proof
blocks the page instead of being treated as absence.

The target scope reaches Verified only after a complete verification pass under
one coverage epoch. Proved material updates, fenced births and retirement
preserve coverage; unproved or invalidating writes restart repair. Pending proved
heads remain unavailable for positive material reads even when covered. An
unproved source grant blocks verification; a confirmed turn fences that exact
grant and returns a conflict so the next turn reloads it. Proved grants are not
canceled. A malformed grant fails closed and needs investigation.
A saved result is not current coverage and is not proof that all deployed writers
participate. Never use these maintenance results
to enable Translation admission, which remains disabled, or to bypass replica
capability and rollout checks.

### Category ancestor index

`categories(filter: {descendantOf: ...})` reads the `category_ancestor_index`
projection, which is maintained from each category's `status.resolved.path`
whenever a status write or final removal happens. It has one row per
ancestor/descendant pair. Rows are written with the category's resource
version, so concurrent replicas converge to the higher version and an older
write is skipped.

The API performs automatic, bounded recovery of this index from authoritative
category status and separately sweeps index rows for stale entries. Progress is
durable, so recovery resumes after a restart; routine operator audits or repairs
are not required.

The recurring sweep pages through the namespace catalog, each namespace's
category records, and the full ancestor-index table. Each Scylla page is limited
to eight rows, with paging progress saved durably. A completed index sweep is
followed by a one-minute pause before the next cycle. These background scans are
separate from filtered requests, which remain scoped to one ancestor partition.

### Category products membership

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

Filtered reads are served only after recovery establishes coverage for the
namespace. If coverage is unavailable or changes during a read, subtree
filtering fails closed instead of returning a partial result. The resolver also
checks each indexed candidate against the category's current resolved path and
relative depth, so stale rows are not returned. Unfiltered category listings
remain available. Categories with `status.resolved = null` have no rows by
design and are not findings.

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
```

Apply is confirmation-gated. It checks the authoritative resource version (or
continued absence for dangling owners, or permanent retirement for
[retired target rows](#retired-target-rows)), uses identity-conditional deletes and
updates, and uses `IF NOT EXISTS` inserts. A conditional miss or concurrent
writer is an error; it is never silently skipped. Re-audit and generate a fresh
plan rather than replaying a stale plan. Repository writes that
return `ErrRepairRequired` intentionally retain their Namespace fence
reservation until this verified repair completion step.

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

The API runs bounded, durable ProductVariant maintenance turns alongside the
Translation target maintenance worker, resumes them after a restart and repeats
them periodically. These workers do not enable coverage-dependent reads or
readiness without fresh coverage and a live
[private feed](#automatic-productvariant-recovery):

- **Claims.** SKU and combination claims reserved for a variant are verified
  against the authoritative variant row. A claim for an incarnation that was
  never published is closed, and a claim held by a live variant is never
  released or reassigned.
- **Lookups.** Namespace, parent-name and Product-UID listings are
  rebuilt from the authoritative rows under a persisted cursor. Missing, stale,
  and duplicate entries are checked; existing dangling-view reconstruction
  remains unqualified. A true conflict between two live variants is reported
  and left in place.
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
