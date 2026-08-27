// Command mm-registry manages the mintmux subscription registry — the single
// source of truth for which model providers are available, their auth method,
// rate limits, and which tiers (plan/implement/review/fix) each can serve.
//
// The registry lives at ~/.config/mm/subscriptions.json and is consumed by
// mm-route (Phase 2). All mutating writes are atomic (temp file in the same
// directory + os.Rename) with 0600 perms because the file references key env
// var names.
//
// Subcommands:
//
//	mm-registry list                                          human-readable table
//	mm-registry list --json                                   parsed registry as JSON
//	mm-registry add --provider=NAME --type=api_key|oauth \
//	                [--tiers=plan,implement] [--key-env=ENV] \
//	                [--harness=opencode,omp] [--rpm=N]         append/update a provider
//	mm-registry remove --provider=NAME                        delete a provider
//	mm-registry detect                                        report inferable providers
//	mm-registry doctor [--json]                               report routing prerequisites without secrets
//
// Exit codes: 0 = OK, 1 = runtime/IO error, 2 = usage error.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Registry is the top-level shape of subscriptions.json.
type Registry struct {
	Providers map[string]*Provider `json:"providers"`
}

// Provider describes a single model provider. JSON field names here are the
// contract mm-route depends on; do not rename without updating Phase 2.
type Provider struct {
	// Type is "api_key" or "oauth".
	Type string `json:"type"`
	// KeyEnv is the env var holding the API key (api_key providers only).
	KeyEnv string `json:"key_env,omitempty"`
	// Harness lists the harness(es) that own the OAuth session (oauth
	// providers only). Accepts a JSON string or array on disk; always a
	// slice in memory.
	Harness StringOrSlice `json:"harness,omitempty"`
	// AvailableModels maps model id -> arbitrary metadata (cost, context
	// window, etc). Kept as raw JSON so the registry tool stays agnostic to
	// the model-metadata schema that mm-route owns.
	AvailableModels map[string]json.RawMessage `json:"available_models,omitempty"`
	// QuotaSource names the quota provider (e.g. "quota-core").
	QuotaSource string `json:"quota_source,omitempty"`
	// RateLimit holds whichever rate-limit knob applies. Free-form because
	// providers express limits over different windows (per minute / hour /
	// 3 hours).
	RateLimit map[string]int `json:"rate_limit,omitempty"`
	// Tiers lists which routing tiers this provider may serve.
	Tiers []string `json:"tiers,omitempty"`
}

// StringOrSlice marshals to/from either a JSON string or a JSON array of
// strings, normalising to a slice in memory. The DESIGN.md schema uses both
// forms for "harness" (chatgpt_plus: "opencode", copilot: ["opencode","omp"]).
type StringOrSlice []string

func (s *StringOrSlice) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*s = nil
		return nil
	}
	if b[0] == '[' {
		var arr []string
		if err := json.Unmarshal(b, &arr); err != nil {
			return err
		}
		*s = arr
		return nil
	}
	var single string
	if err := json.Unmarshal(b, &single); err != nil {
		return err
	}
	*s = []string{single}
	return nil
}

func (s StringOrSlice) MarshalJSON() ([]byte, error) {
	switch len(s) {
	case 0:
		return []byte("null"), nil
	case 1:
		return json.Marshal(s[0])
	default:
		return json.Marshal([]string(s))
	}
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	switch sub {
	case "list":
		runList(args)
	case "add":
		runAdd(args)
	case "remove":
		runRemove(args)
	case "detect":
		runDetect(args)
	case "doctor":
		runDoctor(args)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintln(os.Stderr, "unknown subcommand:", sub)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: mm-registry <subcommand> [args]")
	fmt.Fprintln(os.Stderr, "subcommands: list, add, remove, detect, doctor")
}

// --- path handling -------------------------------------------------------

// registryPath returns ~/.config/mm/subscriptions.json, expanding $HOME.
func registryPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home dir: %w", err)
	}
	return filepath.Join(home, ".config", "mm", "subscriptions.json"), nil
}

// --- load / save ---------------------------------------------------------

