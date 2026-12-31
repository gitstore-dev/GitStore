# Workspace commands, configuration and helper instructions

GraphQL clients use complete `/admin/graphql` URLs; operational URLs stay at the
Admin root. Keep named Admin/Storefront ports explicit in replica mappings.
The existing aggregate generated-source check covers both endpoint schemas.
`api/endpoint-split` uses the capacity dispatcher and the connected-evidence
prerequisites documented in `tests/capacity/README.md`.

These instructions also apply to the root `Makefile`, Compose files,
container wiring and configuration.

- API role selection uses `api.roles` / `GITSTORE_API__ROLES` or the same
  binary's optional `serve --roles` / `serve --all` flags. The default omits
  Storefront; endpoint-boundary fixtures must explicitly select `storefront`.
  GraphQL layout and deployment advertisements are independent settings;
  see `../docs/api-runtime-roles.md`. Do not infer public URLs from
  local ports or add role-specific binaries/Makefile targets.

- Use the root Makefile as the public interface and `make help` for current
  commands. Extend existing selector families (`TARGET`, `PROFILE`,
  `DATASTORE`) and helpers, not feature-specific public targets or overlays.
- `make check TARGET=licenses` uses `check-license-headers.sh` for all source
  languages. Keep staged checks index-only, language-specific generated
  exceptions and pinned upstream Apache attribution intact. Focused
  regressions in `test-license-headers.sh` also run in the default test suite.
- `install-git-hooks.sh` resolves Git's clone-shared hook directory from either
  checkout type. Installation affects every linked worktree, never changes
  hook configuration and refuses custom hook paths or differing existing
  hooks. Test installation only in fresh test-owned repositories/worktrees.
- Keep command documentation in the relevant README and scoped instructions
  synchronized with supported behavior. Do not describe a proposed command
  as implemented.
- Existing `make build`, `make test`, `make lint` and `make pr-ready` include
  `shared/lifecycle` and the pinned `shared/scylla-cdc-go` reader patch alongside
  the other Go modules. Shared modules retain standalone `GOWORK=off` CI checks.
- Default `make test` and `make pr-ready` include local Translation authoring,
  read/watch and evidence-oracle regressions. Native deployment, capacity and
  fault acceptance remain opt-in; those unit checks do not certify them.
- `make test TARGET=datastore DATASTORE=scylla` serializes tagged packages
  sharing one Scylla fixture, then runs the tagged API ServiceAccount lifecycle
  test; it does not serialize concurrent writers within each test.
  Preserve that scheduling in the command-dispatch regression.
  `SCYLLA_TEST_TIER=fast` (default, used by PR CI) skips the slow
  `TestProductVariantNative*` suites and stops at the first failure;
  `SCYLLA_TEST_TIER=full` runs everything and is the nightly CI tier.
- Go formatting checks use each module's selected `go env GOROOT` formatter,
  not an unrelated `gofmt` on `PATH`; formatter errors must fail lint.
- `make git`, `make api` and `make controller` run native services in the
  foreground. `make dev` prepares controller credentials offline before startup,
  retaining existing material and rejecting conflicts.
- `make compose` uses the `local` profile and shared `CONFIG_FILE`
  (default `./config/config.toml`), with memdb by default. `DATASTORE=scylla`
  selects Scylla; `PROFILE=cluster` selects the existing three-node overlay.
  `make scylla` runs Scylla alone. Reuse these files and selectors.
