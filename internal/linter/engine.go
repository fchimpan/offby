package linter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	goversion "go/version"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/fchimpan/offby/internal/process"
)

// Overlay represents the Go overlay JSON structure used by -overlay flag.
type Overlay struct {
	Replace map[string]string `json:"Replace"`
}

type goPackage struct {
	Dir          string   `json:"Dir"`
	ImportPath   string   `json:"ImportPath"`
	GoFiles      []string `json:"GoFiles"`
	CgoFiles     []string `json:"CgoFiles"`
	TestGoFiles  []string `json:"TestGoFiles"`
	XTestGoFiles []string `json:"XTestGoFiles"`
	ImportMap    map[string]string
	Imports      []string
	Export       string
	Module       *goModule `json:"Module"`
}

type pkgMeta struct {
	dir          string
	hasTests     bool
	hasCgo       bool
	testGoFiles  []string
	xtestGoFiles []string
}

type goModule struct {
	Path      string `json:"Path"`
	GoVersion string `json:"GoVersion"`
}

const minTargetGoVersion = "go1.20"

func checkGoVersion(mod *goModule) error {
	if mod == nil || mod.GoVersion == "" {
		return nil
	}
	found := "go" + mod.GoVersion
	if goversion.Compare(found, minTargetGoVersion) < 0 {
		return fmt.Errorf("offby requires the target module's go directive to be >= 1.20 (found go %s in module %s)", mod.GoVersion, mod.Path)
	}
	return nil
}

// Engine scans packages, discovers check points, and instruments packages for verification.
type Engine struct {
	rules       []Rule
	patterns    []string             // package patterns (e.g. "./...", "./pkg/calc")
	buildTags   string               // optional comma-separated build tags for go list / go test
	fileFilter  func(string) bool    // optional pre-typecheck filter restricting packages to those containing matching files
	sourceCache map[string][]byte    // file path → source bytes
	importPaths map[string]string    // file path → import path
	pkgMeta     map[string]pkgMeta   // import path → package test/cgo metadata from go list
	packages    []goPackage
}

// SetBuildTags configures build tags forwarded to `go list` and `go test -c`.
func (e *Engine) SetBuildTags(tags string) {
	e.buildTags = tags
}

// SetFileFilter restricts parsing, export loading, and type-checking to packages
// that contain at least one non-test .go file for which keep returns true.
// Package pattern resolution and Go version validation still run across all patterns.
func (e *Engine) SetFileFilter(keep func(filePath string) bool) {
	e.fileFilter = keep
}

// NewEngine creates an Engine for the given package patterns and check rules.
func NewEngine(patterns []string, rules ...Rule) *Engine {
	return &Engine{
		rules:       rules,
		patterns:    patterns,
		sourceCache: make(map[string][]byte),
		importPaths: make(map[string]string),
		pkgMeta:     make(map[string]pkgMeta),
	}
}

// DiscoverAll resolves the package patterns via `go list`, parses all
// non-test .go files, and returns all check points found.
func (e *Engine) DiscoverAll() ([]CheckPoint, error) {
	return e.DiscoverAllContext(context.Background())
}

