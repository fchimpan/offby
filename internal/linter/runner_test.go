package linter

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubSource is a fake test binary whose behavior is switched by the
// OFFBY_STUB environment variable. It is built once in TestMain and
// exec'd by the runner, exercising the real code path (no mocks).
const stubSource = `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func resolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func main() {
	for _, arg := range os.Args[1:] {
		if path, ok := strings.CutPrefix(arg, "-test.testlogfile="); ok && path != "" {
			if content := os.Getenv("OFFBY_STUB_TESTLOG"); content != "" {
				_ = os.WriteFile(path, []byte(content), 0600)
			}
		}
	}
	if tf := os.Getenv("OFFBY_TESTS_FILE"); tf != "" && os.Getenv("OFFBY_STUB_WRITE_TESTS") != "" {
		_ = os.WriteFile(tf, []byte(os.Getenv("OFFBY_STUB_WRITE_TESTS")), 0600)
	}
	if sf := os.Getenv("OFFBY_SITES_FILE"); sf != "" && os.Getenv("OFFBY_STUB_WRITE_SITES") != "" {
		_ = os.WriteFile(sf, []byte(os.Getenv("OFFBY_STUB_WRITE_SITES")), 0600)
	}
	switch os.Getenv("OFFBY_STUB") {
	case "pass":
		os.Exit(0)
	case "fail":
		fmt.Fprintln(os.Stdout, "STUB_FAIL_OUTPUT")
		os.Exit(1)
	case "sleep":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "cwd":
		wd, _ := os.Getwd()
		want := os.Getenv("OFFBY_STUB_WANT_DIR")
		if resolve(wd) != resolve(want) {
			fmt.Fprintf(os.Stderr, "cwd mismatch: got %q want %q\n", wd, want)
			os.Exit(1)
		}
		os.Exit(0)
	case "echoid":
		got := os.Getenv("OFFBY_ID")
		want := os.Getenv("OFFBY_STUB_WANT_ID")
		if got != want {
			fmt.Fprintf(os.Stderr, "id mismatch: got %q want %q\n", got, want)
			os.Exit(1)
		}
		os.Exit(0)
	case "loop":
		if os.Getenv("OFFBY_STUB_LOG") != "" {
			fmt.Fprintln(os.Stdout, os.Getenv("OFFBY_STUB_LOG"))
		}
		if lf := os.Getenv("OFFBY_LOOP_FILE"); lf != "" {
			_ = os.WriteFile(lf, []byte{1}, 0600)
			os.Exit(86)
		}
		os.Exit(0)
	default:
		os.Exit(0)
	}
}
`

// stubBin is the absolute path to the compiled stub binary.
var stubBin string

func TestMain(m *testing.M) {
	os.Exit(buildStubAndRun(m))
}

func buildStubAndRun(m *testing.M) int {
	dir, err := os.MkdirTemp("", "offby-stub-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)

	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module offbystub\n\ngo 1.21\n"), 0644); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stub.go"), []byte(stubSource), 0644); err != nil {
		panic(err)
	}

	stubBin = filepath.Join(dir, "stub")
	cmd := exec.Command("go", "build", "-o", stubBin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		panic("failed to build stub binary: " + err.Error() + "\n" + string(out))
	}

	return m.Run()
}

// want describes the expected classification flags of a single Result.
type want struct {
	killed, timedOut, canceled, hasErr bool
}

func checkResult(t *testing.T, r Result, w want) {
	t.Helper()
	if r.Passed != w.killed {
		t.Errorf("Killed = %v, want %v (output=%q, err=%v)", r.Passed, w.killed, r.Output, r.Err)
	}
	if r.TimedOut != w.timedOut {
		t.Errorf("TimedOut = %v, want %v", r.TimedOut, w.timedOut)
	}
	if r.Canceled != w.canceled {
		t.Errorf("Canceled = %v, want %v", r.Canceled, w.canceled)
	}
	if (r.Err != nil) != w.hasErr {
		t.Errorf("Err = %v, want hasErr=%v", r.Err, w.hasErr)
	}
}

