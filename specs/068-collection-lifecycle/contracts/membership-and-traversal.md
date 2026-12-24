# Contract: Membership Evaluation and Traversal

- Membership is the selector match over admitted Products in the same
  namespace, including authorized Products across repositories. Empty selector
  yields zero. Product variants are not members.
- A single logical Collection controller owner evaluates asynchronously and
  publishes complete membership and `status.resolved.memberCount` for the same
  Collection UID/generation and Product observation boundary.
- Evaluation tolerates duplicate, reordered, replayed, and concurrent inputs;
  stale work cannot regress a newer completed result.
- Pending, lagging, failed, stale, and complete states are distinguishable.
  Until the first successful evaluation, resolved count is absent; partial
  results are never marked complete.
- Routine counts and pages do not execute live selector scans. The production
  access pattern is selected only after the comparison contract in
  [storage-evidence.md](storage-evidence.md).
- New traversals select the latest complete evaluation available at traversal
  start and explicitly expose freshness. After selector changes, an older
  evaluation may be served only as explicitly stale with its evaluated
  generation. Continuations pin one evaluation, stable creation-time/identity
  ordering, and authorized scope. Pages contain at most 250 Products.
- Retained traversals remain valid for at least 15 minutes absent deletion,
  authorization change, or explicitly reported data unavailability.
- Cursors are explicit, scoped, resumable, and fail closed on invalidity,
  expiry, authorization changes, or unsafe data unavailability. No silent
  restart, evaluation switch, page-filtering, or inaccessible-member omission.
