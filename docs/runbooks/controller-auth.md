# Runbook: Controller Authentication

Use this runbook for credential exchange or renewal failures, key compromise,
revocation or an accidentally deleted ServiceAccount. For installation and
enrollment, see [controller authentication](../controller-authentication.md).

## Safety rules

- Never copy an access token, signed assertion or private key into a ticket,
  command history, configuration file or log.
- The API issuer signing key and controller enrollment private key are
  different secrets. Mount each read-only into its owning service only.
- If a controller private key is suspected compromised, remove its `kid` or
  disable the ServiceAccount immediately.

## Enroll a controller identity

Follow the [enrollment guide](../controller-authentication.md#enroll-the-identity).

### Prepare API and controller hosts independently

Follow [host preparation](../controller-authentication.md#prepare-api-and-controller-hosts).

### Configure authorization and start the controller

Follow [authorization and startup](../controller-authentication.md#configure-authorization-and-start).

## Renewal, readiness, and backoff

### Policy reload diagnostics

Validate a replacement policy before installing it:

```sh
make check TARGET=config CONFIG_FILE=<config-path> POLICY_FILE=<candidate-policy-path>
```

Send SIGHUP to each intended API process to rebuild and atomically swap its
complete authentication/authorization provider set. Editing a mounted file or
signaling one replica does not update the others. The `auth providers reloaded
atomically` message confirms publication. Correlate `rbac-local policy reloaded`
and its candidate `policy_digest` with the registry success message: provider
construction precedes publication.

If `auth provider reload failed; previous configuration remains active`, fix
the candidate and retry; do not restart merely to discard the valid snapshot.
Malformed/v1 policy, legacy settings and ineffective local-user grants fail
validation. Compare exact allow/deny probes on each replica after success.
Decision logs include provider, request ID, action, canonical kind, outcome and
reason; rbac-local reasons identify the policy digest and matching
binding/role/rule or bounded denial category. Do not copy tokens, assertions,
private material or arbitrary resource attributes into diagnostics.

### Dynamic RBAC startup and readiness

Credential readiness and authorization readiness are separate. A controller
can have a valid token while the API lacks a complete, fresh policy snapshot.
Diagnose API readiness and durable watch progress before rotating healthy keys.
Do not treat retryable authorization unavailability as a policy denial or
recreate a ServiceAccount to recover missing policy state. Do not grant broader
static authority to work around unavailable authorization; see
[dynamic RBAC configuration](../configuration.md#dynamic-rbac-configuration).

Do not mix static and dynamic authorization providers during a live rollout or
restore a static file that omits admitted grants or revocations. Preserve Git
history, bootstrap receipts and controller checkpoints. Keep exactly one Git
process active; stop it before starting a replacement on retained storage.

### Token lifecycle

The controller renews tokens automatically, with jittered exponential backoff
after a failed exchange. If `GET /health` returns HTTP 503 with
`"credentialReady":false`:

1. Confirm the API is reachable at `controller.api_uri` and its authentication
   chain includes `serviceaccount-assertion` and `serviceaccount-jwt`.
2. Compare only non-secret identity metadata: name, UID, `kid` and both
   configured audiences. Confirm the `kid` remains enrolled and the
   ServiceAccount is enabled.
3. For a file resolver, verify the mounted directory, logical `SecretRef`,
   ownership and controller read permission. Without printing it, verify the
   complete atomic JSON signing record contains base64-encoded `privateKey`
   and `keyID` values, a supported PKCS#8 PEM key and the matching enrolled ID.
   Raw PEM alone is not accepted. For an environment resolver, verify the
   variable contains the complete record without displaying its value. See
   [signing-record format](secret-material-rotation.md#formats-and-canonical-configuration).
4. Verify `/health` returns HTTP 200 with `"credentialReady":true` after the
   issue is corrected. If ready but a watch still reconnects, diagnose
   [watch status](controller-watch-status.md) and
   [expired-cursor recovery](controller-recovery.md#expired-replay-cursor).
   Credential backoff and cursor expiry are separate failure modes.

## Controller public-key rotation and re-enrollment

Use overlapping enrolled keys to rotate a controller key without interrupting
work:

1. Generate and securely mount the replacement private key. Add its public
   key with a new `kid`, retaining the old `kid`.
2. Roll controller replicas one at a time with the replacement key, `kid`, and
   unchanged ServiceAccount UID. Verify each replica reports
   `"credentialReady":true` and resumes watches from its checkpoint.
3. Wait for the old access-token maximum lifetime and for all replicas to
   renew. Remove the old `kid` only after no replica uses it.
4. If the old private key is compromised, disable the account or remove that
   `kid` immediately. Expect affected controllers to become unready until they
   are rolled to another enrolled key.

API issuer signing-key rotation uses concatenated private PEM blocks in
`api.auth.serviceaccount.signing_key`; the first signs new tokens and all
supply verification keys. Install an old-then-new bundle on every API replica,
then a new-then-old bundle on every replica. Verify controller renewal and
reconnects. Remove the old block only after the maximum old-token lifetime
plus clock skew has elapsed since the last replica stopped signing with it.
Use secret provisioning and provider reload; never paste the bundle into shell
arguments or logs. Replacing an old-only bundle directly with a new-only bundle
invalidates still-live tokens.

## Replay, revocation, and multiple replicas

- Assertion `jti` values are consumed once in the shared datastore. All API
  replicas must use the same production datastore; do not use independent
  in-memory stores for a multi-replica deployment.
- Disabling or deleting a ServiceAccount prevents new exchanges and API
  authentication. Ensure every API replica receives the account-change
  invalidation and closes its local WebSocket connections. Verify each replica;
  expiry remains the hard fallback boundary.
- A token-expiry or revoked-socket reconnect resumes from the persisted
  `resourceVersion`. An expired replay window requires a relist and cache
  rebuild; do not manually advance a checkpoint.
- Keep identity/key state and replay storage compatible across the API fleet.
  A replica unable to enforce the current service-account contract must not
  receive controller watch traffic.

## Recover an accidentally deleted ServiceAccount

Deletion invalidates the old UID; recreating the same name does not restore it.

1. Keep the controller stopped or remove it from service while it is not ready.
2. Create a new ServiceAccount, enroll a new public key, and record its new
   UID. Do not reuse the deleted UID, old assertion or old access token.
3. Update the controller's key reference, `kid` and UID together; roll
   replicas one at a time and confirm readiness plus watch resume.
4. Remove the old private-key secret according to the deployment's incident
   process, then audit access and policy changes using non-secret metadata.

If recovery repeatedly returns to backoff, repeat the readiness diagnosis
above. Escalate suspected key disclosure or unexpected cross-replica assertion
acceptance as a security incident.
