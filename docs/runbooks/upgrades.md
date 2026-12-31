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

- The first controller rollout that adopts typed opaque GraphQL IDs performs
  one bounded, staged relist for every disk-backed controller kind to refresh
  checkpoint projections and indexes. Keep the existing per-replica checkpoint
  volumes and API access available during the rollout; expect temporary list
  and reconciliation load. The relist is automatic, retains the prior snapshot
  until the replacement publishes, and does not require deleting checkpoints.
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
Both paths prepare Scylla's transaction state for catalog operations with short
request deadlines. Preparation automatically retries transient errors.
Wait for migration to finish successfully before routing writes to the API.
In-memory deployments need no migration step. Validate compatibility with the
deployed schema before mixing versions;
the [resource schema baseline](../architecture/datastore-resource-storage.md#schema-compatibility)
does not support writers built for the earlier layout.

The consolidated Scylla migration baseline is incompatible with the previous
baseline and its incremental history. Both automatic migration and read-only
schema validation reject that history; rolling across the rebaseline is not
supported. Preserve the old keyspace, its data and the compatible API image.
There is no automatic data transfer to the new baseline. A separate keyspace
is an option for a new deployment, not a repair activation requirement. For an
existing incompatible deployment, preserve its keyspace and compatible image
until a data-preserving upgrade approach is available. Do not edit the migration
ledger or reset the old keyspace to force startup. A nonempty keyspace without
recorded migration history is also rejected.

For the ServiceAccount enrollment-fencing upgrade, stop older API writers
before applying the migration or starting the new API. Existing live accounts
are retained. Do not mix older writers with the new version: older deletion
paths can release UID reservations that the new version keeps permanently.

### ProductVariant resource-keyed baseline

The ProductVariant envelope, CRUD/status/deletion and watch CDC source now use
`product_variants_by_key`, with a complete namespace/creation-timestamp/UID
partition key. Namespace, global and parent discovery use database-managed
views; claims and lifecycle/relation coordination are retained separately.
The baseline also creates non-expiring generic repair checkpoints.

Previous alpha histories containing the earlier `006_product_variant.cql` or
`001_infra.cql` are incompatible and are rejected without modifying their data.
Do not mix earlier writers with the resource-keyed version. A completed migration
or view build is not sufficient evidence to route traffic: normal API startup
automatically runs bounded repair and an independent private CDC consumer, with
no repair-enable configuration.

Scylla ProductVariant readiness and coverage-dependent reads require fresh
verified coverage and a live private feed: every CDC stream's saved cursor must
be less than 2 minutes old. A live-looking lease does not count. Until both
hold, affected API roles return HTTP 503 from `/ready`, and coverage-dependent
reads return `ErrProjectionNotReady`. After an API replica crashes, expect up to
a few minutes of not-ready while another replica takes over the feed and
catches up. This recovers automatically; no restart, configuration or manual
repair command is needed. Keep NTP synchronized on API and Scylla hosts.
Memdb providers and unrelated repair families are unaffected.
Scylla ProductVariant create, update, status and delete run as owned
Namespace catalog operations and recover automatically after a crash.
Migration `006_product_variant.cql` no longer creates the legacy
`product_variants_by_name`, `_by_sku` or `_by_product_ref` tables; name and SKU
uniqueness come from the owned claim tables. Retained pre-protocol data can
still report `UID_UNVERIFIED`, and ownerless namespace catalog reservations
from earlier builds are not recovered automatically; do not bypass them with
synthetic claims, checkpoint edits or storage resets. See
[automatic ProductVariant recovery](scylla-projection-repair.md#automatic-productvariant-recovery)
for diagnosis and limits. Retain a compatible image and storage; there is no
supported mixed-version rolling upgrade across this baseline.

### Category subtree recovery

When upgrading from writers without the category subtree index, wait until all
API replicas use the supporting version and automatic recovery establishes
coverage before routing filtered traffic. Routine manual audits or repair
commands are not required. If recovery remains not ready, use the
[projection recovery safeguards](scylla-projection-repair.md#category-ancestor-index)
for diagnosis. Schema validation, audits and repair do not authorize resetting
or reseeding persistent data.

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
