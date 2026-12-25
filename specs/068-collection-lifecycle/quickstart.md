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

## Delivery slices

Deliver as separate PRs; merge each before starting work that depends on it.
Task IDs refer to [tasks.md](tasks.md). Every slice runs `make pr-ready` before
its PR is opened, and authorization checks stay in the slice that adds the
surface.

| PR | Tasks | Depends on | Focused checks (run from `gitstore-api/` unless noted) |
|---|---|---|---|
| A. Target type contract | T002, T004–T007 | spec PR | `go test ./internal/validate ./internal/catalog` |
| B. GraphQL read/create/update | T003, T008–T011 | A | `go generate ./...`, `go test ./internal/admin/...` |
| C1. Collection watch source | T012–T014 | B | `go test ./internal/datastore/memdb ./internal/datastore/scylla ./internal/admin/...` |
| C2. Product label observation | T015 | B | `go test ./internal/product/...` from `gitstore-controller-manager/` |
| D1. Status and count contract | T016, T019, T020 | B, C1 | `go test ./internal/datastore/... ./internal/admin/...` |
| D2. Collection reconciler | T017, T018, T021 | C2, D1 | `go test ./internal/collection/...` from `gitstore-controller-manager/` |
| E1. Capacity tooling | T022, T023 | D2 | `make capacity TARGET=collection PROFILE=lifecycle MODE=diagnostic` |
| E2. Evidence decision | T024, T025 | E1 | review of `storage-decision.md`; no production storage change before it |
| F1. Membership table and datastore | T026 | E2 | controller-owned versioned membership table (research.md) |
| F2. Controller-only membership write | T026a | F1 | bounded authorized mutation |
| F3. Controller membership maintenance | T026b | F2 | convergence and label-key fan-out |
| G1. Pinned page access and cursors | T027–T029 | F1 | `go test ./internal/datastore/... ./internal/admin/...` |
| G2. `Collection.products` connection | T030–T032 | G1 | `go test ./internal/admin/...` |
| H1. Attachment/removal fence | T036 | D2, F | `go test ./internal/datastore/...` |
| H2. Foreground deletion | T033–T035, T037 | H1 | `go test ./internal/admin/...` and `./internal/collection/...` from the controller module |
| I. Authorization closure | T038–T041 | G2, H2 | `go test ./internal/admin/...` |
| J. Docs, ADR 0007, readiness | T042–T044 | the PR that puts ADR 0007's decision in force | `make pr-ready` |
| Q. Qualification | T045–T051 | all implementation PRs | owned-deployment evidence only; not code |

T003 sits with B rather than A: its GraphQL contract test cannot pass until the
`CollectionTargetType` schema types exist.

### Constraints on every slice

- No new manual repair work. Do not add `gitctl scylla-projection-audit|repair`
  obligations, repair-dependent Scylla tables, or operator steps; derived state
  must converge automatically.
- Do not change the Collection locator tables (`collections_by_namespace`,
  `collections_by_name`, `collections_by_uid`); their reconciliation belongs to
  #683 under #605.
- H1 reuses the existing owner-reference structures and does not widen #689.
- F is scoped only after the E2 evidence decision.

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
