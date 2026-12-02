# Admission report foundation

The Admin schema supports reading a datastore-only `AdmissionReport` by its
opaque Node ID through `admissionReport`, `node` and `nodes`. Reports use
`admission.gitstore.dev/v1beta1`, canonical metadata, immutable attempt/source correlation
and producer observations under `status.resolved`.

This foundation does not activate a report producer. Ordinary pushes and GraphQL
mutations keep their existing behavior and do not yet create durable reports.
The response's existing `extensions.admission` diagnostic collector is unchanged.
There is no public create/update API and no Git-authored report manifest.

```graphql
query InspectAdmissionReport($id: ID!) {
  admissionReport(id: $id) {
    id apiVersion kind
    metadata { name namespace uid resourceVersion generation owner { kind name } }
    spec {
      executionId batchId attempt phase
      repositoryRef { name namespace uid }
      producer { name version }
      target { origin ref commit previousCommit inputDigest scopeDigest }
    }
    status {
      resolved {
        state conclusion acceptedAt startedAt completedAt observedAt expiresAt
        summary counts { planned accepted noOp denied failed skipped unresolved }
      }
    }
  }
}
```

Reads require both `admissionReport.read` and current `repository.read` through
the configured authorization provider. IDs grant no access. Missing, expired,
terminating or replaced namespace/repository incarnations are unavailable.
Generic Node reads use the same authorized snapshot as the typed query. Storage
or authorization unavailability fails closed rather than returning clean results.

## Internal persistence contract

The optional `datastore.AdmissionReportCapable` exposes trusted producer storage.
Callers supply the real provisioned admission ServiceAccount name and UID; neither
Git author strings nor the initiating user are report ownership evidence. No
producer is connected to that interface yet.

An execution UUID and attempt ordinal (1–10) deterministically identify the report.
The full SHA-256 identity digest is retained alongside the compact UUID. Retrying
an identical initial create does not reset progress; conflicting immutable
correlation returns an identity conflict. Spec, ownership, creation time, planned
work and generation remain immutable. Mutable observations use resource-version
CAS. Queued and in-progress records have no conclusion; completed records are
immutable and require fully accounted work. A success cannot include denied,
failed, skipped or unresolved units. Persistence validates facts supplied by the
producer; it cannot prove that admission effects actually happened.

Each attempt has at most 5,000 units, a 4-KiB summary and a 32-KiB serialized
envelope. Terminal records expire 90 days after completion. Pending records have
no blind TTL. Scylla terminal cells use TTL and reads enforce the precise expiry;
the development memdb backend enforces expiry on reads and retains its in-memory
rows until the datastore closes. These are per-report bounds, not a fleet quota
or admission acceptance/backpressure system.

Scylla migration `016_admission_report.cql` adds one authoritative table keyed by
report UID with a summary row discriminator. Point lookups and conditional writes
need no list indexes, views or derived projections. Later access patterns must
evaluate those alternatives on their actual consistency and operational needs.
No watch source or CDC feed is advertised for reports in this delivery.

Deploy the forward migration before querying/writing reports with the new API.
The change is additive and no report producers are enabled during activation;
retained catalog data is preserved. An incompatible older API has no report query.
For initial-alpha activation, coordinate compatible API versions and fix forward
with the retained table; no destructive down migration is provided.

## Validation and remaining work

Use the existing command families:

```sh
make generate TARGET=all
make test TARGET=datastore
make test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_ADDR=127.0.0.1:19042
make pr-ready
```

The Scylla contracts create isolated test-owned keyspaces. Supply an explicitly
approved test endpoint. Development-only providers retain useful in-process CAS
and isolation tests without distributed-replica requirements. Production Scylla
uses conditional writes across independent sessions; sustained deployed
replica/load/recovery qualification remains a separate gate.

Execution acceptance and recovery, effect receipts, producer activation, discovery
lists, watch, diagnostic snapshots, reruns, exports, Git notes, streamed push
observation and controller-readiness waits remain future work. No diagnostic
snapshot fields are exposed or accepted by the typed storage interface yet.
Report persistence must never be treated as an accepted-work queue or effect proof.
