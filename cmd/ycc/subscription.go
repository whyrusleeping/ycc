package main

import (
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"
	cli "github.com/urfave/cli/v3"
	"google.golang.org/protobuf/proto"

	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

// subscriptionCommand implements `ycc subscription list|set|enable|disable|rm`:
// managing the subscription accounts subscription models are routed across.
// It goes through the daemon (an in-process one when none is running), which
// owns the account pool and its persisted settings.
func (a *app) subscriptionCommand() *cli.Command {
	providerFlag := func() *cli.StringFlag {
		return &cli.StringFlag{Name: "provider", Usage: "subscription `provider`: anthropic, openai, or google (default: all for list, else anthropic)"}
	}
	list := func(ctx context.Context, cmd *cli.Command) error {
		if cmd.Args().Present() {
			return fmt.Errorf("unknown subscription command %q (run `ycc subscription --help`)", cmd.Args().First())
		}
		provider, err := providerFlagValue(cmd, "")
		if err != nil {
			return err
		}
		client, cleanup, err := a.dial()
		if err != nil {
			return err
		}
		defer cleanup()
		resp, err := client.ListSubscriptionAccounts(ctx, connect.NewRequest(&v1.ListSubscriptionAccountsRequest{Provider: provider}))
		if err != nil {
			return fmt.Errorf("ListSubscriptionAccounts: %w", err)
		}
		// Usage is best-effort telemetry; the table is useful without it.
		var usage []*v1.SubscriptionUsageAccount
		if u, err := client.GetSubscriptionUsage(ctx, connect.NewRequest(&v1.GetSubscriptionUsageRequest{})); err == nil {
			usage = u.Msg.GetAccounts()
		}
		renderSubscriptions(cmd.Root().Writer, resp.Msg.GetAccounts(), usage)
		return nil
	}
	update := func(ctx context.Context, cmd *cli.Command, usage string, req *v1.UpdateSubscriptionAccountRequest) error {
		id := strings.TrimSpace(cmd.Args().First())
		if id == "" || cmd.Args().Len() > 1 {
			return fmt.Errorf("usage: %s", usage)
		}
		provider, err := providerFlagValue(cmd, "anthropic")
		if err != nil {
			return err
		}
		req.Provider, req.Id = provider, id
		client, cleanup, err := a.dial()
		if err != nil {
			return err
		}
		defer cleanup()
		resp, err := client.UpdateSubscriptionAccount(ctx, connect.NewRequest(req))
		if err != nil {
			return fmt.Errorf("UpdateSubscriptionAccount: %w", err)
		}
		renderSubscriptions(cmd.Root().Writer, []*v1.SubscriptionAccount{resp.Msg.GetAccount()}, nil)
		return nil
	}
	return &cli.Command{
		Name:    "subscription",
		Aliases: []string{"sub"},
		Usage: "list and manage subscription accounts (labels, priority, 7-day limits, enable/disable, remove)",
		Description: "Subscription models (auth = \"oauth\") use higher-priority accounts first and\n" +
			"round-robin across accounts of equal priority (default 0). A 7-day soft limit\n" +
			"stops new sessions from being assigned to an account; a hard limit moves even\n" +
			"assigned sessions elsewhere. Add an account with\n" +
			"`ycc login anthropic --account <id> [--label <name>]`.",
		Flags:  []cli.Flag{providerFlag()},
		Action: list,
		Commands: []*cli.Command{
			{
				Name:   "list",
				Usage:  "list accounts with status, priority, 7-day usage, limits and active sessions",
				Flags:  []cli.Flag{providerFlag()},
				Action: list,
			},
			{
				Name:      "set",
				Usage:     "set an account's label, priority, or 7-day soft/hard limits (0 clears a limit)",
				ArgsUsage: "<id>",
				Flags: []cli.Flag{
					providerFlag(),
					&cli.StringFlag{Name: "label", Usage: "display `name`"},
					&cli.IntFlag{Name: "priority", Usage: "routing `priority` (higher used first; default 0; equal round-robin)"},
					&cli.FloatFlag{Name: "soft", Usage: "7-day soft limit `percent` (0 clears)"},
					&cli.FloatFlag{Name: "hard", Usage: "7-day hard limit `percent` (0 clears)"},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					const usage = "ycc subscription set <id> [--provider P] [--label NAME] [--priority N] [--soft PCT] [--hard PCT]"
					req := &v1.UpdateSubscriptionAccountRequest{}
					if cmd.IsSet("label") {
						req.Label = proto.String(cmd.String("label"))
					}
					if cmd.IsSet("priority") {
						p := cmd.Int("priority")
						if p < math.MinInt32 || p > math.MaxInt32 {
							return fmt.Errorf("priority %d out of 32-bit signed integer range", p)
						}
						req.Priority = proto.Int32(int32(p))
					}
					if cmd.IsSet("soft") {
						req.SoftLimit = proto.Float64(cmd.Float("soft"))
					}
					if cmd.IsSet("hard") {
						req.HardLimit = proto.Float64(cmd.Float("hard"))
					}
					if req.Label == nil && req.Priority == nil && req.SoftLimit == nil && req.HardLimit == nil {
						return fmt.Errorf("nothing to set; usage: %s", usage)
					}
					return update(ctx, cmd, usage, req)
				},
			},
			{
				Name:      "enable",
				Usage:     "return an account to the pool",
				ArgsUsage: "<id>",
				Flags:     []cli.Flag{providerFlag()},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					return update(ctx, cmd, "ycc subscription enable <id> [--provider P]", &v1.UpdateSubscriptionAccountRequest{Disabled: proto.Bool(false)})
				},
			},
			{
				Name:      "disable",
				Usage:     "take an account out of the pool, keeping its login",
				ArgsUsage: "<id>",
				Flags:     []cli.Flag{providerFlag()},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					return update(ctx, cmd, "ycc subscription disable <id> [--provider P]", &v1.UpdateSubscriptionAccountRequest{Disabled: proto.Bool(true)})
				},
			},
			{
				Name:      "rm",
				Usage:     "remove an account's stored login and its ycc.toml entry",
				ArgsUsage: "<id>",
				Flags:     []cli.Flag{providerFlag()},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					id := strings.TrimSpace(cmd.Args().First())
					if id == "" || cmd.Args().Len() > 1 {
						return fmt.Errorf("usage: ycc subscription rm <id> [--provider P]")
					}
					provider, err := providerFlagValue(cmd, "anthropic")
					if err != nil {
						return err
					}
					client, cleanup, err := a.dial()
					if err != nil {
						return err
					}
					defer cleanup()
					if _, err := client.RemoveSubscriptionAccount(ctx, connect.NewRequest(&v1.RemoveSubscriptionAccountRequest{Provider: provider, Id: id})); err != nil {
						return fmt.Errorf("RemoveSubscriptionAccount: %w", err)
					}
					fmt.Fprintf(cmd.Root().Writer, "removed %s account %s\n", provider, id)
					return nil
				},
			},
		},
	}
}

