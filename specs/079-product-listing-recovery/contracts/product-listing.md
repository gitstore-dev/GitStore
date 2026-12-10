# Product Listing and Identity Contract

## Scope

This contract preserves the existing Product GraphQL and datastore surface while changing the Scylla storage authority. It does not add a prior-alpha read path or a mixed-writer compatibility window.

## Namespace Identity

- Every active Product is stored with the immutable UID of its Namespace incarnation.
- Namespace-name resolution happens before Product lookup/listing and yields the current Namespace UID.
- A name reused after Namespace deletion resolves to a new UID; old Product rows, claims, cursors, and watches are never interpreted as belonging to it.
- New binaries use only the fresh active keyspace. The prior keyspace remains unchanged and is available only through separate offline export tooling.

## List and Pagination

- The list returns active Products for exactly one Namespace UID, ordered by descending creation timestamp and descending Product UID as the deterministic tie-breaker.
- Forward and backward pagination retain the current public page shape and established limits. The opaque cursor binds Namespace UID, schema generation, direction, and bounded per-shard positions.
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

## List/Watch Bootstrap

- Product CDC is sourced from the authoritative ordered Product table with the full before/after image required by the existing durable watch journal.
- Bootstrap captures a journal cursor before listing, enumerates all pages for the same Namespace UID, and replays events after that cursor.
- If the watch cursor expires or readiness is incomplete, the existing list/watch runner performs a bounded relist/retry. It does not continue from an unproven partial snapshot.

## Activation

- The new alpha contract targets a fresh versioned keyspace (development default `gitstore_v2`). Existing `gitstore` remains untouched and excluded from active traffic.
- Activation excludes incompatible binaries, prepares and validates the new schema, and enables listing only after namespace fences, watch source readiness, and mutation recovery readiness are established.
- Rollback to the prior alpha binary/keyspace is unsupported. Recovery is fix-forward; the prior store is not automatically purged.
