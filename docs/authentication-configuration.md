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

To advertise the existing local password login, merge this discovery-only
fragment into the Compose configuration. `config/config.toml` already defines
`[api.advertised.admin]`; update its existing `uri` and `disclose` values for
your local address instead of repeating that TOML table.

```toml
[api.discovery]
enabled = true
profile_id = "local"
allow_local_http = true
allowed_origins = ["http://localhost:3000"]

[[api.discovery.providers]]
id = "local-users"
display_name = "Local users"
kind = "simple"
login = { method = "password", endpoint_id = "admin", operation = "login" }

[[api.discovery.endpoints]]
id = "admin"
role = "admin"
protocol = "graphql-over-http"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
[[api.discovery.endpoints.authentication.credentials]]
provider_id = "local-users"
scheme = "basic"
deliveries = ["authorization_header"]
```

The HTTP exception permits loopback addresses only. Do not copy it or the
development password setup into a production profile.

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
Discovery document URI; use the same exact issuer in the Kratos mapping.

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
issuer_uri = "https://id.example.net/tenant/"
audience = "https://api.example.net/gitstore"
username_claim = "sub"

[api.authentication.serviceaccount]
issuer = "gitstore"
audience = "gitstore-api"
assertion_audience = "gitstore-api/serviceaccount-token"

[api.authorization]
provider = "opa"

[api.authorization.opa]
writes_enabled = true
initial_admin_subject = "replace-with-exact-oidc-subject"

[api.userdir]
provider = "kratos"

[api.userdir.kratos]
admin_uri = "https://kratos-admin.internal.example.net"
timeout = "2s"
max_concurrent = 16
max_response_size = "1MiB"
cache_entries = 4096
cache_ttl = "5m"

[[api.userdir.kratos.mappings]]
provider = "oidc-jwt"
issuer = "https://id.example.net/tenant/"
mode = "uid"

[[api.userdir.kratos.mappings]]
provider = "serviceaccount-jwt"
issuer = "gitstore"
mode = "serviceaccount_uid"
```

`oidc-jwt` and `serviceaccount-jwt` are runtime AuthN names required by the
Kratos mappings; the configured chain selectors remain `oidc` and
`serviceaccount`. Each issuer mapping must match the verified issuer exactly.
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
provider is enabled. GitStore derives its Discovery URI from the configured
issuer, including an issuer path, and verifies that metadata's standard
`issuer` field exactly matches the verifier issuer. Copy `issuer_uri` exactly
from the IdP's `issuer` value, including any path and trailing slash.

Set the existing `[api.advertised.admin]` table's URI and disclosure policy in
the main configuration; do not repeat that table when merging this discovery
fragment.

```toml
[api.discovery]
enabled = true
profile_id = "production"
allowed_origins = ["https://app.example.net"]

[[api.discovery.providers]]
id = "workforce"
display_name = "Workforce identity"
kind = "oidc"
approved_hosts = ["id.example.net"]

[[api.discovery.providers.profiles]]
id = "gitstore-cli"
application_kind = "native"
bootstrap_method = "pre_registered"
client_id = "gitstore"
scopes = ["openid", "profile"]
token_endpoint_auth_method = "none"
flows = ["authorization_code_pkce", "device_authorization"]
[[api.discovery.providers.profiles.callbacks]]
kind = "loopback"
host = "127.0.0.1"
path = "/callback"
dynamic_port = true
[[api.discovery.providers.profiles.callbacks]]
kind = "loopback"
host = "localhost"
path = "/callback"
dynamic_port = true
[api.discovery.providers.profiles.resource_target]
parameter = "resource"
value = "https://api.example.net/gitstore"
grants = ["authorization_code", "urn:ietf:params:oauth:grant-type:device_code"]

[[api.discovery.endpoints]]
id = "admin"
role = "admin"
protocol = "graphql-over-http"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
[[api.discovery.endpoints.authentication.credentials]]
provider_id = "workforce"
scheme = "bearer"
deliveries = ["authorization_header"]
client_profile_ids = ["gitstore-cli"]
accepted_audiences = ["https://api.example.net/gitstore"]
```

Each profile describes one client already registered with the external OIDC
provider; GitStore does not register clients or hold their secrets. Register
the sample `client_id` and each callback with that issuer. Callback restrictions
are linked to the client profile, support multiple entries, and are published
as public metadata for native, browser and confidential clients. Only HTTPS
callback URIs are accepted for browser/confidential clients. `loopback`
callbacks use only `host`, `path` and `dynamic_port`; `https` callbacks use
only `uri`. Cross-kind fields are rejected. Do not list callback values whose
disclosure is not intended. The former singular `callback` configuration key
is rejected; use `callbacks[]`.

`resource_target` tells a client which OAuth `resource` value to request and
for which grants. `accepted_audiences` is public endpoint information, not a
credential; the API still independently validates each token against its
configured audience. The `resource` parameter follows OAuth Resource
Indicators (RFC 8707); it does not change server-side token validation.

`approved_hosts` is a private exact-host allowlist, not a published provider
preference. Include the issuer host and every host used by the Discovery
document's authorization, token, device-authorization and JWKS URIs. GitStore
rejects unlisted hosts, unsafe resolved addresses, redirects and proxy
inheritance. Do not enable `allow_local_http` in production.

GitStore's public discovery field is `discoveryUri`; endpoint addresses use
`uri`. No GitStore discovery endpoint metadata field is URL-named. OIDC
metadata retains protocol-defined spellings such as `issuer`, `jwks_uri`,
`authorization_endpoint` and `token_endpoint`; these are standard OIDC fields,
not GitStore aliases. GraphQL's `ResolvedFileDefinition.url` and
`ResolvedFileVariant.url` are content links rather than service endpoint
metadata, and `@specifiedBy(url:)` is the standard GraphQL directive argument.
