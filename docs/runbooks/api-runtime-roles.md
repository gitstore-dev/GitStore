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
