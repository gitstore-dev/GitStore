# Provision DigitalOcean infrastructure

Use this runbook to validate and provision the reference DigitalOcean
infrastructure, then prepare it for application deployment. The
[DigitalOcean provisioning reference](../digitalocean-provisioning.md) describes
the topology, private network policy, prerequisites, and recovery boundaries.
This OpenTofu configuration installs Docker Engine and Compose and prepares
storage; it does not install or start GitStore services, install secrets, enroll
controllers, perform migrations, or certify production capacity.

## Prepare and validate

Review the reference guide's prerequisites and private-state protections.
Copy `terraform.tfvars.example` and `backend.hcl.example` to private locations
and replace their generic values. Do not commit deployment names, domains,
CIDRs, inventory, credentials, backend settings or saved plans. The repository
ignores `.tfvars`, state, provider caches and saved plan files.

Provide credentials through the environment or an approved credential helper:

- `DIGITALOCEAN_TOKEN` for resource provisioning.
- `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` for the S3-compatible backend.
- `SPACES_ACCESS_KEY_ID` and `SPACES_SECRET_ACCESS_KEY` only when creating the
  optional backup bucket; these are separate from backend credentials.

OpenTofu state contains provider-generated database credentials even though the
inventory omits them. Sensitive flags do not encrypt state. Protect remote
state, local `.terraform` metadata and saved plans. Use OpenTofu state/plan
encryption or a supported encrypted backend; do not assume AWS-specific
encryption works with every S3-compatible API. Verify lock acquisition and
contention on the chosen backend and tool version before allowing concurrent
operators. Never disable locking to bypass contention.

Run from the repository root:

```bash
make check TARGET=infrastructure PROFILE=digitalocean
```

This checks formatting, initializes providers without a backend, validates the
configuration, and runs mocked plans. It creates no cloud resources and
requires no DigitalOcean credentials. `TARGET=all` does not include this
optional toolchain check. Set `TOFU_BIN` to override the OpenTofu executable.

## Plan, review, and provision

Set absolute private paths, then initialize and inspect the real plan:

```bash
export INFRA_BACKEND_CONFIG=/absolute/private/backend.hcl
export INFRA_VAR_FILE=/absolute/private/deployment.tfvars
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=init
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=plan
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=show
```

The saved plan is under
`.gitstore/infrastructure/digitalocean/deployment.tfplan`. Review every change
in the `show` output. **Applying a saved plan does not prompt.** Only after
review and approval, execute:

```bash
make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=apply
```

There is no automatic apply or destroy path. After changing inputs, create and
review a fresh plan. The default action is `plan`.

Export the configuration-management inventory to a protected file:

```bash
umask 077
make --silent bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=output \
  > /absolute/private/inventory.json
```

Inventory includes private/SSH addresses, API and CatalogService upstreams, the
Git endpoint, Scylla contact points, PostgreSQL connection metadata, and
storage paths. It contains no passwords; treat it as private deployment
metadata. Check `cloud-init status --wait` on every host before installing
services.

If DNS is managed outside this stack, use the load balancer address from the
inventory. Import matching records before enabling `dns_zone`; otherwise
create the three A records at the existing DNS provider. The stack does not
create zones or change nameservers.

## Configure services after provisioning

Use configuration management or a controlled per-host deployment procedure:

1. Pin container images to reviewed release digests. Reuse GitStore service
   configuration and quickstart Caddy routing patterns. Local development
   overlays are not a multi-host production deployment.
2. Run one Scylla node per designated host. Tune I/O, filesystem, memory, and
   CPU settings; use private listen/advertised addresses and seeds; configure
   authentication and transport security. Create the keyspace using
   `NetworkTopologyStrategy`, the actual datacenter name, and RF=3. Inventory
   metadata alone does not set replication. Run `/app/api gitctl migrate` in
   the matching API image before starting APIs in validation-only migration
   mode.
