# API runtime roles and deployment endpoints

The API process can run one or more independent runtime roles. Use role
selection and deployment routing together to separate public Git traffic,
catalog callbacks, and management GraphQL.

## Role selection and listeners

Start the API with `api serve`. The CLI also accepts `api` followed directly by
the same flags; `serve` is optional. `--all` selects Smart HTTP, catalog, and
Admin; Storefront is not included. `--roles` selects an explicit
comma-separated set. The flags are
mutually exclusive and override `api.roles`; the environment equivalent is
`GITSTORE_API__ROLES`. Empty, unknown, and duplicate roles fail startup.

| Role | Default listener | Required work |
| --- | --- | --- |
| `smart-http` | HTTP `:9000` | Datastore, configured AuthN/AuthZ/UserDir, and Git RPC |
| `catalog` | gRPC `:6000` | Datastore, configured AuthN/AuthZ/UserDir, Git RPC, in-process admission, bootstrap, and durable journal |
| `admin` | HTTP `:4000` | Datastore, configured AuthN/AuthZ/UserDir, Git RPC, bootstrap, journal, and configured identity callbacks |
| `storefront` | HTTP `:4001` | Unavailable GraphQL boundary only |

Each listener can use its configured bind host; the default is all local
interfaces. The listener settings are `api.git_port` and
`api.smart_http.bind_host` for Smart HTTP, `api.grpc_port` and
`api.catalog.bind_host` for catalog, `api.admin_port` and
`api.admin.bind_host` for Admin, and `api.storefront_port` and
`api.storefront.bind_host` for Storefront. A disabled role opens no listener.
Admin and Storefront GraphQL paths are `/admin/graphql` and
`/storefront/graphql`; `/graphql` is not an alias. `/metrics` is available on
Admin only.

The Storefront boundary currently returns HTTP 503 with
`STOREFRONT_UNAVAILABLE`, `Cache-Control: no-store`, and no data. Publication
and trusted target binding are unavailable. Selecting Storefront alone does not
start a datastore, Git client, authentication registry, bootstrap provisioner,
or journal worker.

`api.graphql_layout = "dedicated"` keeps Admin and Storefront on their own
listeners. With `"shared"` and both GraphQL roles selected, both schemas use
the Admin listener; Storefront-only still uses its named listener. Keep
dedicated listeners or a private Admin-only process when network-level Admin
separation is required.

## Liveness and readiness

Selected HTTP listeners expose `/health`, `/ready/<role>`, and `/ready`.
`/health` is local liveness and does not establish dependency health.
`/ready/<role>` returns 200 when that selected role is ready, 503 when its
dependencies are unavailable, and 404 for an unselected or unknown role.
`/ready` returns 200 only when every selected role is ready. Readiness routes
are available on selected HTTP listeners.

A catalog-only process exposes gRPC Health `Check`: `liveness` checks local
liveness, a role name checks that selected role, and an empty service checks
aggregate readiness. Unselected or unknown role names return `NOT_FOUND`.
gRPC `Watch` is not implemented. Protect health and metrics endpoints with
deployment networking.

Readiness reflects each role's actual dependencies. In particular, a healthy
process or connected Git transport alone does not establish application
readiness. Admin returns 503 with `Retry-After: 1` until bootstrap completes.
Catalog continues to accept authenticated callbacks during bootstrap so the
Git-to-catalog callback cycle can recover. If Admin remains unready, check
datastore and Git connectivity, bootstrap completion, durable journal progress,
and dynamic-authorization snapshot readiness when configured.

## Bounded request work

Smart HTTP and catalog use separate bounded work pools:

| Role | Default limit | Default deadline | Saturation response |
| --- | --- | --- | --- |
| `smart-http` | 32 requests | 2 minutes | HTTP 503 |
| `catalog` | 32 RPCs | 30 seconds | gRPC `RESOURCE_EXHAUSTED` |

Both limits accept concurrency from 1 to 1024 and positive deadlines up to
10 minutes. Saturation fails immediately; there is no waiting queue. Configure
the matching `api.smart_http` or `api.catalog` `in_flight` and `deadline`
settings. GraphQL uses separate configured endpoint budgets.

## Advertised client URIs

Advertised URIs are deployment-level settings and must match across every API
replica, including replicas that do not serve the advertised role:

```toml
[api.advertised.admin]
uri = "https://management.example.com/team/admin/graphql"
disclose = false

[api.advertised.storefront]
uri = "https://shop.example.com/team/storefront/graphql"
disclose = false

[api.advertised.git_http]
uri = "https://git.example.com/team"
disclose = true
```

