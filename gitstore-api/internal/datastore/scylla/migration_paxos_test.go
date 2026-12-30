// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestPaxosProbeUsesSchemaPartitionOrder(t *testing.T) {
	stmt, args, err := paxosProbe("catalog", []paxosPartitionKey{
		{"bucket", "tinyint", 1}, {"namespace", "uuid", 0},
	})
	require.NoError(t, err)
	require.Equal(t, `SELECT "namespace" FROM "catalog" WHERE "namespace"=? AND "bucket"=? LIMIT 1`, stmt)
	require.IsType(t, gocql.UUID{}, args[0])
	require.Equal(t, int8(0), args[1])
	_, _, err = paxosProbe("catalog", nil)
	require.Error(t, err)
}

func TestRetryPaxosProbeDoesNotRetryPermanentErrors(t *testing.T) {
	attempts := 0
	require.NoError(t, retryPaxosProbe(t.Context(), func(ctx context.Context) error {
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		attempts++
		if attempts == 1 {
			return context.DeadlineExceeded
		}
		return gocql.ErrNotFound
	}))
	require.Equal(t, 2, attempts)

	permanent := errors.New("invalid statement")
	require.ErrorIs(t, retryPaxosProbe(t.Context(), func(context.Context) error {
		attempts++
		return permanent
	}), permanent)
	require.Equal(t, 3, attempts)
}

const paxosCQLTable = `(@\{[^}]+\}|(?:"[^"]+"|\w+)(?:\.(?:"[^"]+"|\w+))?)`

