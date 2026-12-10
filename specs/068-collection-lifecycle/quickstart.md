# Quickstart: Collection Lifecycle Implementation

This is the implementation and verification entry point for spec 068. Follow
the repository instructions in `AGENTS.md`, `specs/AGENTS.md`, and the scoped
API/controller/storage/testing instructions before changing those areas.

## Implementation sequence

1. Start from `specs/068-collection-lifecycle/spec.md` and
   [plan.md](plan.md). Keep user-visible lifecycle semantics fixed; leave
   physical membership storage unselected until the same-dataset comparison is
   recorded in [storage-evidence.md](contracts/storage-evidence.md).
2. Write focused failing tests for the changed boundary before implementation:
   GraphQL/frontmatter parity, admission timing, selector correctness, stable
   traversal, authorization, attachment/removal concurrency, and interruption
   recovery.
3. Define schema, datastore, event, status, cursor, and deletion contracts
   before handlers or controller consumers. Run the repository's GraphQL/API
   generation steps after schema changes; do not hand-edit generated files.
4. Reuse the existing resource-watch journal, generic list/watch runner,
   durable disk checkpoints, bounded projection/repair mechanisms, and shared
   authorization providers where their semantics fit.
5. Implement a bounded diagnostic controller/evaluation path, measure all four
   candidates under the same workload, record the selection, and only then
   implement production storage changes. Follow the Scylla migration rule for
   retained state and migration history.
6. Run focused module tests, then the full default `make pr-ready`. Production
   qualification is separate and must use attributable capacity/chaos evidence.

## Verification commands

- Discover canonical targets with `make help`; use the smallest existing
  focused Go/GraphQL checks for each change.
- Run `make pr-ready` for the complete default implementation/PR suite.
- Diagnostic/evidence run after the capacity profile exists:
  `make capacity TARGET=collection PROFILE=lifecycle MODE=diagnostic`
- Production qualification only against the declared owned deployment:
  `make capacity TARGET=collection PROFILE=lifecycle MODE=production`
  and the existing owned-target `make chaos` profiles with `CHAOS_CONFIRM=1`.
  Reduced-scale or injection-only output is not production certification.

Do not run chaos against an unowned target, do not overlap Git-service
replacements, and do not treat callback launch, queue depth, a passing command,
or a controller receipt alone as proof of admitted state, exact membership, or
recovery.
