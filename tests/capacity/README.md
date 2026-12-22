# GitStore capacity profiles

`api/endpoint-split` measures Admin and the unavailable Storefront boundary:

Select `storefront` explicitly on the test-owned APIs serving the public
boundary (`api.roles` or `GITSTORE_API__ROLES`). The runtime default and
`--all` omit that role until publication prerequisites are implemented.
This profile verifies Admin readiness through `/ready/admin`; aggregate
readiness remains unavailable while the selected Storefront boundary is
unavailable. Other profiles retain aggregate readiness checks.

```sh
CAPACITY_ADMIN_URLS=http://localhost:4000/admin/graphql \
CAPACITY_STOREFRONT_URLS=http://localhost:4100/storefront/graphql \
make capacity TARGET=api PROFILE=endpoint-split MODE=diagnostic
```

URLs are complete and may be comma-separated for two replicas. Diagnostics
default to ten seconds at 100 public requests/s and ten Admin probes/s;
`CAPACITY_DURATION` changes diagnostic duration only. Acceptance uses 30 minutes
at baseline, five minutes at twice the public rate, then 30 seconds of recovery.
Use the existing private `CAPACITY_TOKEN_FILE` mechanism for credentials.
The probe is `__typename`; authoring/status/push/watch correctness needs the
connected drivers as well. Never target an operator deployment implicitly.

Acceptance requires existing API readiness manifests/process verification,
`CAPACITY_OWNED_PROJECT`, two `CAPACITY_CONTROLLER_CONTAINERS`, one
`CAPACITY_GIT_SERVICE_CONTAINER`, and `CAPACITY_DATASET_RECEIPT`. The verified
retained dataset receipt contains `verified=true`, `products>=5000000`,
`categories>=10000`, two distinct `targets` and a SHA-256 `digest`. Inspect actual
processes and verify the dataset independently; a manifest alone is insufficient.

Use a fresh test-owned native-push repository for a repeatable timed workload;
retain the datastore baseline and all earlier repository histories. Record the
repository identity and initial commit count with the configuration. Clones retain
full history; do not use shallow clones or extend command deadlines to hide setup
failures from an accumulated fixture.

The default `make test` and `make pr-ready` suites include local endpoint receipt,
bounded push scheduling and controller counter-reset regressions. Controller
progress compares one scrape's process identity and success counter: an unchanged
process must advance, while a replacement must record successful work. Restarting
without successful work does not pass. Live workloads remain explicit opt-ins.

Acceptance automatically runs the existing repository workload/oracle with its
own endpoint profile: twenty durable observers and two authoring operations/s,
plus eight k6 Admin probes/s. It preserves the larger `repository/lifecycle`
acceptance gates. The public load remains 100 requests/s, then 200/s for overload.
Native pushes run separately at one/s with one worker by default and three
pending offers per worker. Full pending budgets and missed producer deadlines
count as dropped. Receipts identify `bounded-pending/v1`, the pending capacity
and dispatch-delay distribution; push latency includes waiting from the original
scheduled offer through acknowledgement. Pending work drains within the recorded
completion window. A sustained rate above service capacity still exhausts the
budget and fails the zero-drop gate. The acknowledgement verification queue is
also finite. Every acknowledged commit must appear with the same UID,
revision and Ready state on both Admin APIs within sixty seconds; those oracle
reads are measurement overhead in addition to the offered workload.
Two additional measurement streams require the same UID/commit through the
durable journal on both APIs and resume from their last cursor after disconnect.
The Git fixtures use normal clones and `fetch.negotiationAlgorithm=noop`.
That client setting skips have/ACK negotiation and can increase transferred pack
data; these runs therefore do not certify incremental negotiation. The native
service implements have/ACK responses and incremental pack boundaries, with
dedicated protocol tests. Shallow/depth handling is not implemented, so retain
full-history clones. Existing command deadlines and output bounds still apply.
Prepare an empty owned workload namespace separately from the preserved catalog
baseline, and a separate native-push repository inside that namespace. This keeps
baseline Git trees out of authoring measurements and avoids competing clients on
one branch. Setup never clones the retained catalog repository. The HTTP runners
preallocate their declared maximum pools (100 public and 20 Admin clients) before
measurement; client allocation is not part of the offered workload.

Supply the usual `REPOSITORY_API_A/B`, `REPOSITORY_CONTROLLER_A/B`, private
`CAPACITY_TOKEN_FILE`, and an owned API-B replacement watcher with a fresh
`REPOSITORY_REPLACEMENT_TRIGGER_FILE`. Provide `REPOSITORY_CAPACITY_NAMESPACE`
and `CAPACITY_PUSH_NAMESPACE` as the same explicit `endpoint-split-*` namespace,
plus its prepared `CAPACITY_PUSH_REMOTE` and `CAPACITY_PUSH_REPOSITORY`.
Set `GIT_URL` explicitly for the connected Git deletion/push parity checks. Keep
the retained baseline outside these writable fixtures. The namespace/repository
must be provisioned through normal bootstrap before the test; the runner does
not infer or mutate an existing catalog repository.

`CAPACITY_PROMETHEUS_URL` is required for acceptance, with shared OTLP/SDK
telemetry enabled on both APIs. Samples include effective runtime ceilings,
HTTP/WebSocket in-flight work, limiter cardinality, connection counts and process
CPU/RSS/GC. Construction/cleanup tests cover the same limits without relying on
query timings. Connected artifacts remain under the run's `connected/` directory;
background children own finite deadlines/process groups and are stopped on exit.
Drivers finish setup behind a shared, run-specific barrier before offered load
starts. Both driver receipts must cover the entire k6 window; late scheduled
pushes are counted as drops rather than disappearing through timer coalescing.
Receipts must match source/config/environment identity and the full load window.
Missing receipts, failed/dropped work or a measured ceiling breach fail acceptance.
Error rates are enforced separately per endpoint. Any public data or malformed
unavailable response fails outright. The final ten seconds of the recovery
allowance must restore Admin latency/success and unthrottled unavailable responses.

Boundary, publication-fixture and published-catalog outcomes are separate.
HTTP 503 throughput never counts as successful catalog reads. Publication/target
support and adversarial WebSocket pre-decode allocation bounds remain open.
A diagnostic pass is not production certification.

Capacity scenarios use k6 or focused Go harnesses for reproducible offered
load and threshold decisions. Run them only through the root Makefile:

```bash
make capacity TARGET=api PROFILE=readiness MODE=diagnostic \
  CAPACITY_BASE_URL=http://localhost:4000
```

Valid target/profile pairs are `api/readiness`, `api/endpoint-split`,
`api/authorization`, `namespace/admission`,
`namespace/validation`, `namespace/watch`, `namespace/recovery`,
`repository/lifecycle`, `product/lifecycle`, `product/listing`,
`category/hierarchy` and `scylla/soak`. `api/authorization` is diagnostic-only
until policy reload-soak
and zero-I/O acceptance evidence are complete. Admission is deployed k6 load;
validation is a two-helper-process soak, not a released API deployment.
`CAPACITY_PROFILE` is now only an internal k6 dispatch detail.
The dispatcher is the only public capacity entry point.

`product/listing` production qualification requires authenticated, request-bound
GraphQL process identity. Every preflight, load and postflight GraphQL `POST`
uses the bearer credential from `CAPACITY_TOKEN_FILE` and sends the configured
protected profiling diagnostic token through `CAPACITY_DIAGNOSTIC_TOKEN_FILE`
in `X-Gitstore-Diagnostic-Token`. Keep both token files private; their contents
are not written to evidence or logs. A successful `/admin/graphql` response
must carry the same live process identity as
`X-Gitstore-Process-Instance-Id`. Health, container addresses, published ports
and load metrics are not substitutes for that response header. Preflight and
postflight bind the response identity to `/metrics`
(`gitstore_api_process_instance_info`, with `process_start_time_seconds`) and
to the matching owned API container's direct metrics. Header names are read
case-insensitively. A proxy that serves GraphQL from one peer while exposing
metrics from another is rejected. Missing, mismatched, stale or restarted
identities also fail closed. The same owned containers, source revision and two
release replicas must remain unchanged through the 30-minute load.

The private `api-process-identities.json` receipt records
`identities[].processInstanceID`, `processStartTimeSeconds`, `endpoint` and
`container`. The post-load receipt uses the same fields in
`api-process-identities-after.json`; the final
`product-listing-verifier.json` records those proven identities as
`apiProcesses[].processInstanceID` alongside endpoint-to-container bindings.

The retained post-refusal gate is exercised separately by local shell mocks,
without deployment containers. The authorized mock accepts its GraphQL probe
only when both the bearer credential and diagnostic-token header match their
private fixture files, and returns a request-bound process identity. It requires exactly two release APIs, at least
three Scylla nodes with matching manifests, two unique receipt targets, an
absolute regular non-symlink dataset manifest, credentials, and fresh evidence
names. Inspect evidence excludes environment and other raw container details;
health-peer TCP mappings retain string ports for independent verifier checks.
The full-dataset scan checks page-index size, SHA, schema and root lookup,
accepting the scan's JSON encoding without a trailing newline. These synthetic
checks do not remove the production refusal or prove request routing.

The retained load and dataset proof contract remains unchanged, but is not
currently reachable as a qualification: it specifies 20 paginated reads/s for
30 minutes, even request distribution across two APIs, 250-item pages, and
independent bounded pre/post scans against the retained acknowledged dataset.
The pre-load scan binds a deterministic page index to the dataset proof; k6
checks each response's ordered identities, cursor chain, page size and
page-info. The post-load scan requires the same dataset and page index. A future
qualification still requires the exact source, zero dropped offers,
per-replica p95 ≤1s, p99 ≤3s, error rate <0.1%, and no result-set mismatch.
These load thresholds and local regressions do not establish endpoint-to-process
identity, pending-intent recovery, activation readiness, or fault recovery.
The blocked preflight does not change or clean up any deployment, dataset,
container, volume, or fault state.

The T027 recovery collector in `tests/integration/product_listing_recovery_capacity_test.go`
requires `PRODUCT_RECOVERY_LIVE_CAPTURE=1` for the file entry point; caller-authored
faults or state cannot supply physical evidence. It captures the native Scylla-tagged
`TestProductStateProbe` before injection and after recovery begins, and invokes the physical
`make chaos` runner itself through its command-runner interface. Use the existing
`api-restart` / `process-interruption` or `journal-interruption` / `cdc-replay` pair,
with `CHAOS_PROFILE`, `PRODUCT_RECOVERY_FAULT_CASE`, `CHAOS_TARGET`,
`CHAOS_CONFIRM=1`, `CHAOS_PRODUCT=1`, an explicit current fault window
(`CHAOS_WINDOW_START_MILLIS` and `CHAOS_WINDOW_END_MILLIS`), and the declared owned
target (plus `CHAOS_PEER_TARGET` naming an unchanged distinct API peer for
`api-restart`). The declared `recoveryStartAt` must equal the fault window's end;
the window remains within the runner's 30-second limit, and recovery must finish
within five minutes after that end.
The collector requires the absolute owned keyspace receipt, generator receipt and
`GITSTORE_TEST_SCYLLA_ADDR` (port 9042 is refused). Its evidence scope is private and
create-exclusive under `.gitstore/t027-live/<run-id>`.

Both native phases must match the exact 1,000 UID/operation set and owned
Namespace/keyspace; start must be all pending with the intent's positive claim
generation, and end all completed with that same claim generation. The canonical
authority fence is a separate generation and must independently be present and
positive; it is not compared numerically to the claim generation. The native probe's
per-item `residue` is a boolean and must be false in both phases. Scylla must remain
healthy, source hashes and timestamps monotonic, and completion must be within five
minutes of declared recovery start.

The collector validates the runner's `physical-action-receipt.json`: owner and
ownership label, profile, target container ID, keyspace/Namespace, current run ID,
injection/completion times inside the fault window, and recomputed SHA-256 for
the receipt and every manifest evidence file. It captures both API identities before
injection and again after the fault window. For `api-restart`, the targeted API must
have a new process ID and matching replacement container epoch between injection and
the recovery deadline, with the distinct peer unchanged; for `journal-interruption`,
both APIs must retain their process IDs and epochs. Both APIs must retain the same
build and configuration. Caller-supplied `Fault` data is rejected.
Only a real runner, live API capture and native probe from the same run/scope/time/source
configuration can set `source: live-capture` / `deployedProof: true`. Any injected
runner, API capture or probe reader remains non-deployed, even if its canned bundle is
otherwise consistent; a physical receipt by itself is consistency evidence only.
Focused local tests write canned bundles under `.gitstore/` and clean their own
run-scoped directories; they contact neither Docker nor Scylla. The existing capacity
selector's private evidence output remains separate from offline validation fixtures.