- `make compose PROFILE=isolated ACTION=prepare|up` coordinates an owned Linux
  runner container and one cached Scylla image on an exclusively owned internal
  network. Scylla uses a fresh Docker-managed volume with verified owner,
  creation-intent and configuration labels and a 2 GiB memory setting; record
  the volume name and retain it on cleanup. The runner contains two API test hosts, a singleton Git service and
  a metadata issuer; host-side lifecycle uses verified Docker IDs, not host
  PIDs. macOS is supported by this design, but actual Docker execution still
  requires qualification. Preparation requires `ISOLATED_DOCKER_HOST` (the
  intended context's Unix socket) and `ISOLATED_DOCKER_ID` (its trusted server
  ID). Preparation creates a persistent private hard link to the selected Unix
  socket without contacting its daemon. Require same-filesystem socket-hardlink
  support and permitted ownership; fail closed otherwise. Every later CLI
  connection, verification and cleanup must use the pinned inode, never the
  replaceable public pathname. Keep the pin for the entire fixture lifetime;
  no repinning, overwrite or fallback on daemon death. This relies on the
  exclusively owned private directory, not protection against another same-UID
  or root process modifying it. Never inherit another context/host or
  copy operator credentials. `prepare` captures a byte-verified working-tree
  snapshot without modifying unrelated edits. `make build PROFILE=isolated`
  requires explicit cached Linux builder/runtime images and builds offline;
  enforce exact snapshot membership and pass only manifest-verified immutable
  archive bytes to Docker, never the mutable context directory. Fresh builder
  source directories must reject existing image contents.
  Build input uses an exclusively created private fixture-owned bounded tar.
  Verify every captured entry and the source again; open the same inode
  read-only, unlink its pathname and close all writable handles before giving
  Docker that descriptor as stdin. Never hand Docker a mutable pathname or
  materialize the complete tar in memory. Retain post-build source validation.
  On failed capture/verification/sealing, unlink only the same owned temporary
  inode after descriptor/path identity checks. Do not retry failed unlink or
  delete a replaced pathname; retain safely and surface cleanup errors.
  Limits are 32,768 source files, 640 MiB vendored payload, 16 MiB manifests
  and 1 GiB complete tar including headers/padding; existing per-file/archive
  and tree-topology limits remain enforced.
  `ISOLATED_GO_MODULE_CACHE` selects an existing user-owned `cache/download`
  directory during preparation. Copy only manifest-required external pins
  after verifying ZIP and `go.mod` checksums; never alter/mount the shared cache
  or copy origin/authentication metadata. Reject symlink/special-file inputs,
  unknown modules using an explicit reviewed public module-path allowlist,
  never a hostname/prefix or manifest-derived policy; require external aliases
  and replacement targets to be allowlisted and never probe visibility.
  Reject ZIP directory entries explicitly rather than omitting them from h1,
  and reject missing/mismatched pins. Seal exact
  owned membership in the source digest and dependency artifact digest; retain
  readonly Go manifests, fresh module caches and offline Cargo/runtime stages.
  `ISOLATED_CARGO_REGISTRY_CACHE` selects an existing user-owned Cargo `registry`
  directory. Require the complete locked public crates.io archive closure,
  verify every archive against Cargo.lock, then run established `cargo vendor
  --locked --offline` with a fresh temporary Cargo home and sanitized environment.
  Resolve Cargo/rustc directly from the user-owned installed Rustup toolchain
  matching `rust-toolchain.toml`, verify both versions, and never rely on the
  Rustup proxy or copy Rustup/Cargo home configuration. Preserve permission
  errors as distinct safe failures; never install a missing toolchain.
  Any missing locked archive fails preparation with its exact name/version;
  never fetch it. Raw sparse-index metadata may be parsed by host Cargo during
  vendoring, but is untrusted and must never enter the source/build context.
  Transfer only Cargo's generated vendor tree and fixed source-replacement
  config; reject unsafe paths/archives, symlinks, special files and mismatches.
  Normalize owned regular vendor files to 0644 or 0755 according to executable
  status before attestation. Use descriptor-relative no-follow traversal and
  fchmod after checking ownership, regular type, inode and a single hardlink;
  reject links, special files and set-ID bits before changing permissions.
  Preserve normalized executable mode in source/artifact membership and
  detect subsequent mode/content mutation before building.
  Set umask 022 only for the Cargo vendor child, so generated public files have
  predictable modes under restrictive or group-writable caller umasks. Keep
  fixture roots and receipts private; never change the host process umask.
  Never copy credentials, raw index records/origin headers, unpacked user-cache
  sources or compiled artifacts; never modify/mount the shared registry cache.
  Bind exact vendored file membership and its digest through source/artifact/
  runtime checks, using a fresh Cargo home with `--offline --locked` and no
  network. Surface only canonical offline missing-crate failures matched to
  Cargo.lock; keep permission/daemon/compiler failures distinct and never echo
  arbitrary Docker or Cargo child output.
  Persist and synchronize deterministic-name creation intents before sending
  Docker create requests. Use fresh per-intent nonce/configuration labels and
  complete configuration/membership verification to recover lost responses.
  Never replay an absent pending creation: retain its intent and fail without
  creating anything or adopting conflicting names. Verify the attached
  volume's identity, labels and local driver before
  adopting, stopping or removing its container. Handle repeated cleanup by
  full recorded IDs, preserving all storage and the volume receipt.
  never pull images or install tools automatically. The runtime image needs
  Python 3.11+, Linux pidfds and procfs. Keep all HTTP and Git gRPC listeners
  on the runner's loopback interface without host port publishing, and mount no Docker socket or operator
  credentials. The runner retains child handles through graceful shutdown;
  refuse cleanup on mismatches/timeouts without force, prune or PID fallback.
  Retry busy shutdown requests with bounded backoff until acknowledged or the
  deadline expires; only then poll status. Retain resources on failure.
  Pass the same absolute deadline through inspections/control and Docker's
  daemon identity query and action. Cap every command and sleep by its remaining
  budget; timeout without retry, removal or a fresh per-command deadline.
  If child pidfd acquisition fails, remove the unmatched registration only
  after the direct parent's Popen confirms reaping; retain potentially live
  children and receipts otherwise.
  `make ps|stop|down PROFILE=isolated` verifies ownership; `down` removes only
  stopped exact containers and their empty verified network, retaining all
  storage and private receipts. This prepares unqualified fixtures, not
  deployed acceptance; see the Make reference for remaining fixture gaps.