// DiscoverAllContext resolves packages and discovers check points under ctx.
func (e *Engine) DiscoverAllContext(ctx context.Context) ([]CheckPoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := e.resolveFilesContext(ctx); err != nil {
		return nil, err
	}

	activePkgs := e.packages
	if e.fileFilter != nil {
		filtered := make([]goPackage, 0, len(e.packages))
		for _, pkg := range e.packages {
			matched := false
			for _, name := range pkg.GoFiles {
				if e.fileFilter(filepath.Join(pkg.Dir, name)) {
					matched = true
					break
				}
			}
			if !matched {
				for _, name := range pkg.CgoFiles {
					if e.fileFilter(filepath.Join(pkg.Dir, name)) {
						matched = true
						break
					}
				}
			}
			if matched {
				filtered = append(filtered, pkg)
			}
		}
		activePkgs = filtered
	}
	if len(activePkgs) == 0 {
		return nil, ctx.Err()
	}

	type archResult struct {
		arch string
		err  error
	}
	archCh := make(chan archResult, 1)
	go func() {
		out, err := process.Command(ctx, "go", "env", "GOARCH").Output()
		if err != nil {
			archCh <- archResult{err: fmt.Errorf("go env GOARCH: %w", err)}
			return
		}
		archCh <- archResult{arch: strings.TrimSpace(string(out))}
	}()

	fset := token.NewFileSet()
	parsed := make(map[string][]*ast.File, len(activePkgs))
	paths := make(map[*ast.File]string)
	for _, pkg := range activePkgs {
		for _, name := range append(append([]string{}, pkg.GoFiles...), pkg.CgoFiles...) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			path := filepath.Join(pkg.Dir, name)
			src, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", path, err)
			}
			file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			parsed[pkg.ImportPath] = append(parsed[pkg.ImportPath], file)
			paths[file] = path
			e.sourceCache[path] = src
		}
	}
	imp, err := e.typeImporterFor(ctx, fset, activePkgs, len(activePkgs) < len(e.packages)) //offby:skip
	if err != nil {
		return nil, err
	}
	ar := <-archCh
	if ar.err != nil {
		return nil, ar.err
	}
	sizes := types.SizesFor("gc", ar.arch)
	if sizes == nil {
		return nil, fmt.Errorf("unsupported target architecture %q", ar.arch)
	}
	var points []CheckPoint
	for _, pkg := range activePkgs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info := &types.Info{Types: make(map[ast.Expr]types.TypeAndValue), Uses: make(map[*ast.Ident]types.Object), Defs: make(map[*ast.Ident]types.Object)}
		cfg := types.Config{Importer: mappedImporter{imp, pkg.ImportMap}, FakeImportC: true, Sizes: sizes, Error: func(error) {}}
		_, typeErr := cfg.Check(pkg.ImportPath, fset, parsed[pkg.ImportPath], info)
		if typeErr != nil && len(pkg.CgoFiles) == 0 {
			if isExportVersionSkew(typeErr) {
				return nil, fmt.Errorf("type check %s: %w (offby was built with %s; rebuild or reinstall offby with your active Go toolchain)", pkg.ImportPath, typeErr, runtime.Version())
			}
			return nil, fmt.Errorf("type check %s: %w", pkg.ImportPath, typeErr)
		}
		for _, file := range parsed[pkg.ImportPath] {
			if ast.IsGenerated(file) {
				continue
			}
			path := paths[file]
			src := e.sourceCache[path]
			si := buildSkipInfo(fset, file, src)
			for _, r := range e.rules {
				var pts []CheckPoint
				if typed, ok := r.(interface {
					DiscoverTyped(*token.FileSet, *ast.File, string, string, *types.Info) []CheckPoint
				}); ok {
					pts = typed.DiscoverTyped(fset, file, path, file.Name.Name, info)
				} else {
					pts = r.Discover(fset, file, path, file.Name.Name)
				}
				for i := range pts {
					pts[i].ImportPath = pkg.ImportPath
					pts[i].RuleName = r.Name()
					if !si.shouldSkip(pts[i].Line) {
						pts[i].SourceLine = extractSourceLine(fset, file, src, pts[i].Line)
						points = append(points, pts[i])
					}
				}
			}
		}
	}
	return points, ctx.Err()
}

func (e *Engine) typeImporter(ctx context.Context, fset *token.FileSet) (types.Importer, error) {
	return e.typeImporterFor(ctx, fset, e.packages, false)
}

