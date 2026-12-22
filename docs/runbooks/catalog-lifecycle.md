# Catalog Lifecycle Operations

Use this runbook when deletion or variant reconciliation stops progressing.
Deletion is asynchronous; a deletion timestamp alone is not an incident.
Never remove `gitstore.dev/foreground-deletion` finalizers by hand. For normal
behavior and setup, see the [catalog lifecycle guide](../catalog-lifecycle.md).

## Product deletion

If a Product cannot terminate, resolve or remove blocking ProductVariants
through their normal desired-state path and let reconciliation retry. The
controller performs a fresh indexed blocker check before completion.
Completion conflicts are normal at-least-once work: consume the newer watch
event and retry rather than forcing deletion.

## CategoryTaxonomy deletion

If termination stops progressing:

1. Query child categories and reparent or remove any blocking child.
2. Verify the controller is running and receiving watches.
3. Inspect controller errors and the Scylla `owner_reference_dependents`
   projection. Use [audit and repair](scylla-projection-repair.md) for stale
   projections that automatic recovery has not resolved.
4. For slow Product draining, retain bounded page sizes and allow continuation
   reconciles rather than enlarging request timeouts.

## ProductVariant lifecycle

Diagnose a variant that is not ready from its conditions:

| Reason | Meaning and action |
| --- | --- |
| `ParentResolutionUnverified` | The current parent could not be verified within the per-page budget. Read again or use a smaller page. |
| `ProductTerminating` | The parent is being deleted. The variant is retained and not ready; it is not deleted for you. |
| `ProductReplaced` | A different Product holds the referenced name. Re-resolution runs against it; no action is normally needed. |
| `OptionsNotAccepted` | Selections no longer match the Product's keyed options. Fix the variant or restore the option in Git. |
| `PricingNotCurrent` / `AdmissionNotCurrent` | Evidence is older than the stored resource. The controller re-evaluates it; investigate only if it does not clear. |

If variant deletion stalls, check for retained dependents, foreign finalizers
or unverified cleanup. The controller completes deletion using
`completeProductVariantDeletion` (`productVariant.purge`); status writes use
`updateProductVariantStatus` (`productVariant.status.write`).

Derived lookup recovery is automatic and bounded. Do not run projection repair
routinely; use [audit and repair](scylla-projection-repair.md) only for findings
automatic recovery has not resolved.

## ProductVariant schema prerequisite: RF-rack-valid Scylla topology

For topology and migration prerequisites, see the
[catalog lifecycle guide](../catalog-lifecycle.md#scylla-topology-prerequisite).

## Rollout and rollback

See the [rollout and rollback guide](../catalog-lifecycle.md#rollout-and-rollback)
and [upgrade compatibility](upgrades.md).

`WATCH_EXPIRED` triggers automatic relisting and a fresh checkpoint. For
`WATCH_UNAVAILABLE` or `MATERIALIZER_NOT_READY`, retain the cursor, back off
and restore materializer health. Do not use event-bus cursors as a
multi-replica fallback.
