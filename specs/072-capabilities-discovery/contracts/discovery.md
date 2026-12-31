# Public Discovery Contract (Proposed)

## Transport and Bootstrap

- `GET /.well-known/gitstore` on the existing Admin listener; external proxies may publish a full prefixed URL. HEAD shares headers; OPTIONS uses explicitly configured discovery CORS. No management schema is mounted on Storefront.
- If the Admin role/listener is not enabled or is unreachable, this endpoint is unavailable; discovery is not mounted on Storefront or another listener as a fallback. To keep Admin GraphQL private, the operator must keep the direct Admin listener private and configure the public proxy to allow only the discovery path, including applicable methods and any prefix rewrite. Merely putting discovery on that listener does not isolate other paths. Deployment documentation must identify an enabled, externally reachable discovery URI and explain how to verify both routing boundaries.
- Anonymous route placed outside authentication and RBAC-readiness wrappers, with independent admission/rate protection. Supplied credentials never change the public representation. No cookies or `Set-Cookie`; cross-origin reads use configured origins without credentials. Authorization failures cannot disable endpoint discovery.
- Enabled and valid: HTTP 200, `Content-Type: application/json`, strong `ETag`, `Cache-Control: public,max-age=N,must-revalidate`, `Vary: Origin` if CORS differs. N <=60 and <=remaining metadata validity. Support `If-None-Match`/304 only after recomputing current availability; no stale 304 after expiry. HEAD has no body.
- Disabled: 404/no-store. Invalid publication profile or unmet local publication floor sets a dedicated discovery-valid=false and returns 503/no-store, including after a rejected reload; last coherent bytes may be retained internally but are not served. General API/AuthZ readiness failure alone does not invalidate discovery. Metadata failure degrades dependent flows inside the public 200 document. Overload: 429/no-store with bounded Retry-After; no private diagnostic detail. HTTP errors use HTTP status and minimal `{ "code": "DISCOVERY_UNAVAILABLE" }` or `{ "code": "RATE_LIMITED" }`; they are not a replacement GraphQL error contract.
- Preserve the existing Admin bootstrap serving gate: while bootstrap is pending, discovery requests return 503/no-store, even if discovery is disabled; management traffic remains gated. If server construction fails before binding, no listener exists. After bootstrap completes, datastore readiness failure alone does not invalidate an otherwise valid locally available snapshot or trigger a request-time datastore query. Authorization-readiness failure alone likewise does not block discovery; simultaneous bootstrap failure still takes precedence.
- New endpoint/schema extensions are additive; `schemaVersion` uses semantic versioning. Clients ignore unknown optional IDs/fields. Unsupported major versions fail explicitly. No public GraphQL duplicate in this release.

## Example: Inferred Protocols and a Pre-registered Client

The example shows inferred endpoint protocols/deliveries and issuer-discovered metadata alongside the minimal identity of an existing pre-registration. It does not claim that a particular login flow or audience is supported. The digest is computed by the implementation; its full literal value is omitted here.

```json
{
  "schemaVersion": "1.0.0",
  "revision": "sha256:<computed digest>",
  "profileId": "store-production-v1",
  "endpoints": [
    {"id": "admin", "protocol": "graphql-over-http", "uri": "https://shop.example.com/platform/admin/graphql", "authentication": {"anonymousAccess": "operation_dependent", "credentials": [{"providerId": "workforce", "scheme": "bearer", "deliveries": ["authorization_header"]}]}},
    {"id": "admin-subscriptions", "protocol": "graphql-transport-ws", "uri": "wss://shop.example.com/platform/admin/graphql", "authentication": {"anonymousAccess": "operation_dependent", "credentials": [{"providerId": "workforce", "scheme": "bearer", "deliveries": ["connection_init_authorization"]}]}},
    {"id": "git", "protocol": "git-smart-http", "uriTemplate": "https://shop.example.com/platform/git/{namespace}/{repository}", "variables": ["namespace", "repository"], "authentication": {"anonymousAccess": "operation_dependent", "credentials": [{"providerId": "static-users", "scheme": "basic", "deliveries": ["authorization_header"]}]}}
  ],
  "authentication": {
    "providers": [
      {"id": "static-users", "kind": "simple", "login": {"method": "password", "endpointId": "admin", "operation": "login"}},
      {
        "id": "workforce",
        "kind": "oidc",
        "metadataState": "available",
        "discoveryUri": "https://identity.example.com/.well-known/openid-configuration",
        "metadata": {
          "issuer": "https://identity.example.com",
          "authorization_endpoint": "https://identity.example.com/authorize",
          "token_endpoint": "https://identity.example.com/token"
        },
        "clientProfiles": [{
          "id": "cli",
          "applicationKind": "native",
          "bootstrap": {"method": "pre_registered", "clientId": "gitstore"}
        }]
      }
    ]
  }
}
```

