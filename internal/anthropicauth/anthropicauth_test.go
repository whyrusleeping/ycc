package anthropicauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"

	"github.com/whyrusleeping/ycc/internal/secrets"
	"strings"
	"testing"
	"time"
)

// isolate points the secrets store at a temp dir so tests never touch the real
// ~/.config/ycc/secrets.json.
func isolate(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
}

func TestLoginSaveSubprocess(t *testing.T) {
	if os.Getenv("YCC_TEST_LOGIN_SAVE") != "1" {
		return
	}
	if err := Save(&Credentials{AccessToken: "new-login", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: FlowVersion}); err != nil {
		t.Fatal(err)
	}
}

func TestLoginSaveSupersedesInFlightRefresh(t *testing.T) {
	for _, subprocess := range []bool{false, true} {
		for _, rejected := range []bool{false, true} {
			t.Run(fmt.Sprintf("subprocess=%v/rejected=%v", subprocess, rejected), func(t *testing.T) {
				isolate(t)
				if err := Save(&Credentials{AccessToken: "old", RefreshToken: "old-refresh", FlowVersion: FlowVersion}); err != nil {
					t.Fatal(err)
				}
				entered, release := make(chan struct{}), make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(entered)
					<-release
					if rejected {
						http.Error(w, "old refresh rejected", 400)
						return
					}
					w.Write([]byte(`{"access_token":"refreshed-old","refresh_token":"rotated-old","expires_in":3600}`))
				}))
				defer srv.Close()
				old := TokenEndpoint
				TokenEndpoint = srv.URL
				defer func() { TokenEndpoint = old }()
				refreshed := make(chan error, 1)
				go func() {
					token, err := AccessToken(context.Background())
					if err == nil && token != "new-login" {
						err = fmt.Errorf("returned discarded refresh token")
					}
					refreshed <- err
				}()
				<-entered
				saved := make(chan error, 1)
				go func() {
					if subprocess {
						cmd := exec.Command(os.Args[0], "-test.run=^TestLoginSaveSubprocess$")
						cmd.Env = append(os.Environ(), "YCC_TEST_LOGIN_SAVE=1")
						saved <- cmd.Run()
					} else {
						saved <- Save(&Credentials{AccessToken: "new-login", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: FlowVersion})
					}
				}()
				select {
				case err := <-saved:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(5 * time.Second):
					t.Error("login save blocked behind network refresh")
				}
				close(release)
				if err := <-refreshed; err != nil {
					t.Fatal(err)
				}
				creds, ok := Load()
				if !ok || creds.AccessToken != "new-login" {
					t.Fatal("refresh overwrote new login")
				}
			})
		}
	}
}

func TestRefreshDoesNotRestoreRemovedLoginAndBoundsChurn(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprint(remove), func(t *testing.T) {
			isolate(t)
			if err := Save(&Credentials{AccessToken: "old", RefreshToken: "refresh", FlowVersion: FlowVersion}); err != nil {
				t.Fatal(err)
			}
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var err error
				if remove {
					err = secrets.Remove(SecretsKey)
				} else {
					err = Save(&Credentials{AccessToken: fmt.Sprint(calls), RefreshToken: "replacement", FlowVersion: FlowVersion})
				}
				if err != nil {
					t.Error(err)
				}
				w.Write([]byte(`{"access_token":"discard-me","refresh_token":"old","expires_in":3600}`))
			}))
			defer srv.Close()
			old := TokenEndpoint
			TokenEndpoint = srv.URL
			defer func() { TokenEndpoint = old }()
			if _, err := AccessToken(context.Background()); err == nil {
				t.Fatal("expected safe failure")
			}
			if remove {
				if _, ok := Load(); ok {
					t.Fatal("restored removed login")
				}
			} else if calls != 3 {
				t.Fatalf("unbounded or premature retry: %d", calls)
			}
		})
	}
}

func TestPKCEAndAuthorizeURL(t *testing.T) {
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	if p.Verifier == "" || p.Challenge == "" {
		t.Fatal("empty PKCE pair")
	}
	sum := sha256.Sum256([]byte(p.Verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); p.Challenge != want {
		t.Fatalf("challenge is not S256(verifier): got %q want %q", p.Challenge, want)
	}
	u, err := url.Parse(AuthorizeURL(p))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"client_id":             ClientID,
		"response_type":         "code",
		"code_challenge":        p.Challenge,
		"code_challenge_method": "S256",
		"state":                 p.Verifier,
		"scope":                 scopes,
		"redirect_uri":          redirectURI,
	} {
		if got := q.Get(k); got != want {
			t.Errorf("authorize URL %s = %q, want %q", k, got, want)
		}
	}
}

