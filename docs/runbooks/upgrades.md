# Upgrade Compatibility

Review release notes and the compatibility changes relevant to your starting
version before upgrading. These are planned-change procedures, not recurring
maintenance. `CHANGELOG.md` is generated from commit messages; the notes below
explain changes that require policy, client, or deployment action.

Retain persistent storage and a recovery path. Exactly one Git service may be
active; replace it without overlap. Do not assume that arbitrary old/new API
or controller combinations are compatible.

## Namespace-free Git manifests

Upgrade all API replicas before pushing manifests that omit the namespace.
Older APIs reject these files. The Git service and controllers do not need a
new wire format: admission resolves the owning repository namespace on the API.
Explicit matching namespaces work throughout the rollout.

Before rolling back to an API that requires explicit namespaces, add the owning
namespace to affected namespaced manifests and let admission converge while
the newer API is still serving. Otherwise validation, replay, and recovery of
those files can fail on the older version. This source change is required for
rollback even if resources were already admitted successfully.

## Category lifecycle rollout order

When upgrading from controllers without `completeCategoryDeletion`, deploy the
supporting API first. Grant `categoryTaxonomy.purge` to the controller role
before upgrading controllers, otherwise categories remain terminating. The
reference `config/policy.yaml` and `gitstore-api/policy.yaml.example` already
grant it.

Custom policies must also use `categoryTaxonomy.delete` instead of
`category.delete`, and grant `categoryTaxonomy.create` and
`categoryTaxonomy.update` where those mutations are used. See
[catalog lifecycle](catalog-lifecycle.md) for deletion and rollback safeguards.

## Client and authorization compatibility

- Category reads require namespace-scoped `categoryTaxonomy.list` for
  `categories` and `categoryTaxonomy.read` for `category(by:)`. Grant these to
  callers that read categories, including storefront, anonymous, and controller
  identities as appropriate. Reference policies already include them.
- `Category.path` and `Category.depth` are replaced by `status.resolved.path`
  and `status.resolved.depth`. They are `null` until first reconciliation and
  eventually consistent after an ancestor move.
- `DeleteCategoryPayload.deletedCategoryId` and `orphanedProductIds` are
  replaced by `{ category, outcome }`, with outcomes `TERMINATION_STARTED`
  and `ALREADY_TERMINATING`. Deletion removes the Git manifest.
- `createCategory`, `updateCategory`, and `completeCategoryDeletion` require
  `categoryTaxonomy.create`, `categoryTaxonomy.update`, and
  `categoryTaxonomy.purge`, respectively. `categories` accepts a `filter`.
- `UpdateCategoryStatusInput.completeDeletion` is removed; controllers use
  `completeCategoryDeletion`.
