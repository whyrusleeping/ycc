package daemon

import (
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
)

// The usage poller only runs when routing needs telemetry: a choice between
// accounts or a configured bound. A single unbounded login polls nothing.
func TestSubscriptionPollTargets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	login := func(id string) {
		t.Helper()
		if err := anthropicauth.SaveAccount(id, &anthropicauth.Credentials{
			AccessToken: "sk-ant-oat01-" + id, RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: anthropicauth.FlowVersion,
		}); err != nil {
			t.Fatal(err)
		}
	}
	login("default")
	if got := subscriptionPollTargets(config.NewRegistry(&config.Config{})); len(got) != 0 {
		t.Fatalf("single unbounded login polls %+v", got)
	}
	bounded := config.NewRegistry(&config.Config{Subscriptions: map[string]map[string]config.SubscriptionAccount{
		"anthropic": {"default": {SoftLimit: 80}},
	}})
	if got := subscriptionPollTargets(bounded); len(got) != 1 || got[0].AccountID != "default" {
		t.Fatalf("bounded login targets = %+v", got)
	}
	login("work")
	if got := subscriptionPollTargets(config.NewRegistry(&config.Config{})); len(got) != 2 {
		t.Fatalf("two logins targets = %+v", got)
	}
}
