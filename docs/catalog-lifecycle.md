# Catalog lifecycle

Products, ProductVariants and CategoryTaxonomy resources represent desired
catalog state. Git changes and supported GraphQL mutations pass through
admission; controllers reconcile derived status and complete foreground
deletion asynchronously. A deletion timestamp therefore means that deletion
has started, not that it has failed. For diagnosis and operator actions, see
the [catalog lifecycle runbook](runbooks/catalog-lifecycle.md).

## Products and variants

Product authoring through Git pushes and GraphQL create, update and delete
mutations uses the same committed-admission path. Accepted changes are
published to the Product Resource Watch stream; a no-op that leaves Product
state unchanged need not create a new event. GraphQL updates and deletion use
the Product's stored repository and source-path provenance; callers do not
choose an alternative path.

A ProductVariant with a blocking Product owner reference prevents the Product
from terminating. Remove or resolve blocking variants through their desired
state before deleting the Product; a change that deletes both together is
rejected.

A variant may be admitted before its Product exists. Until the parent is
available, `ProductResolved` is false; the controller resolves the variant
after the Product appears, without requiring another push. A non-empty SKU is
immutable and unique within its namespace. A SKU may be assigned once to a
variant that was admitted without one.

Variant deletion is foreground. The variant remains visible while deletion is
in progress, and retained dependents, foreign finalizers or unverified cleanup
can delay its removal. The controller owns the foreground-deletion finalizer;
removing it manually can bypass cleanup.

Parent-dependent conditions (`ProductResolved`, `OptionsAccepted` and `Ready`)
are not reported as true unless the API can verify that the bound Product is
current within the per-page work budget. If that check cannot be completed,
the API reports `Unknown` with reason `ParentResolutionUnverified`. A
terminating parent instead reports `False` with reason `ProductTerminating`.
This read-time protection does not rewrite stored status. Persisted conditions
converge asynchronously, so a watch event alone does not guarantee current
readiness.

## Category deletion

`deleteCategory` removes the CategoryTaxonomy manifest from Git in one commit,
sets its foreground finalizer and deletion timestamp, and returns
`TERMINATION_STARTED`. Repeating the request returns `ALREADY_TERMINATING`
without another commit.

Children with `blockOwnerDeletion=true` prevent deletion. Products do not block
it: the controller removes its managed Product owner reference and reports
`CategoryResolved=False` with reason `CategoryDeleted`, without changing the
Git-authored `spec.categoryRef`. After child resources drain and Product pages
are processed, the controller completes deletion through
`completeCategoryDeletion`, which requires the `categoryTaxonomy.purge`
permission.

Pre-receive validation checks category removal against the complete previous
and proposed resource trees. Removing a parent while leaving its children is
rejected; deleting or reparenting children in the same change is accepted.
Removal and identity checks also apply to modified files, including
multi-document files. Timeouts, transport failures and malformed trees reject
safely, while schema validation remains in effect.

## Related operational guidance

For ProductVariant condition diagnosis, stalled deletion, Scylla topology
prerequisites and rollout or rollback actions, see the
[catalog lifecycle runbook](runbooks/catalog-lifecycle.md). General API,
policy and schema upgrade guidance is in
[upgrade compatibility](runbooks/upgrades.md).
