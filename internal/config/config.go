// Package config loads the model/role configuration and builds the
// per-role gollama backends the engine uses. A logical model name (e.g. "claude",
// "gpt", "glm", "local") maps to a backend + base URL + model id + key env var;
// roles (coordinator, implementer, reviewers) reference those logical names, so
// review can fan out across genuinely different models/providers.
package config

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/antigravity"
	"github.com/whyrusleeping/ycc/internal/codex"
	"github.com/whyrusleeping/ycc/internal/credenv"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/googleauth"
	"github.com/whyrusleeping/ycc/internal/llmhttp"
	"github.com/whyrusleeping/ycc/internal/openaiauth"
	"github.com/whyrusleeping/ycc/internal/secrets"
	"github.com/whyrusleeping/ycc/internal/subpool"
	"github.com/whyrusleeping/ycc/internal/subusage"
)

// Keep gollama's context-aware streaming contract explicit; the credential
// wrapper must not silently fall back to non-streaming turns.
var _ engine.StreamTurner = (*gollama.Client)(nil)

// Model describes one logical backend.
type Model struct {
	Backend string `toml:"backend"` // anthropic | openai | openai-compatible | glm | gemini | ollama
	BaseURL string `toml:"base_url"`
	Model   string `toml:"model"`
	KeyEnv  string `toml:"key_env"`
	// Operator-supplied suitability advice and supported input modalities. Unset
	// modalities are unknown, not inferred from the backend or model id.
	Notes      string   `toml:"notes,omitempty"`
	Modalities []string `toml:"modalities,omitempty"`

	// Disabled keeps a backend configured while making it unavailable for new
	// inference. The negative flag preserves the enabled-by-default behaviour of
	// existing config files and lets a temporary pause round-trip as one TOML key.
	Disabled bool `toml:"disabled,omitempty"`
	// SubagentDisabled leaves the model out of generic spawn_agent delegation
	// unless a session's explicit subagent selection names it. Sessions and
	// role assignments may still use it.
	SubagentDisabled bool `toml:"subagent_disabled,omitempty"`

	// Auth selects the credential mechanism. Empty or "api-key"
	// (the default) resolves key_env as usual. "oauth" authenticates with a
	// provider subscription stored by `ycc login`, and key_env is ignored:
	// anthropic (Claude Pro/Max) sends an auto-refreshed bearer token plus the
	// Claude Code/OAuth beta opt-ins and x-app marker; openai (ChatGPT
	// Plus/Pro) routes through the codex transport; gemini (Google AI
	// Pro/Ultra) routes through the unofficial Antigravity transport, which
	// Google's terms forbid and which can get the account suspended.
	Auth string `toml:"auth,omitempty"` // "" | "api-key" | "oauth"
	// Subscription pins an auth = "oauth" model to one named subscription
	// account ([subscriptions.<backend>.<id>]). Empty uses the backend's
	// round-robin account pool.
	Subscription string `toml:"subscription,omitempty"`

	// Thinking / Effort / ThinkingDisplay control Anthropic extended/adaptive
	// reasoning per-model. They are honored by the anthropic
	// backend and ignored harmlessly by others. When unset, sensible
	// reasoning-on defaults apply (see ResolveThinking) — this is an agentic
	// coding harness, so reasoning is desired by default. Set thinking = "off"
	// (or "") to disable thinking for a model.
	Thinking        string `toml:"thinking"`         // "adaptive" | "off" | ""
	Effort          string `toml:"effort"`           // "low" | "medium" | "high" | "xhigh" | "max"
	ThinkingDisplay string `toml:"thinking_display"` // "summarized" | "omitted"
	// ThinkingLevels overrides the single-knob levels offered for this model
	// (see SupportedThinkingLevels). Empty uses the backend's default list.
	ThinkingLevels []string `toml:"thinking_levels,omitempty"`

	// ContextWindow is the model's input context capacity, independently of the
	// per-turn output cap. Zero uses a built-in value when the model is known.
	// ContextSafeFraction controls how full retained subagent context may get before
	// replacement; zero uses DefaultContextSafeFraction.
	ContextWindow       int     `toml:"context_window,omitempty"`
	ContextSafeFraction float64 `toml:"context_safe_fraction,omitempty"`

	// Optional per-model pricing in US dollars per million tokens,
	// split by token class so cache reads/writes can be priced separately from
	// fresh input/output. Each is a pointer so an unset price is distinguishable
	// from an explicit 0.0 (and round-trips through config.Save). When none are
	// set, well-known Anthropic/OpenAI model ids fall back to built-in default
	// rates (default_pricing.go) so estimates work out of the box; setting any
	// price_* field overrides the defaults entirely. Models with neither are
	// "unpriced" and cost is reported as unknown rather than invented as 0.
	PriceInput      *float64 `toml:"price_input,omitempty"`
	PriceOutput     *float64 `toml:"price_output,omitempty"`
	PriceCacheRead  *float64 `toml:"price_cache_read,omitempty"`
	PriceCacheWrite *float64 `toml:"price_cache_write,omitempty"`
}

// Pricing holds the resolved per-token-class rates for a model in US dollars per
// million tokens. Configured reports whether ANY rate was set; when
// false the model is unpriced and Cost returns priced=false so callers display
// cost as unknown ("—") rather than 0.
type Pricing struct {
	Input      float64 // $/Mtok fresh input
	Output     float64 // $/Mtok output
	CacheRead  float64 // $/Mtok cache read
	CacheWrite float64 // $/Mtok cache write
	Configured bool
}

// Pricing resolves the model's pricing fields into a Pricing value. Configured
// is true if at least one of the four rate fields is set; unset (nil) fields
// leave the corresponding rate at 0.
func (m Model) Pricing() Pricing {
	var p Pricing
	if m.PriceInput != nil {
		p.Input = *m.PriceInput
		p.Configured = true
	}
	if m.PriceOutput != nil {
		p.Output = *m.PriceOutput
		p.Configured = true
	}
	if m.PriceCacheRead != nil {
		p.CacheRead = *m.PriceCacheRead
		p.Configured = true
	}
	if m.PriceCacheWrite != nil {
		p.CacheWrite = *m.PriceCacheWrite
		p.Configured = true
	}
	return p
}

// EffectivePricing resolves the pricing actually used for cost estimates:
// explicit config pricing when any price_* field is set, otherwise the
// built-in default table for well-known Anthropic/OpenAI model ids
// (DefaultPricing), otherwise unpriced. Config always wins so hard-coded
// estimates can be corrected without a code change.
func (m Model) EffectivePricing() Pricing {
	if p := m.Pricing(); p.Configured {
		return p
	}
	// Subscription (OAuth) usage is prepaid — pricing it at API-key rates would
	// invent spend that never happened, so
	// the built-in default table is skipped and the model is unpriced unless
	// the config sets explicit price_* rates.
	if m.Auth == "oauth" {
		return Pricing{}
	}
	if p, ok := DefaultPricing(m.Backend, m.Model); ok {
		return p
	}
	return Pricing{}
}

// Cost returns the dollar cost of a usage breakdown under this pricing, and
// whether it could be priced. cost = Σ(tokens_class × rate_class) / 1e6 (rates
// are $/Mtok). When pricing is not configured, priced is false and callers
// should display cost as unknown ("—") rather than 0 — the feature must never
// invent numbers.
func (p Pricing) Cost(u event.Usage) (cost float64, priced bool) {
	if !p.Configured {
		return 0, false
	}
	cost = (float64(u.Input)*p.Input +
		float64(u.Output)*p.Output +
		float64(u.CacheRead)*p.CacheRead +
		float64(u.CacheWrite)*p.CacheWrite) / 1e6
	return cost, true
}

// ErrModelDisabled identifies attempts to select or construct a configured model
// that is temporarily unavailable.
var ErrModelDisabled = errors.New("model is disabled")

// Validate checks a single model record for the minimum fields Build needs. It
// is used by the runtime CRUD path (Registry.UpsertModel) before a model is
// admitted to the live config. name is the logical model name the record is
// stored under; an empty name, empty backend model id, or unsupported backend
// are rejected (the accepted backends mirror Build's switch).
func (m Model) Validate(name string) error {
	if name == "" {
		return errors.New("model name is required")
	}
	if m.Model == "" {
		return fmt.Errorf("model %q: model id is required", name)
	}
	switch m.Backend {
	case "anthropic", "openai", "openai-compatible", "glm", "gemini", "ollama":
	default:
		return fmt.Errorf("model %q: unsupported backend %q", name, m.Backend)
	}
	if err := m.validateContext(name); err != nil {
		return err
	}
	if err := m.validateThinkingLevels(name); err != nil {
		return err
	}
	return m.validateAuth(name)
}

func (m Model) validateThinkingLevels(name string) error {
	for _, level := range m.ThinkingLevels {
		if !validThinkingLevel(level) {
			return fmt.Errorf("model %q: unknown thinking level %q in thinking_levels", name, level)
		}
	}
	return nil
}

func (m Model) validateContext(name string) error {
	if m.ContextWindow < 0 {
		return fmt.Errorf("model %q: context_window must be non-negative", name)
	}
	if m.ContextSafeFraction < 0 || m.ContextSafeFraction > 1 {
		return fmt.Errorf("model %q: context_safe_fraction must be between 0 and 1", name)
	}
	return nil
}

// validateAuth checks the credential-mechanism field. Shared by load-time
// validation and the runtime CRUD path so a mistyped auth value is rejected
// early instead of silently falling back to api-key behavior in Build.
func (m Model) validateAuth(name string) error {
	switch m.Auth {
	case "", "api-key":
	case "oauth":
		if m.Backend != "anthropic" && m.Backend != "openai" && m.Backend != "gemini" {
			return fmt.Errorf("model %q: auth = \"oauth\" is only supported by the anthropic, openai and gemini backends (got %q)", name, m.Backend)
		}
	default:
		return fmt.Errorf("model %q: unsupported auth %q (want \"api-key\" or \"oauth\")", name, m.Auth)
	}
	if m.Subscription != "" {
		if m.Auth != "oauth" {
			return fmt.Errorf("model %q: subscription requires auth = \"oauth\"", name)
		}
		if err := anthropicauth.ValidateAccountID(m.Subscription); err != nil {
			return fmt.Errorf("model %q: subscription: %w", name, err)
		}
	}
	return nil
}

// Thinking carries the resolved per-model reasoning settings the engine plumbs
// into gollama.RequestOptions. An empty Thinking field means reasoning is off
// (Effort/ThinkingDisplay are then irrelevant to the request).
type Thinking struct {
	Thinking        string
	Effort          string
	ThinkingDisplay string
}

// Default reasoning settings applied when a model leaves them unset. This is an
// agentic coding harness, so reasoning-on is the desired default.
const (
	defaultThinking        = "adaptive"
	defaultEffort          = "high"
	defaultThinkingDisplay = "summarized"
)

// DefaultMaxTokens is the default per-turn output token cap (plumbed to
// gollama.Options.MaxTokens). It is deliberately large because extended-thinking
// budgets are drawn from this same allowance: a small cap can be entirely
// consumed by a reasoning block, cutting the turn off before the model emits any
// tool call. 64000 is the largest cap every discoverable Claude model accepts
// (the 4.5 generation stops at 64K; Opus 4.6+ and Fable allow 128K, settable via
// max_tokens). Used as the shared default across the config default, the
// daemon options, and the CLI flag default so they stay consistent.
const DefaultMaxTokens = 64000

// DefaultContextSafeFraction leaves headroom for the next model output and for
// the estimator's tokenizer-independent approximation.
const DefaultContextSafeFraction = 0.80