// checkSummarySingle asserts the summary counts of a run that produced
// exactly one result classified according to w.
func checkSummarySingle(t *testing.T, s *Summary, w want) {
	t.Helper()
	if s.Total != 1 {
		t.Errorf("Total = %d, want 1", s.Total)
	}
	var exp Summary
	switch {
	case w.canceled:
		exp.Canceled = 1
	case w.hasErr:
		exp.Errors = 1
	case w.timedOut:
		exp.TimedOut = 1
	case w.killed:
		exp.Passed = 1
	default:
		exp.Gaps = 1
	}
	if s.Passed != exp.Passed || s.Gaps != exp.Gaps || s.TimedOut != exp.TimedOut || s.Errors != exp.Errors || s.Canceled != exp.Canceled {
		t.Errorf("summary = {K:%d S:%d T:%d E:%d C:%d}, want {K:%d S:%d T:%d E:%d C:%d}",
			s.Passed, s.Gaps, s.TimedOut, s.Errors, s.Canceled,
			exp.Passed, exp.Gaps, exp.TimedOut, exp.Errors, exp.Canceled)
	}
}

// runPkgs runs RunInstrumented over the given packages, collecting the
// results streamed through the progress callback.
func runPkgs(t *testing.T, ctx context.Context, cfg RunnerConfig, pkgList ...*InstrumentedPackage) (*Summary, []Result) {
	t.Helper()
	pkgs := make(map[string]*InstrumentedPackage, len(pkgList))
	for _, p := range pkgList {
		pkgs[p.ImportPath] = p
	}
	var mu sync.Mutex
	var prog []Result
	summary := RunInstrumented(ctx, pkgs, cfg, func(r Result, done, total int) {
		mu.Lock()
		prog = append(prog, r)
		mu.Unlock()
	})
	return summary, prog
}

func stubPkg(checkID int) *InstrumentedPackage {
	return &InstrumentedPackage{
		ImportPath: "example.com/stub",
		BinaryPath: stubBin,
		Checks:     []CheckPoint{{CheckID: checkID, File: "/x/lib.go", Line: 1, Column: 1}},
	}
}

// TestRunInstrumented_Classification covers T1-1, T1-2, T1-3, T1-5, T1-7, T1-8.
func TestRunInstrumented_Classification(t *testing.T) {
	tests := []struct {
		name     string
		stub     string
		missing  bool // point BinaryPath at a nonexistent file
		setDir   bool // set pkg.Dir and OFFBY_STUB_WANT_DIR to a temp dir
		wantID   string
		mutestID int
		timeout  time.Duration
		want     want
	}{
		{name: "T1-1_exit1_killed", stub: "fail", mutestID: 1, timeout: 30 * time.Second, want: want{killed: true}},
		{name: "T1-2_exit0_survived", stub: "pass", mutestID: 1, timeout: 30 * time.Second, want: want{}},
		{name: "T1-3_sleep_timeout", stub: "sleep", mutestID: 1, timeout: 200 * time.Millisecond, want: want{timedOut: true}},
		{name: "T1-5_missing_binary_error", stub: "pass", missing: true, mutestID: 1, timeout: 30 * time.Second, want: want{hasErr: true}},
		{name: "T1-7_cwd_is_pkg_dir", stub: "cwd", setDir: true, mutestID: 1, timeout: 30 * time.Second, want: want{}},
		{name: "T1-8_echoid_passes_OFFBY_ID", stub: "echoid", wantID: "42", mutestID: 42, timeout: 30 * time.Second, want: want{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OFFBY_STUB", tt.stub)

			pkg := stubPkg(tt.mutestID)
			if tt.missing {
				pkg.BinaryPath = filepath.Join(t.TempDir(), "does-not-exist")
			}
			if tt.setDir {
				dir := t.TempDir()
				pkg.Dir = dir
				t.Setenv("OFFBY_STUB_WANT_DIR", dir)
			}
			if tt.wantID != "" {
				t.Setenv("OFFBY_STUB_WANT_ID", tt.wantID)
			}

			cfg := RunnerConfig{Workers: 1, Timeout: tt.timeout}
			summary, _ := runPkgs(t, context.Background(), cfg, pkg)

			if len(summary.Results) != 1 {
				t.Fatalf("expected 1 result, got %d", len(summary.Results))
			}
			checkResult(t, summary.Results[0], tt.want)
			checkSummarySingle(t, summary, tt.want)
		})
	}
}

