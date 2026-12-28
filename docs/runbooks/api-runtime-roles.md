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
discovery URL separately rather than treating an unrelated `/ready/admin` 503
as proof that publication is invalid.

When Storefront is selected alongside Admin, its unavailable boundary makes
aggregate `/ready` return 503. Route Admin using `/ready/admin`; do not
interpret aggregate 503 as an Admin failure. Storefront currently returns 503
with `STOREFRONT_UNAVAILABLE`; do not route it as a serving endpoint.

## Advertise and route client URLs

Configure the same advertised URLs and disclosure flags on every API replica,
including replicas that do not serve the advertised role:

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

Before routing traffic, compare the `endpoint_config_digest` startup log value
across replicas. Correct configuration mismatches before rollout. Configure
proxy TLS termination and path-prefix removal without stripping the GraphQL
path. For a network boundary around management traffic, route to a dedicated
Admin listener or a private Admin-only process.

## Publish discovery without exposing Admin

Configure a discovery profile and explicit external URLs as in the
[configuration reference](../configuration.md#public-discovery). Keep the
direct Admin listener on a private network. On the public proxy allow only the
discovery path and the intended GET, HEAD and OPTIONS methods, rewriting any
external prefix to `/.well-known/gitstore`. Do not allow the remaining Admin
paths through that proxy.

From an external network, substitute your full URLs and check:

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
settings, including its endpoint entries, can be reloaded. Changes to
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
Withdrawal replaces each local snapshot but does not wait for in-flight writes.
A previously selected 200 or 304 can arrive later; a late 304 can renew the
freshness of an older cached document. Waiting the original lifetime from the
last replica's reload is therefore insufficient.

Before removing an advertised service or rolling back support, stop old
responses at every serving path and drain or bound in-flight requests,
connections, proxy buffers and controlled caches. Verify withdrawal on every
replica and establish the latest time an old 200 or 304 could reach any cache
or client. Then retain the advertised service for the maximum applicable
cache lifetime measured from that time, including intermediary cache policy.
This only bounds compliant caches with known freshness and transport limits;
clients and proxies may be unknown, retain stale data, or have unbounded
delivery delays. If those limits cannot be established or enforced, no finite
wait proves every client has stopped using the advertisement. Retain the
service if that assurance is required.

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
