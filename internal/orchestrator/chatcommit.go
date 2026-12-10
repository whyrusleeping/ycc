package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/tools"
)

// pushTimeout bounds the push that follows a chat commit under commit+push.
const pushTimeout = 2 * time.Minute

// chatFinishGuidance tells a chat agent what to do with finished work under the
// project's [chat] finished_work policy (spec §9). Commit scoping and task
// finalization details live on the commit tool schema.
func chatFinishGuidance(policy string) string {
	const guard = "Do not commit partial, exploratory, or unverified work, or work the user asked you to hold."
	switch policy {
	case docs.ChatAsk:
		return "Finished work: this project asks before committing. When a change is complete and verified, ask " +
			"with ask_user whether to commit it (options such as \"Commit\" and \"Leave uncommitted\") unless the " +
			"user already said; never end on a prose \"should I commit?\". Commit only after a yes. " + guard
	case docs.ChatCommitPush:
		return "Finished work: commit and push it. When a change the user asked for is complete and verified, " +
			"call commit before your final reply (it also pushes the current branch); do not ask whether to commit. " +
			"Name the short sha and push result in your reply. " + guard
	default:
		return "Finished work: commit it. When a change the user asked for is complete and verified, call commit " +
			"before your final reply; do not ask whether to commit, and push only when asked. " +
			"Name the short sha in your reply. " + guard
	}
}

// chatCommitTool commits a chat session's finished work. With a task_id it
// finalizes that task like the work-mode commit tool; otherwise it commits the
// session's attributed changes. Under commit+push it then pushes.
func chatCommitTool(d *Deps, policy string) *gollama.Tool {
	desc := "Commit this session's finished, verified work to git: the files this session changed, whole, plus any named paths; a file another live session also changed is refused unless named in paths; backlog task files and memory.md take only this session's own lines. " +
		"Pass task_id and outcome when the work completes a backlog task; that task is compacted and marked done in the same commit (do not mark it done first)."
	if policy == docs.ChatCommitPush {
		desc += " The project's policy then pushes the current branch to its upstream."
	}
	return &gollama.Tool{
		Name:        "commit",
		Description: desc,
		Params: tools.Obj(map[string]any{
			"message": tools.StrProp("concise commit message"),
			"task_id": tools.StrProp("optional backlog task this work completes"),
			"outcome": tools.StrProp("with task_id: concise accepted outcome retained with the completed task"),
			"paths":   tools.StrArrProp("optional extra files to commit whole (workspace-relative; a directory takes the changed files under it), including a file another live session also changed"),
		}, "message"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			msg, _ := tools.GetString(params, "message")
			id, _ := tools.GetString(params, "task_id")
			outcome, _ := tools.GetString(params, "outcome")
			paths := tools.GetStringSlice(params, "paths")
			if strings.TrimSpace(msg) == "" {
				return tools.ErrResult("commit: a message is required"), nil
			}
			var sha string
			var notes []string
			var err error
			if strings.TrimSpace(id) != "" {
				if strings.TrimSpace(outcome) == "" {
					return tools.ErrResult("commit: an outcome is required with task_id"), nil
				}
				sha, notes, err = finalizeTask(ctx, d, id, msg, outcome, paths)
			} else if sha, notes, err = commitSessionChanges(ctx, d, msg, paths); err == nil && sha == "" {
				out := "nothing committed: this session has no uncommitted changes"
				for _, note := range notes {
					out += "\n- " + note
				}
				return tools.OkResult(out), nil
			} else if err == nil {
				// Any commit completes the session's work, so it also clears
				// the session notice (spec §7.3).
				notes = append(notes, d.workDone("")...)
			}
			if err != nil {
				return tools.ErrResult("commit: %v", err), nil
			}
			out := "committed " + sha
			for _, note := range notes {
				out += "\n- " + note
			}
			if policy == docs.ChatCommitPush {
				if pushed, err := pushCurrentBranch(ctx, d); err != nil {
					out += "\n- not pushed: " + err.Error()
				} else {
					out += "\n- pushed: " + pushed
				}
			}
			return tools.OkResult(out), nil
		},
	}
}

