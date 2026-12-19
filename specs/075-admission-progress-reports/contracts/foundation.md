# AdmissionReport foundation delivery

This is the first implementation boundary for #501. The complete feature contracts
remain the target; fields and operations outside this slice are not shipped promises.

## Included

- Datastore-only `admission.gitstore.dev/v1beta1` / `AdmissionReport` with canonical resource
  metadata, service ownership, immutable execution/attempt/repository/namespace
  incarnation and producer/input correlation. No public `mutationId`.
- Deterministic attempt identity, idempotent identical creation, contradictory
  identity rejection and resource-version CAS. States are queued, in progress and
  completed; completed outcomes are immutable. Persistence records producer facts,
  not proof that admission effects happened.
- Bounded report summaries, finite terminal retention and expiry-aware reads.
  Development memdb provides in-process parity; production Scylla uses conditional
  writes at the report authority. No process-local production coordination.
- Query-first storage is mechanism-neutral. The point-read foundation needs one
  report authority and no list projections. Evaluate indexes, materialized views
  and explicit query tables against actual later access patterns; the full
  feature's proposed table families are not a mandatory implementation blueprint.
- Authorized Admin point reads, including generic node access, through the
  existing pluggable authorization provider. Require report read and current
  source repository disclosure; reject repository/namespace incarnation drift.
  Report resources cannot be authored through Git or arbitrary public mutations.
- Focused failing contract tests before implementation; full default
  `make pr-ready`; production backend evidence and limitations recorded accurately.

## Deferred

No producer activation, accepted-work queue, source ingestion, target effect
receipts, recoverable execution, list indexes, watch/CDC source, nonempty diagnostic
snapshots, streaming, reruns, SARIF, Git notes or readiness waits. Until diagnostics
are implemented, the foundation must reject nonzero diagnostic counts rather than
silently return empty findings. Diagnostic connections remain values, never Nodes.

The source handoff in #139/#602 is required before claiming recoverable committed
work, but does not block storing and reading a report fixture. Future activation
must prove acceptance/effect/report ordering and version compatibility. Reports
must never be treated as an execution queue or reconstructed effect receipts.

ADRs 0015 and 0018 remain Proposed: this slice does not implement their core
lifecycle/ownership decisions. Development-provider replica exemptions do not
remove shared-code authorization or in-process concurrency tests. Full deployed
replica, load and recovery qualification remains separate from PR readiness.