// Cold tablet probes measured roughly 3–6s under schema churn. The normal
// gocql.NewCluster read/write deadline is 11s (connection.go inherits it).
// Use the earliest conditional/read path, not ordinary projection writes;
// background maintenance can repeat its existing bounded turn automatically.
var paxosBudgetClasses = []struct {
	prepared bool
	reason   string
	tables   []string
}{
	{true, "repository.go reserveNamespaceCatalog and reserveNamespaceRepository: 5s reservation, timeout errors return; ProductVariant page/domain authority also has 2s reads", []string{
		"namespace_catalog_fences_by_uid", "namespaces_by_name", "namespaces_by_uid", "repositories_by_uid",
	}},
	{true, "repository.go createProductVariantWithNamespaceCatalogOperationOnce: 5s; product_variant_sources.go beginProductVariantSourceRead: 2s; retries only compensated ErrConflict, not cold timeouts", []string{
		"product_variants_by_key", "product_variants_by_uid", "product_variant_names_by_key", "product_variant_skus_by_key",
		"product_variant_combinations_by_key", "translation_target_fences_by_name", "translation_target_mutations_by_namespace",
		"translation_target_tombstones_by_uid", "translation_target_write_intents_by_id", "resources_by_repository",
	}},
	{true, "product_variant_relations.go relation authority and product_variant_parent_status.go parent publication: 2s read or 5s reservation; no deadline retry", []string{
		"product_variant_relation_heads_by_product", "products_by_identity", "products_by_key", "products_by_uid", "owner_reference_dependents",
	}},
	{true, "namespace_catalog_owned.go ReserveProductVariantNamespaceTarget: 5s including translation_target_maintenance.go pending publication; ReserveTranslationIndex reads reservations and heads, then CommitTranslationIndex writes the maintenance segment", []string{
		"translation_index_heads_by_shard", "translation_index_reservations_by_token", "translation_target_maintenance_by_segment",
	}},
	{false, "migration.go acquireLock and recoverUnrecordedAddColumns use 11s driver requests; acquire acquisition retry only covers lock contention", []string{
		lockTable, "gocqlx_migrate",
	}},
	{false, "admission_{report,diagnostics,discovery}.go use caller/11s driver budget; app/admission_report_maintenance.go repeats 5s turns", []string{
		"admission_discovery_states_by_id", "admission_report_diagnostics_by_uid", "admission_reports_by_discovery", "admission_reports_by_uid",
	}},
	{false, "session_revocation.go and serviceaccount.go impose no shorter request sub-budget; service-account maintenance repeats 5s turns", []string{
		"auth_session_revocations", "service_account_assertion_replays", "service_accounts_by_cluster_bucket", "service_accounts_by_cluster_name", "service_accounts_by_cluster_uid",
	}},
	{false, "category indexes/locator use 11s driver or retry on the next 5s app/category_{ancestor,product,taxonomy_locator}_maintenance.go turn; backend.go authoritative creation retains caller context after catalog acquisition", []string{
		"category_ancestor_index", "category_ancestor_index_recovery_by_id", "category_product_index_recovery_by_id",
		"category_products_by_category", "category_products_by_product", "category_taxonomies_by_name", "category_taxonomies_by_namespace",
		"category_taxonomies_by_uid", "category_taxonomy_locator_recovery_by_id", "category_taxonomy_name_claims_by_key", "category_taxonomy_uid_claims_by_uid",
	}},
	{false, "backend.go reservation helpers run with caller/11s driver context after repository.go withNamespaceCatalogFence acquires its independent 5s fence; repair turns retry", []string{
		"collections_by_name", "collections_by_namespace", "collections_by_uid", "files_by_name", "files_by_namespace", "files_by_uid",
		"namespace_mappings", "namespace_mappings_by_repository", "namespaces_by_bucket", "products_by_namespace_shard",
		"repositories_by_bucket", "repositories_by_namespace",
	}},
	{false, "rbac.go and rbac_guards.go use caller/11s driver budget; app/rbac_git.go applies 30s requests and retries 5s reconciliation turns", []string{
		"rbac_bindings_by_role", "rbac_namespace_cleanups_by_bucket", "rbac_resources_by_id", "rbac_resources_by_scope", "rbac_role_guards_by_id",
	}},
	{false, "namespace_watch.go Append/AppendBatch and repair_checkpoint_store.go use caller/11s driver budget; background journal and checkpoint owners retry on a new turn", []string{
		"repair_checkpoints_by_family", "resource_watch_clock", "resource_watch_events",
	}},
	{false, "translation_creation.go CreateTranslation and translation_indexes.go ReserveTranslationIndex keep caller/11s driver budgets after catalog acquisition; app/translation_maintenance.go repeats 5s turns", []string{
		"translation_audit_progress_by_namespace", "translation_dependents_by_target_name", "translation_dependents_by_target_uid",
		"translation_target_audits_by_namespace_uid", "translation_target_maintenance_cursors_by_namespace",
		"translations_by_key", "translations_by_name", "translations_by_namespace", "translations_by_uid",
	}},
}

var (
	paxosMutation = regexp.MustCompile(`(?is)^\s*(?:INSERT\s+INTO|UPDATE|DELETE\b.*?\bFROM)\s+` + paxosCQLTable + `\W.*\bIF\s+`)
	paxosQuery    = regexp.MustCompile(`(?is)^\s*(?:INSERT\s+INTO|UPDATE|(?:SELECT|DELETE)\b.*?\bFROM)\s+` + paxosCQLTable)
	cqlFormat     = regexp.MustCompile(`%[a-z]`)
)

