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

Schema migrations apply on API startup unless
`GITSTORE_API__DATASTORE__SCYLLA__AUTO_MIGRATE=false`; with automatic migration
disabled, run `/app/api gitctl migrate` in the matching API image first.
In-memory deployments need no migration step. Validate compatibility with the
deployed schema before mixing versions;
the [Product and Namespace schema baseline](../architecture/datastore-resource-storage.md#schema-compatibility)
does not support writers built for the earlier layout.

The consolidated Scylla migration baseline is incompatible with the previous
baseline and its incremental history. Both automatic migration and read-only
schema validation reject that history; rolling across the rebaseline is not
supported. Preserve the old keyspace, its data and the compatible API image.
There is no automatic data transfer to the new baseline. Use a separate
keyspace for new deployments, or only after establishing a data-preserving
restore approach for an existing deployment. Do not edit the migration ledger
or reset the old keyspace to force startup.

When upgrading from writers without the category subtree index, wait until all
API replicas use the supporting version, then audit projections. From
`gitstore-api/`:

```bash
go run ./cmd/server gitctl scylla-projection-audit > projection-audit.json
go run ./cmd/server gitctl scylla-projection-repair --dry-run > projection-repair-plan.json
```

Repair only reviewed findings, following the
[projection repair safeguards](scylla-projection-repair.md#category-ancestor-index):

```bash
go run ./cmd/server gitctl scylla-projection-repair --confirm
go run ./cmd/server gitctl scylla-projection-audit   # expect zero findings
```

An audit without findings does not require repair. Schema validation and
projection repair do not authorize resetting or reseeding persistent data.

### CategoryTaxonomy locator claims

Within a compatible migration history, the first release that separates
CategoryTaxonomy identity claims from its rebuildable name and UID locators
requires a coordinated API activation. This does not enable upgrading across
the incompatible rebaseline described above. Stop all API replicas before
applying the migration or starting the new version; older API writers do not
use the new claims and must not run alongside it. Retain the Scylla keyspace
and a verified backup.

Apply the migration with automatic migration enabled, or run
`/app/api gitctl migrate` from the matching API image before starting the new
replicas. The new API performs bounded, resumable recovery from authoritative
CategoryTaxonomy rows. Name/UID reads and writes remain fail-closed until the
initial claim coverage completes. Wait for the
`CategoryTaxonomy locator maintenance sweep complete` log before considering
the activation complete. Do not manually edit or drop claim, locator, or
recovery tables.

If recovery reports an authoritative conflict or remains not ready, keep the
new version active and resolve the conflicting authoritative identities before
letting maintenance resume. Do not roll back to a writer that ignores identity
claims; after activation, use a fix-forward release with the retained keyspace.
