package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/fchimpan/offby/internal/linter"
)

func decodeSARIF(t *testing.T, raw []byte) sarifLog {
	t.Helper()
	var doc sarifLog
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("invalid SARIF JSON: %v\nraw:\n%s", err, string(raw))
	}
	if doc.Version != "2.1.0" {
		t.Fatalf("unexpected SARIF version: %q", doc.Version)
	}
	if doc.Schema != sarifSchemaURI {
		t.Fatalf("unexpected SARIF $schema: %q", doc.Schema)
	}
	if len(doc.Runs) != 1 {
		t.Fatalf("expected 1 SARIF run, got %d", len(doc.Runs))
	}
	if doc.Runs[0].Tool.Driver.Name != "offby" {
		t.Fatalf("unexpected driver.name: %q", doc.Runs[0].Tool.Driver.Name)
	}
	if doc.Runs[0].Results == nil {
		t.Fatalf("run.results must be a non-null JSON array:\n%s", string(raw))
	}
	return doc
}

func TestReporter_SARIFFormat_SummaryAndRelatedLocations(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{Format: FormatSARIF, Version: "v0.9.2"}, &stdout, &stderr, "/repo")

	s := &linter.Summary{
		Total:    8,
		Passed:   2,
		TimedOut: 1,
		Canceled: 1,
		Gaps:     3,
		Errors:   1,
		Duration: 150 * time.Millisecond,
		Results: []linter.Result{
			{
				Point:  linter.CheckPoint{File: "/repo/pkg/ok.go", Line: 1, Column: 1, Desc: "> to >="},
				Passed: true,
			},
			{
				Point:    linter.CheckPoint{File: "/repo/pkg/to.go", Line: 2, Column: 1, Desc: "< to <="},
				TimedOut: true,
			},
			{
				Point:    linter.CheckPoint{File: "/repo/pkg/can.go", Line: 3, Column: 1, Desc: "== to !="},
				Canceled: true,
			},
			{
				Point: linter.CheckPoint{
					File:       "/repo/pkg/adult.go",
					Line:       1,
					Column:     10,
					Original:   token.GEQ,
					Desc:       ">= to >",
					SourceLine: "\treturn age >= 18",
				},
				Reason: linter.ReasonBoundaryMiss,
				Hint:   "boundary age == 18 was never tested (saw age = 10, 25) in TestIsAdult (adult_test.go:1)",
				Boundary: &linter.Boundary{
					Tests: []linter.TestSite{
						{Test: "TestIsAdult", File: "/repo/pkg/adult_test.go", Line: 1},
						{Test: "TestIsAdult", File: "/repo/pkg/adult_test.go", Line: 1}, // duplicate ignored
						{Test: "", File: "/repo/pkg/adult_test.go", Line: 9},            // unnamed site
						{Test: "SkippedNoLine", File: "/repo/pkg/adult_test.go", Line: 0},
						{Test: "SkippedNoFile", File: "", Line: 5},
					},
				},
			},
			{
				Point: linter.CheckPoint{
					File:       "/repo/pkg/auth.go",
					Line:       20,
					Column:     1,
					Original:   token.EQL,
					Desc:       "== to !=",
					SourceLine: "role == admin",
				},
				Reason: linter.ReasonWeakAssertion,
				Flips: []linter.Flip{
					{Test: "TestAuth", File: "/repo/pkg/auth_test.go", Line: 1, Original: true, Flipped: false},
					{Test: "TestAuth", File: "/repo/pkg/auth_test.go", Line: 1, Original: false, Flipped: true}, // duplicate ignored
					{Test: "", File: "/repo/pkg/auth_test.go", Line: 15, Original: false, Flipped: true},
					{Test: "TestBound", File: "/repo/pkg/auth_test.go", Line: 22, Original: true, Flipped: false, Value: "3"},
					{Test: "NoLine", File: "/repo/pkg/auth_test.go", Line: 0},
					{Test: "NoFile", File: "", Line: 10},
				},
			},
			{
				Point: linter.CheckPoint{
					File:       "/repo/pkg/unknown.go",
					Line:       0,
					Column:     0,
					Desc:       "< to <=",
					SourceLine: "   ",
				},
				Reason: linter.GapReason("custom_unknown"),
			},
			{
				Point: linter.CheckPoint{File: "/repo/pkg/err1.go", Line: 4, Column: 2, Desc: "!= to =="},
				Err:   errors.New("runner failed"),
			},
		},
	}

	rep.Summary(s)
	if err := rep.Err(); err != nil {
		t.Fatalf("unexpected reporter error: %v", err)
	}
	if !strings.Contains(stderr.String(), "offby: 8 checks (3 passed, 3 gaps, 1 errors, 1 canceled") {
		t.Errorf("expected summary on stderr, got: %q", stderr.String())
	}

	doc := decodeSARIF(t, stdout.Bytes())
	run := doc.Runs[0]
	if run.Tool.Driver.Version != "v0.9.2" {
		t.Errorf("driver.version = %q, want v0.9.2", run.Tool.Driver.Version)
	}
	if len(run.Tool.Driver.Rules) != 5 {
		t.Fatalf("expected 5 rules (4 base + error), got %d", len(run.Tool.Driver.Rules))
	}
	if len(run.Results) != 4 {
		t.Fatalf("expected 4 SARIF results, got %d", len(run.Results))
	}

	for i, res := range run.Results {
		if res.RuleIndex < 0 || res.RuleIndex >= len(run.Tool.Driver.Rules) {
			t.Fatalf("result[%d] ruleIndex %d out of range", i, res.RuleIndex)
		}
		if gotID := run.Tool.Driver.Rules[res.RuleIndex].ID; gotID != res.RuleIdOrEmpty() {
			t.Errorf("result[%d] ruleIndex %d points to %q, want %q", i, res.RuleIndex, gotID, res.RuleID)
		}
		if res.Level != "error" {
			t.Errorf("result[%d] level = %q, want error", i, res.Level)
		}
	}

	// Result 0: boundary-miss with exact Line=1, snippet, operator endColumn, and relatedLocations.
	r0 := run.Results[0]
	if r0.RuleID != "boundary-miss" || r0.RuleIndex != 0 {
		t.Errorf("r0 rule = (%q, %d), want (boundary-miss, 0)", r0.RuleID, r0.RuleIndex)
	}
	// Ensure ruleIndex: 0 is serialized in raw JSON (not dropped by omitempty).
	if !strings.Contains(stdout.String(), `"ruleIndex": 0`) {
		t.Errorf("expected explicit \"ruleIndex\": 0 in SARIF JSON:\n%s", stdout.String())
	}
	loc0 := r0.Locations[0].PhysicalLocation
	if loc0.ArtifactLocation.URI != "pkg/adult.go" || loc0.ArtifactLocation.URIBaseID != "%SRCROOT%" {
		t.Errorf("unexpected loc0 artifact: %+v", loc0.ArtifactLocation)
	}
	if loc0.Region == nil || loc0.Region.StartLine != 1 || loc0.Region.StartColumn != 10 || loc0.Region.EndColumn != 12 {
		t.Errorf("unexpected loc0 region: %+v", loc0.Region)
	}
	if loc0.Region.Snippet == nil || loc0.Region.Snippet.Text != "return age >= 18" {
		t.Errorf("unexpected loc0 snippet: %+v", loc0.Region.Snippet)
	}
	if len(r0.RelatedLocations) != 2 {
		t.Fatalf("expected 2 deduplicated relatedLocations on r0, got %d: %+v", len(r0.RelatedLocations), r0.RelatedLocations)
	}
	if r0.RelatedLocations[0].ID != 1 || r0.RelatedLocations[0].Message.Text != "Reached by TestIsAdult" || r0.RelatedLocations[0].PhysicalLocation.Region.StartLine != 1 {
		t.Errorf("unexpected r0 related[0]: %+v", r0.RelatedLocations[0])
	}
	if r0.RelatedLocations[1].ID != 2 || r0.RelatedLocations[1].Message.Text != "Reached by test" {
		t.Errorf("unexpected r0 related[1]: %+v", r0.RelatedLocations[1])
	}

	// Result 1: weak-assertion with Column=1, empty Hint, and flip relatedLocations.
	r1 := run.Results[1]
	if r1.RuleID != "weak-assertion" || r1.Message.Text != "== to != not caught" {
		t.Errorf("unexpected r1: %+v", r1)
	}
	reg1 := r1.Locations[0].PhysicalLocation.Region
	if reg1 == nil || reg1.StartColumn != 1 || reg1.EndColumn != 3 {
		t.Errorf("unexpected r1 region: %+v", reg1)
	}
	if len(r1.RelatedLocations) != 3 ||
		r1.RelatedLocations[0].Message.Text != "Flipped in TestAuth (true -> false)" ||
		r1.RelatedLocations[1].Message.Text != "Flipped (false -> true)" ||
		r1.RelatedLocations[2].Message.Text != "Flipped in TestBound (3, true -> false)" {
		t.Errorf("unexpected r1 relatedLocations: %+v", r1.RelatedLocations)
	}

	// Result 2: unknown reason falls back to uncovered; Line=0 omits region.
	r2 := run.Results[2]
	if r2.RuleID != "uncovered" || r2.Locations[0].PhysicalLocation.Region != nil {
		t.Errorf("unexpected r2: %+v", r2)
	}

	// Result 3: check execution error maps to "error" rule.
	r3 := run.Results[3]
	if r3.RuleID != "error" || !strings.Contains(r3.Message.Text, "!= to == check failed: runner failed") {
		t.Errorf("unexpected r3: %+v", r3)
	}
}

