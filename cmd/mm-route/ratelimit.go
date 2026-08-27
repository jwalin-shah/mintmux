package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// RateLimitState is the shared per-provider request log persisted to
// /tmp/mm/rate-limits.json. Multiple harnesses may run mm-route concurrently,
// so every read-modify-write is serialised with an advisory flock on the file
// (DESIGN §9.3: "CLI + flock'd state file"). Each entry records request
// timestamps and recent 429 events; old entries are pruned on every write.
type RateLimitState struct {
	Providers map[string]*ProviderRate `json:"providers"`
}

// ProviderRate tracks a provider's recent requests and 429s as unix-nano
// timestamps.
type ProviderRate struct {
	Requests  []int64 `json:"requests"`   // request start timestamps (unix nano)
	Errors429 []int64 `json:"errors_429"` // recent 429 timestamps (unix nano)
}

// rateLimitFile owns an flock'd handle to the shared state file.
type rateLimitFile struct {
	f    *os.File
	path string
}

// pruneHorizon bounds how long we retain request/429 timestamps; anything older
// than the longest rate-limit window we care about (3h) plus headroom is noise.
const pruneHorizon = 4 * time.Hour

// recent429Window is the lookout window for "recently rate-limited" (DESIGN §3
// step 4: recent 429s in last 60s).
const recent429Window = 60 * time.Second

// openRateLimitFile opens (creating if needed) the shared state file and takes
// an exclusive advisory lock. The caller MUST call close().
func openRateLimitFile(path string) (*rateLimitFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	// Exclusive advisory lock; blocks until other holders release.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return &rateLimitFile{f: f, path: path}, nil
}

func (r *rateLimitFile) close() {
	if r.f == nil {
		return
	}
	syscall.Flock(int(r.f.Fd()), syscall.LOCK_UN)
	r.f.Close()
	r.f = nil
}

// read parses the current state (empty state if the file is empty/corrupt).
func (r *rateLimitFile) read() RateLimitState {
	st := RateLimitState{Providers: map[string]*ProviderRate{}}
	if _, err := r.f.Seek(0, 0); err != nil {
		return st
	}
	fi, err := r.f.Stat()
	if err != nil || fi.Size() == 0 {
		return st
	}
	b := make([]byte, fi.Size())
	if _, err := r.f.ReadAt(b, 0); err != nil {
		return st
	}
	var parsed RateLimitState
	if err := json.Unmarshal(b, &parsed); err != nil || parsed.Providers == nil {
		return st
	}
	return parsed
}

// write truncates and persists the state. Old timestamps are pruned first.
func (r *rateLimitFile) write(st RateLimitState, now time.Time) error {
	pruneState(&st, now)
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := r.f.Truncate(0); err != nil {
		return err
	}
	if _, err := r.f.Seek(0, 0); err != nil {
		return err
	}
	if _, err = r.f.Write(b); err != nil {
		return err
	}
	return r.f.Sync()
}

// pruneState drops request/429 timestamps older than pruneHorizon.
func pruneState(st *RateLimitState, now time.Time) {
	cutoff := now.Add(-pruneHorizon).UnixNano()
	for _, pr := range st.Providers {
		pr.Requests = pruneBefore(pr.Requests, cutoff)
		pr.Errors429 = pruneBefore(pr.Errors429, cutoff)
	}
}

func pruneBefore(ts []int64, cutoff int64) []int64 {
	out := ts[:0]
	for _, t := range ts {
		if t >= cutoff {
			out = append(out, t)
		}
	}
	return out
}

// recentlyRateLimited reports whether the provider had a 429 within the last
// recent429Window (DESIGN §3 step 4).
func (st RateLimitState) recentlyRateLimited(provider string, now time.Time) bool {
	pr := st.Providers[provider]
	if pr == nil {
		return false
	}
	cutoff := now.Add(-recent429Window).UnixNano()
	for _, t := range pr.Errors429 {
		if t >= cutoff {
			return true
		}
	}
	return false
}

// requestsInWindow counts requests within the trailing window.
func (st RateLimitState) requestsInWindow(provider string, window time.Duration, now time.Time) int {
	pr := st.Providers[provider]
	if pr == nil {
		return 0
	}
	cutoff := now.Add(-window).UnixNano()
	n := 0
	for _, t := range pr.Requests {
		if t >= cutoff {
			n++
		}
	}
	return n
}

// recordRequest appends a request timestamp for the provider. Used by harnesses
// (and tests) to advance the shared counter under lock.
func (r *rateLimitFile) recordRequest(provider string, now time.Time) error {
	st := r.read()
	if st.Providers == nil {
		st.Providers = map[string]*ProviderRate{}
	}
	pr := st.Providers[provider]
	if pr == nil {
		pr = &ProviderRate{}
		st.Providers[provider] = pr
	}
	pr.Requests = append(pr.Requests, now.UnixNano())
	return r.write(st, now)
}
