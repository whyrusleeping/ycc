package engine

// This file implements "resume = replay": reconstructing a
// coordinator loop's conversation history from a session's persisted event log so
// a finished/idle session can be re-opened and continued on the SAME log.
//
// Known lossy edge, explicitly documented as unsupported: image/PDF bytes are
// NOT restored on replay. Tool results retain only counts; user picture messages
// retain metadata and replay as text with an explicit attachment-loss marker.
// This is an accepted limitation.
//
// No-tool output-truncated turns are transcript/usage evidence, not continuation
// history. Older logs' implicit retry stubs/nudges are likewise unnecessary: the
// following successful turn answers the same pending user/tool input.

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
)

// toolIDInvalid matches any character Anthropic rejects in a tool_use id. The
// native /v1/messages API requires tool_use ids (and the tool_result tool_use_id
// that references them) to match ^[a-zA-Z0-9_-]+$. Other backends (and some
// gateways/local models) emit ids with other characters — or none at all — which
// the original backend accepted but Anthropic rejects with a 400 on resume. We
// canonicalize ids on replay so a reopened session is valid regardless of which
// backend originally produced them.
var toolIDInvalid = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// DanglingToolResult is the synthetic tool result ReplayHistory inserts for a
// tool call that never recorded a result. Session reopen replaces it in place
// when it restores a still-unanswered ask_user question and later receives the
// user's real answer.
const DanglingToolResult = "(no result recorded; session was reopened)"

// ReplayHistory reconstructs the coordinator agent loop's conversation history
// from a session's events, in order: user inputs, the coordinator's assistant
// turns (with thinking blocks + tool calls), and tool results. Subagent activity
// (actor implementer/reviewer:*) and non-conversational events are ignored — the
// reconstructed history is the COORDINATOR's view, mirroring what Loop builds
// live. Dangling tool calls (a tool_call with no recorded tool_result, e.g. a
// session reopened mid-turn or closed with an ask_user pending) get a synthetic
// tool result inserted immediately after their assistant turn — wherever that
// turn sits in the transcript, not only at the tail — so the conversation stays
// valid for the next turn (Anthropic/OpenAI require every tool_use to be
// answered by the immediately following message).
func ReplayHistory(events []event.Event) []gollama.Message {
	return ReplayHistoryReconciled(events, nil)
}

