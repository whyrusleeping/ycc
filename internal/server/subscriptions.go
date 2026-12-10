package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"

	"connectrpc.com/connect"
	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/googleauth"
	"github.com/whyrusleeping/ycc/internal/openaiauth"
	"github.com/whyrusleeping/ycc/internal/secrets"
	"github.com/whyrusleeping/ycc/internal/subpool"
	"github.com/whyrusleeping/ycc/internal/subusage"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

var subscriptionProviders = []string{"anthropic", "openai", "gemini"}

func validateSubscriptionTarget(provider, id string) error {
	if provider != "anthropic" && provider != "openai" && provider != "gemini" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported subscription provider %q (want anthropic, openai, or gemini)", provider))
	}
	if id == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("account id is required"))
	}
	if err := anthropicauth.ValidateAccountID(id); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return nil
}

func (s *Server) subscriptionAccountProto(a config.SubscriptionAccountConfig) *v1.SubscriptionAccount {
	st := s.mgr.SubscriptionAccountStatus(a.Provider, a.ID)
	out := &v1.SubscriptionAccount{
		Provider: a.Provider, Id: a.ID, Label: a.Label, Email: a.Email, OrgName: a.OrgName,
		HasCredentials: a.HasCreds, Disabled: a.Disabled, Priority: int32(a.Priority), SoftLimit: a.SoftLimit, HardLimit: a.HardLimit,
		PoolStatus: st.State, StatusMessage: statusMessage(st.Message), ActiveLeases: int32(st.ActiveLeases),
	}
	if !st.CooldownUntil.IsZero() {
		out.CooldownUntilUnix = st.CooldownUntil.Unix()
	}
	return out
}

// maxStatusMessage bounds an account's status note on the wire.
const maxStatusMessage = 200

// statusMessage returns a routing note as one bounded line.
func statusMessage(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > maxStatusMessage {
		msg = string(r[:maxStatusMessage-1]) + "…"
	}
	return msg
}

// ListSubscriptionAccounts lists configured and logged-in subscription
// accounts with their live routing state.
func (s *Server) ListSubscriptionAccounts(_ context.Context, req *connect.Request[v1.ListSubscriptionAccountsRequest]) (*connect.Response[v1.ListSubscriptionAccountsResponse], error) {
	providers := subscriptionProviders
	if p := req.Msg.Provider; p != "" {
		if err := validateSubscriptionTarget(p, anthropicauth.DefaultAccountID); err != nil {
			return nil, err
		}
		providers = []string{p}
	}
	out := &v1.ListSubscriptionAccountsResponse{}
	for _, provider := range providers {
		for _, a := range s.mgr.SubscriptionAccounts(provider) {
			out.Accounts = append(out.Accounts, s.subscriptionAccountProto(a))
		}
	}
	return connect.NewResponse(out), nil
}

func validLimit(v float64) bool { return v == 0 || v > 0 && v <= 100 }

// UpdateSubscriptionAccount changes an existing account's label, enabled
// state or 7-day bounds and persists them to ycc.toml.
func (s *Server) UpdateSubscriptionAccount(_ context.Context, req *connect.Request[v1.UpdateSubscriptionAccountRequest]) (*connect.Response[v1.UpdateSubscriptionAccountResponse], error) {
	msg := req.Msg
	if err := validateSubscriptionTarget(msg.Provider, msg.Id); err != nil {
		return nil, err
	}
	cur, ok := s.mgr.GetSubscriptionAccount(msg.Provider, msg.Id)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no %s subscription account %q", msg.Provider, msg.Id))
	}
	next := config.SubscriptionAccount{
		Label: cur.Label, Disabled: cur.Disabled, Priority: cur.Priority,
		SoftLimit: config.Percent(cur.SoftLimit), HardLimit: config.Percent(cur.HardLimit),
	}
	if msg.Label != nil {
		next.Label = strings.TrimSpace(*msg.Label)
		if len(next.Label) > maxAccountLabel {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("account label is longer than %d bytes", maxAccountLabel))
		}
	}
	if msg.Disabled != nil {
		next.Disabled = *msg.Disabled
	}
	if msg.Priority != nil {
		next.Priority = int(*msg.Priority)
	}
	if msg.SoftLimit != nil {
		next.SoftLimit = config.Percent(*msg.SoftLimit)
	}
	if msg.HardLimit != nil {
		next.HardLimit = config.Percent(*msg.HardLimit)
	}
	soft, hard := float64(next.SoftLimit), float64(next.HardLimit)
	if math.IsNaN(soft) || math.IsNaN(hard) || !validLimit(soft) || !validLimit(hard) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("soft and hard limits must be 0 (unset) or a percentage up to 100"))
	}
	if soft > 0 && hard > 0 && soft > hard {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("soft limit (%g%%) must not exceed hard limit (%g%%)", soft, hard))
	}
	if err := s.mgr.UpsertSubscriptionAccount(msg.Provider, msg.Id, next); err != nil {
		log.Printf("subscriptions: update %s/%s: %v", msg.Provider, msg.Id, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not save the account settings to ycc.toml; check the daemon log"))
	}
	if cur.Disabled && !next.Disabled {
		s.mgr.ClearSubscriptionAccountState(msg.Provider, msg.Id)
		s.subUsage.Invalidate(msg.Provider, msg.Id)
	}
	updated, ok := s.mgr.GetSubscriptionAccount(msg.Provider, msg.Id)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no %s subscription account %q", msg.Provider, msg.Id))
	}
	return connect.NewResponse(&v1.UpdateSubscriptionAccountResponse{Account: s.subscriptionAccountProto(updated)}), nil
}

