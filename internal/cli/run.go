// Package cli implements the offby command-line interface.
package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/fchimpan/offby/internal/linter"
	"github.com/fchimpan/offby/internal/report"
)

var (
	ErrGapsFound       = errors.New("test linter found gaps")
	ErrInvalidConfig   = errors.New("invalid config")
	ErrDiscovery       = errors.New("error discovering checks")
	ErrDiff            = errors.New("diff parse error")
	ErrInstrumentation = errors.New("instrumentation error")
	ErrBuild           = errors.New("build error")
	ErrBaseline        = errors.New("baseline test run failed (tests fail unmodified)")
	ErrInterrupted     = errors.New("interrupted")
	ErrChecks          = errors.New("check execution failed")
	ErrOutput          = errors.New("output error")
)

// Set via ldflags at build time; resolveVersion falls back to debug.ReadBuildInfo for go install.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// ExitCode maps a Run error to the process exit status.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, ErrInterrupted) {
		return 130
	}
	if errors.Is(err, ErrOutput) || errors.Is(err, ErrChecks) || errors.Is(err, ErrBaseline) {
		return 2
	}
	if errors.Is(err, ErrGapsFound) {
		return 1
	}
	return 2
}

func resolveVersion() (v, c, d string) {
	v, c, d = version, commit, date
	if v != "dev" {
		return
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		v = info.Main.Version
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			if len(s.Value) > 7 {
				c = s.Value[:7]
			} else {
				c = s.Value
			}
		case "vcs.time":
			d = s.Value
		}
	}
	return
}

// Run parses CLI arguments and executes the offby test linter pipeline.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("offby", flag.ContinueOnError)
	fs.SetOutput(stderr)

	showVersion := fs.Bool("version", false, "print version and exit")
	workers := fs.Int("workers", runtime.NumCPU(), "max parallel package builds / test processes")
	timeout := fs.Duration("timeout", 30*time.Second, "per-check test timeout ceiling")
	countFlag := fs.Int("count", 1, "run each test n times (setting -count=1 explicitly disables test caching)")
	verbose := fs.Bool("v", false, "show every check result, code snippet, and test output")
	runFlag := fs.String("run", "", "regexp to pass to go test -run")
	tagsFlag := fs.String("tags", "", "comma-separated build tags to pass to go list and go test")
	shortFlag := fs.Bool("short", false, "pass -test.short to test binaries")
	formatFlag := fs.String("format", "", "output format: lint, json, github, sarif (default: lint)")
	jsonOutput := fs.Bool("json", false, "shorthand for -format json")
	cover := fs.Bool("cover", false, "report boundary coverage and stop after baseline")
	dryRun := fs.Bool("dry-run", false, "list discovered checks without running tests")
	issuesExitCode := fs.Int("issues-exit-code", 1, "exit code for test gaps or a missed threshold (0 or 1)")
	threshold := fs.Float64("threshold", 0, "minimum verified percentage (0-100, 0 = any gap fails)")
	skipErrPropagation := fs.Bool("skip-err-propagation", true, "skip simple error propagation patterns (if err != nil { return err })")
	diffBase := fs.String("diff", "", "only lint lines changed relative to this git ref (e.g., origin/main)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	timeoutExplicit := false
	thresholdExplicit := false
	countExplicit := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "threshold":
			thresholdExplicit = true
		case "timeout":
			timeoutExplicit = true
		case "count":
			countExplicit = true
		}
	})

	if *issuesExitCode != 0 && *issuesExitCode != 1 {
		return fmt.Errorf("%w: -issues-exit-code must be 0 or 1, got %d", ErrInvalidConfig, *issuesExitCode)
	}

	v, c, d := resolveVersion()
	if *showVersion {
		if c != "none" {
			_, err := fmt.Fprintf(stdout, "offby %s (commit: %s, built: %s)\n", v, c, d)
			return err
		}
		_, err := fmt.Fprintf(stdout, "offby %s\n", v)
		return err
	}

	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}

	cfg := Config{
		Patterns:           patterns,
		Workers:            *workers,
		Timeout:            *timeout,
		AutoTimeout:        !timeoutExplicit,
		Count:              *countFlag,
		CountExplicit:      countExplicit,
		Verbose:            *verbose,
		Run:                *runFlag,
		Tags:               *tagsFlag,
		Short:              *shortFlag,
		Format:             report.Format(*formatFlag),
		JSON:               *jsonOutput,
		DryRun:             *dryRun,
		Cover:              *cover,
		ThresholdExplicit:  thresholdExplicit,
		Threshold:          *threshold,
		SkipErrPropagation: *skipErrPropagation,
		Diff:               *diffBase,
		Version:            v,
	}

	err := run(ctx, cfg, stdout, stderr)
	if *issuesExitCode == 0 && ExitCode(err) == 1 {
		return nil
	}
	return err
}

func baselineErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	return fmt.Errorf("%w: %w", ErrBaseline, err)
}

func run(ctx context.Context, cfg Config, stdout, stderr io.Writer) (retErr error) {
	defer func() {
		if ctx.Err() != nil && !errors.Is(retErr, ErrInterrupted) {
			retErr = errors.Join(retErr, ErrInterrupted)
		}
	}()
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	if err := ValidateConfig(cfg); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current working directory: %w", err)
	}

	targets, err := ParseTargets(cfg.Patterns, cwd)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	var cl ChangedLines
	if cfg.Diff != "" { //offby:skip
		cl, err = ParseGitDiffContext(ctx, cfg.Diff)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrDiff, err)
		}
	}

	rules := []linter.Rule{&linter.ComparisonRule{}}
	if !cfg.Cover {
		rules = append(rules, &linter.EqualityRule{SkipErrPropagation: cfg.SkipErrPropagation})
	}
	eng := linter.NewEngine(targets.PackagePatterns, rules...)
	eng.SetBuildTags(cfg.Tags)
	if cl != nil { //offby:skip
		eng.SetFileFilter(cl.FileMatcher())
	}

	points, err := eng.DiscoverAllContext(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDiscovery, err)
	}

	if targets.HasFileTargets() {
		points = targets.FilterPoints(points)
	}

	rep := report.NewReporter(cfg.ReportOptions(), stdout, stderr, cwd)
	defer func() {
		if err := rep.Err(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("%w: write output: %w", ErrOutput, err))
		}
	}()

	if cl != nil {
		before := len(points)
		points = FilterChangedPoints(points, cl)
		fmt.Fprintf(rep.Info(), "offby: diff mode: filtered to %d of %d checks (changed vs %s)\n", len(points), before, cfg.Diff)
	}

	if cfg.DryRun {
		rep.DryRun(points)
		return nil
	}

	if len(points) == 0 {
		if cfg.Cover {
			rep.Coverage(&linter.CoverageSummary{})
			return nil
		}
		rep.NoChecks()
		return nil
	}

	fmt.Fprintf(rep.Info(), "offby: discovered %d checks\n", len(points))

	runStart := time.Now()
	cs := openCacheSession(cfg, eng, rep.Info())
	defer cs.Close()

	pointsByPkg := make(map[string][]linter.CheckPoint)
	var pkgOrder []string
	for _, pt := range points {
		if _, seen := pointsByPkg[pt.ImportPath]; !seen {
			pkgOrder = append(pkgOrder, pt.ImportPath)
		}
		pointsByPkg[pt.ImportPath] = append(pointsByPkg[pt.ImportPath], pt)
	}
	sort.Strings(pkgOrder)

	cs.preparePreBuildIDs(ctx, pkgOrder)

	cachedVerifyByPkg := make(map[string][]linter.Result)
	cachedCoverByPkg := make(map[string][]linter.CoverageResult)

	var uncachedPoints []linter.CheckPoint
	for _, imp := range pkgOrder {
		pkgPts := pointsByPkg[imp]
		if cfg.Cover {
			if covRes, hit := cs.tryPreBuildCover(imp, pkgPts); hit {
				cachedCoverByPkg[imp] = covRes
				continue
			}
		} else {
			if verRes, hit := cs.tryPreBuildVerify(imp, pkgPts); hit {
				cachedVerifyByPkg[imp] = verRes
				continue
			}
		}
		uncachedPoints = append(uncachedPoints, pkgPts...)
	}

	var pkgs map[string]*linter.InstrumentedPackage
	if len(uncachedPoints) > 0 {
		fmt.Fprintf(rep.Info(), "offby: instrumenting packages...\n")
		pkgs, err = eng.InstrumentAll(uncachedPoints)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInstrumentation, err)
		}
		defer linter.CleanupInstrumented(pkgs)

		fmt.Fprintf(rep.Info(), "offby: building test binaries...\n")
		if err := eng.BuildTestBinaries(ctx, pkgs, cfg.Workers); err != nil {
			return fmt.Errorf("%w: %w", ErrBuild, err)
		}

		for _, imp := range pkgOrder {
			pkg, exists := pkgs[imp]
			if !exists {
				continue
			}
			id2, info, hasID2 := cs.computeAndRecordPostBuildID(pkg)
			if !hasID2 {
				continue
			}
			hit := false
			if cfg.Cover {
				if covRes, ok := cs.loadCoverFromID(info, id2, pkg.Checks); ok {
					cachedCoverByPkg[imp] = covRes
					hit = true
				}
			} else {
				if verRes, ok := cs.loadVerifyFromID(info, id2, pkg.Checks); ok {
					cachedVerifyByPkg[imp] = verRes
					hit = true
				}
			}
			if hit {
				if pkg.TempDir != "" { //offby:skip
					_ = os.RemoveAll(pkg.TempDir)
					pkg.TempDir = ""
				}
				delete(pkgs, imp)
			}
		}

		for _, imp := range pkgOrder {
			pkg, exists := pkgs[imp]
			if !exists || !pkg.NoTests {
				continue
			}
			if cfg.Cover {
				fmt.Fprintf(rep.Info(), "offby: package %s has no test files\n", pkg.ImportPath)
			} else {
				fmt.Fprintf(rep.Info(), "offby: package %s has no test files (%d checks unverified)\n", pkg.ImportPath, len(pkg.Checks))
			}
		}
	}

	runCfg := linter.RunnerConfig{
		Workers:             cfg.Workers,
		Timeout:             cfg.Timeout,
		AutoTimeout:         cfg.AutoTimeout,
		Count:               cs.effectiveCount,
		Run:                 cfg.Run,
		Short:               cfg.Short,
		SkipRouteCollection: cfg.Cover,
		CollectTestLog:      cs.enabled(),
	}

	if len(pkgs) > 0 {
		fmt.Fprintf(rep.Info(), "offby: verifying baseline (tests must pass unmodified)...\n")
		if err := linter.VerifyBaseline(ctx, pkgs, runCfg); err != nil {
			return baselineErr(ctx, err)
		}
	}

	if cfg.Cover {
		if ctx.Err() != nil {
			return ErrInterrupted
		}
		summary, err := collectAndSaveCoverage(ctx, pkgs, pkgOrder, cachedCoverByPkg, cs)
		if err != nil {
			return err
		}
		rep.Coverage(summary)
		return nil
	}

	if len(pkgs) == 0 && ctx.Err() != nil { //offby:skip
		return ErrInterrupted
	}

	totalChecks := len(points)
	baseProgress := rep.ProgressFunc()
	var progMu sync.Mutex
	progDone := 0
	emitProgress := func(res linter.Result) {
		if baseProgress == nil {
			return
		}
		progMu.Lock()
		progDone++
		done := progDone
		progMu.Unlock()
		baseProgress(res, done, totalChecks)
	}

	if ctx.Err() == nil { //offby:skip
		for _, imp := range pkgOrder {
			for _, res := range cachedVerifyByPkg[imp] {
				emitProgress(res)
			}
		}
	}

	var freshByPkg map[string][]linter.Result
	if len(pkgs) > 0 {
		fmt.Fprintf(rep.Info(), "offby: running checks with %d workers, %s timeout ceiling\n", cfg.Workers, cfg.Timeout)
		var wrappedProgress linter.ProgressFunc
		if baseProgress != nil {
			wrappedProgress = func(res linter.Result, _, _ int) {
				emitProgress(res)
			}
		}
		freshSummary := linter.RunInstrumented(ctx, pkgs, runCfg, wrappedProgress)
		freshByPkg = make(map[string][]linter.Result, len(pkgs))
		for _, res := range freshSummary.Results {
			freshByPkg[res.Point.ImportPath] = append(freshByPkg[res.Point.ImportPath], res)
		}
		if ctx.Err() == nil { //offby:skip
			cs.savePassingPackages(ctx, pkgs, pkgOrder, freshByPkg)
		}
	}

	summary := mergeVerificationSummary(pkgOrder, cachedVerifyByPkg, freshByPkg, time.Since(runStart))
	rep.Summary(summary)

	if ctx.Err() != nil {
		fmt.Fprintf(rep.Info(), "offby: interrupted; %d checks were not run\n", summary.Canceled)
		return ErrInterrupted
	}

	return evaluateSummary(summary, cfg.Threshold)
}

