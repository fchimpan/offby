package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/fchimpan/offby/internal/cache"
	"github.com/fchimpan/offby/internal/linter"
)

//offby:skip
var currentExecutableDigest = sync.OnceValue(func() cache.ActionID {
	h := cache.NewHash("offbyExecutable")
	if exe, err := os.Executable(); err == nil && exe != "" {
		if sum, herr := cache.HashFileSHA256(exe); herr == nil {
			h.Write(sum[:])
			return h.Sum()
		}
	}
	v, c, d := resolveVersion()
	fmt.Fprintf(h, "fallback %s %s %s\n", v, c, d)
	if info, ok := debug.ReadBuildInfo(); ok {
		fmt.Fprintf(h, "buildinfo %s\n", info.String())
	}
	return h.Sum()
})

type cacheSession struct {
	cfg            Config
	eng            *linter.Engine
	dc             *cache.DiskCache
	debugOut       io.Writer
	effectiveCount int
	disabled       bool
	localIDs       map[string]cache.ActionID
	id1s           map[string]cache.ActionID
	id2s           map[string]cache.ActionID
}

func openCacheSession(cfg Config, eng *linter.Engine, infoOut io.Writer) *cacheSession {
	cs := &cacheSession{
		cfg:            cfg,
		eng:            eng,
		effectiveCount: cfg.EffectiveCount(),
		localIDs:       make(map[string]cache.ActionID),
		id1s:           make(map[string]cache.ActionID),
		id2s:           make(map[string]cache.ActionID),
	}
	goEnv := eng.GoEnv()
	envOpts, envErr := cache.ResolveEnv(goEnv.GOCACHE)
	if envOpts.DebugTest {
		cs.debugOut = infoOut
	}

	if cfg.DryRun { //offby:skip -- dry-run returns before openCacheSession
		cs.disabled = true
		return cs
	}
	if cfg.CountExplicit {
		cs.disabled = true
		cs.debugf("testcache: caching disabled by -count=%d\n", cs.effectiveCount)
		return cs
	}
	goflags := os.Getenv("GOFLAGS")
	if goflags == "" { //offby:skip -- fallback to `go env GOFLAGS` when unset in process env
		goflags = goEnv.GOFLAGS
	}
	if n, explicit := cache.GOFLAGSDisablesCache(goflags); explicit {
		cs.effectiveCount = n
		cs.disabled = true
		cs.debugf("testcache: caching disabled by GOFLAGS (-count=%d)\n", n)
		return cs
	}
	if envErr != nil || envOpts.Dir == "" || envOpts.Dir == "off" { //offby:skip
		cs.disabled = true
		cs.debugf("testcache: caching disabled (dir=%q err=%v)\n", envOpts.Dir, envErr)
		return cs
	}

	dc, err := cache.Open(envOpts.Dir, envOpts.ExpireTime, envOpts.Verify)
	if err != nil { //offby:skip -- graceful fallback when cache directory is read-only
		cs.disabled = true
		cs.debugf("testcache: failed to open cache at %s: %v\n", envOpts.Dir, err)
		return cs
	}
	cs.dc = dc
	return cs
}

func (cs *cacheSession) enabled() bool {
	return !cs.disabled && cs.dc != nil //offby:skip
}

func (cs *cacheSession) Close() {
	if cs.dc != nil {
		_ = cs.dc.Close()
	}
}

func (cs *cacheSession) debugf(format string, args ...any) {
	if cs.debugOut != nil {
		fmt.Fprintf(cs.debugOut, format, args...)
	}
}

func (cs *cacheSession) modeFlagsDigest() cache.ActionID {
	h := cache.NewHash("modeFlags")
	mode := "verify"
	if cs.cfg.Cover {
		mode = "cover"
	}
	fmt.Fprintf(h, "mode=%s\n", mode)
	if !cs.cfg.Cover { //offby:skip
		fmt.Fprintf(h, "skipErrPropagation=%t\n", cs.cfg.SkipErrPropagation)
	}
	fmt.Fprintf(h, "tags=%q\ntest.failfast=true\ntest.short=%t\ntest.run=%q\n",
		cs.cfg.Tags, cs.cfg.Short, cs.cfg.Run)
	return h.Sum()
}