// ContextBudget returns the effective input context window and safe fraction.
// Explicit configuration wins; conservative built-ins cover known model families.
// An unknown model with no configured window returns window=0, disabling
// pressure-based rollover while retaining error recovery.
func (m Model) ContextBudget() (window int, safeFraction float64) {
	window = m.ContextWindow
	if window == 0 {
		window = knownContextWindow(m.Backend, m.Model)
	}
	safeFraction = m.ContextSafeFraction
	if safeFraction == 0 {
		safeFraction = DefaultContextSafeFraction
	}
	return window, safeFraction
}

func knownContextWindow(backend, model string) int {
	backend = strings.ToLower(strings.TrimSpace(backend))
	model = strings.ToLower(strings.TrimSpace(model))
	switch backend {
	case "anthropic":
		if strings.HasPrefix(model, "claude-") {
			return claudeContextWindow(model)
		}
	case "openai":
		switch {
		case knownModelPrefix(model, "gpt-5"), knownModelPrefix(model, "gpt-6"):
			// GPT-6's published window is unconfirmed and may be larger; use a
			// conservative budget. context_window in ycc.toml overrides this.
			return 400000
		case knownModelPrefix(model, "o1"), knownModelPrefix(model, "o3"), knownModelPrefix(model, "o4"):
			return 200000
		}
	case "gemini":
		if knownModelPrefix(model, "gemini-4") || knownModelPrefix(model, "gemini-3") {
			return 1048576
		}
	}
	return 0
}

func knownModelPrefix(model, prefix string) bool {
	return model == prefix || strings.HasPrefix(model, prefix+"-") || strings.HasPrefix(model, prefix+".")
}

// claudeContextWindow follows Anthropic's published model table: the Fable and
// Mythos lines, every 5.x or later model, and Opus/Sonnet 4.6+ take 1M input
// tokens; older ids (including "claude-3-5-sonnet-…" and dated snapshots such
// as "claude-sonnet-4-20250514") take 200K.
func claudeContextWindow(model string) int {
	parts := strings.Split(strings.TrimPrefix(model, "claude-"), "-")
	if len(parts) < 2 {
		return 200000
	}
	line := parts[0]
	if line == "fable" || line == "mythos" {
		return 1000000
	}
	if _, err := strconv.Atoi(line); err == nil {
		return 200000 // old "claude-<major>-<minor>-<line>" naming
	}
	major, err := strconv.Atoi(parts[1])
	if err != nil {
		return 200000
	}
	minor := 0
	if len(parts) > 2 {
		// A dated snapshot puts YYYYMMDD where the minor version would be.
		if n, err := strconv.Atoi(parts[2]); err == nil && n < 100 {
			minor = n
		}
	}
	if major >= 5 || (major == 4 && minor >= 6) {
		return 1000000
	}
	return 200000
}

// ResolveThinking fills in defaults for unset fields and normalizes the
// "off"/disabled cases. A model that does not opt out gets adaptive thinking at
// high effort with summarized display; thinking = "off" (or "none"/"disabled")
// turns reasoning off entirely (empty Thinking on the returned struct).
func (m Model) ResolveThinking() Thinking {
	think := m.Thinking
	if think == "" {
		think = defaultThinking
	}
	switch think {
	case "off", "none", "disabled", "false":
		return Thinking{} // reasoning disabled
	}
	effort := m.Effort
	if effort == "" {
		effort = defaultEffort
	}
	if m.Backend == "gemini" {
		// Gemini rejects a thinkingLevel the model lacks with a 400 instead of
		// degrading, so even a saved effort is clamped for this backend.
		effort = ClampThinkingLevel(m.SupportedThinkingLevels(), effort)
	}
	display := m.ThinkingDisplay
	if display == "" {
		display = defaultThinkingDisplay
	}
	return Thinking{Thinking: think, Effort: effort, ThinkingDisplay: display}
}

// Roles assigns logical model names to workflow roles.
type Roles struct {
	Coordinator string   `toml:"coordinator"`
	Implementer string   `toml:"implementer"`
	Reviewers   []string `toml:"reviewers,omitempty"`
	// Presets optionally binds an opening-prompt preset to the logical model used
	// by that session's coordinator. Bindings are resolved at session start rather
	// than validated here so a stale/unknown model can degrade to the default.
	Presets map[string]string `toml:"presets,omitempty"`
}

// Role name constants for per-role lookups.
const (
	RoleCoordinator = "coordinator"
	RoleImplementer = "implementer"
	RoleReviewers   = "reviewers"
)

// ThinkingLevelScale is the single-knob reasoning scale, lowest first.
var ThinkingLevelScale = []string{"off", "low", "medium", "high", "xhigh", "max"}

// validThinkingLevel reports whether s is an allowed single-knob thinking level.
func validThinkingLevel(s string) bool {
	return thinkingLevelIndex(s) >= 0
}

func thinkingLevelIndex(s string) int {
	for i, level := range ThinkingLevelScale {
		if level == s {
			return i
		}
	}
	return -1
}

// backendThinkingLevels lists the levels a backend applies as distinct
// settings. OpenAI-style backends omit "off" (it omits reasoning_effort, so the
// model uses its own default effort) and "max" (clamped to xhigh by the
// transport); generic OpenAI-compatible servers get the standard
// low/medium/high set. Gemini maps levels onto thinkingLevel and cannot turn
// thinking off; models other than Neon reject XHIGH. Ollama only switches
// thinking on or off.
func backendThinkingLevels(m Model) []string {
	switch m.Backend {
	case "openai":
		return []string{"low", "medium", "high", "xhigh"}
	case "gemini":
		if knownModelPrefix(strings.TrimPrefix(strings.ToLower(m.Model), "models/"), "gemini-4-neon") {
			return []string{"low", "medium", "high", "xhigh"}
		}
		return []string{"low", "medium", "high"}
	case "openai-compatible", "glm":
		return []string{"low", "medium", "high"}
	case "ollama":
		return []string{"off", "high"}
	default:
		return append([]string(nil), ThinkingLevelScale...)
	}
}

// SupportedThinkingLevels returns the levels offered for this model in scale
// order: the thinking_levels override when set, otherwise the backend default.
func (m Model) SupportedThinkingLevels() []string {
	if len(m.ThinkingLevels) == 0 {
		return backendThinkingLevels(m)
	}
	var out []string
	for _, level := range ThinkingLevelScale {
		if slices.Contains(m.ThinkingLevels, level) {
			out = append(out, level)
		}
	}
	return out
}

// ClampThinkingLevel maps level onto supported. A supported level is kept.
// "off" becomes the lowest supported level. Any other level becomes the nearest
// supported level other than "off" (ties toward the higher level), or "off"
// when that is the only choice. An empty supported list keeps level.
func ClampThinkingLevel(supported []string, level string) string {
	if len(supported) == 0 || slices.Contains(supported, level) {
		return level
	}
	want := thinkingLevelIndex(level)
	if want < 0 {
		return level
	}
	if level == "off" {
		best := ""
		for _, s := range supported {
			if i := thinkingLevelIndex(s); i >= 0 && (best == "" || i < thinkingLevelIndex(best)) {
				best = s
			}
		}
		if best == "" {
			return level
		}
		return best
	}
	best, bestDist := "", 0
	for _, s := range supported {
		i := thinkingLevelIndex(s)
		if i <= 0 {
			continue
		}
		dist := i - want
		if dist < 0 {
			dist = -dist
		}
		if best == "" || dist < bestDist || (dist == bestDist && i > thinkingLevelIndex(best)) {
			best, bestDist = s, dist
		}
	}
	if best == "" {
		return supported[0]
	}
	return best
}

// isSelfReviewStrategy reports whether a review tier's strategy means the
// coordinator reviews the change itself (no separate reviewer agent).
func isSelfReviewStrategy(s string) bool {
	switch s {
	case "coordinator", "self", "self-review":
		return true
	default:
		return false
	}
}

// validReviewStrategy reports whether s is a recognized review strategy. The
// empty string is valid and means the default ("agents").
func validReviewStrategy(s string) bool {
	switch s {
	case "", "agents":
		return true
	default:
		return isSelfReviewStrategy(s)
	}
}

const defaultReviewTier = "standard"

// builtinReviewTiers names the canonical tiers that always exist regardless of
// config. Legacy names remain accepted as aliases, but are never listed.
var builtinReviewTiers = map[string]bool{
	"self-review": true, "standard": true, "comprehensive": true,
}

var legacyReviewTierAliases = map[string]string{
	"simple":       "self-review",
	"single-opus":  "standard",
	"high-powered": "comprehensive",
}

// canonicalReviewTierName maps names used by older installations onto the
// canonical built-in names. Custom tier names pass through unchanged.
func canonicalReviewTierName(name string) string {
	if canonical, ok := legacyReviewTierAliases[name]; ok {
		return canonical
	}
	return name
}

// legacyReviewTierName returns the old alias for a canonical built-in name.
func legacyReviewTierName(name string) string {
	for legacy, canonical := range legacyReviewTierAliases {
		if canonical == name {
			return legacy
		}
	}
	return ""
}

// configuredReviewTier reports whether a canonical effective tier has an
// explicit entry, either under its canonical name or a legacy alias.
func configuredReviewTier(tiers map[string]ReviewTier, name string) bool {
	if _, ok := tiers[name]; ok {
		return true
	}
	legacy := legacyReviewTierName(name)
	_, ok := tiers[legacy]
	return legacy != "" && ok
}

// builtinTierDescriptions is the "when to pick me" guidance shown to the
// coordinator for the built-in tiers. A configured tier may set its own
// description; one that overrides a built-in name inherits this text when it
// leaves description empty.
var builtinTierDescriptions = map[string]string{
	"self-review":   "you, the coordinator, review the change yourself — NO reviewer agent is spawned; only for tiny, low-risk changes",
	"standard":      "one reviewer; the sensible default for ordinary changes",
	"comprehensive": "all configured reviewers run in parallel — for large, risky, security-sensitive, or hard-to-reverse changes",
}

// effectiveReviewTiers returns the canonical built-in tiers overlaid with any
// configured tiers, plus the canonical effective default tier name. Legacy
// built-in names act as aliases and remain hidden from listings. If both a
// canonical override and its legacy alias exist, the canonical entry wins.
// Caller must hold the registry lock when invoked via the Registry.
func (c *Config) effectiveReviewTiers() (map[string]ReviewTier, string) {
	revs := append([]string(nil), c.Roles.Reviewers...)
	if len(revs) == 0 && c.Roles.Coordinator != "" {
		revs = []string{c.Roles.Coordinator}
	}
	standard := append([]string(nil), revs...)
	if len(standard) > 1 {
		standard = standard[:1]
	}
	tiers := map[string]ReviewTier{
		"self-review":   {Strategy: "coordinator"},
		"standard":      {Strategy: "agents", Models: standard},
		"comprehensive": {Strategy: "agents", Models: append([]string(nil), revs...)},
	}
	// Apply legacy overrides first so an explicitly canonical entry wins below.
	for name, t := range c.Reviews.Tiers {
		canonical := canonicalReviewTierName(name)
		if canonical != name {
			tiers[canonical] = t
		}
	}
	for name, t := range c.Reviews.Tiers {
		if canonicalReviewTierName(name) == name {
			tiers[name] = t
		}
	}
	// A tier with no description of its own inherits the built-in blurb for its
	// canonical name (custom tiers simply have none unless configured).
	for name, t := range tiers {
		if t.Description == "" {
			t.Description = builtinTierDescriptions[name]
			tiers[name] = t
		}
	}
	def := defaultReviewTier
	if c.Reviews.Default != "" {
		def = canonicalReviewTierName(c.Reviews.Default)
	}
	return tiers, def
}

