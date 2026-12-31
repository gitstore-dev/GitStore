# Runbook: Controller Authentication

Use this runbook when a controller cannot obtain or renew its ServiceAccount
credential, after an identity or key change, or when revoking a controller
credential. For the credential flow and signing-record model, see the
[controller authentication guide](../controller-authentication.md).

## Safety and first check

- Never print or copy an access token, signed assertion, private key, or signing
  record into a ticket, command history, configuration file, or log.
- The API issuer key and controller enrollment key are different secrets. Mount
  each read-only into its owning service only.
- If a controller private key may be exposed, treat it as compromised: remove
  its enrolled `kid` when supported, or explicitly delete the ServiceAccount
  before investigating. Configuration-managed keys cannot be rotated through
  the API; first remove the declaration and reload as described below, then
  delete and replace the account with a new UID.

Check the controller from its host or container:

```sh
curl -sS -i http://localhost:5001/health
```

Use the deployed controller host and port if they differ from the defaults.
`HTTP 200` with `"credentialReady":true` confirms a usable credential.
`HTTP 503` with `"credentialReady":false` means none is available; continue
below. If the response is `HTTP 503` but credential readiness is true, the
credential is usable; investigate controller readiness and watch progress
instead. A healthy credential does not prove authorization is healthy.

## Diagnose a missing or expired credential

