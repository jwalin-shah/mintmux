package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Paths bundles the on-disk inputs/outputs so tests can redirect them.
type Paths struct {
	Subscriptions string // ~/.config/mm/subscriptions.json
	QuotaCache    string // ~/.cache/mm/quota-cache.json (written by `quota --json`)
	RouteCache    string // ~/.cache/mm/route-cache.json
	RateLimits    string // /tmp/mm/rate-limits.json
}

// DefaultPaths returns the production paths from DESIGN §3.
func DefaultPaths() Paths {
	home, _ := os.UserHomeDir()
	return Paths{
		Subscriptions: filepath.Join(home, ".config", "mm", "subscriptions.json"),
		QuotaCache:    filepath.Join(home, ".cache", "mm", "quota-cache.json"),
		RouteCache:    filepath.Join(home, ".cache", "mm", "route-cache.json"),
		RateLimits:    "/tmp/mm/rate-limits.json",
	}
}

// ---- Subscription registry (DESIGN §3 schema) ----

// Registry mirrors ~/.config/mm/subscriptions.json.
type Registry struct {
	Providers map[string]Provider `json:"providers"`
}

// Provider is one entry under "providers". The "harness" field is polymorphic
// in the real registry (a bare string OR an array), so it is decoded into a
// json.RawMessage and normalised by Harnesses().
type Provider struct {
	Type      string                 `json:"type"`
	KeyEnv    string                 `json:"key_env"`
	Harness   json.RawMessage        `json:"harness"`
	Models    map[string]ModelSpec   `json:"available_models"`
	QuotaSrc  string                 `json:"quota_source"`
	RateLimit map[string]json.Number `json:"rate_limit"`
	Tiers     []string               `json:"tiers"`
}

// ModelSpec is one entry under "available_models".
type ModelSpec struct {
	CostInPerMtok    float64 `json:"cost_per_mtok_in"`
	CostOutPerMtok   float64 `json:"cost_per_mtok_out"`
	CostThinkPerMtok float64 `json:"cost_per_mtok_think"`
	ContextWindow    int     `json:"context_window"`
}

// Harnesses normalises the polymorphic harness field to a slice.
func (p Provider) Harnesses() []string {
	if len(p.Harness) == 0 {
		return nil
	}
	var one string
	if err := json.Unmarshal(p.Harness, &one); err == nil {
		return []string{one}
	}
	var many []string
	if err := json.Unmarshal(p.Harness, &many); err == nil {
		return many
	}
	return nil
}

// SupportsTier reports whether the provider lists the given role in "tiers".
func (p Provider) SupportsTier(role string) bool {
	for _, t := range p.Tiers {
		if t == role {
			return true
		}
	}
	return false
}

// rateLimitWindow returns the provider's request budget normalised to (count,
// window). It understands requests_per_minute / requests_per_hour /
// requests_per_3_hours. Returns ok=false if no rate limit is declared.
func (p Provider) rateLimitWindow() (count int, window time.Duration, ok bool) {
	for k, v := range p.RateLimit {
		n, err := v.Int64()
		if err != nil {
			continue
		}
		switch k {
		case "requests_per_minute":
			return int(n), time.Minute, true
		case "requests_per_hour":
			return int(n), time.Hour, true
		case "requests_per_3_hours":
			return int(n), 3 * time.Hour, true
		}
	}
	return 0, 0, false
}

// LoadRegistry reads and parses the subscription registry. Absence is a clear,
// actionable error (DESIGN: Phase 0 produces this; handle absence gracefully).
func LoadRegistry(path string) (*Registry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("subscription registry not found at %s — run Phase 0 (mm-registry) to create it", path)
		}
		return nil, fmt.Errorf("reading subscription registry %s: %w", path, err)
	}
	var r Registry
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("parsing subscription registry %s: %w", path, err)
	}
	if len(r.Providers) == 0 {
		return nil, fmt.Errorf("subscription registry %s has no providers", path)
	}
	return &r, nil
}

// ---- Quota state (quota-core live data) ----

