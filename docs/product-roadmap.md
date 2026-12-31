# Product Roadmap Exploration

This contributor document preserves product and technology exploration, not a
supported-feature or configuration reference. The phase ordering, provider
options, sandbox description and hook configuration sketches below are proposals
or historical assumptions; they do not establish current runtime behavior.
Use the [architecture overview](architecture/README.md) and
[configuration reference](configuration.md) for the implemented baseline.

**Contents:**
- Strategic Decisions
- Product Roadmap (Phases 0-3)
- Technology Exploration
- Operational Requirements

---

## Strategic Decisions

### Platform Shape (Core vs Optional)

**Core GitStore Runtime** (required):
- `git-service`, `controller-manager` and `api`

**Local-First Principles:**
- Single bootstrap script runs GitStore locally with zero heavy infrastructure requirements
- In-memory storage/cache used for local development by default

**Production-Ready Upgrades** (optional):
- External infrastructure deployable incrementally
- Examples: ScyllaDB, Valkey, Qdrant, external identity services

#### Optional Modules

| Module                | Dependencies                        | Description                                         |
|-----------------------|-------------------------------------|-----------------------------------------------------|
| **Recommendation**    | Qdrant or Typesense                 | Vector database for product recommendations         |
| **OIDC**              | Ory Hydra, Dex, or Keycloak         | Authentication and federation                       |
| **User Management**   | Ory Kratos, ZITADEL, or SuperTokens | Identity and user lifecycle                         |
| **Caching**           | Valkey                              | Distributed cache (in-memory fallback)              |
| **Order Persistence** | ScyllaDB                            | High-scale distributed storage (in-memory fallback) |

### Identity & Authentication Architecture

#### OIDC and OAuth2 Engines

- **Ory Hydra** — Standards-focused OIDC/OAuth2 server with intentional protocol/user-mgmt decoupling
- **Dex** — OIDC provider with connector-based federation (LDAP, SAML, OIDC, GitHub, etc.)
- **Keycloak** — Full integrated IAM suite (OIDC, SAML, user federation, admin UI)

#### Headless User Management

- **Ory Kratos** — APIs for registration, login, recovery, MFA, and profile lifecycle
- **ZITADEL** — IAM platform with user/org management, OIDC/OAuth2/SAML support (self-hostable)
- **SuperTokens** — Modular auth stack for sign-in, sessions, account management (self-hosting support)

#### Recommended Pairings for GitStore

| Pairing                | Use Case                                          |
|------------------------|---------------------------------------------------|
| **Hydra + Kratos**     | Strict service separation; protocol decoupling    |
| **Dex + existing IdP** | Enterprise federation; customer LDAP/SAML reuse   |
| **Keycloak alone**     | Operational simplicity; single-service deployment |

## Product Roadmap

### Phase 0: Core Git-Backed Catalogue

Git-backed product catalogue with flexible configuration and data interchange formats.

**Catalogue Frontmatter:**
- Adopt Kubernetes-style frontmatter (`apiVersion`, `kind`, `metadata`, `spec`)
- Create control loops per object type (Product, ProductVariant, CategoryTaxonomy, Collection)
- Implement reconciliation pattern for desired vs. current state

**Catalogue Features:**
- References in catalogue files for flexible definitions
- Expressions in product files (dynamic pricing, inventory, etc.)
- Operators and CRDs for extensibility without core runtime changes

---

### Phase 1: Adoption Friction & Local Development

Minimise barriers to local startup and experimentation.

- **Local Bootstrap Script** — Single command with zero infrastructure dependencies
- **In-Memory Defaults** — External service flags for production deployments
- **Inventory Management** — Track and manage stock levels

---

### Phase 2: Commerce Core

Essential e-commerce operations: shopping carts, transactions, order lifecycle, customer profiles.

- **Basket Management** — Add, remove, and update cart items
- **Checkout Process** — Multiple payment gateway integration
- **Order Tracking** — Real-time shipment status and delivery estimates
- **User Profiles** — Personal info, order history, preferences (OIDC / user-management integrated)

---

### Phase 3: Advanced & Extensibility

Platform ecosystem, AI-driven features, and deep customisation.

#### Core Features

- **Settings Management** — Kubernetes-style ConfigMaps/Secrets; Git-driven configuration
- **Enterprise SSO** — OIDC/SAML federation with role and group claim mapping
- **SCIM Provisioning** — User/group automation from external IdPs
- **Fine-Grained Authorisation** — OpenFGA/SpiceDB for relationship-based access control
  - Markdown-based policies similar to Kubernetes RBAC

#### Intelligence & Recommendations

- **Product Recommendations** — Vector search (Qdrant/Typesense) for behaviour-based suggestions
- **Query Language** — Custom reports, dashboards, and integrations
- **Agents for Buyer Journey** — AI assistance from discovery to post-purchase support
  - MCP (Model Context Protocol) apps for contextual product/user data
  - ACP/UCP (Agentic Commerce Protocol) for agent-executed shopping journeys

#### Extensibility

- **App Marketplace** — Third-party extensions and integrations
  - ERP Connectors (inventory, orders, customer data)
  - CMS Connectors (content management integration)
  
- **Agent Marketplace** — AI agents for platform automation
  - Agent-to-Agent (a2a) Protocol for agent collaboration
  - AgentCard skills and capability discovery

