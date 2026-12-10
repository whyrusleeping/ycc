package main

import (
	"bytes"
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/openaiauth"
	"github.com/whyrusleeping/ycc/internal/server"
	"github.com/whyrusleeping/ycc/internal/session"
	"github.com/whyrusleeping/ycc/internal/subusage"
	"github.com/whyrusleeping/ycc/proto/ycc/v1/yccv1connect"
)

// sevenDayUsage reports every account at 42% of its 7-day allowance.
type sevenDayUsage struct{}

func (sevenDayUsage) Fetch(context.Context, string) (subusage.Account, error) {
	return subusage.Account{Windows: []subusage.Window{{ID: "seven_day", UsedPercent: 42}}}, nil
}

// subscriptionDaemon serves a daemon over two stored Claude logins, "default"
// and "work", and returns a runner for CLI commands against it and the path
// its config persists to.
func subscriptionDaemon(t *testing.T) (run func(args ...string) (string, error), path string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, id := range []string{"default", "work"} {
		if err := anthropicauth.SaveAccount(id, &anthropicauth.Credentials{AccessToken: id, RefreshToken: id, ExpiresAt: math.MaxInt32, FlowVersion: anthropicauth.FlowVersion}); err != nil {
			t.Fatal(err)
		}
	}
	reg := config.NewRegistry(&config.Config{
		Models: map[string]config.Model{"claude": {Backend: "anthropic", Model: "claude-a", Auth: "oauth"}},
		Roles:  config.Roles{Coordinator: "claude", Implementer: "claude"},
	})
	path = filepath.Join(t.TempDir(), "ycc.toml")
	reg.SetPath(path)
	usage := subusage.NewService(sevenDayUsage{})
	reg.SetSubscriptionPool(reg.NewSubscriptionPool(usage), usage)
	_, handler := yccv1connect.NewSessionServiceHandler(server.New(session.NewManager(reg, t.TempDir())))
	daemon := httptest.NewUnstartedServer(handler)
	// The CLI's client speaks HTTP/2 over cleartext.
	daemon.Config.Protocols = new(http.Protocols)
	daemon.Config.Protocols.SetHTTP1(true)
	daemon.Config.Protocols.SetUnencryptedHTTP2(true)
	daemon.Start()
	t.Cleanup(daemon.Close)
	return func(args ...string) (string, error) {
		var out bytes.Buffer
		root := newRootCommand(&app{})
		root.Writer = &out
		err := root.Run(context.Background(), append([]string{"ycc", "--addr", daemon.URL}, args...))
		return out.String(), err
	}, path
}

// `ycc subscription` sends only the flags given, so an omitted limit keeps its
// stored value and 0 clears one.
func TestSubscriptionCommandUpdatesAndRemovesAccounts(t *testing.T) {
	ycc, path := subscriptionDaemon(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := ycc(args...)
		if err != nil {
			t.Fatalf("ycc %s: %v", strings.Join(args, " "), err)
		}
		return out
	}
	stored := func() config.SubscriptionAccount {
		t.Helper()
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Subscriptions["anthropic"]["work"]
	}

	run("subscription", "set", "work", "--label", "Work Max", "--priority", "10", "--soft", "80", "--hard", "95")
	if got := stored(); got != (config.SubscriptionAccount{Label: "Work Max", Priority: 10, SoftLimit: 80, HardLimit: 95}) {
		t.Fatalf("after set: %+v", got)
	}
	run("sub", "disable", "work")
	run("subscription", "set", "work", "--hard", "0")
	if got := stored(); got != (config.SubscriptionAccount{Label: "Work Max", Disabled: true, Priority: 10, SoftLimit: 80}) {
		t.Fatalf("after disable and clearing hard: %+v", got)
	}
	list := run("subscription", "list")
	for _, want := range []string{"PRI", "default", "work", "Work Max", "disabled", "10", "80%", "42%"} {
		if !strings.Contains(list, want) {
			t.Fatalf("list lacks %q:\n%s", want, list)
		}
	}
	run("subscription", "set", "work", "--priority=-1")
	if got := stored(); got.Priority != -1 {
		t.Fatalf("after negative priority: %+v", got)
	}
	run("subscription", "rm", "work")
	if _, ok := anthropicauth.LoadAccount("work"); ok {
		t.Fatal("rm left the login")
	}
	if got := stored(); got != (config.SubscriptionAccount{}) {
		t.Fatalf("rm left settings: %+v", got)
	}
}

// --provider given before the subcommand applies to it, rather than the
// subcommand's own default.
func TestSubscriptionCommandProviderBeforeSubcommand(t *testing.T) {
	ycc, _ := subscriptionDaemon(t)
	if err := openaiauth.Save(&openaiauth.Credentials{AccessToken: "chatgpt", RefreshToken: "chatgpt"}); err != nil {
		t.Fatal(err)
	}
	out, err := ycc("subscription", "--provider", "openai", "rm", "default")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "removed openai account default") {
		t.Fatalf("rm output: %q", out)
	}
	if _, ok := openaiauth.Load(); ok {
		t.Fatal("the ChatGPT login survived")
	}
	if _, ok := anthropicauth.Load(); !ok {
		t.Fatal("the default Claude login was removed instead")
	}

	list, err := ycc("sub", "--provider", "anthropic", "list")
	if err != nil || !strings.Contains(list, "work") {
		t.Fatalf("list with a leading --provider: %v\n%s", err, list)
	}
	if _, err := ycc("subscription", "--provider", "badprovider", "list"); err == nil || !strings.Contains(err.Error(), "badprovider") {
		t.Fatalf("bad provider accepted: %v", err)
	}
	if _, err := ycc("subscription", "disable", "work", "--provider", "badprovider"); err == nil {
		t.Fatal("bad provider accepted on a subcommand")
	}
}