// ReplayHistoryReconciled is ReplayHistory for a reopen that reconciled some
// unfinished jobs itself (docs/design/daemon-restart.md §3): a supervised job
// that survived the restart, or whose downtime finish or loss the reopen
// records and delivers, gets no lost-on-restart note. Jobs not in reconciled
// keep the legacy note.
func ReplayHistoryReconciled(events []event.Event, reconciled map[string]bool) []gollama.Message {
	var history []gollama.Message
	// assistantIdx is the index in history of the current coordinator assistant
	// message that subsequent coordinator tool_calls attach to (-1 if none yet).
	assistantIdx := -1
	// answered records tool_call ids that have a matching tool_result, so we can
	// repair any dangling calls at the end.
	answered := map[string]bool{}
	// canon maps a raw recorded tool-call id to a canonical, Anthropic-valid id.
	// Ids that are empty or contain characters outside ^[a-zA-Z0-9_-]+$ are
	// rewritten to a unique "call_N"; ids already valid are kept as-is. The map
	// keys on the raw id so repeated references to the same raw id are stable.
	idMap := map[string]string{}
	usedIDs := map[string]bool{}
	canon := func(raw string) string {
		if c, ok := idMap[raw]; ok {
			return c
		}
		c := raw
		if c == "" || toolIDInvalid.MatchString(c) || usedIDs[c] {
			for n := len(idMap); ; n++ {
				c = fmt.Sprintf("call_%d", n)
				if !usedIDs[c] {
					break
				}
			}
		}
		idMap[raw] = c
		usedIDs[c] = true
		return c
	}

	// pending is a FIFO queue of canonical tool-call ids awaiting a tool_result,
	// in emission order. Tool results pair to calls by id when the id was recorded,
	// otherwise POSITIONALLY: older logs (before the loop recorded an "id" on
	// tool_result events) omit it, leaving an empty tool_use_id that Anthropic
	// rejects. The live loop emits each ToolResult immediately after its ToolCall,
	// so the FIFO order is exact and lets us recover the correct pairing.
	canonByRaw := map[string]string{} // raw call id -> canonical (for id-based match)
	var pending []string
	popPending := func(id string) {
		for i, p := range pending {
			if p == id {
				pending = append(pending[:i], pending[i+1:]...)
				return
			}
		}
	}

	// repairDangling appends a synthetic tool result for every unanswered
	// tool_call on the CURRENT assistant message. It runs before any new
	// user/assistant message is appended and once more at the end of replay, so
	// a dangling tool_use is repaired in place wherever it occurs — not just at
	// the tail. This matters when a session is closed with a question pending,
	// reopened (the model re-asks, appending new turns), and closed unanswered
	// again: the original dangling tool_use is then mid-transcript, and
	// Anthropic rejects the whole conversation with a 400 unless a tool_result
	// immediately follows it.
	repairDangling := func() {
		if assistantIdx < 0 {
			return
		}
		for _, call := range history[assistantIdx].ToolCalls {
			if answered[call.ID] {
				continue
			}
			history = append(history, gollama.Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Content:    DanglingToolResult,
			})
			answered[call.ID] = true
			popPending(call.ID)
		}
	}

	// lostJobs tracks background jobs whose start was recorded but whose finish
	// was not (docs/design/async-jobs.md): jobs do not survive a daemon
	// restart, so on reopen we synthesize a "(job lost: daemon restarted)" note
	// to keep histories valid. Both a recorded job_finished and a job_notified
	// (its report already injected) clear the entry.
	lostJobs := map[string]string{} // id -> label
	var lostOrder []string

	// deferredUser buffers user-role injections (job_notified,
	// user_input_delivered, budget halt) that were recorded at a MID-BATCH
	// checkpoint — while the current assistant turn still has unanswered tool
	// calls. The live loop defers Posting such messages until the whole batch is
	// answered (a user message between two tool results splits the tool_result
	// blocks Anthropic requires immediately after their tool_use message);
	// replay mirrors that by buffering here and flushing once the batch's
	// results are all in (or at the next message boundary).
	var deferredUser []string
	flushDeferred := func() {
		if len(deferredUser) == 0 {
			return
		}
		for _, t := range deferredUser {
			history = append(history, gollama.Message{Role: "user", Content: t})
		}
		deferredUser = nil
		assistantIdx = -1
	}

	// expectedCalls/seenCalls track the current coordinator turn's tool-call
	// batch. The live loop emits tool_call events one at a time as it dispatches,
	// so at a mid-batch checkpoint the LATER calls of the same turn have not
	// appeared in the log yet — pending ids alone cannot tell an open batch from
	// a finished one. model_turn records the turn's total tool_calls count, which
	// lets replay know whether the batch is still open at any log position.
	// (Logs from before that count was recorded read it as 0, degrading to the
	// pending-only heuristic.)
	expectedCalls, seenCalls := 0, 0
	batchOpen := func() bool {
		return assistantIdx >= 0 && (len(pending) > 0 || seenCalls < expectedCalls)
	}

	for _, ev := range events {
		switch ev.Type {
		case event.LoopContinuation:
			// Startup-only synthetic context follows the opening user input. Keep
			// it on replay without presenting the prior report as new user intent.
			if text := str(ev.Data, "text"); text != "" {
				history = append(history, gollama.Message{Role: "user", Content: text})
			}
		case event.ContextViewChanged:
			// A rollover selects a new model view; it does not remove any earlier
			// events. Reset all conversation-local pairing state so subsequent events
			// extend exactly the durably selected summary rather than the old view.
			if summary := str(ev.Data, "summary"); summary != "" {
				history = []gollama.Message{{Role: "user", Content: summary}}
				assistantIdx = -1
				answered = map[string]bool{}
				idMap = map[string]string{}
				usedIDs = map[string]bool{}
				canonByRaw = map[string]string{}
				pending = nil
				deferredUser = nil
				expectedCalls, seenCalls = 0, 0
			}
		case event.UserInput:
			// All user inputs belong to the coordinator conversation regardless of
			// actor (they are emitted as actor "user").
			//
			// A queued mid-run echo (queued:true) has NOT yet entered the
			// conversation at this position: the matching user_input_delivered event
			// appends it at the real delivery point. Skip it here. A queued echo with
			// no delivery (the session was stopped mid-run before the next checkpoint)
			// is deliberately absent from replayed history — it never reached the
			// model, so the reconstructed conversation matches what the model saw.
			if boolv(ev.Data, "queued") {
				continue
			}
			repairDangling()
			flushDeferred()
			history = append(history, gollama.Message{Role: "user", Content: ReplayUserText(ev.Data)})
			assistantIdx = -1
		case event.UserInputDelivered:
			// A queued mid-run input entering the conversation at its safe checkpoint:
			// append it exactly where the live loop Posted it so the
			// replayed history matches what the model saw, and reset turn state like
			// a normal user input. Delivered at a MID-BATCH checkpoint (the current
			// assistant turn's tool-call batch is still open), the live loop defers
			// the Post to the batch end — buffer it to match. Image bytes are not
			// persisted, so replay supplies an explicit attachment-loss marker.
			if batchOpen() {
				deferredUser = append(deferredUser, ReplayUserText(ev.Data))
				continue
			}
			repairDangling()
			history = append(history, gollama.Message{Role: "user", Content: ReplayUserText(ev.Data)})
			assistantIdx = -1
		case event.ModelTurn:
			if ev.Actor != "coordinator" {
				continue // subagent turn — not part of the coordinator history
			}
			// Refusals and no-tool truncations never answer the pending input in
			// live history. Keep them as transcript evidence only on reopen too.
			if intv(ev.Data, "tool_calls") == 0 && (isRefusalStop(str(ev.Data, "stop_reason")) || boolv(ev.Data, "truncated")) {
				continue
			}
			// Repair any dangling tool calls on the previous assistant turn before
			// starting a new one (e.g. an ask_user that was never answered because
			// the session closed, followed on reopen by the model re-asking), then
			// deliver any mid-batch user injections deferred from that turn.
			repairDangling()
			flushDeferred()
			truncated := boolv(ev.Data, "truncated")
			text := str(ev.Data, "text")
			// A truncated tool-call turn may carry unsigned/incomplete reasoning;
			// drop it while retaining tool calls/results, matching live history.
			var blocks []gollama.ThinkingBlock
			if !truncated {
				// Drop empty, unreplayable "thinking" blocks recorded by older
				// logs (matches the live loop's sanitize) so reopen doesn't 400.
				blocks = sanitizeThinkingBlocks(parseThinkingBlocks(ev.Data["thinking_blocks"]))
			}
			history = append(history, gollama.Message{
				Role:           "assistant",
				Content:        text,
				ThinkingBlocks: blocks,
			})
			assistantIdx = len(history) - 1
			expectedCalls = intv(ev.Data, "tool_calls")
			seenCalls = 0
		case event.ToolCall:
			if ev.Actor != "coordinator" {
				continue
			}
			if assistantIdx < 0 {
				continue // orphan tool call with no preceding assistant message
			}
			rawID := str(ev.Data, "id")
			id := canon(rawID)
			canonByRaw[rawID] = id
			pending = append(pending, id)
			seenCalls++
			call := gollama.ToolCall{
				ID:   id,
				Type: "function",
				Function: gollama.ToolCallFunction{
					Name:      str(ev.Data, "name"),
					Arguments: str(ev.Data, "args"),
				},
				ThoughtSignature: str(ev.Data, "thought_signature"),
			}
			history[assistantIdx].ToolCalls = append(history[assistantIdx].ToolCalls, call)
		case event.ToolResult:
			if ev.Actor != "coordinator" {
				continue
			}
			// Resolve the call this result answers. Prefer an id match when the
			// result recorded one and it maps to a known call; otherwise fall back
			// to the oldest unanswered call (positional FIFO), which recovers the
			// pairing for legacy logs that omitted the tool_result id.
			rawID := str(ev.Data, "id")
			var id string
			if rawID != "" {
				if c, ok := canonByRaw[rawID]; ok {
					id = c
				}
			}
			if id == "" && len(pending) > 0 {
				id = pending[0]
			}
			if id == "" {
				// Orphan result with no pending call (shouldn't happen in practice):
				// mint a valid id so the message is at least well-formed.
				id = canon(rawID)
			}
			if answered[id] {
				// The call was already answered (e.g. a synthetic repair was inserted
				// at a message boundary before this late result appeared). A second
				// tool_result for the same tool_use_id would itself be rejected by
				// the API, so drop the late one.
				continue
			}
			popPending(id)
			answered[id] = true
			delivered := str(ev.Data, "result")
			if _, recorded := ev.Data["delivered_result"]; recorded {
				delivered = str(ev.Data, "delivered_result")
			}
			// Logs from before the cap may hold a result too large to send again.
			isError, _ := ev.Data["error"].(bool)
			delivered = boundToolResult(delivered, isError)
			history = append(history, gollama.Message{Role: "tool", ToolCallID: id, Content: delivered})
			// Batch complete: every tool call on the current assistant turn is
			// answered, so any deferred mid-batch user injections land here —
			// exactly where the live loop Posts them.
			if !batchOpen() {
				flushDeferred()
			}
		case event.JobStarted:
			id := str(ev.Data, "id")
			if id == "" {
				continue
			}
			if _, seen := lostJobs[id]; !seen {
				lostOrder = append(lostOrder, id)
			}
			lostJobs[id] = str(ev.Data, "label")
		case event.JobFinished, event.JobClaimed:
			// The job reached a terminal state before the log ended, so it is not
			// lost. A durable claim carries the same terminal evidence as finish: it
			// may win the race with the worker's job_finished emission after wait has
			// already returned the report in its tool result.
			delete(lostJobs, str(ev.Data, "id"))
		case event.JobNotified:
			// A finished-job final report injected at a Steer checkpoint as a
			// user-role message (docs/design/async-jobs.md): append it exactly
			// where the live loop Posted it and reset turn state like a user input.
			// Recorded at a MID-BATCH checkpoint (the current turn's tool-call
			// batch is still open), the live loop defers the Post to the batch
			// end — buffer it to match.
			delete(lostJobs, str(ev.Data, "id"))
			if batchOpen() {
				deferredUser = append(deferredUser, str(ev.Data, "text"))
				continue
			}
			repairDangling()
			history = append(history, gollama.Message{Role: "user", Content: str(ev.Data, "text")})
			assistantIdx = -1
		case event.PlanOnlyDelivered, event.CoordinationNotice, event.RestartContext, event.TimeNote:
			// The plan-only note and coordination notices enter at a Steer
			// checkpoint like job_notified, with the same mid-batch deferral. A
			// restart's context note is only recorded where no batch is open.
			text := str(ev.Data, "text")
			if text == "" {
				continue
			}
			if batchOpen() {
				deferredUser = append(deferredUser, text)
				continue
			}
			repairDangling()
			history = append(history, gollama.Message{Role: "user", Content: text})
			assistantIdx = -1
		case event.BudgetExceeded:
			// A graceful spend-guard halt injects a wrap-up
			// instruction as a USER-actor budget_exceeded event carrying "text".
			// Reconstruct it as a user message exactly like job_notified so the
			// reopened history keeps user/assistant alternation. The "continue"
			// (confirmed) variant is emitted as a coordinator-actor event with no
			// "text" and is ignored here.
			if ev.Actor != "user" {
				continue
			}
			text := str(ev.Data, "text")
			if text == "" {
				continue
			}
			// Same mid-batch deferral as job_notified: the budget halt is
			// delivered at a Steer checkpoint, which can fall between two tool
			// results of one assistant turn.
			if batchOpen() {
				deferredUser = append(deferredUser, text)
				continue
			}
			repairDangling()
			history = append(history, gollama.Message{Role: "user", Content: text})
			assistantIdx = -1
		}
	}

	// Repair dangling tool calls on the trailing assistant message: any tool_call
	// id that never saw a matching tool_result gets a synthetic result so the
	// reconstructed conversation is valid for the next turn. (Mid-transcript
	// dangling calls were already repaired at message boundaries above.) Then
	// deliver any still-buffered mid-batch injections after those repairs.
	repairDangling()
	flushDeferred()

	// Synthesize a lost-job note for any background job that started but never
	// finished before the log ended: jobs do not
	// survive a daemon restart. Delivered as a user-role message so the model
	// knows those jobs are gone. Merge into a trailing user message when present
	// so we never place two consecutive user turns.
	if len(lostOrder) > 0 {
		var parts []string
		for _, id := range lostOrder {
			if _, ok := lostJobs[id]; !ok || reconciled[id] {
				continue
			}
			label := lostJobs[id]
			note := fmt.Sprintf("[job %s lost: daemon restarted]", id)
			if strings.TrimSpace(label) != "" {
				note += " " + label
			}
			parts = append(parts, note)
		}
		if len(parts) > 0 {
			text := strings.Join(parts, "\n")
			if n := len(history); n > 0 && history[n-1].Role == "user" {
				history[n-1].Content += "\n\n" + text
			} else {
				history = append(history, gollama.Message{Role: "user", Content: text})
			}
		}
	}

	return history
}

