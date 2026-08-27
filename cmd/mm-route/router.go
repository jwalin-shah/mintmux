package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Request is one routing query.
type Request struct {
	Role    string
	Harness string
	Project string
	Avoid   string
	Offline bool
	Format  string
}

// Decision is the router output. It is also what gets cached for --offline.
type Decision struct {
	Model          string            `json:"model"`
	Provider       string            `json:"provider"`
	Endpoint       string            `json:"endpoint"`
	AuthType       string            `json:"auth_type"`
	Env            map[string]string `json:"env"`
	FallbackChain  []Candidate       `json:"fallback_chain"`
	MaxTokens      int               `json:"max_tokens"`
	ThinkingBudget int               `json:"thinking_budget"`
	CostEstimate   CostEstimate      `json:"cost_estimate"`
	RateLimit      RateLimitInfo     `json:"rate_limit"`
	// Warning is non-empty when the router proceeds despite a non-fatal soft
	// problem. Stale or invalid quota is fatal and never becomes a warning.
	// Emitted to stderr, not part of the JSON contract on stdout; kept here so
	// the cache preserves it. Tagged "-" so it never pollutes stdout JSON.
	Warning string `json:"-"`
}

// Candidate is one entry in the fallback chain.
type Candidate struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Endpoint string `json:"endpoint"`
	AuthType string `json:"auth_type"`
}

// CostEstimate is the expected total-cost range for the role (USD).
type CostEstimate struct {
	Min  float64 `json:"min"`
	Max  float64 `json:"max"`
	Unit string  `json:"unit"`
}

// RateLimitInfo reports the chosen provider's request budget.
type RateLimitInfo struct {
	RequestsPerHour int `json:"requests_per_hour"`
	Remaining       int `json:"remaining"`
}

// minQuotaPct is DESIGN §3 step 4: "must have >5% quota remaining".
const minQuotaPct = 5.0

// nearLimitFloor is DESIGN §3 step 9: "if primary has <5 requests remaining this
// hour → skip to secondary".
const nearLimitFloor = 5

// providerEndpoint maps a provider to its API endpoint.
var providerEndpoint = map[string]string{
	"tokenrouter":      "https://api.tokenrouter.com/v1",
	"pioneer":          "https://api.pioneer.com/v1",
	"chatgpt_plus":     "https://api.openai.com/v1",
	"copilot":          "https://api.githubcopilot.com",
	"fireworks":        "https://api.fireworks.ai/inference/v1",
	"anthropic_direct": "https://api.anthropic.com/v1",
}

// Route runs the 10-step router from DESIGN §3 and returns a decision.
func Route(req Request, paths Paths) (*Decision, error) {
	now := time.Now()

	// Step 1: --offline returns last-known-good from the route cache.
	if req.Offline {
		d, err := readCache(paths.RouteCache, req.Role)
		if err != nil {
			return nil, fmt.Errorf("offline mode: %w", err)
		}
		if err := validateOfflineCredentials(d); err != nil {
			return nil, fmt.Errorf("offline mode: %w", err)
		}
		return d, nil
	}

	// Step 2: read subscription registry.
	reg, err := LoadRegistry(paths.Subscriptions)
	if err != nil {
		return nil, err
	}

	// Step 3: read quota state; unknown quota excludes the provider.
	quota := LoadQuota(paths.QuotaCache)
	if quota.Stale {
		return nil, fmt.Errorf("quota snapshot is stale or has an invalid timestamp; refresh quota before routing")
	}

	tier, ok := tiers[req.Role]
	if !ok {
		return nil, fmt.Errorf("unknown role %q", req.Role)
	}

	// Step 9 (prep): open the shared rate-limit state under flock so the filter
	// and the near-limit check see a consistent view.
	rlf, rlErr := openRateLimitFile(paths.RateLimits)
	var rlState RateLimitState
	if rlErr == nil {
		defer rlf.close()
		rlState = rlf.read()
	} else {
		rlState = RateLimitState{Providers: map[string]*ProviderRate{}}
	}

	// Step 7: project overrides (may reorder candidate preference).
	override := loadProjectOverride(req.Project)

	// Steps 4-6: build the eligible, ranked candidate list.
	ranked := rankCandidates(reg, quota, rlState, tier, req, override, now)
	if len(ranked) == 0 {
		return nil, fmt.Errorf("no available models for role=%s", req.Role)
	}

	// Step 8: build a fallback chain of DISTINCT providers.
	chain := distinctProviderChain(ranked)

	// Step 9: rate-limit budget on the primary, cascading through the chain.
	var primary scored
	var rl RateLimitInfo
	for i, c := range chain {
		rl = rateLimitInfo(reg, rlState, c.Provider, now)
		if rl.Remaining >= 0 && rl.Remaining < nearLimitFloor {
			// Near-limit: skip and try next.
			if i == len(chain)-1 {
				return nil, fmt.Errorf("all providers in fallback chain are near their rate limit for role=%s", req.Role)
			}
			continue
		}
		primary = c
		chain = chain[i:]
		break
	}

	d := &Decision{
		Model:          primary.fullModel(),
		Provider:       primary.Provider,
		Endpoint:       primary.Endpoint,
		AuthType:       primary.AuthType,
		Env:            envFor(reg, primary.Provider),
		FallbackChain:  toCandidates(chain),
		MaxTokens:      tier.MaxTokens,
		ThinkingBudget: tier.ThinkingBudget,
		CostEstimate:   costEstimate(tier, primary),
		RateLimit:      rl,
	}

	// Step 10: cache the decision for --offline use.
	if err := writeCache(paths.RouteCache, req.Role, d); err != nil {
		return nil, fmt.Errorf("persist route decision: %w", err)
	}

	if rlErr == nil {
		_ = rlf.recordRequest(primary.Provider, time.Now())
	}

	return d, nil
}

