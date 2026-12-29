package report

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/fchimpan/offby/internal/linter"
)

const (
	maxTerminalSites     = 3
	maxTerminalExprRunes = 32
)

func terminalMessage(res linter.Result) (string, string) {
	if res.Err != nil {
		return FormatFindingMessage(res), ""
	}
	prefix := "[" + RuleID(res.Reason) + "] "
	switch res.Reason {
	case linter.ReasonBoundaryMiss:
		if b := res.Boundary; b != nil && b.LHS != "" && b.RHS != "" {
			return prefix + b.LHS + " == " + b.RHS + " never tested", ""
		}
		return prefix + "equality boundary never tested", "Add a case where both operands are equal."
	case linter.ReasonWeakAssertion:
		return prefix + "changing " + res.Point.Desc + " still passes",
			"Assert the affected return value or side effect, or add //offby:skip if equivalent."
	case linter.ReasonUncovered:
		return prefix + "comparison never executed", "Add a test that reaches this comparison."
	case linter.ReasonNoTests:
		return prefix + "package has no tests", "Add tests for this package."
	default:
		return FormatFindingMessage(res), ""
	}
}

func isTerminal(w io.Writer) bool {
	if os.Getenv("CI") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func (r *Reporter) clearProgress() {
	if r.progressVisible {
		fmt.Fprint(r.stderr, "\r\033[2K")
		r.progressVisible = false
	}
}

func (r *Reporter) writeFinding(res linter.Result) {
	if res.Canceled || res.Passed || res.TimedOut {
		return
	}
	r.clearProgress()
	if !r.stdoutTTY {
		writeLintLine(r.stdout, res, r.rpc)
		return
	}
	message, hint := terminalMessage(res)
	fmt.Fprintf(r.stdout, "%s:%d:%d: %s\n", r.rpc.Get(res.Point.File), res.Point.Line, res.Point.Column, message)
	code, caret := FormatSourceSnippet(res.Point.SourceLine, res.Point.Column, len(res.Point.Original.String()))
	if code != "" {
		fmt.Fprintf(r.stdout, "  %s\n", code)
	}
	if caret != "" {
		fmt.Fprintf(r.stdout, "  %s\n", caret)
	}
	if res.Reason == linter.ReasonBoundaryMiss && res.Boundary != nil {
		b := res.Boundary
		var samples []string
		for _, pair := range []*linter.OperandPair{b.Less, b.Greater} {
			if pair == nil {
				continue
			}
			switch {
			case b.RHS == pair.RHS:
				samples = append(samples, b.LHS+" = "+pair.LHS)
			case b.LHS == pair.LHS:
				samples = append(samples, b.RHS+" = "+pair.RHS)
			default:
				samples = append(samples, fmt.Sprintf("%s = %s, %s = %s", b.LHS, pair.LHS, b.RHS, pair.RHS))
			}
		}
		if len(samples) > 0 {
			fmt.Fprintf(r.stdout, "  Observed: %s\n", strings.Join(samples, " / "))
		}
		r.writeReachedSites(b.Tests)
	}
	if res.Reason == linter.ReasonWeakAssertion {
		r.writeFlipEvidence(res.Point, res.Flips)
	}
	if hint != "" {
		fmt.Fprintf(r.stdout, "  Hint: %s\n", hint)
	}
	fmt.Fprintln(r.stdout)
}

func (r *Reporter) formatSiteRef(test, file string, line int) string {
	loc := ""
	if file != "" && line > 0 {
		loc = fmt.Sprintf("%s:%d", r.rpc.Get(file), line)
	}
	switch {
	case test != "" && loc != "":
		return test + " " + loc
	case test != "":
		return test
	default:
		return loc
	}
}

func (r *Reporter) writeReachedSites(sites []linter.TestSite) {
	var refs []string
	for _, s := range sites {
		ref := r.formatSiteRef(s.Test, s.File, s.Line)
		if ref == "" || slices.Contains(refs, ref) {
			continue
		}
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return
	}
	fmt.Fprintf(r.stdout, "  Reached by: %s\n", joinCappedItems(refs, maxTerminalSites))
}

func (r *Reporter) writeFlipEvidence(pt linter.CheckPoint, flips []linter.Flip) {
	lhs := cleanTerminalExpr(pt.LHSExpr)
	rhs := cleanTerminalExpr(pt.RHSExpr)

	var located []string
	var unlocated []string
	for _, f := range flips {
		dir := formatFlipDirection(f)
		valCtx := formatFlipBoundaryContext(lhs, rhs, f.Value)
		siteRef := r.formatSiteRef(f.Test, f.File, f.Line)
		if siteRef != "" {
			detail := dir
			if valCtx != "" {
				detail = valCtx + ", " + dir
			}
			item := fmt.Sprintf("%s (%s)", siteRef, detail)
			if !slices.Contains(located, item) {
				located = append(located, item)
			}
			continue
		}
		item := dir
		if valCtx != "" {
			item = fmt.Sprintf("%s (%s)", valCtx, dir)
		}
		if !slices.Contains(unlocated, item) {
			unlocated = append(unlocated, item)
		}
	}

	if len(located) > 0 {
		fmt.Fprintf(r.stdout, "  Flipped in: %s\n", joinCappedItems(located, maxTerminalSites))
		return
	}
	if len(unlocated) > 0 {
		fmt.Fprintf(r.stdout, "  Flipped: %s\n", joinCappedItems(unlocated, maxTerminalSites))
	}
}

func formatFlipDirection(f linter.Flip) string {
	flipped := f.Flipped
	if flipped == f.Original {
		flipped = !f.Original
	}
	return fmt.Sprintf("%t -> %t", f.Original, flipped)
}

func formatFlipBoundaryContext(lhs, rhs, val string) string {
	if val == "" {
		return ""
	}
	if lhs == "" || rhs == "" {
		return val
	}
	if sameTerminalLiteral(lhs, val) || sameTerminalLiteral(rhs, val) {
		return fmt.Sprintf("%s == %s", lhs, rhs)
	}
	return fmt.Sprintf("%s == %s = %s", lhs, rhs, val)
}

func cleanTerminalExpr(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) > maxTerminalExprRunes {
		return string(runes[:maxTerminalExprRunes-3]) + "..."
	}
	return s
}

func sameTerminalLiteral(expr, formatted string) bool {
	if expr == formatted {
		return true
	}
	return strings.HasSuffix(expr, ".0") && strings.TrimSuffix(expr, ".0") == formatted
}

func joinCappedItems(items []string, limit int) string {
	shown := min(len(items), limit)
	out := strings.Join(items[:shown], ", ")
	if extra := len(items) - shown; extra > 0 {
		out += fmt.Sprintf(" (+%d more)", extra)
	}
	return out
}
