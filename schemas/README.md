# GitStore Resource Schemas

JSON Schema (2020-12) definitions for the YAML frontmatter of GitStore
resource manifests. These schemas exist primarily so that **LLMs and
developers** can reliably author valid resource manifests without needing to
read the Go source — see the top-level `README.md` for GitStore's stated
target users.

## Enum spelling

Author enum values in **UpperCamelCase**. GraphQL enum values use
**SCREAMING_SNAKE_CASE**; the API maps explicitly between the two boundaries.
This does not change resource kinds, type names, field names, labels, option
values, identifiers, URIs or Markdown.

| Frontmatter field | Canonical authored values | Accepted legacy spellings |
| --- | --- | --- |
| Namespace `spec.tier` | `User`, `Organization` | `USER`, `ORGANIZATION` |
| Repository `spec.visibility`, Namespace `spec.repositoryDefaults.visibility` | `Public`, `Private`, `Internal` | uppercase and lowercase equivalents |
| Product `spec.lifecycle.state` | `Active`, `Retired` | `ACTIVE`, `RETIRED` |
| ProductVariant `spec.inventory.policy` | `Deny`, `Backorder` | `deny`, `backorder` |
| ProductVariant pricing `strategy.type` | `Fixed`, `FixedUnitPrice`, `Percentage`, `Tiered` | `fixed`, `fixedUnitPrice`, `percentage`, `tiered` |
| ProductVariant pricing `eligibility.operator` | `All`, `Any` | unchanged |
| Collection selector `operator` | `In`, `NotIn`, `Exists`, `DoesNotExist` | unchanged |
| File `spec.provider` | `Git`, `Lfs`, `S3`, `Gcs` | `git`, `lfs`, `s3`, `gcs` |

Legacy manifests need not be rewritten. Decoding preserves established internal
values and semantics; newly encoded frontmatter uses canonical spelling.
Omitted values and defaults are unchanged, including the empty inventory policy.
Compatibility is an explicit set of aliases, not arbitrary case folding.
GraphQL fields that are strings rather than enums (`File.spec.provider` and
pricing `strategy.type`) retain their established provider/strategy identifiers.
System-owned status is not authored frontmatter.

## Scope: frontmatter only

These are schemas for Git-authored frontmatter. Datastore-only AdmissionReport
observations have an Admin GraphQL contract and cannot be authored as Markdown
resources; they deliberately have no frontmatter schema.

Every Git-authored resource is a Markdown file: a YAML frontmatter block
(delimited by `---`) followed by a free-form Markdown body (the resource's
"description"). **These schemas validate only the frontmatter object** — the
Markdown body below it is not modeled here, since the Markdown parser/IR for
that body is not yet implemented for most resource kinds.

A minimal manifest looks like:

```markdown
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: my-product
  namespace: acme-store
spec:
  title: My Product
---

# My Product

Free-form Markdown description goes here.
```

Only the YAML object between the two `---` lines is validated against the
corresponding schema under this directory.

## Files

Schemas live at `schemas/<apiVersion>/<filename>.schema.json`, where
`apiVersion` contains both the API group and version. For example, Product
uses `schemas/catalog.gitstore.dev/v1beta1/product.schema.json`.
Each schema's `$id` uses the same group, version, and filename beneath
`https://schemas.gitstore.dev/`.

Namespaced Git manifests may omit `metadata.namespace`; admission uses the
owning repository namespace without editing the file. Explicit namespaces must
be nonblank strings matching that repository. The schemas describe this
repository-scoped authoring form; GraphQL metadata inputs still require an
explicit namespace. Offline context-free parsing must also supply repository
scope before validating namespace-free manifests.

