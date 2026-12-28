# CI and release instructions

- Releases use Release Please in `workflows/release-please.yml`. Read
  `../docs/development/release-process.md` for versioning, alpha/beta/stable
  graduation and troubleshooting.
- PR titles must be Conventional Commits; `workflows/pr-title-lint.yml`
  enforces them because squash-merge titles drive Release Please.
- `workflows/cd.yml` publishes only the core API, controller manager and Git
  service. Put optional-service images in `workflows/cd-optional.yml`,
  following the OIDC bridge. An optional-service build must never block
  or gate the core release. Image publication is not application deployment,
  smoke validation or rollback; those remain operator procedures.
- Preserve shared-module standalone `GOWORK=off` checks and the full default
  `make pr-ready` suite. Capacity runs do not replace that suite.
- Ordinary PR CI covers correctness, build, lint and security. Do not add
  deployed capacity, soak, chaos or full rollout qualification to routine PR
  checks; select that work explicitly for production qualification.
- CI's API image matrix measures expanded image bytes for amd64/arm64 against
  an 80 MiB ceiling; retain exact byte counts in the job summary. The default
  `runtime` target is shell-less/non-root; the Alpine `debug` target is opt-in
  and is not published by CD.
- Core CI runs on PRs, merge groups and main pushes; use its manual dispatch
  for branches without a PR. Cancel superseded PR runs only, never main or
  merge-group validation. Keep required job names unchanged.
- Shared Go modules run sequentially in one cached job, retaining each module's
  pinned toolchain and `GOWORK=off`. Optional Rust coverage runs on main pushes;
  formatting, Clippy, builds, tests and security scans retain their event coverage.
- The integration jobs build the compose images through Buildx with a GitHub
  Actions layer cache (`cache_from`/`cache_to` in `compose.ci.yml`, scopes
  `ci-*`, `ignore-error=true` so a cache outage never fails the job). Keep the
  scopes separate from the CD image scopes.
- Slow integration steps carry their own `timeout-minutes` (stack build, deployed
  suite, tagged Scylla datastore contracts) so an overrun names the step instead
  of cancelling the whole job at its limit. Do not raise a deadline to absorb
  growth; shorten the work (share fixtures, drop avoidable waits) first.
