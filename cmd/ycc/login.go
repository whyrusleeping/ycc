package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/codex"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/daemon"
	"github.com/whyrusleeping/ycc/internal/googleauth"
	"github.com/whyrusleeping/ycc/internal/openaiauth"
)

// loginCommand authenticates a provider subscription via OAuth.
// Three providers are supported:
//   - anthropic (Claude Pro/Max): paste-code flow — the login page shows a
//     code#state string the user pastes back.
//   - openai (ChatGPT Plus/Pro): browser flow with a local callback server on
//     localhost:1455 (the redirect the Codex public client id is registered
//     with). When the browser runs elsewhere (e.g. ycc over ssh) the redirect
//     never lands; pasting the failed callback URL from the browser's address
//     bar into the terminal completes the login instead.
//   - google (Google AI Pro/Ultra, unofficial): Antigravity CLI paste-code
//     flow — Google's hosted callback page shows a code the user pastes back.
//     Google's terms forbid this use and it can get the account suspended.
//
// Credentials land in the machine-local secrets store (never in ycc.toml)
// under ANTHROPIC_OAUTH / OPENAI_OAUTH / GOOGLE_OAUTH; a model opts in with `auth = "oauth"`
// in its [models.X] block. Further Claude accounts (--account) land under
// ANTHROPIC_OAUTH:<id> and join the subscription pool. After a successful
// login the config is updated automatically (see configureSubscriptionModel)
// so the subscription is usable on the next `ycc` run without hand-editing
// ycc.toml. Logout = `ycc subscription rm <id>` or `ycc token rm <KEY>`.
// Purely local; no daemon needed.
func (a *app) loginCommand() *cli.Command {
	return &cli.Command{
		Name:      "login",
		Usage:     "authenticate a provider subscription via OAuth (anthropic | openai | google)",
		ArgsUsage: "anthropic|openai|google",
		Description: "Logs into a Claude (Pro/Max), ChatGPT (Plus/Pro) or Google AI (Pro/Ultra) subscription so models can be\n" +
			"used without an API key, and configures a matching `auth = \"oauth\"` model in\n" +
			"ycc.toml (creating the config if needed) so it is ready on the next run.\n" +
			"Credentials are stored in the machine-local secrets store (never in ycc.toml);\n" +
			"remove them with `ycc subscription rm <id>`.\n\n" +
			"Several Claude accounts can be pooled: `ycc login anthropic --account work --label \"Work Max\"`\n" +
			"adds one beside the default account; sessions are spread across them round-robin.\n\n" +
			"The google login is unofficial: it reuses the Antigravity CLI's OAuth client, which\n" +
			"Google's terms forbid for third-party software, and Google has suspended accounts for it.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "account", Usage: "Claude subscription account `id` to log into (default: \"default\")"},
			&cli.StringFlag{Name: "label", Usage: "display `name` for the Claude account"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			provider := cmd.Args().First()
			if provider == "" {
				provider = "anthropic"
			}
			if provider != "anthropic" && (cmd.IsSet("account") || cmd.IsSet("label")) {
				return fmt.Errorf("--account and --label apply only to `ycc login anthropic`")
			}
			switch provider {
			case "anthropic":
				return a.loginAnthropic(ctx, cmd.String("account"), strings.TrimSpace(cmd.String("label")))
			case "openai":
				return a.loginOpenAI(ctx)
			case "google":
				return a.loginGoogle(ctx)
			default:
				return fmt.Errorf("unsupported provider %q (want \"anthropic\", \"openai\" or \"google\")", provider)
			}
		},
	}
}