func (e *Engine) typeImporterFor(ctx context.Context, fset *token.FileSet, activePkgs []goPackage, narrowed bool) (types.Importer, error) {
	hasImports := false
	canTargetActive := narrowed
	targetArgs := make([]string, 0, len(activePkgs))
	for _, pkg := range activePkgs {
		if pkg.ImportPath == "" || strings.HasPrefix(pkg.ImportPath, "_/") { //offby:skip
			canTargetActive = false
		} else if canTargetActive {
			targetArgs = append(targetArgs, pkg.ImportPath)
		}
		for _, path := range pkg.Imports {
			if path != "C" && path != "unsafe" {
				hasImports = true
			}
		}
	}
	exports := make(map[string]string)
	if hasImports {
		args := []string{"list", "-deps", "-export", "-json"}
		if e.buildTags != "" {
			args = append(args, "-tags="+e.buildTags)
		}
		if canTargetActive {
			args = append(args, targetArgs...)
		} else {
			args = append(args, e.patterns...)
		}
		out, err := process.Command(ctx, "go", args...).Output()
		if err != nil {
			return nil, goListError(err)
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for dec.More() {
			var p goPackage
			if err := dec.Decode(&p); err != nil {
				return nil, err
			}
			exports[p.ImportPath] = p.Export
		}
	}
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		if exports[path] == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(exports[path])
	}), nil
}

type mappedImporter struct {
	base  types.Importer
	paths map[string]string
}

func (m mappedImporter) Import(path string) (*types.Package, error) {
	if mapped := m.paths[path]; mapped != "" {
		path = mapped
	}
	return m.base.Import(path)
}

func goListError(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("go list: %s", bytes.TrimSpace(exitErr.Stderr))
	}
	return err
}

func isExportVersionSkew(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unsupported version") ||
		strings.Contains(msg, "newer version") ||
		strings.Contains(msg, "export data")
}

func (e *Engine) resolveFiles() ([]string, error) { return e.resolveFilesContext(context.Background()) }

func (e *Engine) resolveFilesContext(ctx context.Context) ([]string, error) {
	args := []string{"list", "-json"}
	if e.buildTags != "" {
		args = append(args, "-tags="+e.buildTags)
	}
	args = append(args, e.patterns...)
	out, err := process.Command(ctx, "go", args...).Output()
	if err != nil {
		return nil, goListError(err)
	}
	e.packages = nil
	e.pkgMeta = make(map[string]pkgMeta)
	var files []string
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var pkg goPackage
		if err := dec.Decode(&pkg); err != nil {
			return nil, err
		}
		if err := checkGoVersion(pkg.Module); err != nil {
			return nil, err
		}
		e.packages = append(e.packages, pkg)
		e.pkgMeta[pkg.ImportPath] = pkgMeta{
			dir:          pkg.Dir,
			hasTests:     len(pkg.TestGoFiles) > 0 || len(pkg.XTestGoFiles) > 0,
			hasCgo:       len(pkg.CgoFiles) > 0,
			testGoFiles:  pkg.TestGoFiles,
			xtestGoFiles: pkg.XTestGoFiles,
		}
		for _, f := range append(append([]string{}, pkg.GoFiles...), pkg.CgoFiles...) {
			path := filepath.Join(pkg.Dir, f)
			files = append(files, path)
			e.importPaths[path] = pkg.ImportPath
		}
	}
	return files, ctx.Err()
}

// --- //offby:skip directive support ---

type skipInfo struct {
	lines  map[int]bool
	ranges []lineRange
}

type lineRange struct {
	start, end int
}

func buildSkipInfo(fset *token.FileSet, file *ast.File, src []byte) *skipInfo {
	si := &skipInfo{
		lines: make(map[int]bool),
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Doc == nil {
			continue
		}
		for _, c := range fn.Doc.List {
			if strings.Contains(c.Text, "offby:skip") {
				start := fset.PositionFor(fn.Pos(), false).Line
				end := fset.PositionFor(fn.End(), false).Line
				si.ranges = append(si.ranges, lineRange{start, end})
				break
			}
		}
	}

	blockRanges := buildBlockRanges(fset, file)
	commentOnlyLines := buildCommentOnlyLines(fset, file, src)

	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if !strings.Contains(c.Text, "offby:skip") {
				continue
			}
			line := fset.PositionFor(c.Pos(), false).Line
			si.lines[line] = true

			target := line
			if commentOnlyLines[line] {
				target = fset.PositionFor(c.End(), false).Line + 1
				for commentOnlyLines[target] {
					target++
				}
				si.lines[target] = true
			}
			if r, ok := blockRanges[target]; ok {
				si.ranges = append(si.ranges, r)
			}
		}
	}

	si.ranges = append(si.ranges, buildConstRanges(fset, file)...)

	return si
}