// QuotaState is the router's normalised view of provider quota: remaining
// percent in [0,100], whether the snapshot is stale, and how old it is.
type QuotaState struct {
	// RemainingPct per quota-provider key (e.g. "pioneer", "codex", "claude-a").
	RemainingPct map[string]float64
	// Stale is true if the freshest snapshot is older than staleThreshold.
	Stale bool
	Age   time.Duration
	// Found is false if no quota data could be read at all. Providers are not
	// routable until their quota is known.
	Found bool
}

var staleThreshold = time.Hour // Overridable in tests. DESIGN §3: >1h => fail closed.

// quotaProviderAlias maps registry provider names to the provider keys that
// appear in quota-core live data. Providers absent here (or absent from the
// snapshot) remain unknown and are excluded from routing (DESIGN §3 step 3).
var quotaProviderAlias = map[string]string{
	"pioneer":          "pioneer",
	"chatgpt_plus":     "codex",
	"anthropic_direct": "claude-a",
	"tokenrouter":      "tokenrouter",
	"fireworks":        "fireworks",
}

// RemainingForProvider returns the remaining percent for a registry provider.
// An unknown provider, missing alias, missing snapshot entry, or absent quota
// snapshot returns zero so rankCandidates fails closed rather than routing on
// an unverified budget.
func (q QuotaState) RemainingForProvider(provider string) float64 {
	if !q.Found {
		return 0
	}
	alias, ok := quotaProviderAlias[provider]
	if !ok {
		return 0
	}
	if pct, ok := q.RemainingPct[alias]; ok {
		return pct
	}
	return 0
}

// quotaFreshness is how long the cache file is trusted before re-invoking the
// live `quota --json` command. The cache-refresh LaunchAgent runs every 10 min.
// Overridable in tests.
var quotaFreshness = 10 * time.Minute

// quotaCommand is the bridge binary. It shells out to `bridge quota --json
// --refresh` when the local Mintmux cache is stale. Output is normalized and
// cached.
// Overridable in tests (e.g. set to "false" to force cache-only path).
var quotaCommand = "bridge"
var quotaArgs = []string{"quota", "--json", "--refresh"}

// quotaFetch is the function that runs the live quota command. Tests replace
// it to avoid shelling out.
var quotaFetch = runQuotaLive

// LoadQuota returns the router's quota view using a cache-file + live-fallback
// strategy:
//  1. If the cache file exists and is fresh (< quotaFreshness by its own
//     timestamp), parse and use it.
//  2. Otherwise invoke `quota --json` live, write the result to the cache
//     atomically, and parse it.
//  3. If the live command is unavailable, fall back to a stale cache if present,
//     else Found=false so callers exclude every provider (fail closed).
func LoadQuota(cachePath string) QuotaState {
	if b, err := os.ReadFile(cachePath); err == nil && len(b) > 0 {
		if snap, ok := parseSnapshot(b); ok {
			st := snap.toState()
			if !st.Stale {
				return st
			}
		}
	}

	b, err := quotaFetch()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mm-route: live quota fetch failed (%v); ", err)
		if cb, rerr := os.ReadFile(cachePath); rerr == nil && len(cb) > 0 {
			if snap, ok := parseSnapshot(cb); ok {
				fmt.Fprintln(os.Stderr, "using stale cache")
				return snap.toState()
			}
		}
		fmt.Fprintln(os.Stderr, "no quota snapshot available; excluding all providers")
		return QuotaState{Found: false}
	}

	snap, ok := parseSnapshot(b)
	if !ok {
		return QuotaState{Found: false}
	}
	st := snap.toState()
	if st.Stale {
		// Do not replace a usable cache with a live response that cannot
		// establish freshness. Route will fail closed on this state.
		return st
	}
	if err := writeQuotaCache(cachePath, b); err != nil {
		fmt.Fprintf(os.Stderr, "mm-route: live quota snapshot was not persisted (%v); excluding all providers\n", err)
		return QuotaState{Found: false}
	}
	return st
}

// runQuotaLive invokes `quota --json` and returns its stdout.
func runQuotaLive() ([]byte, error) {
	out, err := exec.Command(quotaCommand, quotaArgs...).Output()
	if err != nil {
		return nil, err
	}
	return normalizeQuotaPayload(out)
}

