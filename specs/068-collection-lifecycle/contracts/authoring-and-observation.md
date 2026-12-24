# Contract: Collection Authoring and Observation

The proposed GraphQL field and payload shape is in
[graphql.md](graphql.md); this file describes its cross-entry-point lifecycle
semantics.

## Git admission

- Git remains the canonical source of authored Collection state.
- Git hook acceptance confirms callback launch only. API admission can finish
  before or after the hook response; the response is not an admission receipt.
- Post-commit admission failures identify the committed revision and remain
  observable through the existing diagnostics/observation contract.
- Git and GraphQL routes share validation, ownership, and admission outcomes.

## GraphQL authoring

- Provide authorized create, update, and delete operations using the existing
  authoring conventions and provenance rules.
- Typed input, lookup/list output, and change observation must agree with the
  frontmatter contract, including `spec.targetRef` as a Product resource-type
  descriptor with only `apiVersion` and `kind`. It is not an individual object
  reference or manual membership entry; it may coexist with `selector`, and
  omission implies Product. Do not use `CatalogObjectReference`, whose
  required `name` denotes an individual object, or support the incorrect
  object-reference schema shape as a compatibility layer. Preserve the authored
  type declaration on GraphQL updates.
- Create uses the namespace's `gitstore-system` repository and conventional
  Collection path. Update/delete follow admitted provenance, including
  non-system repositories and moved paths. Mutation inputs do not select a
  repository or source path.
- A mutation returns only after its own revision is admitted. It reports its
  own admitted revision and current lifecycle state, not evaluation completion
  or another writer's result. Deletion returns termination state, not permanent
  removal.

## Durable observation

- Typed and generic Collection observation use the established durable
  resource-watch journal; no per-kind journal or process-local fan-out is added.
- Product input observation includes label changes and final deletion, advances
  only after work is durably scheduled, and resumes across controller/API
  replacement.
- Bootstrap is race-free; acknowledged effective transitions are ordered and
  resumable across replicas, with bookmarks and explicit expiry/unavailability
  outcomes. Status, finalizers, deletion timestamps, ownership, generation,
  admission revision, and freshness are consistent across read/observation
  surfaces. Status preserves fields owned by other resources.