1. **Check API connectivity and authentication configuration.** Confirm the
   configured `controller.api_uri` is reachable and the API authentication
   chain includes `serviceaccount`.
   Compare the configured assertion and access-token audiences with the API
   settings. See [authentication configuration](../configuration.md#authentication).
2. **Check identity metadata without revealing secrets.** Compare the configured
   ServiceAccount name and UID, signing-record `keyID` (the enrolled `kid`),
   and audiences with the enabled account and enrolled public key. ServiceAccounts
   are cluster-scoped; do not configure a namespace.
3. **Check signing-record resolution and access.** Determine the active source
   from the effective controller configuration, including environment
   overrides. For a file provider, derive the path from its configured
   `base_path` and logical `key_ref.name`; do not assume a fixed filename.
   Check the resolved path as the controller service identity. For the shipped
   local Compose configuration:

   ```sh
   test -r /run/secrets/gitstore-controller-manager-signing-key.json
   ```

   Exit status 0 confirms only that the file is readable. Privately verify
   that it contains the complete record in the supported format and matches
   the enrolled key ID; do not display its contents. For an `env` provider,
   verify that the configured process environment contains the complete
   record without printing it. See the guide's
   [signing record description](../controller-authentication.md#signing-record)
   and [credential-source checks](secret-material-rotation.md#verify-the-credential-source).
4. **If credentials are ready but watches fail,** diagnose watch and replay
   progress using [controller watch status](controller-watch-status.md) and
   [expired-cursor recovery](controller-recovery.md#expired-replay-cursor).
   Credential renewal and cursor recovery are separate failure modes.

Do not copy tokens or manually retry exchanges as a recovery method.

## Bootstrap and enroll an identity

Run the offline preparation commands on the owning hosts. Each command handles
only that component's credential; neither requires a running API or the other
host's private key. Existing keys are preserved, not rotated.

On the API host, prepare its issuer key:

```sh
api gitctl bootstrap api \
  --private-key-path /var/lib/gitstore/api/issuer.pem \
  --owner-uid 65532 --owner-gid 65532
```

Success prints `Component credentials prepared; existing keys preserved.`
Start the API with `--serviceaccount-signing-key-file` pointing to this file.
The UID/GID above match the API image; use the native service's numeric identity
when appropriate. Ownership options are optional and require permission to
assign that owner. Newly created directories use mode 0700 and validated
credential files mode 0600. Existing directories are not changed and must
allow the service to traverse them. For API replicas, provision the same issuer
key through secret management before preparation; this command does not
distribute keys.

On each controller host, prepare its enrollment key and signing record:

```sh
api gitctl bootstrap controller \
  --private-key-path /var/lib/gitstore/controller/enrollment.pem \
  --record-output-path /var/lib/gitstore/controller/controller-manager.json \
  --key-id controller-key
```

Success prints the same preservation message. Run as the controller service
user or supply its numeric `--owner-uid` and `--owner-gid`. A missing key beside
an existing record, malformed material, symlink destination, or different key
ID fails without replacing credentials; recover the original material or use
the explicit rotation procedure below.

After the API is ready, enroll from the controller host. Inject administrator
authentication through the deployment's protected mechanism using
`BOOTSTRAP_TOKEN` or `GITSTORE_BOOTSTRAP_ADMIN_USERNAME` and
`GITSTORE_BOOTSTRAP_ADMIN_PASSWORD`. Do not put credentials in command-line
arguments:

```sh
api gitctl enroll-serviceaccount \
  --api-url https://management.example.com/admin/graphql \
  --name gitstore-controller-manager --key-id controller-key \
  --private-key-path /var/lib/gitstore/controller/enrollment.pem \
  --identity-output-path /var/lib/gitstore/controller/identity.toml \
  --identity-output-format toml
```

Success prints `ServiceAccount enrollment created.` The mode-0600 identity file
contains the API-assigned UID in a `[controller.serviceaccount]` TOML overlay.
Load it after the controller's base configuration using a second
`--config-file` argument. Configure the `SecretRef` name and provider directory
so they resolve the intended record path described above, and mount that record
read-only into the controller only. Then repeat the `/health` check above; require
`"credentialReady":true`. Keep administrator credentials out of the
controller's steady-state environment.

The controller identity must contain the opaque UID returned by the API.
Raw UIDs are rejected during token renewal.

Enrollment does not grant authorization. The controller's ServiceAccount
subject is `system:serviceaccount:<name>`; see the guide's
[authorization model](../controller-authentication.md#authorization-and-readiness).
Bind that subject to the controller role, and grant the separate
`serviceAccount/token` issue role restricted by `resourceNames: [<name>]`.
For policy changes, validate before installing:

```sh
make check TARGET=config CONFIG_FILE=/path/to/config.toml POLICY_FILE=/path/to/candidate-policy.yaml
```

After validation, send SIGHUP to each intended API process. Confirm
`auth providers reloaded atomically`; when using `rbac-local`, also confirm
`rbac-local policy reloaded` with the candidate `policy_digest`. Then test the
expected allow and deny decisions on each replica. A reload failure leaves the
previous configuration active; fix the candidate and retry rather than
restarting to discard the valid snapshot. Changing a file or receiving HTTP
200 alone does not verify the active policy.

## Rotate or revoke credentials

**Dynamically enrolled controller key:** keep the ServiceAccount UID unchanged. Enroll a replacement
public key under a distinct `kid` while retaining the old key. Roll controllers
one at a time with the new key and matching signing record; require
`"credentialReady":true` and resumed watches on every replica. Remove the old
`kid` only after all replicas have renewed and the old access-token lifetime
has elapsed. For suspected compromise, remove the `kid` or explicitly delete the account
immediately; affected controllers remain unready until rolled to a valid key.
For record replacement details, see [signing-material rotation](secret-material-rotation.md#rotate-the-enrolled-key).

**Configuration-managed local controller:** API key rotation does not apply.
Keep an independent administrator credential available and stop the affected
controller. Expect interrupted reconciliation until replacement is ready.

1. Remove the ServiceAccount entry from the active simple-users file, leaving
   the administrator entry intact. Send SIGHUP to every participating API
   process and confirm `auth providers reloaded atomically` on each, or restart
   each with persistent storage and confirm readiness. Do not delete the
   account until every participating process has loaded the removal. Removing
   the entry disables its authentication; editing the file alone does not. Do
   not restart a memdb API
   here: its in-memory data does not survive restart.
2. With the administrator credential, send this mutation to the admin GraphQL
   endpoint and verify it returns the old account's `id` without errors:

   ```graphql
   mutation {
     deleteServiceAccount(input: {metadata: {name: "gitstore-controller-manager"}}) {
       serviceAccount { id }
     }
   }
   ```

   Deletion is rejected while the entry is loaded. It retires the old UID; do
   not put that UID back into the file.
3. Generate a new private key, signing record and public PEM at unused paths;
   never reuse the old private key, especially after suspected compromise. Keep
   existing key material intact and handle it through the incident process.
   Generate the new material
   using `api gitctl bootstrap controller` with `--private-key-path`,
   `--record-output-path`, `--public-key-path`, and `--key-id`. Keep the record
   and private key controller-only. Add the ServiceAccount entry back with a
   fresh UUID in `id`, the new `kid`, and the path to the new public PEM.
   Reloading additions or changed keys is rejected: restart every participating
   API process to provision the replacement. Preserve the datastore; restarting
   memdb discards all in-memory data, so use persistent Scylla when it must survive.
4. Query the API for the replacement's opaque ID, and use that returned value
   (not the UUID from the file) as the controller ServiceAccount UID:

   ```graphql
   { actor(by: {serviceAccountName: "gitstore-controller-manager"}) {
       ... on ServiceAccount { id }
   } }
   ```

   Configure the controller with the matching new signing record and `kid`,
   start it, and verify `"credentialReady":true` and resumed watches. For native
   `make controller`, pass the returned ID as `CONTROLLER_SERVICEACCOUNT_UID`
   and use matching `CONTROLLER_SECRET_DIR` and `CONTROLLER_SECRET_NAME`.
   Do not use the separately enrolled-key rotation command on this account.

**API issuer key:** use the deployment's secret provisioning and provider
reload procedure. Install an old-then-new PEM bundle on every API replica first,
then a new-then-old bundle, verifying renewal and reconnects. The first PEM
signs new tokens; all blocks verify tokens. Remove the old block only after the
maximum old-token lifetime plus clock skew has elapsed since the last replica
stopped signing with it. Never paste the bundle into arguments or logs.
Replacing an old-only bundle directly with a new-only bundle invalidates
still-live tokens.

**Deleted ServiceAccount:** deletion invalidates its UID; recreating the same
name does not restore the old identity. Scylla retains UID reservations for
deletions made with the current API; memdb retains them only until restart,
and earlier deletions may have left no reservation. Always use a new UID.
Keep the controller stopped or out of
service while unready. Create and enroll a new account, update its new UID,
key reference, and `kid` together, then roll controllers one at a time and
verify readiness and watch resume. Retain or dispose of the old private-key
secret only under the deployment's incident process; never silently remove it.

For multiple API replicas, use the same production datastore so a replayed
assertion accepted by one replica is rejected by every other replica. Verify
revocation and account-change invalidation on every API replica; token expiry
is the hard fallback boundary. A replica that cannot enforce the current
ServiceAccount contract must not receive controller watch traffic.

If recovery returns to backoff, repeat the readiness checks rather than copying
tokens or recreating a healthy account. Escalate suspected key disclosure or
unexpected cross-replica assertion acceptance as a security incident.
