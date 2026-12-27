package linter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseBaselineTestRoutes(t *testing.T) {
	if got := ParseBaselineTestRoutes(nil); got != nil {
		t.Fatalf("nil data: got %v, want nil", got)
	}
	if got := ParseBaselineTestRoutes([]byte("malformed\n0\tTestZero\n-1\tTestNeg\n")); got != nil {
		t.Fatalf("invalid records only: got %v, want nil", got)
	}

	lines := []string{
		"1\tTestBeta",
		"1\tTestAlpha",
		"1\tTestBeta", // duplicate
		"2\tTestOne",
		"2\t*", // explicit wildcard overrides previous names
		"2\tTestTwo",
		"3\tTestMain", // TestMain must become wildcard
		"4\t",         // empty caller must become wildcard
	}
	for i := 1; i <= MaxRoutedTests+1; i++ {
		lines = append(lines, fmt.Sprintf("5\tT%02d", i))
	}
	for i := 1; i <= MaxRoutedTests; i++ {
		lines = append(lines, fmt.Sprintf("6\tT%02d", i))
	}
	raw := strings.Join(lines, "\n") + "\r\n"

	got := ParseBaselineTestRoutes([]byte(raw))
	if r1 := got[1]; r1.Wildcard || !reflect.DeepEqual(r1.Tests, []string{"TestAlpha", "TestBeta"}) {
		t.Errorf("id 1: got %+v, want sorted [TestAlpha TestBeta]", r1)
	}
	for _, id := range []int{2, 3, 4, 5} {
		if r := got[id]; !r.Wildcard || len(r.Tests) != 0 {
			t.Errorf("id %d: got %+v, want Wildcard=true with empty Tests", id, r)
		}
	}
	if r6 := got[6]; r6.Wildcard || len(r6.Tests) != MaxRoutedTests {
		t.Errorf("id 6 (exact MaxRoutedTests=8): got %+v, want Wildcard=false len=8", r6)
	}
}

