# Proposed GraphQL Contract: Collection

**Status**: Draft for review; not implemented.

This contract applies the user-selected approach of exposing evaluation
freshness both on `CollectionStatus` (latest known state) and on the
Collection-specific products connection (the exact evaluation used by that
traversal).

## Read and observation surface

- Preserve existing `collection(by:)`, `collections(namespace:, ...)`,
  Node lookup, and `watchCollections` entry points.
- `CollectionSpec` exposes `title`, `selector`, `targetRef`, and `media`.
  `CollectionSpecInput` exposes the same authored declaration. The
  `targetRef` is a Product resource-type descriptor containing only
  `apiVersion` and `kind`; it must round-trip, may coexist with `selector`, and
  does not create single-Product membership or override selector semantics.
  Omitting it means Product.
- Keep `CollectionStatus.conditions` as the lifecycle/readiness surface.
  `resolved.memberCount` and its evaluation summary refer to one complete
  evaluation, not the last admission.
- `Collection.products(first, after, last, before)` returns
  `CollectionProductsConnection` (G2, implemented): `edges: [ProductEdge!]!`,
  `pageInfo`, `state` (`PENDING`/`COMPLETE`/`STALE`/`FAILED`), the pinned
  `evaluation`, `evaluatedGeneration` and `totalCount`. It is a field on
  Collection, authorized by the existing `product.list` check in the
  Collection's namespace before the resolver runs; there is no new query,
  argument or authorization verb. `totalCount` is the count published with the
  newest evaluation and is null when a continuation is pinned to an older one.
  The connection identifies the exact pinned evaluation for those pages;
  status alone cannot identify a traversal's snapshot if it changes between
  requests.
- `PENDING` serves no members and a null `evaluation`; it is never encoded as
  an empty complete page. `STALE` and `FAILED` serve the last published
  evaluation and say so. No state falls back to a live selector scan.
- Members are read from the membership table and resolved to Products by keyed
  reads bounded per page; a member whose Product is gone or no longer in the
  namespace is omitted while the page keeps its cursors. Cursor failures map to
  `INVALID_CURSOR`, `CURSOR_EXPIRED` (traversal older than 15 minutes) and
  `CURSOR_INVALIDATED` (Collection recreated or authorized scope changed).
- A richer `CollectionMembershipEvaluation` object (opaque ID, Product
  observation boundary, completion time) is not exposed: the integer
  `evaluation` and `evaluatedGeneration` identify the snapshot.
- Keep `first`/`after`/`last`/`before`, page-size limit 250, and existing
  creation-time/identity ordering. Cursors bind the evaluation, Collection
  identity, namespace, ordering position, and authorized scope.

## Proposed SDL shape

```graphql
extend type Mutation {
  createCollection(input: CreateCollectionInput!): CreateCollectionPayload!
  updateCollection(input: UpdateCollectionInput!): UpdateCollectionPayload!
  deleteCollection(input: DeleteCollectionInput!): DeleteCollectionPayload!
}

input CollectionSpecInput {
  title: String!
  selector: LabelSelectorInput
  targetRef: CollectionTargetTypeInput
  media: [MediaDefinitionInput!]
}

type CollectionSpec {
  title: String!
  selector: LabelSelector
  targetRef: CollectionTargetType
  media: [MediaDefinition!]!
}

input CollectionTargetTypeInput {
  apiVersion: String
  kind: String!
}

type CollectionTargetType {
  apiVersion: String
  kind: String!
}

type ResolvedCollectionDefinition {
  memberCount: Int!
  evaluation: CollectionMembershipEvaluation!
}

input CreateCollectionInput {
  apiVersion: String! = "catalog.gitstore.dev/v1beta1"
  kind: String! = "Collection"
  metadata: ObjectMetaInput!
  spec: CollectionSpecInput!
  body: String
}

input UpdateCollectionInput {
  apiVersion: String! = "catalog.gitstore.dev/v1beta1"
  kind: String! = "Collection"
  metadata: ObjectMetaInput!
  spec: CollectionSpecInput!
  body: String
}

input DeleteCollectionInput {
  id: ID!
}

type CollectionProductsConnection {
  state: CollectionProductsState!
  evaluation: CollectionMembershipEvaluation
  edges: [ProductEdge!]!
  pageInfo: PageInfo!
}

enum CollectionProductsState {
  CURRENT
  STALE
  PENDING
  FAILED
  UNAVAILABLE
}

type CollectionMembershipEvaluation {
  id: ID!
  collectionGeneration: Int!
  productObservationBoundary: String!
  completedAt: DateTime!
  freshness: CollectionEvaluationFreshness!
}

enum CollectionEvaluationFreshness {
  CURRENT
  STALE
}

type CreateCollectionPayload {
  collection: Collection
}

type UpdateCollectionPayload {
  collection: Collection
}

type DeleteCollectionPayload {
  collection: Collection
  outcome: ResourceDeletionOutcome!
}
```

The snippet is a shape proposal, not final generated SDL. Reuse the repository's
existing Product, status, connection, error, and deletion conventions where
they meet these requirements.

## Mutation semantics

- Create uses the namespace's implicit `gitstore-system` repository and
  conventional path. Update/delete use admitted provenance, not caller-supplied
  repository or source-path selectors.
