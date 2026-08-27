package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// testRegistry is a minimal but representative subscription registry covering
// frontier (pioneer/anthropic_direct), cheap (tokenrouter/fireworks) and
// flat-rate oauth (chatgpt_plus/copilot) providers.
const testRegistry = `{
  "providers": {
    "tokenrouter": {
      "type": "api_key", "key_env": "TOKENROUTER_API_KEY",
      "available_models": {
        "deepseek-v4-flash": {"cost_per_mtok_in": 0.14, "cost_per_mtok_out": 0.28, "context_window": 163840},
        "minimax-m3": {"cost_per_mtok_in": 0.30, "cost_per_mtok_out": 1.20, "context_window": 245760},
        "claude-sonnet-4-6": {"cost_per_mtok_in": 3.00, "cost_per_mtok_out": 15.00, "context_window": 200000}
      },
      "quota_source": "quota-core",
      "rate_limit": {"requests_per_minute": 30},
      "tiers": ["plan", "implement", "review", "fix"]
    },
    "pioneer": {
      "type": "api_key", "key_env": "PIONEER_API_KEY",
      "available_models": {
        "claude-opus-4-2": {"cost_per_mtok_in": 15.0, "cost_per_mtok_out": 75.0, "cost_per_mtok_think": 25.0, "context_window": 200000},
        "claude-sonnet-4-6": {"cost_per_mtok_in": 3.0, "cost_per_mtok_out": 15.0, "context_window": 200000}
      },
      "quota_source": "quota-core",
      "rate_limit": {"requests_per_minute": 10},
      "tiers": ["plan", "review"]
    },
    "chatgpt_plus": {
      "type": "oauth", "harness": "opencode",
      "available_models": {
        "gpt-5-codex": {"cost_per_mtok_in": 0.0, "cost_per_mtok_out": 0.0, "context_window": 400000},
        "gpt-5": {"cost_per_mtok_in": 0.0, "cost_per_mtok_out": 0.0, "context_window": 400000}
      },
      "rate_limit": {"requests_per_3_hours": 50},
      "tiers": ["implement", "fix"]
    },
    "copilot": {
      "type": "oauth", "harness": ["opencode", "omp"],
      "available_models": {
        "gpt-5-codex": {"cost_per_mtok_in": 0.0, "cost_per_mtok_out": 0.0, "context_window": 128000},
        "claude-sonnet-4-6": {"cost_per_mtok_in": 0.0, "cost_per_mtok_out": 0.0, "context_window": 200000}
      },
      "rate_limit": {"requests_per_hour": 50},
      "tiers": ["implement", "fix"]
    },
    "fireworks": {
      "type": "api_key", "key_env": "FIREWORKS_API_KEY",
      "available_models": {
        "deepseek-v4": {"cost_per_mtok_in": 0.27, "cost_per_mtok_out": 1.10, "context_window": 163840},
        "qwen3-coder-480b": {"cost_per_mtok_in": 0.45, "cost_per_mtok_out": 1.80, "context_window": 262144}
      },
      "tiers": ["implement", "fix"]
    },
    "anthropic_direct": {
      "type": "api_key", "key_env": "ANTHROPIC_API_KEY",
      "available_models": {
        "claude-opus-4-2": {"cost_per_mtok_in": 15.0, "cost_per_mtok_out": 75.0, "cost_per_mtok_think": 25.0, "context_window": 200000},
        "claude-sonnet-4-6": {"cost_per_mtok_in": 3.0, "cost_per_mtok_out": 15.0, "context_window": 200000}
      },
      "quota_source": "quota-core",
      "tiers": ["plan", "review"]
    }
  }
}`

