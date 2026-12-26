# Collection Spec Reference

**API Version**: `catalog.gitstore.dev/v1beta1`  
**Kind**: `Collection`

A Collection resource is a Markdown file with YAML frontmatter pushed to a GitStore repository. The frontmatter declares a declarative label selector that determines which products belong to the collection; the Markdown body is a free-form description.

---

## Envelope Fields

| Field        | Type   | Required      | Constraint                                |
|--------------|--------|---------------|-------------------------------------------|
| `apiVersion` | string | yes           | Must be `catalog.gitstore.dev/v1beta1`    |
| `kind`       | string | yes           | Must be `Collection` (case-sensitive)     |
| `metadata`   | object | yes           | See Metadata Fields                       |
| `spec`       | object | yes           | See Spec Fields                           |
| `status`     | —      | **forbidden** | System-managed; presence causes rejection |

---

## Metadata Fields

| Field                  | Type              | Required | Constraint                                                             |
|------------------------|-------------------|----------|------------------------------------------------------------------------|
| `metadata.name`        | string            | yes      | DNS subdomain format; unique within namespace                          |
| `metadata.namespace`   | string            | yes      | Must match the repository's owning namespace                           |
| `metadata.labels`      | map[string]string | no       | Key prefix ≤ 253 chars; key name ≤ 63 chars; value ≤ 63 chars          |
| `metadata.annotations` | map[string]string | no       | No length restriction                                                  |

System-managed metadata fields (`uid`, `resourceVersion`, `generation`, `creationTimestamp`, `revision`, `ownerReferences`) are populated by the system after admission. They must **not** appear in author-written documents.

## Lifecycle

GitStore identifies a collection by `apiVersion`, `kind`, resolved namespace, and `metadata.name`; the file path is provenance only. Moving a collection file preserves `metadata.uid`. Changing `spec` or the Markdown body increments `metadata.generation` and `metadata.resourceVersion`. Path-only moves and label/annotation-only edits preserve `generation` and increment `resourceVersion`. Deleting the file starts foreground termination (`metadata.deletionTimestamp` and the `gitstore.dev/foreground-deletion` finalizer); the Collection controller then finishes removal through a fenced completion once no blocking dependents remain, and the record disappears from GraphQL reads; adding the same identity again later creates a new UID.

---

## Spec Fields

| Field            | Type   | Required | Constraint                                                  |
|------------------|--------|----------|-------------------------------------------------------------|
| `spec.title`     | string | **yes**  | Non-empty string; human-readable display name               |
| `spec.selector`  | object | no       | `LabelSelector`; when absent, collection has zero members   |
| `spec.targetRef` | object | no       | Resource type descriptor: `kind` (must be `"Product"`) and optional `apiVersion`; no other fields |
| `spec.media`     | array  | no       | List of `MediaDefinition` entries                           |

---

## LabelSelector

A `LabelSelector` determines collection membership by matching product labels. `matchLabels` and `matchExpressions` are combined with logical AND. An absent or empty selector yields zero members.

### matchLabels

Exact key-value pairs that must all be present on a product's labels.

```yaml
selector:
  matchLabels:
    gitstore.dev/brand: apple
    gitstore.dev/product-type: laptop
```

A product is included only if **all** listed key-value pairs match.

### matchExpressions

Set-based label requirements. All entries must be satisfied.

| Operator       | Meaning                               | `values` required? |
|----------------|---------------------------------------|--------------------|
| `In`           | Label value must be in the list       | yes (≥ 1 value)    |
| `NotIn`        | Label value must not be in the list   | yes (≥ 1 value)    |
| `Exists`       | Label key must be present (any value) | no (must be empty) |
| `DoesNotExist` | Label key must be absent              | no (must be empty) |

#### In

```yaml
selector:
  matchExpressions:
  - key: gitstore.dev/product-type
    operator: In
    values:
    - laptop
    - macbook
```

#### NotIn

```yaml
selector:
  matchExpressions:
  - key: gitstore.dev/brand
    operator: NotIn
    values:
    - samsung
```

#### Exists

```yaml
selector:
  matchExpressions:
  - key: gitstore.dev/featured
    operator: Exists
```

#### DoesNotExist

