# Make Command Reference

Run commands from the repository root. The [root Makefile](../../Makefile) is
the canonical interface; use its public targets rather than underscore-prefixed
implementation helpers.

```bash
make help                         # Available targets and common variables
make                              # Same as make help; starts no services
```

Selectors belong to a command family: `TARGET=datastore` selects tests, while
`TARGET=authz` selects generation. Supply selectors explicitly for `generate`,
`check`, `bootstrap`, `secret`, `clean` and `capacity`; there is no shared
`TARGET=all` meaning across families. Invoke different families separately rather
than sharing one `TARGET` across several goals.

## Prerequisites

- Native build, test and lint workflows need Git, Make, Go matching
  [go.work](../../go.work), and Rust matching
  [rust-toolchain.toml](../../rust-toolchain.toml), including rustfmt and Clippy.
  They cover the Rust Git service and the Go API, controller manager, OIDC
  bridge, secret-material, observability and CDC modules, not the admin frontend.
- Docker with the Compose plugin is required for container workflows and Compose
  validation. Bootstrap needs `curl` and `jq`; Compose validation also needs `jq`.
- Generation needs the appropriate local tools. Protobuf generation uses Buf and
  local Go/Rust plugins; see the
  [protobuf workflow](../developer-guide.md#protobuf).
- Dependency downloads may require network access. In particular, `make lint`
  installs `staticcheck@latest` before running it; it is not an offline-only check.

## Everyday development

| Command | Behavior and useful options |
| --- | --- |
| `make dev` | Generate/enroll local credentials and run all three native core services in the foreground, with shutdown trapping. Configure required API/Git secrets first. |
| `make git` | Run the native Git service; `GIT_DATA_DIR` defaults to `.gitstore/repos`. |
| `make api` | Run the native API with its `.env` or environment configuration. Generate its separate issuer signing key if absent. |
| `make controller` | Run the native controller using an existing signing record and enrolled UID; `CONTROLLER_CHECKPOINT_DIR` defaults to `.gitstore/checkpoints`. |
| `make compose` | Validate local config, then build/start all core services using shared `CONFIG_FILE=./config/config.toml`; no service `.env` files required. Default datastore is `memdb`. |
| `make scylla` | Start only Scylla services. Default `PROFILE=single`; `PROFILE=cluster` selects three nodes, with `SCYLLA_CLUSTER_SMP=1` per node by default. |
| `make oidc` | Build/start only the optional reference OIDC stack. Required secrets are listed in [the environment example](../../config/oidc/oidc.env.example). |
| `make ps` | Show Compose service status. |
| `make logs SERVICE=api` | Follow logs; omit `SERVICE` for all services. |
| `make stop SERVICE=api` | Stop the selected service; omit `SERVICE` to stop all. |
| `make down` | Stop/remove Compose services and networks, retaining volumes. |

Choose native or container startup; do not run both against the same ports or
storage. The Git service supports exactly one active process per deployment.
Never share a controller checkpoint directory between running processes.

```bash
make compose DETACH=1
make compose DATASTORE=scylla PROFILE=cluster DETACH=1
make compose CONFIG_FILE=./config/config.stage.toml DETACH=1
```

These are alternative startup choices. `DETACH=1` backgrounds Compose startup;
without it startup remains in the foreground. `COMPOSE_BAKE=true` is the default
Compose build setting. Add `IDENTITY=oidc` to `make compose` to include the
reference identity stack, and pass it to lifecycle commands for that stack too.
`SERVICE=scylla` groups all Scylla variants; `SERVICE=oidc` groups the OIDC stack
when used with `IDENTITY=oidc`. `SERVICE` scopes `logs` and `stop`, not `down`.

Deployment copies, including `gitstore-dev/quickstart`, must keep the reference
identity image pins, three schema mounts, hook configuration, private callback
and mail wiring, policy vocabulary and named listener ports synchronized.
UserDir selection remains independent of the AuthN chain. Preserve identity
storage and review the [identity provider settings](../configuration.md#authorization-and-user-directory)
before replacing APIs or removing callback configuration; copying an overlay
does not migrate existing identities or make older schemas compatible.

For separately started native services, start Git/API, then:

```bash
make secret TARGET=signing-key
make enroll-controller-serviceaccount
make controller
```

See [local development and native credential setup](../developer-guide.md#local-development)
for API/Git environment prerequisites, enrollment credentials, and consistent
`CONTROLLER_*` overrides. `make dev` and `make compose` automate their own
credential generation/enrollment. Shipped local credentials are development-only.

Admin GraphQL uses `http://localhost:4000/admin/graphql`; native Storefront uses
`http://localhost:4001/storefront/graphql` (Compose publishes it on host port
4100). Storefront currently returns HTTP 503 with `Cache-Control: no-store`,
not a published catalog. Operational endpoints such as
`/health` and `/ready` stay at the Admin root. The old `/graphql` endpoint is
not supported.

## Build, test, lint and PR readiness

| Command | Scope |
| --- | --- |
| `make build` | Build the Rust service and all six Go service/shared modules. |
| `make test` | Default `TARGET=all`: check generated authorization catalogs and both GraphQL schemas, run shell/contract checks and Rust tests, then Go module tests with race detection and coverage. Includes local capacity-contract regressions, not deployed capacity scenarios. |
| `make test TARGET=datastore` | Backend-neutral/memdb datastore contracts; no external database needed. |
| `make test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_ADDR=127.0.0.1:9042` | Tagged datastore contracts and configured ServiceAccount lifecycle against reachable Scylla; does not start Scylla. |
| `make lint` | Check Rust formatting/Clippy, Go formatting, `go vet` and Staticcheck. Reports formatting problems rather than rewriting source. |
| `make pr-ready` | Run lint, build, the full default test suite, license checks and credential checks before creating a PR. |

`build` and `lint` do not have component `TARGET` selectors. For a small change,
use the existing module-level commands in the
[developer guide](../developer-guide.md#tests-and-pr-readiness) for focused checks.
`pr-ready` always forces the full default tests even if `TARGET` is supplied;
it does **not** include config/Compose validation. Run `make check TARGET=all`
separately when those checks are needed.

The opt-in `make test TARGET=secret-integration` modifies disposable resources
and requires an explicitly owned deployment, not an operator environment.
Set `SECRET_TEST_OWNED_DEPLOYMENT=1`, `SECRET_TEST_API_A`, `SECRET_TEST_API_B`
and `SECRET_TEST_TOKEN_FILE`. See
[secret-material development](secret-material.md) for topology and identity
prerequisites.

## Generation and validation

```bash
make generate TARGET=authz         # Authorization catalogs
make generate TARGET=all           # Go generation, including both GraphQL schemas
make check TARGET=all
```

Generation rewrites committed sources; review and include the resulting diff.
Generated-source checks in `make test` and `make check TARGET=all` reject drift
without rewriting files. For GraphQL-only work, use
[the schema generation workflow](../developer-guide.md#graphql). Protobuf
contracts and committed Go/Rust stubs use the
[Buf workflow](../developer-guide.md#protobuf), not a `TARGET=proto` selector.

| `make check TARGET=...` | What it checks |
| --- | --- |
| `config` | Selected configuration and RBAC policy via `gitctl validate-local-config`. Override `CONFIG_FILE` and `POLICY_FILE` as needed. |
| `compose` | Config validation plus rendered local-profile arguments and read-only/isolated credential mounts; does not start services. |
| `licenses` | Go/Rust/JS license headers, both whole-tree and relative to `DIFF_BASE=origin/main`; the base ref must exist locally. |
| `credentials` | Enrollment-output regressions and credential/log-leakage checks; includes focused Go tests. |
| `all` | All four families above plus generated authorization catalog and both GraphQL schema checks. |
| `infrastructure` | Opt-in OpenTofu formatting, isolated initialization, validation and mocked topology tests. Requires OpenTofu and the pinned provider download; use `PROFILE=digitalocean`. |

Checks can compile/run Go helpers or tests; `check` is not synonymous with a
documentation-only linter. Infrastructure checks do not provision resources.
For reviewed provisioning with `make bootstrap TARGET=infrastructure`, follow
the [DigitalOcean runbook](../runbooks/digitalocean-provisioning.md).

## Local fixtures, credentials and cleanup

### Disposable Linux runner test deployment

This is a contributor fixture, not a production deployment. It creates two
API test hosts, exactly one Git service and a metadata-only issuer inside one
Linux runner container, with a separate uniquely named Scylla container on an
exclusively owned internal network and a fresh labeled Docker-managed volume.
Scylla uses a 2 GiB memory setting. The fixture uses
generated password identities, private configuration, ephemeral loopback ports
and explicit ownership receipts; it never adopts shared Compose services.

The host requires Python 3.11+, Docker and cached Linux images. Explicitly
identify the intended daemon's local Unix socket and trusted Docker server ID.
For Docker Desktop, use the socket endpoint of the intended Desktop context,
not an assumed `/var/run/docker.sock`. The harness does not inspect or copy
operator context/registry configuration, inherit `DOCKER_HOST`/`DOCKER_CONTEXT`,
or support remote/TLS endpoints. It stores the selected endpoint/ID privately,
and preparation creates a persistent hard link to the selected Unix socket
inside the exclusively owned private fixture directory. This requires a
filesystem supporting socket hard links, permitted hard-link ownership, and
the socket and fixture on the same filesystem; unsupported cases fail closed.
Preparation does not contact the daemon.

Every later CLI connection uses that private pinned inode, including identity
checks, builds and cleanup. Replacing the public socket pathname cannot redirect
operations or orphan their reachability while the original daemon stays alive.
The pin remains with the private receipt for the entire fixture lifetime,
including retained storage after cleanup. It is never automatically replaced,
removed or remapped. If the pinned daemon exits or the private pin changes,
commands fail without falling back to the public endpoint. The private fixture
directory must remain exclusively owned, not concurrently modified by another
same-UID/root process. The daemon and all actors with access to it must also be
trusted; Docker volume labels cannot prevent replacement by a daemon operator.

Supply explicit
API/Go and Git/Rust builder images with their existing dependencies/caches and
a runtime base containing Python 3.11+. All three images must
have the same Linux architecture and compatible runtime libraries, including
the Git executable's native library dependencies. The runner uses Linux pidfds and procfs; macOS does not
need native pidfds or Darwin executables. Actual Docker Desktop execution is
not yet qualified: local safety tests do not prove a deployable image.
The image defaults to a non-root user. The owned runtime overrides this with
the invoking host UID and GID so it can access the private bind-mounted fixture;
it drops all capabilities and disables privilege escalation. Running the
command as host root therefore also runs the fixture as root. The same runtime
user owns the child processes; pidfds alone do not require root. Bind-mount
identity and permission behavior still require qualification on the selected
Docker engine, including Docker Desktop.

Builds use the current working-tree bytes, including modified tracked inputs,
with an explicit snapshot digest and ELF artifact attestation. They do not
pretend the checkout is clean or change the existing capacity receipt contract.
Untracked component build inputs, source changes after preparation and mismatched
artifacts are rejected. Build networking and dependency downloads are disabled.
Snapshot membership includes every file, symlink and directory; added files,
unexpected directories, special files and removed inputs are rejected without
following directory symlinks. Builds receive only a bounded, verified
manifest archive through a read-only standard-input descriptor, never the
mutable snapshot directory. The tar is exclusively created inside the private
fixture root, verified, reopened read-only and unlinked with all writable
handles closed before Docker receives it. This avoids a full in-memory tar
copy while keeping the input independent of subsequent pathname changes.
Failed capture or sealing removes only the verified owned temporary inode.
A changed pathname or cleanup failure is retained and reported, without retry
or deletion of replacement files.
Subsequent filesystem changes cannot enter that archive, and post-build source
checks prevent publishing a changed-source attestation. Builder source
directories must be freshly created, preventing cached-image overlays from
introducing unmanifested input.
Preparation permits at most 32,768 source files, 640 MiB of vendored payload
and 16 MiB manifests; the complete tar, including metadata and padding, is
bounded to 1 GiB. Existing per-file and archive limits remain enforced.
The build tar consumes private disk space while its descriptor is in use;
capture memory is bounded by individual files rather than the full tar.
The explicit offline build uses Docker's classic daemon builder and cached
image IDs, with no BuildKit frontend or registry resolution. A daemon without
that builder fails closed; there is no automatic downloader/backend fallback.
The fixture never automatically pulls images, installs tools, reads registry
credentials, or copies local `.env` files. Scylla must also be cached locally.
For offline Go compilation, preparation can copy only the declared external
module/version pairs from an existing download cache. Supply its
`cache/download` directory, not the whole module cache. ZIP and `go.mod`
checksums must match the snapshotted repository checksum files. Local
replacements remain source inputs. External requested and replacement module
paths must exactly match the reviewed public-upstream allowlist; hostname,
path-prefix and checksum membership do not establish permission. Unknown
modules fail before cache copying, with no network visibility checks. Missing
or mismatched pins also fail without downloading. ZIPs with directory entries
are explicitly unsupported and rejected rather than hashing only their files.
ZIP member names altered by interpretation, including NUL truncation, are
rejected before hashing or copying.
The input cache is read
only, never mounted or altered; unrelated files and cached origin/authentication
metadata are not copied.

For Rust, `ISOLATED_CARGO_REGISTRY_CACHE` selects an existing user-owned
Cargo `registry` directory, not the entire Cargo home. Preparation requires the
complete public crates.io archive closure from the Git service lockfile,
verifies every crate archive against its locked checksum, and runs
`cargo vendor --locked --offline` with a fresh temporary Cargo home. Missing
archives fail preparation with their locked crate names and versions; they
are never downloaded. Git, private and alternate registries are unsupported.
Preparation resolves Cargo and rustc directly from the user-owned installed
Rustup toolchain matching `rust-toolchain.toml`, so a Rustup proxy on `PATH`
works without exposing the proxy to a sanitized `HOME`. It verifies both
tool versions and runs without the user's Cargo/Rustup home configuration or
automatic toolchain installation; unavailable or permission-denied toolchains
fail preparation.
Host Cargo consumes selected cached sparse-index records during vendoring;
those records are unauthenticated metadata and are never copied into the
source/build context. Only Cargo-generated vendored sources and a fixed
source-replacement config are transferred. Credentials, raw index records,
origin headers, unrelated versions, user-cache unpacked sources and compiled
artifacts are excluded. Present corrupt or unsafe archives fail preparation.
Owned vendored regular files are normalized to mode 0644 or 0755 according
to executable status before attestation, including safe restrictive archive
permissions. Links, special files and set-ID bits are rejected before
descriptor-based permission changes; subsequent mode or content changes
invalidate the prepared snapshot.
The Cargo vendor child uses umask 022 for predictable public file modes,
independent of the caller's umask; owned fixture roots and receipts remain
private.
When the offline Docker build reports a canonical missing crate, the fixture
reports only its validated lockfile name and version. Ambiguous missing versions,
unrecognized output and unrelated Docker/compiler failures remain generic
refusals; permission failures remain distinct. Child output is not echoed.

The owned dependency files and exact membership manifest contribute to the
source digest. Separate Go and Cargo dependency digests are checked in artifact
attestation; the Cargo digest covers the exact generated vendor tree and config.
Go compiles with a fresh private module cache, readonly manifests and no network;
Cargo uses a fresh private Cargo home with the generated vendor config and
`--offline --locked`; no runtime packages are installed automatically.

```sh
# RUN is a new, nonexistent direct child of this worktree's .gitstore.
make compose PROFILE=isolated ACTION=prepare ISOLATED_DEPLOYMENT_DIR="$RUN" \
  ISOLATED_DOCKER_HOST="$VERIFIED_UNIX_ENDPOINT" \
  ISOLATED_DOCKER_ID="$TRUSTED_DOCKER_SERVER_ID" \
  ISOLATED_GO_MODULE_CACHE="$VERIFIED_GO_DOWNLOAD_CACHE" \
  ISOLATED_CARGO_REGISTRY_CACHE="$VERIFIED_CARGO_REGISTRY_CACHE"
make build PROFILE=isolated ISOLATED_DEPLOYMENT_DIR="$RUN" \
  ISOLATED_API_BUILDER_IMAGE="$CACHED_API_BUILDER" \
  ISOLATED_GIT_BUILDER_IMAGE="$CACHED_GIT_BUILDER" \
  ISOLATED_RUNNER_BASE_IMAGE="$CACHED_PYTHON_LSOF_RUNTIME"
make compose PROFILE=isolated ACTION=up ISOLATED_DEPLOYMENT_DIR="$RUN" \
  ISOLATED_SCYLLA_IMAGE="$LOCAL_SCYLLA_IMAGE"
make ps PROFILE=isolated ISOLATED_DEPLOYMENT_DIR="$RUN"
make stop PROFILE=isolated ISOLATED_DEPLOYMENT_DIR="$RUN"
make down PROFILE=isolated ISOLATED_DEPLOYMENT_DIR="$RUN"
```

`prepare` exclusively creates the directory, private ownership receipt and
source snapshot. `build` creates an offline source-matched Linux image and
exports its attestation using a fresh stopped owned container.
Missing cached images report the required reference without pulling it.
Daemon, permission and unrecognized errors remain fail-closed and do not
expose child-command output.
`up` starts only a prepared fixture, creates a new keyspace, and verifies each
Admin readiness route and private Git gRPC listener belong to live recorded
runner processes. It checks liveness again after generating private tokens.
HTTP and Git gRPC listeners are private to the runner; no host ports are
published. `ps` reports observed
native liveness and Git readiness, not merely saved PID counts.
A failed or stopped fixture cannot be resumed; preserve
its receipt, perform verified cleanup, and prepare a new directory.

Before creating a volume, network or container, the harness synchronizes a private
intent containing its deterministic name, fresh creation nonce and exact
configuration. Lost or malformed responses remain explicitly ambiguous;
`ps` lists pending creations rather than reporting successful cleanup.
`down` recovers only matching names, owner/nonce/configuration labels, image,
command, mounts, security settings and exclusive network membership. It never
adopts a pre-existing name or a conflicting resource.

`stop` and `down` adopt only already-existing, fully verified resources. If a
pending creation is not visible, they retain the intent and fail without
replaying it or marking the fixture stopped. Duplicate network results require
independent ownership/configuration verification before removal. Conflicts,
permission failures and ambiguous responses preserve all receipts and storage.
Repeated cleanup checks recorded IDs and never adopts a reused name.

The runner's private `test-environment.json` identifies internal endpoints
and token-file paths; it contains no raw passwords or tokens. The probe reads
its token from the existing private runtime bind mount, not the image or the
host control request. Run the one
supported capabilities/discovery integration probe from the repository root
after `up`:

```sh
CAPABILITIES_DISCOVERY_TEST_RUN=1 CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT=1 \
RBAC_TEST_RUN=1 RBAC_TEST_OWNED_DEPLOYMENT=1 \
  python3 scripts/isolated-runner.py capabilities-discovery --root "$RUN"
```

This executes only the source-attested
`TestCapabilitiesDiscoveryProtectedAndMetadataIntegration` test inside the
runner's private network. It does not publish ports. All four explicit gates
are required; the runner verifies distinct API URLs, Git URL, namespace
and private token-file permissions, and suppresses test output. A skipped or unselected test is not a pass. A failed test
(including missing provider grants) returns failure; credentials and arbitrary
child output are not printed. The integration binary is expected at
`/opt/fixture/artifacts/capabilities-discovery`, with its source digest in the
image artifact attestation. The runner fails closed if the source manifest or
attested binary is missing; it does not compile, download or fall back to
another test. The default fixture has a deny-all policy and does not seed the
namespace or grant the probe identity access. The selected provider must support
`product.list/inNamespace` and grant that operation and protected deployment
diagnostics/configuration reads. Before running it, provide the owned namespace,
grants, and available OIDC metadata source, and verify both API replicas are
ready. Without those prerequisites the probe fails; startup alone does not
provide them. Trusted-group and unsupported/unavailable-provider cases need
separate setup.
This fixture does not provision controllers, a publicly isolated proxy or a
non-Admin listener. Its metadata issuer does not implement OAuth login or issue
signed OIDC tokens. Component tests and fixture startup do not certify deployed
acceptance, real metadata expiry, mixed-version behavior or production capacity.

Host and Linux ownership receipts are separate. Cleanup verifies directory
identity, exact container/network IDs, labels, image, user, security boundary,
the recorded datastore volume and exclusive network membership. The runner
receives no Docker socket or operator credentials. Its supervisor retains
unreaped children and
pidfds, serves a private authenticated control socket and exits only after
graceful verified child shutdown. If startup has not yet opened its control
socket, cleanup retries shutdown with bounded backoff until acknowledged or
the shutdown deadline expires; status polling follows acknowledgement.
Once the control socket is available, `make ps PROFILE=isolated` reports a
failed startup's fixed stage and sanitized failure category, including when
subsequent cleanup is refused. It never includes exception text or child output.
The 45-second runtime shutdown budget includes Docker daemon identity checks,
container inspections, control requests and sleeps; each command receives only
the remaining budget. Timeouts retain all resources and receipts.
A child whose pidfd cannot be acquired is forgotten only after its direct
parent confirms termination and reaping. Otherwise cleanup retains it.
Cleanup refusal leaves the supervisor alive;
there is no numeric-PID, force-removal, prune or automatic SIGKILL fallback.
Scylla receives only TERM, and removal requires observed exit. `stop` retains
containers/network; `down` removes stopped verified containers before their
empty network. Both retain private files, source snapshots, images and all
Git/datastore storage, including the recorded labeled volume; neither
recursively removes directories.

Keep private files out of Git and public logs. Run local mocked safety tests
with `python3 scripts/test-isolated-deployment.py`. On Linux this also tests teardown
of one fresh, test-owned Python child; it does not start an API, Git service or
database. To also run the actual offline
configuration CLI, set `ISOLATED_DEPLOYMENT_GO` to an installed Go executable
and `ISOLATED_DEPLOYMENT_GOMODCACHE` / `ISOLATED_DEPLOYMENT_GOCACHE` to its
existing caches. That optional check creates only fresh private test files;
it neither starts the deployment nor downloads dependencies.
Set `ISOLATED_DEPLOYMENT_DOCKER=1` to exercise the installed Docker CLI against
fresh in-process Unix HTTP stubs, including replacement of their public socket.
This optional regression contacts no real Docker daemon or external service.

These commands write files or call a live API. Verify paths and endpoints before
running them; keep private keys, tokens and `.env` files out of Git and logs.

| Command family | Selectors, inputs and effects |
| --- | --- |
| `make bootstrap TARGET=all` | Create the Namespace then Repository. Other resource selectors: `token`, `namespace`, `repository`; Repository-only requires an existing Namespace. Needs a running `API_URL` (default `http://localhost:4000/admin/graphql`). |
| `make secret TARGET=jwt` | Update the API `.env` JWT secret. |
| `make secret TARGET=grpc-hmac` | Write the same newly generated RPC secret to API and Git-service `.env` files; coordinate both services when changing it. |
| `make secret TARGET=signing-key` | Create controller PEM + JSON record by default. Optional `DESTINATION_PATH`, `RECORD_OUTPUT_PATH`, `CONTROLLER_SERVICEACCOUNT_KEY_ID`; custom destinations default to `<DESTINATION_PATH>.json`, and `RECORD_OUTPUT_PATH=` requests PEM only. Existing keys/identical records are preserved; differing records are rejected. |
| `make add-user USERNAME=<name> PASSWORD='<password>'` | Atomically add to `USERS_FILE` (default `config/users.yaml`), rejecting duplicates. Optional `EMAIL`, `DISPLAY_NAME`. Does not grant a role. |
| `make hash-user-password PASSWORD='<password>'` | Print a bcrypt hash for manual user-file maintenance. |
| `make add-role ROLE=<name> ALLOW=<canonical-actions>` | Add an allow-only role in `POLICY_FILE` (default `config/policy.yaml`); `SCOPE=cluster` by default, or `namespace`. No `DENY` or legacy actions. |
| `make assign-role SUBJECT=<name> ROLE=<name>` | Add a typed binding; defaults `SUBJECT_KIND=User`, `ROLE_KIND=ClusterRole`, `SCOPE=cluster`. Namespace scope requires explicit `NAMESPACE`; subject kinds also include `Group`/`ServiceAccount`, role kinds also include `Role`. |
| `make clean TARGET=git-data CONFIRM=1` | Recursively delete only `GIT_DATA_DIR` (default `.gitstore/repos`). |
| `make clean TARGET=controller-checkpoints CONFIRM=1` | Recursively delete only `CONTROLLER_CHECKPOINT_DIR` (default `.gitstore/checkpoints`). |

Bootstrap resource defaults are `NAMESPACE=gitstore-test`, `REPOSITORY=catalog`,
`DEFAULT_BRANCH=main`, `NAMESPACE_DISPLAY_NAME='GitStore Test'` and
`NAMESPACE_TIER=ORGANIZATION`. Resource creation prefers `BOOTSTRAP_TOKEN`, then
the cached token (`BOOTSTRAP_TOKEN_CACHE=.gitstore/bootstrap-token`), otherwise
logs in using `ADMIN_USERNAME=admin` and required `ADMIN_PASSWORD`.
`TARGET=token` always requires `ADMIN_PASSWORD`, prints the token and caches it;
do not capture that output in shared logs.

Stop affected native processes before cleanup and inspect any directory
overrides. Cleanup requires `CONFIRM=1`, rejects unsafe paths and never removes
Docker volumes; it is not a general workspace reset.

## Capacity and fault testing

`make capacity TARGET=<subsystem> PROFILE=<scenario>
MODE=<diagnostic|alpha|production>` and `make chaos` are opt-in, not substitutes
for `pr-ready`. They can generate sustained load, create resources or disrupt
containers. Here `PROFILE` selects a scenario, not the Scylla startup topology.
Use the dedicated [capacity](../../tests/capacity/README.md) and
[chaos](../../tests/chaos/README.md) guides for supported combinations, explicit
ownership/confirmation requirements and evidence options before running them.
