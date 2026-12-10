package server

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/session"
	"github.com/whyrusleeping/ycc/internal/subusage"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

// subscriptionServer returns a server over two stored Anthropic logins,
// "default" and "work", whose config persists to the returned path.
func subscriptionServer(t *testing.T, models map[string]config.Model) (*Server, *config.Registry, string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, id := range []string{"default", "work"} {
		if err := anthropicauth.SaveAccount(id, &anthropicauth.Credentials{AccessToken: id + "-access", RefreshToken: id + "-refresh", ExpiresAt: math.MaxInt32, FlowVersion: anthropicauth.FlowVersion}); err != nil {
			t.Fatal(err)
		}
	}
	reg := config.NewRegistry(&config.Config{Models: models, Roles: config.Roles{Coordinator: "claude", Implementer: "claude"}})
	path := filepath.Join(t.TempDir(), "ycc.toml")
	reg.SetPath(path)
	return New(session.NewManager(reg, t.TempDir())), reg, path
}

func TestUpdateSubscriptionAccountMergesValidatesAndPersists(t *testing.T) {
	s, _, path := subscriptionServer(t, map[string]config.Model{"claude": {Backend: "anthropic", Model: "claude-a", Auth: "oauth"}})
	ctx := context.Background()
	update := func(req *v1.UpdateSubscriptionAccountRequest) (*v1.SubscriptionAccount, error) {
		res, err := s.UpdateSubscriptionAccount(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return res.Msg.Account, nil
	}

	got, err := update(&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", Label: proto.String("Work"), Priority: proto.Int32(10), SoftLimit: proto.Float64(80), HardLimit: proto.Float64(95)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Label != "Work" || got.Priority != 10 || got.SoftLimit != 80 || got.HardLimit != 95 || !got.HasCredentials || got.PoolStatus != "active" {
		t.Fatalf("updated = %+v", got)
	}
	// Omitted fields keep their values.
	got, err = update(&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", Disabled: proto.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Label != "Work" || got.Priority != 10 || got.SoftLimit != 80 || got.HardLimit != 95 || !got.Disabled || got.PoolStatus != "disabled" {
		t.Fatalf("disabled = %+v", got)
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if acct := saved.Subscriptions["anthropic"]["work"]; acct != (config.SubscriptionAccount{Label: "Work", Disabled: true, Priority: 10, SoftLimit: 80, HardLimit: 95}) {
		t.Fatalf("persisted = %+v", acct)
	}
	// Negative and zero priority updates persist cleanly.
	if got, err = update(&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", Priority: proto.Int32(-2)}); err != nil || got.Priority != -2 {
		t.Fatalf("negative priority = %+v, %v", got, err)
	}
	if got, err = update(&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", Priority: proto.Int32(0)}); err != nil || got.Priority != 0 {
		t.Fatalf("reset priority = %+v, %v", got, err)
	}

	for name, tc := range map[string]struct {
		req  *v1.UpdateSubscriptionAccountRequest
		code connect.Code
	}{
		"soft above hard":  {&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", SoftLimit: proto.Float64(96)}, connect.CodeInvalidArgument},
		"over 100":         {&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", HardLimit: proto.Float64(101)}, connect.CodeInvalidArgument},
		"negative":         {&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", SoftLimit: proto.Float64(-1)}, connect.CodeInvalidArgument},
		"NaN":              {&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", HardLimit: proto.Float64(math.NaN())}, connect.CodeInvalidArgument},
		"unknown provider": {&v1.UpdateSubscriptionAccountRequest{Provider: "acme", Id: "work"}, connect.CodeInvalidArgument},
		"bad id":           {&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "../x"}, connect.CodeInvalidArgument},
		"unknown account":  {&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "nope"}, connect.CodeNotFound},
	} {
		if _, err := update(tc.req); connect.CodeOf(err) != tc.code {
			t.Errorf("%s: %v, want %v", name, err, tc.code)
		}
	}
	// Clearing the hard limit makes room for a higher soft limit.
	if got, err = update(&v1.UpdateSubscriptionAccountRequest{Provider: "anthropic", Id: "work", SoftLimit: proto.Float64(96), HardLimit: proto.Float64(0)}); err != nil || got.SoftLimit != 96 || got.HardLimit != 0 {
		t.Fatalf("clear hard: %+v, %v", got, err)
	}
}

func TestRemoveSubscriptionAccountDeletesLoginAndSettings(t *testing.T) {
	s, reg, path := subscriptionServer(t, map[string]config.Model{"claude": {Backend: "anthropic", Model: "claude-a", Auth: "oauth"}})
	ctx := context.Background()
	if err := reg.UpsertSubscriptionAccount("anthropic", "work", config.SubscriptionAccount{Label: "Work"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertSubscriptionAccount("anthropic", "spare", config.SubscriptionAccount{SoftLimit: 50}); err != nil {
		t.Fatal(err)
	}
	remove := func(id string) error {
		_, err := s.RemoveSubscriptionAccount(ctx, connect.NewRequest(&v1.RemoveSubscriptionAccountRequest{Provider: "anthropic", Id: id}))
		return err
	}
	if err := remove("work"); err != nil {
		t.Fatal(err)
	}
	if _, ok := anthropicauth.LoadAccount("work"); ok {
		t.Fatal("login survived removal")
	}
	if _, ok := anthropicauth.Load(); !ok {
		t.Fatal("removing a named account removed the default login")
	}
	// A configured account without a login is removable too.
	if err := remove("spare"); err != nil {
		t.Fatal(err)
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Subscriptions["anthropic"]) != 0 {
		t.Fatalf("settings survived removal: %+v", saved.Subscriptions)
	}
	if err := remove("work"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("second removal: %v", err)
	}
	res, err := s.ListSubscriptionAccounts(ctx, connect.NewRequest(&v1.ListSubscriptionAccountsRequest{Provider: "anthropic"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Msg.Accounts) != 1 || res.Msg.Accounts[0].Id != "default" {
		t.Fatalf("accounts = %+v", res.Msg.Accounts)
	}
}

type perAccountUsage struct{}

func (perAccountUsage) Fetch(ctx context.Context, provider string) (subusage.Account, error) {
	return perAccountUsage{}.FetchAccount(ctx, provider, "default")
}

func (perAccountUsage) FetchAccount(_ context.Context, _, id string) (subusage.Account, error) {
	used := map[string]float64{"default": 10, "work": 60}[id]
	return subusage.Account{Windows: []subusage.Window{{ID: "seven_day", UsedPercent: used, WindowSeconds: 7 * 86400}}}, nil
}

func TestGetSubscriptionUsageReportsEveryAccount(t *testing.T) {
	s, reg, _ := subscriptionServer(t, map[string]config.Model{
		"claude":      {Backend: "anthropic", Model: "claude-a", Auth: "oauth"},
		"claude-work": {Backend: "anthropic", Model: "claude-a", Auth: "oauth", Subscription: "work"},
	})
	if err := reg.UpsertSubscriptionAccount("anthropic", "work", config.SubscriptionAccount{Label: "Work", Priority: 5, SoftLimit: 50, HardLimit: 90}); err != nil {
		t.Fatal(err)
	}
	s.subUsage = subusage.NewService(perAccountUsage{})
	reg.SetSubscriptionPool(reg.NewSubscriptionPool(s.subUsage), s.subUsage)

	res, err := s.GetSubscriptionUsage(context.Background(), connect.NewRequest(&v1.GetSubscriptionUsageRequest{Refresh: true}))
	if err != nil {
		t.Fatal(err)
	}
	accts := res.Msg.Accounts
	if len(accts) != 2 || accts[0].AccountId != "default" || accts[1].AccountId != "work" {
		t.Fatalf("accounts = %+v", accts)
	}
	def, work := accts[0], accts[1]
	if !slices.Equal(def.Models, []string{"claude"}) || !slices.Equal(work.Models, []string{"claude", "claude-work"}) {
		t.Fatalf("models: default %v, work %v", def.Models, work.Models)
	}
	if def.PoolStatus != "active" || def.Windows[0].UsedPercent != 10 {
		t.Fatalf("default = %+v", def)
	}
	if work.Label != "Work" || work.Priority != 5 || work.SoftLimit != 50 || work.HardLimit != 90 || work.PoolStatus != "soft_limit" || work.Windows[0].UsedPercent != 60 {
		t.Fatalf("work = %+v", work)
	}
}

// failingAfter reports perAccountUsage until fail is set, then fails.
type failingAfter struct{ fail *atomic.Bool }

func (f failingAfter) Fetch(ctx context.Context, provider string) (subusage.Account, error) {
	return f.FetchAccount(ctx, provider, "default")
}

func (f failingAfter) FetchAccount(ctx context.Context, provider, id string) (subusage.Account, error) {
	if f.fail.Load() {
		return subusage.Account{}, errors.New("usage endpoint down")
	}
	return perAccountUsage{}.FetchAccount(ctx, provider, id)
}

// A removed account's usage does not resurface on a later login under the same
// id, which may be to another Claude account.
func TestRemovedAccountUsageDoesNotResurface(t *testing.T) {
	s, reg, _ := subscriptionServer(t, map[string]config.Model{"claude": {Backend: "anthropic", Model: "claude-a", Auth: "oauth"}})
	var fail atomic.Bool
	s.subUsage = subusage.NewService(failingAfter{fail: &fail})
	reg.SetSubscriptionPool(reg.NewSubscriptionPool(s.subUsage), s.subUsage)
	ctx := context.Background()
	workUsage := func() *v1.SubscriptionUsageAccount {
		t.Helper()
		res, err := s.GetSubscriptionUsage(ctx, connect.NewRequest(&v1.GetSubscriptionUsageRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range res.Msg.Accounts {
			if a.AccountId == "work" {
				return a
			}
		}
		return nil
	}
	if w := workUsage(); w == nil || len(w.Windows) != 1 || w.Windows[0].UsedPercent != 60 {
		t.Fatalf("work before removal = %+v", w)
	}
	if _, err := s.RemoveSubscriptionAccount(ctx, connect.NewRequest(&v1.RemoveSubscriptionAccountRequest{Provider: "anthropic", Id: "work"})); err != nil {
		t.Fatal(err)
	}
	if w := workUsage(); w != nil {
		t.Fatalf("removed account still reported: %+v", w)
	}
	// A new login under the same id, while the usage endpoint is down.
	fail.Store(true)
	if err := anthropicauth.SaveAccount("work", &anthropicauth.Credentials{AccessToken: "new", RefreshToken: "new", ExpiresAt: math.MaxInt32, FlowVersion: anthropicauth.FlowVersion}); err != nil {
		t.Fatal(err)
	}
	if w := workUsage(); w == nil || len(w.Windows) != 0 || w.State != "unavailable" {
		t.Fatalf("new login shows the removed account's usage: %+v", w)
	}
}
