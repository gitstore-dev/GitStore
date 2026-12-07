# Prospective production RBAC baseline

**Proposal only:** no production policy, binding, membership, bundle, grant, or
publication is authorized by this document. The decisions below specify the
desired boundary; deployment owners and security reviewers must still approve
and verify an implementation.

The approved decisions are limited to signed-in users reading public content
and accepting broad product/variant updates for the Content editor. Other
presets, administrative binding policy, rollout, and production-readiness
evidence are not approved. No users, grants, or deployable artifacts are
created or authorized here.

The comparison is grounded in GitStore commit
[`9d77579425d130d75eb3d3136e19ec412144ca2b`](https://github.com/gitstore-dev/gitstore/tree/9d77579425d130d75eb3d3136e19ec412144ca2b):
the development-only [local policy](https://github.com/gitstore-dev/gitstore/blob/9d77579425d130d75eb3d3136e19ec412144ca2b/config/policy.yaml)
and [Git-backed release built-ins](https://github.com/gitstore-dev/gitstore/blob/9d77579425d130d75eb3d3136e19ec412144ca2b/gitstore-api/internal/rbac/builtins.go).
These describe source behavior at that revision, not deployment readiness.

## Selected boundaries

| Decision | Proposed authorization boundary |
| --- | --- |
| Personal namespace creation | Only eligible `system:staff` principals may create a `USER` namespace whose name matches their own authenticated subject. Require both the `USER` tier and `subjectUsername` condition. The condition also requires a valid directory username and trusted Staff or Customer profile; the Staff binding narrows it to Staff. The AuthN-selected subject is not necessarily the directory username or identity UID. |
| Personal namespace owner access | Retain the existing full namespace control provided by the managed `namespace-owner-access` binding for eligible Staff owners of live `USER` namespaces, subject to verified owner identity and lifecycle checks. |
| Public-content access | Allow both `system:unauthenticated` and `system:authenticated` to read `repository/contents` only when repository visibility is `public`; this does not grant writes, private-content access, or general repository listing. |

These are authorization decisions, not evidence that a group exists, that a
specific user is eligible, or that policy is active. Identity mappings and
the public-visibility attribute must be verified for the target installation.
There is **no proposed default Staff-wide read grant** for private repositories.
`system:group:demo-readers` is a trusted-directory group identifier on the
documented provider path, not a standardized group or production grant.

## Reference roles and bindings

Roles define resource/verb rules; **bindings**, not role definitions, grant
those rules to subjects. A namespaced binding to a cluster role is still
namespace-scoped. The pinned references are not interchangeable:

| Reference component | Pinned local policy | Pinned Git-backed built-ins |
| --- | --- | --- |
| `namespace-creator` | Allows `USER` creation and binds `system:authenticated`; it does **not** require `subjectUsername`. It does not satisfy the selected boundary without a reviewed change. | Requires both `USER` and `subjectUsername`, and binds `system:staff`. |
| `public-reader` | Defines public-visibility `repository/contents: read` and binds `system:unauthenticated`. | Same conditional role and subject binding. |
| `namespace-owner` | Defines namespace read/update/delete/transfer conditioned on `owner` and binds `system:authenticated`. | Same conditional role and subject binding; this is separate from managed namespace resource access. |
| `admin`, `edit`, `view`, `cluster-admin` | Defines reusable roles; the development sample binds user `admin` to `cluster-admin`. | Defines reusable roles but does not include that human binding among its release-owned system bindings. Git-backed `admin` additionally includes role/roleBinding management and access review; its controller also has RBAC lifecycle and managed-binding actions absent from the local sample. |
| Internal identities | Binds controller and controller-token roles to `gitstore-controller-manager`, and `system:api-internal` to user `system:api`. | Contains corresponding release-owned system bindings. These are service/internal identities, not human administrator choices. |

The current GitStore working tree has **uncommitted** local changes that add
`system:authenticated` alongside `system:unauthenticated` in the
`public-reader` binding in both `config/policy.yaml` and the OPA
`ReleaseBuiltins` implementation in `gitstore-api/internal/rbac/builtins.go`.
This matches the selected boundary, but is local source evidence only: it is
not committed, released, or deployed, and does not verify live access.

The Git-backed built-in also defines `namespace-full-control`, covering
registered namespace-scoped actions. For an eligible live `USER` namespace
with a verified active Staff owner, the controller manages a
`namespace-owner-access` binding to that role using the verified
AuthN-selected owner subject. This is not a Staff-wide binding, nor a grant to
all authenticated users or all namespace owners. Owner eligibility, issuer
and lifecycle are checked; readiness and policy-cache readiness are distinct.
The pinned local policy has no equivalent release-owned role and managed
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

The current GitStore working tree contains an **uncommitted**
`config/rbac/roles/content-editor.yaml` template for an operator-installed,
namespace-scoped `Role` (currently `namespace: acme`), rather than a
release-owned `ClusterRole`, to avoid upgrade collision. The local change
contains no binding for it; the template is not evidence that it has been
installed, deployed, or is effective. No automatic protection or live
authorization has been verified.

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
The [pinned built-ins](https://github.com/gitstore-dev/gitstore/blob/9d77579425d130d75eb3d3136e19ec412144ca2b/gitstore-api/internal/rbac/builtins.go)
are the reference for Administrator, Editor and Viewer; the other rows are new
proposals, not existing built-in roles.

Approval is limited to the public-content and Content editor decisions above.
All other presets and proposed permissions remain for review; in particular,
this does not approve administrative bindings, rollout, or production
readiness.

Shorthand: **R** = `read`, `list`, `watch`; **W** = R plus `create`,
`update`, `delete`; **M** = `product/management` and
`productVariant/management`, `read` and `list`; **Core** = `repository`,
`categoryTaxonomy`, `product`, `productVariant`, `collection`, `file`.

| Preset | Namespace-scoped resource and verb rules |
| --- | --- |
| Administrator | Core W plus `transfer`; `translation` W; `repository`, `categoryTaxonomy`, `product`, `productVariant` `purge`; `role` and `roleBinding` W; `role/access-review` `create`; M. Mirrors the pinned Git-backed `admin` role, not cluster-admin. |
| Editor | Core and `translation` W; M. Mirrors the pinned Git-backed `edit` role. |
| Viewer | Core and `translation` R; M. Mirrors the pinned Git-backed `view` role. |
| Merchandiser | `product`, `productVariant`, `categoryTaxonomy`, `collection` R plus `create`, `update`; `file` R; M. |
| Content editor | `product`, `productVariant` R plus `update`; `translation` R plus `create`, `update`; `file` R; M. **Broad whole-resource product/variant updates are accepted; see future pricing/SKU controls below.** |
| Developer | `repository` R; `repository/contents` `read`, `write`. Repository selection remains subject to review. |

Review implications before approving any binding:

- **Content editor / future pricing and SKU controls:** Broad whole-resource
  `update` on products and variants is accepted, including non-content fields.
  At the pinned GitStore source revision, the committed ProductVariant
  authoring type declares `spec.sku` and `spec.pricing`
  ([source](https://github.com/gitstore-dev/gitstore/blob/9d77579425d130d75eb3d3136e19ec412144ca2b/gitstore-api/internal/catalog/product_variant.go));
  the Product authoring type declares neither
  ([source](https://github.com/gitstore-dev/gitstore/blob/9d77579425d130d75eb3d3136e19ec412144ca2b/gitstore-api/internal/catalog/product.go)).
  This is committed-source schema evidence only, not evidence that these
  fields or field-level authorization are supported in a production release
  or deployment. Keep a separate review item for pricing/SKU controls when
  the target product-variant implementation supports them; do not imply
  field-level protection in the meantime.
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
  hard-deletes its record after admission cleanup. At the pinned revision,
  pushed File deletion hard-deletes the record without a finalizer or reference
  check; no `deleteFile` mutation exists. Its proposed finalization and
  retained-payload behavior in
  [ADR 0008](https://github.com/gitstore-dev/gitstore/blob/9d77579425d130d75eb3d3136e19ec412144ca2b/docs/ADRs/0008-file-lifecycle.md)
  are not the implemented deletion contract, as the
  [ADR index](https://github.com/gitstore-dev/gitstore/blob/9d77579425d130d75eb3d3136e19ec412144ca2b/docs/ADRs/README.md)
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
  substitute human identities or assume the pinned examples are production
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

At pinned revision `9d775794`, the public `NewServer` path rejects OPA pending
production acceptance, despite an implemented OPA provider and an internal
test opt-in. The current GitStore working tree has an **uncommitted** change
removing that public-construction rejection; it is not a released source
revision and is not proof of successful startup or acceptance. In particular,
a production profile combining Scylla, OPA, `oidc-jwt` and Kratos remains
unverified; do not infer it from the quickstart identity overlay.

Only after explicit approval and deployment-specific verification may a
separately reviewed policy or artifact be authored and published. Until then,
do not install this proposal or add it to the demo bundle. Separately from the
pinned API's OPA startup rejection and the uncommitted activation change,
`gs` seed v2 target preflight must fail closed before writes when required
target evidence is insufficient; do not bypass that pre-write gate.
