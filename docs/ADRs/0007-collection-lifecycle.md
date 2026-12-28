# ADR 0007: Collection Lifecycle

**Status**: Accepted (2026-12-24)

**Date**: 2026-06-26

**Audience**: GitStore API, controller, admission, and catalog authors.

## Context

`Collection` is a selector-driven product grouping for merchandising. A collection's
membership is determined by a `LabelSelector` applied to `Product` labels, not by
explicit membership lists. The controller continuously recomputes membership as product
labels change.

`Collection` frontmatter (GH#84) is already closed. This ADR governs the lifecycle
gaps: mutation delegation, evaluation semantics, and controller reconciliation semantics.

## Decision

`Collection` is **Git-backed**. Desired state is a Markdown file with YAML
frontmatter pushed to a repository. Status conditions, the published membership
count and the derived membership rows are controller-managed state in the
datastore.

### Storage classification

| Layer                 | Owner                                   |
|-----------------------|-----------------------------------------|
| Desired state         | Git frontmatter (Markdown file in repo) |
| Hydrated record       | Datastore (ScyllaDB/memDB)              |
| Status                | Datastore; controller-managed           |
| Derived membership    | Datastore rows written only by the controller |

Git-authored fields: `apiVersion`, `kind`, `metadata.*` (non-system), `spec.title`,
`spec.selector`, `spec.targetRef`, `spec.media`, Markdown body.

Controller-managed fields (not author-writable): `metadata.uid`,
`metadata.resourceVersion`, `metadata.generation`, `metadata.ownerReferences`,
`status.*`, `status.resolved.memberCount`.

### Selector-based membership model

Collection membership is defined by `spec.selector` (a `LabelSelector`) applied to
`Product` records in the same namespace. Membership is never authored and never
stored as a list in git or in `status`. The controller evaluates the selector
and writes the result as derived, versioned membership rows (one row per
Product and evaluation interval, written only by the controller), then publishes
the evaluation number and `memberCount` together. `collection.products` serves
those published rows and never evaluates the selector when it is read.

`spec.targetRef` is an optional resource type descriptor (`kind: Product`,
optional `apiVersion`). It identifies no individual resource and never creates
explicit membership; Product is implied when it is absent.

When `spec.selector` is absent or empty, the collection has zero members.

There is no mutation to explicitly add or remove a product from a collection. Authors
add products to a collection by setting the matching labels on the product. This is
intentional: it keeps collection membership decentralised and avoids a single-writer
bottleneck.

### Evaluation semantics

Membership is published as numbered evaluations:

- The controller allocates an evaluation number through `updateCollectionStatus`
  only when it will write rows, applies the difference to the previously
  published members in bounded batches through `applyCollectionMembership`
  (controller-only), and publishes the evaluation and `memberCount` together.
  Rows of an unpublished evaluation are invisible to readers.
- An interrupted evaluation is rolled back in bounded steps by the next one,
  which cannot be published until the rollback completes. Convergence is
  automatic; no audit or repair command exists.
- A traversal of `collection.products` started without a cursor reads the newest
  published evaluation and every cursor pins its pages to it, so a traversal
  never mixes two evaluations. Cursors expire after 15 minutes; rows removed by
  a newer evaluation stay readable for 30 minutes (storage expiry) so pinned
  traversals can finish.
- `products.state` reports `PENDING`, `COMPLETE`, `STALE` or `FAILED`, so a
  reader can tell a current result from one that lags the spec. `totalCount` is
  reported only for the newest published evaluation.
- The expected member set is held in controller memory, about 100 bytes per
  member (opaque Relay IDs, which only the API decodes). A member whose Product was deleted is not served and its row stays
  until the Collection is deleted. These and the fan-out fallbacks are
  documented limits, not repair obligations.

### Lifecycle rules

#### Create

**Git push path (canonical):**

1. Author creates `collections/<name>.md` in a repository and pushes.
2. Pre-receive validates: envelope, `kind: Collection`, `spec.title` required,
   `spec.targetRef.kind` must be `"Product"` if present, media `fileRef.name` present
   when `media` is non-empty.
3. Post-receive admission:
   - Namespace and repository `Active`.
   - `ownerReferences` written pointing at repository.
   - `AdmissionAccepted=True`.
   - Controller is enqueued to evaluate `spec.selector` against current products.
4. Controller evaluates the selector, writes the membership rows, publishes
   `memberCount` and the evaluation, and sets `MembersResolved=True`.

**GraphQL mutation path:**

`createCollection` commits `collections/<name>.md` to the named repository (or
`gitstore-system`) and delegates to git admission. No direct datastore write.

#### Update

1. Author edits the collection file and pushes, or issues `updateCollection`.
2. `updateCollection` commits an updated manifest; waits for admission.
3. If `spec.selector` changes, controller re-evaluates membership after admission.
4. If `spec.media` changes, controller re-resolves media references (Phase 2).
5. Immutable fields in Phase 1: `metadata.name`, `metadata.namespace`.
6. An authored write records only its own admission (`lastAppliedRevision` and
   `AdmissionAccepted`). Controller-owned status survives it: `membershipAttempt`,
   `resolved`, the other conditions and `observedGeneration`, so allocated
   evaluation numbers never regress and a changed selector reads as stale until
   the controller evaluates it.

#### Delete

1. Author deletes the collection file and pushes, or issues `deleteCollection`.
2. Post-receive admission does not hard-delete. It marks the Collection
   terminating (`metadata.deletionTimestamp` plus the
   `gitstore.dev/foreground-deletion` finalizer, one `resourceVersion`
   advance). `deleteCollection` returns the terminating envelope with
   `TERMINATION_STARTED` or `ALREADY_TERMINATING` and does not wait for final
   removal. A terminating Collection rejects authored updates
   (`RESOURCE_TERMINATING`).
3. The Collection controller calls the controller-only
   `completeCollectionDeletion` (action `collection.purge`) with the exact
   `{namespace, name, uid, resourceVersion}` it observed. The API then runs the
   fence protocol below: `CloseOwner`, a fresh blocker check, removal of only
   the controller's own finalizer, final removal (which drops the derived
   membership rows) and `ReleaseOwnerFence`.