func (r sarifResult) RuleIdOrEmpty() string { return r.RuleID }

func TestWriteSARIFSummary_ThresholdAndDevVersionAndMultipleErrors(t *testing.T) {
	rpc := NewRelPathCache("/repo/sub")

	// Exact threshold boundary (50.0% >= 50.0) downgrades gap level to "warning";
	// version "dev" is omitted from tool.driver.
	var buf bytes.Buffer
	WriteSARIFSummary(&buf, &linter.Summary{
		Total:  2,
		Passed: 1,
		Gaps:   1,
		Results: []linter.Result{
			{Point: linter.CheckPoint{File: "/repo/sub/a.go", Line: 2, Column: 3, Desc: "> to >="}, Passed: true},
			{Point: linter.CheckPoint{File: "/repo/other.go", Line: 5, Column: 0, Desc: "< to <="}, Reason: linter.ReasonNoTests},
		},
	}, rpc, 50.0, "dev")

	if strings.Contains(buf.String(), `"version": "dev"`) {
		t.Errorf("dev version must be omitted:\n%s", buf.String())
	}
	doc := decodeSARIF(t, buf.Bytes())
	if got := doc.Runs[0].Results[0].Level; got != "warning" {
		t.Errorf("threshold met: got level %q, want warning", got)
	}
	// "../other.go" must omit %SRCROOT% uriBaseId, and Column=0 omits startColumn/endColumn.
	loc := doc.Runs[0].Results[0].Locations[0].PhysicalLocation
	if loc.ArtifactLocation.URI != "../other.go" || loc.ArtifactLocation.URIBaseID != "" {
		t.Errorf("parent-relative artifact must omit uriBaseId, got: %+v", loc.ArtifactLocation)
	}
	if loc.Region == nil || loc.Region.StartColumn != 0 || loc.Region.EndColumn != 0 {
		t.Errorf("Column=0 must omit start/end columns, got: %+v", loc.Region)
	}

	// Below threshold (49.9% < 50.0) or when Errors > 0 keeps gap level at "error",
	// and two error results reuse the single appended "error" rule descriptor.
	buf.Reset()
	WriteSARIFSummary(&buf, &linter.Summary{
		Total:  4,
		Passed: 2,
		Gaps:   1,
		Errors: 2,
		Results: []linter.Result{
			{Point: linter.CheckPoint{File: "/repo", Line: 1, Column: 1, Desc: "> to >="}, Reason: linter.ReasonUncovered},
			{Point: linter.CheckPoint{File: "/repo/sub/e1.go", Line: 1, Column: 1, Desc: "== to !="}, Err: errors.New("e1")},
			{Point: linter.CheckPoint{File: "/repo/sub/e2.go", Line: 2, Column: 1, Desc: "== to !="}, Err: errors.New("e2")},
		},
	}, rpc, 50.0, "")
	doc2 := decodeSARIF(t, buf.Bytes())
	if len(doc2.Runs[0].Tool.Driver.Rules) != 5 {
		t.Errorf("expected 5 rules even with multiple errors, got %d", len(doc2.Runs[0].Tool.Driver.Rules))
	}
	if doc2.Runs[0].Results[0].Level != "error" {
		t.Errorf("Errors > 0 must keep gap level as error, got %q", doc2.Runs[0].Results[0].Level)
	}
	if art := doc2.Runs[0].Results[0].Locations[0].PhysicalLocation.ArtifactLocation; art.URI != ".." || art.URIBaseID != "" {
		t.Errorf("rel == '..' must omit uriBaseId, got: %+v", art)
	}

	// Threshold > 0 with Errors == 0 but rate below threshold (0% < 50%) stays "error".
	buf.Reset()
	WriteSARIFSummary(&buf, &linter.Summary{
		Total: 2,
		Gaps:  1,
		Results: []linter.Result{
			{Point: linter.CheckPoint{File: "/repo/sub/a.go", Line: 1, Column: 1, Desc: "> to >="}, Reason: linter.ReasonUncovered},
		},
	}, rpc, 50.0, "")
	doc3 := decodeSARIF(t, buf.Bytes())
	if doc3.Runs[0].Results[0].Level != "error" {
		t.Errorf("below threshold must keep level error, got %q", doc3.Runs[0].Results[0].Level)
	}

	// Default threshold == 0 with Errors == 0 must emit "error" (never "warning", even though rate >= 0).
	buf.Reset()
	WriteSARIFSummary(&buf, &linter.Summary{
		Total: 1,
		Gaps:  1,
		Results: []linter.Result{
			{Point: linter.CheckPoint{File: "/repo/sub/a.go", Line: 1, Column: 1, Desc: "> to >="}, Reason: linter.ReasonUncovered},
		},
	}, rpc, 0, "")
	doc4 := decodeSARIF(t, buf.Bytes())
	if doc4.Runs[0].Results[0].Level != "error" {
		t.Errorf("threshold == 0 with Errors == 0 must emit error, got %q", doc4.Runs[0].Results[0].Level)
	}
}