func TestExchangeAndRefresh(t *testing.T) {
	isolate(t)
	var gotBodies []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("bad body: %v", err)
		}
		gotBodies = append(gotBodies, body)
		switch body["grant_type"] {
		case "authorization_code":
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "sk-ant-oat01-access-1", "refresh_token": "rt-1", "expires_in": 3600,
			})
		case "refresh_token":
			// No rotated refresh token in the reply: caller must keep rt-1.
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "sk-ant-oat01-access-2", "expires_in": 3600,
			})
		default:
			http.Error(w, "bad grant", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	old := TokenEndpoint
	TokenEndpoint = srv.URL
	defer func() { TokenEndpoint = old }()

	p := PKCE{Verifier: "verif", Challenge: "chal"}
	creds, err := Exchange(context.Background(), "  the-code#the-state \n", p)
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "sk-ant-oat01-access-1" || creds.RefreshToken != "rt-1" || creds.FlowVersion != FlowVersion {
		t.Fatalf("unexpected creds: %+v", creds)
	}
	if creds.Expired(time.Now()) {
		t.Error("fresh creds reported expired")
	}
	ex := gotBodies[0]
	if ex["code"] != "the-code" || ex["state"] != "the-state" || ex["code_verifier"] != "verif" {
		t.Errorf("exchange body wrong: %v", ex)
	}

	fresh, err := Refresh(context.Background(), creds.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.AccessToken != "sk-ant-oat01-access-2" {
		t.Fatalf("unexpected refreshed access token %q", fresh.AccessToken)
	}
	if fresh.RefreshToken != "rt-1" {
		t.Fatalf("refresh token not carried over: %q", fresh.RefreshToken)
	}
	if fresh.FlowVersion != FlowVersion {
		t.Fatalf("refresh flow version = %d, want %d", fresh.FlowVersion, FlowVersion)
	}
}

func TestAccessTokenRefreshesAndPersists(t *testing.T) {
	isolate(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "sk-ant-oat01-new", "refresh_token": "rt-2", "expires_in": 3600,
		})
	}))
	defer srv.Close()
	old := TokenEndpoint
	TokenEndpoint = srv.URL
	defer func() { TokenEndpoint = old }()

	// Expired stored creds -> AccessToken must refresh and persist.
	if err := Save(&Credentials{AccessToken: "stale", RefreshToken: "rt-1", ExpiresAt: time.Now().Add(-time.Hour).Unix(), FlowVersion: FlowVersion}); err != nil {
		t.Fatal(err)
	}
	tok, err := AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok != "sk-ant-oat01-new" {
		t.Fatalf("got token %q", tok)
	}
	stored, ok := Load()
	if !ok || stored.AccessToken != "sk-ant-oat01-new" || stored.RefreshToken != "rt-2" {
		t.Fatalf("refreshed creds not persisted: %+v ok=%v", stored, ok)
	}

	// Valid creds -> returned as-is, no endpoint call needed.
	if err := Save(&Credentials{AccessToken: "live", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: FlowVersion}); err != nil {
		t.Fatal(err)
	}
	TokenEndpoint = "http://127.0.0.1:0" // would fail if contacted
	if tok, err = AccessToken(context.Background()); err != nil || tok != "live" {
		t.Fatalf("got %q, %v; want live token without refresh", tok, err)
	}
}

