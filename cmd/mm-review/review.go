package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Scoring thresholds (DESIGN.md Section 4 "Scoring rules").
const (
	dropMax     = 24 // 0-24: false positive / noise -> dropped
	lowMin      = 25 // 25-79: reported as low_confidence
	criticalMin = 80 // 80-100: reported as critical

	// Per-category override: any correctness/security issue at or above this
	// score is promoted to critical regardless of the 80 threshold.
	overrideMin = 50
)

// Verdict values consumed by fm-orchestrate.
const (
	verdictPass     = "pass"
	verdictNeedsFix = "needs_fix"
)

// finding mirrors a single issue emitted by the review model.
type finding struct {
	Score       int    `json:"score"`
	Category    string `json:"category"`
	File        string `json:"file"`
	Line        int    `json:"line"`
	Description string `json:"description"`
	Fix         string `json:"fix"`
}

// modelResult is the raw JSON shape the review model is asked to return.
type modelResult struct {
	Issues       []finding `json:"issues"`
	Verification string    `json:"verification"`
}

// reviewOutput is the exact output contract from DESIGN.md Section 4. This is
// what fm-orchestrate consumes; Verdict is the field it keys on.
type reviewOutput struct {
	CriticalIssues []finding `json:"critical_issues"`
	LowConfidence  []finding `json:"low_confidence"`
	Verification   string    `json:"verification"`
	Verdict        string    `json:"verdict"`
}

// modelFunc is the seam for the network call. Production wires this to the
// mm-route + OpenAI-compatible HTTP path; tests inject a stub so the scoring,
// override, splitting, and output-shaping logic can be exercised without keys.
//
// It receives the system prompt, the diff chunk under review, and the optional
// user question, and returns the model's parsed result.
type modelFunc func(sysPrompt, diff, question string) (modelResult, error)

// isOverrideCategory reports whether a category triggers the promote-to-critical
// rule (correctness or security).
func isOverrideCategory(cat string) bool {
	c := strings.ToLower(strings.TrimSpace(cat))
	return c == "correctness" || c == "security"
}

// classify applies the Section 4 scoring rules + per-category override to a
// single finding, returning whether it is critical, low-confidence, or dropped.
type bucket int

const (
	bucketDrop bucket = iota
	bucketLow
	bucketCritical
)

func classify(f finding) bucket {
	// Per-category override: correctness/security promoted to critical at >=50.
	if isOverrideCategory(f.Category) && f.Score >= overrideMin {
		return bucketCritical
	}
	switch {
	case f.Score >= criticalMin:
		return bucketCritical
	case f.Score >= lowMin: // covers 25-49 (could-not-verify) and 50-79 (minor)
		return bucketLow
	default: // 0-24
		return bucketDrop
	}
}

// shape converts a model result into the final review output, applying scoring
// and override rules. ensures non-nil slices so the JSON contract always emits
// arrays rather than null.
func shape(res modelResult) reviewOutput {
	out := reviewOutput{
		CriticalIssues: []finding{},
		LowConfidence:  []finding{},
		Verification:   res.Verification,
	}
	for _, f := range res.Issues {
		switch classify(f) {
		case bucketCritical:
			out.CriticalIssues = append(out.CriticalIssues, f)
		case bucketLow:
			out.LowConfidence = append(out.LowConfidence, f)
		case bucketDrop:
			// dropped: not reported.
		}
	}
	if len(out.CriticalIssues) > 0 {
		out.Verdict = verdictNeedsFix
	} else {
		out.Verdict = verdictPass
	}
	return out
}

// mergeResults aggregates the per-chunk model results from a split review into
// one combined result before shaping. Verifications are joined.
func mergeResults(results []modelResult) modelResult {
	merged := modelResult{Issues: []finding{}}
	var verifications []string
	for _, r := range results {
		merged.Issues = append(merged.Issues, r.Issues...)
		if v := strings.TrimSpace(r.Verification); v != "" {
			verifications = append(verifications, v)
		}
	}
	merged.Verification = strings.Join(verifications, " ")
	return merged
}

// passThrough builds the verdict emitted when a diff is too large to review
// safely (a single file exceeds the limit). It does NOT block: verdict=pass.
func passThrough(reason string) reviewOutput {
	return reviewOutput{
		CriticalIssues: []finding{},
		LowConfidence:  []finding{},
		Verification:   reason,
		Verdict:        verdictPass,
	}
}

// review runs the full pipeline: it decides whether to do a single-shot review
// or split per file, calls the model seam, and shapes the result.
//
// maxDiffLines is the threshold above which the diff is split per file; up to
// filesPerCall files are batched into each model call. If a single file alone
// exceeds maxDiffLines, the review is skipped with a pass-through verdict.
func review(call modelFunc, files []diffFile, question string, maxDiffLines int) (reviewOutput, error) {
	total := 0
	for _, f := range files {
		total += f.lines
	}

	// Under the limit: one model call over the whole diff.
	if total <= maxDiffLines {
		whole := joinDiff(files)
		res, err := call(systemPrompt, whole, question)
		if err != nil {
			return reviewOutput{}, err
		}
		return shape(res), nil
	}

	// Over the limit: if any single file is itself too large, we cannot review
	// it in a single call -> pass-through (do not block).
	for _, f := range files {
		if f.lines > maxDiffLines {
			return passThrough(fmt.Sprintf(
				"diff too large for automated review, proceeding without review gate (file %s has %d changed lines, limit %d)",
				f.path, f.lines, maxDiffLines)), nil
		}
	}

	// Split into per-file batches, max filesPerCall files per call, aggregate.
	var results []modelResult
	for _, batch := range chunkFiles(files, filesPerCall) {
		res, err := call(systemPrompt, joinDiff(batch), question)
		if err != nil {
			return reviewOutput{}, err
		}
		results = append(results, res)
	}
	return shape(mergeResults(results)), nil
}

// filesPerCall is the maximum number of files batched into one model call when
// the diff is split (DESIGN.md Section 4: "max 3 files per call").
const filesPerCall = 3

// chunkFiles splits files into batches of at most n.
func chunkFiles(files []diffFile, n int) [][]diffFile {
	var out [][]diffFile
	for i := 0; i < len(files); i += n {
		end := i + n
		if end > len(files) {
			end = len(files)
		}
		out = append(out, files[i:end])
	}
	return out
}

// renderOutput marshals the review output as indented JSON for stdout.
func renderOutput(out reviewOutput) ([]byte, error) {
	return json.MarshalIndent(out, "", "  ")
}
