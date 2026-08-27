# Unified Edit + Tier Router — Architecture Decision

2026-06-26 (updated with research evidence)

## Research backing

Before the spec: here's what the literature says.

### Edit formats (the harness problem)

| Source | Finding |
|---|---|
| **Can Bölük / omp** (2026-02) | Edit format is the #1 lever on success rate. Grok Code Fast 1: 6.7% → 68.3% just from switching patch → hashline. MiniMax doubled. Gemini +8pp. Grok 4: -61% output tokens. [blog.can.ac/2026/02/12/the-harness-problem](https://blog.can.ac/2026/02/12/the-harness-problem) |
| **Diff-XYZ** (JetBrains, 2025-10) | No single diff format dominates. Search-replace best for large models. Structured udiff slightly worse. Small models benefit little from any format. Different formats for different model sizes. [arXiv:2510.12487](https://arxiv.org/abs/2510.12487) |
| **EDIT-Bench** (2025-11) | Only 1 of 40 models scores >60% pass@1 on realistic edits. Context (highlighted code, cursor position) changes success by up to 11%. [arXiv:2511.04486](https://arxiv.org/abs/2511.04486) |
| **Aider benchmarks** (Paul Gauthier) | "Whole" format (full file rewrite) beat structured/function-call formats for GPT-3.5. Simpler output = better code quality. Format choice swung GPT-4 Turbo 26% → 59%. [aider.chat/docs/benchmarks.html](https://aider.chat/docs/benchmarks.html) |

**Key implication:** One edit strategy doesn't work. Hashes help open-weight models most. Structured helps large models. The unified surface (Section 1) picks strategy per-target automatically — the model never chooses.

### Worker + advisor (tiered architecture)

| Source | Finding |
|---|---|
| **Fireworks + Harvey** (2026-06-03) | GLM-5.1 worker + Opus 4.7 advisor: 18/100 all-pass vs Opus alone 14/100, at $368 vs $954 (39% cost). Advisor called 0.83×/task. Plan+review pulsing is WORSE than review-only. [fireworks.ai/blog/open-source-agents-frontier-advisors](https://fireworks.ai/blog/open-source-agents-frontier-advisors) |
| **Fireworks cookbook** (2026-06-24) | Kimi-K2.6/GLM-5.2 + Opus 4.8 advisor: +4 to +8pp across SWE-bench Pro, Terminal-Bench 2.1, Legal Agent Bench. Self-review (same model) is FLAT or degrades performance — reviewer MUST be frontier. Medium effort best. [fireworks.ai/blog/frontier-open-source-worker-with-closed-source-advisor](https://fireworks.ai/blog/frontier-open-source-worker-with-closed-source-advisor) |
| **UCCI** (2026-05) | Calibrated uncertainty routing: 31% inference cost reduction. Calibration-first: maps token margin → error probability via isotonic regression. Beats entropy thresholding, split-conformal, FrugalGPT-style. [arXiv:2605.18796](https://arxiv.org/abs/2605.18796) |

**Key implication:** The pattern is proven. Cheap worker does the bulk. Frontier reviewer called once per task at the end. Not at the start (plan+review is worse). Not the same model (self-review is flat or negative). The exact setup below (Section 2-3) matches their winning configuration.

### Claude Code / vendor behavior

- Anthropic [blocked OpenCode](https://news.ycombinator.com/item?id=46625918) from Claude Code subscriptions
- Google [disabled Can Bölük's account](https://blog.can.ac/2026/02/12/the-harness-problem/#0x5-little-bit-about-the-vendors) for running the harness benchmark
- Claude Code uses `str_replace` — "string not found" has [its own megathread + 27 other issues](https://github.com/anthropics/claude-code/issues/3471)
- Cursor trained a separate 70B model just to merge edits correctly

**Key implication:** No vendor will optimize harnesses for competitors' models. Open-source harness tuning benefits ALL models. Being harness-agnostic is the right strategy.

---

## Goal

One edit tool that picks the best anchoring strategy automatically.
One router that picks the best model per tier automatically.
Both harness-agnostic, both consumed by firstmate/OpenCode.

---

## Part 1: Unified Edit

### The interface

```
edit(file: string, target: EditTarget) → EditResult
```

`EditTarget` is ONE of:

```go
type EditTarget struct {
    // Exactly one of these must be set.
    Semantic   *SemanticEdit   // "rename getCwd → getCurrentWorkingDir"
    Structured *StructuredEdit // "replace body of func X" (tree-sitter pattern)
    Textual    *TextualEdit    // "change lines at hash 0xbeef to this" (content-hash)
    Raw        *RawEdit        // "oldString → newString" (fallback)
}

type SemanticEdit struct {
    Kind    string // "rename" | "move" | "delete" | "inline"
    Symbol  string // fully-qualified symbol
    NewName string // for rename
    File    string // file containing symbol
}

type StructuredEdit struct {
    File    string // file to edit
    Pattern string // tree-sitter pattern, e.g. "(call_expr name: (ident) @name)"
    Replace string // replacement text
}

type TextualEdit struct {
    File       string   // file to edit
    Anchors    []string // content hashes of unchanged surrounding lines
    TargetHash string   // hash of the block being replaced
    NewContent string   // replacement text
}

type RawEdit struct {
    File      string
    OldString string
    NewString string
}
```

### Strategy selection (automatic, tool-side)

```
function resolve_edit(target):
    if SemanticEdit:
        → use fastedit (tree-sitter rename/move/inline)
    if StructuredEdit:
        → try tree-sitter pattern match
        → if parse fails → downgrade to TextualEdit
    if TextualEdit:
        → compute hashes for current file content
        → if anchor hashes match → apply replacement
        → if anchor hash mismatch → reject (stale file)
        → if hash computation fails (binary file) → downgrade to RawEdit
    if RawEdit:
        → exact string match
        → if not found → error
```

### Hash generation (content-hash anchoring)

When the model wants to use `TextualEdit`, the harness computes hashes:

```
For a file with lines [L1, L2, L3, L4, L5, L6]:
  Model wants to replace [L3, L4] with new content.
  Anchors: hash(L1+L2), hash(L5+L6)  → surrounding context
  Target:  hash(L3+L4)               → block being replaced

On apply:
  1. Read current file content
  2. Hash the current L1+L2 → must match anchor[0]
  3. Hash the current L5+L6 → must match anchor[1]
  4. If either anchor fails → stale file, reject
  5. Replace lines between anchors with new content
```

Anchor hashes use SHA-256 truncated to first 8 hex chars (enough to avoid collision, short enough to be token-efficient).

### Why this beats any single strategy

| Strategy | Wins on | Loses on |
|---|---|---|
| Semantic (fastedit) | Cross-file renames, symbol moves | Non-parsed languages, YAML, JSON, config |
| Structured (tree-sitter) | Altering specific function/class bodies | Malformed code, new languages |
| Textual (hasline) | Any text file, any language | Binary files, files that changed since read |
| Raw (string match) | Simplicity, universal | Whitespace drift, stale content, expensive tokens |

The harness tries the best strategy first, downgrades gracefully. The model only specifies intent — never the strategy.

---

## Part 2: Cross-Harness Tier Router

### The problem

You have subscriptions spread across multiple providers and multiple harnesses:

| Subscription | Access method | Usable by |
|---|---|---|
| ChatGPT Plus | OAuth (`/connect`) | OpenCode only |
| GitHub Copilot | OAuth | OpenCode, omp |
| Claude Pro | API key | Anything |
| Pioneer | API key | Anything |
| TokenRouter | API key | Anything |
| OpenRouter | API key | Anything |
| Gemini Advanced | API key / AI Studio | Anything |
| GitLab Duo | OAuth | OpenCode, omp |

Currently each harness has its own model config. OpenCode doesn't know about what omp can access. omp doesn't know OpenCode's ChatGPT Plus subscription. You can't route "this task needs Claude, but my TokenRouter Claude quota is exhausted — try Pioneer next, and if that's out, use OpenCode's Copilot subscription instead."

The router has to sit **below every harness** and federate all subscriptions.

### Architecture

```
                      ┌──────────────────────────────────┐
                      │           mm-route               │
                      │   (cross-harness tier router)    │
                      │                                  │
                      │  Reads: quota-core/live data     │
                      │  Reads: subscription registry    │
                      │  Outputs: model + key + endpoint │
                      └──────────┬───────────────────────┘
                                 │
              ┌──────────────────┼──────────────────┐
              │                  │                  │
         OpenCode              omp            Claude Code
    (calls mm-route      (calls mm-route    (calls mm-route
     before spawn)        before spawn)      before spawn)
              │                  │                  │
              └──────────────────┼──────────────────┘
                                 │
                          mintmux daemon
                    (PTY sessions, auth flows)
```

Every harness calls the same router. The router owns the knowledge of "what models are available right now across all subscriptions."

### Four tiers, four roles

```
Tier 1 — PLAN     (expensive, reasoning)
  Candidates: claude-opus-4-8 (Pioneer), claude-sonnet-4-6 (TokenRouter),
              claude-sonnet-4-6 (Anthropic direct), gpt-5.5-pro (OpenAI API),
              gpt-5.5 (TokenRouter)
  Budget: 1 call per task

Tier 2 — IMPLEMENT (cheap, fast)
  Candidates: deepseek-v4-flash (TokenRouter), MiniMax-M3 (TokenRouter),
              glm-5.2 (Fireworks), kimi-k2.6 (Fireworks),
              gpt-5-nano (ChatGPT Plus via OpenCode), gemini-3.5-flash (TokenRouter)
  Budget: 5-20 calls per task

Tier 3 — REVIEW    (frontier, skeptic)
  Candidates: claude-opus-4-8 (Pioneer), claude-opus-4-8 (Anthropic direct),
              claude-sonnet-4-6 (TokenRouter), gpt-5.5-pro (TokenRouter)
  Budget: 1-2 calls per task

Tier 4 — FIX       (cheap, fast)
  Candidates: same as IMPLEMENT
  Budget: 1-3 calls per task
```

### Router interface

```
mm-route --role=plan|implement|review|fix [--harness=opencode|omp|claude-code]
         [--prefer=provider] [--project=mintmux]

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
    { "model": "pioneer/claude-opus-4-8", "provider": "pioneer", ... },
    { "model": "tokenrouter/anthropic/claude-sonnet-4-6", ... }
  ],
  "max_tokens": 32768,
  "cost_per_mtok": "$3/$15"
}
```

The `env` values are redacted by contract. API-key routes require the named
variable to exist in the parent environment, and `--format=env` emits only a
shell presence assertion; Mintmux never serializes or prints the secret.
Offline routes re-check the current environment, scrub legacy cached values,
and write private route-cache files.

### Subscription registry

A single source of truth for "what do I have access to right now?"

```json
// ~/.config/mm/subscriptions.json
{
  "providers": {
    "tokenrouter": {
      "type": "api_key",
      "key_env": "TOKENROUTER_API_KEY",
      "available_models": ["deepseek-v4-flash", "MiniMax-M3", "claude-sonnet-4-6", ...],
      "quota_source": "quota-core",
      "tiers": ["plan", "implement", "review", "fix"]
    },
    "pioneer": {
      "type": "api_key",
      "key_env": "PIONEER_API_KEY",
      "available_models": ["claude-opus-4-8", "claude-sonnet-4-6", ...],
      "quota_source": "quota-core",
      "tiers": ["plan", "review"]
    },
    "chatgpt_plus": {
      "type": "oauth",
      "harness": "opencode",
      "available_models": ["gpt-5", "gpt-5-nano", "gpt-5-mini", ...],
      "tiers": ["implement", "fix"]
    },
    "copilot": {
      "type": "oauth",
      "harness": ["opencode", "omp"],
      "available_models": ["gpt-5-codex", "claude-sonnet-4-6", ...],
      "tiers": ["implement", "fix"]
    },
    "fireworks": {
      "type": "api_key",
      "key_env": "FIREWORKS_API_KEY",
      "available_models": ["glm-5.2", "kimi-k2.6", ...],
      "tiers": ["implement", "fix"]
    },
    "anthropic_direct": {
      "type": "api_key",
      "key_env": "ANTHROPIC_API_KEY",
      "available_models": ["claude-opus-4-8", "claude-sonnet-4-6"],
      "quota_source": "quota-core",
      "tiers": ["plan", "review"]
    }
  }
}
```

### Router logic (with cross-harness federation)

```
1. Read quota state from quota-core data
   → per-provider remaining credit / request counts

2. Read subscription registry
   → which subscriptions exist, what models they provide

3. Filter by role tier:
   plan     → only tier-eligible providers with >5% quota remaining
   implement→ tier-eligible, prefer cheapest per-token
   review   → tier-eligible, prefer frontier quality > cost
   fix      → same as implement

4. If --harness=opencode:
   → prefer ChatGPT Plus (free!), then TokenRouter, then Pioneer
   → because OpenCode has native OAuth for ChatGPT Plus

5. If --harness=omp:
   → omp has different provider support — route accordingly

6. If --project=mintmux:
   → use project overrides (heavier models for complex Go code)

7. Fallback chain:
   → primary: cheapest/fastest with available quota
   → secondary: next cheapest with quota
   → tertiary: any available frontier-tier model

8. On 429 mid-session:
   → harness re-calls mm-route with --avoid=<failed_provider>
   → router returns next in fallback chain
```

### How mintmux enables this

mintmux runs the OAuth flows. When a subscription needs browser login:

```
fm-spawn.sh → "need ChatGPT Plus for this task"
  ↓
mm-route --role=implement --harness=opencode
  → returns: "use chatgpt_plus, but token expired"
  ↓
mintmux opens browser pane → user signs in → token stored
  ↓
mm-route re-queries → now returns valid credentials
  ↓
OpenCode spawns with CHATGPT_TOKEN=...
```

Without mintmux, each harness has to handle its own OAuth. With mintmux, the router owns auth and any harness can use any subscription.

### Project overrides (same as before)

```
// ~/projects/LIVE/mintmux/route.json
{
  "plan":      "tokenrouter/anthropic/claude-sonnet-4-6",
  "implement": "tokenrouter/deepseek/deepseek-v4-pro",
  "review":    "pioneer/claude-opus-4-8",
  "fix":       "tokenrouter/deepseek/deepseek-v4-pro",
  "fallback": {
    "implement": ["fireworks/glm-5.2", "chatgpt_plus/gpt-5-nano"]
  }
}
```

Mintmux gets heavier models because it's a complex Go PTY multiplexer. Simpler projects fall through to defaults.

---

## Part 3: firstmate lifecycle (cross-harness)

### Lifecycle with tiers

```
fm-spawn.sh --task="fix mintmux AX-005 race condition"
  │
  ├── 1. ROUTE: mm-route --role=plan --harness=opencode --project=mintmux
  │     → "use pioneer/claude-opus-4-8 ($0.15), fallback tokenrouter/claude-sonnet-4-6"
  │     → OpenCode spawns as PLAN with that model
  │     → output: structured plan + edit targets
  │     cost: $0.15
  │
  ├── 2. ROUTE: mm-route --role=implement --harness=opencode
  │     → "use tokenrouter/deepseek-v4-flash ($0.01), fallback fireworks/glm-5.2"
  │     → (ChatGPT Plus is available but deepseek is faster for Go)
  │     → OpenCode spawns as IMPLEMENT with cheap model
  │     → output: unified edits applied, go build passes, go test passes
  │     cost: $0.07 (7 calls)
  │
  ├── 3. ROUTE: mm-route --role=review --harness=opencode
  │     → "use pioneer/claude-opus-4-8 ($0.15), fallback tokenrouter/claude-sonnet-4-6"
  │     → mm-review: git diff HEAD → Claude with skeptic prompt
  │     → output: 2 critical issues (score 92, 85) + fixes
  │     cost: $0.15
  │
  ├── 4. ROUTE: mm-route --role=fix --harness=opencode
  │     → "use tokenrouter/deepseek-v4-flash ($0.01)"
  │     → (ChatGPT Plus would be free but deepseek is already spawned)
  │     → output: 2 fixes applied, tests still pass
  │     cost: $0.02 (2 calls)
  │
  ├── 5. ROUTE: mm-route --role=review --harness=opencode
  │     → "use pioneer/claude-opus-4-8 ($0.15)" (re-review once)
  │     → output: 0 critical issues → DONE
  │     cost: $0.15
  │
  └── fm-teardown.sh → declare done
       Total cost: $0.54
```

Without routing (all Claude Opus, one harness): **$3.00**
With cross-harness routing: **$0.54** (82% savings)

### The cost math (worst → best case)

```
Worst case (no routing, all frontier):
  - 10 Claude Opus calls × $0.30 = $3.00/task

Tiered, single harness:
  - 1 Opus planning + 7 deepseek implement + 2 Opus review + 2 deepseek fix = $0.54

Tiered, cross-harness with free ChatGPT Plus for implement:
  - 1 Opus planning + 7 gpt-5-nano implement (FREE) + 2 Opus review + 2 gpt-5-nano fix (FREE)
  = $0.45/task (only pay for plan + review)

Best case (no review needed, ChatGPT Plus handles everything):
  - 1 Opus planning ($0.15) + 5 gpt-5-nano implement (FREE)
  = $0.15/task
```

### Why cross-harness matters for cost

| Scenario | Plan tier | Implement tier | Review tier | Cost |
|---|---|---|---|---|
| All Claude Opus (current) | Opus $0.30 | Opus $0.30 | Opus $0.30 | $3.00 |
| Single harness routing | Opus $0.15 | DS V4 Flash $0.01 | Opus $0.15 | $0.54 |
| Cross-harness routing | Opus $0.15 | GPT-5-nano FREE† | Opus $0.15 | $0.45 |
| Simple task, no review | Opus $0.15 | GPT-5-nano FREE† | — | $0.15 |

† ChatGPT Plus subscription is flat-rate — per-token cost is zero at the margin.

---

## Part 4: Harness-specific integration

### OpenCode subagent mapping

When the router says "use X model", OpenCode spawns the matching subagent:

```json
{
  "agent": {
    "build": {
      "model": "tokenrouter/deepseek/deepseek-v4-flash",
      "permission": {
        "edit": "allow",
        "bash": "allow",
        "external_directory": "allow",
        "doom_loop": "allow"
      }
    },
    "plan": {
      "model": "pioneer/claude-sonnet-4-6"
    },
    "explore": {
      "model": "tokenrouter/qwen/qwen3.5-9b"
    },
    "general": {
      "model": "tokenrouter/deepseek/deepseek-v4-flash"
    },
    "scout": {
      "model": "tokenrouter/google/gemini-3.5-flash"
    }
  }
}
```

But the model field can be set dynamically via `OPENCODE_CONFIG_CONTENT` env var before spawn. `fm-spawn.sh` calls `mm-route` and patches the config:

```bash
ROUTED=$(mm-route --role=implement --harness=opencode)
MODEL=$(echo "$ROUTED" | jq -r '.model')
OPENCODE_CONFIG_CONTENT=$(jq --arg m "$MODEL" '.agent.build.model = $m' opencode.json) \
  opencode --resume session-id
```

### omp integration

omp has its own provider system. `mm-route` outputs env vars that omp's model registry can consume:

```bash
eval $(mm-route --role=implement --harness=omp --format=env)
omp --model "$MM_ROUTE_MODEL" -p "fix the race condition"
```

### Claude Code integration

Claude Code doesn't support arbitrary model selection. For review-only (the most valuable tier):

```bash
mm-route --role=review --harness=claude-code
# → outputs env vars pointing to Anthropic API
# → mm-review reads git diff, calls Claude, outputs critique
# → Claude Code agent reads the critique and fixes issues
```

The review is a subprocess, not a model switch. Claude Code keeps using Claude, but the review call can use a different Claude account or even a different frontier model.

---

## Part 5: What to build (in order)

### Phase 0: Subscription registry (foundation)
- `~/.config/mm/subscriptions.json` — single source of truth
- `mm-registry` CLI — add/remove/list subscriptions
- Auto-detect: scan `~/.local/share/opencode/auth.json` for OAuth tokens
- **Impact**: one command to see all available models across all subscriptions

### Phase 1: Unified Edit (highest leverage)
- `edit` tool with strategy auto-selection (fastedit → hashline → raw)
- Content-hash anchoring for text files
- Tree-sitter semantic edits for code files
- **Impact**: 50-60% higher edit success rate, 40-60% fewer output tokens

### Phase 2: Cross-Harness Tier Router
- `mm-route` CLI (Go, ~300 lines)
- Reads subscription registry + quota-core data
- Role-based tier selection (plan/implement/review/fix)
- Cross-harness: outputs env vars for OpenCode, omp, Claude Code
- Fallback chains with per-provider backoff
- Project overrides
- **Impact**: 82-95% cost reduction vs all-frontier, automatic 429 failover

### Phase 3: Advisor Review
- `mm-review` CLI (Go, ~150 lines)
- The calibrated skeptic system prompt from fw-ai/advisor
- Git diff → frontier model → scored critique (only ≥80 reported)
- Harness-agnostic: any agent can call it before declaring done
- **Impact**: catches bugs cheap models make, maintains frontier quality

### Phase 4: firstmate lifecycle
- `fm-spawn.sh` → `mm-route` → spawn crewmate with optimal model
- Crewmate implements with unified edit tool
- `fm-review.sh` → `mm-review` on git diff
- `fm-fix.sh` → re-implement critical issues
- `fm-teardown.sh` → declare done after review passes

---

## Part 6: Our own benchmarks

The research is strong, but it's on their harness, their tasks, their models. We need our own validation on our stack.

### Benchmark design (minimal, repeatable)

```
100 real tasks from mintmux history (or randomized mutations):
  1. Pick a random Go file from the mintmux codebase
  2. Introduce mutation (operator swap, guard clause removal, rename, off-by-one)
  3. Generate English description of the issue
  4. Run agent with editor-only tools (read + edit + write)
  5. Compare against original before mutation
  6. Both "did it revert the mutation" AND "is the result compilable"

Matrix:
  Models:  DeepSeek V4 Flash, MiniMax M3, DeepSeek V4 Pro, Claude Sonnet 4.6
  Formats: raw (string replace), hashline, fastedit (tree-sitter), unified (auto-pick)
  Advisor:  none vs review-only vs plan+review

3 runs × 100 tasks × 4 models × 4 formats × 3 advisor configs = needed subset
```

### What we'd learn

- Which format wins for **our Go codebase** (the research is on JS/React)
- Whether DeepSeek V4 Flash (our planned implement tier) can reliably produce hashline edits, or needs raw
- Whether the Fireworks findings (plan+review worse than review-only, self-review flat) replicate with our models
- If Claude Sonnet 4.6 as reviewer catches bugs DeepSeek makes on our actual code

### Benchmark harness

Clone omp's benchmark script pattern from [oh-my-pi/packages/react-edit-benchmark](https://github.com/can1357/oh-my-pi/tree/main/packages/react-edit-benchmark). Adapt to Go + our harness. Single Go binary that:
1. Reads task fixtures from JSON
2. Spawns OpenCode subagent with configured model + edit format
3. Waits for agent to declare done
4. Runs `go build ./... && go test ./...` 
5. Diff against expected output
6. Reports pass/fail + token cost

---

## The one-line summary

**Cheap model writes the diff. Hash-anchored edits make it land. Frontier model audits the diff. You pay for quality once per task, not once per turn.**

---

## References

1. Can Bölük. "I Improved 15 LLMs at Coding in One Afternoon. Only the Harness Changed." [blog.can.ac/2026/02/12/the-harness-problem](https://blog.can.ac/2026/02/12/the-harness-problem) (2026-02-12)
2. Glukhov et al. "Diff-XYZ: A Benchmark for Evaluating Diff Understanding." [arXiv:2510.12487](https://arxiv.org/abs/2510.12487) (JetBrains, 2025-10)
3. Chi et al. "EDIT-Bench: Evaluating LLM Abilities to Perform Real-World Instructed Code Edits." [arXiv:2511.04486](https://arxiv.org/abs/2511.04486) (2025-11)
4. Paul Gauthier. "GPT Code Editing Benchmarks." [aider.chat/docs/benchmarks.html](https://aider.chat/docs/benchmarks.html) (2023)
5. Fireworks + Harvey. "Open-source agents with frontier advisors." [fireworks.ai/blog/open-source-agents-frontier-advisors](https://fireworks.ai/blog/open-source-agents-frontier-advisors) (2026-06-03)
6. Fireworks. "Frontier AI at a fraction of the cost: open-source workers with a closed-source advisor." [fireworks.ai/blog/frontier-open-source-worker-with-closed-source-advisor](https://fireworks.ai/blog/frontier-open-source-worker-with-closed-source-advisor) (2026-06-24)
7. Kotte. "UCCI: Calibrated Uncertainty for Cost-Optimal LLM Cascade Routing." [arXiv:2605.18796](https://arxiv.org/abs/2605.18796) (2026-05)
8. Anthropic Claude Code. "String to replace not found in file." [github.com/anthropics/claude-code/issues/3471](https://github.com/anthropics/claude-code/issues/3471)
9. omp hash-anchored edit benchmark. [github.com/can1357/oh-my-pi/tree/main/packages/react-edit-benchmark](https://github.com/can1357/oh-my-pi/tree/main/packages/react-edit-benchmark)
10. fw-ai/cookbook Advisor (130-line harness-agnostic reviewer). [github.com/fw-ai/cookbook/tree/main/advisor](https://github.com/fw-ai/cookbook/tree/main/advisor)