// Most queries are direct literal CQL, sometimes split across concatenation,
// named constants, or fmt.Sprintf. Follow those forms and local assignments
// so a CAS on an existing non-CAS table is also detected.
func TestPaxosInventoryCoversProductionStatements(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	audit := paxosSourceAudit{
		fset: fset, globals: map[string][]ast.Expr{}, locals: map[types.Object][]ast.Expr{},
		methods: map[string][]*ast.CallExpr{}, functions: map[string]*ast.FuncDecl{},
		tables: map[string]ast.Expr{},
	}
	var sources []*ast.File
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") || path == "migration_paxos.go" {
			continue
		}
		src, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		sources = append(sources, src)
	}
	audit.info = &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	// Only identifier resolution is needed, so imports may stay unresolved.
	conf := types.Config{Importer: unresolvedImporter{}, Error: func(error) {}}
	_, _ = conf.Check("scylla", fset, sources, audit.info)
	for _, src := range sources {
		ast.Inspect(src, audit.recordDefinitions)
	}
	inventory := map[string]string{}
	prepared := map[string]bool{}
	for _, class := range paxosBudgetClasses {
		require.NotEmpty(t, class.reason)
		for _, table := range class.tables {
			require.NotContains(t, inventory, table, "duplicate Paxos classification")
			inventory[table] = class.reason
			if class.prepared {
				prepared[table] = true
			}
		}
	}
	var actualPrepared []string
	for _, table := range paxosTables {
		require.NotContains(t, actualPrepared, table, "duplicate Paxos preparation")
		actualPrepared = append(actualPrepared, table)
		require.Contains(t, prepared, table, "unexpected preparation for %s", table)
	}
	require.Len(t, actualPrepared, len(prepared))
	seen := map[string]bool{}
	for _, src := range sources {
		for _, decl := range src.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			ast.Inspect(decl, func(node ast.Node) bool {
				expr, ok := node.(ast.Expr)
				if !ok {
					return true
				}
				var matches [][]string
				if n, ok := expr.(*ast.CallExpr); ok {
					if receiver, serial := paxosTerminalReceiver(n); serial {
						for _, cql := range audit.query(receiver, 0) {
							for _, statement := range audit.expandQuery(fn, cql) {
								match := paxosQuery.FindStringSubmatch(statement)
								if match == nil {
									t.Errorf("%s: unresolved SERIAL/CAS query %s", fset.Position(n.Pos()), statement)
									continue
								}
								matches = append(matches, match)
							}
						}
					}
					for _, cql := range audit.batchQueries(fn, n) {
						match := paxosQuery.FindStringSubmatch(cql)
						if match == nil {
							t.Errorf("%s: unresolved batch CAS query %s", fset.Position(n.Pos()), cql)
						} else {
							matches = append(matches, match)
						}
					}
				}
				switch expr.(type) {
				case *ast.BasicLit, *ast.BinaryExpr, *ast.CallExpr:
					for _, cql := range audit.cql(expr, 0) {
						if match := paxosMutation.FindStringSubmatch(cql); match != nil {
							matches = append(matches, match)
						}
					}
				}
				for _, match := range matches {
					for _, table := range audit.targets(fn, match[1]) {
						if !strings.HasPrefix(table, "@{") {
							table = strings.Trim(table[strings.LastIndex(table, ".")+1:], `"`)
						}
						seen[table] = true
						if _, classified := inventory[table]; !classified {
							t.Errorf("%s: SERIAL/CAS target %q has no Paxos budget classification", fset.Position(expr.Pos()), table)
						}
					}
				}
				return true
			})
		}
	}
	for name := range inventory {
		if !seen[name] {
			t.Errorf("Paxos table %q has no production SERIAL/CAS site", name)
		}
	}
}

type paxosSourceAudit struct {
	fset      *token.FileSet
	globals   map[string][]ast.Expr
	info      *types.Info
	locals    map[types.Object][]ast.Expr
	methods   map[string][]*ast.CallExpr
	functions map[string]*ast.FuncDecl
	tables    map[string]ast.Expr
	cells     []ast.Expr
}

