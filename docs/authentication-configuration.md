# Local and production API authentication profiles

Use [Configuration Reference](configuration.md) for the supported TOML knobs,
types and defaults. This page shows the provider combinations GitStore
currently accepts and points to complete, runnable local configuration.

## Implemented provider inventory

These are API configuration selectors, not names of external services. AuthN,
AuthZ and UserDir are separate planes: authentication establishes identity,
the directory supplies trusted profiles and groups, and authorization decides
whether an operation is allowed.

| Plane | Config selector | Runtime provider | Supported use |
|---|---|---|---|
| AuthN | `simple` | `static-users` | Local development only; file-backed users and GitStore session tokens |
| AuthN | `oidc` | `oidc-jwt` | Verify bearer JWTs from an external OIDC issuer; does not provide browser login or issue the external tokens |
| AuthN | `serviceaccount` | `serviceaccount-assertion` and `serviceaccount-jwt` | GitStore ServiceAccount proof-of-possession exchange and access-token verification for workloads |
| AuthN | `anonymous` | `anonymous` | Unauthenticated fallback; put last in the chain and grant only intended anonymous operations |
| AuthZ | `simple` | `rbac-local` | Local development/evaluation only; reads a YAML policy |
| AuthZ | `opa` | embedded OPA with Git-backed RBAC | Production-capable authorization provider; select only with its policy sources and readiness configured |
| UserDir | `simple` | `static-users` | Local development only; shares the static-user provider when AuthN `simple` is enabled |
| UserDir | `kratos` | `kratos` | External directory for trusted profiles and groups; each AuthN provider and issuer needs an explicit mapping |

`simple` is the configuration selector for both `static-users` AuthN and
`rbac-local` AuthZ. `serviceaccount` constructs both workload AuthN providers.
There is no configurable `none` UserDir or `allow-all` AuthZ provider.
OIDC provider-kind and client-profile enum errors name the field, rejected
value and accepted lowercase values. Other discovery enum errors retain their
existing validation messages.

The local providers are useful for development but are not production
alternatives: do not use static users or `rbac-local` as a production identity
or authorization authority. Selecting OIDC, ServiceAccount, OPA or Kratos does
not itself qualify a deployment for production; deployed readiness and
qualification remain separate gates. See [Authorization](authorization.md)
and [Controller authentication](controller-authentication.md).

## Local development with the simple provider

Run the repository's local stack:

```bash
make compose DETACH=1
```

This uses [`config/config.toml`](../config/config.toml),
[`config/users.yaml`](../config/users.yaml) and
[`config/policy.yaml`](../config/policy.yaml). Its API uses the local
`simple` AuthN provider, the ServiceAccount provider for the controller,
`anonymous` last in the chain, `simple`/`rbac-local` AuthZ, `simple` UserDir,
and the in-process datastore. Its credentials and static policy are
development fixtures only. Follow the [User Guide](user-guide.md) for starting
and using this stack and [Configure local authorization](authorization.md)
for policy examples.

To publish the existing local password login, enable discovery and set the
existing `[api.advertised.admin]` URI and disclosure policy for your local
address. The enabled `simple` AuthN provider and Admin GraphQL handler supply
the login and endpoint authentication description; do not repeat them in
discovery configuration.

```toml
[api.discovery]
enabled = true
profile_id = "local"
allow_local_http = true
allowed_origins = ["http://localhost:3000"]
```

The HTTP exception permits loopback addresses only. Do not copy it or the
development password setup into a production profile. Discovery publishes only
enabled, supported endpoints and credential bindings. When supported by their
role, protocol and provider, Admin GraphQL HTTP uses bearer `Authorization`,
Admin GraphQL WebSocket uses bearer `Authorization` in `connection_init`, and
the simple provider uses Basic credentials for Git HTTP. Storefront publication
is currently unavailable.

To run the optional local reference OIDC identity stack alongside GitStore:

```bash
make compose IDENTITY=oidc DETACH=1
```