func TestReporter_SARIFFormat_CoverageDryRunAndNoChecks(t *testing.T) {
	var stdout, stderr bytes.Buffer
	rep := NewReporter(Options{Format: FormatSARIF, Cover: true}, &stdout, &stderr, "/repo")

	// Empty coverage
	rep.Coverage(&linter.CoverageSummary{})
	doc := decodeSARIF(t, stdout.Bytes())
	if len(doc.Runs[0].Results) != 0 {
		t.Errorf("expected 0 results for empty coverage, got %d", len(doc.Runs[0].Results))
	}
	if stderr.String() != "Boundary coverage: n/a (0/0)\n" {
		t.Errorf("unexpected empty coverage stderr: %q", stderr.String())
	}

	// Non-empty coverage with covered, boundary_miss, nil boundary, and unknown status.
	stdout.Reset()
	stderr.Reset()
	rep.Coverage(&linter.CoverageSummary{
		Total:   4,
		Covered: 1,
		Results: []linter.CoverageResult{
			{Point: linter.CheckPoint{File: "/repo/a.go", Line: 1, Column: 1}, Boundary: nil},
			{Point: linter.CheckPoint{File: "/repo/a.go", Line: 2, Column: 1}, Boundary: &linter.Boundary{Status: "covered"}},
			{
				Point: linter.CheckPoint{File: "/repo/a.go", Line: 3, Column: 5, Original: token.LSS},
				Boundary: &linter.Boundary{
					Status: "boundary_miss",
					Hint:   "boundary x == 10 was never tested",
					Tests:  []linter.TestSite{{Test: "TestA", File: "/repo/a_test.go", Line: 12}},
				},
			},
			{
				Point:    linter.CheckPoint{File: "/repo/a.go", Line: 4, Column: 5},
				Boundary: &linter.Boundary{Status: "mystery_status"},
			},
		},
	})
	covDoc := decodeSARIF(t, stdout.Bytes())
	if len(covDoc.Runs[0].Results) != 2 {
		t.Fatalf("expected 2 coverage results, got %d", len(covDoc.Runs[0].Results))
	}
	if covDoc.Runs[0].Results[0].Level != "warning" || covDoc.Runs[0].Results[0].RuleID != "boundary-miss" || len(covDoc.Runs[0].Results[0].RelatedLocations) != 1 {
		t.Errorf("unexpected coverage result[0]: %+v", covDoc.Runs[0].Results[0])
	}
	if covDoc.Runs[0].Results[1].RuleID != "uncovered" || covDoc.Runs[0].Results[1].Message.Text != "uncovered" {
		t.Errorf("unexpected fallback coverage result[1]: %+v", covDoc.Runs[0].Results[1])
	}
	if stderr.String() != "Boundary coverage: 25.0% (1/4)\n" {
		t.Errorf("unexpected coverage stderr: %q", stderr.String())
	}

	// Dry-run empty and non-empty
	stdout.Reset()
	stderr.Reset()
	dryRep := NewReporter(Options{Format: FormatSARIF}, &stdout, &stderr, "/repo")
	dryRep.DryRun(nil)
	dryEmpty := decodeSARIF(t, stdout.Bytes())
	if len(dryEmpty.Runs[0].Results) != 0 || len(dryEmpty.Runs[0].Tool.Driver.Rules) != 4 {
		t.Errorf("unexpected empty dry-run SARIF: %+v", dryEmpty.Runs[0])
	}

	stdout.Reset()
	dryRep.DryRun([]linter.CheckPoint{{File: "/repo/a.go", Line: 7, Column: 3, Original: token.GTR, Desc: "> to >="}})
	dryDoc := decodeSARIF(t, stdout.Bytes())
	if len(dryDoc.Runs[0].Results) != 1 || dryDoc.Runs[0].Results[0].Level != "note" || dryDoc.Runs[0].Results[0].RuleID != "discovered-check" {
		t.Errorf("unexpected dry-run SARIF result: %+v", dryDoc.Runs[0].Results)
	}

	// NoChecks emits valid empty SARIF on stdout and message on stderr.
	stdout.Reset()
	stderr.Reset()
	dryRep.NoChecks()
	noChecksDoc := decodeSARIF(t, stdout.Bytes())
	if len(noChecksDoc.Runs[0].Results) != 0 {
		t.Errorf("expected 0 results on NoChecks, got %d", len(noChecksDoc.Runs[0].Results))
	}
	if !strings.Contains(stderr.String(), "no checks found") {
		t.Errorf("expected stderr notice on NoChecks, got %q", stderr.String())
	}
}

func TestUTF16Column(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		byteCol int
		want    int
	}{
		{"empty line returns byteCol", "", 5, 5},
		{"col 1 boundary", "x > 0", 1, 1},
		{"col 0 boundary", "x > 0", 0, 0},
		{"exact end of multibyte line boundary", "あ", 4, 2},
		{"past end of multibyte line fallback", "あ", 5, 5},
		{"ascii", "return age >= 18", 12, 12},
		{"bmp japanese chars (3 UTF-8 bytes -> 1 UTF-16 unit each)", "/* 年齢 */ age >= 18", 18, 14},
		{"surrogate pair emoji (4 UTF-8 bytes -> 2 UTF-16 units)", `s := "🎉"; x >= 1`, 16, 14},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := utf16Column(tt.line, tt.byteCol); got != tt.want {
				t.Errorf("utf16Column(%q, %d) = %d, want %d", tt.line, tt.byteCol, got, tt.want)
			}
		})
	}
}
