package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/credenv"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/secrets"
)

// Compile-time guard: the gollama client must satisfy engine.StreamTurner so the
// engine loop's TurnStream seam engages with zero adapter code (task 0120). If a
// future gollama release changes the TurnStream signature, this breaks the build
// loudly instead of silently falling back to non-streaming turns.
var _ engine.StreamTurner = (*gollama.Client)(nil)

const sample = `
max_tokens = 4096
max_turns = 250

[models.claude]
backend = "anthropic"
base_url = "https://api.anthropic.com"
model = "claude-opus-4-8"
key_env = "ANTHROPIC_API_KEY"
effort = "max"
thinking_display = "summarized"

[models.haiku]
backend = "anthropic"
base_url = "https://api.anthropic.com"
model = "claude-haiku-4-5"
key_env = "ANTHROPIC_API_KEY"
thinking = "off"

[models.local]
backend = "ollama"
base_url = "http://localhost:11434/v1"
model = "qwen2.5-coder"

[roles]
coordinator = "claude"
implementer = "claude"
reviewers = ["claude", "haiku", "local"]

[integration]
base = "main"
`

func TestModelContextBudget(t *testing.T) {
	configured := Model{Backend: "ollama", Model: "custom", ContextWindow: 12345, ContextSafeFraction: .65}
	if window, fraction := configured.ContextBudget(); window != 12345 || fraction != .65 {
		t.Fatalf("configured context budget = (%d, %v), want (12345, .65)", window, fraction)
	}
	known := Model{Backend: "anthropic", Model: "claude-opus-4-6"}
	if window, fraction := known.ContextBudget(); window != 1000000 || fraction != DefaultContextSafeFraction {
		t.Fatalf("known context budget = (%d, %v)", window, fraction)
	}
	for model, want := range map[string]int{
		"claude-fable-5-2": 1000000, "claude-mythos-5": 1000000, "claude-opus-5-5": 1000000,
		"claude-sonnet-4-6": 1000000, "claude-haiku-5-5": 1000000,
		"claude-opus-4-5": 200000, "claude-sonnet-4-5-20250929": 200000, "claude-sonnet-4-20250514": 200000,
		"claude-haiku-4-5": 200000, "claude-3-5-sonnet-20241022": 200000,
	} {
		if window, _ := (Model{Backend: "anthropic", Model: model}).ContextBudget(); window != want {
			t.Fatalf("%s context window = %d, want %d", model, window, want)
		}
	}
	for _, model := range []string{"gpt-6", "gpt-6-astra"} {
		m := Model{Backend: "openai", Model: model}
		if window, fraction := m.ContextBudget(); window != 400000 || fraction != DefaultContextSafeFraction {
			t.Fatalf("%s context budget = (%d, %v), want (400000, %v)", model, window, fraction, DefaultContextSafeFraction)
		}
	}
	for _, unknown := range []Model{
		{Backend: "anthropic", Model: "proxy/claude-opus-4-6"},
		{Backend: "openai", Model: "vendor-gpt-5-clone"},
		{Backend: "openai-compatible", Model: "gpt-5"},
		{Backend: "openai-compatible", Model: "gpt-6-astra"},
	} {
		if window, _ := unknown.ContextBudget(); window != 0 {
			t.Fatalf("unknown compatible model %+v got built-in context window %d", unknown, window)
		}
	}
	if err := (Model{Backend: "ollama", Model: "m", ContextWindow: -1}).Validate("bad"); err == nil {
		t.Fatal("negative context_window accepted")
	}
	if err := (Model{Backend: "ollama", Model: "m", ContextSafeFraction: 1.1}).Validate("bad"); err == nil {
		t.Fatal("context_safe_fraction > 1 accepted")
	}
}

func TestLoadAndRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	if err := os.WriteFile(path, []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxTokens != 4096 {
		t.Fatalf("max_tokens = %d", cfg.MaxTokens)
	}
	if cfg.MaxTurns != 250 {
		t.Fatalf("max_turns = %d", cfg.MaxTurns)
	}
	if NewRegistry(cfg).MaxTurns() != 250 {
		t.Fatalf("registry MaxTurns = %d", NewRegistry(cfg).MaxTurns())
	}
	if got := NewRegistry(cfg).IntegrationBase(); got != "main" {
		t.Fatalf("registry IntegrationBase = %q, want main", got)
	}
	for _, tc := range []struct{ set, want int }{{0, DefaultReviewMaxRounds}, {-1, 0}, {5, 5}} {
		c := *cfg
		c.Reviews.MaxRounds = tc.set
		if got := NewRegistry(&c).ReviewMaxRounds(); got != tc.want {
			t.Fatalf("reviews.max_rounds = %d: ReviewMaxRounds = %d, want %d", tc.set, got, tc.want)
		}
	}
	if len(cfg.Roles.Reviewers) != 3 {
		t.Fatalf("reviewers = %v", cfg.Roles.Reviewers)
	}

	reg := NewRegistry(cfg)
	if reg.ImplementerName() != "claude" {
		t.Fatalf("implementer = %s", reg.ImplementerName())
	}
	// ollama backend builds without a key.
	c, model, err := reg.Build("local")
	if err != nil || c == nil || model != "qwen2.5-coder" {
		t.Fatalf("build local: %v model=%s", err, model)
	}
	// anthropic backend builds and returns the right model id.
	if _, model, err := reg.Build("haiku"); err != nil || model != "claude-haiku-4-5" {
		t.Fatalf("build haiku: %v model=%s", err, model)
	}
}

func TestThinkingParsingAndDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	if err := os.WriteFile(path, []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(cfg)

	// claude: thinking unset -> default "adaptive"; effort explicitly "max";
	// display explicitly "summarized".
	c := reg.ThinkingFor("claude")
	if c.Thinking != "adaptive" || c.Effort != "max" || c.ThinkingDisplay != "summarized" {
		t.Fatalf("claude thinking = %+v", c)
	}

	// haiku: thinking = "off" disables reasoning entirely (zero value).
	h := reg.ThinkingFor("haiku")
	if h.Thinking != "" || h.Effort != "" || h.ThinkingDisplay != "" {
		t.Fatalf("haiku thinking should be disabled, got %+v", h)
	}

	// local: nothing set -> full reasoning-on defaults.
	l := reg.ThinkingFor("local")
	if l.Thinking != "adaptive" || l.Effort != "high" || l.ThinkingDisplay != "summarized" {
		t.Fatalf("local thinking defaults = %+v", l)
	}

	// Unknown name falls back to defaults rather than empty.
	u := reg.ThinkingFor("nope")
	if u.Thinking != "adaptive" || u.Effort != "high" {
		t.Fatalf("unknown thinking defaults = %+v", u)
	}
}

func TestModelsEnumeratesSorted(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "claude-opus-4-8"},
			"local":  {Backend: "ollama", Model: "qwen2.5-coder"},
			"gpt":    {Backend: "openai", Model: "gpt-5.5", Disabled: true},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
	}
	reg := NewRegistry(cfg)
	got := reg.Models()
	if len(got) != 3 {
		t.Fatalf("Models() len = %d", len(got))
	}
	want := []string{"claude", "gpt", "local"} // sorted by name
	for i, m := range got {
		if m.Name != want[i] {
			t.Fatalf("Models()[%d].Name = %q, want %q", i, m.Name, want[i])
		}
	}
	if got[0].Backend != "anthropic" || got[0].Model != "claude-opus-4-8" {
		t.Fatalf("claude info = %+v", got[0])
	}
	if !reg.Has("gpt") || reg.Has("nope") {
		t.Fatal("Has() wrong")
	}
	if !got[1].Disabled || reg.Enabled("gpt") || !reg.Enabled("claude") {
		t.Fatalf("disabled availability not preserved: info=%+v", got[1])
	}
}

func TestDisabledModelRejectsBuildAndRoleSelectionAtomically(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"active":    {Backend: "ollama", Model: "active"},
			"alternate": {Backend: "ollama", Model: "alternate"},
			"disabled":  {Backend: "ollama", Model: "paused", Disabled: true},
		},
		Roles: Roles{Coordinator: "active", Implementer: "active", Reviewers: []string{"active"}},
	}
	reg := NewRegistry(cfg)
	if _, _, err := reg.Build("disabled"); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("Build(disabled) err = %v, want ErrModelDisabled", err)
	}
	// The later disabled implementer must not leak the earlier coordinator update.
	if err := reg.SetRoles("alternate", "disabled", []string{"active"}); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("SetRoles(disabled) err = %v, want ErrModelDisabled", err)
	}
	if got := reg.CoordinatorName(); got != "active" {
		t.Fatalf("failed SetRoles changed coordinator to %q", got)
	}

	// Once an assigned model is disabled, full-state settings clients may preserve
	// that reference while moving another role to an enabled alternative.
	active, _ := reg.GetModel("active")
	active.Disabled = true
	if err := reg.UpsertModel("active", active, false); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetRoles("active", "alternate", []string{"active"}); err != nil {
		t.Fatalf("SetRoles preserving disabled assignments: %v", err)
	}
	if got := reg.ImplementerName(); got != "alternate" {
		t.Fatalf("implementer = %q, want alternate", got)
	}
	if err := reg.SetRoles("", "", []string{"active", "active"}); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("duplicating disabled reviewer err = %v, want ErrModelDisabled", err)
	}
}