`CAPACITY_RBAC_WORKLOAD=1` selects bounded native RBAC diagnostics or the strict
healthy-alpha runner through `api/readiness` or `namespace/watch`, with
`MODE=diagnostic` or `MODE=alpha`. Production remains refused pending separate
larger-catalog interference and fault/recovery acceptance. Selection never falls
back to health-only readiness or ordinary Namespace watch load. Default health-only and identity
readiness selections are unchanged. Local regressions in the default test suite
cover exact offered/completed/dropped accounting, bounded scheduling/drain,
independent committed-revision expectations, private fixtures, topology
constraints and process-epoch counters. These checks do not certify native
dataset counts, replica propagation, fault recovery or sustained acceptance.
The shared local scheduler accepts a one-second or one-minute rate period;
an omitted period retains requests/second. The per-minute path schedules
50 writes/minute at original 1.2-second due times without integer rounding,
bursting or changing queue/drain bounds. Local driver tests do not establish a
sustained native pass.

Healthy alpha requires the full native dataset (1,000 Namespaces, 10,000 Roles
and 50,000 bindings), complete 60-resource imports, two APIs, two independent
controllers, one Git process and shared Scylla. Its private declaration requires
`Plan.GeneralRoleMutations: true`, `Plan.MaximumRootBatch: true`,
`K6Workload.RootUnderLoad: true`, `K6Workload.Rate: 500` per API and
`K6Workload.Duration: 1860000000000` (1,860 seconds). The mixed Git/GraphQL
mutation schedule must write for `1800000000000` nanoseconds (1,800 seconds),
at 50 writes/minute total across four hot tiers, using its bounded serialized
writer. Read-only retained verification, standalone propagation, partial
imports, smaller catalogs and shortened windows cannot select alpha.
Every offered ordinary request must complete with the exact per-API 60/30/10
mix, zero wrong/unavailable/dropped outcomes and independently joined captured
source/decision evidence. Existing five-second admission propagation deadlines
and all cleanup fences still apply.

The mutation startup wait rechecks both its monotonic deadline and the sealed
wall-clock boundary after timer wakes. Writes cannot start before the fixed
48-second root preamble ends, even if those clocks drift, and startup stops
when the ordinary workload exits or its context is cancelled. Replay retains
the exact boundary without clock-skew tolerance.

Namespace replay retains at most 1,508 original admissions: 1,500 mutations,
four baselines and four forward restorations. Source aliases preserve their
original clocks even at that bound; additional admissions are rejected.

`Plan.Owner` identifies the authored dataset's resource labels; the topology's
`Owner` identifies the deployment task and must match every declared process
and the live Scylla task label. These independent ownership domains need not
have the same value. Alpha seals both declarations and verifies live process
epochs, executables and ownership without relabeling retained resources.

Client-side Git fetches use consecutive common-history negotiation, including
the working clone's known parent. Mixed-write synchronization still verifies
the exact acknowledged remote revision before forward-only authoring; it does
not disable negotiation and repeatedly transfer the complete retained history.

`TestRBACNativeJournalRecovery` is an opt-in functional test, not a capacity
selector or sustained-load pass. Set `RBAC_TEST_JOURNAL_RECOVERY_RUN=1` only
with an explicitly owned native fixture, two healthy APIs, two native
controllers and singleton Git. Its additional fault-target API requires
four distinct unused listener ports, a fresh disposable RF1 keyspace with
four-second journal retention and the unchanged five-second OPA freshness
bound. Never shorten a retained fixture's retention.

Alongside the existing private actor/admin credentials and controller endpoints,
set `RBAC_TEST_API_BINARY`, `RBAC_TEST_JOURNAL_CONFIG`, `RBAC_TEST_JOURNAL_API`,
`RBAC_TEST_JOURNAL_SCYLLA_ADDRESS`, `RBAC_TEST_JOURNAL_OWNERSHIP` and
`RBAC_TEST_PROCESS_LOG_DIR`. The receipt must identify a freshly created
`gitstore_rbac_owner_` keyspace with `freshDatabaseNotRestoredOldFixture=true`;
logs and sealed source models require a private directory. Use
`GITSTORE_RBAC_NATIVE_TEST_SCYLLA_NAT=1` with one explicit loopback Scylla address
so discovered topology cannot bypass the bounded fault proxy.

Success requires healthy-peer grant/revocation correctness, trusted-admin
fail-closed behavior, actual expired-cursor rejection, complete post-restoration
source models, denial at independently read canonical revisions, recovery within
30 seconds and a physical API restart that cannot restore the revoked grant.
The test preserves logs and never replaces an existing API or the Git service.

Before provisioning the explicitly owned native fixture, build attributable
artifacts from a clean checkout into an existing private directory:

```sh
make build TARGET=api CAPACITY_BUILD_KIND=owned-rbac \
  CAPACITY_BUILD_OUTPUT=/absolute/private/api.test \
  CAPACITY_BUILD_RECEIPT=/absolute/private/api.build.json
make build TARGET=controller CAPACITY_BUILD_KIND=owned-rbac \
  CAPACITY_BUILD_OUTPUT=/absolute/private/controller.test \
  CAPACITY_BUILD_RECEIPT=/absolute/private/controller.build.json
make build TARGET=git \
  CAPACITY_BUILD_OUTPUT=/absolute/private/git-service \
  CAPACITY_BUILD_RECEIPT=/absolute/private/git.build.json
```

The owned API and controller recipes compile their existing
`TestRBACNativeProcess` test hosts without race/profiling flags; they do not
activate the production OPA constructor or production RBAC controllers.
Start them only through the existing explicitly owned fixture contract.
The default `release` recipe builds the ordinary service executable;
it does not bypass production activation gates. Each non-Scylla topology process
must specify `BuildReceipt` alongside its existing executable digest. Receipts
bind artifact hashes to tracked component/shared source inputs and the fixed
repository build recipe. Matching artifacts can be reused after source-identical
test/documentation revisions; changed source or artifact bytes fail verification.
The builder neither adopts unreceipted executables nor overwrites existing ones.
Live checks also match the hashed file to the process's running executable:
Linux requires `/proc/<pid>/exe`; macOS requires `lsof` text-mapping device/inode
identity. Missing identity evidence or an atomically replaced pathname fails
verification, even if its replacement has a valid build receipt.
Do not run profilers concurrently; live alpha preflight also refuses Go test
CPU/heap/block/mutex/trace profile flags.

For either supported family, select `MODE=alpha` with the same private seed and
topology inputs used by diagnostics, plus `CAPACITY_CONFIG_MANIFEST` and
`CAPACITY_ENVIRONMENT_MANIFEST` describing configuration and hardware/runtime.
The seed's `ReceiptDirectory` must exactly equal the selected run directory:
`<CAPACITY_EVIDENCE_DIR>/<TARGET>/<PROFILE>/alpha/<CAPACITY_RUN_ID>`, where the
public `CAPACITY_EVIDENCE_DIR` names the evidence **root**. Keep the checkout
clean and unchanged throughout setup, workload and independent postflight.
Alpha requires a fresh run directory and refuses to overwrite an earlier run.
All ordinary credentials and the separate personal-owner and holdout credentials
remain mandatory. Raw private run directories include credentials and must not
be published; prepare a separately redacted report.

Alpha captures actual SDK metrics from both APIs immediately before and after
the complete ordinary process window. Immutable process identity/epoch and
monotonic high-water counters must bracket it. Observed snapshot reservations
must stay within 512 MiB/API; rebuild scratch within four buffers of at most
64 MiB each; and the dirty-tier queue within 1,024 entries. Missing observations,
counter resets, unavailability increases and an unbounded end-of-window
goroutine increase fail. RSS/heap/process costs are reported separately, not
substituted for translated-reservation budgets. Independently replayed provider
p99 must be at most 2 ms; Namespace and root propagation each require p99 at
most 5 seconds on both APIs, from original ACKs to matching HTTP responses at
exact admitted revisions. Propagation p95 is reported against a non-blocking
2-second optimization goal; exceeding that goal alone does not fail RBAC
acceptance. The 5-second observation and revocation bounds remain enforced.
This does not change other scenarios' independent latency contracts.
Requested limits and receipt latency summaries are not measurements. Both
public families require the independent sealed domain verifier and a matching successful verdict;
preflight, subprocess exit or a k6 summary alone cannot pass.

This implements the healthy-alpha runner, not a successful deployed acceptance
result. Sustained native validation, larger-catalog interference and recovery
evidence remain required; production selection stays gated.

The opt-in native fixture also exercises bounded ordinary requests and
independently authored Namespace and root binding grant/revoke/restore/removal
histories. Its initial unresolved root reference is an explicitly inactive
transition, never a ready source or permission grant; every admission still
needs a complete verified source under its original acknowledgement deadline.
The bounded root diagnostic now also edits an independently authored custom
ClusterRole's unconditional list permission, retaining the binding UID,
generation and original immutable role reference while the Role generation
changes. It verifies root rule grant/revoke/restore/removal alongside binding
subject and Namespace histories. It never edits immutable release built-ins.
New unresolved root references retain the earlier authored deny truth; earlier
live references cannot be reclassified as pending. Standalone short diagnostics
are not sustained acceptance or mutable conditional ClusterRole acceptance.
Canonical recovery can scope immutable file reads
to one validated repository mapping per tree scan, but still rechecks live
identity after the scan. It does not cache live facts across scans or change
concurrency, memory or freshness bounds.

The same native fixture can select `K6Workload` to run the existing readiness
profile against its two direct APIs with independently enrolled ordinary
principals. Its private working set comes from the authored request plan,
not administrator credentials or health/introspection substitutions. The
connected diagnostic verifies every offered request's root/Namespace source
vector, actual process/capture clocks and exact per-API 60/30/10 outcomes.
Receipt tracking uses a bounded bitmap rather than a full-window request map.
The independent readiness verifier replays the sealed private declaration,
counts, source streams and k6 results. Alpha additionally requires the full
changing-policy workload and SDK/build/timing evidence described above;
static diagnostic evidence cannot certify it.
`Plan.Subjects` supports four to 128 distinct ordinary principals, and
`K6Workload.GroupMembers` declares their independently verified Group subset.
For wider load, optional `Plan.IsolationSubjects` declares up to 128 additional
unbound principals, disjoint from the ordinary readers, Group, personal owner
and mutation holdout. Isolation offers rotate across this cohort instead of
concentrating on the personal owner's credential. Every declared reader and
visitor requires its own enrolled identity and private `PrincipalTokenFiles`
entry; the separate personal-owner credential still provisions the USER
Namespace. Omitting the visitor cohort preserves the owner-based isolation
probes. No quota exemption or synthetic issuer rotation is introduced; declare
enough real principals and Group members for the existing per-subject budgets.
This declaration alone does not certify sustainable full-rate throughput.
When the seed selects `DecisionWorkload.PropagationDiagnostic`, it also seals
the individual HTTP probes and authored histories for four Namespace and eight
root mutation phases. Independent replay requires every phase on both APIs,
original acknowledgement clocks, immutable identities and the exact declared
mutation recipe. Missing probes, altered declarations and aggregate success
flags cannot substitute for source/decision joins. Root probe stages remain
bounded separately, and later root captures cannot rewrite the earlier
fixed-root Namespace phase. These private receipts remain replayable after
the owned processes stop; this does not certify sustained propagation percentiles.
`Plan.ConditionalRoot: true` selects a conditional variant of the custom
ClusterRole phases: product-list permission remains fixed while one Namespace
equality condition is revoked and restored. The default variant changes verbs.
Both retain original binding identities and reference generations, and remove
their owned custom Role and binding afterward. Conditional root intent without
an explicitly selected sequential or under-load propagation diagnostic is refused before seeding; unmodeled
condition operators or attributes are not accepted by this bounded recipe.

`K6Workload.Mutation` selects a bounded concurrent companion instead of the
original-seed sequential propagation diagnostic. It requires at least five
seeded Namespaces, a separately enrolled groupless
`<plan-prefix>-filler-mutation` subject and its private `TokenFile`.
Its `Schedule` uses `Rate: 50`, `Period: 60000000000`, `Workers: 1`,
`Pending: 1`, a `Duration` that is a multiple of 12 seconds and no longer than
30 minutes, and at most five seconds of
`Drain` (duration values are nanoseconds in the private JSON declaration).
The ordinary k6 window must extend at least two seconds beyond the schedule
and remain at most 31 minutes, with at most 500 ordinary requests/second
per API and 200 VUs per API. Combining this selection with
`DecisionWorkload.PropagationDiagnostic` is refused before seeding.
Summary replay derives exact aggregate and per-API counts from that validated
window rather than applying the short static diagnostic's 3,000-offer ceiling.
The extended declaration retains its duration/rate bounds, exact outcome mix
and zero-error requirements.
Native RBAC Git commands taking at least 100 ms record only their bounded
command verb, elapsed time, success flag and OS-accounted user/system CPU time
in the verifier log. `cpu_known` distinguishes an unavailable process state
from a measured zero. CPU accounting covers the exited client process and its
children, not the Git service; elapsed time includes local command preparation
and transport. Their difference does not identify disk, network or scheduler
delay. These records contain no arguments, command output or authentication
headers.

