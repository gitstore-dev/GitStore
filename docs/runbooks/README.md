# Operations and Recovery

Runbooks are **conditional procedures**, not a list of recurring chores.
Start with deployment configuration and health monitoring. Use a recovery
guide when its symptom appears, or an upgrade/rotation guide when planning
that change.

Controllers normally retry transient failures, reconnect watches, and relist
after an expired cursor automatically. A growing backlog during an outage
does not require manual queue clearing. Intervene when recovery stops making
progress, data is quarantined, or a documented compatibility change requires
action.

## Deployment and planned changes

| Need | Guide |
| --- | --- |
| Choose where to run GitStore | [Deployment options](../deployment-options.md) |
| Configure production providers and bootstrap the first administrator | [Production providers](../production-providers.md) |
| Deploy on Kubernetes | [Kubernetes with Helm](../kubernetes-helm.md) |
| Configure and use GitStore | [User guide](../user-guide.md) |
| Start API role-specific processes, verify probes or roll out role routing | [API runtime roles](api-runtime-roles.md) ([reference](../api-runtime-roles.md)) |
| Validate and provision the reference cloud deployment | [DigitalOcean provisioning](digitalocean-provisioning.md) ([reference](../digitalocean-provisioning.md)) |
| Upgrade versions, policies, clients, or schemas | [Upgrade compatibility](upgrades.md) |
| Rotate credential or signing material | [Secret material rotation](secret-material-rotation.md) |

Keep backups and retention appropriate to your deployment. Restarts do not
require discarding Git, datastore, or controller checkpoint storage. The Git
service supports exactly one active process: retain its storage and use
non-overlapping replacement, not concurrent Git replicas.

## Diagnose an incident

| Symptom | Guide |
| --- | --- |
| Controller lag, expired replay cursor, or quarantined work | [Controller recovery](controller-recovery.md) |
| Watch disconnects, status conflicts, or journal readiness | [Watch and status diagnostics](controller-watch-status.md) |
| Controller token exchange or credential failures | [Controller authentication](controller-auth.md) ([reference](../controller-authentication.md)) |
| Scylla ProductVariant read/readiness refusal, growing repair backlog or inconsistent projections | [Projection recovery, audit and repair](scylla-projection-repair.md) |
| Translation activation refusal or retained proof requiring maintenance | [Translation safety and recovery](translations.md) |
| Namespace admission rejection or termination blocked | [Namespace admission](namespace-admission.md) |
| Product or Category deletion not completing | [Catalog lifecycle](catalog-lifecycle.md) ([reference](../catalog-lifecycle.md)) |

Repair and requeue procedures are exception handling. Diagnose the cause first;
do not routinely rewrite projections, delete checkpoints, remove finalizers,
or reset persistent data.

## Development and contributor support

Local-stack troubleshooting, release work, and production-readiness testing
are development and contributor procedures, not runtime operations:

- [Local Docker Compose troubleshooting](../development/docker-troubleshooting.md)
- [Release process](../development/release-process.md)
- [Production-readiness testing](../development/production-readiness-testing.md)
- [Capacity profiles and benchmark observations](../../tests/capacity/README.md)
