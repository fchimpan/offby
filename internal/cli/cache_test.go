package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fchimpan/offby/internal/linter"
	"github.com/fchimpan/offby/internal/report"
)

func TestCache_HitSkipsBuildAndExecution(t *testing.T) {
	t.Setenv("OFFBY_CACHE", t.TempDir())
	t.Setenv("GODEBUG", "gocachetest=1")

	modDir := t.TempDir()
	// Marker file lives outside modDir (module root), so testlog ignores it just like `go test`,
	// letting us observe whether the test binary actually executed.
	markerFile := filepath.Join(t.TempDir(), "exec.marker")

	writeFiles(t, modDir, map[string]string{
		"go.mod": "module example.com/cachehit\n\ngo 1.21\n",
		"age.go": `package cachehit

func IsAdult(age int) bool {
	return age >= 18
}
`,
		"age_test.go": fmt.Sprintf(`package cachehit

import (
	"os"
	"testing"
)

func TestIsAdult(t *testing.T) {
	f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
	if IsAdult(17) || !IsAdult(18) {
		t.Fatal("unexpected IsAdult result")
	}
}
`, markerFile),
	})
	chdir(t, modDir)

	// Cold run: builds binary, runs baseline + check, and populates cache.
	var out1, err1 bytes.Buffer
	if err := Run(context.Background(), []string{"-v", "./..."}, &out1, &err1); err != nil {
		t.Fatalf("cold run failed: %v\nstdout:\n%s\nstderr:\n%s", err, out1.String(), err1.String())
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected cold run to execute test binary: %v", err)
	}
	if !strings.Contains(err1.String(), "building test binaries...") {
		t.Errorf("expected cold run stderr to show build step, got:\n%s", err1.String())
	}
	if strings.Contains(out1.String(), "(cached)") {
		t.Errorf("cold run must not report (cached), got:\n%s", out1.String())
	}

	// Remove marker file and run again: pre-build (id1) cache hit must skip build & execution completely.
	_ = os.Remove(markerFile)
	var out2, err2 bytes.Buffer
	if err := Run(context.Background(), []string{"-v", "./..."}, &out2, &err2); err != nil {
		t.Fatalf("warm run failed: %v\nstdout:\n%s\nstderr:\n%s", err, out2.String(), err2.String())
	}
	if _, err := os.Stat(markerFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("warm cached run must not execute test binary, but marker file exists (err=%v)\nerr1:\n%s\nerr2:\n%s", err, err1.String(), err2.String())
	}
	if strings.Contains(err2.String(), "building test binaries...") ||
		strings.Contains(err2.String(), "verifying baseline") ||
		strings.Contains(err2.String(), "running checks") {
		t.Errorf("pre-build cache hit must skip build, baseline, and check runner, got stderr:\n%s", err2.String())
	}
	if !strings.Contains(err2.String(), "1 checks passed (0 gaps) (cached)") {
		t.Errorf("expected '(cached)' summary on stderr, got:\n%s", err2.String())
	}
	if !strings.Contains(out2.String(), "PASS age.go:4:13: >= to > (cached)") {
		t.Errorf("expected verbose '(cached)' check line, got:\n%s", out2.String())
	}
	if !strings.Contains(out2.String(), "--- FAIL: TestIsAdult") {
		t.Errorf("cached verbose output must replay captured failure output, got:\n%s", out2.String())
	}
	if !strings.Contains(err2.String(), "testcache: example.com/cachehit: hit") {
		t.Errorf("expected GODEBUG=gocachetest=1 hit trace on stderr, got:\n%s", err2.String())
	}

	// Switching output format (-format json) also reuses the cached verification result.
	var jsonOut, jsonErr bytes.Buffer
	if err := Run(context.Background(), []string{"-format", "json", "./..."}, &jsonOut, &jsonErr); err != nil {
		t.Fatalf("cached JSON run failed: %v", err)
	}
	var sum report.JSONSummary
	if err := json.Unmarshal(jsonOut.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal JSON: %v\nraw: %s", err, jsonOut.String())
	}
	if sum.Total != 1 || sum.Passed != 1 || sum.Cached != 1 || len(sum.Results) != 1 || !sum.Results[0].Cached {
		t.Errorf("unexpected cached JSON summary: %+v", sum)
	}
}