// TestRunInstrumented_CanceledBeforeLaunch covers T1-4: when the parent ctx is
// canceled before RunInstrumented launches any mutant, every result must be
// classified Canceled (not Killed/Survived), and no KILLED result may be
// streamed to the progress callback. Uses Workers=1 with multiple mutants to
// exercise the unlaunched-prefill path.
func TestRunInstrumented_CanceledBeforeLaunch(t *testing.T) {
	t.Setenv("OFFBY_STUB", "pass")

	const n = 3
	var muts []CheckPoint
	for i := 1; i <= n; i++ {
		muts = append(muts, CheckPoint{CheckID: i, File: "/x/lib.go", Line: i})
	}
	pkg := &InstrumentedPackage{ImportPath: "example.com/stub", BinaryPath: stubBin, Checks: muts}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel BEFORE launch

	cfg := RunnerConfig{Workers: 1, Timeout: 30 * time.Second}
	summary, prog := runPkgs(t, ctx, cfg, pkg)

	if summary.Canceled != n {
		t.Errorf("Summary.Canceled = %d, want %d", summary.Canceled, n)
	}
	if summary.Passed != 0 {
		t.Errorf("Summary.Passed = %d, want 0", summary.Passed)
	}
	if summary.Gaps != 0 {
		t.Errorf("Summary.Gaps = %d, want 0", summary.Gaps)
	}
	if len(summary.Results) != n {
		t.Fatalf("expected %d results, got %d", n, len(summary.Results))
	}
	for i, r := range summary.Results {
		if !r.Canceled {
			t.Errorf("result[%d].Canceled = false, want true", i)
		}
		if r.Passed {
			t.Errorf("result[%d].Passed = true, want false", i)
		}
	}
	for _, r := range prog {
		if r.Passed {
			t.Error("progress callback streamed a KILLED result during cancellation")
		}
	}
}

// TestRunInstrumented_NoTests covers T1-6: a package flagged NoTests must not
// be exec'd; its mutants survive with a fixed explanatory Output.
func TestRunInstrumented_NoTests(t *testing.T) {
	t.Setenv("OFFBY_STUB", "fail") // would be KILLED if the binary were exec'd

	pkg := &InstrumentedPackage{
		ImportPath: "example.com/notest",
		BinaryPath: "", // no binary is built for a package without tests
		NoTests:    true,
		Checks:     []CheckPoint{{CheckID: 1, File: "/x/lib.go", Line: 1}},
	}

	cfg := RunnerConfig{Workers: 1, Timeout: 30 * time.Second}
	summary, _ := runPkgs(t, context.Background(), cfg, pkg)

	if len(summary.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(summary.Results))
	}
	r := summary.Results[0]
	if r.Passed {
		t.Error("NoTests mutant must not be killed")
	}
	if r.Output != "package has no test files" {
		t.Errorf("Output = %q, want %q", r.Output, "package has no test files")
	}
	if summary.Gaps != 1 {
		t.Errorf("Summary.Gaps = %d, want 1", summary.Gaps)
	}
}