// commitSessionChanges commits the session's attributed changes (plus paths)
// with no task bookkeeping and records commit_made. An empty sha with no
// error means nothing changed beyond named directories, which notes report.
func commitSessionChanges(ctx context.Context, d *Deps, message string, paths []string) (string, []string, error) {
	if err := finalizationCanProceed(ctx, d); err != nil {
		return "", nil, err
	}
	release, err := d.gitSection(ctx)
	if err != nil {
		return "", nil, err
	}
	paths = normalizePaths(paths)
	changes, err := d.sessionChangeset(paths...)
	if err != nil {
		release()
		return "", nil, fmt.Errorf("unsafe changeset: %w", err)
	}
	if strings.TrimSpace(changes.Diff) == "" {
		release()
		empty := ""
		if len(changes.EmptyDirs) > 0 {
			empty = fmt.Sprintf("%s (%d): %s", emptyDirsLabel, len(changes.EmptyDirs), boundedPathList(changes.EmptyDirs, 1024))
		}
		if len(changes.Unattributed) > 0 {
			return "", nil, fmt.Errorf("nothing to commit: this session has no attributed uncommitted changes; these changed paths are unattributed, "+
				"because a shell changed them while another session's shell also ran, so name any that are this session's work in paths (%d): %s%s",
				len(changes.Unattributed), boundedPathList(changes.Unattributed, 1024), prefixed(". ", empty))
		}
		if len(changes.Untouched) > 0 {
			return "", nil, fmt.Errorf("nothing to commit: this session has no uncommitted changes; backlog/memory changes it did not make are left out, so name any to commit in paths (%d): %s%s",
				len(changes.Untouched), boundedPathList(changes.Untouched, 1024), prefixed(". ", empty))
		}
		if empty != "" {
			// Naming only directories with nothing changed under them is a
			// no-op, reported rather than refused.
			return "", []string{empty}, nil
		}
		return "", nil, fmt.Errorf("nothing to commit: this session has no uncommitted changes")
	}
	if err := d.refuseLiveShared(changes, paths); err != nil {
		release()
		return "", nil, err
	}
	sha, err := d.Repo.Commit(changes, message)
	if err == nil {
		d.releaseCommittedClaims(changes.Recovery())
	}
	release()
	if err != nil {
		return "", nil, err
	}
	notes := changesetNotes(changes)
	// No reviewer saw this changeset, so name what attribution only inferred.
	if len(changes.Unclaimed) > 0 {
		notes = append(notes, fmt.Sprintf("included without a file-tool write from this session (shell output, backlog writes, or another writer; tell the user if any are not this session's work) (%d): %s",
			len(changes.Unclaimed), boundedPathList(changes.Unclaimed, 1024)))
	}
	if err := emitDurable(ctx, d.Emitter, event.CommitMade, map[string]any{
		"sha": sha, "message": message, "finalization_id": changes.ID,
	}); err != nil {
		notes = append(notes, "the commit succeeded but recording it in the session log failed: "+err.Error())
	}
	return sha, notes, nil
}

// commitBookkeeping commits only this session's own line changes to backlog
// task files and memory.md, so sessions without a commit tool (watch runs) do
// not leave them for a later commit to sweep in. It returns "" when there was
// nothing to commit.
func commitBookkeeping(ctx context.Context, d *Deps, message string) (string, error) {
	if d.Repo == nil || d.Ownership == nil || d.CoordinatorToken.Scope() == "" {
		return "", nil
	}
	if err := finalizationCanProceed(ctx, d); err != nil {
		return "", err
	}
	release, err := d.gitSection(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	changes, err := d.bookkeepingChangeset()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(changes.Diff) == "" {
		return "", nil
	}
	sha, err := d.Repo.Commit(changes, message)
	if err != nil {
		return "", err
	}
	if err := emitDurable(ctx, d.Emitter, event.CommitMade, map[string]any{
		"sha": sha, "message": message, "finalization_id": changes.ID,
	}); err != nil {
		return sha, fmt.Errorf("commit %s succeeded but recording it in the session log failed: %w", sha, err)
	}
	return sha, nil
}

// pushCurrentBranch pushes only the current branch to its upstream and returns
// git's summary.
func pushCurrentBranch(ctx context.Context, d *Deps) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	out, err := d.Repo.PushUpstream(ctx)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("git push timed out after %s", pushTimeout)
		}
		return "", fmt.Errorf("%s", truncate(err.Error(), 600))
	}
	if out == "" {
		out = "up to date"
	}
	return truncate(out, 600), nil
}

// prefixed is s after prefix, or empty when s is.
func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}
