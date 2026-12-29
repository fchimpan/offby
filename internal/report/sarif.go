package report

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/fchimpan/offby/internal/linter"
)

const (
	sarifVersion   = "2.1.0"
	sarifSchemaURI = "https://json.schemastore.org/sarif-2.1.0.json"
	sarifToolURI   = "https://github.com/fchimpan/offby"
	sarifRulesURI  = "https://github.com/fchimpan/offby#diagnostic-rules"
)

type sarifLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string                `json:"name"`
	Version        string                `json:"version,omitempty"`
	InformationURI string                `json:"informationUri"`
	Rules          []sarifRuleDescriptor `json:"rules"`
}

type sarifRuleDescriptor struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	ShortDescription sarifMessage        `json:"shortDescription"`
	FullDescription  sarifMessage        `json:"fullDescription"`
	HelpURI          string              `json:"helpUri"`
	Help             sarifMultiformatMsg `json:"help"`
	Properties       sarifRuleProperties `json:"properties"`
}

type sarifRuleProperties struct {
	Tags []string `json:"tags"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifMultiformatMsg struct {
	Text     string `json:"text"`
	Markdown string `json:"markdown"`
}

type sarifResult struct {
	RuleID           string                 `json:"ruleId"`
	RuleIndex        int                    `json:"ruleIndex"`
	Level            string                 `json:"level"`
	Message          sarifMessage           `json:"message"`
	Locations        []sarifLocation        `json:"locations"`
	RelatedLocations []sarifRelatedLocation `json:"relatedLocations,omitempty"`
}

type sarifLocation struct {
	PhysicalLocation sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifRelatedLocation struct {
	ID               int                   `json:"id"`
	Message          sarifMessage          `json:"message"`
	PhysicalLocation sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           *sarifRegion          `json:"region,omitempty"`
}

type sarifArtifactLocation struct {
	URI       string `json:"uri"`
	URIBaseID string `json:"uriBaseId,omitempty"`
}

type sarifRegion struct {
	StartLine   int           `json:"startLine"`
	StartColumn int           `json:"startColumn,omitempty"`
	EndColumn   int           `json:"endColumn,omitempty"`
	Snippet     *sarifMessage `json:"snippet,omitempty"`
}

func baseSARIFRules() []sarifRuleDescriptor {
	tags := sarifRuleProperties{Tags: []string{"test", "quality", "boundary"}}
	return []sarifRuleDescriptor{
		{
			ID:               "boundary-miss",
			Name:             "BoundaryMiss",
			ShortDescription: sarifMessage{Text: "Equality boundary never tested"},
			FullDescription:  sarifMessage{Text: "An ordered comparison (<, <=, >, >=) was executed during tests, but the exact equality boundary (a == b) was never exercised."},
			HelpURI:          sarifRulesURI,
			Help: sarifMultiformatMsg{
				Text:     "Add a boundary test case where both operands are equal in the reaching test function.",
				Markdown: "Add a boundary test case where both operands are equal (`a == b`) in the reaching `TestXxx` function.",
			},
			Properties: tags,
		},
		{
			ID:               "weak-assertion",
			Name:             "WeakAssertion",
			ShortDescription: sarifMessage{Text: "Comparison outcome flipped yet tests still passed"},
			FullDescription:  sarifMessage{Text: "Changing the comparison operator flipped its boolean result at runtime, yet every test still passed."},
			HelpURI:          sarifRulesURI,
			Help: sarifMultiformatMsg{
				Text:     "Assert the affected return value or side effect in the test where the condition flipped, or annotate genuinely equivalent logic with //offby:skip.",
				Markdown: "Assert the affected return value or side effect in the `TestXxx` where the condition flipped, or annotate genuinely equivalent logic with `//offby:skip`.",
			},
			Properties: tags,
		},
		{
			ID:               "uncovered",
			Name:             "UncoveredComparison",
			ShortDescription: sarifMessage{Text: "Comparison never executed by any test"},
			FullDescription:  sarifMessage{Text: "No test executed this comparison during the baseline test pass."},
			HelpURI:          sarifRulesURI,
			Help: sarifMultiformatMsg{
				Text:     "Add a unit test that exercises this code path.",
				Markdown: "Add a unit test that exercises this code path.",
			},
			Properties: tags,
		},
		{
			ID:               "no-tests",
			Name:             "PackageHasNoTests",
			ShortDescription: sarifMessage{Text: "Package has no test files"},
			FullDescription:  sarifMessage{Text: "The package containing this comparison has no *_test.go files."},
			HelpURI:          sarifRulesURI,
			Help: sarifMultiformatMsg{
				Text:     "Create *_test.go unit tests for this package.",
				Markdown: "Create `*_test.go` unit tests for this package.",
			},
			Properties: tags,
		},
	}
}

func errorSARIFRule() sarifRuleDescriptor {
	return sarifRuleDescriptor{
		ID:               "error",
		Name:             "CheckExecutionError",
		ShortDescription: sarifMessage{Text: "Verification check execution failed"},
		FullDescription:  sarifMessage{Text: "An infrastructure or execution error prevented offby from verifying this check."},
		HelpURI:          sarifToolURI,
		Help: sarifMultiformatMsg{
			Text:     "Inspect the check error message and re-run offby -v to diagnose test execution failures.",
			Markdown: "Inspect the check error message and re-run `offby -v` to diagnose test execution failures.",
		},
		Properties: sarifRuleProperties{Tags: []string{"test", "execution"}},
	}
}

