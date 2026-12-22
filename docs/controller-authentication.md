# Controller authentication and enrollment

Controller authentication uses service accounts. Enrollment is an
installation-time administrative operation; controller startup and renewal do
not require an administrator-issued bearer token. For credential failures,
revocation or rotation, see the [controller authentication runbook](runbooks/controller-auth.md).

Never copy access tokens, signed assertions or private keys into tickets,
command history, configuration files or logs. The API issuer signing key and
controller enrollment private key are different secrets; mount each read-only
into its owning service only.

## Prepare API and controller hosts

The API executable provides offline preparation commands, also available as
`/app/api gitctl ...` in the regular API image. No running API is required.
On the API host, prepare its issuer key:

```sh
api gitctl bootstrap api \
  --private-key-path /var/lib/gitstore/api/issuer.pem \
  --owner-uid 65532 --owner-gid 65532
```

Start the API with `--serviceaccount-signing-key-file` pointing to that file.
The UID/GID match the API image; use the native service's numeric identity
when appropriate. Ownership options are optional and require permission to
assign that owner. Missing directories are created with mode 0700 and requested
ownership; existing directories are unchanged and must permit traversal.
Validated credential files are made mode 0600. Existing keys are reused, not
rotated. Provision the same issuer key to API replicas through secret
management; these commands do not distribute or synchronize keys.

On each controller host, prepare its enrollment key and atomic signing record:

```sh
api gitctl bootstrap controller \
  --private-key-path /var/lib/gitstore/controller/enrollment.pem \
  --record-output-path /var/lib/gitstore/controller/controller-manager.json \
  --key-id controller-key
```

Run as the controller service user, or supply `--owner-uid` and `--owner-gid`
for its identity. Valid existing records are retained. A missing private key
alongside an existing record, malformed material, symlink destinations or a
different key ID fails without replacing credentials. Recover the original
material or perform explicit rotation.

## Enroll the identity

Once the API is ready, enroll from the controller host using its remote Admin
endpoint. Inject administrative authentication securely through
`BOOTSTRAP_TOKEN` or `GITSTORE_BOOTSTRAP_ADMIN_USERNAME` and
`GITSTORE_BOOTSTRAP_ADMIN_PASSWORD`:

```sh
api gitctl enroll-serviceaccount \
  --api-url https://management.example.com/admin/graphql \
  --name gitstore-controller-manager --key-id controller-key \
  --private-key-path /var/lib/gitstore/controller/enrollment.pem \
  --identity-output-path /var/lib/gitstore/controller/identity.toml \
  --identity-output-format toml
```

The mode-0600 `[controller.serviceaccount]` TOML overlay contains the
API-assigned UID. Run enrollment as the controller service user or arrange
private read access, and load it after the base configuration with a second
`--config-file` argument. Serialize enrollment for each identity output file;
keep administrative credentials out of the controller's steady-state
environment. Enrollment does not need the API issuer key.

The default output format remains `env`. A saved UID mismatch is an error
unless `--replace-identity` is explicitly supplied; malformed files are still
refused. Development Compose uses this option because restarting memdb
recreates the ServiceAccount UID while retaining keys; this is not an
automatic production identity recovery policy.

Approved external tooling can instead provision Ed25519 (preferred) or ECDSA
P-256 PKCS#8 private keys and register public material through
`createServiceAccount` or `rotateServiceAccountKey`. Keep private keys out of
shared configuration.

## Configure authorization and start

1. In a v1beta1 policy, bind `{kind: ServiceAccount, name: <name>}` to the
   controller role and a separate `serviceAccount/token` issue role restricted
   by `resourceNames: [<name>]`. The subject is
   `system:serviceaccount:<name>`. Enrollment does not grant authorization.
2. Configure `controller.serviceaccount.name` and `.uid`, plus a complete
   `controller.serviceaccount.key_ref` (`kind = "SecretRef"`,
   `name = "<logical-secret-name>"`). Omit `key`: the resolver reads one atomic
   JSON signing record. With the `file` resolver, `controller-manager`
   resolves to `<base_path>/controller-manager.json` (default `/run/secrets`).
3. Mount the signing record read-only into controller-manager alone. Configure
   the API issuer independently with `--serviceaccount-signing-key-file` or
   `GITSTORE_API__AUTH__SERVICEACCOUNT__SIGNING_KEY`; no other service may
   receive that mount.
4. Roll out the controller and check `GET /health`: HTTP 200 with
   `"credentialReady":true` means its credential source is ready. The response
   contains no credential value or exchange error.

`controller.serviceaccount.key_ref` is required; static controller API tokens
are unsupported. ServiceAccounts are cluster-scoped and configured by name,
without a namespace. Old v1 policies and namespaced token subjects are rejected
without translation or a dual-format period.

The controller automatically exchanges a fresh 45-second proof-of-possession
assertion for a short-lived access token, renewing 30 seconds before expiry.
Concurrent requests share an exchange; failures use jittered exponential
backoff capped at 30 seconds.
