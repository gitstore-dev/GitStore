# Controller authentication

GitStore controllers authenticate to the API with a cluster-scoped
ServiceAccount. Authentication, authorization and controller readiness are
related but separate: a valid credential does not by itself grant permissions
or prove that watches are progressing. For installation, diagnosis, rotation
and revocation actions, see the
[controller authentication runbook](runbooks/controller-auth.md).

## Credential flow

The API issues and verifies short-lived access tokens. A controller proves
possession of its own private key with a short-lived assertion to obtain and
renew a token. The API issuer key and controller enrollment/signing key are
different secrets: the issuer key belongs only to the API, and the controller
key belongs only to its controller. Keep both out of shared configuration and
mount each secret read-only into its owning service.

The API authentication chain must include the `serviceaccount` provider, which
handles both assertion exchange and access-token verification. The controller
is configured with the ServiceAccount name and API-assigned UID, assertion and
access-token audiences, and a `SecretRef` identifying its signing record.
Use the opaque `metadata.uid` returned by the API unchanged as the configured
UID; do not decode or reconstruct it. Enrollment persists it for the controller.
Raw UIDs are not accepted in assertions.
ServiceAccounts are cluster-scoped; do not configure a namespace. Static
controller API tokens are not supported.
The API-side settings are described in
[authentication configuration](configuration.md#authentication).

The controller creates a fresh 45-second proof-of-possession assertion and
exchanges it for an access token. It refreshes before token expiry; concurrent
requests share an exchange, and failed exchanges use jittered exponential
backoff capped at 30 seconds. Credential renewal is automatic.

## Signing record

`key_ref` identifies a whole signing record, not an individual field or
filesystem path. The record is an atomic JSON value containing the supported
format identifier and base64-encoded `privateKey` and `keyID` values. The
private key is one PKCS#8 Ed25519 or ECDSA P-256 PEM key, and `keyID` must
match a public key enrolled for the ServiceAccount. Raw PEM by itself is not a
valid record.

For the file provider, the effective `base_path` and logical `key_ref.name`
determine the record path. For the environment provider, the configured
variable contains the complete record; changing it requires replacing the
controller process. The effective deployment configuration, including
environment overrides, determines which source is active.

## Authorization and readiness

Enrollment registers identity material; it does not grant authorization. The
controller's ServiceAccount subject is
`system:serviceaccount:<name>`. Bind that subject to the controller role and
separately grant the `serviceAccount/token` issue permission restricted to the
ServiceAccount name.

Credential readiness indicates that the controller has a usable credential
source. It is not proof that the API's authorization policy is current or that
the controller can make progress. When credentials are ready but watches are
not progressing, diagnose API readiness and watch/replay state separately.

See the [controller authentication runbook](runbooks/controller-auth.md) for
bootstrap and enrollment commands, health checks, troubleshooting, policy
reload, key rotation and credential revocation.