- Use the existing `make ps`, `make logs`, `make stop` and `make down`
  lifecycle interface, with `SERVICE` where supported. Scope actions to
  explicitly owned deployments; never remove another deployment's storage.
- `make compose OBSERVABILITY=otel` uses the existing observability profile.
  Pass the same selector to lifecycle commands. Preserve native telemetry
  and the Git service's singleton storage semantics.
- `make compose IDENTITY=oidc` includes the optional reference provider;
  `make oidc` runs OIDC alone. Keep the same selector for lifecycle actions.
  See [../config/oidc/oidc.env.example](../config/oidc/oidc.env.example).
- Use the existing identity/bootstrap helpers for user records, role
  bindings, authentication material and resources. Preserve private material
  and never put credentials in versioned files, logs or diagnostic evidence.
- `/app/api gitctl migrate` prepares schema independently in the API image.
  Native helpers use `go run ./cmd/server gitctl` from `gitstore-api/`. With
  `GITSTORE_API__DATASTORE__SCYLLA__AUTO_MIGRATE=false`, API startup validates
  migration history read-only; the compatible default is `true`. This
  command does not transfer data. Read
  [../.claude/rules/scylla-migrations.md](../.claude/rules/scylla-migrations.md).
- The default API image is shell-less and runs as UID/GID `65532:65532`.
  Use its native `gitctl healthcheck` and separate offline `gitctl bootstrap
  api|controller` commands. Compose preparation jobs use the same runtime image;
  only API preparation mounts the issuer key. Local preparation publishes the
  controller public key in a separate API-readable volume; the configured UID
  needs no online enrollment or identity overlay. Native/remote installations
  can prepare and enroll each component on its own host. Keep
  existing keys and component-private mounts; add no bootstrap/debug image jobs.
- `make clean TARGET=<git-data|controller-checkpoints> CONFIRM=1` removes
  selected local runtime state, never Docker volumes.
- For capacity, profiling, chaos and owned-deployment helpers, read
  [../tests/capacity/AGENTS.md](../tests/capacity/AGENTS.md). Keep
  scenario-specific command details in the existing scenario documentation.
- `make chaos CHAOS_PROFILE=identity-restart` requires `CHAOS_CONFIRM=1`, one
  Kratos `CHAOS_TARGET` and a matching `CHAOS_OWNER` ownership label. The default
  label is `com.docker.compose.project`; owned fixtures can explicitly override
  `CHAOS_OWNERSHIP_LABEL`. Process restoration receipts are not authentication
  recovery passes; see [../tests/chaos/README.md](../tests/chaos/README.md).
- `make capacity TARGET=api PROFILE=readiness` retains health-only smoke
  behavior unless `CAPACITY_IDENTITY_READINESS=1`. Identity acceptance requires
  the private principal fixture, verified native counts, SDK timing/bounds
  and live-delivery companion; see [../tests/capacity/README.md](../tests/capacity/README.md).
  `CAPACITY_IDENTITY_CHAOS=1` additionally requires predeclared bounded fault
  windows, confirmed restart/recovery receipts and process-segmented counters;
  `USER_DIRECTORY_TEST_CHAOS=1` selects that opt-in owned driver.