func (cs *cacheSession) localDigestFor(importPath string) (cache.ActionID, linter.PackageCacheInfo, bool) {
	info, ok := cs.eng.PackageCacheInfo(importPath)
	if !ok || info.Root == "" || !info.HasTests { //offby:skip
		return cache.ActionID{}, info, false
	}
	if id, cached := cs.localIDs[importPath]; cached { //offby:skip
		return id, info, true
	}
	localHashes := make([]cache.LocalFileHash, 0, len(info.LocalFiles))
	for _, name := range info.LocalFiles {
		abs := filepath.Join(info.Dir, name)
		data := cs.eng.SourceBytes(abs)
		var sum [sha256.Size]byte
		if data != nil { //offby:skip -- reuse already-read discovery buffer before reading from disk
			sum = sha256.Sum256(data)
		} else {
			var err error
			sum, err = cache.HashFileSHA256(abs)
			if err != nil { //offby:skip
				return cache.ActionID{}, info, false
			}
		}
		localHashes = append(localHashes, cache.LocalFileHash{Name: name, SHA256: sum})
	}
	ge := cs.eng.GoEnv()
	spec := cache.PackageSpec{
		ExeID:      currentExecutableDigest(),
		FlagsID:    cs.modeFlagsDigest(),
		GoEnvTuple: fmt.Sprintf("%q %q %q %q %q", ge.GOVERSION, ge.GOOS, ge.GOARCH, ge.CGO_ENABLED, ge.GOEXPERIMENT),
		ImportPath: info.ImportPath,
		Dir:        info.Dir,
		Root:       info.Root,
		GoVersion:  info.GoVersion,
		LocalFiles: localHashes,
	}
	id := cache.LocalDigest(spec)
	cs.localIDs[importPath] = id
	return id, info, true
}

// preparePreBuildIDs checks which packages have a previously cached LocalDigest in 0 subprocesses,
// and resolves `go list -e -deps -test -export` BuildIDs only for those candidate packages.
func (cs *cacheSession) preparePreBuildIDs(ctx context.Context, pkgOrder []string) {
	if !cs.enabled() {
		return
	}
	var candidates []string
	for _, imp := range pkgOrder {
		localID, _, ok := cs.localDigestFor(imp)
		if ok && cs.dc.HasKnownLocal(localID) {
			candidates = append(candidates, imp)
		}
	}
	if len(candidates) == 0 {
		return
	}
	if err := cs.eng.ResolveTestBuildIDs(ctx, candidates); err != nil { //offby:skip
		cs.debugf("testcache: resolve test build IDs failed: %v\n", err)
		return
	}
	for _, imp := range candidates {
		info, ok := cs.eng.PackageCacheInfo(imp)
		if ok && info.TestDepsComplete && info.TestMainBuildID != "" { //offby:skip
			id1 := cache.PreBuildActionID(cs.localIDs[imp], info.TestMainBuildID, info.TestDepBuildIDs)
			cs.id1s[imp] = id1
			cs.debugf("testcache: %s: pre-build ID => %x\n", imp, id1)
		}
	}
}

func (cs *cacheSession) tryPreBuildVerify(imp string, points []linter.CheckPoint) ([]linter.Result, bool) {
	id1 := cs.id1s[imp]
	if !cs.enabled() || id1 == (cache.ActionID{}) { //offby:skip
		return nil, false
	}
	info, _ := cs.eng.PackageCacheInfo(imp)
	return cs.loadVerifyFromID(info, id1, points)
}

func (cs *cacheSession) tryPreBuildCover(imp string, points []linter.CheckPoint) ([]linter.CoverageResult, bool) {
	id1 := cs.id1s[imp]
	if !cs.enabled() || id1 == (cache.ActionID{}) { //offby:skip
		return nil, false
	}
	info, _ := cs.eng.PackageCacheInfo(imp)
	return cs.loadCoverFromID(info, id1, points)
}

func (cs *cacheSession) computeAndRecordPostBuildID(pkg *linter.InstrumentedPackage) (cache.ActionID, linter.PackageCacheInfo, bool) {
	if !cs.enabled() || pkg == nil || pkg.NoTests || pkg.BinaryPath == "" { //offby:skip
		return cache.ActionID{}, linter.PackageCacheInfo{}, false
	}
	info, ok := cs.eng.PackageCacheInfo(pkg.ImportPath)
	if !ok || info.Root == "" { //offby:skip
		return cache.ActionID{}, info, false
	}
	binSum, err := cache.HashFileSHA256(pkg.BinaryPath)
	if err != nil { //offby:skip
		return cache.ActionID{}, info, false
	}
	keys := makeCheckKeys(info.Dir, pkg.Checks)
	id2 := cache.PostBuildActionID(currentExecutableDigest(), cs.modeFlagsDigest(), info.ImportPath, info.Dir, info.Root, binSum, keys)
	cs.id2s[pkg.ImportPath] = id2
	return id2, info, true
}