func isStandaloneComment(fset *token.FileSet, pos token.Pos, src []byte) bool {
	tf := fset.File(pos)
	if tf == nil {
		return false
	}
	lineStart := tf.Offset(tf.LineStart(tf.PositionFor(pos, false).Line))
	commentStart := tf.Offset(pos)
	return len(bytes.TrimSpace(src[lineStart:commentStart])) == 0
}

func buildCommentOnlyLines(fset *token.FileSet, file *ast.File, src []byte) map[int]bool {
	lines := make(map[int]bool)
	tf := fset.File(file.Pos())
	if tf == nil { //offby:skip
		return lines
	}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if !isStandaloneComment(fset, c.Pos(), src) {
				continue
			}
			startLine := fset.PositionFor(c.Pos(), false).Line
			if strings.HasPrefix(c.Text, "//") {
				lines[startLine] = true
				continue
			}
			endLine := fset.PositionFor(c.End(), false).Line
			endOffset := tf.Offset(c.End())
			tail, _, _ := bytes.Cut(src[endOffset:], []byte{'\n'})
			if len(bytes.TrimSpace(tail)) == 0 {
				for l := startLine; l <= endLine; l++ {
					lines[l] = true
				}
			}
		}
	}
	return lines
}

func buildConstRanges(fset *token.FileSet, file *ast.File) []lineRange {
	var ranges []lineRange
	ast.Inspect(file, func(n ast.Node) bool {
		decl, ok := n.(*ast.GenDecl)
		if !ok || decl.Tok != token.CONST {
			return true
		}
		start := fset.PositionFor(decl.Pos(), false).Line
		end := fset.PositionFor(decl.End(), false).Line
		ranges = append(ranges, lineRange{start, end})
		return true
	})
	return ranges
}

func buildBlockRanges(fset *token.FileSet, file *ast.File) map[int]lineRange {
	ranges := make(map[int]lineRange)
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		var start, end token.Pos
		switch n := n.(type) {
		case *ast.IfStmt:
			start, end = n.Pos(), n.End()
		case *ast.ForStmt:
			start, end = n.Pos(), n.End()
		case *ast.RangeStmt:
			start, end = n.Pos(), n.End()
		case *ast.SwitchStmt:
			start, end = n.Pos(), n.End()
		case *ast.TypeSwitchStmt:
			start, end = n.Pos(), n.End()
		case *ast.SelectStmt:
			start, end = n.Pos(), n.End()
		case *ast.FuncLit:
			start, end = n.Pos(), n.End()
		default:
			return true
		}
		line := fset.PositionFor(start, false).Line
		endLine := fset.PositionFor(end, false).Line
		if prev, exists := ranges[line]; !exists || endLine > prev.end { //offby:skip
			ranges[line] = lineRange{line, endLine}
		}
		return true
	})
	return ranges
}

func (si *skipInfo) shouldSkip(line int) bool {
	if si.lines[line] {
		return true
	}
	for _, r := range si.ranges {
		if line >= r.start && line <= r.end {
			return true
		}
	}
	return false
}

func extractSourceLine(fset *token.FileSet, file *ast.File, src []byte, line int) string {
	tf := fset.File(file.Pos())
	if tf == nil || line < 1 || line > tf.LineCount() {
		return ""
	}
	start := tf.Offset(tf.LineStart(line))
	raw, _, _ := bytes.Cut(src[start:], []byte{'\n'})
	return strings.TrimSuffix(string(raw), "\r")
}
