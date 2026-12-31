# Planning Quickstart

**Status**: Proposed behavior and validation procedure. This quickstart is not evidence that the full discovery or `me` capability is implemented or supported. Discovery requires an Admin process; a proxy may expose only discovery while keeping Admin GraphQL private.

## Current Planning Context

```sh
git branch --show-current
SPECIFY_FEATURE=072-capabilities-discovery .specify/scripts/bash/check-prerequisites.sh --json --paths-only
```

Expected branch: `codex/072-capabilities-discovery`. The environment override compensates for older scripts requiring a bare numeric prefix; it does not rename the branch. `.specify/feature.json` points to this feature directory.

## Contributor PR and Session Plan

Before implementation, coordinate the five self-contained PRs below against the agreed feature baseline on `codex/072-capabilities-discovery`. Each delivers usable behavior, focused tests and relevant documentation, not a catalog-, configuration- or tests-only prerequisite. This is a plan, not a claim that the baseline is committed or any slice is implemented.

| PR | Boundary | Dependency |
| --- | --- | --- |
| A | Self identity and selector-only self-review, including provider support. | Independent |
| B | Public discovery baseline, including explicit external addresses and runtime-derived password/provider and endpoint-delivery capabilities. Discovery requires an Admin process; no Admin means no discovery. | Independent |
| C | Validated OIDC metadata and compatible credential bindings as a discovery extension. | B |
| D | Protected, bounded diagnostics under `deployment.diagnostics.read`. | Independent of A–C |
| E | Protected configuration under `deployment.configuration.read`, cross-slice integration and feature completion. | A–D |

Run A, B and D in parallel sub-sessions on separate branches and worktrees based on HEAD. If planning changes are uncommitted, those sessions can read the current checkout's planning files without copying them into their PRs. Before submission, the planning baseline must be committed and merged into each implementation PR's base or otherwise incorporated. Start C from B's available changes; start E after A–D are integrated. Dependent worktrees do not inherit uncommitted edits, so ensure their prerequisites are available in Git.

Coordinate overlapping Admin SDL, action catalog and generated files: integrate A first, then rebase or integrate D on the updated sources and regenerate outputs; this is coordination, not a functional dependency. Reconcile other overlaps in dependency order, promote only implemented schema fragments and never hand-merge generated output. A and B must not advertise self-review until the supporting implementation is present; D must not invent discovery observations before B/C exist.

Use the feature's [tasks.md](tasks.md) for detailed task ownership, dependencies and checks, keeping it aligned with these PR boundaries. Each PR runs focused checks and the full default `make pr-ready`; connected replica, rollout, load and fault qualification remains a separate gate before production claims, not a prerequisite for each implementation PR.

## After Implementation

1. Configure explicit external public URLs and disclosure through the existing `api.advertised.*` settings. Runtime-enabled providers, simple password login, endpoint roles/protocols and credential deliveries are inferred from active handlers/providers rather than duplicated as discovery settings. Honor `api.advertised.*.disclose`: private Admin URLs and dependent login references must not appear in public discovery. Verify the same behavior on every eligible API before activation; follow [operations](contracts/operations.md).
2. For an existing pre-registered client, configure only the client identifier and other registration-specific inputs that issuer metadata cannot reveal and that an implemented flow requires. Fresh provider metadata is a client reference, not proof that this registration supports an issuer-advertised grant. Never derive the interactive client ID from the verifier audience, and do not advertise unsupported flows or audiences.
3. Start a verified test-owned deployment including an Admin process through the existing Make/Compose workflow. For private Admin, keep its direct listener off public networks and configure the public proxy to allow only the discovery path and intended methods. Verify public discovery works, while public Admin GraphQL, other Admin paths and direct listener access fail. Keep new advertisements disabled during code rollout; enable only after every recipient supports them. Storefront remains absent while its handler is a placeholder.
4. Fetch the configured full discovery URI without credentials. A local explicitly permitted development profile could look like:

```sh
curl --include http://localhost:4000/.well-known/gitstore
```

Expect canonical public JSON and ETag, with undisclosed endpoint URLs and dependent login choices absent. Repeat using the returned validator with `If-None-Match`; unchanged valid content returns 304. Verify bootstrap-pending returns 503/no-store; after bootstrap, isolated datastore/AuthZ readiness failure does not invalidate a valid snapshot. Inject metadata expiry and verify the validator/flow state changes. Proxy-prefixed publication must return external addresses verbatim.

5. Use the [authenticated query example](contracts/authorization.md) with an existing ordinary user's private credential through the established client/token-file workflow. Verify a namespace create check, an existing-resource check and cross-namespace denial. Ordinary self-review must not need arbitrary-subject review grants; a non-supporting provider returns explicit unsupported.
6. Grant diagnostic/configuration read actions only to the intended operator role. Verify protected views distinguish missing configuration, forbidden access and provider degradation without raw secrets/policy. Existing error/admission extensions remain intact.

## Contributor Verification During Implementation

```sh
make generate TARGET=authz
make test
make lint
make pr-ready
```

Use the relevant existing test selectors and `make generate TARGET=all` where needed for schema changes; generated Admin schema sources must match SDL. Run `graphify update .` after code changes. These checks are implementation gates, not commands that establish the feature exists today.

Owned deployed acceptance extends the existing `make capacity TARGET=api PROFILE=endpoint-split MODE=...` family; it requires the ownership, complete URL/token-file settings, retained dataset and connected workload in the existing capacity README plus the future documented probe mode. Do not run a partially configured live test. See [operations](contracts/operations.md) for rates, payloads, topology, fault profiles and correctness/recovery gates. Planning creates no containers and changes no retained dataset.
