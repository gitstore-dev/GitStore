# DigitalOcean infrastructure provisioning

## Validate and provision

From the repository root, validate the
[`deploy/digitalocean`](../deploy/digitalocean/) configuration:

```bash
make check TARGET=infrastructure PROFILE=digitalocean
```

This optional check requires OpenTofu and the pinned provider, but no
DigitalOcean credentials; it creates no cloud resources. Set `TOFU_BIN` to
override the executable.

The single-region configuration prepares two application hosts, one Git host,
three Scylla hosts, retained Git and separate controller checkpoint volumes,
private networking, a load balancer and managed PostgreSQL. DNS and a backup
bucket are optional. Host sizes are not validated capacity; confirm images,
sizes, PostgreSQL edition/version/layout and quotas for the account and region.
PostgreSQL defaults to Advanced Edition with one standby.

Provisioning installs Docker and Compose but does **not** start services,
install secrets, enroll controllers, run migrations or certify capacity.
Ingress remains unhealthy until the application and proxy are configured.

## Prerequisites and private configuration

- OpenTofu 1.13 or later and access to download the pinned DigitalOcean provider.
- An existing DigitalOcean SSH key and an explicit operator IPv4 CIDR allowlist.
- An existing DigitalOcean certificate covering the base domain and its `api`
  and `id` names. A wildcard on the parent of a nested base domain is not
  sufficient. Manage issuance and renewal separately.
- An existing private S3-compatible state bucket with versioning, encryption,
  restricted access and verified locking. Provision it separately from this
  stack. The supplied backend example uses Spaces and enables lockfiles.

Copy `terraform.tfvars.example` and `backend.hcl.example` to private locations
and replace their generic values. Do not commit actual deployment names,
domains, CIDRs, inventory, credentials, backend settings or saved plans.
The repository ignores `.tfvars`, state, provider caches and saved plan files.

Provide credentials through the environment or an approved credential helper:

- `DIGITALOCEAN_TOKEN` for resource provisioning.
- `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` for the S3-compatible backend.
- `SPACES_ACCESS_KEY_ID` and `SPACES_SECRET_ACCESS_KEY` only when creating the
  optional backup bucket. These are separate from backend credentials.

State contains generated database credentials; sensitive flags do not encrypt
it. Protect state, local `.terraform` metadata and saved plans. Use state/plan
encryption or a supported encrypted backend; do not assume AWS-specific
encryption options work with every S3-compatible API. Verify lock contention
before allowing concurrent operators; never disable locking to bypass it.

## Plan and apply

Set absolute private paths, then initialize and inspect a real plan:

```bash
export INFRA_BACKEND_CONFIG=/absolute/private/backend.hcl
export INFRA_VAR_FILE=/absolute/private/deployment.tfvars
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=init
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=plan
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=show
```

The saved plan is under `.gitstore/infrastructure/digitalocean/deployment.tfplan`.
Review every change before executing it:

```bash
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=apply
```

**Apply does not prompt.** After changing inputs, create and review a fresh
plan. The default action is `plan`; there is no automatic apply or destroy.

Export the configuration-management inventory to a protected file:

```bash
umask 077
make --silent bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=output \
  > /absolute/private/inventory.json
```

Inventory contains private deployment metadata but no passwords. Check
`cloud-init status --wait` on every host before installing services.

## Application configuration after provisioning

Use configuration management or a controlled per-host deployment procedure:

1. Pin container images to reviewed release digests. Reuse GitStore service
   configuration and quickstart Caddy routing patterns. The local development
   overlays are not a multi-host production deployment.
2. Run one Scylla node per designated host. Tune I/O, filesystem, memory and CPU
   settings; use private listen/advertised addresses and seeds; configure
   authentication and transport security. Create the keyspace using
   `NetworkTopologyStrategy`, the actual datacenter name and RF=3. Inventory
   metadata does not set replication. Run `/app/api gitctl migrate` in the
   matching API image before starting APIs in validation-only migration mode.
3. Install API signing material and matching API/Git RPC secrets privately.
   Give controllers enrolled signing records and their separate
   `/srv/gitstore/checkpoints` volumes. Configure pluggable AuthN/AuthZ explicitly.
4. Configure Hydra and Kratos with separate PostgreSQL databases/users and
   certificate verification. Retrieve credentials through administrative tooling
   outside cloud-init and OpenTofu outputs. Restrict grants to each service's
   database before startup. Run Ory migrations as controlled one-shot release
   operations. Share required Ory secrets consistently between replicas.
5. Start the singleton Git service on its designated host, mounting the entire
   `/srv/gitstore/git` volume. Configure receiver-bound API-to-Git RPC and
   Git-to-API CatalogService authentication. Callbacks need health-aware
   selection between the two private API upstreams.