Endpoint templates percent-encode each UTF-8 variable as exactly one path segment; reject slash-containing values rather than treating them as path fragments. Git URL is the clone base; native smart-HTTP suffixes are transport behavior. No direct native Git gRPC endpoint is disclosed. Storefront currently returns 503 and is not published; include it only when its role is enabled and its GraphQL endpoint actually supports the advertised protocol and delivery.

Existing `api.advertised.*.disclose` flags are the disclosure authority for their corresponding known endpoints. In particular, when `api.advertised.admin.disclose=false`, omit the Admin GraphQL URL and all aliases or protocol variants that reveal it, including WebSocket descriptors, regardless of `api.discovery` entries. Omit dependent Admin-login choices and references rather than leaking an undisclosed URL or leaving dangling endpoint IDs. Apply the same existing policy to Storefront and Git; reject conflicting configuration rather than use alternate IDs to bypass it. The public discovery bootstrap URL is separate from permission to publish any management URL.

Required top-level keys are those in the example; empty collections are allowed. Endpoint/profile/provider IDs are unique in their declared scope. Metadata fields are allowlisted standard names; missing fields follow the relevant standard's defaults and do not prove registration-specific flow eligibility. On metadata expiry `metadataState=unavailable`, safe reason is set, and dependent flow availability becomes `unavailable`; retain only validated public metadata, never the failed upstream response. Discovery still returns 200 for unrelated endpoints/providers.

## Endpoint Credential Bindings

Login profiles describe how a client obtains credentials. Each endpoint's authentication descriptor describes which credentials that protocol actually accepts and how to deliver them; it references provider/profile IDs rather than copying login flows. Credentials use explicit scheme (`basic` or `bearer`), supported delivery channel(s), providerId, and compatible clientProfileIds where applicable. A matching issuer alone does not prove endpoint audience/scope compatibility. Anonymous access is operation-dependent, not a blanket authorization grant; protected operations retain their own checks.

Validate bindings against the actual endpoint handler, configured provider chain, token/audience contract, and public profile registration. Derive support from typed provider/transport descriptors, not middleware function names or CapAuthenticate alone. Unknown/incompatible bindings fail publication validation. `basic` username/password does not need an OAuth profile. Do not advertise bearer-in-basic-password, cookies, browser redirects or token exchange unless an implementation explicitly supports that mechanism. Do not forward credentials to an endpoint merely because its URL appeared in discovery.

The desired inference is bearer `Authorization` for Admin and Storefront
GraphQL HTTP, bearer `Authorization` in `connection_init` for GraphQL
WebSocket, and Basic `Authorization` for Git Smart HTTP. Publish each only
when its role is enabled and its endpoint actually supports the combination;
Storefront is currently unavailable. Endpoint-specific tests must verify these combinations and reject
unsupported scheme conversions, including treating an OIDC token as a Basic
password. Do not infer a delivery merely from an authentication challenge or
from a provider's token-verification support.

The sample is hypothetical configured-provider evidence, not a blanket claim for every deployment. Its endpoint protocols and credential-delivery descriptors are derived from enabled handlers; external URLs and disclosure choices are explicitly configured. Its login profile describes an operator-configured pre-registration. Provider metadata is a client reference: a listed grant or endpoint does not prove that this client registration may use it. The operator-configured registration grants/scopes/callbacks/resource target must also permit the flow, and its tokens must be accepted by the actual endpoint. Do not duplicate flow definitions or guess resource indicators.

## Client Identity and Registration Metadata

This contract describes operator-configured pre-registered client profiles only. The client identifier, registration-specific accepted grants/scopes, callback restrictions, token endpoint authentication method, and resource target come from explicit operator configuration. Provider metadata may be exposed or referenced as a client reference for issuer and endpoint information, but its issuer-wide grant, registration-endpoint, or client-metadata fields do not establish that this pre-registration is approved or enabled for a flow. Do not publish dynamic-registration or client-metadata bootstrap descriptors as usable methods. GitStore performs no client registration and fetches no caller-supplied client documents. A confidential client descriptor is not a directly usable native public-client profile.

