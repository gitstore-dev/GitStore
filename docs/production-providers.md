# Production providers: configure and bootstrap

Use this guide to move from the development profile to the production-capable
providers and to bring up the first administrator. It needs only the published
images (`ghcr.io/gitstore-dev/api`, `git-service`, `controller-manager`) and the
[`gs` CLI](https://github.com/gitstore-dev/cli). Choose where to run them in
[Deployment options](deployment-options.md).

Selecting these providers does not qualify a deployment for production;
replica behavior, recovery, load and security remain your own gates.

## Providers

| Plane | Production-capable choice | Not for production |
|---|---|---|
| Datastore | `scylla` | `simple` (in-memory) |
| AuthN | `oidc` for people, `serviceaccount` for workloads | `simple` (static users) |
| AuthZ | `opa` (RBAC stored in Git-backed policy, dynamic writes) | `simple` (`rbac-local` YAML) |
| UserDir | `kratos` | `simple` |

You provide and operate: a Scylla cluster and keyspace, an OIDC issuer with a
registered client, and a Kratos directory. GitStore does not install them.
The quickstart's `PROFILE=prod` shows one local, production-shaped wiring of
these pieces; it is a reference, not a deployment.

## Configure

Start from this fragment and replace every example value. Copy the issuer
exactly from the identity provider's `issuer` metadata, including any path and
trailing slash, and reuse that exact string in the Kratos mapping. Set
`audience` to the resource audience your access tokens carry, independent of
the client ID.

```toml
[api.datastore]
provider = "scylla"

[api.datastore.scylla]
hosts = ["scylla-1.internal.example:9042"]
keyspace = "gitstore"
tls = true

[api.authentication.provider]
chain = ["oidc", "serviceaccount", "anonymous"]

[api.authentication.oidc]
issuer_uri = "https://id.example.net/"
audience = "https://api.example.net"
username_claim = "sub"

[api.authentication.serviceaccount]
issuer = "https://id.example.net/"
audience = "https://api.example.net"
assertion_audience = "https://api.example.net/serviceaccount-token"

[api.authorization]
provider = "opa"

[api.authorization.opa]
writes_enabled = true
initial_admin_subject = "replace-with-exact-oidc-subject"

[api.userdir]
provider = "kratos"

[api.userdir.kratos]
admin_uri = "https://id.example.net/admin"

[[api.userdir.kratos.mappings]]
provider = "oidc"
issuer = "https://id.example.net/"
mode = "uid"

[[api.userdir.kratos.mappings]]
provider = "serviceaccount"
issuer = "https://id.example.net/"
mode = "serviceaccount_uid"
```

- `anonymous` is last so it cannot shadow credential providers. Omit it if you
  do not need an anonymous principal; it grants nothing by itself.
- Add a mapping for every AuthN provider and issuer whose users should resolve
  to directory profiles.
- `initial_admin_subject` must be the stable subject (`sub`) of the first
  administrator, not a mutable email or display name.
- Publish client login information with [discovery](authentication-configuration.md#optional-public-oidc-discovery)
  and require it with `required_features = ["discovery@1", "admin.self-access-review@1"]`.
- Every key also has an environment variable: see the
  [configuration reference](configuration.md).

### Secrets

Inject these from your secret store, never from shared configuration files:

| Secret | Given to | Setting |
|---|---|---|
| Shared API/Git gRPC HMAC | API and Git service | `GITSTORE_GRPC_AUTH__HMAC_SECRET` |
| ServiceAccount issuer private key | API only | `--serviceaccount-signing-key-file` |
| Controller private key and signing record | Controller only | mounted at the controller's secret directory |
| Scylla `username`/`password` | API | `api.datastore.scylla.*` |
| Kratos Admin token (if the gateway needs one) | API | `GITSTORE_API__USERDIR__KRATOS__ADMIN_TOKEN` |

Never share the API issuer key with the controller or Git service.

## Bootstrap

Order matters: the controller cannot enroll until the API is ready, and the
API needs the keys first.

1. **Create the keys.** Run the image's preparation commands once; they never
   rotate an existing key. Mount a writable directory for the output.

   ```bash
   docker run --rm -v "$PWD/secrets:/out" --user 0:0 ghcr.io/gitstore-dev/api:TAG \
     /app/api gitctl bootstrap api --private-key-path /out/serviceaccount-signing-key \
     --owner-uid 65532 --owner-gid 65532

   docker run --rm -v "$PWD/secrets:/out" --user 0:0 ghcr.io/gitstore-dev/api:TAG \
     /app/api gitctl bootstrap controller \
     --private-key-path /out/gitstore-controller-manager-signing-key \
     --record-output-path /out/gitstore-controller-manager-signing-key.json \
     --key-id controller-key
   ```

   Store each file in your secret manager and mount it only into its owner.
2. **Start the Git service, API and controller** with the configuration and
   secrets above. Run exactly one Git service. Start the controller after
   the API; it reports not ready until enrolled.
3. **Check readiness.** Admin returns 503 until bootstrap completes:

   ```bash
   curl -fsS https://api.example.net/ready/admin   # or the internal :4000 address
   ```
4. **Sign in as the first administrator** through your OIDC issuer and confirm
   the identity maps to `initial_admin_subject`. With `gs`, configure the
   context and credential as described in the [CLI configuration](https://github.com/gitstore-dev/cli/blob/main/docs/configuration.md),
   then confirm access with the self-access review (see [authorization](authorization.md#check-the-current-callers-access)).
5. **Enroll the controller.** Using the administrator's token (supply it
   through `BOOTSTRAP_TOKEN`, not a command-line argument):

   ```bash
   docker run --rm -e BOOTSTRAP_TOKEN -v "$PWD/secrets:/out" ghcr.io/gitstore-dev/api:TAG \
     /app/api gitctl enroll-serviceaccount \
     --api-url https://api.example.net/admin/graphql \
     --name gitstore-controller-manager --key-id controller-key \
     --private-key-path /out/gitstore-controller-manager-signing-key \
     --identity-output-path /out/identity.toml --identity-output-format toml
   ```

   Load `identity.toml` (it holds the controller's ServiceAccount UID) as an
   extra controller config file. See [controller authentication](runbooks/controller-auth.md#bootstrap-and-enroll-an-identity).
6. **Grant the controller access.** Enrollment grants nothing. Bind the subject
   `system:serviceaccount:gitstore-controller-manager` to the controller role
   and a `serviceAccount/token` issue role restricted by
   `resourceNames: [gitstore-controller-manager]`, following the
   [authorization guide](authorization.md). Then verify the controller's
   `/health` reports `"credentialReady":true`.
7. **Create the first namespace and repository**, and bind least-privilege
   roles (for example the content-editor preset in
   [authorization](authorization.md#content-editor-preset)) to authors.
8. **Verify a push end to end** with the
   [production push guide](production-git-push-guide.md).

## Rotate and recover

Secret rotation and controller failures have dedicated procedures:
[secret rotation](runbooks/secret-material-rotation.md) and
[controller authentication](runbooks/controller-auth.md). Recovery from
transient failures is automatic; do not delete checkpoints or persisted data to
force convergence.