// loadRegistry reads and validates the registry. A missing file yields an
// empty registry (not an error) so `add` can bootstrap from nothing.
func loadRegistry(path string) (*Registry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Registry{Providers: map[string]*Provider{}}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var reg Registry
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&reg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if reg.Providers == nil {
		reg.Providers = map[string]*Provider{}
	}
	if err := reg.validate(); err != nil {
		return nil, fmt.Errorf("invalid registry %s: %w", path, err)
	}
	return &reg, nil
}

// validate enforces the minimal invariants mm-route relies on.
func (r *Registry) validate() error {
	for name, p := range r.Providers {
		if p == nil {
			return fmt.Errorf("provider %q is null", name)
		}
		switch p.Type {
		case "api_key":
			if p.KeyEnv == "" {
				return fmt.Errorf("provider %q is api_key but has no key_env", name)
			}
			if !validEnvName(p.KeyEnv) {
				return fmt.Errorf("provider %q has invalid key_env %q", name, p.KeyEnv)
			}
		case "oauth":
			if len(p.Harness) == 0 {
				return fmt.Errorf("provider %q is oauth but has no harness", name)
			}
		default:
			return fmt.Errorf("provider %q has invalid type %q (want api_key|oauth)", name, p.Type)
		}
	}
	return nil
}

// validEnvName accepts the portable shell variable-name subset used by
// --format=env. Registry data is local input, but invalid names must be
// rejected before they can reach a shell-rendering boundary.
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

// saveRegistry writes the registry atomically: marshal -> temp file in the
// target dir -> fsync -> os.Rename over the target. 0600 perms throughout.
func saveRegistry(path string, reg *Registry) error {
	if err := reg.validate(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	out, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal registry: %w", err)
	}
	out = append(out, '\n')

	tmp, err := os.CreateTemp(dir, ".subscriptions-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpName := tmp.Name()
	// Best-effort cleanup if we bail before the rename.
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp: %w", err)
	}
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, path, err)
	}
	return nil
}

// --- locking -------------------------------------------------------------

// lockRegistry acquires an O_CREATE|O_EXCL lockfile containing the PID.
// If the lock exists, it checks whether the holder is alive (stealing if
// dead) and waits for up to 5 s before giving up.
func lockRegistry(lockPath string) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return nil
		}
		if !os.IsExist(err) {
			return fmt.Errorf("create lockfile %s: %w", lockPath, err)
		}
		b, readErr := os.ReadFile(lockPath)
		if readErr == nil {
			pidStr := strings.TrimSpace(string(b))
			if pid, convErr := strconv.Atoi(pidStr); convErr == nil {
				if !pidAlive(pid) {
					os.Remove(lockPath)
					continue
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for lockfile %s", lockPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func pidAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func unlockRegistry(lockPath string) {
	os.Remove(lockPath)
}

// --- subcommands ---------------------------------------------------------

func runList(args []string) {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit the parsed registry as JSON")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	path, err := registryPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	reg, err := loadRegistry(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	if *asJSON {
		out, err := json.MarshalIndent(reg, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Println(string(out))
		return
	}

	printTable(os.Stdout, reg)
}

// printTable renders a human-readable provider table to w.
func printTable(w *os.File, reg *Registry) {
	names := make([]string, 0, len(reg.Providers))
	for n := range reg.Providers {
		names = append(names, n)
	}
	sort.Strings(names)

	if len(names) == 0 {
		fmt.Fprintln(w, "(no providers registered)")
		return
	}

	fmt.Fprintf(w, "%-18s %-8s %-28s %-22s %s\n", "PROVIDER", "TYPE", "TIERS", "RATE_LIMIT", "AUTH")
	fmt.Fprintf(w, "%-18s %-8s %-28s %-22s %s\n", strings.Repeat("-", 18), strings.Repeat("-", 8), strings.Repeat("-", 28), strings.Repeat("-", 22), strings.Repeat("-", 12))
	for _, n := range names {
		p := reg.Providers[n]
		auth := p.KeyEnv
		if p.Type == "oauth" {
			auth = strings.Join(p.Harness, "+")
		}
		fmt.Fprintf(w, "%-18s %-8s %-28s %-22s %s\n",
			n, p.Type, strings.Join(p.Tiers, ","), fmtRateLimit(p.RateLimit), auth)
	}
}

func fmtRateLimit(rl map[string]int) string {
	if len(rl) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(rl))
	for k := range rl {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, rl[k]))
	}
	return strings.Join(parts, ",")
}

