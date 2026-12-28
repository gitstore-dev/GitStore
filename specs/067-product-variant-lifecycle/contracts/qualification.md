# Verification, Bounds and Deferred Qualification

**Status**: Native storage capability evidence is recorded below. Full feature
implementation, capacity, replica fault recovery and chaos are not qualified.

## Initial storage capability evidence

On 2026-11-23, `TestProductVariantStorageCapabilities` passed against an isolated
single-node ScyllaDB `2026.1.15-0.20261012.e56847478575`, image digest
`sha256:e15660595e31d7391ad62930096f837010a68512bf238140b74b113b187191fb`.
The fixture used one CPU, a 1.5-GiB container limit, `--memory=1G`,
`--reserve-memory=128M`, developer/overprovisioned mode, tablet-enabled test
keyspace and RF=1. These are fixture settings, not production recommendations
or a fixed supported server version.

Executed selector, from `gitstore-api` with an explicitly test-owned endpoint:

```sh
GITSTORE_TEST_SCYLLA_ADDR=<owned-host:port> go test -tags scylla \
  ./internal/datastore/scylla \
  -run '^TestProductVariantStorageCapabilities$' -count=1 -v
```

Verified: four synchronous thin views on resource-sized base authority,
backfill from pre-existing rows, positive build status, version/write-fence
conditional updates, old/new membership and removal visibility, and bounded
keyset pages. This is a native capability check, not just compilation.
The build-metadata probe uses `ONE` because `system_distributed` retains its
own RF=3 in this single-node fixture; authority/CAS uses QUORUM/SERIAL. Production
coverage must verify every expected participant, not extrapolate this fixture.

The server warned about RF-rack-valid topology constraints with tablet views.
Startup, automatic rebuild and any topology change must account for them.
No multi-node outage, corrupted-view rebuild, retained-data conversion,
five-million-row run, performance threshold or complete feature behavior was
tested. Q-067 remains DEFERRED / NOT RUN. T003 approved implementation of the
hybrid layout and retained-data conversion, not execution against an arbitrary
retained deployment or bypassing the required conversion/recovery tests.

## Work and storage budgets

Initial configurable operating budgets below are ceilings, not measured
allocation/throughput. Raising them requires compatibility/profile review and
requalification of affected paths; lowering below required workload capacity
does not lower the specification's acceptance thresholds.

| Boundary | Initial bound and overload behavior |
| --- | --- |
| List/relationship page | <=250 items; 64 fixed relation shards; <=250 hydrations plus fixed lookahead |
| Current parent checks | <=1 lookup/item, shared for an already Product-scoped page; no aggregate scans |
| Admission static work | Profile table in [pricing-validation.md](pricing-validation.md); 8 compile workers/32 waiting candidates |
| Inline options | <=32 axes/Product; <=256 choices/axis and <=4,096 total; <=32 selections/Variant; key/title limits in [product-options.md](product-options.md) |
| API datastore/claim work | <=32 concurrent operations/process; <=4 immediate CAS attempts, then explicit conflict/retry |
| API operation time | 5 s ordinary operation deadline; 10 s admission recovery turn; dependency timeout <=2 s |
| Controller reconcile | 16 workers/replica; <=4 simultaneous fan-out turns; <=250 entries/turn |
| Pricing validation sweep | Same worker pool; <=4 sweep turns within the shared fan-out-turn budget, <=250 metadata entries/turn; resume durable cursor/work on startup, next pass 60 s after completion |
| Durable pending work | 1,000,000 distinct pending keys/replica; 128 GiB checkpoint/work disk budget |
| In-memory dispatch | <=1,024 keys and <=256 MiB projection/cache budget/replica; no full-list retention |
| Process memory qualification | Controller RSS <=1 GiB/replica; API feature-attributable growth <=512 MiB/process over warmed unchanged baseline |
| Intent and retries | <=64 KiB/intent; durable backoff 100 ms through 30 s; transient intent recovery retains work without expiry-based unlock |
| Permanent failure handling | Quarantine after 10 consecutive non-transient failures; durable retry state and operator remedy, never discard accepted work |
| Maintenance | <=250 rows/turn, <=10 s/turn, opaque server-validated cursor and current coverage epoch |

