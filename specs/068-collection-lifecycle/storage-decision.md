# Membership Storage Evidence (T024)

Status: evidence recorded, **not reviewed**. No production storage mechanism is
selected here; T025 stays open until a human reviews this evidence
([contracts/storage-evidence.md](contracts/storage-evidence.md)).

## Workload identity

- Code: `main` at `2bc449ef` (#714) plus the controller `collection/status`
  grant and capacity-profile fixes of #716 (without the grant the controller is
  denied `updateCollectionStatus`, so the projection never converges).
- Topology: one Scylla 2026.1 node (`--smp=1 --developer-mode=1`, keyspace
  `gitstore`), one API, one controller-manager, one Git service, Compose-built
  images on a single Docker Desktop VM (15.6 GiB). Diagnostic evidence class: no
  replica, soak or capacity-qualification claim.
- Workload: `make capacity TARGET=collection PROFILE=lifecycle MODE=diagnostic`
  seeds N labelled Products and six Collections (positive, hot-label, negative,
  `NOT_IN`, mixed, empty-result) and compares all four candidates against
  counts the profile computes independently. Labels: `tier` (3 values), `region`
  on 90% of Products (the hot label), `lane` on every seventh, and a per-run
  `run` label that scopes every selector.
- Datasets: 24, 200 and 5,000 Products in one namespace. Both prototypes ran at
  200 and (the index) 5,000; Meilisearch was verified separately at 5,000
  because the run exposed a profile defect (see Limitations).
- No credentials or private runtime evidence are recorded here.

## Results

| Candidate | 5,000 Products, per selector | Correct |
| --- | --- | --- |
| Live selector scan (`Collection.products`, 100/page) | 58.6 s average, 123.8 s max for one full traversal | yes (6/6) |
| Controller projection (`status.resolved.memberCount`) | after a bulk seed: 201 s average, 351 s max to converge; after a single Product label change: 1.5-4.0 s, six flips | yes (6/6) |
| Inverted index prototype (in memory, `(key, value)` posting lists) | about 1 ms per selector; 0.56 s to load; 3.9 MB heap | yes (6/6) |
| External search (Meilisearch 1.12, `labels` filterable) | about 1 ms per selector; 1.3-2.0 s to load | yes (6/6, verified standalone) |

At 24 Products projection freshness was 1.7 s and live scan 35 ms.

Why the live scan is slow: `Collection.products` calls
`ListProductsByLabelSelector` for the whole namespace on every page, so one
100-item page costs a full evaluation and a traversal of P Products costs
about P/100 evaluations (quadratic). It also has no evaluation-pinned
continuation (T028) and no bounded-work limit. At 50,000 Products the same shape
projects to roughly 100 times the 5,000 Product figure per traversal, so it was
not run.

## Disqualifications and open questions

- **Live scan:** disqualified as the end state. Unbounded work per request,
  quadratic paging, and no pinned traversal.
- **Controller projection:** the only candidate measured here stores a count,
  not membership pages, so it does not by itself satisfy pinned traversal
  (US3). Per-mutation freshness is good, but the multi-minute bulk catch-up is
  unexplained: it mixes the controller's Product-cache catch-up (the manager
  gates publication while the snapshot is recovering) with the re-evaluation
  of every Collection in the namespace after each coalesced wave (O(collections
  x Products) of local disk reads). The review should separate the two before
  relying on the number.
- **Inverted index:** fast, but the prototype is in memory. A durable version is
  a derived per-label-pair table: one posting write per label per Product
  mutation (write amplification), a backfill path, and tombstones. That
  conflicts with the #605/#683 constraint of no new repair-dependent Scylla
  tables unless it is a controller-owned projection with automatic convergence;
  that cost was not measured.
- **External search:** fast and simple to query, but it is a second plane that
  must be kept consistent, must apply the caller's authorization to every
  result, and adds an operational dependency. Consistency lag and failure
  behaviour were not measured.

## Limitations

- Single node and single replica of every service; one 5,000-Product dataset,
  not the 50,000 originally planned. Seeding ran at about 10 Products/s and the
  live scan alone would not finish in a practical time at 50,000.
- The profile seeds then measures; it does not drive a sustained Product
  mutation rate, so write amplification, tombstones, storage growth,
  repair/backfill cost and resource use are not measured. p50/p95/p99 of
  cardinality per Collection are not recorded either (one dataset, six fixed
  selectors).
- Prototype candidates are diagnostic: no durability, no recovery, no
  authorization, and the index was loaded by the profile rather than fed by a
  change stream.
- Profile defects found and fixed while producing this evidence (#716): the
  controller grant above, selectors matching Products from earlier runs,
  Meilisearch task polling without sleeping, and the default `totalHits` cap of
  1,000 that turned every large result into a false mismatch.

## Decision

Not made. T025 (research/plan update, access patterns, derivation owner,
boundedness, authorization, automatic drift recovery, migration, fix-forward)
waits for review of the table above and of the unmeasured items.