func runAdd(args []string) {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider name (required)")
	ptype := fs.String("type", "", "api_key|oauth (required)")
	tiers := fs.String("tiers", "", "comma-separated tiers (e.g. plan,implement)")
	keyEnv := fs.String("key-env", "", "env var for api_key providers")
	harness := fs.String("harness", "", "comma-separated harness names for oauth providers")
	rpm := fs.Int("rpm", 0, "requests_per_minute rate limit (0 = unset)")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if *provider == "" || *ptype == "" {
		fmt.Fprintln(os.Stderr, "usage: add --provider=NAME --type=api_key|oauth [--tiers=...] [--key-env=ENV] [--harness=...] [--rpm=N]")
		os.Exit(2)
	}
	if *ptype != "api_key" && *ptype != "oauth" {
		fmt.Fprintln(os.Stderr, "error: --type must be api_key or oauth")
		os.Exit(2)
	}

	path, err := registryPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	lockPath := path + ".lock"
	if err := lockRegistry(lockPath); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	defer unlockRegistry(lockPath)
	reg, err := loadRegistry(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	// Preserve fields (models, quota_source) from an existing entry on update.
	p := reg.Providers[*provider]
	if p == nil {
		p = &Provider{}
	}
	p.Type = *ptype
	if *tiers != "" {
		p.Tiers = splitCSV(*tiers)
	}
	switch *ptype {
	case "api_key":
		if *keyEnv != "" {
			p.KeyEnv = *keyEnv
		}
		if p.KeyEnv == "" {
			// Auto-generated names are a best-effort heuristic.
			// Providers with underscores should use --key-env explicitly.
			if strings.Contains(*provider, "_") {
				fmt.Fprintf(os.Stderr, "warning: auto-generated key_env may be incorrect for underscored names; use --key-env to specify explicitly\n")
			}
			p.KeyEnv = strings.ToUpper(*provider) + "_API_KEY"
		}
		p.Harness = nil
	case "oauth":
		if *harness != "" {
			p.Harness = splitCSV(*harness)
		}
		if len(p.Harness) == 0 {
			fmt.Fprintln(os.Stderr, "error: oauth provider needs --harness=...")
			os.Exit(2)
		}
		p.KeyEnv = ""
	}
	if *rpm > 0 {
		if p.RateLimit == nil {
			p.RateLimit = map[string]int{}
		}
		p.RateLimit["requests_per_minute"] = *rpm
	}

	reg.Providers[*provider] = p
	if err := saveRegistry(path, reg); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Printf("added/updated provider %q\n", *provider)
}

func runRemove(args []string) {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider name (required)")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if *provider == "" {
		fmt.Fprintln(os.Stderr, "usage: remove --provider=NAME")
		os.Exit(2)
	}

	path, err := registryPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	lockPath := path + ".lock"
	if err := lockRegistry(lockPath); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	defer unlockRegistry(lockPath)
	reg, err := loadRegistry(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if _, ok := reg.Providers[*provider]; !ok {
		fmt.Fprintf(os.Stderr, "error: provider %q not found\n", *provider)
		os.Exit(1)
	}
	delete(reg.Providers, *provider)
	if err := saveRegistry(path, reg); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Printf("removed provider %q\n", *provider)
}

// detection describes one inferred provider from an installed harness.
type detection struct {
	Provider string `json:"provider"`
	Source   string `json:"source"`
	Reason   string `json:"reason"`
}

// doctorProvider reports routing prerequisites without reading or emitting
// secret values. Authenticated session inference is deliberately separate from
// registry configuration: a configured provider is not automatically usable.
type doctorProvider struct {
	Provider          string   `json:"provider"`
	Type              string   `json:"type"`
	Ready             bool     `json:"ready"`
	Models            int      `json:"models"`
	Tiers             []string `json:"tiers,omitempty"`
	AuthInferred      bool     `json:"auth_inferred"`
	CredentialPresent bool     `json:"credential_present,omitempty"`
	Issues            []string `json:"issues,omitempty"`
}

type doctorReport struct {
	RegistryPath     string            `json:"registry_path"`
	RegistryState    string            `json:"registry_state"`
	RegistryError    string            `json:"registry_error,omitempty"`
	Detections       []detection       `json:"detections,omitempty"`
	ConfiguredModels []configuredModel `json:"configured_models,omitempty"`
	Providers        []doctorProvider  `json:"providers,omitempty"`
	Issues           []string          `json:"issues,omitempty"`
	NextSteps        []string          `json:"next_steps,omitempty"`
}

type configuredModel struct {
	Model  string `json:"model"`
	Source string `json:"source"`
}

func runDoctor(args []string) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit the prerequisite report as JSON")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	path := filepath.Join(home, ".config", "mm", "subscriptions.json")
	report := inspectRegistry(home, path)

	if *asJSON {
		out, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Println(string(out))
	} else {
		printDoctor(report)
	}
	if len(report.Issues) > 0 {
		os.Exit(1)
	}
}