// ReviewTierResolved is the effective tier a coordinator review should use.
type ReviewTierResolved struct {
	Name        string             // effective tier name actually used
	Description string             // "when to pick me" guidance (config or built-in)
	SelfReview  bool               // coordinator self-reviews; no reviewer agents
	Reviewers   []ResolvedReviewer // the reviewer fan-out (model + label + focus prompt)
	Fallback    bool               // requested tier was unknown and we degraded to the default
}

// ResolvedReviewer is one reviewer slot of a resolved tier: which logical model
// reviews, under which (unique) label, with what extra focus prompt and optional
// per-reviewer reasoning level.
type ResolvedReviewer struct {
	Label    string // unique within the tier; defaults to Model; labels the actor "reviewer:<label>"
	Model    string // logical model name from [models.X]
	Prompt   string // extra focus guidance appended to the reviewer system prompt
	Thinking string // optional per-reviewer reasoning level (off|low|…|max); "" => role/model default
}

// Reviewer is one configured reviewer slot inside a review tier.
// It lets a tier task a specific logical model with a specific review focus
// ("conciseness and readability", "performance characteristics", …) instead of
// running the same generic review N times:
//
//	[[reviews.tiers.comprehensive.reviewers]]
//	name = "readability"
//	model = "claude"
//	prompt = "Focus on conciseness, naming, and code readability."
type Reviewer struct {
	Name     string `toml:"name,omitempty"`     // label; defaults to Model
	Model    string `toml:"model"`              // logical model name
	Prompt   string `toml:"prompt,omitempty"`   // extra focus guidance for this reviewer
	Thinking string `toml:"thinking,omitempty"` // optional per-reviewer reasoning level
}

// ReviewTier is one configurable review intensity tier. Strategy
// "agents" (the default when empty) spawns reviewer subagents — either one per
// logical model in Models (the shorthand) or one per entry in Reviewers (the
// long form, which additionally carries a per-reviewer focus prompt);
// "coordinator" (aliases "self"/"self-review") means the coordinator reviews the
// change itself with no separate reviewer agent. Prompt is extra guidance given
// to EVERY reviewer of the tier, and Description tells the coordinator when to
// pick this tier.
type ReviewTier struct {
	Strategy    string     `toml:"strategy,omitempty"`
	Description string     `toml:"description,omitempty"`
	Models      []string   `toml:"models,omitempty"`
	Prompt      string     `toml:"prompt,omitempty"`
	Reviewers   []Reviewer `toml:"reviewers,omitempty"`
}

// reviewerEntries returns the tier's reviewer slots, expanding the Models
// shorthand when the long form is absent.
func (t ReviewTier) reviewerEntries() []Reviewer {
	if len(t.Reviewers) > 0 {
		return t.Reviewers
	}
	out := make([]Reviewer, 0, len(t.Models))
	for _, m := range t.Models {
		out = append(out, Reviewer{Model: m})
	}
	return out
}

// resolveReviewers turns the tier's reviewer slots into resolved reviewers:
// labels defaulted to the model name and made unique (a tier may run the same
// model twice under different focuses), and the tier-wide prompt combined with
// each reviewer's own focus prompt.
func (t ReviewTier) resolveReviewers() []ResolvedReviewer {
	entries := t.reviewerEntries()
	seen := map[string]int{}
	out := make([]ResolvedReviewer, 0, len(entries))
	for _, e := range entries {
		model := strings.TrimSpace(e.Model)
		if model == "" {
			continue
		}
		label := strings.TrimSpace(e.Name)
		if label == "" {
			label = model
		}
		seen[label]++
		if n := seen[label]; n > 1 {
			label = fmt.Sprintf("%s#%d", label, n)
		}
		out = append(out, ResolvedReviewer{
			Label:    label,
			Model:    model,
			Prompt:   joinPrompts(t.Prompt, e.Prompt),
			Thinking: strings.TrimSpace(e.Thinking),
		})
	}
	return out
}

// joinPrompts combines the tier-wide reviewer prompt with a per-reviewer focus
// prompt, dropping empties.
func joinPrompts(tier, reviewer string) string {
	tier, reviewer = strings.TrimSpace(tier), strings.TrimSpace(reviewer)
	switch {
	case tier == "":
		return reviewer
	case reviewer == "":
		return tier
	default:
		return tier + "\n\n" + reviewer
	}
}

// Reviews configures the named review tiers and the default tier. The
// built-in tiers (self-review, standard, comprehensive) always exist; entries
// here add new tiers or override the built-ins. The legacy names simple,
// single-opus, and high-powered are accepted as aliases.
type Reviews struct {
	Default string                `toml:"default"`
	Tiers   map[string]ReviewTier `toml:"tiers,omitempty"`
	// MaxRounds is the review-round circuit breaker's limit: after this many
	// review rounds of a task without acceptance, a work session must record a
	// review_decision before another round. Unset (0) means
	// DefaultReviewMaxRounds; a negative value disables the breaker.
	MaxRounds int `toml:"max_rounds,omitempty"`
}

// DefaultReviewMaxRounds is the review-round limit when reviews.max_rounds is
// unset.
const DefaultReviewMaxRounds = 3

// Config is the whole ycc configuration.
type Config struct {
	Models    map[string]Model `toml:"models"`
	Roles     Roles            `toml:"roles"`
	Reviews   Reviews          `toml:"reviews,omitempty"`
	MaxTokens int              `toml:"max_tokens"`
	// MaxTurns caps the number of tool-call turns in a single engine Run as a
	// runaway/cost backstop. 0 means "use the engine's high default" (see
	// engine.defaultMaxTurns). It sits beside max_tokens in the config.
	//
	// Raising this lets a run accumulate more context, so a very high value can
	// hit the model's context-window limit before the turn limit.
	MaxTurns int `toml:"max_turns"`
	// GC configures automatic reclamation of idle sessions and on-disk session
	// logs. All fields default to 0 (disabled) — conservative by
	// default so nothing is reaped or pruned unless explicitly opted in.
	GC GC `toml:"gc,omitempty"`
	// Memory configures project-memory maintenance.
	Memory Memory `toml:"memory,omitempty"`
	// Backlog configures daemon-wide backlog maintenance.
	Backlog Backlog `toml:"backlog,omitempty"`
	// Budget configures optional spend caps that turn the existing usage/cost
	// telemetry into an enforced guard. All fields
	// default to 0 (unlimited) — absent config preserves today's behaviour.
	Budget Budget `toml:"budget,omitempty"`
	// WriteRoots lists extra trusted writable roots OUTSIDE the workspace that
	// the Write/Edit tools may target (e.g. sibling projects the agent should
	// be able to modify). Reads are unrestricted (any path); writes default to
	// the workspace only and these extend that guardrail. The obsolete read_roots
	// option is accepted but ignored because reads are unrestricted.
	WriteRoots []string `toml:"write_roots,omitempty"`
	// Notify configures the daemon-side push notifier: a best-effort,
	// async webhook (ntfy.sh-compatible) that reaches out when an agent needs the
	// user — questions, idle-with-report, errors, work-loop digests, and blocked
	// implementers. Absent (empty URL) = disabled.
	Notify Notify `toml:"notify,omitempty"`
	// Publish configures the share server project files are published to
	// (docs/design/publishing.md). Absent (empty URL) = publishing disabled.
	Publish Publish `toml:"publish,omitempty"`
	// Retry configures automatic retry of transient LLM API failures. All fields
	// default to 0 (unset), so an absent [retry] block keeps the engine default.
	Retry Retry `toml:"retry,omitempty"`
	// Transport bounds provider HTTP turns independently of session cancellation.
	Transport Transport `toml:"transport,omitempty"`
	// Work configures the work-mode implementation pipeline. An absent
	// [work] block keeps the default "direct" behaviour.
	Work Work `toml:"work,omitempty"`
	// Integration configures how completed workstreams are integrated: base branch,
	// auto/gate/manual mode, verify command, history strategy, and parallelism cap.
	Integration Integration `toml:"integration,omitempty"`
	// Worktree configures bootstrap steps for newly-created linked worktrees. A
	// project-tree ycc.toml [worktree] block takes precedence over this daemon
	// configuration.
	Worktree Worktree `toml:"worktree,omitempty"`
	// Subscriptions configures named OAuth subscription accounts per provider
	// ([subscriptions.<provider>.<id>]). Credentials live in secrets.json.
	Subscriptions map[string]map[string]SubscriptionAccount `toml:"subscriptions,omitempty"`
}

// SubscriptionAccount configures one named OAuth subscription account in
// ycc.toml under [subscriptions.<provider>.<id>]. Credentials live in secrets.json.
// Priority orders pool routing (higher first; 0 is default; equal priorities
// round-robin). Limits are percentages of the provider's 7-day allowance; 0
// means unset.
type SubscriptionAccount struct {
	Label    string `toml:"label,omitempty"`
	Disabled bool   `toml:"disabled,omitempty"`
	// Priority orders pool selection (higher used first; 0 is default).
	Priority int `toml:"priority,omitempty"`
	// SoftLimit stops new sessions from being assigned to the account.
	SoftLimit Percent `toml:"soft_limit,omitempty"`
	// HardLimit moves even already-assigned sessions to another account.
	HardLimit Percent `toml:"hard_limit,omitempty"`
}

// Percent is a float64 that also decodes from a TOML integer ("80"), which
// the TOML decoder otherwise refuses for float fields.
type Percent float64

func (p *Percent) UnmarshalText(text []byte) error {
	v, err := strconv.ParseFloat(string(text), 64)
	if err != nil {
		return fmt.Errorf("invalid percentage %q", text)
	}
	*p = Percent(v)
	return nil
}

// Integration configures workstream integration into a repository base branch.
type Integration struct {
	Base string `toml:"base,omitempty"`
	// Mode controls readiness handling: auto (default), gate, or manual. Auto
	// requires Verify and currently requires Strategy rebase-ff; otherwise it
	// safely degrades to gate.
	Mode string `toml:"mode,omitempty"`
	// Verify is the shell command run in a rebased worktree before auto-integration.
	Verify string `toml:"verify,omitempty"`
	// Strategy selects the history shape. The queue currently executes only
	// rebase-ff; squash and merge-no-ff are accepted for gated/manual workflows.
	Strategy string `toml:"strategy,omitempty"`
	// MaxParallel caps active workstreams per project; zero means unlimited.
	MaxParallel int `toml:"max_parallel,omitempty"`
	// AgentAttempts bounds integrate-mode recovery sessions after a conflicted
	// rebase or red verify. Nil defaults to one; zero disables agent recovery.
	AgentAttempts *int `toml:"agent_attempts,omitempty"`
}

// Worktree configures bootstrap of a newly-created linked worktree. Copy and
// Link contain workspace-relative paths in the primary tree, Setup commands run
// sequentially in the new tree, and Env is supplied to setup and agent shells.
type Worktree struct {
	Copy                []string          `toml:"copy,omitempty"`
	Link                []string          `toml:"link,omitempty"`
	Setup               []string          `toml:"setup,omitempty"`
	Env                 map[string]string `toml:"env,omitempty"`
	SetupTimeoutSeconds int               `toml:"setup_timeout_seconds,omitempty"`
}

// Work selects direct implementation (default) or an explicit delegated
// implementer. Both strategies retain the independent reviewer pipeline.
type Work struct {
	Implementation string `toml:"implementation,omitempty"` // "" | "delegate" | "direct"
}

// Implementation constants for Work.Implementation.
const (
	ImplementationDelegate = "delegate"
	ImplementationDirect   = "direct"
)

// ResolvedImplementation defaults an unset strategy to direct implementation.
func (w Work) ResolvedImplementation() string {
	if w.Implementation == "" {
		return ImplementationDirect
	}
	return w.Implementation
}