// RestoreJobs reconstructs discoverable, repeatable job evidence from durable
// lifecycle events. In-flight jobs cannot survive reopen and become terminal
// lost jobs; restored ids remain reserved so newly started work cannot collide.
func RestoreJobs(events []event.Event) *jobs.Registry {
	return FinalizeRestoredJobs(RestoreJobEntries(events), events)
}

// RestoreJobEntries reconstructs each job's durable state from the log in
// start order. A job with no terminal evidence keeps status Running, for
// reopen reconciliation to resolve before FinalizeRestoredJobs.
func RestoreJobEntries(events []event.Event) []jobs.Restored {
	var restored []jobs.Restored
	byID := make(map[string]int)
	finished := make(map[string]bool)
	for _, ev := range events {
		switch ev.Type {
		case event.JobStarted:
			id := str(ev.Data, "id")
			if id == "" {
				continue
			}
			if _, exists := byID[id]; exists {
				continue
			}
			byID[id] = len(restored)
			restored = append(restored, jobs.Restored{ID: id, Kind: str(ev.Data, "kind"),
				Label: str(ev.Data, "label"), Owner: ev.Actor, Status: jobs.Running,
				Mutates: boolv(ev.Data, "mutates"), Started: ev.TS,
				Supervised: boolv(ev.Data, "supervised"), OutputFile: str(ev.Data, "output_file")})
		case event.SubagentSpawned:
			if idx, ok := byID[str(ev.Data, "job_id")]; ok && boolv(ev.Data, "mutating") {
				restored[idx].Mutates = true
			}
		case event.JobHandedOff:
			if idx, ok := byID[str(ev.Data, "id")]; ok {
				restored[idx].Owner = str(ev.Data, "owner")
				restored[idx].Purpose = str(ev.Data, "purpose")
				restored[idx].Delivery = str(ev.Data, "delivery")
			}
		case event.JobFinished:
			id := str(ev.Data, "id")
			idx, ok := byID[id]
			if !ok || id == "" {
				continue
			}
			status, ok := terminalJobStatus(ev.Data)
			if !ok {
				status = jobs.Failed
			}
			restoreTerminalReport(&restored[idx], ev, status, str(ev.Data, "tail"))
			finished[id] = true
			if str(ev.Data, "delivery") == "owner_gone" {
				// A reopen recorded this outcome of a dead subagent's job for
				// nobody (tools.OwnerGoneDelivery).
				restored[idx].Notified = true
			}
		case event.JobClaimed, event.JobNotified:
			id := str(ev.Data, "id")
			idx, ok := byID[id]
			if !ok || id == "" {
				continue
			}
			restored[idx].Notified = true
			// Finish normally wins this projection. If the daemon stopped after a
			// wait/checkpoint durably claimed the terminal report but before the
			// worker emitted job_finished, the claim/notification is itself enough
			// to restore repeatable terminal evidence.
			if finished[id] {
				continue
			}
			status, terminal := terminalJobStatus(ev.Data)
			if !terminal { // legacy job_claimed events carried only id + reason
				continue
			}
			result, present := ev.Data["result"].(string)
			if !present && ev.Type == event.JobNotified {
				result = legacyNotificationResult(ev.Data)
			}
			restoreTerminalReport(&restored[idx], ev, status, result)
		}
	}
	return restored
}