func inspectRegistry(home, path string) doctorReport {
	report := doctorReport{
		RegistryPath:     path,
		RegistryState:    "missing",
		Detections:       detect(home),
		ConfiguredModels: configuredModelRefs(home),
	}
	if _, err := os.Stat(path); err == nil {
		report.RegistryState = "valid"
	} else if !os.IsNotExist(err) {
		report.RegistryState = "unreadable"
		report.RegistryError = err.Error()
		report.Issues = append(report.Issues, "registry cannot be inspected")
	}

	reg, err := loadRegistry(path)
	if err != nil {
		report.RegistryState = "invalid"
		report.RegistryError = err.Error()
		report.Issues = append(report.Issues, "registry is invalid")
	} else if report.RegistryState == "missing" {
		report.Issues = append(report.Issues, "registry is missing")
	}

	detected := make(map[string]bool, len(report.Detections))
	for _, d := range report.Detections {
		detected[d.Provider] = true
	}
	if err == nil {
		names := make([]string, 0, len(reg.Providers))
		for name := range reg.Providers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			p := reg.Providers[name]
			entry := doctorProvider{
				Provider:     name,
				Type:         p.Type,
				Models:       len(p.AvailableModels),
				Tiers:        append([]string(nil), p.Tiers...),
				AuthInferred: detected[name],
			}
			if len(p.AvailableModels) == 0 {
				entry.Issues = append(entry.Issues, "no model metadata registered")
			}
			if len(p.Tiers) == 0 {
				entry.Issues = append(entry.Issues, "no routing tiers registered")
			}
			switch p.Type {
			case "api_key":
				value, ok := os.LookupEnv(p.KeyEnv)
				entry.CredentialPresent = ok && strings.TrimSpace(value) != ""
				if !entry.CredentialPresent {
					entry.Issues = append(entry.Issues, "referenced credential is not present in this process")
				}
			case "oauth":
				if !entry.AuthInferred {
					entry.Issues = append(entry.Issues, "no local OAuth session was inferred")
				}
			}
			entry.Ready = len(entry.Issues) == 0
			if !entry.Ready {
				report.Issues = append(report.Issues, fmt.Sprintf("provider %q is not ready", name))
			}
			report.Providers = append(report.Providers, entry)
		}
	}

	if len(report.Detections) > 0 && len(report.Providers) == 0 {
		report.NextSteps = append(report.NextSteps, "review detected sessions and register only exact, verified model metadata with mm-registry add")
	}
	if len(report.ConfiguredModels) > 0 {
		report.NextSteps = append(report.NextSteps, "cross-check configured model references against live provider entitlements and quota before registering them")
	}
	if report.RegistryState == "missing" {
		report.NextSteps = append(report.NextSteps, "create the registry only after the provider session, model IDs, tiers, and quota source are verified")
	}
	if len(report.Issues) > 0 {
		report.NextSteps = append(report.NextSteps, "refresh the approved secret/quota boundaries before routing; this report never reads secret values")
	}
	return report
}

// configuredModelRefs reads only model identifiers from known OpenCode config
// files. These are hints about local configuration, not proof of entitlement,
// quota, or authentication, and are never written into the registry here.
func configuredModelRefs(home string) []configuredModel {
	paths := []string{filepath.Join(home, ".config", "opencode", "opencode.json")}
	profilesDir := filepath.Join(home, ".config", "opencode", "profiles")
	if entries, err := os.ReadDir(profilesDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".json" {
				paths = append(paths, filepath.Join(profilesDir, entry.Name()))
			}
		}
	}
	sort.Strings(paths)
	refs := make(map[string]string)
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var root any
		if err := json.Unmarshal(b, &root); err != nil {
			continue
		}
		collectModelRefs(root, "", path, refs)
	}
	models := make([]configuredModel, 0, len(refs))
	for model, source := range refs {
		models = append(models, configuredModel{Model: model, Source: source})
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Model == models[j].Model {
			return models[i].Source < models[j].Source
		}
		return models[i].Model < models[j].Model
	})
	return models
}