// Retry configures loop-level retry of transient LLM API failures. Each field
// is 0 when unset, meaning "keep the engine default
// for that field" (see engine.DefaultRetryPolicy). MaxAttempts is the total
// number of attempts including the first; MaxAttempts = 1 disables retry
// entirely. BaseDelayMS is the first backoff step (milliseconds) and doubles
// each attempt; MaxDelayMS caps it.
type Retry struct {
	MaxAttempts        int `toml:"max_attempts,omitempty"`
	BaseDelayMS        int `toml:"base_delay_ms,omitempty"`
	MaxDelayMS         int `toml:"max_delay_ms,omitempty"`
	MaxRetryAfterMS    int `toml:"max_retry_after_ms,omitempty"`
	MaxTotalWaitMS     int `toml:"max_total_wait_ms,omitempty"`
	PartialMaxAttempts int `toml:"partial_max_attempts,omitempty"`
}

// Transport settings are optional; nil keeps llmhttp defaults, explicit zero
// disables the corresponding limit. Durations are seconds.
type Transport struct {
	ResponseHeaderSeconds *int `toml:"response_header_seconds,omitempty"`
	StreamIdleSeconds     *int `toml:"stream_idle_seconds,omitempty"`
	TotalTimeoutSeconds   *int `toml:"total_timeout_seconds,omitempty"`
}

// GC configures the background session reaper. IntervalSeconds sets
// how often the reaper runs (0 => a sensible default). IdleTimeoutMinutes stops
// sessions that have been idle (idle status, no pending question, not paused) for
// that long; 0 disables idle reaping. LogRetentionDays prunes on-disk session
// logs older than that many days; 0 disables pruning. Log pruning is OFF by
// default because those logs back the durable session index / history + reopen
// view — enabling it discards logs a user could reopen.
type GC struct {
	IntervalSeconds    int `toml:"interval_seconds,omitempty"`
	IdleTimeoutMinutes int `toml:"idle_timeout_minutes,omitempty"`
	LogRetentionDays   int `toml:"log_retention_days,omitempty"`
}

// Memory configures project-memory (memory.md) maintenance. AutoGroom, on by
// default, lets the daemon start an unattended memory-groom session (with the
// memory-groom preset binding, else the default coordinator) when a project's
// active prompt memory crosses its soft budget. Set auto_groom = false to leave
// grooming entirely to users.
type Memory struct {
	AutoGroom *bool `toml:"auto_groom,omitempty"`
}

// Backlog configures backlog maintenance. AutoGroom, on by default, lets the
// daemon start unattended backlog-groom sessions after enough backlog churn;
// false disables them for every project (a project can also opt out with
// [backlog] auto_groom = false in its .ycc/config.toml).
type Backlog struct {
	AutoGroom *bool `toml:"auto_groom,omitempty"`
}

// Budget configures optional spend caps. Session and unattended work-loop caps
// are enforced daemon-side at safe checkpoints. Every field defaults to 0 meaning
// "unlimited" so an absent [budget] block preserves the current no-ceiling
// behaviour. Cost caps are in US dollars; token caps count total tokens. A model
// with no configured pricing contributes tokens but no dollars, so it can
// only ever breach a token cap — never an invented-dollars cost cap.
type Budget struct {
	SessionCost   float64 `toml:"session_cost,omitempty"`   // $ cap per session (0 = unlimited)
	SessionTokens int64   `toml:"session_tokens,omitempty"` // total-token cap per session (0 = unlimited)
	LoopCost      float64 `toml:"loop_cost,omitempty"`      // $ cap per work-loop run (0 = unlimited)
	LoopTokens    int64   `toml:"loop_tokens,omitempty"`    // total-token cap per work-loop run (0 = unlimited)
}

// Notify configures the daemon-side push notifier. URL is the webhook
// endpoint (e.g. https://ntfy.sh/mytopic); empty disables notifications entirely.
// Auth, when set, is sent verbatim as the Authorization request header (e.g.
// "Bearer tk_..."). Otherwise AuthEnv names an environment variable containing the
// header, keeping the credential out of committed config. Events optionally
// restricts which event kinds fire — an empty slice enables all kinds; a non-empty
// slice enables only the listed kinds (valid kinds: question, idle, error, digest,
// blocked, attention, merged, alert) so unattended-loop users can pick only the
// events they want. MuteProjects silences every kind for the named projects.
// APNs adds native iOS pushes to registered devices beside (or, with no URL,
// instead of) the webhook; Alertmanager enables the external alert intake.
type Notify struct {
	URL          string            `toml:"url,omitempty"`
	Auth         string            `toml:"auth,omitempty"`
	AuthEnv      string            `toml:"auth_env,omitempty"`
	Events       []string          `toml:"events,omitempty"`
	MuteProjects []string          `toml:"mute_projects,omitempty"`
	APNs         NotifyAPNs        `toml:"apns,omitempty"`
	Alertmanager NotifyAlertIntake `toml:"alertmanager,omitempty"`
}

// NotifyAPNs configures token-based Apple Push Notification service delivery.
// KeyEnv names the .p8 signing key (PEM, newlines optional), resolved like a
// model key_env: the environment first, then the machine-local secrets store.
// Topic is the app's bundle id.
type NotifyAPNs struct {
	KeyID  string `toml:"key_id,omitempty"`
	TeamID string `toml:"team_id,omitempty"`
	KeyEnv string `toml:"key_env,omitempty"`
	Topic  string `toml:"topic,omitempty"`
}

// DefaultAPNsTopic is the ycc iOS app's bundle id.
const DefaultAPNsTopic = "dev.ycc.Ycc"

// Enabled reports whether APNs delivery is configured.
func (a NotifyAPNs) Enabled() bool { return a.KeyEnv != "" }

// Key resolves the signing key; empty when unset.
func (a NotifyAPNs) Key() string { return resolveKey(Model{KeyEnv: a.KeyEnv}) }

// TopicOrDefault returns Topic, defaulting to the ycc app's bundle id.
func (a NotifyAPNs) TopicOrDefault() string {
	if a.Topic == "" {
		return DefaultAPNsTopic
	}
	return a.Topic
}

func (a NotifyAPNs) validate() error {
	if a == (NotifyAPNs{}) {
		return nil
	}
	if a.KeyEnv == "" || a.KeyID == "" || a.TeamID == "" {
		return fmt.Errorf("notify.apns: key_env, key_id and team_id are all required")
	}
	if err := credenv.ValidateKeyRef(a.KeyEnv); err != nil {
		return fmt.Errorf("notify.apns.key_env: %w", err)
	}
	return nil
}

// NotifyAlertIntake configures the authenticated Alertmanager webhook intake.
// TokenEnv names its bearer token, resolved like a model key_env; Project is the
// project alerts are attributed to when a request names none.
type NotifyAlertIntake struct {
	TokenEnv string `toml:"token_env,omitempty"`
	Project  string `toml:"project,omitempty"`
}

// Token resolves the intake's bearer token; empty when unset.
func (a NotifyAlertIntake) Token() string { return resolveKey(Model{KeyEnv: a.TokenEnv}) }

func (a NotifyAlertIntake) validate() error {
	if a.TokenEnv == "" {
		if a.Project != "" {
			return fmt.Errorf("notify.alertmanager: token_env is required when project is set")
		}
		return nil
	}
	if err := credenv.ValidateKeyRef(a.TokenEnv); err != nil {
		return fmt.Errorf("notify.alertmanager.token_env: %w", err)
	}
	return nil
}

// Publish names the share server ([publish]). URL is its base URL (empty
// disables publishing), Name the label clients show (defaulting to the URL's
// host), and TokenEnv the upload token's name, resolved like a model key_env.
type Publish struct {
	URL      string `toml:"url,omitempty"`
	Name     string `toml:"name,omitempty"`
	TokenEnv string `toml:"token_env,omitempty"`
}

// Token resolves the upload token: the environment first, then the
// machine-local secrets store. Empty when unset.
func (p Publish) Token() string {
	return resolveKey(Model{KeyEnv: p.TokenEnv})
}

func (p Publish) validate() error {
	if p.URL == "" {
		if p.Name != "" || p.TokenEnv != "" {
			return fmt.Errorf("publish: url is required when name or token_env is set")
		}
		return nil
	}
	u, err := url.Parse(p.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("publish.url: want an http(s) base URL, got %q", p.URL)
	}
	if err := credenv.ValidateCredentialURL(p.URL); err != nil {
		return fmt.Errorf("publish.url: %w", err)
	}
	if p.TokenEnv == "" {
		return fmt.Errorf("publish.token_env: required when publish.url is set")
	}
	if err := credenv.ValidateKeyRef(p.TokenEnv); err != nil {
		return fmt.Errorf("publish.token_env: %w", err)
	}
	return nil
}

// NotifyEventKinds is the set of valid notify.events entries. Kept
// here (not in internal/notify) so config validation has no dependency on the
// notifier package.
var NotifyEventKinds = map[string]bool{
	"question":  true,
	"idle":      true,
	"error":     true,
	"digest":    true,
	"blocked":   true,
	"attention": true,
	"merged":    true,
	"alert":     true,
}

// Load reads and validates a TOML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := toml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// LoadWorktree leniently reads only the [worktree] table from dir/ycc.toml.
// Unknown top-level configuration is intentionally ignored: project repositories
// may carry a partial bootstrap file even when the daemon's complete config lives
// elsewhere. Missing, malformed, and empty tables all return ok=false.
func LoadWorktree(dir string) (cfg Worktree, ok bool) {
	data, err := os.ReadFile(filepath.Join(dir, "ycc.toml"))
	if err != nil {
		return Worktree{}, false
	}
	var wrapper struct {
		Worktree Worktree `toml:"worktree"`
	}
	if err := toml.Unmarshal(data, &wrapper); err != nil {
		return Worktree{}, false
	}
	cfg = wrapper.Worktree
	if len(cfg.Copy) == 0 && len(cfg.Link) == 0 && len(cfg.Setup) == 0 && len(cfg.Env) == 0 && cfg.SetupTimeoutSeconds == 0 {
		return Worktree{}, false
	}
	return cfg, true
}

// Save validates c and writes it to path as private TOML that Load reads
// back to an equal *Config. Parent directories are created as private
// directories as needed. Model keys are persisted as key_env references only,
// though Notify.Auth may contain a credential. These local modes do not protect a
// project-local ycc.toml committed to git: committed config must use notify.auth_env,
// never an inline credential. Config discovery is workspace-first and single-file;
// an inline credential in user-global config is only an alternative when that file
// is the complete active config and no workspace ycc.toml shadows it. An invalid
// config is rejected before anything is written, so we never persist a
// config Load would reject.
func Save(path string, c *Config) error {
	if c == nil {
		return fmt.Errorf("config: cannot Save nil config")
	}
	if err := c.validate(); err != nil {
		return err
	}
	data, err := toml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create config dir %s: %w", dir, err)
		}
	}
	// WriteFile preserves an existing file's mode, so narrow a legacy file before
	// replacing its credential-bearing contents when possible. Repeat after the
	// write to assert the final mode. Chmod failures remain best-effort: unsupported
	// mode bits or ownership must not turn a successful config save into an error.
	_ = os.Chmod(path, 0o600)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

// DefaultAnthropic returns a single-backend config (one logical model "claude"
// used for every role) for the common case / daemon fallback when no config file
// is provided.
func DefaultAnthropic(baseURL, model, keyEnv string, maxTokens int) *Config {
	return &Config{
		Models: map[string]Model{
			"claude": {
				Backend: "anthropic", BaseURL: baseURL, Model: model, KeyEnv: keyEnv,
				// Carry the reasoning-on defaults explicitly so the no-config
				// single-backend path gets adaptive thinking + high effort too.
				Thinking: defaultThinking, Effort: defaultEffort, ThinkingDisplay: defaultThinkingDisplay,
			},
		},
		Roles:     Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
		MaxTokens: maxTokens,
	}
}

