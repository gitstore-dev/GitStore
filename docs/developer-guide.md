# GitStore Developer Guide

Admin uses `/admin/graphql` on port 4000 and Storefront uses
`/storefront/graphql` on port 4001. Configure `api.admin_port` and
`api.storefront_port`; generic `api.port` is rejected. Health/readiness stay at
the Admin root. The old `/graphql` and `/playground` paths are removed.
`make generate TARGET=all` generates both explicit gqlgen configurations;
aggregate checks verify deterministic output for both schemas.

Playgrounds live at `/admin/playground` and `/storefront/playground`. Switching
requires an explicit peer URL, closes subscriptions and clears headers; editor
sessions are separate. Configure endpoint CORS for cross-origin use. Storefront
currently returns a fixed unavailable response until publication/target support
exists. See [configuration](configuration.md) for policies and resource bounds.

**Audience**: Contributors, operators, and integration engineers
**Prerequisites**: Docker, Git, Go 1.27.2, Rust 1.99.1, Make, curl, jq

Use Go 1.27.2 for the workspace and standalone modules. Rustup selects
Rust 1.99.1 from the root `rust-toolchain.toml`, using the minimal profile
with Clippy and rustfmt. The Cargo manifest declares the same minimum Rust
version. CI and container builders use these compiler versions; when updating
them, keep the workspace, module manifests, Rust toolchain file, Dockerfiles
and CI setup steps aligned.

`make lint` uses the formatter bundled with each selected Go toolchain,
even when an older `gofmt` remains on `PATH`, and fails if formatting fails.

This guide keeps implementation detail out of the user guide. It covers service topology, local development, datastore backends, hook/admission flow, controller-manager runtime, generated schema/proto workflow, and module responsibilities.

Contributor procedures: [Make command reference](development/make-reference.md),
[production-readiness testing](development/production-readiness-testing.md)
and [release process](development/release-process.md). Deployment procedures and
exceptional recovery are indexed separately in [Operations and Recovery](runbooks/README.md).

## Current Topology

```mermaid
graph TD
    GitClient["Git client\nCLI / agent"]
    GraphQLClient["GraphQL clients\nstorefront / admin / scripts"]
    Controller["gitstore-controller-manager\nport 5001"]

    API["gitstore-api\nAdmin GraphQL: 4000\nStorefront GraphQL: 4001\nGit Smart HTTP: 9000 (host)\nCatalogService gRPC: 6000"]
    GitService["gitstore-git-service\nGitService gRPC: 50051"]
    Datastore["Datastore\nmemdb or ScyllaDB"]
    Repos["Bare repositories\nlocal filesystem"]

    GitClient -->|"Git Smart HTTP"| API
    GraphQLClient -->|"GraphQL"| API
    Controller -->|"GraphQL reconcile/status traffic"| API

    API -->|"GitService gRPC"| GitService
    GitService -->|"CatalogService gRPC\nValidateResources / AdmitResources"| API
    API --> Datastore
    GitService --> Repos
```

## Ports

| Service                       |    Port | Purpose                                                |
|-------------------------------|--------:|--------------------------------------------------------|
| `gitstore-api`                |  `4000` | GraphQL, Playground, `/health`, `/ready`, login helper |
| `gitstore-api`                |  `4001` | Storefront boundary; Compose host port is `4100`       |
| `gitstore-api`                |  `9000` | Git Smart HTTP front door (host port)                  |
| `gitstore-api`                |  `6000` | CatalogService gRPC called by the Git service          |
| `gitstore-git-service`        | `50051` | GitService gRPC storage and transport                  |
| `gitstore-controller-manager` |  `5001` | `/health`, `/metrics`, poison-item API                 |

## Production Design Constraints

`gitstore-api`, `gitstore-controller-manager`, and
`gitstore-git-service` are the three core services. Features affecting them
must define behavior for their actual service topology. API/controller changes
must test changed concurrent-replica, migration, replay and recovery risks
and document compatibility, naming any unverified paths. Full deployed
rolling-upgrade, capacity and soak qualification is separate from ordinary
alpha PR readiness; deferred evidence does not establish production support.
Git is stateful and singleton-only; repository sharding and
placement-aware routing are not implemented. Keep one active Git process,
retain repository storage and use non-overlapping replacement. Do not turn
generic replica requirements into multi-Git or Git HA scope.

Production paths must also define:

- pluggable authentication and authorization for human, service, and agent identities;
- namespace and repository isolation at the owning service boundary;
- bounded queries, queues, workers, retries, timeouts, and payloads;
- capacity at a minimum catalogue size of 5,000,000 products;
- sustained Git push load and downstream backpressure behavior;
- repeatable replica, failover, load, soak, and recovery validation.

Future controllers must distinguish conditional-write safety from work
coordination and external side-effect fencing. General controller leases and
external side-effect fencing are proposed, not implemented. CDC materializer
leases do not provide controller fencing.

Repository-wide capacity and fault tooling is exposed through the root
Makefile. Use `make capacity TARGET=<target> PROFILE=<scenario>
MODE=<diagnostic|alpha|production>` for offered-load and threshold
evidence, and `make chaos CHAOS_PROFILE=<profile>
CHAOS_TARGET=<gitstore-container> CHAOS_CONFIRM=1` for bounded container fault
injection. See [Production readiness testing](development/production-readiness-testing.md)
for profile authoring, correctness-verifier, evidence, and safety requirements.

## Reference identity integration

AuthN, UserDir and AuthZ are independent selections. The optional
`compose.oidc.yml` stack pins Kratos, Hydra and the self-service UI; use
`oidc` for human AuthN, Kratos for UserDir and the configured AuthZ policy
for permissions. Keep native Admin endpoints private and supply runtime
credentials outside committed configuration. Kratos replicas must share the
same PostgreSQL identity store; do not provision an identity database per API.
Reference schema and hook configuration lives under `config/oidc/kratos/`.

The local `simple` AuthN and UserDir providers below are development fixtures;
their runtime authentication-method and diagnostic identifier is
`static-users`. Avoid the `simple` AuthN/UserDir providers in production,
including static/OIDC/Kratos mixes. `none` is not a supported UserDir
configuration value.
ServiceAccount credentials and enablement remain GitStore-owned.

