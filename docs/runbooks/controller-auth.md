# Runbook: Controller Authentication

Use this runbook when a controller cannot obtain or renew its ServiceAccount
credential, after an identity or key change, or when revoking a controller
credential.

## Safety and first check

- Never print or copy an access token, signed assertion, private key, or signing
  record into a ticket, command history, configuration file, or log.
- The API issuer key and controller enrollment key are different secrets. Mount
  each read-only into its owning service only.
- If a controller private key may be exposed, treat it as compromised: remove
  its enrolled `kid` or disable the ServiceAccount before investigating.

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
   chain includes both `serviceaccount-assertion` and `serviceaccount-jwt`.
   Compare the configured assertion and access-token audiences with the API
   settings. See [service-account configuration](../configuration.md#service-account-authentication).
2. **Check identity metadata without revealing secrets.** Compare the configured
   ServiceAccount name and UID, signing-record `keyID` (the enrolled `kid`),
   and audiences with the enabled account and enrolled public key. ServiceAccounts
   are cluster-scoped; do not configure a namespace.
3. **Check the signing-record reference and access.** The controller requires a
   whole-record `SecretRef` (`kind = "SecretRef"` and a logical `name`; do not
   set `key`). With the file provider, derive the active record path from the
   effective controller configuration as `<base_path>/<key_ref.name>.json`.
   Do not assume a fixed filename. For the shipped local Compose configuration,
   `base_path = "/run/secrets"` and
   `key_ref.name = "gitstore-controller-manager-signing-key"`, so the path is
   `/run/secrets/gitstore-controller-manager-signing-key.json`. Check that
   configured path as the controller service identity; for this Compose example:

   ```sh
   test -r /run/secrets/gitstore-controller-manager-signing-key.json
   ```

   Exit status 0 confirms only that the file is readable. Verify the record
   privately, without displaying it: it must be a complete atomic JSON
   `serviceaccount-signing-key/v1` record containing base64-encoded `privateKey`
   and `keyID`, with one supported PKCS#8 Ed25519 or ECDSA P-256 PEM key and
   the matching enrolled ID. Raw PEM by itself is not accepted. For the `env`
   provider, verify that the explicitly configured variable contains the
   complete record in the controller process environment; do not print it.
   See [signing-record format](secret-material-rotation.md#verify-the-credential-source).
4. **If credentials are ready but watches fail,** diagnose watch and replay
   progress using [controller watch status](controller-watch-status.md) and
   [expired-cursor recovery](controller-recovery.md#expired-replay-cursor).
   Credential renewal and cursor recovery are separate failure modes.

The controller signs a fresh 45-second proof-of-possession assertion and
exchanges it for a short-lived access token. It refreshes before expiry and
backs off after failed exchanges, up to 30 seconds. Do not copy tokens or
manually retry exchanges as a recovery method.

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

Enrollment does not grant authorization. Bind the ServiceAccount subject
`system:serviceaccount:<name>` to the controller role, and grant the separate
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

**Controller key:** keep the ServiceAccount UID unchanged. Enroll a replacement
public key under a distinct `kid` while retaining the old key. Roll controllers
one at a time with the new key and matching signing record; require
`"credentialReady":true` and resumed watches on every replica. Remove the old
`kid` only after all replicas have renewed and the old access-token lifetime
has elapsed. For suspected compromise, remove the `kid` or disable the account
immediately; affected controllers remain unready until rolled to a valid key.
For record replacement details, see [signing-material rotation](secret-material-rotation.md#rotate-the-enrolled-key).

**API issuer key:** use the deployment's secret provisioning and provider
reload procedure. Install an old-then-new PEM bundle on every API replica first,
then a new-then-old bundle, verifying renewal and reconnects. The first PEM
signs new tokens; all blocks verify tokens. Remove the old block only after the
maximum old-token lifetime plus clock skew has elapsed since the last replica
stopped signing with it. Never paste the bundle into arguments or logs.
Replacing an old-only bundle directly with a new-only bundle invalidates
still-live tokens.

**Deleted ServiceAccount:** deletion invalidates its UID; recreating the same
name does not restore the old identity. Keep the controller stopped or out of
service while unready. Create and enroll a new account, update its new UID,
key reference, and `kid` together, then roll controllers one at a time and
verify readiness and watch resume. Remove the old private-key secret under the
deployment's incident process.

For multiple API replicas, use the same production datastore so a replayed
assertion accepted by one replica is rejected by every other replica. Verify
revocation and account-change invalidation on every API replica; token expiry
is the hard fallback boundary. A replica that cannot enforce the current
ServiceAccount contract must not receive controller watch traffic.

If recovery returns to backoff, repeat the readiness checks rather than copying
tokens or recreating a healthy account. Escalate suspected key disclosure or
unexpected cross-replica assertion acceptance as a security incident.
