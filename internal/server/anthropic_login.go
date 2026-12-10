package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

const anthropicLoginLifetime = 10 * time.Minute

// One pending login at a time is enough for the daemon's Anthropic accounts;
// each attempt names the account it will save. Attempts are memory-only,
// bounded, and consumed before any exchange. A new begin supersedes a pending
// attempt, but cannot race an exchange/store in flight. All callers share the
// daemon bearer-token trust boundary.
type anthropicLoginState struct {
	mu         sync.Mutex
	pending    *anthropicLoginAttempt
	exchanging bool
}

type anthropicLoginAttempt struct {
	id        string
	pkce      anthropicauth.PKCE
	expires   time.Time
	accountID string
	label     string
}

func (s *Server) BeginAnthropicLogin(ctx context.Context, req *connect.Request[v1.BeginAnthropicLoginRequest]) (*connect.Response[v1.BeginAnthropicLoginResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	label := strings.TrimSpace(req.Msg.Label)
	if len(label) > maxAccountLabel {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("account label is longer than %d bytes", maxAccountLabel))
	}
	accountID := req.Msg.AccountId
	if accountID != "" {
		if err := anthropicauth.ValidateAccountID(accountID); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	state := &s.anthropicLogin
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.exchanging {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("Anthropic login is being completed; wait for it to finish"))
	}
	if accountID == "" {
		accountID = anthropicauth.DefaultAccountID
		if req.Msg.AddAccount {
			// Derived under the lock, with no completion in flight, so the
			// account a completing login is saving counts as taken.
			accountID = uniqueAccountID(label, s.anthropicAccountIDs())
		}
	}
	pkce, err := anthropicauth.NewPKCE()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not create Anthropic login; try again"))
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not create Anthropic login; try again"))
	}
	attempt := &anthropicLoginAttempt{
		id: base64.RawURLEncoding.EncodeToString(raw[:]), pkce: pkce,
		expires:   time.Now().Add(anthropicLoginLifetime),
		accountID: accountID, label: label,
	}
	state.pending = attempt
	res := connect.NewResponse(&v1.BeginAnthropicLoginResponse{
		AttemptId: attempt.id, AuthorizationUrl: anthropicauth.AuthorizeURL(pkce),
		ExpiresAtUnix: attempt.expires.Unix(),
	})
	res.Header().Set("Cache-Control", "no-store")
	return res, nil
}

