package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fchimpan/offby/internal/report"
)

func TestChangedLinesFileMatcher(t *testing.T) {
	emptyMatch := (ChangedLines{}).FileMatcher()
	if emptyMatch("/any/file.go") {
		t.Fatal("empty ChangedLines must match nothing")
	}

	realDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	changedFile := filepath.Join(realDir, "changed.go")
	unchangedFile := filepath.Join(realDir, "unchanged.go")
	for _, f := range []string{changedFile, unchangedFile} {
		if err := os.WriteFile(f, []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	linkDir := filepath.Join(t.TempDir(), "symdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	cl := ChangedLines{
		changedFile:                        {1: true},
		filepath.Join(realDir, "ghost.go"): {1: true}, // nonexistent entry exercises EvalSymlinks error branch
	}
	match := cl.FileMatcher()

	// 1. Direct path match
	if !match(changedFile) {
		t.Errorf("expected direct match for %s", changedFile)
	}
	// 2. Symlinked path match (twice to exercise !cached and cached branches)
	symChanged := filepath.Join(linkDir, "changed.go")
	if !match(symChanged) || !match(symChanged) {
		t.Errorf("expected symlink match for %s", symChanged)
	}
	// 3. Existing unmatched file (rp != "" && !realCL[rp])
	symUnchanged := filepath.Join(linkDir, "unchanged.go")
	if match(symUnchanged) || match(symUnchanged) {
		t.Errorf("unexpected match for unchanged file %s", symUnchanged)
	}
	// 4. Nonexistent path (rp == "")
	missing := filepath.Join(linkDir, "does_not_exist.go")
	if match(missing) || match(missing) {
		t.Errorf("unexpected match for missing file %s", missing)
	}
}

func TestDiffMode_PreFiltersUnchangedPackagesEndToEnd(t *testing.T) {
	repo := setupRepo(t, map[string]string{
		"go.mod": "module example.com/diffmono\n\ngo 1.24\n",
		"pkg/alpha/alpha.go": `package alpha

func UnchangedGap(n int) bool { return n >= 100 }
`,
		"pkg/alpha/alpha_test.go": `package alpha

import "testing"

func TestUnchangedGap(t *testing.T) {
	if UnchangedGap(10) || !UnchangedGap(200) {
		t.Fatal("unexpected")
	}
}
`,
		"pkg/beta/beta.go": `package beta

func Existing(n int) bool { return n > 0 }
`,
		"pkg/beta/beta_test.go": `package beta

import "testing"

func TestBeta(t *testing.T) {
	if Existing(0) || !Existing(1) {
		t.Fatal("existing")
	}
}
`,
	})

	t.Run("no_changed_go_files_exits_zero_immediately", func(t *testing.T) {
		writeRepoFile(t, repo, "README.md", "# docs only\n")
		chdirRepo(t, repo)

		var out, errOut bytes.Buffer
		if err := Run(context.Background(), []string{"-diff", "base", "-json", "./..."}, &out, &errOut); err != nil {
			t.Fatalf("expected 0 checks and nil error on docs-only diff, got %v\nstderr=%s", err, errOut.String())
		}
		var s report.JSONSummary
		if err := json.Unmarshal(out.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		if s.Total != 0 {
			t.Fatalf("expected Total=0, got %+v", s)
		}
	})

	t.Run("only_changed_package_is_analyzed_and_verified", func(t *testing.T) {
		writeRepoFile(t, repo, "pkg/beta/beta.go", `package beta

func Existing(n int) bool { return n > 0 }

func AddedGap(age int) bool { return age >= 18 }
`)
		writeRepoFile(t, repo, "pkg/beta/beta_test.go", `package beta

import "testing"

func TestBeta(t *testing.T) {
	if Existing(0) || !Existing(1) {
		t.Fatal("existing")
	}
	if AddedGap(10) || !AddedGap(25) {
		t.Fatal("added")
	}
}
`)
		chdirRepo(t, repo)

		var out, errOut bytes.Buffer
		err := Run(context.Background(), []string{"-diff", "base", "-json", "./..."}, &out, &errOut)
		if !errors.Is(err, ErrGapsFound) {
			t.Fatalf("expected ErrGapsFound for AddedGap, got %v\nstderr=%s", err, errOut.String())
		}
		var s report.JSONSummary
		if err := json.Unmarshal(out.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		if s.Total != 1 || s.Gaps != 1 || len(s.Results) != 1 {
			t.Fatalf("expected exactly 1 diff check (AddedGap), got %+v", s)
		}
		if s.Results[0].File != "pkg/beta/beta.go" || s.Results[0].Line != 5 || s.Results[0].Rule != "boundary-miss" {
			t.Fatalf("unexpected diff result: %+v", s.Results[0])
		}
	})
}
