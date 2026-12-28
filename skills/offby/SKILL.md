---
name: offby
description: Lint Go test suites for off-by-one boundary misses and weak assertions using `offby`. Use this skill after writing or modifying Go code or tests, before opening a PR, or when asked to verify boundary conditions and assertions that `go test -cover` misses.
---

# Go Test Linter & Boundary Verifier (`offby`)

Line coverage (`go test -cover`) only proves a line executed — it passes even when off-by-one boundaries (`>` vs `>=`) are untested or assertions ignore the result. `offby` lints Go test suites against comparison boundaries (`>`, `>=`, `<`, `<=`) and equality checks (`==`, `!=`) in a single package build and prints runtime value hints.

## Install (if `offby` is not on `PATH`)

```bash
go install github.com/fchimpan/offby/cmd/offby@latest
```

## Workflow for Coding Agents

### 1. Lint only what you changed

After writing or updating Go code or `*_test.go` files, run `offby` scoped to your diff or edited file:

```bash
# Uncommitted changes to implementation files
offby -diff HEAD ./...

# Branch changes relative to main
offby -diff origin/main ./...

# When only tests changed, target the implementation file or package
offby path/to/file.go
```

Findings stream to stdout in completion order. Redirect stdout for one `file:line:col: [rule] ...` line per finding. By default, exit `0` means success, `1` means test gaps, `2` means verification failed, and `130` means interruption. Treat incomplete runs as inconclusive. Use `-issues-exit-code 0` for a report-only run. It preserves execution failures and interruptions.

### 2. Act on each lint rule

| Rule | Meaning | Action |
|---|---|---|
| `[boundary-miss]` | Ordered comparison ran, never hit `a == b` | Add a case where the operands are equal in the named test. Observed values show the inputs already covered. |
| `[weak-assertion]` | Comparison flipped (`true -> false` or `false -> true`) in the named `TestXxx (file_test.go:line)`, yet tests still passed | Strengthen the assertion in that test, **or** add `//offby:skip` if both outcomes are genuinely equivalent by design |
| `[uncovered]` | No test executed the comparison | Add a test reaching that branch |
| `[no-tests]` | Package has no `*_test.go` files | Create unit tests for the package |

### 3. Recheck the affected lines

After adding or strengthening a test case, re-verify the exact line or range instead of re-running the whole repository:

```bash
offby path/to/file.go:42
offby path/to/file.go:35-50
```

## Guardrails

- **Never write tautological tests just to silence an equivalent check.** If changing `>` to `>=` or `==` to `!=` produces identical observable behavior for every valid input (e.g. an idempotent fast-path cache check), annotate the line or block with `//offby:skip` and a brief comment explaining why.
- Use `offby -cover ./...` for an instant `1x go test` boundary-coverage audit when exploring an unfamiliar codebase.
- Verified packages are cached automatically using `go test`'s build/testlog input semantics; pass `-count=1` (`offby -count=1 ./...`) only when you need to force an uncached re-run.
