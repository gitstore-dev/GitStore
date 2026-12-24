# ProductVariant Spec Reference

**API Version**: `catalog.gitstore.dev/v1beta1`  
**Kind**: `ProductVariant`

A ProductVariant resource is a Markdown file with YAML frontmatter pushed to a GitStore repository. It represents a purchasable configuration of a parent `Product` with its own SKU, pricing rules, inventory policy, and optional media references.

---

## Envelope Fields

| Field        | Type   | Required      | Constraint                                |
|--------------|--------|---------------|-------------------------------------------|
| `apiVersion` | string | yes           | Must be `catalog.gitstore.dev/v1beta1`    |
| `kind`       | string | yes           | Must be `ProductVariant` (case-sensitive) |
| `metadata`   | object | yes           | See Metadata Fields                       |
| `spec`       | object | yes           | See Spec Fields                           |
| `status`     | —      | **forbidden** | System-managed; presence causes rejection |

---

## Metadata Fields

| Field                  | Type              | Required | Constraint                                                    |
|------------------------|-------------------|----------|---------------------------------------------------------------|
| `metadata.name`        | string            | yes      | DNS subdomain format                                          |
| `metadata.namespace`   | string            | yes      | Must match the repository's owning namespace                   |
| `metadata.labels`      | map[string]string | no       | Key prefix ≤ 253 chars; key name ≤ 63 chars; value ≤ 63 chars |
| `metadata.annotations` | map[string]string | no       |                                                               |

**Forbidden metadata fields** (read-only, system-assigned):
`uid`, `resourceVersion`, `generation`, `creationTimestamp`, `revision`, `ownerReferences`

## Lifecycle

GitStore identifies a variant by `apiVersion`, `kind`, resolved namespace, and
`metadata.name`; the file path is provenance only. Moving a variant file
preserves `metadata.uid`. Changing `spec` or the Markdown body increments
`metadata.generation` and `metadata.resourceVersion`. Path-only moves and
label/annotation-only edits preserve `generation` and increment
`resourceVersion`.

Removing the file requests foreground termination. The variant, its claims and
finalizers remain until guarded finalization; an accepted Git removal does not
mean finalization completed. Ordinary writes cannot edit a terminating variant
or clear its deletion marker. Protected controller status writes remain
separate from authored updates. Recreating the same identity requires completed
finalization and receives a new UID.

Protected status responses must match the requested namespace, name and UID,
preserve authored spec, body, generation, source revision, repository and
ownership, and either retain the version and status unchanged or advance the
resource version exactly once. A missing or
incoherent result returns retryable `PRODUCT_VARIANT_STATUS_UNAVAILABLE`, not
success. A status write already accepted by storage is not rolled back; read
the current version before retrying. Matching current pricing evidence is
reused without recompilation.

The controller distinguishes a missing Product from an unavailable or
unauthorized lookup. Missing Products produce `ProductResolved=False` and
leave option checks unknown; lookup failures retain retry work instead of
publishing absence. Lifecycle proposals include only controller-owned
conditions and the observed Product ID/version, preserve immutable bindings,
and do not depend transitively on the Product's own readiness. Pricing is
checked before lifecycle reads, which do not request monetary amounts.
The first positive Product observation also records the Product as the
variant's blocking owner in the same write that reserves the variant's
canonical option combination, so a variant is bound only to a Product that was
observed, and only one variant can hold a given combination. A variant that
races onto a Product that is terminating or removed converges to not resolved
through reconciliation and is never reported ready from stale evidence.

These states mean different things and are never combined:

| State | Meaning |
| --- | --- |
| Admitted (`AdmissionAccepted`) | The manifest passed validation; it says nothing about the parent. |
| Resolved and ready (`ProductResolved`, `OptionsAccepted`, `Ready`) | The parent exists, the selection is complete and unique, and pricing structure is valid. |
| Runtime price | Not selected here: `Ready` does not mean an applicable price, quote or stock exists. |
| Release eligibility | Not decided here: publication and sale rules are separate from variant readiness. |

ScyllaDB Namespace removal, including unversioned deletion, also blocks on
positively discovered native variants, even without a Repository link.
Malformed child identity prevents removal; this check does not need to parse
pricing or Markdown body. It does not by itself certify complete retained-data
coverage or enable native lifecycle operations.
Native projection verification retains incomplete or incompatible resource
envelopes, unknown retirement state and revoked live-source proof for retry,
even when discovery keys already match. It does not rewrite accepted authority.

