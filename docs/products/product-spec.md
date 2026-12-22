# Product Spec Reference

**API Version**: `catalog.gitstore.dev/v1beta1`  
**Kind**: `Product`

A Product resource is a Markdown file with YAML frontmatter pushed to a GitStore repository. The frontmatter declares the product's identity and specification; the body is free-form Markdown content.

---

## Envelope Fields

| Field        | Type   | Required      | Constraint                                 |
|--------------|--------|---------------|--------------------------------------------|
| `apiVersion` | string | yes           | Must be `catalog.gitstore.dev/v1beta1`     |
| `kind`       | string | yes           | Must be `Product` (case-sensitive)         |
| `metadata`   | object | yes           | See Metadata Fields                        |
| `spec`       | object | yes           | Must include `title`; see Spec Fields      |
| `status`     | —      | **forbidden** | System-managed; presence causes rejection  |

---

## Metadata Fields

| Field                  | Type              | Required | Constraint                                                                                                  |
|------------------------|-------------------|----------|-------------------------------------------------------------------------------------------------------------|
| `metadata.name`        | string            | yes      | DNS subdomain format                                                                                        |
| `metadata.namespace`   | string            | yes      | Must match the repository's owning namespace; raw repository UUID is never stored                             |
| `metadata.labels`      | map[string]string | no       | Key prefix ≤ 253 chars; key name ≤ 63 chars; value ≤ 63 chars                                               |
| `metadata.annotations` | map[string]string | no       |                                                                                                             |

**Forbidden metadata fields** (read-only, system-assigned):  
`uid`, `resourceVersion`, `generation`, `creationTimestamp`, `revision`, `ownerReferences`

## Identity, deletion, and lifecycle

GitStore identifies a product by `apiVersion`, `kind`, resolved namespace, and `metadata.name`; the file path is provenance only. Moving a product file preserves `metadata.uid`. Changing `spec` or the Markdown body increments `metadata.generation` and `metadata.resourceVersion`. Path-only moves and label/annotation-only edits preserve `generation` and increment `resourceVersion`.

Deleting a manifest starts foreground termination rather than immediately
removing the Product. Blocking `ProductVariant` owner references prevent final
removal, not visible termination; pending guarded operations can still delay
the transition. Once termination starts, the API exposes
`metadata.deletionTimestamp` and the foreground finalizer. Ownership remains
retained, and a controller makes a fresh indexed blocker check before final
removal.
After final removal, delayed category-membership retries matching the retired
Product identity are ignored without writing membership entries only when
their bounded membership checks find no retained entries. Retained membership
entries or missing authority for a live Product remain readiness failures, not
proof of a completed deletion.
Category-membership deletion still has an unresolved concurrent-write race that
can leave forward-only entries. An empty reverse index alone does not prove
complete removal.
GraphQL deletion uses the opaque Product node ID: `DeleteProductInput { id }`.
The same Product can be updated through GraphQL after Git push: its stored
repository and original source path are retained as provenance and determine
where the commit is written.

### Listing Products

The top-level `products` query and `Category.products` return bounded pages.
Use each opaque cursor with the same listing, namespace and category that
produced it. Continue a forward listing with `pageInfo.endCursor` as `after`
until `hasNextPage` is false. For backward listing, use
`pageInfo.startCursor` as `before` until `hasPreviousPage` is false.
Product PageInfo cursors match the first and last edges; both are null on an
empty page. If the listing cannot be verified, the query returns a retryable
readiness error rather than an incomplete page.

`Category.products` lists live memberships only. Its PageInfo cursors match
the first and last edge cursors; an empty page has null cursors and both
continuation flags false. Retired membership guards are not pagination
records. If a live membership cannot be verified, the query returns a
readiness error instead of a misleading page.

### Mutation admission

`createProduct` and `updateProduct` render the same manifest checks used by a
Git push before writing a commit. A pre-receive rejection returns the shared
`ADMISSION_REJECTED` error with `phase: PRE_RECEIVE` and does not move the
ref. After a Product commit, the synchronous committed-admission result is
authoritative: a denial or materialization failure returns
`ADMISSION_REJECTED` with `phase: POST_RECEIVE` and the commit SHA; a
concurrent replacement returns `CONFLICT`/`SUPERSEDED`. Retrying byte-identical
content re-admits the existing tip without making another commit.

`deleteProduct` has the same post-receive contract. If deleting the committed
manifest is denied or fails admission, it does not report deletion success or
start termination. For a rejected Product update, the previously accepted
specification remains served and `status.conditions` records
`AdmissionAccepted=False` with reason `AdmissionReportFailed`; a subsequent
accepted admission clears that condition.

---

## Spec Fields

`spec.title` is required; all other spec fields are individually optional. Constraints apply when an optional field is present.

| Field                  | Type                      | Constraint                                                                                                   |
|------------------------|---------------------------|--------------------------------------------------------------------------------------------------------------|
| `spec.title`           | string                    | Required; max 200 characters                                                                                 |
| `spec.categoryRef`     | object                    | If present, `categoryRef.name` is required                                                                   |
| `spec.tags`            | []string                  | No per-tag length constraint                                                                                 |
| `spec.media`           | []MediaDefinition         | Each entry: `fileRef.name` and `fileRef.kind` required                                                       |
| `spec.options`         | []ProductOptionDefinition | At most 32 bindings with unique stable keys and owned inline Choice definitions                            |
| `spec.lifecycle.state` | `Active` or `Retired`     | Defaults to `Active`; records private desired state. GraphQL uses `ACTIVE`/`RETIRED`. Publication and release eligibility are not implemented. |

### MediaDefinition

| Field              | Type   | Required                                 |
|--------------------|--------|------------------------------------------|
| `fileRef.name`     | string | yes — even when `fileRef.optional: true` |
| `fileRef.kind`     | string | yes                                      |
| `fileRef.optional` | bool   | no                                       |

### ProductOptionDefinition

| Field | Type | Required |
|-------|------|----------|
| `key` | string | Yes; unique within this Product |
| `inline.title` | string | Yes; nonblank, at most 200 Unicode code points |
| `inline.dataType` | `Choice` | Yes; GraphQL uses `CHOICE` |
| `inline.values` | list of `{key, title}` | Yes; may be empty, at most 256 choices |

Option and choice keys are exact lowercase DNS labels of 1–63 ASCII bytes.
Choice keys are unique within their option, and a Product may offer at most
4,096 choices in total. Choice titles are required nonblank text of at most
200 Unicode code points. Titles may repeat; edits and reordering do not change
member identity. Changing a key removes one member and adds another. Flat
`name`/string-value options, shared-definition references and other data types
are rejected rather than converted or normalized.

---

## Examples

| File                                                     | Outcome                                             |
|----------------------------------------------------------|-----------------------------------------------------|
| [examples/valid-product.md](examples/valid-product.md)   | Accepted — complete valid product                   |
| [examples/invalid-status.md](examples/invalid-status.md) | Rejected — `status` key is system-managed           |
| [examples/invalid-title.md](examples/invalid-title.md)   | Rejected — `spec.title` exceeds 200 characters      |
| [examples/invalid-media.md](examples/invalid-media.md)   | Rejected — `spec.media[0].fileRef.name` is required |

---

## Validation Error Format

Errors follow the pattern `validate: <field-path> <violation>`. Multiple violations are reported together in a single response separated by newlines. See the example rejections above for sample error messages.
