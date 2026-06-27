package main

// Roles (DESIGN §3 "Four tiers").
const (
	RolePlan      = "plan"
	RoleImplement = "implement"
	RoleReview    = "review"
	RoleFix       = "fix"
)

// Tier captures the role-invariant policy for a role: candidate preference
// order, thinking budget, token ceiling, expected call volume, and the ranking
// metric. PLAN/REVIEW rank by frontier quality; IMPLEMENT/FIX rank by cheapest
// expected *total* cost (DESIGN §3 step 5).
type Tier struct {
	Role string
	// FrontierRank: true => rank by quality (plan/review). false => rank by
	// cheapest expected total cost (implement/fix).
	FrontierRank bool
	// ThinkingBudget in tokens (DESIGN §8 reasoning caveat: plan uses ~16K).
	ThinkingBudget int
	MaxTokens      int
	// EstEdits is the expected number of model calls for this role, used to
	// compute expected *total* cost (DESIGN §3 step 5). Sourced from the
	// "Task cost scenarios" table (DESIGN §8): plan 1, implement 7, review 2,
	// fix 2.
	EstEdits int
	// QualityOrder is the frontier preference list of "provider/model" keys,
	// best first. Used directly for plan/review ranking and as a tie-breaker
	// for implement/fix (DESIGN §3 candidate model orders).
	QualityOrder []ModelRef
}

// ModelRef names a concrete (provider, model) pair from the registry.
type ModelRef struct {
	Provider string
	Model    string
}

// tiers encodes the four tiers from the DESIGN §3 table, with candidate model
// preference orders. Provider/model names match the registry
// (~/.config/mm/subscriptions.json) and the DESIGN §8 cost table.
var tiers = map[string]Tier{
	// PLAN: frontier, thinking medium (~16K), 1 call.
	RolePlan: {
		Role:           RolePlan,
		FrontierRank:   true,
		ThinkingBudget: 16384,
		MaxTokens:      32768,
		EstEdits:       1,
		QualityOrder: []ModelRef{
			{"pioneer", "claude-opus-4-2"},
			{"tokenrouter", "claude-sonnet-4-6"},
			{"anthropic_direct", "claude-opus-4-2"},
			{"pioneer", "claude-sonnet-4-6"},
			{"anthropic_direct", "claude-sonnet-4-6"},
		},
	},
	// IMPLEMENT: cheap, no thinking, ~7 calls.
	RoleImplement: {
		Role:           RoleImplement,
		FrontierRank:   false,
		ThinkingBudget: 0,
		MaxTokens:      16384,
		EstEdits:       7,
		QualityOrder: []ModelRef{
			{"tokenrouter", "deepseek-v4-flash"},
			{"tokenrouter", "minimax-m3"},
			{"fireworks", "deepseek-v4"},
			{"fireworks", "qwen3-coder-480b"},
			{"chatgpt_plus", "gpt-5-codex"},
			{"chatgpt_plus", "gpt-5"},
			{"copilot", "gpt-5-codex"},
			{"copilot", "claude-sonnet-4-6"},
		},
	},
	// REVIEW: frontier, no thinking (skeptic prompt doesn't benefit), 1-2 calls.
	RoleReview: {
		Role:           RoleReview,
		FrontierRank:   true,
		ThinkingBudget: 0,
		MaxTokens:      16384,
		EstEdits:       2,
		QualityOrder: []ModelRef{
			{"pioneer", "claude-opus-4-2"},
			{"anthropic_direct", "claude-opus-4-2"},
			{"tokenrouter", "claude-sonnet-4-6"},
			{"pioneer", "claude-sonnet-4-6"},
			{"anthropic_direct", "claude-sonnet-4-6"},
		},
	},
	// FIX: cheap, no thinking (same candidate set as implement), 1-3 calls.
	RoleFix: {
		Role:           RoleFix,
		FrontierRank:   false,
		ThinkingBudget: 0,
		MaxTokens:      16384,
		EstEdits:       2,
		QualityOrder: []ModelRef{
			{"tokenrouter", "deepseek-v4-flash"},
			{"tokenrouter", "minimax-m3"},
			{"fireworks", "deepseek-v4"},
			{"fireworks", "qwen3-coder-480b"},
			{"chatgpt_plus", "gpt-5-codex"},
			{"chatgpt_plus", "gpt-5"},
			{"copilot", "gpt-5-codex"},
			{"copilot", "claude-sonnet-4-6"},
		},
	},
}

// avgTokensPerEdit is the assumed total tokens (in+out) consumed per model call,
// used to estimate expected total cost (DESIGN §3 step 5). A coding edit round
// trip is roughly a few thousand input tokens plus a smaller completion; 8K is a
// deliberately conservative midpoint that keeps relative ranking stable.
const avgTokensPerEdit = 8000

// inOutSplit is the fraction of avgTokensPerEdit attributed to input vs output.
// Coding edits are input-heavy (large context, small diff).
const (
	inputFraction  = 0.75
	outputFraction = 0.25
)
