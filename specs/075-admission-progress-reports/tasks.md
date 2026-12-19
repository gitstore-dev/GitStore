# Delivery tasks

Unchecked items are unimplemented or explicitly await merge. This PR remains draft; merged delivery PRs
below establish only their scoped behavior, not completion of the initiative.

## F1 — Report foundation (focused implementation PR)

- [x] F1.1 Write failing immutable identity, bounds, lifecycle and CAS tests.
- [x] F1.2 Implement backend-neutral report contracts and deterministic identity.
- [x] F1.3 Add memdb parity and forward Scylla conditional-write storage; exercise concurrent create/update conflicts and expiry.
- [x] F1.4 Add authorized Admin point and generic-node reads, with missing/denied/cross-scope/incarnation tests and no public report writes.
- [x] F1.5 Generate contracts/actions, document supported behavior and exclusions, run focused checks and full default `make pr-ready`.
- [x] F1.6 Assess ADR status, verify Git identity before pushing and open a focused PR linked to #501.

Delivered in [#620](https://github.com/gitstore-dev/GitStore/pull/620).
[#621](https://github.com/gitstore-dev/GitStore/pull/621) consolidated the related
documentation. ADRs remain Proposed. The local full gate encountered the existing
Rust telemetry failure; merged-delivery CI passed. No accepted execution or
deployed production qualification is implied.

## F2 — Accepted execution (separate delivery)

- [ ] Integrate retained source handoff after #139/#602 and prove immutable input acceptance.
- [ ] Implement producer-owned guarded effects/receipts and recovery before producer activation.
- [ ] Implement bounded contributions, attempt recovery, retention and source/effect crash tests in supported providers.

## F3 — Discovery and diagnostics (separate delivery)

- [x] F3.1 Add bounded immutable terminal diagnostic value pages, omission accounting and authorized snapshot-pinned pagination — [#627](https://github.com/gitstore-dev/GitStore/pull/627), merged with CI passing. Legacy reports without a snapshot remain explicitly incomplete; producers are disabled.
- [x] F3.2 Extend canonical diagnostics with validated optional source regions across stored snapshots, GraphQL errors/extensions/value reads and native Git RPC/rendering. Preserve legacy bytes, omit invalid/unavailable locations and never infer coordinates from byte offsets; verify shared compatibility fixtures — [#628](https://github.com/gitstore-dev/GitStore/pull/628), merged with CI passing.
- [ ] F3.3 Add query-first lists and exact repository/revision discovery with bounded automatic derived-index convergence. Implemented in [#634](https://github.com/gitstore-dev/GitStore/pull/634), awaiting merge: bounded day/shard hints, shared exact-query capability, authenticated opaque cursors, authoritative hydration and resumable automatic source/index sweeps.
- [ ] F3.4 Add summary-only journal/CDC integration through the existing watch mechanism, including authorized replay and expiry. Implemented in [#634](https://github.com/gitstore-dev/GitStore/pull/634), awaiting merge: typed/generic journal watches, current disclosure, pinned historical summaries and guarded expiry intents/cleanup. Focused Scylla 2026.1 and in-process memdb tests passed; deployed qualification remains F5.
- [ ] F3.5 Correlate synchronous GraphQL admission, including clean success, without changing mutation outcomes. **Blocked on F2**: requires real accepted-execution/report identity, not fabricated collector IDs. Existing synchronous producers remain unactivated; a dormant collector method would not complete this task.

## F4 — Observation and exports (separate deliveries)

- [ ] Implement signed typed Git streaming and default attached admission waits for ordinary, quiet and non-sideband clients.
- [ ] Prove disconnect ends observation while accepted work continues.
- [ ] Add bounded authorized reruns using existing create authority and verified original-source/effect prerequisites.
- [x] F4.S1 Add a bounded single-report `AdmissionReport.sarif` read for one immutable terminal snapshot, with current disclosure checks, deterministic schema-valid output, byte/deadline/concurrency/query-cost limits and explicit unavailable states. Delivered in [#631](https://github.com/gitstore-dev/GitStore/pull/631), merged.
- [ ] F4.S2 Add the batch/idempotent SARIF export operation, ordered snapshot bindings, audit integration and expiring continuations using existing read authority. A single-report representation does not implement this operation.
- [ ] Add protected rebuildable notes with target-checked projection ordering and repository-wide safe-summary disclosure.

## F5 — Production qualification (separate gate)

- [ ] Qualify affected production providers with concurrent API/controller replicas, supported activation windows, retained-state recovery and singleton Git replacement.
- [ ] Run declared healthy, overload, recovery and proxy workloads; record failures and deferred evidence without claiming production readiness.
- [ ] Assess ADR core decisions/index and close #501 only after implemented scope and corresponding evidence satisfy the full contract.