// providerFlagValue returns the subscription provider named by --provider,
// given either on the subcommand or before it on `ycc subscription`, or
// fallback when neither sets it.
func providerFlagValue(cmd *cli.Command, fallback string) (string, error) {
	name := fallback
	for _, c := range cmd.Lineage() {
		if c.IsSet("provider") {
			name = c.String("provider")
			break
		}
		if c.Name == "subscription" {
			break
		}
	}
	if name == "" {
		return "", nil
	}
	switch p := subscriptionProvider(name); p {
	case "anthropic", "openai", "gemini":
		return p, nil
	}
	return "", fmt.Errorf("unknown provider %q (want anthropic, openai, or google)", name)
}

// subscriptionProvider maps the login command's provider name to the
// subscription provider id.
func subscriptionProvider(name string) string {
	if name == "google" {
		return "gemini"
	}
	return name
}

// renderSubscriptions prints one row per account, with its 7-day usage when a
// usage report covers it.
func renderSubscriptions(out io.Writer, accounts []*v1.SubscriptionAccount, usage []*v1.SubscriptionUsageAccount) {
	if len(accounts) == 0 {
		fmt.Fprintln(out, "No subscription accounts. Add one with `ycc login anthropic`.")
		return
	}
	sevenDay := map[string]string{}
	for _, u := range usage {
		if pct, ok := sevenDayUsed(u); ok {
			sevenDay[u.GetProvider()+":"+u.GetAccountId()] = fmt.Sprintf("%.0f%%", pct)
		}
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROVIDER\tID\tLABEL\tSTATUS\tPRI\t7D USED\tSOFT\tHARD\tSESSIONS")
	for _, a := range accounts {
		label := a.GetLabel()
		switch {
		case label == "":
			label = a.GetEmail()
		case a.GetEmail() != "":
			label += " <" + a.GetEmail() + ">"
		}
		used := sevenDay[a.GetProvider()+":"+a.GetId()]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%d\n", a.GetProvider(), a.GetId(), orDash(label),
			subscriptionStatus(a), a.GetPriority(), orDash(used), limitLabel(a.GetSoftLimit()), limitLabel(a.GetHardLimit()), a.GetActiveLeases())
	}
	tw.Flush()
}

// sevenDayUsed returns a report's overall 7-day utilization.
func sevenDayUsed(u *v1.SubscriptionUsageAccount) (float64, bool) {
	for _, w := range u.GetWindows() {
		if w.GetId() == "seven_day" {
			return w.GetUsedPercent(), true
		}
	}
	for _, w := range u.GetWindows() {
		if w.GetWindowSeconds() >= 6*86400 {
			return w.GetUsedPercent(), true
		}
	}
	return 0, false
}

func subscriptionStatus(a *v1.SubscriptionAccount) string {
	switch a.GetPoolStatus() {
	case "cooldown":
		if t := a.GetCooldownUntilUnix(); t > 0 {
			return "cooldown until " + time.Unix(t, 0).Local().Format("15:04")
		}
	case "auth_failed":
		return "needs reconnect"
	case "soft_limit":
		return "at soft limit"
	case "hard_limit":
		return "at hard limit"
	case "no_credentials":
		return "not logged in"
	}
	return orDash(a.GetPoolStatus())
}

func limitLabel(pct float64) string {
	if pct <= 0 {
		return "-"
	}
	return fmt.Sprintf("%g%%", pct)
}
