# Contract: Collection Foreground Deletion

1. An accepted delete removes the authored manifest and starts visible
   foreground termination with `gitstore.dev/foreground-deletion`.
2. Background/orphan deletion is unsupported. The GraphQL mutation returns
   termination-started/already-terminating state without waiting for permanent
   removal.
3. Termination rejects updates and new blocking-dependent attachment. In-flight
   attachment is drained or rejected before the final blocker check, or an
   equivalent shared fence protects both attachment and final removal.
4. A separate blocker read followed by unfenced removal is insufficient.
   Finalization uses a fresh authorized check, preserves unrelated finalizers,
   and removes Collection-owned derived state before final removal.
5. Cleanup is bounded, retryable, and safe under concurrent controllers. It
   does not delete or mutate Products. Stale work cannot resurrect the old UID
   or affect a new identity reusing the name.
6. Datastore surface: `OwnerReferenceFence.CloseOwner` closes the owner's
   fence and returns a fresh blocking-dependent check; a new blocking
   attachment to a closed owner fails with `ErrOwnerFenceClosed`. Updates and
   detachment of attached dependents are unfenced. `ReleaseOwnerFence` runs
   after final removal.
7. Implementation (H2): `deleteCollection` and controller-only
   `completeCollectionDeletion` (action `collection.purge`, granted to the
   controller and admin roles like `collection.membership.write`). Admission
   marks the Collection terminating through `MarkCollectionTerminating`
   (CAS on `resourceVersion`). The controller calls the completion mutation
   with the observed `{namespace, name, uid, resourceVersion}`; the API runs
   `CloseOwner`, returns the retryable `BLOCKING_DEPENDENTS_PRESENT` when a
   blocker remains, removes only the controller finalizer, then performs the
   final removal (membership rows included) and `ReleaseOwnerFence`. A
   blocked deletion is recorded as `Ready=False`, reason `DeletionBlocked`,
   and retried after a short bounded delay; conflicts retry after 100 ms. A
   missing Collection is a no-op replay and a UID/version mismatch (name
   reuse) never touches the new incarnation. With foreign finalizers present
   only the controller finalizer is removed and the fence stays closed.
8. Audit: no current writer emits a blocking ownerReference to a Collection.
   On Scylla a fenced attach rejected inside an update returns plain
   `ErrOwnerFenceClosed`, never indexes the dependent and is not a
   repair-required projection failure; memdb aborts the write atomically.