Optional `K6Workload.RootUnderLoad: true` runs the eight root phases before the
Namespace mutation schedule, using that companion's disjoint holdout and untouched
ORGANIZATION Namespace index five (at least six seeded Namespaces are required).
Both the subject and token must be absent from every ordinary/cohort case.
Root writes wait for actual source-joined ordinary decisions from both APIs,
not merely a started k6 process, and initial HTTP probes must establish denial.
Startup polling samples its upper clock bound after reading the matching
decision, retaining the original startup deadline and rejecting pre-start,
future-dated or unjoined evidence.
The authenticated full-history root clone is prepared before ordinary traffic,
like the four Namespace clones; its tip is rechecked against the live canonical
ref before root authoring. Clone setup retains the existing command deadlines
and does not consume the mutation preamble.
Live and sealed root replay retain that untouched Namespace's original seed
acknowledgement, all 60 resource generation pins and all 50 original binding
reference-generation pins. An advanced mutation baseline cannot replace it.
The entire root preamble, including readbacks and source joins, must finish
within 48 seconds of ordinary process start. Namespace scheduling starts no
earlier than that fixed boundary. Declare at least 60 seconds beyond the full
mutation schedule: a 1,800-second writer therefore requires a 1,860-second
ordinary window, preserving the existing 31-minute maximum and all rate, mix,
error, latency and resource gates. Exceeding the preamble fails; it never
shortens the writer or extends the ordinary duration.
Eligible source frames must be fully sealed and carry a nonzero, nonfuture
capture clock no later than five seconds after the original admission ACK.
UID readbacks and subsequent replay do not restart that clock or turn a late
capture into a pass. Both replicas still require independently eligible source
before the writer advances; HTTP response deadlines and the fixed preamble
remain unchanged.

`Plan.MaximumRootBatch: true` expands the custom root creation to exactly
256 changed manifests and exactly 4 MiB of committed manifest bytes, with each
manifest at most 64 KiB. The existing authoring helper writes JSON into
`.yaml` paths; sizing and cleanup compare that exact serialization, not
re-encoded YAML or semantically equivalent JSON.
Withdrawals still count toward the 256-change limit, but contribute no proposed
manifest bytes to the 4 MiB aggregate. Re-encoding old stored content must not
prevent deletion; per-resource lifecycle checks and complete-tier quotas remain.
The extra 254 owned ClusterRoles are unbound fillers, not additional grants;
all are UID-pinned and removed with the custom Role and binding. Replay checks
the exact recipe, pending-creation source aliases, original acknowledgement
clocks, every phase and ordinary source joins on both APIs. The repeated maximum
batch history has a private 32 MiB receipt bound. Decision replay derives its
finite byte envelope from the declared per-API ordinary count, the existing
16,384 companion-probe maximum and at most 409 root probes, budgeting 4 KiB
per decision plus 128 MiB of auxiliary receipts; it cannot exceed the existing
8 GiB k6 ceiling. Source-capture guards are unchanged. Failure cleanup stops and joins k6 before any
root restoration, refuses canonical-ref/ownership drift, and preserves pending
candidates, restoration receipts and cleanup errors. These runner contracts
do not establish a deployed acceptance result.

The serialized writer rotates the total 50 writes/minute across four owned
ORGANIZATION Namespaces, changing only binding04's subjects by default.
Setting `Plan.MutationSubject` to the same separately enrolled holdout selects
conditional Role mutations instead: binding04 retains that subject and its
original Role reference, while Role04 alternates between a false Namespace
condition and the owned Namespace condition. This selection requires the
concurrent companion before seeding; other Roles and bindings remain unchanged.
Optional `K6Workload.Mutation.Transport: "mixed"` alternates native Git pushes
and CAS-protected GraphQL updates, rotating both transports through all four
tiers and both APIs. Omit it for the original Git-only schedule. Each GraphQL
admission is submitted once with the pinned UID, generation and live resource
version; an error or uncertain acknowledgement fails rather than retrying.
Its successful-response clock precedes canonical-ref fetch/fast-forward and
all propagation observations. Only the subsequent read-only canonical-ref
capture may retry, within the original five-second acknowledgement deadline;
it never resubmits the write or renews the propagation clock. `ReferenceReads`
records its attempts. An acknowledged write whose ref remains unverified retains
that distinct recovery state rather than being labeled unacknowledged.
The journal pins the resulting canonical Git revision and selected transport;
sealed replay refuses a missing or changed
transport. This remains a diagnostic companion, not an alpha-mode exemption.
Ordinary
principals and their exact 60/30/10 mix remain unchanged. Journals pin every
actual revision, per-Namespace generation, immutable reference and original
acknowledgement; independent replay verifies both ordinary and holdout HTTP
decisions against captured sources. After the ordinary process stops, remaining
holdout grants are restored to the selected original specs through new commits
and generations. Bounded idempotent cleanup also runs on process, evidence-write
or assertion failure; it never rewinds refs or overwrites failed evidence.
Unsafe cleanup retains exact private recovery pins rather than reporting a pass.
Each restoration starts in a separate worktree at the exact admitted canonical
commit. A rejected local candidate is preserved, never reused as the restoration
base or pushed as a retry; cleanup authors a new forward commit from the
verified remote state.
Cleanup may wait up to five seconds for an older projection to reach the
journal-pinned generation; it refuses changed identities, references or newer
generations without writing. This read-only cleanup deadline never replaces
an original propagation acknowledgement clock.
New schedule receipts retain the original monotonic dispatch offset alongside
the wall-clock timestamp. Exact offered cadence is verified against that
captured offset, so a wall-clock correction cannot turn an on-time offer into
an early admission. Existing wall-clock-only receipts keep their original
verification and failed runs are not retroactively relabeled.

The extended declaration is bounded to 1,500 scheduled admissions. Independent
replay reads at most 16 MiB for its journal and private working set, tracks at
most 16,384 holdout probes per API and streams at most 8 GiB of decision traces
per API. Ordinary credential/config readers retain their one-MiB bound, and
sequential probe stages retain their 128-probe/one-GiB bounds. Source and
ordinary-decision history joins use Namespace/revision indexes rather than
rescanning the journal for every decision. Dynamic propagation replay indexes
root and Namespace source aliases independently and combines only each
observed vector, without materializing a history cross-product. Both tiers
retain their original admission and supersession clocks.
Baseline, mutation and restoration probes share one 16,384-probe per-API bound
and one decision-stream pass. Duplicate request IDs across phases are refused;
the verifier does not reread the entire multi-gigabyte trace for each of the
1,500 admissions. Ordinary k6 decisions retain their separate stream pass.
The ten scheduled-mutation probes per API adapt their timing within the
unchanged five-second deadline. While a response differs from the intended
verdict, the remaining probes spread toward 4.5 seconds from the original
acknowledgement; matching responses resume 100 ms spacing to release the four
bounded observer slots promptly. This is only a sampling heuristic, not proof
of convergence. Probe counts, observer concurrency and request budgets are
unchanged.
When all four observer slots are occupied, the serialized writer waits within
its existing scheduler context rather than failing immediately. The original
offered cadence, one pending offer and five-second acknowledgement deadlines
remain unchanged; missed offers, timeouts and failed observations still fail.
Propagation replay requires a matching verdict at the exact admitted Namespace
Git revision for every admission on each API. It reports nearest-rank p95/p99
from the original acknowledgement to the first matching client HTTP response,
including sampling delay. An older same-verdict publication cannot start that
clock, and incomplete coverage fails instead of producing percentiles over
only the observed subset.
Superseded background rebuilds and origin proofs retain their publication
fences but do not impose a failed-I/O cooldown on a newer queued generation.
Actual source/read/preparation failures retain their existing retry delay;
worker, queue, scratch-memory and freshness limits are unchanged.
Physical cleanup of an already-terminating, finalizer-free Role retains its
durable deletion event without invalidating unchanged authority. Scylla requires
exact complete-header count/projection and UID-key repair evidence; uncertain
frames, termination and binding changes still trigger policy recovery. Real
deletion guards, index repair and source freshness bounds are not bypassed.
Within a snapshot read, row-capture retries may reuse verified immutable tree
proof only after the existing live-origin probe rereads Namespace, mapping,
Repository and canonical-ref facts. A failed probe consumes an attempt and
requires fresh origin discovery. Stores without that probe retain full origin
reads per retry. The shared three-attempt budget, exact raw tier-state fences
and final publication-origin checks remain unchanged.
Pre-workload readiness may reissue only a probe whose successful decision
still references an independently unverified source, retaining all original
attempts in the decision stream. Already joined probes remain pinned; every
selected readiness decision must join a complete source before load starts,
within the same shared 30-second deadline. This handles a valid older
publication while the final binding-status snapshot is being installed;
ordinary offers and mutation clocks are never retried or restarted.
Source replay rehashes every framed snapshot, including repeated vectors,
before reusing independent policy checks. Resource proof caches are isolated
by Namespace and admitted Git revision, bounded to one digest per authored
resource slot, and invalidated by changed or reordered content. Duplicate
verified vectors retain their earliest actual capture clock; incomplete
projections and sources outside a selected capture window remain unverified.
Initial static probes use a source-capture cutoff recorded after those probes
and before k6 starts. Later root mutations cannot reinterpret that bootstrap
phase; ordinary k6 replay still independently verifies the full authored history.
GraphQL mutation acknowledgement reads the exact remote `main` ref without
transferring objects or updating a working clone. A subsequent Git mutation
fetches and verifies that admitted revision before a fast-forward; restoration
fetches the same exact admitted revision before creating its isolated worktree.
Reference-read retries remain bounded by the original acknowledgement clock,
and synchronization stays inside the original scheduled Git admission, not
its propagation observation.
Explicit read-only retained verification also accepts the seed's separately
declared conditional Role holdout. This does not enable propagation writes,
root mutations or k6 mutation workloads against a retained fixture.
To continue a complete seed with a separately selected mutation
companion, declare `ResumeSeedDirectory` and a distinct new `ReceiptDirectory`
in the private seed configuration. The driver copies original admission
inputs exclusively, records their aggregate digest in `.retained-seed.json`,
and still requires the complete native receipt and fresh two-API source
readiness checks before any workload mutation. Original seed receipts and
failed-run results are not overwritten or converted into a pass. This mode
does not convert earlier runs into acceptance and cannot be combined with
read-only retained verification. Alpha continuation must independently satisfy
the complete healthy-alpha declaration, fresh preflight and all new-run gates;
production remains refused.
After a previous owned mutation has been fully restored, its canonical ref and
generation may have advanced even though the original policy and resource UIDs
are unchanged. Declare `ResumeBaselines` explicitly for those mutation tiers,
using the original seed ref, restored ref, restored generation and actual
restoration acknowledgement from retained evidence. At most the four authored
mutation Namespaces may advance; personal/root policy and resource incarnations
cannot be substituted. Original import receipts remain unchanged. Both APIs
must still independently capture and verify the complete original policy at
the declared current refs before another workload starts. The declaration
does not convert the preceding run into a pass or reset new mutation clocks.
The mutation companion checks the ordinary process's bounded private log
before its first write and each subsequent offer. Already reported failed
responses, exhausted VUs or executor errors stop further policy admissions
without converting the failed ordinary workload into a pass. Existing
admissions still require the same bounded, forward-only owned restoration.
The selected deployment's finite ingress budgets, bounded directory lookup
concurrency/cache and load generator's bounded VU allocation must support the
declared offered rate and principal working set. Record those allocations;
do not extend identity freshness to hide directory pressure. HTTP throttling,
directory unavailability and dropped offers remain failures, not authorization
denials. Both request drivers classify `DIRECTORY_UNAVAILABLE` as unavailable;
bounded redacted failure receipts retain that code without response messages.
For a seed with the separate Role mutation holdout, explicitly select
`Plan.GeneralRoleMutations` to replace its conditioned multi-resource read/list
rule with an unconditional Product-list rule on each grant. Revocations and
forward restorations recover the complete original rule. This changes
resources, verbs and conditions, not only a condition value. It preserves
original seed identities and ordinary 60/30/10 intent, uses the same bounded
mixed Git/GraphQL schedule, and requires complete source/generation/HTTP replay.
Leaving it unset preserves the separately declared condition-only workload.
Ordinary requests interleave Namespace/case pairs rather than issuing all ten
cases for one Namespace consecutively. At 1,000 Namespaces and 500 requests/s
per API, each Namespace is revisited about every two seconds instead of
disappearing for twenty seconds between bursts. Each ten-offer group retains
the exact 60/30/10 mix, and a complete rotation still includes every
Namespace/case pair on both APIs.
Each joined ordinary receipt must also retain its nonnegative integer
`latency_ns` provider-call measurement. Replay reports exact nearest-rank p99
and maximum over every scheduled ordinary decision on each API; missing or
malformed timing fails rather than reporting only the timed subset.
This is the existing server-side provider-call clock, not client HTTP latency.
The validated extended window bounds retained timings to at most 930,000
eight-byte values per API; the ordinary evidence stream keeps its existing
eight-GiB read bound.
A long diagnostic window is not
acceptance: full native geometry, general changing Role/root histories,
measured propagation distributions, process costs and fault/interference
gates remain separate requirements.
The RBAC Go driver has a bounded four-hour outer test lifetime so full-geometry
fixture preparation does not consume a short workload's fifteen-minute test
budget. Per-command and seed-readback deadlines, workload durations,
propagation deadlines and all acceptance limits remain unchanged. Other
capacity selections retain their existing lifetimes.

