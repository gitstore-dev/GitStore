# Catalog Lifecycle Operations

Use this runbook when deletion or variant reconciliation stops progressing.
Deletion is asynchronous; a deletion timestamp alone is not an incident. Never
remove `gitstore.dev/foreground-deletion` finalizers by hand. For lifecycle
behavior, see the [catalog lifecycle guide](../catalog-lifecycle.md).

## Diagnose stalled deletion or readiness

Use the Admin GraphQL endpoint (for local Compose,
`http://localhost:4000/admin/graphql`) with credentials authorized to read the
affected namespace. In the Admin playground or a GraphQL client, replace the
example variables and run:

```graphql
query Lifecycle($namespace: String!, $product: String!, $variant: String!, $category: String!, $variantsAfter: String, $categoriesAfter: String) {
  product(by: {namespacePath: {namespace: $namespace, name: $product}}) {
    id
    metadata { name uid resourceVersion deletionTimestamp finalizers }
    status { conditions { type status reason message } }
  }
  productVariant(by: {namespacePath: {namespace: $namespace, name: $variant}}) {
    id
    metadata { name uid resourceVersion deletionTimestamp finalizers ownerReferences { kind name uid blockOwnerDeletion } }
    spec { productRef { name namespace } }
    status { conditions { type status reason message } }
  }
  category(by: {namespacePath: {namespace: $namespace, name: $category}}) {
    id
    metadata { name uid resourceVersion deletionTimestamp finalizers }
    status { conditions { type status reason message } }
  }
  productVariants(namespace: $namespace, first: 20, after: $variantsAfter) {
    edges { node { metadata { name ownerReferences { kind name uid blockOwnerDeletion } } spec { productRef { name namespace } } } }
    pageInfo { hasNextPage endCursor }
  }
  categories(namespace: $namespace, first: 20, after: $categoriesAfter) {
    edges { node { metadata { name ownerReferences { kind name uid blockOwnerDeletion } } spec { parentRef { name } } } }
    pageInfo { hasNextPage endCursor }
  }
}
```

```json
{"namespace":"gitstore-test","product":"example-product","variant":"example-variant","category":"example-category","variantsAfter":null,"categoriesAfter":null}
```

For each connection, follow its own `endCursor` while `hasNextPage` is true;
use `variantsAfter` and `categoriesAfter` independently. Compare
owner-reference UIDs and `blockOwnerDeletion`, not just names, to find blockers.
Point lookups for unrelated example names can return not-found errors; check
the error path and the affected resource. Authorization or operational errors
are not evidence of deletion.

If work remains stalled, check API readiness, controller health and logs. For
local Compose from the repository root, use the deployment's original
`DATASTORE`, `PROFILE` and other selectors on `make` commands when applicable,
and adjust host ports if customized:

```bash
make ps
curl -sS http://localhost:4000/ready | jq .
curl -sS http://localhost:5001/health | jq .
make logs SERVICE=controller-manager
```

Logs follow until Ctrl-C. Use the resource-specific actions below, then rerun
the query and health checks. Successful deletion is a not-found result for the
original resource after blockers drain; readiness recovery is the relevant
conditions returning `TRUE`. A deletion timestamp alone is expected while
foreground reconciliation proceeds.

## Product deletion

A ProductVariant with a blocking Product owner reference prevents termination.
After deletion starts, the Product controller makes a fresh indexed blocker
check before completing deletion. Resolve or remove blocking ProductVariants
through their normal desired-state path and let reconciliation retry. Use the
paginated variant query above to identify blockers. After removing them, verify
they are gone and retry the Product deletion if it was rejected; then query
the Product until final removal.

Completion conflicts are normal at-least-once work: consume the newer watch
event and retry, rather than forcing deletion.

## CategoryTaxonomy deletion

If termination stops progressing:

1. Use the paginated category query above to find blocking child owner
   references. Reparent or remove the children through their desired-state path.
