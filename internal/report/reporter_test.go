package report

import (
	"bytes"
	"errors"
	"fmt"
	"go/token"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fchimpan/offby/internal/linter"
)

func TestReporter_InfoAlwaysUsesStderr(t *testing.T) {
	for _, cfg := range []Options{
		{},
		{Format: FormatLint},
		{JSON: true},
		{Format: FormatGitHub},
		{Format: FormatSARIF},
	} {
		var stdout, stderr bytes.Buffer
		rep := NewReporter(cfg, &stdout, &stderr, "/")
		fmt.Fprint(rep.Info(), "progress")
		if stdout.Len() != 0 || stderr.String() != "progress" {
			t.Errorf("format=%q: expected Info() on stderr only, got stdout=%q stderr=%q",
				cfg.EffectiveFormat(), stdout.String(), stderr.String())
		}
	}
}

func TestReporter_DryRun_LintEmpty(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{}, &stdout, &stderr, "/")
	rep.DryRun(nil)
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout, got: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "no checks found") {
		t.Errorf("expected 'no checks found' on stderr, got: %q", stderr.String())
	}
}

func TestReporter_DryRun_LintWithPoints(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{}, &stdout, &stderr, "/")
	rep.DryRun([]linter.CheckPoint{{File: "/foo.go", Line: 5, Column: 7, Desc: "> to >="}})
	if stdout.String() != "foo.go:5:7: > to >=\n" {
		t.Errorf("unexpected dry-run stdout: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "discovered 1 checks (dry run)") {
		t.Errorf("expected dry-run count on stderr, got: %q", stderr.String())
	}
}

func TestReporter_DryRun_JSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{JSON: true}, &stdout, &stderr, "/")
	rep.DryRun([]linter.CheckPoint{{File: "/foo.go", Line: 1, Column: 1, Desc: "test"}})
	out := stdout.String()
	if !strings.HasPrefix(strings.TrimSpace(out), "[") {
		t.Errorf("expected JSON array, got: %q", out)
	}
	if !strings.Contains(out, "foo.go") {
		t.Errorf("expected file name in JSON, got: %q", out)
	}
}

func TestReporter_NoChecks_Lint(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{}, &stdout, &stderr, "/")
	rep.NoChecks()
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout, got: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "no checks found") {
		t.Errorf("expected 'no checks found' on stderr, got: %q", stderr.String())
	}
}

func TestReporter_NoChecks_JSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{JSON: true}, &stdout, &stderr, "/")
	rep.NoChecks()
	out := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(out, "{") || !strings.Contains(out, `"total":0`) {
		t.Errorf("expected JSON summary with total:0, got: %q", out)
	}
}

func TestReporter_ProgressFunc_NonVerboseDataFormatsReturnNil(t *testing.T) {
	for _, cfg := range []Options{
		{JSON: true},
		{Format: FormatGitHub},
		{Format: FormatSARIF},
	} {
		var stdout, stderr bytes.Buffer
		rep := NewReporter(cfg, &stdout, &stderr, "/")
		if rep.ProgressFunc() != nil {
			t.Errorf("format=%q non-verbose: ProgressFunc() should return nil", cfg.EffectiveFormat())
		}
	}
}

func TestReporter_LintStreamsAndDoesNotRepeat(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{}, &stdout, &stderr, "/")
	pf := rep.ProgressFunc()
	if pf == nil {
		t.Fatal("expected lint progress callback")
	}
	gap := linter.Result{Point: linter.CheckPoint{File: "/a.go", Line: 2, Column: 3, Desc: "< to <="}, Reason: linter.ReasonUncovered}
	pf(linter.Result{Passed: true}, 1, 2)
	if stdout.Len() != 0 {
		t.Fatal("passed check produced output")
	}
	pf(gap, 2, 2)
	want := "a.go:2:3: [uncovered] < to <= not caught\n"
	if stdout.String() != want {
		t.Fatalf("streamed output: %q", stdout.String())
	}
	rep.Summary(&linter.Summary{Total: 2, Passed: 1, Gaps: 1, Results: []linter.Result{gap}})
	if stdout.String() != want {
		t.Fatalf("summary repeated finding: %q", stdout.String())
	}
	if strings.Contains(stderr.String(), "\033") {
		t.Fatal("ANSI output in pipe")
	}
}