Wrong/unavailable k6 responses now emit redacted failed-response receipts into
the existing private workload log: correlation, replica, action, Namespace,
HTTP classification, up to eight allowlisted GraphQL error codes and a bounded
response-body digest. Tokens, headers, messages and raw bodies are excluded.
Capture is limited to 16 receipts per VU; suppressed receipts are counted
without suppressing failures or relaxing the zero-error gate. Concurrent
diagnostics do not establish single-Namespace hot-spot correctness, four-writer
concurrency, full native scale or sustained acceptance.

The public diagnostic requires `CAPACITY_RBAC_SEED_FILE` and
`CAPACITY_RBAC_TOPOLOGY_FILE` as private regular files in private directories,
plus the existing explicitly owned native fixture settings: `RBAC_TEST_OWNED_DEPLOYMENT=1`,
`RBAC_TEST_API_A/B`, `RBAC_TEST_GIT_URL`, `RBAC_TEST_NAMESPACE` and private
`RBAC_TEST_TOKEN_FILE`. The seed declaration must select `K6Workload`, declare
both source-model and decision-log streams, and contain actual separately
enrolled ordinary-principal token files. It retains the native fixture's
existing authored-plan/count/import and private receipt-directory fields.

```bash
make capacity TARGET=api PROFILE=readiness MODE=diagnostic \
  CAPACITY_RBAC_WORKLOAD=1 \
  CAPACITY_RBAC_SEED_FILE=/private/owned-fixture/seed-config.json \
  CAPACITY_RBAC_TOPOLOGY_FILE=/private/owned-fixture/deployment-topology.json
```

Use `TARGET=namespace PROFILE=watch` for the other existing family. Both execute
the same native seeding, actual k6 and independent source verifier with a finite
15-minute test deadline. The topology declaration identifies two APIs, two
controllers, singleton Git and shared owned Scylla, exact intended
count/count-times-ten/count-times-fifty geometry, and a `GitSmartHTTP` URL
matching the native push endpoint. Native process IDs are `native:<PID>`,
with actual `ps lstart` epochs, private executable paths/SHA-256 digests and
direct health endpoints; controllers also declare independent private checkpoint
directories. Git's endpoint is its native gRPC `host:port`, not the API
smart-HTTP URL. Scylla uses `docker:<full-container-ID>`, its actual start epoch
and matching `dev.gitstore.task` owner label. Preflight verifies live ownership,
epochs, binaries, health/listening and checkpoint separation before writes.
It does not certify configured counts; the native driver enumerates exact
resources on both APIs, then verifies unchanged process epochs and independently
replays every k6 receipt. Native seeding errors, unavailability, mismatched source
joins, missing receipts and drops fail the command.

Source production is now part of the runtime composition, selected by
`api.auth.opa.evidence_directory` (or
`GITSTORE_API__AUTH__OPA__EVIDENCE_DIRECTORY`) on each owned API. Precreate a
separate private directory per API/process epoch; the runtime exclusively opens
`source-models.jsonl` (1-GiB bound) and `decisions.jsonl` (8-GiB bound).
Declare those exact private paths as the seed's source/decision streams.
The decision sink captures unsampled receipts without disabling sampling of
normal operational logs. Capture selection requires a controlled restart;
failed streams never resume or overwrite earlier evidence. Empty selection
creates no files and preserves default logging.

Live readers distinguish an unfinished JSON record at the unterminated end of
an appended source stream from malformed committed records. Unfinished tails
register no source model; complete records still require the original count,
digest and acknowledgement-deadline checks.

Production OPA activation remains gated, so current owned native acceptance
still uses the explicit API test composition, but requires no test-only
snapshot injection or global sampling override. This diagnostic is not the
sustained mutation companion, full native working set, or a 30-minute acceptance
pass.

Native fixture seeding declares `ImportBatchSize` as 10 or 60. Diagnostics
default to ten-manifest imports; full-count seeding defaults to one complete
import of at most 60 manifests per Namespace. This remains below the existing
256-manifest/4-MiB admission limits. Receipts retain the actual successful-push
acknowledgement and both APIs must enumerate every authored resource and
resolved immutable reference. The shared four-second per-API readback pacing
and 30-second readback deadline are unchanged; fewer imports remove repeated
readback work rather than accelerate or suppress its checks.
When source and decision streams are selected, ordinary-principal probes also
wait for independently verified complete serving snapshots on both APIs.
Datastore readback alone does not prove that the serving manager has consumed
every resolution update. This uses the existing bounded readiness check;
warm-up does not reset admission or propagation clocks.

`TestRBACNativeJournalRecovery` is an opt-in functional test, not a capacity
selector or sustained-load pass. Set `RBAC_TEST_JOURNAL_RECOVERY_RUN=1` only
with an explicitly owned native fixture, two healthy APIs, two native
controllers and singleton Git. Its additional fault-target API requires
four distinct unused listener ports, a fresh disposable RF1 keyspace with
four-second journal retention and the unchanged five-second OPA freshness
bound. Never shorten a retained fixture's retention.

Alongside the existing private actor/admin credentials and controller endpoints,
set `RBAC_TEST_API_BINARY`, `RBAC_TEST_JOURNAL_CONFIG`, `RBAC_TEST_JOURNAL_API`,
`RBAC_TEST_JOURNAL_SCYLLA_ADDRESS`, `RBAC_TEST_JOURNAL_OWNERSHIP` and
`RBAC_TEST_PROCESS_LOG_DIR`. The receipt must identify a freshly created
`gitstore_rbac_owner_` keyspace with `freshDatabaseNotRestoredOldFixture=true`;
logs and sealed source models require a private directory. Use
`GITSTORE_RBAC_NATIVE_TEST_SCYLLA_NAT=1` with one explicit loopback Scylla address
so discovered topology cannot bypass the bounded fault proxy.

Success requires healthy-peer grant/revocation correctness, trusted-admin
fail-closed behavior, actual expired-cursor rejection, complete post-restoration
source models, denial at independently read canonical revisions, recovery within
30 seconds and a physical API restart that cannot restore the revoked grant.
The test preserves logs and never replaces an existing API or the Git service.

Source-evidence readers treat an unfinished JSON record at the unterminated
end of an appended stream as pending, not malformed committed evidence.
Unfinished tails register no source model; malformed complete or interior
records still fail, and complete models retain their count and digest checks.

Spec 063's `REPOSITORY_CAPACITY_SECRET_SCENARIO=1` selects the connected File-push,
owned-record fault, resource and evidence collector. It requires explicit
`CHAOS_CONFIRM=1`, provisioned test-owned fixtures and an acknowledged Product
manifest before running; the old Repository-only workload cannot establish
secret-scenario acceptance. The full deployed capacity run has not been certified.
`make test TARGET=secret-integration` provides separate functional bootstrap/rotation
acceptance, not capacity certification. See the
[rotation runbook](../../docs/runbooks/secret-material-rotation.md) and
[capacity contract](../../specs/063-implement-secret-adrs/contracts/capacity-and-rollout.md).
The secret topology retains exactly one active Git service in every mode;
repository sharding and multi-Git operation are not supported.

`make test` runs the secret production-contract assertion matrix in
`tests/integration/secret_capacity_contract_test.go`. It covers exact offered
load, burst timing/drain, bounded client/provider work, offline titled-Product
count proof, all latency/resource thresholds and scheduled fault/recovery
requirements. The assertions require offline pages of at most 1,000 rows. Synthetic
observation fixtures cannot certify a deployment; only a complete measured
run can produce a passing production bundle.

The guarded File-load path now reuses the Repository lifecycle runner: it seeds
100 typed Files before baseline, uses 32 disjoint authoring worktrees/repositories
on the one Git service to avoid client-side non-fast-forward contention, and
offers real pushes through a queue capped at 256. Missed schedules and drops are
counted rather than hidden by ticker coalescing or retries. Every acknowledged
batch is checked through both APIs' existing `nodes` query. Initial IDs come
from persisted `file(by: {namespacePath: {namespace:, name:}})` lookups of the 100 known fixture names
on each API: ten aliases per request, a five-second request timeout, and a
30-second bootstrap deadline. This is not an inventory scan or a subscription
snapshot; subscribing after seed pushes cannot discover already-existing Files.
Missing, duplicate or invalid projections fail closed, and transport/HTTP/GraphQL
failures are classified without logging response bodies or credentials.
Local resolution and explicit
32-caller/16-slot contention/deadline/authorization probes use test-owned regular
provider files. No File payload operation is performed.

`secret/file-workload.json` is a **component observation**, written atomically
even when the enclosing workload is canceled. It records actual counts, timings
and denials, distinguishes nominal duration from elapsed offering time, and has
no `passed` field. It cannot replace `secret-evidence.json`, dataset verification,
resource measurements or the scheduled fault proofs. The dispatcher assembles
the final bundle only after the verifier, captured logs and postflight finish.
The local checks use real bare-Git pushes and regular-file providers; they do not
claim a deployed API/Git/controller run.

Before pool creation or offered load, the guarded path verifies an acknowledged
Product JSONL manifest against bounded `products` pagination on **both APIs**.
`REPOSITORY_CAPACITY_SECRET_DATASET_MANIFEST` must be an absolute regular-file
path; `REPOSITORY_CAPACITY_SECRET_DATASET_NAMESPACE` defaults to
`REPOSITORY_CAPACITY_NAMESPACE`, and
`REPOSITORY_CAPACITY_SECRET_DATASET_PAGE_SIZE` defaults to 250 (maximum 250).
Each line contains exactly `namespace`, `name`, `title`, `revision` (the exact
API value: `<branch>@sha1:<40 lowercase hex characters>`, or a bare SHA-1 for
preloaded fixtures) and `acknowledged: true`. Names must be strictly sorted
and unique. Limits are 4 KiB/line, 8 GiB/file, 10 million rows and 30 minutes for
the complete verification. Production rejects fewer than five million rows
before requesting pages. No aggregate query or Scylla counter is used.

`secret/dataset.json` contains counts, per-replica page observations, manifest
SHA-256 and an order-independent row-content digest, not the manifest or Product
contents. Count plus digest comparison rejects missing, duplicated or changed
namespace/name/title/revision rows without retaining millions of names.
`secret/controllers-before-load.json` and `secret/controllers-after-load.json`
record process-local exchange/reconciliation counters and resource snapshots.
The observer brackets readiness with identity-checked metrics scrapes, bounds
responses to 2 MiB and each sample to five seconds, and rejects malformed,
missing, duplicate, nonfinite or regressing required metrics. HTTP 503 with
explicit exhausted credential readiness is observable, never healthy.

These component snapshots have no `passed` field and cannot replace sustained
resource sampling or establish a production dataset run. The guarded fault
driver now schedules owned record withdrawal/restoration at minute 15, key
overlap/retirement at minute 30, and an explicitly confirmed root chaos restart
at minute 45. It observes fresh authentication and reconciliation within the
recovery budget and restores withdrawn records on cancellation.

