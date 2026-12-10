# Operate API runtime roles

## Start the required processes

Start the singleton Git service and each API process independently. Select only
the roles needed by that process. Run one command per API process:

```bash
api serve --roles=smart-http,catalog,admin
api serve --roles=admin
api serve --roles=storefront
```

`--all` selects Smart HTTP, catalog, and Admin; Storefront is not published.
`--roles` and `--all` cannot be combined. Command flags override `api.roles`;
`GITSTORE_API__ROLES=smart-http,catalog` is the environment equivalent.
Unknown, empty, or duplicate role names fail startup. Start GitStore Git
independently: do not make Git readiness depend on catalog readiness while
catalog readiness depends on Git.

The default listener ports are Smart HTTP `9000`, catalog gRPC `6000`, Admin
`4000`, and Storefront `4001`. Disabled roles open no listener; selected
listeners use their configured bind hosts, defaulting to all local interfaces.
Admin and Storefront use `/admin/graphql` and `/storefront/graphql`;
`/graphql` is not an alias.

Selected roles have independent dependencies:

| Role | Required work |
| --- | --- |
| `smart-http` | Datastore, configured AuthN/AuthZ/UserDir, and Git RPC |
| `catalog` | Datastore, configured AuthN/AuthZ/UserDir, Git RPC, in-process admission, bootstrap, and durable journal |
| `admin` | Datastore, configured AuthN/AuthZ/UserDir, Git RPC, bootstrap, journal, and configured identity callbacks |
| `storefront` | Unavailable GraphQL boundary only |

## Verify liveness and role readiness

From a host that can reach an HTTP listener, check liveness and each selected
HTTP role. These examples assume Admin is listening on port `4000`:

```bash
curl -i http://127.0.0.1:4000/health
curl -i http://127.0.0.1:4000/ready/admin
curl -i http://127.0.0.1:4000/ready/smart-http
curl -i http://127.0.0.1:4000/ready/catalog
curl -i http://127.0.0.1:4000/ready
```

`/health` is local liveness and does not establish dependency health.
`/ready/<role>` returns 200 when that selected role is ready, 503 when its
dependencies are unavailable, and 404 for an unselected or unknown role.
`/ready` returns 200 only when every selected role is ready. Readiness routes
are available on selected HTTP listeners; a catalog-only process exposes gRPC
Health `Check` instead (`liveness` is local, a role name checks that role, and
an empty service checks aggregate readiness). gRPC `Watch` is not implemented.
Protect health and metrics endpoints with deployment networking.

If Admin is unready, check datastore and Git connectivity, bootstrap completion,
durable journal progress, and dynamic-authorization snapshot readiness when
configured. Admin returns 503 with `Retry-After: 1` until bootstrap completes.
Bootstrap retries one attempt at a time with a 30-second attempt deadline and
delays of 1, 2, 4, 8, 16, then 30 seconds; shutdown cancels pending work.
Catalog continues to accept authenticated callbacks during bootstrap so the
Git-to-catalog callback cycle can recover. A healthy `/health` endpoint or
connected Git transport alone does not establish application readiness.

When Storefront is selected, `/storefront/graphql` intentionally returns 503
`STOREFRONT_UNAVAILABLE` with no data; publication and trusted target binding
are not available. Storefront-only starts no datastore, Git client,
authentication registry, bootstrap provisioner, or journal worker. Explicit
Storefront selection makes aggregate `/ready` return 503. When routing Admin
alongside Storefront, use `/ready/admin`; do not interpret aggregate 503 as an
Admin failure.

Smart HTTP and catalog have separate bounded work pools:

| Role | Default limit | Default deadline | Saturation response |
| --- | --- | --- | --- |
| `smart-http` | 32 requests | 2 minutes | HTTP 503 |
| `catalog` | 32 RPCs | 30 seconds | gRPC `RESOURCE_EXHAUSTED` |

Both limits accept concurrency from 1 to 1024 and positive deadlines up to
10 minutes. Saturation fails immediately; there is no waiting queue. Check the
matching `api.smart_http` or `api.catalog` `in_flight`/`deadline` settings
before changing a limit. GraphQL uses separate configured endpoint budgets.

## Choose listeners and advertise client URLs

`api.graphql_layout = "dedicated"` keeps Admin and Storefront on their own
listeners. With `"shared"` and both GraphQL roles selected, both schemas use
the Admin listener; Storefront-only still uses its named listener. Paths remain
prefixed. Keep dedicated listeners or a private Admin-only process when
network-level Admin separation is required. `/metrics` is Admin-only.

Configure the same deployment-level advertised URLs and disclosure flags on
every API replica, including replicas that do not serve the advertised role:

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

Use complete HTTP(S) URLs without credentials, queries, or fragments; include
the prefixed GraphQL path. Empty URLs are undisclosed. Disclosure defaults to
false and requires a URL when enabled. URLs are not derived from bind ports,
request hosts, or forwarded headers. Configure proxy TLS termination and path
prefix removal without stripping the GraphQL path.

Before routing traffic, compare the `endpoint_config_digest` startup log value
across replicas. A mismatch means deployment configuration differs; correct it
before rollout. The digest covers advertised URLs and disclosure flags, not
local roles, health, or internal RPC addresses. Internal Git RPC uses
`api.git_service.uri`; Git hooks use `git_service.catalog.uri`. Neither is a
client advertisement.

## Roll out or roll back role separation

Upgrade API images under the existing combined deployment before changing
role-specific routing. Old binaries ignore role settings and do not enforce
role isolation. After all replicas are upgraded, route traffic only to
appropriate selected roles and use role-specific readiness checks. For
rollback, restore the previous combined configuration and routing together.
Preserve the same persistent datastore, provider policies, UserDir settings, and
inter-service signing material across management and callback replicas.

The Git service remains exactly one active process per deployment. Retain its
repository storage and use non-overlapping replacement; role decomposition does
not add Git replication, sharding, autoscaling, or zero-downtime failover.