func (a *paxosSourceAudit) recordDefinitions(node ast.Node) bool {
	switch node := node.(type) {
	case *ast.FuncDecl:
		a.functions[node.Name.Name] = node
	case *ast.GenDecl:
		if len(node.Specs) == 0 || node.Tok != token.CONST && node.Tok != token.VAR {
			break
		}
		for _, spec := range node.Specs {
			value := spec.(*ast.ValueSpec)
			for i, id := range value.Names {
				if i < len(value.Values) {
					if obj := a.object(id); obj != nil {
						a.locals[obj] = append(a.locals[obj], value.Values[i])
					}
					a.globals[id.Name] = append(a.globals[id.Name], value.Values[i])
				}
			}
		}
	case *ast.AssignStmt:
		for i, lhs := range node.Lhs {
			if id, ok := lhs.(*ast.Ident); ok && i < len(node.Rhs) && node.Tok != token.ADD_ASSIGN {
				if obj := a.object(id); obj != nil {
					a.locals[obj] = append(a.locals[obj], node.Rhs[i])
				}
			}
		}
	case *ast.CallExpr:
		if method, ok := node.Fun.(*ast.SelectorExpr); ok {
			a.methods[method.Sel.Name] = append(a.methods[method.Sel.Name], node)
		}
	case *ast.CompositeLit:
		id, ok := node.Type.(*ast.Ident)
		if !ok || len(node.Elts) == 0 {
			break
		}
		switch id.Name {
		case "translationCellLocation":
			if _, keyed := node.Elts[0].(*ast.KeyValueExpr); !keyed {
				a.cells = append(a.cells, node.Elts[0])
			} else {
				for _, elt := range node.Elts {
					if kv := elt.(*ast.KeyValueExpr); kv.Key.(*ast.Ident).Name == "table" {
						a.cells = append(a.cells, kv.Value)
					}
				}
			}
		case "scyllaDatastore":
			for _, elt := range node.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					a.tables[kv.Key.(*ast.Ident).Name] = kv.Value
				}
			}
		}
	}
	return true
}

type unresolvedImporter struct{}

func (unresolvedImporter) Import(path string) (*types.Package, error) {
	return nil, errors.New("unresolved import " + path)
}

func (a paxosSourceAudit) object(id *ast.Ident) types.Object {
	if obj := a.info.Defs[id]; obj != nil {
		return obj
	}
	return a.info.Uses[id]
}

func (a paxosSourceAudit) definitions(id *ast.Ident) []ast.Expr {
	if obj := a.object(id); obj != nil {
		return a.locals[obj]
	}
	return a.globals[id.Name]
}

func (a paxosSourceAudit) marker(expr ast.Expr) string {
	var out bytes.Buffer
	_ = format.Node(&out, a.fset, expr)
	return "@{" + strings.Join(strings.Fields(out.String()), " ") + "}"
}

func (a paxosSourceAudit) cql(expr ast.Expr, depth int) []string {
	if depth < 12 {
		switch expr := expr.(type) {
		case *ast.BasicLit:
			if expr.Kind == token.STRING {
				str, _ := strconv.Unquote(expr.Value)
				return []string{str}
			}
		case *ast.Ident:
			var out []string
			for _, def := range a.definitions(expr) {
				out = append(out, a.cql(def, depth+1)...)
			}
			if len(out) > 0 {
				return out
			}
		case *ast.BinaryExpr:
			if expr.Op == token.ADD {
				var out []string
				for _, left := range a.cql(expr.X, depth+1) {
					for _, right := range a.cql(expr.Y, depth+1) {
						out = append(out, left+right)
					}
				}
				return out
			}
		case *ast.CallExpr:
			if id, ok := expr.Fun.(*ast.Ident); ok && id.Name == "guardLegacyProductVariantRepositoryWrite" && len(expr.Args) > 1 {
				return a.cql(expr.Args[1], depth+1)
			}
			if method, ok := expr.Fun.(*ast.SelectorExpr); ok && method.Sel.Name == "Sprintf" && len(expr.Args) > 0 {
				var out []string
				for _, tmpl := range a.cql(expr.Args[0], depth+1) {
					i := 0
					out = append(out, cqlFormat.ReplaceAllStringFunc(tmpl, func(format string) string {
						i++
						if i < len(expr.Args) {
							return a.cql(expr.Args[i], depth+1)[0]
						}
						return format
					}))
				}
				return out
			}
		}
	}
	return []string{a.marker(expr)}
}