func (a *app) loginAnthropic(ctx context.Context, accountID, label string) error {
	accountID, err := anthropicauth.NormalizeAccountID(accountID)
	if err != nil {
		return err
	}
	pkce, err := anthropicauth.NewPKCE()
	if err != nil {
		return fmt.Errorf("generating PKCE challenge: %w", err)
	}
	authURL := anthropicauth.AuthorizeURL(pkce)
	fmt.Println("Open this URL in your browser and log in with your Claude account:")
	fmt.Println()
	fmt.Println("  " + authURL)
	fmt.Println()
	openBrowser(authURL)
	fmt.Print("Paste the code shown after login (looks like code#state): ")
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return fmt.Errorf("reading code: %w", err)
	}
	code := strings.TrimSpace(line)
	if code == "" {
		return fmt.Errorf("empty code, aborting")
	}
	creds, err := anthropicauth.Exchange(ctx, code, pkce)
	if err != nil {
		return fmt.Errorf("exchanging code: %w", err)
	}
	if err := anthropicauth.SaveAccount(accountID, creds); err != nil {
		return fmt.Errorf("storing credentials: %w", err)
	}
	who := fmt.Sprintf("Claude account %q", accountID)
	if label != "" {
		who += " (" + label + ")"
	}
	if creds.Email != "" {
		who += ", " + creds.Email
	}
	fmt.Printf("Logged in to %s. Access token valid until %s (auto-refreshed after that).\n",
		who, time.Unix(creds.ExpiresAt, 0).Format(time.RFC1123))
	if other := anthropicauth.DuplicateOf(accountID, creds); other != "" {
		fmt.Printf("Warning: this appears to be the same Claude account already connected as %q; both share one usage allowance.\n", other)
	}
	a.configureSubscriptionModel("anthropic")
	if accountID != anthropicauth.DefaultAccountID || label != "" {
		a.recordSubscriptionAccount("anthropic", accountID, label)
	}
	return nil
}

func (a *app) loginOpenAI(ctx context.Context) error {
	// The whole flow (including the human logging in) is bounded; the local
	// callback server is torn down when Login returns.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// Manual fallback for ssh/headless sessions: a goroutine feeds pasted
	// lines from stdin, racing the localhost callback. It leaks a blocked
	// Read when the browser path wins first — harmless, the process exits.
	pasteCh := make(chan string)
	go func() {
		defer close(pasteCh)
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			select {
			case pasteCh <- line:
			case <-ctx.Done():
			}
			return
		}
	}()
	creds, err := openaiauth.LoginWithPaste(ctx, func(url string) {
		fmt.Println("Open this URL in your browser and log in with your ChatGPT account:")
		fmt.Println()
		fmt.Println("  " + url)
		fmt.Println()
		fmt.Println("Waiting for the browser to complete login (callback on localhost:1455)…")
		fmt.Println("If your browser runs on a different machine (e.g. you're on ssh), the final")
		fmt.Println("redirect to http://localhost:1455/… will fail to load — copy that URL from")
		fmt.Println("the browser's address bar, paste it here, and press enter.")
		openBrowser(url)
	}, pasteCh)
	if err != nil {
		return err
	}
	if err := openaiauth.Save(creds); err != nil {
		return fmt.Errorf("storing credentials: %w", err)
	}
	fmt.Printf("Logged in (ChatGPT account %s). Access token valid until %s (auto-refreshed).\n",
		creds.AccountID, time.Unix(creds.ExpiresAt, 0).Format(time.RFC1123))
	fmt.Printf("Codex models: %s\n", strings.Join(codex.Models, ", "))
	a.configureSubscriptionModel("openai")
	return nil
}

// googleRiskWarning is shown before every Google login.
const googleRiskWarning = `Warning: this login is unofficial. It reuses the Google Antigravity CLI's OAuth
client to run Gemini on your Google AI subscription. Google's Antigravity terms
forbid using that login from third-party software, and Google has suspended
accounts for it. ycc stops using the login if Google reports a suspension.
Use a Gemini API key (backend = "gemini", key_env = "GEMINI_API_KEY") for the
supported path.`

func (a *app) loginGoogle(ctx context.Context) error {
	fmt.Println(googleRiskWarning)
	fmt.Println()
	pkce, err := googleauth.NewPKCE()
	if err != nil {
		return fmt.Errorf("generating PKCE challenge: %w", err)
	}
	state, err := googleauth.NewState()
	if err != nil {
		return fmt.Errorf("generating login state: %w", err)
	}
	authURL := googleauth.AuthorizeURL(pkce, state)
	fmt.Println("Open this URL in your browser and sign in with your Google account:")
	fmt.Println()
	fmt.Println("  " + authURL)
	fmt.Println()
	openBrowser(authURL)
	fmt.Print("Paste the authorization code, or the full URL of the page you land on: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return fmt.Errorf("reading code: %w", err)
	}
	code, err := googleauth.ParsePasted(line, state)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	creds, err := googleauth.Exchange(ctx, code, pkce)
	if err != nil {
		return fmt.Errorf("exchanging code: %w", err)
	}
	if err := googleauth.Save(creds); err != nil {
		return fmt.Errorf("storing credentials: %w", err)
	}
	who := creds.Email
	if who == "" {
		who = "Google account"
	}
	fmt.Printf("Logged in (%s). The token refreshes automatically.\n", who)
	a.configureSubscriptionModel("gemini")
	return nil
}

