# Translation safety and recovery

## Incident quick start

For unavailable target proof or a `Translation projection maintenance unavailable`
API warning, use an authorized operator host with the intended Scylla
configuration and the **current Namespace UID** (not its name). Supply
credentials through the existing environment or secret mechanism. From
`gitstore-api/`, preview one target-proof turn without writing:

```bash
go run ./cmd/server gitctl scylla-projection-audit \
  --kind Translation --audit-scope targets --namespace-uid "$NAMESPACE_UID" \
  --page-size 256 --timeout 1m
```

Set `NAMESPACE_UID` to the current UID before running the command. Use
`--audit-scope indexes` instead to inspect source/index traversal. Neither
preview advances progress. See [bounded maintenance](#bounded-maintenance) for
the confirmed turn, conflict handling and verification.

| Symptom or check | Action and verification |
| --- | --- |
| Startup rejects the configured `translation.descriptor_digest` | Check the binary and configuration; do not remove the pin to force startup. Restart with compatible configuration and confirm startup succeeds. |
| Receive, query or replay reports unavailable | Check the requested runtime role and datastore health; follow [controller recovery](controller-recovery.md) or [watch/status diagnostics](controller-watch-status.md) as appropriate. Retry the affected operation after recovery, not by writing to storage. |
| Target proof is unavailable or repair-required | Run the target audit above and inspect Namespace lifetime, target-writer health and source/fence versions. For a Product version mismatch, see [Product status-only mismatch](#product-status-only-version-mismatch). If the target is absent, admit it in a separate push before the Translation. Verify an authorized positive target read and retry admission; do not classify unavailable proof as absence. |
| A target-read or status write is forbidden | Follow [controller authentication](controller-auth.md), repair scoped policy or enrollment, and retry the authorized operation. Do not grant target material writes to solve a validation failure. |
| Status is absent or not current, or an old watch event has no status | Obtain a current authorized read and inspect controller progress; historical replay does not assert current validation. Do not interpret absent status as Ready. |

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

## Coordinated target-recovery rollout

Do not use a rolling replacement when activating Translation writers over
retained data. Older API replicas can bypass target coordination, and the
runtime does not attest the complete writer fleet. Target-absence checks fail
closed: even when saved coverage and repeated vacancy observations agree, the
helper reports repair-required. This also applies when the same push creates
the target; there is no same-push exception. A positive proof requires the
source resource version to equal the stable fence's resource version, except
for a Product version advance that passes the material reproof described
below. This individual check does not attest the writer fleet or exclude older
API replicas. Exclusion is operator-enforced, not an automatic fleet gate.
Plan an interruption and retain a tested backup. Inventory every API role,
controller, watch and replay consumer, migration job and other process with
access to the keyspace, including jobs and direct datastore writers. Identify
the current Namespace UIDs and all five target kinds: Product, ProductVariant,
CategoryTaxonomy, Collection and File.

1. Select mutually compatible API and controller artifacts and their matching
   complete migration bundle, including
   `gitstore-api/internal/datastore/scylla/migrations/022_translation_index_repair_discovery.cql`.
   Check the existing migration history and the tested Scylla build and
   configuration against the release's evidence. Preserve the keyspace, Git
   repositories, journal, reservations, fences and controller checkpoints.
   The migration adds the durable
   `translation_index_repair_discovery_by_id` progress table; it does not
   enable target-absence admission or attest the writer fleet. An unsupported
   or mismatched history is a stop condition, not a reason to edit the ledger
   or recreate the keyspace.
2. Quiesce authoring, callbacks and other mutation sources; drain in-flight
   work. Stop and prevent restart of **all** old API replicas and other
   datastore writers, including jobs or replay paths able to write target or
   Translation state. Also stop old controllers and watch/replay consumers
   that might write or misinterpret retained events. Verify that no old
   process remains through the deployment inventory and orchestration state;
   do not overlap old and new API fleets. Keep the Git service singleton; if
   replaced, stop it before starting its successor on retained storage.
3. With old writers excluded, run the matching migration from `gitstore-api/`
   using the authorized operator environment:

   ```bash
   go run ./cmd/server gitctl migrate
   ```

   Confirm its completion, migration history
   and the new discovery table before starting the compatible API fleet. Start
   only compatible controllers and watch/replay consumers, restoring their
   retained checkpoints. Do not allow old instances or uncoordinated writers
   to rejoin. Migration completion or a healthy endpoint alone does not
   establish writer capability.
4. Automatic Translation index discovery and repair does not run target-source
   coverage verification. Use `--audit-scope targets` only for bounded
   diagnosis or explicit repair, not as a rollout gate. A saved `Verified`
   phase covers a completed pass under its epoch only; old writers can bypass
   that epoch. Even a matching descriptor, epoch and vacancy observation do
   not make an absent target admissible. Positive target reads check the
   source against its fence, including the Product reproof exception below,
   but do not attest every writer or replica. Keep the rollout paused unless
   release evidence supports the complete writer set and its safety; do not
   infer this from a successful page, startup or admission. The API does not
   enforce the pause or verify the writer inventory.
5. Before reopening traffic, verify representative authorized positive target
   reads, Translation admission against existing targets, controller
   reconciliation, retained source identities and unchanged target content.
   A Translation targeting an absent object remains unavailable, including
   when that push also creates the target; admit the target separately first.
   Resolve persistent conflicts, missing birth authority or malformed proof
   rather than bypassing them. Record artifact identities, excluded roles,
   migration result and per-UID observations as deployment evidence.

The optional descriptor pin checks only the local binary against its configured
digest; it neither discovers old writers nor certifies fleet compatibility.
Target absence checks saved coverage, a serialized vacancy observation and
the epoch again, but still fails closed because that epoch detects participating
writers only. It cannot reveal writes by older replicas that bypass the
mutation clock. A saved `Verified` phase therefore does not make absence
available. Positive target reads verify their individual observed proof,
including resource-version equality with the fence or the Product material
reproof below. This does not attest the fleet. Automatic target-source coverage
verification is disabled; the target audit command is not a substitute for
writer exclusion.
Admission remains enabled and is not a fleet-wide writer gate. Monitor the
`Translation projection maintenance unavailable` API warning and use the
diagnostic procedure below when progress stalls. Recheck evidence after a
conflict or invalidating write made through the participating protocol; do not
treat normal retries as proof of completion. The target audit preview reports
persisted progress and local descriptor/epoch comparisons at inspection time.
It is not a fresh full audit, a validated fleet certificate or a replacement
for the consuming read's checks.

This procedure specifies the required operational boundary, not a claim that
mixed-version, interrupted migration, retained-data recovery or deployed
fault scenarios have passed production qualification. If the release lacks
the necessary evidence, keep the rollout paused and escalate.
See [datastore and watches](../architecture/README.md#translation-recovery-boundary)
for the enforcement boundary.

## Product status-only version mismatch

A status-only Product update advances the source `resourceVersion` without
advancing its Translation target fence. A positive read can still succeed:
it recomputes the digest from the authoritative Product spec and body and
requires it to match the source identity and stable fence. The source must be
active, have the same Namespace lifetime, write token, creation time and all
other evidence as the fence, and have a strictly greater numeric resource
version. The fence must remain unchanged across the read. The returned
evidence carries the newer version; the read does not update the stored fence.
Manual target recovery also uses this positive read for an existing stable
fence. This exception is Product-only; other target kinds still require equal
source and fence versions.

The bounded target coverage audit does not compare source and fence versions,
so `Verified` does not prove that a positive read will succeed. It checks
observed source material against its stored digest; older verification-policy
results must be rechecked. This does not detect a bypassing writer after the
check. Changed
material, malformed or regressing versions, inconsistent identity or metadata,
inactive targets and pending or changed fences fail closed. If the read remains
unavailable, record the Namespace UID, Product UID, target reference, observed
source and fence versions when available, failure response and audit result.
Investigate and escalate persistent failures; keep a rollout paused if they
block acceptance. Do not edit Product status or fence data, write directly to
the datastore, weaken checks, or treat `Verified` as resolution.

## Interpreting status

Retain the source and stored observation while investigating authorization,
proof and controller progress.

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
Automatic bounded source-index and target lookup-index maintenance is distinct
from target-source coverage verification; the latter is not automatically run.

Follow [projection audit and repair](scylla-projection-repair.md#bounded-translation-maintenance)
for Scylla safety precautions and run the [audit preview](#incident-quick-start)
first. Both scopes accept page sizes from 1 to 256 and a positive deadline.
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

Native ProductVariant target scans reject missing or zero Namespace UIDs even
when the row carries another namespace name, and reject the current Namespace
UID under a different name. Valid other-UID rows are serially rechecked and
excluded from current coverage without deleting authority. Investigate rejected
ownership against retained authority; do not relabel or delete rows to force a
successful audit.

An index traversal ending in Scanned is not a consistency certificate. Target
Verified records a completed target-source pass under its coverage epoch, not
permanent coverage or participation by every deployed writer. Pending material
remains unavailable. Even after a manually confirmed target audit, the API
fails closed for missing-target absence checks; a saved successful result does
not replace individual positive proof checks or attest older API replicas.
Check current audit/proof results and normal reads after repair; do not treat
the result as rollout approval.

## Rollback and preservation

Translation admission remains enabled; there is no switch to disable it.
If recovery or rollout fails, keep authoring and callbacks quiesced at the
deployment boundary and preserve the additive schema. A prior API may reject
the migration ledger with `database is ahead`; a migration-compatible binary is
not necessarily a coordination-compatible writer. Do not restart old writers
alongside the new fleet. Use a compatible build and fix forward; escalate if
its safety cannot be established.

If accepted Translation data exists, do not roll readers or replay consumers
back to a build that rejects or skips the kind. Quiescing new authoring does
not make an incapable reader safe.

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
Translation targets them by key rather than by position. A Translation that
references an absent target is unavailable at admission, even when the same
push creates that target. Admit the target first, then submit the Translation
in a later push after positive target proof is available. Variant content
changes, termination, removal and replacement withdraw stale resolution and
queue bounded recovery work for the Translation controller. Status-only
variant changes do not invalidate a Translation that pins content rather than
an explicit resource version.
