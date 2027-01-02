# DigitalOcean infrastructure provisioning reference

The OpenTofu configuration in [`deploy/digitalocean`](../deploy/digitalocean/)
provisions a fixed, single-region deployment without Kubernetes. It installs
Docker Engine and Compose and prepares persistent storage. It does **not**
start GitStore, Scylla, or OIDC containers, install secrets, enroll controllers,
perform migrations, or certify production capacity. Public ingress stays
unhealthy until the application and reverse proxy are configured.

Compare this with other options in [Deployment options](deployment-options.md). Use the [provisioning runbook](runbooks/digitalocean-provisioning.md) for the
validate, plan, apply, and post-provisioning procedure.

## Prerequisites and private configuration

- OpenTofu 1.13 or later, but earlier than 2.0, and access to download the
  pinned DigitalOcean provider.
- An existing DigitalOcean SSH key and an explicit operator IPv4 CIDR allowlist.
- An existing DigitalOcean certificate covering the base domain and its `api`
  and `id` names. A wildcard on the parent of a nested base domain is not
  sufficient. Manage issuance and renewal separately.
- An existing private S3-compatible state bucket with versioning, encryption,
  restricted access, and verified locking. Provision it separately from this
  stack. The supplied backend example uses Spaces and enables lockfiles.
- Available image, host sizes, PostgreSQL engine/version/layout, and quota for
  the account and region. Host sizes are initial defaults, not validated
  workload capacity. PostgreSQL defaults to Advanced Edition with one standby;
  account eligibility for Standard Edition standby nodes varies.

Deployment inputs and credentials are private. State contains
provider-generated database credentials even though the inventory omits them,
and sensitive flags do not encrypt state. Use an encrypted, versioned and
locked remote backend. The [provisioning runbook](runbooks/digitalocean-provisioning.md)
covers private input preparation, credentials, encryption and lock verification.

## Provisioned topology

| Resource | Purpose |
| --- | --- |
| Two application Droplets | One API, one controller, and one copy of the OIDC serving components per host |
| One Git Droplet | Exactly one active Git service |
| Three dedicated-CPU Scylla Droplets | One Scylla node per host, with local data storage |
| One VPC and three role firewalls | Private communication with restricted service ingress |
| One regional load balancer | HTTPS termination, forwarding to application hosts on port 8080 |
| One Git volume | Retained repositories, operation receipts, and UID tombstones |
| Two checkpoint volumes | Separate retained storage for the controller replicas |
| One managed PostgreSQL cluster | Primary and standby, separate Hydra/Kratos databases and users |
| Optional DNS records | Three names in an existing operator-selected zone |
| Optional private versioned Spaces bucket | Backup destination in another region; no backup jobs |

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

The firewall grants network reachability, not application authorization.
Application identities still enforce service boundaries. For service listener
bindings, monitoring access and proxy setup, follow the
[post-provisioning procedure](runbooks/digitalocean-provisioning.md#configure-services-after-provisioning).

Droplets retain public interfaces for outbound updates, image pulls, and
external services; removing public interfaces requires a separately designed
egress and operator-access path. The host firewall trusts application hosts as
a group.

DNS is opt-in through `dns_zone`. The stack manages only three A records in an
existing zone; it does not change nameservers or create zones. See the runbook
for importing existing records or creating them outside OpenTofu.

## Storage and recovery boundaries

The storage boot service waits for expected volumes, verifies ext4, refuses to
hide nonempty unmounted directories, mounts without formatting, and verifies
the mounted UUID. Docker requires successful verification, preventing startup
against an empty root-filesystem directory when a volume is absent.

Hosts, data volumes, PostgreSQL, and the optional backup bucket have
`prevent_destroy`. Some image, SSH key and cloud-init changes can require
replacement and fail planning rather than silently replacing a writer or
Scylla node. These guards do not prevent manual deletion or fence processes. The Git
service remains singleton-only; retained storage requires non-overlapping
replacement. Checkpoint volumes have one active owner. Scylla node identity
and data cannot be cloned for replacement.

The optional bucket is only a backup destination; it does not install backup
jobs. RF=3 and a PostgreSQL standby are not backups, and this single-region
topology does not provide regional failover. See the runbook for safe
replacement, rollout and restore procedures.

## References

- [DigitalOcean Terraform provider](https://registry.terraform.io/providers/digitalocean/digitalocean/latest/docs)
- [Spaces remote state configuration](https://docs.digitalocean.com/products/spaces/reference/terraform-backend/)
- [PostgreSQL engine and layout options](https://docs.digitalocean.com/products/databases/postgresql/reference/api/)
