# offby

[![CI](https://github.com/fchimpan/offby/actions/workflows/ci.yml/badge.svg)](https://github.com/fchimpan/offby/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/fchimpan/offby)](https://goreportcard.com/report/github.com/fchimpan/offby)
[![Go Version](https://img.shields.io/badge/Go-%3E%3D1.24-00ADD8?logo=go)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**100% line coverage lies. `offby` is a fast Go test linter & boundary verifier that catches the off-by-one and assertion gaps `go test -cover` misses — in seconds.**

Suppose `IsAdult` returns `age >= 18`. Tests for ages `10` and `25` reach **100% statement coverage** in `go test -cover` — yet both tests still pass if `>=` silently becomes `>`.

```console
$ offby .
adult.go:4:13: [boundary-miss] age == 18 never tested
  return age >= 18
             ^^
  Observed: age = 10 / age = 25
  Reached by: TestIsAdult adult_test.go:8
```

Add `IsAdult(18)` to your test and re-verify that exact line in milliseconds:

```console
$ offby adult.go:4
offby: 1 checks passed (0 gaps) in 9ms
```

---

## Why `offby`?

`go test -cover` only checks whether a line *executed*, not whether its boundary values or return values were *verified*. `offby` works like **`go vet` / `golangci-lint` for your test suite**:

- **Linter-fast (single compile & `go test`-grade cache)** — Compiles one instrumented test binary per package. Unreached checks (`[uncovered]`) and ordered comparisons whose `a == b` boundary was never exercised (`[boundary-miss]`) are diagnosed **instantly from a single baseline pass without spawning extra test processes**, and verified packages are cached automatically using `go test`'s two-level `BuildID` + `-test.testlogfile` (`getenv` / `open` / `stat`) mechanism (use `-count=1` to bypass or `go clean -testcache` to expire).
- **Runtime value & test-site hints, not guesswork** — Reports the exact boundary value missing and which test to update (`boundary age == 18 was never tested (saw age = 10, 25) in TestIsAdult (adult_test.go:8)`) or the exact test and line where a condition flipped yet passed (`flipped in TestCheckAccess (auth_test.go:24, true -> false)`).
- **Pinpoint `file.go:line` targets** — Lint an entire repo (`./...`), only changed lines (`-diff origin/main`), a single file (`calc.go`), or one line (`calc.go:18`).
- **High signal, zero config** — Targets only comparison boundaries (`>`, `>=`, `<`, `<=`) and equality checks (`==`, `!=`). Automatically skips generated code, constant checks, equivalent clamps/min-max (`if x < y { x = y }`), and idiomatic error propagation (`if err != nil { return err }`).
- **Built for PRs, Code Scanning & AI coding agents** — Official 2-line GitHub Action (`uses: fchimpan/offby@main`), native GitHub Actions annotations + `$GITHUB_STEP_SUMMARY` (`-format github`), SARIF 2.1.0 (`-format sarif`) for GitHub Code Scanning & IDE viewers, JSON/NDJSON (`-format json`), and a ready-to-use Agent Skill ([`skills/offby/SKILL.md`](skills/offby/SKILL.md)).
- **Non-destructive & zero dependencies** — Uses Go's `-overlay` flag and standard library only; your source files are never modified.

---

## Installation

```bash
go install github.com/fchimpan/offby/cmd/offby@latest
```

Pre-built binaries for Linux, macOS, and Windows are available on the [Releases](https://github.com/fchimpan/offby/releases) page (published as GitHub Immutable Releases with SLSA build provenance attestations):

```bash
# Verify downloaded archive provenance with GitHub CLI
gh attestation verify offby_<version>_<os>_<arch>.tar.gz --repo fchimpan/offby
```

> **Target module requirement:** The module being linted must declare `go 1.20` or later in `go.mod` (required by `offby`'s generated generic comparison helpers).

---

## 3-Step Adoption

### 1. Audit boundary coverage in `1× go test` time (non-blocking)

Use `-cover` to run each package’s tests once and report missed boundaries. Gaps do not fail this audit.

```console
$ offby -cover ./...
adult.go:4:13: [boundary-miss] boundary age == 18 was never tested (saw age = 10, 25) in TestIsAdult (adult_test.go:8)
handler.go:44:9: [boundary-miss] boundary retries == maxRetries (3) was never tested (saw retries = 0, 2) in TestRetry (handler_test.go:19)
Boundary coverage: 75.0% (6/8)
```

### 2. Gate new & changed code in Pull Requests

Enforce zero boundary or assertion gaps on lines touched in a PR — without failing on untouched legacy files:

```yaml
# .github/workflows/offby.yml
name: Test Linter
on: [pull_request]
jobs:
  offby:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: fchimpan/offby@main # or pin to a release tag / commit SHA
```

`fchimpan/offby` resolves the latest attested release on `@main` or pins directly to the immutable release tag / commit SHA referenced by `uses:` (compatible with `gh actions-lock`, Renovate, and Dependabot), verifies both its SHA-256 checksum and GitHub SLSA build provenance attestation (`gh attestation verify`), automatically scopes PR runs to lines changed against `origin/${{ github.base_ref }}` (even on shallow checkouts without `fetch-depth: 0`), places inline annotations directly on the PR diff, and writes a Markdown report to `$GITHUB_STEP_SUMMARY`.

To upload findings to **GitHub Code Scanning** (or VS Code SARIF Viewer) via SARIF 2.1.0:

```yaml
      - uses: actions/checkout@v4
      - uses: fchimpan/offby@main
        with:
          format: sarif
          issues-exit-code: '0'
      - uses: github/codeql-action/upload-sarif@v3
        with:
          sarif_file: offby.sarif
```

### 3. Guardrail AI-written tests (Codex, Gemini / Antigravity, Cursor, Claude Code)

AI coding agents routinely hit 95%+ line coverage while missing off-by-one boundaries and assertions. Install the bundled [`skills/offby/SKILL.md`](skills/offby/SKILL.md) skill or add one line to your `AGENTS.md`:

```bash
# Install skill (e.g. ~/.agents/skills/offby or ~/.claude/skills/offby)
mkdir -p ~/.agents/skills/offby && curl -fsSL https://raw.githubusercontent.com/fchimpan/offby/main/skills/offby/SKILL.md -o ~/.agents/skills/offby/SKILL.md
```

```markdown
<!-- Add to AGENTS.md -->
After editing Go code or tests, run `offby -diff HEAD ./...` and fix any `[boundary-miss]` or `[weak-assertion]` findings (re-verify single lines with `offby file.go:line`).
```

---

## Quick Start

```bash
# Lint all packages (prints file:line:col findings to stdout; exits 1 if gaps exist)
offby ./...

# Report gaps without failing CI. Execution errors still fail the job.
offby -issues-exit-code 0 ./...

# Pinpoint a single file, line, or line range while iterating
offby pkg/calc/calc.go
offby pkg/calc/calc.go:18
offby pkg/calc/calc.go:10-25

# Audit boundary coverage only (single baseline pass, exits 0)
offby -cover ./...

# Lint only lines changed relative to main
offby -diff origin/main ./...

# Verbose mode: show PASS/FAIL for every check, source snippet with ^ caret, and go test output
offby -v ./pkg/calc

# Force a fresh uncached run (same idiom as `go test -count=1`)
offby -count=1 ./...

# Only run tests matching a regexp
offby -run TestCheckAccess ./pkg/auth

# Preview discovered checks without running tests
offby -dry-run ./...

# JSON output (add -v for streaming NDJSON)
offby -format json ./...

# SARIF 2.1.0 output for GitHub Code Scanning / VS Code SARIF Viewer
offby -format sarif ./... > offby.sarif
```

---

## Lint Rules & Diagnostics

`offby` verifies two high-signal operator families and classifies every gap automatically using runtime baseline telemetry:

| Operator Family | Verification Check | When behavior changes |
|---|---|---|
| `>`, `>=`, `<`, `<=` | Add or remove `=` | At the exact boundary `a == b` |
| `==`, `!=` | Swap `==` and `!=` | Every time the comparison executes |

### Diagnostic Rules

| Rule Tag | What happened | How to fix |
|---|---|---|
| `[boundary-miss]` | Ordered comparison ran, but `a == b` was never exercised | Add a boundary test case with the exact value in the named `TestXxx (file_test.go:line)` |
| `[weak-assertion]` | The comparison's boolean outcome flipped at runtime, yet all tests passed | Assert the affected return value / side effect in the named `TestXxx (file_test.go:line)`, or add `//offby:skip` if equivalent |
| `[uncovered]` | No test executed this comparison | Add a test covering this code path |
| `[no-tests]` | Package has no `*_test.go` files | Add unit tests for the package |

### Example Output

**Default (`-format lint`)** prints each finding to stdout as its check finishes. Findings appear in completion order, which can vary between runs. Successful checks stay silent. In a terminal, offby shows the source, highlights the comparison, and attributes the exact boundary or boolean flip site:

```text
handler.go:44:9: [weak-assertion] changing >= to > still passes
  if retries >= maxRetries {
             ^^
  Flipped in: TestRetry handler_test.go:19 (retries == maxRetries = 3, true -> false)
  Hint: Assert the affected return value or side effect, or add //offby:skip if equivalent.
```

The progress line updates on stderr after each check. It shows the number of completed checks, the gap count, and elapsed time since verification started.

```text
offby: 312/510 (61%) | gaps: 3 | 2m14s
```

When the run finishes, stderr shows the totals and a breakdown by rule.

```text
offby: 510 checks (494 passed, 16 gaps, 96.9% verified) in 5m14.044s
  boundary-miss: 8, weak-assertion: 2, uncovered: 6
```

In CI, offby keeps the single-line diagnostics and omits the updating progress line.

Redirect stdout to save one line per finding. For example, `offby ./... > findings.txt` produces a file like this:

```text
calc.go:5:12: [boundary-miss] >= to > not caught: boundary age == 18 was never tested (saw age = 10, 25) in TestIsAdult (calc_test.go:11)
calc.go:18:7: [weak-assertion] == to != not caught: flipped in TestCheckAccess (calc_test.go:24, true -> false), yet all tests still passed (missing assertion or equivalent condition)
calc.go:24:9: [uncovered] < to <= not caught: no test executed this comparison
```

**Verbose (`offby -v`)** — inspects every check (`PASS`, `FAIL`, `TIMEOUT`, `ERROR`), code snippet, caret, and captured `go test` output:

```console
$ offby -v ./pkg/calc
FAIL calc.go:5:12: [boundary-miss] >= to > (0.00s)
        return age >= 18
                   ^^
        Hint: boundary age == 18 was never tested (saw age = 10, 25) in TestIsAdult (calc_test.go:11)
PASS calc.go:13:11: > to >= (0.63s)
        --- FAIL: TestMaxBoundary (0.00s)
            calc_test.go:19: expected limit error at 100
```

---

## Suppressing Equivalent Checks (`//offby:skip`)

Some comparisons produce identical observable behavior at equality (for example, an idempotent fast-path check). Use `//offby:skip` without adding any dependencies:

```go
// Function-level skip
//offby:skip
func legacyCompare(a, b int) bool {
    return a > b
}

// Block-level skip (skips the entire if / for / switch / select / closure block)
if err != nil { //offby:skip
    if errors.Is(err, context.Canceled) {
        return nil, ErrCanceled
    }
    return nil, fmt.Errorf("fetch: %w", err)
}

// Line-level skip (inline or standalone comment immediately above a line/block)
if a > b { //offby:skip
    return 1
}
```

### Automatically Skipped Noise

`offby` skips known false-positive patterns out of the box:

| Pattern | Example | Why skipped |
|---|---|---|
| Generated files | `// Code generated ... DO NOT EDIT.` | Not hand-maintained (`ast.IsGenerated`) |
| Unequal compile-time constants | `unsafe.Sizeof(uintptr(0)) > 4` | `>` and `>=` evaluate to the identical constant boolean |
| Equivalent local clamps / truncation / min-max | `if x < y { x = y }`, `if len(s) > n { s = s[:n] }`, `if a > b { return a }; return b` | Both branches yield the identical value at equality with no side effects |
| Simple error propagation | `if err != nil { return T{}, fmt.Errorf("...: %w", err) }` | Idiomatic propagation; compound checks (`err != nil && !retry`) and success checks (`err == nil`) are still verified (disable via `-skip-err-propagation=false`) |

---

## CLI Reference

```text
offby [flags] [packages | file.go[:line[-end]] ...]
```

Positional arguments default to `./...` and accept Go package patterns (`./...`, `./pkg/calc`) as well as pinpoint `.go` file, single-line (`calc.go:18`), and line-range (`calc.go:10-25`) targets.

| Flag | Default | Description |
|---|---|---|
| `-cover` | `false` | Report boundary coverage and stop after the baseline pass (exits `0`) |
| `-count` | `1` | Run each test `n` times. Setting `-count=1` (or `GOFLAGS=-count=1`) explicitly disables test result caching, matching `go test` |
| `-diff` | | Only lint lines changed relative to this git ref (e.g. `origin/main`, `HEAD`) |
| `-format` | `lint` | Output format: `lint`, `json`, `github`, or `sarif` |
| `-json` | `false` | Shorthand for `-format json` (add `-v` for streaming NDJSON) |
| `-v` | `false` | Show every check (`PASS`/`FAIL`/`TIMEOUT`), code snippet, and `go test` output |
| `-dry-run` | `false` | List discovered checks without running tests |
| `-run` | | Regexp forwarded to `go test -run` |
| `-tags` | | Comma-separated build tags forwarded to `go list` and `go test` |
| `-short` | `false` | Forward `-test.short` to test binaries |
| `-workers` | `NumCPU` | Max concurrent package builds / test processes |
| `-timeout` | `30s` | Time limit per package baseline and per test process. Individual checks use a shorter adaptive limit when possible unless you set this flag. |
| `-threshold` | `0` | Minimum verified % (`0`–`100`). At `0`, any gap fails the quality check. |
| `-issues-exit-code` | `1` | Exit code for a failed quality check. Set to `0` to report gaps without failing CI. |
| `-skip-err-propagation` | `true` | Skip idiomatic `if err != nil { return err }` propagation |
| `-version` | | Print version and exit |

### Exit Codes

| Code | Meaning |
|---|---|
| `0` | Checks passed, met the threshold, or ran with `-issues-exit-code 0`. Also returned for successful `-cover`, `-dry-run`, or no eligible checks. |
| `1` | Checks completed with gaps or a verified rate below the configured threshold. |
| `2` | Invalid configuration, discovery or build failure, failed baseline, check execution error, or output error. |
| `130` | Run interrupted, for example with Ctrl+C. |

`-issues-exit-code 0` only changes status `1`. A baseline timeout prevents verification and returns `2`. A timeout during an individual comparison check counts as a detected change in the verified rate.

For example, a run with 96.9% verified and no execution errors returns `0` with `-threshold 95` and `1` with `-threshold 98`. The threshold uses the unrounded rate.

If the baseline times out, try `offby -timeout 3m ./...`. This gives each package baseline and each test process up to three minutes. The full run can take longer.

### Test Result Caching (`go test`-Compatible)

Like `go test` in package list mode, `offby` automatically caches verified package results (0 gaps, 0 errors) and `-cover` baselines so repeat runs across multi-package repositories skip `go test -c` compilation and test execution (`(cached)`):

- **Two-level `BuildID` + `testlogfile` invalidation** — Cache keys incorporate the `offby` binary digest, package source/test/embed SHA-256 digests, transitive test dependency `BuildID`s from `go list`, and runtime environment variables (`os.Getenv`) and module-local files (`os.Open`, `os.Stat`, `os.Chdir`) recorded via Go's `-test.testlogfile` protocol (enforcing Go's 2-second `ModTimeCutoff` against sub-second mtime races).
- **Idiomatic controls** — Pass `-count=1` (or `GOFLAGS=-count=1`) to bypass caching for a run, run `go clean -testcache` to expire cached entries via `$GOCACHE/testexpire.txt`, set `GOCACHE=off` or `OFFBY_CACHE=off` to disable caching, or set `GODEBUG=gocachetest=1` to inspect cache hit/miss reasons on `stderr`.

### JSON Output (`-format json` / `-json`)

- `offby -format json` — Single summary object (`total`, `passed`, `timed_out`, `gaps`, `errors`, `canceled`, `cached`, `verified_rate`, `duration`, `results`) where each result reports `status` (`passed`, `gap`, `timeout`, `error`, `canceled`), `cached` (`true` when satisfied from cache), `rule` (`boundary-miss`, `weak-assertion`, `uncovered`, `no-tests`), `boundary` operand samples & reaching `tests` call sites (`test`, `file`, `line`), and `flips` test call sites (`test`, `file`, `line`, `original`, `flipped`, `value`).
- `offby -format json -v` — Streaming NDJSON (one result line per check, followed by final summary).
- `offby -cover -format json` — Single boundary coverage object (`total`, `covered`, `boundary_coverage`, `results`).
- `offby -dry-run -format json` — Array of discovered check locations (`file`, `package`, `line`, `column`, `original`, `replacement`, `desc`, `source`).

### SARIF Output (`-format sarif`)

- `offby -format sarif` — Emits an OASIS SARIF 2.1.0 log on `stdout` (progress/summary on `stderr`) with rule metadata (`boundary-miss`, `weak-assertion`, `uncovered`, `no-tests`), UTF-16 code-unit column regions, source snippets, and `relatedLocations` linking each gap directly to the reaching or flipped `TestXxx` site in `*_test.go`.
- Gaps use level `"error"` by default, or `"warning"` when `-threshold` is satisfied or when auditing with `offby -cover -format sarif`.

### GitHub Action Inputs (`fchimpan/offby`)

| Input | Default | Description |
|---|---|---|
| `targets` | `./...` | Space- or newline-separated Go package patterns or `file.go[:line[-end]]` targets |
| `working-directory` | `.` | Working directory relative to repository root |
| `diff` | `auto` | Git ref to diff against (`auto` uses `origin/<base_ref>` on `pull_request`; `none` lints all targets) |
| `format` | `github` | Output format: `github`, `sarif`, `json`, or `lint` |
| `sarif-file` | `offby.sarif` | Destination file when `format: sarif` (also exposed as `outputs.sarif-file`) |
| `cover` | `false` | Run non-blocking baseline boundary coverage audit (`-cover`) |
| `threshold` | | Minimum verified % (`0`–`100`) |
| `issues-exit-code` | `1` | Exit code when gaps exist (`0` to report without failing CI) |
| `timeout` | | Per-package baseline and per-test timeout ceiling (e.g. `30s`, `3m`) |
| `args` | | Additional flags forwarded to `offby` (e.g. `-tags integration -short`) |
| `version` | `auto` | Matches the pinned `uses:` release tag / commit SHA automatically, or resolves `latest` on branch refs (also accepts an explicit release tag, `latest`, or `source`) |
| `verify-attestation` | `auto` | Verify GitHub SLSA build provenance attestation (`auto`, `true`, or `false`) |

---

## How It Works

1. **Discover & Filter** — Parses non-test `.go` files via `go/parser` & `go/types` (pre-filtering to changed packages in `-diff` mode), filters by pinpoint `file.go[:line[-end]]` targets, `-diff` changed lines, `//offby:skip`, and built-in equivalence rules.
2. **Single-Compile Overlay Instrumentation** — Embeds all selected checks for a package into one temporary `-overlay` runtime switched at runtime via `OFFBY_ID` (single-compile runtime condition switching, avoiding per-check recompilation) and builds **one** test binary per package. Source files on disk are untouched.
3. **Baseline Telemetry Pass** — Runs each test binary once unmodified (`OFFBY_ID=0`), recording reachability, per-site execution bounds, which top-level tests exercised each check (or hit `a == b` for ordered checks), and closest `<` / `>` operand values. Fails fast if the unmodified test suite is broken.
4. **Zero-Process & Routed Runtime Verification** — Immediately flags `[uncovered]` and `[boundary-miss]` checks in `0s` without spawning subprocesses (mathematically exact across all Go ordered types, including `NaN` and `±0.0`). Remaining checks route `-test.run` directly to the reaching tests (confirming survivors and unflipped failures against the full suite to prevent false positives or order-dependency false kills), capturing exact test call-stack flip traces for `[weak-assertion]` diagnostics and aborting runaway infinite loops in milliseconds.

---

## License

MIT