// removeSubscriptionCredentials deletes an account's stored login. Only
// Anthropic stores named accounts; the other providers have one login, the
// "default" account.
func removeSubscriptionCredentials(provider, id string) error {
	switch provider {
	case "anthropic":
		return anthropicauth.RemoveAccount(id)
	case "openai":
		if id == anthropicauth.DefaultAccountID {
			return secrets.Remove(openaiauth.SecretsKey)
		}
	case "gemini":
		if id == anthropicauth.DefaultAccountID {
			return secrets.Remove(googleauth.SecretsKey)
		}
	}
	return nil
}

// RemoveSubscriptionAccount forgets an account: its stored login and its
// ycc.toml entry. Sessions assigned to it move to another account on their
// next turn.
func (s *Server) RemoveSubscriptionAccount(_ context.Context, req *connect.Request[v1.RemoveSubscriptionAccountRequest]) (*connect.Response[v1.RemoveSubscriptionAccountResponse], error) {
	provider, id := req.Msg.Provider, req.Msg.Id
	if err := validateSubscriptionTarget(provider, id); err != nil {
		return nil, err
	}
	cur, ok := s.mgr.GetSubscriptionAccount(provider, id)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no %s subscription account %q", provider, id))
	}
	if cur.HasCreds {
		if err := removeSubscriptionCredentials(provider, id); err != nil {
			log.Printf("subscriptions: remove %s/%s credentials: %v", provider, id, err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("could not remove the stored login from the daemon's secrets store; check the daemon log"))
		}
	}
	if err := s.mgr.RemoveSubscriptionAccount(provider, id); err != nil {
		log.Printf("subscriptions: remove %s/%s settings: %v", provider, id, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("removed the stored login, but could not update ycc.toml; check the daemon log"))
	}
	s.forgetSubscriptionAccount(provider, id)
	return connect.NewResponse(&v1.RemoveSubscriptionAccountResponse{}), nil
}

// forgetSubscriptionAccount returns an account whose login was removed or
// replaced to rotation and drops its cached usage, here and in the shared
// usage service when the server has its own.
func (s *Server) forgetSubscriptionAccount(provider, id string) {
	s.mgr.ForgetSubscriptionAccountState(provider, id)
	s.subUsage.Forget(provider, id)
}

// subscriptionUsageTargets lists one usage target per account of every
// provider that has subscription models. A model pinned to an account is
// listed on that account only; the others on every account of the provider.
// A provider with no accounts yet reports its default account, so the
// missing login shows.
func (s *Server) subscriptionUsageTargets() ([]subusage.Target, []config.SubscriptionAccountConfig) {
	models := s.mgr.OAuthModels()
	providers := make([]string, 0, len(models))
	for p := range models {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	var targets []subusage.Target
	var accounts []config.SubscriptionAccountConfig
	for _, provider := range providers {
		pins := map[string]string{}
		for _, name := range models[provider] {
			if m, ok := s.mgr.GetModel(name); ok {
				pins[name] = m.Subscription
			}
		}
		accts := s.mgr.SubscriptionAccounts(provider)
		if len(accts) == 0 {
			accts = []config.SubscriptionAccountConfig{{Provider: provider, ID: anthropicauth.DefaultAccountID}}
		}
		for _, a := range accts {
			var names []string
			for _, name := range models[provider] {
				if pin := pins[name]; pin == "" || pin == a.ID {
					names = append(names, name)
				}
			}
			targets = append(targets, subusage.Target{Provider: provider, AccountID: a.ID, Label: a.Label, Email: a.Email, Models: names})
			accounts = append(accounts, a)
		}
	}
	return targets, accounts
}

// subscriptionUsageAccount converts a usage report, adding the account's
// bounds and routing state.
func (s *Server) subscriptionUsageAccount(account subusage.Account, cfg config.SubscriptionAccountConfig) *v1.SubscriptionUsageAccount {
	pa := &v1.SubscriptionUsageAccount{
		Provider: account.Provider, Plan: account.Plan, Models: account.Models,
		State: account.State, Message: account.Message,
		AccountId: account.AccountID, Label: cfg.Label, Email: account.Email,
		Priority: int32(cfg.Priority), SoftLimit: cfg.SoftLimit, HardLimit: cfg.HardLimit,
	}
	if !account.FetchedAt.IsZero() {
		pa.FetchedAtUnix = account.FetchedAt.Unix()
	}
	if pa.Email == "" {
		pa.Email = cfg.Email
	}
	st := s.mgr.SubscriptionAccountStatus(cfg.Provider, cfg.ID)
	if st.State == subpool.StateRemoved {
		st.State = subpool.StateNoCredentials
	}
	pa.PoolStatus, pa.ActiveLeases = st.State, int32(st.ActiveLeases)
	if !st.CooldownUntil.IsZero() {
		pa.CooldownUntilUnix = st.CooldownUntil.Unix()
	}
	for _, window := range account.Windows {
		pw := &v1.SubscriptionUsageWindow{
			Id: window.ID, Label: window.Label, UsedPercent: window.UsedPercent,
			WindowSeconds: window.WindowSeconds,
		}
		if !window.ResetsAt.IsZero() {
			pw.ResetsAtUnix = window.ResetsAt.Unix()
		}
		pa.Windows = append(pa.Windows, pw)
	}
	return pa
}