// validateReviewTier checks one configured review tier against the model set —
// shared between config-load validation and the runtime UpsertReviewTier path
// so a tier that would be rejected at load can never be written by an RPC.
func validateReviewTier(name string, t ReviewTier, models map[string]Model) error {
	if !validReviewStrategy(t.Strategy) {
		return fmt.Errorf("reviews.tiers.%s: unknown strategy %q", name, t.Strategy)
	}
	if isSelfReviewStrategy(t.Strategy) {
		return nil // models/reviewers are ignored for a coordinator self-review tier
	}
	if len(t.Models) > 0 && len(t.Reviewers) > 0 {
		return fmt.Errorf("reviews.tiers.%s: set either models or reviewers, not both", name)
	}
	for _, mdl := range t.Models {
		if _, ok := models[mdl]; !ok {
			return fmt.Errorf("reviews.tiers.%s: unknown model %q", name, mdl)
		}
	}
	for i, rv := range t.Reviewers {
		if strings.TrimSpace(rv.Model) == "" {
			return fmt.Errorf("reviews.tiers.%s: reviewer %d has no model", name, i+1)
		}
		if _, ok := models[rv.Model]; !ok {
			return fmt.Errorf("reviews.tiers.%s: unknown model %q", name, rv.Model)
		}
		if rv.Thinking != "" && !validThinkingLevel(rv.Thinking) {
			return fmt.Errorf("reviews.tiers.%s: reviewer %q: unknown thinking level %q", name, rv.Model, rv.Thinking)
		}
	}
	return nil
}

func reviewTierModelCounts(t ReviewTier) map[string]int {
	counts := make(map[string]int)
	if isSelfReviewStrategy(t.Strategy) {
		return counts
	}
	for _, name := range t.Models {
		counts[name]++
	}
	for _, reviewer := range t.Reviewers {
		counts[reviewer.Model]++
	}
	return counts
}

func (c *Config) validate() error {
	if c.Roles.Coordinator == "" || c.Roles.Implementer == "" {
		return fmt.Errorf("roles.coordinator and roles.implementer are required")
	}
	for _, name := range append([]string{c.Roles.Coordinator, c.Roles.Implementer}, c.Roles.Reviewers...) {
		if _, ok := c.Models[name]; !ok {
			return fmt.Errorf("role references unknown model %q", name)
		}
	}
	// Auth is checked at load time (not just Upsert) because Build would
	// otherwise silently treat a mistyped auth value as the api-key default.
	for name, m := range c.Models {
		if err := m.validateAuth(name); err != nil {
			return err
		}
		if err := m.validateContext(name); err != nil {
			return err
		}
		if err := m.validateThinkingLevels(name); err != nil {
			return err
		}
	}
	// Validate only the explicitly configured review tiers; the built-ins are
	// always valid. An unknown strategy, an agents-tier referencing an unknown
	// model, or a default naming no tier are configuration errors.
	for name, t := range c.Reviews.Tiers {
		if err := validateReviewTier(name, t, c.Models); err != nil {
			return err
		}
	}
	if c.Reviews.Default != "" {
		name := canonicalReviewTierName(c.Reviews.Default)
		if !configuredReviewTier(c.Reviews.Tiers, name) && !builtinReviewTiers[name] {
			return fmt.Errorf("reviews.default: unknown tier %q", c.Reviews.Default)
		}
	}
	for provider, accounts := range c.Subscriptions {
		for id, acct := range accounts {
			if err := validateSubscriptionAccount(provider, id, acct); err != nil {
				return err
			}
		}
	}
	if c.GC.IntervalSeconds < 0 || c.GC.IdleTimeoutMinutes < 0 || c.GC.LogRetentionDays < 0 {
		return fmt.Errorf("gc: interval_seconds, idle_timeout_minutes, and log_retention_days must be non-negative")
	}
	if c.Budget.SessionCost < 0 || c.Budget.SessionTokens < 0 || c.Budget.LoopCost < 0 || c.Budget.LoopTokens < 0 {
		return fmt.Errorf("budget: session_cost, session_tokens, loop_cost, and loop_tokens must be non-negative")
	}
	if err := c.Publish.validate(); err != nil {
		return err
	}
	for _, k := range c.Notify.Events {
		if !NotifyEventKinds[k] {
			return fmt.Errorf("notify.events: unknown event kind %q (valid: question, idle, error, digest, blocked, attention, merged, alert)", k)
		}
	}
	if err := c.Notify.APNs.validate(); err != nil {
		return err
	}
	if err := c.Notify.Alertmanager.validate(); err != nil {
		return err
	}
	switch c.Integration.Mode {
	case "", "auto", "gate", "manual":
	default:
		return fmt.Errorf("integration.mode: unknown value %q (want auto, gate, or manual)", c.Integration.Mode)
	}
	switch c.Integration.Strategy {
	case "", "rebase-ff", "squash", "merge-no-ff":
	default:
		return fmt.Errorf("integration.strategy: unknown value %q (want rebase-ff, squash, or merge-no-ff)", c.Integration.Strategy)
	}
	if c.Integration.MaxParallel < 0 {
		return fmt.Errorf("integration.max_parallel must be non-negative")
	}
	if c.Integration.AgentAttempts != nil && *c.Integration.AgentAttempts < 0 {
		return fmt.Errorf("integration.agent_attempts must be non-negative")
	}
	if c.Retry.MaxAttempts < 0 || c.Retry.BaseDelayMS < 0 || c.Retry.MaxDelayMS < 0 || c.Retry.PartialMaxAttempts < 0 || c.Retry.MaxRetryAfterMS < 0 || c.Retry.MaxTotalWaitMS < 0 {
		return fmt.Errorf("retry: attempts and delays must be non-negative")
	}
	if (c.Transport.ResponseHeaderSeconds != nil && *c.Transport.ResponseHeaderSeconds < 0) || (c.Transport.StreamIdleSeconds != nil && *c.Transport.StreamIdleSeconds < 0) || (c.Transport.TotalTimeoutSeconds != nil && *c.Transport.TotalTimeoutSeconds < 0) {
		return fmt.Errorf("transport: response_header_seconds, stream_idle_seconds and total_timeout_seconds must be non-negative")
	}
	if c.Retry.BaseDelayMS > 0 && c.Retry.MaxDelayMS > 0 && c.Retry.MaxDelayMS < c.Retry.BaseDelayMS {
		return fmt.Errorf("retry: max_delay_ms (%d) must be >= base_delay_ms (%d)", c.Retry.MaxDelayMS, c.Retry.BaseDelayMS)
	}
	if c.Worktree.SetupTimeoutSeconds < 0 {
		return fmt.Errorf("worktree.setup_timeout_seconds must be non-negative")
	}
	switch c.Work.Implementation {
	case "", ImplementationDelegate, ImplementationDirect:
	default:
		return fmt.Errorf("work.implementation: unknown value %q (want %q or %q)", c.Work.Implementation, ImplementationDelegate, ImplementationDirect)
	}
	return nil
}

// Registry builds backends from a Config. The config is mutable at runtime
// (UpsertModel/RemoveModel) so the settings overlay can add/edit/remove model
// backends without a daemon restart: because Build reads cfg.Models live on
// every call and the same *Registry is shared by every session, a mutation
// takes effect on the next Build/turn/spawn. All access to cfg is guarded by mu.
type Registry struct {
	mu   sync.RWMutex
	cfg  *Config
	path string // discovered config file path for persist=true (empty => cannot persist)
	// fallback: cfg is the built-in no-config fallback (see AdoptAnthropicLogin),
	// whose model was fallbackModel when the daemon started.
	fallback                bool
	fallbackModel           Model
	fallbackWorkspaceConfig string // higher-priority config path to recheck before adoption
	// edited: settings have been changed (and persisted) through this registry.
	edited bool

	// Subscription pool state (subscription_pool.go), guarded by subMu.
	subMu        sync.Mutex
	subPool      *subpool.Router
	subUsage     *subusage.Service
	authFailures map[string]authFailure
}

// NewRegistry returns a Registry over cfg.
func NewRegistry(cfg *Config) *Registry {
	if cfg != nil {
		for _, model := range cfg.Models {
			credenv.Register(model.KeyEnv)
		}
		credenv.Register(cfg.Publish.TokenEnv, cfg.Notify.AuthEnv, cfg.Notify.APNs.KeyEnv, cfg.Notify.Alertmanager.TokenEnv)
	}
	return &Registry{cfg: cfg}
}

// SetPath records the config file path used when a mutation is persisted
// (persist=true). It is set once at startup; an empty path disables persistence.
func (r *Registry) SetPath(p string) { r.path = p }

// MaxTokens returns the configured per-turn token cap (0 if unset).
func (r *Registry) MaxTokens() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.MaxTokens
}

// ContextBudget returns a logical model's effective input-context capacity and
// rollover fraction. Unknown names return the safe default with no known window.
func (r *Registry) ContextBudget(name string) (window int, safeFraction float64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.cfg.Models[name]
	if !ok {
		return 0, DefaultContextSafeFraction
	}
	return m.ContextBudget()
}

// MaxTurns returns the configured per-Run tool-call turn cap (0 if unset, in
// which case the engine applies its high default backstop).
func (r *Registry) MaxTurns() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.MaxTurns
}

// ReviewMaxRounds returns the review-round circuit breaker's limit
// (reviews.max_rounds, default DefaultReviewMaxRounds); 0 means disabled.
func (r *Registry) ReviewMaxRounds() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	switch n := r.cfg.Reviews.MaxRounds; {
	case n == 0:
		return DefaultReviewMaxRounds
	case n < 0:
		return 0
	default:
		return n
	}
}

// MemoryAutoGroom reports whether daemon-scheduled memory grooming is enabled
// (memory.auto_groom; default true).
func (r *Registry) MemoryAutoGroom() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Memory.AutoGroom == nil || *r.cfg.Memory.AutoGroom
}

// BacklogAutoGroom reports whether daemon-scheduled backlog grooming is enabled
// daemon-wide (backlog.auto_groom; default true).
func (r *Registry) BacklogAutoGroom() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Backlog.AutoGroom == nil || *r.cfg.Backlog.AutoGroom
}

// GC returns the configured GC interval, idle timeout, and log retention as
// durations (each zero when unset/disabled). Guarded by the registry lock like
// MaxTokens/MaxTurns.
func (r *Registry) GC() (interval, idleTimeout, logRetention time.Duration) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return time.Duration(r.cfg.GC.IntervalSeconds) * time.Second,
		time.Duration(r.cfg.GC.IdleTimeoutMinutes) * time.Minute,
		time.Duration(r.cfg.GC.LogRetentionDays) * 24 * time.Hour
}

// Budget returns the configured spend caps. Each field is
// zero when unset/unlimited. Guarded by the registry lock like GC/MaxTokens so a
// runtime config edit is picked up on the next check.
func (r *Registry) Budget() Budget {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Budget
}

// IntegrationBase returns the configured local branch to advance when a
// workstream is integrated. An empty value means to use the repository default.
func (r *Registry) IntegrationBase() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Integration.Base
}

// EffectiveAgentAttempts resolves the integrate-mode recovery limit. A missing
// setting defaults to one attempt; validation rejects negative explicit values.
func (i Integration) EffectiveAgentAttempts() int {
	if i.AgentAttempts == nil {
		return 1
	}
	if *i.AgentAttempts < 0 {
		return 0
	}
	return *i.AgentAttempts
}

