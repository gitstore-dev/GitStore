# Delivery tasks

Unchecked items are unimplemented; this is a design PR, not completion evidence.

## F1 — Report foundation (focused implementation PR)

- [ ] F1.1 Write failing immutable identity, bounds, lifecycle and CAS tests.
- [ ] F1.2 Implement backend-neutral report contracts and deterministic identity.
- [ ] F1.3 Add memdb parity and forward Scylla conditional-write storage; exercise concurrent create/update conflicts and expiry.
- [ ] F1.4 Add authorized Admin point and generic-node reads, with missing/denied/cross-scope/incarnation tests and no public report writes.
- [ ] F1.5 Generate contracts/actions, document supported behavior and exclusions, run focused checks and full default `make pr-ready`.
- [ ] F1.6 Assess ADR status, verify Git identity before pushing and open a focused PR linked to #501.

## F2 — Accepted execution (separate delivery)

- [ ] Integrate retained source handoff after #139/#602 and prove immutable input acceptance.
- [ ] Implement producer-owned guarded effects/receipts and recovery before producer activation.
- [ ] Implement bounded contributions, attempt recovery, retention and source/effect crash tests in supported providers.

## F3 — Discovery and diagnostics (separate delivery)

- [ ] Add bounded immutable diagnostic value pages and authorized disclosure.
- [ ] Add query-first lists, automatic derived-index convergence and summary-only journal/CDC integration.
- [ ] Correlate synchronous GraphQL admission, including clean success, without changing mutation outcomes.

## F4 — Observation and exports (separate deliveries)

- [ ] Implement signed typed Git streaming and default attached admission waits for ordinary, quiet and non-sideband clients.
- [ ] Prove disconnect ends observation while accepted work continues.
- [ ] Add bounded authorized reruns, SARIF and protected rebuildable notes using existing create/read actions.

## F5 — Production qualification (separate gate)

- [ ] Qualify affected production providers with concurrent API/controller replicas, supported activation windows, retained-state recovery and singleton Git replacement.
- [ ] Run declared healthy, overload, recovery and proxy workloads; record failures and deferred evidence without claiming production readiness.
- [ ] Assess ADR core decisions/index and close #501 only after implemented scope and corresponding evidence satisfy the full contract.
