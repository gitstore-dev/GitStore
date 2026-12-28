# Contract: Membership Evaluation and Traversal

- Membership is the selector match over admitted Products in the same
  namespace, including authorized Products across repositories. Empty selector
  yields zero. Product variants are not members.
- A single logical Collection controller owner evaluates asynchronously and
  publishes complete membership and `status.resolved.memberCount` for the same
  Collection UID/generation and Product observation boundary.
- Evaluation tolerates duplicate, reordered, replayed, and concurrent inputs;
  stale work cannot regress a newer completed result.
- An attempt that aborts before publication leaves rows above the published
  evaluation. They are never visible (readers pin published numbers) and are
  rolled back server-side by the next attempt's batches before it can publish;
  the controller reads only published members and runs no repair.
- Pending, lagging, failed, stale, and complete states are distinguishable.
  Until the first successful evaluation, resolved count is absent; partial
  results are never marked complete.
- Routine counts and pages do not execute live selector scans. The production
  access pattern is selected only after the comparison contract in
  [storage-evidence.md](storage-evidence.md).
- New traversals select the latest complete evaluation available at traversal
  start and explicitly expose freshness. After selector changes, an older
  evaluation may be served only as explicitly stale with its evaluated
  generation. Continuations pin one evaluation, stable `(bucket, Product UID)`
  ordering (the bucket is a fixed FNV-32a hash of the Product UID mod 256, so
  the order is stable and unrelated to creation time), and authorized scope.
  Pages contain at most 250 Products and walk forward or backward.
- A traversal is valid for at least 15 minutes from its start (exactly
  `CollectionTraversalMaxAge`, inside the 30 minute row retention) absent
  deletion, authorization change, or explicitly reported data unavailability.
  Each page's item cursors carry the original start time, so continuing never
  extends the traversal.
- Reads report `State`: `PENDING` (nothing published, no members served),
  `COMPLETE`, `STALE` (the selector changed since the published evaluation,
  served with its evaluated generation) or `FAILED` (`MembersResolved` false;
  the last published evaluation, if any, is served). `status.resolved.evaluation`
  is readable so a client can see which evaluation the count refers to.
- Cursors are explicit, scoped, resumable, and fail closed on invalidity,
  expiry, authorization changes, or unsafe data unavailability. No silent
  restart, evaluation switch, page-filtering, or inaccessible-member omission.
  A cursor binds namespace, Collection UID, evaluation, position, authorized
  scope and traversal start. Errors have stable codes: `INVALID_CURSOR`
  (malformed or another namespace), `CURSOR_EXPIRED`, `CURSOR_INVALIDATED`
  (Collection recreated or authorized scope changed).