func (s *Server) CompleteAnthropicLogin(ctx context.Context, req *connect.Request[v1.CompleteAnthropicLoginRequest]) (*connect.Response[v1.CompleteAnthropicLoginResponse], error) {
	state := &s.anthropicLogin
	state.mu.Lock()
	attempt := state.pending
	if attempt == nil || !time.Now().Before(attempt.expires) || attempt.id != req.Msg.AttemptId {
		if attempt != nil && !time.Now().Before(attempt.expires) {
			state.pending = nil
		}
		state.mu.Unlock()
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("Anthropic login expired, was replaced, or was already used; start a new login"))
	}
	// Even an invalid code consumes the matching attempt. Never replay a code
	// after a timeout or ambiguous response from the provider.
	state.pending = nil
	state.exchanging = true
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		state.exchanging = false
		state.mu.Unlock()
	}()

	pasted := strings.TrimSpace(req.Msg.Code)
	code, echoedState, hasState := strings.Cut(pasted, "#")
	if len(pasted) > 8192 || code == "" || !hasState || strings.ContainsAny(code, " \t\r\n") ||
		subtle.ConstantTimeCompare([]byte(echoedState), []byte(attempt.pkce.Verifier)) != 1 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("paste the full code#state from this login's Anthropic page; start a new login to try again"))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	creds, err := anthropicauth.Exchange(ctx, pasted, attempt.pkce)
	// Provider responses can echo codes/tokens. Never wrap or log the raw error.
	if err != nil || creds == nil || creds.RefreshToken == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("Anthropic login exchange failed or timed out; start a new login and use its new code"))
	}
	if ctx.Err() != nil {
		return nil, connect.NewError(connect.CodeDeadlineExceeded, errors.New("Anthropic login timed out; start a new login"))
	}
	if err := anthropicauth.SaveAccount(attempt.accountID, creds); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not save Anthropic credentials on the daemon; check its secrets-store permissions and disk space, then start a new login"))
	}
	resp := &v1.CompleteAnthropicLoginResponse{
		AccountId: attempt.accountID, Label: attempt.label, Email: creds.Email,
		Warning: duplicateAnthropicLogin(attempt.accountID, creds),
	}
	// No session or work-loop state is changed here, and model configuration only
	// when nothing was set up yet: then the built-in fallback model becomes this
	// subscription, so connecting from a client leaves a working daemon.
	if s.mgr == nil {
		return connect.NewResponse(resp), nil
	}
	// Adopt first: recording account settings counts as configuration chosen
	// through this daemon, which adoption then leaves alone.
	if adopted, err := s.mgr.AdoptAnthropicLogin(); err != nil {
		log.Printf("anthropic login: saved, but could not configure the fallback model: %v", err)
	} else if adopted {
		log.Printf("anthropic login: model %q now uses the Claude subscription", config.FallbackModelName)
	}
	prev, _ := s.mgr.GetSubscriptionAccount("anthropic", attempt.accountID)
	if resp.Label == "" {
		resp.Label = prev.Label
	}
	if attempt.label != "" || attempt.accountID != anthropicauth.DefaultAccountID {
		// A reconnect keeps the account's priority, bounds, and enabled state.
		err := s.mgr.UpsertSubscriptionAccount("anthropic", attempt.accountID, config.SubscriptionAccount{
			Label: resp.Label, Disabled: prev.Disabled, Priority: prev.Priority,
			SoftLimit: config.Percent(prev.SoftLimit), HardLimit: config.Percent(prev.HardLimit),
		})
		if err != nil {
			log.Printf("anthropic login: saved account %q, but could not record its settings: %v", attempt.accountID, err)
		}
	}
	// The new login may be to another Claude account than the one it replaces.
	s.forgetSubscriptionAccount("anthropic", attempt.accountID)
	return connect.NewResponse(resp), nil
}

// maxAccountLabel bounds a subscription account's display label.
const maxAccountLabel = 200

// anthropicAccountIDs lists the Anthropic account ids already in use,
// configured or logged in.
func (s *Server) anthropicAccountIDs() map[string]bool {
	ids := map[string]bool{}
	for _, id := range anthropicauth.ListAccounts() {
		ids[id] = true
	}
	if s.mgr != nil {
		for _, a := range s.mgr.SubscriptionAccounts("anthropic") {
			ids[a.ID] = true
		}
	}
	return ids
}

// uniqueAccountID derives an unused account slug from a display label:
// "Work Max" becomes "work-max", then "work-max-2" when that is taken.
func uniqueAccountID(label string, taken map[string]bool) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(label) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
		default:
			dash = true
		}
	}
	base := b.String()
	// Leave room for a "-NN" suffix within the 32-character limit.
	if len(base) > 28 {
		base = strings.TrimRight(base[:28], "-")
	}
	if base == "" {
		base = "acct"
	}
	if !taken[base] {
		return base
	}
	for n := 2; ; n++ {
		if id := fmt.Sprintf("%s-%d", base, n); !taken[id] {
			return id
		}
	}
}

// duplicateAnthropicLogin warns when another saved account holds a login to
// the same Claude account, which would only split one allowance in two.
func duplicateAnthropicLogin(accountID string, creds *anthropicauth.Credentials) string {
	if other := anthropicauth.DuplicateOf(accountID, creds); other != "" {
		return fmt.Sprintf("this appears to be the same Claude account already connected as %q; both share one usage allowance", other)
	}
	return ""
}

func (s *Server) CancelAnthropicLogin(_ context.Context, req *connect.Request[v1.CancelAnthropicLoginRequest]) (*connect.Response[v1.CancelAnthropicLoginResponse], error) {
	state := &s.anthropicLogin
	state.mu.Lock()
	defer state.mu.Unlock()
	// A stale screen must not cancel another client's newer attempt. Exchanges
	// already submitted are single-use and may complete; cancellation only drops
	// a pending browser flow, never removes stored credentials.
	if state.pending != nil && state.pending.id == req.Msg.AttemptId {
		state.pending = nil
	}
	return connect.NewResponse(&v1.CancelAnthropicLoginResponse{}), nil
}
