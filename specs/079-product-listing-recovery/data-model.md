# Data Model: Safe Product Listing Recovery

## Namespace Incarnation

| Field | Meaning | Invariant |
|---|---|---|
| `namespace_uid` | Immutable identity for one Namespace lifetime | Never reused; every Product authority and claim is scoped to it |
| `name` | User-facing Namespace name | Resolves to the currently active UID; name reuse never rebinds retained Product rows |
| `lifecycle_state` | `PENDING`, `ACTIVE`, `TERMINATING`, or `RETIRED` | Only `ACTIVE` accepts Product writes or listing reads |
| `lifecycle_operation_id` | Durable create/retire operation | Makes multi-shard initialization and retirement resumable |

Namespace creation initializes all Product shard fences before publishing the Namespace as active. Namespace deletion remains terminating until all shard fences are retired and dependent cleanup is confirmed. Same-name recreation allocates a new UID.

## Product Authority and Ordered Listing

| Field | Meaning | Invariant |
|---|---|---|
| `namespace_uid` | Namespace incarnation owner | Required and immutable |
| `shard` | Stable hash of Product UID in the fixed 64-shard domain | Immutable |
| `creation_timestamp` | Product's immutable creation order key | Immutable |
| `uid` | Product's immutable identity and tie-breaker | Never reused |
| resource envelope | Name, spec/body, status, metadata, ownership and timestamps | One complete authoritative image |
| `resource_version` | Optimistic concurrency version | Every mutation checks the expected version |
| `mutation_operation_id` | Last operation applied | Supports idempotent retry/readback |
| `namespace_state` (static) | Per-partition `ACTIVE` or `RETIRED` fence | Every authority LWT checks `ACTIVE` |

Logical key: `((namespace_uid, shard), creation_timestamp, uid)`. Ordered listing requires a Namespace name and reads directly from these authoritative rows in descending `(creation_timestamp, uid)` order; datastore-wide Product listing is not supported. No separate Product listing projection is maintained. Deletion removes the row from the active listing only after the authoritative conditional transition; CDC retains the before/after image needed by the watch journal.

## Product Identity Claim

| Field | Meaning |
|---|---|
| `claim_key` | `(namespace_uid, normalized_name)` for name, or Product UID for UID uniqueness |
| `owner_uid`, `creation_timestamp` | Claimed Product identity |
| `generation` | Monotonic claim incarnation, advanced on name reuse |
| `operation_id` | Durable mutation intent that authorizes the transition |
| `state` | `PENDING`, `ACTIVE`, `RELEASING`, or `RETIRED` |

Claims are uniqueness authority, not disposable projections. Every transition uses conditional writes against the observed owner, generation, and operation ID. Readers resolve through a claim and verify the current authority row and generation. Recovery MUST NOT invent a claim from authority absence or a partial table scan. Retired claim tokens reject delayed operations; Namespace UID scoping makes old claims unreachable from a recreated Namespace.

## Product Mutation Intent

| Field | Meaning |
|---|---|
| `operation_id` | Stable idempotency key |
| `namespace_uid`, `shard`, `product_uid` | Exact authority partition and resource |
| `operation`, `expected_resource_version`, `target_resource_version` | Intended CAS transition |
| `name_claim_generation`, `uid_claim_generation` | Claim tokens this operation may change |
| `phase` | Durable step such as `CLAIMING`, `AUTHORITY`, `FINALIZING`, `COMPLETE`, or `ABORTING` |
| `attempt`, `next_attempt_at`, `lease_epoch` | Bounded retry and replica-safe ownership |
| `last_error_class` | Sanitized operational classification, never resource content |

Intent creation precedes side effects. Pending work is queryable by a fixed worker-shard key with bounded pages. Claim and authority actions are idempotent CAS operations; recovery can run on multiple API replicas with durable shard ownership or duplicate-safe execution. Completion is recorded only after all required transitions are confirmed. An invariant conflict is visible and fail-closed, not resolved by selecting a winner.

## Product Page Cursor

An opaque signed cursor binds:

- Schema generation and Namespace UID.
- Per-shard `(creation_timestamp, uid)` positions for the 64 bounded shards.
- The cursor format version.

A cursor is direction-neutral: the same edge cursor can be used as either
`After` or `Before`; pagination direction is not bound into the cursor.
A cursor for a deleted/recreated Namespace cannot continue against the new UID. A stale/invalid cursor returns a client-visible retryable or invalid-cursor error; it never silently restarts under another identity.

## Prior-Alpha Store

The previous keyspace remains a separate retained object, excluded from active runtime reads, writes, mutation recovery, and watch publication. New code neither interprets nor deletes its Product rows. Offline export is explicitly separate from normal startup and recovery.
