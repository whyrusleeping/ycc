package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	cli "github.com/urfave/cli/v3"

	"github.com/whyrusleeping/ycc/internal/harnessreport"
)

// problemsCommand implements `ycc problems`: the harness problem reports that
// unattended sessions filed with report_problem, read straight from the
// workspace's report file (no daemon needed).
func (a *app) problemsCommand() *cli.Command {
	return &cli.Command{
		Name:  "problems",
		Usage: "show harness problem reports filed by unattended sessions",
		Description: "Lists the reports work-loop, groom and watch sessions filed with report_problem\n" +
			"(harness, tool, credential, task, or environment friction), newest first, from\n" +
			"<workspace>/.ycc/" + harnessreport.FileName + ".",
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "days", Value: 14, Usage: "trailing window in `days` (0 = all)"},
			&cli.StringFlag{Name: "category", Usage: "only this `category` (" + strings.Join(harnessreport.Categories, ", ") + ")"},
			&cli.IntFlag{Name: "limit", Value: 50, Usage: "max reports shown (0 = all)"},
			&cli.BoolFlag{Name: "json", Usage: "print the reports as JSON lines"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Present() {
				return fmt.Errorf("unexpected argument %q (run `ycc problems --help`)", cmd.Args().First())
			}
			days, limit := int(cmd.Int("days")), int(cmd.Int("limit"))
			if days < 0 || limit < 0 {
				return fmt.Errorf("--days and --limit must not be negative")
			}
			category := strings.TrimSpace(cmd.String("category"))
			if category != "" && !harnessreport.ValidCategory(category) {
				return fmt.Errorf("--category must be one of %s", strings.Join(harnessreport.Categories, ", "))
			}
			var since time.Time
			if days > 0 {
				since = time.Now().AddDate(0, 0, -days)
			}
			reports, err := harnessreport.Read(a.workspace, since)
			if err != nil {
				return err
			}
			return renderProblems(os.Stdout, reports, category, limit, cmd.Bool("json"), harnessreport.Path(a.workspace))
		},
	}
}

// renderProblems prints reports newest first, filtered to category when set
// and capped at limit (0 = all).
func renderProblems(w io.Writer, reports []harnessreport.Report, category string, limit int, asJSON bool, path string) error {
	var shown []harnessreport.Report
	for i := len(reports) - 1; i >= 0; i-- {
		if category != "" && reports[i].Category != category {
			continue
		}
		shown = append(shown, reports[i])
	}
	total := len(shown)
	if limit > 0 && total > limit {
		shown = shown[:limit]
	}
	if asJSON {
		enc := json.NewEncoder(w)
		for _, r := range shown {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		return nil
	}
	if total == 0 {
		fmt.Fprintf(w, "no harness problem reports (%s)\n", path)
		return nil
	}
	fmt.Fprintf(w, "%s, newest first (%s)\n", harnessreport.CountLine(shown), path)
	for _, r := range shown {
		fmt.Fprintf(w, "\n%s  %s  %s", r.Time.Local().Format("2006-01-02 15:04"), r.Category, r.SessionID)
		if r.Origin != "" {
			fmt.Fprintf(w, " (%s)", r.Origin)
		}
		if r.TaskID != "" {
			fmt.Fprintf(w, "  task %s", r.TaskID)
		}
		if r.ToolName != "" {
			fmt.Fprintf(w, "  tool %s", r.ToolName)
		}
		fmt.Fprintf(w, "\n  %s\n", r.Summary)
		if r.Details != "" {
			for _, line := range strings.Split(r.Details, "\n") {
				fmt.Fprintf(w, "    %s\n", line)
			}
		}
	}
	if total > len(shown) {
		fmt.Fprintf(w, "\n… %d older reports not shown (raise --limit)\n", total-len(shown))
	}
	return nil
}