- **Extension Marketplace** — WASI-based extensions
  - Override/enhance checkout, recommendations, asset management, etc.
  - Compare WASM vs OCI approaches

- **Git Service** - Extend the hooks
  - Current hooks are defined within the binary
    ```toml
    [hooks.git_receive_pack]
    pre_receive           = { enabled = true }
    update                = { enabled = true }
    post_receive          = { enabled = true }
    proc_receive          = { enabled = true }
    post_update           = { enabled = true }
    reference_transaction = { enabled = true }

    [schema_validation]
    phase = "pre-receive"
    timeout_secs = 10

    [admission_control]
    phase = "post-receive"
    branch_pattern = "^refs/heads/main$"
    ```
  - Proposed git hooks via webhooks
    ```toml
    [hooks.git_receive_pack]
    pre_receive           = { enabled = true }
    update                = { enabled = true }
    post_receive          = { enabled = true }
    proc_receive          = { enabled = true }
    post_update           = { enabled = true }
    reference_transaction = { enabled = true }

    [hooks.webhook]
    pre_receive = [ # Payload inspired by Ory Actions
      {
        url = "https://hooks.git.com/git_receive_pack/pre_receive",
        method = "POST",
        body = "base64://ENCODED_JSONNET",
        auth = {
          type = "bearer",
          config = {
            name = "Authorization",
            value = "{{ API Key value }}",
            in = "header"
          }
        }
      }
    ]
    update = []
    post_receive = []
    proc_receive = []
    post_update = []
    reference_transaction = []
    ```

#### Automation & Organization

- **CI/CD: GitStore Actions** — Workflow canvas for catalogue build/test/deploy
- **Namespaces** — Define multiple stores for a single tenant (Kubernetes-style, Git-declared)
- [**Custom Workflows**](design/037-custom-commerce-workflows.md) — Event-driven seller/release and buyer/order workflows, composed through immutable release and order snapshots

---

## Technology Exploration

Open questions and technologies under evaluation for future phases.

### Infrastructure & Storage

| Technology             | Purpose             | Question                                       |
|------------------------|---------------------|------------------------------------------------|
| **Xet**                | Git LFS alternative | Should we use Xet for large file storage?      |
| **Parquet**            | Columnar format     | Explore use cases and benefits                 |
| **RocksDB / DuckDB**   | Local storage       | Do they add value beyond alternatives?         |
| **Redis / Valkey**     | Distributed cache   | Best fit for GitStore with in-memory fallback? |
| **Qdrant / Typesense** | Vector search       | Recommendations and semantic search?           |
| **ScyllaDB**           | Distributed DB      | Best fit for GitStore with in-memory fallback? |
| **mmap & io_uring**    | Performance         | High-performance file access patterns          |

### Declarative Architecture Pattern

GitStore can adopt Kubernetes-like declarative patterns:

**Desired State in Git**
- The desired state of the product catalogue is defined in Git
- GitStore runtime converges actual state to desired state
- Enables better version control, collaboration, and rollback

**Catalogue Resource Types**
- Product
- ProductVariant
- Category
- Collection
- Inventory
- File
- [AccessControl](https://kubernetes.io/docs/reference/access-authn-authz/)
- Role / ServiceAccount
- Storage (PersistentVolume / CSI)
- Namespace

### CLI-First Philosophy

**Guiding Principles:**
- CLI is the primary interface for developers and AI agents
- Admin UI is optional, built on GraphQL API for non-technical users
- Vendors can build their own Admin UIs (similar to Rancher for Kubernetes)
- Enables automation, scripting, and seamless tool integration

**Future source-free operator inventory:** Extend existing tools so operators
can manage deployments without Make or a source checkout. The `gitctl` commands
are also available in the packaged API image. The following extensions are
proposals, not available commands:

| Operator task | Current entrypoint | Proposed direction |
|---|---|---|
| Health and process diagnostics | `gitctl healthcheck`, `gitctl metrics`, `gitctl process-executable` | Inspect live health, readiness, metrics and exceptional controller quarantine state. |
| Identity and access setup | `gitctl bootstrap`, `generate-signing-key`, `enroll-serviceaccount`, `users add`, `rbac role add`, `rbac binding add` | Source-free key and access preparation; keep private keys local. |
| Schema migration | `gitctl migrate` prepares an existing Scylla keyspace. | Provide a source-free deployment workflow with explicit safeguards. |
| Exceptional projection investigation | `gitctl scylla-projection-audit` and `scylla-projection-repair` | Offer guarded, bounded preview and explicitly confirmed repair. |
| Bootstrap and infrastructure | Make bootstrap targets and platform tooling | Reuse suitable CLI context and authentication, with explicit infrastructure integrations. |

Suitable live management operations need a separately protected management
surface with authentication, authorization and audit. Endpoint discovery and
credentials need design. Readiness and failure detection should be automatic;
quarantine intervention and projection audit/repair are exceptional, not
routine maintenance.

---

## Operational

### Sandbox Environment

**Deployment:** https://sandbox.gitstore.dev

**Configuration:**
- Authentication disabled (easy access and testing)
- Mutations disabled (prevent data loss, ensure stability)
- Reset mechanism to restore known state after testing (if mutations enabled)
- Notification banner (users informed data may reset periodically)

### Code Coverage

- Enable and configure codecov (CI script already in place)
- Add codecov badges to README and documentation