4. A blocked deletion returns `BLOCKING_DEPENDENTS_PRESENT` (retryable). The
   controller records `Ready=False` with reason `DeletionBlocked` and retries
   with a short bounded delay; it needs no new status condition. Detaching the
   blocker lets the next retry finish. Conflicts retry after 100 ms. Replays
   after the Collection is gone are no-ops, and a UID or version mismatch
   (name reuse) never touches the new incarnation.
5. If foreign finalizers remain, only the controller's finalizer is removed;
   the Collection stays terminating and its fence stays closed until the other
   owner completes it.

Collections are deliberately lightweight dependents: they depend on Products but
Products do not depend on Collections. Deleting a collection never mutates a
product.

#### Attachment/removal fence

Final removal of a Collection must not race a new blocking dependent. The
datastore provides `OwnerReferenceFence` (`CloseOwner`, `ReleaseOwnerFence`) on
the existing owner-reference reverse index, with no new table or lease:

- A new blocking owner reference to a Collection is recorded by a conditional
  write that applies only while the owner's fence is open. In Scylla this is a
  single-partition conditional batch with a sentinel row in the owner's
  blocking-dependent partition; in memdb it is the same write transaction.
- `CloseOwner` closes the fence (idempotent, never reopened) and then reports
  whether blocking dependents remain. An attachment that races it either
  commits before the close and is seen by the check, or is rejected with
  `ErrOwnerFenceClosed` and leaves no blocker.
- Updates and detachment of an already attached dependent are never fenced, so
  dependents can drain while the Collection terminates.