func TestReporter_InteractiveLint(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{}, &stdout, &stderr, "/")
	rep.stdoutTTY, rep.stderrTTY = true, true
	pf := rep.ProgressFunc()
	gap := linter.Result{
		Point:  linter.CheckPoint{File: "/a.go", Line: 2, Column: 5, Desc: "< to <=", SourceLine: "  x < y", Original: token.LSS},
		Reason: linter.ReasonBoundaryMiss,
		Boundary: &linter.Boundary{
			LHS: "x", RHS: "y",
			Less:  &linter.OperandPair{LHS: "1", RHS: "2"},
			Tests: []linter.TestSite{{Test: "TestX", File: "/a_test.go", Line: 9}},
		},
	}
	pf(linter.Result{Passed: true}, 1, 2)
	pf(gap, 2, 2)
	rep.Summary(&linter.Summary{Total: 2, Passed: 1, Gaps: 1, Results: []linter.Result{gap}})
	for _, part := range []string{"a.go:2:5: [boundary-miss]", "  x < y\n    ^\n", "x == y never tested", "Observed: x = 1, y = 2", "Reached by: TestX a_test.go:9", "\n\n"} {
		if !strings.Contains(stdout.String(), part) {
			t.Errorf("missing %q in %q", part, stdout.String())
		}
	}
	for _, part := range []string{"1/2 (50%)", "2/2 (100%)", "gaps: 1", "  boundary-miss: 1\n", "\r\033[2Koffby:"} {
		if !strings.Contains(stderr.String(), part) {
			t.Errorf("missing %q in %q", part, stderr.String())
		}
	}
}

func TestReporter_ProgressFunc_JSONVerboseStreams(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{JSON: true, Verbose: true}, &stdout, &stderr, "/")
	pf := rep.ProgressFunc()
	if pf == nil {
		t.Fatal("JSON verbose: ProgressFunc() should not be nil")
	}
	pf(linter.Result{
		Point:    linter.CheckPoint{File: "/foo.go", Line: 1, Column: 1, Desc: "test"},
		Passed:   true,
		Duration: time.Millisecond,
	}, 1, 1)
	out := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(out, "{") || !strings.Contains(out, `"status":"passed"`) {
		t.Errorf("expected JSON result with killed status, got: %q", out)
	}
}

func TestReporter_ProgressFunc_LintVerboseStreamsStatusesAndOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{Verbose: true}, &stdout, &stderr, "/")
	pf := rep.ProgressFunc()
	if pf == nil {
		t.Fatal("lint verbose: ProgressFunc() should not be nil")
	}

	pf(linter.Result{
		Point:  linter.CheckPoint{File: "/foo.go", Line: 5, Column: 3, Desc: ">= to >"},
		Reason: linter.ReasonBoundaryMiss,
		Hint:   "boundary age == 18 was never tested (saw age = 10, 25)",
	}, 1, 3)
	pf(linter.Result{
		Point:  linter.CheckPoint{File: "/foo.go", Line: 7, Column: 3, Desc: "> to >="},
		Passed: true,
		Output: "first line\nsecond line",
	}, 2, 3)
	pf(linter.Result{
		Point: linter.CheckPoint{File: "/foo.go", Line: 8, Column: 3, Desc: "== to !="},
		Err:   errors.New("exec error"),
	}, 3, 3)

	want := "" +
		"FAIL foo.go:5:3: [boundary-miss] >= to > (0.00s)\n" +
		"        Hint: boundary age == 18 was never tested (saw age = 10, 25)\n" +
		"PASS foo.go:7:3: > to >= (0.00s)\n" +
		"        first line\n" +
		"        second line\n" +
		"ERROR foo.go:8:3: [error] == to != (0.00s)\n" +
		"        Error: exec error\n"
	if stdout.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", stdout.String(), want)
	}
}

