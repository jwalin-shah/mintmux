// Command mm-route is the cross-harness tier router (Mintmux DESIGN §3). It
// sits below every harness (OpenCode, omp, Claude Code) and answers a single
// question: "given this role, which model + provider + key should the harness
// use right now?"
//
// It reads three inputs:
//   - the subscription registry (~/.config/mm/subscriptions.json) — which
//     providers, models, tiers and rate limits exist;
//   - quota-core live data — per-provider remaining quota (the primary truth);
//   - a shared rate-limit state file (/tmp/mm/rate-limits.json) guarded by
//     flock — per-provider recent-request counters across concurrent harnesses.
//
// And emits a routing decision (JSON or shell env) with a fallback chain whose
// every entry is a distinct provider, so a single provider outage does not take
// out the whole chain.
//
// Usage:
//
//	mm-route --role=plan|implement|review|fix
//	         [--harness=opencode|omp|claude-code]
//	         [--project=<name>]
//	         [--avoid=<provider>]
//	         [--offline]            # use last-known-good cache
//	         [--format=json|env]
//
// Exit codes: 0 = OK, 1 = no available model / runtime error, 2 = usage error.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	fs := flag.NewFlagSet("mm-route", flag.ContinueOnError)
	role := fs.String("role", "", "plan|implement|review|fix (required)")
	harness := fs.String("harness", "", "opencode|omp|claude-code")
	project := fs.String("project", "", "project name (loads <project>/route.json overrides)")
	avoid := fs.String("avoid", "", "provider to exclude (e.g. after a 429)")
	offline := fs.Bool("offline", false, "return last-known-good from route cache")
	format := fs.String("format", "json", "json|env")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}

	if !validRole(*role) {
		fmt.Fprintln(os.Stderr, "usage: mm-route --role=plan|implement|review|fix [--harness=...] [--project=...] [--avoid=...] [--offline] [--format=json|env]")
		fmt.Fprintln(os.Stderr, "error: --role is required and must be one of plan, implement, review, fix")
		os.Exit(2)
	}
	if *format != "json" && *format != "env" {
		fmt.Fprintln(os.Stderr, "error: --format must be json or env")
		os.Exit(2)
	}

	req := Request{
		Role:    *role,
		Harness: *harness,
		Project: *project,
		Avoid:   *avoid,
		Offline: *offline,
		Format:  *format,
	}

	decision, err := Route(req, DefaultPaths())
	if err != nil {
		fmt.Fprintln(os.Stderr, "mm-route:", err)
		os.Exit(1)
	}

	out, err := render(decision, *format)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mm-route:", err)
		os.Exit(1)
	}
	fmt.Print(out)
	if decision.Warning != "" {
		fmt.Fprintln(os.Stderr, "mm-route: warning:", decision.Warning)
	}
}

func validRole(r string) bool {
	switch r {
	case RolePlan, RoleImplement, RoleReview, RoleFix:
		return true
	}
	return false
}
