# Controller manager instructions

Eventual consistency is a primary tenet (see the root `AGENTS.md`): reconcilers resolve out-of-order and co-published dependencies asynchronously within milliseconds, event-driven rather than by slow polling.

- Reuse the established generic interfaces:
  `internal/types.Reconciler`/`ReconcileResult`,
  `internal/status.StatusClient`/`StatusPatch`,
  `internal/listwatch.ListWatcher[T]`/`Watcher[T]`/`Runner[T]`/`WatchEvent[T]`,
  `internal/cache.Cache[T]`/`CacheAccessor[T]`/`EventHandler[T]` and
  `internal/manager.Manager`.
- Production controllers use `internal/listwatch.PagedListWatcher[T]`,
  `internal/checkpoint.DiskStore` and error-returning
  `internal/cache.LookupFunc[T]`. Full-snapshot/memory adapters remain for
  compatibility fixtures, not production scale.
- Use `internal/graphqlclient.Client` for `POST /admin/graphql` and
  `graphql-transport-ws` subscriptions against the API's gqlgen
  `transport.Websocket`.
- Treat GraphQL resource IDs, UIDs and referenced UIDs as opaque values:
  preserve and forward them unchanged. Never encode, decode or construct them
  in the controller or its fixtures; only `gitstore-api` owns that mapping.
- State belongs in `<Kind>.disk` on the existing per-replica checkpoint
  volume. Retain legacy JSON checkpoints but do not load them; first upgrade
  streams a cold list. Never overlap processes on one checkpoint directory.
- Pending work, retry deadlines, quarantine, relation counts and bounded
  fan-out cursors are durable. Preserve lookup I/O errors instead of treating
  them as resource absence.
- ProductVariant has one unconditional metadata-only list/watch runner on its
  own disk checkpoint. Its UID work checks pricing before lifecycle point reads,
  which exclude authored money. Lifecycle proposals use qualified current
  status and exact opaque parent IDs/versions, never Product readiness or
  caller-generated pricing evidence. Translation target handoffs reuse that runner. Pricing sweep
  startup uses `EnsureEnqueued` to preserve retained retries/quarantine;
  ordinary new-event `Enqueue` still renews work. An explicit absent source
  completes observer work like other Kinds; lookup errors retain retry. A
  missing name lookup cannot acknowledge an already observed UID obligation.
  Observer acknowledgement never substitutes for guarded storage cleanup.
- Variant parent-name and opaque Product-ID indexes live on the existing Variant
  projection. Register them before parent observation; persist Product
  invalidations before its cursor advances and compose the Translation hook.
  Preserve derived indexes for byte-identical metadata observations so an
  unchanged relist does not renew retained retries. The one-time parent-index
  bootstrap marker follows its durable coalesced fan-out request.
- Materialize counts, sums and other related-resource aggregates into
  `status.resolved`; GraphQL resolvers must not compute live aggregates.
- Shared budgets: disk stores cap rows/bytes (`WithDurableBounds`; defaults 1,000,000
  keys / 128 GiB, `ErrDurableBound` pauses intake without advancing the cursor);
  the manager shares 16 workers and four maintenance turns across kinds and
  leases at most 1,024 keys per kind.
- Reuse the pinned rate limiter, Pond worker pools, Backoff and LevelDB.
  Verify concurrent-replica behavior and supported rolling recovery for
  production-capable contracts. Development-only profiles/providers are exempt
  from replica-safety requirements; preserve useful in-process reconciler races,
  conflicts and retry tests without weakening ownership, CAS or shared
  production invariants.
- Read `../shared/AGENTS.md` for telemetry and secret material. Controller
  spans cover reconciliation attempts, HTTP requests and WebSocket dials,
  not whole watch lifetimes.
- For native startup/enrollment read `../scripts/AGENTS.md`; for deployed
  recovery, sustained load and profiling read `../tests/capacity/AGENTS.md`.
