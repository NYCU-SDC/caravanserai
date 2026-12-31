// Package internal_test checks the structure of the code base: which package
// may import which, and that a Project's phase is never written without asking
// the transition table first. Both held by review alone before; a rule that a
// test can enforce does not have to be remembered.
package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const module = "NYCU-SDC/caravanserai/"

// importRule forbids packages under from to import packages under any of deny,
// except where from is itself under one of the except prefixes.
type importRule struct {
	from   string
	except []string
	deny   []string
	why    string
}

var importRules = []importRule{
	{
		from: "api/v1",
		deny: []string{"internal", "cmd"},
		why:  "api/v1 is the contract every binary shares",
	},
	{
		from: "internal/agent",
		deny: []string{"internal/server", "internal/store", "internal/cli"},
		why:  "the agent reaches the control plane only through its HTTP API",
	},
	{
		from: "internal/server",
		deny: []string{"internal/agent", "internal/cli"},
		why:  "the server reaches an agent only through agentdialer",
	},
	{
		from: "internal/cli",
		deny: []string{"internal/server", "internal/store", "internal/agent"},
		why:  "caractl is an API client",
	},
	{
		from: "internal/store",
		deny: []string{"internal/server", "internal/agent", "internal/cli"},
		why:  "storage does not know who uses it",
	},
	{
		from: "internal/server/controller",
		deny: []string{"internal/server/handler", "internal/server/adapter", "internal/server/apiserver"},
		why:  "a controller declares the narrow store interface it needs and adapter implements it",
	},
	{
		from: "internal/server/handler",
		deny: []string{"internal/server/adapter", "internal/server/apiserver"},
		why:  "handlers depend on store interfaces, not on how they are wired",
	},
	{
		from:   "internal",
		except: []string{"internal/store/postgres", "internal/server/adapter"},
		deny:   []string{"internal/store/postgres"},
		why:    "only the adapter and the binaries know that the store is PostgreSQL",
	},
	{
		from: "internal",
		deny: []string{"cmd"},
		why:  "cmd wires packages together; nothing imports it",
	},
}

func under(pkg, prefix string) bool {
	return pkg == prefix || strings.HasPrefix(pkg, prefix+"/")
}

func underAny(pkg string, prefixes []string) bool {
	for _, p := range prefixes {
		if under(pkg, p) {
			return true
		}
	}
	return false
}

// importViolation returns why from must not import to, or "" if it may.
func importViolation(from, to string) string {
	for _, r := range importRules {
		if under(from, r.from) && !underAny(from, r.except) && underAny(to, r.deny) {
			return r.why
		}
	}
	return ""
}

func TestImportRules(t *testing.T) {
	for _, c := range []struct {
		from, to string
		allowed  bool
	}{
		{"api/v1", "internal/store", false},
		{"internal/agent", "api/v1", true},
		{"internal/agent", "internal/agent/docker", true},
		{"internal/agent/backup", "internal/store", false},
		{"internal/server/handler/node", "internal/agent/docker", false},
		{"internal/server/controller", "internal/store", true},
		{"internal/server/controller", "internal/store/postgres", false},
		{"internal/server/controller", "internal/server/adapter", false},
		{"internal/server/adapter", "internal/store/postgres", true},
		{"internal/server/adapter", "internal/server/controller", true},
		{"internal/server/handler/project", "internal/server/adapter", false},
		{"internal/store/postgres", "internal/server/controller", false},
		{"internal/cli", "internal/config", true},
		{"internal/cli", "internal/store", false},
		{"internal/agentx", "internal/store", true}, // a prefix is a path, not a string
		{"cmd/cara-server", "internal/store/postgres", true},
	} {
		assert.Equal(t, c.allowed, importViolation(c.from, c.to) == "", "%s imports %s", c.from, c.to)
	}
}

