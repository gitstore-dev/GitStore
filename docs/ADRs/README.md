# ADR Status Lifecycle

GitStore's architecture decision records use four statuses. The `**Status**`
line at the top of each ADR is the only field this convention governs — ADR
bodies are not rewritten when a status changes.

- **Proposed** — under discussion; not yet a binding decision. Code may or
  may not match a Proposed ADR; neither state is evidence either way.
- **Accepted (YYYY-MM-DD)** — decided; the codebase is expected to follow it.
  An ADR flips from Proposed to Accepted in the same PR that merges the first
  change implementing its decision — the same discipline specs use for their
  Status → Closed roll-up. A `/speckit.plan`/`/speckit.tasks` plan that
  implements an ADR's decision must include the Status flip as an explicit
  task.

  **Dating rule.** The acceptance date can never precede the ADR's own
  `**Date**` header — a decision cannot be accepted before it was written.
  Determine it as:
  1. The merge date of the first PR, merged **at or after** the ADR's own
     `**Date**`, that brings the ADR's decision into force on `main`. This is
     the normal case — most ADRs are written before the code that implements
     them.
  2. If the ADR instead merely **codifies behaviour that already shipped
     before the ADR was written** (no implementing PR exists at or after the
     ADR's `**Date**`, only earlier ones), use the date the ADR file itself
     was first merged (`git log --follow --diff-filter=A` on the ADR's own
     path under `docs/ADRs/`), not the earlier implementation PR's date.
  3. If neither date can be determined, use the date of the flip itself,
     called out as such in this index.
- **Superseded by ADR-NNNN** / **Deprecated** — replaced or retired. The file
  is kept; it is not deleted.
- **Amendment (...)** blocks — a dated amendment to an Accepted ADR keeps it
  Accepted. A known unimplemented follow-up noted in an amendment (for
  example "deferred to Phase 2") does not block acceptance as long as the
  ADR's core decision is in force; list such items in this index rather than
  editing the ADR body.

Accept an ADR only when its **core decision** — not every detail or Phase 2
item in it — is implemented and in force in the code on `main`. A superseding
ADR updates both the superseded ADR's status line and this index; see
`AGENTS.md` for the authoring rule.

## Contributor planning references

- [Feature specifications](../../specs/): contributor requirements, plans and
  acceptance tasks; completed historical tasks do not supersede current code.

## Index

| ADR | Title | Status | Notes / open items |
|-----|-------|--------|---------------------|
| [0001](0001-secretref-reference-contract.md) | SecretRef Reference Contract | Accepted (2026-10-04) | `shared/secretmaterial` implements the `SecretRef` shape and `SecretResolver` contract (#439). |
| [0002](0002-namespace-lifecycle.md) | Namespace Lifecycle | Accepted (2026-08-20) | Hybrid bootstrap + Git-backed model implemented (#361). |
| [0003](0003-repository-lifecycle.md) | Repository Lifecycle | Accepted (2026-09-16) | Hybrid bootstrap + Git-backed model and durable watch implemented (#394). |
| [0004](0004-product-lifecycle.md) | Product Lifecycle | Accepted (2026-09-18) | Git-backed admission, reference resolution and deletion guard implemented (#380). Amended 2026-11-30: keyed inline options. |
| [0005](0005-product-variant-lifecycle.md) | ProductVariant Lifecycle | Accepted (2026-06-26) | Variant-first contract, co-creation semantics and async `ProductResolved`/`OptionsAccepted` resolution shipped before the ADR was written (#251, 2026-06-10; #309, 2026-06-18) — dated to the ADR's own merge date per dating-rule case 2. Amended 2026-11-30: optional immutable SKU, keyed selections, deferred parent resolution and the terminating-parent decoupling contract (spec 067; activation in progress). |
| [0006](0006-category-taxonomy-lifecycle.md) | CategoryTaxonomy Lifecycle | Accepted (2026-10-09) | Open item: media `fileRef` resolution (GH#378). |
| [0007](0007-collection-lifecycle.md) | Collection Lifecycle | Proposed | The Git-backed resource contract and the `collection.products` label-selector query path exist (#247), but the ADR's core "controller-managed `memberCount`/`MembersResolved`" materialization is not in force: no `MembersResolved` condition exists anywhere in the codebase, no Collection reconciler exists in `gitstore-controller-manager`, and `status.resolved.memberCount` is deserialized on read but never written by anything. `collection.products` also re-evaluates the selector live on every page rather than the ADR's described first-page snapshot. |
| [0008](0008-file-lifecycle.md) | File Lifecycle | Proposed | The manifest/pointer resource contract exists (#372), but the ADR's Phase 1 deletion decision is not in force. A pushed File deletion hard-deletes the record with no reference check, finalizer or `Terminating` state, and there is no `deleteFile` mutation. Reference-checked deletion is spec 056 (draft #381); the ADR flips to Accepted in that PR. |
| [0009](0009-credential-secret-boundary.md) | Credential and Secret Material Boundary | Accepted (2026-10-04) | `CredentialsRef`, and the bootstrap/runtime resolver tier split, implemented alongside ADR 0001 (#439). |
| [0010](0010-authorization-model.md) | Authorization Model | Accepted (2026-10-11) | Spec 064 implementing change: finite canonical catalog, allow-only structured v1beta1 policy, provider-owned owner/transfer decisions, cluster ServiceAccounts and signed replay-protected RPCs; no compatibility shim. Date is the status-flip date under rule 3, prepared for the implementing PR (merge date not yet known). Section 16 records Git-backed RBAC/embedded OPA and validation-start semantics without changing that date. Functional replica, rolling-recovery, fault and provider-cutover correctness is validated; public startup is enabled, but sustained capacity and production qualification remain open under #451, and rbac-local remains dev/eval-only. Proposed §15 App/custom-kind catalog extension is not implemented. |
| [0011](0011-graphql-authorization-directive.md) | Declarative GraphQL Authorization via `@authorize` | Proposed | No `@authorize` directive exists in the Admin, common or Storefront schema source sets. |
| [0012](0012-admin-storefront-graphql-endpoints.md) | Separate Admin and Storefront GraphQL Endpoints | Accepted (2026-11-05) | Core schema/listener/CORS/client cutover merged in #531. Follow-up #535 passed sustained alpha boundary/fixture and zero-drop management/push acceptance across physical API/controller replacement. Publication readers/target binding, adversarial WebSocket pre-decode bounds and external client release coordination remain open; successful published reads and production capacity are not certified. |
| [0013](0013-markdown-body-intermediate-representation.md) | Markdown Body Contract and Intermediate Representation | Proposed | Future design; body remains an opaque string today. |
| [0014](0014-catalog-release-and-publication.md) | Catalog Release and Publication | Proposed | Future design; no `CatalogRelease`/`Publication` resources exist. Proposed custom-resource selection, pinned public serializers and search projection boundaries are aligned with ADR 0019. |
| [0015](0015-resource-lifecycle-hooks.md) | Resource Lifecycle Hooks | Proposed | Future design; no hook registry, `AdmissionReport`, or Function host exists. App composition, transition enforcement and evidence invalidation are proposed; no acceptance change. |
| [0016](0016-custom-resource-definitions.md) | Custom Resource Definitions | Proposed | Future design; no `CustomResourceDefinition` kind exists. Proposed generic discovery, kind-declared transitions and independent catalog capability fields replace the earlier releaseable shorthand. |
| [0017](0017-aggregate-fields-via-async-materialization.md) | Aggregate Fields via Async Controller Materialization | Accepted (2026-10-03) | Reference implementation (`CategoryTaxonomy.status.resolved.productCount`, #426) predates the ADR's own `**Date**` (2026-10-03) — the ADR codifies an already-shipped pattern, so it's dated to the ADR file's own merge date per dating-rule case 2. The rule is already enforced as a standing `AGENTS.md` development guideline. |
| [0018](0018-controller-ownership-concurrency-and-fencing.md) | Controller Ownership, Concurrency and Fencing | Proposed | The ADR's own Context section states it "does not implement those capabilities or controller fencing" today. RBAC's scoped UID/CAS/reference-claim coordination does not implement platform-wide controller leases or external side-effect fencing; implementing that core requires a separately scoped status-flip task. |
| [0019](0019-app-installation-and-platform-capabilities.md) | App Installation and Platform Capabilities | Proposed | Package/installation boundary, capability requests and grants, identity provisioning, revision activation and three end-to-end use cases. Documentation only; App, custom transitions and installed-kind catalog activation are not implemented. |
| [0020](0020-serviceaccount-oauth-client-assertions.md) | Reference-Issuer ServiceAccount Client Assertions | Proposed | #454 implements trusted workload mapping, credentialless UID-linked mirrors and directory-owned groups. Its reference-issuer client identity, assertion and token-hook core remains unimplemented; these prerequisites do not accept this decision. No API-owned OAuth endpoint is added. Complements ADR 0019's App installation model. |