func (a paxosSourceAudit) query(expr ast.Expr, depth int) []string {
	if depth < 12 {
		switch expr := expr.(type) {
		case *ast.CallExpr:
			if method, ok := expr.Fun.(*ast.SelectorExpr); ok {
				if method.Sel.Name == "Query" && len(expr.Args) > 0 {
					return a.cql(expr.Args[0], depth+1)
				}
				return a.query(method.X, depth+1)
			}
		case *ast.Ident:
			var out []string
			for _, def := range a.definitions(expr) {
				out = append(out, a.query(def, depth+1)...)
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	return []string{a.marker(expr)}
}

func paxosTerminalReceiver(call *ast.CallExpr) (ast.Expr, bool) {
	method, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, false
	}
	switch method.Sel.Name {
	case "MapScanCAS", "MapScanCASRelease", "ScanCAS", "ScanCASRelease", "ExecCAS", "ExecCASRelease":
		return method.X, true
	case "Consistency":
		if len(call.Args) == 1 {
			if level, ok := call.Args[0].(*ast.SelectorExpr); ok {
				return method.X, level.Sel.Name == "Serial" || level.Sel.Name == "LocalSerial"
			}
		}
	}
	return nil, false
}

func (a *paxosSourceAudit) callArguments(method string, arg int) []ast.Expr {
	var out []ast.Expr
	for _, call := range a.methods[method] {
		if arg < len(call.Args) {
			out = append(out, call.Args[arg])
		}
	}
	return out
}

func (a *paxosSourceAudit) values(expressions []ast.Expr) []string {
	var out []string
	for _, expr := range expressions {
		out = append(out, a.cql(expr, 0)...)
	}
	return out
}

func (a *paxosSourceAudit) targets(fn *ast.FuncDecl, table string) []string {
	switch {
	case strings.HasPrefix(table, "@{authoritativeTable("):
		var sources []ast.Expr
		ast.Inspect(a.functions["authoritativeTable"].Body, func(node ast.Node) bool {
			if ret, ok := node.(*ast.ReturnStmt); ok {
				if lit, ok := ret.Results[0].(*ast.BasicLit); ok && lit.Value != `""` {
					sources = append(sources, lit)
				}
			}
			return true
		})
		return a.values(sources)
	case table == "@{key.table}":
		return a.values(a.cells)
	case table == "@{layout.table}" && fn != nil && fn.Name.Name == "refreshProductVariantLegacyClaimBucket":
		return []string{productVariantClaimProjectionFamilies[0].table, productVariantClaimProjectionFamilies[1].table, productVariantClaimProjectionFamilies[4].table}
	case table == "@{tableName}" && fn != nil:
		var sources []ast.Expr
		switch fn.Name.Name {
		case "reserveNameWithMode":
			sources = append(a.callArguments("reserveName", 2), a.callArguments("reserveNameOwned", 2)...)
		case "reserveUIDWithMode":
			sources = append(a.callArguments("reserveUID", 2), a.callArguments("reserveUIDOwned", 2)...)
		case "releaseName", "releaseUID":
			sources = a.callArguments(fn.Name.Name, 1)
		}
		if len(sources) > 0 {
			return a.values(sources)
		}
	case (table == "@{row.Table}" || table == "@{after.Table}") && fn != nil:
		switch fn.Name.Name {
		case "insertProjection", "updateProjection", "deleteProjection":
			names := []string{repositoryResourcesTable}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				if stmt, ok := node.(*ast.SwitchStmt); ok && a.marker(stmt.Tag) == table {
					for _, c := range stmt.Body.List {
						names = append(names, a.values(c.(*ast.CaseClause).List)...)
					}
				}
				return true
			})
			return names
		}
	}
	return []string{table}
}

