# ProductVariant Lifecycle: Implementation Verification

**Status**: Implemented walkthrough. Sections 2 to 4 run as
`TestProductVariant_QuickstartWalkthrough` and the other `TestProductVariant_*`
integration tests against `make dev` (memdb) after `make bootstrap`. Steps that
need a deployed or Scylla-backed stack, a Translation deployment or a controller
restart are listed in `tasks.md` as not yet run. Use an explicitly owned
development deployment and the existing authentication/bootstrap prerequisites.

## 1. Verify contracts and focused behavior

From the repository root:

```sh
make help
make generate TARGET=all
make test TARGET=datastore
```

Use the existing Go test runners for narrowly selected API/controller/engine
regressions during implementation; follow each slice's test-first matrix.
Add the proposed `shared/lifecycle` module to aggregate/standalone checks
before relying on those checks to cover it. Run the full default
`make pr-ready` before creating an implementation PR, not as a claim that this
documentation-only plan has delivered runtime changes.

External Scylla contracts are opt-in and require an isolated test-owned keyspace:

```sh
make test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_ADDR=127.0.0.1:9042
```

Do not initialize, migrate, reseed or run faults against an operator deployment.

## 2. Author a Product and a SKU-less variant

Push each Markdown/frontmatter document through the owned catalog repository.
They may be in one candidate in either file order.

```yaml
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: lifecycle-example
  namespace: gitstore-test
spec:
  title: Lifecycle example
  options:
  - key: size
    inline:
      title: Size
      dataType: Choice
      values:
      - key: small
        title: Small
      - key: large
        title: Large
---
```

```yaml
---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: lifecycle-example-small
  namespace: gitstore-test
spec:
  title: Lifecycle example small
  productRef:
    name: lifecycle-example
  selectedOptions:
  - optionKey: size
    valueKey: small
  pricing:
    priceSet:
      name: retail
      prices:
      - name: base
        currencyCode: USD
        amount: "9.99"
        strategy:
          type: Fixed
        eligibility:
          operator: All
          constraints:
          - expression: 'region.code == "US"'
---
Example body.
```

Verify nullable SKU reads, stable UID, source provenance, current parent evidence,
blocking Repository/Product owner references, generation/version and eventual
readiness. The price expression is statically checked only: no eligible price
or quote is asserted. Repeat equivalent authoring with planned
`createProductVariant` at `/admin/graphql`; creation implicitly selects the
namespace system repository.
The [Product/Variant option contract](contracts/product-options.md) defines the
keyed option shape used above; the old flat option and selection shapes are
rejected.

Also exercise the dependency-late path: admit the variant first while the
Product is absent. Verify successful admission, `ProductResolved=False`/
`ProductNotFound`, unevaluated parent checks and `Ready=False`, then restart the
controller and create the Product. The existing variant must resolve without
resubmission, a source rewrite or generation change. Its update/deletion path
must remain usable while no Product head exists. Repeat with a valid Translation
fixture authored before this variant, preserving spec 071's per-kind target
checks rather than introducing a blanket transitive Ready requirement.

## 3. Exercise SKU and static validation

Assign `spec.sku: EXAMPLE-SMALL` and verify the same UID and exact namespace
lookup. Same-value retry is safe. Changing/clearing it, or reverting to the old
manifest without it, is rejected without releasing its claim. A concurrent
assignment by another variant has at most one successful owner.

Try `42`, an unknown path and an invalid function in eligibility; all fail
static validation. Try malformed amount `"free"`, exponent `"1e2"`, duplicate
price names, unsupported currency and inverted/nonnegative-range violations.
All fail explicitly, without a zero-valued replacement price. Test limits at
and above their declared boundaries with owned generated fixtures.
Check Git/Admin equivalence with `inventory: {}` and quantity `{max: 5}`:
omitted managed/min fields keep their existing false/zero defaults.

The four FR-038 examples are catalog fixtures, not runtime demos: tracked
merchandise may have SKU/inventory; digital, food order-ahead and serialized
reservation examples may omit them. Use explicit supported options rather
than deciding #492's no-axis model. No entitlement/prep/VIN/checkout engine is
assumed. Price applicability and release gates remain deferred.

## 4. Observe parent changes and delete safely

Observe variants with existing typed/generic list/watch contracts, save a
cursor and resume through another API. Change Product options; stale positive
resolution/readiness is withheld before durable reconciliation catches up.
Use defensive test fixtures, not unsafe user operations, to exercise #467's
legacy terminating-parent race.

Delete the variant through Git or planned Admin mutation. Expect
`TERMINATION_STARTED`, then `ALREADY_TERMINATING` on repeat, with a readable
terminating envelope. Foreign finalizers/uncertain dependents retain it and
its SKU/parent protection. Controller completion uses exact ID/UID/version.
Only after final removal may its SKU/name be reused or the Product be deleted.
A combined Product/variant deletion while the variant exists rejects the
whole push; it does not partially terminate either.

Seed malformed legacy amounts and stale profile evidence in contract fixtures;
verify attributable read errors/masking, resumable audit and safe authored
correction. Do not insert malformed data into a shared deployment.

Change only the active validation profile in an owned fixture, without editing
the variant. Confirm immediate stale-evidence masking, then run/resume the
durable metadata sweep and API status checks. Interrupt between queue persistence
and cursor advancement; verify replay, conflicts and lost responses retain work.
Include a never-resolved variant and malformed stored pricing. No-op checks
must not invent versions or journal events.

Change a choice title and reorder choices: selection keys and canonical
combination identity stay fixed, while affected Product title Translations
revalidate their material evidence. Translate owned text via
`spec.options{size}.inline.title` or
`spec.options{size}.inline.values{small}.title`, never keys/selections.
Remove/restore a selected key and verify explicit compatibility loss/recovery
without a Variant rewrite. Unsupported `definitionRef`, other types and old
flat option/selection shapes are rejected after coordinated activation.

## 5. Deploy, recover and qualify separately

Follow [initial alpha deployment](contracts/lifecycle-storage.md#7-initial-alpha-deployment-and-recovery):
coordinate schema/API/controller activation, stop incompatible development
binaries and retain persistent state. Downgrades are unsupported; pause affected
work and fix forward on failure. No prior-release migration is required. Verify
Translation content/status/termination/replacement fencing and resumed work.
Keep separate controller checkpoint volumes and one active Git process.

Production commands use existing capacity/chaos families only after their
variant driver/oracle extensions are implemented and an owned target is
declared. [qualification.md](contracts/qualification.md) defines exact gates
and current NOT RUN status. Do not interpret existing scenario receipts or
focused tests as a pass for this feature's production envelope.

Implementation work is tracked in [tasks.md](tasks.md). This walkthrough does
not implement the feature, create a PR or close #500.