func collectAndSaveCoverage(
	ctx context.Context,
	pkgs map[string]*linter.InstrumentedPackage,
	pkgOrder []string,
	cachedByPkg map[string][]linter.CoverageResult,
	cs *cacheSession,
) (*linter.CoverageSummary, error) {
	freshByPkg := make(map[string][]linter.CoverageResult, len(pkgs))
	if len(pkgs) > 0 { //offby:skip -- 0-iteration fast path when all packages hit cache
		fresh, err := linter.CollectCoverage(pkgs)
		if err != nil {
			return nil, err
		}
		for _, r := range fresh.Results {
			freshByPkg[r.Point.ImportPath] = append(freshByPkg[r.Point.ImportPath], r)
		}
		cs.saveCoveragePackages(ctx, pkgs, pkgOrder, freshByPkg)
	}

	merged := &linter.CoverageSummary{Results: []linter.CoverageResult{}}
	for _, imp := range pkgOrder {
		merged.Results = append(merged.Results, cachedByPkg[imp]...)
		merged.Results = append(merged.Results, freshByPkg[imp]...)
	}
	slices.SortFunc(merged.Results, func(x, y linter.CoverageResult) int {
		a, b := x.Point, y.Point
		return cmp.Or(
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(a.ImportPath, b.ImportPath),
		)
	})
	merged.Total = len(merged.Results)
	for _, r := range merged.Results {
		if r.Boundary != nil && r.Boundary.Status == "covered" { //offby:skip -- r.Boundary is non-nil invariant
			merged.Covered++
		}
	}
	return merged, nil
}

func mergeVerificationSummary(
	pkgOrder []string,
	cachedByPkg, freshByPkg map[string][]linter.Result,
	elapsed time.Duration,
) *linter.Summary {
	var all []linter.Result
	for _, imp := range pkgOrder {
		all = append(all, cachedByPkg[imp]...)
		all = append(all, freshByPkg[imp]...)
	}
	s := &linter.Summary{
		Total:    len(all),
		Duration: elapsed,
		Results:  all,
	}
	for _, r := range all {
		if r.Cached {
			s.Cached++
		}
		switch {
		case r.Canceled:
			s.Canceled++
		case r.Err != nil:
			s.Errors++
		case r.TimedOut:
			s.TimedOut++
		case r.Passed:
			s.Passed++
		default:
			s.Gaps++
		}
	}
	return s
}

func evaluateSummary(summary *linter.Summary, threshold float64) error {
	if summary.Canceled > 0 {
		return ErrInterrupted
	}
	if summary.Errors > 0 {
		return ErrChecks
	}
	if threshold > 0 {
		if report.CalcVerifiedRate(summary) < threshold {
			return ErrGapsFound
		}
		return nil
	}
	if summary.Gaps > 0 {
		return ErrGapsFound
	}
	return nil
}
