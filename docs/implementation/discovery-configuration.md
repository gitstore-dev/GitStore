# Discovery configuration alignment

**Proposal:** This describes the minimal configuration model being planned.
The [configuration reference](../configuration.md#public-discovery) and
[authentication examples](../authentication-configuration.md) describe the
operator inputs.

Configure public endpoint addresses and disclosure with the existing
`api.advertised.*.uri` and `.disclose` settings. Derive published provider
identity and OIDC issuer metadata from the enabled authentication-provider
chain. The `simple` login mutation is inferred when its provider and Admin
GraphQL role are enabled; it is not a required discovery provider setting.
Infer endpoint protocols and credential delivery from enabled roles and
handlers: when supported, Admin and Storefront GraphQL use bearer credentials
in the `Authorization` header, GraphQL WebSocket uses bearer `Authorization`
in `connection_init`, and Git HTTP uses Basic credentials. Storefront
publication is currently unavailable. Do not duplicate these
provider, endpoint, scheme, protocol or delivery declarations in discovery
configuration.

OIDC metadata and JWKS destinations are restricted to the issuer host. For a
pre-registered client, configure only the registration-owned facts that issuer
metadata cannot reveal, such as its client identifier and applicable
registration restrictions. Issuer metadata describes the issuer's endpoints
and protocol capabilities; it does not identify a particular client's
registration, callback allowlist, or grant eligibility. Advertise a flow or
audience only when both the registration and the implemented provider/endpoint
contract support it.

Do not configure search terms, recommendations or generic extension
selections as discovery settings. Provider-owned metadata remains part of
the discovery contract. PR #601 is open and owns planning shared
query, planner and provider search capability through Spec 072's existing
discovery contract. It does not add a separate capability API or implement
search. Recommendations remain provisional and unadvertised until their
owning contracts exist.
