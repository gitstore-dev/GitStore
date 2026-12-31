# Rotate controller signing material

## Rotate the enrolled key

This procedure is for dynamically enrolled ServiceAccounts. Configuration-managed
local accounts require the explicit replacement procedure in the
[controller authentication runbook](controller-auth.md#rotate-or-revoke-credentials).

Resolve the active file from the deployed controller configuration:
`<controller.secret_providers.bootstrap.base_path>/<controller.serviceaccount.key_ref.name>.json`.
Use the effective deployed values, including environment overrides; neither
`/run/secrets` nor a sample `key_ref.name` is a safe assumption. The record
name is logical, not a path. If the provider type is `env`, there is no file
path to replace; update the configured complete-record variable through the
deployment's secret-injection mechanism and replace the controller processes.

For file mode, prepare a fresh key and complete signing record with a new key
ID. Keep the active record untouched. Set the following paths and identifiers
from the deployment: `CANDIDATE_KEY_PATH` outside the provider directory,
`ACTIVE_RECORD_PATH` from the configuration above, `STAGED_RECORD_PATH` to an
fresh, unused absolute path beside the active record in the same writable
provider mount, `NEW_KEY_ID`, and the controller's actual numeric UID/GID.
Both output paths must be unused so the command creates a new key rather than
preserving old material. Run as the controller service user and omit the
ownership flags if appropriate. This creates a mode-0600 candidate record with
the requested ownership; it does not replace the active record:

```bash
set -eu
api gitctl bootstrap controller \
  --private-key-path "$CANDIDATE_KEY_PATH" \
  --record-output-path "$STAGED_RECORD_PATH" \
  --key-id "$NEW_KEY_ID" \
  --owner-uid "$CONTROLLER_UID" \
  --owner-gid "$CONTROLLER_GID"
```

Inject administrator authentication into the enrollment process through the
deployment's protected environment mechanism, using either `BOOTSTRAP_TOKEN`
or both `GITSTORE_BOOTSTRAP_ADMIN_USERNAME` and
`GITSTORE_BOOTSTRAP_ADMIN_PASSWORD` (use one method; `BOOTSTRAP_TOKEN` takes
precedence if both are set). Do not pass credentials as flags or other process
arguments, print them, or copy them into command output. Enroll the candidate
public key against the existing cluster-scoped ServiceAccount using the same
new ID; this retains its UID:

```bash
set -eu
api gitctl enroll-serviceaccount \
  --api-url "$API_URL" \
  --name "$CONTROLLER_SERVICEACCOUNT_NAME" \
  --key-id "$NEW_KEY_ID" \
  --replace-existing-key \
  --private-key-path "$CANDIDATE_KEY_PATH"
```

Before replacing the active record, verify the staged record is readable by
every controller under its actual runtime identity and mount namespace, and
that its ownership and permissions preserve that access. A mode check or a
host-side readability test alone does not establish access for a containerized
or otherwise isolated controller. If staging, enrollment, or any access check
fails, stop; do not replace the active record.

GitStore does not provide a deployment-independent command to test access in
each controller's actual runtime context or atomically replace a deployed
record. Use only a deployment-specific mechanism that preserves controller
ownership/readability and performs the replacement atomically on the same
filesystem after all checks succeed. If the deployment cannot provide those
guarantees, stop and do not replace the record; do not use a generic
`install`/`test`/`mv` sequence or rewrite the active file in place. Keep
controller mounts read-only and preserve the configured checkpoint directory.

Observe every controller replica immediately after replacement:

```text
gitstore_controller_credential_exchange_total{result="success"}
gitstore_controller_credential_retry_max_seconds
```

Confirm successful exchanges increase on each replica and authenticated
reconciliation resumes. A successful
`gitstore_secret_resolution_total` read alone does not prove parsing or token
issuance. Require explicit `credentialReady:true` and resumed authenticated
work; HTTP 200 alone is insufficient. Process-local gauges reset on replacement,
so correlate them with process identity and do not compare counters across a
reset. Replace a process and verify fresh issuance there as well.

Retire the old public key only after every replica has renewed with the new
record and the assertion-lifetime/clock-skew overlap has elapsed. Do not fall
back to the old key or inject a static token to restore readiness.

## Verify the credential source

The controller requires a whole-record JSON value containing both the private
key and its enrolled ID:

```json
{
  "format": "serviceaccount-signing-key/v1",
  "values": {
    "privateKey": "<base64 of one PKCS#8 Ed25519 or ECDSA P-256 PEM key>",
    "keyID": "<base64 of the corresponding enrolled key ID>"
  }
}
```

`key_ref` identifies the record, not a path. For file mode, configure
`controller.secret_providers.bootstrap.base_path`; for environment mode, use
`type = "env"` and `env_variable` naming the variable that contains the complete
JSON record. Environment changes require process replacement. Do not mount
controller signing material into the API or Git service, put it in Git, or pass
real values through shared configuration, command arguments, screenshots, or
logs.

For file mode, the controller configuration identifies the cluster-scoped
ServiceAccount and the logical record name:

```toml
[controller.serviceaccount]
name = "gitstore-controller-manager"
uid = "<enrolled-service-account-uid>"
assertion_audience = "gitstore-api/serviceaccount-token"
access_token_audience = "gitstore-api"
key_ref = { kind = "SecretRef", name = "controller-signing-key" }

[controller.secret_providers.bootstrap]
type = "file"
base_path = "/run/secrets"
```

For file mode, the active record path is derived from the effective deployed
`base_path` and `key_ref.name`; the values in this example are illustrative,
not the deployed target. ServiceAccounts are cluster-scoped; do not configure
a namespace.

For a separately enrolled local account, the native-service setup is:

```bash
make secret TARGET=signing-key
make enroll-controller-serviceaccount
make controller CONTROLLER_SERVICEACCOUNT_UID=
```

Use the same `CONTROLLER_*` overrides across those commands. Generation
preserves matching material and refuses a differing existing record; it does
not rotate an active key. `make controller` only consumes the record and
enrolled UID. The default `make dev` account is configuration-managed and
must use the replacement procedure instead. These workflows use development
fixtures and are not deployed rotation procedures.

If resolution fails, a previously issued token remains usable only until
expiry; the controller then becomes unready. Restore the complete valid record
and verify fresh issuance and reconciliation on each affected replica. Missing,
malformed, oversized, unsupported, or incomplete records fail closed. A
wrong key/ID pair fails API assertion verification. Do not inject faults into
live credentials as a diagnostic.
