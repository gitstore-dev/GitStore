# Operate API runtime roles

Use this runbook to start role-specific API processes, verify readiness, and
roll out or roll back role-based routing. See the [API runtime roles reference](../api-runtime-roles.md)
for role dependencies, listener behavior, readiness contracts, and URL settings.

## Start the required processes

Start the singleton Git service independently, then start each API process with
only the roles it must serve. Run one command per API process:

```bash
api serve --roles=smart-http,catalog,admin
api serve --roles=admin
api serve --roles=storefront
```

`--all` selects Smart HTTP, catalog, and Admin, but not Storefront.
`--roles` and `--all` cannot be combined. Start Git independently; do not make
Git readiness depend on catalog readiness while catalog readiness depends on
Git. Keep health and metrics endpoints protected by deployment networking.

## Verify liveness and role readiness

From a host that can reach an HTTP listener, check liveness and every selected
HTTP role. These examples assume Admin is listening on port `4000`:

```bash
curl -i http://127.0.0.1:4000/health
curl -i http://127.0.0.1:4000/ready/admin
curl -i http://127.0.0.1:4000/ready/smart-http
curl -i http://127.0.0.1:4000/ready/catalog
curl -i http://127.0.0.1:4000/ready
```

Use `/ready/<role>` for routing decisions. `/health` is local liveness only;
`/ready` requires every selected role to be ready. A catalog-only process
provides gRPC Health `Check` rather than HTTP readiness routes.

If Admin is unready, check datastore and Git connectivity, bootstrap completion,
durable journal progress, and dynamic-authorization snapshot readiness when
configured. Admin returns 503 with `Retry-After: 1` until bootstrap completes.
Bootstrap retries one attempt at a time with a 30-second attempt deadline and
delays of 1, 2, 4, 8, 16, then 30 seconds; shutdown cancels pending work.
Catalog continues accepting authenticated callbacks during bootstrap so the
Git-to-catalog callback cycle can recover.

While bootstrap is pending, `/ready/admin` and discovery both return 503;
discovery responses use `Cache-Control: no-store`. After bootstrap, Admin
readiness continues to reflect all of its dependencies, while a valid discovery
snapshot is independent of datastore or authorization readiness. Check the
discovery URI separately rather than treating an unrelated `/ready/admin` 503
as proof that publication is invalid.

When Storefront is selected alongside Admin, its unavailable boundary makes
aggregate `/ready` return 503. Route Admin using `/ready/admin`; do not
interpret aggregate 503 as an Admin failure. Storefront currently returns 503
with `STOREFRONT_UNAVAILABLE`; do not route it as a serving endpoint.

## Advertise and route client URIs

Configure the same advertised URIs and disclosure flags on every API replica,
including replicas that do not serve the advertised role:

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

Before routing traffic, compare the `endpoint_config_digest` startup log value
across replicas. Correct configuration mismatches before rollout. Keep
Storefront undisclosed while its boundary is unavailable. Configure
proxy TLS termination and path-prefix removal without stripping the GraphQL
path. For a network boundary around management traffic, route to a dedicated
Admin listener or a private Admin-only process.

## Publish discovery without exposing Admin

