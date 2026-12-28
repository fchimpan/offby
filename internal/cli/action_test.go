package cli

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// extractActionStepScripts extracts the two composite bash step bodies
// ("Install offby" and "Run offby") from the root action.yml without external
// YAML dependencies.
func extractActionStepScripts(t *testing.T, actionPath string) (installScript, runScript string) {
	t.Helper()
	raw, err := os.ReadFile(actionPath)
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	var blocks []string
	lines := strings.Split(string(raw), "\n")
	for i := 0; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r") != "      run: |" {
			continue
		}
		var body []string
		for i++; i < len(lines); i++ {
			line := strings.TrimRight(lines[i], "\r")
			if line == "" {
				body = append(body, "")
				continue
			}
			if !strings.HasPrefix(line, "        ") {
				i--
				break
			}
			body = append(body, strings.TrimPrefix(line, "        "))
		}
		blocks = append(blocks, strings.Join(body, "\n"))
	}
	if len(blocks) != 2 {
		t.Fatalf("expected 2 run blocks in action.yml, got %d", len(blocks))
	}
	return blocks[0], blocks[1]
}

func TestActionYML_InstallChecksumAndShallowPRAndSARIF(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX bash action test runs on unix hosts")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	installScript, runScript := extractActionStepScripts(t, filepath.Join(repoRoot, "action.yml"))

	// Build real offby binary once and package it as a release tar.gz + checksums.txt.
	tmp := t.TempDir()
	builtBin := filepath.Join(tmp, "offby")
	buildCmd := exec.Command("go", "build", "-o", builtBin, "./cmd/offby")
	buildCmd.Dir = repoRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build offby failed: %v\n%s", err, string(out))
	}

	releaseDir := filepath.Join(tmp, "releases", "v0.9.9")
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	archiveName := fmt.Sprintf("offby_0.9.9_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	archivePath := filepath.Join(releaseDir, archiveName)
	writeTarGzBinary(t, archivePath, "offby", builtBin)

	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archiveBytes)
	checksumLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)
	checksumPath := filepath.Join(releaseDir, "checksums.txt")
	if err := os.WriteFile(checksumPath, []byte(checksumLine), 0o644); err != nil {
		t.Fatal(err)
	}

	baseEnv := append(os.Environ(),
		"RUNNER_TEMP="+tmp,
		"OFFBY_RELEASE_BASE_URL=file://"+filepath.ToSlash(filepath.Join(tmp, "releases")),
	)

	// 1. Verify install with INPUT_VERSION=auto pins directly to ACTION_REF (v0.9.9)
	// and enforces SLSA attestation verification via gh attestation verify when requested.
	mockBinDir := filepath.Join(tmp, "mock-bin")
	if err := os.MkdirAll(mockBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	attestLog := filepath.Join(tmp, "attest.log")
	mockGH := filepath.Join(mockBinDir, "gh")
	mockGHScript := `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "` + attestLog + `"
if [ "${MOCK_GH_FAIL:-0}" = "1" ]; then
  echo "attestation verification failed" >&2
  exit 1
fi
`
	if err := os.WriteFile(mockGH, []byte(mockGHScript), 0o755); err != nil {
		t.Fatal(err)
	}

	ghPathFile := filepath.Join(tmp, "github_path")
	if err := os.WriteFile(ghPathFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", installScript)
	cmd.Env = append(baseEnv,
		"PATH="+mockBinDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"INPUT_VERSION=auto",
		"ACTION_REF=v0.9.9",
		"INPUT_VERIFY_ATTESTATION=true",
		"INPUT_GITHUB_TOKEN=dummy-token",
		"ACTION_PATH="+repoRoot,
		"GITHUB_PATH="+ghPathFile,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install step failed: %v\n%s", err, string(out))
	}
	installedDirBytes, err := os.ReadFile(ghPathFile)
	if err != nil {
		t.Fatal(err)
	}
	installedDir := strings.TrimSpace(string(installedDirBytes))
	if _, err := os.Stat(filepath.Join(installedDir, "offby")); err != nil {
		t.Fatalf("installed offby binary missing: %v", err)
	}
	attestCalls, err := os.ReadFile(attestLog)
	if err != nil {
		t.Fatalf("expected gh attestation verify calls to be logged: %v", err)
	}
	for _, wantArg := range []string{
		"attestation verify",
		"checksums.txt",
		archiveName,
		"--repo fchimpan/offby",
		"--signer-workflow fchimpan/offby/.github/workflows/release.yml",
		"--source-ref refs/tags/v0.9.9",
		"--deny-self-hosted-runners",
	} {
		if !strings.Contains(string(attestCalls), wantArg) {
			t.Errorf("attestation invocation missing %q:\n%s", wantArg, string(attestCalls))
		}
	}

	// 1b. Verify install fails closed when SLSA attestation verification fails.
	failAttestCmd := exec.Command("bash", "-c", installScript)
	failAttestCmd.Env = append(baseEnv,
		"PATH="+mockBinDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"MOCK_GH_FAIL=1",
		"INPUT_VERSION=auto",
		"ACTION_REF=v0.9.9",
		"INPUT_VERIFY_ATTESTATION=true",
		"INPUT_GITHUB_TOKEN=dummy-token",
		"ACTION_PATH="+repoRoot,
		"GITHUB_PATH="+ghPathFile,
	)
	if out, err := failAttestCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "attestation verification failed") {
		t.Fatalf("expected attestation failure to abort install, got err=%v\n%s", err, string(out))
	}

	// 2. Verify install rejects tampered checksums.txt.
	if err := os.WriteFile(checksumPath, []byte(strings.Repeat("0", 64)+"  "+archiveName+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tamperedCmd := exec.Command("bash", "-c", installScript)
	tamperedCmd.Env = append(baseEnv,
		"INPUT_VERSION=v0.9.9",
		"ACTION_PATH="+repoRoot,
		"GITHUB_PATH="+ghPathFile,
	)
	if out, err := tamperedCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got err=%v\n%s", err, string(out))
	}

	// 3. Create an origin repo with a baseline commit on main and a PR branch commit,
	// then make a shallow (depth=1) clone of the PR branch WITHOUT origin/main fetched.
	originDir := filepath.Join(tmp, "origin-repo")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit(originDir, "init", "-b", "main")
	writeFiles(t, originDir, map[string]string{
		"go.mod": "module example.com/act\n\ngo 1.21\n",
		"old.go": "package act\n\n// legacy untouched gap\nfunc Old(n int) bool { return n > 10 }\n",
		"old_test.go": `package act

import "testing"

func TestOld(t *testing.T) {
	if !Old(20) || Old(0) {
		t.Fatal("unexpected")
	}
}
`,
	})
	runGit(originDir, "add", ".")
	runGit(originDir, "commit", "-m", "initial main")

	runGit(originDir, "checkout", "-b", "pr-branch")
	writeFiles(t, originDir, map[string]string{"note1.txt": "commit 1\n"})
	runGit(originDir, "add", ".")
	runGit(originDir, "commit", "-m", "pr commit 1")

	writeFiles(t, originDir, map[string]string{"note2.txt": "commit 2\n"})
	runGit(originDir, "add", ".")
	runGit(originDir, "commit", "-m", "pr commit 2")

	writeFiles(t, originDir, map[string]string{
		"pr.go": "package act\n\nfunc IsAdult(age int) bool { return age >= 18 }\n",
		"pr_test.go": `package act

import "testing"

func TestIsAdult(t *testing.T) {
	if !IsAdult(25) || IsAdult(10) {
		t.Fatal("unexpected")
	}
}
`,
	})
	runGit(originDir, "add", ".")
	runGit(originDir, "commit", "-m", "add IsAdult with boundary miss")

	// Also advance main after pr-branch diverged so main and pr-branch only meet
	// 3 commits back on pr-branch and 2 commits back on main.
	runGit(originDir, "checkout", "main")
	writeFiles(t, originDir, map[string]string{"main_advance_1.txt": "m1\n"})
	runGit(originDir, "add", ".")
	runGit(originDir, "commit", "-m", "advance main 1")
	writeFiles(t, originDir, map[string]string{"main_advance_2.txt": "m2\n"})
	runGit(originDir, "add", ".")
	runGit(originDir, "commit", "-m", "advance main 2")

	shallowDir := filepath.Join(tmp, "shallow-pr")
	runGit(tmp, "clone", "--depth=1", "--branch", "pr-branch", "file://"+filepath.ToSlash(originDir), shallowDir)

	// Run action's "Run offby" step on the shallow PR checkout in default github format:
	// must auto-fetch origin/main, ignore untouched old.go, and flag pr.go!
	ghSummary := filepath.Join(tmp, "step_summary.md")
	ghOutput := filepath.Join(tmp, "gh_output_1")
	if err := os.WriteFile(ghOutput, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	pathWithOffby := installedDir + string(os.PathListSeparator) + os.Getenv("PATH")

	prRun := exec.Command("bash", "-c", runScript)
	prRun.Dir = shallowDir
	prRun.Env = append(os.Environ(),
		"PATH="+pathWithOffby,
		"INPUT_TARGETS=./...",
		"INPUT_DIFF=auto",
		"INPUT_FORMAT=github",
		"INPUT_SARIF_FILE=offby.sarif",
		"INPUT_COVER=false",
		"INPUT_THRESHOLD=",
		"INPUT_ISSUES_EXIT_CODE=1",
		"INPUT_TIMEOUT=30s",
		"INPUT_ARGS=   ",
		"GH_EVENT_NAME=pull_request",
		"GH_BASE_REF=main",
		"GH_WORKSPACE="+shallowDir,
		"GITHUB_STEP_SUMMARY="+ghSummary,
		"GITHUB_OUTPUT="+ghOutput,
	)
	prOut, prErr := prRun.CombinedOutput()
	if prErr == nil {
		t.Fatalf("expected exit code 1 on PR boundary miss, got nil\n%s", string(prOut))
	}
	outStr := string(prOut)
	if !strings.Contains(outStr, "::error file=pr.go,") || strings.Contains(outStr, "file=old.go") {
		t.Fatalf("expected PR annotation only on changed pr.go, got:\n%s", outStr)
	}

	// 4. Run action in SARIF mode with issues-exit-code=0: must succeed, write SARIF file, and set outputs.
	ghOutputSARIF := filepath.Join(tmp, "gh_output_sarif")
	if err := os.WriteFile(ghOutputSARIF, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sarifRun := exec.Command("bash", "-c", runScript)
	sarifRun.Dir = shallowDir
	sarifRun.Env = append(os.Environ(),
		"PATH="+pathWithOffby,
		"INPUT_TARGETS=./...",
		"INPUT_DIFF=auto",
		"INPUT_FORMAT=sarif",
		"INPUT_SARIF_FILE=reports/offby.sarif",
		"INPUT_COVER=false",
		"INPUT_THRESHOLD=",
		"INPUT_ISSUES_EXIT_CODE=0",
		"INPUT_TIMEOUT=30s",
		"INPUT_ARGS=",
		"GH_EVENT_NAME=pull_request",
		"GH_BASE_REF=main",
		"GH_WORKSPACE="+shallowDir,
		"GITHUB_OUTPUT="+ghOutputSARIF,
	)
	if out, err := sarifRun.CombinedOutput(); err != nil {
		t.Fatalf("SARIF action run with issues-exit-code=0 failed: %v\n%s", err, string(out))
	}
	sarifPath := filepath.Join(shallowDir, "reports", "offby.sarif")
	sarifBytes, err := os.ReadFile(sarifPath)
	if err != nil {
		t.Fatalf("read generated SARIF file: %v", err)
	}
	var sarifDoc struct {
		Version string `json:"version"`
		Runs    []struct {
			Results []struct {
				RuleID string `json:"ruleId"`
			} `json:"results"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(sarifBytes, &sarifDoc); err != nil {
		t.Fatalf("invalid SARIF written by action.yml: %v\n%s", err, string(sarifBytes))
	}
	if sarifDoc.Version != "2.1.0" || len(sarifDoc.Runs) != 1 || len(sarifDoc.Runs[0].Results) != 1 || sarifDoc.Runs[0].Results[0].RuleID != "boundary-miss" {
		t.Fatalf("unexpected SARIF content from action.yml: %+v", sarifDoc)
	}
	outVars, err := os.ReadFile(ghOutputSARIF)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outVars), "sarif-file="+sarifPath) || !strings.Contains(string(outVars), "exit-code=0") {
		t.Fatalf("unexpected GITHUB_OUTPUT:\n%s", string(outVars))
	}
}

func writeTarGzBinary(t *testing.T, destArchive, entryName, srcBin string) {
	t.Helper()
	binBytes, err := os.ReadFile(srcBin)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(destArchive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	hdr := &tar.Header{
		Name: entryName,
		Mode: 0o755,
		Size: int64(len(binBytes)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binBytes); err != nil {
		t.Fatal(err)
	}
}