func dryRunSARIFRule() sarifRuleDescriptor {
	return sarifRuleDescriptor{
		ID:               "discovered-check",
		Name:             "DiscoveredCheck",
		ShortDescription: sarifMessage{Text: "Discovered boundary or equality check point"},
		FullDescription:  sarifMessage{Text: "A comparison or equality operator selected for verification during -dry-run."},
		HelpURI:          sarifToolURI,
		Help: sarifMultiformatMsg{
			Text:     "Run offby without -dry-run to verify this check against your test suite.",
			Markdown: "Run `offby` without `-dry-run` to verify this check against your test suite.",
		},
		Properties: sarifRuleProperties{Tags: []string{"test", "discovery"}},
	}
}

func normalizeToolVersion(version string) string {
	if version == "" || version == "dev" {
		return ""
	}
	return version
}

// WriteSARIFSummary writes a SARIF 2.1.0 report for a completed verification run.
func WriteSARIFSummary(w io.Writer, s *linter.Summary, rpc *RelPathCache, threshold float64, version string) {
	gapLevel := "error"
	if threshold > 0 && s.Errors == 0 && CalcVerifiedRate(s) >= threshold {
		gapLevel = "warning"
	}

	rules := baseSARIFRules()
	ruleIdx := make(map[string]int, len(rules)+1)
	for i, rd := range rules {
		ruleIdx[rd.ID] = i
	}

	results := make([]sarifResult, 0, s.Gaps+s.Errors)
	for _, r := range s.Results {
		if r.Canceled || r.Passed || r.TimedOut {
			continue
		}
		var (
			ruleID string
			level  string
			msg    string
		)
		if r.Err != nil {
			ruleID = "error"
			level = "error"
			msg = fmt.Sprintf("%s check failed: %v", r.Point.Desc, r.Err)
		} else {
			ruleID = RuleID(r.Reason)
			if ruleID == "" {
				ruleID = "uncovered"
			}
			level = gapLevel
			msg = r.Point.Desc + " not caught"
			if r.Hint != "" {
				msg += ": " + r.Hint
			}
		}

		idx, ok := ruleIdx[ruleID]
		if !ok {
			idx = len(rules)
			rules = append(rules, errorSARIFRule())
			ruleIdx[ruleID] = idx
		}

		results = append(results, sarifResult{
			RuleID:           ruleID,
			RuleIndex:        idx,
			Level:            level,
			Message:          sarifMessage{Text: msg},
			Locations:        []sarifLocation{makeSARIFLocation(r.Point, rpc)},
			RelatedLocations: collectRelatedLocations(r, rpc),
		})
	}

	writeSARIFLog(w, version, rules, results)
}

// WriteSARIFCoverage writes a SARIF 2.1.0 report for baseline boundary coverage (-cover).
func WriteSARIFCoverage(w io.Writer, s *linter.CoverageSummary, rpc *RelPathCache, version string) {
	rules := baseSARIFRules()
	ruleIdx := make(map[string]int, len(rules))
	for i, rd := range rules {
		ruleIdx[rd.ID] = i
	}

	results := make([]sarifResult, 0)
	for _, res := range s.Results {
		if res.Boundary == nil || res.Boundary.Status == "covered" {
			continue
		}
		ruleID := CoverageRuleID(res.Boundary.Status)
		idx, ok := ruleIdx[ruleID]
		if !ok {
			ruleID = "uncovered"
			idx = ruleIdx[ruleID]
		}
		msg := ruleID
		if res.Boundary.Hint != "" {
			msg = res.Boundary.Hint
		}
		results = append(results, sarifResult{
			RuleID:           ruleID,
			RuleIndex:        idx,
			Level:            "warning",
			Message:          sarifMessage{Text: msg},
			Locations:        []sarifLocation{makeSARIFLocation(res.Point, rpc)},
			RelatedLocations: boundarySitesToRelated(res.Boundary, rpc),
		})
	}

	writeSARIFLog(w, version, rules, results)
}

// WriteSARIFDryRun writes discovered check points as SARIF 2.1.0 note results.
func WriteSARIFDryRun(w io.Writer, points []linter.CheckPoint, rpc *RelPathCache, version string) {
	var rules []sarifRuleDescriptor
	results := make([]sarifResult, 0, len(points))
	if len(points) > 0 {
		rules = []sarifRuleDescriptor{dryRunSARIFRule()}
		for _, p := range points {
			results = append(results, sarifResult{
				RuleID:    "discovered-check",
				RuleIndex: 0,
				Level:     "note",
				Message:   sarifMessage{Text: p.Desc},
				Locations: []sarifLocation{makeSARIFLocation(p, rpc)},
			})
		}
	} else {
		rules = baseSARIFRules()
	}
	writeSARIFLog(w, version, rules, results)
}