3. Install API signing material and matching API/Git RPC secrets privately.
   Give controllers enrolled signing records and their separate
   `/srv/gitstore/checkpoints` volumes. Configure pluggable AuthN/AuthZ
   explicitly.
4. Configure Hydra and Kratos with separate PostgreSQL databases/users and
   certificate verification. Retrieve credentials through administrative
   tooling outside cloud-init and OpenTofu outputs. Restrict grants to each
   service's database before startup. Run Ory migrations as controlled one-shot
   release operations. Share required Ory secrets consistently between
   replicas.
5. Start the singleton Git service on its designated host, mounting the entire
   `/srv/gitstore/git` volume. Configure receiver-bound API-to-Git RPC and
   Git-to-API CatalogService authentication. Callbacks need health-aware
   selection between the two private API upstreams.
6. Start one API and controller per application host. Configure cross-host
   addresses explicitly: Compose DNS is local to each host. A local
   health-aware proxy can select private API/Ory replicas; an internal load
   balancer would be a separate resource. Scylla clients use direct node-aware
   contact points.
7. Install a reverse proxy on each application host's VPC address, port 8080.
   Route the base domain, `api.<base>`, and `id.<base>`. Trust forwarded
   headers only from ingress. Keep Ory Admin, Git RPC, controller operational
   listeners, and databases out of public routing.
8. Implement `/ingress-ready` as aggregate readiness for the intended local
   serving components. A constant 200 would send traffic to an unready host.
   Use service-specific upstream health checks as well.

Publish container listeners on private host IPs, not `0.0.0.0`. Avoid
conflicting host bindings for Hydra Admin and the bridge if their container
ports coincide. Keep monitoring/admin listeners local; use SSH tunnels or
narrow private rules for an explicitly deployed collector. Preserve time
synchronization for tokens and signed RPCs. Network access does not grant
application authorization.

Route Git smart HTTP through the API. On the identity host, exact bridge
login/consent and Kratos UI/public-API prefix routes precede Hydra fallback.
Route Admin to `/admin/graphql` on the API's Admin listener (default port
4000). The Storefront listener at `/storefront/graphql` (default port 4001)
currently returns HTTP 503 with `Cache-Control: no-store`; publication and
trusted target binding are unavailable. Keep it unavailable rather than
proxying it to Admin. `/graphql` is unsupported. The checked-in firewall
permits cross-host Admin on 4000, not Storefront on 4001; same-host ingress
must reach any separately configured listener locally. Use production email
delivery and validate issuer, redirect allowlists, secure cookies, and CSRF.

HTTPS terminates at the load balancer; proxy traffic uses HTTP over the VPC.
This is not end-to-end TLS. For encrypted backend transport, change forwarding
and health-check protocols and configure backend certificates before serving
traffic. Database and RPC transport security are separate concerns.

## Roll out and recover safely

Before starting services, verify the expected volumes are mounted and storage
readiness has succeeded. Never work around failed storage verification by
starting services against an empty directory; see the reference guide for the
mount and UUID safeguards.

The reference guide lists the resources protected by `prevent_destroy` and
their limits. Do not remove guards to make a plan succeed; review recovery and
replacement first.

For Git recovery, stop and positively fence the former host before attaching
the retained volume to a replacement. Preserve the whole volume. Never run two
Git processes or use create-before-destroy. Git-dependent operations are
interrupted during replacement. Each checkpoint volume also has one active
owner. Scylla node replacement requires its cluster replacement procedure,
not cloning an old node's identity or data directory.

Roll application hosts one at a time: drain ingress, retain checkpoints,
replace services, verify credentials/readiness/reconciliation, then restore
traffic. Confirm the remaining host carries the workload. Validate Git
streaming, GraphQL subscription reconnect/replay, identity flows, replica
consistency, and sustained pushes/reconciliation before declaring production
readiness.

The optional bucket is only a destination. Install encrypted,
application-consistent backup jobs and alerts, define retention and recovery
objectives, and test isolated restores across Git, Scylla, PostgreSQL, and
secret material. RF=3 and standby nodes do not replace backups.
