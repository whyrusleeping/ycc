package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
)

// A model with no credential on the host is reported without a provider
// request, as "Not set up": the web client keys its setup wording on that
// prefix, so it is a client contract.
func TestModelWithoutCredentialIsNotSetUp(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NO_SUCH_TEST_KEY", "")
	reg := config.NewRegistry(&config.Config{
		Models: map[string]config.Model{
			// An unreachable endpoint: a probe would fail as a network error, not "Not set up".
			"m": {Backend: "openai-compatible", BaseURL: "http://127.0.0.1:1/v1", Model: "x", KeyEnv: "NO_SUCH_TEST_KEY"},
		},
		Roles: config.Roles{Coordinator: "m", Implementer: "m", Reviewers: []string{"m"}},
	})
	c := modelTarget(reg, "m").Run(context.Background())
	if c.Status != StatusFail || !strings.HasPrefix(c.Detail, "Not set up") || !strings.Contains(c.Remedy, "ycc token set NO_SUCH_TEST_KEY") {
		t.Fatalf("got %+v", c)
	}
}

func TestGeminiOAuthWithoutLoginIsNotSetUp(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("APPDATA", dir)
	reg := config.NewRegistry(&config.Config{
		Models: map[string]config.Model{
			"gemini": {Backend: "gemini", BaseURL: "http://127.0.0.1:1", Model: "gemini-4-neon", Auth: "oauth"},
		},
	})
	c := modelTarget(reg, "gemini").Run(context.Background())
	if c.Status != StatusFail || c.Detail != "Not set up: no Google subscription login." {
		t.Fatalf("got %+v", c)
	}
	if !strings.Contains(c.Remedy, "`ycc login google`") {
		t.Errorf("remedy should recommend `ycc login google`, got %q", c.Remedy)
	}
}

// Each of several Claude subscription accounts gets a check reporting its
// login and routing state; a single healthy login gets none.
func TestSubscriptionAccountChecks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	login := func(id string, flow int) {
		t.Helper()
		if err := anthropicauth.SaveAccount(id, &anthropicauth.Credentials{
			AccessToken: "sk-ant-oat01-" + id, RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: flow,
		}); err != nil {
			t.Fatal(err)
		}
	}
	login("a", anthropicauth.FlowVersion)
	reg := config.NewRegistry(&config.Config{})
	if got := subscriptionTargets(reg); len(got) != 0 {
		t.Fatalf("single healthy login has checks: %+v", got)
	}
	login("b", 0)
	login("c", anthropicauth.FlowVersion)
	reg.SubscriptionPool().RecordRateLimit("anthropic", "c", time.Now().Add(time.Hour))
	want := map[string]Status{"sub:anthropic:a": StatusOK, "sub:anthropic:b": StatusFail, "sub:anthropic:c": StatusOK}
	targets := subscriptionTargets(reg)
	if len(targets) != len(want) {
		t.Fatalf("targets = %+v", targets)
	}
	for _, target := range targets {
		if c := target.Run(context.Background()); c.Status != want[target.ID] {
			t.Errorf("%s: %+v, want %s", target.ID, c, want[target.ID])
		}
	}
	// A limited account alerts only once no other account can take sessions.
	reg.SubscriptionPool().RecordRateLimit("anthropic", "a", time.Now().Add(time.Hour))
	if c := subscriptionCheck(reg, "c"); c.Status != StatusWarn || !strings.Contains(c.Detail, "no other account") {
		t.Errorf("all limited: %+v", c)
	}
}

// An account whose login failed is reported failed until it is logged in
// again, and healthy as soon as it is.
func TestSubscriptionCheckClearsAfterRelogin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer tokenSrv.Close()
	old := anthropicauth.TokenEndpoint
	anthropicauth.TokenEndpoint = tokenSrv.URL
	defer func() { anthropicauth.TokenEndpoint = old }()
	save := func(id, access string, expires time.Time) {
		t.Helper()
		if err := anthropicauth.SaveAccount(id, &anthropicauth.Credentials{
			AccessToken: access, RefreshToken: "rt", ExpiresAt: expires.Unix(), FlowVersion: anthropicauth.FlowVersion,
		}); err != nil {
			t.Fatal(err)
		}
	}
	save("a", "sk-ant-oat01-old", time.Now().Add(-time.Hour)) // refresh will be refused
	save("b", "sk-ant-oat01-b", time.Now().Add(time.Hour))
	reg := config.NewRegistry(&config.Config{Models: map[string]config.Model{
		"sub": {Backend: "anthropic", BaseURL: "http://127.0.0.1:1", Model: "claude-opus-4-8", Auth: "oauth"},
	}})
	if _, _, err := reg.Build("sub"); err != nil {
		t.Fatal(err)
	}
	if c := subscriptionCheck(reg, "a"); c.Status != StatusFail {
		t.Fatalf("failed login: %+v", c)
	}
	save("a", "sk-ant-oat01-new", time.Now().Add(time.Hour))
	if c := subscriptionCheck(reg, "a"); c.Status != StatusOK {
		t.Fatalf("after re-login: %+v", c)
	}
}