// scored pairs a candidate with its ranking key and resolved endpoint/auth.
type scored struct {
	cand     ModelRef
	Provider string
	Endpoint string
	AuthType string
	// rank: lower is better. Quality rank for plan/review, expected-cost rank
	// for implement/fix.
	rank float64
	// qualityIdx is the position in the tier's QualityOrder, used as a stable
	// tie-breaker.
	qualityIdx int
	spec       ModelSpec
}

func (s scored) fullModel() string {
	return s.Provider + "/" + s.cand.Model
}

// rankCandidates implements DESIGN §3 steps 4-6: filter, then rank.
func rankCandidates(reg *Registry, quota QuotaState, rlState RateLimitState, tier Tier, req Request, override *projectOverride, now time.Time) []scored {
	order := tier.QualityOrder
	if override != nil {
		if ovr, ok := override.Roles[req.Role]; ok && len(ovr) > 0 {
			order = ovr
		}
	}

	var out []scored
	for idx, ref := range order {
		prov, ok := reg.Providers[ref.Provider]
		if !ok {
			continue
		}
		// Step 4: must support this tier.
		if !prov.SupportsTier(req.Role) {
			continue
		}
		// Step 4: honor --avoid.
		if req.Avoid != "" && ref.Provider == req.Avoid {
			continue
		}
		// Step 4: model must exist in the registry for this provider.
		spec, ok := prov.Models[ref.Model]
		if !ok {
			continue
		}
		// API-key providers are not usable until their referenced secret is
		// actually present in the process environment. The registry stores only
		// the variable name, never the secret itself; selecting a provider with
		// an empty key would produce a misleading route and fail later in a
		// harness. OAuth providers own their credential outside this process.
		if !credentialAvailable(prov) {
			continue
		}
		// Step 6: harness preference acts as a hard filter when a provider
		// declares harness affinity and the requested harness is incompatible.
		if !harnessCompatible(prov, req.Harness) {
			continue
		}
		// Step 4: >5% quota remaining.
		if quota.RemainingForProvider(ref.Provider) <= minQuotaPct {
			continue
		}
		// Step 4: not recently rate-limited (429 in last 60s).
		if rlState.recentlyRateLimited(ref.Provider, now) {
			continue
		}

		s := scored{
			cand:       ref,
			Provider:   ref.Provider,
			Endpoint:   providerEndpoint[ref.Provider],
			AuthType:   prov.Type,
			qualityIdx: idx,
			spec:       spec,
		}
		// Step 5: ranking metric.
		if tier.FrontierRank {
			s.rank = float64(idx) // quality order
		} else {
			s.rank = expectedTotalCost(tier, spec) // cheapest expected total
		}
		out = append(out, s)
	}

	// Step 6: harness *preference* (soft) — bias toward preferred providers
	// without dropping the others. Applied as a rank tweak so a preferred
	// provider sorts ahead of an equally-ranked non-preferred one.
	applyHarnessPreference(out, req.Harness)

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].rank != out[j].rank {
			return out[i].rank < out[j].rank
		}
		return out[i].qualityIdx < out[j].qualityIdx
	})
	return out
}