- Update accepts the existing metadata/spec/body form. An omitted body preserves
  the current Markdown body; an empty string clears it. `metadata.resourceVersion`
  is an optional precondition if supplied, but server-side compare-and-set and
  conflict reporting are required even when it is omitted.
- Create/update return only after their own revision is admitted, with the
  current Collection envelope and lifecycle state. They do not wait for
  membership evaluation. A concurrent/superseded write cannot be reported as
  this request's success.
- Delete returns the terminating envelope and shared
  `ResourceDeletionOutcome` (`TERMINATION_STARTED` or `ALREADY_TERMINATING`);
  it does not wait for permanent removal. Background/orphan deletion is not
  offered.
- `completeCollectionDeletion(input: {id, namespace, name, resourceVersion})`
  is controller-only (`collection.purge`). It returns the Collection `id`, or
  null when it is already gone. Errors: `BLOCKING_DEPENDENTS_PRESENT`
  (retryable), `CONFLICT` (UID/version mismatch), `COLLECTION_NOT_TERMINATING`.
- Validation, authorization, conflict, committed-but-rejected admission, and
  cursor errors use the existing shared diagnostics/error convention. No
  success-shaped fallback or protected payload is returned on denial.
- Controller-only status/finalizer writes must be separately authorized and
  guarded by current UID/resource version. Reuse the established per-resource
  status/finalization pattern or an existing generic equivalent; do not expose
  those controls as author inputs.

## `targetRef` Resource type contract

`Collection.spec.targetRef` describes the Resource type that the Collection
selector applies to. Product is the only supported type. The declaration
contains only `apiVersion` and `kind`; it identifies no individual Resource and
does not create explicit membership. It may coexist with `selector`, which
remains the sole membership rule. If `targetRef` is omitted, Product is implied.
An explicit `kind` must be `Product`; a supplied `apiVersion` must identify a
supported Product API version.

Use the Collection-specific `CollectionTargetTypeInput` and
`CollectionTargetType` rather than `CatalogObjectReference`. The latter
requires `name`, so it describes an individual object and cannot represent a
Resource type without weakening a shared object-reference contract.

The current Collection JSON schema's object-reference fields and manual,
selector-exclusive membership semantics are incorrect. Rewrite that schema to
the type-only contract; do not retain or accept the incorrect shape as a
compatibility layer. The schema, Go model and validator, documentation, and
GraphQL input/output must agree.

## Review points retained

1. Resolved by the authored contract: `targetRef.apiVersion` is optional and,
   when present, must be `catalog.gitstore.dev/v1beta1`; `kind` is required and
   must be `Product`. GraphQL input/output follows the same shape and does not
   default an omitted declaration.
2. Confirm payload nullability and the exact stable error-code/diagnostic
   mapping against neighboring resource mutations.
3. ~~Confirm whether controller status and finalizer completion use typed
   Collection mutations or the existing generic controller write surface.~~
   Resolved for status: a dedicated `updateCollectionStatus` mutation (the
   generic `updateResourceStatus` is reserved for custom resources; core
   resources get typed mutations). Action `collection.status.write`,
   `MembersResolved`/`Ready` conditions and `resolved.memberCount` only, CAS on
   resource version, unchanged results do not advance it. The datastore write is a
   narrow status-only method (`UpdateCollectionStatus`, mirroring
   `UpdateFileStatus`/`UpdateCategoryTaxonomyStatus`): one conditional update of
   `resource_version` and `status` on the authoritative row under the Namespace
   catalog fence. It never rewrites authored columns, locators or owner-reference
   dependents, and it does not require active parents, so a controller can
   publish status for any existing Collection, including one in a terminating
   Namespace or Repository. Finalizer completion is decided with the
   foreground-deletion slice (H2).
   Membership rows use a second dedicated mutation, `applyCollectionMembership`
   (action `collection.membership.write`, resource `collection/membership`,
   granted to the controller role only). The evaluation number is allocated by
   `updateCollectionStatus` (`membershipAttempt`, strictly increasing under the
   resource-version CAS), the batch must name that exact attempt and the
   Collection UID (`CONFLICT` / `NOT_FOUND` otherwise) and holds at most 250
   changes, and the count and `evaluation` are published together later through
   `resolved`. Reading rows is not part of this mutation and there is no
   controller-only read: the reconciler reads published members through
   `Collection.products` (G2) and the write path rolls back an abandoned
   attempt (rows with `since` or `until` strictly between the published
   evaluation P and the new attempt A: added rows are deleted, closed rows
   reopened), so no unpublished state has to be read. Rollback applies only
   when `A > P + 1`. Each `applyCollectionMembership` call first rolls back the
   Products its own batch touches, then runs one bounded step (at most 250 rows
   examined) of the full-table rollback and records its cursor in
   `status.membershipRollback` (`attempt`, `after`, `done`; API-owned, not an
   `updateCollectionStatus` input). `rowsWritten` includes the rows a rollback
   changed. `updateCollectionStatus` refuses to publish an `evaluation > P`
   unless it equals the allocated attempt and its rollback is `done`
   (`FAILED_PRECONDITION`, reason `MEMBERSHIP_ROLLBACK_PENDING`); further
   batches of that attempt (an empty one suffices) continue the rollback. Lost
   cursor writes (a status CAS race) only repeat idempotent steps. Deleting a
   Collection drops its membership rows after the delete succeeds; a
   conflicted delete keeps them.