func (a *paxosSourceAudit) expandQuery(fn *ast.FuncDecl, cql string) []string {
	if fn == nil {
		return []string{cql}
	}
	var arguments []ast.Expr
	if cql == "@{statement}" {
		switch fn.Name.Name {
		case "deleteAuthoritative", "releaseOwned", "translationIndexCAS":
			arguments = a.callArguments(fn.Name.Name, 1)
		case "reserveOwnedColumn":
			arguments = append(a.callArguments("reserveOwned", 2), a.callArguments("reserveOwnedColumn", 2)...)
		}
	}
	if strings.HasPrefix(cql, "BEGIN BATCH ") && fn.Name.Name == "writeOwnerReferenceDependent" {
		arguments = a.callArguments(fn.Name.Name, 2)
	}
	if len(arguments) > 0 {
		var queries []string
		for _, statement := range a.values(arguments) {
			// Pass-through from reserveOwned; its actual callers are included above.
			if fn.Name.Name == "reserveOwnedColumn" && statement == "@{statement}" {
				continue
			}
			// These templates' tableName domains are checked at their construction.
			if strings.Contains(statement, "@{tableName}") {
				continue
			}
			if strings.HasPrefix(statement, "BEGIN BATCH ") {
				for _, entry := range strings.Split(strings.TrimPrefix(statement, "BEGIN BATCH "), ";") {
					if entry = strings.TrimSpace(entry); entry != "APPLY BATCH" && entry != "@{statement}" {
						queries = append(queries, entry)
					}
				}
			} else {
				queries = append(queries, statement)
			}
		}
		return queries
	}
	if strings.HasPrefix(cql, "@{target.Insert()}") && fn.Name.Name == "insertAuthoritative" {
		var queries []string
		for _, expr := range a.callArguments("insertAuthoritative", 1) {
			queries = append(queries, "INSERT INTO "+a.builderTable(expr))
		}
		return queries
	}
	for _, builder := range []struct {
		prefix, table string
	}{
		{"@{s.namespaceByUIDTable.Insert()}", NamespaceByUID.Name()},
		{"@{s.repositoryByUIDTable.Insert()}", RepositoryByUID.Name()},
		{"@{translationSourceTable.Insert()}", translationSourceTable.Name()},
		{"@{translationSourceTable.Update(columns...)}", translationSourceTable.Name()},
	} {
		if strings.HasPrefix(cql, builder.prefix) {
			return []string{"INSERT INTO " + builder.table}
		}
	}
	return []string{cql}
}

func (a *paxosSourceAudit) builderTable(expr ast.Expr) string {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return a.marker(expr)
	}
	ref, ok := a.tables[selector.Sel.Name].(*ast.Ident)
	if !ok {
		return a.marker(expr)
	}
	for _, def := range a.definitions(ref) {
		if call, ok := def.(*ast.CallExpr); ok && len(call.Args) == 1 {
			if metadata, ok := call.Args[0].(*ast.CompositeLit); ok {
				for _, elt := range metadata.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok && kv.Key.(*ast.Ident).Name == "Name" {
						return a.cql(kv.Value, 0)[0]
					}
				}
			}
		}
	}
	return a.marker(expr)
}

func (a *paxosSourceAudit) batchQueries(fn *ast.FuncDecl, call *ast.CallExpr) []string {
	method, ok := call.Fun.(*ast.SelectorExpr)
	if fn == nil || !ok || len(call.Args) == 0 {
		return nil
	}
	switch method.Sel.Name {
	case "MapExecuteBatchCAS", "ExecuteBatchCAS", "executeRBACBatch":
	default:
		return nil
	}
	batch, ok := call.Args[0].(*ast.Ident)
	if !ok {
		return []string{a.marker(call.Args[0])}
	}
	batchObj := a.object(batch)
	params := fn.Type.Params
	if batchObj != nil && params != nil && batchObj.Pos() >= params.Pos() && batchObj.Pos() < params.End() && fn.Name.Name == "executeRBACBatch" {
		// Audit its callers instead; they own the batch entries.
		return nil
	}
	for _, def := range a.definitions(batch) {
		if expr, ok := def.(*ast.CallExpr); ok {
			if sel, ok := expr.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "namespaceWatchEventBatch" {
				fn = a.functions[sel.Sel.Name]
			}
		}
	}
	var statements []ast.Expr
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Query" {
				if id, ok := sel.X.(*ast.Ident); ok && a.object(id) == batchObj && len(n.Args) > 0 {
					statements = append(statements, n.Args[0])
				}
			}
		case *ast.CompositeLit:
			if sel, ok := n.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "BatchEntry" {
				for _, elt := range n.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok && kv.Key.(*ast.Ident).Name == "Stmt" {
						statements = append(statements, kv.Value)
					}
				}
			}
		}
		return true
	})
	if len(statements) == 0 {
		return []string{a.marker(call)}
	}
	return a.values(statements)
}