// expectedTotalCost is DESIGN §3 step 5: avg_tokens × cost_per_Mtok × est_edits.
// NOT cheapest per-token. Free (flat-rate) models cost 0 here, which correctly
// floats them to the top of the implement/fix ranking until quota runs out.
func expectedTotalCost(tier Tier, spec ModelSpec) float64 {
	inTok := avgTokensPerEdit * inputFraction
	outTok := avgTokensPerEdit * outputFraction
	perCall := (inTok/1_000_000)*spec.CostInPerMtok + (outTok/1_000_000)*spec.CostOutPerMtok
	return perCall * float64(tier.EstEdits)
}

// costEstimate produces the {min,max} USD range for the chosen model.
// min = no thinking; max = with the tier's thinking budget (DESIGN §8 caveat).
func costEstimate(tier Tier, s scored) CostEstimate {
	base := expectedTotalCost(tier, s.spec)
	max := base
	if tier.ThinkingBudget > 0 {
		// Thinking tokens are billed at the output rate per call (DESIGN §8:
		// Opus thinking ≈ 16K × output-tier rate).
		thinkCost := (float64(tier.ThinkingBudget) / 1_000_000) * s.spec.CostThinkPerMtok * float64(tier.EstEdits)
		max = base + thinkCost
	}
	return CostEstimate{Min: round2(base), Max: round2(max), Unit: "USD"}
}

func round2(f float64) float64 {
	return float64(int64(f*100+0.5)) / 100
}

// harnessCompatible is the hard filter for DESIGN §3 step 6: a provider that
// declares a harness affinity (chatgpt_plus → opencode, copilot →
// opencode/omp) is only usable under those harnesses. Providers with no harness
// affinity work everywhere.
func harnessCompatible(p Provider, harness string) bool {
	hs := p.Harnesses()
	if len(hs) == 0 || harness == "" {
		return true
	}
	for _, h := range hs {
		if h == harness {
			return true
		}
	}
	return false
}

func credentialAvailable(p Provider) bool {
	if p.Type != "api_key" {
		return true
	}
	if !validEnvName(p.KeyEnv) {
		return false
	}
	return strings.TrimSpace(os.Getenv(p.KeyEnv)) != ""
}

func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// applyHarnessPreference biases ranking by harness (DESIGN §3 step 6):
//
//	opencode:    prefer chatgpt_plus, then tokenrouter, then pioneer
//	claude-code: prefer anthropic_direct, then pioneer, then tokenrouter
//	omp:         prefer omp-supported providers (copilot)
//
// Implemented as a small negative rank nudge so preferred providers sort first
// among comparable candidates without overriding the tier metric wholesale.
func applyHarnessPreference(cands []scored, harness string) {
	var pref []string
	switch harness {
	case "opencode":
		pref = []string{"chatgpt_plus", "tokenrouter", "pioneer"}
	case "claude-code":
		pref = []string{"anthropic_direct", "pioneer", "tokenrouter"}
	case "omp":
		pref = []string{"copilot"}
	default:
		return
	}
	weight := map[string]float64{}
	for i, p := range pref {
		// Earlier in the list => larger discount.
		weight[p] = float64(len(pref)-i) * 0.001
	}
	for i := range cands {
		cands[i].rank -= weight[cands[i].Provider]
	}
}

// distinctProviderChain builds the fallback chain so each entry is a DIFFERENT
// provider (DESIGN §3 step 8: avoid correlated failures).
func distinctProviderChain(ranked []scored) []scored {
	var chain []scored
	seen := map[string]bool{}
	for _, s := range ranked {
		if seen[s.Provider] {
			continue
		}
		seen[s.Provider] = true
		chain = append(chain, s)
	}
	return chain
}

func toCandidates(chain []scored) []Candidate {
	out := make([]Candidate, 0, len(chain))
	for _, s := range chain {
		out = append(out, Candidate{
			Model:    s.fullModel(),
			Provider: s.Provider,
			Endpoint: s.Endpoint,
			AuthType: s.AuthType,
		})
	}
	return out
}

// envFor returns the provider environment names required by the harness.
// API-key values intentionally never cross the routing output boundary. The
// harness must inherit the already-loaded value from its parent environment;
// renderEnv emits a presence assertion for it. OAuth providers emit no key
// because the harness owns that credential.
func envFor(reg *Registry, provider string) map[string]string {
	p, ok := reg.Providers[provider]
	if !ok || p.KeyEnv == "" {
		return map[string]string{}
	}
	return map[string]string{p.KeyEnv: ""}
}