func TestReporter_Summary_LintAndJSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{}, &stdout, &stderr, "/")
	rep.Summary(&linter.Summary{
		Total:  2,
		Passed: 1,
		Gaps:   1,
		Results: []linter.Result{
			{Point: linter.CheckPoint{File: "/a.go", Line: 1, Column: 2, Desc: "> to >="}, Passed: true},
			{Point: linter.CheckPoint{File: "/a.go", Line: 5, Column: 9, Desc: "< to <="}, Reason: linter.ReasonUncovered, Hint: "no test executed this comparison"},
		},
	})
	if stdout.String() != "a.go:5:9: [uncovered] < to <= not caught: no test executed this comparison\n" {
		t.Errorf("unexpected lint stdout: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "offby: 2 checks (1 passed, 1 gaps, 50.0% verified)") {
		t.Errorf("unexpected lint stderr summary: %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	jsonRep := NewReporter(Options{JSON: true}, &stdout, &stderr, "/")
	jsonRep.Summary(&linter.Summary{Total: 3, Passed: 3})
	if !strings.HasPrefix(strings.TrimSpace(stdout.String()), "{") {
		t.Errorf("expected JSON object, got: %q", stdout.String())
	}
}

func TestStatusOf(t *testing.T) {
	tests := []struct {
		name string
		res  linter.Result
		want string
	}{
		{"error", linter.Result{Err: fmt.Errorf("boom")}, "ERROR"},
		{"timeout", linter.Result{TimedOut: true}, "TIMEOUT"},
		{"survived", linter.Result{}, "FAIL"},
		{"killed", linter.Result{Passed: true}, "PASS"},
		{"canceled", linter.Result{Canceled: true}, "CANCELED"},
		{"err takes precedence over timeout", linter.Result{Err: fmt.Errorf("x"), TimedOut: true}, "ERROR"},
		{"timeout takes precedence over killed", linter.Result{TimedOut: true, Passed: true}, "TIMEOUT"},
		{"canceled takes precedence over err", linter.Result{Canceled: true, Err: fmt.Errorf("x")}, "CANCELED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := statusOf(tt.res); got != tt.want {
				t.Errorf("statusOf() = %q, want %q", got, tt.want)
			}
		})
	}
}

type failingOutput struct {
	err   error
	short bool
	calls int
}

func (w *failingOutput) Write(p []byte) (int, error) {
	w.calls++
	if w.short {
		return len(p) - 1, w.err
	}
	return len(p), w.err
}

func TestReporterRetainsFirstWriteFailure(t *testing.T) {
	diskErr := errors.New("disk full")
	for _, tt := range []struct {
		name     string
		short    bool
		writeErr error
		want     error
	}{
		{
			name:  "short write",
			short: true,
			want:  io.ErrShortWrite,
		},
		{
			name:     "partial failure",
			short:    true,
			writeErr: diskErr,
			want:     diskErr,
		},
		{
			name:     "full length failure",
			writeErr: diskErr,
			want:     diskErr,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writer := &failingOutput{err: tt.writeErr, short: tt.short}
			rep := NewReporter(Options{JSON: true}, writer, io.Discard, "/")
			rep.NoChecks()
			if !errors.Is(rep.Err(), tt.want) {
				t.Fatalf("lost output failure: %v", rep.Err())
			}
			rep.NoChecks()
			if writer.calls != 1 || !errors.Is(rep.Err(), tt.want) {
				t.Fatalf("failure was not retained: calls=%d err=%v", writer.calls, rep.Err())
			}
		})
	}
}