func writeSARIFLog(w io.Writer, version string, rules []sarifRuleDescriptor, results []sarifResult) {
	doc := sarifLog{
		Schema:  sarifSchemaURI,
		Version: sarifVersion,
		Runs: []sarifRun{
			{
				Tool: sarifTool{
					Driver: sarifDriver{
						Name:           "offby",
						Version:        normalizeToolVersion(version),
						InformationURI: sarifToolURI,
						Rules:          rules,
					},
				},
				Results: results,
			},
		},
	}
	enc := NewJSONEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(doc)
}

func makeSARIFLocation(p linter.CheckPoint, rpc *RelPathCache) sarifLocation {
	phys := sarifPhysicalLocation{
		ArtifactLocation: makeSARIFArtifactLocation(p.File, rpc),
	}
	if p.Line >= 1 {
		reg := &sarifRegion{StartLine: p.Line}
		if p.Column >= 1 {
			startCol := utf16Column(p.SourceLine, p.Column)
			reg.StartColumn = startCol
			if p.Original.IsOperator() {
				reg.EndColumn = startCol + len(p.Original.String())
			}
		}
		if snippet := strings.TrimSpace(p.SourceLine); snippet != "" {
			reg.Snippet = &sarifMessage{Text: snippet}
		}
		phys.Region = reg
	}
	return sarifLocation{PhysicalLocation: phys}
}

func makeSARIFArtifactLocation(path string, rpc *RelPathCache) sarifArtifactLocation {
	rel := toSlash(rpc.Get(path))
	if filepath.IsAbs(path) && (strings.HasPrefix(rel, "/") || (len(rel) >= 2 && rel[1] == ':')) { //offby:skip
		return sarifArtifactLocation{URI: "file://" + strings.TrimPrefix(toSlash(path), "//")}
	}
	if rel != ".." && !strings.HasPrefix(rel, "../") {
		return sarifArtifactLocation{URI: rel, URIBaseID: "%SRCROOT%"}
	}
	return sarifArtifactLocation{URI: rel}
}

// utf16Column converts a 1-based UTF-8 byte column on line into a 1-based
// UTF-16 code-unit column as specified by SARIF 2.1.0 §3.30.2.
func utf16Column(line string, byteCol int) int {
	if byteCol <= 1 { //offby:skip -- at byteCol == 1, returning 1 and encoding line[:0] are identical
		return byteCol
	}
	byteIdx := byteCol - 1
	if byteIdx > len(line) {
		return byteCol
	}
	return 1 + len(utf16.Encode([]rune(line[:byteIdx])))
}

type relatedSiteKey struct {
	file string
	line int
	test string
}

func collectRelatedLocations(r linter.Result, rpc *RelPathCache) []sarifRelatedLocation {
	if r.Err != nil {
		return nil
	}
	if r.Reason == linter.ReasonBoundaryMiss && r.Boundary != nil {
		return boundarySitesToRelated(r.Boundary, rpc)
	}
	if r.Reason != linter.ReasonWeakAssertion || len(r.Flips) == 0 {
		return nil
	}
	seen := make(map[relatedSiteKey]bool, len(r.Flips))
	var out []sarifRelatedLocation
	for _, f := range r.Flips {
		if f.File == "" || f.Line < 1 {
			continue
		}
		key := relatedSiteKey{file: f.File, line: f.Line, test: f.Test}
		if seen[key] {
			continue
		}
		seen[key] = true
		detail := fmt.Sprintf("%t -> %t", f.Original, f.Flipped)
		if f.Value != "" {
			detail = fmt.Sprintf("%s, %s", f.Value, detail)
		}
		label := fmt.Sprintf("Flipped (%s)", detail)
		if f.Test != "" {
			label = fmt.Sprintf("Flipped in %s (%s)", f.Test, detail)
		}
		out = append(out, sarifRelatedLocation{
			ID:      len(out) + 1,
			Message: sarifMessage{Text: label},
			PhysicalLocation: sarifPhysicalLocation{
				ArtifactLocation: makeSARIFArtifactLocation(f.File, rpc),
				Region:           &sarifRegion{StartLine: f.Line},
			},
		})
	}
	return out
}

func boundarySitesToRelated(b *linter.Boundary, rpc *RelPathCache) []sarifRelatedLocation {
	if b == nil || len(b.Tests) == 0 {
		return nil
	}
	seen := make(map[relatedSiteKey]bool, len(b.Tests))
	var out []sarifRelatedLocation
	for _, s := range b.Tests {
		if s.File == "" || s.Line < 1 {
			continue
		}
		key := relatedSiteKey{file: s.File, line: s.Line, test: s.Test}
		if seen[key] {
			continue
		}
		seen[key] = true
		label := "Reached by test"
		if s.Test != "" {
			label = "Reached by " + s.Test
		}
		out = append(out, sarifRelatedLocation{
			ID:      len(out) + 1,
			Message: sarifMessage{Text: label},
			PhysicalLocation: sarifPhysicalLocation{
				ArtifactLocation: makeSARIFArtifactLocation(s.File, rpc),
				Region:           &sarifRegion{StartLine: s.Line},
			},
		})
	}
	return out
}