| Schema | Kind | apiVersion | Git-pushable today? |
|---|---|---|---|
| [product.schema.json](catalog.gitstore.dev/v1beta1/product.schema.json) | `Product` | `catalog.gitstore.dev/v1beta1` | Yes |
| [variant.schema.json](catalog.gitstore.dev/v1beta1/variant.schema.json) | `ProductVariant` | `catalog.gitstore.dev/v1beta1` | Yes |
| [category.schema.json](catalog.gitstore.dev/v1beta1/category.schema.json) | `CategoryTaxonomy` | `catalog.gitstore.dev/v1beta1` | Yes |
| [collection.schema.json](catalog.gitstore.dev/v1beta1/collection.schema.json) | `Collection` | `catalog.gitstore.dev/v1beta1` | Yes |
| [file.schema.json](storage.gitstore.dev/v1beta1/file.schema.json) | `File` | `storage.gitstore.dev/v1beta1` | Yes |
| [namespace.schema.json](gitstore.dev/v1beta1/namespace.schema.json) | `Namespace` | `gitstore.dev/v1beta1` | Yes |
| [repository.schema.json](gitstore.dev/v1beta1/repository.schema.json) | `Repository` | `gitstore.dev/v1beta1` | **No** — see below |

Translation and RBAC schemas follow the same layout under
`i18n.gitstore.dev/v1beta1/` and
`rbac.authorization.gitstore.dev/v1beta1/`, respectively.

The seven schemas listed above are self-contained (no cross-file `$ref`s),
so a single file gives an LLM or IDE everything it needs, at the cost of
duplicating shared
definitions (`ObjectMeta`, `ObjectReference`, `FileReference`,
`MediaDefinition`, etc.) across files. All schemas use `additionalProperties:
false` throughout, so unknown/system-managed fields (e.g. `status`, `uid`,
`resourceVersion`) are rejected — matching the real admission contract.

### Repository is a special case

Unlike the other six kinds, `Repository` resources are **not** currently
created by pushing a manifest through `git push` — the server's
frontmatter parser has no case for `kind: Repository` yet. Repositories are
created via the `createRepository` GraphQL mutation. `repository.schema.json`
documents the shape of a Repository as read back from the API today, and
anticipates a possible future declarative/git-authored form. Don't expect a
file matching this schema to be accepted by `git push`.

## Ground truth

These schemas are derived directly from the Go struct validation tags in
`gitstore-api/internal/catalog/*.go` and the business-rule validators in
`gitstore-api/internal/validate/validator.go` — not from prose documentation,
which occasionally describes aspirational fields not yet implemented (for
example, `docs/namespace/namespace-spec.md` describes several
`pushPolicyDefaults` sub-fields that don't exist on the actual
`NamespacePushPolicyDefaults` struct today). If code and docs ever diverge,
treat the code as authoritative and file an issue to update the docs.

## Editor/tooling caveat

Core [`yaml-language-server`](https://github.com/redhat-developer/yaml-language-server)
(used by most YAML-aware editor extensions) validates plain `.yaml` files
against a `$schema`/`yaml.schemas` mapping, but it does **not** natively
validate YAML frontmatter embedded inside `.md` files. To get live validation
while authoring GitStore manifests in Markdown, use a frontmatter-aware tool
such as [`remark-lint-frontmatter-schema`](https://github.com/JulianCataldo/remark-lint-frontmatter-schema)
or a `validate-md`-style linter that extracts the frontmatter block and
validates it against the appropriate schema file in this directory.

## Validating manifests locally

```bash
pip install jsonschema pyyaml
python3 - <<'EOF'
import json, re, sys, yaml
from pathlib import Path
from jsonschema import Draft202012Validator

path = sys.argv[1] if len(sys.argv) > 1 else "example.md"
raw = open(path).read()
frontmatter = re.match(r"^---\n(.*?)\n---\n", raw, re.S).group(1)
doc = yaml.safe_load(frontmatter)

filename = {"ProductVariant": "variant", "CategoryTaxonomy": "category"}.get(
    doc["kind"], doc["kind"].lower()
)
schema_path = Path("schemas") / doc["apiVersion"] / f"{filename}.schema.json"
schema = json.loads(schema_path.read_text())
Draft202012Validator(schema).validate(doc)
print("valid")
EOF
```

The lookup uses both `apiVersion` and `kind`, including kinds whose
schema filenames are shortened.