// TestVerifyBaseline covers T1-9 and T1-10.
func TestVerifyBaseline(t *testing.T) {
	cfg := RunnerConfig{Workers: 2, Timeout: 30 * time.Second}

	t.Run("failing_tests_error_with_import_path_and_output", func(t *testing.T) {
		t.Setenv("OFFBY_STUB", "fail")
		pkg := &InstrumentedPackage{ImportPath: "example.com/failpkg", BinaryPath: stubBin}
		pkgs := map[string]*InstrumentedPackage{pkg.ImportPath: pkg}

		err := VerifyBaseline(context.Background(), pkgs, cfg)
		if err == nil {
			t.Fatal("expected baseline error, got nil")
		}
		if !strings.Contains(err.Error(), "example.com/failpkg") {
			t.Errorf("error should contain import path, got: %v", err)
		}
		if !strings.Contains(err.Error(), "STUB_FAIL_OUTPUT") {
			t.Errorf("error should contain test output, got: %v", err)
		}
	})

	t.Run("passing_tests_return_nil", func(t *testing.T) {
		t.Setenv("OFFBY_STUB", "pass")
		pkg := &InstrumentedPackage{ImportPath: "example.com/passpkg", BinaryPath: stubBin}
		pkgs := map[string]*InstrumentedPackage{pkg.ImportPath: pkg}

		if err := VerifyBaseline(context.Background(), pkgs, cfg); err != nil {
			t.Errorf("expected nil, got %v", err)
		}
	})

	t.Run("no_tests_package_is_skipped", func(t *testing.T) {
		t.Setenv("OFFBY_STUB", "fail") // would error if executed
		pkg := &InstrumentedPackage{ImportPath: "example.com/notestpkg", BinaryPath: stubBin, NoTests: true}
		pkgs := map[string]*InstrumentedPackage{pkg.ImportPath: pkg}

		if err := VerifyBaseline(context.Background(), pkgs, cfg); err != nil {
			t.Errorf("NoTests package must be skipped; got %v", err)
		}
	})

	t.Run("does_not_inherit_OFFBY_ID_from_parent_env", func(t *testing.T) {
		// A user's shell may export OFFBY_ID. The baseline must still run
		// with no mutation active: the runner appends OFFBY_ID=0 (helper IDs
		// are 1-based, so 0 activates nothing) and os/exec keeps the last
		// duplicate. Without that, the inherited value would activate a
		// mutation during the baseline and fake a baseline failure.
		t.Setenv("OFFBY_ID", "7") // pollute the parent environment
		t.Setenv("OFFBY_STUB", "echoid")
		t.Setenv("OFFBY_STUB_WANT_ID", "0")
		pkg := &InstrumentedPackage{ImportPath: "example.com/envpkg", BinaryPath: stubBin}
		pkgs := map[string]*InstrumentedPackage{pkg.ImportPath: pkg}

		if err := VerifyBaseline(context.Background(), pkgs, cfg); err != nil {
			t.Errorf("baseline must neutralize inherited OFFBY_ID; got %v", err)
		}
	})
}

// TestTestArgs covers F12: the in-binary `-test.timeout` must exceed
// cfg.Timeout by a fixed backstop margin (5s), not equal it. If the two
// timeouts raced at the same value, a binary-internal timeout firing first
// would panic the test binary (an *exec.ExitError), which the runner's
// classifier (F1) would then misreport as KILLED instead of TimedOut. Padding
// -test.timeout guarantees the context (cfg.Timeout) always fires first.
func TestTestArgs(t *testing.T) {
	tests := []struct {
		name string
		cfg  RunnerConfig
		want []string
	}{
		{
			name: "without run filter",
			cfg:  RunnerConfig{Timeout: 30 * time.Second},
			want: []string{"-test.failfast", "-test.count=1", "-test.timeout=35s"},
		},
		{
			name: "with run filter",
			cfg:  RunnerConfig{Timeout: time.Minute, Run: "TestFoo"},
			want: []string{"-test.failfast", "-test.count=1", "-test.timeout=1m5s", "-test.run", "TestFoo"},
		},
		{
			name: "with short and run filter",
			cfg:  RunnerConfig{Timeout: 10 * time.Second, Short: true, Run: "TestQuick"},
			want: []string{"-test.failfast", "-test.count=1", "-test.timeout=15s", "-test.short", "-test.run", "TestQuick"},
		},
		{
			name: "with explicit count > 1",
			cfg:  RunnerConfig{Timeout: 10 * time.Second, Count: 4},
			want: []string{"-test.failfast", "-test.count=4", "-test.timeout=15s"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := testArgs(tt.cfg); !slices.Equal(got, tt.want) {
				t.Errorf("testArgs() = %v, want %v", got, tt.want)
			}
		})
	}
	if got := testArgsWithOptions(5*time.Second, 2, "TestX", true, "/tmp/tl.txt"); !slices.Equal(
		got,
		[]string{"-test.failfast", "-test.count=2", "-test.timeout=10s", "-test.short", "-test.run", "TestX", "-test.testlogfile=/tmp/tl.txt"},
	) {
		t.Errorf("unexpected testArgsWithOptions: %v", got)
	}
}