```yaml
selector:
  matchExpressions:
  - key: gitstore.dev/discontinued
    operator: DoesNotExist
```

---

## targetRef

An optional Resource type descriptor: it declares the type of resource the `selector` applies to. It identifies no individual resource and never creates explicit membership; `selector` remains the only membership rule, and the two may coexist. Only `kind: Product` is supported.

```yaml
spec:
  targetRef:
    apiVersion: catalog.gitstore.dev/v1beta1
    kind: Product
  selector:
    matchLabels:
      gitstore.dev/tier: gold
```

| Field        | Required | Constraint                                                       |
|--------------|----------|------------------------------------------------------------------|
| `kind`       | yes      | Must be `Product` (case-sensitive)                               |
| `apiVersion` | no       | When present, must be `catalog.gitstore.dev/v1beta1`             |

Instance-reference fields (`name`, `namespace`, `uid`, `resourceVersion`, `fieldPath`) are rejected. When `targetRef` is omitted, Product is implied and the omission is preserved as authored.

---

## Media Fields

| Field                       | Type   | Required | Constraint                                                 |
|-----------------------------|--------|----------|------------------------------------------------------------|
| `media[*].fileRef.name`     | string | yes      | Name of the `File` resource                                |
| `media[*].fileRef.kind`     | string | no       | Defaults to `"File"`                                       |
| `media[*].fileRef.optional` | bool   | no       | When `true`, admission succeeds even if the file is absent |

---

## Status Fields (system-managed, read-only)

Populated by the admission pipeline after a successful push. Never author-writable.

| Field                         | Type   | Description                                                                    |
|-------------------------------|--------|--------------------------------------------------------------------------------|
| `status.observedGeneration`   | int    | Generation of the spec this status reflects                                    |
| `status.lastAppliedRevision`  | string | Git ref + SHA, e.g. `main@sha1:abc123`                                         |
| `status.conditions`           | array  | See Condition Types below                                                      |
| `status.membershipAttempt`    | int    | Highest membership evaluation number allocated so far, published or not; the controller allocates the next one above it |
| `status.resolved.memberCount` | int    | Count of non-terminating Products matching the selector, published asynchronously by the Collection reconciler. The count at `status.resolved.evaluation`; it can lag Product edits |

### Admission and membership status

Successful admission records `AdmissionAccepted=True` with reason
`AdmittedByHookPipeline`.

The controller-manager's Collection reconciler then evaluates the selector
against its durable Product observation and publishes `MembersResolved`,
`Ready` (true only once admission has accepted the revision) and
`status.resolved.memberCount` through the guarded `updateCollectionStatus` mutation.
A Product label or termination change, or a Product appearing or disappearing,
re-evaluates only the Collections of the namespace whose selector mentions a
label key the Product carries (and selectors that can match a Product without a
given label, such as `DoesNotExist`, which are re-evaluated on every Product
appearance, removal or termination). The wake-up is durable and event driven;
no operator repair step is involved. An unchanged result does not advance the
resource version. Resolved media is not materialized.

The reconciler diffs the expected members against the members published at
`status.resolved.evaluation` and writes only the difference, in batches of at
most 250 rows, to a newly allocated evaluation (`status.membershipAttempt`).
It publishes the evaluation number and `memberCount` together. A Collection
whose result did not change allocates nothing and writes nothing. The same
reconciliation runs at startup, after interruption, on the periodic resync and
whenever a Collection or a relevant Product changes, so drift heals without
operator action. Rows written are reported per write and per evaluation by the
metrics `gitstore_collection_membership_rows_written_per_mutation` and
`gitstore_collection_membership_rows_written_per_evaluation`.

`collection.products` serves the membership the controller published; it never
scans Products or evaluates the selector when you read. Each page is read at
one published evaluation. A traversal that starts without a cursor reads the
newest evaluation, and its cursors stay on that evaluation, so concurrent
Product or selector edits never mix two evaluations in one traversal.