- `CAPACITY_TRANSLATION_READINESS=1` selects authenticated exact-source reads
  for `api/readiness`, currently diagnostic-only. It requires a protected
  ten-namespace fixture and explicit ownership; never combine it with identity
  mode. `CAPACITY_TRANSLATION_PUSHES=1` adds the automatically coordinated
  bounded Git companion and shared preparation/load barrier. Thirty seconds
  of read warmup include twenty verified pushes; fifteen seconds of read
  cooldown and retained watches bracket the final original resource scrape.
  Count preparation separately, retain source/target/history joins and measure
  the complete unchanged offered window and its own latency distribution.
  Preserve sub-second load timestamps when joining the precise preparation
  barrier; whole-second truncation cannot prove the complete cooldown.
  Neither read-only nor
  connected diagnostic receipts certify sustained/fault/production acceptance.
- `CAPACITY_RBAC_WORKLOAD=1` selects bounded owned native diagnostics or the
  strict healthy-alpha runner in `api/readiness` and `namespace/watch`, with
  `MODE=diagnostic|alpha`; production remains refused rather than falling back
  to a non-RBAC driver. Alpha requires full 1,800-second Namespace writing,
  1,860-second ordinary traffic, maximum root preamble, actual SDK bounds,
  revision-joined percentile gates and independent sealed postflight. Require the
  private seed/live-topology declarations documented in the capacity README.
  The default
  test suite covers the local scheduler/oracle contracts; these are not native
  dataset, propagation or fault-recovery evidence.
  The selected RBAC Go driver has a four-hour outer lifetime for bounded
  full-geometry setup plus load; individual operations, seed readback,
  propagation and workload deadlines remain unchanged.
- `make build TARGET=api|controller|git CAPACITY_BUILD_OUTPUT=<absolute-path>
  CAPACITY_BUILD_RECEIPT=<absolute-path>` produces private source/artifact
  receipts from a clean checkout. `CAPACITY_BUILD_KIND=owned-rbac` selects only
  the existing owned API or controller test host; the default `release` recipe does not bypass
  production activation. Matching source-identical receipts permit artifact
  reuse; never adopt or overwrite an unreceipted/live binary. See the capacity
  README for the complete private deployment/evidence contract.
- `make chaos CHAOS_RBAC=1` or `CHAOS_TRANSLATION=1` requires an owned target
  and a predeclared fault
  window of at most 30 seconds. Controller restart also requires an unchanged
  owned peer with non-overlapping writable checkpoint mounts. Journal-source
  pause affects all consumers, not one receiver; injector/restoration receipts
  never certify domain recovery. See [../tests/chaos/README.md](../tests/chaos/README.md).
  The selectors cannot be combined. Translation API restart additionally
  requires an unchanged owned API peer.

## Infrastructure command instructions

- Reuse the root Makefile selector families and existing helpers.
- `make bootstrap TARGET=infrastructure PROFILE=digitalocean ACTION=<init|plan|show|apply|output>`
  operates `deploy/digitalocean`. The default action is `plan`; `apply` consumes
  the reviewed saved plan without prompting. Never invoke it from checks.
- `init` requires `INFRA_BACKEND_CONFIG`; `plan` requires `INFRA_VAR_FILE`.
  Use absolute paths to private files and environment-based credentials.
- `make check TARGET=infrastructure PROFILE=digitalocean` runs formatting,
  backend-disabled initialization, validation and mocked topology tests. It is
  opt-in because it needs OpenTofu and the pinned provider download; `TOFU_BIN`
  overrides the executable.
- Provisioning prepares hosts and storage, not running application containers.
  Follow `../docs/digitalocean-provisioning.md` for runtime handoff,
  state protection, singleton Git fencing and retained-volume recovery.

## Signing and enrollment commands

- `make secret TARGET=signing-key` generates the native controller's matching
  PEM and JSON record. With `DESTINATION_PATH`, the default record is
  `<DESTINATION_PATH>.json`; `RECORD_OUTPUT_PATH` overrides it, and an explicitly
  empty value requests PEM only. Relative output paths resolve from the root.
  Preserve existing keys and identical records; reject differing records.
- `make enroll-controller-serviceaccount` explicitly enrolls the existing
  public key and saves the API-assigned UID. It does not generate private
  material or JSON. Development fixture credentials are for local APIs only.
- `make controller` consumes the existing record and local configured UID; set
  `CONTROLLER_SERVICEACCOUNT_UID=` to use an explicitly enrolled identity file.
  It must not regenerate credentials. Keep `CONTROLLER_*` overrides consistent.
- `make dev` prepares local credentials offline and starts all three native
  core services with shutdown trapping. See `../docs/developer-guide.md`.
- Extend the existing Makefile selector families; do not add feature-specific
  public targets.