The reference identity stack is for local integration work, not a production
identity service. GitStore's OIDC settings and Kratos subject mapping are
commented in `config/config.toml`; enable and adjust them for that local
issuer address reachable from the API container before using its tokens. Keep
the default local AuthZ provider only for development.

## Production-capable provider profile

Use an externally operated OIDC issuer for human tokens, GitStore's
ServiceAccount provider for workload credentials, Git-backed OPA for
authorization, and Kratos for an external user directory. Replace the example
issuer, audience, Scylla host and OPA bootstrap subject with values from the
deployment. Configure TLS, datastore credentials and all secrets through the
deployment's secret/environment mechanisms; never commit them in shared
configuration.

This TOML profile overlays an already provisioned Scylla cluster, OIDC issuer,
Kratos directory and GitStore API/Git gRPC secret configuration. It is not an
infrastructure install manifest or a production qualification result.

Copy the issuer string exactly from the IdP's `issuer` metadata value,
including any path and trailing slash. Do not normalize it or substitute the
Discovery document URI; use the same exact issuer in the Kratos mapping. Set
`audience` to the resource audience expected in access tokens, independently of
any client registration. The former `api.authentication.oidc.client_id`
setting is no longer accepted; configure the expected audience explicitly.

The mapping provider names in this example are planned. Until that change is
available, use `oidc-jwt` and `serviceaccount-jwt` in the mappings instead.

```toml
[api.datastore]
provider = "scylla"

[api.datastore.scylla]
hosts = ["scylla-1.internal.example:9042"]
keyspace = "gitstore"
tls = true

[api.authentication.provider]
chain = ["oidc", "serviceaccount", "anonymous"]

[api.authentication.oidc]
issuer_uri = "https://id.gitstore.dev/"
audience = "https://api.gitstore.dev"
username_claim = "sub"

[api.authentication.serviceaccount]
issuer = "https://id.gitstore.dev/"
audience = "https://api.gitstore.dev"
assertion_audience = "https://api.gitstore.dev/serviceaccount-token"

[api.authorization]
provider = "opa"

[api.authorization.opa]
writes_enabled = true
initial_admin_subject = "replace-with-exact-oidc-subject"

[api.userdir]
provider = "kratos"

[api.userdir.kratos]
admin_uri = "https://id.gitstore.dev/admin"
timeout = "2s"
max_concurrent = 16
max_response_size = "1MiB"
cache_entries = 4096
cache_ttl = "5m"

[[api.userdir.kratos.mappings]]
provider = "oidc"
issuer = "https://id.gitstore.dev/"
mode = "uid"

[[api.userdir.kratos.mappings]]
provider = "serviceaccount"
issuer = "https://id.gitstore.dev/"
mode = "serviceaccount_uid"
```

Each issuer mapping must match the verified issuer exactly.
Configure additional mappings explicitly for each other AuthN provider and
issuer whose users should resolve to directory profiles.
`initial_admin_subject` must be the exact trusted OIDC subject chosen during
controlled RBAC bootstrap; do not use a mutable display name or email unless
that is deliberately the issuer's stable subject.

Inject
`GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY` as an API-only
secret, or use the API's dedicated signing-key file option. Inject
`GITSTORE_API__USERDIR__KRATOS__ADMIN_TOKEN` only if the Kratos Admin gateway
requires it. These credentials must not be shared with the Git service or
controller-manager. Configure the required shared API/Git gRPC HMAC secret as
`GITSTORE_GRPC_AUTH__HMAC_SECRET`. Kratos `timeout` is a request deadline
limited to two seconds; the sample uses that maximum. Scylla `hosts`, `keyspace`
and `tls` are configured connection fields. Scylla credentials are optional;
for password-authenticated clusters, set `username` (which activates password
authentication) and its corresponding `password` using secret sources.

