# Draft: production-profile Git push to reconciliation

> **Draft, not a validated deployment guide.** This describes a proposed
> end-to-end exercise using production-capable providers. It has not been
> validated as a complete deployed workflow and is not evidence of production
> readiness. In particular, the Git/OIDC client integration below is unresolved.

The intended outcome is to push a catalogue change over HTTPS, observe it
admitted into Scylla, and verify controller-computed status through the Admin
API. A successful `git push` alone does not establish that outcome.

## Deployment and prerequisites

Prepare a deployment with:

- A reachable Scylla cluster and keyspace, external OIDC issuer, and Kratos
  directory with mappings for the human issuer and ServiceAccount issuer.
- GitStore API and controller manager, plus **one active Git service** with
  persistent repository storage. Preserve that storage during replacement and
  stop the old Git service before starting its replacement.
- HTTPS endpoints for Admin GraphQL and Git, protected internal service
  communication, provisioned secrets, backups and an appropriately configured
  Scylla deployment. API/Git gRPC authentication uses a shared secret; keep
  the API's ServiceAccount issuer key and the controller's signing key separate.
- An enrolled controller ServiceAccount, its private signing record and the
  necessary controller and token-issuance grants. Credential readiness alone
  does not prove watch or reconciliation progress. See
  [controller authentication](controller-authentication.md).
- An active human identity and Kratos mapping, an authorized administrator,
  and a namespace and repository accessible to the author. Grant the author
  repository content read/write and the necessary catalogue read permissions
  using scoped Git-backed OPA roles and bindings. Authentication alone grants
  no access.

This is a provider-selection fragment, **not a complete deployment
configuration**. Merge it with the deployment's other required settings and
replace all example values:

The mapping provider names are planned. Until that change is available, use
`oidc-jwt` and `serviceaccount-jwt` in the mappings instead.

```toml
[api.datastore]
provider = "scylla"

[api.datastore.scylla]
hosts = ["scylla-1.internal.example:9042"]
keyspace = "gitstore"
tls = true

[api.authentication.provider]
chain = ["oidc", "serviceaccount", "anonymous"]

[api.authentication.oidc]
issuer_uri = "https://id.gitstore.dev/"
audience = "https://api.example.net/gitstore"
username_claim = "sub"

[api.authentication.serviceaccount]
issuer = "https://id.gitstore.dev/"
audience = "https://api.gitstore.dev"
assertion_audience = "https://api.gitstore.dev/serviceaccount-token"

[api.authorization]
provider = "opa"

[api.authorization.opa]
writes_enabled = true
initial_admin_subject = "admin"

[api.userdir]
provider = "kratos"

[api.userdir.kratos]
admin_uri = "https://id.gitstore.dev/admin"

[[api.userdir.kratos.mappings]]
provider = "oidc"
issuer = "https://id.gitstore.dev/"
mode = "uid"

[[api.userdir.kratos.mappings]]
provider = "serviceaccount"
issuer = "https://id.gitstore.dev/"
mode = "serviceaccount_uid"
```

Copy the issuer exactly from the identity provider's metadata and use that
issuer in the matching directory mapping. Set `audience` explicitly to the
resource audience in the access tokens GitStore should accept, independently
of the client identifier. The initial administrator
subject must match the verified identity. Configure TLS, Scylla credentials,
signing material and any Kratos administrative token through the deployment's
secret management, not this file. `anonymous` is last and supplies no grants by
itself; omit it if the deployment does not need it. Consult the
[configuration reference](configuration.md) for all settings and
[authorization](authorization.md) for identity and policy boundaries.

## Establish client access

Register a suitable public OIDC client with the issuer, including its
permitted login flow, callback, scopes and resource audience as applicable.
The author's client must obtain a JWT access token accepted by the configured
issuer and audience and securely renew it with the issuer. GitStore verifies
the token; it does not perform that login or refresh for Git.

If publishing client discovery, configure the registered client separately.
Discovery derives issuer metadata from the verifier; it advertises an OIDC
endpoint credential binding only when the profile's resource target matches the
verifier audience and its grants support the configured flows. See
[optional public OIDC discovery](authentication-configuration.md#optional-public-oidc-discovery).

The Git HTTP endpoint accepts this OIDC credential as an HTTP Bearer token.
The ordinary Git username/password prompt sends Basic credentials: neither an
OIDC password nor a token entered as the Basic password works for the OIDC
provider. A compatible client-side integration must obtain the token and
deliver the Bearer header for Git requests. **An off-the-shelf helper and its
configuration have not yet been validated for this workflow.** Git's
credential-helper protocol supports Bearer, but a helper's OAuth flow, token
audience, refresh and actual header delivery must all be checked against the
deployment. Do not put tokens in repository URLs, committed configuration,
command history or logs.

Before continuing, verify that this integration can authenticate against the
actual HTTPS Git endpoint, that the user can read and write the target
repository, and that the same identity can read the relevant catalogue
resources through Admin GraphQL. A `401` indicates an authentication problem.
An authenticated `403` can reflect a policy denial or an authorization
evaluation failure; check API authorization logs and provider readiness.
Neither response proves a resource is merely awaiting reconciliation.

## Author and push

Clone the provisioned repository using its actual HTTPS URL and the validated
client integration. In the repository, create `categories/laptops.md`:

```markdown
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  namespace: example-store
  name: laptops
spec:
  title: Laptops
---

Portable computers and workstations.
```

Use the repository's actual namespace in the manifest. On a branch configured
for catalogue admission, commit and push:

```sh
git add categories/laptops.md
git commit -m "Add laptops category"
git push origin main
git rev-parse HEAD
```

The example assumes `main` is the admitted branch; confirm the deployment's
branch policy first. Save the commit ID for correlation. Pre-receive validation
can reject a push before the ref changes, with diagnostics in Git's output.
After a successful push, admission and controller reconciliation are
asynchronous. See [push validation](products/push-validation.md).

## Verify admission and reconciliation

Using an authorized Admin GraphQL client, query the category in the actual
namespace:

```graphql
query {
  category(by: {namespacePath: {namespace: "example-store", name: "laptops"}}) {
    id
    metadata { name namespace generation }
    spec { title }
    status {
      observedGeneration
      lastAppliedRevision
      conditions { type status reason message }
      resolved { path depth }
    }
  }
}
```

First confirm that the resource and authored title are visible and that
`lastAppliedRevision` corresponds to the pushed branch and commit. Then confirm
that controller-computed `resolved.path` and `depth` describe the expected
hierarchy; `resolved` can be null until reconciliation. Inspect conditions
and their reasons rather than treating API or controller health alone as proof
of convergence. A later push may supersede the recorded revision.

If a successful push does not appear, check that its ref is admitted, then
inspect API admission logs and controller watch progress. Some datastore-backed
conflicts are detected after the ref is accepted and can leave an individual
resource unapplied. Admission reports currently have no active producers for
ordinary pushes; do not rely on them as proof of this exercise. See
[catalog lifecycle](catalog-lifecycle.md) and
[controller watch diagnostics](runbooks/controller-watch-status.md).
Automatic retry and recovery should be allowed to run; do not bypass safety
checks or delete persisted data to force convergence.

## Validation still needed

Before promoting this draft to an operator guide, validate the actual client
login and refresh path, least-privilege grants and bootstrap, Scylla and Kratos
configuration, successful and rejected pushes, admission diagnostics, and
controller reconciliation on the intended deployment. Separately qualify
replica behavior, recovery, load, security and replacement procedures; this
single workflow cannot establish production readiness.
