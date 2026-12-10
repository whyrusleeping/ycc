package config

import (
	"fmt"
	"math"
	"sort"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/googleauth"
	"github.com/whyrusleeping/ycc/internal/openaiauth"
)

// SubscriptionAccountConfig is one subscription account as configured in
// ycc.toml merged with what the secrets store holds for it. Label is the raw
// configured label; callers display ID when it is empty.
type SubscriptionAccountConfig struct {
	Provider  string
	ID        string
	Label     string
	Disabled  bool
	Priority  int
	SoftLimit float64
	HardLimit float64
	HasCreds  bool
	Email     string
	OrgName   string
}

func validSubscriptionProvider(provider string) bool {
	return provider == "anthropic" || provider == "openai" || provider == "gemini"
}

func validSubscriptionLimit(v Percent) bool { return v == 0 || v > 0 && v <= 100 }

func validateSubscriptionAccount(provider, id string, acct SubscriptionAccount) error {
	if !validSubscriptionProvider(provider) {
		return fmt.Errorf("subscriptions: unsupported provider %q (want anthropic, openai, or gemini)", provider)
	}
	if id == "" {
		return fmt.Errorf("subscriptions.%s: account id is required", provider)
	}
	if err := anthropicauth.ValidateAccountID(id); err != nil {
		return fmt.Errorf("subscriptions.%s: %w", provider, err)
	}
	if acct.Priority < math.MinInt32 || acct.Priority > math.MaxInt32 {
		return fmt.Errorf("subscriptions.%s.%s: priority (%d) must fit in a 32-bit signed integer", provider, id, acct.Priority)
	}
	if !validSubscriptionLimit(acct.SoftLimit) || !validSubscriptionLimit(acct.HardLimit) {
		return fmt.Errorf("subscriptions.%s.%s: soft_limit and hard_limit must be 0 (unset) or a percentage in (0, 100]", provider, id)
	}
	if acct.SoftLimit > 0 && acct.HardLimit > 0 && acct.SoftLimit > acct.HardLimit {
		return fmt.Errorf("subscriptions.%s.%s: soft_limit (%g) must not exceed hard_limit (%g)", provider, id, acct.SoftLimit, acct.HardLimit)
	}
	return nil
}

// SubscriptionAccounts lists provider's accounts: every configured entry plus
// every account with stored credentials, "default" first and the rest by id.
// Only Anthropic supports named credential records; the other providers have
// at most a "default" login.
func (r *Registry) SubscriptionAccounts(provider string) []SubscriptionAccountConfig {
	r.mu.RLock()
	configured := make(map[string]SubscriptionAccount, len(r.cfg.Subscriptions[provider]))
	for id, acct := range r.cfg.Subscriptions[provider] {
		configured[id] = acct
	}
	r.mu.RUnlock()

	byID := map[string]*SubscriptionAccountConfig{}
	entry := func(id string) *SubscriptionAccountConfig {
		if e := byID[id]; e != nil {
			return e
		}
		e := &SubscriptionAccountConfig{Provider: provider, ID: id}
		byID[id] = e
		return e
	}
	for id, acct := range configured {
		e := entry(id)
		e.Label, e.Disabled, e.Priority, e.SoftLimit, e.HardLimit = acct.Label, acct.Disabled, acct.Priority, float64(acct.SoftLimit), float64(acct.HardLimit)
	}
	switch provider {
	case "anthropic":
		for _, id := range anthropicauth.ListAccounts() {
			if creds, ok := anthropicauth.LoadAccount(id); ok {
				e := entry(id)
				e.HasCreds, e.Email, e.OrgName = true, creds.Email, creds.OrgName
			}
		}
	case "openai":
		if _, ok := openaiauth.Load(); ok {
			entry(anthropicauth.DefaultAccountID).HasCreds = true
		}
	case "gemini":
		if creds, ok := googleauth.Load(); ok {
			e := entry(anthropicauth.DefaultAccountID)
			e.HasCreds, e.Email = true, creds.Email
		}
	}
	out := make([]SubscriptionAccountConfig, 0, len(byID))
	for _, e := range byID {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].ID == anthropicauth.DefaultAccountID) != (out[j].ID == anthropicauth.DefaultAccountID) {
			return out[i].ID == anthropicauth.DefaultAccountID
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// GetSubscriptionAccount returns one merged account record.
func (r *Registry) GetSubscriptionAccount(provider, id string) (SubscriptionAccountConfig, bool) {
	for _, acct := range r.SubscriptionAccounts(provider) {
		if acct.ID == id {
			return acct, true
		}
	}
	return SubscriptionAccountConfig{}, false
}

// UpsertSubscriptionAccount stores an account's settings and persists them. A
// failed persist reverts the in-memory change.
func (r *Registry) UpsertSubscriptionAccount(provider, id string, acct SubscriptionAccount) error {
	if err := validateSubscriptionAccount(provider, id, acct); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	accounts, hadProvider := r.cfg.Subscriptions[provider]
	prev, hadAccount := accounts[id]
	if r.cfg.Subscriptions == nil {
		r.cfg.Subscriptions = map[string]map[string]SubscriptionAccount{}
	}
	if accounts == nil {
		accounts = map[string]SubscriptionAccount{}
		r.cfg.Subscriptions[provider] = accounts
	}
	accounts[id] = acct
	if err := r.persistLocked(); err != nil {
		switch {
		case hadAccount:
			accounts[id] = prev
		case hadProvider:
			delete(accounts, id)
		default:
			delete(r.cfg.Subscriptions, provider)
		}
		return err
	}
	return nil
}

// RemoveSubscriptionAccount deletes an account's settings and persists the
// change; removing an unconfigured account is a no-op. Stored credentials are
// not touched: callers that forget an account also remove its secrets record.
func (r *Registry) RemoveSubscriptionAccount(provider, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	accounts := r.cfg.Subscriptions[provider]
	prev, ok := accounts[id]
	if !ok {
		return nil
	}
	delete(accounts, id)
	if len(accounts) == 0 {
		delete(r.cfg.Subscriptions, provider)
	}
	if err := r.persistLocked(); err != nil {
		accounts[id] = prev
		r.cfg.Subscriptions[provider] = accounts
		return err
	}
	return nil
}
