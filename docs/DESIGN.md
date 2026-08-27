# Mintmux + Firstmate: Integrated Design

**2026-06-26** | Version: v2-post-review | Status: decisions resolved, ready to implement

---

## 0. Research Foundation

This design is backed by evidence, not speculation. Key findings:

### Edit formats
| Source | Finding |
|---|---|
| Can Bölük / omp (2026-02) | Edit format is the #1 lever on success rate. Grok Code Fast 1: 6.7% → 68.3% from patch → hashline. |
| CODESTRUCT / Amazon (ACL 2026-04) | AST-anchored edits: +1.2-5.0% Pass@1, −12-38% tokens. GPT-5-nano +20.8%. Empty-patch 46.6% → 7.2%. |
| Diff-XYZ / JetBrains (2025-10) | No single format dominates. Search-replace best for large models, small models benefit little. |
| EDIT-Bench (2025-11) | Only 1 of 40 models >60% pass@1 on realistic edits. |
| Aider benchmarks | Whole-file beat structured formats for weak models. Format choice swung GPT-4 Turbo 26% → 59%. |

### Worker + advisor (tiered architecture)
| Source | Finding |
|---|---|
| Fireworks + Harvey (2026-06-03) | GLM-5.1 + Opus advisor: 18/100 vs Opus 14/100, $368 vs $954. |
| Fireworks cookbook (2026-06-24) | +4 to +8pp across 3 benchmarks. Review-only > plan+review (5/6 cells). Self-review flat or worse. |
| UCCI (2026-05) | Calibrated uncertainty routing: 31% cost reduction. |

### Subagent specialization
| Source | Finding |
|---|---|
| Terminus-4B (2026-05) | 4B model fine-tuned for terminal execution matches frontier models. −30% main agent tokens. |
| Aider architect/editor (2024-09) | Even same-model pairs improve by 3-8pp. Role separation alone has value. |

### Our own memory pipeline
| Tool | Purpose | Bake-off result |
|---|---|---|
| llm-tldr | Deterministic tree-sitter structure maps | **90% pass rate**, 2320ms, $0.005 |
| CocoIndex | Incremental code indexing (Rust, local MiniLM embeddings) | 80% pass rate, 3223ms, $0.004 |
| Cognee | LLM-extracted knowledge graphs | 50% pass rate, 5371ms — **rejected** |

**Verdict**: The llm-tldr → CocoIndex pipeline is the code memory backbone. Cognee adds no value.

---

## 1. System Architecture

### Layer stack

```
┌─────────────────────────────────────────────────────────────────┐
│  LAYER 7: Agent Frontends                                        │
│  opencode (wrapped)  |  Claude Code (ca/cb/ctoken/cpion/cnvidia)│
│  Codex CLI  |  Cursor  |  omp (future)                          │
├─────────────────────────────────────────────────────────────────┤
│  LAYER 6: Services (launchd)                                     │
│  contract-enforcer  |  cocoindex  |  fm-live-stream              │
│  secret-cache-refresh  |  transcribe (voice)  |  no-mistakes     │
│  doctor-audit                                                    │
├─────────────────────────────────────────────────────────────────┤
│  LAYER 5: Session Layer — mintmux daemon                         │
│  Unix socket: /tmp/mintmux-<uid>.sock  |  PEERCRED auth         │
│  JSONL wire protocol  |  mm-ctl, mm-send, mm-enforcer            │
│  spawn-agent bridge                                              │
├─────────────────────────────────────────────────────────────────┤
│  LAYER 4: Task Orchestration — firstmate                         │
│  fm-tasks (Go, SQLite TUI)  |  40 fm-*.sh fleet scripts         │
│  prompt-enhance (MLX Qwopus)  |  8-stage lifecycle              │
│  Patterns: routing, contractor, parallelization, reflection      │
├───────────────┬─────────────────────────────────────────────────┤
│  LAYER 3-NEW  │  CROSS-HARNESS TOOLS (to build)                  │
│               │  mm-route  (tier router)                         │
│               │  mm-review (advisor quality gate)                │
│               │  mm-edit   (unified edit surface)                │
├───────────────┴─────────────────────────────────────────────────┤
│  LAYER 3: Agent Infrastructure                                   │
│  ~/.agent-rules/ (GLOBAL.md, TOOL_REGISTRY.md, skills)          │
│  50+ tools in ~/.local/bin/  |  agent-repomap, gh-axi, etc.    │
│  Memory: llm-tldr (structure) → CocoIndex (indexing/search)     │
├─────────────────────────────────────────────────────────────────┤
│  LAYER 2: Secrets & Auth                                         │
│  secret-cache (Tier 1, cached JSON)  |  infisical (Tier 2, live)│
│  macOS Keychain (Tier 3, 14ms)  |  claude-launch (resolver)     │
├─────────────────────────────────────────────────────────────────┤
│  LAYER 1: Build & Deploy                                         │
│  restore-minimal.sh  |  build-tools.sh  |  doctor.sh  |  warm.sh│
│  Go → ~/.local/bin/  |  uv tools  |  fleet symlinks              │
├─────────────────────────────────────────────────────────────────┤
│  LAYER 0: Foundation                                             │
│  PATH: ~/bin > ~/.local/bin > brew > system                     │
│  zsh startup chain  |  dotfile symlinks  |  env vars             │
└─────────────────────────────────────────────────────────────────┘
```

### Data flows