func collectModelRefs(value any, key, source string, refs map[string]string) {
	switch node := value.(type) {
	case map[string]any:
		if key == "models" {
			for model := range node {
				if model != "" {
					refs[model] = source
				}
			}
		}
		for childKey, child := range node {
			if childKey == "model" || childKey == "small_model" {
				if model, ok := child.(string); ok && model != "" {
					refs[model] = source
				}
			}
			collectModelRefs(child, childKey, source, refs)
		}
	case []any:
		for _, child := range node {
			collectModelRefs(child, key, source, refs)
		}
	}
}

func printDoctor(report doctorReport) {
	fmt.Println("provider registry doctor")
	fmt.Printf("registry: %s (%s)\n", report.RegistryState, report.RegistryPath)
	if report.RegistryError != "" {
		fmt.Printf("registry error: %s\n", report.RegistryError)
	}
	if len(report.Detections) > 0 {
		fmt.Println("inferred sessions:")
		for _, d := range report.Detections {
			fmt.Printf("  %-18s %s\n", d.Provider, d.Reason)
		}
	}
	if len(report.ConfiguredModels) > 0 {
		fmt.Println("configured model references (not entitlement proof):")
		for _, model := range report.ConfiguredModels {
			fmt.Printf("  %-42s %s\n", model.Model, model.Source)
		}
	}
	if len(report.Providers) > 0 {
		fmt.Println("configured providers:")
		for _, p := range report.Providers {
			state := "not ready"
			if p.Ready {
				state = "ready"
			}
			fmt.Printf("  %-18s %-8s %-10s models=%d tiers=%d\n", p.Provider, p.Type, state, p.Models, len(p.Tiers))
			for _, issue := range p.Issues {
				fmt.Printf("    - %s\n", issue)
			}
		}
	}
	for _, issue := range report.Issues {
		fmt.Printf("issue: %s\n", issue)
	}
	for _, next := range report.NextSteps {
		fmt.Printf("next: %s\n", next)
	}
}

func runDetect(args []string) {
	fs := flag.NewFlagSet("detect", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit detections as JSON")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	dets := detect(home)

	if *asJSON {
		out, err := json.MarshalIndent(dets, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Println(string(out))
		return
	}

	if len(dets) == 0 {
		fmt.Println("no harness auth files found; nothing to infer")
		return
	}
	fmt.Println("inferred providers (not written; run `add` to persist):")
	for _, d := range dets {
		fmt.Printf("  %-14s from %-44s (%s)\n", d.Provider, d.Source, d.Reason)
	}
}

// detect inspects known harness auth locations under home and reports which
// providers could be inferred. It is pure (no mutation) and absence-tolerant.
func detect(home string) []detection {
	var out []detection

	opencodeAuth := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	if fileExists(opencodeAuth) {
		if authSectionDetected(opencodeAuth, "openai") {
			out = append(out, detection{
				Provider: "chatgpt_plus",
				Source:   opencodeAuth,
				Reason:   "opencode auth.json contains an openai session",
			})
		}
		if authSectionDetected(opencodeAuth, "copilot") {
			out = append(out, detection{
				Provider: "copilot",
				Source:   opencodeAuth,
				Reason:   "opencode auth.json contains copilot session",
			})
		}
	}

	claudeOAuth := filepath.Join(home, ".claude", "oauth")
	if dirExists(claudeOAuth) {
		out = append(out, detection{
			Provider: "anthropic_direct",
			Source:   claudeOAuth,
			Reason:   "claude-code oauth dir present",
		})
	}

	return out
}

// authSectionDetected returns true only when the auth file parses and contains
// the requested provider section. File presence alone is not evidence of a
// provider session.
func authSectionDetected(path, provider string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return false
	}
	_, ok := m[provider]
	return ok
}

// --- small helpers -------------------------------------------------------

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
