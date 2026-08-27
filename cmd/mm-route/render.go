package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// render formats a decision as JSON (the §3 contract) or as shell-evalable
// environment lines. Secret values are never serialized by either format.
func render(d *Decision, format string) (string, error) {
	switch format {
	case "json":
		b, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			return "", err
		}
		return string(b) + "\n", nil
	case "env":
		return renderEnv(d), nil
	default:
		return "", fmt.Errorf("unknown format %q", format)
	}
}

// renderEnv emits shell `export` lines: the provider env keys plus the routing
// decision as MM_ROUTE_* variables so a harness can `eval "$(mm-route ...)"`.
func renderEnv(d *Decision) string {
	var b strings.Builder

	// Provider auth names first. Keep the value in the caller's environment;
	// assert its presence without expanding it into command output.
	keys := make([]string, 0, len(d.Env))
	for k := range d.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=\"${%s:?required by mm-route}\"\n", k, k)
	}

	fmt.Fprintf(&b, "export MM_ROUTE_MODEL=%s\n", shellQuote(d.Model))
	fmt.Fprintf(&b, "export MM_ROUTE_PROVIDER=%s\n", shellQuote(d.Provider))
	fmt.Fprintf(&b, "export MM_ROUTE_ENDPOINT=%s\n", shellQuote(d.Endpoint))
	fmt.Fprintf(&b, "export MM_ROUTE_AUTH_TYPE=%s\n", shellQuote(d.AuthType))
	fmt.Fprintf(&b, "export MM_ROUTE_MAX_TOKENS=%d\n", d.MaxTokens)
	fmt.Fprintf(&b, "export MM_ROUTE_THINKING_BUDGET=%d\n", d.ThinkingBudget)
	fmt.Fprintf(&b, "export MM_ROUTE_COST_MIN=%.2f\n", d.CostEstimate.Min)
	fmt.Fprintf(&b, "export MM_ROUTE_COST_MAX=%.2f\n", d.CostEstimate.Max)
	fmt.Fprintf(&b, "export MM_ROUTE_RATE_REMAINING=%d\n", d.RateLimit.Remaining)

	models := make([]string, 0, len(d.FallbackChain))
	for _, c := range d.FallbackChain {
		models = append(models, c.Model)
	}
	fmt.Fprintf(&b, "export MM_ROUTE_FALLBACK_CHAIN=%s\n", shellQuote(strings.Join(models, ",")))

	return b.String()
}

// shellQuote single-quotes a value for safe shell eval.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
