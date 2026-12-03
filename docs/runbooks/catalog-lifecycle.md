# Catalog Lifecycle Operations

Products and CategoryTaxonomy resources are Git-backed desired state.
Foreground deletion is completed asynchronously by controllers; a resource
remaining visible with a deletion timestamp is not, by itself, an incident.
Do not remove `gitstore.dev/foreground-deletion` finalizers by hand.

## Product deletion

Git push and GraphQL mutations use the same admission pipeline and emit Product
Resource Watch events. GraphQL updates and deletion use stored repository and
source-path provenance; do not supply an alternative path.

A ProductVariant with a blocking Product owner reference prevents termination.
After deletion starts, the Product controller makes a fresh indexed blocker
check before completing deletion. Resolve or remove blocking ProductVariants
through their normal desired-state path and let reconciliation retry.

Completion conflicts are normal at-least-once work: consume the newer watch
event and retry, rather than forcing deletion.

## CategoryTaxonomy deletion

`deleteCategory` removes the manifest from Git in one commit and sets the
foreground finalizer and deletion timestamp. It returns `TERMINATION_STARTED`;
repetition returns `ALREADY_TERMINATING` without another commit.

Children with `blockOwnerDeletion=true` reject deletion. Products do not block
it: the controller removes their managed owner reference and writes
`CategoryResolved=False` with reason `CategoryDeleted`, without changing the
Git-authored `spec.categoryRef`. Once children drain and Product pages finish,
the controller calls `completeCategoryDeletion`, requiring
`categoryTaxonomy.purge`.

If termination stops progressing:

1. Query child categories and reparent or remove any blocking child.
2. Verify the controller is running and receiving watches. Replica replacement
   retains optimistic resource versions and idempotent Product decoupling.
3. Inspect controller errors and the Scylla `owner_reference_dependents`
   projection. [Audit and repair](scylla-projection-repair.md) stale projections
   before retrying completion; never remove the finalizer manually.
4. For slow Product draining, retain bounded page sizes and allow continuation
   reconciles rather than enlarging request timeouts.

Pre-receive checks category removal against the complete old and proposed
trees. A parent-only removal rejects; atomically deleting or reparenting its
children is accepted. Modified files also undergo removal/identity checks,
including multi-document files. API timeout, transport failure, or malformed
resource trees reject safely; schema validation remains active.

## ProductVariant lifecycle

Variants are authored in Git or through the same admission pipeline as GraphQL
mutations. A variant may be admitted before its Product exists; it reports
`ProductResolved=False` until the Product appears, and the controller resolves
it without a new push.

Reads never show a stored `True` for a parent-dependent condition
(`ProductResolved`, `OptionsAccepted`, `Ready`) unless the API can prove the
bound Product is still current within a per-page budget. When it cannot, for
example on a slow datastore or a large page, the condition reads `Unknown` with
reason `ParentResolutionUnverified`; read again or use a smaller page. Only a
terminating parent reads `False` (`ProductTerminating`). Stored status is not
changed by this masking.

Diagnose a variant that is not ready from its conditions:

| Reason | Meaning and action |
| --- | --- |
| `ProductTerminating` | The parent Product is being deleted. The variant is retained and not ready; it is not deleted for you. |
| `ProductReplaced` | A different Product now holds the referenced name. Re-resolution runs against the new Product; no action is normally needed. |
| `OptionsNotAccepted` | The selections no longer match the Product's keyed options (for example a removed choice). Fix the variant or restore the option in Git. |
| `PricingNotCurrent` / `AdmissionNotCurrent` | Pricing or admission evidence is older than the stored resource. The controller re-evaluates it; investigate only if it does not clear. |

Reads withhold a positive parent resolution or readiness when current parent
evidence cannot be verified, and persisted conditions converge asynchronously.
A watch event is not a promise of current readiness.

An admitted non-empty SKU is immutable and unique within the namespace. It can
be assigned once to a variant admitted without one.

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

Migration `018_product_variant_lifecycle.cql` creates materialized views.
On a tablet-enabled keyspace, ScyllaDB 2026.1 refuses views unless the keyspace
is RF-rack-valid (replication factor 1, or equal to the number of racks), and
the `rf_rack_valid_keyspaces` option does not lift that rule. Verify the
topology before activation: an RF=3 keyspace needs nodes in three racks.

- A cluster started without a rack setting runs `SimpleSnitch` with every node
  in `rack1`. Switch to the rack-aware snitch with a whole-cluster restart
  (`--rack=rack1`; a rolling switch is rejected), then add one node in each
  further rack, one at a time, and wait for each to reach `UN`.
- Do this before the first migration attempt. A failed statement leaves its
  `gocqlx_migrate` row marked complete with fewer statements done, and the
  runner then refuses the migration as having an inconsistent history.
- Once the views exist, Scylla restricts changing the replication factor,
  adding a node in a new rack and removing a node that would eliminate a
  rack. Keep three racks for the life of the keyspace.
- Data on a cluster that was single-rack before the change moves to the new
  racks through tablet rebalancing; finish that before taking a backup.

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

See [upgrade compatibility](upgrades.md) for policy, API, and schema changes.