An evaluation that the controller started but never published is invisible to
readers. When the next evaluation starts, the API rolls back what the abandoned
one wrote (in bounded steps, as part of the controller's membership batches) and
refuses to publish the new evaluation until that rollback is complete, so the
controller diffs against published members only and no repair step exists.

The connection reports how far to trust what it returns:

| Field | Meaning |
|-------|---------|
| `state` | `PENDING`: no evaluation published yet, no members served. `COMPLETE`: the evaluation covers the current spec. `STALE`: the selector changed since the evaluation; its members are served until a newer one is published. `FAILED`: the last evaluation failed; the last published members, if any, are served. |
| `evaluation` | The evaluation these pages were read at (null while `PENDING`). |
| `evaluatedGeneration` | The spec generation that evaluation covers. |
| `totalCount` | Members at `evaluation`. Null when a continuation is pinned to an evaluation older than the newest published one. |

Pages hold at most 250 members, ordered by Product UID, with `first`/`after`
and `last`/`before`. Reading requires `product.list` in the Collection's
namespace, checked on every page before any count or member is read; a caller
whose access was revoked gets `FORBIDDEN` and no cursor, whatever cursor it holds. A Product deleted after
the evaluation is left out of the page (the cursors still continue).

Cursors fail with these error codes instead of silently restarting:

| Code | Cause |
|------|-------|
| `INVALID_CURSOR` | Malformed, or issued for another namespace. |
| `CURSOR_EXPIRED` | The traversal started more than 15 minutes ago. Start again without a cursor. |
| `CURSOR_INVALIDATED` | The cursor belongs to another Collection, or the Collection was deleted and recreated. Start again without a cursor. |

---

## Freshness and recovery

### Authoring

Author a Collection by pushing the Markdown file or with `createCollection` and
`updateCollection`; both return once their own revision is admitted and never
wait for membership. Membership is never authored: set the labels on Products
and the selector matches them. `spec.targetRef` is optional and only declares
the Product type.

### Judging a result

Membership is published asynchronously, so check what you read:

| Check | Meaning |
|-------|---------|
| `products.state` | Defined above. `STALE` means `metadata.generation` is ahead of `status.observedGeneration`; `PENDING` means no evaluation has been published; `FAILED` is reported only while `MembersResolved` is false. |
| `products.totalCount` | Present only when the traversal reads the newest published evaluation (`products.evaluation` equals `status.resolved.evaluation`). A continuation pinned to an older evaluation has no count: do not substitute `status.resolved.memberCount`. |
| `status.resolved.memberCount` | The count at `status.resolved.evaluation`. It lags Product edits until the next evaluation is published. |
| `status.membershipAttempt` above `status.resolved.evaluation` | An evaluation is running or was interrupted. Readers are unaffected; it is not an error. |

Nothing needs to be repaired when a Collection is stale or pending: the
controller converges it. If it stays stale, check that the controller-manager is
running.

### Automatic recovery and bounds

| Situation | Behaviour |
|-----------|-----------|
| Evaluation interrupted before it was published | Its rows are invisible. The next evaluation rolls them back in bounded steps of at most 250 rows and publishes only after the rollback is complete. |
| Write conflict | Retried after 100 ms. Any other failure backs off and retries; the last published members stay served meanwhile. |
| Member removed by a newer evaluation | The removed row stays readable for 30 minutes (a storage expiry, no sweep) so a traversal pinned to the older evaluation can finish. |
| Traversal older than 15 minutes | `CURSOR_EXPIRED`; start again without a cursor. |

### Known limits

- A member whose Product was deleted is not served, and the controller cannot
  list it for removal: its row stays until the Collection is deleted and is
  never visible to readers.
- The controller holds the expected member set in memory, about 100 bytes per
  member (roughly 500 MB at 5 million members, plus the same again for a very
  large difference). It is not spilled to disk. It treats Product and
  Collection IDs as opaque Relay global IDs and hands them back to the API
  unchanged; only the API decodes them.
- Product UIDs must be UUIDs. A Product with a non-UUID UID fails the whole
  evaluation as a transient error, so the Collection keeps its last published
  members and the controller retries.
- A Product change normally wakes only the Collections whose selector mentions
  a label key the Product carries. A Product with more than 30 labels, or any
  change before the controller's label index is ready after a start, wakes every
  Collection in the namespace instead. The result is the same; it costs more
  evaluations.

---

## Validation Errors

Pre-receive structural validation errors appear in `git push` stderr. Semantic
admission runs after the accepted ref update and cannot retroactively reject
the push; inspect API diagnostics if an expected Collection is not projected.

| Condition                     | Error message pattern                                                                                 |
|-------------------------------|-------------------------------------------------------------------------------------------------------|
| Wrong `apiVersion`            | `validate: apiVersion must be "catalog.gitstore.dev/v1beta1"`                                         |
| Wrong `kind`                  | `validate: kind must be "Collection"`                                                                 |
| Unrecognized `kind`           | `validate: kind %q is not a recognized catalog resource type`                                         |
| Missing `metadata.name`       | `validate: metadata.name is required`                                                                 |
| Missing `spec.title`          | `validate: spec.title is required`                                                                    |
| Invalid `targetRef.kind`      | `validate: spec.targetref.kind must be "Product", got "<value>"`                                      |
| Invalid `targetRef.apiVersion` | `validate: spec.targetref.apiversion must be "catalog.gitstore.dev/v1beta1", got "<value>"`          |
| Missing `targetRef.kind`      | `validate: spec.targetref.kind is required`                                                           |
| Instance field in `targetRef` | `validate: unknown spec.targetRef field "<field>": targetRef declares a resource type and identifies no individual resource` |
| `In`/`NotIn` with no values   | `validate: spec.selector.matchExpressions[N]: operator "In" requires at least one value`              |
| Invalid operator              | `validate: spec.selector.matchExpressions[N].operator must be one of In, NotIn, Exists, DoesNotExist` |
| `status` key present          | `validate: "status" is a system-managed field and must not be set by the author`                      |
| System-managed metadata field | `validate: metadata.<field> is a system-managed field and must not be set by the author`              |

---

## Examples

### Minimal (title only, no selector)

A valid collection with no members. Useful as a placeholder or to reserve a collection name.

```markdown
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: placeholder-collection
  namespace: acme-store
spec:
  title: Placeholder Collection
---

This collection has no selector and will always have zero members.
```

### Full Collection with Selector and Media

```markdown
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: apple-laptops
  namespace: acme-store
  labels:
    gitstore.dev/featured: "true"
spec:
  title: Apple Laptops
  selector:
    matchLabels:
      gitstore.dev/brand: apple
    matchExpressions:
    - key: gitstore.dev/product-type
      operator: In
      values:
      - laptop
      - macbook
  media:
  - fileRef:
      name: apple-laptops-hero
      kind: File
      optional: true
---

Apple laptop products across MacBook Air and MacBook Pro families.
```

### Zero-Member Selector (no `spec.selector`)

Omitting `spec.selector` is valid. The Collection's `products` connection is
empty (`state: COMPLETE` once evaluated) and the reconciler publishes `status.resolved.memberCount: 0`.

```markdown
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: coming-soon
  namespace: acme-store
spec:
  title: Coming Soon
---

Products launching next season.
```

---

## Querying Collections via GraphQL

### Get a single collection

```graphql
query {
  collection(by: { namespacePath: { namespace: "acme-store", name: "apple-laptops" } }) {
    metadata {
      name
      uid
      generation
      revision
    }
    spec {
      title
      selector {
        matchLabels { key value }
        matchExpressions { key operator values }
      }
    }
    status {
      observedGeneration
      lastAppliedRevision
      conditions { type status reason message }
      resolved { memberCount }
    }
    products(first: 20) {
      state
      evaluation
      totalCount
      edges {
        node {
          metadata { name }
          spec { title }
        }
      }
      pageInfo { hasNextPage endCursor }
    }
  }
}
```

### List all collections (paginated)

```graphql
query {
  collections(first: 10) {
    edges {
      node {
        metadata { name namespace }
        spec { title }
        status { resolved { memberCount } }
      }
      cursor
    }
    pageInfo { hasNextPage endCursor }
  }
}
```

---

## Push a Collection

Place the file anywhere in the repository. The `collections/` sub-directory is conventional but not required.

```bash
mkdir -p collections
cat > collections/apple-laptops.md << 'EOF'
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Collection
metadata:
  name: apple-laptops
  namespace: acme-store
spec:
  title: Apple Laptops
  selector:
    matchLabels:
      gitstore.dev/brand: apple
---

Apple laptop products.
EOF

git add collections/apple-laptops.md
git commit -m "feat(catalog): add apple-laptops collection"
git push origin main
```