---

## Spec Fields

All spec fields are individually optional unless noted otherwise. Constraints apply when the field is present.

| Field                  | Type   | Constraint                                                                                          |
|------------------------|--------|-----------------------------------------------------------------------------------------------------|
| `spec.title`           | string | Max 200 characters                                                                                  |
| `spec.sku`             | string/null | Omitted, null or empty means unassigned; non-empty values are exact, unique per namespace and immutable |
| `spec.productRef.name` | string | Required; name of the parent `Product` resource                                                     |
| `spec.selectedOptions` | list   | Optional; each entry must match a parent product option. Once the variant is bound to a Product, changing the selections is rejected (`SELECTION_CHANGE_UNSUPPORTED`); replacement is not implemented |
| `spec.pricing`         | object | Optional; see Pricing Fields                                                                        |
| `spec.inventory`       | object | Optional; see Inventory Fields                                                                      |
| `spec.media`           | list   | Optional; file references for catalog presentation                                                  |

Unassigned variants have no SKU lookup entry and expose `spec.sku: null` through
Admin GraphQL. Whitespace-only values are rejected; accepted SKU text is not
trimmed or case-normalized. Once assigned, a SKU cannot be changed, cleared or
omitted in a full replacement. First assignment requires guarded reservation;
ScyllaDB currently refuses ordinary first-assignment writes until that guarded
adapter is available.

SKU conflicts are explicit admission failures, not silent skips. A required
SKU lookup failure prevents admission acknowledgement. If Git has already
committed the source, that commit is retained; an admission failure does not
mean the Git write was rolled back.

Pre-receive validation checks changed variants against other manifests in the
same proposed Git tree for assigned-SKU and complete option-combination
collisions, including unchanged sibling manifests. Completeness uses the
proposed parent options when supplied, not an older stored parent. Reordering
selections does not create a different combination. Absent parents, incomplete
selections and parents without option axes do not establish combination
uniqueness through this check.

Changed assigned SKUs also receive an indexed check against stored variants
outside the proposed manifests. A retained or terminating variant keeps its
claim; removing its manifest does not free the SKU. Unavailable, missing or
inconsistent lookup evidence prevents acceptance rather than implying
availability. These checks do not reserve a claim or replace guarded
publication. Unchanged manifests and unassigned SKUs do not require SKU lookups.

Policy denials, terminating-parent targets and identity-allocation failures
also prevent acknowledgement. Rejected updates retain the last admitted
variant and its source provenance. After an operational failure is resolved,
admission can retry the retained commit without another Git write.
Follow-up projection reads must also return a complete identity matching the
requested namespace/name. Missing or inconsistent results cannot be reported
as success; a post-receive failure retains the accepted Git commit.
Committed admission must also acknowledge that exact resource and commit;
a no-op does not permit acknowledging a different commit.
If a required retained Git tree cannot be read, delivery remains pending.
Partial changed-file discovery cannot acknowledge successful projection;
retry uses the original accepted receive once its objects are available.

Known assigned-SKU changes and updates to an already terminating variant reject
the committed candidate before related resources are projected. A successful
identity lookup without a resource, UID or matching namespace/name is
unavailable evidence, not permission to allocate a replacement identity.

A confirmed missing parent Product remains a deferred dependency. A parent
lookup outage or a missing successful lookup result is not treated as absence
and prevents admission acknowledgement.

### Product Reference

| Field                 | Type   | Required | Constraint                       |
|-----------------------|--------|----------|----------------------------------|
| `productRef.name`     | string | yes      | Name of the parent `Product`     |
| `productRef.kind`     | string | no       | Defaults to `Product`            |
| `productRef.optional` | bool   | no       | Present for parity only; ignored |

### Selected Options

Each selected option entry must contain:

| Field   | Type   | Required | Constraint                               |
|---------|--------|----------|------------------------------------------|
| `optionKey` | string | yes | Exact stable key of a parent Product option |
| `valueKey` | string | yes | Exact stable key of an offered choice under that option |