// testPaths writes the registry into a temp dir and returns Paths pointing at
// dir. A predictable quota cache is written so tests are deterministic
// (no shell-out to the live `quota` command).
func testPaths(t *testing.T) Paths {
	t.Helper()
	// Test-only sentinels make API-key providers eligible without ever using a
	// real credential. Production routing still requires a non-empty variable.
	t.Setenv("TOKENROUTER_API_KEY", "test-tokenrouter-key")
	t.Setenv("PIONEER_API_KEY", "test-pioneer-key")
	t.Setenv("FIREWORKS_API_KEY", "test-fireworks-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	dir := t.TempDir()
	sub := filepath.Join(dir, "subscriptions.json")
	if err := os.WriteFile(sub, []byte(testRegistry), 0o644); err != nil {
		t.Fatal(err)
	}
	// Deterministic quota fixture: all providers show high remaining.
	qc := filepath.Join(dir, "quota-cache.json")
	testQuota := `{"timestamp":"` + time.Now().UTC().Format(time.RFC3339) + `",` +
		`"providers":{` +
		`"pioneer":{"remaining_credits":5000,"credit_limit":10000},` +
		`"codex":{"primary_pct":90,"secondary_pct":80},` +
		`"tokenrouter":{"used_pct":10},` +
		`"agy":{"models":{"Claude_GPT":{"available_pct":95}}}` +
		`}}`
	if err := os.WriteFile(qc, []byte(testQuota), 0o644); err != nil {
		t.Fatal(err)
	}
	return Paths{
		Subscriptions: sub,
		QuotaCache:    qc,
		RouteCache:    filepath.Join(dir, "route-cache.json"),
		RateLimits:    filepath.Join(dir, "rate-limits.json"),
	}
}

func TestPlanReturnsFrontier(t *testing.T) {
	d, err := Route(Request{Role: RolePlan}, testPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider != "pioneer" || d.Model != "pioneer/claude-opus-4-2" {
		t.Fatalf("plan should pick frontier Opus, got provider=%s model=%s", d.Provider, d.Model)
	}
	if d.ThinkingBudget == 0 {
		t.Fatalf("plan tier must enable thinking, got 0")
	}
}

func TestReviewReturnsFrontier(t *testing.T) {
	d, err := Route(Request{Role: RoleReview}, testPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider != "pioneer" {
		t.Fatalf("review should pick frontier, got %s", d.Provider)
	}
	if d.ThinkingBudget != 0 {
		t.Fatalf("review tier must disable thinking, got %d", d.ThinkingBudget)
	}
}

func TestImplementReturnsCheap(t *testing.T) {
	d, err := Route(Request{Role: RoleImplement}, testPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	// Cheapest expected total cost: flat-rate oauth providers cost $0, so one
	// of them must win, never a frontier Opus model.
	if d.CostEstimate.Min != 0 {
		t.Fatalf("implement should pick a $0 flat-rate model first, got min=%.2f (%s)", d.CostEstimate.Min, d.Model)
	}
	if d.Provider == "pioneer" || d.Provider == "anthropic_direct" {
		t.Fatalf("implement must not pick a frontier provider, got %s", d.Provider)
	}
}

func TestImplementSkipsUnverifiedSubscription(t *testing.T) {
	// A flat-rate subscription is not eligible merely because its model cost is
	// zero. Without a quota-core alias and snapshot, it must be excluded.
	p := testPaths(t)
	d, err := Route(Request{Role: RoleImplement, Avoid: "chatgpt_plus"}, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider != "tokenrouter" {
		t.Fatalf("unverified copilot must be skipped, got %s", d.Provider)
	}
}

func TestImplementPaidRankingByTotalCost(t *testing.T) {
	// Build a registry where only paid implement providers exist.
	t.Setenv("TOKENROUTER_API_KEY", "test-tokenrouter-key")
	t.Setenv("FIREWORKS_API_KEY", "test-fireworks-key")
	dir := t.TempDir()
	reg := `{"providers":{
	  "tokenrouter":{"type":"api_key","key_env":"TOKENROUTER_API_KEY",
	    "available_models":{"deepseek-v4-flash":{"cost_per_mtok_in":0.14,"cost_per_mtok_out":0.28,"context_window":1}},
	    "tiers":["implement"]},
	  "fireworks":{"type":"api_key","key_env":"FIREWORKS_API_KEY",
	    "available_models":{"deepseek-v4":{"cost_per_mtok_in":0.27,"cost_per_mtok_out":1.10,"context_window":1}},
	    "tiers":["implement"]}
	}}`
	sub := filepath.Join(dir, "s.json")
	os.WriteFile(sub, []byte(reg), 0o644)
	quota := filepath.Join(dir, "quota.json")
	quotaJSON := `{"timestamp":"` + time.Now().UTC().Format(time.RFC3339) + `",
  "providers":{"tokenrouter":{"used_pct":10},"fireworks":{"rpm_remaining":90,"rpm_limit":100}}}`
	os.WriteFile(quota, []byte(quotaJSON), 0o644)
	p := Paths{Subscriptions: sub, QuotaCache: quota, RouteCache: filepath.Join(dir, "c.json"), RateLimits: filepath.Join(dir, "rl.json")}
	d, err := Route(Request{Role: RoleImplement}, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider != "tokenrouter" {
		t.Fatalf("cheapest expected-total paid model is tokenrouter flash, got %s", d.Provider)
	}
}

func TestAvoidExcludesProvider(t *testing.T) {
	d, err := Route(Request{Role: RolePlan, Avoid: "pioneer"}, testPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider == "pioneer" {
		t.Fatalf("--avoid=pioneer should exclude it, got %s", d.Provider)
	}
	for _, c := range d.FallbackChain {
		if c.Provider == "pioneer" {
			t.Fatalf("avoided provider must not appear in fallback chain: %s", c.Model)
		}
	}
}

func TestFallbackChainDistinctProviders(t *testing.T) {
	d, err := Route(Request{Role: RolePlan}, testPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.FallbackChain) < 2 {
		t.Fatalf("expected a multi-provider fallback chain, got %d", len(d.FallbackChain))
	}
	seen := map[string]bool{}
	for _, c := range d.FallbackChain {
		if seen[c.Provider] {
			t.Fatalf("fallback chain has duplicate provider %s", c.Provider)
		}
		seen[c.Provider] = true
	}
}

func TestOfflineReadsCache(t *testing.T) {
	p := testPaths(t)
	// Populate the cache online.
	first, err := Route(Request{Role: RolePlan}, p)
	if err != nil {
		t.Fatal(err)
	}
	// Now break the registry path; offline must still succeed from cache.
	pOffline := p
	pOffline.Subscriptions = filepath.Join(t.TempDir(), "missing.json")
	d, err := Route(Request{Role: RolePlan, Offline: true}, pOffline)
	if err != nil {
		t.Fatalf("offline read failed: %v", err)
	}
	if d.Model != first.Model || d.Provider != first.Provider {
		t.Fatalf("offline decision %s/%s != cached %s/%s", d.Provider, d.Model, first.Provider, first.Model)
	}
}

func TestOfflineNoCacheClearError(t *testing.T) {
	p := testPaths(t)
	p.RouteCache = filepath.Join(t.TempDir(), "nope.json")
	_, err := Route(Request{Role: RolePlan, Offline: true}, p)
	if err == nil {
		t.Fatal("expected error when offline cache is missing")
	}
}

func TestOfflineRequiresCurrentAPIKey(t *testing.T) {
	p := testPaths(t)
	if _, err := Route(Request{Role: RolePlan}, p); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIONEER_API_KEY", "")
	p.Subscriptions = filepath.Join(t.TempDir(), "missing.json")
	if _, err := Route(Request{Role: RolePlan, Offline: true}, p); err == nil {
		t.Fatal("offline route must reject a missing current API key")
	}
}

func TestOfflineScrubsLegacyCredential(t *testing.T) {
	p := testPaths(t)
	const legacySecret = "legacy-secret-must-not-render"
	legacy := &Decision{
		Model:    "pioneer/claude-opus-4-2",
		Provider: "pioneer",
		AuthType: "api_key",
		Env:      map[string]string{"PIONEER_API_KEY": legacySecret},
	}
	if err := writeCache(p.RouteCache, RolePlan, legacy); err != nil {
		t.Fatal(err)
	}
	d, err := Route(Request{Role: RolePlan, Offline: true}, p)
	if err != nil {
		t.Fatal(err)
	}
	jsonOut, err := render(d, "json")
	if err != nil {
		t.Fatal(err)
	}
	if contains(jsonOut, legacySecret) || contains(renderEnv(d), legacySecret) {
		t.Fatalf("offline route rendered legacy credential:\n%s", jsonOut)
	}
	if d.Env["PIONEER_API_KEY"] != "" {
		t.Fatal("legacy credential was not scrubbed from cached decision")
	}
	info, err := os.Stat(p.RouteCache)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("route cache permissions = %o, want 600", got)
	}
}

func TestRouteFailsClosedWhenCacheWriteFails(t *testing.T) {
	p := testPaths(t)
	p.RouteCache = filepath.Join(t.TempDir(), "cache-dir")
	if err := os.Mkdir(p.RouteCache, 0o700); err != nil {
		t.Fatal(err)
	}

	decision, err := Route(Request{Role: RolePlan}, p)
	if err == nil || !contains(err.Error(), "persist route decision") {
		t.Fatalf("expected durable cache failure, got %v", err)
	}
	if decision != nil {
		t.Fatal("route returned a decision after durable cache failure")
	}
}

func TestCorruptRouteCacheFailsClosed(t *testing.T) {
	p := testPaths(t)
	d := &Decision{Model: "test/model", Provider: "test", AuthType: "oauth"}
	for _, corrupt := range []string{"{bad", "null", "{}", `{"roles":null}`} {
		t.Run(corrupt, func(t *testing.T) {
			if err := os.WriteFile(p.RouteCache, []byte(corrupt), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(p.RouteCache)
			if err != nil {
				t.Fatal(err)
			}

			err = writeCache(p.RouteCache, RolePlan, d)
			if err == nil || !contains(err.Error(), "parsing route cache") {
				t.Fatalf("expected corrupt cache error, got %v", err)
			}
			after, err := os.ReadFile(p.RouteCache)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatalf("corrupt cache was modified: before %q after %q", before, after)
			}
		})
	}
}

func TestConcurrentCacheWritesPreserveRoles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "route-cache.json")
	const writers = 12
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			role := fmt.Sprintf("role-%d", i)
			decision := &Decision{Model: role, Provider: "test", AuthType: "oauth"}
			if err := writeCache(path, role, decision); err != nil {
				t.Errorf("write %s: %v", role, err)
			}
		}(i)
	}
	wg.Wait()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cache routeCache
	if err := json.Unmarshal(b, &cache); err != nil {
		t.Fatalf("cache is not valid JSON: %v", err)
	}
	if got := len(cache.Roles); got != writers {
		t.Fatalf("concurrent cache writes preserved %d roles, want %d", got, writers)
	}
}

func TestAllExhaustedReturnsError(t *testing.T) {
	// A registry whose only provider doesn't support the requested role.
	dir := t.TempDir()
	reg := `{"providers":{"pioneer":{"type":"api_key","key_env":"PIONEER_API_KEY",
	  "available_models":{"claude-opus-4-2":{"cost_per_mtok_in":15,"cost_per_mtok_out":75,"context_window":1}},
	  "tiers":["plan","review"]}}}`
	sub := filepath.Join(dir, "s.json")
	os.WriteFile(sub, []byte(reg), 0o644)
	p := Paths{Subscriptions: sub, RouteCache: filepath.Join(dir, "c.json"), RateLimits: filepath.Join(dir, "rl.json")}
	_, err := Route(Request{Role: RoleImplement}, p)
	if err == nil {
		t.Fatal("expected 'no available models' error for unsupported role")
	}
	if want := "no available models for role=implement"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

func TestMissingSubscriptionsClearError(t *testing.T) {
	p := Paths{
		Subscriptions: filepath.Join(t.TempDir(), "absent.json"),
		RouteCache:    filepath.Join(t.TempDir(), "c.json"),
		RateLimits:    filepath.Join(t.TempDir(), "rl.json"),
	}
	_, err := Route(Request{Role: RolePlan}, p)
	if err == nil {
		t.Fatal("expected clear error when subscriptions.json is absent")
	}
	if !contains(err.Error(), "subscription registry not found") {
		t.Fatalf("error should name the missing registry, got %q", err.Error())
	}
}

func TestUnknownQuotaFailsClosed(t *testing.T) {
	p := testPaths(t)
	if err := os.Remove(p.QuotaCache); err != nil {
		t.Fatal(err)
	}
	quotaFetch = func() ([]byte, error) { return nil, fmt.Errorf("no quota binary") }
	defer func() { quotaFetch = runQuotaLive }()

	_, err := Route(Request{Role: RolePlan}, p)
	if err == nil {
		t.Fatal("unknown quota must not produce a route")
	}
	if want := "no available models for role=plan"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

func TestQuotaFilterExcludesLowQuota(t *testing.T) {
	p := testPaths(t)
	// pioneer at 2% remaining (used_pct 98) must be filtered out for plan.
	quota := `{"timestamp":"` + time.Now().UTC().Format(time.RFC3339) + `",
	  "providers":{"pioneer":{"remaining_credits":200,"credit_limit":10000},"tokenrouter":{"used_pct":10}}}`
	qf := filepath.Join(t.TempDir(), "quota.json")
	os.WriteFile(qf, []byte(quota), 0o644)
	p.QuotaCache = qf
	d, err := Route(Request{Role: RolePlan}, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider == "pioneer" {
		t.Fatalf("pioneer at 2%% quota should be filtered, got %s", d.Provider)
	}
}

func TestMissingAPIKeyExcludesProvider(t *testing.T) {
	p := testPaths(t)
	t.Setenv("PIONEER_API_KEY", "")
	d, err := Route(Request{Role: RolePlan}, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider == "pioneer" {
		t.Fatalf("provider with missing key must be excluded, got %s", d.Provider)
	}
}

func TestInvalidAPIKeyEnvNameIsUnavailable(t *testing.T) {
	for _, name := range []string{"BAD-NAME", "BAD;echo", "9STARTS_WITH_DIGIT", ""} {
		if credentialAvailable(Provider{Type: "api_key", KeyEnv: name}) {
			t.Fatalf("invalid API-key environment name %q was accepted", name)
		}
	}
	t.Setenv("VALID_KEY_2", "test-value")
	if !credentialAvailable(Provider{Type: "api_key", KeyEnv: "VALID_KEY_2"}) {
		t.Fatal("valid populated API-key environment name was rejected")
	}
}

func TestStaleQuotaFailsClosed(t *testing.T) {
	p := testPaths(t)
	// Force live fetch to fail so the stale cache path is taken.
	quotaFetch = func() ([]byte, error) { return nil, fmt.Errorf("no quota binary") }
	defer func() { quotaFetch = runQuotaLive }()
	old := time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	quota := `{"timestamp":"` + old + `","providers":{"pioneer":{"remaining_credits":9000,"credit_limit":10000}}}`
	qf := filepath.Join(t.TempDir(), "quota.json")
	os.WriteFile(qf, []byte(quota), 0o644)
	p.QuotaCache = qf
	_, err := Route(Request{Role: RolePlan}, p)
	if err == nil {
		t.Fatal("stale quota must not produce a route")
	}
	if want := "quota snapshot is stale or has an invalid timestamp"; !contains(err.Error(), want) {
		t.Fatalf("error = %q, want substring %q", err.Error(), want)
	}
}

func TestInvalidQuotaTimestampFailsClosed(t *testing.T) {
	p := testPaths(t)
	quotaFetch = func() ([]byte, error) { return nil, fmt.Errorf("no quota binary") }
	defer func() { quotaFetch = runQuotaLive }()
	quota := `{"timestamp":"not-a-timestamp",
  "providers":{"pioneer":{"remaining_credits":9000,"credit_limit":10000}}}`
	qf := filepath.Join(t.TempDir(), "quota.json")
	if err := os.WriteFile(qf, []byte(quota), 0o644); err != nil {
		t.Fatal(err)
	}
	p.QuotaCache = qf
	_, err := Route(Request{Role: RolePlan}, p)
	if err == nil {
		t.Fatal("invalid quota timestamp must not produce a route")
	}
	if want := "quota snapshot is stale or has an invalid timestamp"; !contains(err.Error(), want) {
		t.Fatalf("error = %q, want substring %q", err.Error(), want)
	}
}

func TestLiveQuotaPersistenceFailureFailsClosed(t *testing.T) {
	dir := t.TempDir()
	blockedParent := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blockedParent, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(blockedParent, "quota.json")
	quotaFetch = func() ([]byte, error) {
		return []byte(`{"timestamp":"` + time.Now().UTC().Format(time.RFC3339) + `","providers":{"tokenrouter":{"used_pct":10}}}`), nil
	}
	defer func() { quotaFetch = runQuotaLive }()

	st := LoadQuota(cachePath)
	if st.Found {
		t.Fatal("quota must be unavailable when the fresh snapshot cannot be persisted")
	}
	if _, err := os.Stat(cachePath); err == nil {
		t.Fatal("failed persistence should not leave a cache file")
	}
}

func TestInvalidLiveQuotaIsNotCached(t *testing.T) {
	cachePath := filepath.Join(t.TempDir(), "quota.json")
	quotaFetch = func() ([]byte, error) {
		return []byte(`{"timestamp":"` + time.Now().UTC().Format(time.RFC3339) + `","providers":{}}`), nil
	}
	defer func() { quotaFetch = runQuotaLive }()

	st := LoadQuota(cachePath)
	if st.Found {
		t.Fatal("invalid live quota must not be accepted")
	}
	if _, err := os.Stat(cachePath); err == nil {
		t.Fatal("invalid live quota should not be cached")
	}
}

func TestNormalizeBridgeQuotaRows(t *testing.T) {
	bridgeRows := []byte(`[
  {"provider":"anthropic","status":"VERIFIED","windows":{"five_hour":39,"weekly (all models)":26}},
  {"provider":"codex","status":"VERIFIED","windows":{"primary":42,"secondary":49}},
  {"provider":"tokenrouter","status":"VERIFIED","windows":{"credit_pool":78.4}},
  {"provider":"pioneer","status":"UNKNOWN","reason":"Pioneer HTTP 401"}
]`)
	normalized, err := normalizeQuotaPayload(bridgeRows)
	if err != nil {
		t.Fatal(err)
	}
	var snap quotaSnapshot
	if err := json.Unmarshal(normalized, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Source != "bridge quota --json --refresh" || len(snap.Providers) != 4 {
		t.Fatalf("normalized snapshot metadata = source %q, providers %d", snap.Source, len(snap.Providers))
	}
	st := snap.toState()
	if st.Stale || !st.Found {
		t.Fatalf("normalized snapshot should be fresh and found: %+v", st)
	}
	if got := st.RemainingPct["claude-a"]; !within(got, 61, 0.01) {
		t.Fatalf("anthropic remaining = %.2f, want 61", got)
	}
	if got := st.RemainingPct["codex"]; !within(got, 51, 0.01) {
		t.Fatalf("codex remaining = %.2f, want 51", got)
	}
	if got := st.RemainingPct["tokenrouter"]; !within(got, 21.6, 0.01) {
		t.Fatalf("tokenrouter remaining = %.2f, want 21.6", got)
	}
	if _, ok := st.RemainingPct["pioneer"]; ok {
		t.Fatal("UNKNOWN provider must not produce quota capacity")
	}
}

func TestNormalizeBridgeQuotaRejectsMalformedRows(t *testing.T) {
	for name, input := range map[string][]byte{
		"empty":  []byte(`[]`),
		"no id":  []byte(`[{"status":"VERIFIED"}]`),
		"broken": []byte(`[not-json`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := normalizeQuotaPayload(input); err == nil {
				t.Fatal("expected normalization error")
			}
		})
	}
}

func TestRecent429SkipsProvider(t *testing.T) {
	p := testPaths(t)
	// Inject a recent 429 for pioneer into the shared state file.
	rlf, err := openRateLimitFile(p.RateLimits)
	if err != nil {
		t.Fatal(err)
	}
	st := rlf.read()
	st.Providers = map[string]*ProviderRate{
		"pioneer": {Errors429: []int64{time.Now().UnixNano()}},
	}
	if err := rlf.write(st, time.Now()); err != nil {
		t.Fatal(err)
	}
	rlf.close()

	d, err := Route(Request{Role: RolePlan}, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider == "pioneer" {
		t.Fatalf("provider with a recent 429 must be skipped, got %s", d.Provider)
	}
}

func TestConcurrentRateLimitWritesFlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rate-limits.json")
	const writers = 8
	const perWriter = 25

	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWriter; j++ {
				rlf, err := openRateLimitFile(path)
				if err != nil {
					t.Errorf("open: %v", err)
					return
				}
				if err := rlf.recordRequest("tokenrouter", time.Now()); err != nil {
					t.Errorf("record: %v", err)
				}
				rlf.close()
			}
		}()
	}
	wg.Wait()

	// Without flock, concurrent read-modify-write would lose updates. With it,
	// every increment must survive.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st RateLimitState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("final state corrupt: %v", err)
	}
	got := len(st.Providers["tokenrouter"].Requests)
	want := writers * perWriter
	if got != want {
		t.Fatalf("flock failed to serialise writes: got %d requests, want %d", got, want)
	}
}

func TestRateLimitFileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rate-limits.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	rlf, err := openRateLimitFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rlf.close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("rate-limit file permissions = %o, want 600", got)
	}
}

func TestNearRateLimitSkipsToSecondary(t *testing.T) {
	p := testPaths(t)
	// Pioneer's registry budget is 10/min. Record 7 requests in the last
	// minute -> remaining 3 (<5) -> router should skip pioneer as primary.
	rlf, err := openRateLimitFile(p.RateLimits)
	if err != nil {
		t.Fatal(err)
	}
	st := rlf.read()
	now := time.Now()
	pr := &ProviderRate{}
	for i := 0; i < 7; i++ {
		pr.Requests = append(pr.Requests, now.UnixNano())
	}
	st.Providers = map[string]*ProviderRate{"pioneer": pr}
	rlf.write(st, now)
	rlf.close()

	d, err := Route(Request{Role: RolePlan}, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider == "pioneer" {
		t.Fatalf("pioneer near its rate limit should be skipped as primary, got %s", d.Provider)
	}
}

func TestHarnessFilterOpencodeAllowsChatgpt(t *testing.T) {
	p := testPaths(t)
	d, err := Route(Request{Role: RoleImplement, Harness: "opencode"}, p)
	if err != nil {
		t.Fatal(err)
	}
	// chatgpt_plus is opencode-affined and free -> should be primary.
	if d.Provider != "chatgpt_plus" {
		t.Fatalf("opencode harness should prefer chatgpt_plus, got %s", d.Provider)
	}
}

func TestHarnessFilterClaudeCodeExcludesOpencodeOnly(t *testing.T) {
	p := testPaths(t)
	// claude-code harness: chatgpt_plus (opencode-only) must NOT appear.
	d, err := Route(Request{Role: RoleImplement, Harness: "claude-code"}, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range d.FallbackChain {
		if c.Provider == "chatgpt_plus" || c.Provider == "copilot" {
			t.Fatalf("opencode/omp-only provider %s must be excluded under claude-code", c.Provider)
		}
	}
}

func TestProjectOverrideReordersCandidates(t *testing.T) {
	p := testPaths(t)
	projDir := t.TempDir()
	// Override plan to prefer tokenrouter sonnet over pioneer opus.
	ovr := `{"roles":{"plan":[
	  {"Provider":"tokenrouter","Model":"claude-sonnet-4-6"},
	  {"Provider":"pioneer","Model":"claude-opus-4-2"}
	]}}`
	os.WriteFile(filepath.Join(projDir, "route.json"), []byte(ovr), 0o644)
	d, err := Route(Request{Role: RolePlan, Project: projDir}, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Provider != "tokenrouter" {
		t.Fatalf("project override should pin tokenrouter first, got %s", d.Provider)
	}
}

func TestEnvRenderEvalable(t *testing.T) {
	d, err := Route(Request{Role: RolePlan}, testPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	out := renderEnv(d)
	if !contains(out, "export MM_ROUTE_MODEL=") || !contains(out, "export MM_ROUTE_PROVIDER=") {
		t.Fatalf("env output missing required exports:\n%s", out)
	}
	if !contains(out, "MM_ROUTE_FALLBACK_CHAIN=") {
		t.Fatalf("env output missing fallback chain")
	}
}

func TestRenderDoesNotExposeCredentials(t *testing.T) {
	d, err := Route(Request{Role: RolePlan}, testPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	jsonOut, err := render(d, "json")
	if err != nil {
		t.Fatal(err)
	}
	envOut := renderEnv(d)
	for _, secret := range []string{"test-pioneer-key", "test-tokenrouter-key", "test-anthropic-key"} {
		if contains(jsonOut, secret) || contains(envOut, secret) {
			t.Fatalf("rendered route leaked credential %q", secret)
		}
	}
	for key, value := range d.Env {
		if value != "" {
			t.Fatalf("decision retained credential value for %s", key)
		}
		if !contains(envOut, fmt.Sprintf("${%s:?required by mm-route}", key)) {
			t.Fatalf("env output did not assert credential presence for %s:\n%s", key, envOut)
		}
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestQuotaMultiShape(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "quota-cache.json")

	ts := time.Now().UTC().Format(time.RFC3339)
	quota := `{"timestamp":"` + ts + `",
  "providers":{
    "pioneer":{"remaining_credits":219.5,"credit_limit":10000},
    "tokenrouter":{"used_pct":54.08},
    "codex":{"primary_pct":50,"secondary_pct":90},
    "agy":{"models":{"Claude_GPT":{"available_pct":99},"Gemini":{"available_pct":0}}},
    "cursor":{"total_pct":68.71},
    "rpm":{"rpm_remaining":1,"rpm_limit":1000},
    "fireworks":{"status":"VERIFIED"},
    "claude-a":{"status":"UNKNOWN"}
  }}`
	if err := os.WriteFile(cachePath, []byte(quota), 0o644); err != nil {
		t.Fatal(err)
	}

	// Disable live fetch so we only use the cache.
	quotaFetch = func() ([]byte, error) { return nil, fmt.Errorf("no live") }
	defer func() { quotaFetch = runQuotaLive }()

	st := LoadQuota(cachePath)
	if !st.Found {
		t.Fatal("quota should be found")
	}

	// Verify raw parsed remaining percentages for all shapes.
	assertPct := func(key string, want float64) {
		t.Helper()
		got, ok := st.RemainingPct[key]
		if !ok {
			t.Fatalf("RemainingPct[%q] missing", key)
		}
		if !within(got, want, 0.01) {
			t.Fatalf("RemainingPct[%q] = %.4f, want %.4f", key, got, want)
		}
	}

	assertPctAbsent := func(key string) {
		t.Helper()
		if _, ok := st.RemainingPct[key]; ok {
			t.Fatalf("RemainingPct[%q] should be absent", key)
		}
	}

	assertPct("pioneer", 219.5/10000*100) // 2.195%
	assertPct("tokenrouter", 100-54.08)   // 45.92%
	assertPct("codex", 50.0)              // min(50,90)
	assertPct("agy", 0.0)                 // worst(99,0)
	assertPct("cursor", 100-68.71)        // 31.29%
	assertPct("rpm", 1.0/1000*100)        // 0.1%
	assertPctAbsent("fireworks")          // status-only, skipped
	assertPctAbsent("claude-a")           // status UNKNOWN, skipped

	// Verify RemainingForProvider for providers with aliases.
	assertRemaining := func(prov string, want float64) {
		t.Helper()
		got := st.RemainingForProvider(prov)
		if !within(got, want, 0.01) {
			t.Fatalf("RemainingForProvider(%q) = %.4f, want %.4f", prov, got, want)
		}
	}

	assertRemaining("pioneer", 219.5/10000*100)
	assertRemaining("tokenrouter", 100-54.08)
	assertRemaining("chatgpt_plus", 50.0)
	assertRemaining("anthropic_direct", 0) // claude-a skipped
	assertRemaining("fireworks", 0)        // fireworks skipped

	// Providers with no alias fail closed.
	assertRemaining("copilot", 0)
	assertRemaining("cursor", 0)
}

func within(got, want, eps float64) bool {
	d := got - want
	if d < 0 {
		d = -d
	}
	return d <= eps
}