// FinalizeRestoredJobs builds the restored registry. A job still Running that
// reconciliation did not restore as live is lost, as no direct child survives
// a reopen.
func FinalizeRestoredJobs(restored []jobs.Restored, events []event.Event) *jobs.Registry {
	for i := range restored {
		if restored[i].Status == jobs.Running && !restored[i].Live {
			restored[i].Status = jobs.Lost
			restored[i].Result = "job lost: daemon restarted"
			// ReplayHistory has already synthesized the one lost-on-restart note.
			// Suppress a second automatic notification from the restored registry.
			restored[i].Notified = true
			if restored[i].Finished.IsZero() && len(events) > 0 {
				restored[i].Finished = events[len(events)-1].TS
			}
		}
	}
	return jobs.NewRestored(restored)
}

func terminalJobStatus(data map[string]any) (jobs.Status, bool) {
	status := jobs.Status(str(data, "status"))
	switch status {
	case jobs.Done, jobs.Failed, jobs.Killed, jobs.Lost:
		return status, true
	default:
		return "", false
	}
}

func restoreTerminalReport(dst *jobs.Restored, ev event.Event, status jobs.Status, result string) {
	if kind := str(ev.Data, "kind"); kind != "" {
		dst.Kind = kind
	}
	if label := str(ev.Data, "label"); label != "" {
		dst.Label = label
	}
	dst.Status = status
	dst.Result = result
	dst.Finished = ev.TS
	dst.Recorded = true
	// Only a recorded runtime is trusted: the event's own time can be a
	// reopen's reconciliation rather than the job's end.
	switch ms := ev.Data["elapsed_ms"].(type) {
	case float64:
		dst.Elapsed = time.Duration(ms) * time.Millisecond
	case int64:
		dst.Elapsed = time.Duration(ms) * time.Millisecond
	case int:
		dst.Elapsed = time.Duration(ms) * time.Millisecond
	}
}

