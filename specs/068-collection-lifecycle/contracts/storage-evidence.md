# Contract: Membership Storage Evidence Gate

## Candidates

Compare on the same acknowledged dataset, topology, workload, and correctness
verifier:

1. Live selector scan baseline (comparison only, not the production end state
   unless it meets every bounded-evaluation and pinned-traversal requirement).
2. Inverted/secondary label indexing.
3. Controller-maintained membership projection.
4. External search.

## Required evidence

Record correctness and latency/freshness for positive, negative, and mixed
selectors; per-namespace Products/Collections; matches per Collection; hot
labels; Product mutation rate; affected Collections per mutation; read/count
frequency; write amplification; storage, tombstones, repair/backfill cost,
resource use, and boundedness. Include p50/p95/p99/max cardinality and
independently verified membership/counts. Keep offered, accepted, rejected,
late, and retried operations distinct.

No production storage mechanism is selected until comparable evidence and
disqualification reasons are reviewed and documented. Diagnostic prototypes
must not be mistaken for production qualification or expose unbounded
in-memory recovery.

## Migration and recovery handoff

For Scylla changes, specify the exact tested build/configuration, retained-data
conversion or explicitly approved fresh-keyspace activation, coverage and
correctness verification, interruption recovery, and fix-forward procedure.
Never silently edit applied migration history or reset retained data. Require
bounded durable automatic startup/resume, detected-drift, and recurring
convergence; operator audit/repair is not normal operation.