func (cs *cacheSession) loadVerifyFromID(info linter.PackageCacheInfo, id cache.ActionID, points []linter.CheckPoint) ([]linter.Result, bool) {
	entries, ok := cs.dc.LookupVerify(info.Dir, info.Root, id, makeCheckKeys(info.Dir, points))
	if !ok {
		return nil, false
	}
	results := make([]linter.Result, len(points))
	for i, pt := range points {
		e := entries[i]
		res := linter.Result{
			Point:    pt,
			Passed:   e.Passed,
			TimedOut: e.TimedOut,
			Cached:   true,
			Output:   e.Output,
		}
		if e.HasBoundary {
			res.Boundary = &linter.Boundary{
				LHS:    pt.LHSExpr,
				RHS:    pt.RHSExpr,
				Status: e.BoundaryStatus,
			}
		}
		results[i] = res
	}
	cs.debugf("testcache: %s: hit (%d checks)\n", info.ImportPath, len(results))
	return results, true
}

func (cs *cacheSession) loadCoverFromID(info linter.PackageCacheInfo, id cache.ActionID, points []linter.CheckPoint) ([]linter.CoverageResult, bool) {
	entries, ok := cs.dc.LookupCover(info.Dir, info.Root, id, makeCheckKeys(info.Dir, points))
	if !ok {
		return nil, false
	}
	results := make([]linter.CoverageResult, len(points))
	for i, pt := range points {
		e := entries[i]
		b := &linter.Boundary{
			Status: e.Status,
			Hint:   e.Hint,
			LHS:    pt.LHSExpr,
			RHS:    pt.RHSExpr,
		}
		if e.Less != nil {
			b.Less = &linter.OperandPair{LHS: e.Less.LHS, RHS: e.Less.RHS}
		}
		if e.Greater != nil {
			b.Greater = &linter.OperandPair{LHS: e.Greater.LHS, RHS: e.Greater.RHS}
		}
		if len(e.Tests) > 0 { //offby:skip
			b.Tests = make([]linter.TestSite, len(e.Tests))
			for j, s := range e.Tests {
				file := s.File
				if file != "" && !filepath.IsAbs(file) { //offby:skip
					file = filepath.Join(info.Dir, filepath.FromSlash(file))
				}
				b.Tests[j] = linter.TestSite{Test: s.Test, File: file, Line: s.Line}
			}
		}
		results[i] = linter.CoverageResult{Point: pt, Boundary: b}
	}
	cs.debugf("testcache: %s: cover hit (%d checks)\n", info.ImportPath, len(results))
	return results, true
}

func (cs *cacheSession) ensurePreBuildIDsForSave(ctx context.Context, importPaths []string) {
	if !cs.enabled() || len(importPaths) == 0 {
		return
	}
	var missing []string
	for _, imp := range importPaths {
		if cs.id1s[imp] == (cache.ActionID{}) {
			if _, _, ok := cs.localDigestFor(imp); ok {
				missing = append(missing, imp)
			}
		}
	}
	if len(missing) == 0 {
		return
	}
	if err := cs.eng.ResolveTestBuildIDs(ctx, missing); err != nil { //offby:skip
		return
	}
	for _, imp := range missing {
		info, ok := cs.eng.PackageCacheInfo(imp)
		if ok && info.TestDepsComplete && info.TestMainBuildID != "" { //offby:skip
			cs.id1s[imp] = cache.PreBuildActionID(cs.localIDs[imp], info.TestMainBuildID, info.TestDepBuildIDs)
		}
	}
}

