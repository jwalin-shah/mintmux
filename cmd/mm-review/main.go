// Command mm-review is the advisor quality gate (DESIGN.md Section 4). It reads
// the working git diff, sends it to a frontier "skeptic" review model selected
// by mm-route, and emits a scored critique with a pass/needs_fix verdict that
// fm-orchestrate consumes.
//
// Usage:
//
//	mm-review [--question="check for data races and nil derefs"]
//	          [--files=server.go,pane.go]
//	          [--max-diff-lines=5000]
//
// Default behavior reviews `git diff HEAD`. With --files, the diff is scoped to
// those files. Diffs over --max-diff-lines are split into per-file reviews (max
// 3 files per model call) and aggregated; if a single file exceeds the limit,
// the gate is skipped with a pass-through verdict (it never blocks).
//
// Output (JSON, DESIGN.md Section 4): critical_issues[], low_confidence[],
// verification, verdict ("pass"|"needs_fix").
//
// Exit codes: 0 = review ran (verdict in output), 1 = error, 2 = usage error.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

func main() {
	fs := flag.NewFlagSet("mm-review", flag.ContinueOnError)
	question := fs.String("question", "", "focused review question (optional)")
	filesArg := fs.String("files", "", "comma-separated files to scope the diff to (optional)")
	maxDiffLines := fs.Int("max-diff-lines", 5000, "diff line count above which the review is split per file")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}

	files := splitCSV(*filesArg)

	raw, err := gitDiff(files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "git diff HEAD:", err)
		os.Exit(1)
	}

	parsed := splitDiff(raw)
	if len(parsed) == 0 {
		// Nothing changed: trivially passes.
		out := passThrough("no changes in git diff HEAD; nothing to review")
		emit(out)
		return
	}

	out, err := review(liveModelCall, parsed, *question, *maxDiffLines)
	if err != nil {
		fmt.Fprintln(os.Stderr, "review:", err)
		os.Exit(1)
	}
	emit(out)
}

// emit writes the review output as JSON to stdout.
func emit(out reviewOutput) {
	b, err := renderOutput(out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "marshal output:", err)
		os.Exit(1)
	}
	fmt.Println(string(b))
}

// splitCSV parses a comma-separated flag value into a trimmed, non-empty slice.
func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
