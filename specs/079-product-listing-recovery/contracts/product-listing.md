# Product Listing and Identity Contract

## Scope

This contract preserves the existing namespace-scoped Product GraphQL surface while changing the Scylla storage authority. The datastore no longer supports datastore-wide Product listing. It does not add a prior-alpha read path or a mixed-writer compatibility window.

## Namespace Identity

- Every active Product is stored with the immutable UID of its Namespace incarnation.
- Namespace-name resolution happens before Product lookup/listing and yields the current Namespace UID.
- A name reused after Namespace deletion resolves to a new UID; old Product rows, claims, cursors, and watches are never interpreted as belonging to it.
- The target alpha contract uses the single unversioned `gitstore` schema baseline. Existing Product data must not be silently deleted or rewritten.

## List and Pagination

- The list returns active Products for exactly one Namespace UID, ordered by descending creation timestamp and descending Product UID as the deterministic tie-breaker.
- Datastore Product listing requires a nonempty Namespace name, even when a Namespace UID is supplied; an empty name returns `ErrInvalidArgument`. This does not change listing contracts for other resource types.
- Forward and backward pagination retain the current public page shape and established limits. The opaque signed cursor binds Namespace UID, schema generation, and bounded per-shard positions, but not direction. The same edge cursor can be used as either `After` or `Before`.
- The implementation reads authoritative Product rows directly; no separate Product list projection or routine list-repair operation exists.
- Deletion removes a Product from active listing only after its authoritative conditional mutation is committed.
- A cursor from a deleted/recreated Namespace is not accepted for the new Namespace incarnation.
- If namespace identity, authority state, or required recovery evidence is uncertain, the API returns an explicit retryable unavailable/incomplete or invalid-cursor result. It MUST NOT return a success-shaped partial list.

## Mutation and Claim Semantics

- Product name and UID claims enforce uniqueness and are durable authority.
- Create, update, status update, delete, parent-status, translation, and recovery writes use conditional Product authority mutations guarded by the same Namespace-UID/shard lifecycle state.
- Multi-table effects have a durable operation ID and persisted intent before the first claim/authority side effect. Retries are idempotent and fenced by resource version, claim generation, and operation token.
- Name and UID lookup results are validated against the authoritative Product row. Missing or stale claims are repaired only by a matching durable intent; scans do not create authority.
- A conflict between authoritative claim and Product state fails closed and remains observable.
- Translation target metadata validates the Namespace UID and canonical Product
  row, rather than treating the name-keyed Product projection as authority.
  Parent relation maintenance delegates pending Product work to the durable
  Product intent recovery before classifying the canonical row or retirement
  receipt. It cannot settle a relation from a stale Product projection.
- Translation bindings and ProductVariant parent relations retain the
  Namespace UID. Namespace retirement excludes in-flight dependent writes;
  after name reuse, old-UID work cannot attach to or mutate the new lifetime.

## List/Watch Bootstrap

- Product CDC is sourced from the authoritative ordered Product table with the full before/after image required by the existing durable watch journal.
- Bootstrap captures a journal cursor before listing, enumerates all pages for the same Namespace UID, and replays events after that cursor.
- If the watch cursor expires or readiness is incomplete, the existing list/watch runner performs a bounded relist/retry. It does not continue from an unproven partial snapshot.

## Activation

- The alpha schema has one unversioned `gitstore` baseline; no `gitstore_v1`, `gitstore_v2`, or `gitstore_v3` generations or prior-alpha compatibility window are supported. Explicit keyspace overrides do not establish schema compatibility.
- The grouped effective schema baseline includes Product authority in `005_product.cql`, not a future incremental `023` migration. Startup completes applied-checksum preflight before applying pending migrations and rejects incompatible migration history before schema writes. Focused native Scylla 3.0.8 tests verified rejection without changes to the schema inventory or migration ledger; deployed qualification remains separate.
- Startup automatically records the current protocol marker after migration-history and Product-schema validation. The marker is not data-readiness proof; Product reads and mutations remain fail-closed until identity, coverage, and freshness proofs are established.
- Existing rows stay in place during activation. Do not delete, copy, or rewrite them to bypass a readiness failure. No operator-selected retained-keyspace setting or routine keyspace switch is required.

### Product Translation clock ownership

There is no supported prior-version keyspace window or copied prior-alpha row
format. The target baseline is unversioned `gitstore`; startup records the
current protocol marker automatically after schema validation. The marker
cannot fence a binary that ignores it.

The intended invariant is that an unowned Product Translation clock cannot
arise from supported writes: every Product clock reservation requires a
previously persisted Product mutation intent and a frozen clock grant.
Reservation validation requires the intent's operation ID in the source
mutation or the parent lifecycle operation; status-only mutations do not
reserve this clock. Recovery fences the frozen clock and Namespace-UID/shard
authority before settling the matching intent. A crash or delayed supported
writer therefore retains durable operation identity; it cannot turn that owner
into an unowned operation. This invariant is not established by the current
incomplete activation and recovery implementation.

An unowned Product clock found in the active keyspace is incompatible or
corrupt state, not evidence that a grant is safe to adopt. Clock recovery
returns unavailable without revoking or releasing that owner; an owner without
an operation ID cannot preserve Translation audit coverage. Recovery must not
infer ownership from a name, timestamp, current Namespace, or projection.
Restoring service in this exceptional integrity case requires excluding the
unsupported writer and an explicit data-integrity decision; no rolling
mixed-version, automatic clock adoption, or downgrade is promised.