6. Start one API and controller per application host. Configure cross-host
   addresses explicitly: Compose DNS is local to each host. A local health-aware
   proxy can select private API/Ory replicas; an internal load balancer would be
   a separate resource. Scylla clients use direct node-aware contact points.
7. Install a reverse proxy on each application host's VPC address, port 8080.
   Route the base domain, `api.<base>` and `id.<base>`. Trust forwarded headers
   only from ingress. Keep Ory Admin, Git RPC, controller operational listeners
   and databases out of public routing.
8. Implement `/ingress-ready` as aggregate readiness for the intended local
   serving components. A constant 200 would send traffic to an unready host.
   Use service-specific upstream health checks as well.

Route Git smart HTTP through the API. On the identity host, exact bridge
login/consent and Kratos UI/public-API routes precede Hydra fallback. Route
Admin to `/admin/graphql` (default port 4000). Storefront on
`/storefront/graphql` (default 4001) returns 503 with `Cache-Control: no-store`:
publication and target binding are unavailable. Do not proxy it to Admin;
`/graphql` is unsupported. The firewall permits cross-host Admin on 4000, not
Storefront on 4001. Use production email and validate issuer, redirect
allowlists, secure cookies and CSRF.

HTTPS terminates at the load balancer; proxy traffic uses HTTP over the VPC.
This is not end-to-end TLS. For encrypted backend transport, change forwarding
and health-check protocols and configure backend certificates before serving
traffic. Database and RPC transport security are separate concerns.

## Private network policy

| Destination | Port | Permitted source |
| --- | --- | --- |
| All hosts, SSH | 22 | Explicit operator CIDRs |
| Application ingress | 8080 | Public managed load balancer |
| API Admin GraphQL | 4000 | Application hosts |
| API CatalogService | 6000 | Git host |
| Kratos public/admin | 4433–4434 | Application hosts |
| Hydra public/admin | 4444–4445 | Application hosts |
| Git RPC | 50051 | Application hosts |
| Scylla CQL | 9042 | Application and Scylla hosts |
| Scylla shard-aware CQL | 19042, 19142 | Application hosts |
| Scylla internode | 7000–7001 | Scylla hosts |
| Managed PostgreSQL | Managed cluster port | Application-host tag |

Publish container listeners on private host IPs, not `0.0.0.0`. Avoid conflicting
host bindings for Hydra Admin and the bridge if their container ports coincide.
Monitoring/admin listeners remain local; use SSH tunnels or narrow private rules
for an explicitly deployed collector. Preserve time synchronization for tokens
and signed RPCs. Network access does not grant application authorization.

Droplets retain public interfaces for outbound access; removing them requires
an alternative egress and operator-access path. The firewall trusts application
hosts as a group; application identities still enforce service boundaries.

DNS is opt-in through `dns_zone`. Only three A records are managed in that
existing zone; no nameservers or zones are changed. Import preexisting matching
records before enabling management. Otherwise create the three names at your
DNS provider using the load balancer address from inventory.

## Storage, rollout and recovery

The storage boot service verifies expected ext4 volumes and UUIDs without
formatting or hiding nonempty directories. Docker waits for verification.

Hosts, data volumes, PostgreSQL and the optional backup bucket have
`prevent_destroy`. Replacement may fail planning; review recovery before
changing guards. Guards do not prevent provider-side deletion, deletion after
removing a resource block, or concurrent processes.

For Git recovery, stop and positively fence the former host before attaching
the retained volume to a replacement. Preserve the whole volume. Never run two
Git processes or use create-before-destroy. Git-dependent operations experience
an interruption. Each checkpoint volume also has one active owner. Scylla node
replacement requires its cluster replacement procedure, not cloning an old
node's identity or data directory.

Roll application hosts one at a time: drain ingress, retain checkpoints, replace
services, verify credentials/readiness/reconciliation, then restore traffic.
Confirm the remaining host carries the workload. Validate Git streaming,
GraphQL subscription reconnect/replay, identity flows, replica consistency and
sustained pushes/reconciliation before declaring production readiness.

The optional bucket is only a destination. Install encrypted,
application-consistent backup jobs and alerts, define retention/recovery
objectives, and test isolated restores across Git, Scylla, PostgreSQL and secret
material. RF=3 and standby nodes do not replace backups. This single-region
topology does not provide regional failover.

## References

- [DigitalOcean Terraform provider](https://registry.terraform.io/providers/digitalocean/digitalocean/latest/docs)
- [Spaces remote state configuration](https://docs.digitalocean.com/products/spaces/reference/terraform-backend/)
- [PostgreSQL engine and layout options](https://docs.digitalocean.com/products/databases/postgresql/reference/api/)