2. Verify the controller is running and receiving watches. For watch failures,
   use [watch diagnostics](controller-watch-status.md#diagnostic-steps-watch-disconnects).
3. Inspect controller errors and the Scylla `owner_reference_dependents`
   projection. [Audit and repair](scylla-projection-repair.md) stale projections
   only when automatic recovery has not resolved them; never remove the
   finalizer manually.
4. For slow Product draining, retain bounded page sizes and allow continuation
   reconciles rather than enlarging request timeouts.

Repeat the category query to verify final removal. For affected Products,
inspect `CategoryResolved` with the Product query above; after decoupling it
reports `FALSE` with reason `CategoryDeleted`.

## Collection deletion

Removing a Collection starts foreground termination; the Collection controller
finishes removal automatically. If a Collection stays terminating:

1. Read its `Ready` condition. Reason `DeletionBlocked` means a resource still
   holds a blocking owner reference to it. Detach or delete that dependent; the
   controller retries within seconds and completes removal without further
   action.
2. Verify the controller is running. Final removal is retried on every
   reconcile, and repeating it is safe.
3. If other finalizers remain after `gitstore.dev/foreground-deletion` is
   gone, the Collection stays terminating until their owner removes them.

Products are never modified by Collection deletion. Never remove the finalizer
by hand.

## ProductVariant lifecycle

Diagnose a variant that is not ready from its conditions:

| Reason | Meaning and action |
| --- | --- |
| `ProductTerminating` | The parent Product is being deleted. The variant is retained and not ready; it is not deleted for you. |
| `ProductReplaced` | A different Product now holds the referenced name. Re-resolution runs against the new Product; no action is normally needed. |
| `OptionsNotAccepted` | The selections no longer match the Product's keyed options (for example a removed choice). Fix the variant or restore the option in Git. |
| `PricingNotCurrent` / `AdmissionNotCurrent` | Pricing or admission evidence is older than the stored resource. The controller re-evaluates it; investigate only if it does not clear. |

Use the variant query above to inspect the condition's status, reason and
message. After fixing the authored state or restoring controller health, repeat
the query until the relevant conditions converge.

Deleting a Product with variants is rejected while any variant blocks it. Delete
the variants first, wait for their final removal, then delete the Product.
A push that deletes both in one commit is rejected as a whole.

Variant deletion is foreground: `deleteProductVariant` leaves the variant
visible with a deletion timestamp, and the controller later calls
`completeProductVariantDeletion` (`productVariant.purge`). Status writes use
`updateProductVariantStatus` (`productVariant.status.write`). Retained
dependents, foreign finalizers or unverified cleanup prevent final removal;
never remove the finalizer by hand.

Recovery of derived lookup state is automatic and bounded. Do not run projection
repair routinely. Use [audit and repair](scylla-projection-repair.md) only for
findings that automatic recovery has not resolved.

## ProductVariant schema prerequisite: RF-rack-valid Scylla topology

The ProductVariant baseline migration creates materialized views.
On a tablet-enabled keyspace, ScyllaDB 2026.1 refuses views unless the keyspace
is RF-rack-valid (replication factor 1, or equal to the number of racks), and
the `rf_rack_valid_keyspaces` option does not lift that rule. Verify the
topology before activation: an RF=3 keyspace needs nodes in three racks.

- A cluster started without a rack setting runs `SimpleSnitch` with every node
  in `rack1`. Switch to the rack-aware snitch with a whole-cluster restart
  (`--rack=rack1`; a rolling switch is rejected), then add one node in each
  further rack, one at a time, and wait for each to reach `UN`.
- Do this before the first migration attempt. If view creation fails, correct
  the topology before retrying migration; do not edit the migration ledger.
- Once the views exist, Scylla restricts changing the replication factor,
  adding a node in a new rack and removing a node that would eliminate a
  rack. Keep three racks for the life of the keyspace.
- Data on a cluster that was single-rack before the change moves to the new
  racks through tablet rebalancing; finish that before taking a backup.

## Collection membership

Collection membership is evaluated and published by the controller-manager.
Recovery is automatic: interrupted evaluations are rolled back and redone,
drift is corrected on restart and on the periodic resync, and no audit or
repair command exists or is needed. Do not edit membership rows.

If `Collection.products` is `PENDING` or `STALE` for longer than a Product
edit takes to propagate:

1. Query the Collection's `metadata.generation`, `status.observedGeneration`,
   `status.membershipAttempt`, `status.resolved { evaluation memberCount }` and
   its `conditions`. `observedGeneration` behind `generation` means the new
   selector has not been evaluated yet.
2. Check controller health and logs (commands above). A running controller
   retries conflicts after 100 ms and other failures with backoff, and keeps
   serving the last published members meanwhile.
3. Watch `gitstore_collection_membership_rows_written_per_mutation` and
   `gitstore_collection_membership_rows_written_per_evaluation`. Evaluations
   write only the difference, in batches of at most 250 rows, so a sustained
   high value means the Collection's membership is genuinely changing, not that
   work is repeating.

Expected behaviour that is not an incident:

- `membershipAttempt` above `resolved.evaluation`: an evaluation is running or
  was abandoned; readers only see the published one.
- A cursor fails with `CURSOR_EXPIRED` after 15 minutes. Removed members stay
  readable for 30 minutes so a traversal pinned to an older evaluation can
  finish; the rows then expire by themselves.
- A deleted Product's row stays until its Collection is deleted and is never
  served.
- The controller holds a Collection's expected member set in memory, about
  100 bytes per member (roughly 500 MB at 5 million members, plus the same again
  for a very large difference). Size the controller-manager for the largest
  Collection, not the average one.
- A Product with more than 30 labels, or any Product change right after the
  controller starts, re-evaluates every Collection in its namespace. Results are
  unchanged; evaluation load is higher until the controller's label index is
  ready.
- A Product whose UID is not a UUID fails the evaluation of every Collection
  that would include it, with retries; correct the Product.

## Rollout and rollback

For Product durable watches:

1. Provision or validate the required Product CDC schema before enabling
   durable-watch readers.
2. Deploy APIs supporting Product journal events, then controllers supporting
   Product reconciliation and `completeProductDeletion`.
3. Keep incompatible mixed-version ingress denied until every API supports
   these contracts.
4. Verify a durable Product bookmark and controller Product checkpoint before
   resuming cursor-based traffic.

`WATCH_EXPIRED` triggers automatic relisting and a fresh checkpoint.
For `WATCH_UNAVAILABLE` or `MATERIALIZER_NOT_READY`, retain the cursor, back
off, and restore materializer health. Do not use event-bus cursors as a
multi-replica fallback.

Before replacing Product readers, stop consumers and let them drain. The durable
journal reader and CDC materializer are always on; there is no independent
disable flag. If journal service must stop, drain watch ingress and stop every
API replica. Retain CDC and journal state while issued cursors may still be
replayed; do not substitute an unreplayable watch implementation.

ProductVariant lifecycle is an initial-alpha feature with no supported earlier
released baseline. Activate the schema, API and controller changes together,
keep each controller's checkpoint storage, and fix forward rather than
downgrading. Do not assume upgrade, backfill or downgrade guarantees from a
prior release. The Git service stays singleton-only: stop the old process
before starting one replacement on retained storage.

Category deletion enforcement requires coordinated API/controller versions and
valid owner references; incompatible old/new deployments are unsupported.
Resetting incompatible **disposable development fixtures** is not a production
upgrade procedure. Do not automatically delete or reseed persistent data,
including retained capacity datasets, during rollout or rollback.

For lifecycle semantics, see the [catalog lifecycle guide](../catalog-lifecycle.md).
See [upgrade compatibility](upgrades.md) for policy, API and schema changes.