// A revoked access token is recovered without redeeming the refresh token when
// another ycc process has already refreshed the credential in the shared store:
// redeeming an already-rotated refresh token is what revokes the token family.
func TestForceRefreshPrefersCredentialRefreshedElsewhere(t *testing.T) {
	isolate(t)
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "sk-ant-oat01-redeemed", "refresh_token": "rt-3", "expires_in": 3600,
		})
	}))
	defer srv.Close()
	old := TokenEndpoint
	TokenEndpoint = srv.URL
	defer func() { TokenEndpoint = old }()

	// The store holds a live token that is not the one the provider rejected:
	// take it as-is.
	if err := Save(&Credentials{AccessToken: "sk-ant-oat01-fresh", RefreshToken: "rt-2", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: FlowVersion}); err != nil {
		t.Fatal(err)
	}
	tok, err := ForceRefresh(context.Background(), "sk-ant-oat01-revoked")
	if err != nil || tok != "sk-ant-oat01-fresh" {
		t.Fatalf("got %q, %v; want the stored token", tok, err)
	}
	if calls != 0 {
		t.Fatalf("token endpoint called %d times; want none", calls)
	}

	// The store still holds the rejected token: redeem, even though it has not
	// expired by the clock (AccessToken would have returned it unchanged).
	if err := Save(&Credentials{AccessToken: "sk-ant-oat01-revoked", RefreshToken: "rt-2", ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: FlowVersion}); err != nil {
		t.Fatal(err)
	}
	if tok, err = AccessToken(context.Background()); err != nil || tok != "sk-ant-oat01-revoked" {
		t.Fatalf("AccessToken = %q, %v; want the unexpired stored token", tok, err)
	}
	tok, err = ForceRefresh(context.Background(), "sk-ant-oat01-revoked")
	if err != nil || tok != "sk-ant-oat01-redeemed" {
		t.Fatalf("got %q, %v; want a redeemed token", tok, err)
	}
	if calls != 1 {
		t.Fatalf("token endpoint called %d times; want 1", calls)
	}
	if stored, ok := Load(); !ok || stored.AccessToken != "sk-ant-oat01-redeemed" || stored.RefreshToken != "rt-3" {
		t.Fatalf("redeemed creds not persisted: %+v ok=%v", stored, ok)
	}
}