When dispatch/disk/high-water bounds are approached, stop accepting additional
unrecoverable authoring before ref advancement and pause journal intake without
acknowledging unpersisted work. Accepted work stays durable; overload cannot
drop it or advance checkpoints past unrecorded dependencies. Queue/disk ceilings
must still allow the declared production workload/recovery gate; if not, tune
and remeasure rather than silently weaken the gate. Durable wait/retry timing
must satisfy the specification's 60-second recovery bounds under restored load.

## Test-first implementation gates

| Area | Focused evidence |
| --- | --- |
| Engine | Every lifecycle/SKU transition; denied/unevaluable/no-op; independent non-variant definition |
| Keyed inline structure | Both Product/Variant schema families; authored `Choice`/GraphQL `CHOICE` parser/projection/mutation roundtrips and non-enum preservation per #549; exact key uniqueness/membership, bounds, label/reorder invariance, key removal/restoration, deferred parent, keyed Translation titles, old shapes/paths and unsupported sources/types rejected |
| Authoring | Git/Admin equivalence and omitted managed/min defaults, provenance, same-candidate order, invalid CEL/pricing, outage versus absence, source-accepted/projection-incomplete |
| Claims and guards | Two API actors, first assignment, complete combinations, parent option/delete versus attachment/status, late worker and timeout at every persistence boundary |
| Finalization | Visible termination, foreign finalizers, uncertain blockers, repeat completion, UID replacement and delayed claim release |
| Reads/observation | Fixed lookup bounds independent of family size; fail-closed parent/profile; malformed prices; bootstrap/replay/bookmark/expiry/revocation; Admin/Storefront isolation |
| Translation | Content/status changes, termination/removal/replacement, material/version pins, interrupted invalidation/coverage repair |
| Dependency-late admission | Variant admission/update/deletion with no Product head; durable unresolved discovery; Product creation before/after watch startup; Translation before variant before Product; no resubmission or blanket transitive Ready requirement |
| Pricing revalidation | Profile-only changes on untouched/unready variants; metadata-only discovery despite malformed prices; queue-before-cursor crash boundaries, replacement/duplicate sweep, lost response/CAS retry, explicit failed conditions and no-op suppression |
| Deployment/recovery | Coordinated initial activation; retained-state recovery, duplicate claims, missing UID proof, invalid money, outdated profiles and interrupted maintenance; incompatible development binaries stopped, fix-forward rather than downgrade |
| Automatic derived-state recovery | Zero routine operator commands for startup/resume, detected drift and missed-event recurring verification; missing/stale/dangling/duplicate entries, interruption and concurrent writers; persisted bounded work rather than catalogue-sized RAM, no guessed claim/authority repair |
| Providers | Readers/authors/status/purge in two namespaces/repositories, supported provider configurations and revoked/expired identities |

Write tests first and show the expected failure, then implement the narrow
behavior. Extend existing suites/fixtures before adding test infrastructure.
`make test TARGET=datastore` covers backend-neutral contracts without external
Scylla; opt-in tagged Scylla tests use a test-owned keyspace. Full default
`make pr-ready` remains mandatory before implementation PR readiness.
Local actors, injected lost responses and memdb do not certify live deployed
replacement, network faults or production persistence.

## Implementation test evidence (2026-12-02)

These are executed results from a single-node fixture, not production
qualification. Compilation and execution are reported separately.

- **Database**: ScyllaDB `2026.1.15-0.20261012.e56847478575`, one node,
  `--smp=1 --memory=1G`, a 1 CPU / 1.5 GiB container, replication factor 1,
  addressed with `GITSTORE_TEST_SCYLLA_ADDR=127.0.0.1:19042`.
- **Default suite**: the full default `make pr-ready` (lint, build, tests, license
  and credential checks) passes on the branch.
- **Datastore contracts**: `tests/contract/datastore` passes on memdb and on the
  fixture, including first-SKU races, parent resolution, combination claims,
  owner binding, completion refusals and that fence-only writes publish no watch
  event.
