package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// sampleRegistry mirrors the DESIGN.md §3 schema closely enough to exercise
// the loader, including the string-vs-array "harness" field.
const sampleRegistry = `{
  "providers": {
    "tokenrouter": {
      "type": "api_key",
      "key_env": "TOKENROUTER_API_KEY",
      "available_models": {"deepseek-v4-flash": {"cost_per_mtok_in": 0.14}},
      "quota_source": "quota-core",
      "rate_limit": {"requests_per_minute": 30},
      "tiers": ["plan", "implement", "review", "fix"]
    },
    "chatgpt_plus": {
      "type": "oauth",
      "harness": "opencode",
      "available_models": {"gpt-5-codex": {}},
      "rate_limit": {"requests_per_3_hours": 50},
      "tiers": ["implement", "fix"]
    },
    "copilot": {
      "type": "oauth",
      "harness": ["opencode", "omp"],
      "rate_limit": {"requests_per_hour": 50},
      "tiers": ["implement", "fix"]
    }
  }
}`

// writeSample drops sampleRegistry at the canonical path under a temp HOME and
// returns the registry path. It sets HOME so registryPath() resolves there.
func writeSample(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	path, err := registryPath()
	if err != nil {
		t.Fatalf("registryPath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(sampleRegistry), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	return path
}

func TestLoadParsesSchema(t *testing.T) {
	path := writeSample(t)
	reg, err := loadRegistry(path)
	if err != nil {
		t.Fatalf("loadRegistry: %v", err)
	}
	if len(reg.Providers) != 3 {
		t.Fatalf("want 3 providers, got %d", len(reg.Providers))
	}

	tr := reg.Providers["tokenrouter"]
	if tr.Type != "api_key" || tr.KeyEnv != "TOKENROUTER_API_KEY" {
		t.Errorf("tokenrouter parsed wrong: %+v", tr)
	}
	if tr.RateLimit["requests_per_minute"] != 30 {
		t.Errorf("tokenrouter rate_limit wrong: %v", tr.RateLimit)
	}
	if len(tr.Tiers) != 4 {
		t.Errorf("tokenrouter tiers wrong: %v", tr.Tiers)
	}

	// harness as a bare string normalises to a one-element slice.
	cg := reg.Providers["chatgpt_plus"]
	if len(cg.Harness) != 1 || cg.Harness[0] != "opencode" {
		t.Errorf("chatgpt_plus harness (string form) wrong: %v", cg.Harness)
	}

	// harness as an array stays a slice.
	cp := reg.Providers["copilot"]
	if len(cp.Harness) != 2 || cp.Harness[0] != "opencode" || cp.Harness[1] != "omp" {
		t.Errorf("copilot harness (array form) wrong: %v", cp.Harness)
	}
}

func TestLoadMissingFileIsEmpty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path, _ := registryPath()
	reg, err := loadRegistry(path)
	if err != nil {
		t.Fatalf("loadRegistry on missing file: %v", err)
	}
	if len(reg.Providers) != 0 {
		t.Fatalf("want empty registry, got %d providers", len(reg.Providers))
	}
}

func TestLoadRejectsMalformed(t *testing.T) {
	cases := map[string]string{
		"invalid json":        `{ not json `,
		"oauth no harness":    `{"providers":{"x":{"type":"oauth"}}}`,
		"api_key no env":      `{"providers":{"x":{"type":"api_key"}}}`,
		"api_key invalid env": `{"providers":{"x":{"type":"api_key","key_env":"BAD;echo"}}}`,
		"bad type":            `{"providers":{"x":{"type":"banana","key_env":"K"}}}`,
		"unknown field":       `{"providers":{"x":{"type":"api_key","key_env":"K","bogus":1}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			path, _ := registryPath()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadRegistry(path); err == nil {
				t.Fatalf("expected error for %q, got nil", name)
			}
		})
	}
}

func TestAddProviderPersists(t *testing.T) {
	path := writeSample(t)
	reg, err := loadRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	reg.Providers["fireworks"] = &Provider{
		Type:   "api_key",
		KeyEnv: "FIREWORKS_API_KEY",
		Tiers:  []string{"implement", "fix"},
	}
	if err := saveRegistry(path, reg); err != nil {
		t.Fatalf("saveRegistry: %v", err)
	}

	// Reload from disk to prove it persisted.
	got, err := loadRegistry(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	fw := got.Providers["fireworks"]
	if fw == nil {
		t.Fatal("fireworks not persisted")
	}
	if fw.KeyEnv != "FIREWORKS_API_KEY" || len(fw.Tiers) != 2 {
		t.Errorf("fireworks persisted wrong: %+v", fw)
	}
	// File must be 0600.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("want 0600 perms, got %o", perm)
	}
}

func TestRemoveProvider(t *testing.T) {
	path := writeSample(t)
	reg, _ := loadRegistry(path)
	delete(reg.Providers, "copilot")
	if err := saveRegistry(path, reg); err != nil {
		t.Fatalf("saveRegistry: %v", err)
	}
	got, _ := loadRegistry(path)
	if _, ok := got.Providers["copilot"]; ok {
		t.Error("copilot still present after remove")
	}
	if len(got.Providers) != 2 {
		t.Errorf("want 2 providers after remove, got %d", len(got.Providers))
	}
}

// TestAtomicWriteNoCorruption hammers saveRegistry concurrently. os.Rename is
// atomic, so every concurrent reader must observe a fully-valid file — never a
// torn/partial write.
func TestAtomicWriteNoCorruption(t *testing.T) {
	path := writeSample(t)
	base, _ := loadRegistry(path)

	var wg sync.WaitGroup
	errCh := make(chan error, 200)

	// Writers: repeatedly persist mutated copies.
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				reg := &Registry{Providers: map[string]*Provider{}}
				for k, v := range base.Providers {
					cp := *v
					reg.Providers[k] = &cp
				}
				reg.Providers["churn"] = &Provider{
					Type:   "api_key",
					KeyEnv: "CHURN_KEY",
					Tiers:  []string{"fix"},
				}
				if err := saveRegistry(path, reg); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}

	// Readers: must never see a malformed file.
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				if _, err := loadRegistry(path); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent access produced error: %v", err)
	}

	// Final state must still be valid and contain the original providers.
	final, err := loadRegistry(path)
	if err != nil {
		t.Fatalf("final load: %v", err)
	}
	if _, ok := final.Providers["tokenrouter"]; !ok {
		t.Error("tokenrouter lost after concurrent writes")
	}

	// No leftover temp files in the dir.
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}

func TestDetectAbsent(t *testing.T) {
	home := t.TempDir() // empty: no auth files present
	dets := detect(home)
	if len(dets) != 0 {
		t.Fatalf("want no detections in empty home, got %v", dets)
	}
}

func TestDetectOpencodePresent(t *testing.T) {
	home := t.TempDir()
	authPath := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte(`{"openai":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	dets := detect(home)
	if len(dets) == 0 {
		t.Fatal("expected detections when opencode auth.json present")
	}
	found := false
	for _, d := range dets {
		if d.Provider == "chatgpt_plus" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected chatgpt_plus detection, got %v", dets)
	}
	for _, d := range dets {
		if d.Provider == "copilot" {
			t.Fatal("copilot was inferred without a copilot auth section")
		}
	}
}

func TestDetectDoesNotInferProviderFromEmptyAuthFile(t *testing.T) {
	home := t.TempDir()
	authPath := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if dets := detect(home); len(dets) != 0 {
		t.Fatalf("empty auth file produced unverified detections: %v", dets)
	}
}

func TestDetectClaudePresent(t *testing.T) {
	home := t.TempDir()
	oauthDir := filepath.Join(home, ".claude", "oauth")
	if err := os.MkdirAll(oauthDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dets := detect(home)
	found := false
	for _, d := range dets {
		if d.Provider == "anthropic_direct" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected anthropic_direct detection, got %v", dets)
	}
}

func TestInspectRegistryMissingReportsDetectionsWithoutSecrets(t *testing.T) {
	home := t.TempDir()
	authPath := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte(`{"openai":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	report := inspectRegistry(home, filepath.Join(home, ".config", "mm", "subscriptions.json"))
	if report.RegistryState != "missing" {
		t.Fatalf("registry state = %q, want missing", report.RegistryState)
	}
	if len(report.Detections) == 0 {
		t.Fatal("expected inferred session detection")
	}
	if len(report.NextSteps) == 0 {
		t.Fatal("expected actionable next steps")
	}
	for _, step := range report.NextSteps {
		if containsSecret(step) {
			t.Fatalf("next step contains secret-like output: %q", step)
		}
	}
}

func TestInspectRegistryProviderReadinessDoesNotExposeCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TEST_PROVIDER_KEY", "must-not-appear")
	path := filepath.Join(home, ".config", "mm", "subscriptions.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"providers":{"test":{"type":"api_key","key_env":"TEST_PROVIDER_KEY","available_models":{"model":{}},"tiers":["plan"]}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	report := inspectRegistry(home, path)
	if len(report.Providers) != 1 || !report.Providers[0].CredentialPresent {
		t.Fatalf("credential presence not reported safely: %+v", report.Providers)
	}
	out, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "must-not-appear") {
		t.Fatal("doctor report exposed credential value")
	}
}

func TestInspectRegistryBlankCredentialIsNotReady(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TEST_PROVIDER_KEY", "   ")
	path := filepath.Join(home, ".config", "mm", "subscriptions.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"providers":{"test":{"type":"api_key","key_env":"TEST_PROVIDER_KEY","available_models":{"model":{}},"tiers":["plan"]}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	report := inspectRegistry(home, path)
	if len(report.Providers) != 1 {
		t.Fatalf("got providers = %+v, want one", report.Providers)
	}
	provider := report.Providers[0]
	if provider.CredentialPresent || provider.Ready {
		t.Fatalf("blank credential was treated as ready: %+v", provider)
	}
}

func TestConfiguredModelRefsAreHintsOnly(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, ".config", "opencode")
	profilesDir := filepath.Join(configDir, "profiles")
	if err := os.MkdirAll(profilesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "opencode.json"), []byte(`{"provider":{"tokenrouter":{"models":{"qwen/qwen3.5-9b":{},"z-ai/glm-5.2":{}}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profilesDir, "oo.json"), []byte(`{"model":"openai/gpt-5.5"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	refs := configuredModelRefs(home)
	if len(refs) != 3 {
		t.Fatalf("got %d model refs, want 3: %+v", len(refs), refs)
	}
	for _, want := range []string{"openai/gpt-5.5", "qwen/qwen3.5-9b", "z-ai/glm-5.2"} {
		found := false
		for _, ref := range refs {
			if ref.Model == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing model hint %q in %+v", want, refs)
		}
	}
}

func containsSecret(s string) bool {
	return strings.Contains(s, "must-not-appear") || strings.Contains(s, "TEST_PROVIDER_KEY=")
}

// TestStringOrSliceRoundTrip proves the harness field survives marshal+unmarshal.
func TestStringOrSliceRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		in   StringOrSlice
		want string
	}{
		{"empty", nil, "null"},
		{"single", StringOrSlice{"opencode"}, `"opencode"`},
		{"multi", StringOrSlice{"opencode", "omp"}, `["opencode","omp"]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, err := json.Marshal(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != c.want {
				t.Errorf("marshal: want %s got %s", c.want, b)
			}
			var back StringOrSlice
			if err := json.Unmarshal(b, &back); err != nil {
				t.Fatal(err)
			}
			if len(back) != len(c.in) {
				t.Errorf("roundtrip len: want %d got %d", len(c.in), len(back))
			}
		})
	}
}
