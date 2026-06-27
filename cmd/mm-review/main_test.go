package main

import (
	"strings"
	"testing"
)

// stubModel returns a fixed modelResult, ignoring its inputs. It is the test
// seam for the model call so scoring/override/output logic runs without keys.
func stubModel(res modelResult) modelFunc {
	return func(_, _, _ string) (modelResult, error) {
		return res, nil
	}
}

// recordingModel captures each (diff) it is called with, returning the matching
// result per call so we can assert how the diff was split into chunks.
func recordingModel(results []modelResult, gotDiffs *[]string) modelFunc {
	i := 0
	return func(_, diff, _ string) (modelResult, error) {
		*gotDiffs = append(*gotDiffs, diff)
		r := modelResult{Issues: []finding{}}
		if i < len(results) {
			r = results[i]
		}
		i++
		return r, nil
	}
}

func oneFile(path string, n int) diffFile {
	var b strings.Builder
	b.WriteString("diff --git a/" + path + " b/" + path + "\n")
	for k := 0; k < n; k++ {
		b.WriteString("+line\n")
	}
	t := b.String()
	return diffFile{path: path, text: t, lines: countLines(t)}
}

func TestScore90CorrectnessIsCritical(t *testing.T) {
	res := modelResult{Issues: []finding{{Score: 90, Category: "correctness", File: "a.go"}}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.CriticalIssues) != 1 {
		t.Fatalf("want 1 critical, got %d", len(out.CriticalIssues))
	}
	if len(out.LowConfidence) != 0 {
		t.Fatalf("want 0 low_confidence, got %d", len(out.LowConfidence))
	}
	if out.Verdict != verdictNeedsFix {
		t.Fatalf("want verdict needs_fix, got %q", out.Verdict)
	}
}

func TestScore60StyleIsLowConfidence(t *testing.T) {
	res := modelResult{Issues: []finding{{Score: 60, Category: "style", File: "a.go"}}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.LowConfidence) != 1 {
		t.Fatalf("want 1 low_confidence, got %d", len(out.LowConfidence))
	}
	if len(out.CriticalIssues) != 0 {
		t.Fatalf("want 0 critical, got %d", len(out.CriticalIssues))
	}
	if out.Verdict != verdictPass {
		t.Fatalf("want verdict pass, got %q", out.Verdict)
	}
}

// The exact case Section 4 calls out: a score-78 correctness issue must be
// PROMOTED to critical by the per-category override, not buried as low.
func TestScore78CorrectnessPromotedToCritical(t *testing.T) {
	res := modelResult{Issues: []finding{{Score: 78, Category: "correctness", File: "a.go", Description: "data race"}}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.CriticalIssues) != 1 {
		t.Fatalf("override failed: want 1 critical, got %d (low=%d)", len(out.CriticalIssues), len(out.LowConfidence))
	}
	if out.Verdict != verdictNeedsFix {
		t.Fatalf("want verdict needs_fix, got %q", out.Verdict)
	}
}

func TestSecurityOverrideAt50(t *testing.T) {
	res := modelResult{Issues: []finding{{Score: 50, Category: "security", File: "a.go"}}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.CriticalIssues) != 1 {
		t.Fatalf("security override failed: want 1 critical, got %d", len(out.CriticalIssues))
	}
}

func TestOverrideBelow50StaysLow(t *testing.T) {
	// A correctness issue below the override floor (49) is NOT promoted; it is
	// still reportable (25-49 -> low_confidence).
	res := modelResult{Issues: []finding{{Score: 49, Category: "correctness", File: "a.go"}}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.CriticalIssues) != 0 || len(out.LowConfidence) != 1 {
		t.Fatalf("want 0 critical / 1 low, got %d / %d", len(out.CriticalIssues), len(out.LowConfidence))
	}
}

func TestScore10Dropped(t *testing.T) {
	res := modelResult{Issues: []finding{{Score: 10, Category: "style", File: "a.go"}}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.CriticalIssues) != 0 || len(out.LowConfidence) != 0 {
		t.Fatalf("score 10 should be dropped, got crit=%d low=%d", len(out.CriticalIssues), len(out.LowConfidence))
	}
	if out.Verdict != verdictPass {
		t.Fatalf("want pass, got %q", out.Verdict)
	}
}