func TestValidateRejectsUnknownModel(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{"a": {Backend: "anthropic"}},
		Roles:  Roles{Coordinator: "a", Implementer: "a", Reviewers: []string{"missing"}},
	}
	if err := cfg.validate(); err == nil {
		t.Fatal("expected validation error for unknown reviewer model")
	}
}

func TestSaveRoundTrip(t *testing.T) {
	// A nested, not-yet-existing directory exercises MkdirAll.
	path := filepath.Join(t.TempDir(), "nested", "deeper", "ycc.toml")
	orig := &Config{
		Models: map[string]Model{
			"claude": {
				Backend: "anthropic", BaseURL: "https://api.anthropic.com",
				Model: "claude-opus-4-8", KeyEnv: "ANTHROPIC_API_KEY",
				Effort: "max", ThinkingDisplay: "summarized",
				Notes: "Useful for complex tasks", Modalities: []string{"text", "image"},
				ContextWindow: 1_000_000, ContextSafeFraction: .75,
				PriceInput: fp(3), PriceOutput: fp(15), PriceCacheRead: fp(0.3), PriceCacheWrite: fp(3.75),
			},
			"haiku": {
				Backend: "anthropic", BaseURL: "https://api.anthropic.com",
				Model: "claude-haiku-4-5", KeyEnv: "ANTHROPIC_API_KEY",
				Thinking: "off", Disabled: true,
			},
			"local": {
				Backend: "ollama", BaseURL: "http://localhost:11434/v1",
				Model: "qwen2.5-coder",
			},
		},
		Roles: Roles{
			Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude", "haiku", "local"},
			Presets: map[string]string{"memory-groom": "local"},
		},
		Reviews: Reviews{
			Default: "deep",
			Tiers: map[string]ReviewTier{
				"deep": {
					Description: "risky changes", Prompt: "Be concrete.",
					Reviewers: []Reviewer{{Name: "readability", Model: "claude", Prompt: "Focus on conciseness.", Thinking: "high"}},
				},
			},
		},
		Budget:      Budget{SessionCost: 5, SessionTokens: 2_000_000, LoopCost: 20, LoopTokens: 8_000_000},
		Notify:      Notify{URL: "https://ntfy.sh/topic", Auth: "Bearer inline-token", AuthEnv: "NTFY_AUTH", Events: []string{"question", "digest"}},
		Retry:       Retry{MaxAttempts: 5, BaseDelayMS: 250, MaxDelayMS: 10_000},
		Work:        Work{Implementation: ImplementationDirect},
		Worktree:    Worktree{Copy: []string{".env"}, Link: []string{"node_modules"}, Setup: []string{"make prepare"}, Env: map[string]string{"FOO": "bar"}, SetupTimeoutSeconds: 42},
		Integration: Integration{Base: "main"},
		MaxTokens:   4096,
		MaxTurns:    250,
	}
	if err := Save(path, orig); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Provider model credentials persist as key_env references, not inline keys.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "key_env"; !strings.Contains(string(data), want) {
		t.Fatalf("saved config missing %q reference:\n%s", want, data)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load back: %v", err)
	}
	if !reflect.DeepEqual(got, orig) {
		t.Fatalf("round-trip mismatch:\n got=%+v\nwant=%+v", got, orig)
	}
}

func TestModelCatalogInfoExcludesConnectionSecrets(t *testing.T) {
	cfg := &Config{Models: map[string]Model{
		"alias-a": {Backend: "openai", Model: "custom-model", BaseURL: "https://host.invalid/?token=endpoint-secret", KeyEnv: "SECRET_KEY_REF", Notes: "Good at tests", Modalities: []string{"text"}, ContextWindow: 12345, PriceInput: fp(2)},
		"alias-b": {Backend: "openai", Model: "custom-model", Thinking: "off"},
		"paused":  {Backend: "ollama", Model: "local", Disabled: true},
	}}
	infos := NewRegistry(cfg).Models()
	if len(infos) != 3 || infos[0].Name != "alias-a" || infos[1].Name != "alias-b" || !infos[2].Disabled {
		t.Fatalf("unexpected models: %+v", infos)
	}
	if strings.Contains(fmt.Sprintf("%+v", infos), "endpoint-secret") || strings.Contains(fmt.Sprintf("%+v", infos), "SECRET_KEY_REF") {
		t.Fatalf("catalog info leaked connection details: %+v", infos)
	}
	a := infos[0]
	if a.Model != "custom-model" || a.Notes != "Good at tests" || !reflect.DeepEqual(a.Modalities, []string{"text"}) || a.ContextWindow != 12345 || a.Thinking != "adaptive" || a.Effort != "high" || !a.PriceInputKnown || a.PriceOutputKnown {
		t.Fatalf("incorrect catalog info: %+v", a)
	}
	if infos[1].ContextWindow != 0 || infos[1].Pricing.Configured || infos[1].Thinking != "" || len(infos[1].Modalities) != 0 {
		t.Fatalf("unknown/off metadata was inferred: %+v", infos[1])
	}
}

func TestSavePrivateModesAndRepairsExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not provide Unix permission semantics")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "nested", "deeper")
	path := filepath.Join(dir, "ycc.toml")
	cfg := DefaultAnthropic("https://api.anthropic.com", "claude-opus-4-8", "ANTHROPIC_API_KEY", 8192)
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"config parent": filepath.Join(root, "nested"),
		"config dir":    dir,
		"config file":   path,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm() & 0o077; got != 0 {
			t.Errorf("%s mode %04o has group/other permissions", name, info.Mode().Perm())
		}
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm() & 0o077; got != 0 {
		t.Errorf("existing config mode %04o was not repaired", info.Mode().Perm())
	}
}