Owned provisioning reuses `compose.capacity.yml`: the stack owner selects each
controller's config and read-only provider source with
`CAPACITY_CONTROLLER_{A,B}_CONFIG_FILE` and
`CAPACITY_CONTROLLER_{A,B}_SECRET_SOURCE`. Normal runs retain their existing
shared-key defaults. Secret runs keep the shared nonsecret UID volume and
separate checkpoint volumes, but neither controller mounts the other's private
provider directory. The owned stack runner sets
`CAPACITY_SERVICEACCOUNT_DEFAULT_TTL=60s` and
`CAPACITY_SERVICEACCOUNT_MAX_TTL=60s` when the secret scenario is selected;
Compose passes these directly to the shell-less API. Direct Compose rendering
for this scenario must supply both variables too. No secret-specific Compose overlay or public Make target
is needed. Missing ownership/fault prerequisites are rejected before startup;
missing observations prevent final bundle acceptance.

On macOS, the owned-mount verifier accepts Docker Desktop's mixed bind-source
representations (`/host_mnt/Users/...` for a directory and `/Users/...` for a
file) only after confirming a local Unix-socket Docker endpoint and the daemon's
`Docker Desktop` operating-system identity. `DOCKER_CONTEXT` takes precedence
over `DOCKER_HOST`. Translated and native bind sources must resolve on the host;
the same exact per-controller paths, read-only flags, destinations and four-mount
limit still apply. Linux and remote endpoints receive no Desktop translation.
Mounts exposing the fixture root, its ancestors or another controller's files
remain invalid, including mounts on APIs or the singleton Git service.

`make test` also runs these contracts under the race detector,
including JSON/file-based negative fixtures. The bundle loader in
`tests/integration/secret_capacity_contract_test.go` requires a closed
`secret-evidence.json` envelope with `schemaVersion: 1`, `runID`, `gitRevision`,
`observations` and `artifacts`. Every observation field is required, including
zero error/drop counters; durations use integer nanoseconds. Unknown, duplicate,
case-folded, null or omitted fields fail. The caller must supply the expected run
and revision from independent provenance.
`duration` is the nominal hour-long schedule; `offeredDuration` is measured and
must cover that schedule without drifting by more than one 100 ms cadence.

Each artifact declares a relative `path`, `kind` (`log`, `metrics`, `trace` or
`summary`), `processID`, byte count and SHA-256. Logs and metrics are required for
each measured process and both replacement processes (API B and controller A). Unlisted, missing,
modified, duplicate, symlink or nonregular artifacts fail. The bounded scanner
checks actual files, including the envelope, for private-key/token patterns,
provider records, raw controller configuration/environment and caller-supplied
private markers (including encoded forms). It never echoes offending content.
Bounds are 2 MiB per JSON envelope, 512 files, 512 MiB per artifact, 4 GiB
total, 1,024 directory entries and 16 directory levels. The hour-long production
workload can exceed 128 MiB of normal authorization/admission logs per API;
the larger finite disk budget preserves complete logs instead of truncating or
sampling them. Hashing and leakage scanning remain streaming with bounded
buffers; this does not increase service memory limits or relax latency gates.

These helpers validate a **completed immutable collection**, not a live log.
Setup checks every seeded File through typed lookups and generic `nodes` on both
APIs before starting offered load, so a missing read surface fails during setup.
They do not authenticate the origin of observations, collect deployment
telemetry, or replace the existing release-image/Scylla/lifecycle preflights.
The connected collector captures original logs before API removal, bounded
replacement logs, process-identified Go metrics and singleton Git cgroup-v2 CPU/
proc RSS counters. CPU accounting splits at replacement; both RSS segments use
the original warmed baseline. Source revision/state must remain unchanged through
finalization. Secret artifacts cannot enter the old Repository-only path.

For an explicitly owned deployment, use the existing stack lifecycle with the
scenario flag and `CHAOS_CONFIRM=1`. It stages per-controller read-only provider/
config mounts in `compose.capacity.yml`; no extra Compose overlay is needed.
The managed alpha run defaults to 60m load, 32 authoring repositories, 5m baseline
and 10m stabilization. Direct runs additionally require
`REPOSITORY_CAPACITY_SECRET_OWNED_DEPLOYMENT=1`,
`REPOSITORY_CAPACITY_SECRET_FIXTURE_DIR` and a matching `CAPACITY_RUN_ID`.
Private fixture records/markers stay outside evidence and are removed by the
owned stack cleanup; never target an operator deployment. Completed evidence is
under `${CAPACITY_EVIDENCE_DIR}/repository/lifecycle/<mode>/<run-id>/`, defaulting
to `.gitstore/capacity`, with root `secret-evidence.json`. A failed finalizer
removes that envelope and marks `metadata.json` failed.

Prebuilt production images can be selected with `CAPACITY_API_IMAGE`,
`CAPACITY_CONTROLLER_IMAGE` and `CAPACITY_GIT_SERVICE_IMAGE` (digest-pinned
references). The existing stack and replacement watcher reuse these references
without rebuilding them; unspecified images retain the normal local build tags.

Modes classify acceptance independently of workload. `diagnostic` records
results but can never set `passed: true`. `alpha` keeps correctness, error,
recovery, CPU, and memory requirements hard, enforces Namespace visibility p95
≤2s and p99 ≤3s, and warns above the unchanged 1s production p95 target.
`production` enforces visibility p95 ≤1s and p99 ≤3s. Require at least five
clean fixed-topology 10-minute repetitions before proposing another threshold
change.

Repository lifecycle has separate minimum scales for the two evidence tiers:

| Mode         | Duration | Transition interval | Subscribers | Replay events | Replay samples | Resources | Overflow transitions | Burst | Visibility       | API CPU | API RSS                          |
|--------------|---------:|--------------------:|------------:|--------------:|---------------:|----------:|---------------------:|------:|------------------|--------:|----------------------------------|
| `alpha`      |      10m |               500ms |         100 |         1,000 |              5 |        20 |                  256 |    20 | p95 ≤2s, p99 ≤3s |    <80% | <75% growth and <256 MiB per API |
| `production` |      60m |               100ms |       1,000 |        10,000 |             20 |        50 |                1,000 |   100 | p95 ≤1s, p99 ≤3s |    <80% | <10% growth                      |

Both modes require two real API processes, two real controller-manager
processes, shared durable storage, an observed replacement of the selected API
process, cursor-resumed recovery, and zero event loss. Alpha is intentionally
laptop-safe; passing it does not claim the production soak passed.
Alpha's wider relative RSS allowance accounts for Go/runtime cache warm-up in
the cold-start 10-minute run, but the simultaneous 256 MiB per-API ceiling
keeps it bounded. Production retains the stricter less-than-10% RSS-growth
gate. The less-than-80% normalized CPU gate is unchanged in both modes.

The default runner uses the pinned container image declared in the Makefile.
Set `K6_BIN` to an explicit executable when container networking is unsuitable,
or `CAPACITY_ENV_FILE` to an absolute, untracked environment file. Never put
tokens in profile source or committed evidence.
For a file containing only a bearer token, use `CAPACITY_TOKEN_FILE`; the
runner exports it without printing or recording the value.

Alpha and production runs also supply sanitized JSON through `CAPACITY_CONFIG_MANIFEST` and
`CAPACITY_ENVIRONMENT_MANIFEST`. The runner canonicalizes and hashes both into
the evidence bundle. The config manifest records effective non-secret knobs,
not merely source-file defaults; the environment manifest records CPU, memory,
architecture, runtime, replica counts, datastore topology, and optimized build
identity. See `examples/` for the minimum shape. Do not include credentials,
secret references whose names are sensitive, or raw environment dumps.
For datastore-backed profiles, record per-node memory limits, CPU/shards,
restart counts, OOM state, and authentication mode. A gate fails if a node is
OOM-killed, unexpectedly restarts, or leaves cluster membership during load.
Set `CAPACITY_DATASTORE_CONTAINERS` to the comma-separated container names. The
runner captures sanitized `docker inspect` state before and after load and
fails on OOM, restart, disappearance, stopped state, incomplete `nodetool
status` membership, or a runtime `--smp` value that differs from the config
manifest. Namespace admission
alpha and production modes additionally require:

```bash
CAPACITY_RUNTIME_MEMORY_BYTES=17179869184
CAPACITY_API_BUILD=release
CAPACITY_SCYLLA_MEMORY_BYTES_PER_NODE=<explicit container limit>
CAPACITY_SCYLLA_AUTH_MODE=local-unauthenticated # or password-authenticated
CAPACITY_DATASTORE_CONTAINERS=scylla-1,scylla-2,scylla-3
```

The same manifest contract applies to the Go-based `validation`, `watch`,
`recovery`, Repository `lifecycle`, and `soak` profiles. Their focused Go test is recorded as the
domain verifier; deployed Scylla-backed profiles additionally require the
before/after container-health evidence above.
Non-diagnostic `watch` and `recovery` runs also require
`CAPACITY_API_ENDPOINTS` containing every declared replica. Preflight retains
each endpoint's `process_start_time_seconds`, maps it positionally to the
corresponding unique container ID and `gitstore_api_process_instance_info`
UUID in `CAPACITY_API_CONTAINERS`, and requires `NAMESPACE_WATCH_API_A` and
`NAMESPACE_WATCH_API_B` to be members of that verified set.
Provide the matching running containers in `CAPACITY_API_CONTAINERS` and
`CAPACITY_GIT_SERVICE_CONTAINER`. Preflight requires digest-pinned images with
an OCI revision label matching the tested checkout, verifies the expected
release executables, and maps the endpoint process identities back to the
inspected API containers.
Recovery also requires `NAMESPACE_WATCH_REPLACEMENT_TRIGGER_FILE`. The external
harness must replace the selected endpoint when that file appears; the probe
requires an observed outage, a changed `process_start_time_seconds`, and
cursor-resumed delivery through the replacement before it passes.

Non-diagnostic API readiness also requires both manifests plus
`CAPACITY_API_REPLICAS`, `CAPACITY_API_BUILD=release`,
`CAPACITY_RUNTIME_MEMORY_BYTES`, `CAPACITY_BASE_URL`, and a comma-separated
`CAPACITY_API_ENDPOINTS` containing every replica. Provide the corresponding
containers in the same order through `CAPACITY_API_CONTAINERS`. The preflight
requires unique live container IDs and matches every external endpoint to its
container's collision-safe process-instance UUID. Process start time remains
available for replacement proof, while endpoint aliases fail even when
legitimate replicas start in the same kernel tick.
`CAPACITY_BASE_URL` must be one of those verified endpoints. Every live
container must use the release executable and an OCI revision matching the
tested checkout. Production requires a digest-pinned image; alpha may use a
locally built exact-revision release image because the evidence records and
verifies its immutable image ID.
For `namespace/watch`, `namespace/recovery`, and `repository/lifecycle`, the
dispatcher repeats this identity and artifact inspection after the workload. A
replacement using a different image, executable, or revision therefore makes
the evidence fail and is retained in `postflight-environment.json` for audit.
The preflight and postflight identities must show that exactly the selected
Namespace or Repository replacement endpoint changed while every other replica
stayed up unchanged.

Alpha and production evidence requires a clean Git checkout so the recorded
`gitRevision` identifies the exact verifier and gate scripts that produced it.
Recovery additionally requires at least 1,000 overflow transitions, and its
terminal-error read is capped at 60 seconds so a misconfigured deployment fails
promptly instead of waiting for the overall Go test timeout.

`repository/lifecycle` is the end-to-end spec-058 gate. It alternates
Git-delegating Repository mutations across two API endpoints, verifies durable
watch delivery and reads through both replicas, requires both independent
controller-manager endpoints to reconcile without poison items, measures
replay, holds live subscribers during sustained load and bursts, forces
slow-consumer overflow, and coordinates one real API process
replacement with cursor-resumed recovery. Configure it with the
`REPOSITORY_API_*`, `REPOSITORY_CONTROLLER_*`, `REPOSITORY_TOKEN[_FILE]`, and
`REPOSITORY_CAPACITY_*` variables shown by `make help`. Diagnostic mode permits
smaller experiments but never produces passing gate evidence.
Sustained and burst arrivals follow absolute schedule times across the full
offered window. Late arrivals are counted as missed schedules rather than
replayed as catch-up work; missed schedules or an incomplete window fail the
workload and are recorded separately from queue drops. Each mutation is sent
once, so retries cannot disguise failed offered work; response capture is
bounded and failure evidence omits response bodies.