// bridgeQuotaRow is the JSON row emitted by `bridge quota --json`. Bridge's
// public projection is an array of rows, while mm-route's internal cache is a
// timestamped object. Keep this conversion at the source boundary so the
// router never silently accepts a different schema.
type bridgeQuotaRow struct {
	Provider string             `json:"provider"`
	Status   string             `json:"status"`
	Reason   string             `json:"reason,omitempty"`
	Windows  map[string]float64 `json:"windows,omitempty"`
}

// normalizeQuotaPayload accepts the established mm-route object unchanged and
// converts Bridge's row-array projection into that object. Bridge window
// values are used percentages. Only explicit VERIFIED rows receive a derived
// quota field; UNKNOWN rows remain unroutable.
func normalizeQuotaPayload(b []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("quota command returned empty output")
	}
	if trimmed[0] != '[' {
		return b, nil
	}

	var rows []bridgeQuotaRow
	if err := json.Unmarshal(trimmed, &rows); err != nil {
		return nil, fmt.Errorf("parsing bridge quota rows: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("bridge quota returned no provider rows")
	}

	providers := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		name := strings.TrimSpace(row.Provider)
		if name == "" {
			return nil, fmt.Errorf("bridge quota row has no provider")
		}
		key := bridgeProviderKey(name)
		fields := map[string]any{"status": row.Status}
		if row.Reason != "" {
			fields["reason"] = row.Reason
		}
		if row.Status == "VERIFIED" {
			switch strings.ToLower(name) {
			case "anthropic":
				if used, ok := maxWindow(row.Windows); ok {
					fields["weekly_pct"] = used
				}
			case "codex":
				if primary, ok := firstWindow(row.Windows, "primary", "five_hour"); ok {
					fields["primary_pct"] = clampPct(100 - primary)
				}
				if secondary, ok := firstWindow(row.Windows, "secondary", "weekly"); ok {
					fields["secondary_pct"] = clampPct(100 - secondary)
				}
			default:
				if used, ok := maxWindow(row.Windows); ok {
					fields["used_pct"] = used
				}
			}
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			return nil, fmt.Errorf("encoding bridge quota row %q: %w", name, err)
		}
		providers[key] = raw
	}

	snapshot := quotaSnapshot{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Source:    "bridge quota --json --refresh",
		Providers: providers,
	}
	out, err := json.Marshal(snapshot)
	if err != nil {
		return nil, fmt.Errorf("encoding normalized quota snapshot: %w", err)
	}
	return out, nil
}

// bridgeProviderKey maps only the provider names Bridge actually emits to the
// keys consumed by mm-route. Unknown names remain explicit and unroutable
// unless a registry alias is later added deliberately.
func bridgeProviderKey(name string) string {
	switch strings.ToLower(name) {
	case "anthropic":
		return "claude-a"
	default:
		return name
	}
}

func firstWindow(windows map[string]float64, names ...string) (float64, bool) {
	for _, name := range names {
		if value, ok := windows[name]; ok {
			return clampPct(value), true
		}
	}
	return 0, false
}

func maxWindow(windows map[string]float64) (float64, bool) {
	max := 0.0
	found := false
	for _, value := range windows {
		value = clampPct(value)
		if !found || value > max {
			max = value
		}
		found = true
	}
	return max, found
}

// writeQuotaCache atomically and durably writes the quota JSON to the cache
// path. Callers must treat an error as a failed persistence boundary.
func writeQuotaCache(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create quota cache directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".quota-cache-*.tmp")
	if err != nil {
		return fmt.Errorf("create quota cache temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("set quota cache temp permissions: %w", err)
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return fmt.Errorf("write quota cache temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync quota cache temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close quota cache temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace quota cache: %w", err)
	}
	return nil
}

// quotaSnapshot is the `quota --json` output: a single object with a top-level
// timestamp and a providers map (NOT a concatenated stream).
type quotaSnapshot struct {
	Timestamp string                     `json:"timestamp"`
	Source    string                     `json:"source,omitempty"`
	Providers map[string]json.RawMessage `json:"providers"`
}

// parseSnapshot decodes the single-object quota JSON.
func parseSnapshot(b []byte) (quotaSnapshot, bool) {
	var s quotaSnapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return quotaSnapshot{}, false
	}
	if len(s.Providers) == 0 {
		return quotaSnapshot{}, false
	}
	return s, true
}

