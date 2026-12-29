# Configure local authorization

The `simple` authorization provider selects `rbac-local` and reads a YAML
policy from `api.authorization.simple.policy_file` (environment variable
`GITSTORE_API__AUTHORIZATION__SIMPLE__POLICY_FILE`). See
[configuration](configuration.md#authorization-and-user-directory) for provider
settings and [the example policy](../gitstore-api/policy.yaml.example) for the
development baseline and commented examples you can adapt. `rbac-local` is
development/evaluation-only; reviewing its administrator and anonymous read
grants does not establish production readiness. Git-backed RBAC/embedded OPA
deployment qualification remains unclaimed and does not gate alpha review.
Selecting OPA enables dynamic RBAC writes and AccessReview by default, subject
to readiness and existing authorization; explicit false opts out of both.
See [authorization configuration](configuration.md#authorization-and-user-directory).

## Identity provider boundaries

AuthN validates credentials, UserDir supplies trusted profiles/groups, and AuthZ
evaluates the resulting principal. Selecting a directory does not replace
authentication or grant permissions. For the reference human identity stack,
pair the `oidc` AuthN chain entry with Kratos UserDir; keep workload AuthN configured
separately and GitStore-authoritative for ServiceAccount UID, keys and enablement.
See the [authorization group contract v1](authorization-groups-v1.md) for
effective group identities, directory mapping and their limits.

The winning AuthN provider determines the authenticated subject: `oidc-jwt`
uses its configured username claim with `sub` fallback; `static-users` uses
the authenticated static username. These are runtime authentication-method
and diagnostic identifiers, not AuthN chain selectors: configure `oidc` or
`simple` respectively. The `api.userdir.kratos.mappings[].provider` value
matches the runtime identifier, such as `oidc-jwt`. Directory enrichment
preserves the subject, issuer and authentication method regardless of the
selected UserDir. Directory usernames and identity UIDs do not identify User
bindings or USER namespaces.

Public OIDC client metadata is configured separately under `api.discovery`.
Its approved metadata source must match the verifier's issuer; advertised
profiles are constrained by that issuer's validated metadata and never contain
client secrets or access tokens. Endpoint credential bindings must explicitly
select Bearer delivery and accepted audiences. This publication does not enroll
clients, authenticate users, or grant authorization; callers still require
valid verifier-audience tokens and ordinary AuthZ bindings.
See [public discovery configuration](configuration.md#public-discovery) for
pre-registration, PKCE, device-flow and resource-target prerequisites.

The `subjectUsername` condition matches the resource name to the authenticated
subject while still requiring a valid directory username and a trusted Staff
or Customer profile. The sample namespace-creator binding grants only Staff
permission to create their own USER namespace; immutable ownership checks
remain independent of the authorization provider.

Avoid the `simple` AuthN and UserDir providers in production, including mixing
static credentials with OIDC/Kratos profiles. `none` is an unauthenticated
principal method, not a supported UserDir configuration value. These static
credential combinations do not provide a shared production identity authority.
Directory group changes are subject to bounded replica freshness. Best-effort
workload mirrors may stay missing or stale after delivery loss; they cannot
restore a disabled/deleted GitStore account or transfer groups on name reuse.
See [identity provider settings](configuration.md#authorization-and-user-directory).

## Check the current caller's access

The authenticated Admin `me` query exposes the trusted caller's subject and a
`selfAccessReviews` field. Self-review derives identity from the authenticated
request and group membership from UserDir; callers cannot substitute a subject
or supply hypothetical groups. Anonymous, missing, malformed or expired
credentials do not produce a self-review.
Use the [self-review query and variables](api-reference.md#current-user-and-self-access-reviews)
with the same private credential used for normal Admin operations.

Each review checks one canonical action against a selector: an existing
resource ID, an existing namespaced resource path, or a Namespace context for
a namespaced operation. The action determines resource kind and authorization
scope. Selectors do not describe proposed mutations, and request metadata
cannot override the target's resolved scope.

A batch contains 1–32 reviews and uses one resolved scope and one policy
capture. Every item must be cluster-scoped or refer to the same Namespace
incarnation; mixed or indeterminate scopes reject the batch as a whole. The
root Namespace `gitstore-system` is a distinct Namespace scope, not cluster
scope, even though its policy capture uses the cluster tier. The
batch shares a ten-second deadline. When the scope is safely determined,
individual failures may appear as null items with indexed errors; results
preserve input order. A hidden or absent namespaced ID or path cannot safely
establish scope, so it rejects the field generically instead. The response does
not distinguish hidden from absent targets or disclose their names or scope.

Self-review is supported only when the selected authorization adapter
explicitly provides pinned, authoritative review evidence for the requested
action and selector. Generic authorization support alone is not enough.
When authoritative policy state is ready, Git-backed OPA supports
`product.read` and `role.read` by ID or namespace path, `product.list` with
`inNamespace`, and `clusterRole.read` by ID. It can also evaluate
`namespace.create` without a target and `product.create` with an accessible
`inNamespace` context, subject to the coverage proof below. Other
action/selector combinations are not currently supported. `rbac-local` is a
development/evaluation provider without that pinned capture and is not used
as a fallback. Unsupported provider/action combinations return
`UNSUPPORTED_CAPABILITY`; an unavailable policy capture returns retryable
`AUTHORIZATION_UNAVAILABLE`. Neither is reported as a policy denial.

A review describes the captured policy state; it does not reserve permission,
write policy or guarantee that a later operation will be allowed. The
operation checks current authorization again. For the two create reviews, OPA
returns a pinned allow or deny only when its policy proof establishes that
missing proposal facts cannot change the outcome. An unrestricted matching
grant can prove an allow; no possible matching grant can prove a denial. For
Product creation, the existing Namespace and its owner are known, so a matching
owner condition can contribute to proving an allow, and a false owner condition
can rule out a candidate. Conditions involving unknown proposal facts or name
restrictions can prevent a definitive proof. Then it reports
`UNSUPPORTED_CAPABILITY` with `REVIEW_CONTEXT_REQUIRED`,
even if a specific proposal might be allowed or denied. Missing facts include
the proposed Namespace name or tier and Product name or visibility. The proof
is conservative and does not resolve every conditional policy; the response
never invents proposal defaults or exposes policy details.

Self-review bypasses only the reviewer permission check for the authenticated
caller. The separate `accessReview(review:)` query still requires
`role.access-review.create` or `clusterRole.access-review.create`, even when
reviewing oneself. Its explicit subject/groups/context inputs retain their
hypothetical semantics; trusted groups used by self-review do not make that
review hypothetical.

## Roles and binding scope

A role defines allowed resource/verb pairs. A binding grants those rules to
users, groups or service accounts. Defining a role alone grants no access.

| Policy field | Purpose |
| --- | --- |
| `roles` | Named `Role` definitions for use with namespaced bindings |
| `clusterRoles` | Named `ClusterRole` definitions reusable with either binding tier |
| `roleBindings` | Require `namespace`; reference a `Role` or `ClusterRole` and grant access only within that namespace |
| `clusterRoleBindings` | Reference a `ClusterRole`, omit `namespace`, and grant access across namespaces and to cluster-scoped resources |

Role definitions themselves have no namespace. A `RoleBinding` referencing a
`ClusterRole` still grants access only in its specified namespace. Cluster-scoped
resources such as `namespace` and `serviceAccount` require a
`ClusterRoleBinding`; a namespaced binding cannot grant those actions.

Human-directory capabilities are cluster-scoped: `user.create`, `user.read`,
`user.list`, `user.update`, `user.delete` and `user.group.update` (resource
`user/group`, verb `update`). The shipped default grants them only through
`cluster-admin`; catalogue `admin`, `edit`, `view` and controller roles do not
receive them. Registering these capabilities does not enable an endpoint by
itself or grant access without a binding.

### Deployment diagnostics access

Reading `deploymentDiagnostics` requires the cluster-scoped
`deployment.diagnostics.read` action, evaluated by the selected authorization
provider. To grant it in an `rbac-local` policy, add a ClusterRole and a
ClusterRoleBinding for the intended operator:

```yaml
clusterRoles:
  diagnostics-reader:
    rules:
      - resources: [deployment/diagnostics]
        verbs: [read]
clusterRoleBindings:
  - roleRef: {kind: ClusterRole, name: diagnostics-reader}
    subjects: [{kind: Group, name: operators}]
```

Merge these entries into the existing policy rather than repeating its
top-level keys. A namespaced binding cannot grant this cluster-scoped action.
The existing cluster-admin wildcard rule (`resources: ["*"]`, `verbs: ["*"]`)
also covers the action when bound at cluster scope; adding the action expands
what that wildcard can authorize. No new grant is implied for ordinary users
or by `iam.manage`. Diagnostics access does not grant configuration access,
and does not require the authorization provider to support self-review.
See [deployment diagnostics](api-reference.md#deploymentdiagnostics) for the
returned information and its limits.

### Deployment configuration access

The separate cluster-scoped `deployment.configuration.read` action authorizes
`deploymentConfiguration`. Grant `read` on `deployment/configuration` in a
ClusterRole and bind it at cluster scope. Diagnostics access and `iam.manage`
do not grant configuration access. A cluster-scoped `*` resource and `*` verb
grant includes this action. The selected authorization provider evaluates the
request; self-review support is not required.

Admin GraphQL HTTP responses use `Cache-Control: private,no-store`, including
mixed operations, denied access and invalid requests. This conservative policy
also covers unauthenticated Admin requests; it does not change public endpoint
or playground caching policies.

Subjects use `kind: User`, `Group` or `ServiceAccount`. User names must match the
authenticated subject, and group names must match effective trusted principal
groups. Service accounts use their bare cluster-wide name,
such as `gitstore-controller-manager`, with no namespace or subject prefix.
Bindings grant permissions; they do not create identities or enroll service
accounts.

### Content editor preset

The local policy's unbound `content-editor` ClusterRole contains only namespace-scoped actions:
`product` and `productVariant` read/list/watch/update; `translation`
read/list/watch/create/update; `file` read/list/watch; and
`product/management` and `productVariant/management` read/list.
Grant it explicitly with a RoleBinding in the intended namespace. It does not
grant repository writes, deletes, purges, status writes or access management.
No users or bindings are created by this preset. A ClusterRoleBinding would
extend its namespaced permissions across namespaces; do not use one for a
namespace-confined editor.

Git-backed OPA does not reserve or automatically overlay `content-editor`:
existing operator-defined roles with that name keep their original rules and
bindings. Install the [unbound Role preset](../config/rbac/roles/content-editor.yaml)
shown below explicitly in your chosen
namespace's canonical RBAC repository (`rbac/roles/content-editor.yaml`),
replacing `acme` with that namespace. If the Role already exists, inspect it
and choose a different name rather than replacing its rules. An existing
ClusterRole with this name remains a separate resource; bindings referencing
it continue to use its original permissions. This Role grants nothing until
an explicit RoleBinding references it.

```yaml
apiVersion: rbac.authorization.gitstore.dev/v1beta1
kind: Role
metadata:
  name: content-editor
  namespace: acme
spec:
  rules:
    - resources: [product, productVariant]
      verbs: [read, list, watch, update]
    - resources: [translation]
      verbs: [read, list, watch, create, update]
    - resources: [file]
      verbs: [read, list, watch]
    - resources: [product/management, productVariant/management]
      verbs: [read, list]
```

Product and variant update permission is not field-granular. Variant SKU and
pricing fields are already defined in the source model; when variants ship in
your deployment, editor update authority includes those fields. This is not a
claim that variant lifecycle support is live on any installation.

### Public repository content and upgrades

The shipped public-reader binding grants both `system:authenticated` and
`system:unauthenticated` only `repository.contents.read`, conditional on
`visibility` being exactly `public`. Missing visibility and private content
remain denied by that binding. It grants no general anonymous catalog reads
or writes.

Git-backed OPA overlays protected release-owned builtins on each cluster
snapshot; they are not persisted Git seeds. A release restart rebuilds them
with the new builtin digest while preserving stable role and binding UIDs and
operator-authored Git resources. Git cannot shadow or mutate these definitions.
Use a coordinated API release restart rather than mixing builtin versions.
Existing `rbac-local` policy files are operator-owned and are not automatically
rewritten: merge both public-reader subjects and the unbound editor definition
from the shipped example into the configured file, then reload the provider.

## Define a Role and bind it to a namespace

This complete minimal policy lets `alice` read or update two repositories and
two products in `acme`, and read the contents of `catalog`:

```yaml
apiVersion: rbac.authorization.gitstore.dev/v1beta1
kind: RbacLocalConfiguration
defaultDeny: true
roles:
  catalog-maintainer:
    rules:
      - resources: [repository]
        verbs: [read, update]
        resourceNames: [catalog, seasonal-catalog]
      - resources: [product]
        verbs: [read, update]
        resourceNames: [coffee, tea]
      - resources: [repository/contents]
        verbs: [read]
        resourceNames: [catalog]
roleBindings:
  - namespace: acme
    roleRef: {kind: Role, name: catalog-maintainer}
    subjects: [{kind: User, name: alice}]
```

This is a focused access example. When adapting the development baseline, merge
these entries into its existing mappings and lists so the API and controller
retain their required service grants. Do not repeat top-level YAML keys.

## Bind a reusable ClusterRole within a namespace

The shipped example defines `view`, `edit` and `admin` ClusterRoles. Add this
entry to its `roleBindings` list to grant `catalog-readers` the `view` rules only
in `acme`:

```yaml
roleBindings:
  - namespace: acme
    roleRef: {kind: ClusterRole, name: view}
    subjects: [{kind: Group, name: catalog-readers}]
```

To grant the same role across namespaces, use a cluster binding instead:

```yaml
clusterRoleBindings:
  - roleRef: {kind: ClusterRole, name: view}
    subjects: [{kind: Group, name: catalog-readers}]
```

Choose the binding tier deliberately: a cluster binding to `view` grants its
namespaced read permissions in every namespace.

## Collection access

Every Collection operation is authorized separately, in the Collection's
namespace, so a role can grant one capability without the others:

| Operation | Action |
| --- | --- |
| `collection`, `node`, `nodes` lookup; `status.resolved.memberCount` | `collection.read` |
| `collections` list | `collection.list` |
| `watchCollections`, `watchResources(kind: "Collection")` | `collection.watch` |
| `createCollection` | `collection.create` |
| `updateCollection` | `collection.update` |
| `deleteCollection` (starts foreground deletion) | `collection.delete` |
| `Collection.products` page and its `totalCount` | `product.list`, on top of the `collection.read` needed to reach the Collection |
| `updateCollectionStatus` | `collection.status.write` (resource `collection/status`) |
| `applyCollectionMembership` | `collection.membership.write` (resource `collection/membership`) |
| `completeCollectionDeletion` | `collection.purge` |

The shipped `view` and `edit` roles never include the controller actions. The
`controller` role holds status, membership and purge; `admin` holds purge but
not status or membership writes. Reading a Collection never grants its members,
and listing members never grants the Collection.

A denied or revoked caller receives no payload, count or cursor and causes no
write. Access is checked on every request, including each page of a
`Collection.products` traversal and, while a watch runs, on the open stream.
Restoring a revoked grant continues a traversal that is still within its
15-minute limit.

## Restrict rules with resourceNames

`resourceNames` is an optional list of exact, case-sensitive resource names.
Use `catalog` for a repository named `catalog`, not its UUID, Git URL or
`acme/catalog`. Use product names such as `coffee` for product rules and bare
service-account names for `serviceAccount/token` rules. A repository's name on
a `repository` rule does not restrict a separate `product` rule or grant
`repository/contents` access; each rule names the resource it authorizes.

- Omitting `resourceNames` or setting it to `[]` allows all names within the
  binding's scope. `resourceNames: ["*"]` matches the literal name `*`; it is
  not a wildcard.
- List and watch requests have no instance name. A rule restricted by
  `resourceNames` cannot grant them, and the list is not a result filter. Add a
  separate unrestricted list/watch rule only if the subject should have that
  broader access.
- Keep create grants in separate rules without `resourceNames`. The current
  local provider does not reject `create` rules containing `resourceNames`:
  it applies its usual exact-name check when the request supplies a proposed
  name. A request without a name cannot match such a rule.
- Grants are additive. A broader rule or another matching binding can allow
  access outside a name list; there are no deny rules to override that grant.
- A rule must match the resource/verb pair, binding scope, resource name and
  every `when` condition together. Permissions from separate rules cannot be
  combined to satisfy parts of a single authorization check.

For example, the baseline's `controller-token` ClusterRole grants
`serviceAccount/token` with verb `issue` only for
`resourceNames: [gitstore-controller-manager]`. Its cluster binding is required
because service accounts are cluster-scoped.

## Apply when conditions

`when` is a list of conditions that must all match within one rule. Omit it for
an unconditional rule. Conditions use trusted authorization facts supplied by
the operation; they do not read arbitrary request fields. A condition on an
attribute that the operation does not supply denies access, including with
`neq` or `notIn`.

### Ownership and transfers

`owner` requires the resource's owner to match the authenticated subject or one
of its trusted groups. For example, add this rule to a Role and bind it in the
intended namespace to allow updates only to repositories the subject owns:

```yaml
rules:
  - resources: [repository]
    verbs: [update]
    when: [owner]
```

`targetOwnerMember` requires the transfer target to match the subject or one of
its trusted groups. Use both conditions to require ownership of the source and
membership in the target owner:

```yaml
rules:
  - resources: [repository]
    verbs: [transfer]
    when: [owner, targetOwnerMember]
```

Transfer requests must supply a valid `targetOwnerRef`. A namespaced transfer
grant still requires source ownership even if `owner` is omitted. An
unconditional cluster binding can override source ownership; an unconditional
transfer rule can override target membership. Use explicit conditions when
those restrictions should apply.

### Attribute comparisons

Supported attributes are `namespace`, `tier` and `visibility`. Comparisons are
case-sensitive. Namespace tiers use `USER` or `ORGANIZATION`; repository
visibility uses `public` or `private`.

| Operator | Operand | Example | Meaning |
| --- | --- | --- | --- |
| `eq` | String `value` | `{attr: tier, op: eq, value: USER}` | Only the USER tier |
| `neq` | String `value` | `{attr: visibility, op: neq, value: private}` | A supplied visibility other than private |
| `in` | Nonempty string list `values` | `{attr: namespace, op: in, values: [acme, storefront]}` | Either listed namespace |
| `notIn` | Nonempty string list `values` | `{attr: namespace, op: notIn, values: [restricted, internal]}` | A supplied namespace outside the list |

Do not combine `value` and `values`. Quote strings that YAML could interpret as
booleans or numbers, for example `value: "true"`.

The baseline's `namespace-creator` ClusterRole uses a tier comparison:

```yaml
rules:
  - resources: [namespace]
    verbs: [create]
    when: [{attr: tier, op: eq, value: USER}]
```

Bind it with a `ClusterRoleBinding` because namespaces are cluster-scoped. This
rule grants creation of USER namespaces without restricting resource names.

Multiple comparisons can narrow a single grant. This ClusterRole rule permits
repository-content reads only in `acme` or `storefront`, and only for public
repositories:

```yaml
rules:
  - resources: [repository/contents]
    verbs: [read]
    when:
      - {attr: namespace, op: in, values: [acme, storefront]}
      - {attr: visibility, op: eq, value: public}
```

As an alternative, this rule excludes named namespaces and private repositories:

```yaml
rules:
  - resources: [repository/contents]
    verbs: [read]
    when:
      - {attr: namespace, op: notIn, values: [restricted, internal]}
      - {attr: visibility, op: neq, value: private}
```

The alternative permits any other supplied namespace and any other supplied
visibility, so it is broader than an explicit allow-list if new values are
introduced. A namespaced binding would further confine either rule to its
namespace. Another matching rule or binding can still grant broader access.

## Policy format and deployment

Use `apiVersion: rbac.authorization.gitstore.dev/v1beta1` and
`kind: RbacLocalConfiguration`. Unmatched requests are denied; `defaultDeny`
may be omitted or set to `true`. Legacy action lists and deny rules are rejected.
Resources and verbs are case-sensitive and must be supported pairs, such as
`repository`/`read` or `repository/contents`/`write`. Unknown fields, duplicate
keys, undefined role references and invalid pairs cause policy validation to
fail.

Deploy the reviewed file at the configured policy path on every API replica.
Keep the same policy revision across replicas and verify both allowed and
denied operations with the intended identities, including access to another
namespace and another resource name. A successful named read does not prove
that a list, watch or Git push is authorized; those operations require their
own grants.

Repeat these checks after policy reloads and API replacement, including a
rejected policy reload. After an ownership transfer, verify ownership-derived
access moves to the new owner on every replica. Exercise
named reads, global-ID reads and mixed-resource batches separately from lists;
an allowed read of one resource does not authorize a batch containing another.

## Decision diagnostics

Structured `authz decision` logs include outcome, reason, provider, request ID
and provider-call latency (`latency_ns` and the existing `latency_ms`).
For a loaded `rbac-local` policy, `policy_digest` identifies the immutable
policy used for that decision, even if a reload finishes before logging.
Compare this digest across replicas when investigating differing decisions;
it is not a claim that the current policies still match.

Log identity fields are bounded to 256 UTF-8 bytes and reasons to 2,048 bytes;
`fields_truncated=true` marks truncation. Invalid UTF-8 is replaced with `?`.
A malformed policy digest is omitted and marked `invalid_policy_digest=true`.
Claims and resource attributes are not logged. Provider errors log an
`error_class` (`provider_error`, `canceled` or `deadline_exceeded`), not the raw
error text. Diagnostic formatting does not rewrite returned decisions or errors.

`gitstore_authz_decision_duration_seconds` records provider-call duration and
counts through the [existing telemetry configuration](configuration.md), even
when decision logging is disabled. Its only labels are registered `action`
(unregistered actions become `unknown`) and `outcome` (`allow`, `deny`,
`challenge`, `invalid` or `error`). Subjects, resources, requests and policy
digests are never metric labels. This is provider timing, not end-to-end request
latency or a sustained-capacity result.

## Reload diagnostics

Complete provider-registry reload attempts emit `auth provider registry reload
accepted` or `auth provider registry reload rejected`. These logs identify the
active authorization provider, compiled action-catalog digest and, when supported,
loaded policy digest. Rejected candidates retain the previous registry and its
identity; raw candidate errors and policy contents are not logged. The caller
still receives the original reload error. Duration includes time waiting for
another reload, candidate construction, publication and retired-provider cleanup.

`gitstore_authz_registry_reloads_total` exports through the existing native
Prometheus and OTLP paths with only `outcome=accepted|rejected`. Startup and direct
provider-only reloads are not complete registry reload attempts and do not
increment it. Policy, catalog and provider identities are never metric labels.
Snapshot diagnostics read immutable in-memory metadata without policy-file I/O
or changing authorization decisions. Matching digests help compare replica
configuration; they do not prove replacement recovery or sustained-load behavior.