`anonymous` is last so it cannot shadow credential providers. Remove it if the
deployment does not intentionally need an anonymous principal; anonymous
authentication alone does not grant API access. OPA dynamic writes and access
reviews are enabled by default when OPA is selected; readiness and
authorization policy still control whether requests are allowed. The local
`simple` AuthN, AuthZ and UserDir settings from the Compose profile are not
part of this profile.

## Optional public OIDC discovery

An OIDC discovery provider is published only when the OIDC authentication
provider is enabled.

GitStore derives its Discovery URI and issuer-wide endpoint metadata
from the configured issuer, including an issuer path, and verifies that the
metadata's standard `issuer` field exactly matches the verifier issuer. Copy
`issuer_uri` exactly from the IdP's `issuer` value, including any path and
trailing slash. Do not configure a second provider descriptor or copy issuer
metadata into discovery configuration; the provider entry only binds the
pre-registered profile to the enabled chain.

Set the existing `[api.advertised.admin]` table's URI and disclosure policy in
the main configuration; do not repeat that table when merging this discovery
fragment.

```toml
[api.discovery]
enabled = true
profile_id = "production"
allowed_origins = ["https://app.example.net"]

[[api.discovery.providers]]

[[api.discovery.providers.profiles]]
id = "gitstore-cli"
application_kind = "native"
bootstrap_method = "pre_registered"
client_id = "gitstore"
```

The provider entry is only a container for the pre-registered profile. Its
identity, issuer, Discovery URI, endpoints and protocol metadata come from the
enabled OIDC provider and issuer response. This minimal example does not
advertise a client flow or an endpoint audience.

The profile identifies a client already registered with the external OIDC
provider; GitStore does not register clients or hold their secrets. Provider
endpoints and issuer-wide metadata are discovered from the issuer. Registration
facts such as the client identifier, permitted flows/scopes, callback
restrictions, and client authentication method cannot be inferred from that
metadata and remain operator-owned profile inputs. Add only the registration
facts required by an implemented flow. Do not configure or advertise a flow
merely because issuer metadata lists its grant, and do not publish an endpoint
audience unless its verifier and endpoint contract establish that audience.
When a supported registration uses callbacks, they are tied to that profile:
`loopback` uses `host`, `path` and `dynamic_port`; `https` uses `uri`.
Cross-kind fields are rejected. Do not list callback values whose disclosure
is not intended.

Configured flows require scopes and a token endpoint authentication method;
authorization code also requires a callback. A resource target must match the
verifier audience and its grants must correspond to configured flows. Endpoint
credential bindings require matching audience and grant evidence. Check
[`deploymentDiagnostics`](api-reference.md#deploymentdiagnostics) for metadata
refresh and expiry information.

Metadata and JWKS destinations are restricted to the exact host from
`issuer_uri`. Unsafe resolved addresses, redirects and proxy inheritance are
rejected. Do not enable `allow_local_http` in production.

## Required discovery features

To require discovery and self-access review on each serving replica of the
[OIDC + OPA profile](#production-capable-provider-profile), merge these
settings into the existing `[api.discovery]` table:

```toml
[api.discovery]
enabled = true
profile_id = "production"
required_features = ["discovery@1", "admin.self-access-review@1"]
```

This list is a requirement floor, not an enablement switch. Every listed
feature must be supported locally. Self-review requires the `opa` authorization
provider; the `simple` authorization provider does not support self-review.
This is independent of the authentication provider chain used for login.
If a required feature is unavailable, discovery is invalid and the replica
is unready. Self-review is advertised only when its identifier is in the list;
omit it when the selected provider does not support it.

GitStore's public discovery field is `discoveryUri`; endpoint addresses use
`uri`. No GitStore discovery endpoint metadata field is URL-named. OIDC
metadata retains protocol-defined spellings such as `issuer`, `jwks_uri`,
`authorization_endpoint` and `token_endpoint`; these are standard OIDC fields,
not GitStore aliases. GraphQL's `ResolvedFileDefinition.url` and
`ResolvedFileVariant.url` are content links rather than service endpoint
metadata, and `@specifiedBy(url:)` is the standard GraphQL directive argument.
