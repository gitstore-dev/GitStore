# Configuration Reference

This reference lists the supported configuration knobs for each service.
Configuration files use TOML.

Treat credentials in development examples as local-only; never reuse them.
Keep deployment passwords, tokens, HMAC secrets, and private keys out of
committed shared configuration and inject them through deployment secrets or
environment variables. The API service-account signing key is API-only; do not
put it in a file shared with the Git service or controller-manager.

## Configuration sources

Defaults fill unspecified values. The API and controller-manager discover
`config.toml` in the working directory unless given `--config-file`; they accept
repeated paths as overlays, with later files winning. The Git service discovers
`gitstore.toml` or accepts one `--config-file`. For all three services,
`GITSTORE_` environment variables override file values. Each loads `.env` from
the working directory without replacing variables already set in the process.
The API's `--roles` and `--all` override `api.roles`; the Git service's
`--log-level` overrides `log.level`.

Nested environment names use `GITSTORE_` plus uppercase keys, separating
levels with `__`; for example, `api.datastore.scylla.hosts` becomes
`GITSTORE_API__DATASTORE__SCYLLA__HOSTS`. Quote duration and size strings in
TOML. Durations use one unit (`ms`, `s`, `m`, or `h`; for example `"10s"`);
size strings use IEC units (`B`, `KiB`, `MiB`, `GiB`, or `TiB`).

| Command-line option | Applies to | Description |
|---|---|---|
| `--config-file <path>` | All services | Select a configuration file; API and controller-manager accept repeated overlays |
| `--log-level <level>` | Git service | Override `log.level` |
| `--roles <list>` | API | Select runtime roles instead of `api.roles` |
| `--all` | API | Select all runtime roles; cannot be combined with `--roles` |

## GitStore API

