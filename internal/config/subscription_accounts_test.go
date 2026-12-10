package config

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
)

const subscriptionsSample = `
max_tokens = 4096

[models.claude]
backend = "anthropic"
model = "claude-opus-4-8"
auth = "oauth"

[models.claude-work]
backend = "anthropic"
model = "claude-opus-4-8"
auth = "oauth"
subscription = "work"

[roles]
coordinator = "claude"
implementer = "claude"

[subscriptions.anthropic.default]
priority = 10
soft_limit = 80
hard_limit = 95.5

[subscriptions.anthropic.work]
label = "Work Max"
priority = -1
disabled = true
`

func TestSubscriptionsConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ycc.toml")
	if err := os.WriteFile(path, []byte(subscriptionsSample), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]SubscriptionAccount{"anthropic": {
		"default": {Priority: 10, SoftLimit: 80, HardLimit: 95.5},
		"work":    {Label: "Work Max", Priority: -1, Disabled: true},
	}}
	if !reflect.DeepEqual(cfg.Subscriptions, want) || cfg.Models["claude-work"].Subscription != "work" {
		t.Fatalf("loaded %+v / %+v", cfg.Subscriptions, cfg.Models["claude-work"])
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Subscriptions, want) || again.Models["claude-work"].Subscription != "work" {
		t.Fatalf("round trip lost settings: %+v", again.Subscriptions)
	}
}

func TestSubscriptionsValidation(t *testing.T) {
	base := func() *Config {
		return &Config{MaxTokens: 1, Models: map[string]Model{"m": {Backend: "anthropic", Model: "claude-x", Auth: "oauth"}}, Roles: Roles{Coordinator: "m", Implementer: "m"}}
	}
	if err := base().validate(); err != nil {
		t.Fatal(err)
	}
	for name, acct := range map[string]SubscriptionAccount{
		"negative":    {SoftLimit: -1},
		"over 100":    {HardLimit: 101},
		"NaN":         {SoftLimit: Percent(math.NaN())},
		"Inf":         {HardLimit: Percent(math.Inf(1))},
		"soft > hard": {SoftLimit: 90, HardLimit: 80},
		"soft > 100":  {SoftLimit: 100.5, HardLimit: 0},
	} {
		c := base()
		c.Subscriptions = map[string]map[string]SubscriptionAccount{"anthropic": {"work": acct}}
		if c.validate() == nil {
			t.Errorf("%s: accepted %+v", name, acct)
		}
	}
	for provider, id := range map[string]string{"anthropic": "Work", "openai": "", "gemini": "-x", "ollama": "work"} {
		c := base()
		c.Subscriptions = map[string]map[string]SubscriptionAccount{provider: {id: {}}}
		if c.validate() == nil {
			t.Errorf("accepted subscriptions.%s.%q", provider, id)
		}
	}
	c := base()
	c.Subscriptions = map[string]map[string]SubscriptionAccount{"anthropic": {"work_2": {SoftLimit: 100, HardLimit: 100}}}
	if err := c.validate(); err != nil {
		t.Fatalf("rejected valid account: %v", err)
	}
	for name, m := range map[string]Model{
		"api-key model":   {Backend: "anthropic", Model: "claude-x", Subscription: "work"},
		"bad slug":        {Backend: "anthropic", Model: "claude-x", Auth: "oauth", Subscription: "Work!"},
		"explicit apikey": {Backend: "anthropic", Model: "claude-x", Auth: "api-key", Subscription: "work"},
	} {
		if m.Validate("x") == nil {
			t.Errorf("%s: accepted subscription pin", name)
		}
		c := base()
		c.Models["x"] = m
		if c.validate() == nil {
			t.Errorf("%s: load-time validation accepted subscription pin", name)
		}
	}
}

