# GitStore GraphQL API Reference

This reference documents the current GraphQL contract exposed by `gitstore-api`.

Catalogue reads are GraphQL-first. Catalogue writes are Git-driven today: author Markdown/frontmatter resources, commit them, and push through Git Smart HTTP. Product (`createProduct`, `updateProduct`, `deleteProduct`), ProductVariant (`createProductVariant`, `updateProductVariant`, `deleteProductVariant`), Category (`createCategory`, `updateCategory`, `deleteCategory`) and Collection (`createCollection`, `updateCollection`) GraphQL mutations commit to Git on the caller's behalf and return only their own admitted revision. Collection deletion is not yet available over GraphQL.

## Public discovery

`GET /.well-known/gitstore` is available only on an enabled Admin listener.
The public document lists configured endpoints and optional capabilities; it
does not grant access or reveal authorization policy. Configure the external
addresses and proxy allowlist separately from listener addresses.

GitStore-defined enum values in this JSON document use lowercase snake_case,
such as `oidc`, `available` and `loopback`. OIDC/OAuth metadata retains its
protocol-defined values. GraphQL field names and enum values are unchanged.

Self-review is listed only when `admin.self-access-review@1` is in the
publication floor and the selected authorization provider supplies a valid
capability description. Its `selfAccessReview` object contains the supported
action/selector pairs and whether additional context is required. Provider
identity, policy contents and resource visibility are never included in the
self-review descriptor. If a serving replica lacks the configured floor, it
stays unready rather than publishing or serving a misleading capability. A
descriptor has this shape:

```json
{
  "selfAccessReview": {
    "feature": "admin.self-access-review@1",
    "supportedChecks": [
      {
        "action": "product.list",
        "selector": "in_namespace",
        "contextRequired": false
      }
    ]
  }
}
```

Public selector values are `id`, `namespace_path`, `in_namespace` and `omitted`.
These discovery labels do not rename the GraphQL target fields `namespacePath`
and `inNamespace`, or change the canonical authorization action names.

## Translations

Translation admission and reads are disabled by default and require compatible,
explicit activation. The implemented behavior is validation/resolution only:
there is no localized application or Storefront locale selection. See
[Translation authoring](storage-groups/translations.md) for executable manifest
examples, locales, eligible targets and exact body semantics.

On an enabled Admin deployment, `translation(by:)` returns one source and
`translations(namespace:, first:, after:, last:, before:)` uses the ordinary
Relay connection (`edges`, `pageInfo`). Connection metadata does not carry a
resource version; each resource's `metadata.resourceVersion` identifies that
resource. `watchTranslations` supplies durable event cursors independently.

Public status exposes only `conditions`, `observedGeneration`,
`lastAppliedRevision` and `resolved`. The applied revision belongs to the
Translation source; it is not evidence that target content was changed.
Current reads guard freshness and mask stale Ready without exposing private
target evidence. Authored enum spelling and GraphQL enum projection remain
distinct; GraphQL condition statuses use `TRUE`, `FALSE` and `UNKNOWN`.

Controller status and binding writes use input/payload mutation contracts:
`updateTranslationStatus(input: UpdateTranslationStatusInput!):
UpdateTranslationStatusPayload!` and
`bindTranslationTarget(input: BindTranslationTargetInput!):
BindTranslationTargetPayload!`. They require enrolled controller authority and
source/binding preconditions, not only a human read grant.

`scanTranslationDependents(target:, limit:, continuation:)` is an explicit
bounded controller scan returning `TranslationDependentScan { items,
continuation }`. It is not a Relay connection: its opaque continuation may
advance even when an inspected physical page produces no items. It does not
add `first`/`after` arguments or edge cursors to that helper.

## Endpoint

This page describes Admin. Storefront has an isolated schema at
`http://localhost:4001/storefront/graphql` and a playground at
`http://localhost:4001/storefront/playground`. Until publication and target
binding are implemented, every accepted Storefront request returns HTTP 503
with `STOREFRONT_UNAVAILABLE`, no data and `Cache-Control: no-store`.
Admin/root operational paths are independent of that unavailability.
These are native listener defaults; Compose publishes Storefront on host 4100.

| Item         | Value                              |
|--------------|------------------------------------|
| GraphQL URL  | `http://localhost:4000/admin/graphql`    |
| Playground   | `http://localhost:4000/admin/playground` |
| Method       | `POST`                             |
| Content type | `application/json`                 |

### Internal identity mail

When the development notification provider is enabled, the Admin listener
accepts `POST /internal/notifications/mail` with `Content-Type: application/json`
and the privately injected `GitStore-Mail-Key` header. This is an internal
HTTP courier adapter, not a GraphQL mutation or a Storefront endpoint.

The JSON message contains `recipient`, `subject`, `body`, optional `html_body`,
`template_type` and optional `message_type` (`email`). Optional native template
data/request headers are discarded. Delivery is bounded by configured body,
concurrency and deadline limits.

| Status | Meaning |
|---|---|
| `204` | Development catcher accepted the message |
| `400` / `413` / `415` | Invalid message / oversized body / unsupported content type |
| `401` / `405` | Invalid mail credential / unsupported method |
| `503` | Provider failure, timeout or saturation; native courier may retry |
| `404` | Adapter disabled, or request sent to Storefront |

