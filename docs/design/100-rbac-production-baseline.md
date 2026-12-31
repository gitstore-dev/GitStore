# Prospective production RBAC baseline

**Status: baseline/default-functionality implementation merged; memdb startup correction in this PR; broader baseline proposed.**
Public OPA startup, public-reader subjects and Content editor were merged in
[GitStore PR #657](https://github.com/gitstore-dev/GitStore/pull/657).
[GitStore PR #658](https://github.com/gitstore-dev/GitStore/pull/658) merged
default-enabled OPA writes and AccessReview. This document is not a production
policy, binding, membership, bundle,
deployment instruction or authorization to publish additional roles.

The explicitly authorized changes are public OPA startup, default-enabled dynamic
RBAC writes and AccessReview when OPA is selected, signed-in access to public
repository content, and the unbound Content editor preset with accepted
whole-resource product/variant updates. Explicit false remains an operator opt-out.
The existing personal-namespace
creation and owner-access behavior below is distinguished from those changes.
Other preset proposals and human administrator assignments remain unapproved.
Deployment qualification is unclaimed, not an alpha activation/review gate.
No live users or assignments were created.

Current source references are the development-only
[local policy](../../config/policy.yaml),
[local policy example](../../gitstore-api/policy.yaml.example),
[Git-backed release builtins](../../gitstore-api/internal/rbac/builtins.go),
[public runtime constructor](../../gitstore-api/internal/app/server.go) and
[operator-installed Content editor template](../../config/rbac/roles/content-editor.yaml).
These links describe the current implementation source, not
release publication or target deployment validation.
The approved startup activation does not require a claim of production capacity
qualification; production deployment, identity integration, sustained load and
replacement/fault acceptance remain separate evidence.

## Current implementation and standard groups

- Selecting `opa` through the public `NewServer` constructor now starts the
  dynamic runtime. Configuration bounds, bootstrap, complete snapshots and
  freshness/readiness remain required; authorization fails closed until ready.
  Dynamic RBAC writes and AccessReview default to enabled when OPA is selected.
  Explicit `writes_enabled = false` remains an operator opt-out; file/overlay/env
  precedence and static-provider behavior are unchanged. This enables functionality,
  not grants or automatic administrator selection. Replica, performance, capacity
  and cutover acceptance do not gate alpha review.
- Memdb startup publishes each required source's read frontier through API-owned,
  lease-fenced workers after inline source/journal publication completes.
  Scylla continues using its CDC frontiers. Neither manual progress injection
  nor an already-enrolled controller is required to create the first configured
  administrator; readiness and explicit administrator selection are unchanged.
- Both `system:authenticated` and `system:unauthenticated` receive only
  `repository.contents.read` from the public-reader binding, conditional on
  visibility being exactly `public`. Missing/wrong-type visibility and private
  content do not match. This is not an anonymous catalog-list or write grant.
- Content editor is shipped unbound in the local policy and as a namespaced
  Git-backed Role template requiring explicit installation and a separate
  explicit RoleBinding. It is not a new release-owned ClusterRole or an
  automatically installed/bound human role.
- The [standard group contract v1](../authorization-groups-v1.md) records
  existing normalization and trusted-directory behavior. Authentication
  normalizes `system:authenticated`/`system:unauthenticated` and verified
  ServiceAccount markers; enrichment can remove the ServiceAccount marker
  when its directory mirror is absent or mismatched. Eligible trusted profiles
  synthesize `system:staff`/`system:customers`; Kratos ordinary groups use exact
  `system:group:<name>` identities. OIDC role/group claims do not supply these
  trusted directory facts. The contract creates no group instances or grants.

## Selected boundaries

| User-selected boundary | Current implementation and limit |
| --- | --- |
| Personal namespace creation | Existing Git-backed `namespace-creator` permits eligible `system:staff` principals to create a `USER` namespace matching their authenticated subject, requiring both `USER` and `subjectUsername`. The condition requires a valid directory username and trusted Staff or Customer profile; the Staff binding narrows it to Staff. The AuthN-selected subject is not necessarily the directory username or identity UID. The local development policy still differs: its authenticated binding and tier-only condition are unchanged by this PR. |
| Personal namespace owner access | Existing managed `namespace-owner-access` grants namespace-full-control to the verified eligible active Staff owner of a live `USER` namespace, using the AuthN-selected owner subject and namespace-scoped binding. Controller identity, issuer/directory resolution, lifecycle and readiness checks apply. This PR does not add Staff-wide owner or private-resource grants. |
| Public-content access | Merged in #657 for both authenticated and unauthenticated subjects: `repository/contents: read` only when visibility is `public`. It grants no writes, private content or general repository listing. |

These source boundaries are not evidence that a group instance exists, that a
specific user is eligible, or that policy is active on a deployment. Identity mappings and
the public-visibility attribute must be verified for the target installation.
There is **no proposed default Staff-wide read grant** for private repositories.
`system:group:demo-readers` is a trusted-directory group identifier on the
documented provider path, not a standardized group or production grant.

## Reference roles and bindings

Roles define resource/verb rules; **bindings**, not definitions, grant them.
A namespaced binding to a ClusterRole is still namespace-scoped. The two
current providers remain intentionally non-interchangeable:

| Reference component | Current shipped local policy | Current Git-backed release builtins |
| --- | --- | --- |
| `namespace-creator` | Development configuration allows `USER` creation for `system:authenticated` without `subjectUsername`; unchanged here. The example instead requires `USER`/`subjectUsername` and `system:staff`. Existing operator files are not rewritten. | Requires `USER` and `subjectUsername`, and binds `system:staff`. |
| `public-reader` | Defines public-only `repository/contents: read` and binds both authenticated and unauthenticated groups. Existing operator files need explicit merge/reload. | Same conditional rule and two groups; rebuilt as protected release definitions. |
| `namespace-owner` | Defines namespace read/update/delete/transfer conditioned on `owner` and binds `system:authenticated`. | Same conditional role and subject binding; this is separate from managed namespace resource access. |
| `admin`, `edit`, `view`, `cluster-admin` | Existing reusable roles; the development sample's existing `admin` fixture binding is unchanged. | Existing reusable roles, without that human binding among release-owned bindings. `admin` also includes role/roleBinding management and access review; controller rules include RBAC lifecycle/managed-binding actions absent from the local sample. Initial administrator bootstrap uses a separately configured authenticated subject; this PR makes no assignment choice. |
| `content-editor` | Unbound ClusterRole merged in #657 with the approved matrix below. Use an explicit namespaced binding for confinement. | Not a release builtin. The supplied namespaced Role template must be installed explicitly, then bound explicitly; its default `acme` namespace is illustrative and must be adapted. |
| Internal identities | Binds controller and controller-token roles to `gitstore-controller-manager`, and `system:api-internal` to user `system:api`. | Contains corresponding release-owned system bindings. These are service/internal identities, not human administrator choices. |

The full Git-backed builtin role set is `cluster-admin`, `admin`, `edit`,
`view`, `namespace-full-control`, `namespace-owner`, `namespace-creator`,
`controller`, `controller-token`, `system:api-internal` and `public-reader`.
The shipped local role set has the same names except `namespace-full-control`,
and additionally defines the unbound `content-editor`. No Merchandiser or
Developer preset is registered by this PR; existing operator-authored roles
are independent of these shipped definitions.

Adding a release-owned `content-editor` would collide with an existing
operator ClusterRole and could fail cluster translation or freeze ownership.
This PR deliberately does not reserve that name. Existing same-name
ClusterRoles and UID-bound grants retain their original permissions and
author update/delete ownership. A separately installed namespaced Role cannot
adopt or broaden those bindings. If a target Role already exists, inspect it
and choose a different name instead of overwriting its rules.

The Git-backed built-in also defines `namespace-full-control`, covering
registered namespace-scoped actions. For an eligible live `USER` namespace
with a verified active Staff owner, the controller manages a
`namespace-owner-access` binding to that role using the verified
AuthN-selected owner subject. This is not a Staff-wide binding, nor a grant to
all authenticated users or all namespace owners. Owner eligibility, issuer
and lifecycle are checked; readiness and policy-cache readiness are distinct.
The local policy has no equivalent release-owned role and managed
binding. Do not assume it gives personal namespace owners the same resource
access.

## User-facing role presets

Present roles in terms of the work people do, without exposing internal role
or binding names as the primary experience. Other presets remain proposals,
not approved roles or grants:

| Preset | Intended work |
| --- | --- |
| Administrator | Manage access and resources within the assigned scope. |
| Editor | Make changes to resources within the assigned scope. |
| Viewer | Inspect the catalog without changing it. |
| Merchandiser | Manage products and categories. |
| Content editor | Update product content and translations. |
| Developer | Work with repository contents. |

This PR contains the [operator-installed template](../../config/rbac/roles/content-editor.yaml)
and unbound local preset. Neither proves installation, membership or effective
access on any target. There is no new cosmetic UI or automatic assignment.
Administrator/Editor/Viewer correspond to existing rule families, not newly
approved human assignments; Merchandiser and Developer remain draft presets.

Review the exact permissions, resource scope and possible overlap for each
preset before installation or binding. The Content editor name describes an
intent, not an enforceable content-only boundary: its accepted whole-resource
product/variant updates include non-content fields. In particular, catalog
viewing does not necessarily include repository contents. Assignment must be
explicit; a preset name alone grants no access. Show public access as a
visibility setting, not a role users must assign. The approved public-content
boundary includes signed-in users as well as anonymous users.

## Draft permission matrix for review

The matrix records the accepted Content editor permission shape alongside
unapproved preset proposals; it is not evidence that any role is installed,
bound, release-owned, or effective. Labels express intended work, not
implemented UI or permission guarantees. All proposed human bindings are
namespace-scoped unless otherwise noted; subjects, targets and administrative
scope are undecided.
The [current builtins](../../gitstore-api/internal/rbac/builtins.go)
are the reference for Administrator, Editor and Viewer. Content editor uses
the approved local preset and operator-installed template, not a release
builtin. Merchandiser and Developer remain proposals.

Approval covers OPA startup/default functionality and the public-content and
Content editor decisions above.
All other presets and proposed permissions remain for review; in particular,
this does not approve administrative bindings or claim deployment qualification.

Shorthand: **R** = `read`, `list`, `watch`; **W** = R plus `create`,
`update`, `delete`; **M** = `product/management` and
`productVariant/management`, `read` and `list`; **Core** = `repository`,
`categoryTaxonomy`, `product`, `productVariant`, `collection`, `file`.

| Preset | Namespace-scoped resource and verb rules |
| --- | --- |
| Administrator | Core W plus `transfer`; `translation` W; `repository`, `categoryTaxonomy`, `product`, `productVariant` `purge`; `role` and `roleBinding` W; `role/access-review` `create`; M. Mirrors existing Git-backed `admin`, not cluster-admin. Human assignment remains unapproved. |
| Editor | Core and `translation` W; M. Mirrors existing `edit`; human assignment remains unapproved. |
| Viewer | Core and `translation` R; M. Mirrors existing `view`; human assignment remains unapproved. |
| Merchandiser | `product`, `productVariant`, `categoryTaxonomy`, `collection` R plus `create`, `update`; `file` R; M. |
| Content editor | `product`, `productVariant` R plus `update`; `translation` R plus `create`, `update`; `file` R; M. **Broad whole-resource product/variant updates are accepted; see future pricing/SKU controls below.** |
| Developer | `repository` R; `repository/contents` `read`, `write`. Repository selection remains subject to review. |

Review implications before approving any binding:

- **Content editor / future pricing and SKU controls:** Broad whole-resource
  `update` on products and variants is accepted, including non-content fields.
  The current ProductVariant
  authoring type declares `spec.sku` and `spec.pricing`
  ([source](../../gitstore-api/internal/catalog/product_variant.go));
  the Product authoring type declares neither
  ([source](../../gitstore-api/internal/catalog/product.go)).
  These fields also exist at source revision `9d775794`; that is not
  production shipping evidence. Update authority is resource/verb-level, not
  field-granular, and includes pricing/SKU where the target variant lifecycle
  supports them. Keep a separate review item for pricing/SKU controls when
  variants ship on the target; do not imply field-level protection now.
- **Developer scope and admission:** Without `resourceNames`, the proposed
  namespace binding covers every repository in that namespace. If only named
  repositories are intended, use reviewed exact `resourceNames` restrictions
  on both relevant rules, or resolve the broader scope explicitly.
  `resourceNames` is not a list-result filter: requests without a resource name
  are not granted by a restricted rule. Git content write alone does not
  authorize catalog changes: a push may be accepted by transport while
  admission denies materialization of its changes.
- **Administrator limits and effects:** This namespace-scoped role does not
  grant global role management or unconditional `bind`/`escalate`.
  Authorization and escalation checks still apply to role and binding changes.
  Deletion is resource-specific: repository, category, product and variant
  deletions use termination and separately authorized `purge` completion,
  subject to their own guards and finalizers. Collection deletion instead
  hard-deletes its record after admission cleanup. In the current source,
  pushed File deletion hard-deletes the record without a finalizer or reference
  check; no `deleteFile` mutation exists. Its proposed finalization and
  retained-payload behavior in
  [ADR 0008](../ADRs/0008-file-lifecycle.md)
  are not the implemented deletion contract, as the
  [ADR index](../ADRs/README.md)
  explains. Translation has `delete`, not a corresponding `purge` in this
  matrix. `transfer` changes ownership subject to ownership and domain
  invariants. Review lifecycle effects and recovery separately for each type.
- **Public versus signed-in access:** the selected boundary includes both
  `system:unauthenticated` and `system:authenticated` for public
  `repository/contents` reads only. Verify identity mapping and public
  visibility for the target installation; this grants neither writes nor
  access to private content.

## Choices still requiring review

- **Human administration:** decide which explicitly named authenticated
  subject(s), if any, receive a `cluster-admin` binding, how initial bootstrap
  and independent recovery work, and how grants are revoked and audited.
  Nothing here selects the development sample's `admin` user or makes
  `system:staff` administrators. Consider narrowly scoped explicit
  `admin`/`edit`/`view` bindings where needed, after reviewing their exact
  privileges, target namespaces and escalation implications; defining those
  roles alone creates no human access. Administrative binding subjects and
  scope remain open for discussion and are not approved.
- **Internal roles:** validate the controller and API identities, exact
  permissions, issuance, lifecycle and provider-specific requirements; do not
  substitute human identities or assume the shipped examples are production
  approval.
- **Visibility and owner access:** review who can set public visibility, the
  consequences of anonymous reads, Staff eligibility and revocation, verified
  owner identity, managed-binding readiness, and behavior on owner or
  namespace lifecycle changes. Test negative cases and conflicts.
- **Deployment:** independently verify AuthN, trusted issuer/UserDir, group
  enrichment, AuthZ provider, datastore, cache/replica behavior, supported
  resource operations, rollback and incident procedures. A group name,
  configuration overlay or hypothetical access review is not membership or
  production-readiness evidence.

## Verification and deployment status

The earlier source baseline `9d775794` refused public OPA construction.
Merged #657 removed that refusal and exercised the public constructor in
synthetic startup/readiness/recovery tests. Merged #658 changed only the
provider-aware writes/AccessReview default, not grants, readiness or bootstrap
capabilities, and does not establish a production deployment.

The earlier constructor fixture manually seeded source-progress records.
The actual-startup regression now calls `Server.Start` instead, without
manual progress or an external controller, and checks recovery, readiness,
anonymous/unauthorized refusal and shutdown. Lease-fencing and an in-flight
repository publication-gap regression cover the memdb frontier proof.

The merged baseline's focused checks cover auth normalization/Kratos, OIDC, OPA and local
policy, RBAC protections, public-reader negatives, explicitly installed/bound
editor confinement, preservation and subsequent updates of existing
operator-owned same-name roles, app/config/admission, AccessReview and
pre-activation callback refusal. Merged #658 added default/file-overlay/environment
precedence, unchanged static semantics and default-enabled serving-path negative
checks, and reruns readiness, unauthorized/bind/escalate and AccessReview suites.
Formatting, vet, builds and local links are
checked separately. Repository-wide readiness and CI must be read from the
PR's current check record; a prior local pass is not evidence for every later
head or every deployment profile.

A production profile combining Scylla, OPA, `oidc-jwt` and Kratos, sustained
capacity, replacement/fault recovery and provider cutover remains a separate
deployment validation concern. Neither this document nor the quickstart
identity overlay certifies it. Startup activation is explicitly authorized
without treating that separate production qualification as its completion gate.

Only after explicit approval and deployment-specific verification may a
separately reviewed policy or artifact be authored and published. Until then,
do not install this proposal or add it to the demo bundle. Separately from the
PR's implemented OPA startup path,
`gs` seed v2 target preflight must fail closed before writes when required
target evidence is insufficient; do not bypass that pre-write gate.