// configureSubscriptionModel updates ycc.toml after a successful login so the
// subscription is usable on the next run without hand-editing config: it adds
// an `auth = "oauth"` model for the backend (or reports the one already
// configured), creating a fresh config — with roles pointed at the new model —
// when none exists yet. Best-effort: on any failure it prints the manual
// instruction instead of failing the login (the credentials are already
// stored).
func (a *app) configureSubscriptionModel(backend string) {
	manual := func() {
		fmt.Printf("Enable it on a model in ycc.toml with:  auth = \"oauth\"   (%s backend)\n", backend)
	}
	path, cfg, created, err := a.loginConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ycc: %v\n", err)
		manual()
		return
	}
	name, added, err := config.EnsureSubscriptionModel(cfg, backend)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ycc: %v\n", err)
		manual()
		return
	}
	if !added {
		fmt.Printf("Model %q in %s already uses the subscription (auth = \"oauth\").\n", name, path)
		return
	}
	if err := config.Save(path, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "ycc: cannot write %s: %v\n", path, err)
		manual()
		return
	}
	if created {
		fmt.Printf("Wrote %s with model %q (auth = \"oauth\") assigned to all roles.\n", path, name)
	} else {
		fmt.Printf("Added model %q (auth = \"oauth\") to %s.\n", name, path)
		fmt.Println("Assign it to roles in the app's Settings → Default roles, or [roles] in ycc.toml.")
	}
	// A running daemon read its config at startup and would keep (and on its
	// next settings change, rewrite) the old one.
	fmt.Println("If a ycc daemon is already running, restart it to use the new model.")
}

// loginConfig returns the config a login updates: the discovered (or
// --config) file, or a fresh config to create in the user config dir when
// there is none.
func (a *app) loginConfig() (path string, cfg *config.Config, created bool, err error) {
	path = a.configPath
	if path == "" {
		path = daemon.DiscoverConfig(a.workspace)
	}
	if path == "" {
		// No config anywhere: create one in the user config dir, the second
		// place DiscoverConfig looks.
		p, err := daemon.UserConfigPath()
		if err != nil {
			return "", nil, false, fmt.Errorf("cannot resolve config path: %w", err)
		}
		return p, &config.Config{MaxTokens: config.DefaultMaxTokens}, true, nil
	}
	if _, err := os.Stat(path); err != nil {
		// An explicit --config pointing at a file that does not exist yet.
		return path, &config.Config{MaxTokens: config.DefaultMaxTokens}, true, nil
	}
	cfg, err = config.Load(path)
	if err != nil {
		return "", nil, false, fmt.Errorf("cannot update %s: %w", path, err)
	}
	return path, cfg, false, nil
}

// recordSubscriptionAccount saves a logged-in account's
// [subscriptions.<provider>.<id>] entry, keeping its existing bounds and
// enabled state; an empty label keeps the existing one. Best-effort, like
// configureSubscriptionModel.
func (a *app) recordSubscriptionAccount(provider, id, label string) {
	path, cfg, created, err := a.loginConfig()
	if err == nil && created {
		err = fmt.Errorf("no config at %s", path)
	}
	if err == nil {
		acct := cfg.Subscriptions[provider][id]
		if label != "" {
			acct.Label = label
		}
		if cfg.Subscriptions == nil {
			cfg.Subscriptions = map[string]map[string]config.SubscriptionAccount{}
		}
		if cfg.Subscriptions[provider] == nil {
			cfg.Subscriptions[provider] = map[string]config.SubscriptionAccount{}
		}
		cfg.Subscriptions[provider][id] = acct
		err = config.Save(path, cfg)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ycc: cannot record the account in ycc.toml: %v\n", err)
		fmt.Printf("Add it by hand under [subscriptions.%s.%s].\n", provider, id)
		return
	}
	fmt.Printf("Recorded [subscriptions.%s.%s] in %s.\n", provider, id, path)
	fmt.Println("A running ycc daemon uses the new login right away; restart it to pick up the ycc.toml entry.")
}

// openBrowser makes a best-effort attempt to open url in the user's browser;
// failures are silent (the URL was already printed).
func openBrowser(url string) {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", url)
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		c = exec.Command("xdg-open", url)
	}
	_ = c.Start()
}