```
secret-cache (Infisical → cached JSON)
    │
    ├─→ injects keys into harness launches
    │       opencode (wrapped), claude-launch (ca/cb/ctoken/cpion), codex
    │
    ├─→ feeds quota-core/route (provider health)
    │       which Claude account has quota? which provider is cheap?
    │
    └─→ feeds mm-route (tier router, to build)
            combines quota + subscription registry + tier config
            → optimal model per role per harness

llm-tldr (tree-sitter structure maps)
    │
    ├─→ consumed by agents directly (fastedit, code understanding)
    │
    └─→ ingested by CocoIndex (incremental indexing pipeline)
            → sqlite-vec searchable codebase
            → consumed by agents via cocoindex-axi

fm-live-stream (transcript ingestion)
    │
    └─→ CocoIndex pipeline
            agent transcripts → chunked → embedded → searchable
```

---

## 2. Unified Edit Tool (`mm-edit`)

### Interface

The agent specifies intent. The tool picks the anchoring strategy.

```
mm-edit --file=<path> [--semantic=<kind,symbol,newName>]
                      [--structured=<pattern,replace>]
                      [--textual=<anchors,targetHash,newContent>]
                      [--raw=<oldString,newString>]
```

The agent only provides ONE of `--semantic`, `--structured`, `--textual`, `--raw`. The tool validates this invariant on receipt (count non-empty groups, error if != 1).

### Strategy resolution (with defenses)

```
function resolve_edit(file, target):
    1. BINARY GUARD: read first 8KB of file.
       If NUL bytes or UTF-8 validation fails → return "binary file, cannot edit"
    
    2. CONFLICT GUARD: check for <<<<<<< markers.
       If present → return "unresolved merge conflicts, resolve manually"
    
    3. LOCK GUARD: acquire per-file advisory lock (flock or lockfile in /tmp/mintmux-locks/).
       If lock unavailable after 5s → return "file locked by another agent"
    
    4. CONTENT SNAPSHOT: read file content. Compute SHA-256 hash.
       Store as `initial_hash` for later stale-detection.
    
    5. STRATEGY SELECTION:
       if SemanticEdit:
           → fastedit (tree-sitter rename/move/inline)
       if StructuredEdit:
           → try tree-sitter pattern match
           → if parse fails → downgrade to TextualEdit
       if TextualEdit:
           → compute hashes for current file content
           → if anchor hashes match → apply replacement
           → if anchor hash mismatch → reject (stale file)
           → if hash computation fails (binary) → already caught by guard
       if RawEdit:
           → exact string match
           → if not found → return "string not found (file changed?)"
    
    6. STALE CHECK (tree-sitter path only):
       After parse but before write, re-hash file bytes.
       If hash != initial_hash → abort (file changed during edit)
    
    7. WRITE: write new content. Release lock.
       Return {status: "applied", lines_changed: N, hash: new_hash}
```

### Hash anchoring (hasline method)

Per-line SHA-256 truncated to 12 hex chars (48 bits). **Collision scope is
intra-file, not codebase-scale**: an anchor only has to be unique among the lines
of the single file currently being read (hundreds, not millions). Birthday bound
at ~1000 lines is ≈2⁻²⁸ — 8 chars (32 bits) would already suffice; 12 is
conservative headroom. The model reads file lines tagged with hashes:

```
11:a3b7f1c2|func hello() {
22:d4e8a912|  return "world";
33:0c1b5f3e|}
```

The model anchors edits to these tags. If the file changed since read, hashes diverge → edit rejected before application. No whitespace matching, no string-not-found errors.

### Strategy degradation table

| Strategy | Wins on | Fails on | Degrades to |
|---|---|---|---|
| Semantic | Cross-file renames, symbol moves | Non-parsed languages, YAML, JSON | Structured |
| Structured | Altering specific function/class bodies | Malformed code, new languages | Textual |
| Textual | Any text file, any language | Stale file (hash mismatch) | Raw (re-read + retry) |
| Raw | Simplicity, universal | Whitespace drift, stale content | Error |

### Error recovery

All guards (binary, conflict, lock, stale) return structured errors the agent can act on:

```json
{"status": "binary", "message": "file contains NUL bytes, cannot edit text"}
{"status": "conflict", "message": "file has unresolved merge conflicts, resolve manually"}
{"status": "locked", "message": "file locked by agent 'crewmate-3' (pid 12345)"}
{"status": "stale", "message": "file changed since read (hash mismatch at line 42)"}
{"status": "not_found", "message": "oldString not found in current file content"}
```

---

## 3. Cross-Harness Tier Router (`mm-route`)

### Architecture

The router sits below every harness. It owns the knowledge of "what models are available right now across all subscriptions."

```
                      ┌──────────────────────────────────┐
                      │           mm-route               │
                      │   (cross-harness tier router)    │
                      │                                  │
                      │  Reads: quota-core/live data     │
                      │  Reads: subscription registry    │
                      │  Reads: per-provider rate limits │
                      │  Outputs: model + key + endpoint │
                      └──────────┬───────────────────────┘
                                 │
              ┌──────────────────┼──────────────────┐
              │                  │                  │
         OpenCode              omp            Claude Code
    (calls mm-route      (calls mm-route    (calls mm-route
     before spawn)        before spawn)      before spawn)
```

### Interface