func TestCoverageLint(t *testing.T) {
	var buf bytes.Buffer
	rep := NewReporter(Options{}, &buf, io.Discard, "/work")
	rep.Coverage(&linter.CoverageSummary{})
	if got := buf.String(); got != "Boundary coverage: n/a (0/0)\n" {
		t.Fatal(got)
	}
	buf.Reset()
	rep.Coverage(&linter.CoverageSummary{Total: 3, Covered: 1, Results: []linter.CoverageResult{
		{Point: linter.CheckPoint{File: "/work/a.go", Line: 1}, Boundary: &linter.Boundary{Status: "covered"}},
		{Point: linter.CheckPoint{File: "/work/a.go", Line: 2, Column: 3}, Boundary: &linter.Boundary{Status: "boundary_miss", Hint: "try 18"}},
		{Point: linter.CheckPoint{File: "/work/a.go", Line: 4, Column: 5}, Boundary: &linter.Boundary{Status: "uncovered"}},
	}})
	want := "a.go:2:3: [boundary-miss] try 18\na.go:4:5: [uncovered]\nBoundary coverage: 33.3% (1/3)\n"
	if got := buf.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCoverageJSONEmpty(t *testing.T) {
	var buf bytes.Buffer
	rep := NewReporter(Options{JSON: true}, &buf, io.Discard, "/work")
	rep.Coverage(&linter.CoverageSummary{})
	if got := buf.String(); !strings.Contains(got, `"boundary_coverage":null`) || !strings.Contains(got, `"results":[]`) {
		t.Fatal(got)
	}
}

func TestTerminalDetection(t *testing.T) {
	device, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	for _, tc := range []struct {
		ci, term string
		want     bool
	}{
		{"", "xterm", true},
		{"true", "xterm", false},
		{"", "dumb", false},
	} {
		t.Setenv("CI", tc.ci)
		t.Setenv("TERM", tc.term)
		if got := isTerminal(device); got != tc.want {
			t.Errorf("CI=%q TERM=%q: got %v, want %v", tc.ci, tc.term, got, tc.want)
		}
	}
}

func TestInteractiveSummaryWithoutGaps(t *testing.T) {
	var stderr bytes.Buffer
	rep := NewReporter(Options{}, io.Discard, &stderr, "/")
	rep.stderrTTY = true
	rep.Summary(&linter.Summary{Total: 1, Passed: 1})
	if got := stderr.String(); got != "offby: 1 checks passed (0 gaps) in 0s\n" {
		t.Fatal(got)
	}
}

func TestInteractiveEvidence(t *testing.T) {
	const weakHint = "  Hint: Assert the affected return value or side effect, or add //offby:skip if equivalent.\n\n"
	expr32 := strings.Repeat("x", 32)
	expr33 := strings.Repeat("y", 33)

	for _, tc := range []struct {
		name   string
		point  linter.CheckPoint
		result linter.Result
		want   string
	}{
		{
			name:   "missing samples",
			result: linter.Result{Reason: linter.ReasonBoundaryMiss, Boundary: &linter.Boundary{LHS: "age", RHS: "18"}},
			want:   "[boundary-miss] age == 18 never tested\n\n",
		},
		{
			name: "multi-site boundary-miss deduplicates and caps at 3",
			result: linter.Result{
				Reason: linter.ReasonBoundaryMiss,
				Boundary: &linter.Boundary{
					LHS: "age", RHS: "18",
					Tests: []linter.TestSite{
						{},
						{Test: "TestA", File: "/a_test.go", Line: 0},
						{Test: "TestA", File: "/a_test.go", Line: 0},
						{Test: "TestB", File: "/a_test.go", Line: 1},
						{Test: "", File: "/a_test.go", Line: 9},
						{Test: "TestD", File: "/a_test.go", Line: 15},
					},
				},
			},
			want: "[boundary-miss] age == 18 never tested\n  Reached by: TestA, TestB a_test.go:1, a_test.go:9 (+1 more)\n\n",
		},
		{
			name: "exact 3 boundary-miss sites has no +more suffix",
			result: linter.Result{
				Reason: linter.ReasonBoundaryMiss,
				Boundary: &linter.Boundary{
					LHS: "age", RHS: "18",
					Tests: []linter.TestSite{
						{Test: "Test1", File: "/a_test.go", Line: 1},
						{Test: "Test2", File: "/a_test.go", Line: 2},
						{Test: "Test3", File: "/a_test.go", Line: 3},
					},
				},
			},
			want: "[boundary-miss] age == 18 never tested\n  Reached by: Test1 a_test.go:1, Test2 a_test.go:2, Test3 a_test.go:3\n\n",
		},
		{
			name:   "missing flip",
			result: linter.Result{Reason: linter.ReasonWeakAssertion},
			want:   "[weak-assertion] changing == to != still passes\n" + weakHint,
		},
		{
			name: "flip with location",
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Test: "TestAuth", File: "/auth_test.go", Line: 8, Original: true, Flipped: false}},
			},
			want: "[weak-assertion] changing == to != still passes\n  Flipped in: TestAuth auth_test.go:8 (true -> false)\n" + weakHint,
		},
		{
			name:  "ordered flip with literal operand avoids repeating value",
			point: linter.CheckPoint{File: "/a.go", Line: 2, Column: 3, Desc: ">= to >", LHSExpr: "age", RHSExpr: "18"},
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Test: "TestAdult", File: "/adult_test.go", Line: 12, Original: true, Flipped: false, Value: "18"}},
			},
			want: "[weak-assertion] changing >= to > still passes\n  Flipped in: TestAdult adult_test.go:12 (age == 18, true -> false)\n" + weakHint,
		},
		{
			name:  "ordered flip with .0 float literal matches formatted integer string",
			point: linter.CheckPoint{File: "/a.go", Line: 2, Column: 3, Desc: "<= to <", LHSExpr: "18.0", RHSExpr: "score"},
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Test: "TestScore", File: "/score_test.go", Line: 5, Original: true, Flipped: false, Value: "18"}},
			},
			want: "[weak-assertion] changing <= to < still passes\n  Flipped in: TestScore score_test.go:5 (18.0 == score, true -> false)\n" + weakHint,
		},
		{
			name:  "ordered flip with dynamic variable shows evaluated value",
			point: linter.CheckPoint{File: "/a.go", Line: 2, Column: 3, Desc: ">= to >", LHSExpr: "retries", RHSExpr: "maxRetries"},
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Test: "TestRetry", File: "/retry_test.go", Line: 19, Original: false, Flipped: true, Value: "3"}},
			},
			want: "[weak-assertion] changing >= to > still passes\n  Flipped in: TestRetry retry_test.go:19 (retries == maxRetries = 3, false -> true)\n" + weakHint,
		},
		{
			name:  "ordered flip truncates operand expression above 32 runes",
			point: linter.CheckPoint{File: "/a.go", Line: 2, Column: 3, Desc: "> to >=", LHSExpr: expr32, RHSExpr: expr33},
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Test: "TestLong", File: "/long_test.go", Line: 4, Original: false, Flipped: true, Value: "9"}},
			},
			want: "[weak-assertion] changing > to >= still passes\n  Flipped in: TestLong long_test.go:4 (" + expr32 + " == " + strings.Repeat("y", 29) + "... = 9, false -> true)\n" + weakHint,
		},
		{
			name: "ordered flip without operand expressions falls back to bare value",
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Test: "TestBare", Original: true, Flipped: false, Value: "42"}},
			},
			want: "[weak-assertion] changing == to != still passes\n  Flipped in: TestBare (42, true -> false)\n" + weakHint,
		},
		{
			name: "multiple flip sites deduplicate and cap at 3",
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips: []linter.Flip{
					{Test: "Test1", File: "/auth_test.go", Line: 1, Original: true, Flipped: false},
					{Test: "Test1", File: "/auth_test.go", Line: 1, Original: true, Flipped: false},
					{Test: "Test2", File: "/auth_test.go", Line: 2, Original: false, Flipped: true},
					{Test: "Test3", File: "/auth_test.go", Line: 3, Original: true, Flipped: false},
					{Test: "Test4", File: "/auth_test.go", Line: 4, Original: false, Flipped: true},
				},
			},
			want: "[weak-assertion] changing == to != still passes\n  Flipped in: Test1 auth_test.go:1 (true -> false), Test2 auth_test.go:2 (false -> true), Test3 auth_test.go:3 (true -> false) (+1 more)\n" + weakHint,
		},
		{
			name: "unnamed test",
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{File: "/auth_test.go", Line: 8}},
			},
			want: "[weak-assertion] changing == to != still passes\n  Flipped in: auth_test.go:8 (false -> true)\n" + weakHint,
		},
		{
			name: "unknown site shows flip direction",
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Original: true}, {Original: true}},
			},
			want: "[weak-assertion] changing == to != still passes\n  Flipped: true -> false\n" + weakHint,
		},
		{
			name:  "unknown site with ordered value shows boundary and direction",
			point: linter.CheckPoint{File: "/a.go", Line: 2, Column: 3, Desc: ">= to >", LHSExpr: "n", RHSExpr: "limit"},
			result: linter.Result{
				Reason: linter.ReasonWeakAssertion,
				Flips:  []linter.Flip{{Original: true, Flipped: false, Value: "5"}},
			},
			want: "[weak-assertion] changing >= to > still passes\n  Flipped: n == limit = 5 (true -> false)\n" + weakHint,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			rep := NewReporter(Options{}, &out, io.Discard, "/")
			rep.stdoutTTY = true
			if tc.point.File == "" {
				tc.result.Point = linter.CheckPoint{File: "/a.go", Line: 2, Column: 3, Desc: "== to !="}
			} else {
				tc.result.Point = tc.point
			}
			rep.ProgressFunc()(tc.result, 1, 1)
			if got := out.String(); got != "a.go:2:3: "+tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, "a.go:2:3: "+tc.want)
			}
		})
	}
}
