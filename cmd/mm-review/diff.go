package main

import (
	"os/exec"
	"strings"
)

// diffFile is one file's section of a unified git diff, with its changed-line
// count used for size protection.
type diffFile struct {
	path  string
	text  string // the full per-file diff hunk text, including its "diff --git" header
	lines int    // number of lines in text (used against the max-diff-lines limit)
}

// gitDiff returns the working-tree diff against HEAD, optionally scoped to the
// given files. It shells out to git; callers handle the error.
func gitDiff(files []string) (string, error) {
	args := []string{"diff", "HEAD"}
	if len(files) > 0 {
		args = append(args, "--")
		args = append(args, files...)
	}
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// splitDiff breaks a unified git diff into per-file sections. Each section
// starts at a "diff --git " line. Anything before the first such line (rare:
// e.g. mode-only preambles) is ignored.
func splitDiff(raw string) []diffFile {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	var files []diffFile
	var cur []string
	var curPath string

	flush := func() {
		if len(cur) == 0 {
			return
		}
		text := strings.Join(cur, "\n")
		files = append(files, diffFile{
			path:  curPath,
			text:  text,
			lines: countLines(text),
		})
		cur = nil
	}

	for _, ln := range lines {
		if strings.HasPrefix(ln, "diff --git ") {
			flush()
			curPath = parseDiffPath(ln)
		}
		if curPath != "" || strings.HasPrefix(ln, "diff --git ") {
			cur = append(cur, ln)
		}
	}
	flush()
	return files
}

// parseDiffPath extracts the b/ path from a "diff --git a/x b/y" header.
func parseDiffPath(header string) string {
	fields := strings.Fields(header)
	if len(fields) < 4 {
		return ""
	}
	b := fields[len(fields)-1] // "b/path"
	return strings.TrimPrefix(b, "b/")
}

// countLines counts newline-separated lines in a non-empty string. An empty
// string is zero lines; a trailing newline does not add a phantom line.
func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// joinDiff reassembles a set of per-file diff sections into one diff string.
func joinDiff(files []diffFile) string {
	parts := make([]string, 0, len(files))
	for _, f := range files {
		parts = append(parts, f.text)
	}
	return strings.Join(parts, "\n")
}
