# Deployment options

Pick where to run GitStore, then follow that option's guide. Every option runs
the same three published images: `git-service`, `api` and `controller-manager`
from `ghcr.io/gitstore-dev`.

| Option | Use it for | Datastore / identity | Guide |
|---|---|---|---|
| Local CLI (`gs serve`) | Trying GitStore on one Linux machine | In-memory or Scylla; static users | [CLI local runtime](https://github.com/gitstore-dev/cli/blob/main/docs/local-runtime.md) |
| Docker Compose quickstart | Local evaluation; `PROFILE=prod` is a production-shaped reference | Memdb + static users (`dev`); Scylla, OIDC, OPA, Kratos (`prod`) | [quickstart](https://github.com/gitstore-dev/quickstart) |
| Kubernetes (Helm) | Running on a cluster with your own Scylla and identity | You provide both | [Kubernetes with Helm](kubernetes-helm.md) |
| DigitalOcean reference | Fixed single-region hosts provisioned with OpenTofu | Scylla on three hosts, managed PostgreSQL for identity | [DigitalOcean](digitalocean-provisioning.md) |
| Your own hosts | Anything else that runs containers | You provide both | This page and [API runtime roles](api-runtime-roles.md) |

Only the Scylla datastore with OIDC, ServiceAccount, OPA and Kratos is
production-capable; the static-user and in-memory defaults are for development.
Configure them with [Production providers](production-providers.md).

## Rules that apply everywhere

- **Exactly one Git service process.** It is stateful. Keep its repository
  volume and replace it without overlap: stop the old process before starting
  the new one. Shared volumes or extra replicas do not give Git high
  availability, and GitStore provides no replication or failover for it.
- **Controllers own their checkpoint volume.** Give each controller replica
  its own persistent checkpoint storage.
- **API replicas** are supported only with the production providers. They must
  share the same configuration and [advertised URIs](api-runtime-roles.md#advertised-client-uris).
- **TLS and networking are yours.** Terminate TLS at your ingress or gateway,
  keep gRPC (50051, 6000), health and metrics ports private.

## Run the API roles as independent services

One `api` binary serves up to three independent roles. Start it with
`--all`, or `--roles` for an explicit set (they cannot be combined; the
environment equivalent is `GITSTORE_API__ROLES`):

| Role | Listener | Serves | Readiness |
|---|---|---|---|
| `smart-http` | HTTP `:9000` | Git over HTTP (clone, push) | `GET /ready/smart-http` |
| `catalog` | gRPC `:6000` | Callbacks from the Git service | gRPC health, service `catalog` |
| `admin` | HTTP `:4000` | Admin GraphQL at `/admin/graphql` (including WebSocket subscriptions) | `GET /ready/admin` |

`storefront` is not available yet; do not route it.

Common layouts:

| Layout | Command(s) | When |
|---|---|---|
| Single process | `api serve --all` | Simplest; one container per replica |
| Split by exposure | `api serve --roles=smart-http` and `api serve --roles=admin` (plus `--roles=catalog`) | Expose Git publicly, keep Admin private, scale independently |
| Catalog separate | `api serve --roles=catalog` | Isolate Git-to-API callbacks from public traffic |

Rules for split layouts:

- Run at least one process for each of `smart-http`, `catalog` and `admin`. The
  Git service reaches `catalog` at `git_service.catalog.uri`; the API reaches
  Git at `api.git_service.uri`.
- Use `/ready/<role>` for routing and probes. `/health` is liveness only.
  Aggregate `/ready` is 503 if any selected role is unready.
- Set `[api.advertised.*]` identically on every replica, including replicas
  that do not serve the advertised role. URIs are never inferred from requests.
- Admin reports 503 until bootstrap completes; catalog keeps accepting
  callbacks meanwhile so startup cannot deadlock.

See [API runtime roles](api-runtime-roles.md) for bind addresses, request
limits and the rollout [runbook](runbooks/api-runtime-roles.md).

## Bonus: a WebSocket gateway fleet with Envoy

Admin GraphQL subscriptions (`graphql-transport-ws`, used by watches) are
long-lived WebSocket connections on `/admin/graphql`. Put them behind a
gateway fleet that is separate from the Git HTTP path, so long-lived streams
and large pushes do not compete for connections.

Requirements for any gateway, whichever product:

- Route `/admin/graphql` to the `admin` role and Git paths to `smart-http`.
  Keep the path unchanged; do not strip the prefix.
- Allow HTTP/1.1 `Upgrade: websocket`, and set idle and stream timeouts longer
  than your longest expected subscription (an hour is a reasonable start).
- Pass the `Authorization` header and the WebSocket `connection_init` payload
  through. Authenticate in GitStore, not at the gateway.
- Probe backends with `/ready/admin` and drain connections on rollout; clients
  resume watches from their last `resourceVersion`.
- A subscription is not pinned to a replica; sticky sessions are not required.
  Clients reconnect and resume after a replica or gateway restart.

The setup differs per deployment. [Envoy Gateway](https://gateway.envoyproxy.io/)
is the reference product; its documentation is authoritative for its install.

### Kubernetes

Install Envoy Gateway and its Gateway API CRDs, then create a `Gateway` and
scale its data plane with an `EnvoyProxy` resource:

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata: {name: gitstore-ws, namespace: gitstore}
spec:
  provider:
    type: Kubernetes
    kubernetes:
      envoyDeployment: {replicas: 3}
---
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata: {name: gitstore-ws}
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
  parametersRef:
    group: gateway.envoyproxy.io
    kind: EnvoyProxy
    name: gitstore-ws
    namespace: gitstore
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: gitstore, namespace: gitstore}
spec:
  gatewayClassName: gitstore-ws
  listeners:
    - name: https
      protocol: HTTPS
      port: 443
      tls: {mode: Terminate, certificateRefs: [{name: gitstore-tls}]}
```

Then enable the chart's routes, which create an `HTTPRoute` for
`/admin/graphql` with a long timeout and a `BackendTrafficPolicy`. Split API
mode lets the backend Services scale independently; see
[Kubernetes with Helm](kubernetes-helm.md#route-through-envoy-gateway).

### Docker Compose

Run Envoy as its own service, scale it with `docker compose up --scale envoy=N`
behind your host's load balancer, and route to the `admin` and `smart-http`
services. Use `upgrade_configs: [{upgrade_type: websocket}]` on the HTTP
connection manager and raise `stream_idle_timeout`:

```yaml
static_resources:
  listeners:
    - name: https
      address: {socket_address: {address: 0.0.0.0, port_value: 8443}}
      filter_chains:
        - filters:
            - name: envoy.filters.network.http_connection_manager
              typed_config:
                "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
                stat_prefix: gitstore
                stream_idle_timeout: 3600s
                upgrade_configs: [{upgrade_type: websocket}]
                http_filters:
                  - name: envoy.filters.http.router
                    typed_config: {"@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router}
                route_config:
                  virtual_hosts:
                    - name: gitstore
                      domains: ["*"]
                      routes:
                        - match: {prefix: /admin/graphql}
                          route: {cluster: admin, timeout: 0s, idle_timeout: 3600s}
                        - match: {prefix: /}
                          route: {cluster: smart_http, timeout: 0s}
      # Add a downstream TLS transport socket for HTTPS.
  clusters:
    - name: admin
      type: STRICT_DNS
      load_assignment: {cluster_name: admin, endpoints: [{lb_endpoints: [{endpoint: {address: {socket_address: {address: api, port_value: 4000}}}}]}]}
      health_checks: [{timeout: 2s, interval: 5s, unhealthy_threshold: 3, healthy_threshold: 1, http_health_check: {path: /ready/admin}}]
    - name: smart_http
      type: STRICT_DNS
      load_assignment: {cluster_name: smart_http, endpoints: [{lb_endpoints: [{endpoint: {address: {socket_address: {address: api, port_value: 9000}}}}]}]}
```

The quickstart's Caddy option is the simpler front door for evaluation; use
Envoy when you need a fleet.

### DigitalOcean and your own hosts

Run Envoy (container or package) on the application hosts, or on dedicated
gateway hosts, using the configuration above with the private addresses of the
API hosts. Point the load balancer at the Envoy port. The load balancer also
needs WebSocket support and an idle timeout at least as long as Envoy's; verify
this on your platform before relying on it. Open only the Envoy port publicly;
keep 4000, 9000, 6000 and 50051 on the private network.

### Local CLI

`gs serve` needs no gateway. To test a gateway locally, run Envoy with the
Compose configuration above pointing at the deployment's published Admin and
Git ports. This is for development only.

### Verify

Validate the Envoy configuration before deploying it:

```bash
envoy --mode validate -c envoy.yaml
```

Then open a subscription through the gateway with an authorized client (for
example `gs` watch commands against the gateway URL), restart a gateway
replica, and confirm the client reconnects and resumes without missing events.
