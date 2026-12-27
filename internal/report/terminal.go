package report

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/fchimpan/offby/internal/linter"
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
		return prefix + "changing " + res.Point.Desc + " still passes", "Check the return value or side effect."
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
		if len(b.Tests) > 0 {
			site := b.Tests[0]
			r.writeSite("Reached by", site.Test, site.File, site.Line)
		}
	}
	if res.Reason == linter.ReasonWeakAssertion && len(res.Flips) > 0 {
		site := res.Flips[0]
		r.writeSite("Flipped in", site.Test, site.File, site.Line)
	}
	if hint != "" {
		fmt.Fprintf(r.stdout, "  Hint: %s\n", hint)
	}
	fmt.Fprintln(r.stdout)
}

func (r *Reporter) writeSite(label, test, file string, line int) {
	if test == "" && file == "" {
		return
	}
	fmt.Fprintf(r.stdout, "  %s: %s", label, test)
	if file != "" {
		if test != "" {
			fmt.Fprint(r.stdout, " ")
		}
		fmt.Fprintf(r.stdout, "%s:%d", r.rpc.Get(file), line)
	}
	fmt.Fprintln(r.stdout)
}
