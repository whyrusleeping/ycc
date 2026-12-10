package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	cli "github.com/urfave/cli/v3"

	"github.com/whyrusleeping/ycc/internal/anthropicauth"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/daemon"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/forge"
	gitrepo "github.com/whyrusleeping/ycc/internal/git"
	"github.com/whyrusleeping/ycc/internal/openaiauth"
	"github.com/whyrusleeping/ycc/internal/sandbox"
	"github.com/whyrusleeping/ycc/internal/secrets"
)

// doctorCommand is the daemon-free one-shot environment/config health check. It
// probes the whole stack — config discovery, per-model key resolution, daemon
// reachability, reviewer sandbox, git, forge CLIs, docs, and the web-tools key —
// and prints one ✓/⚠/✗ line per check, each failure/degradation with a one-line remedy. It
// exits non-zero when any HARD failure (an unresolvable model key or a malformed
// config) is found, so it is scriptable and the natural thing to run in a bug
// report. Like `ycc spec-check` it runs locally against the workspace and needs
// no daemon; the daemon check is a best-effort probe.
func (a *app) doctorCommand() *cli.Command {
	return &cli.Command{
		Name:  "doctor",
		Usage: "one-shot environment/config health check with remedies",
		Description: "Checks the whole ycc stack and prints one ✓/⚠/✗ line per check: config file\n" +
			"discovery, each configured model's key resolution (env / secrets store / MISSING),\n" +
			"persistent daemon reachability, reviewer sandbox mechanism, git repo state, forge CLI\n" +
			"availability/auth, the docs entry point + backlog, and the EXA_API_KEY web-tools key.\n" +
			"Every ✗/⚠ comes with a one-line remedy.\n\n" +
			"Runs locally against the workspace; no daemon is required (daemon checks are\n" +
			"best-effort probes). Exits non-zero when a hard failure — an unresolvable model key\n" +
			"or a malformed config — is found, so it works in scripts and CI.",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "git-snapshots", Usage: "audit expired retained Git snapshots (dry run)"},
			&cli.BoolFlag{Name: "prune-git-snapshots", Usage: "remove Git snapshots whose session/recovery evidence has expired"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Bool("git-snapshots") || cmd.Bool("prune-git-snapshots") {
				repo, err := gitrepo.OpenExisting(a.workspace)
				if err != nil {
					return cli.Exit(fmt.Sprintf("git snapshot cleanup: %v", err), 1)
				}
				dryRun := !cmd.Bool("prune-git-snapshots")
				result, err := repo.PruneSnapshots(dryRun)
				if err != nil {
					return cli.Exit(fmt.Sprintf("git snapshot cleanup: %v", err), 1)
				}
				verb := "would remove"
				if !dryRun {
					verb = "removed"
				}
				fmt.Fprintf(os.Stdout, "git snapshots: %s %d record(s) and %d ref(s); examined %d baseline and %d changeset record(s)", verb, result.RemovedRecords, result.RemovedRefs, result.BaselineRecords, result.ChangesetRecords)
				if result.AmbiguousRefs > 0 {
					fmt.Fprintf(os.Stdout, "; retained %d legacy ref(s) without ownership metadata", result.AmbiguousRefs)
				}
				fmt.Fprintln(os.Stdout)
			}
			hardFail := runDoctor(a.workspace, a.configPath, a.addr, a.token, os.Stdout)
			if hardFail {
				return cli.Exit("", 1)
			}
			return nil
		},
	}
}

// checkStatus is a single doctor line's severity.
type checkStatus int

const (
	statusOK checkStatus = iota
	statusWarn
	statusFail
)

// check is one health-check result: a status, a short label, a detail string,
// and an optional one-line remedy shown (indented) on warnings/failures.
type check struct {
	status checkStatus
	label  string
	detail string
	remedy string
}

func (c checkStatus) symbol() string {
	switch c {
	case statusOK:
		return "✓"
	case statusWarn:
		return "⚠"
	default:
		return "✗"
	}
}

