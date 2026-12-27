package linter

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MaxRoutedTests is the maximum number of distinct top-level tests combined into
// a single narrowed -test.run regular expression for one check point.
const MaxRoutedTests = 24

// CheckRoute describes the top-level tests observed exercising a check point
// (or its equality boundary, for ordered comparisons) during VerifyBaseline.
type CheckRoute struct {
	Wildcard bool     // true when reached outside a routable top-level test or above MaxRoutedTests
	Tests    []string // sorted, deduplicated top-level Test*/Fuzz*/Example* function names
}

// ParseBaselineTestRoutes decodes an append-only baseline test-route trace file
// written by offby_runtime.go. Each line has the tab-separated format:
//
//	<checkID>\t<testName|*>
func ParseBaselineTestRoutes(data []byte) map[int]CheckRoute {
	if len(data) == 0 {
		return nil
	}
	sets := make(map[int]map[string]bool)
	wildcards := make(map[int]bool)

	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		idStr, name, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		id, err := strconv.Atoi(idStr)
		if err != nil || id <= 0 {
			continue
		}
		if wildcards[id] {
			continue
		}
		if name == "" || name == "*" || name == "TestMain" {
			wildcards[id] = true
			delete(sets, id)
			continue
		}
		s := sets[id]
		if s == nil {
			s = make(map[string]bool, 4)
			sets[id] = s
		}
		s[name] = true
		if len(s) > MaxRoutedTests {
			wildcards[id] = true
			delete(sets, id)
		}
	}

	if len(sets) == 0 && len(wildcards) == 0 {
		return nil
	}
	out := make(map[int]CheckRoute, len(sets)+len(wildcards))
	for id := range wildcards {
		out[id] = CheckRoute{Wildcard: true}
	}
	for id, s := range sets {
		names := make([]string, 0, len(s))
		for name := range s {
			names = append(names, name)
		}
		slices.Sort(names)
		out[id] = CheckRoute{Tests: names}
	}
	return out
}

// RouteRegex builds an anchored -test.run pattern for route when narrowing is
// provably safe and worthwhile (strict subset of validTests). Returns "" when
// the full test binary should be executed without narrowing.
func RouteRegex(route CheckRoute, validTests map[string]bool) string {
	if route.Wildcard || len(route.Tests) == 0 || len(route.Tests) > MaxRoutedTests {
		return ""
	}
	if len(validTests) == 0 || len(route.Tests) >= len(validTests) {
		return ""
	}
	quoted := make([]string, 0, len(route.Tests))
	for _, name := range route.Tests {
		if !validTests[name] {
			return ""
		}
		quoted = append(quoted, regexp.QuoteMeta(name))
	}
	if len(quoted) == 1 {
		return "^" + quoted[0] + "$"
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// DiscoverValidTests parses *_test.go files in dir and returns the set of
// top-level Test*, Fuzz*, and Example* functions registered by `go test`
// (excluding TestMain and helper functions with non-test signatures).
func DiscoverValidTests(dir string, testFiles, xtestFiles []string) map[string]bool {
	totalFiles := len(testFiles) + len(xtestFiles)
	if dir == "" || totalFiles == 0 {
		return nil
	}
	fset := token.NewFileSet()
	valid := make(map[string]bool)
	for _, list := range [][]string{testFiles, xtestFiles} {
		for _, name := range list {
			path := filepath.Join(dir, name)
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				// Fail safe: if any test file cannot be parsed, disable test routing.
				return nil
			}
			collectFileValidTests(f, valid)
		}
	}
	return valid
}

func collectFileValidTests(f *ast.File, out map[string]bool) {
	testingAliases := make(map[string]bool)
	dotTesting := false
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != "testing" {
			continue
		}
		switch {
		case imp.Name == nil:
			testingAliases["testing"] = true
		case imp.Name.Name == ".":
			dotTesting = true
		case imp.Name.Name != "_":
			testingAliases[imp.Name.Name] = true
		}
	}

	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil || fn.Type == nil {
			continue
		}
		if fn.Type.TypeParams != nil || fn.Type.Results != nil {
			continue
		}
		name := fn.Name.Name
		switch {
		case hasTestPrefix(name, "Test"):
			if name == "TestMain" {
				continue
			}
			if hasSingleTestingPtrParam(fn.Type.Params, "T", testingAliases, dotTesting) {
				out[name] = true
			}
		case hasTestPrefix(name, "Fuzz"):
			if hasSingleTestingPtrParam(fn.Type.Params, "F", testingAliases, dotTesting) {
				out[name] = true
			}
		case hasTestPrefix(name, "Example"):
			if fn.Type.Params == nil || len(fn.Type.Params.List) == 0 {
				out[name] = true
			}
		}
	}
}

func hasTestPrefix(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	c := name[len(prefix)]
	return c < 'a' || c > 'z'
}

func hasSingleTestingPtrParam(params *ast.FieldList, typeName string, aliases map[string]bool, dotImport bool) bool {
	if params == nil || len(params.List) != 1 {
		return false
	}
	field := params.List[0]
	if len(field.Names) > 1 {
		return false
	}
	star, ok := ast.Unparen(field.Type).(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := ast.Unparen(star.X).(type) {
	case *ast.SelectorExpr:
		pkgIdent, ok := ast.Unparen(x.X).(*ast.Ident)
		return ok && aliases[pkgIdent.Name] && x.Sel.Name == typeName
	case *ast.Ident:
		return dotImport && x.Name == typeName
	default:
		return false
	}
}