func TestRouteRegex(t *testing.T) {
	valid := map[string]bool{
		"TestA": true,
		"TestB": true,
		"TestC": true,
	}
	validPool := make(map[string]bool, MaxRoutedTests+2)
	exactMax := make([]string, 0, MaxRoutedTests)
	overMax := make([]string, 0, MaxRoutedTests+1)
	for i := 1; i <= MaxRoutedTests+2; i++ {
		name := fmt.Sprintf("T%02d", i)
		validPool[name] = true
		if i <= MaxRoutedTests {
			exactMax = append(exactMax, name)
		}
		if i <= MaxRoutedTests+1 {
			overMax = append(overMax, name)
		}
	}
	tests := []struct {
		name  string
		route CheckRoute
		valid map[string]bool
		want  string
	}{
		{
			name:  "single valid test in multi-test package",
			route: CheckRoute{Tests: []string{"TestA"}},
			valid: valid,
			want:  "^TestA$",
		},
		{
			name:  "multiple valid tests in larger package",
			route: CheckRoute{Tests: []string{"TestA", "TestC"}},
			valid: valid,
			want:  "^(TestA|TestC)$",
		},
		{
			name:  "exact MaxRoutedTests in larger package",
			route: CheckRoute{Tests: exactMax},
			valid: validPool,
			want:  "^(" + strings.Join(exactMax, "|") + ")$",
		},
		{
			name:  "above MaxRoutedTests skips narrowing",
			route: CheckRoute{Tests: overMax},
			valid: validPool,
			want:  "",
		},
		{
			name:  "all tests in package selected skips narrowing",
			route: CheckRoute{Tests: []string{"TestA", "TestB", "TestC"}},
			valid: valid,
			want:  "",
		},
		{
			name:  "single-test package skips narrowing",
			route: CheckRoute{Tests: []string{"TestOnly"}},
			valid: map[string]bool{"TestOnly": true},
			want:  "",
		},
		{
			name:  "wildcard route skips narrowing",
			route: CheckRoute{Wildcard: true},
			valid: valid,
			want:  "",
		},
		{
			name:  "unknown test symbol falls back to full suite",
			route: CheckRoute{Tests: []string{"TestA", "TestHelperNotRegistered"}},
			valid: valid,
			want:  "",
		},
		{
			name:  "nil validTests falls back to full suite",
			route: CheckRoute{Tests: []string{"TestA"}},
			valid: nil,
			want:  "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RouteRegex(tc.route, tc.valid); got != tc.want {
				t.Errorf("RouteRegex() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHasTestPrefix(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		want   bool
	}{
		{"Test", "Test", true},
		{"TestA", "Test", true},
		{"TestZ", "Test", true},
		{"Test0", "Test", true},
		{"Test_", "Test", true},
		{"Test`", "Test", true},  // 'a' - 1 (96)
		{"Testa", "Test", false}, // 'a' (97) exact lower boundary
		{"Testm", "Test", false},
		{"Testz", "Test", false}, // 'z' (122) exact upper boundary
		{"Test{", "Test", true},  // 'z' + 1 (123)
		{"Other", "Test", false},
	}
	for _, tc := range cases {
		if got := hasTestPrefix(tc.name, tc.prefix); got != tc.want {
			t.Errorf("hasTestPrefix(%q, %q) = %v, want %v", tc.name, tc.prefix, got, tc.want)
		}
	}
}

func TestDiscoverValidTests(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"unit_test.go": `package sample

import tpkg "testing"

func TestMain(m *tpkg.M) {}
func TestValidAlias(t *tpkg.T) {}
func Testa(t *tpkg.T) {}
func Testz(t *tpkg.T) {}
func TestGeneric[T any](t *tpkg.T) {}
func TestHelperNoParam() {}
func TestHelperWrongParam(x int) {}
func TestHelperReturnsBool(t *tpkg.T) bool { return true }
func TestHelperTwoNames(a, b *tpkg.T) {}
func FuzzParse(f *tpkg.F) {}
func BenchmarkIgnored(b *tpkg.B) {}
func ExampleValid() {}
func ExampleBadParam(x int) {}

type Suite struct{}
func (s *Suite) TestMethod(t *tpkg.T) {}
`,
		"ext_test.go": `package sample_test

import . "testing"

func TestDotImport(t *T) {}
func FuzzDotImport(f *F) {}
`,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := DiscoverValidTests(dir, []string{"unit_test.go"}, []string{"ext_test.go"})
	want := map[string]bool{
		"TestValidAlias": true,
		"FuzzParse":      true,
		"ExampleValid":   true,
		"TestDotImport":  true,
		"FuzzDotImport":  true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DiscoverValidTests() = %v, want %v", got, want)
	}
}

func TestRoutedRunFor_And_VerifyBaselineFlags(t *testing.T) {
	tmp := t.TempDir()
	basePkg := func() *InstrumentedPackage {
		return &InstrumentedPackage{
			ImportPath:  "example.com/r",
			TempDir:     tmp,
			ValidTests:  map[string]bool{"TestA": true, "TestB": true},
			CheckRoutes: map[int]CheckRoute{1: {Tests: []string{"TestA"}}, 2: {Wildcard: true}},
		}
	}

	if got := basePkg().routedRunFor(1, ""); got != "^TestA$" {
		t.Fatalf("expected ^TestA$, got %q", got)
	}
	if got := basePkg().routedRunFor(1, "TestManual"); got != "" {
		t.Errorf("non-empty userRun must disable routing, got %q", got)
	}
	noRoutes := basePkg()
	noRoutes.CheckRoutes = nil
	if got := noRoutes.routedRunFor(1, ""); got != "" {
		t.Errorf("nil CheckRoutes must return empty, got %q", got)
	}
	singleTest := basePkg()
	singleTest.ValidTests = map[string]bool{"TestA": true}
	if got := singleTest.routedRunFor(1, ""); got != "" {
		t.Errorf("single-test package (len(ValidTests)==1) must return empty, got %q", got)
	}
	noTemp := basePkg()
	noTemp.TempDir = ""
	if got := noTemp.routedRunFor(1, ""); got != "" {
		t.Errorf("empty TempDir must return empty, got %q", got)
	}
	if got := basePkg().routedRunFor(99, ""); got != "" {
		t.Errorf("missing checkID must return empty, got %q", got)
	}
	if got := basePkg().routedRunFor(2, ""); got != "" {
		t.Errorf("wildcard checkID must return empty, got %q", got)
	}
	broken := basePkg()
	broken.markRouteBroken("^TestA$")
	if got := broken.routedRunFor(1, ""); got != "" {
		t.Errorf("broken route must return empty, got %q", got)
	}

	// VerifyBaseline route collection flags & missing/present baseline.tests handling.
	t.Setenv("OFFBY_STUB", "pass")
	t.Run("default collects baseline.tests", func(t *testing.T) {
		t.Setenv("OFFBY_STUB_WRITE_TESTS", "1\tTestA\n")
		td := t.TempDir()
		p := &InstrumentedPackage{ImportPath: "example.com/vb1", BinaryPath: stubBin, TempDir: td}
		if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{p.ImportPath: p}, RunnerConfig{Workers: 1, Timeout: 5 * time.Second}); err != nil {
			t.Fatal(err)
		}
		if p.CheckRoutes == nil || !reflect.DeepEqual(p.CheckRoutes[1].Tests, []string{"TestA"}) {
			t.Fatalf("expected CheckRoutes[1]=[TestA], got %+v", p.CheckRoutes)
		}
	})

	t.Run("missing baseline.tests leaves CheckRoutes nil", func(t *testing.T) {
		td := t.TempDir()
		p := &InstrumentedPackage{ImportPath: "example.com/vb2", BinaryPath: stubBin, TempDir: td}
		if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{p.ImportPath: p}, RunnerConfig{Workers: 1, Timeout: 5 * time.Second}); err != nil {
			t.Fatal(err)
		}
		if p.CheckRoutes != nil {
			t.Fatalf("expected nil CheckRoutes when baseline.tests not written, got %+v", p.CheckRoutes)
		}
	})

	t.Run("explicit Run or SkipRouteCollection skips baseline.tests collection", func(t *testing.T) {
		for _, cfg := range []RunnerConfig{
			{Workers: 1, Timeout: 5 * time.Second, Run: "TestSub"},
			{Workers: 1, Timeout: 5 * time.Second, SkipRouteCollection: true},
		} {
			td := t.TempDir()
			// Note: VerifyBaseline removes stale baseline.tests only when collecting;
			// with collection skipped, testsPath is "" so it must NOT read baseline.tests.
			if err := os.WriteFile(filepath.Join(td, "baseline.tests"), []byte("1\tTestA\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			p := &InstrumentedPackage{ImportPath: "example.com/vb3", BinaryPath: stubBin, TempDir: td}
			if err := VerifyBaseline(context.Background(), map[string]*InstrumentedPackage{p.ImportPath: p}, cfg); err != nil {
				t.Fatal(err)
			}
			if p.CheckRoutes != nil {
				t.Fatalf("cfg=%+v: expected nil CheckRoutes, got %+v", cfg, p.CheckRoutes)
			}
		}
	})
}

func TestEnginePkgMeta_TestAndCgoClassification(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":                 "module example.com/meta\n\ngo 1.24\n",
		"notest/a.go":            "package notest\nfunc F(x int) bool { return x > 0 }\n",
		"utest/a.go":             "package utest\nfunc F(x int) bool { return x > 0 }\n",
		"utest/a_test.go":        "package utest\nimport \"testing\"\nfunc TestU(t *testing.T) {}\n",
		"xtest/a.go":             "package xtest\nfunc F(x int) bool { return x > 0 }\n",
		"xtest/a_test.go":        "package xtest_test\nimport \"testing\"\nfunc TestX(t *testing.T) {}\n",
		"cgopkg/a.go":            "package cgopkg\n/* int cval = 1; */\nimport \"C\"\nfunc F(x int) bool { return x > int(C.cval) }\n",
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	chdir(t, dir)

	eng := NewEngine([]string{"./notest", "./utest", "./xtest"}, &ComparisonRule{})
	if _, err := eng.DiscoverAll(); err != nil {
		t.Fatal(err)
	}
	if m := eng.pkgMeta["example.com/meta/notest"]; m.hasTests || m.hasCgo {
		t.Errorf("notest meta = %+v, want hasTests=false hasCgo=false", m)
	}
	if m := eng.pkgMeta["example.com/meta/utest"]; !m.hasTests || m.hasCgo {
		t.Errorf("utest meta = %+v, want hasTests=true hasCgo=false", m)
	}
	if m := eng.pkgMeta["example.com/meta/xtest"]; !m.hasTests || m.hasCgo {
		t.Errorf("xtest meta = %+v, want hasTests=true hasCgo=false", m)
	}

	if os.Getenv("CGO_ENABLED") != "0" {
		cgoEng := NewEngine([]string{"./cgopkg"}, &ComparisonRule{})
		if _, err := cgoEng.DiscoverAll(); err == nil {
			if m := cgoEng.pkgMeta["example.com/meta/cgopkg"]; !m.hasCgo || m.hasTests {
				t.Errorf("cgopkg meta = %+v, want hasCgo=true hasTests=false", m)
			}
		}
	}
}

func TestPerTestRouting_SpeedupAndSoundness(t *testing.T) {
	t.Run("skips_slow_unrelated_tests_across_subtests_helpers_and_xtests", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFiles := map[string]string{
			"go.mod": "module example.com/routedfast\n\ngo 1.24\n",
			"lib.go": `package routedfast

func IsAdult(age int) bool { return age >= 18 }
func MatchRole(r string) bool { return r == "admin" }
func ClampScore(n int) bool { return n <= 100 }
func PublicAPI(v int) bool { return v == 7 }
`,
			"lib_test.go": `package routedfast

import (
	"iter"
	"os"
	"testing"
	"time"
)

func TestSlowUnrelated(t *testing.T) {
	// Baseline runs once, and must NEVER run for any routed check!
	if os.Getenv("OFFBY_ID") != "" && os.Getenv("OFFBY_ID") != "0" {
		_ = os.WriteFile("slow_unrelated_executed", []byte(os.Getenv("OFFBY_ID")), 0o600)
		t.Fatal("TestSlowUnrelated must not be executed for checks it never reached")
	}
	time.Sleep(50 * time.Millisecond)
}

type TestSuite struct{}

func (TestSuite) BuildAge(age int) bool {
	return IsAdult(age)
}

func TestIsAdultViaHelperAndSubtest(t *testing.T) {
	// Non-boundary call in another test below must NOT route IsAdult there,
	// and value-receiver method TestSuite.BuildAge must not confuse root test extraction.
	t.Run("exact_18", func(t *testing.T) {
		var s TestSuite
		if !s.BuildAge(18) || s.BuildAge(17) {
			t.Fatal("adult boundary")
		}
	})
}

func TestIsAdultNonBoundaryOnly(t *testing.T) {
	if os.Getenv("OFFBY_ID") == "1" {
		// CheckID 1 is IsAdult (age >= 18). Since this test only exercises
		// age = 30 (a != b), ordered boundary routing must NOT even run this test!
		t.Fatal("non-boundary test should not be routed for ordered comparison")
	}
	if !IsAdult(30) {
		t.Fatal("30 is adult")
	}
}

func seqRoles() iter.Seq[string] {
	return func(yield func(string) bool) {
		if !yield("admin") {
			return
		}
		yield("guest")
	}
}

func TestMatchRoleRangeFunc(t *testing.T) {
	var results []bool
	for r := range seqRoles() {
		results = append(results, MatchRole(r))
	}
	if len(results) != 2 || !results[0] || results[1] {
		t.Fatalf("unexpected role results: %v", results)
	}
}

func TestClampScoreSubtests(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   int
		want bool
	}{
		{"at_100", 100, true},
		{"above_100", 101, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClampScore(tc.in); got != tc.want {
				t.Fatalf("ClampScore(%d) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
`,
			"ext_test.go": `package routedfast_test

import (
	"testing"

	"example.com/routedfast"
)

func TestExternalPublicAPI(t *testing.T) {
	if !routedfast.PublicAPI(7) || routedfast.PublicAPI(8) {
		t.Fatal("public api")
	}
}
`,
		}
		for name, content := range writeTestFiles {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		chdir(t, dir)

		ctx := context.Background()
		eng := NewEngine([]string{"./..."}, &ComparisonRule{}, &EqualityRule{SkipErrPropagation: true})
		points, err := eng.DiscoverAllContext(ctx)
		if err != nil {
			t.Fatalf("DiscoverAll: %v", err)
		}
		pkgs, err := eng.InstrumentAll(points)
		if err != nil {
			t.Fatalf("InstrumentAll: %v", err)
		}
		defer CleanupInstrumented(pkgs)

		if err := eng.BuildTestBinaries(ctx, pkgs, 2); err != nil {
			t.Fatalf("BuildTestBinaries: %v", err)
		}
		cfg := RunnerConfig{Workers: 2, Timeout: 15 * time.Second, AutoTimeout: true}
		if err := VerifyBaseline(ctx, pkgs, cfg); err != nil {
			t.Fatalf("VerifyBaseline: %v", err)
		}

		summary := RunInstrumented(ctx, pkgs, cfg, nil)
		if summary.Total != 4 || summary.Passed != 4 || summary.Gaps != 0 || summary.Errors != 0 {
			t.Fatalf("expected all 4 checks verified without running TestSlowUnrelated, got %+v", summary)
		}
		if _, err := os.Stat(filepath.Join(dir, "slow_unrelated_executed")); err == nil {
			t.Fatal("TestSlowUnrelated was physically executed during a routed check (routing bypassed!)")
		}
	})

	t.Run("zero_false_positives_on_cross_test_global_assertion", func(t *testing.T) {
		// Test01 touches Check 1 (x == 1) and mutates package global state without
		// asserting it. Test02 never touches Check 1, but asserts the global state!
		// Even though Check 1 routes to ^Test01$ first (which passes), 2-sided
		// verification must confirm against the full suite and catch it via Test02.
		dir := t.TempDir()
		files := map[string]string{
			"go.mod": "module example.com/crosstest\n\ngo 1.24\n",
			"lib.go": `package crosstest

var AuditCount int

func RecordIfAdmin(role string) {
	if role == "admin" {
		AuditCount++
	}
}
`,
			"lib_test.go": `package crosstest

import "testing"

func Test01_TriggerWithoutAssertion(t *testing.T) {
	AuditCount = 0
	RecordIfAdmin("admin")
}

func Test02_VerifyGlobalAuditCount(t *testing.T) {
	if AuditCount != 1 {
		t.Fatalf("AuditCount = %d, want 1", AuditCount)
	}
}
`,
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		chdir(t, dir)

		ctx := context.Background()
		eng := NewEngine([]string{"./..."}, &EqualityRule{SkipErrPropagation: true})
		points, err := eng.DiscoverAllContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pkgs, err := eng.InstrumentAll(points)
		if err != nil {
			t.Fatal(err)
		}
		defer CleanupInstrumented(pkgs)
		if err := eng.BuildTestBinaries(ctx, pkgs, 1); err != nil {
			t.Fatal(err)
		}
		cfg := RunnerConfig{Workers: 1, Timeout: 15 * time.Second, AutoTimeout: true}
		if err := VerifyBaseline(ctx, pkgs, cfg); err != nil {
			t.Fatal(err)
		}
		summary := RunInstrumented(ctx, pkgs, cfg, nil)
		if summary.Total != 1 || summary.Passed != 1 || summary.Gaps != 0 {
			t.Fatalf("expected cross-test assertion in Test02 to catch check (0 false positives), got %+v", summary)
		}
	})

	t.Run("zero_false_kills_on_order_dependent_unflipped_failure", func(t *testing.T) {
		// Test01 sets globalReady = true (never touching WeakCheck).
		// Test02 fails immediately if !globalReady BEFORE calling WeakCheck(5),
		// and ignores WeakCheck(5)'s return value (a genuine [weak-assertion] gap!).
		// Running ^Test02$ in isolation fails with 0 flips; runner must detect
		// !flipped, mark the route broken, re-run full suite, and report the gap.
		dir := t.TempDir()
		files := map[string]string{
			"go.mod": "module example.com/orderdep\n\ngo 1.24\n",
			"lib.go": `package orderdep

func WeakCheck(x int) bool {
	return x == 5
}
`,
			"lib_test.go": `package orderdep

import "testing"

var globalReady bool

func Test01_SetupGlobal(t *testing.T) {
	globalReady = true
}

func Test02_OrderDependentWeak(t *testing.T) {
	if !globalReady {
		t.Fatal("missing setup from Test01")
	}
	_ = WeakCheck(5)
}
`,
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		chdir(t, dir)

		ctx := context.Background()
		eng := NewEngine([]string{"./..."}, &EqualityRule{SkipErrPropagation: true})
		points, err := eng.DiscoverAllContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pkgs, err := eng.InstrumentAll(points)
		if err != nil {
			t.Fatal(err)
		}
		defer CleanupInstrumented(pkgs)
		if err := eng.BuildTestBinaries(ctx, pkgs, 1); err != nil {
			t.Fatal(err)
		}
		cfg := RunnerConfig{Workers: 1, Timeout: 15 * time.Second, AutoTimeout: true}
		if err := VerifyBaseline(ctx, pkgs, cfg); err != nil {
			t.Fatal(err)
		}
		summary := RunInstrumented(ctx, pkgs, cfg, nil)
		if summary.Total != 1 || summary.Gaps != 1 || summary.Passed != 0 {
			t.Fatalf("expected order-dependent unflipped failure to fall back and report 1 gap (0 false kills), got %+v", summary)
		}
		if summary.Results[0].Reason != ReasonWeakAssertion {
			t.Errorf("Reason = %q, want %q", summary.Results[0].Reason, ReasonWeakAssertion)
		}
	})

	t.Run("init_testmain_and_background_goroutines_fallback_to_wildcard", func(t *testing.T) {
		dir := t.TempDir()
		files := map[string]string{
			"go.mod": "module example.com/wildcards\n\ngo 1.24\n",
			"lib.go": `package wildcards

var InitOK = checkInit(1)
var MainOK bool

func checkInit(v int) bool { return v == 1 }
func CheckMain(v int) bool { return v == 2 }

func AsyncCheck(in <-chan int, out chan<- bool) {
	go func() {
		for v := range in {
			out <- (v >= 10)
		}
	}()
}
`,
			"lib_test.go": `package wildcards

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	MainOK = CheckMain(2)
	os.Exit(m.Run())
}

func TestVerifyInitAndMain(t *testing.T) {
	if !InitOK || !MainOK {
		t.Fatal("init or TestMain check broken")
	}
}

func TestVerifyAsyncGoroutine(t *testing.T) {
	in := make(chan int, 2)
	out := make(chan bool, 2)
	AsyncCheck(in, out)
	in <- 9
	in <- 10
	close(in)
	if <-out || !<-out {
		t.Fatal("async boundary check failed")
	}
}
`,
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		chdir(t, dir)

		ctx := context.Background()
		eng := NewEngine([]string{"./..."}, &ComparisonRule{}, &EqualityRule{SkipErrPropagation: true})
		points, err := eng.DiscoverAllContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pkgs, err := eng.InstrumentAll(points)
		if err != nil {
			t.Fatal(err)
		}
		defer CleanupInstrumented(pkgs)
		if err := eng.BuildTestBinaries(ctx, pkgs, 1); err != nil {
			t.Fatal(err)
		}
		cfg := RunnerConfig{Workers: 1, Timeout: 15 * time.Second, AutoTimeout: true}
		if err := VerifyBaseline(ctx, pkgs, cfg); err != nil {
			t.Fatal(err)
		}
		summary := RunInstrumented(ctx, pkgs, cfg, nil)
		if summary.Total != 3 || summary.Passed != 3 || summary.Gaps != 0 {
			t.Fatalf("expected all 3 init/TestMain/goroutine checks caught via wildcard fallback, got %+v", summary)
		}
	})
}