At most 32 selections are allowed, with no repeated option key. Keys are
lowercase DNS labels of 1–63 ASCII bytes and are never inferred from titles,
SKU or list order. Local shape checks do not require the parent to exist;
membership is evaluated against the parent when available. Legacy `name` and
`value` fields are rejected, including when mixed with keyed fields.

Git and Admin pre-acceptance validation require Product read authority before
loading parent content. They reject unknown option keys and unoffered choice
keys with a `spec.selectedOptions` diagnostic. A Product created or edited in
the same candidate supplies the offered keys, regardless of file order.
The committed callback repeats the check before projecting resources or
reserving a SKU; rejection preserves previously admitted state and claims
without rolling back an accepted Git commit. A parent removed by the candidate
is a terminating target, not a missing dependency.

### Media Fields

| Field                       | Type   | Required | Constraint                                     |
|-----------------------------|--------|----------|------------------------------------------------|
| `media[*].fileRef.name`     | string | yes      | Name of the `File` resource                    |
| `media[*].fileRef.kind`     | string | no       | Defaults to `"File"`                           |
| `media[*].fileRef.optional` | bool   | no       | When `true`, admission succeeds if absent      |

### Pricing Fields (`spec.pricing.priceSet`)

| Field             | Type   | Required | Constraint                             |
|-------------------|--------|----------|----------------------------------------|
| `priceSet.name`   | string | yes      | Nonblank name when a price set is supplied |
| `priceSet.prices` | list   | no       | At most 64 `PriceTemplate` entries        |

Each `PriceTemplate` supports:

| Field                                   | Type     | Constraint                                                |
|-----------------------------------------|----------|-----------------------------------------------------------|
| `name`                                  | string   | Required within prices list                               |
| `currencyCode`                          | string   | ISO 4217 currency code                                    |
| `amount`                                | string   | Decimal string (e.g. `"9.99"`)                            |
| `priority`                              | integer  | Lower = higher priority                                   |
| `strategy.type`                         | string   | One of: `Fixed`, `FixedUnitPrice`, `Percentage`, `Tiered` |
| `validFromTime`                         | RFC 3339 | Null/omitted means unbounded; before `validUntilTime` if both set |
| `validUntilTime`                        | RFC 3339 | Null/omitted means unbounded; after `validFromTime` if both set |
| `quantity.min`                          | integer  | Must be ≤ `quantity.max`                                  |
| `quantity.max`                          | integer  | Must be ≥ `quantity.min`                                  |
| `eligibility.operator`                  | string   | `All` or `Any`                                            |
| `eligibility.constraints[*].name`       | string   | Optional documentation label; null is accepted             |
| `eligibility.constraints[*].expression` | string   | Boolean CEL expression checked against the static pricing profile |

Amounts must be YAML strings, for example `amount: "9.99"`, not numeric
scalars. Accepted decimal text is preserved without float conversion or
rounding. Pricing names and expressions must also be strings; Boolean
expressions must be quoted, such as `expression: "true"`. Quantity bounds and
priority must be integers, not fractional numbers. Omitted `quantity.min` and
`priority` retain zero defaults; explicit null is rejected for those fields.
Omitted or null `quantity.max` remains unbounded.
Each price permits at most 16 constraints, each with at most 4,096 UTF-8 bytes
of expression text. The schema provides local character/count bounds; admission
also checks byte length and the supported static expression rules.

Pricing field names are case-sensitive. Unknown fields in pricing and its
nested price-set, template, quantity, strategy, eligibility and constraint
objects are rejected, not silently ignored. Git and Admin validation report
the offending field before checking expressions; for example, `Constraints`
is not an alias for `constraints`.

### Inventory Fields (`spec.inventory`)

| Field               | Type    | Constraint                                  |
|---------------------|---------|---------------------------------------------|
| `managed`           | boolean | Whether stock is tracked                    |
| `policy`            | string  | One of: `""` (default), `Deny`, `Backorder` |
| `stockLocationRefs` | list    | References to stock location resources      |

---

## Status (system-managed)

The `status` block is written by the admission controller and must not be authored.

| Field                       | Meaning                                                                                                      |
|-----------------------------|--------------------------------------------------------------------------------------------------------------|
| `status.observedGeneration` | Tracks the latest admitted `metadata.generation`; generation increments when `spec` or Markdown body changes |
| `status.conditions`         | List of named conditions (see below)                                                                         |
| `status.resolved`           | Computed summaries populated at admission                                                                    |

