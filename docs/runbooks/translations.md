# Translation safety and recovery

## Availability

Translation admission and reconciliation are always on; there is no feature
flag. The project is in active development with no production deployment, so
Translation has not been through production certification (deployment-wide
rolling upgrade, target-writer fencing and fault-recovery acceptance). Do not
treat a repaired index, saved Verified result or healthy endpoint as a
certificate. Do not insert rows, replay unsigned callbacks, edit status or relax
authorization to work around a failure.

An optional `translation.descriptor_digest` in the API and controller
configuration must match the binary's descriptor digest; a mismatch fails startup.
A matching pin establishes only local semantic compatibility.

Use this guide to preserve retained data, diagnose errors and perform the
bounded maintenance operations. It does not certify a deployment or a
sustainable workload.

## Diagnose the boundary first

| Symptom | Action |
| --- | --- |
| Startup rejects a Translation capability pin | Check the binary and configuration; do not remove the pin to force startup. Restart with compatible configuration and confirm startup succeeds. |
| Translation receive, query or replay reports unavailable | Check the runtime role and datastore health; follow [controller recovery](controller-recovery.md) or [watch diagnostics](controller-watch-status.md). Do not write directly to storage. |
| Target proof is unavailable or repair-required | Inspect Namespace lifetime and target-writer health. Run the [bounded target audit](#bounded-maintenance) using the current Namespace UID; do not classify unavailable proof as absence. |
| A target-read or status write is forbidden | Follow [controller authentication](controller-auth.md), repair scoped policy or enrollment, and retry. Do not grant target material writes to solve a validation failure. |
| Status is absent or not current, or an old watch event has no status | Obtain a current authorized read and inspect controller progress. Historical replay does not assert current validation; absent status does not mean Ready. |

`lastAppliedRevision` refers to the Translation's reconciled source, not a
write to its target. `Condition.lastTransitionTime` records condition changes,
not every validation check. Neither value alone proves that evidence is current.
Translation never applies localized content to a target.

For general outages, expired cursors, quarantined work or enrollment failures,
use [controller recovery](controller-recovery.md),
[watch/status diagnostics](controller-watch-status.md) and
[controller authentication](controller-auth.md). Do not clear checkpoints,
binding history, finalizers or durable work as routine maintenance.

## Bounded maintenance

Prerequisites: an authorized operator host, the intended Scylla configuration,
an approved backup/retention policy and the **current Namespace UID**. Confirm
deployment ownership before changing state. Keep credentials in the existing
environment/secret mechanism, not command arguments or shared evidence.

Follow [projection audit and repair](scylla-projection-repair.md#bounded-translation-maintenance)
for the supported commands and Scylla safety precautions. From `gitstore-api/`,
preview one target-proof turn without writing:

```bash
go run ./cmd/server gitctl scylla-projection-audit \
  --kind Translation --audit-scope targets --namespace-uid "$NAMESPACE_UID" \
  --page-size 256 --timeout 1m
```

Use `--audit-scope indexes` to inspect source/index traversal instead.
Both scopes accept page sizes from 1 to 256 and a positive deadline.
Preview and repair dry-run do not advance progress.

After reviewing findings and approving the mutation, perform one bounded turn:

```bash
go run ./cmd/server gitctl scylla-projection-repair --confirm \
  --kind Translation --audit-scope targets --namespace-uid "$NAMESPACE_UID" \
  --page-size 256 --timeout 1m
```

Repeat confirmed turns only as needed, observing the server's persisted
progress. After a conflict or uncertain reply, reload current progress rather
than reusing an old cursor or plan. Stop and investigate persistent conflicts,
malformed reservations or missing original Namespace birth authority; never
reconstruct authority from a reused name.

An index traversal ending in Scanned is not a consistency certificate. Target
Verified records a completed verification pass under its coverage epoch, not
permanent coverage or participation by every deployed writer. Pending material
remains unavailable. Check current audit/proof results and normal reads after
repair; a saved successful result is insufficient.

## Rollback and preservation

Before any Translation has been accepted, keep admission disabled during
rollback and retain the additive schema. Verify that every receiving, reading
and replaying instance remains in the disabled configuration. The rollback
build must also accept the existing migration ledger: a pre-feature API may
refuse startup with `database is ahead` after the additive migration. In that
case retain a migration-compatible disabled build and forward-fix; do not reset
the schema or edit migration history to force the old binary to start.

If retained accepted Translation data exists, do not roll readers or replay
consumers back to a build that rejects or skips the kind. Keep the last capable
build while forward-fixing; escalate if compatibility cannot be established.
Disabling new authoring does not make an incapable reader safe.

Preserve accepted Git documents, UIDs, binding history, the datastore, journal
and each controller's independent checkpoint storage. Never reset a keyspace,
rewrite Git history, drop additive tables or delete data to make a downgrade
appear compatible. Recheck source identity/revision and unchanged target
authored/resolved content after recovery.

The Git service remains singleton-only. If it needs replacement, stop the old
process before starting one replacement on retained storage. Do not overlap
Git processes or claim zero-downtime failover.

## ProductVariant and Product targets

Variant titles and Product option and choice labels are keyed, so a
Translation targets them by key rather than by position. A Translation may be
accepted before its Variant or Product exists and resolves when the target
arrives. Variant content changes, termination, removal and replacement withdraw
stale resolution and queue bounded recovery work for the Translation
controller. Status-only variant changes do not invalidate a Translation that
pins content rather than an explicit resource version.