The managed alpha topology contains two APIs, one singleton Git service, two
active-active controllers, and one Scylla node by default (RF=1, one rack; this
checks GitStore correctness, not Scylla clustering). Set
`REPOSITORY_CAPACITY_SCYLLA_NODES=3` for the three-node, RF=3, three-rack
cluster; evidence for production modes always requires three nodes. The shared Git volume is not
sharded or replicated, so this is not a Git-service HA test. Controllers do
not acquire an API lease or fencing token; their concurrency contract is
level-triggered idempotency plus optimistic resource-version checks. The
Scylla-backed lease/fencing signals in this profile belong only to CDC journal
materialization. Alpha requires 256 overflow transitions, which exceeds the
two 64-event buffering stages; production retains its 1,000-transition floor.
`REPOSITORY_CAPACITY_OVERFLOW_BACKPRESSURE_WAIT` defaults to 31 seconds so the
probe does not read until the configured 30-second backpressure bound expires.

For a complete isolated laptop alpha deployment, use the canonical capacity
interface rather than assembling those variables manually:

```bash
make capacity TARGET=repository PROFILE=lifecycle MODE=alpha
```

`REPOSITORY_CAPACITY_VARIANT_SCENARIO=1` adds the ProductVariant workload to the
same run: it seeds a Product/Variant dataset (including one option-grid family),
then offers Git pushes of one Product plus up to nine Variants and Admin
mutations (create with and without a SKU, a deliberate duplicate-SKU conflict
and deletion) on absolute schedules, followed by a 2x-load window. After the
load an independent oracle reads every Variant through both APIs and fails on a
substituted price, a rebound parent or UID, a duplicate or missing SKU, a
deleted Variant that is still readable or an unresolved parent. The run writes
`product-variant/receipt.json` (dataset counts, topology, offered/missed/
backpressured accounting, outcomes). `certifiesQ067` is true only for
`MODE=production` at or above the Q-067 floor (5,000,000 Products and
Variants, a 10,000-Variant family, 1,000 observers, 32 authors, 5 pushes/s of
up to 10 documents, 10 mutations/s, 60 minutes plus five minutes at 2x);
diagnostic and alpha scales exercise the driver and never certify. The flag is
valid only for `repository/lifecycle`, and the stack then waits for the
`ProductVariant` controller kind to be registered. Per-dimension overrides use
`REPOSITORY_CAPACITY_VARIANT_{PRODUCTS,VARIANTS,FAMILY,AUTHORS,
PUSHES_PER_SECOND,DOCUMENTS_PER_PUSH,MUTATIONS_PER_SECOND,DOUBLE_LOAD}`.

The command manages stack startup, readiness, token bootstrap, API-B
replacement, evidence capture, and cleanup. Production mode does not create a
local stack; point it at an externally managed topology with the documented
`REPOSITORY_*` and `CAPACITY_*` variables. The managed alpha topology is
defined in the shared `compose.capacity.yml` capacity overlay.
Both controllers must report boolean readiness, credential readiness and
registration of the exercised kind before load and after it. Startup polls
within `REPOSITORY_CAPACITY_WAIT_SECONDS` (default 300 seconds). Failed post-run
readiness or process-identity validation fails the command and marks existing
`metadata.json` as failed, even when the load phase passed.

When a load balancer or local container runtime buffers WebSocket traffic,
point `REPOSITORY_OVERFLOW_API` at a reader-only API replica on the same
datastore and journal. Configure only that chaos endpoint with
`api.watch.journal.subscriber.buffer=1` and
`api.watch.journal.subscriber.backpressure=1ms`; the two measured API
replicas must retain their production settings.

The checked-in three-node profile defaults `SCYLLA_CLUSTER_MEMORY_LIMIT` to
`3g` per node. Override it explicitly when testing another resource tier and
set `CAPACITY_SCYLLA_MEMORY_BYTES_PER_NODE` to the corresponding byte value.

## Historical controller observations (2026-10-05)

These observations are relocated from the controller diagnostics runbook.
They are **not production acceptance or the later six-hour laptop baseline**.
The original summary did not record host sizing or the total Docker memory
envelope, so use the complete original evidence before comparing hardware
tiers or treating these numbers as a repeatable benchmark.

The retained five-million-Product dataset was copied to a fresh baseline
keyspace with authoritative-row and projection verification; the original
keyspace was unchanged. Both APIs matched the acknowledged manifest through
20,000 pages of 250 rows.

| Observation | Result |
| --- | --- |
| Cold recovery, both controllers | 515.8 seconds; below the unchanged 600-second guard |
| Persisted restart | 1.9-3.1 seconds; no Product relist |
| Final hour-long load, controller cgroup peaks | About 352 / 464 MiB, including filesystem cache |
| OOMs / automatic restarts in the final attempt | None |
| Final File gate | Failed: 28,185 dropped offers, 548 failed completions, 636 projection failures |
| Offered-to-push latency, including queue waiting | p95 about 160 seconds; p99 about 230 seconds |

The recorded attempt was `441-overnight-production-20261005-1d3635f-retry`.
Key overlap/retirement and scheduled controller replacement did not complete.
A separate credential-outage check recovered controllers in about 24.6 / 20.9
seconds. Cold recovery cgroup peaks were about 982 / 983 MiB; Docker allocation
was not increased and integrated controllers had no individual memory cap.

A separate 512-MiB-capped probe used 10,000 already-converged Products, made
zero status writes, and used about 22 MiB of Go heap. It measured about
2 million/s for memory lookup/reconciliation, 45,000/s for warm disk
lookup/reconciliation, and 3,000/s for disk reconciliation with durable
acknowledgement. These are small warm-working-set diagnostics, not
five-million-row throughput extrapolations. The live dataset required initial
status writes and drained at roughly 26-40/s, so that drain is not a pure
cache benchmark either.

## Adding a profile

1. Add `profiles/<name>.js`; import reusable helpers from `lib/`.
2. Use an arrival-rate executor for a throughput contract. Treat
   `dropped_iterations` as a failing threshold unless the specification
   explicitly defines overload shedding as the expected result.
3. Tag requests by stable operation name and define p95, p99, error-rate, and
   correctness-check thresholds.
4. Fail fast when required topology, dataset, or credential inputs are absent.
5. Add a domain verifier for invariants k6 cannot prove, and store its output
   in the same evidence directory identified by `CAPACITY_EVIDENCE_DIR`.
6. Run declared `make chaos` profiles while the load is active and require the
   recovery verifier to pass.

An executable `preflight/<profile>.sh` runs before k6 and must fail when the
declared topology or dataset scale is absent. An executable
`verifiers/<profile>.sh` runs after k6 and decides domain correctness. Both
receive the evidence directory as their first argument and store structured
results there. Every alpha/production k6 profile requires an environment
preflight. Profiles other than the non-mutating `api-readiness` smoke test also
fail closed when their domain verifier is absent or not executable.

To inject a reviewed fault during load, configure the integrated runner:

```bash
make capacity TARGET=namespace PROFILE=admission MODE=production \
  CAPACITY_CHAOS_PROFILE=api-restart \
  CAPACITY_CHAOS_TARGET=gitstore-capacity-api-a \
  CAPACITY_CHAOS_DELAY=30m \
  CAPACITY_CHAOS_CONFIRM=1
```

The overall run fails if k6 thresholds, fault injection, or the domain verifier
fails. Pumba's successful exit means only that the fault was injected; recovery
is always a verifier responsibility.

A harness exit code alone is not a production capacity pass. Evidence is stored
under `.gitstore/capacity/<target>/<profile>/<mode>/<run-id>/` and must also
identify the deployed revision, topology, dataset scale, fault schedule, and
domain-verifier result.

For internal phase evidence, start the optional API scraper and pass its URL:

```bash
make capacity TARGET=namespace PROFILE=watch MODE=alpha \
  CAPACITY_OBSERVABILITY=prometheus \
  CAPACITY_PROMETHEUS_TARGETS=api-a.internal:4000,api-b.internal:4000
```

PromQL snapshots are selected by profile: readiness records scrape health,
admission adds admission/datastore signals, and watch/recovery add CDC,
materialization, and delivery signals. The API `git_commit`
stage isolates the Git-service boundary; finer Git advisory-lock and reference
retry timing is emitted as bounded structured Git-service log fields without
reintroducing the removed Axum HTTP stack. The repository lock is OS-owned and
automatically released when a Git-service process exits or crashes.
The Namespace watch harness seeds a bounded pool of 50 resources by default and
applies uniquely tagged updates to that pool. Override
`NAMESPACE_WATCH_CAPACITY_RESOURCE_POOL` only when resource cardinality is an
explicit experiment dimension; subscriber count, transition rate, bursts,
replay size, and duration remain independent acceptance dimensions.
Alpha and production watch evidence enforces at least 60 minutes, 1,000
subscribers, 10,000 replay events, 100 transitions per burst, and a burst
interval shorter than the run. Smaller experiments must use diagnostic mode.
The dispatcher writes those configurable scrape targets into the evidence
bundle and gives every run an ephemeral Prometheus TSDB. The exporter derives
its default PromQL lookback from the recorded run start time plus a small
scrape-boundary allowance. `CAPACITY_PROMETHEUS_LOOKBACK` remains an explicit
override for unusual collection windows, but it cannot reach a prior run's
isolated TSDB.

For Repository/secret recovery investigations, also pass
`CAPACITY_PROMETHEUS_CONTROLLER_TARGETS=host.docker.internal:5001,host.docker.internal:5002`
(or the two controller endpoints reachable from the scraper). Keep
`CAPACITY_OBSERVABILITY=prometheus` and the API targets above. Controllers use
the separate `gitstore-controller-capacity` job. The exporter saves five-second
range samples for controller identity, credentials, reconciliation, recovery,
stall, queue and resource metrics to `prometheus/controller-series.json`,
including on a failed gate, before the ephemeral scraper is removed. Missing
controller history fails export rather than generating zero-valued evidence.

Secret-scenario setup waits up to ten minutes for healthy, authenticated
controllers to finish list/watch recovery before collecting the baseline.
`secret/controllers-recovery.json` retains the latest warmup observation;
before/after-load snapshots retain per-kind health and recovery details before
asserting readiness. Progressing recovery is not permission to start load, and
neither warmup nor metrics export substitutes for a complete production gate.

## Choosing application defaults

Default changes require a configuration matrix, not one successful run. Hold
the workload, dataset, topology, and hardware manifest constant; vary one
bounded group of related knobs; run at least three repetitions per candidate;
and compare throughput, p95/p99, errors, recovery, CPU, retained memory,
goroutines, queue depth, and datastore pressure. Select the smallest setting
that meets the envelope with documented headroom and safe overload behavior.
Record the chosen evidence run IDs beside the config change. Never promote a
diagnostic run, a debug build, or a fault run without successful rollback into
a default.

## Translation native correctness fixtures

These opt-in fixtures exercise an explicitly owned deployment; they do not enable
Translation or certify production capacity. Keep production disabled until the
[activation and recovery requirements](../../docs/runbooks/translations.md) pass.
Development-only providers have no distributed-replica qualification requirement.

The common fixture requires `TRANSLATION_TEST_RUN=1`,
`TRANSLATION_TEST_OWNED_DEPLOYMENT=1`, distinct Admin base URLs in
`TRANSLATION_TEST_API_A`/`TRANSLATION_TEST_API_B`, distinct Smart HTTP base URLs in
`TRANSLATION_TEST_GIT_URL_A`/`TRANSLATION_TEST_GIT_URL_B`, an owned `translation-`
namespace in `TRANSLATION_TEST_NAMESPACE`, and private credential files in
`TRANSLATION_TEST_TOKEN_FILE` and `TRANSLATION_TEST_CONTROLLER_TOKEN_FILE`.
Prepare the namespace, Ready system repository and target coverage first.
Run from the repository root, selecting one fixture and its opt-in flags:

```sh
GOWORK=off go -C tests/integration test -count=1 -run '^TestTranslationNativeGitIngestion$' .
```

| Fixture | Additional selection and prerequisites |
| --- | --- |
| `TestTranslationNativeGitIngestion` | Common fixture; retains accepted data. |
| `TestTranslationNativeQuickstartLifecycle` | `TRANSLATION_TEST_QUICKSTART_LIFECYCLE=1`; separate fresh namespace with an empty system repository. |
| `TestTranslationNativeReplicaStatusAndBinding` | Retained accepted namespace and independently issued `TRANSLATION_TEST_CONTROLLER_TOKEN_FILE_B`. |
| `TestTranslationNativeDuplicateAndOutOfOrderCallbacks` | `TRANSLATION_TEST_CALLBACK_DRIVER` is the compiled Catalog test binary; supply actual `TRANSLATION_TEST_CATALOG_A`/`TRANSLATION_TEST_CATALOG_B` and private `TRANSLATION_TEST_RPC_SECRET_FILE`. |
| `TestTranslationNativeCallbackTransportRecovery` | Owned loopback proxy with fresh `TRANSLATION_TEST_CALLBACK_RUN_ID` and `TRANSLATION_TEST_CALLBACK_EVIDENCE_DIR`; see the transport helper below. |
| `TestTranslationNativeCapableRollback` | A completed owned capable-only rollback, `TRANSLATION_TEST_ROLLOUT_DIR`, `TRANSLATION_TEST_OWNER`, optionally `TRANSLATION_TEST_DOCKER_CONTEXT`; this verifier does not replace processes. |
| `TestTranslationNativeCapacityDataset` | `TRANSLATION_TEST_CAPACITY_DATASET=1` and ten fresh prepared `TRANSLATION_TEST_CAPACITY_NAMESPACES`; retains the seeded corpus. |
| `TestTranslationNativeCapacityPushSchedule` | `TRANSLATION_TEST_CAPACITY_DRIVER=1` in a separate fresh prepared namespace. |
| `TestTranslationNativeCapacityRetainedSource` | `TRANSLATION_TEST_CAPACITY_RETAINED_SOURCE=1`, original namespace names and recorded source UID/revision; never resubmit the retained corpus. |