```
mm-route --role=plan|implement|review|fix
         [--harness=opencode|omp|claude-code]
         [--project=<name>]
         [--avoid=<provider>]
         [--offline]           # use last-known-good cache
         [--format=json|env]   # env format for direct eval

Output (JSON):
{
  "model": "tokenrouter/anthropic/claude-sonnet-4-6",
  "provider": "tokenrouter",
  "endpoint": "https://api.tokenrouter.com/v1",
  "auth_type": "api_key",
  "env": {
    "TOKENROUTER_API_KEY": ""
  },
  "fallback_chain": [
    {"model": "pioneer/claude-opus-4-8", "provider": "pioneer", ...},
    {"model": "tokenrouter/anthropic/claude-sonnet-4-6", ...}
  ],
  "max_tokens": 32768,
  "thinking_budget": 0,
  "cost_estimate": {"min": 0.15, "max": 0.60, "unit": "USD"},
  "rate_limit": {"requests_per_hour": 50, "remaining": 47}
}
```

The `env` values are intentionally redacted in routing output. The selected
API-key variable must already exist in the parent environment; `--format=env`
emits a shell presence assertion and never prints the secret. Credentials are
resolved by the approved secret boundary, not by Mintmux's registry or route
JSON. Offline decisions re-check the current parent environment and scrub
legacy cached values before returning them. Route-cache files are written with
private permissions. A corrupt or schema-invalid existing cache, or any
cache-write failure, is fatal: the router does not report a successful decision
after losing its durable last-known-good state, and it never silently replaces
malformed state.

### Four tiers

