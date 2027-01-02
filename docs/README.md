# GitStore Documentation

GitStore is in early development. Use the guides below for current behavior;
proposed designs and historical plans are not supported-feature references.

## Users and integrators

- [User guide](user-guide.md): start a local stack, author and push manifests,
  query admitted catalogue state.
- [Admin API reference](api-reference.md): queries, mutations, authentication
  and error contracts.
- [Local authorization](authorization.md): roles, bindings and provider boundaries.
- [Authorization group contract v1](authorization-groups-v1.md): effective
  membership and trusted-directory group names.
- [Storefront boundary](storefront.md): current unavailable response and limits.

### Catalogue and control-plane resources

- [Namespace](namespace/namespace-spec.md) and [Namespace watches](namespace/namespace-watch.md)
- [Repository](repository/repository-spec.md) and [Repository watches](repository/repository-watch.md)
- [Product](products/product-spec.md) and [ProductVariant](products/product-variant-spec.md)
- [CategoryTaxonomy](categories/category-taxonomy-spec.md)
- [Collection](collections/collection-spec.md)
- [Catalog lifecycle](catalog-lifecycle.md): Product, ProductVariant and
  CategoryTaxonomy reconciliation and deletion behavior
- [Translation](storage-groups/translations.md): disabled-by-default
  validation/resolution, not localized application
- [Push validation](products/push-validation.md)
- [Storage placement](storage-groups/README.md): current patterns and explicitly
  identified intended resource scope

## Operators

- [Deployment options](deployment-options.md): local, Compose, Kubernetes,
  DigitalOcean and your own hosts, including independent API roles and a
  WebSocket gateway fleet
- [Production providers](production-providers.md): configure and bootstrap
  OIDC, OPA, Kratos and Scylla
- [Kubernetes with Helm](kubernetes-helm.md)
- [Configuration reference](configuration.md)
- [Local and production API authentication profiles](authentication-configuration.md):
  implemented provider inventory and local/production configuration
- [API runtime roles and deployment endpoints](api-runtime-roles.md)
- [DigitalOcean infrastructure reference](digitalocean-provisioning.md)
- [API runtime role operations](runbooks/api-runtime-roles.md)
- [DigitalOcean provisioning runbook](runbooks/digitalocean-provisioning.md)
- [Controller authentication](controller-authentication.md): credential flow,
  signing records and readiness
- [Current architecture](architecture/README.md)
- [Datastore resource storage](architecture/datastore-resource-storage.md)
- [Operations and Recovery](runbooks/README.md): deployment, upgrade, rotation
  and symptom-driven recovery procedures

## Contributors and design provenance

- [Developer guide](developer-guide.md)
- [Local Docker Compose troubleshooting](development/docker-troubleshooting.md)
- [Make command reference](development/make-reference.md)
- [Production-readiness testing](development/production-readiness-testing.md)
- [Release process](development/release-process.md)
- [Secret-material development](development/secret-material.md)
- [Architecture decisions and open implementation items](ADRs/README.md)
- [Implementation designs](design/): proposals and historical context,
  not deployment instructions
- [Draft production-profile push to reconciliation](production-git-push-guide.md):
  an unvalidated end-to-end workflow and its client integration gaps.
- [Prospective production RBAC baseline](design/100-rbac-production-baseline.md):
  current PR implementation boundaries and unapproved broader choices, not an
  installable policy or authorization to bind users or publish roles.
- [Contributor planning references](ADRs/README.md#contributor-planning-references):
  requirements, plans and acceptance history

Publication, custom resources, lifecycle extensions and future commerce
workflows remain design work where their records say Proposed. Retain their
unmet acceptance gates; do not treat a design document as a readiness result.