## Selected-provider Self-Review

When `requiredFeatures` includes `admin.self-access-review@1`, publish a
`selfAccessReview` object only if the selected authorization adapter describes
at least one registered action/selector pair. The object contains the feature
identifier and a bounded, canonical `supportedChecks` list of action,
selector, and `contextRequired` values. Public selector values use lowercase
snake_case: `id`, `namespace_path`, `in_namespace` and `omitted`. These labels
do not change authorization action names, internal provider selector semantics,
or GraphQL target fields such as `namespacePath` and `inNamespace`.
It never contains the adapter name, policy contents, principal/group data, or
resource visibility. Reject unregistered actions and unknown selectors rather
than publishing unsupported cases. Do not infer support from provider names or
generic authorization capability.

Omit self-review when it is not in the required floor. If the floor requires
it but the selected adapter does not describe usable cases, discovery is
invalid and returns 503/no-store; the replica is unready. AuthZ reload
withdraws the old snapshot before provider replacement and rebuilds it from
the newly selected adapter. Operators must apply and verify the same floor
across eligible replicas.

## Provider, Endpoint and Client Registration Rules

- Derive simple password-login choices from the active provider and disclosed Admin login endpoint. Internal `CapAuthenticate` alone advertises no interactive flow. When Admin is not disclosed, omit dependent login choices and references. Do not duplicate runtime-supported simple login in operator discovery configuration.
- Derive enabled endpoint protocols and accepted credential-delivery channels from active endpoint handlers/provider implementations and validate them against the configured provider chain and token/audience contract. Do not duplicate runtime protocol/delivery capabilities as operator discovery settings.
- OIDC flow availability requires fresh validated issuer metadata, the minimum operator-owned registration inputs that issuer metadata cannot reveal, and actual endpoint/token compatibility. Issuer-wide metadata is necessary reference information but never proof of a specific registration's grant eligibility. No online client-grant introspection is claimed.
- Only if an implemented flow requires an RFC 8707 target, configure that registration-owned value and ensure it is compatible with API verification; do not infer it from an endpoint/proxy URL. Do not publish unsupported grants or audiences. Proprietary `audience` parameters remain a separate future provider-specific contract.
- Do not configure or publish generic extension selections, search terms or recommendations. PR #601 is open and owns planning shared query, planner and provider search capability through this specification's existing discovery contract. It does not add a separate capability API or implement search; recommendations remain provisional and unadvertised until their owning contracts exist. No capability/configuration selection in this feature can make an unimplemented service usable.
- Canonical registry construction rejects duplicates, unknown references and over-limit/oversized documents. Never serialize raw runtime config, provider policy, groups, credentials or private upstreams.

## Configuration Contract

Configure `api.discovery` with enablement/profile ID, the required feature floor, CORS and bounded admission. Reuse existing `api.advertised.*.uri` and `.disclose` as the authority for external addresses and publication. Infer provider identity, simple login availability, endpoint roles/protocols and credential delivery from the enabled provider chain and endpoint handlers; do not create duplicate provider, endpoint, scheme, protocol or delivery settings. Derive the OIDC Discovery URI and issuer identity from `api.authentication.oidc.issuer_uri`; restrict metadata and JWKS destinations to the issuer host. GitStore-defined enum values, in configuration and in the public discovery JSON, use lowercase `snake_case`; standard OIDC protocol field names and values keep their defined spellings. Keep only the operator-owned inputs for a pre-registered client that issuer metadata cannot reveal, such as client identity and registration-specific restrictions needed by an implemented flow. Do not configure or publish unsupported flows or audiences. Validate configured registration references at startup. Existing verifier settings retain their meaning. Configuration examples and exact TOML decoding tests are implementation deliverables; no new env alias bypassing normal Viper mapping.

Self-review is derived from the selected provider adapter's implemented support description, including its supported action/selector cases; generic AuthZ availability is not evidence. Advertise it only when required by the floor and supported by the adapter. Unknown mandatory floor entries fail readiness. Metadata refresh may reduce availability, never add to the operator-configured registration or runtime-supported endpoint capabilities. See [operations](operations.md) for fleet activation and bounds.