Use complete HTTP(S) URIs without credentials, queries, or fragments; explicit
ports must be from 1 to 65535, and GraphQL URIs must include their prefixed
path. Environment equivalents are
`GITSTORE_API__ADVERTISED__ADMIN__URI`,
`GITSTORE_API__ADVERTISED__STOREFRONT__URI`, and
`GITSTORE_API__ADVERTISED__GIT_HTTP__URI`. Empty URIs are undisclosed.
Disclosure defaults to false and requires a URI when enabled. URIs are not
derived from bind ports, request hosts, or forwarded headers. Configure proxy
TLS termination and path-prefix removal without stripping the GraphQL path.
Advertising a cross-origin endpoint does not authorize credential forwarding;
configure credential audiences and login flows separately.
Keep Storefront undisclosed while its boundary is unavailable.

## Public discovery

When enabled, `GET` and `HEAD /.well-known/gitstore` are served only by an
Admin process. A deployment without Admin has no discovery fallback on
Storefront or Smart HTTP. Give clients the complete externally reachable
discovery URI, including any proxy prefix; discovery does not infer public
addresses from request or forwarded headers.

Endpoint protocols and credential bindings are derived from enabled roles and
supported handlers and providers, not configured separately. Where supported,
Admin GraphQL HTTP uses bearer `Authorization`, Admin GraphQL WebSocket uses
bearer `Authorization` in `connection_init`, and Git HTTP supports Basic
credentials and, when OIDC authentication is enabled, bearer `Authorization`.
The existing `api.advertised.*.disclose` flags remain
authoritative. If Admin
disclosure is false, its HTTP and WebSocket addresses and dependent password
login reference are omitted. Storefront is not published while it is a
placeholder. Git templates contain `{namespace}` and `{repository}`; percent-encode
each UTF-8 value as exactly one path segment and reject values containing `/`.
Published endpoint URIs derive from the matching `api.advertised.*.uri`.
Git endpoint templates append `/{namespace}/{repository}` after removing
trailing slashes from the configured base, preserving encoded path prefixes.

Discovery is anonymous: credentials do not change its document. It has its
own rate and concurrency limits. A valid response has an ETag and a public
cache lifetime of at most 60 seconds; `If-None-Match` permits a 304. Disabled
discovery returns 404/no-store; invalid publication returns 503/no-store.
While Admin bootstrap is pending, discovery also returns 503/no-store.
After bootstrap, datastore or authorization readiness failure alone does not
invalidate a valid discovery snapshot. Failure before the listener binds
leaves the endpoint unreachable.

On SIGHUP, each API process independently reloads its discovery settings and
atomically replaces its local publication. An invalid reload or a configuration
load failure withdraws the previous document: discovery returns 503/no-store
and selected roles become unready. Disabling discovery withdraws it with
404/no-store after bootstrap, provided the required feature floor is valid.
If authorization reload fails but authentication is confirmed unchanged,
the current validated discovery settings are published rather than restoring
an older document. A failed or unconfirmed authentication reload keeps
password-backed discovery unavailable with 503/no-store until a successful
reload verifies the credentials; the previous authentication provider
configuration remains active meanwhile.
Once a snapshot update is waiting, new discovery handlers wait for in-flight
handlers to finish writing and the replacement to complete. A completed write
may still be buffered by a proxy or network. Account for delivery delays and
intermediary cache policy as well as the cache lifetime. Unknown clients or
intermediaries may retain stale data or delay delivery, so no finite wait
guarantees that every client has stopped using the advertisement. Retain the
service when that assurance is required. See the
[runbook](runbooks/api-runtime-roles.md#reload-or-withdraw-discovery)
for rollout, verification, and recovery.

To publish discovery without publishing Admin, keep the direct Admin listener
private and allowlist only the discovery path and intended `GET`, `HEAD`, and
`OPTIONS` methods at the public proxy, including any prefix rewrite. Check
from an external network that the discovery URI works, public Admin GraphQL
and other Admin paths fail, and the direct listener cannot be reached. The
route itself does not provide this network isolation.

Compare the `endpoint_config_digest` startup log value across replicas before
routing traffic. A mismatch means deployment configuration differs; correct
it before rollout. The digest covers advertised URIs and disclosure flags, not
local roles, health, or internal RPC addresses. Internal Git RPC uses
`api.git_service.uri`; Git hooks use `git_service.catalog.uri`. Neither is a
client advertisement.

## Deployment boundaries

Start GitStore Git independently of API role readiness. Do not make Git
readiness depend on catalog readiness while catalog readiness depends on Git.
Management and callback replicas must use the same persistent datastore,
provider policies, UserDir settings, and inter-service signing material.

The Git service remains exactly one active process per deployment. Retain its
repository storage and use non-overlapping replacement; role decomposition
does not add Git replication, sharding, autoscaling, or zero-downtime failover.
