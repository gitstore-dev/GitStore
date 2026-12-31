# Test instructions

- `make test` runs the existing Rust/Go/shared-module suites, including local
  capacity regressions. `make pr-ready` retains the full default suite;
  deployed capacity scenarios run through `make capacity`, not as substitutes.
- For capacity, profiling, chaos or owned-deployment work, also read
  [capacity/AGENTS.md](capacity/AGENTS.md). This includes capacity-related Go
  files under `integration/`, not only files inside `capacity/`.
- Verify changed API/controller concurrency, conflict, migration and replay risks
  with focused tests under declared provider contracts. Development-only
  profiles/providers have no replica-safety or distributed qualification gate.
  Keep useful multi-handler/reconciler in-process tests, including shared memdb
  fixtures, for races, isolation, CAS, idempotency and retry; they do not certify
  independent memdb processes or waive shared production invariants.
  Full deployed rolling-upgrade, capacity and chaos
  qualification is opt-in production work, not a routine alpha PR gate.
  Keep evidence scoped to what the fixture actually exercises; local adapters
  do not establish deployed behavior.
- `make test TARGET=datastore` runs backend-neutral contracts without external
  Scylla. Add `DATASTORE=scylla SCYLLA_TEST_ADDR=<host:port>` for tagged Scylla
  contracts, using an isolated test-owned keyspace. Tagged packages run
  sequentially to avoid cross-package DDL/snapshot contention on the shared
  fixture; concurrent-writer tests retain their internal concurrency.
  `SCYLLA_TEST_TIER=fast` (default) skips the slow native-projection suites;
  `SCYLLA_TEST_TIER=full` runs them and is the nightly CI tier.
  A keyspace costs about 4 s to migrate and drop and the cost grows with every
  migration, so the contract package shares one migrated keyspace per process
  (`newScyllaDatastore`, `newScyllaDatastores`) for suites that key everything
  to a random namespace, UID or collection. Suites that list or count global
  state (Namespaces) or assert exact CDC and raw-capture contents must use
  `newIsolatedScyllaDatastore` or a private keyspace instead.
- `make test TARGET=secret-integration` is an explicit opt-in deployed suite.
  Set `SECRET_TEST_OWNED_DEPLOYMENT=1`, `SECRET_TEST_API_A=<base-url>`,
  `SECRET_TEST_API_B=<base-url>` and `SECRET_TEST_TOKEN_FILE=<private-file>`.
  Use two owned APIs sharing Scylla, with 60-second ServiceAccount tokens and
  an existing cluster-scoped controller identity with controller RBAC.
  `SECRET_TEST_SERVICEACCOUNT` may select another test identity;
  `SECRET_TEST_NAMESPACE` is rejected. Enroll/remove only test-generated keys.
- The capabilities/discovery integration probe requires both
  `CAPABILITIES_DISCOVERY_TEST_RUN=1` and
  `CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT=1`, plus the existing
  `RBAC_TEST_RUN=1`, `RBAC_TEST_OWNED_DEPLOYMENT=1`, API A/B, Git URL, namespace
  and private token-file inputs. Verify distinct process metrics and readiness;
  different URL strings alone do not prove two replicas. The selected provider
  must support `product.list/inNamespace` and grant the probe identity that
  operation plus protected deployment diagnostics/configuration reads.
- To exercise actual metadata expiry/recovery, additionally set
  `CAPABILITIES_DISCOVERY_TEST_METADATA_CONTROL_ORIGIN` to an exclusively owned,
  credential-free HTTP loopback issuer origin. Its `POST /control` accepts
  `{"available":false}` or `{"available":true}`. The lifecycle test first verifies
  this issuer is published by both APIs, retains the production fifteen-minute
  validity window, and restores the issuer during cleanup. Run
  `go test ./tests/integration -run '^TestCapabilitiesDiscovery.*Integration$' -count=1 -timeout=35m`;
  preserve stage logs and distinguish an unselected lifecycle test from a pass.
- Never target an operator deployment. Create and remove only test-owned
  resources, keys, records and checkpoints; preserve unrelated identities,
  repositories, containers and volumes.
- Native Scylla tests that require exact global work-shard contents or corrupt
  pending authority use `newIsolatedTestStores`, not the shared suite keyspace.
  Other shared shards may contain unrelated retained fixtures. Use the existing
  server-timestamped raw sessions for fault writes after LWTs, and verify injected
  authority changes are visible before interpreting publication/recovery results.
- Report skipped deployed scenarios and fault types explicitly. A simulated
  lost response, local allow-all provider or in-process API does not prove a
  physical network outage, deployed RBAC, process replacement or sustained
  load acceptance.
- Storage tests verify access contracts, identity/claim/fence safety and bounded
  automatic drift recovery, not a blanket prohibition of secondary indexes or
  materialized views. Cover startup/resume, detected and missed drift, concurrent
  writers and interruption without operator repair. Preserve meaningful
  projection/failure-injection tests; record the actual ScyllaDB build rather
  than assuming a pre-GA version is immutable.
