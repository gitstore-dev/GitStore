# Authorization group contract v1

This contract describes the existing group identities and trusted-directory
mapping at GitStore revision `9d77579425d130d75eb3d3136e19ec412144ca2b`.
It does not advertise a discoverable server capability, activate an
authorization provider, create groups, enroll actors, or grant permissions.
Deployments must independently establish their version, configuration, policy,
identity mapping and readiness before relying on it.

## Effective groups

The authentication chain normalizes the winning principal:

| Exact name | Authentication-boundary meaning |
| --- | --- |
| `system:unauthenticated` | The anonymous provider's `anon` principal; its supplied groups are discarded. |
| `system:authenticated` | A successfully authenticated non-anonymous principal. |
| `system:serviceaccounts` | A verified ServiceAccount authentication principal; see the enrichment caveat below. |
| `system:staff` | Not assigned by authentication normalization; synthesized from a trusted, eligible Staff directory profile. |
| `system:customers` | Not assigned by authentication normalization; synthesized from a trusted, eligible Customer directory profile. |

Normalization discards provider-supplied authenticated, unauthenticated and
service-account markers before adding the applicable ones. It does not import
OIDC token group or role claims. Directory enrichment removes any prior
`system:group:`-prefixed groups and the staff, customers and serviceaccounts
markers, even if no directory is configured or a profile is unavailable.
It preserves other principal groups. A group-capable trusted directory profile
can then supply groups, and enrichment synthesizes the marker for its profile
kind. A Staff or Customer profile must be active; a ServiceAccount profile
must match the authenticated ServiceAccount UID. Thus authentication
normalization alone does **not** prove that the effective principal retains
`system:serviceaccounts`: an absent or mismatched directory mirror removes it.
The mirror's lifecycle is not used as the ServiceAccount authorization source;
GitStore remains authoritative for account enablement.

Enrichment excludes the five marker names when copying directory-provided
groups, and synthesizes the appropriate profile-kind marker instead. Other
directory-provided groups are trusted directory facts, not token claims. The
reserved-prefix protection described below is specific to Kratos; do not
assume an arbitrary configured directory implements the same filtering.
Authentication can tolerate an absent or unsupported directory profile or
group capability in the cases defined by enrichment; it does not treat an
outage or expired profile as an empty successful result. For ordinary and
ServiceAccount targets, AccessReview with omitted groups requires trusted
target profile and group resolution and fails when unavailable. The special
`anon` and `system:api` review subjects bypass that lookup.

## Kratos directory namespace

Kratos maps each ordinary directory name `name` to the exact string
`system:group:<name>`. This is a namespace, not a catalog of group instances.
It does not define `demo-readers` or any other particular directory group.
Staff and ServiceAccount profiles use `metadata_admin.groups`; Customer
profiles use configured `customer_groups` instead, regardless of per-identity
metadata, although invalid metadata can still make profile construction fail.
Customer assignments are mandatory configuration: assigning a
configured group is a no-op, while removing one or assigning an unconfigured
one fails. Staff and ServiceAccount group administration updates their
directory metadata; it neither creates a group object nor grants a role.

For Kratos, each source list is limited to 128 raw entries. Names beginning
with the exact, case-sensitive prefix `system:` are skipped before ordinary
name validation; group administration rejects such names. Other names must
be nonempty, at most 256 bytes, and have no leading or trailing whitespace or
control characters; exact duplicate names collapse. Names are not case-folded or Unicode
normalized. `System:staff`, for example, is an ordinary name and maps to
`system:group:System:staff`, not `system:staff`.

The prefixed output must additionally satisfy effective-principal validation:
each complete group is valid UTF-8, nonempty, free of control characters and
at most 256 bytes, with at most 256 total principal groups. A raw name passing
the directory's 256-byte check may therefore fail after prefixing. Directory
profile output alone is not proof of an accepted effective principal.

Kratos resolution uses an explicitly configured authentication-provider and
issuer mapping, compared exactly, before applying its configured UID,
external-ID, username or ServiceAccount-UID mapping. A group name does not
itself bind identities across issuers. OIDC issuer verification and its
provider-specific trailing-slash handling are separate from that exact
directory mapping. A missing, stale or mismatched mapping is not proof of
membership.

## Consumers and lifecycle

`Actor.groups` is directory profile data, not the effective authenticated
principal. AccessReview with explicitly supplied groups, including an empty
list, is hypothetical; its result is not proof of actual membership. An
omitted-groups review uses trusted directory resolution for ordinary and
ServiceAccount targets, but still is not a general principal-discovery API or
deployment-readiness proof.

Group subjects in bindings match effective group strings exactly and
case-sensitively. A binding for `demo-readers` does not match
`system:group:demo-readers`. Binding validation allows other bounded valid
group names; this contract is not an exhaustive allowlist and does not
establish that a named group exists. This contract does not create any binding
or grant. Authorization is provider- and policy-dependent; in particular,
`rbac-local` has an existing trusted `system:masters` bypass independent of
bindings. That separate group is not one of the synthesized identities defined
here.

Directory results can be cached. Kratos uses its configured profile lease
(positive and at most five minutes); local mutations invalidate its cache.
Enrichment retries an expired lease once within a two-second lookup budget,
then fails if it remains expired. A zero lease from another provider has no
expiry. Cross-replica delivery, workload mirror freshness, external identity
updates and revocation have their own limits; this contract does not promise
instantaneous revocation or production activation.

## Source of record

- [`auth/types.go`](../gitstore-api/internal/auth/types.go) and
  [`auth/enrichment.go`](../gitstore-api/internal/auth/enrichment.go)
- [`kratos/profile.go`](../gitstore-api/internal/auth/provider/kratos/profile.go),
  [`kratos/administration.go`](../gitstore-api/internal/auth/provider/kratos/administration.go),
  [`kratos/mapping.go`](../gitstore-api/internal/auth/provider/kratos/mapping.go)
- [`actor_service.go`](../gitstore-api/internal/admin/graph/resolver/actor_service.go),
  [`access_review.go`](../gitstore-api/internal/admin/graph/resolver/access_review.go)
- [`rbaclocal/provider.go`](../gitstore-api/internal/auth/provider/rbaclocal/provider.go),
  [`rbaclocal/policy.go`](../gitstore-api/internal/auth/provider/rbaclocal/policy.go),
  [`opa/policy.rego`](../gitstore-api/internal/auth/provider/opa/policy.rego)