- Final removal calls `ReleaseOwnerFence` after the Collection row is gone.
  Other owner kinds keep their existing checks.
- No writer emits a blocking owner reference to a Collection today (Product,
  Variant and Category references target Repository, Namespace, Product and
  Category), so the fence is a guard for future dependents. The audited
  update paths behave as follows: on memdb a rejected attach aborts the whole
  write; on Scylla the update returns plain `ErrOwnerFenceClosed`, the owner
  index never records the dependent, and the rejection is not treated as a
  repair-required projection failure (which would keep the namespace catalog
  reservation open).

### Membership recomputation triggers

The controller re-evaluates a collection's selector when:

- The collection's `spec.selector` or `spec.targetRef` changes (collection update).
- A `Product` is admitted, updated, or deleted in the same namespace.
- A `Product`'s labels change (label edit triggers `resourceVersion` increment, which
  the controller watches).

Recomputation is level-triggered: the controller computes the current membership from
the current state of all matching products, not by replaying a sequence of events.
A Product change wakes only the Collections of its namespace whose selector
mentions one of the Product's label keys (plus selectors that can match a
Product lacking a label, such as `DoesNotExist`). Before the controller's label
index is ready, or for a Product with more than 30 labels, it wakes every
Collection in the namespace instead.

### File location convention

When a repository name is not specified in a GraphQL mutation:

```
collections/<metadata.name>.md
```

### Git write path

```markdown
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: summer-laptops
  namespace: acme-store
spec:
  title: Summer Laptops
  selector:
    matchLabels:
      gitstore.dev/brand: apple
      gitstore.dev/category: laptops
  media:
  - fileRef:
      kind: File
      name: summer-laptops-hero
---

Summer laptop collection description.
```

### GraphQL mutation delegation

| Mutation           | Phase 1 behaviour                                                                                    |
|--------------------|------------------------------------------------------------------------------------------------------|
| `createCollection` | Commits `collections/<name>.md` to the named repository (or `gitstore-system`); waits for admission. |
| `updateCollection` | Commits updated manifest; waits for admission.                                                       |
| `deleteCollection` | Commits the deletion and starts foreground termination; does not wait for final removal.            |
| `getCollection`    | Read-only datastore query; includes controller-computed `memberCount`.                               |
| `listCollections`  | Read-only datastore query, namespace-scoped.                                                         |

There are no mutations to explicitly add or remove products from a collection. Product
membership is managed by editing product labels.

### Validation and admission rules

| Phase       | Rule                                                                                                                                                             |
|-------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Pre-receive | Envelope valid; `kind: Collection`; `spec.title` required; `spec.targetRef.kind` must be `"Product"` if present; `media[*].fileRef.name` present when non-empty. |
| Admission   | Namespace and repository `Active`; no cross-namespace selector targets in Phase 1 (the selector applies within the namespace only).                              |
| Controller  | Selector evaluation; `memberCount` and status conditions update; `spec.media[*].fileRef` resolution (deferred to Phase 2).                                       |
| Query       | `collection.products` serves the published evaluation and pins every cursor to it; it never scans Products. Requires `product.list` in the namespace.            |

### Status and reconciliation behaviour

Authorization is per operation, never per kind: read, list, watch, create,
update, delete, `collection.status.write`, `collection.membership.write` and
`collection.purge` are distinct actions, and `Collection.products` additionally
requires `product.list` in the Collection's namespace. Only the controller
writes status, finalizers and membership.

| Condition           | Meaning                                                                        |
|---------------------|--------------------------------------------------------------------------------|
| `AdmissionAccepted` | Collection stored in datastore.                                                |
| `MembersResolved`   | Selector has been evaluated; `memberCount` is current.                         |
| `MediaResolved`     | All `spec.media[*].fileRef` entries found (deferred to Phase 2).               |
| `Ready`             | Selector evaluated and `memberCount` current.                                  |

