# GitStore chaos profiles

Pumba provides repository-standard fault injection for Docker/Podman-based
capacity environments. The wrapper is deliberately opt-in and narrowly scoped:

```bash
make chaos CHAOS_PROFILE=api-restart \
  CHAOS_TARGET=gitstore-capacity-api-a \
  CHAOS_CONFIRM=1
```

Only an explicit existing container beginning with `gitstore-` may be targeted.
Every run records metadata, logs, and before/after container inspection under
`.gitstore/chaos/`. Profiles must describe one bounded fault and its expected
recovery; the capacity verifier—not Pumba—decides whether service correctness
and the recovery objective passed.

For an identity-service restart, select one existing Kratos container and
explicitly match its ownership label:

```bash
make chaos CHAOS_PROFILE=identity-restart \
  CHAOS_TARGET=gitstore-oidc-kratos \
  CHAOS_OWNER=your-owned-compose-project CHAOS_CONFIRM=1
```

The default ownership label is `com.docker.compose.project`. An owned integration
fixture may select `CHAOS_OWNERSHIP_LABEL=dev.gitstore.test_owner` and its private
owner value instead. Unowned, stopped, paused or non-identity targets are
rejected. The wrapper preserves the container/storage, rechecks its immutable
ID and ownership before restoration, and records whether the process is running
and unpaused after injection. A failed injector still fails the run even when
the process is restored.

`restored` is a process receipt, not an authentication pass. Run under the
bounded identity capacity workload; its verifier must establish existing-profile
authentication recovery on both APIs within 30 seconds of dependency readiness,
while keeping shared identity storage and the one Git process unchanged.
Missed workload mirror events may remain discarded indefinitely; no orphan
repair or replay guarantee is part of this fault.

## Owned resource fault windows

Select either `CHAOS_RBAC=1` or `CHAOS_TRANSLATION=1` with `api-restart`,
`controller-restart` or `journal-interruption`; the selectors cannot be combined.
The target must match its role and ownership label,
already be running and unpaused, and have a process epoch. Declare Unix
milliseconds in `CHAOS_WINDOW_START_MILLIS` and `CHAOS_WINDOW_END_MILLIS`;
the current time must be inside that window, which cannot exceed 30 seconds.
The injector is bounded to 20 seconds and reserves restoration time.

Controller restart additionally requires `CHAOS_PEER_TARGET` naming a distinct
owned running controller. Both must have non-overlapping writable checkpoint
mounts at `/var/lib/gitstore/checkpoints`, or the explicit
`CHAOS_CHECKPOINT_DESTINATION`. Both target and peer checkpoint mounts must
remain unchanged. Sanitized before/after captures retain their checkpoint
source, volume, destination and verified writable state, separately from
process epochs. The peer's identity and epoch must also remain unchanged.
These profiles never target or overlap singleton Git replacement.

Translation API restart also requires `CHAOS_PEER_TARGET` naming a distinct
owned running API replica whose identity and process epoch remain unchanged.
Translation uses the same bounded injector and restoration implementation as
RBAC; its physical fault receipts are labeled `domain: "translation"` and
`kind: "physical"`. This selector does not itself run a Translation workload or
certify accepted-source replay.

To generate the owned pending-intent fixture consumed by the offline oracle,
use the existing `chaos` dispatch in generator mode. This mode does not run
Pumba or claim a recovery result; it invokes the real Scylla Product mutation
path with the `reserve-product-authority/before` interruption and writes
`product-pending-intents.json` under the selected run directory. Keep Product
recovery workers stopped while generating so the pending claims cannot be
reconciled before the oracle starts.

The input `CHAOS_PRODUCT_KEYSPACE_RECEIPT` must be a private (`0600`) JSON file
using `t027.owned-keyspace/v1`, binding the explicit keyspace, owner,
ownership label and live Scylla container ID/name. The namespace must already
exist in that keyspace; generation does not migrate, seed, or clean up data.
Pass an explicit Scylla address and Namespace UID—there is no default database
endpoint:

```bash
make chaos CHAOS_PROFILE=journal-interruption \
  CHAOS_TARGET=gitstore-owned-scylla \
  CHAOS_PRODUCT=1 CHAOS_PRODUCT_PENDING_INTENT_GENERATOR=1 \
  CHAOS_PRODUCT_KEYSPACE=gitstore_t027_owned \
  CHAOS_PRODUCT_KEYSPACE_RECEIPT=/secure/owned-keyspace.json \
  CHAOS_PRODUCT_NAMESPACE_UID=<namespace-uid> \
  CHAOS_PRODUCT_SCYLLA_ADDR=<owned-scylla-address> \
  CHAOS_OWNER=your-owned-compose-project CHAOS_CONFIRM=1
```

The generated `t027.pending-intents/v1` receipt contains exactly 1,000 verified
UID/operationID pairs plus Namespace, keyspace, fault point, timestamps and the
Scylla container receipt. Generation is bounded to four workers and five
minutes, rechecks every durable intent and read fence before writing, and
refuses an existing output path. Keep the receipt with the evidence bundle for
the recovery oracle. This generator mode is distinct from physical
`journal-interruption` below.

`CHAOS_PRODUCT=1` selects only `api-restart` or `journal-interruption`, with
the same ownership and bounded-window checks. API restart requires a distinct
unchanged owned API peer. Before any Product fault, provide
`CHAOS_PRODUCT_KEYSPACE`, `CHAOS_PRODUCT_NAMESPACE_UID` and
`CHAOS_PRODUCT_KEYSPACE_RECEIPT`. The receipt must be a regular, bounded
`t027.owned-keyspace/v1` file whose keyspace and owner match the selection and
whose `containerReceipt` identifies the owned Scylla container. The runner
inspects that container and verifies its owner label before injection; the
fault receipt records the keyspace and receipt digests. The same receipt gates
the pending-intent generator, which independently emits the exact 1,000
UID/operation pairs.
The shared journal-source interruption affects all consumers. These physical
receipts do not prove recovery, CDC replay, Namespace fencing, or the
five-minute objective. Product, Translation and RBAC selectors cannot be
combined.

`journal-interruption` pauses a journal-source container for six seconds by
default. `CHAOS_DURATION=2500ms` selects a below-five-second interruption;
durations cannot exceed 20 seconds or exhaust the declared restoration window.
This is a shared-source outage affecting every consumer, not selective
receiver packet loss or cursor-loss/resync proof.

The wrapper targets immutable container IDs, observes pause state or a changed
restart epoch, and attempts owned-only restoration on injector failure, timeout,
SIGINT or SIGTERM. Run directories cannot overwrite prior evidence. Receipts
separate partial observed faults, successful injection, process restoration and
confirmed windows; `domainRecoveryVerified` remains false. The active workload
oracle must independently establish correct decisions, bounded freshness and
recovery on every affected API. These lifecycle receipts are not sustained
capacity acceptance.

Lifecycle faults are enabled first. Network and resource faults require a new
reviewed profile, a proven rollback on Docker Desktop and Linux, and a verifier
that distinguishes intended unavailability from data loss or split brain.

## Product recovery fault attestations

`verify_product_faults.py <attestation.json> [runner-evidence-directory]` checks
one Product attestation offline. All output is explicitly `consistency-only`
with `deployedProof: false`; input claiming deployed proof is rejected. Phase
faults are caller declarations, not observed faults. For `physical-receipt`,
provide the run directory created by `CHAOS_PRODUCT=1`, not an inline receipt.
The runner writes `physical-action-receipt.json` for a confirmed action, binding
its owner, keyspace, namespace, target IDs, times and SHA-256 digests of the
captured metadata, container states, keyspace receipt and injector log. The
validator checks those files and their consistency with the attestation, action
window, process epochs and ownership labels.

These hashes detect accidental changes and incomplete bundles; they are not
signatures. Anyone able to fabricate a whole bundle can recompute them, so the
offline verifier cannot authenticate runner execution, ownership or deployed
behavior, even when the bundle is internally consistent. Preserve the runner
output via an independently trusted custody process; never treat an offline pass
as physical-fault, recovery or production qualification. The validator also
checks 1,000 distinct nonempty intent IDs, bounded pages and retries, the
five-minute objective, two replicas and case-specific declared safety facts.
Run `python3 -m unittest test_verify_product_faults` from `tests/chaos/`.