Each API's workload mirror consumer starts at the current internal journal
boundary with bounded retries and buffering. Loss, overflow or restart can
leave missing, stale or orphaned directory mirrors and incomplete unified actor
lists indefinitely; no automatic replay or repair is shipped. Native
ServiceAccount reads remain source-backed. See
[identity configuration](configuration.md#authorization-and-user-directory)
and [workload mirror behavior](authorization.md#identity-provider-boundaries).

## Local Development

Start the Docker stack:

```bash
make compose DETACH=1
make ps
```

This starts all three core services through the `local` Compose profile using
the shared, read-only `config/config.toml` and `config/policy.yaml` fixtures. No
service `.env` file is required. The local login is `admin` / `admin123`.
Choose an alternate shared file with
`make compose CONFIG_FILE=./config/config.stage.toml`; the selected host path
is mounted at the same container path for every service.

Run all three native services together in the foreground with shutdown trapping:

```bash
make dev
```

Startup prepares the API issuer key and the controller's signing record offline,
and publishes only the controller's public key to the API. It preserves existing
credentials and stops on conflicts. The local ServiceAccount has a fixed
identity; no administrator login or enrollment is needed.

After credentials have been prepared, `make git`, `make api`, and
`make controller` can also run the services in separate terminals.

Bootstrap local control-plane resources through GraphQL:

```bash
make bootstrap TARGET=all ADMIN_PASSWORD=<admin-password>
```

Useful variables:

| Variable          | Default                         | Purpose                                     |
|-------------------|---------------------------------|---------------------------------------------|
| `API_URL`         | `http://localhost:4000/admin/graphql` | Bootstrap GraphQL endpoint                  |
| `API_HEALTH_URL`  | Admin-root `/health` derived from `API_URL` | Native startup health probe; override for separate operational routing |
| `ADMIN_USERNAME`  | `admin`                         | Login username                              |
| `ADMIN_PASSWORD`  | unset                           | Login password for bootstrap token creation |
| `BOOTSTRAP_TOKEN` | unset                           | Reuse an existing bearer token              |
| `NAMESPACE`       | `gitstore-test`                 | Namespace to create                         |
| `REPOSITORY`      | `catalog`                       | Repository to create                        |
| `DEFAULT_BRANCH`  | `main`                          | Repository default branch                   |
| `CONFIG_FILE`     | `./config/config.toml`          | Shared local Compose configuration          |

### Controller credentials and enrollment

The local configuration uses the controller identity and public key in
`config/users.yaml`. `make dev` prepares
`.gitstore/secrets/controller-manager/privateKey`,
`.gitstore/secrets/controller-manager.json`, and
`.gitstore/public-keys/controller.pem`. The private PEM and record stay with
the controller; only the public key is read by the API. The API issuer key is
separate. Existing keys and matching records are reused; conflicting credentials
stop startup without replacement. The API rejects configured ServiceAccount
keys matching any issuer key, including keys retained for verification during
rotation, and rejects assertions using an enrolled issuer key. `make controller`
requires the existing record and uses the configured local opaque ServiceAccount ID.
Remove the controller entry and reload the API before explicitly deleting the
old account; deletion is rejected while its entry is loaded. Then configure a
fresh UID and key and restart the API and controller. Additions and key changes
require an API restart; removal alone can be reloaded. Restarting memdb loses
its in-memory data; use persistent Scylla when that data must survive.
Deletion revokes the old identity; always use a fresh UID. Scylla retains
deleted UID reservations, while memdb retains them only until restart.
Removed or mismatched configured identities cannot authenticate. UIDs deleted
before permanent reservations were introduced cannot be detected retrospectively.

For example, send this mutation to the admin GraphQL endpoint with an
administrator token after removing the entry from `config/users.yaml` and
confirming the API reload:

```graphql
mutation {
  deleteServiceAccount(input: {metadata: {name: "gitstore-controller-manager"}}) {
    serviceAccount { id }
  }
}
```

The PEM and JSON record are private files (mode `0600`); never commit them or
mount the controller record into the API/Git service. Follow the
[controller authentication runbook](runbooks/controller-auth.md#rotate-or-revoke-credentials)
for the complete replacement procedure and separately enrolled key rotation.

For a separately enrolled ServiceAccount, prepare a signing record with
`make secret TARGET=signing-key`, then run `make enroll-controller-serviceaccount`
against the API and start `make controller CONTROLLER_SERVICEACCOUNT_UID=`.
The empty override selects the enrolled identity file instead of the local
fixture ID. Enrollment uses `API_URL` (default `http://localhost:4000/admin/graphql`) and
`DEV_ADMIN_USERNAME` / `DEV_ADMIN_PASSWORD` (local fixtures: `admin` / `admin123`).
Use these fixture credentials only with local development APIs, never deployed
environments. Enrollment re-enrolls the selected key ID with
`--replace-existing-key`; it does not grant RBAC permissions. The shipped policy
already binds the cluster-scoped `gitstore-controller-manager` account. No
ServiceAccount namespace is accepted.

Use the same `CONTROLLER_SECRET_DIR` (absolute path), `CONTROLLER_SECRET_NAME`,
`CONTROLLER_SECRET_KEY`, and `CONTROLLER_SERVICEACCOUNT_KEY_ID` overrides across
preparation, enrollment and startup.
`CONTROLLER_SERVICEACCOUNT_NAME` selects the account, while
`CONTROLLER_SERVICEACCOUNT_IDENTITY_FILE` can override the UID file destination.
Changing the account name also requires matching policy bindings.

For a custom signing-key destination, Make writes `<DESTINATION_PATH>.json` by
default. Override `RECORD_OUTPUT_PATH` explicitly when the record must match a
configured `key_ref.name`; relative paths resolve from the repository root:

```bash
make secret TARGET=signing-key \
  DESTINATION_PATH=/run/controller-secrets/gitstore-controller-manager-signing-key \
  RECORD_OUTPUT_PATH=/run/controller-secrets/gitstore-controller-manager-signing-key.json \
  CONTROLLER_SERVICEACCOUNT_KEY_ID=controller-key
```

These output-path overrides apply to generation only; they do not reconfigure
enrollment or controller startup. For a separate API issuer PEM without a
controller record, use `RECORD_OUTPUT_PATH=` explicitly. Never reuse the
controller private key as the API issuer key.

`make compose` prepares credentials offline in dedicated volumes, separate
from native files. No local enrollment job or identity overlay is used.

### Private profiling

The API and controller expose opt-in `pprof` listeners for local diagnostics.
They are disabled by default; do not enable them in production. Set
`api.profiling.uri` or `controller.profiling.uri` to a plain HTTP URI with an
explicit loopback IP and nonzero port, using a separate port for each process.
Hostnames, wildcard addresses, credentials, paths, query strings, and fragments
are rejected.

An enabled listener requires a separate token of 32–256 printable, non-space
ASCII bytes. Provide it through `GITSTORE_API__PROFILING__TOKEN` or
`GITSTORE_CONTROLLER__PROFILING__TOKEN`; configure the corresponding URI with
`GITSTORE_API__PROFILING__URI` or
`GITSTORE_CONTROLLER__PROFILING__URI`. Requests require exactly one
`Authorization: Bearer <token>` header. The listener is not encrypted, so keep
it on loopback and capture from inside the service's network namespace.

Available GET routes include CPU profiles at
`/debug/pprof/profile?seconds=1..60`, traces at
`/debug/pprof/trace?seconds=1..5`, and binary heap, allocs, block, mutex, and
goroutine profiles under `/debug/pprof/`. For example, with the API URI and
token set in the environment:

```sh
umask 077
printf 'Authorization: Bearer %s\n' "$GITSTORE_API__PROFILING__TOKEN" |
  curl --fail --max-time 65 --header @- \
    --output cpu.pprof \
    "$GITSTORE_API__PROFILING__URI/debug/pprof/profile?seconds=30"
```

Profiles may contain runtime data. Keep them private, do not upload them to
telemetry backends, and delete them after diagnosis. Disable profiling and
restart the process when finished.

## Datastore Backends

Migration restart can recover an interrupted simple `ALTER TABLE ... ADD` only
under the normal migration lock with a matching embedded checksum and exact
existing column type/kind. Completed migration history and resource data are
preserved. Incompatible columns or history fail closed; never edit applied
migrations or the ledger to bypass them. Read-only schema validation does not
perform recovery.

`gitstore-api` owns the application datastore abstraction.

| Backend  | Use                         | Notes                                      |
|----------|-----------------------------|--------------------------------------------|
| `memdb`  | Development and fast tests  | In-memory only; no persistence             |
| `scylla` | Production-oriented backend | Uses ScyllaDB 5.x+ and embedded migrations |

### Scylla address translation

Contact points bootstrap Scylla discovery. When a node advertises an address
or CQL port the API cannot reach, map each affected node separately:

```toml
[api.datastore.scylla]
hosts = ["127.0.0.1:19042", "127.0.0.1:29042"]
address_translations = ["172.20.0.2=127.0.0.1:19042", "172.20.0.3=127.0.0.1:29042"]
disable_shard_aware_port = true
```

Use brackets around IPv6 destinations, such as `[::1]:19042`. Disable
shard-aware ports if they are not exposed to the client. With TLS enabled,
the server certificate's IP subject alternative name (SAN) must match the
translated IP that the driver dials, not the address the node advertises.
For `gitctl migrate` and `gitctl scylla-projection-audit` or
`scylla-projection-repair`, use the same settings via environment variables
or `--hosts`, `--address-translations` and `--disable-shard-aware-port`.

### Local datastore profiles

The local development profile uses memdb, rbac-local authorization, `simple`
authentication and user directory (reported as `static-users` in runtime
diagnostics), and an optional development notification sink
such as MailSlurper. These and other documented development-only providers have
no distributed-state, replica failover or rolling-upgrade guarantee and do not
need implementations of those capabilities. Ordinary correctness,
authentication, authorization, isolation and bounded-work checks still apply.
Multiple in-process handlers sharing memdb can test application races and
request isolation; that fixture does not make independent memdb processes share
state. Production-capable paths retain their own requirements.

Start Scylla services only:

```bash
make scylla DETACH=1
```

`make scylla` uses the CI-friendly single-node overlay from
`compose.scylla.yml` (`--smp=1`, replication factor 1). For local
multi-node validation, start the three-node overlay instead:

```bash
make scylla PROFILE=cluster DETACH=1
```

The cluster overlay uses `compose.scylla.cluster.yml`, creates three Scylla
nodes, and initializes the `gitstore` keyspace with replication factor 3.
Override `SCYLLA_CLUSTER_SMP` to change the CPU shard count per Scylla node,
for example `SCYLLA_CLUSTER_SMP=2 make scylla PROFILE=cluster DETACH=1`.
The default is `1`, with
`SCYLLA_CLUSTER_MAX_NETWORKING_IO_CONTROL_BLOCKS=2048`, so the three-node
topology starts reliably on Docker Desktop without requiring host AIO tuning.

Start the full stack with the default in-memory datastore:

```bash
make compose DETACH=1
```

Start the full stack with single-node Scylla:

```bash
make compose DATASTORE=scylla DETACH=1
```

To run the full stack against the three-node local cluster:

```bash
make compose DATASTORE=scylla PROFILE=cluster DETACH=1
```

Lifecycle helpers (`make ps`, `make logs`, `make stop`, and `make down`) load
both Scylla overlays so they can see services started by either profile.
`SERVICE=scylla` is treated as a convenience alias for all Scylla variants
(`scylla`, `scylla-1`, `scylla-2`, `scylla-3`, and `scylla-init`):

```bash
make logs SERVICE=scylla
make stop SERVICE=scylla
make down
```

Run Scylla-backed API datastore tests after Scylla is reachable:

```bash
make test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_ADDR=127.0.0.1:9042
```

The tagged packages run sequentially because their isolated keyspaces still
share the same Scylla instance. This prevents one package's schema creation and
snapshotting teardown from competing with the other's deadline-sensitive LWT
tests on the single-shard fixture. Concurrent writers inside each test remain
concurrent; assertions and deadlines are unchanged.

By default (`SCYLLA_TEST_TIER=fast`) the run skips the slow native-projection
suites and stops at the first failure. Run them with
`make test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_TIER=full`.

### ProductVariant Admin authoring

`createProductVariant` writes to the namespace's implicit system repository;
`updateProductVariant` uses the admitted repository and path. Both use the
normal Git validation and committed-admission path, with separate create/update
authorization. Omitted SKU and Markdown body preserve their existing values
on update. An explicit null body clears it; an assigned SKU cannot be removed
or replaced.

`deleteProductVariant` accepts only an opaque Variant ID and returns the current
envelope with `TERMINATION_STARTED` or `ALREADY_TERMINATING`. It removes the
manifest conditionally at the current Git tip, verifies the exact admitted UID
and provenance, and starts foreground termination without releasing owners,
claims or finalizers. A committed removal whose admission failed can be retried
without another Git deletion. The returned metadata, current reads and watches
include the deletion timestamp so controllers can observe the cleanup workflow.

These mutations currently require the memdb development lifecycle provider.
Scylla authoring remains unavailable until its public guarded lifecycle adapter
is activated; unsupported providers fail before any Git write. Instrumentation
does not turn an absent underlying capability into support. The schema exposes
no repository/path selectors or caller-controlled lifecycle metadata.

### Native Product and Variant coordination

Product status updates encountering a native Variant relation head serialize
with child operations and preserve blocking ownership. Internal authored
Product publication, visible termination and terminating finalizer cleanup use
the same durable coordination, but are not enabled through ordinary Product
writes. Those writes continue to fail closed rather than bypass the native
head; passing private storage tests does not enable the public lifecycle.

Private authored publication preserves status, lifecycle and domain membership.
Spec/body changes advance Generation; metadata/path-only changes preserve it.
Both current and proposed specs must satisfy the shared keyed-option codec
before acquiring relation ownership. Source publication checks both specs
again, so retained intents and captured callbacks cannot bypass that boundary.
Legacy or malformed options require explicit retained-state conversion rather
than silent normalization. A refused uncommitted intent retains authority until
guarded recovery revokes its source permission and restores a stable head over
the unchanged parent; it does not publish the proposal or discard child blockers.
Recovery retains committed content, fences unpublished writes before releasing
ownership, and leaves uncertain authority blocked. Source-only publication
invalidates Translation target coverage rather than certifying target material.
Private termination retains child blockers and pre-existing finalizers; cleanup
cannot revive the Product or change its deletion timestamp. Source-only parent
digests use the database's millisecond timestamp precision.

Private Product source retirement additionally requires a terminating Product
without finalizers and a covered zero-blocker native head. It rechecks positive
legacy blockers before publishing retirement, but this does not certify legacy
coverage or replace caller-held domain and external-dependent qualification.
Recovery proves retirement from retained source authority, makes UID retirement
durable before releasing the head, or revokes an unpublished write before
aborting. Missing/corrupt authority remains blocked. Source evidence and routing
remain retained for subsequent guarded cleanup; public final removal and full
projection/domain/material orchestration are not enabled by these primitives.

Private Variant mutation reservation checks the actual source's lifecycle
state through the shared transition machine. UPDATE and ATTACH cannot reserve
a terminating source; REMOVE requires a terminating source. STATUS selects
reconciliation or cleanup according to that state. This check establishes
state legality only, not authorization, fresh dependencies or cleanup evidence
for publication. Metadata-only intent validation uses the pure wire encoder,
not a synthetic source. Native token CAS and matching-token acknowledgements
pin the captured deletion timestamp, including its absence, so late lifecycle
drift holds without rewriting source or Namespace ownership.

Variant lifecycle status acknowledgements require the proposed observed
Generation as well as the exact opaque ID and namespace/name. A response for
an older or newer authored generation retains controller work for retry.
Each controller retains its own disk-backed retry deadline through checkpoint
reopening and pricing-sweep rediscovery until a qualified acknowledgement.
Pricing-only requests that omit observed Generation remain supported; status
no-op and changed-resource-version acknowledgements are both valid.
Variant parent observations compare an established opaque Product ID before
interpreting the current same-name Product's lifecycle. A replacement is
reported as `ProductReplaced`, even when that replacement is terminating;
its state is not evidence that the original bound Product is terminating.
Resolution and readiness remain negative without changing the authored
reference or established binding.

Private native Variant authored publication can compose first-SKU assignment
and complete-combination changes with the existing Translation source clock.
Exact claim ownership and discovery evidence are checked before acquiring the
grant and again before publication, with the existing Product-head checks for
bound work. Shared publication evaluates the SKU transition against qualified
claim evidence: omitting a claim declaration cannot make first assignment an
ordinary update. The atomic memdb adapter qualifies availability in its
exclusive publication transaction and binds that evidence to the same source
and operation without rewriting the saved intent. No-SKU updates and unchanged
assigned values remain supported without acquiring a new claim.
Combination changes also requalify current parent options, canonical
bytes and any prior assignment; source publication retains old claims until
settlement. Headless unresolved SKU settlement retains a committed claim only
after proving its exact ownership, or closes the unpublished source token before
releasing only its own claim. Replacement owners survive compensation; uncertain
committed claim evidence retains the pending source intent. Source-only grants
invalidate target coverage. Complete domain/target qualification, public
lifecycle activation and automatic recovery scheduling remain separate
prerequisites.

Private Variant attachment also uses this clock path for complete combinations,
unresolved selections and no-option parents. It derives current parent facts
from durable head ownership, rechecks applicable claims before publication and
preserves authored content, Generation and foreign metadata. Binding alone does
not advertise readiness. Clock recovery retains the pending relation; checked
settlement accounts for the blocker only after proving the actual source outcome.
The source attachment CAS pins the complete authored preimage and finalizers,
as well as its existing token, owner and status cells. A changed captured row,
including a change after the proof reads, cannot publish a stale binding.

Private Variant visible termination uses the same source clock for bound and
unattached resources. Source and applicable head qualification run before the
grant and again before publication. Recovery fences captured writes but retains
the source/relation intent for checked settlement, preserving assigned claims,
existing finalizers and child blocker ownership. Already-terminating no-ops do
not acquire another grant. This does not enable public final removal or cleanup.

Private native Variant status publication also supports current-parent evidence.
It requires the exact owned relation, serving coverage, current parent/options,
durable assignment and applicable combination/SKU claims. Ready additionally
requires the existing API-owned pricing result. New evidence names the exact
settled head epoch rather than its transient pending epoch. Qualification repeats
inside the source-clock callback and during committed settlement; changed authority
retains coordination. Recovery can resume after source closure, and repeating
an unchanged patch within the owned operation does not acquire another grant.
Before a new reservation, private stable-head preflight can also acknowledge an
unchanged, still-current parent status without changing source versions, head
epochs or Translation coverage. It uses the existing merger, fresh parent,
assignment, domain and UID snapshots, plus assigned SKU ownership; reverse
verification rejects evidence changed during the read. After fresh qualification,
an unchanged status retains its canonical, positive issuance token when it is
no greater than the current head epoch. Settled sibling operations therefore do
not force repeated status publication. Changed parent versions/options, invalid
assignment/claim evidence, stale generations and malformed or future tokens
cannot establish current stored evidence. Changed patches still need guarded
publication, and exact head changes during a captured read still invalidate it.
Shared parent-status qualification also requires supported ProductVariant and
Product Kind/API-version headers. Empty or unsupported headers withhold
qualification even when identity, version and prior evidence still match.
Fresh qualification, cached matching and status merge also validate the
Product owner's API version, authored parent name and blocking flag, using the
same binding validator as native source publication. A matching owner UID alone
cannot qualify malformed blocking ownership.
Captured qualification also binds the Variant's birth timestamp and Namespace
UID. Changed Product binding or authored parent name, newly requested deletion
and source header drift invalidate cached evidence and status merge, even when
the resource version is unchanged. Valid reserved status publication remains
supported without treating its token as a parent-evidence lease. Memdb
point/page reads enforce the same boundary before reporting parent termination,
leaving unsupported stored data unchanged.
This proof is not a write lease. The public status facade must wire this preflight
before reservation; domain/target
orchestration and automatic recovery scheduling remain separate prerequisites.

Native response-only current-parent proof uses current Namespace metadata for
API-owned Variants; it does not require or fabricate a Repository. A
Repository-owned Variant additionally qualifies its exact Repository. Both
paths retain Namespace version, status, deletion and commit checks and reverse
snapshot verification. Deleting, malformed, uncommitted or changing domain
evidence withholds qualification without rewriting persisted status.

Private Variant source retirement reuses source-only clock arbitration without
enabling complete Translation target retirement. Termination, allowed finalizers
and exact source permission are required; bound work also rechecks its owned
removal reservation before the grant and in the callback. Publication retains
authority and UID routing while closing source discovery. Checked bound
settlement proves that retained outcome before removing its blocker; aborted
work keeps the blocker. Name/SKU claims remain held. Neither clock recovery nor
this source-only operation certifies permanent UID retirement or target cleanup.

Private child cleanup can reserve an already-terminating Product head for
unresolved status, visible child termination or retained source retirement.
The reservation captures that phase durably; checked commit and abort restore
termination rather than reviving the Product. Conditional head writes enforce
the same boundary during recovery. Status/termination retain the child blocker;
only proved retirement removes it. Authored edits, attachments and positive
current-parent status remain forbidden under a terminating head. This remains
a private prerequisite, not public cleanup activation.

Private Variant source permission can also be closed before a mutation starts.
The storage contract freezes exact source identity, Namespace UID, birth,
ResourceVersion and the prior token, with a fresh revocation nonce. Conditional
closure changes only private coordination; retrying the same known nonce is a
no-op. Captured reservation and closure cannot both win. Identity/version/token
drift and pending operations refuse this path rather than discarding accepted
work. The caller must retain proved upstream ownership and complete all other
required cleanup before releasing that owner. This source-only capability does
not implement durable domain ownership, public lifecycle activation or automatic
recovery scheduling.

Private native Namespace preparation now persists a bounded, versioned owner
record in the existing catalog fence. It freezes the existing Variant source
permission and distinct reservation/revocation nonces. A fresh actor can resume
that preparation or atomically claim recovery, close the captured source
permission and release only the exact Namespace owner. An atomic handoff to
coordination must precede every downstream grant; handoff and preparation
recovery cannot both win. Coordinating owners remain held until complete
downstream cleanup is implemented. Unknown owner formats or changed source
authority also remain held. Closed preparation retains its exact owner identity
until a later legitimate reservation supersedes it.

Bounded private source reservation requires that exact coordinating owner and
its frozen before-token, then uses the persisted reservation nonce. A revoked
token cannot be adopted on retry. Lost-CAS and fresh-actor retries acknowledge
only the same source intent and reservation nonce; identical intent with a
different nonce conflicts. Reservation preserves the visible resource envelope
and retains Namespace ownership. It neither acquires downstream guards nor
authorizes publication or cleanup.

Generic projection repair excludes Namespace fences with any owner record,
including unknown record formats. Its legacy completion CAS additionally
requires null ownership, so a matching epoch/pending repair plan cannot clear
live lifecycle authority. Owned operations require their own recovery protocol;
omission from generic repair does not certify that an operation is complete.

Private native Namespace discovery reads the existing catalog fence table in
64 disjoint Murmur3 token ranges, after checking the actual partitioner.
Each turn reads at most 250 scalar rows with explicit single-page driver
continuation bound to its keyspace and shard. Idle, held and malformed scalar
metadata remain discoverable without enumerating Namespace resources or loading
owner/source blobs. A separate serialized read verifies persisted ownership,
including retained closed operations. Discovery is not absence proof or release
permission; concurrent changes require recurring traversal, and recovery
scheduling and coordinating-owner cleanup remain unfinished.

Private native recovery can now process one of those pages under a five-second
cooperative bound. It rereads serialized ownership and recovers only the same
epoch and Namespace scope in preparation/recovery phase. Closed or idle rows
need no cleanup; coordinating, malformed and changed-authority rows remain
held with bounded per-row diagnostics while independent preparations progress.
Transport failure or cancellation returns no saveable continuation; retry
uses retained owner identity. Successful page progress is not recovery
certification, and held rows require recurring traversal. This capability does
not start a scheduler or activate the public lifecycle.

Private unstarted Product-head permission closure uses the frozen head image
and existing same-row CAS to advance its epoch by one. It preserves blocking
count, stable/terminating phase, parent ResourceVersion and coverage metadata.
A paused grant from the old image cannot win after closure; an already-started
or changed head is not cleared. Fresh-actor retry recognizes only that exact
revoked image, not later authority. The upstream owner must freeze the image
before every grant and retain ownership until all required downstream cleanup
is proved. This is permission fencing, not coordinating-owner recovery or
permission to adopt a newly read head.

Private native Namespace preparation can now persist that frozen Product-head
image before handoff, after verifying the source and its current named Product.
Head-bearing owner records use a distinct format version; existing source-only
records remain valid, while unknown versions or nested fields stay held.
Persistence and stale handoff cannot both win. A known retry retains its saved
head even after drift and cannot replace it with a newer image.

The coordinating head grant uses only the saved epoch and source identity.
Source reservation additionally requires the exact owned head intent; bound
retries recognize only the Namespace owner's persisted source nonce. Captured
grants cannot survive head-permission revocation or adopt current authority.
Preparation recovery preserves a head that was never granted. These private
adapters do not implement complete coordinating cleanup or public activation;
coordinated alpha activation must exclude older development binaries that
cannot preserve the head-bearing owner format.

Private native unstarted SKU permission closure retains an exact UID/birth/
operation/token row in the existing claim table, using a reserved versioned
operation marker. It arbitrates with absent-slot conditional insertion; a
started or foreign claim is not cleared. Exact fresh-actor retries recognize
the closure, while ordinary release preserves it so a delayed insert cannot
resurrect. Closed rows remain discoverable but cannot qualify source lookup,
initial publication or SKU publication. Unknown markers and invalid discovery
metadata remain held. The private attempt is bounded to five seconds.

The upstream owner must persist the descriptor before any grant and remain held
until complete downstream cleanup. The closure primitive neither persists that
claim manifest nor closes started claims or permits reuse of a retained slot.
Coordinating recovery and public activation remain unfinished. No migration or
public API is added; incompatible development binaries must be excluded before
activating writers that create these markers.

Private unstarted combination permission closure reuses the same retained
operation markers in the existing combination table. It freezes the exact
Namespace, Product, canonical selection, Variant birth, operation and source
token, arbitrating with an absent-slot grant within five seconds. Exact retries
and release acknowledgements retain the negative row. Bounded inventory exposes
it, but positive claim reads, source attachment and status qualification cannot
use it as assigned ownership; unknown marker versions require repair.
Ordinary reservations cannot author owned or closed markers. Qualified release
conditionally converts a live owned combination into an exact closure receipt,
pinning its raw operation encoding, UID/birth, source token, canonical bytes and
discovery bucket. Retirement and superseded-assignment recovery acknowledge the
receipt after rechecking their source/head proof, including after a lost
acknowledgement; it cannot recreate positive ownership.
The unstarted primitive does not close started combinations, reuse retained
slots or persist combination grants in Namespace owners. Complete combination
domain/root settlement and public activation remain disabled. No migration
is added.

Private Namespace preparation can freeze a complete attachment's exact
combination descriptor after verifying the unchanged unbound source, explicit
non-assignment, current keyed parent options and saved Product-head image.
An absent slot or the exact retained closed before-image is saved; live claims
are not adopted.
Retries retain the saved descriptor, and persistence and stale handoff cannot
both win. Mutation permission must declare that exact combination key.
Combination-bearing owner records use a strict versioned format while earlier
records remain readable. Preparing recovery revokes source permission, retains
the exact unstarted combination closure and only then releases Namespace
ownership, preserving a never-granted Product head. Started, foreign or malformed
claims retain ownership. Freezing alone does not acquire a combination grant or
enable complete coordinating attachment recovery; target grant additionally requires
exact live owned claim evidence.
Retained-slot preparation recovery conditionally replaces only its saved closed
before-image with the current permission's closure. Exact retry recognizes that
new closure without adopting changed or missing authority. Interruption and lost
acknowledgements retain Namespace ownership until the same transition resumes;
old recovery actors cannot rewrite the newer receipt. Repeated preparation does
not require claim deletion or operator repair.

Private coordinating combination acquisition consumes the saved permission
only under exact Namespace ownership, unchanged unbound source identity/version,
pending mutation/source nonce and the actual bound attachment head. Current
keyed parent options must still resolve to the saved complete combination.
Acquisition inserts an owned marker or conditionally replaces only the frozen
closed before-image, updating ownership and discovery together. Matching
unmarked legacy rows are not adopted. Acquisition does not publish the source.

After exact source revocation, private combination closure retains the saved
negative permission, whether acquisition never started or already completed.
It preserves changed or foreign authority and requires owned markers for started
claims. Fresh actors retry the same closure after interruption or a lost
acknowledgement; concurrent closure converges without deleting its receipt.
An already-prepared grant may still write after source revocation alone, but
cannot reopen the closed slot. Acquisition and claim closure alone do not
authorize committed attachment completion or Namespace release.

Aborted attachment head settlement additionally requires the exact closed
combination receipt and an unchanged unbound, explicitly unassigned source.
An absent, live, legacy or changed claim cannot authorize parent release.
Already-stable head acknowledgement rechecks that receipt, and fresh-actor
retries do not advance the settled epoch again. Explicit head settlement still
does not release Namespace ownership or certify complete attachment recovery.

A complete frozen combination attachment manifest also supports coordinating
recovery. Abort revokes source permission, closes the exact claim,
then closes target, discovery and source-clock permissions before settling the
parent and releasing the Namespace. Unstarted and retained-slot attempts use
the same saved authority; interrupted or acknowledgement-lost cleanup resumes
without deleting negative receipts. Captured head, source, claim, clock, target
and pending writes remain fenced after release. Foreign claims and unqualified
source versions retain ownership. Manifests lacking the complete guard set
remain held.

Committed combination recovery verifies the saved source generation, accepted
content/binding, explicit assigned hash, current keyed parent options and exact
live owned combination identity/birth/operation/nonce/canonical bytes.
Missing, closed, foreign or unmarked legacy claims cannot authorize source or
target completion. Qualified recovery preserves live claim ownership while
completing source/target receipts, settling the parent blocker exactly once and
repairing discovery, dependent and Repository membership entries. Retained-slot
grants use the same proof; old closure actors cannot overwrite them. Automatic
and fresh-actor recovery recheck claim evidence even after parent settlement.
After qualified attachment publication, recovery retains the exact closed
target-pending record before retiring its discovery placement. Delayed pending
preparation and captured discovery publication cannot reopen those permissions.
Interrupted closure resumes on another actor, and independent Namespace discovery
continues recovering the held operation after target discovery retirement.
Committed attachments can release their Namespace owner only after the separate
live-domain proof below; these closure receipts alone are insufficient.
Public activation remains blocked.

Private Namespace-owned dependent publication and retirement share a retained
Namespace-epoch fence with the edge mutation in one partition-local conditional
batch. Delayed positive or negative writers cannot overwrite newer membership,
including an unstarted grant after retirement. Empty-kind markers are excluded
from dependent lists and blocker checks; kind-prefixed marker identities avoid
colliding with same-UID Translation evidence. Malformed or conflicting same-epoch
outcomes remain held. Legacy Variant dependent upserts and deletes atomically
require absent native fence cells, so an already-prepared writer cannot reopen
a closed edge or delete newer membership. This also covers nonblocking edges
and explicit owner-repository scope; unowned legacy edges and unrelated Kinds
retain their existing behavior.
Committed attachments also republish retained non-Product owner references
through this fenced writer, preserving blocking flags and cross-repository
scope. Each turn processes at most one bounded owner page. Larger lists save a
digest and offset in the existing Namespace owner; interrupted publication or
checkpoint acknowledgement resumes without releasing that owner. Changed lists
or invalid progress remain held. Completed traversal is not a full domain
certificate.

Private Repository membership publication and retirement likewise retain a
Namespace-epoch fence in the existing empty-kind row, changing the live member
and fence atomically. Native metadata cells and Translation coordination cells
are independent, so same-UID resources do not suppress or retire each other's
membership. Negative markers do not count as catalog resources. Exact current
retries repair missing material; stale positive/negative actors cannot replace
newer membership. Legacy Variant writes and captured generic repair actions
atomically require absent native fence cells. Generic audit excludes native
members and retained markers while continuing to cover unowned legacy entries.
Malformed or conflicting evidence stays held. These membership receipts alone
do not certify complete domain settlement or authorize Namespace release;
activation must exclude older development writers that do not preserve these
fences.

Private Namespace preparation can persist a first-SKU slot permission
after verifying the unchanged idle, non-terminating and SKU-unassigned source.
The saved descriptor pins its source identity, birth, operation and future
source nonce. It cannot be replaced on retry, and persistence and stale handoff
cannot both win. Source reservation must declare that exact SKU claim.
Claim-bearing owner records use a separate version, with strict nested identity
and nonce checks; earlier source-only and head-bearing records remain unchanged.
Preparing recovery fences the source and then the saved SKU grant before
releasing Namespace ownership. A started or malformed claim retains ownership.
This does not implement complete coordinating recovery or public activation.

Private coordinating SKU acquisition now consumes that saved slot
permission only after exact Namespace ownership and pending source identity/
version/intent/nonce checks. When a head was frozen, its actual bound mutation
and source nonce must also match; a headless grant cannot substitute a bound
parent. The prepared attempt copies the saved SKU descriptor, and conditional
insertion or exact retained before-image replacement—not an earlier ownership
read—arbitrates with claim closure.
Fresh retries cannot adopt revoked source or foreign head authority. Acquisition
does not publish the source, settle already-granted claims or authorize releasing
Namespace ownership. Complete coordinating recovery and public activation
remain blocked.

Private Namespace-owned source revocation covers unstarted and pending source
permissions without requiring a first-SKU descriptor. It preserves authored
fields, status, visible versions and existing assigned SKU claims. An unstarted
grant is fenced through the existing source permission closure; a pending grant
uses the protected source CAS and the persisted revocation nonce. Exact owner,
source and pending intent must match. A frozen head may be unbound or bound to
that source nonce; foreign binding and changed/committed source versions refuse
abort. Claim-bearing intents without saved permission remain held rather than
erasing the information needed for later cleanup. Positive SKU acquisition still
requires the exact bound head. Source revocation neither changes the head nor
releases Namespace ownership.

First-SKU cleanup additionally requires an unassigned source and its exact closed nonce,
not merely any token rotation. It then closes an absent or exact owned live
claim into the retained marker without deletion. Fresh-actor retries recognize
the same closure, late inserts remain fenced, and foreign or committed winners
are not removed. This closes only the source/claim slice: head, clock,
Translation and domain cleanup must still finish before Namespace release.

Namespace-owned live SKU grants use a distinct reserved operation marker.
Readers retain the underlying operation identity for positive SKU evidence and
discovery. Proved ordinary release closes these rows instead of deleting them;
exact retries preserve the closure and cannot resurrect a paused absent-slot
grant. Legacy claims retain their existing deletion behavior. Under the exact
saved Namespace/source permission, acquisition can conditionally mark a
historical live claim with the same UID, birth, operation, nonce and discovery
bucket as owned; foreign authority is never adopted. Unknown marker versions,
invalid identities and malformed discovery metadata remain held. Activation
must exclude incompatible development binaries. This adds no migration or
public API and does not implement complete recovery.

For a retained closed SKU slot, preparation persists its exact closed before-image
alongside the new permission in a distinct owner format. Acquisition conditionally
replaces that image with the new owned live claim; it never deletes and reinserts
the slot. Preparing recovery or exact source-abort cleanup revokes an unstarted
reuse by replacing the old closed image with the new closed image. Granted reuse
closes the exact live winner. Fresh retries preserve both saved descriptors, and
unknown, changed or missing slots keep ownership held instead of adopting current
authority. Ordinary release preserves the new fence against both original inserts
and delayed reuse attempts. Earlier owner formats are unchanged; complete
coordinating cleanup and public activation remain unfinished.

Private Namespace preparation can also persist the exact intended source mutation
before coordinating handoff. The saved manifest pins identity, operation, kind,
versions, candidate digest, revision and any already-frozen head/SKU permission.
Fresh retries retain the original manifest after source drift; copied claim keys
prevent caller mutation from changing persisted permission. Source and head grants,
and pending-source revocation, reject substituted intents. Source abort and
preparing recovery preserve the manifest for downstream cleanup.
Strict versioned decoding keeps earlier records unchanged and holds malformed
ownership. This adds no table, migration or public API. Complete coordinating
clock/Translation/domain cleanup, scheduling and public activation remain
unfinished; activation must exclude incompatible development binaries.

Private unstarted source-clock closure consumes a captured idle epoch and
coverage image and replaces only the epoch with a saved revocation epoch.
This fences a paused clock grant without changing coverage or clearing a
started owner. Exact closed retries succeed across actors; changed, malformed
or foreign authority remains held, and later legitimate grants are unaffected.
Upstream ownership must persist this permission before any grant. The bounded
primitive does not close started clock work or complete coordinating recovery.

Private Namespace preparation now saves that clock permission after the intended
mutation, verifying the unchanged idle source and an idle source clock. Saved
retries remain immutable after clock drift, and handoff cannot omit the
permission. Strict owner decoding requires the matching Namespace, mutation
manifest and valid distinct epochs while preserving earlier formats.
Preparing recovery closes source, saved SKU and captured clock permission before
releasing Namespace ownership; a changed or started clock keeps it held.
The saved manifests survive closure. Complete coordinating cleanup remains
unfinished; incompatible development binaries must be excluded during activation.

Private coordinating source-clock acquisition consumes the saved epoch and
coverage image only after exact pending source/mutation/nonce proof and, when
present, its matching bound head. Prepared grants copy the descriptor.
Conditional clock acquisition and captured-permission closure arbitrate on the
same before-image; exact owned retries cannot adopt foreign clock metadata.
Namespace-owned clock markers prevent generic recovery, cancellation or release
from discarding coordinator proof. Older unmarked source-clock work is also held
when exact Namespace source ownership matches. This allocates coordination, not
source publication authority or complete cleanup.

Private coordinating clock cleanup requires the exact saved Namespace owner and
an unchanged source at its saved revocation nonce with no pending mutation.
An unstarted clock closes without changing coverage; an exact started owned
clock closes into the saved revocation epoch and invalidates prior coverage.
Retries acknowledge only those saved closure images. Changed source versions,
arbitrary token rotation, foreign owners or coverage and later grants refuse
cleanup. Source, SKU and clock cleanup retain the pending head and Namespace
ownership; Translation/domain cleanup and full coordinating recovery remain
unfinished.

Private Namespace-owned head cleanup separately requires saved source revocation
and closure of every saved SKU, clock and Translation-target permission.
It fences an unstarted head
by advancing its saved epoch, or aborts only the exact unbound/bound owned intent
with another epoch advance. Blocker count, parent phase/version and coverage stay
unchanged, including terminating parents. Changed binding, count, coverage,
source version/token or later head epochs refuse cleanup. Missing saved clock
evidence is read-only and remains held. Head closure does not release Namespace
ownership or certify Translation/domain cleanup.

Private unstarted Translation-target closure consumes a captured stable fence
or absent-slot permission and a saved revocation token. It changes only the
stable token, preserving evidence, literal stored cells and target birth; an
absent slot retains an empty stable fence so delayed INSERT grants keep losing.
Started, changed, malformed or foreign authority remains held. Exact retries
succeed across actors, while later legitimate writers remain possible. The
upstream owner must persist permission before grant. This primitive does not
close target pending-discovery work, prove material/source cleanup or release
Namespace ownership.

Private Namespace target preparation persists the captured stable fence or
absent slot and its revocation token before any target grant. It requires the
saved mutation and source-clock permissions, unchanged idle source identity and
the saved idle clock; positive target evidence must match the source's UID,
Namespace and birth. Exact retries retain the saved descriptor despite later
drift, and stale handoff or descriptor substitution refuses. Preparation
recovery closes source/SKU permissions, then the target guard, then any saved
future pending/discovery permission, then the clock before releasing Namespace
ownership. Unexpected started, changed or malformed authority keeps recovery
held. This extends persisted owner metadata without changing tables or
migrations; complete coordinating recovery remains unfinished.

Private intended target-write preparation additionally saves the complete future
target fence, generated write token and source-CAS proof from the actual source.
The target must still match its captured stable/absent snapshot, and source and
clock must remain idle and unchanged. Retries retain the saved token/proof
despite later drift; changed intent fields or stale handoff refuse. This
permission allocates no pending record, discovery cell, target grant or
publication authority. Abandoned preparing owners first claim recovery against
handoff, seal the saved future pending/discovery authority and release only after
all unstarted permissions close. Interrupted attempts resume under retained
recovery ownership; foreign proof stays held. Coordinating owners remain held
until complete cleanup is proven. The persisted metadata extension uses the
existing owner column; target completion and coordinating recovery are unfinished.

Private Namespace target acquisition consumes the saved future token only under
exact coordinating ownership, reserved source/bound head, live saved SKU grant
and the exact owned source clock. It verifies the actual source-CAS before proof,
then prepares the existing pending record and bounded discovery without adopting
another token. Foreign, closed or malformed pending records hold acquisition;
begun retries do not reconstruct missing pending authority. The target CAS uses
all raw before cells, preserving evidence and birth, or an absent-slot INSERT.
Captured callbacks lose after exact guard closure; two actors converge on the
same begun fence. Generic target begin/recovery/maintenance cannot consume or
discard a Namespace-owned target slot. Acquisition leaves source, head and
Namespace ownership held; target completion and exact pending cleanup remain
separate from acquisition.

Private Namespace target guard cleanup requires exact coordinating or recovery
ownership, unchanged source at its saved revocation nonce with no mutation, the actual
saved source proof and a saved idle, owned or closed source-clock tuple.
Unstarted closure fences captured grants; an exact begun target additionally
requires its complete saved open pending record. The abort restores only the
saved evidence/birth and updates token/phase/intent through full raw-cell CAS,
preserving literal evidence. Missing, malformed or foreign pending authority,
changed source/clock/target and evidence too old for the existing abort planner
remain held. Actors and interrupted attempts converge on the saved closure.
This closes only the target guard: pending/discovery work, saved SKU/head and
Namespace ownership remain held; complete recovery is unfinished.

Private Namespace pending-authority closure independently requires the revoked
source/qualified clock and exact closed target guard. It retains the complete
saved future descriptor as closed authority, either through a full raw-record
conditional flag update or a closed conditional INSERT when preparation never
created the row. Literal saved proof is preserved; foreign/malformed authority
cannot be adopted or overwritten. Retained closure excludes delayed open
preparation and its subsequent discovery publication. A preparation that already
passed its open-record check may still publish discovery; this primitive does
not retire that index work. Namespace ownership remains held until independent
discovery retirement and complete recovery.

Private Namespace discovery retirement requires the revoked source/qualified
clock, exact closed target and complete saved closed pending authority. It
consumes the existing deterministic pending-index reservation and retains a
retired cell instead of deleting it. A never-prepared slot is allocated and
retired through the same bounded reservation machinery, excluding late
allocation/publication. Captured absent-cell INSERTs and resumed commits lose
against retained retirement while Namespace ownership is held. Missing cells
are retired without using absence as proof; foreign reservations or pending
authority are preserved and refused. The shared Namespace maintenance anchor is
not removed. Remaining source/material/claim/head/clock cleanup and complete
recovery still require orchestration before Namespace release.

Private coordinating STATUS abort recovery now composes these guards before
releasing Namespace ownership. It requires a saved candidate digest, no claim
changes or first-SKU acquisition, and a complete non-deleting, non-invalidating
future target permission. Before revoking the source, it proves that even a
delayed target grant can restore the exact saved target image; stale evidence
refuses without changing the source. It then revokes the unchanged source,
closes target and pending authority, retires discovery, closes the clock and
any saved parent head, and performs the exact Namespace release CAS.

STATUS publication changes only resource version/status, so abort preserves
resource material, assigned claims, parent blockers, phase and serving coverage.
Interrupted cleanup retains ownership and resumes through the same saved
permissions. Foreign/malformed authority cannot authorize release. An already
published source version is preserved and classified for committed STATUS
recovery. Other coordinating mutation kinds, public
orchestration and automatic discovery/scheduling remain unfinished; this adds
no public API or storage layout.

Private committed STATUS source closure verifies the exact saved owner,
published next version, candidate digest, unchanged source-identity proof and
reservation nonce. It requalifies the owned parent binding and positive status
evidence before closing only the source intent at the saved revocation nonce.
Accepted status/version and resource material remain unchanged. Exact retries
acknowledge the same closed source; altered status, foreign nonces and later
versions refuse. Namespace, parent, target, clock and pending discovery remain
held for independent committed settlement; this primitive is not full recovery.

Private committed STATUS target completion requires that exact closed source
and the saved idle/owned/closed clock tuple. It hashes the actual stored
spec/body through the shared material digest and verifies the saved target
intent before publishing source-derived evidence at the accepted version.
The complete saved pending record and expected before token must still match.
Full raw-cell CAS stabilizes an exact begun target at the saved revocation token;
an exact already-published image receives token-only closure, preserving literal
evidence and birth. Retries and actors converge without adopting foreign or
same-token drift. Missing/malformed pending authority, closed pending authority
on a begun target, wrong material digest or foreign clock remain held.
It does not close pending/discovery, clock, parent or Namespace ownership.

Private coordinating recovery composes committed STATUS source and target
closure with retained pending closure, discovery retirement, clock closure and
optional parent-head settlement before the exact Namespace release CAS.
Classification accepts only the saved old source version or the fully qualified
next STATUS version; it does not broaden write grants. Committed head settlement
preserves parent blockers, phase and serving coverage. Each cleanup step accepts
its exact receipt, so interrupted cleanup and competing actors can retry without
discarding accepted status or releasing an unproved guard. Already-published
target evidence retains its literal representation. Foreign or malformed pending
authority retains Namespace ownership; captured source, target, head and clock
grants cannot revive the settled operation. A later operation receives a new
Namespace epoch. This requires an existing source and complete saved STATUS
permissions; other mutation kinds and automatic scheduling remain unfinished.

Private coordinating recovery also aborts authored UPDATEs while the source
still has the saved old version. It requires a saved candidate digest, no claim
changes or first-SKU acquisition, and complete non-deleting/non-invalidating
target permissions. The same target-restoration preflight precedes source
revocation and every saved downstream guard closes before Namespace release.
Body, spec, status, assigned claims and existing parent blockers remain unchanged.
Source publication and abort arbitrate through the captured full-source CAS;
an UPDATE that publishes first preserves accepted material and retains ownership
for committed cleanup. Interrupted aborts and competing recovery actors resume
through exact receipts.

Committed UPDATE recovery uses the same internal completion path as STATUS,
with distinct authored proof: exact saved next version, candidate digest,
literal source identity, unchanged Product binding, valid source indexes,
nonterminating source and unresolved readiness. Before revoking an open UPDATE
source, source-derived target evidence must satisfy its saved future intent.
Target, pending/discovery, clock and optional parent head then settle before
Namespace release. Accepted body/spec, Generation, status and assigned claims
remain unchanged. Positive readiness, substituted authored material, foreign
nonces, later versions or unproved target material cannot authorize closure.
Authored candidate digests normalize update timestamps to UTC milliseconds,
matching Scylla persistence so accepted sub-millisecond timestamps remain
recoverable after storage.
First-SKU UPDATE abort also composes through root recovery while the saved old
source remains unassigned. Its complete saved SKU permission must be the only
new claim, with no old claims. Source revocation precedes exact retained claim
closure, then target/pending/discovery/clock/head cleanup and Namespace release.
Unstarted claims are sealed against delayed acquisition; previously retained
slot permissions close conditionally rather than deleting another owner.
Foreign claim ownership retains Namespace and parent authority. Interrupted
cleanup resumes from the closed source/claim receipts without assigning the SKU.
Committed first-SKU recovery instead requires the accepted SKU to match the
saved permission and fresh live claim ownership, including UID, birth,
operation, nonce and discovery bucket. Every committed source read requalifies
this claim; committed parent-head settlement rechecks it without closing or
releasing it. The shared committed UPDATE path preserves the accepted assignment
and live claim while completing the remaining guards and Namespace release.
Missing, foreign, closed or malformed claim evidence retains ownership without
closing accepted source authority. Combination-changing recovery and other
mutation kinds remain held. No new public API, private interface or storage
format is added.

Bounded Namespace-fence recovery pages now dispatch coordinating owners through
the same exact-owner recovery path as direct calls. Supported STATUS, UPDATE,
termination and qualified removal-abort operations can finish without being
skipped by discovery. Unsupported mutation
shapes, corrupt authority and current conflicts remain per-item holds for a
later traversal; transport failures or cancellation return no saveable page.
This private page adapter does not provide a durable scheduler or enable public
lifecycle writes.

Private coordinating recovery also aborts an unpublished visible termination
when the exact saved old source still exists, there are no claim transitions or
new SKU permission, and complete non-deleting target authority is retained.
The saved target may be invalidating, but its abort must restore the exact
before image before source revocation can begin. Source CAS arbitrates with
termination publication; target, pending/discovery, clock and optional parent
head close before Namespace release. Abort preserves source material/status,
assigned claims and all parent blockers, including a terminating parent's phase
and coverage. Accepted termination at the next source version requires the
distinct committed proof below; removal is not admitted by this path.

Committed termination recovery reuses the existing termination-completion
validator: exact saved next version, deletion
timestamp, foreground finalizer and stable owned termination conditions.
Kind/API version, literal source identity, Product binding, indexed spec fields,
reservation nonce must also qualify; positive target completion additionally
requires actual source material to match the saved target digest. Headless sources
must remain unresolved. Checked source closure preserves accepted deletion time,
status, finalizers and material; target/pending/discovery/clock/optional-head
settlement then releases Namespace ownership without releasing claims or parent
blockers. Closed-source retries recheck termination evidence. Invalidating
completion instead clears positive target evidence and its birth through the
existing empty-target plan, without inferring material validity or requiring a
positive material digest. Exact already-published empty receipts retain their
literal representation. Final removal remains a separate held path.

Private recovery also cancels an unpublished removal with no claim transitions
or new SKU permission, provided its deleting target can restore the exact saved
before image. Source revocation precedes target/pending/discovery/clock/head
cleanup and Namespace release. This preserves visible termination, material,
claims and the parent blocker rather than applying the removal decrement.
An absent frozen target can return to stable absence after source-CAS revocation,
without positive evidence or a material birth. A stable empty target can also
be reserved by the Namespace-owned removal path and restored to its exact
saved evidence and birth. These paths use the persisted before image and
current source authority, not a missing source read. Generic Translation
planning and recovery retain their stricter ownership requirements.
Stale or contradictory target proof stays held. A source whose retirement CAS
already won is never treated as an abortable old version:
retirement does not increment resource version, and its retained authority and
guards still require complete material/domain cleanup.

Private committed removal recovery reads that retained authority separately
from ordinary live reads. It requires the exact saved identity and unchanged
resource version, closed source discovery, valid retirement/finalizer evidence,
the literal saved source proof and applicable owned parent head. Full-cell,
finalizer-pinned source CAS replaces the retirement token with the saved
revocation fence. Target completion clears evidence and stores a NULL birth;
already-published empty receipts preserve their literal representation.
The exact owned retired source and closed target then qualify publication of
the existing permanent UID-retirement receipt. Conflicting UID scope/birth
remains held, and interrupted publication can resume without changing source
version. A lost acknowledgement also preserves the durable UID receipt and
resumes through the same proof checks. These receipts alone do not certify
claim or domain cleanup: recovery remains projection-not-ready until the
complete retired-domain proof qualifies. Subsequent stages can release derived
entries, claims and the bound parent blocker before closing target work and
Namespace ownership. Public native removal remains disabled, and ordinary live
readers still refuse retired sources.

After rechecking the owned retired source, closed target and permanent UID
scope/birth, recovery removes that UID's single derived Repository-membership
entry through the existing index helper. Permanent UID retirement prevents a
delayed cleanup from deleting a replacement incarnation's entry. Unrelated
members and retained source/UID routing are preserved, and interruption or a
lost acknowledgement can resume idempotently. This index cleanup does not
release claims, the Product head or Namespace ownership, and is not complete
domain cleanup.

Retired outgoing owner-reference entries are then removed in pages of at most
100 references through the existing exact-key helper. Oversized retained owner
metadata is rejected before decoding or source/target settlement. Each page
rechecks the owned retired source, closed target and permanent UID receipt. A digest of the
retained owner list and its next index are saved in the Namespace owner only
after the deletes succeed. Interrupted pages replay idempotently; a lost
acknowledgement resumes from durable progress. Changed lists or invalid progress
remain held, and another dependent UID's entries are preserved. Cleanup progress
cannot authorize aborting a live source. Saving progress ends that turn so later
cleanup reloads the exact current owner.

After outgoing references are complete, recovery rechecks retirement and UID
proof, refuses observed incoming blockers, and qualifies every current name,
SKU and assigned-combination claim against the retired UID and birth before
releasing any. Existing conditional helpers close native owned name/SKU/
combination slots durably or remove exact legacy slots. Interrupted or
acknowledgement-lost releases resume idempotently; foreign or corrupt claims
remain held. A nonempty selection with unknown assignment also remains held;
explicit non-assignment is distinguished from missing evidence. The retired
source's saved combination hash remains forensic evidence, not live ownership.
These checks do not certify complete incoming-dependency coverage or general
projection repair.

After those checks, bound-source recovery closes its saved source clock and
settles the exact owned Product head using durable retirement evidence.
The blocker count decreases once, preserving sibling blockers, parent phase,
resource version and coverage. Retry recognizes only the exact completion
image backed by the revoked source fence, closed clock and permanent UID
receipt; contradictory authority remains held. Interruption and lost
acknowledgements resume without another decrement, and captured reservations
cannot reopen the settled head. Target pending/discovery and Namespace
ownership remain held for complete domain settlement; the headless source
clock also remains held. Full removal and public activation are still disabled.

Unpublished, no-claim attachment recovery also uses the existing exact
source-abort pipeline. Complete saved parent, source and target grants must
qualify an ordinary, non-invalidating target write. Recovery revokes the old
unbound source CAS before restoring its target and closing the parent head,
preserving the original blocker count and leaving the source unbound.
Interrupted and competing recovery actors resume without applying the pending
attachment's blocker increment. Captured publication cannot write afterward.
If actual source publication wins instead, its binding and pending authority
are never compensated. For attachments without a complete combination, private
recovery qualifies explicit non-assignment, exact parent discovery and the literal saved pending
head before closing source authority and publishing current target evidence.
Storage freezes the source Generation with target-write permission. Attachment
recovery requires that exact Generation before closing accepted source authority
or publishing target evidence. Changed Generation is an authority conflict;
retained operations without that proof remain unavailable rather than deriving
it from the already-published source.
Recovery also reads the exact current parent identity/version and validates its
keyed options, including when the child has no selections. Legacy, mixed or
explicitly null parent options retain source intent, target evidence, parent
head and Namespace ownership unchanged. Valid offered choices do not require an
empty selection to become complete or acquire a combination claim.
Partial selections and unoffered option/choice keys can also settle their
accepted binding without a claim, through the same source, target, head and
discovery pipeline. This preserves unresolved readiness and authored selections;
it does not report successful membership. A selection that is now complete
cannot take this unclaimed path, and recovery retains its authority.
Missing assignment, changed head authority or mismatched target material remains
held. Interrupted publication resumes without changing accepted content or its
resource version. After those receipts, recovery closes the saved source clock
and settles the exact owned parent head, incrementing its blocker count once
while preserving sibling blockers, parent version and serving coverage.
Interrupted and acknowledgement-lost settlement resumes from the exact saved
completion, backed by source revocation and the closed clock. An abort-shaped
head or conflicting receipt cannot authorize another increment or compensation.
Before repairing derived entries, recovery requires the exact UID locator and
a positive, non-retired UID receipt for the accepted child's Namespace and
birth. Missing or retired evidence remains unavailable; contradictory identity
remains held. Recovery does not recreate or rewrite UID authority from a source
or projection, and repeats these checks even after parent settlement.
It then verifies the current name claim
and any unchanged SKU claim against the accepted child's exact UID and birth,
including their discovery buckets. Missing claims remain unavailable; foreign
ownership or inconsistent discovery cannot authorize the repairs. A closed
reservation receipt can still retain a live child's assigned claim. Recovery
does not reopen, replace, close or release either claim.
Recovery then recomputes missing or stale Namespace, global, parent-name and
resolved Product-UID discovery buckets from that accepted source and saved
binding. Discovery never establishes the binding: accepted owner references,
mutation digest and exact saved head must qualify independently.
An exact source CAS preserves its
resource version, authored content, binding and lifecycle receipts while the
existing synchronous views move its thin keys. A changed source fence or
combination assignment rejects the repair; interruption and lost acknowledgement
resume idempotently. This
repairs one known source, not a view generation or retained-data coverage.
It also restores the accepted child's exact blocking owner-reference
dependent entry using the existing projection writer. It rechecks source,
target and completed-head receipts and reads the exact live parent version
before accepting the reference's effective Repository scope. A contradictory
scope remains held without a foreign-scope write. Missing or stale entries
converge without rewriting unrelated dependents; interrupted writes and lost
acknowledgements resume idempotently. This point repair does not certify complete
projection or domain coverage.
Before acknowledging each parent/outgoing dependent write or Repository
membership change, owned recovery now reads back its exact retained Namespace
epoch and live/retired state, checks the corresponding material row, and
verifies the marker again before accepting that read interval.
Live dependents must match the accepted child's name and resource version;
Repository membership must match its Namespace, name and birth. Retired material
must be absent under the exact negative marker. A safe no-op against a newer
fence is not a successful publication or cleanup certificate: recovery preserves
that newer fence and holds without advancing the affected owner page or closing
target discovery. A marker advance during the material read also rejects the
interval, even if the material still looks unchanged.
Missing or changed current material is retryable; the existing
current-epoch writer repairs it on the next turn. These checks are bounded to
the current page. After outgoing publication finishes, recovery also traverses
earlier pages again, verifying at most 100 references per turn. Missing or
changed derived entries are repaired with the exact current-epoch writer and
reverified before that verification page advances. Newer or malformed markers
remain held without replacement.

Large lists persist a separate verification offset alongside their publication
digest and offset in the existing Namespace owner record. Earlier publication
records start verification at zero; a positive verification offset uses private
owner format 13. Small lists need no extra checkpoint. Verification checkpoints
compare the complete previous owner, epoch and pending count, so interruption,
lost acknowledgement and competing actors resume without skipping a page or
overwriting another actor's progress. Target pending/discovery stays held until
this bounded pass completes. These are traversal receipts, not proof that
previously verified rows remain current or that complete domain coverage exists.
Retired outgoing-owner cleanup reuses that second pass before claim release.
Its exact negative marker/material/marker checks repair reappearing derived
edges without touching another dependent UID. Large cleanup lists persist the
same optional verification offset in private owner format 14; earlier formats
remain readable, while older readers refuse the new format. A failed
checkpoint replays its page, and a lost acknowledgement resumes the saved
offset. Small lists are checked within the claim-cleanup turn without an extra
checkpoint. A forward cursor, or verification begun before the forward pass
finishes, cannot release claims. This is still not complete domain certification
or permission to release the Namespace root.

Recovery can also acknowledge obsolete grants after a settled Product status
write advances the shared Namespace clock or the attached parent's head,
including recovery of a status write interrupted before publication.
It requires the exact accepted child's UID, birth, Generation, next resource
version, candidate digest and immutable binding, with its source fence revoked
and intent cleared. The advanced idle clock must match its coverage epoch and
cannot reuse the saved acquisition or revocation tokens. An advanced parent
head must retain the exact blocker count, phase and coverage, have no pending
intent, and identify a nonempty current parent version. The higher head epoch
fences the old grant even when an aborted status write leaves the parent version
unchanged. That live parent's identity, options and assignment are rechecked
at its current version between matching head reads. Qualification also checks
the current Namespace and the Product parent's own Repository, which may differ
from the child's Repository. Missing or foreign-scope authority, deletion intent
and malformed status hold recovery. Forward and reverse metadata snapshots
must agree across the parent/head qualification interval; even a benign
Repository version advance invalidates that attempt and resumes on a fresh
turn. This uses metadata only and grants no domain-write permission.
Recovery preserves the
settled parent status, head and clock without
repeating or compensating the attachment's increment.
This also works before the first outgoing-page checkpoint; the cursor is not
proof of settlement. Contradictory authority and unqualified advances stay held.
Acknowledging an obsolete grant does not certify complete domain material.
For Repository-owned children, recovery also restores the exact shared
Repository membership entry from the accepted child's Namespace, name, UID and
birth. Existing metadata-only domain checks require the live source Repository
to remain in the child's Namespace and reject deletion intent before the
one-row write. The same Namespace/Repository metadata must still match after
the exact membership marker/material/marker check. A scope, deletion-state or
version change invalidates acknowledgement and keeps target discovery held;
a benign version advance retries against fresh stable metadata.
Missing or stale membership converges without rewriting another
UID, including after interrupted writes or lost acknowledgements. The source
Repository is distinct from the Product owner's Repository when explicitly
scoped that way; neither entry certifies complete Repository membership coverage.
Target pending/discovery closes only after the qualified publication and
verification work above. Namespace ownership remains held until the separate
complete live-domain proof qualifies. Public native attachment remains disabled.

Native Repository creation rollback now takes the same Namespace catalog
reservation as Repository lifecycle updates. It rechecks the Repository's
Namespace and verified child membership before deleting; live ownership,
retained children or incomplete membership coverage retain the Repository.
Empty repositories remain removable, including after a Namespace move.
Repository listing writes and rollback deletion use server timestamps,
consistent with conditional lifecycle writes; they do not rely on the API
host clock for CDC stream selection.

Namespace deletion completion also takes the existing Namespace catalog
reservation, allowing an already-terminating Namespace but not bypassing
retained lifecycle ownership. It reloads the current resource version,
termination/finalizer state and Repository blockers after acquisition, then
uses the existing authoritative UID CAS and projection/CDC cleanup. Pending
owned work holds completion without deleting Namespace authority; once that
work is settled, an otherwise empty Namespace can complete normally.
This mutual exclusion does not establish complete native child inventory or
authorize committed attachment/removal ownership release.

Repository-less Product, CategoryTaxonomy, Collection and File create, authored
update and removal acquire that reservation when their Namespace exists.
Omitting Repository ownership cannot bypass a retained Namespace lifecycle
operation: create, update and removal wait without changing authority, then
resume after recovery.
The historical absent-Namespace legacy path is unchanged; a failed Namespace
lookup is not treated as absence. This writer cooperation does not certify
complete domain coverage or enable attachment/removal ownership release.

Product status without a native relation head also takes the existing
Namespace reservation, including controller-managed owner-reference changes.
It reloads source/head under the guard and pins the original UID and birth;
a replacement cannot receive an old request. Known stale versions conflict
before waiting. Status remains possible in a terminating Namespace once
retained ownership settles. Native parent status keeps its existing head and
source-clock coordination instead of recursively acquiring the Namespace
reservation.

CategoryTaxonomy status holds the same reservation through ancestor-index
publication and rechecks the source incarnation under it. File status also
uses the terminating-allowed reservation rather than authored active-parent
policy. Neither status path can bypass retained Namespace ownership, but both
can resume diagnostics after recovery in a terminating Namespace.

Private creation preparation can retain Namespace ownership before a Variant
source or claim exists. Initial source publication requires generation `1` and
the exact resource version `1`; later or noncanonical versions are refused
before UID allocation. Abandonment reserves the exact initial UID locator and
inserts a non-public cancellation seal with its persisted revocation token.
Delayed initial publication cannot replace that seal. Live authority, foreign
seals and malformed evidence retain ownership. Existing bounded maintenance
can resume this preparation, including after Namespace termination; claim
compensation remains separately qualified.

Creation preparation can also freeze the initial candidate digest using the
existing Namespace mutation permission. A retry cannot substitute another
candidate; concurrent actors cannot both win. Freezing requires the source key
to remain absent and does not reserve an existing source or grant publication.
Candidate freezing alone does not enable coordinating handoff. Abandonment
preserves that frozen permission while sealing the initial key, and a captured
freeze cannot reopen closed work.

After candidate freezing, preparation can also retain an exact idle source-clock
permission. Abandonment seals the source key, conditionally closes that clock
permission and only then releases Namespace ownership. A delayed grant using
the old clock epoch cannot apply. A live source appearing before permission
freezing or a foreign clock owner retains ownership; recovery does not erase
the foreign grant. This remains preparation, not creation publication.

Preparation can then freeze the exact Translation target permission for an
absent target or a stable target without material evidence. Existing material
or source-clock drift refuses the freeze. Abandonment seals the source, closes
the exact unstarted target, then the clock, then Namespace ownership. Delayed
target grants cannot apply after closure; a foreign target grant remains
unchanged and holds ownership. Independent target staging may report a
not-ready hold while bounded Namespace recovery continues.

The initial target write can also be frozen before source publication. Its
proof names the Namespace without inventing a previous source, and retry
cannot substitute a different write. Abandonment closes the exact pending
record and retires its discovery before releasing the clock and Namespace;
interrupted cleanup retains ownership. Captured target staging cannot reopen
closed work. Complete frozen permissions allow private coordinating handoff
with the same cancellation recovery. Automatic maintenance can close an
unpublished coordinating operation; a live source instead retains ownership
until committed creation can be fully qualified. Captured handoff requests
cannot reopen closed work.

Coordinating creation can acquire its frozen source clock and target before
source publication. Both grants require the exact retained Namespace owner and
raw source absence; the target also requires the exact owned clock. Generic
clock recovery cannot release Namespace-owned creation. Abandonment seals the
source before aborting only its exact target grant, closing pending discovery,
revoking the clock and releasing Namespace ownership. Acquired clock closure
invalidates material coverage; an unstarted grant preserves its previous
coverage. Captured grants cannot apply after closure, while foreign clock or
target ownership remains unchanged and held. This does not enable owned source
publication by itself or public native authoring.

A private publisher can consume those exact grants for an
initial unresolved source without recursively acquiring its own clock. It
requires the frozen candidate digest, actual target content digest, exact
source proof, initial claims, owned clock and open target pending record.
Mutable candidate metadata is copied before the captured CAS. A cancellation
seal still defeats a delayed publisher. The existing current-domain reader
also checks the frozen Namespace UID/name, metadata and deletion state before
preparing publication and again when invoking a captured publisher. Uncommitted,
missing, changed or malformed Namespace authority holds publication without
allocating the initial UID or source. A Repository-bound candidate also
requires its exact active Repository in the same Namespace at preparation and
captured invocation. The frozen binding is not mutable through the caller's
candidate. Repository lifecycle writers already acquire this same Namespace
fence, so no additional reservation is needed. Published creation retains
Namespace ownership until committed settlement is fully qualified.

For an accepted initial source, coordinating recovery first
revalidates the frozen candidate and target material, initial identity allocation
and exact name/SKU claims. Qualification only reads allocation authority; it
cannot recreate a missing UID route. A protected full-row CAS then changes the
source write fence to the retained revocation token without changing accepted
content, metadata or version. Retry tolerates a lost acknowledgement. Missing,
foreign or malformed proof leaves authority unchanged; cancellation-marked
proof is not accepted as live source evidence.

With the source revoked and its exact owned clock still held, recovery reuses
the committed target completion protocol to publish the accepted initial
material and revoke its old target token. It closes the exact pending record
and discovery before continuing domain qualification. Foreign clock/target grants
remain unchanged; interrupted publication or pending cleanup replays. Captured
target acquisition and staging cannot reopen the completed grant. This does
not release the owned clock or Namespace.

Recovery then converts the exact retained initial name and nonempty SKU claims
to the existing owned-claim form. The shared claim CAS pins UID, birth,
operation, fence and discovery bucket; it never creates a missing claim.
Replacement claimants survive a race after qualification. Interrupted
cross-claim settlement replays without changing the original ownership tokens.
Recovery then publishes the existing insert-only live UID receipt for the exact
accepted Namespace and birth. A matching receipt replays; foreign or retired
UID authority is never replaced. Native initial-identity checks qualify that
receipt against the immutable allocation rather than the legacy source layout.
A positive receipt also requires the matching live native primary. Missing
accepted authority holds recovery for repair; it cannot be republished by an
old initial publisher or replaced with a cancellation seal.
Recovery also reuses the shared discovery CAS to restore missing or incorrect
Namespace, global and parent-name buckets for an accepted initial source and
remove inapplicable Product-UID discovery. Source/target/clock qualification
precedes repair, and initial source qualification repeats immediately before
the CAS. Changed accepted material holds recovery rather than being rewritten.
Interrupted or lost-acknowledgement repair preserves resource content, metadata,
version and source fence.

Creation also reuses the epoch-fenced incoming owner-dependent writer and
verifier. An initial source's single owner reference must be published; it
cannot use attachment's shortcut for an already-published Product dependency.
Larger accepted owner sets resume bounded publication and verification pages
through the existing persisted progress record and exact Namespace-owner CAS.
The owner-set digest prevents saved progress from certifying substituted owner
metadata. Interrupted writes and lost acknowledgements replay across instances
without changing the accepted source. These are projections of accepted
metadata, not additional owner admission or general retained-data coverage.

The private clock-close primitive also supports accepted creation after exact
source revocation and completed target qualification. It conditionally revokes
only the matching owned clock and invalidates material coverage. An unrevoked
source, incomplete target, foreign owner or unstarted-style clock closure
refuses. Interrupted or lost-acknowledgement closure replays, including after
another completed clock fences the old grant. This acknowledgement does not
certify current coverage or release Namespace ownership.

Automatic recovery can complete a newly accepted unresolved
creation once its view-build generation matches current synchronous schemas and
topology. Build progress alone is insufficient: recovery checks actual
Namespace/global/parent-name view entries, exact owned claims and pending
closure, positive live UID authority, incoming owner verification, stable source
authority and retained Namespace/Repository identity. Repository-bound creation
publishes and verifies its existing epoch-fenced membership before release.
This keeps Repository rollback blocked after Namespace ownership closes.
It rechecks after closing the clock before the exact
Namespace owner/epoch/pending CAS releases ownership with a closed receipt.
Interrupted release and lost acknowledgements replay without changing the
accepted resource. Already accepted creation can finish during Namespace
or Repository termination rather than deadlocking deletion; this never permits
a new publication into a deleting domain. Source-less abandonment creates no
Repository membership and releases only its existing Namespace blocker.
Missing or changed proof retains ownership. This certifies only that new
source's settlement, not complete retained-data coverage or serving readiness.
Public native activation remains disabled.

Committed attachment uses the same private live-domain verifier as creation,
with its existing active-domain requirements and attachment-specific parent
proof. Canonical Namespace and Repository termination writers acquire the same
Namespace catalog fence before changing lifecycle state, so they cannot
invalidate those active-domain prerequisites beneath the retained attachment
owner. The current view-build generation must match synchronous schemas and
topology. Recovery verifies actual Namespace/global/parent-name/Product-UID
views, positive UID authority, retained identity/claims, closed target pending,
the exact completed target, Repository membership and incoming owner progress.
The parent head must be completed or a qualified newer settled head; its current
options, owned combination when assigned, and actual Product dependent must
still match. Retained name/SKU claims need not adopt creation's owned-marker
format, but closed claims cannot authorize release. Source, UID, claims, domain,
parent head and target proof are rechecked around the view reads and again
immediately before the exact Namespace CAS. Interrupted release and lost
acknowledgements replay without changing the source or repeating the parent
increment. This is settlement of accepted attachment, not retained/global
serving certification or public activation.

Committed removal has a separate private retired-domain verifier. It requires
the current synchronous view-build generation, the exact retained retired source
and UID receipt, immutable routing, completed target and closed pending work.
Repository membership and outgoing dependents must be retired under their
existing epoch fences, incoming blockers must be absent, and all applicable
live thin views must be absent. Name and SKU claims must be released. An assigned
combination retains a closed negative permission and matching canonical
selection; a missing retained slot is not proof of safe completion. After exact
legacy claim release, recovery reuses the existing conditional negative-slot
primitive with the retained retirement's operation and fence. It can also close
an already-absent assigned slot, but never reconstructs live ownership. A
foreign winner is preserved and holds recovery. Interrupted closure resumes;
once closed, the slot refuses a delayed legacy claim insertion.

Bound removal additionally qualifies its completed parent decrement and actual
retired Product dependent. A later settled head is accepted only with unchanged
count and coverage, fresh matching parent authority and the exact revoked
retired source. A distinct completed source clock can fence the old clock grant
without requiring unrelated Product status writers to stop. Neither
acknowledgement certifies current material. Complete domain proof is repeated
immediately before the Namespace release CAS. Interrupted release and lost
acknowledgements replay without a repeated decrement or source resurrection.
Headless removal follows the same domain protocol without a parent decrement.
Complete retained-data conversion and public native activation remain gated.

The same maintenance worker automatically revisits initial name/SKU claims,
one entry with verified lookahead per turn across the existing claim shards.
Compensation requires the retained UID locator's exact initial Namespace
incarnation, birth, operation and fence, plus the full irreversible cancellation
seal. Missing or live source authority, legacy locators, different ownership and
malformed proof never authorize deletion. Exact claim CAS preserves replacement
winners. Retained metadata, Repository binding, provenance or combination
material also invalidates a purported sparse seal and holds Namespace ownership
or claim compensation. Persisted conditional cursors tolerate interrupted
acknowledgements and competing workers; recurring traversal revisits held work
without starving other entries. This does not certify complete retained
claim/view correspondence.
Public native authoring remains disabled.

The existing target-maintenance worker also resumes owned Namespace lifecycle
work automatically, one thin fence row per turn across 64 token ranges.
Exact conditional checkpoints in the existing maintenance cursor table survive
API replacement and concurrent workers; held rows remain held and are revisited
on recurring traversal. Unsupported or corrupt owner authority is never cleared
by discovery. An incomplete recovery page does not advance its checkpoint.
Damaged derived cursors, including server-rejected paging state, restart
traversal without changing lifecycle authority. A separate bounded time budget
keeps owned recovery from consuming the target worker's entire turn. Each work
family receives an attempt even when another reports a hold or failure.
Failures remain observable when combined with ordinary contention.
This only schedules the recovery shapes already supported above; it is not
general projection conversion or complete removal.

The same worker bootstraps durable ProductVariant projection build tracking.
An exact conditional record pins the current base/view IDs and schema versions,
synchronous-view capability and expected host IDs. Each separately time-bounded
turn checks one of the nine views for positive build completion on every
expected host, then rechecks schema and topology before saving progress.
Changed schema or topology starts unverified generation/coverage identities;
stale workers cannot overwrite a newer record. Missing or unsupported metadata
remains unavailable. Unknown or malformed control is retained, not reset as a
disposable cursor.

Known view identity and synchronous mode are not enough: metadata must also
match the shipped thin-view layout. Qualification checks the exact selected
columns and types, partition/clustering keys and positions, clustering
directions and non-null filter domain. `SELECT *`, additional resource-sized
columns, restricted domains and incompatible key layouts remain unavailable.
Equivalent predicate order, keyword case and quoting are accepted. Column
metadata is bounded to the fixed managed views and one extra row beyond their
expected total; no source envelopes are read. Unsupported existing objects
and saved generation authority remain unchanged, and cannot authorize
restoration of another missing view.

Build observations advance only from `BUILDING` to `VERIFYING`. A new build
verification pass starts after a one-minute inter-pass delay. This does not
copy retained resources, repair damage inside existing views, certify correspondence
or publish serving coverage. Those stages and native activation remain
unimplemented; build completion cannot release lifecycle ownership.

If a recurring metadata pass finds a missing managed thin view, the worker can
restore one view from its shipped definition. This requires a valid saved
generation and the same authoritative source-table identity. The source
identity is rechecked around the idempotent create, and exact generation
authority is reread immediately before it. Only that allowlisted view statement
runs: the migration bundle and ledger are not replayed, existing objects are
never dropped or altered, and retained source bytes remain unchanged.

The next metadata pass starts fresh unverified generation/coverage identities
and rechecks every participant's build status. Interrupted creation and lost
acknowledgements resume without replacing accepted data or trusting old
coverage. Unknown control, a missing or reincarnated source table, absent saved
generation, unsupported view semantics and an occupied non-view name remain
protected. This narrow restoration is not general corruption repair or
permission to serve.

While a generation is in `VERIFYING`, the worker also discovers native source
keys in 64 independently checkpointed token ranges. A turn reads at most one
thin key without loading a resource envelope. The key and its continuation
are saved together before discovery advances; each range retains at most one
unverified candidate. Pending work does not prevent other ranges from receiving
turns. Exact checkpoints survive API replacement, concurrent actors and lost
acknowledgements. Rejected derived paging state restarts only a range with no
pending candidate. New schema generations rediscover keys without consuming old
work as proof; only 65 fixed source-discovery checkpoints are reused.

A pending candidate receives a separate bounded verification turn with at most
one hydrated source envelope. It requires a valid source, no pending source
mutation, a canonical write fence, the exact immutable UID locator and a
positive live UID receipt. It compares expected Namespace, global, parent-name
and applicable resolved Product-UID buckets and checks each actual thin view
key. UID evidence is rechecked in reverse order, followed by lightweight source
version/fence, ownership, deletion/finalizer and discovery metadata checks.
Contradictory or changing evidence cannot produce a match.

Live source observations also require the assigned name claim and, when
nonempty, the assigned SKU claim to identify the exact source UID and birth.
Their expected owner buckets and actual thin inventory keys must be present.
Retained closed permissions still protect that assigned resource; closure is
not permission to treat its name or SKU as free. Claim owners are reread in
reverse order and compared, then UID evidence is requalified before the final
source check. Missing, foreign,
malformed or changing ownership remains queued without deleting a winner,
creating a claim or rewriting source. A retired observation instead requires
that neither assigned key is still held by the retired UID. Reuse by another
UID is preserved and its observed owner must remain unchanged.

When a source retains an assigned combination hash, verification derives the
exact canonical selection bytes from its stored selections. The claim must
match those bytes/hash and appear in its actual thin inventory. A live source
requires the exact UID/birth and a positive, nonclosed claimant. A retired
source requires either its exact closed owned negative permission or a stable
replacement claimant for the same canonical combination. Missing permissions,
foreign live claimants, malformed bytes and unreleased retired positive claims
remain queued. The combination is checked first on the reverse reread, and
its complete owner/canonical snapshot must remain unchanged. No combination
is inferred for an unassigned source, and verification never reserves,
converts or releases a claim.

Each lane reuses one bounded companion record for its observation or retry.
Missing or invalid source, unsettled retirement, unproved UID, pending mutation,
discovery disagreement and failed reads retain the candidate. Conditional records preserve
the outcome, attempt time and exponential retry delay, capped at one minute;
other lanes continue. A backwards clock triggers a new check rather than
extending the saved delay. Unknown records remain held. A match records only the
observed source version/fence before conditionally consuming its candidate.
Interruption or lost acknowledgement rechecks rather than trusting a saved
match. A completed lane waits one minute after its final candidate completes
before starting again.

Retained retired sources use the same bounded path only after positive
retirement qualification. The accepted envelope must show termination, no
foreign finalizer and a closed mutation.
Its exact immutable locator and permanent UID receipt must agree on Namespace
and birth. For a correctly typed retained envelope with this positive proof,
reopened discovery is conditionally cleared using the same source-fenced repair
path, including a stale pending bucket when no mutation intent exists. Source
fields, accepted binding and permanent evidence remain unchanged. Current
Namespace or name/SKU ownership is not acquired: the retired incarnation can
outlive them, and reused names remain with their new owners. All five base
buckets must then be closed. Expected Namespace, global, parent-name, bound
Product-UID and pending thin keys must be absent. Permanent UID evidence and source metadata
are rechecked before recording the retired observation and consuming its key.
Missing or live UID evidence, unqualified retirement, late finalizers or changed
ownership remain queued. A saved retired observation is not a lease; retry
qualifies everything again. Missing source is still unresolved, even with a
permanent UID receipt. No retained envelope, receipt, claim or guard is removed.

Unpublished creation cancellation has a separate negative observation. The
worker requires the exact minimal closed source slot and strictly known
canceled identity, with no accepted permanent UID receipt. Any retained UID
allocation must match its frozen Namespace, name, birth and original operation;
legacy or foreign allocation metadata remains held. Repeated UID/name
boundaries bracket a complete source recheck. An unreleased same-UID name claim,
unknown marker or late change retains the candidate without changing authority.
Another actor can repeat the proof and resume bounded discovery. This does not
qualify a live or retired resource, release claims or certify serving coverage.
It also cannot prove reverse-view absence: an actual thin key must disappear
before its reverse candidate can complete.

Independent read-only UID inventory discovers retained immutable allocations
and permanent acceptance receipts without relying on a source or name claim.
Both use fixed token-range lanes and durable one-key pages through the existing
maintenance worker. Receipt discovery traverses the shared table but skips
other Kinds using only their valid thin identities, without interpreting or
changing their payloads. Missing sources, partial native allocation tuples,
foreign identity and ambiguous receipt state remain queued.

An allocation or acceptance receipt qualifies only against the existing
current source proof. Native allocation Namespace/name/birth and initial
operation/fence metadata must remain exact; receipt live/retired state must
agree. Repeated serial authority reads bracket repeated complete source proof.
The observation distinguishes live, retired and unpublished canceled source
states, with source version/fence and the authority fingerprint. Canceled
evidence can correspond to an allocation, never an acceptance receipt, and
cannot substitute for a live or retired contributor. UID inventory neither
repairs source discovery nor changes allocations, receipts or claims. Unknown
stored fields remain protected, and saved matches are requalified after
interruption or actor replacement. These point observations do not certify
coherent global coverage, authorize cleanup, complete retained-data conversion
or activate serving.

Live ownership-domain correspondence is a separate inventory over immutable
allocations; local source/view or UID matches do not imply it. Read-only proof
requires the current committed Namespace incarnation, a quiet validated
catalog fence and retained Namespace/Repository metadata. Repository-owned
sources also require the exact native live membership and its retained epoch
marker, not merely a Repository row or a legacy index entry. Its epoch cannot
exceed the observed Namespace catalog epoch.

Forward/reverse serial domain snapshots bracket repeated complete UID/source
qualification. Each lightweight source reread requires absent mutation intent
and pending discovery plus explicit live source retirement state and the known
ProductVariant kind/API version. Late source work, unknown type/version or
unknown/contradictory retirement retains the candidate without positive
domain proof, even when its version and fence have not changed.
The bounded frozen Translation identity must also retain its Namespace and
live token/flags; snapshots fingerprint its exact bytes. Malformed, canceled or
invalidated identity remains unverified, and a changed valid identity invalidates
the domain snapshot without exposing its token or changing source authority.
Final lightweight acceptance-receipt and immutable-allocation
checks follow all domain reads without hydrating another resource envelope.
Late retirement, missing receipt/allocation or changed allocation retains work
without positive evidence. Changed or unsettled evidence stays queued without
repairing source, membership or ownership. Saved matches are requalified after lost
acknowledgements or actor replacement. Retired and canceled sources receive a
distinct non-live classification, never a live-domain match. A retained,
terminating domain can still correspond to an accepted live source: this
observation is not permission for new writes, cleanup or serving. Complete
permission-domain coverage and coherent activation remain unimplemented.

For a positively nonretired, typed source, including a visibly terminating
source, the worker can repair drift in its derived discovery buckets. The
current Namespace incarnation, quiet catalog fence, exact assigned name claim
and optional SKU claim must agree with the source UID and birth. Retained closed
claims still protect their assigned resource; closure is not evidence that a
name or SKU is free. Namespace/claim proof is reread, and generation plus UID
proof is rechecked before an exact source CAS changes only the four discovery
buckets. Repository-owned sources additionally reuse the current Namespace and
Repository metadata reader: both domains must exist, agree on Namespace, and
have no deletion timestamp or deletion intent. Namespace/Repository versions,
status, deletion and Namespace commit metadata are captured and reread in reverse
order before the CAS; changed or unproved domain evidence retains the candidate.
The CAS pins source identity/version/fence, assignment, lifecycle,
spec, status, ownership, repository, SKU and envelope type as well as old buckets.
Missing expected buckets and stale Product-UID discovery converge through
the synchronous views, without changing accepted source fields or creating
authority. Bound sources derive Product-UID discovery only from their accepted
stored binding; unbound sources clear it. Repair never chooses a Product or
attaches, detaches or retargets the source, and does not qualify the current
Product or its lifecycle head. Actual thin keys and final lightweight source
proof are still checked before recording a match. Interrupted repair retains the
candidate; a lost acknowledgement rechecks the applied state.

During an unverified generation's verification phase, a missing expected live
thin key can also trigger a bounded refresh when all source buckets already
match. The worker conditionally clears and restores that source's discovery
buckets, requiring fresh ownership/domain/UID/generation proof for each CAS.
This forces actual synchronous view deletion and recreation rather than relying
on a same-value write. Both steps preserve every authored and lifecycle value.
Interruption leaves only derived drift on the existing durable candidate;
another actor can requalify and restore it. New Namespace work, changed source
or unknown evidence prevents unsafe restoration. This live-source path does not
run in a serving generation, repair retired orphan keys or certify global
completeness.

The same unverified verification phase can refresh expected orphan thin keys
for a positively permanently retired source whose buckets are already closed.
The worker conditionally opens and closes only its five derived discovery
cells, including pending. Each CAS requires the exact captured source and fresh
permanent UID/locator plus generation proof. The accepted retirement, envelope,
binding, claims and lifecycle remain unchanged, even while temporary thin keys
exist. Actual expected-key absence and repeated claim/source proof precede a
retired match. Lost opening acknowledgement leaves only derived drift for the
durable candidate to close on another actor; changed source or permanent UID
evidence blocks unsafe closure. Read-only checks and other generation phases
never pulse. This forward refresh does not repair wrong-bucket orphans or certify
serving/global completeness. Activation must fence in-flight refreshes and other
derived repairs; sampled generation checks are not a cross-partition lease.

Visible termination retains discovery until permanent retirement. Derived repair
preserves the deletion timestamp and every finalizer, including foreign
finalizers, and never completes deletion or revives the resource. Captured
deletion/finalizer changes fail the exact CAS. A permanent UID receipt cannot
qualify this live-source path.

The worker independently traverses all five thin source views in 64 token
ranges per view, using the view's bucket partition token rather than the
authority's compound-key token. It persists one thin key, its exact bucket and
the continuation before hydration. A separate reverse turn reuses the same
source, immutable UID and actual-view checks, then verifies that the discovered
key still exists and matches the current source's bucket. Repair that moves a
key is acknowledged only after observing that exact old key's absence.
During the unverified verification phase, a positively qualified retired source
also permits a bounded reverse refresh of an exact discovered wrong-bucket key.
The worker conditionally opens only that bucket's derived cell, then closes
discovery, using the same complete source and fresh permanent UID/generation
guards. Source retirement, receipts, binding and ownership remain unchanged.
Interrupted opening resumes through ordinary retired drift repair; newer
source intent or contradictory UID proof remains protected. The old key's
actual absence yields only a view-absence observation, never source or serving
certification. Live wrong-bucket orphans, canceled sources and missing or
unqualified authority do not receive this retired pulse.
Qualified live sources instead permit an exact non-pending wrong-key pulse:
only the discovered listing cell is changed, then expected discovery is restored.
Both conditional writes repeat current Namespace incarnation, quiescent catalog
fence, name/SKU ownership, applicable Repository domain and live UID/generation
proof. Interrupted opening leaves ordinary listing drift for the durable
candidate to repair on another actor. New source intent, Namespace work or
contradictory UID proof blocks restoration without changing accepted authority.
Live pending orphans remain held: opening pending discovery without durable
mutation ownership could make interrupted recovery unsafe. Neither pulse grants
source, ownership or serving evidence; completion still requires actual old-key
absence, and activation must fence in-flight repairs.
Already-absent keys receive a view-absence observation without a source version
or fence; this does not prove source absence. Dangling keys with missing or
invalid authority, conflicting routes and unproved repairs remain queued.
The reverse scheduler reuses 321 fixed discovery checkpoints plus at most one
bounded companion observation per lane. A blocked lane does not stop the other
views or ranges. Forward and reverse work execute sequentially within the
existing bounded projection turn, retaining at most one hydrated envelope at
a time. Their generation, view, shard and candidate scopes cannot be exchanged.
Lost acknowledgements and competing actors recheck rather than trusting saved
observations.

Independent ownership inventory also pages name, SKU, combination and relation-
head authority tables and their thin views, with 64 actual partition-token
ranges per family. It persists one thin key before reading ownership; reverse discovery
includes unexpected bucket prefixes rather than enumerating only expected owner
buckets.
Separate observation turns require valid current authority, its expected route
and applicable actual thin key, then reread the complete snapshot unchanged.
A fingerprint records only this physical correspondence. Combination observations additionally
validate canonical bytes/hash and include the complete slot in the fingerprint;
closed negative slots remain present without implying usable permission or
contributing-source qualification. Combination keys retain their Namespace,
Product UID and hash scope; they cannot become name/SKU work.
Head observations retain exact Namespace/Product identity, validate the
phase-derived pending route and compare the actual view's epoch/operation
with captured authority. Their fingerprint covers every stored head field,
including nullable intent/coverage and the pending bucket. Quiescent heads
are discovered in authority even without a pending-view route. Malformed heads,
unexpected routes and captured changes remain protected; no head count,
intent, epoch or coverage is repaired or released by inventory.
An absent exact entry records no owner fingerprint. Malformed owners/canonical
data, wrong buckets, missing owners/keys and captured changes retain bounded,
delayed retry work without clearing or repairing authority. Replacement actors
recheck even a saved physical match,
and changed generation/coverage prevents consuming old work. The shared scheduler
also traverses the three claim authorities in separately scoped contributor
lanes. A contributor match requires the exact owner's UID locator and birth,
complete live or retired source qualification, and the source's assignment of
that name, SKU or Product-scoped canonical combination. It then rereads the
complete owner and finally repeats UID and source-version/fence qualification.
Its observation records the source identity, version, fence and retirement
state separately from the physical fingerprint. Only a closed combination
assigned to its positively retired source can receive retired contributor
evidence; physical negative inventory alone remains insufficient. Aliases,
missing sources, ambiguous UID proof and captured changes stay protected.
Replacement actors repeat the proof even after a saved match or lost
acknowledgement.

When contributor proof cannot be established, the same lane may instead
observe an exact, known native closed claim permission. Repeated complete
physical fingerprints and a final owner reread must agree. The separately
typed observation records only the denied UID, birth, operation and opaque
fence digest; it does not invent a source or assert source absence. This lets
unstarted closed permissions remain discoverable without pinning a lane
forever. It cannot replace a contributor, free the key, release ownership or
certify serving. Retired combination contributor proof is still preferred
when independently established. Unknown closure formats/proof fields,
changed owners and real read failures remain protected. Saved negative
observations are requalified after lost acknowledgements or actor replacement.
The new private proof/outcome requires matching coordinated initial-alpha
binaries, not older development actors.

For a bound source, the name-contributor lane also qualifies its exact Product
head and current parent. The head must be stable or terminating, with unchanged
complete physical correspondence; the parent's Namespace, name, UID and version
must match the source's binding and owner reference. A blocking child requires
a positive head blocker count; a nonblocking child may match a zero count.
The observation separately records the bound state, head identity/epoch/phase,
blocking flag/count, head fingerprint and lightweight parent proof. Repeated
child/head/parent qualification surrounds the final name-owner check, followed
by the final source UID/metadata check. Missing, changed or unresolved child
evidence retains delayed retry work without changing authority. This point
correspondence does not prove the exact blocker count or head-to-child
completeness, and does not qualify pending child operations.

A separately scoped head-authority traversal qualifies current parents of
stable or terminating heads and heads holding pending child operations.
Pending child heads additionally decode the exact frozen intent: its Namespace
must match the current parent's Namespace, and its captured terminating state
must agree with parent deletion state. These checks do not complete the child
operation. The traversal reuses strict Namespace incarnation, Product
UID/birth, name-reservation, live UID/retirement and version checks, without
reading the Product spec, body or status. Complete lightweight parent metadata
snapshots bracket a fresh complete head fingerprint check, followed by a final
serial head check after all Product reads. A changed or newly unreadable head
cannot retain parent proof; actual read failures remain observable errors.
The head phase and parent deletion state must agree. Parent observations retain
exact identity, name, version and a separate metadata fingerprint; they cannot substitute for
physical or claim-contributor observations. Another actor repeats this proof
after interruption. Missing or changed parents remain queued, and parent-owned
mutations still require their distinct domain qualification.
A parent match does not establish child contributions, count accuracy or
permission to delete.

Private native parent recovery also runs through the shared maintenance worker.
A separate durable continuation pages one candidate plus lookahead from the
existing 64-shard pending-head view, with at most one parent recovery attempt
and a two-second budget per turn. Thin discovery validates pagination keys and
their shard, not authority. Only the selected candidate is qualified; malformed
lookahead authority cannot prevent a healthy candidate from running. The worker
rereads the exact head epoch and operation before using the existing
source-clock and complete-envelope guards:
an unpublished writer is fenced before release, and proved committed status,
authored updates, termination or retirement are preserved. Unknown frozen
intent fields remain protected rather than being interpreted as an older
operation. Failed operations, including malformed heads,
retain their heads while continuation advances to other keys and eventually
revisits them. Invalid discovery keys that cannot safely support pagination
hold the affected page; invalid derived continuations restart without changing
authority. Lost
checkpoint acknowledgements and replacement actors repeat guarded recovery.
Variant-owned child operations are not taken over by this parent lane.
This resumption does not certify projection coverage or complete unrelated
Namespace, Repository, Translation or outgoing-owner cleanup.

For a removed head, the same parent role separately qualifies retained retired
Product metadata. It requires the exact retired permanent UID receipt and
source location, a retired source with the head's version and frozen Namespace
UID, a deletion timestamp and no finalizers. The head must have zero blockers
and its recorded serving coverage marker. Mutable name ownership, the old UID
locator and current Namespace name bindings cannot substitute for that
historical identity; spec, body and status remain unread. Repeated metadata
proof brackets the complete head check. The observation explicitly marks a
retired parent, which cannot qualify live child or live-head count evidence.
Missing retained authority without exact closed removal evidence remains
protected. This is not complete retirement-domain closure, count certification
or permission to remove retained data.

Native parent removal retains a versioned frozen removal record in the existing
head intent cell before source cleanup. It binds the closed head epoch,
Namespace incarnation/name, Product UID/name/birth/version, source identity and
image digests. The operation ID and pending-view route remain empty: this is
closed authority, not a pending writer. After source cleanup, the parent role
requires that record, a matching permanent retired UID receipt and repeated
exact source absence around the complete head check. The observation explicitly
marks the source absent; neither absence alone nor a missing old locator grants
positive evidence. Changed receipts, reappearing sources and missing or invalid
closed authority stay protected. Earlier removed heads without that record
still need retained source evidence; recovery never invents their history.
Coordinated initial-alpha activation must exclude older development binaries
that reject the new closed-head format. This proof does not certify cleanup of
Namespace, Repository, Translation or other ownership domains.

A further independent head role folds the existing Product-UID child view
across its 64 logical shards. It persists one thin source key before hydration,
qualifies its exact source/UID/claim/view and Product binding, and counts only
blocking owners. Each discovery turn reads at most 16 thin keys or empty shards;
each qualification hydrates at most one source envelope. Durable progress
retains the partial count, shard and exact keyset continuation, including
equal-birth children in the same bucket. Repeated matching parent/head proof
pins the whole fold to unchanged metadata and a complete head fingerprint.
A completed count match requires all shards and the exact head blocker count.
Removed heads use historical retired-parent proof and require an exact zero;
that proof cannot qualify a live head. Every discovered source still needs its
full identity, claim and view proof. Only live blocking owners count: a live
blocking child under a removed head is a discrepancy, while nonblocking or
fully qualified retired sources contribute zero. Unproved source retirement
or unreleased claims retain retry work. Stale retired-source view entries use
the existing guarded derived-key cleanup, not authority deletion.
Lost acknowledgements cannot count a source twice, and an interrupted final
match starts fresh qualification. Changed heads restart the fold; missing,
unverified or misbound children and count mismatches stay protected.
No head count or other authority is repaired. This is correspondence with the
discovered view, not independent global source coverage or usable absence
evidence; complete coverage and final cutover verification are still required.

The claim scheduler reuses 1,025 fixed discovery checkpoints and at most one
bounded companion per lane within the same projection deadline and operation
budget. Failed lanes
retain their work while the scheduling anchor continues to other ranges;
rotation is not coverage progress. The three additional authority traversals
keep contributor evidence independent from physical inventory, without new
tables or runners; the additional head traversals independently record current
parent and child-count correspondence. Each observation still hydrates at most
one source envelope.

This is point correspondence checking, not complete projection certification.
General discrepancy repair without qualified domain/ownership proof,
complete negative-permission domain coverage and independently covered reverse
head-to-child completeness,
parent-mutation and complete removed-head domain qualification,
pending intent-domain verification, view
rebuild, retained-data conversion and serving coverage remain unimplemented.
Unproved ownership stays queued;
missing authority is never recreated or treated as permission to discard work.
Neither a saved match nor an empty native range can release lifecycle
ownership or activate native serving.

The additive owner column preserves existing migration checksums, applied
ledgers and legacy fence rows. Interrupted column additions resume only with
matching unfinished ledger progress and exact column/type proof; recovery also
completes the ledger when that addition was the final statement. Legacy unknown
pending fences are not automatically repaired by this change. Coordinated alpha
activation must exclude older development binaries that do not preserve owner
metadata. This capability requires an existing source; initial creation, full
domain cleanup, retained-state conversion and public orchestration remain
unimplemented.

### Projection audit, repair, and capacity validation

The operational CLI compares authoritative Namespace, Repository, Product,
CategoryTaxonomy, Collection, and ProductVariant rows with their query
projections:

```bash
cd gitstore-api
GITSTORE_API__DATASTORE__SCYLLA__HOSTS=127.0.0.1:9042 \
  go run ./cmd/server gitctl scylla-projection-audit
GITSTORE_API__DATASTORE__SCYLLA__HOSTS=127.0.0.1:9042 \
  go run ./cmd/server gitctl scylla-projection-repair --dry-run
GITSTORE_API__DATASTORE__SCYLLA__HOSTS=127.0.0.1:9042 \
  go run ./cmd/server gitctl scylla-projection-repair --confirm
```

Plans are stable JSON. Apply checks authoritative identity/resource version,
uses conditional projection mutations, and performs a post-repair audit. Never
reuse an old plan after a concurrent-writer error; audit again. Full operator
procedure: [`runbooks/scylla-projection-repair.md`](runbooks/scylla-projection-repair.md).

The capacity test is intentionally opt-in and requires a dedicated preloaded
Scylla environment:

```bash
cd gitstore-api
SCYLLA_TEST_ADDR=127.0.0.1:9042 \
GITSTORE_SCYLLA_CAPACITY_RUN=1 \
GITSTORE_SCYLLA_CAPACITY_PRODUCTS=5000000 \
go test -tags scylla -run 'TestScyllaCapacity' -count=1 -timeout 30m \
  ./internal/datastore/scylla
```

It asserts the 100 MiB partition ceiling, 10 MiB hot target, bounded page
limits, sustained projection mutation, and two independent clients. Add
`GITSTORE_SCYLLA_CAPACITY_SOAK_DURATION=2h` only for a scheduled soak.

## Git And Admission Flow

The API is the Git Smart HTTP front door. The Rust Git service is gRPC-only storage and transport.

1. A Git client clones, fetches, or pushes to `http://localhost:9000/{namespace}/{repo}.git`.
2. `gitstore-api` resolves `{namespace}/{repo}` to the stable repository ID stored in the datastore.
3. `gitstore-api` forwards Git transport work to `gitstore-git-service` through `GitService` gRPC.
4. During receive-pack, `gitstore-git-service` stages objects in quarantine and runs enabled hook phases.
5. In the blocking pre-receive phase, `gitstore-git-service` sends frontmatter resource blobs to `gitstore-api` via `CatalogService.ValidateResources`; when a resource is removed, it additionally sends the old and proposed trees to `CatalogService.ValidateResourceDeletions`.
6. If validation passes, refs are updated and the push succeeds.
7. In the post-receive phase, `gitstore-git-service` calls `CatalogService.AdmitResources` with repository ID, ref name, old commit SHA, and new commit SHA. New callers populate `new_commit_sha`; the deprecated `commit_sha` tag remains reserved for mixed-version decoding only.
8. `gitstore-api` compares old/new resource identities, applies admission checks, and creates, updates, or deletes hydrated records in the datastore. Signed changed-path callbacks read the affected blobs directly instead of enumerating the whole repository. If a newer push has advanced the ref, a delayed callback can still project an unchanged manifest that remains at the current tip; changed or removed manifests and stale deletions are skipped. Delayed creates remain create-only through the atomic datastore write: an identity materialized by another replica is preserved, including its content and provenance, and create conflicts are skipped. Current create replays that converge an existing identity require UPDATE authorization as well as CREATE authorization. Authorization is checked again; independent Product and Category upserts verify their complete manifest at the live tip so unrelated pushes do not require a globally idle branch, and non-Namespace resources retain their original accepted source revision. Git read failures fail admission rather than implying a deleted manifest. Product and Category denial-status retries require the original source commit to remain the tip so an older denial cannot replace a newer accepted status.
9. `gitstore-controller-manager` reconciles controller-owned status and operational follow-up through the API.

The native Git service retains at most 64 reusable gix repository handles, with object-index slots sized by gix for each repository to avoid repeatedly discovering pack indexes for short operations. Ref advertisements read HEAD as a reference without loading its object. Post-receive index discovery and tree reads use the blocking pool so RPC streams can continue. Ref reads remain disk-backed; authorization and repository locks still apply on every request. Configuration changes and repository deletion invalidate cached handles. Small quarantine packs use a request-local gix object-memory view, capped at 64 objects, 2 MiB of pack data and 8 MiB of decoded object content, with an 8 MiB decoder allocation bound. Accepted small packs are published as loose objects within the same bounds, avoiding a new pack index for each incremental push. Larger packs use separate disk-backed object stores and remain packed on acceptance. Neither path retains rejected objects in live cached mappings. Unchanged resource blobs do not trigger deletion preflight when a push adds another file. Nonrecursive listings read only the requested level, so resolving a ref does not traverse descendant trees.

The pre-receive phase is intentionally stateless and blocking. Admission can use datastore state and is allowed to complete asynchronously relative to the Git client acknowledgement.

Admission identity is `apiVersion`, `kind`, resolved namespace, and `metadata.name`; the Git file path is stored as provenance only. A path move with the same identity preserves `metadata.uid` and only increments `resourceVersion`. Spec/body edits increment both `generation` and `resourceVersion`. Deleting a resource file removes the stored identity; adding the same identity again later allocates a new UID.

Synchronous `updateRepository` authoring uses the same complete-manifest fence
when another path advances the namespace system branch. Its status-conflict
retries recheck authorization and the current manifest, retain the accepted
source revision, and reject changed, removed or unreadable content. Updating
one Repository therefore does not require other Repository authors to leave
the shared branch idle. Creates and deletions retain their existing stricter
revision checks.

Post-receive admission cannot reject an already accepted Git push. Known
Variant option-membership and static-pricing failures are checked before
resource projection or SKU reservation. These rejections preserve prior
admitted state and claims and return an explicit admission failure, not a
log-only skip. Datastore uniqueness conflicts and operational failures also
prevent a success acknowledgement; they do not roll back the accepted Git
commit. Retained admission work can retry after the underlying failure is
resolved.

## Controller Manager Runtime

`gitstore-controller-manager` provides the shared runtime for level-triggered controllers.

Runtime pieces:

- Work queues keyed by kind, namespace, and name.
- Worker pools via `pond`.
- Retry and backoff via `cenkalti/backoff`.
- Quarantine for poison items after repeated failures.
- Panic capture with stack traces.
- Per-kind health statistics.
- Collector-routed OTLP metrics, operational logs and traces when enabled.
  See [telemetry configuration](configuration.md#telemetry-and-api-utilities).
  Metrics originate from SDK instruments, including runtime and gRPC sources;
  compatibility scrapes use SDK collection. See the contributor
  [metrics inventory](implementation/041-sdk-native-metrics.md) for signal contracts.
- Paged GraphQL lists and `graphql-transport-ws` watches per registered kind
  (`internal/checkpoint`, `internal/listwatch`). Production runners persist
  projections, replay cursors, work, retry deadlines and quarantine in
  `<Kind>.disk` stores. They resume after replacement or relist after cursor
  expiry; legacy JSON snapshots are not loaded. Keep a separate checkpoint
  root for each concurrent process.

HTTP surface on port `5001`:

| Route                                                          | Purpose                                                              |
|----------------------------------------------------------------|----------------------------------------------------------------------|
| `GET /health`                                                  | Returns `ok` or `degraded` based on stalled workers and poison items |
| `GET /metrics`                                                 | Compatibility diagnostics; the collector topology does not scrape this route |
| `GET /controller/v1/poison/{kind}`                             | List quarantined items for one kind                                  |
| `GET /controller/v1/poison/_all`                               | List all quarantined items                                           |
| `POST /controller/v1/poison/{namespace}/{kind}/{name}/requeue` | Requeue one poison item                                              |

## Module Notes

### `gitstore-api`

Purpose:

- GraphQL API and Relay-style schema.
- Authentication and JWT sessions.
- Namespace and repository control plane.
- Git Smart HTTP handler.
- CatalogService gRPC server for push validation and admission.
- Datastore abstraction and backend implementations.

Important directories:

| Path                   | Purpose                             |
|------------------------|-------------------------------------|
| `cmd/server`           | API entrypoint                      |
| `internal/app`         | Runtime composition                 |
| `internal/admin/graph`       | gqlgen resolvers and generated code |
| `internal/githttp`     | Smart HTTP front door               |
| `internal/gitclient`   | GitService gRPC client              |
| `internal/cataloggrpc` | CatalogService gRPC implementation  |
| `internal/datastore`   | Datastore abstraction and backends  |
| `internal/validate`    | Frontmatter resource validation     |

Commands:

```bash
make api
cd gitstore-api
go test ./...
go generate ./...
```

### `gitstore-git-service`

Purpose:

- Own bare repository storage.
- Serve GitService gRPC operations for repository lifecycle, ref advertisement, receive-pack, upload-pack, file reads, commits, deletes, and tags.
- Run receive hook phases and call the API CatalogService.

`ListFiles` returns each regular or executable file's uncompressed blob byte
length in `FileEntry.size_bytes`, including zero for empty files. General
listings use object headers rather than loading complete blob contents; missing
or invalid blob objects fail the listing rather than appearing as empty files.
The bounded recursive RBAC listing retains its content validation.

Fetch negotiation acknowledges only offered commit objects present in the
repository, using the client's single-ACK, `multi_ack`, or
`multi_ack_detailed` mode. Unknown objects and non-commit objects are not
common commits. Negotiation responses end at their ACK/NAK packet; a completed
negotiation sends a final ACK before the pack when a common commit is known.

Important directories:

| Path                | Purpose                                               |
|---------------------|-------------------------------------------------------|
| `src/grpc`          | Tonic GitService server                               |
| `src/git`           | Repository and pack protocol logic                    |
| `src/git/hooks`     | Receive hook pipeline, validation, admission callouts |
| `gen`               | Generated Rust proto bindings                         |
| `tests/integration` | Rust integration tests                                |

Commands:

```bash
make git
cd gitstore-git-service
cargo test
cargo test --test integration
cargo build --release
```

### `gitstore-controller-manager`

Purpose:

- Shared controller runtime.
- Level-triggered reconciliation primitives.
- Health, metrics, and poison-item management API.

Important directories:

| Path               | Purpose                           |
|--------------------|-----------------------------------|
| `cmd/controller`   | Controller manager entrypoint     |
| `internal/manager` | Runtime registration and dispatch |
| `internal/queue`   | Work queue                        |
| `internal/worker`  | Worker pool                       |
| `internal/retry`   | Backoff and quarantine            |
| `internal/health`  | Health and metrics handlers       |
| `internal/api`     | Poison-item API                   |
| `tests/contract`   | Runtime contract tests            |
| `tests/integration`| End-to-end scenario tests (real Manager + Runner + Store wired together) |

Commands:

```bash
make controller
cd gitstore-controller-manager
go test ./...
```

Conditional recovery procedures are listed in the [operations index](runbooks/README.md):

| Guide | Symptom |
| --- | --- |
| [Controller recovery](runbooks/controller-recovery.md) | Growing backlog, expired cursor, or quarantined work |
| [Watch and status diagnostics](runbooks/controller-watch-status.md) | Watch disconnects, journal readiness, or sustained status conflicts |
| [Controller authentication](runbooks/controller-auth.md) | Credential enrollment, renewal, or revocation failure |

## Generated Schema And Proto Workflow

### GraphQL

Schema files live in [shared/schemas](../shared/schemas/). gqlgen configuration lives in [gitstore-api/gqlgen.admin.yml](../gitstore-api/gqlgen.admin.yml).

When schema changes:

```bash
cd gitstore-api
go generate ./...
go test ./...
```

Generated files are under `gitstore-api/internal/admin/graph/generated` and `gitstore-api/internal/admin/graph/model`.

`Product.productVariants` uses the datastore's exact bound-Product-UID page
capability, not a hydrated family selected by authored parent name. The service
bounds requests to 250 items and the connection preserves backend Namespace/
parent-scoped cursors for forward and backward continuation. Missing paging
capability or item cursors returns an error, without a whole-family or legacy
cursor fallback. This resolver bridge does not activate native projection serving.

The API datastore wrapper shares 32 concurrent Variant operation slots across
CRUD, guarded mutation/lifecycle/relation calls, pages and composed recovery
turns. It passes at most
five-second contexts to ordinary operations and two-second contexts to current
parent reads, preserving earlier caller deadlines. Exhaustion is an explicit
unavailable result before backend entry; canceled callers do not enter storage.
Admission tokens remain retained when a later commit cannot obtain capacity.
Backend return releases the slot, including cancellation and error returns.
The composed native maintenance turn also has a ten-second context budget,
retaining its existing two-second lane budgets and earlier caller deadlines.
The decorated maintenance entry point obtains the same operation capacity before
entering recovery, so maintenance cannot bypass the API's shared concurrency cap.
Whole-turn expiry prevents later lanes from advancing discovery; retained progress
remains available to another actor's fresh recovery turn.

The native backend shares that same 32-slot admission with direct name/SKU and
combination claim reserve/read/inventory, ownership, retained-claim replacement
and conditional closure primitives. These primitives cap their contexts at two
seconds without extending caller deadlines. Serial nested calls reuse admission;
parallel branches require separate capacity. Release is idempotent, and released
contexts cannot retain admission. Overload is refused before claim storage,
without changing accepted source or claim evidence. This does not yet cover every
private native orchestration or CAS budget.

Native Variant source authority, identity/UID and protected-metadata reads,
initial identity/source publication, initial cancellation/sealing, and authored,
attachment, discovery, status, termination, retirement and source-token CAS
primitives use that same admission and two-second dependency bound. Full-capacity
or canceled preflight stops before authority access; nested operations retain
the earlier caller budget. Source closure CAS, closure-fact reads and claim-source
locator reads also share that admission and dependency bound. The synchronous
unstarted-mutation closure has a five-second budget; detached preparation
snapshots remain non-leases. Native relation-head reads/CAS, exact parent
metadata/options and Namespace UID correspondence reads share the two-second
dependency bound. Single, page and no-op parent proofs hold one shared admission
across their full read interval; empty pages require no admission. Namespace
owner reservation, handoff and recovery also share the same pool, retaining
their two-second deadline. Downstream Namespace mutation, source-clock, target
and relation facades, including unstarted clock/target closure, use that same
admission before storage. Read-only preparation snapshots do not retain or
extend an admission lease. Guarded Product parent preparation, publication,
completion and recovery also use the shared two-second budget. Overloaded
publication retains an accepted parent head for fresh-actor recovery and does
not apply rejected content. Automatic maintenance shares admission across its
ten-second composed turn and two-second Namespace, initial-claim, parent and
projection lanes. Serial lanes reuse the admitted turn; overload leaves durable
cursors unchanged for another actor. Remaining private orchestration adapters
are not yet fully covered.

Forward claim maintenance repairs missing or incorrect discovery buckets on
valid legacy name, SKU and combination grants using an exact before-image
comparison. Only the derived bucket changes; owner format, canonical selections
and write fences are preserved. Repair retains the work for a fresh
correspondence check. Malformed owned or closed grants remain held rather than
being upgraded.

Forward head verification similarly repairs missing or incorrect pending routes
and clears stale routes on quiescent heads. Its conditional update compares all
raw head cells, including nullable intent and coverage fields, without advancing
epochs or changing counts, ownership or lifecycle state. Unknown head formats
remain held, and repaired routes require fresh head/view verification.

Before retained-authority cutover, native UID and retirement-receipt verification
also compares any original ProductVariant row with the shadow's complete shared
envelope. Nullable cells, large integer generations and opaque source/status
text remain exact. A mismatch or an original that changes, appears or disappears
during verification retains work without a positive UID proof. These bounded
reads rewrite neither row. An absent original is not a conversion, journal-drain
or serving certificate; verified cutover and native public activation remain
unimplemented.

An independent legacy-primary maintenance lane pages the original table directly,
including rows with no UID locator or native shadow. It persists the full
Namespace/birth/UID key and continuation, and consumes a row only after exact
retained-envelope and native UID correspondence, or a fresh physical absence
check. Missing or conflicting authority remains unfinished with bounded retry.
Neither discovery nor consumption rewrites source or certifies global conversion;
preserved originals still require a verified retained-authority cutover.

Retained UID/receipt and independent-primary correspondence reads complete
stored envelopes, not a selected subset of columns. Unknown original or shadow
cells, including nulls, remain held. Only declared native-only shadow columns
are excluded from the legacy comparison; nullable legacy cells, integer tokens
and opaque authored values must still match. Later schema drift invalidates the
captured proof without rewriting either primary.
UID allocation and receipt snapshots also require exactly their declared
columns before scanning nullable owner fields. Unknown owner columns cannot
authorize a copy or positive UID proof; additions after capture invalidate the
snapshot rather than being silently ignored.
Native identity-location and parent-status receipt reads reuse these same
closed snapshots, so unknown counterpart authority cannot bypass verification
through a narrower lookup. Missing receipts and nullable owner fields retain
their existing unknown/held behavior.
When native allocation ownership is present, its Namespace incarnation, name,
operation and fence must form a complete canonical header. Identity, source,
retirement and current-parent checks reject partial headers or ownership that
does not match the source's frozen incarnation/name. Ordinary legacy locators
with no native header remain supported without inventing ownership.

Private retained-source initialization now conditionally copies one legacy
envelope under an explicit maintenance-window/drain prerequisite record, current
coverage and source/target table identity/version fences. It preserves nullable
cells, integer generations, opaque spec/status text, metadata and origin fields.
A copy-epoch storage fence identifies resumable initialization and refresh; Namespace,
binding, intent and discovery fields remain unset, so the row cannot supply
positive native UID evidence. Existing UID/grant authority is not rewritten.
Foreign shadows and changed source, locator, window or schema are held.

This initializer does not establish writer exclusion or CDC drain: its
prerequisite record must come from trusted coordination, for which no production
workflow is yet exposed. A copied row remains unreadied after interruption,
and fresh actors can resume an unchanged snapshot without rewriting it. A shadow
owned by the same copy epoch can refresh its legacy cells to a newly captured
original only while native authority and discovery fields remain unset. The
conditional update compares every captured shadow cell, including nulls and
the copy fence; foreign, changed or disappeared shadows are not overwritten.
Refresh retains copy ownership and does not adopt native authority.
Private copy traversal reuses one-row physical token pages across 64 shards and
bounded CAS checkpoints. Each turn discovers or copies one source; missing UID
locators remain held, while other shards can progress. Progress binds the exact
window record, generation and schema, and a changed handoff restarts traversal.
Exhausted lanes rescan periodically; saved progress is not census or serving proof.
The existing native maintenance worker now schedules copy, identity, lifecycle
and provisional-claim traversal automatically only under that explicit closed handoff.
One persisted round-robin slot runs within a one-second share of the existing
two-second projection turn. Scheduling advances before work, so interruption,
held evidence or a lost scheduling response cannot monopolize a lane or
acknowledge its pending source. Window, generation and schema guards bracket
the schedule CAS; a changed handoff restarts scheduling without consuming
old-window work. Without a handoff, no retained scheduler is initialized.
This hook does not create a maintenance window or attest writer/CDC drain.
Legacy Scylla ProductVariant create/update/delete ingress now uses the shared
two-second backend admission budget and checks for the handoff before source
preparation or catalog coordination. A present valid handoff refuses authoring;
a malformed handoff remains a repair hold. Without a handoff, existing legacy
authoring remains available. An explicit private `QUIESCING` handoff can establish
the ingress barrier before drain evidence exists. It carries no writer-stop/drain
timestamps or drain digest, and cannot prepare a copy or initialize retained
copy, identity, lifecycle or claim traversal. Only the closed `COPYING` handoff
permits that work. A changed handoff
revokes captured copy permission. Neither phase is synthesized automatically.
An explicit private establishment adapter can conditionally create the ingress
barrier under current generation and source/target schema evidence. It cannot
overwrite another or already-advanced handoff. Same-operation retry, including
after a lost response, verifies the existing barrier without rewriting it.
This adapter neither certifies drain nor starts retained work.
Namespace and Repository authored metadata updates check retained write
admission before proceeding and again immediately before their authority CAS.
QUIESCING and COPYING hold those updates; malformed or future control remains
a repair hold. The shared Repository authority boundary also holds Namespace
mapping publication that needs an authority rewrite. Already-committed mapping
recognition retains its existing read-only behavior. Collection authoring and
ordinary updates without a handoff remain available. These point checks do not
revoke issued writes or cover every domain creation, lifecycle, projection or
recovery path, and do not certify domain drain.
Committed Repository Namespace moves also check recovery admission before
destination listing insertion and stale-source listing deletion. COPY/future
control preserves the accepted Repository authority and remaining projections.
Interrupted publication retains its catalogue repair fence; accepted authority
is not rolled back. QUIESCING permits the existing projection recovery helper
without rewriting authority, but projection visibility alone does not qualify
repair of a protected generic catalogue owner. Ordinary absent-handoff moves
remain available. Other creation/publication/repair writers and coherent drain
remain separate scope.
Namespace deletion marking checks the same write admission before catalogue
reservation and at its separate lifecycle authority CAS. Direct marking and
updates that introduce a deletion timestamp or intent are held by either phase,
including a barrier observed after reservation. Ordinary marking resumes without
a handoff. This does not cover final removal or cleanup recovery.
New Namespace and Repository creation also checks retained write admission at
entry and immediately before its initial authority insert. Repository creation
checks before reserving an active Namespace, including the direct active-
Namespace adapter; the existing absent-Namespace creation path is also held.
A late refusal compensates only the attempt's newly owned name/path reservation.
When no authority CAS was issued and path compensation succeeded, even a
future-control repair hold releases the admitted Namespace reservation.
Other repair-required publication or compensation failures retain their fence.
The shared Repository Namespace-reservation CAS also checks write admission on
each attempt. A barrier observed after entry cannot increment the watched
Namespace's Repository epoch or pending count; future control remains a repair
hold without minting a reservation. Existing release behavior is unchanged.
Ordinary creation without a handoff remains available. These checks do not fence
every already-admitted publication, mapping, cleanup or recovery write.
Already-inserted Namespace creation also checks recovery admission before its
catalogue-fence initialization, listing publication and watch-visibility commit.
COPY/future control refuses these positive stages and uses existing negative
compensation to remove the attempt's hidden authority and owned name/listing.
Any previously initialized empty catalogue fence remains unchanged.
The false watch marker keeps the staged Namespace hidden from API/bootstrap
reads; no accepted Namespace is rolled back by these refusals. QUIESCING permits
this already-admitted create to finish, while entry still excludes new creation.
Shared catalogue-fence initialization outside this creation path and other
publication/recovery writers remain separate scope.
Forward and reverse Repository mapping reservations now check retained recovery
admission immediately before their conditional inserts. COPY or future control
holds nonmatching reservations without changing mapping cells. Exact matching
reservations return read-only before admission, including under future control,
without rewriting their timestamps. QUIESCING keeps mapping reservation recovery
available. Reverse mapping retargets also check recovery admission at their
conditional update boundary. COPY holds an interrupted rename after Repository
authority has committed, preserving its pending mappings; QUIESCING resumes the
existing saga without rewriting committed authority. A reverse mapping already
at its target remains a read-only no-op. These checks do not exclude new mapping
ingress during QUIESCING or cover all mapping/domain repair.
Public mapping creation now distinguishes a new unowned path from recovery.
Before a nonmatching forward reservation CAS, it rechecks the current reverse
path and Repository authority. An exact reverse path or matching Repository
authority permits recovery during QUIESCING; otherwise both handoff phases hold
new ingress. An existing matching forward reservation remains read-only and
permits admitted reverse completion. Exact complete retries remain read-only
under COPY or future control. New mapping creation without a handoff is unchanged.
Orphan mapping moves and Repository mapping saga target reservations also use
the same ownership check. A new unowned rename target is held by QUIESCING before
reservation, rather than acquired and later compensated after authority refusal.
An already-owned target remains a read-only reservation retry. Matching committed
Repository authority permits a missing target projection to recover during
QUIESCING; remaining reverse publication and old-path cleanup retain recovery
admission. COPY/future control preserves held authority and mappings, including
a missing target that requires repair. Absent-handoff rename remains ordinary.
These are point guards, not issued-CAS revocation or complete drain certification.
Forward mapping deletion and old-path cleanup also check recovery admission
before their conditional delete. COPY preserves pending cleanup and current
forward mappings; QUIESCING resumes an admitted rename without rewriting its
committed authority or reverse mapping. An absent old path is a read-only retry.
Negative target-reservation compensation retains its separate conditional
release path, so refused creation can release its temporary target.
Positive reverse mapping deletion likewise checks recovery admission before
its conditional delete; an absent reverse mapping is a read-only retry.
Newly-created reverse-reservation compensation retains a separate conditional
release and cannot remove a replacement path. Other direct cleanup writers and
complete private/domain drain remain separate scope.
Repository rollback deletion and guarded completion also check recovery
admission before catalogue reservation, before direct cleanup and at their
authority-write boundaries. COPY/future control observed before cleanup preserves
authority, mappings and projections; QUIESCING permits admitted removal.
A rollback refused after projection cleanup restores its projections. Completion
refused after cleanup retains authority and its catalogue repair fence when
visibility cannot safely be restored under COPY. These are point checks, not
issued-write revocation or complete drain certification.
Namespace rollback and versioned foreground removal also check recovery
admission before catalogue reservation and immediately before the authoritative
delete. COPY/future control preserves Namespace authority and both indexes.
A refusal before reservation leaves catalogue coordination unchanged; a proved
pre-authority refusal releases an admitted reservation even under future control.
Uncertain mutation or reservation-release failures retain their repair fence.
QUIESCING preserves existing removal behavior, including the existing child,
version and finalizer checks. Namespace creation compensation remains separate.
Shared post-authority Namespace cleanup also checks recovery admission before
listing deletion and conditional name release, including cleanup resumed by
Namespace CDC deletion readiness. COPY/future control preserves any remaining
indexes after authority or listing deletion has committed; it does not restore
committed rows. Interrupted deletion retains its catalogue repair fence.
QUIESCING permits CDC visibility cleanup, but that does not certify repair of
an unqualified generic catalogue owner. Negative creation compensation still
releases its own name under COPY. Other CDC/repair writers and coherent global
drain remain separate scope.
New Namespace-owned Variant reservations are also held by either handoff phase,
before missing-fence initialization and before a new-owner CAS. Read-only
same-operation retries retain their existing permission. During QUIESCING,
the existing composed worker can settle preparing and acquired coordinating
work, release its Namespace owner and leave its clock quiet without enabling
new reservations or starting COPY. This is not a coherent global drain census.
Legacy creation, update and retirement also recheck the barrier before
authoritative preparation and immediately before their source CAS callbacks.
Delayed writers that observe the barrier stop without changing source authority.
Failed creation can still compensate its locators; held update/retirement keeps
its existing name locator, and completed projection repair remains available.
These checks do not revoke an already-issued CAS or close cross-partition
read/CAS races. Private repair, domain writers and CDC still require coordinated
exclusion/drain; the full maintenance coordinator must establish those prerequisites.
Shared Translation target recovery checks the handoff on each nonstable
ProductVariant recovery turn. `COPYING` holds that recovery before it can
consume pending work or mint cancellation/retirement evidence; malformed
handoffs remain repair holds. `QUIESCING` permits settlement of admitted work,
and stable-target no-ops and other Kinds remain available. This entry check does
not revoke recovery already past admission or certify complete private repair drain.
Generic source-mutation recovery also checks nonidle Variant clocks before
revoking permission, changing source identity or releasing ownership.
`COPYING` preserves those cells; `QUIESCING` permits the existing conditional
revocation protocol to fence a delayed source CAS and settle its clock.
An idle clock remains a no-op. Per-clock settlement is not a global drain census.
Generic Variant source-clock reservation now checks the retained handoff on
every arbitration retry, before missing-clock initialization and immediately
before claiming an idle clock. `COPYING` refuses the grant without advancing
epoch/owner/coverage; malformed control remains a repair hold. `QUIESCING`
permits source workflows to settle, while other Kinds and absent handoffs keep
their existing behavior. These point checks do not revoke an already-issued
grant or certify complete writer exclusion.
The specialized Namespace-owned Variant clock path applies the same phase
admission during preparation and again when executing a captured grant.
COPY or malformed control preserves the pending source, Namespace owner and
clock cells. QUIESCING can resume the existing owned workflow and recognize
its exact grant on retry. This does not revoke previously issued grants or
replace the remaining coordinated writer/domain drain.
Native initial creation, authored updates, status, termination and retirement
also recheck retained recovery admission immediately before their source CAS.
Initial UID allocation checks the same barrier before its insert. A captured
publication observing COPY or malformed control preserves existing source
authority and cannot allocate a new initial UID. QUIESCING permits the saved
publication to settle through its existing identity/version/fence checks.
These checks do not revoke a CAS already issued or establish complete private
reservation, recovery, domain-writer or CDC drain.
Pending native source-token reservations also check the barrier at their shared
CAS boundary, including Namespace-owned and relation-bound callbacks. COPY or
malformed control cannot mint a new pending source permission; QUIESCING can
resume it, and an independent exact retry recognizes the accepted token.
Unchanged already-pending retries keep their existing read-only semantics.
Unstarted token revocation and committed/abandoned source settlement also
recheck the barrier at their CAS boundaries. COPY or malformed control
preserves idle/null tokens and pending settlement rather than minting revocation
or clearing its work marker. QUIESCING resumes the existing conditional protocol.
These checks do not establish complete private recovery or domain exclusion.
The separate parent-attachment CAS also rechecks admission after its pre-write
hook, for both plain and option/combination-bound attachments. COPY cannot
publish the immutable Product binding from a saved source permission.
Initial source-less cancellation seals check the same barrier before inserting
retired source authority. Holds preserve the source and its claims; QUIESCING
resumes the existing conditional attachment/cancellation protocol.
The shared native discovery-repair CAS rechecks admission after its existing
fault and ownership guards. COPY or malformed control preserves live and
retired source discovery buckets; QUIESCING permits ordinary view repair and
Namespace-owned committed discovery recovery. Already-matched read-only
no-ops remain available. This is a write-boundary check, not proof of complete
private repair or coordinated drain.
Native name/SKU claim release also checks the barrier immediately before
conditional deletion or durable owned-claim closure. COPY or malformed control
preserves exact claim ownership and discovery evidence; QUIESCING permits
retirement and compensation to resume under their existing source and claim
proofs. Already-closed claim retries remain read-only. Claim release exclusion
does not establish complete claim-writer or domain drain.
Native name/SKU reservation checks admission before its insert CAS, and claim
ownership marking rechecks after its pre-write hook. COPY or malformed control
cannot mint native claims or ownership. Retained-copy staging uses the same
reservation mechanism with its captured copy-window, identity, lifecycle,
domain and schema proof rechecked at the CAS boundary; it is not a general
exception to the barrier. QUIESCING resumes native grants and exact retries.
Native reuse of a retained SKU slot also checks admission before replacing
its previous negative permission, for both grants and cancellation.
Absent-slot SKU revocation checks before inserting a durable closed permission.
COPY or malformed control preserves the old owner or absence; QUIESCING permits
the existing conditional protocol and independent retry. These checks do not
certify complete claim/domain drain.
Native combination reservations, absent-slot revocation, retained-slot
grant/cancellation and Namespace-owned closure apply the same write-boundary
admission, after existing pre-write hooks. Shared combination release checks
before deleting a claim or publishing its owned closure. COPY or malformed
control preserves canonical bytes and exact ownership or absence; QUIESCING
resumes existing conditional recovery. Missing, foreign and already-closed
release checks remain read-only. These checks do not revoke already-issued CAS
or certify complete private/domain drain.
The shared native relation-head CAS also checks admission immediately before
bootstrap or update. COPY or malformed control cannot change its epoch,
coverage or pending ownership; QUIESCING permits existing relation and parent
recovery. Already-matched heads remain read-only no-ops. This check does not
revoke issued CAS or certify complete domain drain or safe activation.
New cooperating Product authored, status, termination and removal operations
check write admission before preparation; the relation-head CAS rechecks it
when acquiring a new parent owner. QUIESCING therefore refuses both new requests
and prepared requests that have not yet acquired ownership. Admitted parent
owners retain their recovery permission and exact matched-head retries stay
read-only. Products without a Variant relation head retain ordinary status
behavior. These point checks do not certify a coherent parent census.
Captured cooperating Product authored updates, status, termination and removal
also recheck admission before their source CAS. Removal checks before preparing
its UID retirement and again before retiring source authority. COPY or malformed
control preserves the parent source, relation head and UID receipt; QUIESCING
permits existing publication and recovery. These checks apply to the native
Variant-cooperating path, not unrelated generic Product operations, and do not
certify complete parent cleanup or coordinated drain.
Committed cooperating parent removal also rechecks admission before UID receipt
preparation and before publishing permanent retirement. COPY or malformed control
preserves absent, live and already-retired parent UID receipts without rewriting
their retirement cell. QUIESCING resumes the existing settlement and relation-head
closure; generic unrelated Product retirement remains unchanged. These point checks
do not revoke retirement already past admission or certify complete parent drain.
Cooperating parent owner-reference metadata checks admission before each conditional
insert/update; already-current or newer metadata remains a read-only no-op.
Private parent clock recovery checks admission before missing-clock initialization,
source cancellation or owner release. Shared clock recovery applies the same hold
only to Product mutations carrying the cooperating parent operation. Removal
recovery also checks before preparing a UID receipt ahead of clock settlement.
COPY or malformed control retains that work; QUIESCING permits existing conditional
recovery. Unrelated Product and other-Kind recovery remains unchanged. These
admissions do not revoke an issued write or certify the complete coordinating drain.
Shared clock reservation also checks admission on each arbitration turn and again
after its pre-grant hook for Product mutations carrying a cooperating parent
operation. COPY or malformed control cannot initialize a missing parent clock or
grant a captured idle clock, even when observed after preparation. QUIESCING
permits the existing source/head publication and clock release. Generic unrelated
Product grants are unchanged; this does not certify complete parent ingress/drain.
Shared retired-target repair cleanup also checks retained admission for Variants
and for Product sources whose frozen Namespace identity identifies a cooperating
relation head. It checks before UID receipt preparation/publication, target-head
settlement and physical source deletion. COPY or malformed control preserves
retired source authority and UID cells; QUIESCING permits existing reclamation
while retaining frozen parent retirement authority. Unrelated generic Product
and other-Kind cleanup remains available. These checks do not revoke issued
cleanup writes or certify complete private repair/domain/CDC drain.
Namespace-owned Variant grants, mutation/source-clock/target/intended-write
permission freezing and PREPARING-to-COORDINATING handoff also check retained
admission before their ownership CAS. Admission precedes missing Namespace
fence and source-clock initialization as well. COPY or malformed control
preserves absent/existing fences, the saved owner, pending count and epoch;
QUIESCING resumes the exact transition, and an independent accepted retry does
not rewrite permission.
Already-matched grants and permissions remain read-only returns. These checks
do not exclude every Namespace/domain writer or establish a coherent drain census.
Namespace recovery also checks admission before claiming preparing ownership
and releasing a recovered owner. COPY or malformed control leaves ownership
held even when source cleanup is complete; QUIESCING resumes release. Public
retries of an already-closed owner remain read-only.
Namespace-owned target grants check admission before pending-record/discovery
preparation and again before captured head publication, after the pre-grant
hook. COPY or malformed control preserves target and pending records without
releasing the owned clock or Namespace; QUIESCING resumes the grant. These
checks do not revoke issued writes or certify complete private/domain/CDC drain.
Namespace-owned target abort, pending-record closure and discovery retirement
also check admission before their writes. Discovery retirement checks before
index reservation and again before removal. COPY or malformed control
preserves target, pending and discovery material while retaining clock and
Namespace ownership; QUIESCING resumes cleanup. Already-closed target and
pending retries remain read-only under either control state.
Committed Namespace target publication rechecks admission after its pre-write
hook, before material or token-only head publication. Owned-clock closure checks
before release and before any missing-clock initialization, including retry
initialization. COPY or malformed control preserves target and clock material
without releasing Namespace ownership; QUIESCING resumes settlement.
Already-closed clock retries remain read-only, and ordinary shared-clock
initialization is unchanged. These exclusions do not establish global drain
or revoke issued writes.
Private committed-creation UID publication also rechecks admission after its
pre-write hook, before initializing live receipt authority. COPY or malformed
control preserves receipt absence and retains the Namespace and clock;
QUIESCING resumes publication. Existing foreign/retired receipt and missing
accepted-source safeguards remain in force. Ordinary Translation receipt
preparation is unchanged.
Namespace-owned Repository membership checks admission before each conditional
marker/member batch, both for live creation/attachment publication and retired
removal. COPY or malformed control preserves membership and retains Namespace
and clock ownership; QUIESCING resumes recovery and lost-response replay.
No-Repository and superseded-marker read-only returns are unchanged, as are
ordinary catalog membership writers. This batch hold does not certify global
drain or revoke issued work.
Namespace-owned Variant dependent edges also check admission before each
conditional marker/edge batch: parent and incoming-owner publication, retired
cleanup, and material repair during bounded verification. COPY or malformed
control preserves marker/edge material and retains Namespace and clock
ownership; QUIESCING resumes recovery and lost-response replay. Ordinary
Translation projection writers and superseded-marker read-only returns are
unchanged. This per-batch hold does not certify global drain or revoke issued
work.
Bounded incoming-owner publication, retirement cleanup and their verification
checkpoints recheck admission after the pre-write hook. COPY or malformed
control preserves saved owner progress, pending count and epoch; QUIESCING
resumes the existing bounded page and lost-acknowledgement replay.
Completed-page read-only returns are unchanged. This checkpoint hold does not
establish a coherent drain census.
Native global UID retirement checks the barrier before receipt initialization
and again before publishing retirement. COPY or malformed control preserves
absent, live and already-retired receipts without rewriting their retirement
cell. QUIESCING can resume the operation under the existing source/UID identity
checks. Generic Translation preparation and failed-creation rollback policy
are unchanged; this is not complete private-writer drain.
Under a matching `QUIESCING` barrier, the existing maintenance worker also
discovers source-mutation clocks through one-row physical pages across 64
token shards, including clocks whose Namespace resource does not exist.
It persists each Namespace key before invoking conditional Variant recovery.
Malformed, unknown, foreign-Kind and specialized busy ownership remains held.
The anchor advances before work, so an interrupted or timed-out lane cannot
monopolize scheduling. Checkpoints bind the exact handoff, generation,
coverage and source/target/clock table identities and schema versions.
An exact quiet epoch/owner/coverage check brackets cursor consumption.
Independent retry preserves accepted cancellation evidence; exhausted shards
rescan periodically. Each shard records a scan start, quiet-observation count
and streaming digest bound to its handoff and clock schema. Observations advance
with guarded cursor consumption, not discovery, and survive lost responses
without double counting. Legacy progress and rejected paging state restart the
scan; future observation formats remain held. Counts and digests describe that
scan, not a stationary inventory or present deployment-wide quiescence.
This private lane neither initializes copy scheduling
nor certifies a coherent global drain, changes the handoff phase or enables
native serving.
The existing Namespace maintenance share likewise uses fixed one-row shards
under QUIESCING, with separate handoff/generation/Namespace-fence schema-bound
progress. It discovers fence UIDs even without a Namespace resource and resumes
only their existing owned Variant recovery. Generic pending reservations and
malformed owners remain protected. Quiet epoch/pending/owner guards bracket
counted consumption; scheduling advances first so held work cannot monopolize
the share. Schema changes restart derived observations, not authority. These
Namespace scans do not attest coherent global drain or enable COPY.
The existing parent-maintenance share similarly traverses physical relation
heads during QUIESCING, rather than relying on the pending-work view. It saves
each Namespace/Product key before existing conditional recovery, including quiet
heads without a Product or Namespace resource. Window/generation and relation
table identity/version bind its fixed-shard scan. Complete quiet-head snapshots
guard counted consumption; malformed heads or unqualified pending markers hold.
Lost-response retries preserve accepted observations, rejected paging restarts
the scan, and schema drift restarts derived evidence without changing authority.
These relation observations do not establish stationary parent/domain inventory
or authorize COPY.
The existing ProductVariant CDC reader now persists the shared all-stream read
frontier, including quiet query windows, under the current journal epoch and
materializer lease. A separate API actor can observe this durable progress.
It advances only after the shared sequencer publishes eligible changes and
checkpoints source positions. Read progress alone is not writer exclusion,
copy-window certification or native activation.
The Variant reader additionally persists private all-stream evidence binding
the source keyspace/table, table ID, Scylla schema version and journal epoch.
The same lease-fenced progress store records its read-through time; generic
source readiness retains its existing epoch-only format. Captured table and
journal identity checks bracket publication within a two-second callback
budget. Schema or journal-epoch drift stops the reader rather than relabeling
old progress. This evidence still requires current-identity qualification by
a drain coordinator; it does not certify writer exclusion or advance cutover.
QUIESCING maintenance now records the published table frontier under the exact
handoff, generation, source schema and current journal epoch. Missing or
foreign-identity evidence cannot create a positive observation; malformed and
future formats remain held. Window, schema, epoch and non-regressing published
read-time checks bracket checkpoint publication. Matched retries are read-only,
and the existing clock lanes continue independently when CDC evidence is held.
The recorded read-through time is not a global drain cutoff: parent/domain
inventory and writer exclusion still require coherent qualification before COPY.
Separate read-only conversion checks compare an exact copied envelope and UID
locator with its legacy name and nonempty raw SKU locators, including table
identity/version and every stored locator cell. Missing, foreign or changed
locators remain held. Null/empty SKU does not authorize deletion of an old
locator. These checks establish correspondence only, not exclusive ownership
or permission to adopt native claims; independent census remains required.
The private read-only audit reuses the same one-row, 64-shard cursor scheduler.
Missing copies or held locators retain pending source keys while other shards
progress. Complete locator and source guards bracket cursor consumption, so
point verification cannot hide later drift. Audit retries never initialize or
rewrite a source, and saved audit progress is not cutover certification.
Separate read-only lifecycle correspondence checks require explicit live/retired
source state and the existing UID receipt's matching kind, UID, Namespace and
birth. Receipt table identity/version and every stored cell are captured and
rechecked with the original, copied shadow and window. Missing state, ambiguous
owner metadata and changed evidence remain held; no state is inferred or repaired.
This check does not mint retirement, release claims, authorize deletion or
establish native serving permission.
A separate private lifecycle audit uses the same bounded, resumable token-page
scheduler. Missing receipts retain pending keys; full receipt and source guards
bracket cursor consumption to catch drift after point verification. Retry and
lost acknowledgements do not rewrite receipt or source cells. Audit progress is
not retirement, census or cutover permission, and no public command starts it.
A separate private staging adapter can reserve native name and nonempty-SKU
slots after exact original/shadow/UID/legacy-locator correspondence, explicit
live UID-receipt evidence and current Namespace/Repository qualification.
The Namespace name must still resolve to the captured incarnation, and
applicable target schemas must retain their supported resource-sized shape. Source,
locator, receipt, domain, window and schema guards bracket each reservation.
Operation ownership binds the copy epoch, Namespace UID and complete source key.
Reservations retain the ordinary provisional format; they do not adopt authority.
If a later key fails, earlier reservations stay held and independent actors can
resume the same operation without rewriting them. Conflicting owners are never
overwritten. Null/empty SKU neither creates an empty claim nor removes an old
legacy locator. Unknown/retired disposition or unavailable domain evidence holds
before reservation. This adapter does not rewrite original/shadow/UID/receipt
authority, certify a census or activate the native facade. A fourth private
automatic lane now invokes staging under the same closed handoff and shared
maintenance budget. It persists the source key before reservation and rechecks
both provisional owners plus all captured evidence before and after cursor
consumption. Failed or changed evidence stays held; lost responses preserve
accepted claims for independent retry. Explicitly retired sources instead take
a read-only receipt/source audit, without requiring reusable legacy locators or
reserving names/SKUs. Unknown disposition remains held. This lane is not ordinary
authoring, and its progress is not authority adoption or census certification.
Window orchestration, full authority conversion and activation remain
incomplete; CDC still consumes the original table. Future CDC activation
must explicitly exclude source-copy log entries.

Both datastore backends provide an internal shared parent-page proof for at most 250 requests
scoped to one Namespace and Product identity. It reads one parent/head snapshot
under a single memdb read transaction, then qualifies each Variant's exact source,
binding, domain and stored status independently. Stale or missing item evidence
is unknown, never an absence claim; proof reads do not rewrite status or emit
journal transitions. The datastore wrapper applies the shared operation capacity
and a two-second deadline. Callers must authorize the common Product separately.
The native backend brackets every child's forward and reverse evidence reads
with one shared parent/head snapshot pair. Changed child evidence is unknown for
that item; changed shared authority discards the entire page proof. A captured
snapshot is not a freshness lease.
Native point and page proofs also capture the complete UID allocation snapshot
alongside source reads and compare it during reverse verification. Valid changes
to the allocation operation/fence, or newly appearing native ownership on an
ordinary locator, invalidate an older proof even if source identity is unchanged.
Only the affected page item becomes unknown; independently qualified siblings
remain usable. This adds no storage query or persisted read side effect.

`Product.productVariants` uses one authorized shared proof for the bounded page.
It checks `product.read` on the common Product before proof storage reads,
preserves unknown item outcomes, and never retries unavailable proof through
per-child reads. Returned status fields reuse proof only within the same
GraphQL operation and for the same exact identity, version, generation and
spec/status content. Another operation must obtain fresh proof; changed
response content cannot borrow an earlier result. The shared proof preserves
the existing status masking and historical-event behavior. This does not
activate native public serving.

### Protobuf

Canonical proto contracts live in [shared/proto](../shared/proto/):

- `gitstore/git/v1/git_service.proto`
- `gitstore/catalog/v1/catalog_service.proto`

Generated Go stubs live in `gitstore-api/gen`. Generated Rust stubs live in `gitstore-git-service/gen`. The Rust build does not generate proto code at compile time; `build.rs` documents that stubs are generated by the repository's buf workflow.

After proto changes, regenerate stubs with the repository's proto generation workflow and run:

```bash
make build
make test
```

## Tests And PR Readiness

The [local Postman workflows](../postman/README.md) provide read-only health,
dependency and resource-readiness checks, plus namespace/repository onboarding.
Onboarding creates missing resources, reuses matching resources and waits for
current readiness; it does not update or delete existing resources. Keep the
Flows in Postman desktop Local View and use the collection runner with
`--no-report-events` for local validation. Their loopback response fixtures test
client behavior; they do not qualify a live deployment or replace the suites
below.

Focused checks:

```bash
cd gitstore-api
go test ./...

cd ../gitstore-controller-manager
go test ./...

cd ../gitstore-git-service
cargo test
```

Aggregate checks:

```bash
make build
make test
make lint
make check TARGET=licenses
make check TARGET=credentials
make pr-ready
```

Install local hooks once per clone:

```bash
./scripts/install-git-hooks.sh
```

The installer works from the main checkout or a linked worktree and updates
clone-shared hooks for all linked worktrees. It never changes hook configuration.
Custom hook paths and differing installed hooks are left untouched; review
ownership before replacing an existing integration.

The pre-commit hook uses the unified license checker for Go, Rust and
JavaScript/TypeScript. It reads staged blobs, not unstaged working-tree edits.
`make check TARGET=licenses DIFF_BASE=origin/main` validates tracked headers
and current-year copyright endpoints for changed sources. Generated sources
and the pinned upstream Apache-licensed reader retain their existing exceptions;
see [license checker rules](../scripts/README.md#check-license-headerssh).

Use Conventional Commits.

### GitHub Actions scheduling

Core CI runs for pull requests, merge-queue groups and pushes to main. Branches
without a PR can use the CI workflow's manual dispatch; feature pushes do not
start a second copy alongside PR validation. A newer PR run cancels an older
run for the same workflow and PR, without cancelling another PR, main or a
merge group.

The four shared Go modules run sequentially in one job, each with its pinned
toolchain, dependency cache and `GOWORK=off` checks. Required API, controller,
Git service and PR-title check names are unchanged. Git service formatting,
Clippy, builds and tests still run on every core CI event; the optional Rust
coverage rerun and upload run only after a push to main. Security scans retain
their existing event coverage.

These settings reduce redundant jobs, not the account-wide runner limit.
Repository merge-queue concurrency and GitHub-managed CodeQL scheduling are
configured separately.

### Translation development

Use [Translation authoring](storage-groups/translations.md) for manifests and
[the API reference](api-reference.md#translations) for client contracts.
[The operator guide](runbooks/translations.md) owns activation and recovery;
[native fixture usage](../tests/capacity/README.md#translation-native-correctness-fixtures)
belongs with the test harness. The implementation details below are the
contributor reference.

Translation locale, field-path and target-descriptor validation lives in
`shared/translation`, independently of service authorization and storage.
Descriptors digest their field constraints, stable list identities, reference
boundaries and target-work limits. Selector indexes are scoped to each concrete
owned parent, so equal member keys in sibling lists cannot alias or make an
unrelated list ambiguous. Index traversal supports nested owned lists, but only
descriptor-registered paths are eligible.
Product descriptors register `spec.options{key}.inline.title` and
`spec.options{key}.inline.values{key}.title`, with exact Product-local keys.
Both require nonblank translated text of at most 200 Unicode code points.
Legacy flat option-title paths and traversal through definition references
are ineligible. The Product descriptor digest changes with these policies;
other target kinds retain their existing field contracts.
When the Translation controller is enabled, startup schedules a durable,
bounded revalidation fan-out over retained sources, even without new events or
periodic resync. A partially completed sweep resumes and repeats to cover
sources behind its cursor. Existing retry deadlines and quarantine remain
intact. Reconciliation replaces outdated descriptor evidence and rejects old
flat paths instead of retargeting them; target content and bindings are not
rewritten. This scheduling does not enable the unavailable API routes below.
Snapshot validation observes caller
cancellation and returns an operational failure when target work exceeds its
budget; it does not treat an unavailable snapshot as missing or valid.
Source decoding enforces a 1-MiB document ceiling and validates at most 65,536
YAML nodes at depth 64 before constructing the typed resource. The existing
Catalog RPC in-flight limit rejects saturation immediately; there is no
Translation-specific waiting queue. Cancellation stops subsequent candidate,
immutable-field, deletion and namespace-policy parses, and no validation
response is published after the request is canceled.
The dormant shared push/manifest preflight authorizes all source changes before
checking changed Translations against the complete proposed tree. Proposed
creates/updates/deletes and unchanged candidate targets override stored fields
independently of file order. Unchanged Translations are not retroactively
rejected when a target changes; reconciliation must update their observations.
Target-read authorization uses thin serialized Namespace and target ownership
facts before fetching stored target content by its proved UID. Content digests
and final metadata checks reject stale material and changed lifetimes.
A proposal may retain a proved existing UID, never an old version as a future
allocation. An unchanged candidate may use the current opaque version only
when its exact material matches the proof. Status-only target churn is harmless
without a version pin; explicit version pins remain strict.
True absence requires current target coverage and matching serialized
missing/vacant head observations. Missing permitted targets and unallocated
pins remain unresolved; pending proof, provider and storage failures do not
become absence. Namespace isolation, common bounded diagnostics and
all-or-nothing field/body validation apply before any result is returned.
Pre-receive and single-manifest rejection reuse the common admission diagnostic
mapping, including invalid UTF-8. Rejection preserves the previously accepted
source revision, generation and controller observations as well as target
authored and resolved content. A target-read denial has the same response
whether the target exists or not.
Stored JSON field names map through declared catalog YAML tags without
case-folding identities, values or locales. Missing/null text is not invented
as an empty leaf; ambiguous aliases and excessive node/depth/byte work fail
closed. Startup still rejects activation; dormant preflight wiring does not
enable public receive/replay or Admin routes.
An internal accepted-source projector retains the exact document and body,
Git blob identity, source digest and accepted attribution. It preserves UID,
creation metadata and controller observations; formatting-only changes advance
the source version without changing generation. Duplicate projection is a
no-op, and source/status CAS protects concurrent observations. Removal requires
matching raw source, repository/ref/path, current commit and UID/version proof.
Projection never rewrites target source or resolved content and does not
revalidate an accepted document against a subsequently changed target.
Translation admission, deletion validation, committed replay and the Admin
routes are always available; there is no feature flag. The project is in active
development with no production deployment, so Translation has not been through
production certification (rolling-upgrade and fault-recovery acceptance).

An optional `api.translation.descriptor_digest` must match the binary's
target-descriptor digest; a mismatch fails startup before datastore, provider or
listener construction. The environment override is
`GITSTORE_API__TRANSLATION__DESCRIPTOR_DIGEST`.

The shared Git post-receive callback makes at most three RPC attempts for
transient failures, with a 30-second limit per attempt and 100/200-ms backoff. Each
attempt preserves the accepted repository/ref/commit/actor/path snapshot but
uses a fresh receiver-bound signature. Authorization and input/precondition
rejections are not retried. An already-started ref transaction retains its
repository write lock through completion even if the request is canceled;
successful commits retain their delivery work. Canonical and revision-guarded
file writes, plus tag creation, likewise
retain their write locks inside blocking mutation work; canceled guarded file
writes preserve their exact-source receipts. Production receive delivery is
asynchronous and persisted across non-overlapping Git-service replacement.
Exhausted or terminal attempts retain the receipt for later replay rather than
discarding accepted work.
The API returns retryable errors for transient namespace/ref lookup failures
and exhausted projection convergence instead of acknowledging completion.
Authorization denials remain terminal; cancellation and deadlines retain their
error codes. A genuinely removed ref, superseded branch deletion or proven
stale policy denial still skips stale work without changing newer status.

The native receive path retains immutable repository,
receive, actor and full accepted-ref snapshots using the existing protobuf.
It bounds retained work to 128 receipts of at most 1 MiB each, one in-flight
temporary file and 32-item metadata pages. Prepared/committed transitions and
acknowledgements are fsynced; exclusive ownership prevents overlapping users of
the retained queue. Corrupt or unknown records fail closed without eviction.
After validation, accepted loose objects or pack/index files and their
directory chain are synced before receipt preparation. The bounded small-pack
loose-object optimization remains intact, including already-packed objects.
Preparation requires the exact repository and every original
ref preimage, rejecting preexisting native ref locks. Under uninterrupted
repository exclusion, or replacement before serving mutations, its recovery
core finishes only old/new-matching ref outcomes and preserves divergent
evidence. Completed receipts cannot undo later ref changes. Recovery retains
each distinct nonzero old/new object with an internal Git ref before publishing
public refs. These pins survive branch deletion, ref packing and garbage
collection. A durable acknowledgement phase permits interrupted pin cleanup
to resume without replaying completed delivery. Beginning cleanup rejects
preexisting native locks; prepared work and interrupted cleanup must both
fence subsequent repository mutations. A bounded metadata index is rebuilt
from validated records at open and updated conservatively at phase changes.
Every native mutation path settles pending preparation/cleanup under the same
owned repository guard. Retained work also prevents repository removal or
recreation after storage loss until delivery is resolved.
Replay awaits every applicable ref callback before
acknowledging a committed receipt. Prepared work, unavailable repositories,
missing retained commit/root-tree objects and failed delivery retain the
receipt. Replacement replay preserves the original actor/receive and may
redeliver an already acknowledged ref when another ref failed. It takes the
caller's repository write lock only for cleanup, not while calling the API;
older cleanup cannot cross a newer unresolved receive.
The receipt also retains the accepted catalog-routing subset, so replacement
branch-pattern changes neither discard accepted delivery nor expand its scope.
Records without routing evidence fail closed and are preserved; drain an older
private-format queue with its originating binary before upgrading.
Startup validates retained repository lifetimes and recovers pending work
before binding the RPC listener. A single worker then consumes bounded pages,
waking on accepted publication with a one-second fallback for recovery/retry.
One failed delivery does not discard or prevent processing unrelated receipts.
Shutdown cancels delivery without deleting unacknowledged work; blocking
recovery/cleanup retains its owned guard. These native guarantees do not enable
Translation admission or establish connected/deployed fault acceptance.

Dormant Translation projection preserves the complete accepted document and
rejects malformed Translation snapshots before writing any entry. An invalid
patch cannot be mistaken for manifest removal or partially update its body.
Signed callback tests cover lost create/update/delete responses, delayed
replay and delete/recreate identity changes, with exact source bytes and
unchanged targets across all five target kinds. These are internal component
tests: public construction still rejects enabled Translation configurations.

Dormant named, Node and paginated source reads preserve authored locale, ordered
patches, exact body bytes, optional target pins and the accepted source revision.
Namespace-bound opaque cursors support bounded forward/backward scans, including
empty continuation pages. Source authorization never grants target access.
Every status-bearing read uses the bounded current-evidence guard. Committed
removal requires the original source identity/provenance,
current ref tip and confirmed path absence; a replacement source is not deleted.

Dormant typed and generic status writes use the same source-version CAS and
require observations to match the accepted generation and revision. Generic
patches preserve omitted status fields; condition enums retain their explicit
GraphQL/catalog conversion. Typed and generic watches reuse the shared durable
journal and mark replayed source payloads as historical. Watch permission alone
cannot expose a read-denied source, and no response exposes unguarded current
observations or private validation fingerprints.

Internal source-audit discovery uses bounded metadata pages independently of
namespace anchors and UID locators. Recovery verifies source scope, lifetime,
versions and phase, then reuses serialized source recovery and accepted index
allocations. Lost native live UID authority fails closed rather than inventing
frozen name-vacancy metadata. A retained retired source can conditionally restore
its retired UID locator without overwriting conflicting lifetimes or replacement
name ownership. Per-source recovery does not certify a complete audit or publish
a mutation-watermarked deployment capability. Absence-only source-audit hints
cannot retire a UID or release its name claim; missing source authority requires
explicit repair.

Source-audit recovery invalidates any earlier private repair watermark before
work begins and publishes a new one only against the unchanged source
coordinator version after successful recovery. Source, status, binding and
retirement transitions invalidate that watermark. Bounded recovery turns
validate the entire discovery page before repairs and recheck all published
versions before returning its continuation; failed or raced work returns no
accepted page. These are per-source repair observations, not a namespace-wide
completeness or activation certificate.

The internal reservation auditor separately visits bounded source-index
allocation pages. It retires obsolete allocations using their original
slot/token fences, including after confirmed source retirement; missing source
alone never authorizes removal. Its cursors cannot resume source scans.
Reservation coverage does not establish coverage of thin cells with missing
allocation records or a complete namespace audit.

The declared `TranslationStatus` follows the common resource shape:
`observedGeneration`, `lastAppliedRevision`, `conditions` and `resolved`.
Kind-specific results (`canonicalLocale`, `target`, `validatedFieldPaths`) live
under `resolved`, without a separate freshness field, check timestamp or
historical status copy. `Condition.lastTransitionTime` remains the time of a
condition transition, not the time of each freshness check.

The private freshness service compares recorded validation fingerprints and
authorized target material metadata, then rechecks the source UID, namespace
incarnation, lifetime and version. It retries a changed source version once,
using at most ten metadata reads including the original source read. Target
authorization shares the same thin observation rather than fetching content
or consulting derived name/UID lookups. Failed checks mask conditions and
redact resolved evidence without changing stored status. Named, Node, list and
typed/generic status-mutation responses use this guard. Lists share initial
target proof only within their bounded page; source-version retries obtain
fresh proof. Masked observations request durable revalidation without changing
the public resource.

Live typed and generic watches guard status only while the event still matches
the current source lifetime and version. If the source changes, they retain the
original event body/version, mark it historical and omit status rather than
substituting a newer resource. Initial replay is always historical and carries
no current-validation claim. Condition statuses retain GraphQL `TRUE`, `FALSE`
and `UNKNOWN`; YAML spellings are not accepted as GraphQL inputs. These dormant
routes do not bypass the production activation gate.

The internal controller transport reuses the shared authenticated Admin
HTTP/WebSocket client. It obtains a journal bookmark before streaming bounded
namespace pages, waits for each page visitor before fetching another, and
keeps source CAS versions separate from journal cursors. Typed observation
writes preserve the authored revision separately from the reconciled revision;
condition statuses accept only GraphQL enum spellings.
Translation status writes additionally require the source metadata UID,
including on the common status mutation. A delayed worker cannot update a
replacement source by reproducing its name, generation, revision and version.
Both status paths also require the currently enrolled controller ServiceAccount;
a policy grant alone does not make a human or stale enrollment a controller.
The shipped local policy and built-in roles include Translation source grants
for author/viewer roles. Controller additions grant Translation read/list/watch
and status writes plus read/list/watch for all five target kinds, not additional
target source writes.

Other resource kinds retain their existing status preconditions.
Private binding and dependent operations require the live enrolled controller
and scoped source permissions. Binding reads/writes additionally authorize
target ownership from serialized thin metadata, without fetching target
content. First binding fences the source UID/version, binding version and
reference epoch; historical bindings stay server-owned. Dependent pages carry
source hints rather than target authority, so invalidation can continue after
target deletion without claiming target existence. This transport is not yet
registered as a running reconciler.

The unregistered validation-only reconciler core consumes authorized source/
target snapshots and the shared pure validator for all five target kinds.
It preserves binding and source-lifetime fences, materializes only validation
evidence and common status, and never modifies target content. Transport or
work-budget failures remain retryable rather than becoming invalid-content
observations. Its no-op comparison uses the version-fenced stored observation
from the controller-only snapshot, including private fingerprints; it does not
rely on public status that may be absent or masked. The controller-only
snapshot transport checks source and namespace lifetimes, scoped target
authorization and exact material evidence around a bounded raw-spec read.
Namespace checks use serialized name-reservation/UID metadata, not ordinary
lookup projections. A missing target becomes a negative snapshot only with
current Namespace-bound target coverage and matching missing/vacant heads;
target-read permission and final source/Namespace fences still apply.
An observed eligible UID is bound even if its fields are invalid, so a later
same-name replacement cannot silently make that Translation valid.
It preserves absent/null fields and reuses admission's authored-name
normalization. Raw target JSON value/depth limits and duplicate-member checks
run before full decoding; cancellation stops further validation work and is not
reported as invalid content. Ordinary Translation reads and their guard do not fetch target
content. Missing target proof remains unavailable, not an asserted absence.
Component contracts exercise independent disk-backed replicas through the real
GraphQL client and manager: conflicts and retry deadlines survive replacement,
watch refresh settles retained work even with masked public status, and
persisted fan-out work resumes. Controller imports and container wiring include
the shared validator and are verified without a workspace. Runtime registration
is gated and production startup still leaves Translation disabled.

Native validation forwarding uses the same raw corpus, including CRLF/Unicode
bodies, invalid UTF-8 and deferred targets, without adding a Rust semantic
parser. Rejection formatting shares the API's golden fixtures; transport tests
do not establish connected or deployed ingestion support.

Internal Translation invalidation handoff reuses the disk store's durable range
requests and 256-item fan-out pages. Namespace/GVK-scoped name and UID indexes
separate material changes from version-pin-only notifications; unknown material
identity invalidates conservatively. The disk runner can stop a target event
before its projection/cursor commit when dependency persistence fails. Coalesced
invalidations preserve the current sweep and persist a follow-up sweep for
changes behind its cursor. A durable round-robin cursor prevents a continuously
changing target from starving another target. Ordinary range requests retain
their existing restart behavior unless coalescing has been requested.
Cold relists stream new, changed and removed projections through the same
dependency handoff before publishing their snapshot or journal cursor.
Callbacks hold no checkpoint lock; failed or interrupted handoffs remain
replayable on retry or process replacement.

ProductVariant and Collection typed/generic watches share the existing durable
journal. Their authoritative tables enable full-image CDC in the additive
schema bundle; memdb publishes committed changes in source order. File now has
a namespace-scoped Relay list alongside its existing typed watch. The controller
uses the same bounded list/watch transport for Translation and metadata-only
ProductVariant, Collection and File adapters, preserving page backpressure,
bootstrap bookmarks and separate object/journal versions. Product and
CategoryTaxonomy continue to use their existing runners. Metadata-only target
projections are invalidation hints, never material proof. Matching controller-only
binding observations supply raw Namespace and sticky target UIDs; public status
and opaque Relay IDs do not supply that authority. Namespace/name aliases keep
invalidation conservative when binding proof is unavailable. An enrolled,
target-authorized metadata endpoint provides fresh serialized material proof
without reading spec or body. Bounded, durable hint records classify invalidation
only, never current Ready; fan-out requests are durable before those records
or a target cursor can advance. Missing or denied proof and target termination
invalidate conservatively. Namespace lifetime changes also invalidate retained
old-incarnation dependencies. All five hooks and independent observer/source
checkpoints are wired in the gated runtime factory. Metadata-only observers
do not create their own reconciliation work. Production startup remains
disabled; these components do not activate Translation operations.

The internal read guard checks only thin target material and unchanged source
identity/version, with at most two attempts and ten metadata reads per resource.
Page-scoped observations are deduplicated across a bounded eight-worker pool
only after all initial source rows have been fetched. A newer-source retry
always obtains fresh target proof; observations never carry across requests.
Denied or unavailable target proof remains isolated and redacted. Cancellation
stops both in-flight checks and queued work.

Masked stale, forbidden or unavailable observations request a durable,
source-lifetime/version-fenced revalidation hint. One private marker coalesces
requests per source version; public metadata, authored content, stored status
and binding history remain unchanged. The existing shared journal delivers the
unchanged source, and the Translation runner atomically persists reconciliation
work with its new journal cursor even when the object version is unchanged.
Superseded-source hints are unnecessary; other persistence failures fail the
read closed. This adds one bounded conditional metadata write, not target
content resolution or an in-memory queue. Guard and transport components have
local/native recovery coverage. Public construction still rejects activation
until the remaining admission, provider and deployment readiness gates pass.

The internal target-read protocol checks a stable name fence, thin authoritative
source metadata and the unchanged fence, with no retries or cross-request cache.
It requires private namespace/token/digest agreement, the same source lifetime
and explicitly proved active lifecycle. Status-only resourceVersion advances
retain material identity; missing or contradictory proof fails closed rather
than claiming target absence. Memdb/native adapters supply all five kinds'
authoritative metadata without fetching target content; native reads use one
SERIAL point query, and datastore instrumentation preserves the operation.
Both backends and instrumentation expose this sequence through the internal
`ReadTargetEvidence` operation. It is not a deployment-capability or backfill
certificate: watermarked backfill and public read-guard integration remain
incomplete, and admission remains disabled.
An independent bounded target-source audit visits all five authoritative
layouts without name/UID lookup projections or content reads. Scope-bound
cursors count foreign rows against the page budget. Recovery rechecks source
lifetime/version before the serialized evidence protocol, reloads observations
after pending-write recovery and preserves unproved legacy ownership. This
discovery/verification component does not backfill missing birth authority or
certify a mutation-watermarked deployment cut.
Whole-page recovery validates every hint before starting work, then rechecks
each original source observation before returning the continuation. Failed or
raced work returns no accepted page; an empty sparse page is not completion.

Memdb maintains source/status, sticky binding history and thin indexes in one
transaction. Scylla uses resource-sized authoritative keys, durable per-source
coordination and recoverable creation/update/deletion intents. Pending source
reads fail closed. Private binding and hint-repair work does not change public
source versions or emit resource events. Retained UID, name-vacancy and index
retirement fences prevent delayed workers from resurrecting removed identities.
Binding history has finite epoch/byte budgets and is never reset implicitly.
Namespace discovery anchors remain fixed across updates. Namespace and reverse
index pages scan at most 256 cells and probe at most 16 heads/segments per turn;
callers must follow advancing continuations even for empty pages. Namespace
ordering is shard/segment ascending, then creation timestamp/UID descending.
Maintenance can restore missing thin cells from accepted allocations; missing
allocation heads, retired accepted placements or contradictory evidence fail
closed rather than inventing capacity or history. Scylla's shared catalog CDC
runner publishes only final public source transitions and resumes through
durable checkpoints; provisional, binding-only and tombstone-compaction writes
remain progress-only. Accepted sources block repository finalization and
participate in blocking-owner queries. Scylla co-partitions retained private
retry markers with these projections; one conditional batch advances the marker
and changes the live row, fencing delayed retarget/delete workers. Empty-kind
markers are excluded from existence queries without scanning retired history.
Stable source maintenance can restore missing ownership and membership hints.
An internal metadata-only source audit pager can discover live and retained
retired sources without namespace anchors or UID lookup projections. Each turn
scans at most 256 records, including other namespaces, so empty pages can carry
continuations. Cursors are namespace/backend-bound and cannot certify a complete
audit. Discovery alone does not repair lost authority or publish a repair
watermark; the separate fenced recovery operation does.
Independent bounded scans also visit reservation authority and each physical
namespace/name/UID cell layout. Missing or contradictory reservation authority
fails closed, and an unowned Preparing allocation is preserved for explicit
repair rather than guessed cancellation. Recovery retires obsolete allocations
through their existing slot/token fences, including permanently retired sources.
Server-owned per-namespace progress traverses Sources, Reservations, Cells and
VerifySources before recording Scanned. Failed pages do not accept a continuation;
an uncertain database response requires rereading persisted progress. Scanned is
traversal history, not mutation-fenced completeness or permission to activate.

The existing `gitctl scylla-projection-audit` and
`gitctl scylla-projection-repair` commands accept `--kind Translation` with a
canonical `--namespace-uid`, `--page-size 1..256` and positive `--timeout`.
Audit and repair `--dry-run` inspect the next bounded discovery page without
initializing progress, repairing records or publishing watermarks; they are not
a complete consistency verdict. Repair `--confirm` performs exactly one
server-resumed turn, ignoring any earlier inspection as mutation authority.
The default `--audit-scope indexes` preserves the source/index traversal:
repeat confirmed turns to reach Scanned; the next turn starts a fresh traversal.
`--audit-scope targets` instead traverses all five authoritative target layouts
through Repairing and Verifying to Verified. Its independent persisted progress
uses full-preimage CAS, survives replacement processes and binds the verification
pass to one namespace coverage epoch and descriptor digest. Unproved or
invalidating source writes restart repair; canonical fenced births, proved
material updates and retirement preserve coverage. Verification checks
recoverable heads without requiring material versions to remain stationary or
canceling proved writers. Verified is usable only while a fresh coverage-epoch
observation still matches. Neither a
saved Verified result nor a bare cursor establishes current coverage.
These maintenance operations do not enable public Translation admission or
certify deployment readiness.
Generic projection repair leaves Translation-owned rows to their fenced
source-maintenance path. The internal target write-fence store retains bounded
Git/source intents, exact authoritative creation timestamps and non-reused
STABLE/UPDATING tokens. It supports idempotent replacement-worker retries,
including resourceVersion advances caused by status-only writes, without
replacing the resource writer's own CAS. These metadata operations alone are
not proof of current target content. Target deletion retains a kind-scoped UID
claim; the UUID bytes can still identify a different resource kind. Native
deletion first freezes the authoritative key in that claim, then records
retirement in the source row's expected-version CAS. Permanent UID retirement
is published before physical source cleanup. A failed CAS leaves the existing
source live, not retired. Native point reads consult serialized source and UID
evidence, rejecting a retired UID even before publication or if a delayed writer
reintroduces a resource row. Updates and creation compensation cannot clear the
source retirement proof. The shared CDC runner publishes deletion at the
retirement transition and keeps subsequent physical compaction silent.
Namespace pages for all five target kinds reject negative sizes and cap each
direction at 250 items. Native raw pages fail closed if a retained row belongs
to a retired UID instead of returning it or inventing a continuation. The
projection auditor identifies these physical rows. Repair rechecks permanent
retirement or the exact source's private retirement marker with a SERIAL read.
It publishes permanent UID retirement before removing the exact authoritative
key and cleaning lookup reservations, including after interrupted publication.
Saved plans cannot replace current proof; UID claims are never removed.
Private native Variant discovery pages also require the supported kind/API
version, explicit live retirement and a bounded frozen Namespace identity with
a nonempty write token that is neither canceled nor invalidated. Metadata reads
and returned-source hydration use the same checks. Invalid evidence holds the
page rather than becoming absence; valid active mutation work remains discoverable.
These checks do not establish global coverage or activate public native serving.
For canonical memdb envelopes, source creation and advancing-version material
updates commit namespace UID, exact spec/body digest, non-reused write token
and name-fence evidence together. Status-only changes preserve the material
token; ordinary DTO clones and JSON/YAML serialization omit private proof.
The source fingerprint uses framed GVK/spec/body bytes, a combined 100 MiB
budget and cancellation checks every 32 KiB. It is an identity check, not
target-content validation. Deletion or name movement vacates the old name in
the same transaction. Legacy envelopes, name moves and unsupported File material
updates cannot inherit positive proof. An unprovable update of a previously
proved source revokes owned name evidence atomically and cannot bypass a pending
owner. Existing CRUD semantics remain available without claiming current
Translation readiness.
Native target source inserts and material updates persist namespace ownership
and exact-material digest in the same source CAS. Updates condition on the
previous nullable private identity as well as resourceVersion and retirement;
a paused writer cannot replace an intervening ownership marker even if the
public version did not change. Legacy rows do not acquire today's namespace
identity through ordinary mutation. Unproved material writes also use a fresh
private mutation ID: restoring equal-version content cannot restore an older
paused writer's CAS authority. Malformed or oversized private identity
fails closed. Creation without a Namespace row remains available without
inventing namespace ownership. Each create freezes the Namespace incarnation
before writing projections and rejects a different incarnation at source
publication; a paused legacy create cannot adopt a newly created Namespace.
Native source writes use a separate namespace-name-scoped mutation clock,
including repository-less and unowned legacy CRUD. Arbitration by name covers
operations begun before Namespace birth or recreation; it does not assign birth
authority. Source records retain their original namespace UID, including
absence, and epoch observations are bound to the live namespace UID. Each durable
grant covers one conditional source write, not a business callback; later
compensation acquires a new grant. Recovery revokes the frozen grant and
conditionally cancels its source operation or recognizes committed material
before releasing it. Waiting may trigger recovery, but expiry alone cannot
release authority. The bounded private owner record is separate from the
catalog lifecycle reservation; source recovery never clears that reservation.
Mutation-epoch observations reject pending or malformed grants. Memdb updates
its epoch atomically with source publication and retirement, including
incomplete new envelopes whose namespace birth is known. Bounded source-audit
turns compare epochs around discovery and verification, rejecting continuation
when another source changes even if every observed page member is unchanged.
These per-turn checks alone do not certify a complete namespace scan, backfill
missing birth authority or authorize activation.
Source-audit recovery can initialize material proof for all five target kinds
when the source already retains its original namespace birth UID and now has
canonical metadata. It preserves the complete public envelope, including body,
status and resourceVersion. Memdb commits source proof and name evidence
atomically. Native recovery uses a frozen same-source backfill intent and a
conditional private-only source write, with retained UID enrollment before
publication. Replacement APIs can finish committed proof or cancel the paused
write before clearing its intent. Cancellation cannot invent prior evidence or
retire the live source. Intervening material changes and delete/recreate lifetimes
remain authoritative; sources missing birth authority remain unproved. The same
path can restore proof after an unsupported transition returns to canonical
metadata. Full-scan target coverage additionally requires the server-owned
verification pass and a matching current epoch. This is coverage of participating
writers, not a certificate for old replicas, Translation reverse indexes or
activation. Mutation-clock observations and dry-run inspections never initialize
an absent clock.

The source mutation epoch still observes every participating source CAS.
The independent coverage epoch changes only when a source operation can
introduce unproved material. A held proved grant can preserve coverage; an
unproved, malformed or unavailable grant cannot. Coverage does not establish
positive target material or name absence: those consumers retain their own
serialized evidence checks. Native backfill cancellation invalidates coverage
even when its intended result was positive, because its prior source was
unproved. Namespace replacement never adopts an older source's birth authority.
Confirmed native target repair can fence a blocking unproved source grant,
returning Conflict without advancing progress. Classification and revocation
compare the same frozen owner, so a newer proved grant cannot inherit its
cancellation. Read-only inspection never performs this recovery.
Already-proved native sources use UPDATING,
source-token CAS and stable evidence for all five normal material-update paths.
Bounded update recovery either publishes a matching committed token or first
changes the source identity to durably cancel the paused writer. It preserves
old material under a fresh token rather than clearing pending work by timeout.
A canceled-intent marker distinguishes that outcome from a status-only advance
with identical content. File status updates preserve material identity without
rewriting or hashing the body. Canonical native creation now reserves a name
fence, commits its originating token with the source insert and publishes stable
evidence. Incomplete legacy envelopes retain CRUD without acquiring proof.
Creation recovery either proves the committed token or first installs an
exact-key conditional negative source marker before permanently retiring the
UID and publishing name absence. A missing-row read alone cannot cancel a
paused insert. Creation compensation fences both the public version and private
identity, retires the UID and vacates its name rather than deleting positive
source proof directly. Unproved creation rollback also permanently retires the
UID, preventing replay through another API instance while permitting a fresh
UID to reuse the name.
Native foreground termination uses the fenced source writer. Final deletion
publishes permanent UID retirement and stable name absence before source
compaction. Repair settles an owned pending name fence before removing its
retirement proof. These write/recovery protocols do not certify legacy
backfill or authorize activation.
Non-advancing or unsupported transitions from a proved source reserve a fresh
invalidating intent. Their source CAS records that outcome before stable
evidence is revoked; interrupted publication remains recoverable. This does
not retire the live UID or tighten legacy File CRUD. Subsequent unproved
changes cannot recreate positive evidence without a supported upgrade path.
An evidence-less stable head is unavailable proof, not by itself proof that
the target resource is absent.
Native target writes publish segmented private discovery before reserving their
name head. A retained locator freezes the intent, old expected token and actual
new fence token. API replicas automatically recover this work, including
pre-head interruptions and deleted namespaces. Discovery and recovery use
separate durable phases, each limited to 16 head/segment probes and 256 cells.
Per-namespace cursors survive replacement processes; a namespace receives at
most four consecutive recovery turns. Normal completion closes the retained
locator before compacting its derived discovery cell. A late cell replay can
only rediscover closed work, not restart the old name CAS.
The worker uses bounded deadlines, retries conflicts and stops before datastore
shutdown. This is not a deployed recovery-time guarantee. Connected
rolling-upgrade verification, namespace-wide mutation-watermarked
audit/backfill and public readiness integration
remain required before activation.

## Configuration Highlights

### API

| Env var                               | Default                  | Purpose                  |
|---------------------------------------|--------------------------|--------------------------|
| `GITSTORE_API__ADMIN_PORT`                  | `4000`                   | GraphQL HTTP port        |
| `GITSTORE_API__GIT_PORT`              | `9000`                   | Git Smart HTTP port      |
| `GITSTORE_API__GRPC_PORT`             | `6000`                   | CatalogService gRPC port |
| `GITSTORE_API__GIT_SERVICE__URI`      | `dns:///localhost:50051` | GitService gRPC target   |
| `GITSTORE_API__DATASTORE__PROVIDER` | `simple` | `simple` (memdb) or `scylla` |
| `GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET` | unset | JWT signing secret |
| `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY` | unset | API-only service-account access-token signing key; required when `serviceaccount` is chained |

### Git Service

| Env var                                     | Default                   | Purpose                     |
|-----------------------------------------------|------------------------------|--------------------------------|
| `GITSTORE_GIT_SERVICE__GRPC_PORT`           | `50051`                   | GitService gRPC port        |
| `GITSTORE_GIT_SERVICE__DATA_DIR`            | `/var/lib/gitstore/repos` | Bare repository root        |
| `GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE`       | `100MiB`                  | Shared platform file-size ceiling (IEC size string) |
| `GITSTORE_GIT_SERVICE__CATALOG__URI`        | `dns:///localhost:6000`   | API CatalogService target (`dns:///host:port`) |

### Controller Manager

See [configuration.md](configuration.md) for canonical controller settings,
environment variables, defaults, and bootstrap requirements.

## Related Docs

- [User Guide](user-guide.md)
- [API Reference](api-reference.md)
- [Architecture](architecture/README.md)
- [Documentation Index](README.md)
- [Push Validation](products/push-validation.md)
- [CategoryTaxonomy Spec](categories/category-taxonomy-spec.md)
- [Collection Spec](collections/collection-spec.md)
- [ProductVariant Spec](products/product-variant-spec.md)
- [Release Process](development/release-process.md)
- [Production Readiness Testing](development/production-readiness-testing.md)