// runDoctor is the testable core of `ycc doctor`. It runs every check against
// the workspace/flags, renders the results to out, and reports whether any HARD
// failure (unresolvable model key or malformed config) was found — the caller
// maps that to a non-zero exit. It never prints secret values, only where a key
// resolved from. All checks are best-effort and non-mutating (in particular the
// git probe never runs `git init`); forge CLI availability/auth is warn-only.
func runDoctor(workspace, configPath, addr, token string, out io.Writer) (hardFail bool) {
	ws, err := filepath.Abs(workspace)
	if err != nil {
		ws = workspace
	}

	var checks []check
	add := func(c check) { checks = append(checks, c) }

	// 1. Config file + 2. model keys.
	cfg, cfgChecks := configChecks(ws, configPath)
	for _, c := range cfgChecks {
		add(c)
	}
	for _, c := range modelKeyChecks(cfg) {
		add(c)
	}
	for _, c := range modelContextWindowChecks(cfg) {
		add(c)
	}
	for _, c := range credentialHygieneChecks(ws) {
		add(c)
	}

	// 3. Daemon (best-effort probe, never hard).
	add(daemonCheck(addr, token))

	// 4. Sandbox.
	add(sandboxCheck())

	// 5. Git (never hard).
	add(gitCheck(ws))

	// 6. Forge CLIs (optional, never hard).
	for _, c := range forgeChecks() {
		add(c)
	}

	// 7. Docs (spec entry point + backlog).
	for _, c := range docsChecks(ws) {
		add(c)
	}

	// 8. EXA_API_KEY (web tools).
	add(exaCheck())

	// Render.
	var ok, warn, fail int
	for _, c := range checks {
		fmt.Fprintf(out, "%s %s: %s\n", c.status.symbol(), c.label, c.detail)
		if c.status != statusOK && c.remedy != "" {
			fmt.Fprintf(out, "  ↳ %s\n", c.remedy)
		}
		switch c.status {
		case statusOK:
			ok++
		case statusWarn:
			warn++
		default:
			fail++
		}
	}
	fmt.Fprintf(out, "\ndoctor: %d ok, %d warning(s), %d failure(s)\n", ok, warn, fail)
	return fail > 0
}

// configChecks resolves and loads the config file, returning the loaded config
// (nil when none/malformed) and the config-file check line(s). A malformed or
// invalid config is a HARD failure (statusFail).
func configChecks(ws, configPath string) (*config.Config, []check) {
	path := configPath
	if path == "" {
		path = daemon.DiscoverConfig(ws)
	}
	if path == "" {
		return nil, []check{{
			status: statusWarn,
			label:  "config file",
			detail: "no ycc.toml found; the built-in Anthropic fallback will be used",
			remedy: "run `ycc login anthropic` or `ycc login openai` to use a subscription (writes a ycc.toml), " +
				"or connect one from the web app's Get started screen",
		}}
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, []check{{
			status: statusFail,
			label:  "config file",
			detail: fmt.Sprintf("%s failed to load: %v", relOrAbs(ws, path), err),
			remedy: "fix the reported error in " + relOrAbs(ws, path),
		}}
	}
	return cfg, []check{{
		status: statusOK,
		label:  "config file",
		detail: "loaded " + relOrAbs(ws, path),
	}}
}

// credentialHygieneChecks warns about credentials exposed by committed config or
// broad Unix file modes. It only parses ycc's known workspace config and never
// reads arbitrary loose key files or prints a credential value.
func credentialHygieneChecks(ws string) []check {
	var out []check
	workspaceConfig := filepath.Join(ws, "ycc.toml")
	// Parse only the table this check needs. A workspace file may intentionally be
	// a partial bootstrap config (for example [worktree] + [notify]) and therefore
	// fail full runtime validation; that must not hide an inline credential warning.
	var partial struct {
		Notify config.Notify `toml:"notify"`
	}
	if data, err := os.ReadFile(workspaceConfig); err == nil {
		if err := toml.Unmarshal(data, &partial); err == nil && partial.Notify.Auth != "" {
			out = append(out, check{
				status: statusWarn,
				label:  "credential hygiene",
				detail: "workspace ycc.toml contains inline notify.auth; file modes cannot protect a credential committed to git",
				remedy: "use notify.auth_env in the workspace config; discovery is single-file and workspace-first, so user-global config applies only when no workspace ycc.toml shadows it",
			})
		}
	}

	if runtime.GOOS == "windows" {
		return out
	}
	if dir, err := os.UserConfigDir(); err == nil {
		if c, ok := broadFileModeCheck(filepath.Join(dir, "ycc", "ycc.toml"), "user config"); ok {
			out = append(out, c)
		}
	}
	if dir, err := os.UserCacheDir(); err == nil {
		if c, ok := broadFileModeCheck(filepath.Join(dir, "ycc", "daemon.log"), "daemon log"); ok {
			out = append(out, c)
		}
	}
	if path := secrets.Path(); path != "" {
		if c, ok := broadFileModeCheck(path, "secrets store"); ok {
			out = append(out, c)
		}
	}
	return out
}