- Namespace mutation errors use the shared envelope: `NAMESPACE_*` codes
  become `ADMISSION_REJECTED`, `ALREADY_EXISTS`, `NOT_FOUND`, `CONFLICT`, or
  `FAILED_PRECONDITION`. Match `diagnostics[].reason` instead of `phase`,
  `reason`, or `reasons`; reason values are unchanged. See
  [Namespace admission](namespace-admission.md#migrating-from-the-earlier-codes).
- Status and `complete*Deletion` resource-version conflicts use code
  `CONFLICT` with diagnostic reason `RESOURCE_VERSION_CONFLICT`. The current
  version is in the message, not a `resourceVersion` extension. Controllers
  accept both error forms; that particular change permits either rollout
  order, but does not override other API-first requirements.
- Git pushes reject cross-namespace Category parent references and changes to
  `metadata.name` or `metadata.namespace` at the same file path.

## Monitoring compatibility

Update dashboards and alerts that match the old label sets:

- `gitstore_namespace_validation_rejections_total` uses `{code,reason}`,
  previously `{phase,reason}`.
- `gitstore_namespace_validation_duration_seconds` uses `{stage}`, previously
  `{phase}`; values are `STRUCTURAL` and `POLICY`.
- Additional signals are `gitstore_admission_rejections_total{kind,phase}`,
  `gitstore_category_ancestor_index_writes_total{result}`, and
  `gitstore_category_ancestor_index_repair_required_total`.

## Scylla schemas and projections

For Scylla deployments with automatic migration disabled, set
`SCYLLA_ACTIVE_KEYSPACE` to the deployment's active keyspace and run this from
the matching API image before starting the API:

```bash
/app/api gitctl migrate --hosts scylla:9042 --keyspace "$SCYLLA_ACTIVE_KEYSPACE" --timeout 5m
```

Replace the example host with the deployment value; create the keyspace first
and provide connection credentials through the supported
environment variables, not command arguments. Proceed only after the command
exits successfully. With automatic migration enabled (the default), migration
runs at API startup. In-memory deployments need no migration. Retain persistent
storage and validate compatibility with the deployed schema before mixing
versions; the [Product and Namespace schema baseline](../architecture/datastore-resource-storage.md#schema-compatibility)
does not support writers built for the earlier layout.
Product listing uses a single unversioned `gitstore` schema baseline; versioned
keyspace names do not identify supported prior releases. API startup validates
applied migration history, applies compatible pending migrations when enabled,
validates the Product schema, and records the active protocol marker
automatically. Activation keeps existing rows in place; the marker does not
prove Product readiness. Scylla's public Product listing path remains
hard-closed and returns a retryable not-ready result; successful migration or
marker creation does not enable listing. Product mutations have a separate
admission gate, so do not infer their availability from listing metadata or
activation. Keep writers that ignore the current protocol out of the
deployment, and use a fix-forward release if startup rejects incompatible
migration history or schema. Do not copy, reseed, purge, or recreate existing
data to bypass a readiness failure.

After migration, the API resumes bounded ServiceAccount authority scans.
Incomplete enrollments are reported as conflicts, while completed enrollments
are skipped without checking projections. Automatic repair is disabled; monitor
and investigate warnings as described in
[ServiceAccount enrollment maintenance](scylla-projection-repair.md#serviceaccount-listing-maintenance).
Do not reset or reseed authority to clear a conflict.

When upgrading from writers without the category subtree index, first wait
until all API replicas use the supporting version. From `gitstore-api/`, audit
and prepare a repair plan:

```bash
go run ./cmd/server gitctl scylla-projection-audit > projection-audit.json
go run ./cmd/server gitctl scylla-projection-repair --dry-run > projection-repair-plan.json
```

Review the audit and plan before approving any repair. If either reports
unrepairable findings, preserve both files and escalate for supported recovery;
do not apply the plan or manually change index rows. Missing category ancestor
rows and stale or dangling ancestor rows requiring insertion or deletion are
unrepairable by this tool.
On Scylla, `categories(filter: {descendantOf: ...})` and `Category.children`
remain unavailable even after a clean audit or repair.

If the reviewed plan has no unrepairable findings, approve the repair following
the [projection repair safeguards](scylla-projection-repair.md#category-ancestor-index).
The `--confirm` command creates a fresh plan when it runs; it does not apply the
saved dry-run output. Save its result and independently audit again:

```bash
go run ./cmd/server gitctl scylla-projection-repair --confirm > projection-repair-result.json
go run ./cmd/server gitctl scylla-projection-audit > projection-audit-after.json
```

Verify that the post-repair audit has zero findings. An audit without findings
does not require repair. Schema validation and projection repair do not
authorize resetting or reseeding persistent data.

### CategoryTaxonomy locator claims

For the release that separates CategoryTaxonomy identity claims from its
rebuildable name and UID locators, stop all API replicas before applying the
migration or starting the new version. Older API writers do not use the new
claims and must not run alongside it. Retain the Scylla keyspace and a verified
backup.

With automatic migration disabled, apply the migration from the matching API
image before starting the new replicas:

```bash
/app/api gitctl migrate --hosts scylla:9042 --keyspace "$SCYLLA_ACTIVE_KEYSPACE" --timeout 5m
```

With automatic migration enabled, start the matching new version only after all
old replicas have stopped. The new API performs bounded, resumable recovery
from authoritative CategoryTaxonomy rows. Name/UID reads and writes remain
fail-closed until the initial claim coverage completes. Wait for the
`CategoryTaxonomy locator maintenance sweep complete` log before considering
the activation complete. Do not manually edit or drop claim, locator, or
recovery tables.

If recovery reports an authoritative conflict or remains not ready, keep
Product reads and mutations closed while the conflict is investigated. Do not
roll back to a writer that ignores identity claims; use a fix-forward release.