// Each model reports its backend's levels unless thinking_levels overrides
// them; the override round-trips through ycc.toml and is validated.
func TestModelThinkingLevelsDefaultsAndOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	orig := &Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "m"},
			"gpt":    {Backend: "openai", Model: "m"},
			"compat": {Backend: "openai-compatible", BaseURL: "http://localhost:1", Model: "m"},
			"local":  {Backend: "ollama", BaseURL: "http://localhost:1", Model: "m"},
			"custom": {Backend: "openai", Model: "m", ThinkingLevels: []string{"high", "low"}},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
	}
	if err := Save(path, orig); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := loaded.Models["custom"].ThinkingLevels; !reflect.DeepEqual(got, []string{"high", "low"}) {
		t.Fatalf("override after round-trip = %v", got)
	}
	want := map[string][]string{
		"claude": {"off", "low", "medium", "high", "xhigh", "max"},
		"gpt":    {"low", "medium", "high", "xhigh"},
		"compat": {"low", "medium", "high"},
		"local":  {"off", "high"},
		"custom": {"low", "high"},
	}
	for _, info := range NewRegistry(loaded).Models() {
		if !reflect.DeepEqual(info.ThinkingLevels, want[info.Name]) {
			t.Errorf("%s levels = %v, want %v", info.Name, info.ThinkingLevels, want[info.Name])
		}
	}

	bad := Model{Backend: "openai", Model: "m", ThinkingLevels: []string{"turbo"}}
	if err := NewRegistry(loaded).UpsertModel("bad", bad, false); err == nil {
		t.Fatal("UpsertModel accepted an unknown thinking level")
	}
	badFile := filepath.Join(t.TempDir(), "ycc.toml")
	if err := os.WriteFile(badFile, []byte(`[models.bad]
backend = "openai"
model = "m"
thinking_levels = ["turbo"]

[roles]
coordinator = "bad"
implementer = "bad"
reviewers = ["bad"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badFile); err == nil {
		t.Fatal("Load accepted an unknown thinking level")
	}
}

func TestClampThinkingLevel(t *testing.T) {
	openai := []string{"low", "medium", "high", "xhigh"}
	compat := []string{"low", "medium", "high"}
	ollama := []string{"off", "high"}
	for _, tc := range []struct {
		supported []string
		level     string
		want      string
	}{
		{openai, "off", "low"},
		{openai, "max", "xhigh"},
		{openai, "medium", "medium"},
		{compat, "xhigh", "high"},
		{ollama, "low", "high"},
		{ollama, "max", "high"},
		{ollama, "off", "off"},
		{[]string{"off"}, "high", "off"},
		{[]string{"low", "high"}, "medium", "high"},
		{nil, "max", "max"},
	} {
		if got := ClampThinkingLevel(tc.supported, tc.level); got != tc.want {
			t.Errorf("ClampThinkingLevel(%v, %q) = %q, want %q", tc.supported, tc.level, got, tc.want)
		}
	}
}

// Persisting a default stores the model's clamped level.
func TestSetModelThinkingClampsToSupportedLevels(t *testing.T) {
	reg := NewRegistry(&Config{
		Models: map[string]Model{"local": {Backend: "ollama", BaseURL: "http://localhost:1", Model: "m"}},
		Roles:  Roles{Coordinator: "local", Implementer: "local", Reviewers: []string{"local"}},
	})
	reg.SetPath(filepath.Join(t.TempDir(), "ycc.toml"))
	if err := reg.SetModelThinking("local", "low"); err != nil {
		t.Fatalf("SetModelThinking: %v", err)
	}
	if got := reg.ModelThinkingLevel("local"); got != "high" {
		t.Fatalf("saved level = %q, want high", got)
	}
}

func TestSetModelThinkingPersistsAndResolves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	orig := &Config{
		Models: map[string]Model{
			"claude": {
				Backend: "anthropic", BaseURL: "u", Model: "m", KeyEnv: "K",
				Thinking: "adaptive", Effort: "medium", ThinkingDisplay: "omitted",
			},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
	}
	if err := Save(path, orig); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	reg := NewRegistry(got)
	reg.SetPath(path)

	if level := reg.ModelThinkingLevel("claude"); level != "medium" {
		t.Fatalf("initial ModelThinkingLevel = %q, want medium", level)
	}
	if err := reg.SetModelThinking("claude", "xhigh"); err != nil {
		t.Fatalf("SetModelThinking: %v", err)
	}
	mdl, _ := reg.GetModel("claude")
	if mdl.Thinking != "adaptive" || mdl.Effort != "xhigh" || mdl.ThinkingDisplay != "omitted" {
		t.Fatalf("updated model = %+v", mdl)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if mdl := reloaded.Models["claude"]; mdl.Thinking != "adaptive" || mdl.Effort != "xhigh" || mdl.ThinkingDisplay != "omitted" {
		t.Fatalf("persisted model = %+v", mdl)
	}

	if err := reg.SetModelThinking("claude", "off"); err != nil {
		t.Fatalf("SetModelThinking(off): %v", err)
	}
	if level := reg.ModelThinkingLevel("claude"); level != "off" {
		t.Fatalf("disabled ModelThinkingLevel = %q, want off", level)
	}

	// A failed persist reverts the in-memory model record.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg.SetPath(filepath.Join(blocker, "ycc.toml"))
	if err := reg.SetModelThinking("claude", "low"); err == nil {
		t.Fatal("SetModelThinking with unwritable path should fail")
	}
	if level := reg.ModelThinkingLevel("claude"); level != "off" {
		t.Fatalf("failed persist left model at %q, want reverted off", level)
	}
	if err := reg.SetModelThinking("missing", "low"); err == nil {
		t.Fatal("unknown model should be rejected")
	}
	if err := reg.SetModelThinking("claude", "bogus"); err == nil {
		t.Fatal("invalid level should be rejected")
	}
}

func TestLegacyRolesThinkingIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	const legacy = `
[models.a]
backend = "ollama"
base_url = "http://localhost:11434"
model = "a"

[roles]
coordinator = "a"
implementer = "a"
reviewers = ["a"]

[roles.thinking]
coordinator = "low"
implementer = "off"
reviewers = "max"
`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("legacy roles.thinking should be ignored: %v", err)
	}
	reg := NewRegistry(cfg)
	if level := reg.ModelThinkingLevel("a"); level != "high" {
		t.Fatalf("legacy role table affected model level: got %q, want high", level)
	}
}

func TestSaveRejectsInvalidConfigWithoutWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")

	// Role references an unknown model.
	bad := &Config{
		Models: map[string]Model{"a": {Backend: "anthropic"}},
		Roles:  Roles{Coordinator: "a", Implementer: "a", Reviewers: []string{"missing"}},
	}
	if err := Save(path, bad); err == nil {
		t.Fatal("expected Save to reject config with unknown reviewer model")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Save wrote a file for an invalid config (err=%v)", err)
	}

	// Missing implementer role is also invalid.
	bad2 := &Config{
		Models: map[string]Model{"a": {Backend: "anthropic"}},
		Roles:  Roles{Coordinator: "a"},
	}
	if err := Save(path, bad2); err == nil {
		t.Fatal("expected Save to reject config with empty implementer")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Save wrote a file for an invalid config (err=%v)", err)
	}
}

// baseRegistry returns a Registry with a single "claude" model referenced by
// every role, the common starting point for the runtime-mutation tests.
func baseRegistry() *Registry {
	return NewRegistry(&Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", BaseURL: "https://api", Model: "claude-x", KeyEnv: "ANTHROPIC_API_KEY"},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
	})
}

func TestUpsertModelLiveAddAndEdit(t *testing.T) {
	reg := baseRegistry()

	// Add a brand-new model (live only).
	gpt := Model{Backend: "openai", BaseURL: "https://oai", Model: "gpt-4o", KeyEnv: "OPENAI_API_KEY"}
	if err := reg.UpsertModel("gpt", gpt, false); err != nil {
		t.Fatalf("UpsertModel(gpt): %v", err)
	}
	if !reg.Has("gpt") {
		t.Fatal("expected Has(gpt) after upsert")
	}
	if _, id, err := reg.Build("gpt"); err != nil || id != "gpt-4o" {
		t.Fatalf("Build(gpt) = %q,%v, want gpt-4o,nil", id, err)
	}
	if got, ok := reg.GetModel("gpt"); !ok || got.Backend != "openai" || got.KeyEnv != "OPENAI_API_KEY" {
		t.Fatalf("GetModel(gpt) = %+v,%v", got, ok)
	}

	// Editing an existing model's id is reflected by the next Build.
	gpt.Model = "gpt-4o-mini"
	if err := reg.UpsertModel("gpt", gpt, false); err != nil {
		t.Fatalf("UpsertModel(gpt) edit: %v", err)
	}
	if _, id, _ := reg.Build("gpt"); id != "gpt-4o-mini" {
		t.Fatalf("Build(gpt) after edit = %q, want gpt-4o-mini", id)
	}
}

func TestUpsertModelValidation(t *testing.T) {
	reg := baseRegistry()
	if err := reg.UpsertModel("", Model{Backend: "openai", Model: "m"}, false); err == nil {
		t.Fatal("expected error for empty name")
	}
	if err := reg.UpsertModel("x", Model{Backend: "openai", Model: ""}, false); err == nil {
		t.Fatal("expected error for empty model id")
	}
	if err := reg.UpsertModel("x", Model{Backend: "nope", Model: "m"}, false); err == nil {
		t.Fatal("expected error for unsupported backend")
	}
	if reg.Has("x") {
		t.Fatal("invalid model must not be admitted")
	}
}

func TestRemoveModel(t *testing.T) {
	reg := baseRegistry()

	// A role-referenced model cannot be removed; the error names the role and
	// the model survives.
	err := reg.RemoveModel("claude", false)
	if err == nil {
		t.Fatal("expected error removing role-referenced model")
	}
	if !strings.Contains(err.Error(), RoleCoordinator) {
		t.Fatalf("error %q should mention referencing role", err)
	}
	if !reg.Has("claude") {
		t.Fatal("claude must still be present after rejected removal")
	}

	// An unreferenced model removes cleanly.
	if err := reg.UpsertModel("gpt", Model{Backend: "openai", Model: "gpt-4o"}, false); err != nil {
		t.Fatalf("UpsertModel(gpt): %v", err)
	}
	if err := reg.RemoveModel("gpt", false); err != nil {
		t.Fatalf("RemoveModel(gpt): %v", err)
	}
	if reg.Has("gpt") {
		t.Fatal("gpt should be gone after removal")
	}

	// Removing a missing model errors.
	if err := reg.RemoveModel("nope", false); err == nil {
		t.Fatal("expected error removing unknown model")
	}
}

func TestRemoveModelReviewTierReferencesAndLegacyPruning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	cfg := Config{
		Models: map[string]Model{
			"coord": {Backend: "anthropic", Model: "claude-opus-4-6"},
			"rev":   {Backend: "openai", Model: "gpt-5"},
			"alt":   {Backend: "openai", Model: "gpt-5-mini"},
		},
		Roles: Roles{Coordinator: "coord", Implementer: "coord", Reviewers: []string{"rev"}},
	}
	reg := NewRegistry(&cfg)
	reg.SetPath(path)

	// Built-in standard/comprehensive currently inherit "rev" from legacy roles.reviewers.
	err := reg.RemoveModel("rev", true)
	if err == nil {
		t.Fatal("expected error removing model referenced by built-in tiers")
	}
	if !strings.Contains(err.Error(), "standard") || !strings.Contains(err.Error(), "comprehensive") {
		t.Fatalf("error %q should name referencing review tiers", err)
	}

	// Once both built-in tiers explicitly point at "alt", removing "rev" must
	// succeed even though legacy roles.reviewers still listed it, and the saved
	// config must reload cleanly.
	if err := reg.UpsertReviewTier("standard", ReviewTier{Models: []string{"alt"}}); err != nil {
		t.Fatalf("UpsertReviewTier(standard): %v", err)
	}
	if err := reg.UpsertReviewTier("comprehensive", ReviewTier{Reviewers: []Reviewer{{Name: "deep", Model: "alt"}}}); err != nil {
		t.Fatalf("UpsertReviewTier(comprehensive): %v", err)
	}
	if err := reg.RemoveModel("rev", true); err != nil {
		t.Fatalf("RemoveModel(rev) once replaced in tiers: %v", err)
	}
	if reg.Has("rev") {
		t.Fatal("rev should be removed")
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load after removing legacy reviewer model: %v", err)
	}
	if len(loaded.Roles.Reviewers) != 0 {
		t.Fatalf("persisted roles.reviewers = %v, want empty", loaded.Roles.Reviewers)
	}

	// Removing "alt" is now rejected because explicit tiers reference it.
	err = reg.RemoveModel("alt", true)
	if err == nil || !strings.Contains(err.Error(), "standard") {
		t.Fatalf("RemoveModel(alt) err = %v, want review tier reference", err)
	}

	// Reverting standard with empty roles.reviewers falls back cleanly to coordinator.
	if err := reg.RemoveReviewTier("standard"); err != nil {
		t.Fatalf("RemoveReviewTier(standard): %v", err)
	}
	if got := reg.ReviewTier("standard"); len(got.Reviewers) != 1 || got.Reviewers[0].Model != "coord" {
		t.Fatalf("reverted standard with empty roles.reviewers = %+v, want [coord]", got.Reviewers)
	}
}

func TestUpsertRemovePersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	reg := baseRegistry()
	reg.SetPath(path)

	// Persisted upsert: file written and reloads with the new model.
	if err := reg.UpsertModel("gpt", Model{Backend: "openai", BaseURL: "https://oai", Model: "gpt-4o", KeyEnv: "OPENAI_API_KEY"}, true); err != nil {
		t.Fatalf("UpsertModel persist: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load after persist: %v", err)
	}
	m, ok := loaded.Models["gpt"]
	if !ok || m.Model != "gpt-4o" || m.KeyEnv != "OPENAI_API_KEY" {
		t.Fatalf("reloaded gpt = %+v,%v", m, ok)
	}

	// Persisted remove: model gone after reload.
	if err := reg.RemoveModel("gpt", true); err != nil {
		t.Fatalf("RemoveModel persist: %v", err)
	}
	loaded2, err := Load(path)
	if err != nil {
		t.Fatalf("Load after remove: %v", err)
	}
	if _, ok := loaded2.Models["gpt"]; ok {
		t.Fatal("gpt should be gone from persisted config after removal")
	}
}

func TestSetRolesPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	reg := baseRegistry()
	reg.SetPath(path)
	// Add a second model so the role can actually change to a distinct target.
	if err := reg.UpsertModel("gpt", Model{Backend: "openai", BaseURL: "https://oai", Model: "gpt-4o", KeyEnv: "OPENAI_API_KEY"}, false); err != nil {
		t.Fatalf("UpsertModel(gpt): %v", err)
	}

	if err := reg.SetRoles("gpt", "gpt", []string{"gpt", "claude"}); err != nil {
		t.Fatalf("SetRoles: %v", err)
	}
	// Live view reflects it immediately.
	if reg.CoordinatorName() != "gpt" || reg.ImplementerName() != "gpt" {
		t.Fatalf("live roles not updated: coord=%q impl=%q", reg.CoordinatorName(), reg.ImplementerName())
	}
	// And it survives a reload from disk.
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load after SetRoles: %v", err)
	}
	if loaded.Roles.Coordinator != "gpt" || loaded.Roles.Implementer != "gpt" {
		t.Fatalf("persisted roles = %+v", loaded.Roles)
	}
	if len(loaded.Roles.Reviewers) != 2 || loaded.Roles.Reviewers[0] != "gpt" || loaded.Roles.Reviewers[1] != "claude" {
		t.Fatalf("persisted reviewers = %v", loaded.Roles.Reviewers)
	}

	// Empty args leave a role unchanged; an unknown model is rejected and does not
	// touch the persisted config.
	if err := reg.SetRoles("", "claude", nil); err != nil {
		t.Fatalf("SetRoles partial: %v", err)
	}
	if reg.CoordinatorName() != "gpt" || reg.ImplementerName() != "claude" {
		t.Fatalf("partial SetRoles: coord=%q impl=%q", reg.CoordinatorName(), reg.ImplementerName())
	}
	if err := reg.SetRoles("nope", "", nil); err == nil {
		t.Fatal("expected error setting role to unknown model")
	}
	if reg.CoordinatorName() != "gpt" {
		t.Fatal("failed SetRoles must not change the live role")
	}
}

func TestPresetModelBindingsRoundTripAndAllowUnknownModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	contents := sample + `
[roles.presets]
memory-groom = "local"
spec-doctor = "removed-model"
`
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load with stale preset binding: %v", err)
	}
	reg := NewRegistry(cfg)
	if got, ok := reg.PresetModel("memory-groom"); !ok || got != "local" {
		t.Fatalf("PresetModel(memory-groom) = %q, %v", got, ok)
	}
	if got, ok := reg.PresetModel("spec-doctor"); !ok || got != "removed-model" {
		t.Fatalf("PresetModel(spec-doctor) = %q, %v", got, ok)
	}
	if _, ok := reg.PresetModel("onboard"); ok {
		t.Fatal("unbound preset reported as bound")
	}

	// Exercise the normal persistence encoder and verify [roles.presets] survives.
	if err := reg.SetRoles(cfg.Roles.Coordinator, "", nil); err != nil {
		t.Fatalf("persist config: %v", err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload persisted config: %v", err)
	}
	if !reflect.DeepEqual(reloaded.Roles.Presets, cfg.Roles.Presets) {
		t.Fatalf("preset bindings after round trip = %v, want %v", reloaded.Roles.Presets, cfg.Roles.Presets)
	}
}

func TestPersistWithoutPathIsInMemory(t *testing.T) {
	// With no config path, a persisted edit still applies in-memory instead of
	// failing — a runtime change should never be rejected just because there is
	// nowhere on disk to write it back to.
	reg := baseRegistry() // no SetPath
	if err := reg.UpsertModel("gpt", Model{Backend: "openai", Model: "gpt-4o"}, true); err != nil {
		t.Fatalf("UpsertModel without path should succeed in-memory: %v", err)
	}
	if !reg.Has("gpt") {
		t.Fatal("in-memory change should be applied even without a config path")
	}
}

func TestPersistFalseDoesNotWriteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	reg := baseRegistry()
	reg.SetPath(path)
	if err := reg.UpsertModel("gpt", Model{Backend: "openai", Model: "gpt-4o"}, false); err != nil {
		t.Fatalf("UpsertModel: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("persist=false must not write the config file (err=%v)", err)
	}
}

// --- review tiers (spec §13.1) ---

func TestReviewTierBuiltins(t *testing.T) {
	reg := NewRegistry(&Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "claude-x"},
			"gpt":    {Backend: "openai", Model: "gpt-x"},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude", "gpt"}},
	})
	// "" selects standard, the default, without being a fallback. Standard uses
	// only the first configured reviewer.
	def := reg.ReviewTier("")
	if def.Name != "standard" || def.Fallback {
		t.Fatalf("empty request = %+v, want standard no fallback", def)
	}
	if def.SelfReview || len(def.Reviewers) != 1 || def.Reviewers[0].Model != "claude" {
		t.Fatalf("standard reviewers = %+v, want [claude] agents", def)
	}
	self := reg.ReviewTier("self-review")
	if self.Name != "self-review" || !self.SelfReview || len(self.Reviewers) != 0 {
		t.Fatalf("self-review = %+v, want coordinator self-review", self)
	}
	comprehensive := reg.ReviewTier("comprehensive")
	if comprehensive.Name != "comprehensive" || comprehensive.SelfReview || len(comprehensive.Reviewers) != 2 {
		t.Fatalf("comprehensive = %+v, want both reviewer roles", comprehensive)
	}
	// Legacy names are aliases, return canonical names, and do not count as a
	// fallback.
	for legacy, canonical := range map[string]string{
		"simple": "self-review", "single-opus": "standard", "high-powered": "comprehensive",
	} {
		got := reg.ReviewTier(legacy)
		if got.Name != canonical || got.Fallback {
			t.Errorf("legacy tier %q = %+v, want canonical %q without fallback", legacy, got, canonical)
		}
	}
	// Unknown tier degrades to the default with Fallback=true.
	unk := reg.ReviewTier("nope")
	if unk.Name != "standard" || !unk.Fallback {
		t.Fatalf("unknown request = %+v, want standard fallback", unk)
	}
}

func TestReviewTierConfiguredOverrides(t *testing.T) {
	reg := NewRegistry(&Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "claude-x"},
			"gpt":    {Backend: "openai", Model: "gpt-x"},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
		Reviews: Reviews{
			Tiers: map[string]ReviewTier{
				// Legacy override keys continue to override their canonical tiers.
				"simple":       {Strategy: "agents", Models: []string{"gpt"}},
				"high-powered": {Strategy: "agents", Models: []string{"claude", "gpt"}},
			},
		},
	})
	self := reg.ReviewTier("self-review")
	if self.Name != "self-review" || self.SelfReview || len(self.Reviewers) != 1 || self.Reviewers[0].Model != "gpt" {
		t.Fatalf("legacy simple override = %+v, want canonical self-review using gpt", self)
	}
	comprehensive := reg.ReviewTier("high-powered")
	if comprehensive.Name != "comprehensive" || comprehensive.SelfReview || len(comprehensive.Reviewers) != 2 {
		t.Fatalf("legacy high-powered override = %+v, want canonical comprehensive with two reviewers", comprehensive)
	}
}

func TestReviewTierDefaultOverride(t *testing.T) {
	reg := NewRegistry(&Config{
		Models: map[string]Model{"claude": {Backend: "anthropic", Model: "claude-x"}},
		Roles:  Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
		Reviews: Reviews{
			Default: "simple",
			Tiers:   map[string]ReviewTier{"simple": {Strategy: "coordinator"}},
		},
	})
	def := reg.ReviewTier("")
	if def.Name != "self-review" || !def.SelfReview || def.Fallback {
		t.Fatalf("legacy default override = %+v, want canonical self-review", def)
	}
}

// A tier may task distinct reviewers — different models, or the same model twice
// — each with its own focus prompt and label (spec §13.1).
func TestReviewTierFocusedReviewers(t *testing.T) {
	reg := NewRegistry(&Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "claude-x"},
			"gpt":    {Backend: "openai", Model: "gpt-x"},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
		Reviews: Reviews{
			Default: "deep",
			Tiers: map[string]ReviewTier{
				"deep": {
					Description: "risky changes",
					Prompt:      "Be concrete.",
					Reviewers: []Reviewer{
						{Name: "readability", Model: "claude", Prompt: "Focus on conciseness.", Thinking: "low"},
						{Name: "performance", Model: "gpt", Prompt: "Focus on performance."},
						{Model: "claude"},
						{Model: "claude"}, // duplicate label gets disambiguated
					},
				},
			},
		},
	})
	td := reg.ReviewTier("")
	if td.Name != "deep" || td.SelfReview || td.Description != "risky changes" {
		t.Fatalf("resolved deep tier = %+v", td)
	}
	want := []ResolvedReviewer{
		{Label: "readability", Model: "claude", Prompt: "Be concrete.\n\nFocus on conciseness.", Thinking: "low"},
		{Label: "performance", Model: "gpt", Prompt: "Be concrete.\n\nFocus on performance."},
		{Label: "claude", Model: "claude", Prompt: "Be concrete."},
		{Label: "claude#2", Model: "claude", Prompt: "Be concrete."},
	}
	if !reflect.DeepEqual(td.Reviewers, want) {
		t.Fatalf("resolved reviewers = %+v, want %+v", td.Reviewers, want)
	}
	// ReviewTiers lists every effective tier, default first.
	tiers := reg.ReviewTiers()
	if len(tiers) == 0 || tiers[0].Name != "deep" || !tiers[0].Default {
		t.Fatalf("ReviewTiers should list the default first: %+v", tiers)
	}
	byName := map[string]ReviewTierInfo{}
	for _, ti := range tiers {
		byName[ti.Name] = ti
	}
	if s, ok := byName["self-review"]; !ok || !s.SelfReview || s.Description == "" {
		t.Fatalf("built-in self-review tier missing/incomplete: %+v", byName)
	}
	if _, ok := byName["simple"]; ok {
		t.Fatalf("legacy aliases must be hidden from effective listings: %+v", byName)
	}
}

func TestReviewTierValidation(t *testing.T) {
	base := func() *Config {
		return &Config{
			Models: map[string]Model{"claude": {Backend: "anthropic", Model: "claude-x"}},
			Roles:  Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
		}
	}
	// Unknown strategy.
	c := base()
	c.Reviews.Tiers = map[string]ReviewTier{"x": {Strategy: "bogus"}}
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "unknown strategy") {
		t.Fatalf("expected unknown strategy error, got %v", err)
	}
	// Agents tier referencing an unknown model.
	c = base()
	c.Reviews.Tiers = map[string]ReviewTier{"x": {Strategy: "agents", Models: []string{"ghost"}}}
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("expected unknown model error, got %v", err)
	}
	// Default naming no tier.
	c = base()
	c.Reviews.Default = "ghost-tier"
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "unknown tier") {
		t.Fatalf("expected unknown tier error, got %v", err)
	}
	// A reviewer entry referencing an unknown model.
	c = base()
	c.Reviews.Tiers = map[string]ReviewTier{"x": {Reviewers: []Reviewer{{Model: "ghost"}}}}
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("expected unknown model error, got %v", err)
	}
	// A reviewer entry with no model at all.
	c = base()
	c.Reviews.Tiers = map[string]ReviewTier{"x": {Reviewers: []Reviewer{{Prompt: "focus"}}}}
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "no model") {
		t.Fatalf("expected missing-model error, got %v", err)
	}
	// A reviewer with an invalid thinking level.
	c = base()
	c.Reviews.Tiers = map[string]ReviewTier{"x": {Reviewers: []Reviewer{{Model: "claude", Thinking: "turbo"}}}}
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "unknown thinking level") {
		t.Fatalf("expected thinking-level error, got %v", err)
	}
	// models and reviewers are mutually exclusive.
	c = base()
	c.Reviews.Tiers = map[string]ReviewTier{"x": {Models: []string{"claude"}, Reviewers: []Reviewer{{Model: "claude"}}}}
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected models/reviewers conflict error, got %v", err)
	}
	// A self-review tier with stray models is allowed (models ignored).
	c = base()
	c.Reviews.Tiers = map[string]ReviewTier{"x": {Strategy: "coordinator", Models: []string{"ghost"}}}
	if err := c.validate(); err != nil {
		t.Fatalf("self-review tier should validate, got %v", err)
	}
}

func TestResolveKeyPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)

	if err := secrets.Set("ANTHROPIC_API_KEY", "stored-token"); err != nil {
		t.Fatalf("secrets.Set: %v", err)
	}
	m := Model{Backend: "anthropic", KeyEnv: "ANTHROPIC_API_KEY"}

	// Env var unset: falls back to the stored token.
	t.Setenv("ANTHROPIC_API_KEY", "")
	if got := resolveKey(m); got != "stored-token" {
		t.Fatalf("resolveKey (env unset) = %q, want stored-token", got)
	}

	// Env var set: explicit env wins over the stored token.
	t.Setenv("ANTHROPIC_API_KEY", "env-token")
	if got := resolveKey(m); got != "env-token" {
		t.Fatalf("resolveKey (env set) = %q, want env-token", got)
	}

	// No key_env: empty.
	if got := resolveKey(Model{Backend: "ollama"}); got != "" {
		t.Fatalf("resolveKey (no key_env) = %q, want empty", got)
	}
}

func TestBudgetValidation(t *testing.T) {
	bad := baseRegistry().cfg
	bad.Budget.SessionCost = -1
	if err := bad.validate(); err == nil {
		t.Fatal("negative budget should be rejected")
	}
}

func TestNotifyValidation(t *testing.T) {
	bad := baseRegistry().cfg
	bad.Notify = Notify{URL: "https://ntfy.sh/x", Events: []string{"bogus"}}
	if err := bad.validate(); err == nil {
		t.Fatal("unknown notification event should be rejected")
	}
	for _, n := range []Notify{
		{APNs: NotifyAPNs{KeyEnv: "APNS_KEY", KeyID: "K"}},
		{APNs: NotifyAPNs{KeyEnv: "YCC_TOKEN", KeyID: "K", TeamID: "T"}},
		{Alertmanager: NotifyAlertIntake{Project: "p"}},
		{Alertmanager: NotifyAlertIntake{TokenEnv: "YCC_TOKEN"}},
	} {
		cfg := baseRegistry().cfg
		cfg.Notify = n
		if err := cfg.validate(); err == nil {
			t.Errorf("notify %+v accepted", n)
		}
	}
	good := baseRegistry().cfg
	good.Notify = Notify{
		Events:       []string{"question", "alert"},
		APNs:         NotifyAPNs{KeyEnv: "APNS_KEY", KeyID: "K", TeamID: "T"},
		Alertmanager: NotifyAlertIntake{TokenEnv: "ALERT_TOKEN", Project: "p"},
	}
	if err := good.validate(); err != nil {
		t.Fatalf("valid APNs/alert intake config rejected: %v", err)
	}
	// Agent subprocesses must not inherit the notification credentials.
	NewRegistry(good)
	for _, name := range []string{"APNS_KEY", "ALERT_TOKEN"} {
		if len(credenv.Scrub([]string{name + "=secret"})) != 0 {
			t.Errorf("%s is not scrubbed from child environments", name)
		}
	}
}

func TestPublishValidation(t *testing.T) {
	// The upload token must not travel in clear text or go unnamed.
	for _, p := range []Publish{
		{URL: "http://paste.example.com", TokenEnv: "PUBLISH_TOKEN"},
		{URL: "https://paste.example.com"},
		{URL: "https://paste.example.com", TokenEnv: "YCC_TOKEN"},
		{URL: "paste.example.com", TokenEnv: "PUBLISH_TOKEN"},
		{TokenEnv: "PUBLISH_TOKEN"},
	} {
		cfg := baseRegistry().cfg
		cfg.Publish = p
		if err := cfg.validate(); err == nil {
			t.Errorf("publish %+v accepted", p)
		}
	}
	for _, p := range []Publish{
		{},
		{URL: "https://paste.example.com", TokenEnv: "PUBLISH_TOKEN"},
		{URL: "http://127.0.0.1:8095", Name: "local", TokenEnv: "PUBLISH_TOKEN"},
	} {
		cfg := baseRegistry().cfg
		cfg.Publish = p
		if err := cfg.validate(); err != nil {
			t.Errorf("publish %+v rejected: %v", p, err)
		}
	}
}

func TestRetryPolicy(t *testing.T) {
	cfg := baseRegistry().cfg
	cfg.Retry = Retry{MaxAttempts: 5, BaseDelayMS: 250, MaxDelayMS: 10_000, MaxRetryAfterMS: 2000, MaxTotalWaitMS: 4000}
	want := engine.RetryPolicy{MaxAttempts: 5, BaseDelay: 250 * time.Millisecond, MaxDelay: 10 * time.Second, MaxRetryAfter: 2 * time.Second, MaxTotalWait: 4 * time.Second}
	if got := NewRegistry(cfg).RetryPolicy(); got != want {
		t.Fatalf("RetryPolicy() = %+v, want %+v", got, want)
	}
}

// [retry] parses from TOML and a partial block overlays only the set fields,
// leaving the rest at the engine default.
func TestRetryParsePartialOverlay(t *testing.T) {
	const src = `
[models.c]
backend = "ollama"
model = "m"

[roles]
coordinator = "c"
implementer = "c"
reviewers = ["c"]

[retry]
max_attempts = 7
`
	path := filepath.Join(t.TempDir(), "ycc.toml")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Retry.MaxAttempts != 7 {
		t.Fatalf("Retry.MaxAttempts = %d, want 7", c.Retry.MaxAttempts)
	}
	def := engine.DefaultRetryPolicy()
	want := engine.RetryPolicy{MaxAttempts: 7, BaseDelay: def.BaseDelay, MaxDelay: def.MaxDelay, MaxRetryAfter: def.MaxRetryAfter, MaxTotalWait: def.MaxTotalWait} // explicit max_attempts overrides default class caps
	if p := NewRegistry(c).RetryPolicy(); p != want {
		t.Fatalf("RetryPolicy() = %+v, want %+v (only max_attempts overlaid)", p, want)
	}
}

// max_attempts = 1 disables retry entirely (policy has MaxAttempts 1, so the
// loop's "zero => default" fallback never kicks in).
func TestRetryMaxAttemptsOneDisables(t *testing.T) {
	reg := NewRegistry(&Config{
		Models: map[string]Model{"c": {Backend: "ollama", Model: "m"}},
		Roles:  Roles{Coordinator: "c", Implementer: "c", Reviewers: []string{"c"}},
		Retry:  Retry{MaxAttempts: 1},
	})
	if p := reg.RetryPolicy(); p.MaxAttempts != 1 {
		t.Fatalf("RetryPolicy().MaxAttempts = %d, want 1 (retry disabled)", p.MaxAttempts)
	}
}

// validate rejects negative retry values and max_delay_ms < base_delay_ms.
func TestRetryValidation(t *testing.T) {
	base := func() *Config {
		return &Config{
			Models: map[string]Model{"c": {Backend: "ollama", Model: "m"}},
			Roles:  Roles{Coordinator: "c", Implementer: "c", Reviewers: []string{"c"}},
		}
	}
	neg := base()
	neg.Retry = Retry{MaxAttempts: -1}
	if err := neg.validate(); err == nil {
		t.Fatal("validate with negative max_attempts succeeded, want error")
	}
	negDelay := base()
	negDelay.Retry = Retry{BaseDelayMS: -5}
	if err := negDelay.validate(); err == nil {
		t.Fatal("validate with negative base_delay_ms succeeded, want error")
	}
	for _, retry := range []Retry{{MaxRetryAfterMS: -1}, {MaxTotalWaitMS: -1}} {
		cfg := base()
		cfg.Retry = retry
		if err := cfg.validate(); err == nil {
			t.Fatalf("accepted negative retry budget %+v", retry)
		}
	}
	inverted := base()
	inverted.Retry = Retry{BaseDelayMS: 1000, MaxDelayMS: 500}
	if err := inverted.validate(); err == nil {
		t.Fatal("validate with max_delay_ms < base_delay_ms succeeded, want error")
	}
	ok := base()
	ok.Retry = Retry{BaseDelayMS: 500, MaxDelayMS: 500}
	if err := ok.validate(); err != nil {
		t.Fatalf("validate with equal delays failed: %v", err)
	}
}

func TestWorkImplementationDefaultAndSet(t *testing.T) {
	// Unset defaults to direct; an explicit delegate setting is still supported.
	if got := (Work{}).ResolvedImplementation(); got != ImplementationDirect {
		t.Fatalf("empty Work.ResolvedImplementation = %q, want %q", got, ImplementationDirect)
	}
	reg := baseRegistry()
	if got := reg.WorkImplementation(); got != ImplementationDirect {
		t.Fatalf("default WorkImplementation = %q, want %q", got, ImplementationDirect)
	}

	path := filepath.Join(t.TempDir(), "ycc.toml")
	reg.SetPath(path)
	if err := reg.SetWorkImplementation(ImplementationDelegate); err != nil {
		t.Fatalf("SetWorkImplementation(delegate): %v", err)
	}
	if got := reg.WorkImplementation(); got != ImplementationDelegate {
		t.Fatalf("live WorkImplementation = %q, want %q", got, ImplementationDelegate)
	}
	// Survives a reload from disk.
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load after SetWorkImplementation: %v", err)
	}
	if loaded.Work.ResolvedImplementation() != ImplementationDelegate {
		t.Fatalf("persisted work implementation = %q", loaded.Work.Implementation)
	}
	// A bogus value is rejected and leaves the live config unchanged.
	if err := reg.SetWorkImplementation("bogus"); err == nil {
		t.Fatal("SetWorkImplementation(bogus) succeeded, want error")
	}
	if got := reg.WorkImplementation(); got != ImplementationDelegate {
		t.Fatalf("rejected set changed live value to %q", got)
	}
}

func TestWorkImplementationValidation(t *testing.T) {
	base := func() *Config {
		return &Config{
			Models: map[string]Model{"c": {Backend: "ollama", Model: "m"}},
			Roles:  Roles{Coordinator: "c", Implementer: "c", Reviewers: []string{"c"}},
		}
	}
	bad := base()
	bad.Work = Work{Implementation: "sometimes"}
	if err := bad.validate(); err == nil {
		t.Fatal("validate with unknown work.implementation succeeded, want error")
	}
	for _, v := range []string{"", ImplementationDelegate, ImplementationDirect} {
		c := base()
		c.Work = Work{Implementation: v}
		if err := c.validate(); err != nil {
			t.Fatalf("validate work.implementation=%q failed: %v", v, err)
		}
	}
}

// The [reviews] TOML shape documented in spec §13.1 parses and resolves as
// written: named tiers, a shorthand models tier, and a long-form tier whose
// reviewers each carry their own model, label, focus prompt, and thinking level.
func TestReviewTierSpecTOMLShape(t *testing.T) {
	toml := `
[models.claude]
backend = "anthropic"
model = "claude-x"
[models.gpt]
backend = "openai"
model = "gpt-x"

[roles]
coordinator = "claude"
implementer = "claude"
reviewers = ["claude"]

[reviews]
default = "standard"

[reviews.tiers.standard]
models = ["claude"]

[reviews.tiers.deep]
description = "large, risky, or performance-sensitive changes"
prompt = "Cite file:line for every finding."

  [[reviews.tiers.deep.reviewers]]
  name   = "readability"
  model  = "claude"
  prompt = "Focus on conciseness."
  thinking = "high"

  [[reviews.tiers.deep.reviewers]]
  name   = "performance"
  model  = "gpt"
  prompt = "Focus on performance."

[reviews.tiers.self-review]
strategy = "coordinator"
`
	c, err := loadSpecTOML(t, toml)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	reg := NewRegistry(c)
	td := reg.ReviewTier("deep")
	t.Logf("%+v", td)
	if len(td.Reviewers) != 2 || td.Reviewers[1].Model != "gpt" {
		t.Fatalf("bad: %+v", td)
	}
	if td.Reviewers[0].Prompt != "Cite file:line for every finding.\n\nFocus on conciseness." {
		t.Fatalf("prompt: %q", td.Reviewers[0].Prompt)
	}
	if reg.ReviewTier("").Name != "standard" {
		t.Fatalf("default: %+v", reg.ReviewTier(""))
	}
}

func TestWorktreeConfigValidation(t *testing.T) {
	cfg := DefaultAnthropic("https://api", "claude", "KEY", 4096)
	cfg.Worktree.SetupTimeoutSeconds = -1
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "worktree.setup_timeout_seconds") {
		t.Fatalf("negative worktree timeout validation = %v", err)
	}
}

func TestLoadWorktreeLenient(t *testing.T) {
	dir := t.TempDir()
	partial := `
unknown_top_level = "ignored"
[worktree]
copy = [".env"]
link = ["node_modules"]
setup = ["make prepare"]
setup_timeout_seconds = 17
env = { FOO = "bar" }
`
	if err := os.WriteFile(filepath.Join(dir, "ycc.toml"), []byte(partial), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := LoadWorktree(dir)
	if !ok {
		t.Fatal("LoadWorktree did not find partial [worktree] table")
	}
	want := Worktree{
		Copy: []string{".env"}, Link: []string{"node_modules"}, Setup: []string{"make prepare"},
		Env: map[string]string{"FOO": "bar"}, SetupTimeoutSeconds: 17,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LoadWorktree = %+v, want %+v", got, want)
	}

	if _, ok := LoadWorktree(t.TempDir()); ok {
		t.Fatal("missing ycc.toml reported a worktree config")
	}
	absent := t.TempDir()
	if err := os.WriteFile(filepath.Join(absent, "ycc.toml"), []byte("other = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadWorktree(absent); ok {
		t.Fatal("absent [worktree] table reported a config")
	}
	empty := t.TempDir()
	if err := os.WriteFile(filepath.Join(empty, "ycc.toml"), []byte("[worktree]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadWorktree(empty); ok {
		t.Fatal("empty [worktree] table reported a config")
	}
}

func TestRegistryWorktreeConfigIsDeepCopy(t *testing.T) {
	original := Worktree{Copy: []string{".env"}, Env: map[string]string{"FOO": "bar"}}
	reg := NewRegistry(&Config{Worktree: original})
	got := reg.WorktreeConfig()
	got.Copy[0] = "changed"
	got.Env["FOO"] = "changed"
	again := reg.WorktreeConfig()
	if again.Copy[0] != ".env" || again.Env["FOO"] != "bar" {
		t.Fatalf("registry worktree config was aliased: %+v", again)
	}
}

func TestIntegrationAgentAttempts(t *testing.T) {
	if got := (Integration{}).EffectiveAgentAttempts(); got != 1 {
		t.Fatalf("nil agent_attempts = %d, want 1", got)
	}
	zero := 0
	cfg := DefaultAnthropic("https://api", "claude", "KEY", 4096)
	cfg.Integration = Integration{AgentAttempts: &zero}
	if err := cfg.validate(); err != nil {
		t.Fatalf("explicit zero agent_attempts rejected: %v", err)
	}
	if got := cfg.Integration.EffectiveAgentAttempts(); got != 0 {
		t.Fatalf("explicit zero agent_attempts = %d", got)
	}
	negative := -1
	cfg.Integration.AgentAttempts = &negative
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "integration.agent_attempts") {
		t.Fatalf("negative agent_attempts validation = %v", err)
	}
}

func TestRegistryIntegrationConfigIsDeepCopy(t *testing.T) {
	attempts := 2
	reg := NewRegistry(&Config{Integration: Integration{AgentAttempts: &attempts}})
	got := reg.IntegrationConfig()
	*got.AgentAttempts = 9
	again := reg.IntegrationConfig()
	if again.AgentAttempts == nil || *again.AgentAttempts != 2 {
		t.Fatalf("registry integration config pointer was aliased: %+v", again)
	}
}

func loadSpecTOML(t *testing.T, s string) (*Config, error) {
	t.Helper()
	p := t.TempDir() + "/ycc.toml"
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

// --- Review-tier runtime mutation (task 0297) ---

// twoModelRegistry is baseRegistry plus a second "gpt" model, for tier tests
// that need more than one logical model.
func twoModelRegistry() *Registry {
	return NewRegistry(&Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "claude-x"},
			"gpt":    {Backend: "openai", Model: "gpt-x"},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
	})
}

func TestReviewTierConfigsListing(t *testing.T) {
	reg := twoModelRegistry()
	listings, def := reg.ReviewTierConfigs()
	if def != "standard" {
		t.Fatalf("default = %q, want standard", def)
	}
	names := make([]string, 0, len(listings))
	for _, l := range listings {
		names = append(names, l.Name)
		if !l.Builtin {
			t.Fatalf("unexpected non-builtin tier %q with no config", l.Name)
		}
		if l.Configured {
			t.Fatalf("tier %q reported configured with no config entry", l.Name)
		}
		if l.Tier.Description == "" {
			t.Fatalf("builtin tier %q missing inherited description", l.Name)
		}
	}
	want := []string{"comprehensive", "self-review", "standard"} // sorted
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("tier names = %v, want %v", names, want)
	}

	// A custom tier and a built-in override both show up flagged correctly.
	if err := reg.UpsertReviewTier("deep", ReviewTier{
		Reviewers: []Reviewer{{Name: "perf", Model: "gpt", Thinking: "max"}},
	}); err != nil {
		t.Fatalf("UpsertReviewTier(deep): %v", err)
	}
	if err := reg.UpsertReviewTier("self-review", ReviewTier{Strategy: "coordinator"}); err != nil {
		t.Fatalf("UpsertReviewTier(self-review override): %v", err)
	}
	listings, _ = reg.ReviewTierConfigs()
	byName := map[string]ReviewTierListing{}
	for _, l := range listings {
		byName[l.Name] = l
	}
	if l := byName["deep"]; l.Builtin || !l.Configured || len(l.Tier.Reviewers) != 1 || l.Tier.Reviewers[0].Thinking != "max" {
		t.Fatalf("deep listing = %+v", l)
	}
	if l := byName["self-review"]; !l.Builtin || !l.Configured {
		t.Fatalf("self-review override listing = %+v", l)
	}
}

func TestUpsertReviewTierValidatesLikeLoad(t *testing.T) {
	reg := twoModelRegistry()
	cases := []struct {
		name string
		tier ReviewTier
	}{
		{"badstrat", ReviewTier{Strategy: "nope"}},
		{"both", ReviewTier{Models: []string{"claude"}, Reviewers: []Reviewer{{Model: "gpt"}}}},
		{"unkmodel", ReviewTier{Models: []string{"missing"}}},
		{"nomodel", ReviewTier{Reviewers: []Reviewer{{Name: "x"}}}},
		{"badlevel", ReviewTier{Reviewers: []Reviewer{{Model: "gpt", Thinking: "ultra"}}}},
		{"", ReviewTier{Models: []string{"claude"}}}, // empty name
	}
	for _, c := range cases {
		if err := reg.UpsertReviewTier(c.name, c.tier); err == nil {
			t.Fatalf("UpsertReviewTier(%q, %+v) accepted, want error", c.name, c.tier)
		}
	}
	// Nothing was written.
	if listings, _ := reg.ReviewTierConfigs(); len(listings) != 3 {
		t.Fatalf("expected only the 3 builtins after rejected upserts, got %d", len(listings))
	}
}

func TestUpsertReviewTierPreservesButDoesNotAddDisabledModels(t *testing.T) {
	reg := twoModelRegistry()
	if err := reg.UpsertReviewTier("deep", ReviewTier{Models: []string{"gpt"}}); err != nil {
		t.Fatal(err)
	}
	gpt, _ := reg.GetModel("gpt")
	gpt.Disabled = true
	if err := reg.UpsertModel("gpt", gpt, false); err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertReviewTier("new", ReviewTier{Models: []string{"gpt"}}); !errors.Is(err, ErrModelDisabled) {
		t.Fatalf("new tier with disabled model err = %v, want ErrModelDisabled", err)
	}
	if err := reg.UpsertReviewTier("deep", ReviewTier{Description: "edited", Models: []string{"gpt"}}); err != nil {
		t.Fatalf("editing tier while preserving disabled slot: %v", err)
	}
}

func TestUpsertReviewTierResolvesLive(t *testing.T) {
	reg := twoModelRegistry()
	if err := reg.UpsertReviewTier("deep", ReviewTier{
		Prompt:    "Cite file:line.",
		Reviewers: []Reviewer{{Name: "perf", Model: "gpt", Prompt: "Focus on perf.", Thinking: "high"}},
	}); err != nil {
		t.Fatalf("UpsertReviewTier: %v", err)
	}
	res := reg.ReviewTier("deep")
	if res.Fallback || res.SelfReview || len(res.Reviewers) != 1 {
		t.Fatalf("resolved deep = %+v", res)
	}
	rv := res.Reviewers[0]
	if rv.Label != "perf" || rv.Model != "gpt" || rv.Thinking != "high" {
		t.Fatalf("resolved reviewer = %+v", rv)
	}
}

func TestRemoveReviewTier(t *testing.T) {
	reg := twoModelRegistry()
	// No configured entry: both a builtin and an unknown name are rejected.
	if err := reg.RemoveReviewTier("self-review"); err == nil {
		t.Fatal("removing unconfigured builtin should fail")
	}
	if err := reg.RemoveReviewTier("nope"); err == nil {
		t.Fatal("removing unknown tier should fail")
	}

	// A builtin override is removable (reverts to builtin behaviour).
	if err := reg.UpsertReviewTier("comprehensive", ReviewTier{Models: []string{"claude", "gpt"}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RemoveReviewTier("comprehensive"); err != nil {
		t.Fatalf("RemoveReviewTier(comprehensive override): %v", err)
	}
	if got := reg.ReviewTier("comprehensive"); len(got.Reviewers) != 1 || got.Reviewers[0].Model != "claude" {
		t.Fatalf("comprehensive after override removal = %+v, want builtin roles.reviewers", got)
	}

	// A custom tier that is the current default cannot be removed...
	if err := reg.UpsertReviewTier("deep", ReviewTier{Models: []string{"gpt"}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetReviewDefault("deep"); err != nil {
		t.Fatal(err)
	}
	if err := reg.RemoveReviewTier("deep"); err == nil {
		t.Fatal("removing the default custom tier should fail")
	}
	// ...until the default moves away.
	if err := reg.SetReviewDefault(""); err != nil {
		t.Fatal(err)
	}
	if err := reg.RemoveReviewTier("deep"); err != nil {
		t.Fatalf("RemoveReviewTier(deep): %v", err)
	}
	if res := reg.ReviewTier("deep"); !res.Fallback {
		t.Fatalf("deep should be unknown after removal, got %+v", res)
	}
}

func TestSetReviewDefault(t *testing.T) {
	reg := twoModelRegistry()
	if err := reg.SetReviewDefault("nope"); err == nil {
		t.Fatal("unknown default should be rejected")
	}
	if err := reg.SetReviewDefault("self-review"); err != nil {
		t.Fatalf("SetReviewDefault(self-review): %v", err)
	}
	if def := reg.ReviewTier(""); def.Name != "self-review" || !def.SelfReview {
		t.Fatalf("default after SetReviewDefault = %+v, want self-review", def)
	}
	if err := reg.SetReviewDefault(""); err != nil {
		t.Fatalf("clearing default: %v", err)
	}
	if def := reg.ReviewTier(""); def.Name != "standard" {
		t.Fatalf("cleared default = %+v, want standard", def)
	}
}

func TestReviewTierLegacyConfigAndMutationsCanonicalize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	cfg := &Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "claude-x"},
			"gpt":    {Backend: "openai", Model: "gpt-x"},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude", "gpt"}},
		Reviews: Reviews{
			Default: "single-opus",
			Tiers: map[string]ReviewTier{
				"simple":      {Strategy: "agents", Models: []string{"gpt"}},
				"single-opus": {Models: []string{"gpt"}},
			},
		},
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(cfg)
	reg.SetPath(path)

	listings, def := reg.ReviewTierConfigs()
	if def != "standard" || len(listings) != 3 {
		t.Fatalf("legacy listing default=%q tiers=%+v, want three canonical builtins", def, listings)
	}
	for _, l := range listings {
		if canonicalReviewTierName(l.Name) != l.Name {
			t.Fatalf("legacy alias leaked into listing: %+v", l)
		}
	}
	if got := reg.ReviewTier(""); got.Name != "standard" || len(got.Reviewers) != 1 || got.Reviewers[0].Model != "gpt" {
		t.Fatalf("legacy default/override resolved as %+v", got)
	}

	// Legacy mutation inputs write only canonical names.
	if err := reg.UpsertReviewTier("simple", ReviewTier{Strategy: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetReviewDefault("single-opus"); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Reviews.Default != "standard" {
		t.Fatalf("persisted default = %q, want standard", loaded.Reviews.Default)
	}
	if _, ok := loaded.Reviews.Tiers["simple"]; ok {
		t.Fatal("legacy simple override remained after runtime upsert")
	}
	if _, ok := loaded.Reviews.Tiers["self-review"]; !ok {
		t.Fatal("canonical self-review override was not persisted")
	}
}

// Review-tier edits persist to ycc.toml and survive a reload; a persist failure
// reverts the in-memory change.
func TestReviewTierMutationsPersistAndRevert(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ycc.toml")
	cfg := &Config{
		Models: map[string]Model{
			"claude": {Backend: "anthropic", Model: "claude-x"},
			"gpt":    {Backend: "openai", Model: "gpt-x"},
		},
		Roles: Roles{Coordinator: "claude", Implementer: "claude", Reviewers: []string{"claude"}},
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(cfg)
	reg.SetPath(path)

	if err := reg.UpsertReviewTier("deep", ReviewTier{
		Description: "risky changes",
		Reviewers:   []Reviewer{{Name: "perf", Model: "gpt", Thinking: "max"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetReviewDefault("deep"); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if loaded.Reviews.Default != "deep" {
		t.Fatalf("persisted default = %q, want deep", loaded.Reviews.Default)
	}
	dt := loaded.Reviews.Tiers["deep"]
	if dt.Description != "risky changes" || len(dt.Reviewers) != 1 || dt.Reviewers[0].Thinking != "max" {
		t.Fatalf("persisted deep = %+v", dt)
	}

	// Point the registry at an unwritable path (parent is a regular file, so
	// Save's MkdirAll fails): the mutation must revert.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg.SetPath(filepath.Join(blocker, "ycc.toml"))
	if err := reg.UpsertReviewTier("another", ReviewTier{Models: []string{"claude"}}); err == nil {
		t.Fatal("upsert with unwritable path should fail")
	}
	if _, ok := reg.cfg.Reviews.Tiers["another"]; ok {
		t.Fatal("failed persist should revert the in-memory upsert")
	}
	if err := reg.SetReviewDefault("self-review"); err == nil {
		t.Fatal("set default with unwritable path should fail")
	}
	if reg.cfg.Reviews.Default != "deep" {
		t.Fatalf("failed persist should revert default, got %q", reg.cfg.Reviews.Default)
	}
	if err := reg.RemoveReviewTier("deep"); err == nil {
		t.Fatal("remove with unwritable path should fail (or default guard)")
	}
}