The [native fixture](../integration/translation_native_test.go),
[recovery fixtures](../integration/translation_recovery_test.go) and
[capacity fixtures](../integration/translation_capacity_test.go) define remaining
per-fixture settings and validate private receipt formats. The rollback verifier
requires its original fixture, preactivation/rollback proofs and before/after
authority captures; driver success alone does not establish recovery.

The Catalog package's `TestTranslationNativeCallbackTransportProxy` is a bounded
signed-request-preserving injector selected with
`TRANSLATION_TEST_CALLBACK_PROXY=1`. Keep its listen/upstream addresses loopback
only and preserve matching run IDs and private evidence. Callback loss and reply
loss are distinct. Restore direct Catalog routing through a non-overlapping
singleton Git replacement before stopping the proxy; its expiry is not a recovery
mechanism. Physical restart/chaos options require explicit ownership and retained
storage. Preserve accepted resources, refs, independent checkpoints and private
receipts; clean up only fixture-owned keys and processes. See the connected
read/push profiles below for full workload and attribution requirements.

## Included profiles

- `namespace/validation` runs two independent CatalogService test-helper
  processes and replaces one under load. It offers 10 requests/s with 20 workers,
  500 files/request and at most 50 Namespace manifests for at least 30 minutes.
  Hard bounds are p95 <=100ms, p99 <=250ms, internal errors <0.1%, zero incorrect
  decisions, recovery <=30s, CPU <80%, retained-memory growth <10% and post-soak
  goroutine drift <=5% per process. The five-second recovery window requires
  sustained successful traffic, not one readiness request. This functional
  validation boundary does not certify released API binaries, deployed
  authentication or the full shared-datastore lifecycle.
  The same 500-file budget retains all 50 Namespace cases while including
  Translation fixtures for all delivered target kinds and both content
  channels, structural/field/locale rejection and an exact 1-MiB document.
  Normal, Namespace rejection, Translation rejection and near-limit traffic
  are reported separately without relaxing aggregate gates. Both helpers use
  signed RPC requests and independently audited target-absence evidence;
  test-only dormant validation does not enable public admission. Local tests
  compare standalone/preflight decisions and exercise both helper processes.
  Preflight records fixture/harness digests in `validation-corpus.json`,
  explicitly labeled helper-only, never connected ingestion evidence.
- `api-readiness` is a non-mutating runner smoke test.
- `CAPACITY_TRANSLATION_READINESS=1` selects authenticated exact-source/current-
  status reads instead of health checks, currently **diagnostic only**. It
  requires `TRANSLATION_TEST_OWNED_DEPLOYMENT=1`, two distinct Admin root URLs
  in `CAPACITY_API_ENDPOINTS`, the usual private `CAPACITY_TOKEN_FILE` and a
  fresh `CAPACITY_RUN_ID`. Do not combine it with identity mode.
  Supply a runner-owned, mode-0600 `CAPACITY_TRANSLATION_FIXTURE_FILE` with
  `{runId,cases}`. Its ten cases must cover distinct owned `translation-`
  namespaces; each case supplies `query`, `variables` and the complete expected
  GraphQL `data` object for an independently verified, stable Translation.
  The typed `translation` query must include source metadata, exact body and
  patches, current-generation Ready and `lastAppliedRevision`.
  The default is 20 reads/s; set an explicit whole-second
  `CAPACITY_DURATION` for a short diagnostic. Every request checks the entire
  expected response, including body bytes and current status. Work is bounded
  to the declared rate/window; a possible k6 end-boundary iteration is reported
  separately and cannot issue an extra domain request.
  Protected preflight/verifier receipts bind the source state, fixture digest,
  run and both replica counts. A successful diagnostic records
  `domainChecksPassed:true` but deliberately retains `passed:false`.
  Add `CAPACITY_TRANSLATION_PUSHES=1` to coordinate real Git pushes with the
  same public reads. This requires `TRANSLATION_TEST_GIT_URL_A` and
  `TRANSLATION_TEST_GIT_URL_B`, a private token file and the independently
  verified retained-corpus fixture described below. The runner compiles and
  starts its bounded native companion, then releases both workloads using a
  shared future preparation/measured-window barrier. Thirty seconds of
  authenticated read warmup include twenty independently verified real pushes,
  including the same exact-one-MiB content class used during measurement;
  fifteen seconds of read cooldown retain live clients and watches across
  the final original resource scrape. These bounded preparation phases are
  counted separately and cannot inflate measured reads/pushes, dilute their
  latency percentiles or replace any part of the offered window. Source checks,
  both-replica joins and unchanged targets/baseline/history cover preparation
  too. The connected reader preallocates its existing bounded hundred-client
  pool before load instead of creating clients while offers are arriving.
  Setup returns before the shared barrier to allow executor initialization;
  each request waits for its absolute offered timestamp, and command completion
  brackets the full cooldown. Out-of-window requests still fail correctness.
  Bounded `translation_failures` reason counters distinguish scheduling,
  transport, malformed/GraphQL responses and source/body/spec/metadata/status
  mismatches without recording response content.
  Connected receipts retain independent first source-read, first guarded-ready
  read for the observed version, and actual watch-delivery clocks. Their
  component percentiles are diagnostic detail: the existing combined
  visibility/convergence boundaries still include watch delivery and are not
  replaced by faster read-only timings.
  The default measured diagnostic window is ten seconds,
  offering one single-document push/second with two global workers alongside
  the configured reads. Read-only diagnostics permit windows up to two hours;
  connected diagnostics cap the offered window at ninety minutes to reserve
  setup/recovery time within the companion's unchanged two-hour deadline.
  Both ingress clone pools and all ten namespaces
  participate. Protected receipts join every offered push to its actual commit,
  exact source/body/patch fingerprints, both APIs' durable watches and current
  Ready observations. Complete target/Product hashes must remain unchanged;
  original canonical history must remain reachable.
  The measured schedule includes an exact-one-MiB source every hundred offers,
  starting with its first offer. Protected source-size joins report normal and
  near-limit acknowledgement, visibility and convergence percentiles separately;
  preparation cannot dilute either distribution. These diagnostic percentiles
  are not sustained latency acceptance.
  Before the load barrier, the companion independently submits the shared
  invalid-locale case alongside a valid sentinel in one rejected Git candidate.
  Its protected receipt joins the rejection classification, exact source/sentinel
  hashes, unchanged canonical refs and absence of both documents on both APIs.
  These preparatory expected-rejection counts and response percentiles are
  separate from all accepted-push and measured-read distributions; this is not
  sustained negative-traffic or fault-recovery certification.
  Preparation is invalidated
  by changed canonical refs, including warmup pushes: refresh the fixture
  before another push run.
  Connected diagnostics also retain `passed:false`. Alpha/production selection
  fails closed until complete live topology/resource attribution and the full
  acceptance verifier are wired; neither diagnostic mode certifies those gates.
  When exporting Prometheus evidence, explicitly set the existing
  `CAPACITY_PROMETHEUS_TARGETS` and `CAPACITY_PROMETHEUS_CONTROLLER_TARGETS`
  to the two distinct `host:port` scrape addresses for each role. Export scopes
  API/controller process identities, CPU, RSS, goroutines and available
  Translation metrics to those targets, before the domain verifier runs.
  Missing per-process resource history or query warnings fail export; each
  raw matrix is capped at 256 MiB and a two-minute request deadline.
  The protected manifest
  binds queries, range, targets and raw-series digests to the
  run/source/configuration/environment. The diagnostic verifier rejects stale
  capture bindings, altered raw series and endpoint aliases of one process;
  raw samples alone do not establish full-window coverage, resource limits or
  acceptance.
  A configuration manifest may additionally declare `services.translationTopology`
  to request live container attribution, even in diagnostic mode. This requires
  a clean source-attributed verifier and an exclusively owned eight-container
  core project: two APIs, two controllers, one Git service and three Scylla nodes.
  Other dependencies and collectors must be outside that exclusive project.
  Set the existing `CAPACITY_OWNED_PROJECT`, `CAPACITY_API_CONTAINERS`,
  `CAPACITY_CONTROLLER_CONTAINERS`, `CAPACITY_GIT_SERVICE_CONTAINER` and
  `CAPACITY_SCYLLA_CONTAINERS` selectors to those explicit containers, with
  `CAPACITY_CONTROLLER_A` and `CAPACITY_CONTROLLER_B` health-root URLs.
  Container and endpoint arrays, including Prometheus targets, use matching
  replica order. Declare release builds and replica counts in `services.api`
  and `services.controller`, a release `services.gitService`, and three nodes
  with the actual SMP in `services.scylla`. The environment topology includes
  `apiReplicas:2`, `controllerReplicas:2`, `gitServiceReplicas:1`, `scyllaNodes:3`
  and `scyllaSmpPerNode`; host memory, CPUs and architecture must match Docker.
  The additional block has this shape; resource ceilings are illustrative and
  must match the existing deployment rather than silently resizing it:

  ```json
  {
    "apiPorts": [4000, 4000],
    "controllerPorts": [5001, 5001],
    "checkpointDestination": "/var/lib/gitstore/checkpoints",
    "repositoryDestination": "/var/lib/gitstore/repos",
    "limits": {
      "api": {"nanoCPUs": 2000000000, "memoryBytes": 1073741824},
      "controller": {"nanoCPUs": 1000000000, "memoryBytes": 536870912},
      "gitService": {"nanoCPUs": 1000000000, "memoryBytes": 1073741824},
      "scylla": {"nanoCPUs": 2000000000, "memoryBytes": 2147483648}
    }
  }
  ```

  Preflight verifies actual immutable image revisions, PID-1 executables,
  endpoint/process identities, configured CPU/memory ceilings, distinct private
  namespaces, independent writable controller checkpoints, sole Git storage
  consumption and agreement on live Scylla membership. It uses the verified
  API image's existing bounded `gitctl` probes in each target's PID/network
  namespaces, without mounting credentials or relying on a controller shell.
  Probes drop all capabilities; only PID executable inspection adds `SYS_PTRACE`
  for Linux ptrace-read permission. HTTP probes receive no capabilities.
  Git consumer checks inspect mount metadata for all running containers, including
  other projects and overlapping bind sources; Docker volume-name filtering alone
  cannot establish exclusive bind-mount consumption. Unrelated environment and
  credential configuration is not inspected for that check.
  The protected topology receipt remains non-certifying (`passed:false`).
  Scylla entries retain their declared container names, immutable IDs and
  startup epochs for journal-source attribution. Duplicate core/journal
  identities, missing or post-load journal epochs, disagreeing membership and
  mismatched configured ceilings fail closed; these joins alone do not prove
  interruption or restoration.
  With Prometheus export, the verifier also checks fault-free resource coverage
  across the complete offered window. Separate original-scrape timestamp matrices
  prevent Prometheus lookback from disguising a missing scrape. Recorded queries
  must match the canonical role and target selectors, including the
  metric-preserving timestamp expression; query digests alone are insufficient.
  Every API/controller resource scrape includes `process_start_time_seconds`
  matching the native epoch observed during live preflight, alongside the
  process-instance UUID. A missing epoch or an unjoined epoch change fails
  closed even if the resource counters appear continuous.
  The five-second
  cadence permits at most six seconds between actual samples, including jitter.
  CPU deltas are normalized to configured cores, RSS must remain within its
  ceiling, retained heap growth must be below 10% and absolute goroutine drift
  at most 5%. Retained heap comes from SDK `go_gc_heap_live_bytes`, joined to
  `go_gc_cycles_total`, representing the last completed GC's marked live heap,
  not current `HeapAlloc`. Missing GC evidence, undeclared process replacement,
  stale samples or gaps fail closed. These diagnostic checks do not certify
  physical-fault recovery, rollout or production.
  Connected diagnostics can opt into one simulated transport boundary with
  `CAPACITY_TRANSLATION_CALLBACK_STAGE=callback-loss` or `reply-loss` and a
  20-to-30-second measured window. This requires the existing explicitly owned
  callback proxy and singleton Catalog route, its protected
  `TRANSLATION_TEST_CALLBACK_EVIDENCE_DIR` and matching
  `TRANSLATION_TEST_CALLBACK_UPSTREAM`, plus a hashed configuration declaring
  `services.translationFaults` as `{ "callback-loss": "simulated" }` (or the
  corresponding reply-loss entry). The companion declares the bounded window
  before injection, joins the first measured acknowledgement to actual
  interception and successful post-restoration replay, then independently
  reads that exact source on both APIs for five seconds at 20 reads/s.
  When starting the native proxy, set
  `TRANSLATION_TEST_CALLBACK_PROXY_DURATION` to cover the complete retained
  preparation, workload and restoration, not just the measured window.
  Its default remains five minutes; an explicit positive Go duration is
  bounded at seventy minutes. The proxy test's outer deadline must leave time
  for coordinated shutdown. This changes fixture lifetime, not fault windows
  or recovery gates.
  Native sequence/latency samples, source UID/version, reference snapshots and
  the unchanged 30-second recovery deadline must all join; every recovery read
  verifies the pinned source UID/version. Canonical reference snapshots must
  preserve all sorted refs, match their SHA-256 fingerprints and identify the
  actual acknowledged `refs/heads/main` commit; each snapshot is bounded to
  4 MiB and 4,096 entries. Matching opaque fingerprints alone are insufficient.
  Health-only counts and stale or unjoined physical claims fail closed.
  The verifier can additionally validate a physical journal-source pause
  nested in callback-loss recovery. It requires a separate hashed
  `services.translationPhysicalFaults` declaration
  `{ "journal-interruption": "physical" }`, the existing chaos runner's metadata
  and sanitized target-before/during/after captures, and independently verified
  complete API/controller resource histories. The paused container must match
  the owned Scylla topology's immutable image, container identity and unchanged
  process epoch. Restoration must precede ordinary replay and two fresh
  authorized source observations, followed by five seconds of correct traffic
  within the unchanged recovery deadline. The report separates physical pause
  evidence from simulated transport loss.
  For a replica restart, the verifier instead requires
  `{ "api-restart": "physical" }` (or the controller equivalent) and one hashed
  `services.translationResourceGaps` entry with the matching `role` (`api` or
  `controller`), owned `container`, `fault` (`api-restart` or `controller-restart`)
  and a positive integer `maximumSeconds` no greater than 30.
  Original scrapes must independently identify the old
  and new native process UUIDs and starts, with CPU, completed-GC heap and
  goroutine baselines in each epoch. Counter resets inside an epoch fail.
  The declared gap must bracket actual injection/restoration; unchanged
  same-role peer captures and immutable target lifetime/image must join the
  owned topology. Both API recovery observations and five seconds of correct
  traffic still follow restoration. Controller captures additionally identify
  each target/peer's writable checkpoint source, volume and destination before
  and after replacement. They must match retained preflight storage and the
  declared destination, using normalized single-root paths with neither
  equal/nested sources nor aliased volumes.
  The automatically coordinated connected companion still selects simulated
  transport faults only; it does not schedule a physical pause or replacement
  or assemble the separate combined receipt. Public physical-verifier support
  is covered by local synthetic regressions, not a deployed combined pass.
  Sustained acceptance and production remain unsupported by this diagnostic
  verdict.
  `TestTranslationNativeCapacityReadFixture` prepares that private fixture
  from the retained native corpus rather than trusting captured HTTP success.
  Set `TRANSLATION_TEST_CAPACITY_READ_FIXTURE=1` with the native owned-deployment
  API/Git/token variables, the original ten-name
  `TRANSLATION_TEST_CAPACITY_NAMESPACES`, `CAPACITY_RUN_ID` and a fresh private
  `CAPACITY_TRANSLATION_FIXTURE_FILE`. It independently verifies every retained
  document against its last authored Git commit and exact blob, both public
  current reads and renewable controller-source snapshots; canonical refs must
  stay unchanged throughout capture. It writes one stable, replica-matching
  public read case per namespace, complete bounded Product baseline digests and
  seeded-target samples, checked through both APIs before and after capture.
  The Product scan must exhaust its two ten-row pages; larger baselines fail
  rather than produce a partial digest. It never reseeds sources, and is preparation
  evidence only, not a connected push or acceptance run.
