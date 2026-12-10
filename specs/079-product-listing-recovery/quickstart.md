# Implementation Quickstart

## Affected Components

- `gitstore-api/internal/datastore/scylla`: new Product authority layout, Namespace UID/shard fencing, durable mutation intents, identity claims, Product queries, and CDC source.
- `gitstore-api/internal/datastore/memdb`: backend-neutral Product ordering and pagination contract parity.
- `gitstore-api/internal/app`: bounded, observable automatic intent recovery and readiness integration.
- `gitstore-controller-manager/internal/listwatch`: preserve cursor-before-list, bounded replay, and fail-closed relist behavior.
- `gitstore-api/internal/datastore/scylla/migrations`: new active schema generation without rewriting the retained prior keyspace ledger.
- `docs/`: explain the supported fresh-store activation, retained prior store, fix-forward behavior, and exceptional recovery boundaries.

## Local Correctness Workflow

1. Add failing backend-neutral Product pagination and identity tests, then Scylla LWT/intent and failure-injection tests before implementation.
2. Run focused datastore contracts:

   ```sh
   make test TARGET=datastore
   ```

3. Run focused Go packages for the changed API datastore and controller list/watch paths:

   ```sh
   go test ./internal/datastore/... 
   go test ./internal/listwatch ./tests/contract
   ```

   Run commands from their respective Go module directories; use the repository's `make` targets when they expose the same selection.

4. Run tagged Scylla contracts against an isolated test-owned keyspace. Record the exact server image/build and configuration. Exercise multi-replica intent ownership, static-row LWT conditions, interrupted migration, duplicate/lost acknowledgements, CDC replay, and namespace deletion/recreation.
5. Run `make lint`, `git diff --check`, and the full default `make pr-ready` before PR readiness. Run `graphify update .` after source changes.

## Activation Safety

- Set the new active keyspace generation (`gitstore_v2` for the development default) and run the supported schema preparation/validation path.
- Do not drop volumes, rewrite the old migration ledger, copy old Product rows, or point new binaries at the prior keyspace.
- Exclude incompatible old binaries during initial unreleased-alpha activation.
- Keep the prior keyspace unchanged for offline export. Any failure after activation is fixed forward; downgrade is unsupported.
- Listing traffic becomes ready only after schema validation, Namespace UID fences, Product watch source readiness, and pending mutation recovery have explicit healthy state.

## Deferred Production Qualification

Capacity, soak, multi-replica deployed recovery, and chaos qualification are separate production gates. Reuse the `product/lifecycle` and retained 5,000,000-Product assets where suitable, but add the smallest `product/listing` scenario needed to measure sustained pagination and verify omissions, duplicates, and Namespace isolation. These gates do not replace `make pr-ready` and are not routine alpha PR requirements.