func TestSubscriptionAccountMutationsPersistAndRollBack(t *testing.T) {
	isolateSecrets(t)
	path := filepath.Join(t.TempDir(), "ycc.toml")
	if err := os.WriteFile(path, []byte(subscriptionsSample), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(cfg)
	reg.SetPath(path)
	if err := reg.UpsertSubscriptionAccount("anthropic", "work", SubscriptionAccount{SoftLimit: 90, HardLimit: 80}); err == nil {
		t.Fatal("accepted soft > hard")
	}
	if err := reg.UpsertSubscriptionAccount("anthropic", "personal", SubscriptionAccount{Label: "Me", HardLimit: 99}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RemoveSubscriptionAccount("anthropic", "work"); err != nil {
		t.Fatal(err)
	}
	onDisk, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]SubscriptionAccount{"default": {Priority: 10, SoftLimit: 80, HardLimit: 95.5}, "personal": {Label: "Me", HardLimit: 99}}
	if !reflect.DeepEqual(onDisk.Subscriptions["anthropic"], want) {
		t.Fatalf("persisted %+v", onDisk.Subscriptions)
	}

	// A failed persist leaves the live config exactly as it was.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg.SetPath(filepath.Join(blocker, "ycc.toml"))
	before := func() map[string]SubscriptionAccountConfig {
		out := map[string]SubscriptionAccountConfig{}
		for _, a := range reg.SubscriptionAccounts("anthropic") {
			out[a.ID] = a
		}
		return out
	}
	snapshot := before()
	if err := reg.UpsertSubscriptionAccount("anthropic", "personal", SubscriptionAccount{Disabled: true}); err == nil {
		t.Fatal("upsert with unwritable path succeeded")
	}
	if err := reg.UpsertSubscriptionAccount("anthropic", "new", SubscriptionAccount{}); err == nil {
		t.Fatal("upsert with unwritable path succeeded")
	}
	if err := reg.UpsertSubscriptionAccount("openai", "default", SubscriptionAccount{}); err == nil {
		t.Fatal("upsert with unwritable path succeeded")
	}
	if err := reg.RemoveSubscriptionAccount("anthropic", "default"); err == nil {
		t.Fatal("remove with unwritable path succeeded")
	}
	if got := before(); !reflect.DeepEqual(got, snapshot) {
		t.Fatalf("failed persist changed live config:\n got %+v\nwant %+v", got, snapshot)
	}
	if len(reg.SubscriptionAccounts("openai")) != 0 {
		t.Fatal("failed upsert left an openai account behind")
	}
}

func TestSubscriptionAccountsMergeStoredCredentials(t *testing.T) {
	isolateSecrets(t)
	live := func(tok, email string) *anthropicauth.Credentials {
		return &anthropicauth.Credentials{AccessToken: tok, RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: anthropicauth.FlowVersion, Email: email, OrgName: "Org " + tok}
	}
	if err := anthropicauth.SaveAccount("zed", live("z", "z@example.com")); err != nil {
		t.Fatal(err)
	}
	if err := anthropicauth.Save(live("d", "d@example.com")); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(&Config{Subscriptions: map[string]map[string]SubscriptionAccount{"anthropic": {
		"work": {Label: "Work", Priority: 5, SoftLimit: 50},
		"zed":  {Disabled: true},
	}}})
	got := reg.SubscriptionAccounts("anthropic")
	want := []SubscriptionAccountConfig{
		{Provider: "anthropic", ID: "default", HasCreds: true, Email: "d@example.com", OrgName: "Org d"},
		{Provider: "anthropic", ID: "work", Label: "Work", Priority: 5, SoftLimit: 50},
		{Provider: "anthropic", ID: "zed", Disabled: true, HasCreds: true, Email: "z@example.com", OrgName: "Org z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SubscriptionAccounts =\n%+v\nwant\n%+v", got, want)
	}
	if acct, ok := reg.GetSubscriptionAccount("anthropic", "zed"); !ok || !acct.HasCreds || !acct.Disabled {
		t.Fatalf("GetSubscriptionAccount = %+v, %v", acct, ok)
	}
	if _, ok := reg.GetSubscriptionAccount("anthropic", "missing"); ok {
		t.Fatal("found unconfigured account without credentials")
	}

	// A pinned model needs its own account's login; an unpinned one needs any.
	pinned := Model{Backend: "anthropic", Model: "claude-x", Auth: "oauth", Subscription: "work"}
	if msg := MissingCredential(pinned); !strings.Contains(msg, "work") {
		t.Fatalf("MissingCredential(pinned to work) = %q", msg)
	}
	pinned.Subscription = "zed"
	if msg := MissingCredential(pinned); msg != "" {
		t.Fatalf("MissingCredential(pinned to zed) = %q", msg)
	}
	if err := anthropicauth.RemoveAccount("default"); err != nil {
		t.Fatal(err)
	}
	if msg := MissingCredential(Model{Backend: "anthropic", Model: "claude-x", Auth: "oauth"}); msg != "" {
		t.Fatalf("pool with only a named login reported missing: %q", msg)
	}
	if err := anthropicauth.RemoveAccount("zed"); err != nil {
		t.Fatal(err)
	}
	if msg := MissingCredential(Model{Backend: "anthropic", Model: "claude-x", Auth: "oauth"}); msg == "" {
		t.Fatal("empty pool reported no missing credential")
	}
}
