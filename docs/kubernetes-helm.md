# Deploy on Kubernetes with Helm

Run the API, the Git service and the controller manager on a cluster using the
chart in [`deploy/helm/gitstore`](../deploy/helm/gitstore/). The chart is not
yet published to a registry: clone the repository or copy that directory.
A Kubernetes operator is not available; use Helm.

The chart installs GitStore only. You provide the Scylla cluster, OIDC issuer,
Kratos directory, ingress and TLS. See [Production providers](production-providers.md)
for those settings and [Deployment options](deployment-options.md) for the
rules that apply everywhere.

## What it creates

| Component | Kind | Notes |
|---|---|---|
| Git service | StatefulSet, 1 replica | Persistent repository volume, retained on uninstall. Replicas are not configurable: exactly one active process |
| API | Deployment(s) | `api.mode=all` (one Deployment, all roles) or `split` (one per role) |
| Controller manager | StatefulSet | One checkpoint volume per replica |
| Services | `<release>-smart-http`, `-catalog`, `-admin`, `-git` | One per API role, always |
| ConfigMap | `<release>-config` | Base file plus your `config` TOML |

Probes use `/ready/<role>` for HTTP roles, gRPC health for `catalog`, a TCP
check for the Git service and `/health` for the controller.

## Install

1. **Create the secrets** in the target namespace. The chart only references
   them. Generate the keys as described in
   [Bootstrap](production-providers.md#bootstrap) step 1, then:

   ```bash
   kubectl create namespace gitstore
   kubectl -n gitstore create secret generic gitstore-grpc \
     --from-literal=hmac-secret="$(openssl rand -hex 32)"
   kubectl -n gitstore create secret generic gitstore-api-key \
     --from-file=serviceaccount-signing-key=secrets/serviceaccount-signing-key
   kubectl -n gitstore create secret generic gitstore-controller-key \
     --from-file=gitstore-controller-manager-signing-key=secrets/gitstore-controller-manager-signing-key \
     --from-file=gitstore-controller-manager-signing-key.json=secrets/gitstore-controller-manager-signing-key.json
   ```

2. **Write values.** Put provider, datastore and discovery settings in
   `config` as TOML (the fragment from
   [Production providers](production-providers.md#configure)). Keep
   credentials out of it; pass them through `secrets.extraApiEnv`.

   ```yaml
   image:
     tag: "<release tag>"
   secrets:
     grpcHmac: {name: gitstore-grpc}
     apiSigningKey: {name: gitstore-api-key}
     controllerKey: {name: gitstore-controller-key}
     extraApiEnv:
       - {name: GITSTORE_API__DATASTORE__SCYLLA__PASSWORD, secretName: scylla, secretKey: password}
   api:
     mode: split
     roles:
       smart-http: {replicas: 2}
       admin: {replicas: 2}
       catalog: {replicas: 2}
   git:
     storage: {size: 100Gi}
   config: |
     [api.datastore]
     provider = "scylla"
     # ...remaining provider settings...
     [api.advertised.admin]
     uri = "https://api.example.net/admin/graphql"
     disclose = true
   ```

   The default `config` is the in-memory development profile; do not use it
   in production. Pin `image.tag` to a release.

3. **Install** and wait for readiness:

   ```bash
   helm upgrade --install gitstore ./deploy/helm/gitstore -n gitstore -f values.yaml
   kubectl -n gitstore rollout status statefulset/gitstore-git
   kubectl -n gitstore rollout status deployment -l app.kubernetes.io/instance=gitstore
   ```

4. **Bootstrap.** Complete steps 4 to 8 of
   [Bootstrap](production-providers.md#bootstrap). Enroll the controller with the
   image command, then set `controller.serviceAccountUid` from the result and
   run `helm upgrade`. The controller reports not ready until then.

## Verify

```bash
kubectl -n gitstore port-forward svc/gitstore-admin 4000:4000 &
curl -fsS localhost:4000/ready/admin
kubectl -n gitstore exec gitstore-controller-0 -- wget -qO- localhost:5001/health
```

Require `"credentialReady":true` from the controller. Then run the
[production push guide](production-git-push-guide.md).

## Upgrade, roll back, uninstall

- **Upgrade:** change `image.tag` and run the same `helm upgrade`. API roles
  roll without downtime when they have more than one replica. The Git service
  restarts in place, one pod at a time; pushes fail briefly during it.
  Read [upgrade compatibility](runbooks/upgrades.md) first.
- **Roll back:** `helm rollback gitstore <revision> -n gitstore`. Data and
  volumes are not rolled back; check the upgrade notes before crossing a
  schema change.
- **Uninstall:** `helm uninstall` keeps the Git and controller volumes and
  your secrets. Delete them deliberately, after a backup, to discard data.

## Split API roles

`api.mode: split` gives each role its own Deployment, replica count and
resources, so Admin stays private while Git HTTP is public. Expose only the
Services you intend to: route `<release>-smart-http` and, if needed,
`<release>-admin` through your ingress; leave `-catalog` and `-git` cluster
internal. Advertised URIs must be identical on every replica.

## Route through Envoy Gateway

To put Admin (including WebSocket subscriptions) and Git behind a gateway fleet,
create the `Gateway` as shown in
[Deployment options](deployment-options.md#kubernetes), then enable the chart's
routes:

```yaml
api: {mode: split}
gateway:
  enabled: true
  parentRef: {name: gitstore, namespace: gitstore}
  adminHostnames: [api.example.net]
  gitHostnames: [git.example.net]
  websocketTimeout: 1h
```

This renders an `HTTPRoute` per hostname list and, for Admin, an Envoy Gateway
`BackendTrafficPolicy` raising the request and idle timeouts so subscriptions
survive. It needs the Envoy Gateway CRDs; leave `gateway.enabled` false with
another gateway and create equivalent routes yourself. Verify with a watch
through the gateway and a gateway restart.