A malformed selector is rejected at admission, so evaluation failures are
transient (for example a conflict or a Product with a non-UUID UID) and are
retried with bounded backoff while the last published members stay served. A
valid selector that matches zero products is `MembersResolved=True` with
`memberCount=0`. `MembersResolved=False` is reported to readers as
`products.state = FAILED`.

### Edge cases

#### Product is deleted while in a collection

The controller detects the deletion (product `resourceVersion` change / deletion event)
and re-evaluates the collection's selector. The next reconciliation updates
`memberCount`. `collection.products` leaves a deleted Product out of every page,
including a traversal pinned to an older evaluation. The controller cannot list the
deleted member for removal, so its row stays until the Collection is deleted and is
never served. No error condition is set on the collection — a collection with zero
members is valid.

#### Collection selector is updated to match different products

Controller re-evaluates the selector from scratch against all current products in the
namespace. Until the new evaluation is published, `collection.products` reports
`STALE` and serves the previous members; then new traversals observe the updated
selector, while an already-started traversal keeps paging through the evaluation it
started on. There is no partial update window within a single traversal.

#### Product label is changed so it no longer matches a collection

Same as above: the controller detects the product update and re-evaluates all
collections whose selectors might be affected. This is potentially a wide fan-out if
many collections reference the same label key. The controller scopes the re-evaluation
to collections in the same namespace whose selectors mention the changed label key.
In-flight `collection.products` traversals are stable until they complete.

## Consequences

Positive:
- Collection membership is always derived from product state; no stale explicit
  lists to manage.
- Collection reads are stable within a single `collection.products` traversal, and
  reading never costs a selector evaluation.
- Authors manage membership by editing product labels — one consistent place for
  product metadata.

Negative:
- Membership is eventually consistent with Product edits; readers use `state` and
  `evaluatedGeneration` to see how far to trust a result.
- Derived membership rows cost storage (one row per member and evaluation interval)
  and the controller holds the expected member set in memory while it evaluates.
- Wide label changes can trigger expensive multi-collection re-evaluation if many
  collections share label keys.

## Cross-references

- [ADR-0002](0002-namespace-lifecycle.md) — Namespace must be `Active`.
- [ADR-0003](0003-repository-lifecycle.md) — Repository must be `Active`.
- [ADR-0004](0004-product-lifecycle.md) — Products are the membership targets; product
  label changes trigger collection re-evaluation.
- [ADR-0005](0005-product-variant-lifecycle.md) — Variants are not directly collection
  members in Phase 1; membership is at the Product level.
- [ADR-0008](0008-file-lifecycle.md) — `spec.media[*].fileRef` resolved
  asynchronously (Phase 2).

## Dependency graph position

```
Namespace (ADR-0002)
  └─► Repository (ADR-0003)
        └─► Collection (this ADR)
              ├── spec.selector → Product labels (ADR-0004)   [evaluated at reconcile time]
              └── spec.media[*].fileRef → File (ADR-0008)     [async, Phase 2]
```

**No circular dependency risk:** Collection references products via selector, not via
a hard ref stored on the product. Products carry no back-reference to collections.
The dependency is one-way: Collection → Product (controller selector evaluation).

## Alternatives considered

### Explicit membership list in git (author adds/removes products by name)

Rejected. An explicit list requires a write to the collection manifest every time a
product is added or removed, creating serialization contention in a team workflow where
multiple authors push new products concurrently. The selector model is decentralised
and scales naturally.

### Store `memberRefs` in git or status as a generated file

Rejected. `memberRefs` makes the membership set author-writable, conflicts with
controller updates, and creates noisy commit history or status churn every time product
labels change. The derived membership rows are different: controller-owned, outside
git and `status`, and what `collection.products` needs for stable pagination.

### Evaluate the selector on every `collection.products` read

Rejected. Measured on the same dataset, one page costs a full namespace evaluation, a
traversal is quadratic, and no continuation is pinned to one result.
