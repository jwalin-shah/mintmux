// Package quota parses AGY /usage output into structured quota data.
// It strips all decorative UI (progress bars, box drawing, logos, borders,
// scroll indicators) and extracts only the numerical quota information.
package quota

import (
	"fmt"
	"regexp"
	"strings"
)

// ModelGroup represents a group of models and their quota status.
type ModelGroup struct {
	Name              string   // e.g. "GEMINI MODELS", "CLAUDE AND GPT MODELS"
	Models            []string // e.g. ["Gemini Flash", "Gemini Pro"]
	WeeklyPct         float64  // e.g. 97.19
	WeeklyRemaining   string   // "97% remaining · Refreshes in 92h 20m"
	FiveHourPct       float64  // e.g. 100.0
	FiveHourRemaining string   // "Quota available" or "78% remaining · Refreshes in 5m"
}

// Parse extracts all model groups and their quota from rendered AGY /usage output.
func Parse(rendered string) []ModelGroup {
	lines := strings.Split(rendered, "\n")
	return parseLines(lines)
}

var (
	modelGroupRe   = regexp.MustCompile(`\b([A-Z][A-Z\s]+MODELS)\b`)
	modelsWithinRe = regexp.MustCompile(`Models within this group:\s*(.+)`)
	// Percentage with decimal: 97.19%, 81.67%
	pctRe = regexp.MustCompile(`(\d+\.\d{2})%`)
)

func parseLines(lines []string) []ModelGroup {
	var groups []ModelGroup
	var current *ModelGroup

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}

		// Detect section header
		if m := modelGroupRe.FindStringSubmatch(line); m != nil {
			if current != nil {
				groups = append(groups, *current)
			}
			current = &ModelGroup{Name: m[1]}
			continue
		}

		if current == nil {
			continue
		}

		// Models within this group
		if m := modelsWithinRe.FindStringSubmatch(line); m != nil {
			models := strings.Split(m[1], ",")
			for _, mod := range models {
				current.Models = append(current.Models, strings.TrimSpace(mod))
			}
			continue
		}

		// Look for decimal percentages on this line (97.19%, 81.67%, etc.)
		pcts := pctRe.FindAllStringSubmatch(line, -1)
		if len(pcts) == 0 {
			continue
		}
		// Take the LAST decimal percentage (skips scroll-indicator noise like "95%")
		lastPct := pcts[len(pcts)-1][1]

		// Determine if this is Weekly or FiveHour context
		isWeekly := false
		isFiveHour := false
		for j := max(0, i-3); j <= min(len(lines)-1, i+1); j++ {
			l := strings.TrimSpace(lines[j])
			if strings.Contains(l, "Weekly Limit") {
				isWeekly = true
			}
			if strings.Contains(l, "Five Hour Limit") {
				isFiveHour = true
			}
		}

		if !isWeekly && !isFiveHour {
			continue
		}

		var pct float64
		fmt.Sscanf(lastPct, "%f", &pct)

		// Look for the "remaining · Refreshes in" text on nearby lines
		remaining := extractRemaining(lines, i)

		// Clean up scroll-indicator noise from remaining text
		remaining = cleanRemaining(remaining)

		if isWeekly {
			if current.WeeklyPct == 0 {
				current.WeeklyPct = pct
				current.WeeklyRemaining = remaining
			}
		}
		if isFiveHour {
			if current.FiveHourPct == 0 {
				current.FiveHourPct = pct
				current.FiveHourRemaining = remaining
			}
		}
	}

	if current != nil {
		groups = append(groups, *current)
	}
	return groups
}

func extractRemaining(lines []string, startIdx int) string {
	for j := startIdx; j <= min(startIdx+2, len(lines)-1); j++ {
		l := strings.TrimSpace(lines[j])
		if strings.Contains(l, "remaining") || strings.Contains(l, "Quota") || strings.Contains(l, "quota") {
			return l
		}
	}
	return ""
}

// cleanRemaining strips scroll-indicator noise from remaining text.
// AGY's footer bleeds things like "2%" and "9%" into the beginning of
// lines when the terminal is slightly too narrow.
func cleanRemaining(s string) string {
	// Only strip leading scroll indicator if there are multiple % signs
	// (e.g. "2%  81% remaining" -> "81% remaining").
	// Valid single-percentage lines like "97% remaining ..." are kept as-is.
	if strings.Count(s, "%") > 1 {
		re := regexp.MustCompile(`^\d+%\s+(.*)`)
		if m := re.FindStringSubmatch(s); m != nil {
			return m[1]
		}
	}
	return s
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Format returns a clean one-line-per-group summary with all noise stripped.
func Format(groups []ModelGroup) string {
	var b strings.Builder
	for _, g := range groups {
		fmt.Fprintf(&b, "=== %s ===\n", g.Name)
		if len(g.Models) > 0 {
			fmt.Fprintf(&b, "  Models: %s\n", strings.Join(g.Models, ", "))
		}
		if g.WeeklyPct > 0 {
			fmt.Fprintf(&b, "  Weekly Limit:   %.2f%%  %s\n", g.WeeklyPct, g.WeeklyRemaining)
		}
		if g.FiveHourPct > 0 {
			fmt.Fprintf(&b, "  5-Hour Limit:   %.2f%%  %s\n", g.FiveHourPct, g.FiveHourRemaining)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