### Conditions

| Type                | `True` means                                     | `False` means                           |
|---------------------|--------------------------------------------------|-----------------------------------------|
| `AdmissionAccepted` | Variant stored successfully                      | Storage failure                         |
| `ProductResolved`   | Parent product found in datastore                | Parent not yet stored (deferred)        |
| `OptionsAccepted`   | Selected keys match offered parent option/choice keys | Unknown option or choice key encountered |
| `PricingAccepted`   | All CEL expressions are syntactically valid      | At least one expression failed to parse |
| `MediaAccepted`     | All referenced files passed admission checks     | A media `fileRef` is invalid or missing |

`ProductResolved=False` is expected when a product and its variants are pushed in the same commit. The admission controller stores both; a reconciler loop resolves the product reference asynchronously.

Parent creation and option changes durably schedule affected variants for
reconciliation, including variants that still await their first parent.
Dependency discovery and pending work survive controller restarts. These
notifications do not themselves establish ownership or readiness: current
parent identity and status-write guards remain authoritative.

### Resolved Fields

`status.resolved` holds admission-time summaries for efficient storefront queries:

```yaml
status:
  resolved:
    product:
      name: my-t-shirt
      uid: 01932f4a-...
    priceSet:
      name: multi
      hash: sha256:...
      priceCount: 2
      compiledExpressions: 1
      currencies: [USD, EUR]
      strategies: [fixed]
    inventory:
      managed: false
      availableQuantity: 0
      policy: ""
    media:
    - fileRef:
        name: product-hero
        kind: File
      url: https://cdn.example.com/products/my-t-shirt/hero.jpg
```

---

## Minimal Example

```markdown
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: my-t-shirt-red-m
  namespace: my-store
spec:
  title: My T-Shirt - Red, Medium
  sku: TSHIRT-RED-M
  productRef:
    name: my-t-shirt
  selectedOptions:
  - optionKey: colour
    valueKey: red
  - optionKey: size
    valueKey: m
  pricing:
    priceSet:
      name: default
      prices:
      - name: usd
        currencyCode: USD
        amount: "19.99"
        priority: 0
        strategy:
          type: Fixed
  inventory:
    managed: true
    policy: Deny
  media:
  - fileRef:
      name: product-hero
      kind: File
      optional: true
---

Red Medium variant of the My T-Shirt product.
```

---

## Single-pass catalog authoring

GitStore allows an entire catalog to be pushed in one commit. You can push a `Product` and all its `ProductVariant` files together:

```
catalog/
  products/
    my-t-shirt.md       # kind: Product
  variants/
    my-t-shirt-red-m.md # kind: ProductVariant
    my-t-shirt-blue-l.md
```

The admission controller derives create, update, delete, and move operations by comparing the old and new commit. When it encounters a variant whose `productRef` points to a product that is not yet in the datastore (because it is also being admitted from the same push), it stores the variant with `ProductResolved=False` and resolves the reference asynchronously. No multi-step workflow is required.

The same single-pass model applies to co-pushed `CategoryTaxonomy` and `Collection` resources.

File paths are not resource identity. Moving a variant file while keeping the same `apiVersion`, `kind`, namespace, and `metadata.name` preserves `metadata.uid`. Deleting a variant removes it from GraphQL reads after admission; adding the same identity again in a later commit creates a new UID.

---

## Validation Errors

Errors follow the pattern `validate: <field-path> <violation>`.

| Condition                             | Error message pattern                                         |
|---------------------------------------|---------------------------------------------------------------|
| Wrong `apiVersion`                    | `validate: apiVersion must be "catalog.gitstore.dev/v1beta1"` |
| Wrong `kind`                          | `validate: kind must be "ProductVariant"`                     |
| Missing `metadata.name`               | `validate: metadata.name is required`                         |
| Missing `spec.title`                  | `validate: spec.title is required`                            |
| Missing `spec.productRef.name`        | `validate: spec.productRef.name is required`                  |
| Media `fileRef.name` missing or empty | `validate: spec.media[N].fileRef.name is required`            |
| Media `fileRef.kind` missing or empty | `validate: spec.media[N].fileRef.kind is required`            |
| `status` key present                  | `validate: "status" is a system-managed field`                |