// IntegrationConfig returns an isolated copy of the workstream integration settings.
func (r *Registry) IntegrationConfig() Integration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cfg := r.cfg.Integration
	if cfg.AgentAttempts != nil {
		attempts := *cfg.AgentAttempts
		cfg.AgentAttempts = &attempts
	}
	return cfg
}

// WorktreeConfig returns a deep copy of the daemon-level worktree bootstrap
// fallback. Project-tree ycc.toml resolution is performed by the session manager.
func (r *Registry) WorktreeConfig() Worktree {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cfg := r.cfg.Worktree
	cfg.Copy = append([]string(nil), cfg.Copy...)
	cfg.Link = append([]string(nil), cfg.Link...)
	cfg.Setup = append([]string(nil), cfg.Setup...)
	if cfg.Env != nil {
		cfg.Env = make(map[string]string, len(cfg.Env))
		for key, value := range r.cfg.Worktree.Env {
			cfg.Env[key] = value
		}
	}
	return cfg
}

// Notify returns the configured daemon-side push-notifier settings.
// An empty URL means notifications are disabled. Guarded by the registry lock like
// GC/Budget.
func (r *Registry) Notify() Notify {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Notify
}

// Publish returns the configured share server ([publish]); an empty URL means
// publishing is disabled.
func (r *Registry) Publish() Publish {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cfg == nil {
		return Publish{}
	}
	return r.cfg.Publish
}

// RetryPolicy starts from engine.DefaultRetryPolicy and overlays each nonzero
// [retry] config field, converting delays from milliseconds. Because the result
// always has MaxAttempts >= 1, a configured max_attempts = 1 truly disables retry
// (the loop's "zero value => default" fallback never kicks in). Guarded by the
// registry lock like MaxTokens/MaxTurns so a runtime config edit is picked up on
// the next loop build.
func (r *Registry) RetryPolicy() engine.RetryPolicy {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p := engine.DefaultRetryPolicy()
	if r.cfg.Retry.MaxAttempts > 0 {
		p.MaxAttempts = r.cfg.Retry.MaxAttempts
		// An explicit total-attempt budget is authoritative for every transient
		// class, including 429s; the smaller 429 cap is a default-policy guardrail.
		p.RateLimitMaxAttempts = 0
		p.PartialMaxAttempts = 0
	}
	if r.cfg.Retry.PartialMaxAttempts > 0 {
		p.PartialMaxAttempts = r.cfg.Retry.PartialMaxAttempts
	}
	if r.cfg.Retry.BaseDelayMS > 0 {
		p.BaseDelay = time.Duration(r.cfg.Retry.BaseDelayMS) * time.Millisecond
	}
	if r.cfg.Retry.MaxDelayMS > 0 {
		p.MaxDelay = time.Duration(r.cfg.Retry.MaxDelayMS) * time.Millisecond
	}
	if r.cfg.Retry.MaxRetryAfterMS > 0 {
		p.MaxRetryAfter = time.Duration(r.cfg.Retry.MaxRetryAfterMS) * time.Millisecond
	}
	if r.cfg.Retry.MaxTotalWaitMS > 0 {
		p.MaxTotalWait = time.Duration(r.cfg.Retry.MaxTotalWaitMS) * time.Millisecond
	}
	return p
}

// TransportPolicy resolves optional seconds-based limits for newly built clients.
func (r *Registry) TransportPolicy() llmhttp.Policy {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.transportPolicy()
}

// transportPolicy is called with the registry lock held.
func (r *Registry) transportPolicy() llmhttp.Policy {
	p := llmhttp.DefaultPolicy()
	if n := r.cfg.Transport.ResponseHeaderSeconds; n != nil {
		p.ResponseHeader = time.Duration(*n) * time.Second
	}
	if n := r.cfg.Transport.StreamIdleSeconds; n != nil {
		p.StreamIdle = time.Duration(*n) * time.Second
	}
	if n := r.cfg.Transport.TotalTimeoutSeconds; n != nil {
		p.Total = time.Duration(*n) * time.Second
	}
	return p
}

// WriteRoots returns a copy of the configured extra writable roots outside the
// workspace that the Write/Edit tools may target (e.g. sibling projects).
// Reads are unrestricted; this widens the write guardrail only.
func (r *Registry) WriteRoots() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.cfg.WriteRoots...)
}

// WorkImplementation returns the configured work-mode implementation strategy
// ("delegate" or "direct"), defaulting to "direct" when unset.
// Guarded by the registry lock so a runtime config edit is picked up on the next
// session build.
func (r *Registry) WorkImplementation() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Work.ResolvedImplementation()
}

// SetWorkImplementation updates the work-mode implementation strategy
// (work.implementation in ycc.toml) and persists it so the choice survives a
// restart. The value must be "delegate" or "direct". On a
// persist failure the change is reverted so the live config and the file never
// diverge.
func (r *Registry) SetWorkImplementation(impl string) error {
	switch impl {
	case ImplementationDelegate, ImplementationDirect:
	default:
		return fmt.Errorf("unknown work implementation %q (want %q or %q)", impl, ImplementationDelegate, ImplementationDirect)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.cfg.Work.Implementation
	r.cfg.Work.Implementation = impl
	if err := r.persistLocked(); err != nil {
		r.cfg.Work.Implementation = prev
		return err
	}
	return nil
}

// CoordinatorName / ImplementerName / ReviewerNames expose the role assignments.
func (r *Registry) CoordinatorName() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Roles.Coordinator
}
func (r *Registry) ImplementerName() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg.Roles.Implementer
}
func (r *Registry) ReviewerNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.cfg.Roles.Reviewers...)
}

// PresetModel returns the logical model bound to an opening-prompt preset. The
// model is intentionally not validated here: stale bindings must remain
// loadable and are resolved with a graceful fallback when a session starts.
func (r *Registry) PresetModel(name string) (model string, bound bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	model, bound = r.cfg.Roles.Presets[name]
	return model, bound
}

// SetRoles updates the default per-role model assignments (roles.coordinator /
// implementer / reviewers) and writes the change back to ycc.toml so a role
// selection made in the settings overlay survives a restart. Empty
// coordinator/implementer or an empty reviewers slice leaves that role unchanged.
// Every named model must exist; disabled models may only preserve an assignment
// they already held. On a persist failure the change is reverted so the live
// config and the file never diverge.
func (r *Registry) SetRoles(coordinator, implementer string, reviewers []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.cfg.Roles
	validateAssignable := func(name string, alreadyAssigned bool) error {
		m, ok := r.cfg.Models[name]
		if !ok {
			return fmt.Errorf("unknown model %q", name)
		}
		// Existing references survive a temporary disable so callers that submit
		// full role state can migrate one role at a time. A disabled model still
		// cannot be introduced into a role that did not already reference it.
		if m.Disabled && !alreadyAssigned {
			return fmt.Errorf("%w %q", ErrModelDisabled, name)
		}
		return nil
	}
	// Validate the whole request before mutating any role so a bad later field
	// cannot leave an earlier assignment changed in memory.
	if coordinator != "" {
		if err := validateAssignable(coordinator, coordinator == r.cfg.Roles.Coordinator); err != nil {
			return err
		}
	}
	if implementer != "" {
		if err := validateAssignable(implementer, implementer == r.cfg.Roles.Implementer); err != nil {
			return err
		}
	}
	if len(reviewers) > 0 {
		oldCounts := make(map[string]int, len(r.cfg.Roles.Reviewers))
		newCounts := make(map[string]int, len(reviewers))
		for _, name := range r.cfg.Roles.Reviewers {
			oldCounts[name]++
		}
		for _, name := range reviewers {
			newCounts[name]++
		}
		for _, name := range reviewers {
			if err := validateAssignable(name, newCounts[name] <= oldCounts[name]); err != nil {
				return err
			}
		}
	}
	if coordinator != "" {
		r.cfg.Roles.Coordinator = coordinator
	}
	if implementer != "" {
		r.cfg.Roles.Implementer = implementer
	}
	if len(reviewers) > 0 {
		r.cfg.Roles.Reviewers = append([]string(nil), reviewers...)
	}
	if err := r.persistLocked(); err != nil {
		r.cfg.Roles = prev
		return err
	}
	return nil
}

// ReviewTier resolves a requested tier name (possibly empty) into the effective
// canonical tier. An empty request selects the configured default (not a
// fallback). Legacy built-in aliases resolve without fallback; an unknown
// non-empty request degrades gracefully to the default with Fallback=true.
func (r *Registry) ReviewTier(requested string) ReviewTierResolved {
	r.mu.RLock()
	defer r.mu.RUnlock()
	tiers, def := r.cfg.effectiveReviewTiers()
	name := canonicalReviewTierName(requested)
	fallback := false
	if name == "" {
		name = def
	} else if _, ok := tiers[name]; !ok {
		name, fallback = def, true
	}
	t, ok := tiers[name]
	if !ok { // default itself missing/misconfigured — last-resort safe tier
		revs := append([]string(nil), r.cfg.Roles.Reviewers...)
		if len(revs) == 0 && r.cfg.Roles.Coordinator != "" {
			revs = []string{r.cfg.Roles.Coordinator}
		}
		return ReviewTierResolved{
			Name:      name,
			Reviewers: ReviewTier{Models: revs}.resolveReviewers(),
			Fallback:  fallback,
		}
	}
	return ReviewTierResolved{
		Name:        name,
		Description: t.Description,
		SelfReview:  isSelfReviewStrategy(t.Strategy),
		Reviewers:   t.resolveReviewers(),
		Fallback:    fallback,
	}
}

// ReviewTierInfo describes one available review tier for the coordinator's
// spawn_reviewers tool description, so custom tiers are discoverable by the
// model instead of hard-coded in a prompt.
type ReviewTierInfo struct {
	Name        string
	Description string
	Default     bool
	SelfReview  bool
	Reviewers   []ResolvedReviewer
}

