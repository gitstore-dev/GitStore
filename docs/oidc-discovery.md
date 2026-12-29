# Public discovery provider configuration

Public discovery is disabled until explicitly enabled. Complete examples for
both implemented providers follow: `simple` for GitStore-managed local users,
and `oidc` for an externally registered OIDC client. Copy the relevant
sections into the API configuration and set deployment-specific URIs and
secrets outside shared configuration.

## Local development with the simple provider

This profile advertises the existing Admin password login. It does not expose
an OIDC provider or client registration.

```toml
[api.authentication.provider]
chain = ["simple", "anonymous"]

[api.advertised.admin]
uri = "http://localhost:4000/admin/graphql"
disclose = true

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

The local HTTP exception applies only to loopback addresses. Do not copy local
settings or development credentials into a production deployment.

## Production with a pre-registered OIDC client

An OIDC discovery provider is published only when the OIDC authentication
provider is enabled. GitStore derives its Discovery URI from the configured
issuer, including an issuer path, and verifies that metadata's standard `issuer`
field exactly matches the verifier issuer.

```toml
[api.authentication.provider]
chain = ["oidc", "anonymous"]

[api.authentication.oidc]
issuer_uri = "https://id.example.com/tenant/"
audience = "https://api.example.com/gitstore"

[api.advertised.admin]
uri = "https://shop.example.com/platform/admin/graphql"
disclose = true

[api.discovery]
enabled = true
profile_id = "production"
allowed_origins = ["https://shop.example.com"]

[[api.discovery.providers]]
id = "workforce"
display_name = "Workforce identity"
kind = "oidc"
approved_hosts = ["id.example.com"]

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
value = "https://api.example.com/gitstore"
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
accepted_audiences = ["https://api.example.com/gitstore"]
```

Each `profiles[]` entry describes one client already registered with the OIDC
provider. Its `client_id`, per-client `token_endpoint_auth_method`, flows and
callback restrictions are linked together; `client_profile_ids` connects that
profile to an endpoint's credential binding. `pre_registered` means GitStore
does not create the registration or hold its credentials. Repeat the
`callbacks[]` table for every callback URI registered for the client (up to 16
per profile). A confidential profile's callback restrictions are not published.

`resource_target` tells a CLI or browser client which OAuth `resource` value to
request for GitStore and for which grants. `accepted_audiences` is published
because clients need the endpoint's accepted bearer-token audience; it is a
public identifier, not a credential. The API independently enforces the
configured verifier audience. The `resource` parameter follows OAuth Resource
Indicators (RFC 8707); it does not change server-side token validation.

`approved_hosts` is a private, exact hostname allowlist—not a published
provider preference. Include the issuer host and every hostname used by the
Discovery document's authorization, token, device-authorization and JWKS URIs.
GitStore checks each host against the list, resolves it and rejects private or
otherwise unsafe addresses, does not follow redirects, and does not inherit
proxy settings. `allow_local_http` is only for loopback development and is not
set in this production example.

Configuration enum values are lowercase; the public GitStore discovery
contract retains uppercase values for its GitStore-defined enums. OIDC
protocol field names and values remain standard, including `issuer`,
`jwks_uri`, `token_endpoint_auth_method` and values such as `none` or
`client_secret_basic`. The public provider descriptor uses `discoveryUri` and
client callback arrays use `callbacks`.