func TestAccessTokenErrors(t *testing.T) {
	isolate(t)
	if _, err := AccessToken(context.Background()); err == nil || !strings.Contains(err.Error(), "ycc login anthropic") {
		t.Fatalf("want login hint when nothing stored, got %v", err)
	}
	// Credentials saved by the retired endpoint/scope generation have no
	// flow_version. Do not send or refresh them: Anthropic currently reports an
	// opaque 429 that looks like allowance exhaustion instead of auth failure.
	if err := Save(&Credentials{AccessToken: "legacy-live", RefreshToken: "legacy-rt", ExpiresAt: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	if _, err := AccessToken(context.Background()); err == nil || !strings.Contains(err.Error(), "changed its Claude subscription OAuth flow") || !strings.Contains(err.Error(), "ycc login anthropic") {
		t.Fatalf("want migration login hint for legacy credentials, got %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	old := TokenEndpoint
	TokenEndpoint = srv.URL
	defer func() { TokenEndpoint = old }()
	if err := Save(&Credentials{AccessToken: "stale", RefreshToken: "rt-dead", ExpiresAt: 1, FlowVersion: FlowVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := AccessToken(context.Background()); err == nil || !strings.Contains(err.Error(), "ycc login anthropic") {
		t.Fatalf("want login hint on rejected refresh, got %v", err)
	}
}

func live(access string) *Credentials {
	return &Credentials{AccessToken: access, RefreshToken: "rt-" + access, ExpiresAt: time.Now().Add(time.Hour).Unix(), FlowVersion: FlowVersion}
}

func TestNamedAccountsStoreListAndRemove(t *testing.T) {
	isolate(t)
	if HasAnyCredentials() {
		t.Fatal("empty store reports credentials")
	}
	if _, err := FirstAvailableToken(context.Background()); err == nil || !strings.Contains(err.Error(), "ycc login anthropic") {
		t.Fatalf("want login hint, got %v", err)
	}
	for _, id := range []string{"zeta", "work"} {
		if err := SaveAccount(id, live("tok-"+id)); err != nil {
			t.Fatal(err)
		}
	}
	// Only a named account: account-agnostic callers still find a token.
	if tok, err := FirstAvailableToken(context.Background()); err != nil || tok != "tok-work" {
		t.Fatalf("FirstAvailableToken = %q, %v", tok, err)
	}
	if err := Save(live("tok-default")); err != nil {
		t.Fatal(err)
	}
	// Malformed ids and unparsable records are not accounts.
	for key, value := range map[string]string{SecretsKey + ":Bad": `{"access_token":"x"}`, SecretsKey + ":junk": "not json", SecretsKey + "_X": `{"access_token":"x"}`, SecretsKey + ":default": `{"access_token":"x"}`} {
		if err := secrets.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if got := ListAccounts(); fmt.Sprint(got) != "[default work zeta]" {
		t.Fatalf("ListAccounts = %v", got)
	}
	if tok, err := AccessTokenFor(context.Background(), "work"); err != nil || tok != "tok-work" {
		t.Fatalf("AccessTokenFor(work) = %q, %v", tok, err)
	}
	if tok, err := FirstAvailableToken(context.Background()); err != nil || tok != "tok-default" {
		t.Fatalf("FirstAvailableToken = %q, %v; want default first", tok, err)
	}
	if err := SaveAccount("../evil", live("x")); err == nil {
		t.Fatal("accepted invalid account id")
	}
	if err := RemoveAccount("work"); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadAccount("work"); ok {
		t.Fatal("removed account still loads")
	}
	if c, ok := Load(); !ok || c.AccessToken != "tok-default" {
		t.Fatal("removing a named account disturbed the default account")
	}
	if _, err := AccessTokenFor(context.Background(), "work"); err == nil || !strings.Contains(err.Error(), "--account work") {
		t.Fatalf("want account-specific login hint, got %v", err)
	}
}

// A slow refresh on one account must not hold up turns on another, and each
// refresh persists only to its own account.
func TestAccountRefreshesAreIndependent(t *testing.T) {
	isolate(t)
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["refresh_token"] == "rt-a" {
			close(entered)
			<-release
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "fresh-" + body["refresh_token"], "expires_in": 3600})
	}))
	defer srv.Close()
	old := TokenEndpoint
	TokenEndpoint = srv.URL
	defer func() { TokenEndpoint = old }()
	for _, id := range []string{"a", "b"} {
		if err := SaveAccount(id, &Credentials{AccessToken: "old", RefreshToken: "rt-" + id, ExpiresAt: 1, FlowVersion: FlowVersion}); err != nil {
			t.Fatal(err)
		}
	}
	slow := make(chan error, 1)
	go func() {
		tok, err := AccessTokenFor(context.Background(), "a")
		if err == nil && tok != "fresh-rt-a" {
			err = fmt.Errorf("account a got %q", tok)
		}
		slow <- err
	}()
	<-entered
	fast := make(chan error, 1)
	go func() {
		tok, err := AccessTokenFor(context.Background(), "b")
		if err == nil && tok != "fresh-rt-b" {
			err = fmt.Errorf("account b got %q", tok)
		}
		fast <- err
	}()
	select {
	case err := <-fast:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh of account b blocked behind account a")
	}
	close(release)
	if err := <-slow; err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a": "fresh-rt-a", "b": "fresh-rt-b"} {
		if c, ok := LoadAccount(id); !ok || c.AccessToken != want || c.RefreshToken != "rt-"+id {
			t.Fatalf("account %s persisted %+v", id, c)
		}
	}
	if _, ok := Load(); ok {
		t.Fatal("named-account refresh wrote the default account")
	}
}

func TestIdentityMetadataSurvivesRefresh(t *testing.T) {
	isolate(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["grant_type"] == "authorization_code" {
			w.Write([]byte(`{"access_token":"a1","refresh_token":"r1","expires_in":3600,"account":{"uuid":"u-1","email_address":"me@example.com"},"organization":{"name":"Acme"}}`))
			return
		}
		// An unexpected identity shape must not fail the refresh.
		w.Write([]byte(`{"access_token":"a2","refresh_token":"r2","expires_in":3600,"account":"opaque"}`))
	}))
	defer srv.Close()
	old := TokenEndpoint
	TokenEndpoint = srv.URL
	defer func() { TokenEndpoint = old }()
	creds, err := Exchange(context.Background(), "code#state", PKCE{Verifier: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if creds.Email != "me@example.com" || creds.AccountUUID != "u-1" || creds.OrgName != "Acme" {
		t.Fatalf("identity not captured: %+v", creds)
	}
	creds.ExpiresAt = 1
	if err := SaveAccount("work", creds); err != nil {
		t.Fatal(err)
	}
	if tok, err := AccessTokenFor(context.Background(), "work"); err != nil || tok != "a2" {
		t.Fatalf("refresh = %q, %v", tok, err)
	}
	stored, ok := LoadAccount("work")
	if !ok || stored.RefreshToken != "r2" || stored.Email != "me@example.com" || stored.AccountUUID != "u-1" || stored.OrgName != "Acme" {
		t.Fatalf("metadata lost across refresh: %+v", stored)
	}
}