// toState normalises the heterogeneous per-provider shapes into REMAINING
// percent. The real shapes (quota-core/internal/model ProviderStatus):
//   - pioneer:            remaining_credits / credit_limit * 100
//   - tokenrouter/openrouter: used_pct (USED) -> 100 - used_pct
//   - codex:              primary_pct / secondary_pct are REMAINING; min wins
//   - cursor:             total_pct (USED) -> 100 - total_pct
//   - agy:                models.*.available_pct (REMAINING); worst wins
//   - claude-a/b:         weekly_pct (USED) -> 100 - weekly_pct; UNKNOWN -> skip
//   - rpm providers:      rpm_remaining / rpm_limit * 100
//
// Providers with no usable field are skipped (caller assumes available).
func (s quotaSnapshot) toState() QuotaState {
	st := QuotaState{RemainingPct: map[string]float64{}, Found: true}

	if ts, err := time.Parse(time.RFC3339, s.Timestamp); err == nil {
		st.Age = time.Since(ts)
		if st.Age > staleThreshold {
			st.Stale = true
		}
	} else {
		// A quota snapshot without a trustworthy timestamp cannot establish
		// freshness, so routing must fail closed.
		st.Stale = true
	}

	for name, raw := range s.Providers {
		if pct, ok := remainingFromProvider(raw); ok {
			st.RemainingPct[name] = pct
		}
	}
	return st
}

// remainingFromProvider extracts REMAINING-percent from one ProviderStatus,
// trying each known shape in priority order.
func remainingFromProvider(raw json.RawMessage) (float64, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, false
	}
	if statusRaw, ok := m["status"]; ok {
		var status string
		if err := json.Unmarshal(statusRaw, &status); err == nil && status != "" && status != "VERIFIED" {
			return 0, false
		}
	}

	// UNKNOWN status with no quota fields -> skip and fail closed.
	// pioneer: remaining_credits / credit_limit.
	if rem, ok := numField(m, "remaining_credits"); ok {
		if lim, ok := numField(m, "credit_limit"); ok && lim > 0 {
			return clampPct(rem / lim * 100), true
		}
	}
	// rpm providers (inference_net/nvidia/fireworks): rpm_remaining / rpm_limit.
	if rem, ok := numField(m, "rpm_remaining"); ok {
		if lim, ok := numField(m, "rpm_limit"); ok && lim > 0 {
			return clampPct(rem / lim * 100), true
		}
	}
	// codex: primary_pct (5h) + secondary_pct (weekly) are REMAINING; most
	// constrained window wins.
	if rem, ok := minRemaining(m, "primary_pct", "secondary_pct"); ok {
		return clampPct(rem), true
	}
	// tokenrouter/openrouter: used_pct is USED.
	if v, ok := numField(m, "used_pct"); ok {
		return clampPct(100 - v), true
	}
	// cursor: total_pct is USED.
	if v, ok := numField(m, "total_pct"); ok {
		return clampPct(100 - v), true
	}
	// claude-a/b: weekly_pct is USED.
	if v, ok := numField(m, "weekly_pct"); ok {
		return clampPct(100 - v), true
	}
	// agy: worst models.*.available_pct (REMAINING).
	if models, ok := m["models"]; ok {
		if pct, ok := worstAgyAvailable(models); ok {
			return clampPct(pct), true
		}
	}
	return 0, false
}

// minRemaining returns the smallest present value among the given REMAINING-pct
// keys (most constrained window).
func minRemaining(m map[string]json.RawMessage, keys ...string) (float64, bool) {
	min := 0.0
	found := false
	for _, k := range keys {
		if v, ok := numField(m, k); ok {
			if !found || v < min {
				min = v
			}
			found = true
		}
	}
	return min, found
}

// worstAgyAvailable returns the minimum available_pct across AGY models.
func worstAgyAvailable(raw json.RawMessage) (float64, bool) {
	var models map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &models); err != nil {
		return 0, false
	}
	min := 0.0
	found := false
	for _, mdl := range models {
		if v, ok := numField(mdl, "available_pct"); ok {
			if !found || v < min {
				min = v
			}
			found = true
		}
	}
	return min, found
}

func numField(m map[string]json.RawMessage, key string) (float64, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, false
	}
	return f, true
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