// walkSources parses every non-test Go file under api, cmd and internal.
func walkSources(t *testing.T, visit func(pkg, file string, fset *token.FileSet, f *ast.File)) {
	t.Helper()
	root, err := filepath.Abs("..")
	require.NoError(t, err)
	files := 0
	for _, top := range []string{"api", "cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			files++
			visit(path.Dir(rel), rel, fset, f)
			return nil
		})
		require.NoError(t, err)
	}
	require.Greater(t, files, 50, "the walk found too few files to mean anything")
}

func TestImportDirections(t *testing.T) {
	walkSources(t, func(pkg, file string, fset *token.FileSet, f *ast.File) {
		for _, spec := range f.Imports {
			p, err := strconv.Unquote(spec.Path.Value)
			require.NoError(t, err)
			to, ours := strings.CutPrefix(p, module)
			if !ours {
				continue
			}
			if why := importViolation(pkg, to); why != "" {
				t.Errorf("%s:%d must not import %s: %s", file, fset.Position(spec.Pos()).Line, to, why)
			}
		}
	})
}

// unguardedPhaseWrites returns the lines that assign a Project phase without an
// earlier call to PhaseTransitionAllowed in the same top-level function
// (ADR-0016). It works on syntax alone, so it goes by names: a constant that is
// not a ProjectPhase belongs to another kind's phase and is ignored, while any
// value that is not a constant is assumed to be a Project's.
func unguardedPhaseWrites(fset *token.FileSet, f *ast.File) []int {
	var lines []int
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		guard := token.NoPos
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && guard == token.NoPos && lastName(call.Fun) == "PhaseTransitionAllowed" {
				guard = call.Pos()
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok || len(assign.Lhs) != len(assign.Rhs) {
				return true
			}
			for i, lhs := range assign.Lhs {
				target, ok := lhs.(*ast.SelectorExpr)
				if !ok || target.Sel.Name != "Phase" || otherKindsPhase(assign.Rhs[i], f.Name.Name) {
					continue
				}
				if guard == token.NoPos || guard > assign.Pos() {
					lines = append(lines, fset.Position(assign.Pos()).Line)
				}
			}
			return true
		})
	}
	return lines
}

func lastName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// otherKindsPhase reports whether e is an api/v1 constant other than a
// ProjectPhase: v1.X elsewhere, or a bare exported X inside api/v1 itself.
func otherKindsPhase(e ast.Expr, pkgName string) bool {
	constant := false
	switch e := e.(type) {
	case *ast.SelectorExpr:
		x, ok := e.X.(*ast.Ident)
		constant = ok && x.Name == "v1"
	case *ast.Ident:
		constant = pkgName == "v1" && ast.IsExported(e.Name)
	}
	return constant && !strings.HasPrefix(lastName(e), "ProjectPhase")
}

func TestUnguardedPhaseWrites(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"guarded": {`if !v1.PhaseTransitionAllowed(w, s.Phase, v1.ProjectPhasePending) { return }
			s.Phase = v1.ProjectPhasePending`, 0},
		"guarded in a closure": {`update(func() {
			if v1.PhaseTransitionAllowed(w, s.Phase, req.Phase) { s.Phase = req.Phase }
		})`, 0},
		"no guard":          {`s.Phase = v1.ProjectPhasePending`, 1},
		"variable":          {`s.Phase = req.Phase`, 1},
		"guard comes after": {"s.Phase = v1.ProjectPhasePending\nv1.PhaseTransitionAllowed(w, a, b)", 1},
		"another kind":      {`s.Phase = v1.NodeDrainDrained`, 0},
		"read":              {`x := s.Phase; _ = x`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "x.go", "package x\nfunc f() {\n"+c.body+"\n}", 0)
			require.NoError(t, err)
			assert.Len(t, unguardedPhaseWrites(fset, f), c.want)
		})
	}
}

func TestPhaseWritesAskTheTransitionTable(t *testing.T) {
	walkSources(t, func(_, file string, fset *token.FileSet, f *ast.File) {
		for _, line := range unguardedPhaseWrites(fset, f) {
			t.Errorf("%s:%d writes a Project phase without calling v1.PhaseTransitionAllowed first (ADR-0016)", file, line)
		}
	})
}