- **Native ProductVariant run** (`go test -tags scylla ./internal/datastore/scylla/ -run ProductVariant -v`):
  249 tests passed and 5 failed. `TestProductVariantNativeRetainedNamespaceCreatePublication`
  passed when run alone (load sensitive). The other four fail identically on the
  commit before the Scylla lifecycle work (`9cd71e1e`) and are not caused by it:
  `TestProductVariantNativeProjectionUIDCorrespondence`,
  `TestProductVariantNativeNamespaceInitialSourceRecovery`,
  `TestProductVariantNativeNamespaceOwnerPermissionCopyExclusion` and
  `TestProductVariantNativeRetainedSourceCopy`. They exercise the unfinished
  retained-copy storage cutover.
- **Live stack**: 22 `TestProductVariant_*` integration tests pass against
  `make dev` on memdb. No deployed, two-API, Scylla-backed or fault run was
  performed.

Q-067 remains NOT RUN; none of the above certifies it.

## Production gate Q-067 (DEFERRED / NOT RUN)

**Owner**: Core-service maintainers. Tracked by #617; track implementation
follow-ups from this ledger before closeout; attach private current-run evidence rather than
inventing an issue number or a historical pass.

Reuse `make capacity TARGET=repository PROFILE=lifecycle
MODE=<diagnostic|alpha|production>` and existing chaos profiles. Extend driver
and independent oracle to measure actual variant/parent/SKU/pricing work,
not only repository liveness. Retain existing command selector families.
Use only explicitly owned resources/processes/volumes/keyspaces; one active
Git process with retained storage and non-overlapping replacement.

Required production dataset is 5,000,000 Products and 5,000,000 variants,
including a 10,000-variant family. Two serving APIs/two controllers, 1,000
observers, 32 author clients, 5 pushes/s (up to 10 documents/push) and 10
mutations/s for the full 60 minutes. Include SKU absence/assignment/conflict,
parent changes, static pricing work, rejection and deletion. Documents in this
workload are <=8 KiB. Follow with five minutes at 2x offered load.

Pass only when PR-004 latency/convergence, PR-005 replay/error-rate, memory/
disk/work budgets and <=60-second restored-service/backlog recovery all pass.
Use UID/revision/claim/condition/watch-domain assertions, including #467 and
zero silently substituted prices; command success alone is not evidence.
Measure the full offered window and distinguish expected rejection,
backpressure, unexpected failure, setup work and recovery.

Deployed exercises include API/controller replacement with a live peer,
independent checkpoint mounts, interrupted observation and fan-out, pending
SKU claims, finalization, dependency outages and documented initial
deployment/fix-forward recovery against populated storage. No prior-release
upgrade or downgrade baseline is assumed; any future claimed mixed-version
upgrade path needs separate qualification. Scylla topology/source/config,
dataset counts, workload and receipts must be attributable to the tested
release. Diagnostic/alpha or smaller runs never certify this production gate.

Storage qualification must also record each access pattern's chosen index/view/
table mechanism, actual tested database build/configuration, physical bounds,
peak maintenance memory/disk and detection/convergence objectives. Do not treat
ScyllaDB's incidental development version as immutable or infer a performance
win from a table layout. Coordinate cross-resource re-baseline evidence with
#605 and retained-data maintenance acceptance from #545.

## Observability and handoffs

Use shared observability SDK instruments for phase latency/outcomes, guard/CAS
conflicts, pending/retry/quarantine/oldest-work age, parent/profile invalidation,
claim repair, invalid pricing reads, watch recovery and backpressure. Fixed
attributes: service/kind/operation/outcome/reason/profile; never UID, SKU,
expression, token or namespace-as-unbounded-metric-label. Protected logs/traces
carry bounded resource/revision/correlation diagnostics without credentials.

DF-067-PRICING is owned by catalog/pricing maintainers and tracked by #616: separately review the
runtime contract AND implementation. DF-067-GATES is owned by catalog/extension
maintainers and remains tracked by #500. DF-067-OPTIONS remains with #492.
Follow-ups are assigned and linked: #616 (pricing), #617 (Q-067), #618 (controller work budgets), #500
(SKU gates), #492 (options) and #605 (storage). Preserve NOT RUN
for deferred qualification. None of these requires implementing a pricing or
release runtime in this feature.