func TestInstrumentedPackageMergedTestLog(t *testing.T) {
	emptyPkg := &InstrumentedPackage{}
	if got := emptyPkg.nextTestLogPath("baseline"); got != "" {
		t.Errorf("nextTestLogPath without TempDir = %q, want empty", got)
	}

	p := &InstrumentedPackage{Dir: "/repo/pkg", TempDir: "/tmp/offby-inst-1"}
	if _, ok := p.MergedTestLog(); ok {
		t.Fatal("MergedTestLog must return false before baseline testlog is recorded")
	}

	p.recordBaselineTestLog([]byte("# test log\ngetenv OFFBY_ID\ngetenv USER_FLAG\nopen testdata/a.txt\n"))
	p.recordCheckTestLog([]byte("# test log\nopen testdata/b.txt\nopen /tmp/offby-inst-1/flip.1\ntruncated_without_newline"))

	merged, ok := p.MergedTestLog()
	if !ok {
		t.Fatal("expected MergedTestLog ok=true")
	}
	s := string(merged)
	if !strings.Contains(s, "getenv USER_FLAG\n") ||
		!strings.Contains(s, "open /repo/pkg/testdata/a.txt\n") ||
		!strings.Contains(s, "open /repo/pkg/testdata/b.txt\n") {
		t.Errorf("unexpected merged testlog:\n%s", s)
	}
	if strings.Contains(s, "OFFBY_ID") || strings.Contains(s, "flip.1") || strings.Contains(s, "truncated") {
		t.Errorf("merged testlog retained filtered/incomplete entries:\n%s", s)
	}

	p.markDeadlineTimeout()
	if _, ok := p.MergedTestLog(); ok {
		t.Error("MergedTestLog must return false after external deadline timeout")
	}

	// End-to-end runner integration with CollectTestLog=true across VerifyBaseline and RunInstrumented.
	t.Run("runner_collects_and_cleans_testlogfile", func(t *testing.T) {
		pkgDir := t.TempDir()
		td := t.TempDir()
		t.Setenv("OFFBY_STUB", "pass")
		t.Setenv("OFFBY_STUB_TESTLOG", "# test log\ngetenv RUNNER_LOG_VAR\n")
		rp := &InstrumentedPackage{
			ImportPath: "example.com/logpkg",
			BinaryPath: stubBin,
			Dir:        pkgDir,
			TempDir:    td,
			Checks:     []CheckPoint{{CheckID: 1, File: filepath.Join(pkgDir, "x.go"), Line: 1}},
		}
		rcfg := RunnerConfig{Workers: 1, Timeout: 5 * time.Second, CollectTestLog: true}
		if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{rp.ImportPath: rp}, rcfg); err != nil {
			t.Fatalf("VerifyBaseline with CollectTestLog: %v", err)
		}
		t.Setenv("OFFBY_STUB", "fail")
		t.Setenv("OFFBY_STUB_TESTLOG", "# test log\nopen testdata/extra.txt\n")
		sum := RunInstrumented(context.Background(), map[string]*InstrumentedPackage{rp.ImportPath: rp}, rcfg, nil)
		if sum.Passed != 1 {
			t.Fatalf("expected 1 passed check, got %+v", sum)
		}
		logBytes, ok := rp.MergedTestLog()
		if !ok || !strings.Contains(string(logBytes), "getenv RUNNER_LOG_VAR\n") || !strings.Contains(string(logBytes), "open "+filepath.Join(pkgDir, "testdata/extra.txt")+"\n") {
			t.Fatalf("expected baseline + check testlog entries, got ok=%v:\n%s", ok, string(logBytes))
		}
		entries, _ := os.ReadDir(td)
		for _, ent := range entries {
			if strings.HasSuffix(ent.Name(), ".testlog") {
				t.Errorf("temporary testlog file leaked: %s", ent.Name())
			}
		}

		// Failing baseline with CollectTestLog also cleans up temporary testlog file.
		t.Setenv("OFFBY_STUB", "fail")
		fp := &InstrumentedPackage{ImportPath: "example.com/faillog", BinaryPath: stubBin, Dir: td, TempDir: td}
		if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{fp.ImportPath: fp}, rcfg); err == nil {
			t.Fatal("expected baseline failure")
		}
		entries, _ = os.ReadDir(td)
		for _, ent := range entries {
			if strings.HasSuffix(ent.Name(), ".testlog") {
				t.Errorf("failed baseline leaked testlog file: %s", ent.Name())
			}
		}
	})
}