Configure a discovery profile and explicit external URIs as in the
[configuration reference](../configuration.md#public-discovery). Keep the
direct Admin listener on a private network. On the public proxy allow only the
discovery path and the intended GET, HEAD and OPTIONS methods, rewriting any
external prefix to `/.well-known/gitstore`. Do not allow the remaining Admin
paths through that proxy.

From an external network, substitute your full URIs and check:

```bash
curl -i 'https://shop.example.com/platform/.well-known/gitstore'
curl -I 'https://shop.example.com/platform/.well-known/gitstore'
curl -i -X OPTIONS 'https://shop.example.com/platform/.well-known/gitstore'
curl -i -X POST 'https://shop.example.com/platform/.well-known/gitstore'
curl -i -H 'Content-Type: application/json' \
  --data '{"query":"{ __typename }"}' \
  'https://shop.example.com/platform/admin/graphql'
curl -I 'https://shop.example.com/platform/admin/graphql'
curl -i 'https://shop.example.com/platform/metrics'
curl --connect-timeout 5 -i 'http://PRIVATE_ADMIN_IP:4000/health'
```

GET and HEAD should return 200 once bootstrap completes; OPTIONS should return
204, and POST should be rejected. Requests to
Admin GraphQL and other Admin paths must be rejected by the public proxy
(verify the proxy produced the rejection), and the direct listener must be
unreachable from this network. Check that the JSON contains only the
intended disclosed addresses; hiding Admin requires `disclose = false`, which
also suppresses dependent login references. A private listener or a rejected
public path is not by itself proof of the other boundary.

Discovery returns 503/no-store during Admin bootstrap or for an invalid
publication, and 404/no-store when disabled after bootstrap. Check bootstrap
and configuration if it remains unavailable.

For metadata refresh availability, query `deploymentDiagnostics` on each
Admin replica with a principal granted `deployment.diagnostics.read`; the
[query and count definitions](../api-reference.md#deploymentdiagnostics)
show how to read `metadataRefresh`. Startup `pending` is intentionally
`degraded` until the first successful fetch. A failed refresh may overlap a
still-fresh observation; refresh and recovery are automatic. A null observation
is unavailable, including after discovery profile or required-feature floor
validation fails. Check and correct discovery configuration if validation fails.

## Reload or withdraw discovery

Enable publication only after all serving replicas support it. For an update,
place the same validated `api.discovery` settings on every API replica, then
send SIGHUP to each API process using your service manager or orchestrator.
For a directly managed process, set `API_PID` to that process's PID and run:

```bash
kill -HUP "$API_PID"
```

Each process rereads its startup configuration files in order; environment
variables retain precedence; environment changes require a restart. Discovery
settings, including pre-registered client inputs, can be reloaded. Changes to
`api.advertised` or `api.roles` require a restart and reject discovery reload.
SIGHUP also attempts to reload authentication providers independently. The
service-account signing key and audience and Kratos webhook URI require a
restart; check both reload results in the process logs.

Verify each replica directly after bootstrap: `GET /.well-known/gitstore`
should return 200 with the intended document and ETag, and selected role
readiness should succeed when their other dependencies are healthy. A load
balancer check alone cannot establish that every replica has reloaded.

To withdraw discovery, set `api.discovery.enabled = false` on every replica
and reload each one. Verify each Admin replica returns 404 with
`Cache-Control: no-store` after bootstrap. An unsupported `required_features`
floor remains invalid even when disabled; correct it before withdrawing.
Once a snapshot update is waiting, new discovery handlers wait while in-flight
handlers finish writing; the snapshot is then replaced before waiting handlers
proceed. Verify withdrawal on every replica. A completed write may still be
buffered or delayed by a proxy or network. Retain the advertised service for
the applicable cache lifetime and any known delivery delay. If client and
intermediary retention or delivery limits are unknown, no finite wait proves
that every client has stopped using the advertisement. Retain the service if
that assurance is required.

If a reload cannot load or validate configuration, or detects changes requiring
a restart, it withdraws the old document rather than retaining it. Discovery
returns 503/no-store and selected roles become unready. Check the process logs,
restore valid startup dependencies and discovery settings, and signal each
affected process again; verify the document or withdrawal and role readiness.
Authentication reload failure is separate and leaves the previous
authentication provider configuration active, but password-backed discovery
returns 503/no-store until authentication is successfully verified. An
authorization-only reload failure can preserve discovery when authentication
is confirmed unchanged, but cannot authorize new credential bindings or login
surfaces until the provider reload succeeds.

## Roll out or roll back role separation

Upgrade API images under the existing combined deployment before changing
role-specific routing; old binaries do not enforce role isolation. After all
replicas are upgraded, route traffic only to processes with the appropriate
roles and verify each role-specific readiness check. For rollback, restore the
previous combined configuration and routing together.

Preserve the same persistent datastore, provider policies, UserDir settings,
and inter-service signing material across management and callback replicas.
Keep Git as one active process, retain its repository storage, and use
non-overlapping replacement.
