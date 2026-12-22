# Catalog lifecycle

Products, ProductVariants and CategoryTaxonomy resources are Git-backed desired
state. Git pushes and GraphQL mutations use the same admission pipeline and
emit Product Resource Watch events.
Controllers reconcile status and complete foreground deletion asynchronously.
See the [lifecycle runbook](runbooks/catalog-lifecycle.md) when deletion or
reconciliation stops progressing.

## Products and variants

GraphQL Product updates and deletion use stored repository and source-path
provenance; do not supply an alternative path. A blocking ProductVariant
prevents Product deletion. Delete blocking variants first and wait for their
final removal; a push deleting both in one commit is rejected as a whole.

A variant can be admitted before its Product exists. It reports
`ProductResolved=False` until the Product appears, then resolves without
another push. A non-empty SKU is immutable and unique within the namespace; it
can be assigned once to a variant admitted without one.

Variant deletion is foreground: `deleteProductVariant` leaves a deletion
timestamp visible until the controller completes deletion. Retained dependents,
foreign finalizers or unverified cleanup can prevent final removal. Do not
remove `gitstore.dev/foreground-deletion` finalizers by hand.

Parent-dependent conditions (`ProductResolved`, `OptionsAccepted`, `Ready`)
do not read as stored `True` unless the API can verify that the bound Product
is current within its per-page budget. Otherwise they read `Unknown` with
reason `ParentResolutionUnverified`, or `False` with reason
`ProductTerminating` for a terminating parent. This masking does not change
stored status. Persisted conditions converge asynchronously; a watch event is
not a promise of current readiness.

## Category deletion

`deleteCategory` removes the manifest from Git in one commit, sets the
foreground finalizer and deletion timestamp, and returns
`TERMINATION_STARTED`. Repetition returns `ALREADY_TERMINATING` without
another commit. Children with `blockOwnerDeletion=true` reject deletion.
Products do not block it: the controller removes their managed owner reference
and writes `CategoryResolved=False` with reason `CategoryDeleted`, without
changing the Git-authored `spec.categoryRef`. After children drain and Product
pages finish, the controller calls `completeCategoryDeletion`, requiring
`categoryTaxonomy.purge`.

Pre-receive checks category removal against complete old and proposed trees.
Removing a parent alone is rejected; atomically deleting or reparenting its
children is accepted. Modified files also undergo removal and identity checks,
including multi-document files. API timeout, transport failure or malformed
resource trees reject safely; schema validation remains active.

## Scylla topology prerequisite

Migration `018_product_variant_lifecycle.cql` creates materialized views.
On a tablet-enabled keyspace, ScyllaDB 2026.1 requires an RF-rack-valid
keyspace for views: replication factor 1, or equal to the number of racks.
The `rf_rack_valid_keyspaces` option does not lift that rule. An RF=3 keyspace
therefore needs nodes in three racks before activation.

A cluster started without a rack setting uses `SimpleSnitch` and places every
node in `rack1`. Switching to the rack-aware snitch requires a whole-cluster
restart (`--rack=rack1`); a rolling switch is rejected. Add one node in each
further rack, one at a time, waiting for each to reach `UN`. Complete tablet
rebalancing before taking a backup.

Verify topology before the first migration attempt: a failed statement leaves
its `gocqlx_migrate` row marked complete with fewer statements done, and the
runner refuses the inconsistent history. Once views exist, Scylla restricts
replication-factor changes, adding a node in a new rack and removing a node
that would eliminate a rack.

## Rollout and rollback

For the current alpha Product recovery change, do not overlap older and current
API binaries against the same Scylla keyspace. Stop all older API replicas
before starting the current ones, retain the keyspace, and do not downgrade
against modified data. Mixed-version recovery is unsupported.

For Product durable watches, provision or validate the Product CDC schema,
deploy APIs supporting Product journal events, then controllers supporting
Product reconciliation and `completeProductDeletion`. Deny incompatible
mixed-version ingress until every API supports these contracts. Verify a durable
Product bookmark and controller Product checkpoint before resuming cursor-based
traffic.

Before replacing Product readers, stop consumers and let them drain. The durable
journal reader and CDC materializer are always on; there is no independent
disable flag. To stop journal service, drain watch ingress and stop every API
replica. Retain CDC and journal state while issued cursors may still be replayed;
do not substitute an unreplayable watch implementation.

ProductVariant lifecycle is initial-alpha with no supported earlier released
baseline. Activate schema, API and controller changes together, keep controller
checkpoints, and fix forward rather than downgrading. Category deletion also
requires coordinated API/controller versions and valid owner references;
incompatible old/new deployments are unsupported. Do not automatically delete
or reseed persistent data. The Git service remains singleton-only: stop the old
process before starting a replacement on retained storage.

See [upgrade compatibility](runbooks/upgrades.md) for policy, API and schema
changes.