| Tier | Role | Candidate models | Budget | Thinking |
|---|---|---|---|---|
| PLAN | Architecture, scouting, design | Pioneer Claude Opus 4.8, TokenRouter Claude Sonnet 4.6, Anthropic direct Claude Opus 4.8 | 1 call | enabled (medium) |
| IMPLEMENT | Writing code, running tests, applying edits | TokenRouter DeepSeek V4 Flash, TokenRouter MiniMax M3, Fireworks GLM-5.2, ChatGPT Plus GPT-5-nano (free), Copilot GPT-5-Codex (free) | 5-20 calls | disabled |
| REVIEW | Auditing git diff before done | Pioneer Claude Opus 4.8, Anthropic direct Claude Opus 4.8, TokenRouter Claude Sonnet 4.6 | 1-2 calls | disabled (skeptic prompt doesn't benefit) |
| FIX | Applying reviewer feedback | Same as IMPLEMENT | 1-3 calls | disabled |

### Router logic

```
1. If --offline: return last-known-good from ~/.cache/mm/route-cache.json,
   under a private advisory lock; revalidate inherited API-key credentials

2. Read subscription registry (~/.config/mm/subscriptions.json)
   → which providers, models, tiers, rate limits

3. Read quota state from quota-core data
   → per-provider remaining credit

4. Filter providers:
   - Must have >5% known quota remaining; unknown quota excludes the provider
   - Must not be rate-limited (recent 429s in last 60s)
   - Must have at least one model eligible for this tier
   - If --avoid=<provider>: exclude that provider

5. Rank by tier-appropriate metric:
   plan:     prefer frontier quality (Claude > DeepSeek > GPT)
   implement: prefer cheapest expected total cost (not cheapest per-token!)
              Expected cost = avg_tokens_per_edit × cost_per_Mtok × estimated_edits
   review:   prefer frontier quality (same as plan)
   fix:      prefer cheapest expected total cost (same as implement)

6. If --harness:
   opencode:     prefer ChatGPT Plus (free), then TokenRouter, then Pioneer
   omp:          prefer omp-supported providers
   claude-code:  prefer Anthropic direct, then Pioneer, then TokenRouter

7. If --project:
   load project overrides from <project>/route.json
   (e.g., mintmux gets heavier models for complex Go)

8. Build fallback chain:
   primary → secondary (different provider) → tertiary (any frontier)
   Each fallback is a different provider to avoid correlated failures

9. Check rate limits:
   If primary has <5 requests remaining this hour → skip to secondary
   Track recent calls in-memory (mm-route daemon mode) OR
   in a shared state file (/tmp/mm/rate-limits.json)

10. Cache decision for --offline fallback use
11. Return {model, provider, endpoint, auth, fallback_chain, cost_estimate}
```

### Subscription registry

```json
// ~/.config/mm/subscriptions.json
{
  "providers": {
    "tokenrouter": {
      "type": "api_key",
      "key_env": "TOKENROUTER_API_KEY",
      "available_models": {...},
      "quota_source": "quota-core",
      "rate_limit": {"requests_per_minute": 30},
      "tiers": ["plan", "implement", "review", "fix"]
    },
    "pioneer": {
      "type": "api_key",
      "key_env": "PIONEER_API_KEY",
      "available_models": {...},
      "quota_source": "quota-core",
      "rate_limit": {"requests_per_minute": 10},
      "tiers": ["plan", "review"]
    },
    "chatgpt_plus": {
      "type": "oauth",
      "harness": "opencode",
      "available_models": {...},
      "rate_limit": {"requests_per_3_hours": 50},
      "tiers": ["implement", "fix"]
    },
    "copilot": {
      "type": "oauth",
      "harness": ["opencode", "omp"],
      "available_models": {...},
      "rate_limit": {"requests_per_hour": 50},
      "tiers": ["implement", "fix"]
    },
    "fireworks": {
      "type": "api_key",
      "key_env": "FIREWORKS_API_KEY",
      "available_models": {...},
      "tiers": ["implement", "fix"]
    },
    "anthropic_direct": {
      "type": "api_key",
      "key_env": "ANTHROPIC_API_KEY",
      "available_models": {...},
      "quota_source": "quota-core",
      "tiers": ["plan", "review"]
    }
  }
}
```

### Failure modes and defenses

| Failure | Defense |
|---|---|
| mm-route process crashes | `--offline` flag returns last cached decision. fm-spawn.sh has hardcoded fallback models per tier as absolute last resort. |
| quota-core data stale or timestamp invalid | Router fails closed and requires a fresh, timestamped quota snapshot; providers absent from the snapshot are excluded. |
| quota-core data unavailable | Router excludes every provider rather than assuming capacity; it returns `no available models` until a quota snapshot is available. |
| quota snapshot cannot be persisted | Router excludes every provider rather than routing on a fresh snapshot that has no durable cache record; the prior cache is not replaced by a failed atomic write. |
| Bridge quota output shape changes | The source adapter accepts only the established timestamped object or Bridge's documented provider-row array; malformed/empty rows fail closed, and `--refresh` is used before normalizing a row array. |
| Provider returns 429 mid-task | Harness re-calls `mm-route --avoid=<provider>`. Router returns next in fallback chain. |
| OAuth token near expiry | **Pre-emptive refresh is the primary path**: the `secret-cache-refresh` service (Layer 6) refreshes OAuth tokens at 75% of TTL, before any task touches them — an AFK agent fleet must never block mid-task on a browser. Token store uses atomic rename writes to avoid torn state. The mintmux browser pane is the **fallback only** when pre-emptive refresh fails (e.g. refresh token revoked); the router marks that provider unavailable and continues on the fallback chain rather than blocking. |
| All providers exhausted | Router returns error. Firstmate escalates to user: "no available models for role=implement." |
| Per-minute rate limit hit | Router tracks recent calls. If provider is near limit, skips to fallback. Shared state in `/tmp/mm/rate-limits.json` if multiple harnesses running. |

---

## 4. Advisor Review (`mm-review`)

### Interface

```
mm-review [--question="check for data races and nil derefs"]
          [--files=server.go,pane.go]
          [--max-diff-lines=5000]

Output (JSON):
{
  "critical_issues": [
    {
      "score": 92,
      "category": "correctness",
      "file": "internal/pane/pane.go",
      "line": 142,
      "description": "close() called without holding mutex",
      "fix": "move close() inside the Lock/Unlock block"
    }
  ],
  "low_confidence": [...],
  "verification": "verified: diff matches claimed edits. cannot verify: test output not provided.",
  "verdict": "needs_fix"  // or "pass"
}
```

### System prompt (the product)

The prompt from fw-ai/cookbook/advisor, adapted for our review model. Key behaviors:

- **Skeptic, not cheerleader**: distrusts agent's framing. Audits the diff only.
- **Calibrated confidence**: scores 0-100. Only ≥80 reported as critical.
- **Per-category override**: any issue flagged as "correctness" or "security" is reported regardless of score.
- **Evidence-gated**: "CANNOT VERIFY" is an acceptable answer. Agent prose claims are not evidence.

### Scoring rules

| Score | Meaning | Reported? |
|---|---|---|
| 0-24 | False positive, noise | No |
| 25-49 | Could not verify | Yes, as low-confidence |
| 50-79 | Real but minor (style, naming, comments) | Yes, as low-confidence |
| 80-100 | Verified and important (correctness, security, data race) | Yes, as critical |

**Override**: Any issue with `category: correctness` or `category: security` is reported at score ≥50. This prevents the ≥80 threshold from silently suppressing a score-78 data race.

### Diff size protection

```
Before calling Claude:
  1. diff_lines = wc -l <(git diff HEAD)
  2. if diff_lines > 5000:
     → split into per-file reviews (max 3 files per call)
     → aggregate results
  3. if single file > 5000 lines changed:
     → "diff too large for automated review, proceeding without review gate"
```

### Review model

Always a frontier model (not the same as the worker). Fireworks ablations proved same-model self-review is flat or actively worse. The skeptic needs to be smarter than the worker to catch its mistakes.

---

## 5. Firstmate Lifecycle (integrated)

### State machine

```
                    ┌────────────────────────────────────────────────┐
                    │        firstmate lifecycle (fm-orchestrate)    │
                    │                                                │
  PENDING ──→ PLANNING ──→ PLANNED ──→ IMPLEMENTING                 │
                                         │                           │
                                  build  │ fail (≤2)                 │
                                         ↓                           │
                                      IMPLEMENTED ──build fail──┐    │
                                         │                      │    │
                                  build ok                 ESCALATED │
                                         ↓                      ↑    │
                                      REVIEWING                 │    │
                                      │   │   │ review tool     │    │
                                pass  │   │   │ errored ────────┤    │
                                      │   │ needs_fix           │    │
                                      ↓   ↓                     │    │
                                    DONE  FIXING                │    │
                                             │                  │    │
                                       fix ok│ fix fail (>2)────┤    │
                                             ↓                  │    │
                                           FIXED                │    │
                                             │                  │    │
                                       test │ test fail ────────┘    │
                                             └──→ REVIEWING (≤2 cycles)│
                                                  >2 cycles ──→ ESCALATED
                    └────────────────────────────────────────────────┘
```

**Terminal states are DONE and ESCALATED only.** Every failure edge that
exhausts its retry budget routes to ESCALATED (revert stash, hand to user),
never to DONE. A diff that does not build or whose review tool errored **cannot
reach DONE** — the previous "skip review → DONE" shortcut was a P0 (silently
shipping broken code) and is removed.

### State transitions

| State | Action | On success | On failure (budget exhausted) | Max retries |
|---|---|---|---|---|
| PENDING | — | → PLANNING | — | — |
| PLANNING | `mm-route --role=plan` → spawn plan subagent | → PLANNED | → ESCALATED | 2 |
| PLANNED | Read plan artifact | → IMPLEMENTING | → ESCALATED (no artifact) | — |
| IMPLEMENTING | `mm-route --role=implement` → spawn implement subagent | → IMPLEMENTED | → ESCALATED | 3 |
| IMPLEMENTED | Run `go build ./... && go test ./...` | → REVIEWING | → IMPLEMENTING, then → ESCALATED | 2 |
| REVIEWING | `mm-review` on git diff | → DONE (pass) or FIXING (needs_fix) | review tool errored → **ESCALATED** (never DONE) | 2 |
| FIXING | `mm-route --role=fix` → apply reviewer's fixes | → FIXED | → ESCALATED | 2 |
| FIXED | Run tests again | → REVIEWING | → FIXING, then → ESCALATED | 1 |
| ESCALATED | Revert stash, write `escalation.md`, notify user | (terminal) | — | — |
| DONE | Commit, release lock | (terminal) | — | — |

**Failure semantics**: "On failure" is the *budget-exhausted* edge. While retries
remain, the state loops back to itself (or to the prior mutating state) with the
counter decremented. Only when the counter hits zero does it route to ESCALATED.
This is enforced by the orchestrator (Go), not by convention — see §5.5.

### Rollback strategy

**Positional `stash@{0}` is unsafe here.** Mintmux is firstmate's window manager,
so multiple crewmates run in the same repo concurrently. They share one stash
stack — any other crewmate's `git stash` shifts the positional index, so a saved
`stash@{0}` silently points at the wrong stash. Two defenses, in order of
preference:

**Preferred — worktree isolation.** Each crewmate operates in its own
`git worktree` under `/tmp/mintmux-tasks/<task-id>/worktree`. No shared stash
stack, no shared index, no cross-crewmate corruption. The orchestrator creates
the worktree at PENDING and removes it at DONE/ESCALATED.

```
git worktree add /tmp/mintmux-tasks/<task-id>/worktree <base-sha>
```

**Fallback (shared working tree) — resolve stash by OID, never by index.**
Before any mutating phase (IMPLEMENTING, FIXING) capture the *commit OID* the
stash creates, not its stack position:

```
stash_oid=$(git stash create "firstmate-<task-id>-pre-<phase>")
git stash store -m "firstmate-<task-id>-pre-<phase>" "$stash_oid"
# store $stash_oid in state.json — it is stable regardless of other crewmates
```

Revert by OID:
```
git stash apply "$stash_oid"   # OID is immutable; never goes stale
```

Only after final REVIEWING returns `verdict: pass` does the task commit
(in its worktree / on its branch):
```
git add -A && git commit -m "<task description> [firstmate-<task-id>]"
```

### Cost tracking

Per-task budget enforced. Each phase reports tokens used to the state file:

```json
// /tmp/mintmux-tasks/<task-id>/state.json
{
  "task_id": "fix-ax-005",
  "state": "IMPLEMENTING",
  "retries": {"PLANNING": 0, "IMPLEMENTING": 1, "REVIEWING": 0, "FIXING": 0},
  "spent": {"plan": 0.18, "implement": 0.07, "total": 0.25},
  "phase_caps": {"plan": 0.80, "implement_per_call": 0.30, "review": 1.00},
  "budget_ceiling": 5.00,
  "plan_artifact": "/tmp/mintmux-tasks/fix-ax-005/plan.md",
  "implement_model": "tokenrouter/deepseek-v4-flash",
  "worktree": "/tmp/mintmux-tasks/fix-ax-005/worktree",
  "stash_oid": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
}
```

**Budget is enforced per-phase, with a task ceiling as circuit breaker.** Per-task
budgets are guesswork because complexity is unknown at spawn (Open Issue #5).
Per-phase caps catch the real failure — a runaway loop — at the loop, not after
the whole budget is gone:

- If a single phase exceeds its cap (`spent[phase] > phase_caps[phase]`) → ESCALATED.
- If `spent.total + estimated_next_phase > budget_ceiling` → ESCALATED.

The state file is written **atomically** (write temp + `rename`) on every
transition, so a crashed orchestrator resumes from the last committed state
rather than a torn one.

### Task idempotency

`fm-spawn.sh` hashes the task description. If a task-state directory already exists and state is DONE, exit 0 immediately. If state is in-progress, warn and ask before re-entering.

---

## 5.5 Why the orchestrator is a Go binary (not shell)

### The brain/limbs split

The 40 `fm-*.sh` scripts are **actions** (limbs): spawn a mintmux pane, send a
prompt, capture transcript, run `go test`. They stay shell — they're thin, they
shell out anyway, and rewriting them is pure scope creep.

What becomes Go is exactly **one new binary, `fm-orchestrate`** — the **brain**
that owns the state machine in §5. This is the architect/editor split (Aider,
Ref 9) applied to our own tooling: the deciding layer is separated from the
doing layer.

```
        ┌─────────────────────────────────────────────┐
        │  fm-orchestrate (Go)  ← the state machine    │
        │                                              │
        │  • owns states/transitions/retry counters    │
        │  • atomic state.json writes (temp + rename)   │
        │  • git worktree / stash-by-OID rollback       │
        │  • per-phase budget enforcement               │
        │  • idempotency (resume from last good state)  │
        └───────────────┬─────────────────────────────┘
                        │ exec's, passes env from mm-route
        ┌───────────────┼───────────────┬───────────────┐
        ↓               ↓               ↓               ↓
   fm-spawn.sh     fm-capture.sh    mm-edit         mm-review
   (open pane)     (read output)   (apply edit)    (quality gate)
        │               │               │               │
        └──── all action scripts: thin, shell, unchanged ┘
```

### Why shell cannot hold this invariant

A shell "state machine" is `case "$state" in ...` strings. There is no compiler
check that every state has a transition, the retry counter is an untyped string,
and the state-file write is not atomic (a crash mid-`echo >` yields a torn file
the next run can't parse). The hostile review's own P0s — *no failure recovery
state machine, no rollback strategy* — are precisely the guarantees shell can't
enforce. Encoding them in Go is what makes them real:

| Invariant | Shell | Go (`fm-orchestrate`) |
|---|---|---|
| Every state has a defined transition | unchecked | exhaustive `switch` over a `State` enum; missing case = compile error |
| Retry counter is a number with a ceiling | `$RETRIES` string | `int` field, bounded in one place |
| State file never torn on crash | `echo > file` (torn) | write temp + `os.Rename` (atomic) |
| Terminal states only DONE/ESCALATED | hope | type system: no edge produces any other terminal |
| Resume after crash | re-parse fragile text | unmarshal struct, dispatch on `State` |

### Scope of the Go rewrite

**Only the orchestrator.** ~600-900 LOC: the `State` enum, the transition
function, the `state.json` (de)serializer, the worktree/stash manager, and the
budget guard. It calls `mm-route`, `mm-edit`, `mm-review`, and the `fm-*.sh`
fleet via `exec`. Nothing else in firstmate changes.

### Where it sits in the stack

`fm-orchestrate` lives at **Layer 4 (Task Orchestration)**, replacing the
implicit lifecycle currently smeared across the 40 shell scripts. It is the
single consumer that wires the three new Layer-3 tools together:

```
Layer 4   fm-orchestrate (state machine)
             │  per-role model selection
             ├──→ mm-route   (Layer 3-NEW: which model for this phase)
             │  per-edit application
             ├──→ mm-edit    (Layer 3-NEW: apply edits with guards)
             │  pre-DONE gate
             ├──→ mm-review  (Layer 3-NEW: frontier advisor)
             │  spawn / drive panes
             └──→ fm-*.sh ──→ mintmux daemon (Layer 5: PTY panes per crewmate)
```

So the dependency order is clean: **mm-edit and mm-route and mm-review are built
first (Phases 1-3) as standalone CLIs, then fm-orchestrate (Phase 4) is the Go
brain that sequences them.** Each lower tool is independently testable before the
orchestrator exists — you can run `mm-route --role=plan` or `mm-edit` by hand,
which is also how Phase 5 benchmarks them in isolation.

---

## 6. Memory Pipeline

### Architecture

```
Agent asks: "how does pane.go handle subscriber fanout?"

     ┌──────────────┐
     │  cocoindex-axi│ ← primary interface for semantic search
     │  (SQLite+vec) │
     └──────┬───────┘
            │ powered by
     ┌──────┴───────┐
     │  CocoIndex   │ ← incremental indexing pipeline
     │  (Rust+Python)│    watches filesystem, chunks code, embeds locally
     └──────┬───────┘
            │ ingests from
     ┌──────┴───────┐
     │  llm-tldr    │ ← deterministic tree-sitter structure maps
     │  (tree-sitter)│    types, functions, call edges, imports per file
     └──────────────┘
```

### Tool hierarchy for agents

```
1. llm-tldr structure <repo>    ← always first: deterministic, no API cost
2. cocoindex-axi search <query> ← semantic search across indexed codebase
3. rg / fd / bat                 ← raw file operations
4. gh-axi / githits-axi         ← external code/context
```

### What Cognee was rejected

The bake-off showed Cognee (LLM-extracted knowledge graphs) at 50% accuracy vs llm-tldr at 90%. Reasons:
- LLM extraction is non-deterministic (different runs extract different entities)
- Knowledge graph queries miss simple structural questions ("list all functions in pane.go")
- Cost: Cognee burns LLM tokens at ingest time. llm-tldr is free at query time.
- Latency: 5.3s avg vs 2.3s avg

---

## 7. Implementation Plan

### Phase 0: Subscription registry (1 day)
- `~/.config/mm/subscriptions.json` — single source of truth
- `mm-registry` CLI — add/list/remove subscriptions
- `mm-registry doctor` — read-only readiness report for inferred sessions,
  configured model references, registered model metadata, tiers, and current
  credential presence; never prints credential values or mutates the registry
- Auto-detect from `~/.local/share/opencode/auth.json` + `~/.claude/oauth/`

### Phase 1: Unified Edit (`mm-edit`, 2 days)
- Strategy auto-selection (fastedit → hashline → raw)
- Guard layers: binary detection, conflict detection, file locking, stale detection
- Content-hash anchoring (12-char SHA-256) for text files
- **Expected impact**: 50-60% higher edit success rate, 40-60% fewer output tokens

### Phase 2: Cross-Harness Tier Router (`mm-route`, 3 days)
- Reads subscription registry + quota-core data
- Four tiers (plan/implement/review/fix) with role-based selection
- Cross-harness output (env vars for OpenCode, omp, Claude Code)
- Fallback chains with per-provider backoff
- Offline mode (cached decisions)
- Rate limit tracking
- **Expected impact**: 50-85% cost reduction vs all-frontier

### Phase 3: Advisor Review (`mm-review`, 1 day)
- Calibrated skeptic prompt from fw-ai/advisor
- Git diff → frontier model → scored critique
- Per-category override (correctness/security always reported)
- Diff size protection
- **Expected impact**: catches bugs cheap models miss

### Phase 4: Firstmate lifecycle (3 days)
- `fm-orchestrate` Go binary — the state-machine *brain* only (~600-900 LOC); the
  40 `fm-*.sh` action scripts stay shell and are invoked via exec (see §5.5)
- Terminal states DONE/ESCALATED only — typed transitions, no edge reaches DONE
  from a non-building diff or errored review
- Rollback via git worktree per crewmate (or stash-by-OID fallback)
- Per-phase budget caps + task ceiling; atomic state.json writes
- Task idempotency (resume from last committed state)
- **Expected impact**: reliable multi-phase task execution under concurrency

### Phase 5: Benchmarks (2 days)
- 100 Go tasks from mintmux codebase
- Test each edit format × each model × advisor config
- Measure: pass rate, token cost, edit failure rate
- Tune thresholds and model selections
- **Expected impact**: data-driven configuration, not guesswork

### Total: ~11 days of implementation

---

## 8. Cost Model (honest)

Not marketing math. Realistic estimates with ranges.

### Per-call costs (approximate, June 2026 rates)

| Provider | Model | Input/Mtok | Output/Mtok | Thinking/Mtok |
|---|---|---|---|---|
| TokenRouter | DeepSeek V4 Flash | $0.14 | $0.60 | — |
| TokenRouter | MiniMax M3 | $0.20 | $1.10 | — |
| TokenRouter | Claude Sonnet 4.6 | $3.00 | $15.00 | $3.00 |
| Pioneer | Claude Opus 4.8 | $10.00 | $50.00 | $25.00 |
| Anthropic direct | Claude Opus 4.8 | $15.00 | $75.00 | $37.50 |
| Fireworks | GLM-5.2 | $0.20 | $0.80 | — |
| Fireworks | Kimi K2.6 | $0.35 | $1.40 | — |
| ChatGPT Plus | GPT-5-nano | — | — | flat-rate sub |
| ChatGPT Plus | GPT-5 | — | — | flat-rate sub |
| Copilot | GPT-5-Codex | — | — | flat-rate sub |

### Task cost scenarios

| Scenario | Plan | Implement (7 calls) | Review (2 calls) | Fix (2 calls) | Total |
|---|---|---|---|---|---|
| **Worst: all Opus direct** | $0.60 | $4.20 | $1.20 | $1.20 | **$7.20** |
| **Realistic: tiered single harness** | $0.40 | $0.28 | $0.80 | $0.08 | **$1.56** |
| **Cross-harness: implement on ChatGPT Plus** | $0.40 | $0 marginal* | $0.80 | $0 marginal* | **$1.20** |
| **Simple task: no review needed** | $0.40 | $0 marginal* | — | — | **$0.40** |

\* **Not actually "free."** Flat-rate subscriptions have hard rate limits
(ChatGPT Plus: 50 req/3h; Copilot: 50 req/h — see §3). The marginal cost is $0
*only until quota is exhausted*, after which the router is forced onto a paid
fallback. The true unit cost of a sub call is `sub_fee ÷ usable_requests_per_period`,
and at fleet scale that capacity is a shared, exhaustible resource. Treat sub
quota as a budget to be scheduled, not infinite headroom.

### Savings claim

| Comparison | Savings |
|---|---|
| Tiered vs all-Opus (worst case baseline) | 78% |
| Tiered vs all-Sonnet (realistic single-model baseline) | 60% |
| Cross-harness vs single-harness tiered | 23% |
| Cross-harness with free ChatGPT Plus vs single-harness | 23% |

The honest number: **tiered routing saves ~60% over using a single good model for everything. Cross-harness federation adds another ~23% on top of that by using flat-rate subscriptions for implementation — until sub quota runs out, at which point the saving reverts toward the tiered baseline.** The 23% is a ceiling, realized only while free quota lasts.

### Reasoning token caveat

Claude Opus thinking budget adds 16K tokens × $25/Mtok = $0.40 per plan call. The plan tier uses reasoning, so the real plan cost is $0.40-$0.80, not $0.15. The cost model accounts for this with the `thinking_budget` field and `cost_estimate: {min, max}` range.

---

## 9. Resolved Decisions (Opus review)

The six open issues are resolved below. Each has a verdict and the reasoning.

1. **Advisor scoring threshold → ship ≥80 as a config default; the override does the real work.**
   Don't hardcode Fireworks' legal/terminal threshold as gospel. But the
   per-category override (correctness/security report at ≥50) already neuters the
   question for a Go codebase — those are the categories that matter, and the ≥80
   threshold only gates style/naming noise that we treat as low-confidence anyway.
   **The actual risk is reliable category classification, not the number.** Make
   classification robust; calibrate the threshold in Phase 5.

2. **Hash collision → 48-bit is fine; the original framing was wrong.**
   Collision scope is *intra-file* (anchors only need uniqueness within one file's
   current read), not codebase-over-years. Birthday bound at ~1000 lines is ≈2⁻²⁸.
   8 chars would suffice; 12 is conservative headroom. No change needed — see §2.

3. **Router daemon vs CLI → CLI + `flock`'d state file for Phase 2.**
   The `/tmp/mm/rate-limits.json` race is real but solved with advisory locks;
   the state file is private and synced after writes —
   reuse the exact pattern mm-edit already uses. A daemon adds a lifecycle, crash
   recovery, and a socket to manage (a second mintmux) on a pure performance
   hypothesis. Only promote to daemon if Phase 5 shows per-spawn latency is material.

4. **OAuth refresh → pre-emptive refresh primary, browser fallback.**
   An AFK fleet must never block mid-task on a browser. `secret-cache-refresh`
   (Layer 6) refreshes at 75% of TTL. The browser pane is the fallback when the
   refresh token itself is dead; the router marks that provider unavailable and
   continues on the fallback chain. Reflected in §3.

5. **Per-task budget → budget per *phase*, task ceiling as circuit breaker.**
   You can't know complexity at spawn, so don't pretend to. Per-phase caps
   (plan ≤ $0.80, implement ≤ $0.30/call, review ≤ $1.00) catch the real failure —
   a runaway loop — at the loop. Task hard-stop at $5 is the backstop. Reflected
   in §5 `state.json`.

6. **firstmate Go binary vs shell → build the orchestrator (only) in Go now.**
   A 10-state machine with retries, rollback, and idempotency is exactly what shell
   cannot enforce — the hostile review's own P0s are the guarantees only a typed
   state machine provides. The "40 scripts" objection is a category error: the 40
   `fm-*.sh` are *actions* and stay shell; only the *orchestrator brain*
   (`fm-orchestrate`, ~600-900 LOC) goes to Go. This is the architect/editor split
   applied internally. Full design in §5.5.

### Remaining for human judgment

- **Phase 5 calibration data**: the advisor threshold and per-phase budget caps are
  *defaults*; they need real numbers from the 100-task Go benchmark before they're
  trustworthy. Everything above is the right *shape*; the constants are provisional.

---

## References

1. Can Bölük. "I Improved 15 LLMs at Coding." [blog.can.ac/2026/02/12/the-harness-problem](https://blog.can.ac/2026/02/12/the-harness-problem)
2. Kim et al. "CODESTRUCT: Code Agents over Structured Action Spaces." [arXiv:2604.05407](https://arxiv.org/abs/2604.05407) (ACL 2026)
3. Glukhov et al. "Diff-XYZ: A Benchmark for Evaluating Diff Understanding." [arXiv:2510.12487](https://arxiv.org/abs/2510.12487)
4. Chi et al. "EDIT-Bench." [arXiv:2511.04486](https://arxiv.org/abs/2511.04486)
5. Fireworks + Harvey. "Open-source agents with frontier advisors." [fireworks.ai/blog/open-source-agents-frontier-advisors](https://fireworks.ai/blog/open-source-agents-frontier-advisors)
6. Fireworks. "Frontier AI at a fraction of the cost." [fireworks.ai/blog/frontier-open-source-worker-with-closed-source-advisor](https://fireworks.ai/blog/frontier-open-source-worker-with-closed-source-advisor)
7. Garg et al. "Terminus-4B." [arXiv:2605.03195](https://arxiv.org/abs/2605.03195)
8. Kotte. "UCCI: Calibrated Uncertainty for Cost-Optimal LLM Cascade Routing." [arXiv:2605.18796](https://arxiv.org/abs/2605.18796)
9. Gauthier. "Aider Architect/Editor mode." [aider.chat/2024/09/26/architect.html](https://aider.chat/2024/09/26/architect.html)
10. fw-ai/cookbook Advisor. [github.com/fw-ai/cookbook/tree/main/advisor](https://github.com/fw-ai/cookbook/tree/main/advisor)
11. Rombaut. "Inside the Scaffold: A Source-Code Taxonomy." [arXiv:2604.03515](https://arxiv.org/abs/2604.03515)
12. System Architecture. `~/projects/machine-bootstrap/docs/architecture/SYSTEM_ARCHITECTURE.md`
13. Bake-off verdict. `~/projects/code-memory/bakeoff/VERDICT.md`

---

**Status**: Decisions resolved (§9). Implement in dependency order: Phase 0
(registry) → Phases 1-3 (mm-edit, mm-route, mm-review as standalone CLIs, each
independently testable) → Phase 4 (`fm-orchestrate` Go brain sequences them) →
Phase 5 (benchmarks calibrate provisional constants: advisor threshold,
per-phase budget caps).

**Post-review changes (v2)**: state machine now terminates only at DONE/ESCALATED
— a non-building diff or errored review can no longer reach DONE (§5); rollback
uses git worktree / stash-by-OID instead of positional `stash@{0}` to survive
concurrent crewmates (§5); OAuth refresh is pre-emptive with browser as fallback
(§3); budget is per-phase with a task ceiling (§5); cost model marks sub calls
"$0 marginal until quota" not "free" (§8); hash-collision scope clarified as
intra-file (§2); new §5.5 specifies the Go orchestrator (brain) / shell action
(limbs) split.