Responses never include message content or setup/verification secrets.
Duplicate delivery is possible; acceptance is not an exactly-once guarantee.
See [notification configuration](configuration.md#notifications) for private
routing, the development TLS boundary and upstream logging limitations.

Directory contact facts are resolved by immutable subject, not recipient
email. A previous verified address is retained while a replacement remains
unverified; an old-address bounce does not suppress a newly verified
replacement. Initial deliverability defaults to false without a trusted
observation. Consent changes are server-timestamped, and bounce/timestamp-only
updates do not advance generation. Contact writes retain the external
provider's best-effort concurrency and privileged-Admin bypass limitations.
This contact capability does not add a public mail or contact HTTP endpoint.

## Type and input conventions

GraphQL names describe their role; not every object is a persisted resource.
Use the schema's defaults and field types rather than adding an envelope to
every input or response.

| Contract family | Naming and shape | Intentional distinctions |
|---|---|---|
| Resource representations | Concrete kinds such as `Repository`, `Namespace`, `Product`, `Category`, `Collection`, `ProductVariant`, `File`, and RBAC resources expose `apiVersion`, `kind`, `metadata`, `spec` and `status`, plus opaque `id` where supported. | GraphQL type names need not equal manifest discriminators: `Category.kind` is `CategoryTaxonomy`. An envelope does not imply a supported GraphQL write operation. |
| Identity representations | `Staff`, `Customer` and `ServiceAccount` expose `id`, `apiVersion`, `kind`, `metadata` and identity fields. | No synthetic `spec` or `status`. `Actor` is the shared identity interface; `User` adds human fields. Customer creation remains owned by the external identity provider. |
| Resource-oriented writes | `Create<Kind>Input` and resource-replacement `Update<Kind>Input` carry defaulted, non-null `apiVersion`/`kind`, required `metadata`, and the writable content for that resource. | Catalog/infrastructure/RBAC inputs use `spec`; `CreateStaffInput` keeps `fullName`, `primaryEmail`, `groups` alongside metadata; `CreateServiceAccountInput` keeps `publicKeys` there. Output-only fields do not become writable. |
| Targeted operations | `<Action>Input` contains the target and only the arguments needed by the operation. | `UpdateUserInput` is a human-field patch, not a resource replacement. Its opaque `id` selects Staff or Customer; omitted fields stay unchanged. Delete/lookup by ID, lifecycle, group, status, finalizer, publication and invitation operations do not need a full resource envelope. |
| Transient requests/results | `TokenRequest` and `SubjectAccessReview` use versioned request/result envelopes with `spec` and `status`. | They are not persisted resources and gain no resource lifecycle or CRUD API. OAuth/OIDC `TokenResponse`, login and refresh inputs retain their protocol-oriented fields without an envelope. |
| Transport and helpers | `<Action>Payload`, `<Kind>Connection`, `<Kind>Edge`, `PageInfo`, selectors such as `ActorBy`, and watch-event wrappers carry operation/pagination/selection/event data. | Payloads wrap results, not duplicate resource envelopes. Nested specs, statuses, references, keys, lifecycle/contact values and scalars are values, not independent resources. Watch events wrap a resource or tombstone and cursor rather than becoming resources themselves. |

ServiceAccount rotation/deletion retain their existing name-based metadata
envelopes; rotation's `add`/`removeKids` fields describe a key operation, not a
replacement identity. Token issuance also uses metadata to match the
authenticated assertion's account. Every ServiceAccount operation rejects
any non-null namespace. By contrast, access reviews deliberately have no
metadata: they evaluate a request and do not allocate a resource identity.

`CreateStaffInput` defaults to
`apiVersion: "authentication.gitstore.dev/v1beta1"` and `kind: "Staff"`;
explicit unsupported values fail with `BAD_USER_INPUT` before directory writes.
`metadata.name` is the username, not an email alias. Human scope remains
cluster-wide; a nonempty `metadata.namespace` is rejected. Shared metadata
fields do not imply that every identity provider can edit or persist them.

Human mutation payloads deliberately retain the common `actor` result key,
except invitation/create payloads that return `staff`. Group operations can
return a workload actor; human-field patches and lifecycle/contact operations
cannot. Keep concrete human selections under `... on User` or concrete-kind
fragments rather than assuming every `Actor` has contact fields.

### Client coordination

Staff creation now accepts explicit version/kind discriminators. Existing
GraphQL documents and variable objects that omit them continue to use schema
defaults; there are no renamed operations, moved fields or deprecated aliases.
Regenerate typed clients from the updated Admin SDL when adopting those fields,
and deploy the server schema before sending explicit discriminators: an older
server rejects unknown input fields. Direct Go model/resolver callers must set
both fields because GraphQL defaults are applied only during GraphQL coercion.
Only the supported explicit discriminators are accepted.

ServiceAccount create, rotate, delete and token-issuance inputs now validate
their discriminators instead of silently ignoring them. Migrate explicit
`gitstore.dev/v1alpha1` or `gitstore.dev/v1beta1` values to
`authentication.gitstore.dev/v1beta1`, or omit the discriminator fields to use
schema defaults. Use `kind: "ServiceAccount"` for account operations and
`kind: "TokenRequest"` for token issuance. Update clients before rolling out
this validation; the corrected values and omitted form also work with the
previous server. Unsupported values return `BAD_USER_INPUT` without issuing
tokens or creating, rotating or deleting an account.

The in-repository invitation example sends the explicit envelope; integration
Staff callers omitting it exercise the defaulted form. The shipped
`gitctl enroll-serviceaccount` operation, ServiceAccount integration callers
and direct resolver tests use the corrected version. Controller token
requests already use that version. No commerce-admin client operations are
shipped in this source tree. Independently delivered clients
should regenerate their Admin types and coordinate schema rollout, without
inventing legacy wrappers. No datastore migration is needed. Other resource,
patch, OAuth/OIDC and payload contracts are unchanged. During mixed-server
rollouts, keep omitting the new fields until all serving replicas support them.
These Admin conventions do not add catalog capabilities to Storefront.

## Authentication

Admin introspection requires an authenticated principal. The endpoint selector
in either playground clears headers and closes subscriptions when changing
endpoints; enter credentials again for the selected Admin URL. Cross-origin
playground use requires the endpoint's configured CORS allow-list.

Public read access depends on resolver and deployment policy. Protected mutations require a JWT bearer token:

```http
Authorization: Bearer <token>
```

GitStore delegates OAuth2/OIDC federation to external identity providers. The GraphQL `login`
mutation is a local-provider convenience for the configured `simple` AuthN provider and returns
an OIDC-style token payload. The `oidc` AuthN chain entry verifies externally issued tokens;
`oidc-jwt` is the runtime authentication-method and diagnostic identifier, not a chain selector.

Login:

```graphql
mutation Login {
  login(input: { username: "admin", password: "<password>" }) {
    token {
      accessToken
      tokenType
      expiresIn
      refreshToken
      scope
      idToken
    }
  }
}
```

Refresh:

```graphql
mutation RefreshToken {
  refreshToken(input: { refreshToken: "<refresh-token>" }) {
    token {
      accessToken
      tokenType
      expiresIn
      refreshToken
      scope
      idToken
    }
  }
}
```

Logout:

```graphql
mutation Logout {
  logout {
    success
  }
}
```

`scope` requests are currently unsupported for the local `simple` provider; send no scope to
avoid a validation error.

## Operation Summary

### Queries

| Operation                                  | Purpose                                 |
|--------------------------------------------|-----------------------------------------|
| `node(id: ID!)`                            | Fetch one Relay node by global ID       |
| `nodes(ids: [ID!]!)`                       | Fetch multiple Relay nodes by global ID |
| `admissionReport(by: AdmissionReportBy!)`  | Fetch one retained admission attempt |
| `actor(by: ActorBy!)`                      | Fetch a Staff, Customer or ServiceAccount |
| `actors(...)`                             | List the configured identity directory |
| `serviceAccounts(...)`                    | List authoritative ServiceAccounts independently of UserDir |
| `namespace(by: NamespaceBy!)`              | Fetch one namespace                     |
| `namespaces(...)`                          | List namespaces                         |
| `repository(by: RepositoryBy!)`            | Fetch one repository                    |
| `repositories(namespace: String!, ...)`    | List repositories in a namespace        |
| `product(by: ProductBy!)`                  | Fetch one product resource              |
| `products(namespace: String!, ...)`        | List products in a namespace            |
| `productVariant(by: ProductVariantBy!)`    | Fetch one product variant resource      |
| `productVariants(namespace: String!, ...)` | List product variants in a namespace    |
| `category(by: CategoryBy!)`                | Fetch one category resource             |
| `categories(namespace: String!, filter, ...)` | List categories in a namespace, or the subtree below one category |
| `collection(by: CollectionBy!)`            | Fetch one collection resource           |
| `collections(namespace: String!, ...)`     | List collections in a namespace         |
| `file(by: FileBy!)`                        | Fetch one File resource                 |
| `files(namespace: String!, ...)`           | List Files in a namespace               |

### Mutations

| Operation                                                     | Purpose                                                                                                                                                                              |
|---------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `login(input: LoginInput!)`                                   | Create an OIDC-style token response for local providers                                                                                                                              |
| `logout`                                                      | End the current session                                                                                                                                                              |
| `refreshToken(input: RefreshTokenInput!)`                     | Exchange a refresh token for a new OIDC-style token response                                                                                                                         |
| `createNamespace(input: CreateNamespaceInput!)`               | Create a namespace                                                                                                                                                                   |
| `deleteNamespace(input: DeleteNamespaceInput!)`               | Delete an empty namespace                                                                                                                                                            |
| `createRepository(input: CreateRepositoryInput!)`             | Create a repository in a namespace                                                                                                                                                   |
| `deleteRepository(input: DeleteRepositoryInput!)`             | Delete a repository and its storage                                                                                                                                                  |
| `createProduct(input: CreateProductInput!)`                   | Commit a new Product manifest to the namespace's `gitstore-system` repository |
| `updateProduct(input: UpdateProductInput!)`                   | Commit a Product update at its admitted source repository/path |
| `deleteProduct(input: DeleteProductInput!)`                   | Start guarded foreground Product termination |
| `createProductVariant(input: CreateProductVariantInput!)`     | Commit a new ProductVariant manifest to the namespace's `gitstore-system` repository |
| `updateProductVariant(input: UpdateProductVariantInput!)`     | Commit a ProductVariant update at its admitted source repository/path |
| `deleteProductVariant(input: DeleteProductVariantInput!)`     | Start guarded foreground ProductVariant termination |
| `completeProductDeletion(input: CompleteProductDeletionInput!)` | Controller-only completion of Product termination |
| `createCollection(input: CreateCollectionInput!)`             | Commit a new Collection manifest to the namespace's `gitstore-system` repository; returns this request's own admitted revision without waiting for membership evaluation |
| `updateCollection(input: UpdateCollectionInput!)`             | Commit a Collection update at its admitted source repository/path. Omitted `body` preserves the Markdown body, an empty string clears it; `metadata.resourceVersion` is an optional precondition, and concurrent writers are retried or reported as `CONFLICT` |
| `createCategory(input: CreateCategoryInput!)`                 | Create a category by committing its manifest to the namespace's `gitstore-system` repository                                                                                         |
| `updateCategory(input: UpdateCategoryInput!)`                 | Update a category by committing to the repository and path it was admitted from                                                                                                      |
| `deleteCategory(input: DeleteCategoryInput!)`                 | Start foreground deletion of a category by removing its manifest from Git                                                                                                            |
| `completeCategoryDeletion(input: CompleteCategoryDeletionInput!)` | Controller-only completion of a terminating category's deletion                                                                                                                  |
| `updateCollectionStatus(input: UpdateCollectionStatusInput!)` | Controller-only guarded write of a Collection's `MembersResolved`/`Ready` conditions, `resolved.memberCount` and `resolved.evaluation`, and allocates the next `membershipAttempt` (it must exceed the previous one; a published `evaluation` must be an allocated attempt and never regresses). Requires `collection.status.write` and a current `resourceVersion` (stale writes return `CONFLICT`); admission-owned conditions and all other fields are preserved, spec and generation are never touched, an unchanged result does not advance `resourceVersion`, and the write needs no active Namespace or Repository |
| `applyCollectionMembership(input: ApplyCollectionMembershipInput!)` | Controller-only write of one bounded batch (at most 250 `add`/`remove` Product Relay IDs; `uid` is the Collection Relay ID) of derived membership rows for the attempt allocated through `updateCollectionStatus`. Requires `collection.membership.write`; an evaluation that is not the allocated attempt returns `CONFLICT`, a Collection ID that no longer matches returns `NOT_FOUND`, a replayed batch writes nothing and the payload reports `rowsWritten`. Rows are visible to readers only after the evaluation is published. When earlier attempts were abandoned (the attempt exceeds the published evaluation by more than one) the call also rolls back what they left, one bounded step per call (rows it changes count in `rowsWritten`); `updateCollectionStatus` then refuses to publish that attempt with `FAILED_PRECONDITION` (`MEMBERSHIP_ROLLBACK_PENDING`) until the rollback is complete, and further batches (an empty one suffices) finish it |
| `deleteCollection(input: DeleteCollectionInput!)`             | Start foreground deletion of a Collection by removing its manifest from Git; returns the terminating Collection and `ResourceDeletionOutcome` (`TERMINATION_STARTED` or `ALREADY_TERMINATING`) without waiting for final removal |
| `completeCollectionDeletion(input: CompleteCollectionDeletionInput!)` | Controller-only fenced completion of a terminating Collection. Requires `collection.purge`, the exact `namespace`, `name`, `resourceVersion` and node `id`; closes the owner fence, runs a fresh blocker check (`BLOCKING_DEPENDENTS_PRESENT`, retryable), removes the controller finalizer and, when no other finalizer remains, the Collection and its membership rows. A missing Collection returns a null `id` (replay); a UID or version mismatch returns `CONFLICT`; a Collection that is not terminating returns `COLLECTION_NOT_TERMINATING` |
| `updateCategoryStatus(input: UpdateCategoryStatusInput!)`     | Controller-only partial-merge write to a CategoryTaxonomy's `.status` sub-resource                                                                                                   |
| `updateNamespaceStatus(input: UpdateNamespaceStatusInput!)`   | Controller-only partial-merge write to a Namespace's `.status` sub-resource                                                                                                          |
| `updateProductStatus(input: UpdateProductStatusInput!)`       | Controller-only partial-merge write to a Product's `.status` sub-resource, including `resolved.category` (`{name, uid}`) and its declarative `CategoryTaxonomy` owner-reference sync |
| `updateProductVariantStatus(input: UpdateProductVariantStatusInput!)` | Guarded Variant status and API-owned pricing revalidation; available with the in-memory backend |
| `updateRepositoryStatus(input: UpdateRepositoryStatusInput!)` | Controller-only partial-merge write to a Repository's `.status` sub-resource                                                                                                         |
| `updateResourceStatus(input: UpdateResourceStatusInput!)`     | Generic status write reserved for custom resources and the legacy kinds that predate dedicated status mutations; core resources use their own typed mutation. Not a dynamic custom-resource runtime |

### Subscriptions

| Operation                                                                                                 | Purpose                                                                            |
|-----------------------------------------------------------------------------------------------------------|------------------------------------------------------------------------------------|
| `watchCategories(namespace: String, selector: LabelSelectorInput, resourceVersion: String)`               | List-then-watch stream of `CategoryTaxonomy` changes                               |
| `watchNamespaces(resourceVersion: String, selector: LabelSelectorInput)` | Cluster-scoped durable Namespace watch |
| `watchRepositories(namespace: String, selector: LabelSelectorInput, resourceVersion: String)` | Durable Repository watch |
| `watchProducts(namespace: String, selector: LabelSelectorInput, resourceVersion: String)` | Durable Product watch |
| `watchProductVariants(namespace: String, selector: LabelSelectorInput, resourceVersion: String)` | Durable ProductVariant watch |
| `watchCollections(namespace: String, selector: LabelSelectorInput, resourceVersion: String)` | Durable Collection watch |
| `watchFiles(namespace: String, selector: LabelSelectorInput, resourceVersion: String)` | Durable File watch |
| `watchResources(kind: String!, namespace: String, selector: LabelSelectorInput, resourceVersion: String)` | Generic durable watch for registered kinds; unsupported kinds fail closed |

## Relay IDs

Types that implement `Node` expose opaque global IDs. Treat IDs as opaque strings and pass them back unchanged to `node`, `nodes`, selectors, filters, and mutation inputs typed as `ID`.

Human-readable selectors use namespace paths:

```graphql
query {
  product(
    by: {
      namespacePath: {
        namespace: "gitstore-test"
        name: "macbook-pro"
      }
    }
  ) {
    id
  }
}
```

## Query Operations

### deploymentConfiguration

```graphql
query {
  deploymentConfiguration {
    apiVersion kind metadata { name }
    status {
      observedGeneration lastAppliedRevision
      conditions { type status lastTransitionTime reason message }
      resolved { entries { key state missingFields } }
    }
  }
}
```

An authenticated caller needs the cluster-scoped
`deployment.configuration.read` action. A denial returns a null field and
`FORBIDDEN` before configuration is collected. Entries describe the presence
of the authentication, authorization and user-directory providers, discovery
profile, advertised endpoint settings and notification settings. States are
`CONFIGURED`, `MISSING`, or `DISABLED`; `missingFields` contains only safe,
relative setting names. A missing credential can make notification `MISSING`
without naming it. No setting values, secret references or private addresses
are returned. `Configured` may be `UNKNOWN` when an observation is unavailable.
This computed view has no persisted metadata, generation or applied revision.
See [deployment configuration access](authorization.md#deployment-configuration-access).

### deploymentDiagnostics

```graphql
query {
  deploymentDiagnostics {
    apiVersion
    kind
    status {
      conditions { type status lastTransitionTime reason message }
      resolved {
        softwareVersion
        buildRevision
        adminSchemaDigest
        publicationRevision
        metadataRefresh { configured fresh expired pending failed degraded }
        components { id conditions { type status lastTransitionTime reason message } }
        providers { authn authz userdir }
      }
    }
  }
}
```

This Admin query requires an authenticated, unexpired principal and the cluster-scoped
`deployment.diagnostics.read` action, even with an allow-all provider.
Authorization occurs before diagnostic probes, with principal expiry checked
again after authorization completes. A denied field is null with `FORBIDDEN`
and does not disclose diagnostic details. Untrusted authorization-provider
errors return `AUTHORIZATION_UNAVAILABLE` with `retryable: true`, without
provider messages or extensions; typed admission errors retain their standard
error envelope. See
[deployment diagnostics access](authorization.md#deployment-diagnostics-access)
for an explicit grant and wildcard behavior.

The bounded, redacted result reports current component health conditions,
software and build identity, a digest of the Admin schema and provider-plane
identifiers. The `git_transport` condition reports connectivity to the Git
service, not the readiness of the Git service's own dependencies; an unavailable
observation is `UNKNOWN`. The provider identifiers do not expose policy, group
membership, credentials or provider configuration and do not imply that a
provider supports any particular feature. `apiVersion` identifies the resource
contract, not the deployed software version.

The result contains at most 32 components and 16 AuthN provider identifiers.
If health observations are empty, exceed 32 components, or contain an unsafe
component identifier, the result instead reports `admin-api` as `UNKNOWN`.
The query has a three-second overall deadline, with up to two seconds for
authorization and up to one second for the health probe; an earlier request
deadline also applies. Provider identification shares the overall deadline.

Condition `lastTransitionTime` records when this API instance first observed
the current status, or observed it change. It is not a persisted or
deployment-wide transition history: replicas may disagree, restarts reset it,
and transitions between observations can be missed. If a component disappears
and later reappears, its first new observation starts a new interval.

`publicationRevision` identifies this instance's current usable discovery
document. It is null when discovery is disabled, invalid or its metadata has
expired and the snapshot has not yet been refreshed. `metadataRefresh` reports
local aggregate source counts without fetching providers: `fresh`, `expired`,
and `pending` sum to `configured`. `pending` means no successful metadata
observation exists. `failed` counts sources whose latest refresh failed,
excluding shutdown cancellation, and can overlap any of those three counts;
a failure can retain fresh metadata until expiry. `degraded` is true if any
source is pending, expired, or failed. Startup pending is intentionally degraded
until the first successful fetch; this flag is not deployment readiness. A null
observation means it is unavailable, including when discovery profile or
required-feature floor validation fails, not healthy or disabled. No source addresses or credentials
are returned. Diagnostics permission does not grant access to configuration.

### admissionReport

```graphql
admissionReport(by: AdmissionReportBy!): AdmissionReport
```

`AdmissionReportBy` is an `@oneOf` selector: supply `id` or
`namespacePath: { namespace, name }`, as with other namespaced single-item
queries. The name is the report's `metadata.name`.

```graphql
query InspectAdmissionReport($by: AdmissionReportBy!) {
  admissionReport(by: $by) {
    id metadata { name namespace resourceVersion }
    spec { executionId batchId attempt target { ref commit previousCommit } }
    status { resolved {
      state conclusion summary expiresAt diagnosticsSnapshot
      counts { diagnosticsKnown diagnosticsRetained diagnosticsOmitted diagnosticsIncomplete }
      diagnostics(first: 16) {
        edges { cursor node { reason message level file field region { startLine startColumn endLine endColumn } } }
        pageInfo { endCursor hasNextPage }
      }
    } }
  }
}
```

Pass `{ "by": { "id": "<opaque-report-id>" } }` or
`{ "by": { "namespacePath": { "namespace": "demo", "name": "<report-name>" } } }`.
Reads require both `admissionReport.read` and current `repository.read` access.
Generic `node` and `nodes` reads enforce the same permissions. Missing, expired
or replaced namespace/repository lifetimes are unavailable.

Reports are datastore-only `admission.gitstore.dev/v1beta1` observations, with
terminal retention of 90 days. Completion describes admission, not Git ref
acceptance or controller readiness; queued/in-progress reports have no conclusion.
Report producers are not activated yet, so ordinary pushes and mutations do not
create these reports. There is no public report write or Git-authored manifest.

Terminal reports can include one immutable diagnostic snapshot. Diagnostics are
paginated values, not independently addressable resources; reads recheck both
permissions. Use `first`/`after` or `last`/`before` (1–100 items, default 50).
A page can contain fewer items to stay within the 64 KiB finding-content budget.
Cursors belong to the report, snapshot and caller; an unavailable snapshot returns
`SNAPSHOT_EXPIRED`. Snapshots retain at most 1,000 findings and 1 MiB of finding
content; counts distinguish known, retained and omitted findings. Reports without
a snapshot return `diagnosticsSnapshot: null`, an empty connection and
`diagnosticsIncomplete: true`; an empty connection alone does not establish that
admission had no findings.


A terminal report with a published snapshot also supports a complete SARIF 2.1.0
representation through the same selector:

```graphql
query AdmissionSARIF($by: AdmissionReportBy!) {
  admissionReport(by: $by) { sarif }
}
```

`sarif` is a JSON object containing one run for the pinned attempt. It preserves
retained finding order, severity and valid source regions; artifact paths are
escaped relative URIs. `runs[0].properties.gitstore` has contract `version: 1`,
report/execution/attempt identity, snapshot digest, conclusion, exact ref and
commit/previous commit, deletion state and the report's unit/diagnostic counts.
Check conclusion, omitted counts and incomplete state even when `results` is
empty. An absolute repository URI is not retained in reports, so revision facts
stay in these properties and `versionControlProvenance` is omitted.

The read rechecks current report/repository access before reading and before
returning findings. It has a five-second deadline, an 8 MiB document ceiling and
two active reads per API process. The default query work budget permits one
SARIF representation per operation, including aliases and generic node reads.
`FAILED_PRECONDITION` diagnostics identify `REPORT_NOT_COMPLETED`,
`SNAPSHOT_EXPIRED`, `SARIF_BUSY`, `SARIF_TIMEOUT` or `SARIF_TOO_LARGE`.
Missing or corrupt pages fail explicitly; they never become an empty clean run.

Report discovery uses `admissionReports(namespace:, first:, after:, last:, before:, query:)`
with default 50/max 100 results and creation-time/UID order. A blank query covers
a fixed 24-hour window. An exact repository/revision query covers all
still-readable reports: terminal retention begins at completion, and queued or
in-progress reports remain readable. Use quoted exact terms:

```graphql
query FindAdmission($namespace: String!, $query: String!, $after: String) {
  admissionReports(namespace: $namespace, query: $query, first: 20, after: $after) {
    edges { cursor node { id status { resolved { state conclusion summary } } } }
    pageInfo { hasNextPage endCursor }
  }
}
```

For example, use the API-provided opaque Repository ID (the Repository's `id`
or `metadata.uid`), not a raw UID:
`spec.repositoryRef.uid:"<repository-id>" spec.target.commit:"<full-oid>"`.
Use `spec.target.previousCommit` for a deleted revision; an optional exact
`spec.target.ref` narrows either route. Explicit `AND` is also accepted. Other
terms/combinations fail explicitly. Discovery requires `admissionReport.list`;
each result also requires current report and repository read access. Pages read
at most 256 index candidates in four day/shard partitions within five seconds.
A page may be empty with continuation: follow the page-info cursor while its
continuation flag is true. Authenticated opaque cursors expire after 15 minutes
and bind the caller, namespace incarnation, query and original time window.
Newly created rows with a creation time above that window are excluded.

`watchAdmissionReports(namespace:, resourceVersion:, query:)` and
`watchResources(kind: "AdmissionReport", ...)` share the durable summary journal.
The typed watch currently accepts only blank query; report generic watches do
not accept selectors. Both require `admissionReport.watch`, plus current report
and repository disclosure for data events. Omitted namespace needs explicit
cluster-wide watch authority. Save resourceVersion after applying an event;
existing journal expiry/gap errors require relisting. Deleted/expired and
bookmark events have null report/object values. Historical snapshots do not
revive expired reports; nested diagnostics and SARIF repeat disclosure checks.
Finding pages never enter the journal.

Scylla discovery starts unavailable with `QUERY_INDEX_NOT_READY` while automatic,
resumable backfill verifies retained data. Bounded recurring sweeps repair missed,
stale and dangling hints without operator repair. Terminal summaries remain
visible for 90 days; a private cleanup intent can remain seven days longer to
publish the expiry deletion through CDC. Intent retention is not extra public
report retention. CDC and journal copies have independent retention.
Prepare the forward migration and coordinate initial-alpha
activation on compatible API binaries; preserve report/index/checkpoint/cursor-key
state. Older writers do not maintain the new index or expiry intent. These reads
do not activate producers or establish full-taxonomy ingestion or deployed load
qualification.


### node

```graphql
query GetNode($id: ID!) {
  node(id: $id) {
    id
    ... on Product {
      metadata {
        name
      }
      spec {
        title
      }
    }
  }
}
```

### nodes

File IDs returned by `file` also resolve through `node` and `nodes`, with the
same `file.read` authorization. Batch results retain input order, including
duplicate IDs. A missing resource produces a null entry and a `NOT_FOUND`
error whose `path` identifies that array index; malformed IDs produce a null
entry and `BAD_USER_INPUT`. These errors do not discard other authorized
results. An alias is retained in the error path, for example `["selected", 2]`
for `selected: nodes(...)`.
The same error envelope applies to every supported Node kind and to typed
lookups such as `category`, `product`, and `namespace`, including missing
Repository owner namespaces. Infrastructure failures and cancellation remain
errors, never `NOT_FOUND`; they fail the batch rather than returning a
success-shaped partial result. Error messages do not expose underlying
datastore details. Staff, Customer and ServiceAccount implement both Actor and
Node. Staff and Customer also implement the human-only User interface.
Human IDs identify directory records; ServiceAccount `id` and `metadata.uid`
are the same opaque ID identifying the GitStore source, not a mirror. Pass
these IDs unchanged. Human reads require `user.read`; workload reads require
`serviceAccount.read`.
Batch hydration uses at most eight concurrent resource reads per request.
Cancellation stops scheduling new reads and cancels in-flight File lookups.
File authorization checks use the record loaded by UID, including its owner,
instead of fetching it again by name; every policy decision completes before
the batch resolver is allowed to return protected data. The resolver returns
those exact authorized File records without a second lookup. These snapshots,
including missing results, apply only to that root field, never another field
or request; a later request performs fresh authorization and storage reads.

```graphql
query GetNodes($ids: [ID!]!) {
  nodes(ids: $ids) {
    id
    ... on Namespace {
      metadata {
        name
      }
      spec {
        title
        tier
      }
    }
    ... on Repository {
      metadata {
        name
      }
      spec {
        defaultBranch
      }
    }
  }
}
```

### namespace

```graphql
query GetNamespace {
  namespace(by: { name: "gitstore-test" }) {
    id
    apiVersion
    kind
    metadata {
      name
      uid
      resourceVersion
      generation
      creationTimestamp
      revision
      finalizers
    }
    spec {
      title
      tier
      repositoryDefaults {
        visibility
        defaultBranch
      }
      pushPolicyDefaults {
        maxPackSizeBytes
        maxFileSizeBytes
      }
    }
    status {
      observedGeneration
      lastAppliedRevision
      conditions {
        type
        status
      }
    }
  }
}
```

### namespaces

```graphql
query ListNamespaces {
  namespaces(first: 20) {
    edges {
      cursor
      node {
        id
        metadata {
          name
        }
        spec {
          title
          tier
        }
        status {
          observedGeneration
        }
      }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}
```

### repository

```graphql
query GetRepository {
  repository(
    by: {
      namespacePath: {
        namespace: "gitstore-test"
        name: "catalog"
      }
    }
  ) {
    id
    metadata {
      name
      namespace
    }
    spec {
      defaultBranch
    }
    status {
      resolved {
        storagePath
        storageClass
      }
    }
  }
}
```

### repositories

```graphql
query ListRepositories($namespace: String!) {
  repositories(namespace: $namespace, first: 20) {
    edges {
      cursor
      node {
        id
        metadata {
          name
        }
        spec {
          defaultBranch
        }
      }
    }
  }
}
```

### product

`Product` is the non-sellable parent descriptor. SKU, pricing, and inventory are on `ProductVariant`.

Product and ProductVariant reads and lists accept either the ordinary or the
corresponding management capability; neither requires both. With Git-backed
authorization, these alternative checks use one captured serving model for the
authorization operation. A policy publication between them cannot change that
operation's verdict; a later request captures the current model.

```graphql
query GetProduct {
  product(
    by: {
      namespacePath: {
        namespace: "gitstore-test"
        name: "macbook-pro"
      }
    }
  ) {
    id
    apiVersion
    kind
    metadata {
      name
      namespace
      uid
      resourceVersion
      generation
      creationTimestamp
      labels
      annotations
    }
    spec {
      title
      tags
      categoryRef {
        name
        kind
      }
      options {
        name
        title
        values
      }
    }
    status {
      observedGeneration
      conditions {
        type
        status
        reason
        message
      }
    }
  }
}
```

### products

```graphql
query ListProducts {
  products(namespace: "gitstore-test", first: 10) {
    edges {
      cursor
      node {
        id
        metadata {
          name
        }
        spec {
          title
          tags
        }
      }
    }
    pageInfo {
      hasNextPage
      hasPreviousPage
      startCursor
      endCursor
    }
  }
}
```

### productVariant

Authored pricing supports at most 64 templates per price set, each with a unique
nonblank name. Amounts are exact decimal strings: optional sign, required digits
and an optional fractional part, with at most 36 ASCII bytes, 34 total digits and
8 fractional digits. Exponents, whitespace, NaN and infinity are rejected.
Authored text is preserved; Decimal output may use its canonical exact form.

Currencies must be three uppercase ASCII letters from the bundled currency
catalog; `XXX` and `XTS` are excluded. Supplied validity endpoints must be valid
timestamps and strictly increasing. Quantity bounds must be nonnegative, with
`max >= min` when present. These are structural checks, not price applicability,
coverage, strategy mathematics or quote evaluation.

Git pre-receive and shared Admin manifest preflight also type-check changed
Variants' pricing conditions. The supported context is `region.code`, with
Boolean/string literals, `!`, `&&`, `||` and string equality/inequality; expressions
must produce Boolean results within bounded static cost. Customer/segment
symbols and arbitrary functions are rejected. Each candidate allows at most
64 changed Variants and 1,024 prices in total. Compiler unavailability or
capacity exhaustion is an operational failure, not an authored-field rejection.
This preflight does not certify stored readiness or evaluate a price.

Committed admission rechecks authorized changed Variants as one bounded
candidate, then records API-owned evidence and actual checked-expression counts
with each stored source. Evidence binds the Variant identity, exact pricing
content and validation profile; publication does not compile a second time.
Failed writes remain retryable. Absent pricing needs no compiler and records a
zero checked-expression count.

Malformed stored prices produce an attributable GraphQL error when `spec` is
requested; they are never substituted with zero or a default currency/strategy.
Metadata/status-only node, lookup, list and relationship reads remain available.
Typed watch events follow the same lazy `spec` behavior. Generic watches validate
the complete Variant spec when their JSON `object` field is selected; an invalid
price makes that field null with an error, not the event metadata. Reading a
stored price does not compile or evaluate its conditions.

Current status reads withhold positive `PricingAccepted`/`Ready` conditions and
the resolved price summary unless API-owned evidence matches the Variant UID,
exact pricing content and current validation profile. Missing or stale proof is
reported as `PricingValidationRequired`, without changing stored status or
compiling conditions during reads. Recorded watch status remains historical.

Current parent-status reads also require bounded, authorized proof of the current
Variant, immutable Product binding and parent/options evidence. Missing, stale,
unavailable or unauthorized proof withholds the resolved Product, selection hash
and positive lifecycle conditions without changing stored status. A verified
terminating parent reports `ProductResolved=False` with `ProductTerminating`.
This does not rewrite historical watch status or weaken blocking ownership.

`updateProductVariantStatus` requires `productVariant.status.write` in the
requested namespace, the exact opaque Variant `id`, name, namespace and current
`resourceVersion`. A request without lifecycle changes reuses current valid
pricing evidence or performs a fresh bounded check. Invalid stored prices
produce a negative `PricingAccepted` condition without changing authored content,
admission observations, unrelated conditions or summaries. Select metadata and
status to receive that diagnosis without decoding malformed monetary fields.
Unchanged validation results produce no new resource version or watch event.
Candidates can be listed using only `id` and `metadata`. Pass that root `id`
unchanged; a metadata-only mutation response acknowledges a completed check
even when pricing is invalid. After a conflict or lost response, fetch current
metadata before retrying with the same opaque ID. A missing metadata lookup alone
does not certify final deletion.

The controller runs one metadata-only ProductVariant list/watch independently
of Translation activation. A bounded recurring pricing sweep and UID-bound
checks share its durable work queue and existing worker pool. Startup preserves
saved retry deadlines instead of restarting delayed checks. Each attempt fetches
current metadata; operational failures remain retryable, and an absent lookup
alone cannot complete work as retired.

The in-memory backend supports pricing checks, unresolved lifecycle patches and
guarded parent-resolution publication for an already attached Variant. Positive
parent publication also requires `product.read` for the named Product in the
Variant namespace and current parent resource-version evidence. Status cannot
attach or rebind a Variant; persistence rechecks the source, parent and ownership
proof before publishing. ScyllaDB status writes remain unavailable and return
retryable `PRODUCT_VARIANT_STATUS_UNAVAILABLE`; there is no fallback to an
unguarded write. Pricing-only checks do not require the Product to exist.
Callers cannot set `PricingAccepted`, pricing evidence or compilation counts.

Current parent summaries are checked against exact source identity/content,
the bound Product, keyed assignment and ownership, and current namespace and
repository evidence. ScyllaDB uses bounded read-only authority checks and
rechecks for intervening changes before returning a positive proof. Missing,
stale, retired or unverified evidence withholds positive parent/option summaries;
it does not change persisted status or enable an unguarded status write.

ScyllaDB Product status updates respect existing native attachment reservations;
pending attachment work prevents a conflicting status update. Owner-reference
membership changes and unsupported Product content/deletion transitions fail
closed for Products using native attachment coordination.

Git removal starts visible foreground Variant termination rather than immediately
freeing its identity or SKU. Re-authoring a terminating Variant is rejected,
including an identical manifest. After final removal, recreation gets a new UID.
An unresolved Product does not certify option compatibility, even for an empty
selection.

`completeProductVariantDeletion` requires `productVariant.purge`, the exact
opaque Variant `id`, namespace, name and current `resourceVersion`. The in-memory
backend removes only an already terminating incarnation after guarded dependent
and finalizer checks; foreign finalizers remain protected. Stale or mismatched
identities do not remove another incarnation. Unsupported guarded storage returns
retryable `PRODUCT_VARIANT_LIFECYCLE_UNAVAILABLE` without an ordinary-write
fallback. Native lifecycle storage and automatic Variant cleanup orchestration
remain incomplete. The controller routes a freshly observed terminating UID to
guarded completion instead of pricing validation. An exact-ID completion
response completes that work. Conflicts, protected finalizers, missing capability
and failed requests retain durable retries. Like other resource controllers, a
fresh lookup returning explicit absence completes observer work without an
additional retirement query; missing or malformed response fields and lookup
errors still retry. Observer acknowledgement does not release claims, remove
foreign finalizers or certify storage cleanup.
Guarded memdb Variant cleanup can proceed when its retained Repository is
terminating; ordinary writes remain refused. Missing or mismatched parent
incarnations and unresolved cleanup still fail closed.

```graphql
query GetProductVariant {
  productVariant(
    by: {
      namespacePath: {
        namespace: "gitstore-test"
        name: "macbook-pro-16-m4-64gb-1tb"
      }
    }
  ) {
    id
    apiVersion
    kind
    metadata {
      name
      namespace
      uid
      resourceVersion
      generation
    }
    spec {
      sku
      title
      productRef {
        name
      }
      selectedOptions {
        name
        value
      }
      pricing {
        priceSet {
          name
          prices {
            name
            currencyCode
            amount
            priority
            strategy {
              type
            }
          }
        }
      }
      inventory {
        managed
        policy
      }
    }
    status {
      conditions {
        type
        status
        reason
      }
      resolved {
        selectedOptionsHash
        priceSet {
          name
          priceCount
          currencies
          strategies
        }
      }
    }
  }
}
```

### productVariants

```graphql
query ListProductVariants {
  productVariants(namespace: "gitstore-test", first: 20) {
    edges {
      cursor
      node {
        id
        metadata {
          name
        }
        spec {
          sku
          title
        }
      }
    }
  }
}
```

### category

Requires the `categoryTaxonomy.read` permission on the category's namespace.

```graphql
query GetCategory {
  category(
    by: {
      namespacePath: {
        namespace: "gitstore-test"
        name: "laptops"
      }
    }
  ) {
    id
    apiVersion
    kind
    metadata {
      name
      namespace
    }
    spec {
      title
      parentRef {
        name
      }
    }
    status {
      resolved {
        path
        depth
      }
    }
    parent {
      metadata {
        name
      }
    }
    children {
      metadata {
        name
      }
    }
  }
}
```

### categories

```graphql
query ListCategories {
  categories(namespace: "gitstore-test", first: 20) {
    edges {
      cursor
      node {
        id
        metadata {
          name
        }
        spec {
          title
        }
        status {
          resolved {
            path
            depth
          }
        }
      }
    }
  }
}
```

Without `filter`, categories are listed newest first.

#### Subtree filter

```graphql
query Laptops {
  categories(
    namespace: "gitstore-test"
    filter: { descendantOf: "electronics", includeSelf: true, maxDepth: 2 }
    first: 50
  ) {
    edges { node { metadata { name } status { resolved { depth path } } } }
    pageInfo { hasNextPage endCursor }
  }
}
```

| Field          | Meaning                                                                          |
|----------------|----------------------------------------------------------------------------------|
| `descendantOf` | Name of the category whose descendants are returned. An unknown name returns an empty connection. |
| `includeSelf`  | Include `descendantOf` itself as the first result. Default `false`.              |
| `maxDepth`     | Levels below `descendantOf` to return, 1 to 128. Omit for the whole subtree. Out of range fails with `BAD_USER_INPUT`. |

- Results are ordered by relative depth, then name.
- Hierarchy comes from each category's `status.resolved.path`. Categories that have not been reconciled yet (`status.resolved` is `null`) are not matched; hierarchy moves become visible when the controller updates this status.
- On Scylla, filtered reads fail closed while automatic bounded recovery is establishing namespace coverage. These responses include `PROJECTION_NOT_READY` and `retryable: true`; retry the request. Indexed candidates are checked against the stored resolved path and relative depth before they are returned; unfiltered listings remain available during recovery.
- Filtered and unfiltered listings use different cursors. A cursor from one mode passed to the other fails with `BAD_USER_INPUT`.
- Listing categories, with or without the filter, requires the `categoryTaxonomy.list` permission on the namespace.

### collection

```graphql
query GetCollection {
  collection(
    by: {
      namespacePath: {
        namespace: "gitstore-test"
        name: "featured-laptops"
      }
    }
  ) {
    id
    apiVersion
    kind
    metadata {
      name
      namespace
    }
    spec {
      title
      selector {
        matchLabels {
          key
          value
        }
      }
    }
    status {
      observedGeneration
      membershipAttempt
      resolved {
        memberCount
        evaluation
      }
    }
    products(first: 10) {
      state
      evaluation
      evaluatedGeneration
      totalCount
      edges {
        node {
          metadata {
            name
          }
        }
      }
      pageInfo {
        hasNextPage
        endCursor
      }
    }
  }
}
```

`Collection.products` serves the membership the controller published; it never
evaluates the selector on read, so it is eventually consistent with Product
edits.

- `state` is `PENDING` (nothing published, no members), `COMPLETE`, `STALE`
  (the selector changed after the published evaluation; the previous members are
  served) or `FAILED` (`MembersResolved` is false; the last published members
  are served).
- Every page of a traversal reads one `evaluation`. `totalCount` is null when a
  continuation is pinned to an evaluation older than `status.resolved.evaluation`;
  `status.resolved.memberCount` is the count at `status.resolved.evaluation`.
- Pages hold at most 250 members in Product UID order. Reading requires
  `product.list` in the Collection's namespace, checked on every page. Cursors
  fail with `INVALID_CURSOR`, `CURSOR_EXPIRED` (the traversal started more than
  15 minutes ago) or `CURSOR_INVALIDATED`; start again without a cursor.
- `status.membershipAttempt` is the highest evaluation number the controller has
  allocated, published or not. It can exceed `status.resolved.evaluation` while
  an evaluation runs or after an interrupted one.
- `deleteCollection` starts foreground deletion and returns without waiting for
  final removal; a terminating Collection stays readable with its deletion
  timestamp until the controller completes removal.

See the [Collection spec](collections/collection-spec.md) for freshness,
recovery and limits.

### collections

```graphql
query ListCollections {
  collections(namespace: "gitstore-test", first: 20) {
    edges {
      cursor
      node {
        id
        metadata {
          name
        }
        spec {
          title
        }
        status {
          resolved {
            memberCount
          }
        }
      }
    }
  }
}
```

## Mutation Operations

### Identity administration

`actor(by:)` accepts exactly one of `id`, canonical human `username` or
`serviceAccountName`. A human and a workload may share a name; selectors do not
merge them. Concrete human envelopes expose `metadata`, `fullName`, `identities`,
`groups`, `lifecycle` and trusted contact facts, never credentials or setup links.
Staff and Customer share the `User` interface for fragments over these common
fields. ServiceAccount remains an `Actor`, not a `User`; group mutation payloads
remain `Actor` so they can return humans or workloads.

`actors` requires both `user.list` and `serviceAccount.list` before enumeration.
Kratos supports bounded `first`/`after` pages (1-500), with opaque edge cursors and
`pageInfo`; `last`/`before` return `UNSUPPORTED_PAGINATION`. Directory cursors are
provider-bound. Workload mirrors are hydrated by source UID, not name; orphaned
mirrors are skipped. A nonterminal page containing only orphans returns
`ACTOR_PAGE_HAS_NO_VISIBLE_EDGES`, rather than scanning ahead or returning a
cursor that cannot advance. Unified workload coverage is not guaranteed.

`serviceAccounts` requires `serviceAccount.list`, supports both pagination
directions and remains usable without UserDir. Its opaque cursors belong only
to that connection. Neither connection exposes total counts or public filters.
`ServiceAccount.groups: [String!]!` resolves directory memberships lazily by
immutable GitStore source UID, never name or mirror UID. Linked Kratos profiles
return ordinary `system:group:<name>` memberships and `system:serviceaccounts`.
Missing mirrors or a directory without workload-group support return `[]`;
lookup failures return `SERVICE_UNAVAILABLE`. Reads that do not select `groups`
perform no membership lookup and remain independent of directory availability.
Healthy internal delivery maintains credentialless UID-linked mirrors while
preserving directory groups. Delivery retries three times, then discards; buffer
overflow also discards events. Restart/reload starts at the current journal
boundary without replay or automatic repair. Missing, stale or orphaned mirrors
can therefore persist indefinitely. See
[workload directory mirrors](authorization.md#identity-provider-boundaries).

Human operations use action-specific `input` and payload wrappers:
`createStaff` and `resendStaffInvitation` wrap `staff`; `updateUser`,
`deactivateUser`, `reactivateUser`, `suspendUser`, `deleteUser`,
`assignUserGroup`, `removeUserGroup` and `setUserEmailDeliverability` wrap `actor`.
Creation requires `user.create`; deletion requires `user.delete`; group changes
require `user.group.update`; other changes require `user.update`.
Only `cluster-admin` receives these actions by default.

Staff creation invites rather than setting a password. Setup and verification
govern activation. `updateUser` accepts only full name, pending primary email and
transactional/marketing consent; it cannot change username, type, groups or
lifecycle. Authorized safe self-updates are permitted, but administrative
self-edits are rejected. Human contact/lifecycle/delete operations reject
workloads; workload group changes alter only protected directory membership.
Group inputs are bare ordinary names, never `system:*` names.

Customer groups are mandatory memberships configured for all Customers.
Assigning a configured group is a no-op; individual removal and assignment
outside that configuration are rejected.

Staff revisions are best-effort and Customer counters are unsupported
(-1/"-1"); neither provides native compare-and-swap. Directory state and session
revocation, and invitation creation and delivery, are separate operations.
Successful writes invalidate local profile/connection snapshots; other replicas
retain their bounded freshness leases. See [identity provider boundaries](authorization.md#identity-provider-boundaries).

### login

See [Authentication](#authentication).

### logout

See [Authentication](#authentication).

### refreshToken

See [Authentication](#authentication).

### createNamespace

Creates a namespace.

```graphql
mutation CreateNamespace {
  createNamespace(
    input: {
      apiVersion: "gitstore.dev/v1beta1"
      kind: "Namespace"
      metadata: { name: "gitstore-test" }
      spec: { title: "GitStore Test", tier: USER }
    }
  ) {
    namespace {
      id
      metadata {
        name
      }
      spec {
        title
        tier
      }
      status {
        observedGeneration
      }
    }
  }
}
```

Input fields:

| Field                | Required | Notes                                          |
|----------------------|----------|-------------------------------------------------|
| `metadata.name`      | yes      | Globally unique DNS-label namespace identifier |
| `spec.title`         | no       | Human-friendly display title                   |
| `spec.tier`          | yes      | `USER` or `ORGANIZATION`                       |

### deleteNamespace

Starts foreground deletion by removing the Namespace manifest from
`gitstore-system/gitstore-system`. Ordinary repositories, including terminating
ones, and catalog resources in the namespace's system repository block deletion.
An empty system repository alone does not block it; controller completion removes
that repository before releasing the Namespace name.

```graphql
mutation DeleteNamespace($id: ID!) {
  deleteNamespace(
    input: {
            id: $id
    }
  ) {
        namespace { id metadata { name } status { conditions { type } } }
        outcome
  }
}
```

### createRepository

Creates a repository in a namespace.

```graphql
mutation CreateRepository($namespace: String!) {
  createRepository(
    input: {
      apiVersion: "gitstore.dev/v1beta1"
      kind: "Repository"
      metadata: { namespace: $namespace, name: "catalog" }
      spec: { defaultBranch: "main", visibility: PRIVATE }
    }
  ) {
    repository {
      id
      metadata {
        name
        namespace
      }
      spec {
        defaultBranch
      }
      status {
        resolved {
          storagePath
        }
      }
    }
  }
}
```

### deleteRepository

Starts foreground deletion by removing `repositories/<name>.md` from the
namespace's `gitstore-system` repository. Catalog resources block deletion.
Backing Git storage and the name reservation remain until controller completion.
Direct deletion of the system repository is rejected.

```graphql
mutation DeleteRepository($id: ID!) {
  deleteRepository(
    input: {
            id: $id
    }
  ) {
        repository { id metadata { name } status { conditions { type } } }
        outcome
  }
}
```

### createCategory

Creates a category by committing a `CategoryTaxonomy` manifest to the namespace's `gitstore-system` repository and admitting it. The same checks as a Git push apply. Requires `categoryTaxonomy.create`.

```graphql
mutation CreateCategory($input: CreateCategoryInput!) {
  createCategory(input: $input) {
    category { id metadata { name resourceVersion } spec { title } }
  }
}
```

```json
{
  "input": {
    "metadata": { "name": "laptops", "namespace": "gitstore-test" },
    "spec": { "title": "Laptops", "parentRef": { "name": "electronics" } },
    "body": "Category copy for laptops."
  }
}
```

`apiVersion` and `kind` default to `catalog.gitstore.dev/v1beta1` and `CategoryTaxonomy`. Omit `body` for an empty body. Fails with `ALREADY_EXISTS` if the name is taken.

### updateCategory

Updates a category by committing to the repository and path it was admitted from. Requires `categoryTaxonomy.update`. `metadata.name` and `metadata.namespace` identify the category and cannot change. Omit `body` to keep the current body. Fails with `NOT_FOUND` if the category does not exist, `FAILED_PRECONDITION` (`CATEGORY_TERMINATING`) if it is being deleted, and `CONFLICT` (`SUPERSEDED`) if another commit to the same file won.

```graphql
mutation UpdateCategory($input: UpdateCategoryInput!) {
  updateCategory(input: $input) {
    category { id metadata { generation resourceVersion } spec { title } }
  }
}
```

Changing `spec.parentRef` moves the category; its descendants' `status.resolved.path` converges as the controller reconciles them.

### deleteCategory

Starts foreground deletion by removing the category's manifest from Git. Requires `categoryTaxonomy.delete`. The request is blocked with `FAILED_PRECONDITION` (`CHILD_CATEGORIES_PRESENT`) while child categories exist. Assigned products never block it: the controller decouples them asynchronously and then finishes removal.

```graphql
mutation DeleteCategory($input: DeleteCategoryInput!) {
  deleteCategory(input: $input) {
    category { id metadata { deletionTimestamp } }
    outcome
  }
}
```

`outcome` is `TERMINATION_STARTED`, or `ALREADY_TERMINATING` for a repeat request, which creates no commit. See the [deletion runbook](runbooks/catalog-lifecycle.md#categorytaxonomy-deletion).

### completeCategoryDeletion

Controller-only. Finishes foreground deletion of a terminating category once its children are gone and its products are decoupled. Requires `categoryTaxonomy.purge`. `resourceVersion` must equal the category's current value, otherwise the request fails with `CONFLICT` (`RESOURCE_VERSION_CONFLICT`). Fails with `FAILED_PRECONDITION` (`CATEGORY_NOT_TERMINATING`, `CHILD_CATEGORIES_PRESENT` or `PRODUCT_DECOUPLING_INCOMPLETE`) when the category is not ready to be removed. Returns `{ id }` of the removed category.

### Completion identity

`completeNamespaceDeletion`, `completeRepositoryDeletion`, `completeProductDeletion`,
and `completeCategoryDeletion` all require `input.id: ID!`: the resource's opaque
Relay Node `id`, also exposed as `metadata.uid`. Raw datastore UIDs and IDs of a
different Node type are rejected. CategoryTaxonomy uses the GraphQL `Category`
Node type. The input field is `id`, not `uid`; output `metadata.uid` is unchanged.

Supply the observed `name` and `resourceVersion`, plus `namespace` for namespaced
resources. Completion checks that the ID, route, and version identify the same
incarnation before finalizing it. A stale request cannot finalize a same-name
replacement, even if its version matches. Controller authorization, dependent
checks, and finalizer safeguards still apply. Other resource kinds do not expose
a separate deletion-completion mutation.

### updateCategoryStatus

Controller-only, partial-merge write to a `CategoryTaxonomy`'s `.status` sub-resource. Only non-null input fields are changed; existing status fields not mentioned in the input are left unchanged. Requires `resourceVersion` to match the resource's current value, or the request fails with a `CONFLICT` error whose diagnostic reason is `RESOURCE_VERSION_CONFLICT` and whose message includes the current version (`current resourceVersion is N`). Requires controller-level authorization (`categoryTaxonomy.status.write`), independent of whether `resourceVersion` matches. Never alters `.spec` or author-controlled `.metadata` — the input type has no such fields.

```graphql
mutation UpdateCategoryStatus($input: UpdateCategoryStatusInput!) {
  updateCategoryStatus(input: $input) {
    category {
      metadata {
        resourceVersion
      }
      status {
        observedGeneration
        conditions {
          type
          status
        }
      }
    }
    hasMoreProductDependents
  }
}
```

A resource that no longer exists returns a GraphQL error with `extensions.code == "NOT_FOUND"`, distinct from `CONFLICT` ("someone else changed it first").

### updateResourceStatus

Generic, kind-parameterized status mutation for supported registered kinds.
The resource payload and `resolved` field are JSON-boxed instead of strongly
typed. This endpoint does not provide a custom-resource definition runtime;
unsupported kinds fail closed. Dedicated per-kind mutations retain their
typed partial-merge, precondition and authorization contracts.

```graphql
mutation UpdateResourceStatus($input: UpdateResourceStatusInput!) {
  updateResourceStatus(input: $input) {
    object
    conflict {
      currentResourceVersion
    }
  }
}
```

### watchCategories

Subscription: an ordered stream of `CategoryTaxonomy` changes. Pass no `resourceVersion` to start receiving only future changes; pass a previously-observed `resourceVersion` to resume. A cursor that predates the server's retained event window terminates the subscription with a GraphQL error carrying `extensions.code == "WATCH_EXPIRED"` — the caller must re-list (via `categories(namespace: ...)`) and resume from a fresh cursor rather than assume it is caught up.

```graphql
subscription WatchCategories($namespace: String, $resourceVersion: String) {
  watchCategories(namespace: $namespace, resourceVersion: $resourceVersion) {
    type
    name
    resourceVersion
    category {
      metadata {
        name
        resourceVersion
      }
      status {
        conditions {
          type
          status
        }
      }
    }
  }
}
```

### watchResources

Generic durable watch for supported registered kinds, with list/watch,
resume and expiry semantics. The resource payload is JSON-boxed via `object`;
a kind without a durable source returns `UNSUPPORTED_KIND`. This is not
runtime discovery or implementation of custom-resource definitions.

```graphql
subscription WatchResources($kind: String!, $resourceVersion: String) {
  watchResources(kind: $kind, resourceVersion: $resourceVersion) {
    type
    kind
    name
    resourceVersion
    object
  }
}
```

## Catalogue Writes

Use Git for catalogue writes:

```bash
git add products variants categories collections
git commit -m "Update catalogue"
git push origin main
```

Product and CategoryTaxonomy also have supported Git-backed GraphQL mutations.
These are not compatibility-only schema stubs: they commit canonical manifests
and await the same admission path as Git pushes. ProductVariant, Collection and
File do not expose equivalent catalogue CRUD mutations.

### Product mutations

`createProduct` writes into the namespace's implicit `gitstore-system`
repository. `updateProduct` writes at the admitted Product's stored provenance;
omitting `body` preserves the current body. Both accept the versioned resource
envelope with `metadata` and `spec`:

```graphql
mutation CreateProduct {
  createProduct(input: {
    metadata: { name: "winter-coat", namespace: "gitstore-test" }
    spec: { title: "Winter Coat" }
  }) {
    product {
      id
      metadata { name uid generation resourceVersion }
      spec { title }
    }
  }
}
```

`deleteProduct(input: { id })` requires the opaque Product node ID and returns
the current Product plus a termination outcome. Blocking ProductVariant
references prevent final removal, not visible termination. Pending guarded
operations can still delay the transition. Controller-only
`completeProductDeletion` rechecks blockers before finishing removal.
See the [Product contract](products/product-spec.md#mutation-admission)
for admission errors, retry semantics and lifecycle guards, and
[Category mutations](#createcategory) for the equivalent category write path.

Git-backed catalogue resources are projected into GraphQL after post-receive
admission. Identity is `apiVersion`, `kind`, namespace, and `metadata.name`;
the file path is provenance only. Path-only moves preserve UID and generation
while incrementing resource version. Spec/body edits increment both generation
and resource version.

Product and CategoryTaxonomy manifest removal starts guarded foreground
termination rather than immediate disappearance. Collection, ProductVariant
and File removal deletes the stored identity only with matching ownership and
resource-version preconditions. A concurrent update prevents stale deletion;
a post-receive conflict does not retroactively reject the accepted Git push.
Recreation after completed removal receives a new UID and starts at generation 1.

Post-receive admission is asynchronous and cannot reject an already accepted Git push. DB-backed conflicts such as duplicate variant SKUs leave the existing stored resource unchanged and skip the conflicting incoming resource.

## RBAC resources and access reviews

**Availability:** these Admin schema contracts are present. Selecting `opa`
starts the dynamic runtime, but authorization remains unavailable until its
readiness checks pass; dynamic writes also require explicit enablement.
Production acceptance remains outstanding. These are not Storefront operations.

`Role`, `ClusterRole`, `RoleBinding` and `ClusterRoleBinding` use
`rbac.authorization.gitstore.dev/v1beta1` envelopes with Node identity,
`metadata`, `spec` and controller-owned `status`. Roles and bindings are
namespaced; their Cluster counterparts omit the namespace. Each kind has a
single lookup, bounded Relay list, typed watch and action-specific
create/update/delete/complete-deletion mutations. Updates require the returned
version in `metadata.resourceVersion`; omit it on creates. Delete and completion
inputs keep their top-level `resourceVersion` precondition. Other resource
mutations do not accept this metadata precondition. Final removal additionally
requires purge authority and completed finalizers.

Each RBAC delete payload includes `outcome: ResourceDeletionOutcome!`:
`TERMINATION_STARTED` when this request starts termination, or
`ALREADY_TERMINATING` when it observes an existing termination without authoring
another Git commit. Neither outcome means foreground deletion has finished.

GraphQL role-reference kinds are `ROLE` and `CLUSTER_ROLE`; subject kinds are
`USER`, `GROUP` and `SERVICE_ACCOUNT`. Git manifests and static policy files
retain `Role`/`ClusterRole` and `User`/`Group`/`ServiceAccount`; the API converts
these values at the GraphQL boundary.

RBAC manifests have fixed paths under `rbac/roles`, `rbac/clusterroles`,
`rbac/rolebindings` or `rbac/clusterrolebindings`, with `<name>.yaml` filenames,
in the authoritative system repository. Git pre-receive and GraphQL writes
share admission and conservative delegation checks. Reverts are new writes,
not an authorization bypass. A successful write identifies its Git revision;
it does not promise every API has already consumed it. A committed write with
projection failure returns partial-outcome diagnostics rather than pretending
to roll Git back.

Annotation metadata counts toward manifest and snapshot limits even when
unchanged root-manifest validation is reused. Validation reuse never caches
authorization decisions or bypasses current source identity, lifecycle,
controller status or publication-revision checks.

Binding resolution uses the controller's local Role projection. When independent
kind watches deliver a binding before its Role, the controller confirms the
missing reference with a single scoped API lookup instead of waiting for the
Role watch to catch up. Lookup failures remain retryable; a resolved binding
never switches to a recreated Role with the same name.
Role UID and termination-state changes schedule durable reconciliation of
dependent bindings. Status-only Role updates do not trigger this fan-out.

### SubjectAccessReview

`accessReview(review:)` is an Admin Query returning `SubjectAccessReview`
directly, without a mutation payload wrapper. Its default input version and kind
are `authorization.gitstore.dev/v1beta1` and `SubjectAccessReview`.

```graphql
query {
  accessReview(review: {
    spec: {
      principal: {subject: "user-123"}
      action: "product.read"
      resourceRef: {id: "<product-node-id>"}
    }
  }) {
    apiVersion
    kind
    status {
      allowed
      reason
      hypothetical
      revisions { tierID namespaceUID gitRevision tierRevision capturedAt }
      catalogDigest
      builtinDigest
    }
  }
}
```

Replace the placeholder with an existing Admin Node ID. The response echoes
accepted parameters in `spec`; the server resolves resource facts itself.
The authenticated reviewer needs `role.access-review.create` in the target
Namespace or `clusterRole.access-review.create` for cluster scope. Targeting
oneself does not waive this requirement. Omitted groups require complete
trusted directory membership; explicit groups, including `[]`, or proposed
context mark the result hypothetical. They never authenticate as the target.

Reviews are transient: no name, UID, persistence, Node, list, watch or
other resource lifecycle is added. A policy denial returns `allowed: false`;
unavailable authoritative state returns retryable `AUTHORIZATION_UNAVAILABLE`,
not a guessed denial. Results identify the exact evaluated revision vector and
match enforcement only at the same input and revision.

### Current user and self-access reviews

`me` returns the authenticated caller from trusted request identity and
`selfAccessReviews` checks that same caller. Do not send a subject or groups:
the server resolves group membership through the configured UserDir. Anonymous
or invalid credentials cannot use self-review.

```graphql
query MyAccess($reviews: [SelfSubjectAccessReviewInput!]!) {
  me {
    apiVersion
    kind
    subject
    selfAccessReviews(reviews: $reviews) {
      apiVersion
      kind
      spec {
        principal { subject }
        action
        targetRef { apiVersion kind name namespace uid resourceVersion }
      }
      status {
        conditions { type status reason }
        resolved {
          allowed
          reason
          hypothetical
          revisions { tierID namespaceUID gitRevision tierRevision capturedAt }
        }
      }
    }
  }
}
```

```json
{
  "reviews": [{
    "spec": {
      "action": "product.read",
      "target": {
        "namespacePath": {"namespace": "catalogue", "name": "blue-shirt"}
      }
    }
  }]
}
```

Each item has the standard `authorization.gitstore.dev/v1beta1`
`SelfSubjectAccessReview` envelope; omitted input `apiVersion` and `kind` use
these defaults. Optional request metadata does not create a stored resource;
its namespace must match the resolved scope, and `resourceVersion` is rejected.
`me` uses `authentication.gitstore.dev/v1beta1` and `CurrentUser`.
The review's principal is server-derived, and a
completed result is not hypothetical. The selector only identifies the
resource or namespace context: use `id` or `namespacePath` for an existing
resource and `inNamespace` for a namespaced operation context. The canonical
action determines the resource kind and authorization scope; selectors do not
accept a proposed name, visibility, owner or other mutation payload.
`namespacePath` selects an existing namespaced resource, not a Namespace
object. `inNamespace` selects only its Namespace context; for example,
`product.list` uses `{"inNamespace":{"name":"catalogue"}}`. A Namespace
resource action is cluster-scoped and uses its existing resource ID instead.
Returned `targetRef` contains the resolved object's UID and resource version.
Its `uid` is the same opaque, kind-qualified ID as the resolved resource's `id`
and `metadata.uid`. A namespace-context reference identifies the Namespace.

A batch accepts 1–32 reviews and returns items in input order. All items must
resolve to cluster scope or the same Namespace incarnation; mixed or
indeterminate scopes reject the batch rather than being evaluated separately.
The root Namespace `gitstore-system` remains a distinct Namespace scope, not
cluster scope, even though its policy capture uses the cluster tier.
The whole batch shares a ten-second deadline. When scope is safely determined,
individual failures may return null entries with indexed GraphQL errors. A
hidden or absent namespaced ID or path cannot safely establish scope, so it
rejects the field generically instead. The response does not distinguish
hidden from absent targets or disclose their names or scope.

A review is an advisory result for the captured policy state, not a permission
reservation or a guarantee about a later request. The protected operation
performs its own authorization check. If the provider cannot establish a create
decision without unknown proposal data—for example a proposed Namespace
tier—the server reports `UNSUPPORTED_CAPABILITY` with the safe
`REVIEW_CONTEXT_REQUIRED` reason rather than guessing a denial or inventing
defaults. Unsupported review capability is also explicit; unavailable
authoritative policy returns retryable `AUTHORIZATION_UNAVAILABLE`.
`Evaluated: TRUE` means evaluation completed, not that access was allowed;
read `status.resolved.allowed` for the decision. Unsupported or unavailable
checks have no completed review object.

Self-review is supported only by an authorization adapter that explicitly
provides authoritative, pinned self-review evidence for the requested
action/selector combination. When authoritative policy state is ready, Git-backed
OPA evaluates `product.read` and
`role.read` by ID or namespace path, `product.list` with `inNamespace`, and
`clusterRole.read` by ID. For `namespace.create` without a target and
`product.create` with an accessible `inNamespace` context, OPA returns the
pinned decision when its policy proof establishes an allow or deny independent
of missing proposal fields. An unrestricted matching grant can prove an allow;
no possible matching grant can prove a denial. For Product creation, the
existing Namespace and its owner are known, so a matching owner condition can
contribute to proving an allow, and a false owner condition can rule out a
candidate. Conditions involving unknown
proposal facts or name restrictions can prevent a definitive proof; then OPA
returns `REVIEW_CONTEXT_REQUIRED`, even if a particular proposal might be
allowed or denied. The proof is conservative and does not resolve every
conditional policy. It neither invents proposal defaults nor discloses policy
details. Other combinations are unsupported. A provider with only a generic
`Authorize` method is not sufficient, and the server does not fall back to a
different provider.
Self-review bypasses only the arbitrary-review permission check for the
authenticated caller; `accessReview(review:)` remains restricted and retains
its hypothetical-input behavior.

### Source provenance

RBAC resource objects contain only `id`, `apiVersion`, `kind`, `metadata`,
`spec` and `status`. Send `GitStore-Provenance-Include: true` to request
optional `extensions.provenance` diagnostics; no `source` field is added to
the resource schema. Each array entry identifies an authorized returned
resource by Node `id` and response `path`, including aliases and connection
indices:

```json
{
  "extensions": {
    "provenance": [{
      "path": ["roles", "edges", 0, "node"],
      "id": "<returned Node ID>",
      "repositoryRef": "shop/gitstore-system",
      "ref": "refs/heads/main",
      "file": "rbac/roles/reader.yaml",
      "commit": "sha1:<admitted snapshot>",
      "changeCommit": "sha1:<last path-blob change>",
      "author": "<Git author name>",
      "authoredAt": "2026-01-01T00:00:00Z"
    }]
  }
}
```

`metadata.revision` identifies the admitted snapshot; `changeCommit` identifies
the last first-parent commit changing the file's blob at that snapshot.
Merges introducing changed blobs and reverts are attributed to their own
commits. Git author metadata is not authenticated identity; no email is
returned. Virtual built-ins instead report `builtinName` and `builtinDigest`,
without repository/history fields.

History lookup independently requires the resource read permission. It is
limited to 256 commits, a five-second API deadline and four concurrent reads.
At most 64 resources are inspected per response; a final
`{"error":"PROVENANCE_LIMIT_EXCEEDED"}` entry reports truncation. Missing
history, exhausted depth, busy workers, unavailable Git or incompatible peers
produce a resource-associated `{"error":"PROVENANCE_UNAVAILABLE"}` entry
without changing ordinary resource data. Entries for denied or null resource
objects are omitted. Requests without the header and authorization decisions
never traverse history; publication actors are never substituted for Git
authors. This optional extension currently covers the four RBAC kinds.

Authenticated GitStore operation audit is separate: canonical RBAC rows retain
server-controlled creation/update actors and timestamps. Creation facts remain
immutable, replay does not restamp them, and unknown legacy creators remain
unknown. Recovery writes identify the recovery service, not a guessed original
human author. These fields are not added to the typed GraphQL metadata schema;
Git author/committer identities and dates remain in Git commit objects, not
dedicated audit columns.

## Resource metadata and namespace scope

All resource envelopes use `ObjectMeta` and authoring inputs use `ObjectMetaInput`.
Their `namespace` field is nullable (`String`), with no input default. Namespace
and ServiceAccount responses return `metadata.namespace: null`; namespaced
resources return their owning namespace.

GraphQL namespaced metadata requires a nonblank namespace. Omitted, null, empty, and
whitespace-only values return the same error before namespace-dependent
authorization lookups or writes:

```json
{"errors":[{"message":"Product requires a nonblank metadata.namespace. Supply the owning namespace","extensions":{"code":"BAD_USER_INPUT","diagnostics":[{"reason":"NAMESPACE_REQUIRED","field":"metadata.namespace","level":"FAILURE","message":"Product requires a nonblank metadata.namespace. Supply the owning namespace"}]}}]}
```

Cluster-scoped metadata accepts omission or null. Every non-null value, including
an empty string, returns `BAD_USER_INPUT` with reason `NAMESPACE_FORBIDDEN` and
field `metadata.namespace`. Error paths retain mutation aliases. Git admission
uses the same reasons through its existing validation/admission reports. Git
manifests for namespaced kinds may omit the namespace: repository context supplies
the effective namespace before authorization and validation without changing
committed bytes. Explicit namespaces must be nonblank strings matching the
owning repository. Explicit null, empty, whitespace-only and incorrectly typed
values are rejected. Cluster-scoped restrictions remain unchanged.

### Client migration and rolling upgrades

Replace fragments on the removed `NamespaceMetadata` type with selections on
shared `ObjectMeta`. The dedicated `NamespaceMetadataInput` type is also removed.
Before using namespace-free Git manifests, upgrade every API replica to a version
supporting repository inference; older replicas reject these manifests. Explicit
matching namespaces remain compatible. During a rolling upgrade, keep Namespace metadata selections inline and omit
`metadata.namespace` from Namespace inputs so requests remain valid on both
schemas. Defer queries of Namespace's new namespace field and fragments on its
new metadata type until all API replicas are upgraded. Clients must handle a
null namespace for cluster-scoped responses.

Older replicas retain their previous schema, empty-string output, and validation
behavior. Deploy all replicas before relying on the new diagnostic reasons or
stricter namespace presence checks; routing through mixed versions cannot
provide those guarantees. Storage formats and persisted resource identities do
not change.

## Types

### Namespace

```graphql
type Namespace implements Node {
  id: ID!
  apiVersion: String!
  kind: String!
  metadata: ObjectMeta!
  spec: NamespaceSpec!
  status: NamespaceStatus!
}
```

Namespace uses shared `ObjectMeta`; `metadata.namespace` is `null` because it is
cluster-scoped. Existing datastore rows hydrate with
`resourceVersion: "1"`, `generation: 1`, and an initial non-null status of
`observedGeneration: 0`, `lastAppliedRevision: null`, and `conditions: []`.
See [Namespace Resource Contract](namespace/namespace-spec.md).

### Repository

```graphql
type Repository implements Node {
  id: ID!
  apiVersion: String!
  kind: String!
  metadata: ObjectMeta!
  spec: RepositorySpec!
  status: RepositoryStatus!
}

type RepositorySpec {
  defaultBranch: String!
  visibility: RepositoryVisibility!
  pushPolicy: RepositoryPushPolicy!
}

type RepositoryPushPolicy {
  maxPackSizeBytes: Long!
  maxFileSizeBytes: Long!
  receivePackHooks: ReceivePackHookDefaults
  schemaValidation: SchemaValidationDefaults
  admissionControl: AdmissionControlDefaults
}

type RepositoryStatus {
  observedGeneration: Int!
  lastAppliedRevision: String
  conditions: [Condition!]!
  resolved: ResolvedRepositoryDefinition!
}

type ResolvedRepositoryDefinition {
  storagePath: String!
  storageClass: String!
}
```

`apiVersion` is always `gitstore.dev/v1beta1`; `kind` is always `Repository`.
Legacy rows normalize to generation/resourceVersion `1` and an initial non-null
status. `spec.visibility` reflects the stored admitted value and defaults to
`PRIVATE` when omitted; it does not publish a Storefront catalogue. Extended push-policy
groups project null until Repository write/persistence semantics are added.
Existing maximum-size fields, including explicit zero values, project through
`spec.pushPolicy`. See
[Repository Resource Contract](repository/repository-spec.md).

### Product

```graphql
type Product implements Node {
  id: ID!
  apiVersion: String!
  kind: String!
  metadata: ObjectMeta!
  spec: ProductSpec!
  status: ProductStatus
}
```

### ProductVariant

```graphql
type ProductVariant implements Node {
  id: ID!
  apiVersion: String!
  kind: String!
  metadata: ObjectMeta!
  spec: ProductVariantSpec!
  status: ProductVariantStatus
  body: String
}
```

### Category

```graphql
type Category implements Node {
  id: ID!
  apiVersion: String
  kind: String
  metadata: ObjectMeta!
  spec: CategorySpec!
  status: CategoryTaxonomyStatus
  body: String
  parent: Category
  children: [Category!]!
  products(first: Int, after: String, last: Int, before: String): ProductConnection!
}
```

A category's position in the tree is `status.resolved { path depth childCount productCount }`. It is computed by the controller manager, is `null` until the first reconcile, and is eventually consistent after an ancestor moves. `Category.path` and `Category.depth` no longer exist.

`Category.products` is a paginated projection of Products assigned to that
category or any resolved descendant. It is eventually consistent while a
category move is being reconciled; callers should retry after the category's
resolved path changes rather than treating the connection as a live aggregate.

### Collection

```graphql
type Collection implements Node {
  id: ID!
  apiVersion: String
  kind: String
  metadata: ObjectMeta!
  spec: CollectionSpec!
  status: CollectionStatus
  body: String
  products(first: Int, after: String, last: Int, before: String): CollectionProductsConnection!
}

type CollectionStatus {
  observedGeneration: Int!
  lastAppliedRevision: String
  conditions: [Condition!]!
  resolved: ResolvedCollectionDefinition
  membershipAttempt: Int
}

type ResolvedCollectionDefinition {
  memberCount: Int!
  evaluation: Int
}

type CollectionProductsConnection {
  edges: [ProductEdge!]!
  pageInfo: PageInfo!
  state: CollectionMembershipState!
  evaluation: Int
  evaluatedGeneration: Int
  totalCount: Int
}

enum CollectionMembershipState { PENDING COMPLETE STALE FAILED }
```

## Scalars

| Scalar | Meaning |
|---|---|
| `DateTime` | ISO 8601 timestamp |
| `Decimal` | String-backed decimal for exact monetary values |
| `JSON` | Arbitrary JSON value |

## Pagination

Connection fields use Relay-style cursor pagination:

```graphql
query PageProducts($after: String) {
  products(namespace: "gitstore-test", first: 10, after: $after) {
    edges {
      cursor
      node {
        id
      }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}
```

Use `first` + `after` for forward pagination and `last` + `before` for backward pagination.

## Error Handling

GraphQL errors use the standard response shape:

```json
{
  "errors": [
    {
      "message": "repository not found",
      "path": ["repository"],
      "extensions": {
        "code": "NOT_FOUND",
        "diagnostics": [
          {
            "reason": "REPOSITORY_NOT_FOUND",
            "message": "repository not found",
            "level": "FAILURE"
          }
        ]
      }
    }
  ],
  "data": {
    "repository": null
  }
}
```

Single-resource queries return a null field **and an error**, not silent
absence. Typed selectors (by ID or namespace/name) and `node(id:)` use the
same domain error envelope as mutations. Missing resources use `NOT_FOUND`
with a resource-specific diagnostic reason: `NAMESPACE_NOT_FOUND`,
`PRODUCT_NOT_FOUND`, `CATEGORY_NOT_FOUND`, `REPOSITORY_NOT_FOUND`,
`COLLECTION_NOT_FOUND`, `PRODUCT_VARIANT_NOT_FOUND`, or `FILE_NOT_FOUND`.
If a referenced namespace is missing, the reason is `NAMESPACE_NOT_FOUND`.
Malformed global IDs use `BAD_USER_INPUT` with `INVALID_GLOBAL_ID`.
Clients should branch on `code` and `diagnostics[].reason`, not message text.
Authorization denials retain `FORBIDDEN` without diagnostics or resource
details. Do not interpret other GraphQL errors as permission to create a
resource or as proof of deletion.

### Domain error envelope

Resource lookup domain errors, Git-backed mutation domain errors, and status
conflicts share at most four domain `extensions` keys:

| Key           | Present when                                                          | Value |
|---------------|-----------------------------------------------------------------------|-------|
| `code`        | always                                                                | One of the codes below |
| `diagnostics` | the error has detail (always for `ADMISSION_REJECTED`, `FAILED_PRECONDITION`, `CONFLICT`); omitted for `FORBIDDEN` | One or more entries, see below |
| `phase`       | only `ADMISSION_REJECTED`                                             | `PRE_RECEIVE`: nothing was committed. `POST_RECEIVE`: the commit exists, the last accepted generation is kept and `AdmissionAccepted` becomes `False` |
| `commit`      | only `phase = POST_RECEIVE`                                           | Commit SHA |

A diagnostic is `{ reason, message, level, file?, field?, region? }`. `reason` is a stable SCREAMING_SNAKE string clients should branch on; `message` is for humans; `level` is `FAILURE`, `WARNING` or `NOTICE`; `file` and `field` are set for manifest problems. Clients must ignore unknown keys.

When a producer supplies a valid source location, `region` contains `startLine`
and optional `startColumn`, `endLine`, `endColumn`. Lines and Unicode-code-point
columns are 1-based; `endColumn` is exclusive. Unknown coordinates stay absent.
Regions without a valid repository-relative file or with invalid/reversed
coordinates are omitted (null in diagnostic value reads); no positions are
inferred from byte offsets.

```json
{
  "message": "categories/laptops.md: spec.title is required; categories/laptops.md: spec.parentRef.name must not equal metadata.name",
  "path": ["createCategory"],
  "extensions": {
    "code": "ADMISSION_REJECTED",
    "phase": "PRE_RECEIVE",
    "diagnostics": [
      { "reason": "REQUIRED_FIELD", "message": "spec.title is required", "level": "FAILURE",
        "file": "categories/laptops.md", "field": "spec.title" },
      { "reason": "SELF_PARENT", "message": "spec.parentRef.name must not equal metadata.name", "level": "FAILURE",
        "file": "categories/laptops.md", "field": "spec.parentRef.name" }
    ]
  }
}
```

For `ADMISSION_REJECTED`, `message` is the `file: message` entries joined by `"; "`, byte-identical to the text a Git push prints for the same manifest. A valid region adds the known start line and optional column (`file:line:column: message`); diagnostics without regions retain the original text. For other codes, `message` is free text.

| Code                  | Meaning |
|-----------------------|---------|
| `ADMISSION_REJECTED`  | The manifest failed schema, structural, immutability or policy checks |
| `ALREADY_EXISTS`      | The name is already taken |
| `NOT_FOUND`           | The target or a referenced namespace does not exist |
| `CONFLICT`            | Superseded by a concurrent commit or a resource-version change |
| `FAILED_PRECONDITION` | The target's state forbids the operation (terminating, blocking dependents, missing provenance, bootstrap resource) |
| `BAD_USER_INPUT`      | Malformed arguments, such as `maxDepth` out of range or a cursor from the other list mode |
| `FORBIDDEN`           | Authorization denied; nothing about the resource is disclosed |

Errors raised by other operations continue to use the codes in the table at the end of this section.

#### Category reasons

| `diagnostics[].reason` | `code` |
|------------------------|--------|
| `INVALID_ENVELOPE`, `REQUIRED_FIELD`, `INVALID_FIELD`, `SELF_PARENT`, `PARENT_TERMINATING`, `CROSS_NAMESPACE_REFERENCE`, `IMMUTABLE_NAME`, `IMMUTABLE_NAMESPACE`, `POLICY_DENIED`, `VALIDATION_FAILED` (fallback for unmapped checks) | `ADMISSION_REJECTED` |
| `CATEGORY_TERMINATING`, `CHILD_CATEGORIES_PRESENT`, `PROVENANCE_UNAVAILABLE`, `CATEGORY_NOT_TERMINATING`, `PRODUCT_DECOUPLING_INCOMPLETE` | `FAILED_PRECONDITION` |
| `CATEGORY_ALREADY_EXISTS` | `ALREADY_EXISTS` |
| `CATEGORY_NOT_FOUND` | `NOT_FOUND` |
| `SUPERSEDED`, `RESOURCE_VERSION_CONFLICT` | `CONFLICT` |
| `INVALID_ARGUMENT` | `BAD_USER_INPUT` |

`PROVENANCE_UNAVAILABLE` means `updateCategory` and `deleteCategory` cannot target the category: it has no recorded repository and path, or it was admitted from a ref other than the default branch (API mutations commit only to the default branch).

#### Warnings on success: `extensions.admission`

Non-fatal findings from a successful commit are returned at the top level of the response, never inside `data`:

```json
{
  "data": { "a": { "category": { "id": "..." } }, "b": { "category": { "id": "..." } } },
  "extensions": {
    "admission": [
      { "path": ["b"], "commit": "9f2c...",
        "diagnostics": [{ "reason": "MEDIA_UNRESOLVED", "message": "...", "level": "WARNING",
                          "file": "categories/tv.md", "field": "spec.media" }] }
    ]
  }
}
```

`path` is the response path of the mutation field, so it reflects aliases. The key is omitted when there is nothing to report and never overwrites other top-level extension keys.

### Other error codes

| Code               | Meaning                                       |
|--------------------|-----------------------------------------------|
| `NOT_FOUND`        | Requested resource does not exist             |
| `VALIDATION_ERROR` | Input validation failed                       |
| `CONFLICT`         | Requested change conflicts with current state |
| `INTERNAL_ERROR`   | Server error                                  |

## Related Docs

- [User Guide](user-guide.md)
- [Developer Guide](developer-guide.md)
- [Product Spec](products/product-spec.md)
- [ProductVariant Spec](products/product-variant-spec.md)
- [CategoryTaxonomy Spec](categories/category-taxonomy-spec.md)
- [Collection Spec](collections/collection-spec.md)
- [GraphQL schema files](../shared/schemas/)