func TestVerdictNeedsFixWhenAnyCritical(t *testing.T) {
	res := modelResult{Issues: []finding{
		{Score: 60, Category: "style", File: "a.go"},
		{Score: 95, Category: "correctness", File: "b.go"},
	}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if out.Verdict != verdictNeedsFix {
		t.Fatalf("want needs_fix, got %q", out.Verdict)
	}
}

func TestVerdictPassWhenNoCritical(t *testing.T) {
	res := modelResult{Issues: []finding{{Score: 60, Category: "style", File: "a.go"}}}
	out, err := review(stubModel(res), []diffFile{oneFile("a.go", 3)}, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if out.Verdict != verdictPass {
		t.Fatalf("want pass, got %q", out.Verdict)
	}
}

// Diff over the limit splits into chunks of at most 3 files per model call.
func TestDiffOverLimitSplitsIntoChunks(t *testing.T) {
	files := []diffFile{
		oneFile("a.go", 100), oneFile("b.go", 100), oneFile("c.go", 100),
		oneFile("d.go", 100), oneFile("e.go", 100),
	}
	// total = 5 files * ~101 lines = 505; set limit below that to force split.
	var gotDiffs []string
	results := []modelResult{
		{Issues: []finding{{Score: 90, Category: "correctness", File: "a.go"}}},
		{Issues: []finding{{Score: 60, Category: "style", File: "d.go"}}},
	}
	out, err := review(recordingModel(results, &gotDiffs), files, "", 300)
	if err != nil {
		t.Fatal(err)
	}
	// 5 files / 3 per call = 2 calls.
	if len(gotDiffs) != 2 {
		t.Fatalf("want 2 model calls (chunks), got %d", len(gotDiffs))
	}
	// First chunk has files a,b,c; second has d,e.
	if !strings.Contains(gotDiffs[0], "a/a.go") || !strings.Contains(gotDiffs[0], "a/c.go") {
		t.Fatalf("first chunk missing expected files: %q", gotDiffs[0][:60])
	}
	if strings.Contains(gotDiffs[0], "a/d.go") {
		t.Fatalf("first chunk should not contain d.go (max 3 per call)")
	}
	if !strings.Contains(gotDiffs[1], "a/d.go") || !strings.Contains(gotDiffs[1], "a/e.go") {
		t.Fatalf("second chunk missing d.go/e.go")
	}
	// Aggregated: 1 critical (a.go) + 1 low (d.go).
	if len(out.CriticalIssues) != 1 || len(out.LowConfidence) != 1 {
		t.Fatalf("aggregation wrong: crit=%d low=%d", len(out.CriticalIssues), len(out.LowConfidence))
	}
	if out.Verdict != verdictNeedsFix {
		t.Fatalf("want needs_fix, got %q", out.Verdict)
	}
}

// A single file larger than the limit -> pass-through verdict, no model call.
func TestSingleHugeFilePassThrough(t *testing.T) {
	files := []diffFile{oneFile("huge.go", 6000)}
	called := false
	model := func(_, _, _ string) (modelResult, error) {
		called = true
		return modelResult{}, nil
	}
	out, err := review(model, files, "", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("model should NOT be called for an oversized single file")
	}
	if out.Verdict != verdictPass {
		t.Fatalf("pass-through must not block; want pass, got %q", out.Verdict)
	}
	if !strings.Contains(out.Verification, "diff too large for automated review, proceeding without review gate") {
		t.Fatalf("want pass-through message, got %q", out.Verification)
	}
	if len(out.CriticalIssues) != 0 {
		t.Fatalf("pass-through must have no critical issues")
	}
}

func TestOutputSlicesNeverNil(t *testing.T) {
	out := shape(modelResult{Issues: nil, Verification: "v"})
	if out.CriticalIssues == nil || out.LowConfidence == nil {
		t.Fatal("output slices must be non-nil so JSON emits [] not null")
	}
	b, err := renderOutput(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\"critical_issues\": []") {
		t.Fatalf("want empty array in JSON, got %s", b)
	}
}

func TestSplitDiffParsesPerFile(t *testing.T) {
	raw := "diff --git a/x.go b/x.go\n@@ -1 +1 @@\n-old\n+new\n" +
		"diff --git a/y.go b/y.go\n@@ -1 +1 @@\n+added\n"
	files := splitDiff(raw)
	if len(files) != 2 {
		t.Fatalf("want 2 files, got %d", len(files))
	}
	if files[0].path != "x.go" || files[1].path != "y.go" {
		t.Fatalf("paths wrong: %q %q", files[0].path, files[1].path)
	}
}

func TestParseModelContentStripsFence(t *testing.T) {
	content := "```json\n{\"issues\":[{\"score\":80,\"category\":\"correctness\"}],\"verification\":\"ok\"}\n```"
	mr, err := parseModelContent(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(mr.Issues) != 1 || mr.Issues[0].Score != 80 {
		t.Fatalf("parse failed: %+v", mr)
	}
	if mr.Verification != "ok" {
		t.Fatalf("verification wrong: %q", mr.Verification)
	}
}