func TestCache_DisableViaCountGOFLAGSAndOffEnv(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("OFFBY_CACHE", cacheDir)

	modDir := t.TempDir()
	markerFile := filepath.Join(t.TempDir(), "count.marker")
	writeFiles(t, modDir, map[string]string{
		"go.mod": "module example.com/countmod\n\ngo 1.21\n",
		"lib.go": "package countmod\n\nfunc Pos(n int) bool { return n > 0 }\n",
		"lib_test.go": fmt.Sprintf(`package countmod

import (
	"os"
	"testing"
)

func TestPos(t *testing.T) {
	f, err := os.OpenFile(%q, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		_, _ = f.WriteString("x\n")
		_ = f.Close()
	}
	if Pos(0) || !Pos(1) {
		t.Fatal("bad")
	}
}
`, markerFile),
	})
	chdir(t, modDir)

	// Invalid -count <= 0 returns ErrInvalidConfig.
	for _, bad := range []string{"0", "-2"} {
		var out, errOut bytes.Buffer
		err := Run(context.Background(), []string{"-count=" + bad, "./..."}, &out, &errOut)
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for -count=%s, got %v", bad, err)
		}
	}

	// Explicit -count=1 disables both reading and populating the cache (matching `go test -count=1`).
	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"-count=1", "./..."}, &out, &errOut); err != nil {
		t.Fatalf("-count=1 run failed: %v", err)
	}
	_ = os.Remove(markerFile)

	// Next default run must STILL execute because -count=1 did not save to cache.
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("first cacheable run failed: %v", err)
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected run after -count=1 to execute (not hit cache): %v", err)
	}

	// Now cache is warm. Verify -count=2 bypasses cache and runs TestPos twice per invocation.
	_ = os.Remove(markerFile)
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"-count=2", "./..."}, &out, &errOut); err != nil {
		t.Fatalf("-count=2 run failed: %v", err)
	}
	data, err := os.ReadFile(markerFile)
	if err != nil {
		t.Fatalf("expected -count=2 to execute test binary: %v", err)
	}
	// Baseline runs 2 times + check (routed/full) runs >= 1 time -> >= 3 lines.
	if lines := strings.Count(string(data), "x\n"); lines < 3 {
		t.Errorf("expected -count=2 to run TestPos multiple times, got %d executions", lines)
	}

	// GOFLAGS=-count=1 also bypasses the warm cache.
	_ = os.Remove(markerFile)
	t.Setenv("GOFLAGS", "-count=1")
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("GOFLAGS=-count=1 run failed: %v", err)
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected GOFLAGS=-count=1 to bypass cache: %v", err)
	}
	t.Setenv("GOFLAGS", "")

	// OFFBY_CACHE=off also bypasses cache.
	_ = os.Remove(markerFile)
	t.Setenv("OFFBY_CACHE", "off")
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("OFFBY_CACHE=off run failed: %v", err)
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected OFFBY_CACHE=off to bypass cache: %v", err)
	}
}