// Before job_notified carried an explicit raw result, its text held the formatted
// report. Recover the body when its header fields are present; otherwise retain
// the whole notification as the best available terminal evidence.
func legacyNotificationResult(data map[string]any) string {
	text := str(data, "text")
	head := fmt.Sprintf("[job %s %s] %s", str(data, "id"), str(data, "status"), str(data, "label"))
	if text == head {
		return ""
	}
	if strings.HasPrefix(text, head+"\n") {
		return strings.TrimPrefix(text, head+"\n")
	}
	return text
}

// ReplayUserText is the model text of a recorded user message: its text plus
// a note for picture attachments, whose bytes are not replayed.
func ReplayUserText(data map[string]any) string {
	text := str(data, "text")
	count := 0
	switch images := data["images"].(type) {
	case []any:
		count = len(images)
	case []map[string]any:
		count = len(images)
	}
	if count == 0 {
		return text
	}
	note := fmt.Sprintf("[The original message included %d picture attachment(s); image bytes are unavailable after session replay.]", count)
	if text == "" {
		return note
	}
	return text + "\n\n" + note
}

// parseThinkingBlocks defensively decodes the thinking_blocks field from a
// model_turn event into gollama.ThinkingBlock values. It handles both the
// freshly-emitted typed shape ([]event.ThinkingBlock) and — importantly — the
// JSON-decoded-from-disk shape ([]any of map[string]any with keys
// "thinking"/"signature"/"data").
func parseThinkingBlocks(v any) []gollama.ThinkingBlock {
	switch blocks := v.(type) {
	case []event.ThinkingBlock:
		if len(blocks) == 0 {
			return nil
		}
		out := make([]gollama.ThinkingBlock, len(blocks))
		for i, b := range blocks {
			out[i] = gollama.ThinkingBlock{Thinking: b.Thinking, Signature: b.Signature, Redacted: b.Redacted}
		}
		return out
	case []gollama.ThinkingBlock:
		return blocks
	case []any:
		var out []gollama.ThinkingBlock
		for _, e := range blocks {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			out = append(out, gollama.ThinkingBlock{
				Thinking:  strv(m, "thinking"),
				Signature: strv(m, "signature"),
				Redacted:  strv(m, "data"),
			})
		}
		return out
	default:
		return nil
	}
}

// str reads a string field from an event data map (mirrors event.str, kept local
// to the engine package).
func str(m map[string]any, k string) string { return strv(m, k) }

func strv(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[k].(string); ok {
		return s
	}
	return ""
}

// boolv reads a bool field from an event data map, defensively handling the
// JSON-decoded shape (a plain bool).
func boolv(m map[string]any, k string) bool {
	if m == nil {
		return false
	}
	b, _ := m[k].(bool)
	return b
}

// intv reads an integer field from an event data map, handling both the live
// typed shape (int) and the JSON-decoded-from-disk shape (float64). Missing or
// non-numeric values read as 0.
func intv(m map[string]any, k string) int {
	if m == nil {
		return 0
	}
	switch v := m[k].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}