- With `CAPACITY_IDENTITY_READINESS=1`, the same selector runs the identity
  acceptance matrix instead of health-only traffic. It requires a private
  `CAPACITY_IDENTITY_FIXTURE_FILE`, the usual private `CAPACITY_TOKEN_FILE`,
  and `services.identity` in the configuration manifest. Native PostgreSQL
  and Scylla counts must match the declared Staff/Customer/ServiceAccount
  envelope; all identity dependencies must have matching explicit ownership
  labels and positive memory/CPU bounds. The default is 500 principal
  requests/s **per API** for thirty minutes, with no dropped iterations.
  Every principal request checks the seeded grant/denial and group set;
  denied principals' group evidence is obtained by a separately authorized
  directory read, never exposed through their denied request.
  The owned fixture explicitly allows 1,000 Admin requests/s per client IP
  and 500 requests/s per principal, with bounded bursts of 2,000. These
  capacity-only settings include the additional operator membership probes;
  normal deployment and native fixture admission defaults are unchanged.
  The domain verifier joins K6 request/decision/membership counts to SDK
  complete profile-resolution histograms, sustained outbound call rates,
  observed cache/buffer bounds and a live source-authority/delivery companion.
  This is not a five-million-Product workload; the existing smoke exemption
  remains, and all existing source/topology/resource checks are retained.

  The bounded opt-in owned fixture seeds and runs both the 100,000-Customer/
  100-ServiceAccount alpha case and the 1,000,000-Customer/1,000-ServiceAccount
  envelope with 1,000 Staff:

  ```bash
  cd tests/integration
  USER_DIRECTORY_TEST_OWNED_DEPLOYMENT=1 USER_DIRECTORY_TEST_CAPACITY=1 \
    go test . -run '^TestOwnedUserDirectoryCapacity$' -count=1 -timeout=2h15m
  ```

  It invokes `make capacity TARGET=api PROFILE=readiness MODE=alpha` for each
  separately declared envelope from a clean source-attributed checkout.
  It reuses the native directory fixtures, canonical API/Git images and
  canonical Scylla Compose services, with private runtime credentials and one
  unaffected Git process. The larger identity store uses a newly named owned
  PostgreSQL volume rather than the small schema-test tmpfs. Only its own
  containers, networks, volumes and private credential files are cleaned up;
  noncredential evidence remains under `.gitstore/`.

  Add `USER_DIRECTORY_TEST_CHAOS=1` to run a separate thirty-minute alpha
  identity envelope with the existing confirmed identity/API restart profiles.
  The fixture invokes `make chaos` only for its explicitly owned processes.
  `CAPACITY_IDENTITY_CHAOS=1` requires two disjoint, predeclared windows of at
  most thirty seconds in the private fixture. Only transport/unavailable or
  unauthenticated responses on the declared replicas can count against that
  window; wrong grants, memberships, other errors and dropped iterations still
  fail. The verifier requires actual injection/process-change receipts, both
  API admissions recovered within the bound, and exact successful/unavailable
  request accounting. Healthy acceptance retains its original strict gates.
  SDK counters bracket the old process before injection and count the new
  process from zero, rather than subtracting across a reset. The old process's
  unsampled final interval is not represented as a continuous counter trace.
- `namespace-admission` drives unique Namespace creates at a fixed arrival
  rate, alternates across two replicas, and fails on dropped iterations,
  GraphQL errors, or latency/error threshold violations. Each acknowledged
  Namespace is queried through every declared replica, and the domain verifier
  requires nonzero admissions, zero failed checks, and cross-replica visibility
  at p95 <= 1 second and p99 <= 3 seconds. The Go watch verifier remains
  authoritative for replay, duplicates, cursor recovery, and replacement.

- `category-hierarchy` (`make capacity TARGET=category PROFILE=hierarchy
  MODE=<mode>`, spec 057) seeds a deterministic fan-out subtree of
  `CAPACITY_CATEGORY_SUBTREE_SIZE` (default and alpha/production minimum 10,000)
  descendants under one root, then sustains `createCategory`/`updateCategory`
  at `CAPACITY_RATE` (default and minimum 20/s, one namespace,
  `CAPACITY_CATEGORY_NAMESPACE`) alternating across both APIs, while paging
  `categories(filter:{descendantOf,...}, first:100)`. Midway
  (`CAPACITY_CATEGORY_REPARENT_AFTER_SECONDS`) the subtree root is re-parented
  and cascade convergence is recorded as `category_cascade_convergence_ms`
  (reported, not gated). Thresholds for alpha and production alike: mutation
  p95 <= 750ms / p99 <= 2s; filtered page p95 <= 150ms / p99 <= 500ms, including
  during the cascade. Other knobs: `CAPACITY_CATEGORY_FANOUT`,
  `CAPACITY_CATEGORY_DURATION_SECONDS` (min 300 for gates),
  `CAPACITY_CATEGORY_READ_RATE`, `CAPACITY_CATEGORY_CONVERGENCE_TIMEOUT_SECONDS`.
  - **SC-009**: teardown waits for the cascade, walks every category's
    `status.resolved.path`, and compares the walk with seven filtered result
    sets (including `maxDepth`, `includeSelf` and an unknown root) fully paged
    on each API replica; any missing or extra name fails.
  - **SC-007**: each pool record (a created category or a seed updated once) is
    touched by exactly one mutation. Each acknowledged payload must carry its own
    name and title and a `metadata.revision` of the form `<branch>@sha1:<commit>` (40-64 hex commit); at teardown
    the commits extracted from the stored revisions of all pool records must be pairwise distinct. This
    needs `ObjectMeta.revision` populated on `Category`.
  - **Concurrent pushes**: k6 cannot push, so the companion push driver
    (`TestCapacityGitPushDriver` in `tests/integration/capacity_push_driver_test.go`,
    enabled with `CAPACITY_PUSH_DRIVER=1`; see the file header for its
    `CAPACITY_PUSH_*` settings) pushes commits to the same `gitstore-system`
    repository for the duration of the load and writes `{"repository":"gitstore-system","pushes":N,"failures":0,
    "firstPushMs":<epoch ms>,"lastPushMs":<epoch ms>}`. Pass its path as
    `CAPACITY_CATEGORY_PUSH_EVIDENCE`; alpha/production require it and the
    verifier requires the push window to cover at least half of the load window.
  - **Faults**: reuse `tests/chaos/profiles/controller-restart.json` and
    `api-restart.json` via `CAPACITY_CHAOS_PROFILE` (one per run) with
    `CAPACITY_CHAOS_DELAY` set inside the load window (for example, the delay
    that lands in the cascade). After recovery run `gitctl scylla-projection-audit`
    and pass the output as `CAPACITY_CATEGORY_AUDIT_FILE`; alpha/production
    require zero `findings`.

The Category hierarchy preflight requires at least two API and two controller
replicas, three Scylla nodes with at least one shard each, and release API,
controller and Git-service builds in both alpha and production. This permissive
shard preflight does not establish the declared two-shard production target;
retain that acceptance requirement in the deployment evidence. Namespace
admission enforces two shards per node in alpha and production, while Namespace
watch/recovery and Repository lifecycle enforce one in alpha and two in
production. Use `MODE=diagnostic` only for short bottleneck discovery; diagnostic
results can never be cited as a capacity pass.

## Namespace staged progression

Keep topology, binaries, manifests, and application configuration fixed while
progressing. After a failed stage, use a newly named test-owned keyspace and Git
data directory for a fresh attempt; preserve retained baselines, existing
repositories and prior evidence rather than resetting shared state.

1. Run 10 transitions/s for 10 minutes without subscribers using
   `TARGET=namespace PROFILE=admission MODE=diagnostic`.
2. Run the deployment verifier for 10 minutes with 1,000 subscribers and set
   the burst interval longer than the run so no burst occurs. Set
   `NAMESPACE_WATCH_CAPACITY_SKIP_REPLACEMENT=1` for this diagnostic stage.
3. Repeat the 10-minute verifier with the one-minute 100-transition burst.
4. Run the full 60-minute verifier with the midpoint API restart.

Do not lower the 1,000-subscriber acceptance target after a datastore resource
failure. Test 2,500, 5,000, and 10,000 subscribers separately as connection
scale tiers only after the required gate passes.