func (cs *cacheSession) savePassingPackages(ctx context.Context, pkgs map[string]*linter.InstrumentedPackage, pkgOrder []string, freshByPkg map[string][]linter.Result) {
	if !cs.enabled() {
		return
	}
	var eligible []string
	for _, imp := range pkgOrder {
		pkg, ok := pkgs[imp]
		if !ok || pkg.NoTests {
			continue
		}
		res := freshByPkg[imp]
		if len(res) == 0 || !allChecksVerified(res) {
			continue
		}
		eligible = append(eligible, imp)
	}
	cs.ensurePreBuildIDsForSave(ctx, eligible)

	for _, imp := range eligible {
		pkg := pkgs[imp]
		testlog, ok := pkg.MergedTestLog()
		if !ok {
			cs.debugf("testcache: %s: skipping save (incomplete testlog or deadline timeout)\n", imp)
			continue
		}
		info, _ := cs.eng.PackageCacheInfo(imp)
		res := freshByPkg[imp]
		entries := make([]cache.VerifyEntry, len(res))
		for i, r := range res {
			ve := cache.VerifyEntry{
				Key:      makeCheckKey(info.Dir, r.Point),
				Passed:   r.Passed,
				TimedOut: r.TimedOut,
				Output:   r.Output,
			}
			if r.Boundary != nil {
				ve.HasBoundary = true
				ve.BoundaryStatus = r.Boundary.Status
			}
			entries[i] = ve
		}
		if err := cs.dc.SaveVerify(info.Dir, info.Root, cs.localIDs[imp], cs.id1s[imp], cs.id2s[imp], testlog, entries); err != nil { //offby:skip
			cs.debugf("testcache: %s: skipping save (%v)\n", imp, err)
		}
	}
}

func (cs *cacheSession) saveCoveragePackages(ctx context.Context, pkgs map[string]*linter.InstrumentedPackage, pkgOrder []string, freshByPkg map[string][]linter.CoverageResult) {
	if !cs.enabled() {
		return
	}
	var eligible []string
	for _, imp := range pkgOrder {
		pkg, ok := pkgs[imp]
		if !ok || pkg.NoTests || len(freshByPkg[imp]) == 0 {
			continue
		}
		eligible = append(eligible, imp)
	}
	cs.ensurePreBuildIDsForSave(ctx, eligible)

	for _, imp := range eligible {
		pkg := pkgs[imp]
		testlog, ok := pkg.MergedTestLog()
		if !ok { //offby:skip
			continue
		}
		info, _ := cs.eng.PackageCacheInfo(imp)
		var entries []cache.CoverEntry
		for _, r := range freshByPkg[imp] {
			if r.Boundary == nil { //offby:skip
				continue
			}
			ce := cache.CoverEntry{
				Key:    makeCheckKey(info.Dir, r.Point),
				Status: r.Boundary.Status,
				Hint:   r.Boundary.Hint,
			}
			if r.Boundary.Less != nil {
				ce.Less = &cache.CoverPair{LHS: r.Boundary.Less.LHS, RHS: r.Boundary.Less.RHS}
			}
			if r.Boundary.Greater != nil {
				ce.Greater = &cache.CoverPair{LHS: r.Boundary.Greater.LHS, RHS: r.Boundary.Greater.RHS}
			}
			if len(r.Boundary.Tests) > 0 { //offby:skip
				ce.Tests = make([]cache.CoverSite, len(r.Boundary.Tests))
				for i, s := range r.Boundary.Tests {
					file := s.File
					if file != "" { //offby:skip
						if rel, err := filepath.Rel(info.Dir, file); err == nil && !strings.HasPrefix(rel, "..") { //offby:skip
							file = filepath.ToSlash(rel)
						}
					}
					ce.Tests[i] = cache.CoverSite{Test: s.Test, File: file, Line: s.Line}
				}
			}
			entries = append(entries, ce)
		}
		_ = cs.dc.SaveCover(info.Dir, info.Root, cs.localIDs[imp], cs.id1s[imp], cs.id2s[imp], testlog, entries)
	}
}

func allChecksVerified(results []linter.Result) bool {
	for _, r := range results {
		if r.Canceled || r.Err != nil || (!r.Passed && !r.TimedOut) {
			return false
		}
	}
	return true
}

func makeCheckKeys(pkgDir string, points []linter.CheckPoint) []cache.CheckKey {
	keys := make([]cache.CheckKey, len(points))
	for i, pt := range points {
		keys[i] = makeCheckKey(pkgDir, pt)
	}
	return keys
}

func makeCheckKey(pkgDir string, pt linter.CheckPoint) cache.CheckKey {
	rel := pt.File
	if pkgDir != "" { //offby:skip
		if r, err := filepath.Rel(pkgDir, pt.File); err == nil { //offby:skip
			rel = r
		}
	}
	return cache.CheckKey{
		RelFile:     filepath.ToSlash(rel),
		NodeID:      pt.NodeID,
		Original:    pt.Original.String(),
		Replacement: pt.Replacement.String(),
		RuleName:    pt.RuleName,
	}
}
