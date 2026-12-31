# API instructions

Eventual consistency is a primary tenet (see the root `AGENTS.md`): writers and admission must not reject or block on unconverged dependencies, projections or coverage; retry contention with short bounded backoff and keep Scylla deadlines short.

- Use the versions pinned in `go.mod`, the workspace and container builders.
  Existing libraries include gqlgen, validator, Zap, Prometheus, CEL, JWT,
  bcrypt and Viper; reuse these rather than introducing replacements.
- `datastore.Datastore` has memdb development/contract-test and Scylla
  production backends. Preserve backend-neutral contracts.
- Development-only profiles/providers follow the constitution's replica
  exemption: do not require shared durable state, distributed coordination,
  failover or rolling upgrades from memdb, rbac-local, static-users AuthN/UserDir,
  development notification sinks or other declared development providers.
  Preserve useful in-process concurrency tests and focused checks of shared
  production code; production-capable provider contracts remain unchanged.
- Reuse existing `Generation`, `ResourceVersion`, `Status json.RawMessage`,
  `DeletionTimestamp`, `Finalizers` and optimistic-concurrency
  `Update*(ctx, resource, expectedResourceVersion)` methods. Reuse indexed
  `RepositoryID`/`NamespaceID` fields and status blobs for ownership and
  existence checks instead of adding redundant schema.
- Public GraphQL resource IDs are opaque: return kind-qualified IDs for `id`,
  `uid` and resource-reference `*UID` fields, including metadata, status,
  mutation payloads and nested references. A resource's `metadata.uid` must
  equal its `id`. Encode and decode only inside `gitstore-api`; validate the
  expected resource kind on input and never expose or accept raw datastore
  UIDs as GraphQL IDs. Preserve internal UID/version/fence checks. Cover new
  and changed resource surfaces with output, round-trip, raw-ID rejection and
  wrong-kind tests, including their clients.
- `internal/watchjournal` is the only watch mechanism. Namespaced catalog
  kinds register `{kind, table, payload}` sources in
  `internal/datastore/scylla/catalog_cdc.go` (`RunCatalogCDC`), not new runners.
  Typed and generic watches fail closed without a journal; kinds without a
  source return `UNSUPPORTED_KIND`. Never reintroduce process-local event fan-out.
- Preserve durable journal behavior across production replicas. Scylla authoritative
  watched tables use full-preimage/postimage CDC with 14-day TTL and the shared
  `resource_watch_clock`/`resource_watch_events` journal; memdb implements the
  same journal contract in-process.
- Scylla automatic repair uses `internal/repair` providers and independent
  authoritative CDC, not the GraphQL journal/checkpoints. ProductVariant uses
  `product_variants_by_key`; generic/private progress is fenced in non-expiring
  `repair_checkpoints_by_family`. Start without an enablement flag; gaps and
  async failures require fresh all-stream completion and verified scans.
  Scylla ProductVariant feed liveness comes only from the durable private CDC
  frontier (`checkRepairFeedLiveness`): every current-generation stream cursor
  within `repairFeedMaxLag`, matching generation, no pending changes. Never use
  lease holder/fence/future expiry as liveness evidence; a delayed renewal can
  revive an expired lease at the same fence. Bounded repair/CDC continue;
  memdb and unrelated repair families are unaffected. `ApplyRepairChange` verifies the key inline: a verified change never
  invalidates coverage or resets the scan, bookkeeping-only CDC frames
  (buckets, `write_fence`, `mutation_intent`) are ignored, and only a contended
  change is recorded pending, invalidates and is drained by the feed. Prove liveness changes
  with real crash/takeover tests, never empty-family startup or graceful
  shutdown alone. Retain conflicts and require resource-level
  UID/version/claim fences.
  Missing-view recreation does not qualify existing dangling-view reconstruction,
  and populated UID-birth/claim proof remains incomplete; never force readiness
  with synthetic receipts, destructive resets or weakened verification.
  Scylla ProductVariant create, update, status and delete each run as one
  owned Namespace catalog operation on `product_variants_by_key`, ending with
  owned recovery and a post-close verifier; never write a PV source, claim or
  locator outside that protocol. Name and SKU uniqueness live only in the
  `product_variant_*_by_key` claim tables. Scylla does not implement the
  two-phase `ProductVariantMutationStore` (Begin/Commit/Abort, #696); memdb does.
  Prove recovery changes with crash-after-commit child-process tests.
- Read `../.claude/rules/scylla-migrations.md` before changing either datastore
  backend. Tables follow `<plural>_by_<key>`; never rewrite applied migration
  history outside an explicitly reviewed alpha re-baseline. Query-first permits
  database indexes/views and explicit tables; justify each access pattern.
  Reuse projection audit/repair helpers for bounded automatic convergence with
  zero routine operator projection work; existing manual-only paths are tracked
  gaps, not evidence of implemented self-healing. Do not assume an immutable
  pre-GA ScyllaDB version; record and verify the actual tested build/capabilities.
- Blocking attachment to a Collection owner and its final removal share
  `datastore.OwnerReferenceFence` (`CloseOwner`, `ReleaseOwnerFence`): new
  blocking owner references to a closed owner fail with `ErrOwnerFenceClosed`;
  updates and detachment are never fenced. Scylla uses a sentinel row in the
  blocking partition of `owner_reference_dependents`; keep both backends on
  `testutil.RunOwnerReferenceFenceContract`.
- Materialize related-resource aggregates asynchronously in controller
  `status.resolved`; never add a live aggregate query to a GraphQL resolver.
- Reuse `internal/admission` diagnostics/`RejectedError` and
  `internal/admissionreport` response extensions.
- API/controller telemetry uses `../shared/observability`; read its scoped
  instructions before changing exporters or instrumentation. Record metrics
  through SDK instruments and derive compatibility scraping from SDK collection.
- Run `make generate TARGET=<authz|all>` for committed authorization
  catalogs or all API generation directives. Changes to GraphQL schema
  docstrings require `go generate ./...` in this module because generated
  sources embed the schema.
- See `../tests/AGENTS.md` for datastore contracts and
  `../tests/capacity/AGENTS.md` for deployed performance, profiling and replica
  acceptance work.
- Projection maintenance reuses `gitctl scylla-projection-audit|repair`.
  `--kind Translation --namespace-uid <uid>` selects bounded server-resumed
  turns (`--page-size 1..256`, positive `--timeout`); audit/dry-run only previews
  discovery, while `--confirm` performs one turn. Scanned is not certification.
  `--audit-scope indexes` is the default; `targets` uses independent
  coverage-epoch-fenced target backfill/verification. Proved writers preserve
  coverage without stationary material versions; unproved writes invalidate it.
  Saved Verified progress is not positive material, current coverage or
  deployment capability; recheck the coverage epoch.
