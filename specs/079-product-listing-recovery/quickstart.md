# Implementation Quickstart

## Affected Components

- `gitstore-api/internal/datastore/scylla`: new Product authority layout, Namespace UID/shard fencing, durable mutation intents, identity claims, Product queries, and CDC source.
- `gitstore-api/internal/datastore/memdb`: backend-neutral Product ordering and pagination contract parity.
- `gitstore-api/internal/app`: bounded, observable automatic intent recovery and readiness integration.
- `gitstore-controller-manager/internal/listwatch`: preserve cursor-before-list, bounded replay, and fail-closed relist behavior.
- `gitstore-api/internal/datastore/scylla/migrations`: the unversioned `gitstore` alpha schema baseline; incompatible migration history fails closed without rewriting existing data.
- `docs/`: document the `gitstore` default, automatic protocol activation, and the independent Product readiness gates.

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

## Activation and Safety

- The target alpha schema has one unversioned `gitstore` baseline. There are no supported `gitstore_v1`, `gitstore_v2`, or `gitstore_v3` generations or prior-alpha compatibility contract.
- Startup validates applied migration checksums, applies compatible pending migrations when enabled, validates the Product schema, and records the active protocol marker automatically.
- Activation preserves existing rows in place. The marker is not readiness proof; Product reads and mutations remain fail-closed until identity, coverage, and freshness proofs are established.
- Do not create a versioned keyspace, copy, purge, or rewrite Product data, or infer readiness from schema validation alone.

## Deferred Production Qualification

Capacity, soak, multi-replica deployed recovery, and chaos qualification are separate production gates. Reuse the `product/lifecycle` and retained 5,000,000-Product assets where suitable, but add the smallest `product/listing` scenario needed to measure sustained pagination and verify omissions, duplicates, and Namespace isolation. These gates do not replace `make pr-ready` and are not routine alpha PR requirements.