// rateLimitInfo reports the provider's request budget from the registry and the
// shared counter (DESIGN §3 step 9). requests_per_hour is normalised; remaining
// is budget minus requests already seen in the window.
func rateLimitInfo(reg *Registry, st RateLimitState, provider string, now time.Time) RateLimitInfo {
	p, ok := reg.Providers[provider]
	if !ok {
		return RateLimitInfo{RequestsPerHour: -1, Remaining: -1}
	}
	count, window, ok := p.rateLimitWindow()
	if !ok {
		return RateLimitInfo{RequestsPerHour: -1, Remaining: -1}
	}
	used := st.requestsInWindow(provider, window, now)
	remaining := count - used
	if remaining < 0 {
		remaining = 0
	}
	// Normalise the budget to per-hour for the JSON contract field.
	perHour := int(float64(count) * float64(time.Hour) / float64(window))
	return RateLimitInfo{RequestsPerHour: perHour, Remaining: remaining}
}

// ---- project overrides (DESIGN §3 step 7) ----

// projectOverride is the parsed <project>/route.json. It lets a project pin a
// heavier candidate order per role (e.g. mintmux gets bigger models for Go).
type projectOverride struct {
	Roles map[string][]ModelRef `json:"roles"`
}

// loadProjectOverride looks for <project>/route.json. Absence is not an error.
func loadProjectOverride(project string) *projectOverride {
	if project == "" {
		return nil
	}
	path := filepath.Join(project, "route.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var ovr projectOverride
	if json.Unmarshal(b, &ovr) != nil {
		return nil
	}
	return &ovr
}

// ---- route cache (DESIGN §3 steps 1, 10) ----

// routeCache holds last-known-good decisions keyed by role.
type routeCache struct {
	Roles map[string]*Decision `json:"roles"`
}

func writeCache(path, role string, d *Decision) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return withRouteCacheLock(path, true, func() error {
		var rc routeCache
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &rc); err != nil {
				return fmt.Errorf("parsing route cache %s: %w", path, err)
			}
			if rc.Roles == nil {
				return fmt.Errorf("parsing route cache %s: missing roles object", path)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if rc.Roles == nil {
			rc.Roles = map[string]*Decision{}
		}
		// Never persist a resolved credential, even if a caller constructs a
		// Decision from an older or non-router code path. The cache stores only
		// the names of inherited environment variables.
		cached := *d
		cached.Env = redactedEnv(d.Env)
		rc.Roles[role] = &cached
		b, err := json.MarshalIndent(rc, "", "  ")
		if err != nil {
			return err
		}
		// Atomic write: unique private temp + rename (DESIGN §5).
		tmp, err := os.CreateTemp(filepath.Dir(path), ".route-cache-*.tmp")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			return err
		}
		if _, err := tmp.Write(b); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmpName, path)
	})
}

func readCache(path, role string) (*Decision, error) {
	var d *Decision
	err := withRouteCacheLock(path, false, func() error {
		b, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("no route cache at %s — run mm-route online once to populate it", path)
			}
			return err
		}
		var rc routeCache
		if err := json.Unmarshal(b, &rc); err != nil {
			return fmt.Errorf("parsing route cache %s: %w", path, err)
		}
		var ok bool
		d, ok = rc.Roles[role]
		if !ok || d == nil {
			return fmt.Errorf("no cached decision for role=%s", role)
		}
		// A cache created before credential redaction may contain a value. Scrub it
		// before any caller can render the decision.
		d.Env = redactedEnv(d.Env)
		return nil
	})
	return d, err
}

func withRouteCacheLock(path string, exclusive bool, fn func() error) error {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), mode); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func redactedEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(env))
	for key := range env {
		out[key] = ""
	}
	return out
}

func validateOfflineCredentials(d *Decision) error {
	if d.AuthType != "api_key" {
		return nil
	}
	if len(d.Env) == 0 {
		return fmt.Errorf("offline route has no API-key environment reference")
	}
	for key := range d.Env {
		if !validEnvName(key) {
			return fmt.Errorf("offline route has invalid API-key environment reference %q", key)
		}
		if strings.TrimSpace(os.Getenv(key)) == "" {
			return fmt.Errorf("offline route credential %q is unavailable in the current environment", key)
		}
	}
	return nil
}