func TestTrimBaselineOutput(t *testing.T) {
	atLimit := strings.Repeat("a", 2000)
	overLimit := strings.Repeat("b", 2001)
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "trailing newlines trimmed",
			in:   "test output\n\n",
			want: "test output",
		},
		{
			name: "exactly at limit is not truncated",
			in:   atLimit,
			want: atLimit,
		},
		{
			name: "over limit keeps tail with truncation marker",
			in:   overLimit,
			want: "...(truncated)...\n" + overLimit[1:],
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := trimBaselineOutput([]byte(tt.in)); got != tt.want {
				t.Errorf("trimBaselineOutput() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunInstrumented_ReportsEveryCanceledMutant(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pkgs := map[string]*InstrumentedPackage{
		"a": {
			NoTests: true,
			Checks: []CheckPoint{
				{CheckID: 1},
				{CheckID: 2},
			},
		},
		"b": {
			NoTests: true,
			Checks: []CheckPoint{
				{CheckID: 3},
			},
		},
	}
	var ids []int
	s := RunInstrumented(ctx, pkgs, RunnerConfig{Workers: 1}, func(r Result, done, total int) {
		if !r.Canceled || done != len(ids)+1 || total != 3 {
			t.Errorf("bad canceled event: %+v %d/%d", r, done, total)
		}
		ids = append(ids, r.Point.CheckID)
	})
	if s.Canceled != 3 || len(ids) != 3 {
		t.Fatalf("missing events: %+v %v", s, ids)
	}
}

func TestEffectiveTimeout(t *testing.T) {
	tests := []struct {
		name string
		base time.Duration
		cfg  RunnerConfig
		want time.Duration
	}{
		{
			name: "auto disabled uses exact cfg.Timeout",
			base: 20 * time.Millisecond,
			cfg:  RunnerConfig{Timeout: 30 * time.Second, AutoTimeout: false},
			want: 30 * time.Second,
		},
		{
			name: "zero baseline duration falls back to cfg.Timeout",
			base: 0,
			cfg:  RunnerConfig{Timeout: 30 * time.Second, AutoTimeout: true},
			want: 30 * time.Second,
		},
		{
			name: "fast baseline clamps up to 2s floor",
			base: 20 * time.Millisecond,
			cfg:  RunnerConfig{Timeout: 30 * time.Second, AutoTimeout: true},
			want: 2 * time.Second,
		},
		{
			name: "medium baseline scales as 5x + 1s",
			base: 2 * time.Second,
			cfg:  RunnerConfig{Timeout: 30 * time.Second, AutoTimeout: true},
			want: 11 * time.Second,
		},
		{
			name: "slow baseline caps at cfg.Timeout ceiling",
			base: 10 * time.Second,
			cfg:  RunnerConfig{Timeout: 30 * time.Second, AutoTimeout: true},
			want: 30 * time.Second,
		},
		{
			name: "ceiling below minAutoTimeout still caps at cfg.Timeout",
			base: 20 * time.Millisecond,
			cfg:  RunnerConfig{Timeout: 500 * time.Millisecond, AutoTimeout: true},
			want: 500 * time.Millisecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkg := &InstrumentedPackage{BaselineDuration: tt.base}
			if got := effectiveTimeout(pkg, tt.cfg); got != tt.want {
				t.Errorf("effectiveTimeout() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestParseHitBitmapAndUnreachedSkip(t *testing.T) {
	if got := parseHitBitmap(nil); got != nil {
		t.Errorf("empty bitmap: got %v, want nil", got)
	}
	if got := parseHitBitmap([]byte{0, 1}); got != nil {
		t.Errorf("missing header sentinel: got %v, want nil", got)
	}
	bm := parseHitBitmap([]byte{1, 1, 0, 1})
	if bm == nil || !bm[1] || bm[2] || !bm[3] {
		t.Fatalf("unexpected decoded bitmap: %v", bm)
	}

	// Unreached mutant must skip process execution even if stub would fail.
	t.Setenv("OFFBY_STUB", "fail")
	pkg := &InstrumentedPackage{
		ImportPath: "example.com/hit",
		BinaryPath: stubBin,
		Reached:    map[int]bool{1: true},
		Checks: []CheckPoint{
			{CheckID: 1, File: "/x/lib.go", Line: 1},
			{CheckID: 2, File: "/x/lib.go", Line: 2},
		},
	}
	s, _ := runPkgs(t, context.Background(), RunnerConfig{Workers: 1, Timeout: 5 * time.Second}, pkg)
	if s.Total != 2 || s.Passed != 1 || s.Gaps != 1 {
		t.Fatalf("expected 1 killed (reached) and 1 survived (unreached), got %+v", s)
	}
	if s.Results[1].Output != "comparison not reached during baseline" {
		t.Errorf("unexpected output for unreached check: %q", s.Results[1].Output)
	}
}

func TestVerifyBaseline_PopulatesReachedWhenTempDirSet(t *testing.T) {
	t.Setenv("OFFBY_STUB", "pass")
	tmp := t.TempDir()
	// Pre-populate a hit file to verify VerifyBaseline reads TempDir/baseline.hits
	// and records BaselineDuration.
	if err := os.WriteFile(filepath.Join(tmp, "baseline.hits"), []byte{1, 0, 1}, 0600); err != nil {
		t.Fatal(err)
	}
	pkg := &InstrumentedPackage{
		ImportPath: "example.com/withhits",
		BinaryPath: stubBin,
		TempDir:    tmp,
	}
	if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{pkg.ImportPath: pkg}, RunnerConfig{Workers: 1, Timeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if pkg.BaselineDuration <= 0 {
		t.Errorf("expected positive BaselineDuration, got %s", pkg.BaselineDuration)
	}
	if pkg.Reached == nil || pkg.Reached[1] || !pkg.Reached[2] {
		t.Errorf("expected Reached={2:true}, got %v", pkg.Reached)
	}

	// Verify baseline.sites attaches Sites onto v2 BaselineHit entries (and safely ignores unknown IDs or v1 hits).
	t.Run("attaches_sites_to_v2_baseline_hits", func(t *testing.T) {
		t.Setenv("OFFBY_STUB_WRITE_SITES", "1\t1\tTestAdult\t/repo/adult_test.go\t18\n99\t1\tTestGhost\t/repo/ghost_test.go\t5\n")
		td := t.TempDir()
		buf := make([]byte, BaselineHeaderSize+BaselineSlotSize)
		copy(buf, []byte{baselineMagicV2, 'O', 'F', 'B', 0, 0, 0, 0})
		buf[BaselineHeaderSize+baselineSlotByteReached] = 1
		if err := os.WriteFile(filepath.Join(td, "baseline.hits"), buf, 0600); err != nil {
			t.Fatal(err)
		}
		p := &InstrumentedPackage{ImportPath: "example.com/v2sites", BinaryPath: stubBin, TempDir: td}
		if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{p.ImportPath: p}, RunnerConfig{Workers: 1, Timeout: 5 * time.Second}); err != nil {
			t.Fatal(err)
		}
		if len(p.Baseline[1].Sites) != 1 || p.Baseline[1].Sites[0].Test != "TestAdult" || p.Baseline[1].Sites[0].Line != 18 {
			t.Fatalf("expected site attached to ID 1, got %+v", p.Baseline[1].Sites)
		}
		if _, exists := p.Baseline[99]; exists {
			t.Fatalf("unknown ID 99 must not be inserted into p.Baseline: %+v", p.Baseline[99])
		}
	})

	t.Run("ignores_sites_when_baseline_map_nil", func(t *testing.T) {
		t.Setenv("OFFBY_STUB_WRITE_SITES", "1\t1\tTestAdult\t/repo/adult_test.go\t18\n")
		td := t.TempDir()
		// v1 baseline bitmap produces Reached != nil and Baseline == nil.
		if err := os.WriteFile(filepath.Join(td, "baseline.hits"), []byte{1, 1}, 0600); err != nil {
			t.Fatal(err)
		}
		p := &InstrumentedPackage{ImportPath: "example.com/v1sites", BinaryPath: stubBin, TempDir: td}
		if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{p.ImportPath: p}, RunnerConfig{Workers: 1, Timeout: 5 * time.Second}); err != nil {
			t.Fatal(err)
		}
		if p.Baseline != nil {
			t.Fatalf("v1 baseline must stay nil, got %+v", p.Baseline)
		}
	})
}