// broadFileModeCheck reports an existing regular ycc-owned file whose group or
// other permission bits are set. Missing files and platforms without meaningful
// Unix mode bits produce no check.
func broadFileModeCheck(path, name string) (check, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 == 0 {
		return check{}, false
	}
	return check{
		status: statusWarn,
		label:  "file permissions",
		detail: fmt.Sprintf("%s is group/other-accessible: %s", name, path),
		remedy: "run `chmod 600 " + path + "`",
	}, true
}

// modelKeyChecks resolves each configured model's key with the same precedence
// as config.resolveKey (env, then secrets store). A model whose key cannot be
// resolved is a HARD failure. With no config file, the built-in Anthropic
// fallback (ANTHROPIC_API_KEY) is checked the same way — every session would
// 401 without it, so a missing fallback key is also HARD.
func modelKeyChecks(cfg *config.Config) []check {
	if cfg == nil {
		return []check{keyCheck("model key (fallback claude)", "ANTHROPIC_API_KEY")}
	}
	names := make([]string, 0, len(cfg.Models))
	for name := range cfg.Models {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []check
	anthropicOAuth := false
	for _, name := range names {
		m := cfg.Models[name]
		if m.Auth == "oauth" && m.Backend == "anthropic" {
			out = append(out, anthropicOAuthCheck("model key ("+name+")", m.Subscription, cfg.Subscriptions["anthropic"]))
			anthropicOAuth = true
			continue
		}
		if m.Auth == "oauth" {
			out = append(out, oauthCheck("model key ("+name+")", m.Backend))
			continue
		}
		out = append(out, keyCheck("model key ("+name+")", m.KeyEnv))
	}
	if anthropicOAuth {
		if c, ok := anthropicAccountsCheck(cfg.Subscriptions["anthropic"]); ok {
			out = append(out, c)
		}
	}
	return out
}

// anthropicLogin reports why a stored Claude subscription login is unusable,
// or "" when it is usable.
func anthropicLogin(id string) (problem string) {
	c, ok := anthropicauth.LoadAccount(id)
	switch {
	case !ok:
		return "not logged in"
	case c.FlowVersion < anthropicauth.FlowVersion:
		return "login predates Anthropic's current subscription sign-in"
	case c.Expired(time.Now()) && c.RefreshToken == "":
		return "access token expired and no refresh token stored"
	}
	return ""
}

func anthropicLoginCommand(id string) string {
	if id == anthropicauth.DefaultAccountID {
		return "`ycc login anthropic`"
	}
	return "`ycc login anthropic --account " + id + "`"
}

// anthropicOAuthCheck verifies a Claude subscription model can authenticate:
// a model pinned to an account needs that login, any other at least one usable
// login in the pool that settings do not disable. Like oauthCheck it never
// contacts the network.
func anthropicOAuthCheck(label, pinned string, settings map[string]config.SubscriptionAccount) check {
	if pinned != "" {
		if problem := anthropicLogin(pinned); problem != "" {
			return check{status: statusFail, label: label, detail: "Anthropic subscription account " + pinned + ": " + problem, remedy: "run " + anthropicLoginCommand(pinned)}
		}
		return check{status: statusOK, label: label, detail: "uses Anthropic subscription account " + pinned}
	}
	ids := anthropicauth.ListAccounts()
	usable, disabled := 0, 0
	for _, id := range ids {
		switch {
		case anthropicLogin(id) != "":
		case settings[id].Disabled:
			disabled++
		default:
			usable++
		}
	}
	switch {
	case len(ids) == 0:
		return check{status: statusFail, label: label, detail: "no subscription credentials stored for anthropic", remedy: "run `ycc login anthropic`"}
	case usable == 0 && disabled > 0:
		return check{status: statusFail, label: label, detail: "every usable Anthropic subscription login is disabled", remedy: "enable an account under [subscriptions.anthropic] in ycc.toml or in Settings"}
	case usable == 0:
		return check{status: statusFail, label: label, detail: fmt.Sprintf("none of the %d stored Anthropic subscription logins is usable", len(ids)), remedy: "run `ycc login anthropic`"}
	}
	return check{status: statusOK, label: label, detail: fmt.Sprintf("%d usable Anthropic subscription account(s)", usable)}
}

// anthropicAccountsCheck lists the stored and configured Claude subscription
// accounts with their settings, warning about enabled ones whose login is
// unusable. ok is false when there are none.
func anthropicAccountsCheck(settings map[string]config.SubscriptionAccount) (c check, ok bool) {
	ids := anthropicauth.ListAccounts()
	var configured []string
	for id := range settings {
		if !slices.Contains(ids, id) {
			configured = append(configured, id)
		}
	}
	sort.Strings(configured)
	ids = append(ids, configured...)
	if len(ids) == 0 {
		return check{}, false
	}
	var accounts, problems, remedies []string
	for _, id := range ids {
		s := settings[id]
		desc := id
		if s.Label != "" {
			desc += fmt.Sprintf(" %q", s.Label)
		}
		var notes []string
		if s.Disabled {
			notes = append(notes, "disabled")
		}
		if s.Priority != 0 {
			notes = append(notes, fmt.Sprintf("priority %d", s.Priority))
		}
		if s.SoftLimit > 0 {
			notes = append(notes, fmt.Sprintf("soft limit %g%%", float64(s.SoftLimit)))
		}
		if s.HardLimit > 0 {
			notes = append(notes, fmt.Sprintf("hard limit %g%%", float64(s.HardLimit)))
		}
		if len(notes) > 0 {
			desc += " (" + strings.Join(notes, ", ") + ")"
		}
		accounts = append(accounts, desc)
		if problem := anthropicLogin(id); problem != "" && !s.Disabled {
			problems = append(problems, id+": "+problem)
			remedies = append(remedies, "run "+anthropicLoginCommand(id))
		}
	}
	c = check{status: statusOK, label: "subscription accounts (anthropic)", detail: strings.Join(accounts, "; ")}
	if len(problems) > 0 {
		c.status = statusWarn
		c.detail += " — " + strings.Join(problems, "; ")
		c.remedy = strings.Join(remedies, "; ")
	}
	return c, true
}

// modelContextWindowChecks warns when context-pressure rollover is disabled by
// an unknown model window. Known or explicitly configured windows stay quiet.
func modelContextWindowChecks(cfg *config.Config) []check {
	if cfg == nil {
		return nil
	}
	names := make([]string, 0, len(cfg.Models))
	for name := range cfg.Models {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []check
	for _, name := range names {
		m := cfg.Models[name]
		if window, _ := m.ContextBudget(); window == 0 {
			out = append(out, check{
				status: statusWarn,
				label:  "context window (" + name + ")",
				detail: fmt.Sprintf("context window for %s is unknown; context-pressure rollover is disabled", m.Model),
				remedy: fmt.Sprintf("set context_window = <tokens> under [models.%s] in ycc.toml", name),
			})
		}
	}
	return out
}

// oauthCheck verifies a subscription-authenticated (auth = "oauth") model has
// stored OAuth credentials for its backend. It never contacts the network: an
// expired access token with a refresh token present is fine (Build refreshes
// on demand), so only entirely-missing credentials are a HARD failure.
func oauthCheck(label, backend string) check {
	provider, load := "anthropic", func() (expired bool, refresh, detail string, ok bool) {
		c, ok := anthropicauth.Load()
		if !ok {
			return false, "", "", false
		}
		return c.Expired(time.Now()), c.RefreshToken, "Anthropic subscription (OAuth) credentials stored", true
	}
	if backend == "openai" {
		provider, load = "openai", func() (expired bool, refresh, detail string, ok bool) {
			c, ok := openaiauth.Load()
			if !ok {
				return false, "", "", false
			}
			return c.Expired(time.Now()), c.RefreshToken, "ChatGPT subscription (OAuth) credentials stored", true
		}
	}
	expired, refresh, detail, ok := load()
	if !ok {
		return check{
			status: statusFail,
			label:  label,
			detail: "no subscription credentials stored for " + provider,
			remedy: "run `ycc login " + provider + "`",
		}
	}
	if expired && refresh == "" {
		return check{
			status: statusFail,
			label:  label,
			detail: provider + " OAuth access token expired and no refresh token stored",
			remedy: "run `ycc login " + provider + "`",
		}
	}
	return check{status: statusOK, label: label, detail: detail}
}

// keyCheck resolves a single key_env, reporting where it resolved from without
// ever printing the value. An empty keyEnv is a keyless backend (e.g. ollama);
// an unresolvable non-empty keyEnv is a HARD failure with a `ycc token set`
// remedy.
func keyCheck(label, keyEnv string) check {
	if keyEnv == "" {
		return check{status: statusOK, label: label, detail: "no key required (keyless backend)"}
	}
	if os.Getenv(keyEnv) != "" {
		return check{status: statusOK, label: label, detail: fmt.Sprintf("%s resolved from env", keyEnv)}
	}
	if _, ok := secrets.Lookup(keyEnv); ok {
		return check{status: statusOK, label: label, detail: fmt.Sprintf("%s resolved from secrets store", keyEnv)}
	}
	return check{
		status: statusFail,
		label:  label,
		detail: keyEnv + " MISSING (not in env or secrets store)",
		remedy: fmt.Sprintf("run `ycc token set %s` (or export %s), or set up a subscription with `ycc login` or in the web app's Settings", keyEnv, keyEnv),
	}
}

// daemonCheck probes the persistent daemon; it is best-effort and never a hard
// failure. With --addr set it probes that (with --token); otherwise it probes
// the local loopback daemon.
func daemonCheck(addr, token string) check {
	target := addr
	var reachable bool
	if target == "" {
		target = daemon.LocalAddr
		_, reachable = daemon.ProbeLocal(token)
	} else {
		reachable = daemon.Reachable(target, token)
	}
	if reachable {
		return check{status: statusOK, label: "daemon", detail: "persistent daemon reachable at " + target}
	}
	return check{
		status: statusWarn,
		label:  "daemon",
		detail: "no persistent daemon running (CLI commands start a one-shot in-process daemon)",
		remedy: "run `ycc daemon` (under tmux or a service manager) for persistence",
	}
}

// sandboxCheck reports whether reviewer Bash has byte-and-mode confinement.
// Unsupported hosts fail reviewer shell execution closed; Read/Search remain
// available, so this must never describe the fallback as prompt-only safety.
func sandboxCheck() check {
	switch sandbox.Available() {
	case sandbox.Bwrap:
		return check{status: statusOK, label: "sandbox", detail: "reviewer bash confined via bubblewrap (bwrap) with private PID/proc isolation"}
	case sandbox.MountNS:
		return check{status: statusOK, label: "sandbox", detail: "reviewer bash confined via unprivileged mount/PID namespaces"}
	default:
		c := check{
			status: statusWarn,
			label:  "sandbox",
			detail: "reviewer bash disabled; no secure byte-and-mode filesystem confinement is available (Read/Search remain available)",
		}
		if runtime.GOOS == "linux" {
			c.remedy = "install bubblewrap (bwrap) or enable unprivileged user, mount, and PID namespaces"
		} else {
			c.detail += " (not supported on " + runtime.GOOS + ")"
		}
		return c
	}
}

// gitCheck probes the workspace's git state WITHOUT mutating it — it never runs
// `git init`. Git issues are informational (never hard failures).
func gitCheck(ws string) check {
	if _, err := exec.LookPath("git"); err != nil {
		return check{
			status: statusWarn,
			label:  "git",
			detail: "git binary not found on PATH",
			remedy: "install git",
		}
	}
	inside, err := runGit(ws, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(inside) != "true" {
		return check{
			status: statusWarn,
			label:  "git",
			detail: "not a git repository (ycc will run git init on the first session)",
		}
	}
	status, err := runGit(ws, "status", "--porcelain")
	if err != nil {
		return check{status: statusWarn, label: "git", detail: "git repo present (status unavailable)"}
	}
	n := 0
	for _, line := range strings.Split(strings.TrimRight(status, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	if n == 0 {
		return check{status: statusOK, label: "git", detail: "git repo present, working tree clean"}
	}
	return check{status: statusWarn, label: "git", detail: fmt.Sprintf("git repo present, %d uncommitted change(s)", n)}
}

// runGit runs a read-only git command in dir and returns its stdout.
func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return string(out), err
}

// forgeChecks reports installed forge CLIs and their authentication state. Forge
// integration is optional, so every degradation is warn-only. A shared timeout
// bounds both probes so doctor cannot hang indefinitely in a CLI auth check.
func forgeChecks() []check {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var installed []forge.Status
	for _, kind := range forge.Kinds() {
		status := forge.Probe(ctx, kind)
		if status.Installed {
			installed = append(installed, status)
		}
	}
	if len(installed) == 0 {
		return []check{{
			status: statusWarn,
			label:  "forge",
			detail: "no forge CLI (gh/glab) installed; forge features (task import, PR publish) unavailable",
			remedy: "install gh (https://cli.github.com) or glab to enable forge features",
		}}
	}

	checks := make([]check, 0, len(installed))
	for _, status := range installed {
		label := "forge (" + status.CLI + ")"
		if !status.Authenticated {
			checks = append(checks, check{
				status: statusWarn,
				label:  label,
				detail: status.CLI + " installed but not authenticated",
				remedy: "run `" + status.Kind.LoginCommand() + "`",
			})
			continue
		}

		detail := status.CLI
		if status.Version != "" {
			detail += " " + status.Version
		}
		detail += ", authenticated"
		if len(status.Hosts) > 0 {
			detail += " (" + strings.Join(status.Hosts, ", ") + ")"
		}
		checks = append(checks, check{status: statusOK, label: label, detail: detail})
	}
	return checks
}

// docsChecks reports the spec entry point, the backlog directory, and the
// project instruction file when one is picked up. All are informational (⚠,
// never hard) since ycc creates the first two on demand.
func docsChecks(ws string) []check {
	store := docs.NewStore(ws)
	var out []check

	sp := store.SpecPath()
	if fi, err := os.Stat(sp); err == nil && !fi.IsDir() {
		out = append(out, check{status: statusOK, label: "docs", detail: "spec entry point at " + relOrAbs(ws, sp)})
	} else {
		out = append(out, check{
			status: statusWarn,
			label:  "docs",
			detail: "no spec entry point (" + relOrAbs(ws, sp) + " not found)",
			remedy: "create spec.md (or set spec_path in .ycc/config.toml)",
		})
	}

	dir := store.Dir()
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		// Resolve duplicate ids first so the count below is honest and the
		// renumbering is REPORTED here rather than happening silently inside a
		// later List.
		if renumbered, err := store.DedupeIDs(); err == nil && len(renumbered) > 0 {
			var moves []string
			for _, r := range renumbered {
				moves = append(moves, r.String())
			}
			out = append(out, check{
				status: statusWarn,
				label:  "backlog",
				detail: fmt.Sprintf("%d duplicate task id(s) renumbered: %s", len(renumbered), strings.Join(moves, ", ")),
				remedy: "commit the renamed task files",
			})
		}
		detail := "backlog present at " + relOrAbs(ws, dir)
		if tasks, err := store.List(); err == nil {
			detail = fmt.Sprintf("%s (%d task(s))", detail, len(tasks))
		}
		out = append(out, check{status: statusOK, label: "backlog", detail: detail})
	} else {
		out = append(out, check{
			status: statusWarn,
			label:  "backlog",
			detail: "no backlog/ yet (created when the first task is added)",
		})
	}
	if pi, ok := docs.LoadProjectInstructions(ws); ok {
		c := check{status: statusOK, label: "instructions", detail: fmt.Sprintf("%s picked up for agent prompts (%d bytes)", pi.Name, pi.Size)}
		if pi.Truncated {
			c.status = statusWarn
			c.detail = fmt.Sprintf("%s is %d bytes; agent prompts get only the first %d KiB", pi.Name, pi.Size, docs.MaxProjectInstructions>>10)
			c.remedy = "shorten " + pi.Name + " or move detail into linked docs"
		}
		out = append(out, c)
	}
	return out
}

// exaCheck reports the EXA_API_KEY used by the web_search / fetch_page tools.
// Missing is a degradation (⚠), never hard: those tools simply disable.
func exaCheck() check {
	if os.Getenv("EXA_API_KEY") != "" {
		return check{status: statusOK, label: "web tools", detail: "EXA_API_KEY resolved from env"}
	}
	if _, ok := secrets.Lookup("EXA_API_KEY"); ok {
		return check{status: statusOK, label: "web tools", detail: "EXA_API_KEY resolved from secrets store"}
	}
	return check{
		status: statusWarn,
		label:  "web tools",
		detail: "EXA_API_KEY missing; web_search / fetch_page are disabled",
		remedy: "run `ycc token set EXA_API_KEY`",
	}
}

// relOrAbs returns path relative to ws when possible (for compact output),
// falling back to the absolute path.
func relOrAbs(ws, path string) string {
	if rel, err := filepath.Rel(ws, path); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return path
}