Operators with `deployment.configuration.read` can inspect a bounded redacted
presence view through the Admin
[`deploymentConfiguration` query](api-reference.md#deploymentconfiguration).
It reports selected provider presence and discovery, advertised endpoint and
notification setup, not the underlying values. Discovery reflects the current
local publication configuration; advertised addresses and notification
settings reflect the process configuration. It is not a health check or proof
that a published feature is available.

### API listener and endpoint limits

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.roles` | `GITSTORE_API__ROLES` | string list | `["smart-http","catalog","admin"]` | Runtime roles |
| `api.graphql_layout` | `GITSTORE_API__GRAPHQL_LAYOUT` | string | `dedicated` | `dedicated` or `shared` GraphQL listener layout |
| `api.admin_port` | `GITSTORE_API__ADMIN_PORT` | integer | `4000` | Admin GraphQL listener |
| `api.storefront_port` | `GITSTORE_API__STOREFRONT_PORT` | integer | `4001` | Storefront listener |
| `api.git_port` | `GITSTORE_API__GIT_PORT` | integer | `9000` | Git Smart HTTP listener |
| `api.grpc_port` | `GITSTORE_API__GRPC_PORT` | integer | `6000` | Catalog gRPC listener |
| `api.git_service.uri` | `GITSTORE_API__GIT_SERVICE__URI` | string | `dns:///localhost:50051` | Git service gRPC address |
| `api.rate_limit.per_second` | `GITSTORE_API__RATE_LIMIT__PER_SECOND` | number | `500` | Admin listener sustained request rate |
| `api.rate_limit.burst` | `GITSTORE_API__RATE_LIMIT__BURST` | integer | `1000` | Admin listener burst |
| `api.storefront_rate_limit.per_second` | `GITSTORE_API__STOREFRONT_RATE_LIMIT__PER_SECOND` | number | `200` | Storefront listener sustained request rate |
| `api.storefront_rate_limit.burst` | `GITSTORE_API__STOREFRONT_RATE_LIMIT__BURST` | integer | `400` | Storefront listener burst |
| `api.trusted_proxies` | `GITSTORE_API__TRUSTED_PROXIES` | string list | `[]` | Trusted proxy addresses |

`api.admin` and `api.storefront` each support `bind_host`. Their CORS settings are `cors.allowed_origins`,
`cors.allow_credentials`, `cors.allowed_headers`, `cors.exposed_headers`, and
`cors.max_age`. Defaults are an empty origin list, `false`, the
`["Authorization","Content-Type"]` allowed-header list,
`["X-Request-Id"]` exposed-header list, and `10m`.
`api.admin` additionally supports `controller_subject`, the service-account
subject exempt from the Admin principal-cost budget.

Both endpoints have the following `limits` settings:

| Key suffix | Type | Default | Description |
|---|---|---:|---|
| `principal_per_second` | number | `1000` | Per-principal operation-cost rate |
| `principal_burst` | integer | `20000` | Per-principal operation-cost burst |
| `body_size` | IEC size string or integer | `1MiB` | Maximum request body size |
| `document_size` | IEC size string or integer | `64KiB` | Maximum GraphQL document size |
| `parser_tokens` | integer | `15000` | Maximum parser tokens |
| `depth` | integer | `15` | Maximum query depth |
| `aliases` | integer | `30` | Maximum aliases |
| `root_fields` | integer | `20` | Maximum root fields |
| `directives` | integer | `100` | Maximum directives |
| `fragment_visits` | integer | `1000` | Maximum fragment visits |
| `validation_errors` | integer | `50` | Maximum validation errors |
| `page_size` | integer | `250` | Maximum page size |
| `node_ids` | integer | `50` | Maximum node IDs |
| `complexity` | integer | `1000` | Maximum calculated operation complexity |
| `in_flight` | integer | Admin `128`; Storefront `32` | Maximum concurrent operations |
| `limiter_keys` | integer | `10000` | Maximum tracked limiter keys |
| `ws_connections` | integer | `1000` | Maximum WebSocket connections |
| `ws_operations` | integer | `20` | Maximum WebSocket operations per principal |
| `deadline` | duration | `10s` | Per-operation deadline |
| `idle_ttl` | duration | `10m` | Idle limiter-key lifetime |

Use the full key form `api.admin.limits.<suffix>` or
`api.storefront.limits.<suffix>`. The `in_flight`, `ws_connections`, and
`ws_operations` bounds are per API replica.

The `api.smart_http` and `api.catalog` role budgets each support
`bind_host` (empty by default), `in_flight` (`32`), and `deadline`
(`2m` for Smart HTTP, `30s` for Catalog).

Endpoint settings use the following keys:

| Key suffix | Type | Default | Description |
|---|---|---|---|
| `bind_host` | string | empty | Bind address; empty binds on all interfaces |
| `cors.allowed_origins` | string list | `[]` | Cross-origin browser allowlist |
| `cors.allow_credentials` | boolean | `false` | Allow browser credentials for allowed origins |
| `cors.allowed_headers` | string list | `["Authorization","Content-Type"]` | Allowed request headers |
| `cors.exposed_headers` | string list | `["X-Request-Id"]` | Response headers exposed to browsers |
| `cors.max_age` | duration | `10m` | CORS preflight cache duration |

Apply `bind_host` and CORS settings to `api.admin` or `api.storefront`.
Apply `controller_subject` only to `api.admin`; its default is
`system:serviceaccount:gitstore-controller-manager`.

Advertised client URIs are independent of listener addresses:

| Key | Environment variable | Type | Default |
|---|---|---|---|
| `api.advertised.admin.uri` | `GITSTORE_API__ADVERTISED__ADMIN__URI` | string | empty |
| `api.advertised.admin.disclose` | `GITSTORE_API__ADVERTISED__ADMIN__DISCLOSE` | boolean | `false` |
| `api.advertised.storefront.uri` | `GITSTORE_API__ADVERTISED__STOREFRONT__URI` | string | empty |
| `api.advertised.storefront.disclose` | `GITSTORE_API__ADVERTISED__STOREFRONT__DISCLOSE` | boolean | `false` |
| `api.advertised.git_http.uri` | `GITSTORE_API__ADVERTISED__GIT_HTTP__URI` | string | empty |
| `api.advertised.git_http.disclose` | `GITSTORE_API__ADVERTISED__GIT_HTTP__DISCLOSE` | boolean | `false` |

`disclose` controls whether the corresponding URI is exposed.

### Public discovery

The public discovery route is disabled by default. Configuration is tabular;
see [Local and production API authentication profiles](authentication-configuration.md)
for provider inventory and complete local/production examples.

Git endpoint templates append `/{namespace}/{repository}` to
`api.advertised.git_http.uri`, removing trailing slashes from the configured
base first. Existing encoded path prefixes are preserved.

| Key | Type | Default | Description |
|---|---|---:|---|
| `api.discovery.enabled` | boolean | `false` | Enable `/.well-known/gitstore` |
| `api.discovery.profile_id` | string | empty | Public profile identifier |
| `api.discovery.required_features` | string list | `[]` | Required locally supported feature identifiers |
| `api.discovery.allowed_origins` | URI list | `[]` | Browser origin allowlist; discovery does not allow credentials |
| `api.discovery.allow_local_http` | boolean | `false` | Permit HTTP/WS loopback URIs for local development |
| `api.discovery.max_age` | duration | `60s` | Whole-second duration from `1s` to `60s` |
| `api.discovery.rate_per_second` | number | `200` | Aggregate requests per second per process |
| `api.discovery.burst` | integer | `400` | Aggregate request burst per process |
| `api.discovery.max_concurrent` | integer | `128` | Concurrent discovery requests per process |
| `api.discovery.endpoints` | table list | `[]` | Endpoint roles, protocols and authentication bindings; public URIs derive from matching `api.advertised.*.uri` values |
| `api.discovery.providers` | table list | `[]` | Public provider descriptors: `simple` or `oidc` |
| `api.discovery.extensions` | table list | `[]` | Locally registered extension selections |
| `api.discovery.search` | table list | `[]` | Locally registered search selections |

OIDC providers require `approved_hosts`, client profiles and the configured
`api.authentication.oidc.issuer_uri`/audience. GitStore derives the OIDC
Discovery URI from that issuer; no separate metadata URI or expected-issuer
setting is needed. `approved_hosts` is an exact hostname allowlist for the
Discovery URI and every advertised OIDC endpoint, including JWKS. It is a
security boundary: GitStore rejects unlisted hosts, unsafe resolved addresses,
redirects and proxy inheritance. Add each legitimate endpoint host explicitly;
`allow_local_http` permits only loopback HTTP for development.

| Nested key | Type | Description |
|---|---|---|
| `providers[].id` / `providers[].display_name` | string | Stable public provider ID and display name |
| `providers[].kind` | string | `simple` or `oidc` |
| `providers[].login` | table | Optional existing login mutation descriptor; supported for `simple` only |
| `providers[].approved_hosts` | string list | Exact OIDC destination hosts; required for `oidc` |
| `providers[].profiles[]` | table list | One externally registered OIDC client per profile; `id` is the discovery binding ID and `client_id` is that provider's registered client ID |
| `profiles[].application_kind` | string | `native`, `browser` or `confidential` |
| `profiles[].bootstrap_method` | string | `pre_registered`; GitStore describes, but does not register or provision, the client |
| `profiles[].client_id` / `profiles[].scopes` | string / string list | Provider-registered client ID and requested scopes |
| `profiles[].token_endpoint_auth_method` | string | Per-registered-client OIDC method, using protocol values such as `none`, `client_secret_basic` or `private_key_jwt` |
| `profiles[].callbacks[]` | table list | Up to 16 callback URI restrictions for that client; `loopback` uses host/path/dynamic port, `https` uses `uri` |
| `profiles[].resource_target.parameter` | string | OAuth resource-indicator parameter; currently `resource` |
| `profiles[].resource_target.value` | URI | Resource identifier; must match the configured OIDC verifier audience |
| `profiles[].resource_target.grants` | string list | Grants allowed to request that resource, such as `authorization_code` or the device-code grant URI |
| `profiles[].flows` | string list | Configured client flows such as `authorization_code_pkce` and `device_authorization` |
| `endpoints[].authentication.credentials[].provider_id` | string | Provider ID referenced by this endpoint binding |
| `endpoints[].id` / `endpoints[].role` / `endpoints[].protocol` | string | Unique endpoint ID, role (`admin` or `git`) and supported protocol |
| `endpoints[].authentication.anonymous_access` | string | `operation_dependent` |
| `endpoints[].authentication.credentials[].scheme` | string | `basic` or `bearer` |
| `endpoints[].authentication.credentials[].deliveries` | string list | `authorization_header` or `connection_init_authorization`, according to protocol |
| `endpoints[].authentication.credentials[].client_profile_ids` | string list | OIDC client profiles allowed to use the endpoint credential binding |
| `endpoints[].authentication.credentials[].accepted_audiences` | string list | Public audience identifiers the endpoint accepts; the API still validates each token against its configured verifier |

GitStore-defined enum values, both in configuration and in the discovery JSON,
use lowercase `snake_case`. Standard OIDC and OAuth names and values, including
`jwks_uri`, `authorization_code`, `none`, `S256` and grant-type URNs, retain
their protocol spellings.
Provider metadata is public and contains no client secret or token; validated
callbacks are published for every supported client kind.

Add `admin.self-access-review@1` to `required_features` to publish the
`selfAccessReview` capability. Each serving API validates that its selected
authorization provider explicitly supports self-review; a replica that does
not meet the floor remains unready and must not receive discovery traffic.
Without that floor entry, self-review support is omitted from public discovery.
The advertised action/selector pairs come from the provider's capability
description rather than its name or policy contents.

For disclosure, reload and withdrawal behavior, see
[API runtime roles](api-runtime-roles.md#public-discovery).

### Datastore

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.datastore.provider` | `GITSTORE_API__DATASTORE__PROVIDER` | string | `simple` | `simple` (`memdb` implementation) or `scylla` |
| `api.datastore.scylla.hosts` | `GITSTORE_API__DATASTORE__SCYLLA__HOSTS` | string list | `localhost:9042` | Scylla contact points; each can specify its own port |
| `api.datastore.scylla.keyspace` | `GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE` | string | `gitstore` | Scylla keyspace |
| `api.datastore.scylla.username` | `GITSTORE_API__DATASTORE__SCYLLA__USERNAME` | string | empty | Scylla username |
| `api.datastore.scylla.password` | `GITSTORE_API__DATASTORE__SCYLLA__PASSWORD` | string | empty | Scylla password |
| `api.datastore.scylla.tls` | `GITSTORE_API__DATASTORE__SCYLLA__TLS` | boolean | `false` | Enable TLS |
| `api.datastore.scylla.disable_shard_aware_port` | `GITSTORE_API__DATASTORE__SCYLLA__DISABLE_SHARD_AWARE_PORT` | boolean | `false` | Disable shard-aware port discovery |
| `api.datastore.scylla.auto_migrate` | `GITSTORE_API__DATASTORE__SCYLLA__AUTO_MIGRATE` | boolean | `true` | Apply schema migrations at startup |
| `api.datastore.scylla.address_translations` | `GITSTORE_API__DATASTORE__SCYLLA__ADDRESS_TRANSLATIONS` | string list | empty | Map discovered `advertised-IP=reachable-IP:port` endpoints |

Contact points bootstrap Scylla discovery. Use address translations when a
node advertises an address or CQL port the API cannot reach, for example with
a Docker-published port. Map each affected node separately:

```toml
[api.datastore.scylla]
hosts = ["127.0.0.1:19042", "127.0.0.1:29042"]
address_translations = ["172.20.0.2=127.0.0.1:19042", "172.20.0.3=127.0.0.1:29042"]
disable_shard_aware_port = true
```

Use brackets around IPv6 destinations, such as `[::1]:19042`. Disable
shard-aware ports if they are not exposed to the client. With TLS enabled,
the server certificate's IP subject alternative name (SAN) must match the
translated IP that the driver dials, not the address the node advertises.
For `gitctl migrate`
and `gitctl scylla-projection-audit` or `scylla-projection-repair`, use the
same settings via environment variables or `--hosts`, `--address-translations`
and `--disable-shard-aware-port`.

### Authentication

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.authentication.provider.chain` | `GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN` | string list | `["simple","anonymous"]` | Ordered authentication providers |

Supported chain entries are:

- `simple`, for local users
- `oidc`, for OIDC JWT verification
- `serviceaccount`, for both service-account JWT and assertion flows
- `anonymous`, which must be last

No compatibility aliases are supported.

`api.authentication.serviceaccount.signing_key` is an API-only private key;
provide it through a secret mount or environment injection, not shared
configuration.

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.authentication.simple.users_file` | `GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE` | string | `users.yaml` | Static-user file |
| `api.authentication.simple.jwt.secret` | `GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET` | string | empty | Static-user JWT signing secret; required when `simple` is chained |
| `api.authentication.simple.jwt.ttl` | `GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__TTL` | duration | `24h` | Session token validity |
| `api.authentication.simple.jwt.issuer` | `GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__ISSUER` | string | `gitstore` | Session token issuer |
| `api.authentication.simple.jwt.refresh_grace` | `GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE` | duration | `60s` | Refresh window |
| `api.authentication.oidc.issuer_uri` | `GITSTORE_API__AUTHENTICATION__OIDC__ISSUER_URI` | string | empty | OIDC issuer |
| `api.authentication.oidc.client_id` | `GITSTORE_API__AUTHENTICATION__OIDC__CLIENT_ID` | string | empty | OIDC client ID |
| `api.authentication.oidc.audience` | `GITSTORE_API__AUTHENTICATION__OIDC__AUDIENCE` | string | empty | Required JWT audience |
| `api.authentication.oidc.clock_skew` | `GITSTORE_API__AUTHENTICATION__OIDC__CLOCK_SKEW` | duration | `2m` | Allowed JWT clock skew |
| `api.authentication.oidc.username_claim` | `GITSTORE_API__AUTHENTICATION__OIDC__USERNAME_CLAIM` | string | `sub` | Principal subject claim |
| `api.authentication.serviceaccount.issuer` | `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__ISSUER` | string | `gitstore` | Service-account access-token issuer |
| `api.authentication.serviceaccount.audience` | `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__AUDIENCE` | string | `gitstore-api` | Access-token audience |
| `api.authentication.serviceaccount.assertion_audience` | `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__ASSERTION_AUDIENCE` | string | `gitstore-api/serviceaccount-token` | Assertion audience |
| `api.authentication.serviceaccount.signing_key` | `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY` | string | empty | PEM signing key; required when `serviceaccount` is chained |
| `api.authentication.serviceaccount.default_ttl` | `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__DEFAULT_TTL` | duration | `10m` | Default access-token lifetime |
| `api.authentication.serviceaccount.max_ttl` | `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__MAX_TTL` | duration | `1h` | Maximum access-token lifetime |
| `api.authentication.serviceaccount.clock_skew` | `GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__CLOCK_SKEW` | duration | `2m` | Allowed JWT clock skew |

### Authorization and user directory

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.authorization.provider` | `GITSTORE_API__AUTHORIZATION__PROVIDER` | string | `simple` | `simple` (`rbac-local`) or `opa` |
| `api.authorization.simple.policy_file` | `GITSTORE_API__AUTHORIZATION__SIMPLE__POLICY_FILE` | string | `policy.yaml` | Local RBAC policy file |
| `api.userdir.provider` | `GITSTORE_API__USERDIR__PROVIDER` | string | `simple` | `simple` (static-user directory; default) or `kratos` |
| `api.userdir.kratos.admin_uri` | `GITSTORE_API__USERDIR__KRATOS__ADMIN_URI` | string | empty | Kratos Admin endpoint |
| `api.userdir.kratos.admin_token` | `GITSTORE_API__USERDIR__KRATOS__ADMIN_TOKEN` | string | empty | Optional Kratos Admin credential |
| `api.userdir.kratos.webhook_uri` | `GITSTORE_API__USERDIR__KRATOS__WEBHOOK_URI` | string | empty | Optional webhook listener |
| `api.userdir.kratos.max_response_size` | `GITSTORE_API__USERDIR__KRATOS__MAX_RESPONSE_SIZE` | IEC size string | `1MiB` | Directory response and webhook body limit |
| `api.userdir.kratos.timeout` | `GITSTORE_API__USERDIR__KRATOS__TIMEOUT` | duration | `2s` | Directory request deadline |
| `api.userdir.kratos.max_concurrent` | `GITSTORE_API__USERDIR__KRATOS__MAX_CONCURRENT` | integer | `16` | Maximum concurrent directory operations |
| `api.userdir.kratos.cache_entries` | `GITSTORE_API__USERDIR__KRATOS__CACHE_ENTRIES` | integer | `4096` | Maximum cached directory entries |
| `api.userdir.kratos.cache_ttl` | `GITSTORE_API__USERDIR__KRATOS__CACHE_TTL` | duration | `5m` | Directory cache lifetime |
| `api.userdir.kratos.mappings` | `GITSTORE_API__USERDIR__KRATOS__MAPPINGS` | table list | `[]` | Authentication-provider subject mappings |
| `api.userdir.kratos.customer_groups` | `GITSTORE_API__USERDIR__KRATOS__CUSTOMER_GROUPS` | string list | `[]` | Groups assigned to directory customers |

Each `mappings` entry has `provider`, `issuer`, `mode`, and `prefix` fields.

OPA settings apply only when `api.authorization.provider = "opa"`:

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.authorization.opa.initial_admin_subject` | `GITSTORE_API__AUTHORIZATION__OPA__INITIAL_ADMIN_SUBJECT` | string | empty | First OPA administrator subject |
| `api.authorization.opa.evidence_directory` | `GITSTORE_API__AUTHORIZATION__OPA__EVIDENCE_DIRECTORY` | string | empty | Existing private capture directory |
| `api.authorization.opa.writes_enabled` | `GITSTORE_API__AUTHORIZATION__OPA__WRITES_ENABLED` | boolean | `false` (`true` when `api.authorization.provider = "opa"`) | Enable dynamic RBAC writes and access reviews |
| `api.authorization.opa.max_staleness` | `GITSTORE_API__AUTHORIZATION__OPA__MAX_STALENESS` | duration | `5s` | Maximum authorization snapshot staleness |
| `api.authorization.opa.validation_timeout` | `GITSTORE_API__AUTHORIZATION__OPA__VALIDATION_TIMEOUT` | duration | `30s` | Validation deadline |
| `api.authorization.opa.rebuild_workers` | `GITSTORE_API__AUTHORIZATION__OPA__REBUILD_WORKERS` | integer | `4` | Rebuild workers |
| `api.authorization.opa.dirty_queue_capacity` | `GITSTORE_API__AUTHORIZATION__OPA__DIRTY_QUEUE_CAPACITY` | integer | `1024` | Distinct dirty-tier queue entries |
| `api.authorization.opa.snapshot_retries` | `GITSTORE_API__AUTHORIZATION__OPA__SNAPSHOT_RETRIES` | integer | `3` | Snapshot retry count |
| `api.authorization.opa.snapshot_memory_size` | `GITSTORE_API__AUTHORIZATION__OPA__SNAPSHOT_MEMORY_SIZE` | IEC size string | `512MiB` | Snapshot memory budget |
| `api.authorization.opa.rebuild_memory_size` | `GITSTORE_API__AUTHORIZATION__OPA__REBUILD_MEMORY_SIZE` | IEC size string | `64MiB` | Per-rebuild memory budget |

### Notifications

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.notification.provider` | `GITSTORE_API__NOTIFICATION__PROVIDER` | string | `none` | `none` or `simple` |
| `api.notification.simple.api_key` | `GITSTORE_API__NOTIFICATION__SIMPLE__API_KEY` | string | empty | Secret used with the SMTP development provider |
| `api.notification.max_body_size` | `GITSTORE_API__NOTIFICATION__MAX_BODY_SIZE` | IEC size string | `64KiB` | Maximum notification body |
| `api.notification.max_concurrent` | `GITSTORE_API__NOTIFICATION__MAX_CONCURRENT` | integer | `16` | Maximum concurrent delivery operations |
| `api.notification.timeout` | `GITSTORE_API__NOTIFICATION__TIMEOUT` | duration | `2s` | Delivery deadline |
| `api.notification.simple.smtp_uri` | `GITSTORE_API__NOTIFICATION__SIMPLE__SMTP_URI` | string | empty | SMTP or SMTPS development mail-catcher URI |
| `api.notification.simple.sender` | `GITSTORE_API__NOTIFICATION__SIMPLE__SENDER` | string | `noreply@gitstore.local` | Development sender address |

The delivery limits (`max_body_size`, `max_concurrent` and `timeout`) are
configured directly under `api.notification`. The API key, SMTP URI and sender
belong to `api.notification.simple`. Keep `provider = "none"` when notification
delivery is not configured.

### API limits and shared authentication

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `grpc_auth.hmac_secret` | `GITSTORE_GRPC_AUTH__HMAC_SECRET` | string | empty | Required shared API/Git gRPC HMAC secret |
| `grpc_auth.hmac_secret_previous` | `GITSTORE_GRPC_AUTH__HMAC_SECRET_PREVIOUS` | string | empty | Previous HMAC secret accepted during rotation |
| `push_limits.max_pack_size` | `GITSTORE_PUSH_LIMITS__MAX_PACK_SIZE` | IEC size string | `512MiB` | Platform push pack-size ceiling |
| `push_limits.max_file_size` | `GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE` | IEC size string | `100MiB` | Platform per-file-size ceiling |
| `log.level` | `GITSTORE_LOG__LEVEL` | string | `info` | `trace`, `debug`, `info`, `warn`, or `error` |
| `log.format` | `GITSTORE_LOG__FORMAT` | string | `json` | `json` or `text` |

### Watch journal

The durable watch journal and its materializer are enabled by default. These
settings bound retention, replay, polling, subscriber delivery, and materializer
freshness.

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `api.watch.journal.retention` | `GITSTORE_API__WATCH__JOURNAL__RETENTION` | duration | `168h` | Journal retention |
| `api.watch.journal.bookmark_interval` | `GITSTORE_API__WATCH__JOURNAL__BOOKMARK_INTERVAL` | duration | `30s` | Idle bookmark interval |
| `api.watch.journal.cdc.confidence_window` | `GITSTORE_API__WATCH__JOURNAL__CDC__CONFIDENCE_WINDOW` | duration | `500ms` | CDC consistency window |
| `api.watch.journal.read.batch_size` | `GITSTORE_API__WATCH__JOURNAL__READ__BATCH_SIZE` | integer | `256` | Journal read page size |
| `api.watch.journal.read.max_replay_events` | `GITSTORE_API__WATCH__JOURNAL__READ__MAX_REPLAY_EVENTS` | integer | `100000` | Replay ceiling |
| `api.watch.journal.poll.min` | `GITSTORE_API__WATCH__JOURNAL__POLL__MIN` | duration | `100ms` | Minimum adaptive poll delay |
| `api.watch.journal.poll.max` | `GITSTORE_API__WATCH__JOURNAL__POLL__MAX` | duration | `2s` | Maximum adaptive poll delay |
| `api.watch.journal.subscriber.buffer` | `GITSTORE_API__WATCH__JOURNAL__SUBSCRIBER__BUFFER` | integer | `64` | Per-subscription delivery buffer |
| `api.watch.journal.subscriber.backpressure` | `GITSTORE_API__WATCH__JOURNAL__SUBSCRIBER__BACKPRESSURE` | duration | `30s` | Maximum wait for a slow subscriber |
| `api.watch.journal.materializer.lease_ttl` | `GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__LEASE_TTL` | duration | `30s` | Materializer lease lifetime |
| `api.watch.journal.materializer.lease_renew_interval` | `GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__LEASE_RENEW_INTERVAL` | duration | `10s` | Materializer lease renewal interval |
| `api.watch.journal.materializer.max_lag` | `GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__MAX_LAG` | duration | `60s` | Maximum materializer lag |

### Telemetry and API utilities

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `observability.otlp.uri` | `GITSTORE_OBSERVABILITY__OTLP__URI` | string | empty | OTLP/HTTP collector base URI; empty disables export |
| `observability.otlp.trace_sample_ratio` | `GITSTORE_OBSERVABILITY__OTLP__TRACE_SAMPLE_RATIO` | number | `0.05` | Trace sampling ratio from `0` to `1` |
| `api.translation.descriptor_digest` | `GITSTORE_API__TRANSLATION__DESCRIPTOR_DIGEST` | string | empty | Optional API descriptor digest override |
| `api.profiling.uri` | `GITSTORE_API__PROFILING__URI` | string | empty | Optional profiling listener URI; must use an explicit loopback address and port |
| `api.profiling.token` | `GITSTORE_API__PROFILING__TOKEN` | string | empty | Required 32–256 character token when profiling is enabled |

## Git service

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `git_service.grpc_port` | `GITSTORE_GIT_SERVICE__GRPC_PORT` | integer | `50051` | Git service gRPC listener |
| `git_service.data_dir` | `GITSTORE_GIT_SERVICE__DATA_DIR` | string | `/var/lib/gitstore/repos` | Bare repository storage |
| `git_service.catalog.uri` | `GITSTORE_GIT_SERVICE__CATALOG__URI` | string | `dns:///localhost:6000` | Catalog gRPC endpoint |
| `git_service.validation.timeout` | `GITSTORE_GIT_SERVICE__VALIDATION__TIMEOUT` | duration | `10s` | Catalog validation RPC timeout |
| `git_service.admission.branch_pattern` | `GITSTORE_GIT_SERVICE__ADMISSION__BRANCH_PATTERN` | string | `^refs/heads/main$` | Ref admission pattern |
| `grpc_auth.hmac_secret` | `GITSTORE_GRPC_AUTH__HMAC_SECRET` | string | empty | Required shared API/Git gRPC HMAC secret |
| `grpc_auth.hmac_secret_previous` | `GITSTORE_GRPC_AUTH__HMAC_SECRET_PREVIOUS` | string | empty | Previous HMAC secret during rotation |
| `push_limits.max_pack_size` | `GITSTORE_PUSH_LIMITS__MAX_PACK_SIZE` | IEC size string | `512MiB` | Platform push pack-size ceiling |
| `push_limits.max_file_size` | `GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE` | IEC size string | `100MiB` | Platform per-file-size ceiling |
| `log.level` | `GITSTORE_LOG__LEVEL` | string | `info` | Log level |
| `log.format` | `GITSTORE_LOG__FORMAT` | string | `json` | Log format |

## Controller-manager

| Key | Environment variable | Type | Default | Description |
|---|---|---|---|---|
| `controller.port` | `GITSTORE_CONTROLLER__PORT` | integer | `5001` | Health, metrics, and controller HTTP listener |
| `controller.api_uri` | `GITSTORE_CONTROLLER__API_URI` | string | `http://localhost:4000/admin/graphql` | API GraphQL URI |
| `controller.api_client.rate_limit.per_second` | `GITSTORE_CONTROLLER__API_CLIENT__RATE_LIMIT__PER_SECOND` | integer | `40` | Shared API request rate |
| `controller.api_client.rate_limit.burst` | `GITSTORE_CONTROLLER__API_CLIENT__RATE_LIMIT__BURST` | integer | `10` | Shared API request burst |
| `controller.serviceaccount.name` | `GITSTORE_CONTROLLER__SERVICEACCOUNT__NAME` | string | `gitstore-controller-manager` | Enrolled service-account name |
| `controller.serviceaccount.uid` | `GITSTORE_CONTROLLER__SERVICEACCOUNT__UID` | string | empty | Enrolled service-account UID |
| `controller.serviceaccount.key_ref.kind` | `GITSTORE_CONTROLLER__SERVICEACCOUNT__KEY_REF__KIND` | string | empty | Bootstrap key reference kind |
| `controller.serviceaccount.key_ref.name` | `GITSTORE_CONTROLLER__SERVICEACCOUNT__KEY_REF__NAME` | string | empty | Bootstrap key reference name |
| `controller.serviceaccount.assertion_audience` | `GITSTORE_CONTROLLER__SERVICEACCOUNT__ASSERTION_AUDIENCE` | string | `gitstore-api/serviceaccount-token` | Assertion audience |
| `controller.serviceaccount.access_token_audience` | `GITSTORE_CONTROLLER__SERVICEACCOUNT__ACCESS_TOKEN_AUDIENCE` | string | `gitstore-api` | Access-token audience |
| `controller.secret_providers.bootstrap.type` | `GITSTORE_CONTROLLER__SECRET_PROVIDERS__BOOTSTRAP__TYPE` | string | `file` | Bootstrap secret resolver; supported values are `file` or `env` |
| `controller.secret_providers.bootstrap.base_path` | `GITSTORE_CONTROLLER__SECRET_PROVIDERS__BOOTSTRAP__BASE_PATH` | string | `/run/secrets` | Base directory for file secrets |
| `controller.secret_providers.bootstrap.env_variable` | `GITSTORE_CONTROLLER__SECRET_PROVIDERS__BOOTSTRAP__ENV_VARIABLE` | string | empty | Environment variable for an environment secret |
| `controller.reconcile.max_attempts` | `GITSTORE_CONTROLLER__RECONCILE__MAX_ATTEMPTS` | integer | `5` | Reconcile retry limit |
| `controller.reconcile.stall_threshold` | `GITSTORE_CONTROLLER__RECONCILE__STALL_THRESHOLD` | duration | `5m` | Worker stall threshold |
| `controller.checkpoint.dir` | `GITSTORE_CONTROLLER__CHECKPOINT__DIR` | string | `/var/lib/gitstore/checkpoints` | Checkpoint directory |
| `controller.checkpoint.flush_interval_events` | `GITSTORE_CONTROLLER__CHECKPOINT__FLUSH_INTERVAL_EVENTS` | integer | `100` | Events between checkpoint flushes |
| `controller.watch.max_backoff` | `GITSTORE_CONTROLLER__WATCH__MAX_BACKOFF` | duration | `30s` | Maximum watch reconnect backoff |
| `controller.watch.resync_interval` | `GITSTORE_CONTROLLER__WATCH__RESYNC_INTERVAL` | duration | `10m` | Full resync interval |