func TestCache_InvalidatesOnTransitiveDepCommentAndTestEdits(t *testing.T) {
	t.Setenv("OFFBY_CACHE", t.TempDir())

	modDir := t.TempDir()
	writeFiles(t, modDir, map[string]string{
		"go.mod":     "module example.com/transmod\n\ngo 1.21\n",
		"dep/dep.go": "package dep\n\nfunc Limit() int { return 10 }\n",
		"app/app.go": `package app

import "example.com/transmod/dep"

func Allowed(v int) bool {
	return v >= dep.Limit()
}
`,
		"app/app_test.go": `package app

import "testing"

func TestAllowed(t *testing.T) {
	if Allowed(5) || !Allowed(10) || !Allowed(20) {
		t.Fatal("unexpected")
	}
}
`,
	})
	chdir(t, modDir)

	// Warm the cache for ./app.
	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"./app"}, &out, &errOut); err != nil {
		t.Fatalf("initial run failed: %v\nstderr:\n%s", err, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./app"}, &out, &errOut); err != nil {
		t.Fatalf("cached run failed: %v", err)
	}
	if !strings.Contains(errOut.String(), "(cached)") {
		t.Fatalf("expected cached hit before dep edit, got:\n%s", errOut.String())
	}

	// Edit ONLY dep/dep.go (signature unchanged: Limit() int now returns 8, so TestAllowed(5, 10, 20)
	// still passes baseline unmodified, yet no longer exercises boundary v == 8 -> [boundary-miss]!).
	if err := os.WriteFile(filepath.Join(modDir, "dep", "dep.go"), []byte("package dep\n\nfunc Limit() int { return 8 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	err := Run(context.Background(), []string{"./app"}, &out, &errOut)
	if !errors.Is(err, ErrGapsFound) {
		t.Fatalf("expected transitive dep edit to invalidate ./app cache and detect [boundary-miss], got err=%v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "[boundary-miss]") {
		t.Errorf("expected [boundary-miss] after dep edit, got:\n%s", out.String())
	}

	// Adding //offby:skip comment in app/app.go must invalidate and skip the check (0 checks).
	if err := os.WriteFile(filepath.Join(modDir, "app", "app.go"), []byte(`package app

import "example.com/transmod/dep"

func Allowed(v int) bool {
	return v >= dep.Limit() //offby:skip
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./app"}, &out, &errOut); err != nil {
		t.Fatalf("expected nil after adding //offby:skip, got %v", err)
	}
	if !strings.Contains(errOut.String(), "no checks found") {
		t.Errorf("expected 'no checks found' after //offby:skip, got:\n%s", errOut.String())
	}
}

func TestCache_InvalidatesOnTestLogEnvFileAndGoCleanTestcache(t *testing.T) {
	goCacheDir := t.TempDir()
	// Route GOCACHE to goCacheDir (with OFFBY_CACHE unset so ResolveEnv places offby's cache
	// under goCacheDir/offby and honors goCacheDir/testexpire.txt from `go clean -testcache`).
	t.Setenv("OFFBY_CACHE", "")
	t.Setenv("GOCACHE", goCacheDir)

	modDir := t.TempDir()
	writeFiles(t, modDir, map[string]string{
		"go.mod":             "module example.com/inputsmod\n\ngo 1.21\n",
		"testdata/bound.txt": "10\n",
		"gate.go": `package inputsmod

func Pass(n int) bool {
	return n >= 10
}
`,
		"gate_test.go": `package inputsmod

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestPass(t *testing.T) {
	raw, err := os.ReadFile("testdata/bound.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if Pass(b - 1) {
		t.Fatal("below bound must fail")
	}
	if os.Getenv("OFFBY_TEST_ASSERT_EQ") == "1" {
		if !Pass(b) {
			t.Fatal("at bound must pass")
		}
	} else {
		_ = Pass(b) // executes boundary without asserting return value -> [weak-assertion]!
	}
}
`,
	})
	// Backdate testdata/bound.txt past ModTimeCutoff (2s) so `go test`'s mtime race guard permits caching.
	fixturePath := filepath.Join(modDir, "testdata", "bound.txt")
	past := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(fixturePath, past, past); err != nil {
		t.Fatal(err)
	}
	chdir(t, modDir)

	t.Setenv("OFFBY_TEST_ASSERT_EQ", "1")
	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("cold run failed: %v\nstderr:\n%s", err, errOut.String())
	}

	// Same env + file hits cache.
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("warm run failed: %v", err)
	}
	if !strings.Contains(errOut.String(), "(cached)") {
		t.Fatalf("expected (cached) hit, got:\n%s", errOut.String())
	}

	// Changing consulted env var invalidates testInputsID and catches [weak-assertion]!
	t.Setenv("OFFBY_TEST_ASSERT_EQ", "0")
	out.Reset()
	errOut.Reset()
	err := Run(context.Background(), []string{"./..."}, &out, &errOut)
	if !errors.Is(err, ErrGapsFound) || !strings.Contains(out.String(), "[weak-assertion]") {
		t.Fatalf("expected env var change to invalidate cache and find [weak-assertion], got err=%v\nstdout:\n%s", err, out.String())
	}

	// Restoring env var hits the earlier cached entry again!
	t.Setenv("OFFBY_TEST_ASSERT_EQ", "1")
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("restored env run failed: %v", err)
	}
	if !strings.Contains(errOut.String(), "(cached)") {
		t.Fatalf("expected restored env var to hit cache, got:\n%s", errOut.String())
	}

	// Simulate `go clean -testcache` writing current timestamp to $GOCACHE/testexpire.txt.
	expireStamp := fmt.Sprintf("%d\n", time.Now().Add(time.Second).UnixNano())
	if err := os.WriteFile(filepath.Join(goCacheDir, "testexpire.txt"), []byte(expireStamp), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("post-expire run failed: %v", err)
	}
	if strings.Contains(errOut.String(), "(cached)") {
		t.Errorf("expected testexpire.txt to expire cached entry, got:\n%s", errOut.String())
	}

	// Editing testdata/bound.txt to "25\n" invalidates testInputsID and triggers baseline failure!
	if err := os.WriteFile(fixturePath, []byte("25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newer := time.Now().Add(-5 * time.Second)
	if err := os.Chtimes(fixturePath, newer, newer); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	err = Run(context.Background(), []string{"./..."}, &out, &errOut)
	if !errors.Is(err, ErrBaseline) {
		t.Fatalf("expected modified testdata fixture to invalidate cache and fail baseline, got %v", err)
	}
}

func TestCache_PinpointSubsetMergeAndCoverMode(t *testing.T) {
	t.Setenv("OFFBY_CACHE", t.TempDir())

	modDir := t.TempDir()
	writeFiles(t, modDir, map[string]string{
		"go.mod": "module example.com/subsetmod\n\ngo 1.21\n",
		"calc.go": `package subsetmod

func First(a int) bool {
	return a >= 5
}

func Second(b int) bool {
	return b >= 20
}
`,
		"calc_test.go": `package subsetmod

import "testing"

func TestCalc(t *testing.T) {
	if First(4) || !First(5) {
		t.Fatal("First")
	}
	// Second intentionally misses boundary 20 on first check? Wait: test both boundaries
	// for First, and test Second at 10 and 30 so Second is a [boundary-miss]!
	if Second(10) || !Second(30) {
		t.Fatal("Second")
	}
}
`,
	})
	chdir(t, modDir)

	// 1. Pinpoint line 4 (First: verified) passes and caches ONLY line 4.
	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"calc.go:4"}, &out, &errOut); err != nil {
		t.Fatalf("pinpoint line 4 failed: %v", err)
	}

	// 2. Running full package MUST NOT falsely pass from line 4's partial cache entry: line 8 is a gap!
	out.Reset()
	errOut.Reset()
	err := Run(context.Background(), []string{"./..."}, &out, &errOut)
	if !errors.Is(err, ErrGapsFound) || !strings.Contains(out.String(), "calc.go:8:") {
		t.Fatalf("full package run must still detect gap on line 8, got err=%v\nstdout:\n%s", err, out.String())
	}

	// 3. -cover mode caches baseline boundary coverage (50.0% 1/2) and replays it on warm run.
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"-cover", "./..."}, &out, &errOut); err != nil {
		t.Fatalf("cold -cover failed: %v", err)
	}
	wantCoverOut := out.String()
	if !strings.Contains(wantCoverOut, "Boundary coverage: 50.0% (1/2)") {
		t.Fatalf("unexpected cold -cover stdout:\n%s", wantCoverOut)
	}

	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"-cover", "./..."}, &out, &errOut); err != nil {
		t.Fatalf("warm -cover failed: %v", err)
	}
	if out.String() != wantCoverOut {
		t.Errorf("warm -cover stdout differed from cold run:\ngot:\n%s\nwant:\n%s", out.String(), wantCoverOut)
	}
	if strings.Contains(errOut.String(), "building test binaries...") ||
		strings.Contains(errOut.String(), "verifying baseline") {
		t.Errorf("warm -cover run should skip building and baseline, got stderr:\n%s", errOut.String())
	}

	// 4. Fix Second's boundary test so full package `./...` passes, then verify pinpoint `calc.go:8` hits cache!
	if err := os.WriteFile(filepath.Join(modDir, "calc_test.go"), []byte(`package subsetmod

import "testing"

func TestCalc(t *testing.T) {
	if First(4) || !First(5) {
		t.Fatal("First")
	}
	if Second(19) || !Second(20) {
		t.Fatal("Second")
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"./..."}, &out, &errOut); err != nil {
		t.Fatalf("fixed full package run failed: %v\nstderr:\n%s", err, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"calc.go:8"}, &out, &errOut); err != nil {
		t.Fatalf("pinpoint line 8 after full cache failed: %v", err)
	}
	if !strings.Contains(errOut.String(), "1 checks passed (0 gaps) (cached)") {
		t.Errorf("expected pinpoint calc.go:8 to hit full-package cache, got stderr:\n%s", errOut.String())
	}
}

func TestMergeVerificationSummary_AllClassifications(t *testing.T) {
	cached := map[string][]linter.Result{
		"a": {{Passed: true, Cached: true}},
	}
	fresh := map[string][]linter.Result{
		"b": {
			{Passed: true},
			{TimedOut: true},
			{Canceled: true},
			{Err: errors.New("boom")},
			{}, // gap
		},
	}
	s := mergeVerificationSummary([]string{"a", "b"}, cached, fresh, time.Second)
	if s.Total != 6 || s.Cached != 1 || s.Passed != 2 || s.TimedOut != 1 || s.Canceled != 1 || s.Errors != 1 || s.Gaps != 1 {
		t.Fatalf("unexpected summary aggregation: %+v", s)
	}
}