// ReviewTiers lists every effective review tier (built-ins overlaid with
// configured tiers), sorted with the default first and the rest by name.
func (r *Registry) ReviewTiers() []ReviewTierInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	tiers, def := r.cfg.effectiveReviewTiers()
	out := make([]ReviewTierInfo, 0, len(tiers))
	for name, t := range tiers {
		out = append(out, ReviewTierInfo{
			Name:        name,
			Description: t.Description,
			Default:     name == def,
			SelfReview:  isSelfReviewStrategy(t.Strategy),
			Reviewers:   t.resolveReviewers(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Default != out[j].Default {
			return out[i].Default
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// SetModelThinking sets and persists the single-knob reasoning level for the
// logical model named name, clamped to the model's supported levels. "off"
// disables reasoning; an effort level enables adaptive thinking at that effort. ThinkingDisplay is
// deliberately preserved. On a persist failure the model record is reverted.
func (r *Registry) SetModelThinking(name, level string) error {
	if !validThinkingLevel(level) {
		return fmt.Errorf("unknown thinking level %q", level)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.cfg.Models[name]
	if !ok {
		return fmt.Errorf("unknown model %q", name)
	}
	level = ClampThinkingLevel(m.SupportedThinkingLevels(), level)
	prev := m
	if level == "off" {
		m.Thinking = "off"
	} else {
		m.Thinking = "adaptive"
		m.Effort = level
	}
	r.cfg.Models[name] = m
	if err := r.persistLocked(); err != nil {
		r.cfg.Models[name] = prev
		return err
	}
	return nil
}

// ModelThinkingLevel returns a model's resolved reasoning as the single-knob
// level used by settings clients: "off" when disabled, otherwise its effort.
// Unknown names resolve to the package default, matching ThinkingFor.
func (r *Registry) ModelThinkingLevel(name string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.cfg.Models[name]
	if !ok {
		m = Model{}
	}
	th := m.ResolveThinking()
	if th.Thinking == "" {
		return "off"
	}
	return th.Effort
}

// ThinkingLevelsFor returns the supported thinking levels of a logical model.
// Unknown names get the full scale.
func (r *Registry) ThinkingLevelsFor(name string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.cfg.Models[name]
	if !ok {
		return append([]string(nil), ThinkingLevelScale...)
	}
	return m.SupportedThinkingLevels()
}

// ClampThinkingLevelFor clamps level to the supported levels of a logical model.
func (r *Registry) ClampThinkingLevelFor(name, level string) string {
	return ClampThinkingLevel(r.ThinkingLevelsFor(name), level)
}

type ModelInfo struct {
	Name     string
	Backend  string
	Model    string
	Auth     string
	Disabled bool
	// SubagentDisabled: omitted from spawn_agent unless explicitly selected.
	SubagentDisabled bool
	Notes            string
	Modalities       []string
	ContextWindow    int
	Thinking         string
	Effort           string
	ThinkingLevels   []string // supported levels (SupportedThinkingLevels)
	Pricing          Pricing  // resolved per-model pricing; Configured=false ⇒ unpriced
	// Partial explicit pricing leaves unset classes unknown (not free).
	PriceInputKnown, PriceOutputKnown bool
}

// GetModel returns a copy of the model record stored under name (for editing in
// the settings overlay), and whether it is configured.
func (r *Registry) GetModel(name string) (Model, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.cfg.Models[name]
	return m, ok
}

// DiscoverConnModels lists the model ids available from a backend connection by
// resolving key_env locally (env then secrets store) and querying the backend's
// listing endpoint. It never returns or logs the secret value. On any
// failure the caller should fall back to CuratedModelIDs(backend).
func (r *Registry) DiscoverConnModels(ctx context.Context, backend, baseURL, keyEnv string) ([]string, error) {
	key := resolveKey(Model{KeyEnv: keyEnv})
	// An anthropic connection with no API key may be subscription-authenticated
	// (auth = "oauth"): fall back to the stored OAuth access token, best-effort
	// (discoverAnthropic recognizes the token prefix and sends bearer + beta
	// headers). Failure just means the caller falls back to curated ids.
	if key == "" && backend == "anthropic" {
		if tok, err := anthropicauth.FirstAvailableToken(ctx); err == nil {
			key = tok
		}
	}
	// The codex backend (ChatGPT subscription) has no model-listing endpoint;
	// when an openai connection has no API key but subscription credentials
	// exist, offer the curated codex model set instead of failing discovery.
	if key == "" && backend == "openai" {
		if _, ok := openaiauth.Load(); ok {
			return append([]string(nil), codex.Models...), nil
		}
	}
	// A gemini connection with no API key but a Google subscription login
	// lists the account's Antigravity catalog.
	if key == "" && backend == "gemini" {
		if _, ok := googleauth.Load(); ok {
			ids, err := antigravity.ListModels(ctx, "", llmhttp.NewClient(r.transportPolicy()), googleauth.AccessToken)
			if err != nil {
				return nil, err
			}
			return normalizeIDs(ids), nil
		}
	}
	return DiscoverModels(ctx, backend, baseURL, key)
}

// UpsertModel adds or replaces the logical model named name with m, taking
// effect on the next Build (no restart). The record is validated first. When
// persist is true the whole config is written back to the discovered config
// path via Save; if Save fails (or no path is set) the in-memory change is
// reverted so the live config and the file never diverge.
func (r *Registry) UpsertModel(name string, m Model, persist bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := m.Validate(name); err != nil {
		return err
	}
	prev, prevOK := r.cfg.Models[name]
	if r.cfg.Models == nil {
		r.cfg.Models = make(map[string]Model)
	}
	credenv.Register(m.KeyEnv)
	r.cfg.Models[name] = m
	if persist {
		if err := r.persistLocked(); err != nil {
			r.restoreLocked(name, prev, prevOK)
			return err
		}
	}
	return nil
}

// RemoveModel deletes the logical model named name, taking effect on the next
// Build (no restart). It is rejected if a role or review tier still references
// the model (so a session or review can never point at a missing backend). When
// persist is true the change is written back to the config file, reverting on
// failure.
func (r *Registry) RemoveModel(name string, persist bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev, ok := r.cfg.Models[name]
	if !ok {
		return fmt.Errorf("unknown model %q", name)
	}
	var roleRefs []string
	if r.cfg.Roles.Coordinator == name {
		roleRefs = append(roleRefs, RoleCoordinator)
	}
	if r.cfg.Roles.Implementer == name {
		roleRefs = append(roleRefs, RoleImplementer)
	}
	tierSet := map[string]bool{}
	effective, _ := r.cfg.effectiveReviewTiers()
	for tierName, tier := range effective {
		if isSelfReviewStrategy(tier.Strategy) {
			continue
		}
		for _, rv := range tier.resolveReviewers() {
			if rv.Model == name {
				tierSet[tierName] = true
				break
			}
		}
	}
	for tierName, tier := range r.cfg.Reviews.Tiers {
		if isSelfReviewStrategy(tier.Strategy) {
			continue
		}
		for _, rv := range tier.resolveReviewers() {
			if rv.Model == name {
				tierSet[canonicalReviewTierName(tierName)] = true
				break
			}
		}
	}
	var tierRefs []string
	for tierName := range tierSet {
		tierRefs = append(tierRefs, tierName)
	}
	sort.Strings(tierRefs)
	switch {
	case len(roleRefs) > 0 && len(tierRefs) > 0:
		return fmt.Errorf("cannot remove model %q: still referenced by role(s) %s and review tier(s) %s", name, strings.Join(roleRefs, ", "), strings.Join(tierRefs, ", "))
	case len(roleRefs) > 0:
		return fmt.Errorf("cannot remove model %q: still referenced by role(s) %s", name, strings.Join(roleRefs, ", "))
	case len(tierRefs) > 0:
		return fmt.Errorf("cannot remove model %q: still referenced by review tier(s) %s", name, strings.Join(tierRefs, ", "))
	}
	// Prune any lingering legacy roles.reviewers reference once no review tier
	// uses it, so removing a replaced reviewer model never traps the user on a
	// hidden field or breaks config reload.
	prevReviewers := r.cfg.Roles.Reviewers
	if len(prevReviewers) > 0 {
		var kept []string
		for _, rev := range prevReviewers {
			if rev != name {
				kept = append(kept, rev)
			}
		}
		r.cfg.Roles.Reviewers = kept
	}
	delete(r.cfg.Models, name)
	if persist {
		if err := r.persistLocked(); err != nil {
			r.cfg.Models[name] = prev
			r.cfg.Roles.Reviewers = prevReviewers
			return err
		}
	}
	return nil
}

// ReviewTierListing is one effective review tier as reported to clients: the
// tier's configuration plus whether it is one of the
// always-present built-ins and whether an explicit [reviews.tiers.X] entry
// exists for it (a custom tier, or a built-in override).
type ReviewTierListing struct {
	Name       string
	Tier       ReviewTier
	Builtin    bool // self-review / standard / comprehensive
	Configured bool // has an explicit canonical or legacy [reviews.tiers.X] entry
}

// ReviewTierConfigs returns the effective tiers (built-ins overlaid with
// configured entries) in their CONFIGURATION form (unlike ReviewTiers, which
// resolves them for the tool description), sorted by name, plus the effective
// default tier name — so an editing client renders exactly what is stored.
func (r *Registry) ReviewTierConfigs() ([]ReviewTierListing, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	tiers, def := r.cfg.effectiveReviewTiers()
	names := make([]string, 0, len(tiers))
	for name := range tiers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ReviewTierListing, 0, len(names))
	for _, name := range names {
		out = append(out, ReviewTierListing{
			Name:       name,
			Tier:       tiers[name],
			Builtin:    builtinReviewTiers[name],
			Configured: configuredReviewTier(r.cfg.Reviews.Tiers, name),
		})
	}
	return out, def
}

// UpsertReviewTier adds or replaces the configured review tier named name,
// validating it exactly like config load (shared validateReviewTier), and
// persists the config, reverting the in-memory change on a persist failure so
// the live config and the file never diverge. Takes effect on the next
// spawn_reviewers — tiers resolve per call via Registry.ReviewTier.
func (r *Registry) UpsertReviewTier(name string, t ReviewTier) error {
	name = canonicalReviewTierName(strings.TrimSpace(name))
	if name == "" {
		return fmt.Errorf("review tier needs a name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := validateReviewTier(name, t, r.cfg.Models); err != nil {
		return err
	}
	// Loading remains permissive so a model can be disabled while referenced.
	// Runtime edits may preserve those slots but cannot add a disabled model to a
	// tier as a new executable reviewer.
	effective, _ := r.cfg.effectiveReviewTiers()
	previousCounts := reviewTierModelCounts(effective[name])
	for model, count := range reviewTierModelCounts(t) {
		if r.cfg.Models[model].Disabled && count > previousCounts[model] {
			return fmt.Errorf("%w %q", ErrModelDisabled, model)
		}
	}
	prev := maps.Clone(r.cfg.Reviews.Tiers)
	if r.cfg.Reviews.Tiers == nil {
		r.cfg.Reviews.Tiers = make(map[string]ReviewTier)
	}
	// A runtime edit always persists the canonical built-in name and supersedes
	// an old alias entry, avoiding duplicate overrides on the next load.
	if legacy := legacyReviewTierName(name); legacy != "" {
		delete(r.cfg.Reviews.Tiers, legacy)
	}
	r.cfg.Reviews.Tiers[name] = t
	if err := r.persistLocked(); err != nil {
		r.cfg.Reviews.Tiers = prev
		return err
	}
	return nil
}

// RemoveReviewTier deletes the configured entry for a tier and persists. A
// built-in name reverts to its built-in behaviour (the tier itself remains); a
// custom tier disappears. Rejected when there is no configured entry, or when
// reviews.default names the removed CUSTOM tier (the default would dangle —
// change it first; a built-in default stays valid without an entry).
func (r *Registry) RemoveReviewTier(name string) error {
	name = canonicalReviewTierName(strings.TrimSpace(name))
	r.mu.Lock()
	defer r.mu.Unlock()
	if !configuredReviewTier(r.cfg.Reviews.Tiers, name) {
		if builtinReviewTiers[name] {
			return fmt.Errorf("tier %q is built-in with no configured override to remove", name)
		}
		return fmt.Errorf("unknown review tier %q", name)
	}
	if canonicalReviewTierName(r.cfg.Reviews.Default) == name && !builtinReviewTiers[name] {
		return fmt.Errorf("cannot remove tier %q: it is the default review tier (change reviews.default first)", name)
	}
	prev := maps.Clone(r.cfg.Reviews.Tiers)
	delete(r.cfg.Reviews.Tiers, name)
	if legacy := legacyReviewTierName(name); legacy != "" {
		delete(r.cfg.Reviews.Tiers, legacy)
	}
	if err := r.persistLocked(); err != nil {
		r.cfg.Reviews.Tiers = prev
		return err
	}
	return nil
}

// SetReviewDefault sets reviews.default to an existing effective tier name and
// persists its canonical name; an empty name clears the setting (falling back to
// the built-in default, standard). Reverts on a persist failure.
func (r *Registry) SetReviewDefault(name string) error {
	name = canonicalReviewTierName(strings.TrimSpace(name))
	r.mu.Lock()
	defer r.mu.Unlock()
	if name != "" && !configuredReviewTier(r.cfg.Reviews.Tiers, name) && !builtinReviewTiers[name] {
		return fmt.Errorf("unknown review tier %q", name)
	}
	prev := r.cfg.Reviews.Default
	r.cfg.Reviews.Default = name
	if err := r.persistLocked(); err != nil {
		r.cfg.Reviews.Default = prev
		return err
	}
	return nil
}

// persistLocked writes the current config to r.path. Caller must hold r.mu. If
// no config path is known it is a no-op (nil) rather than an error: a runtime
// edit should always take effect in-memory even when there is nowhere on disk
// to write it (the common paths always resolve a path — see daemon.persistPath).
func (r *Registry) persistLocked() error {
	if r.path == "" {
		r.edited = true
		return nil
	}
	if err := Save(r.path, r.cfg); err != nil {
		return fmt.Errorf("persist config: %w", err)
	}
	r.edited = true
	return nil
}

// restoreLocked reverts an upsert: restore the prior record or delete the entry
// if there was none. Caller must hold r.mu.
func (r *Registry) restoreLocked(name string, prev Model, prevOK bool) {
	if prevOK {
		r.cfg.Models[name] = prev
	} else {
		delete(r.cfg.Models, name)
	}
}

// ThinkingFor returns the resolved reasoning settings for a logical model name,
// applying defaults for unset fields. Unknown names return the package defaults
// so callers always get reasoning-on behaviour.
func (r *Registry) ThinkingFor(name string) Thinking {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.cfg.Models[name]
	if !ok {
		return Model{}.ResolveThinking()
	}
	return m.ResolveThinking()
}

// PricingFor returns the resolved pricing for a logical model name:
// explicit config pricing when set, else the built-in default rates for
// well-known Anthropic/OpenAI model ids (default_pricing.go). An unknown name
// returns the zero (unconfigured) Pricing, so cost is reported as unknown
// rather than invented.
func (r *Registry) PricingFor(name string) Pricing {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.cfg.Models[name]
	if !ok {
		return Pricing{}
	}
	return m.EffectivePricing()
}

// Has reports whether a logical model name is configured, including models that
// are temporarily disabled. Use Enabled when choosing a backend for new work.
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.cfg.Models[name]
	return ok
}

// Enabled reports whether a logical model is configured and available for new
// inference. Disabled models remain addressable through GetModel and Models so
// settings clients can display and re-enable them.
func (r *Registry) Enabled(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.cfg.Models[name]
	return ok && !m.Disabled
}

// BackendFor returns the logical backend family ("anthropic", "openai", ...) for
// a configured model name, or "" if unknown. It labels per-turn usage events with
// the backend that produced them.
func (r *Registry) BackendFor(name string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if m, ok := r.cfg.Models[name]; ok {
		return m.Backend
	}
	return ""
}

// Models returns every configured logical model sorted by name. Disabled models
// remain present so settings clients can display and re-enable them; callers
// offering models for new work must filter ModelInfo.Disabled.
func (r *Registry) Models() []ModelInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.cfg.Models))
	for name := range r.cfg.Models {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ModelInfo, 0, len(names))
	for _, name := range names {
		m := r.cfg.Models[name]
		window, _ := m.ContextBudget()
		th := m.ResolveThinking()
		p := m.EffectivePricing()
		inputKnown, outputKnown := p.Configured, p.Configured
		if m.Pricing().Configured {
			inputKnown, outputKnown = m.PriceInput != nil, m.PriceOutput != nil
		}
		out = append(out, ModelInfo{
			Name: name, Backend: m.Backend, Model: m.Model, Auth: m.Auth, Disabled: m.Disabled,
			SubagentDisabled: m.SubagentDisabled, Notes: m.Notes, Modalities: append([]string(nil), m.Modalities...), ContextWindow: window,
			Thinking: th.Thinking, Effort: th.Effort, ThinkingLevels: m.SupportedThinkingLevels(), Pricing: p,
			PriceInputKnown: inputKnown, PriceOutputKnown: outputKnown,
		})
	}
	return out
}

// HealthProbeModels returns, sorted, the enabled models the health monitor
// probes: every subscription (OAuth) or local model, plus a model billed per
// request only when a role, preset, or review tier uses it.
func (r *Registry) HealthProbeModels() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	used := map[string]bool{r.cfg.Roles.Coordinator: true, r.cfg.Roles.Implementer: true}
	for _, n := range r.cfg.Roles.Reviewers {
		used[n] = true
	}
	for _, n := range r.cfg.Roles.Presets {
		used[n] = true
	}
	tiers, _ := r.cfg.effectiveReviewTiers()
	for _, t := range tiers {
		for _, rv := range t.resolveReviewers() {
			used[rv.Model] = true
		}
	}
	var out []string
	for name, m := range r.cfg.Models {
		if !m.Disabled && (m.Auth == "oauth" || m.Backend == "ollama" || used[name]) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// resolveKey returns the API credential for a model following a documented
// precedence: an explicit env var wins (e.g. a CI/one-off override), then a
// token stored in the machine-local secrets store (so a token can be saved once
// instead of exported every session). An empty result is left empty — auth
// failure stays deferred to the API call — to preserve the existing keyless
// Build behavior for backends/tests that build without a key set.
func resolveKey(m Model) string {
	// Reserved names (daemon token, stored OAuth records) are never sent as
	// API keys, even from a hand-edited ycc.toml.
	if m.KeyEnv == "" || credenv.ValidateKeyRef(m.KeyEnv) != nil {
		return ""
	}
	if v := os.Getenv(m.KeyEnv); v != "" {
		return v
	}
	if v, ok := secrets.Lookup(m.KeyEnv); ok {
		return v
	}
	return ""
}

// codexBase resolves the endpoint for a subscription-authenticated openai
// model: an empty base_url or one pointing at the platform API (where
// subscription tokens are not valid) becomes the codex backend; any other
// explicit URL (proxy/staging) is honored.
func codexBase(base string) string {
	if base == "" || strings.Contains(base, "api.openai.com") {
		return codex.DefaultBaseURL
	}
	return base
}

// Build constructs a fresh backend client and returns it with its model id. A new
// client per call avoids shared-state races across concurrent subagents.
func (r *Registry) Build(name string) (engine.Turner, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return r.BuildContext(ctx, name)
}

// BuildContext is Build with caller-controlled cancellation for credential
// resolution performed while constructing subscription-authenticated clients.
func (r *Registry) BuildContext(ctx context.Context, name string) (engine.Turner, string, error) {
	return r.BuildWithOptions(ctx, name, BuildOptions{})
}

// BuildWithOptions is BuildContext with subscription-pool options. A pooled
// Claude subscription client implements engine.Releaser: its owner releases it
// when discarding it, ending its account lease.
func (r *Registry) BuildWithOptions(ctx context.Context, name string, opts BuildOptions) (engine.Turner, string, error) {
	r.mu.RLock()
	m, ok := r.cfg.Models[name]
	policy := r.transportPolicy()
	r.mu.RUnlock()
	if !ok {
		return nil, "", fmt.Errorf("unknown model %q", name)
	}
	if m.Disabled {
		return nil, "", fmt.Errorf("%w %q", ErrModelDisabled, name)
	}
	httpClient := llmhttp.NewClient(policy)
	c := gollama.NewClient(providerBaseURL(m.Backend, m.BaseURL))
	c.SetHTTPClient(httpClient)
	// Disable gollama's internal HTTP transport retry ring (429/503/529). Although
	// it is context-aware, it is invisible to subscribers, and stacking it under
	// the loop-level ring double-counts a persistent rate limit. Transient API
	// failures are instead retried solely by engine.Loop.runTurn, which broadcasts
	// transient `retry` events.
	c.SetMaxRetries(0)
	key := resolveKey(m)
	redacted := newCredentialClient(c, key)
	anthropicSubscription := false
	switch m.Backend {
	case "anthropic":
		// Pin the native Anthropic transport explicitly rather than relying on
		// gollama's URL auto-detection (which only matches "anthropic.com").
		// This guarantees the Anthropic /messages path — and with it the
		// automatic cache_control: ephemeral breakpoints (system prompt, last
		// tool definition, recent messages) that drive prompt caching — is used
		// even when the model routes through a proxy/gateway on a custom domain.
		c.SetAnthropicMode(true)
		switch {
		case m.Auth == "oauth":
			// Claude subscription (Pro/Max) auth: a live OAuth access token
			// (auto-refreshed from the secrets store) sent as a bearer token
			// plus the Claude Code/OAuth beta opt-ins and x-app marker —
			// never x-api-key.
			c.SetHeader("anthropic-beta", anthropicauth.BetaHeader)
			c.SetHeader("x-app", anthropicauth.AppHeader)
			client, err := r.buildAnthropicSubscription(ctx, m, c, httpClient, redacted, opts)
			if err != nil {
				return nil, "", fmt.Errorf("model %q: %w", name, err)
			}
			return client, m.Model, nil
		case strings.HasPrefix(key, anthropicauth.TokenPrefix):
			// A long-lived OAuth token (e.g. from `claude setup-token`) stored
			// under key_env: same bearer + beta-header treatment.
			c.SetBearerToken(key)
			c.SetHeader("anthropic-beta", anthropicauth.BetaHeader)
			c.SetHeader("x-app", anthropicauth.AppHeader)
			anthropicSubscription = true
		case key != "":
			c.SetAPIKey(key)
		}
	case "openai", "openai-compatible", "glm":
		// ChatGPT subscription auth: subscription tokens are not
		// valid on the platform API — inference goes through the dedicated
		// Codex Responses transport instead of gollama's OpenAI client. A
		// base_url pointing at the platform API (or left empty) is swapped
		// for the codex backend; an explicit proxy/staging URL is honored.
		if m.Auth == "oauth" {
			client := codex.New(codexBase(m.BaseURL), openaiauth.AccessToken)
			client.SetHTTPClient(httpClient)
			return client, m.Model, nil
		}
		if key != "" {
			c.SetBearerToken(key)
		}
	case "gemini":
		// Google subscription auth: inference goes through the Antigravity
		// transport (gollama's Gemini client behind an envelope RoundTripper).
		// Resolving the token here keeps a missing, revoked or suspended login
		// a Build-time error. An explicit base_url other than the public
		// Gemini API is honored as the Antigravity host (proxy/testing).
		if m.Auth == "oauth" {
			if _, err := googleauth.AccessToken(ctx); err != nil {
				return nil, "", fmt.Errorf("model %q: %w", name, err)
			}
			base := strings.TrimSpace(m.BaseURL)
			if u, err := url.Parse(base); err == nil && u.Hostname() == "generativelanguage.googleapis.com" {
				base = ""
			}
			if err := credenv.ValidateCredentialURL(base); err != nil {
				return nil, "", fmt.Errorf("model %q: %w", name, err)
			}
			return antigravity.NewClient(base, httpClient, googleauth.AccessToken), m.Model, nil
		}
		// Native Gemini API (generateContent): pin the transport like Anthropic
		// so a proxy URL still speaks Gemini, and send the key as x-goog-api-key.
		c.SetGeminiMode(true)
		if key != "" {
			c.SetHeader(gollama.GeminiAPIKeyHeader, key)
		}
	case "ollama":
		// no auth
	default:
		return nil, "", fmt.Errorf("model %q: unsupported backend %q", name, m.Backend)
	}
	// Retry of transient API failures is handled solely by the engine loop
	// (engine.Loop.runTurn) — ctx-aware and visible to live
	// subscribers. gollama's own transport retry ring was disabled above
	// (SetMaxRetries(0)), so this is the only retry ring.
	if anthropicSubscription {
		return anthropicauth.NewTurner(redacted), m.Model, nil
	}
	return redacted, m.Model, nil
}
