# Private Repair Feed Liveness

**Status:** 🟢 Implemented. Tracks gitstore-dev/GitStore#692; part of #605, #684 and #685.  
**Scope:** how API replicas prove that the Scylla ProductVariant private repair CDC feed is live
before trusting coverage-dependent reads and readiness  
**Audience:** contributors working on `internal/repair` and the Scylla repair feed

> This is design provenance. Current behavior is summarized in
> [Private feed liveness](../architecture/datastore-resource-storage.md#private-feed-liveness).

## In one paragraph

Replicas prove feed liveness from the **durable CDC frontier**, not from lease state. The feed is
live only when every stream of the current generation has a saved cursor no older than
`now − repairFeedMaxLag` (30 seconds). A cursor value comes from the CDC data, not from when its
write committed. A delayed or revived write can therefore only make the feed look staler, which
removes the lease-resurrection hazard without changing the lease, the schema or the write path.

## Problem

`repair_checkpoints_by_family` leases are renewed with
`UPDATE … SET lease_expires=? IF fence=? AND lease_holder=? AND lease_expires=?`. The holder checks
its local clock before it sends the CAS, but the predicate has no decision-time clock guard. A
renewal delayed in the client, the network or a Paxos retry can commit after the old expiry and
before any takeover, and revive the lease at the **same fence** after its owner has failed.
`TestRepairFeedCrashAndDelayedRenewalStayNotReadyAcrossReplicas` reproduces this against native
Scylla.

A follower that checks holder, fence and a future expiry would then report a dead feed as live.
New authoritative changes would stop invalidating coverage, and coverage-dependent reads could
return a wrong absence. A valid lease is weak evidence even without resurrection: the renewal
goroutine can stay healthy while the consumer is hung.

## Options considered

| Option | Effect | Verdict |
|---|---|---|
| Fence bump on every renewal | A delayed renewal still applies if nothing changed in between | Does not fix follower checks on its own |
| Holder self-fencing past local expiry | Stops a stalled holder's own writes; followers still see a revived row | Writes are already CAS-fenced; adds no liveness proof |
| Server-side `USING TTL` on lease cells | Expired cells vanish, so a late CAS fails | Fixes resurrection but still equates a lease with liveness (misses a hung consumer); relies on replica-local TTL clocks inside LWT; schema and write change |
| **Durable frontier freshness** | Liveness comes from what the feed has consumed | **Chosen** |

## Design

### Inputs (all existing)

- `ProductVariant` record: source `repair-cdc` (generation, pending changes, catch-up state) and
  the inventory `repair-cdc/stream/<id>` for that generation.
- `repair-cdc:ProductVariant` record, written only by the lease holder through fenced
  `CheckpointStore.Save`. It holds the reader state (`repairCDCState`: epoch, start, generation)
  and one `repairCDCCursor` per stream. `SaveProgress` writes cursors after every completed query
  window, empty windows included (`repairCDCConsumer.Empty` → `MarkProgress(queriedEnd)`).

### Rule

`CheckFeedLiveness(ProductVariant)` returns `nil` only if all of these hold:

1. The root `repair-cdc` source has a generation, a non-empty stream inventory of at most
   `repairCDCMaxStreams`, and no pending changes.
2. The private reader state decodes and its generation equals the root generation.
3. `F` = the minimum cursor time across every inventoried stream. A missing cursor uses
   `max(state.Start, generation)`, the same rule as `GetProgress`.
4. `now − F ≤ repairFeedMaxLag` and `F ≤ now + repairFeedFutureTolerance` (5 seconds), the same clock-skew tolerance `SaveProgress` uses.

Otherwise it returns a wrapped `ErrFeedLivenessUnproven`. The check never reads the lease holder
or expiry. Other families are unaffected.

### Invariants that make the frontier evidence

- **Content-timestamped.** A cursor is the CDC TimeUUID of the completed window end. A late commit
  cannot make it fresher than the data it describes.
- **Fenced.** Only the current fence holder's `Save` applies. A replaced holder's writes are
  rejected, and a delayed write from the current holder carries an older value.
- **Monotone.** `SaveProgress` rejects backwards progress.
- **Effects before cursor.** `ApplyRepairChange` verifies the changed key inline before the window
  completes and the cursor advances. A change that verifies leaves coverage and the scan alone; a
  crash redelivers it because the cursor has not moved. A change that stays contended past a short
  window is recorded as pending, invalidates coverage and restarts the scan; the feed retries it
  every second and acknowledges it once the writer settles. A failed effect stops the reader,
  which invalidates coverage. Anything the key check cannot see, such as a stale artifact of a
  previous state, is caught by the next full verification (at most `MaxCoverageAge`).
- **Bookkeeping frames are not changes.** Frames that touch only the discovery buckets and the
  `write_fence`/`mutation_intent` columns, including the reserve and settle of an aborted write,
  carry no projection content and do not invalidate coverage. Any other column, an insert or a
  delete is still a change.

### Bounded staleness

Readiness means that every authoritative change older than `now − repairFeedMaxLag` has been seen.
A read can miss changes newer than that, which is inherent to an asynchronous feed. The 30-second
bound covers the lease TTL (10 seconds), the private reader's CDC confidence window (2 seconds)
and query window (5 seconds), stream batch rotation and clock skew. It is a fixed constant, not configuration. Native tests record the
observed lag to confirm it.

The rule assumes NTP-bounded skew between API replicas and Scylla coordinators. A replica whose
clock lags can accept a frontier stale by up to that skew; a replica whose clock leads fails closed.
ADR 0018 forbids clocks from authorizing writes. This rule uses the clock only to gate read
freshness, and every repair write keeps its fence and version CAS.

### The lease after this change

The lease is for exclusivity and avoiding duplicate work only (ADR 0018 §4). Resurrection then only
delays takeover by at most one TTL. `Renew` stays as it is, with its comment updated to say that
it does not prove liveness.

### Crash and takeover

1. The holder dies without releasing its lease. Its frontier stops advancing.
2. Within `repairFeedMaxLag` every replica reports not ready.
3. After lease expiry (or a revived expiry) a successor acquires a higher fence and resumes from
   the saved cursors. CDC retention is 14 days.
4. The successor records and applies the missed changes, the frontier becomes fresh, and readiness
   returns once coverage and catch-up also hold. No change is skipped.

A cursor beyond retention, a lost generation or a topology change is still a gap. It invalidates
coverage and requires fresh verification.

## Out of scope

- The ordinary ProductVariant mutation gate (`ErrProjectionNotReady`, #693) and view-repair
  proofs (#694) are unchanged.
- The watch journal `LeaseManager` is not changed here.

## Verification plan

- Unit tests (memory store) with the engine: fresh frontier → ready on two replicas; a stale
  stream, a generation mismatch, a pending change, or a missing cursor with an old start → blocked.
- Native Scylla tests. Empty-family startup and graceful shutdown do not count.
  - Delayed renewal: the reproduced resurrection still applies, both replicas stay not ready, and
    they become ready only after a successor advances real cursors.
  - Crash: the holder runs in a subprocess and is killed with SIGKILL after it is observed ready
    and has written a ProductVariant authority row. Both replicas must go not ready within the
    bound. A successor must take a higher fence, drain the change and restore readiness. The test
    records the observed maximum lag.
  - Takeover: of two live runners, the holder is cancelled, the standby acquires and the frontier
    keeps advancing.
- When implemented, update the fail-closed notes in `gitstore-api/AGENTS.md`,
  `.claude/rules/scylla-migrations.md` and the storage architecture doc.
