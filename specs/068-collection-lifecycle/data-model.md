# Data Model: Collection Lifecycle

This is the logical contract model. It intentionally does not choose physical
tables, indexes, materialized views, cursor encoding, or a Scylla migration;
those decisions follow the #359 evidence gate in
[storage-evidence.md](contracts/storage-evidence.md).

## Entities

### Collection desired resource

- **Identity**: Immutable UID, namespace, name, generation, and resource version.
- **Ownership/provenance**: Owning repository identity, original source path, and
  admitted revision; path moves preserve identity.
- **Authored spec**: Title, Product selector, supported Product-only
  `spec.targetRef` Resource-type descriptor (`apiVersion` and `kind` only),
  media declarations, labels/annotations, and Markdown body. It identifies no
  individual Product, may coexist with the selector, and never creates manual
  membership. Do not model it as `CatalogObjectReference`, whose required
  `name` identifies an individual object.
- **Validation**: Selector operators and missing-key behavior follow the
  existing contract; absent/empty selector matches zero; unsupported targets,
  cross-namespace targeting, and authored system state are rejected.
- **Relations**: Repository ownership is blocking until final Collection
  removal. Selector membership does not create Product ownership or blocking
  references.

### Admission outcome

- Identifies the committed revision, request identity, accepted/rejected
  outcome, and shared diagnostics.
- A Git hook acceptance represents callback launch, not completed API
  admission. A later admission failure remains observable against the revision.
- A GraphQL mutation identifies its own admitted revision and current lifecycle
  state, without waiting for evaluation or permanent deletion.

### Product observation

- Contains Product UID, namespace, labels, generation/resource version, and
  relevant admitted/deletion transitions.
- Advances through the existing durable resource-watch contract and is
  resumable across API/controller replacement.
- Product status-only changes unrelated to selectors do not imply
  namespace-wide reevaluation.

### Membership evaluation

- Identifies one Collection UID/generation and one complete Product
  observation boundary, with completion time and freshness.
- Publishes one consistent member set and count for that same evaluation.
- `MembersResolved=True` means a complete evaluation, including a valid zero
  result; `Ready` additionally requires successful admission and a usable,
  non-terminating lifecycle.
- Pending work, lag, failure, and termination are distinguishable. An
  incomplete result is never presented as complete.

### Derived membership and count

- Represents selector matches for one completed evaluation; it is not
  author-managed state and is not an unbounded manifest/status member array.
- `status.resolved.memberCount` equals the cardinality of that evaluation.
- It is rebuildable from accepted Collection/Product state and verified
  evaluation boundaries; it is not authority for identity, ownership, or
  dependency decisions.
- Its physical representation is deferred to measured access-pattern evidence.

### Membership traversal

- Binds Collection UID, namespace, evaluation, ordering position, and
  authorized scope.
- Provides stable forward/backward ordering with pages of at most 250 members,
  usable through another healthy API replica.
- Remains valid for at least 15 minutes unless Collection deletion,
  authorization change, or explicitly reported data unavailability invalidates
  it.
- Invalidates explicitly on expiry, authorization change, or data unavailability;
  it never silently switches evaluations or omits inaccessible members.

### Repository dependency and termination

- Repository and namespace deletion protection remains effective through the
  Collection's blocking owner relationship until final removal.
- Termination records deletion timestamp and finalizer, rejects new desired
  updates and blocking attachments, and cleans Collection-owned derived state.
- The final blocker check and attachment path share an equivalent concurrency
  fence. Unrelated finalizers remain intact.
- Stale cleanup/evaluation cannot resurrect a removed UID or affect a new
  identity that reuses the name.

## Relationships

```text
Namespace 1 ── owns ── * Repository 1 ── owns ── * Collection
Namespace 1 ── scopes ── * Product
Collection selector ── evaluates ── matching Products in the same Namespace
Collection UID + generation + Product watermark ── identifies ── Evaluation
Evaluation ── publishes atomically consistent ── Membership + memberCount
Traversal cursor ── pins ── one Evaluation and authorized ordering
Collection termination ── fences ── blocking dependent attachment/removal
```

## Membership read model (selected design)

Derived by the Collection reconciler, never authority; rebuilt automatically.

| Field | Meaning |
| --- | --- |
| `collection_uid`, `bucket`, `product_uid`, `since` | Row key `((collection_uid, bucket), product_uid, since)`. `bucket` is a fixed 256-way FNV hash of the Product UID (UUIDv7 prefixes are time-ordered, so a prefix would skew), so partitions are bounded and `(bucket, product_uid)` is the traversal order. `since` is in the key so a Product removed and re-added keeps the older version for readers pinned before the removal. |
| `until` | Evaluation number that ended the version, unset while open. A traversal pinned to published evaluation E sees rows with `since <= E` and `until` unset or `> E`. |
| TTL | Set when `until` is written, by rewriting the whole row (an `until`-only update would leave the original row liveness and the row would read as open again). It is the 30 minute retention (cursor validity of at least 15 minutes plus margin); removed rows expire without a sweep. Readers must not pin an evaluation older than the retention. |

Evaluation numbers are allocated by status CAS and published with the count by
the guarded status write; unpublished attempts are invisible and are converged
by the next attempt, which diffs against the published members read through
`Collection.products`. The controller allocates an attempt (`status.membershipAttempt`,
readable) only when rows will be written or for the first publication, holds
the expected set in memory at 16 bytes per member, and cannot list members whose
Product was deleted (not served by readers), so such rows stay until the
Collection is deleted.

## State transitions

1. **Committed**: A Git revision exists. Its admission callback may still be
   pending; hook acceptance alone does not make the revision admitted.
2. **Admitted**: The exact revision is accepted, or a GraphQL mutation returns
   its own accepted revision. A rejection remains visible against the committed
   revision and does not masquerade as acceptance of older state.
3. **Pending**: Accepted desired state awaits an evaluation; prior complete
   membership may be exposed only as explicitly stale.
4. **Resolved**: A complete evaluation is published with its input boundary,
   member set, count, and completion time.
5. **Failed/stale**: Failure or lag is visible; no partial evaluation is
   advertised as complete.
6. **Terminating**: Source manifest is removed, deletion is observable, the
   attachment/removal fence is active, and cleanup is retryable.
7. **Removed**: Final removal occurs only after cleanup and fresh fenced
   dependent checks; name reuse receives a new UID.
