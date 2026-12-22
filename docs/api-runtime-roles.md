# API runtime roles and deployment endpoints

## Select roles

Start the same `api` executable with the roles needed on each host:

```sh
api serve --all
api serve --roles=smart-http,catalog
api serve --roles=admin
api serve --roles=storefront
```

The invocation without `serve` remains supported. `--all` and `--roles` are
mutually exclusive; flags override `api.roles` and its environment equivalent
`GITSTORE_API__ROLES`. Empty, unknown and duplicate roles are rejected.
Role isolation depends on each running process's selected roles and on routing
and network controls.

The default and `--all` select Smart HTTP, catalog and Admin. Explicit
`storefront` selection exposes only an unavailable boundary:
`/storefront/graphql` returns 503 `STOREFRONT_UNAVAILABLE`, not Admin data.
Publication and trusted target binding are not available.

| Role | Listener setting | Dependency/work |
| --- | --- | --- |
| `smart-http` | `api.git_port`, `api.smart_http.bind_host` | Datastore, configured AuthN/AuthZ/UserDir, Git RPC |
| `catalog` | `api.grpc_port`, `api.catalog.bind_host` | Same, in-process admission, bootstrap and durable journal materialization |
| `admin` | `api.admin_port`, `api.admin.bind_host` | Same, GraphQL authoring, **in-process** admission, bootstrap, journal, configured identity webhooks/mail |
| `storefront` | `api.storefront_port`, `api.storefront.bind_host` | Unavailable GraphQL boundary only |

Omitted bind hosts listen on all interfaces; ports default to 9000/6000/4000/4001
respectively. Disabled roles bind nothing. Management/callback replicas must
share a persistent datastore, provider policies, UserDir configuration and
inter-service signing material; independent memdb processes do not share state.
Internal `api.git_service.uri` and `git_service.catalog.uri` are not client
advertisements.

`api.graphql_layout = "dedicated"` is the default. With `"shared"` and both
GraphQL roles selected, both schemas use the Admin bind host/port; no
Storefront socket is opened; Storefront alone uses its named listener.
Paths are `/admin/graphql` and `/storefront/graphql`; `/graphql` is not an
alias. Authentication, CORS and execution budgets remain independent. Use
dedicated listeners or a private Admin-only process for network separation.

## Start without circular readiness dependencies

Start the singleton Git service and selected API processes independently; do
not create a circular Git/catalog readiness dependency. Datastore migration
and configuration validation precede listening. Run migration separately
before a rolling deployment when startup must not perform DDL.

Admin/catalog bootstrap repair retries automatically; it does not replay
authoring or admission. Admin returns 503 with `Retry-After: 1` until bootstrap
completes, while catalog continues accepting authenticated callbacks.

Every selected HTTP listener exposes:

* `/health`: local liveness, independent of dependencies and application
  concurrency/rate-limit pools.
* `/ready/<role>`: 200 for a ready selected role, 503 for unavailable
  dependencies, 404 for an unselected/unknown role.
* `/ready`: 200 only when **every** selected role is ready. Explicit
  Storefront selection currently makes aggregate readiness 503.

With Storefront selected alongside Admin, use `/ready/admin` for management
routing; aggregate 503 does not mean Admin is unavailable.

Catalog-only deployments use standard gRPC Health `Check`: service
`liveness` is local liveness; `catalog`, `admin`, `smart-http`, or
`storefront` checks a selected role; empty service checks the aggregate.
Unselected/unknown names return `NOT_FOUND`. `Watch` is not implemented.
Protect these operational surfaces through deployment networking. `/metrics`
is on Admin only.

Ready management roles require a usable datastore, connected Git transport,
completed bootstrap and current durable journal progress; configured dynamic
authorization also requires local snapshot readiness. Smart HTTP requires
datastore, Git transport and configured authorization readiness. Probes have
one-second bounds; monitor real operation failures too, because connected
transport does not certify repositories, authentication or callbacks.

Smart HTTP and catalog have independent `in_flight`/`deadline` budgets under
`api.smart_http` and `api.catalog`. Defaults are 32 requests and 2 minutes
for Smart HTTP, 32 RPCs and 30 seconds for catalog; valid deadlines are
positive and at most 10 minutes, valid concurrency is 1–1024. Saturation
fails immediately (HTTP 503 or gRPC `RESOURCE_EXHAUSTED`); catalog health
checks do not consume callback slots. Keep callback pools independent from
originating Admin/Smart HTTP work so admission can read Git. GraphQL has
separate endpoint budgets.

## Advertise stable client entry points explicitly

Use the **same** deployment-level advertisement on every API replica, including
replicas that do not serve the advertised role:

```toml
[api.advertised.admin]
uri = "https://management.example.com/team/admin/graphql"
disclose = false

[api.advertised.storefront]
uri = "https://shop.example.com/team/storefront/graphql"
disclose = true

[api.advertised.git_http]
uri = "https://git.example.com/team"
disclose = true
```

The configuration keys are `api.advertised.{admin,storefront,git_http}.uri`;
their environment equivalents are `GITSTORE_API__ADVERTISED__ADMIN__URI`,
`GITSTORE_API__ADVERTISED__STOREFRONT__URI` and
`GITSTORE_API__ADVERTISED__GIT_HTTP__URI`.

Values must be complete HTTP(S) URLs without credentials, queries or fragments;
explicit ports must be between 1 and 65535.
GraphQL URLs include their fixed prefixed path. Proxy TLS termination and
deployment path prefixes are supported; configure the proxy to remove only
its deployment prefix. Empty URLs mean unconfigured/undisclosed. Disclosure
defaults to **false**, including Admin; opting into disclosure requires a URL.
Configuring a private Admin URL does not make it public.

No URL is derived from a bind port, request Host or forwarded headers.
Advertising a cross-origin endpoint does not authorize credential forwarding;
configure credential audiences and login flows separately. Compare the
`endpoint_config_digest` startup log across replicas before routing traffic;
correct mismatches in configured URLs or disclosure flags.

Keep exactly one active Git process, retain its repository storage and use
non-overlapping replacement. Role decomposition does not provide Git HA.
