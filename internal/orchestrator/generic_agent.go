package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/sandbox"
	"github.com/whyrusleeping/ycc/internal/tools"
	"github.com/whyrusleeping/ycc/internal/workspacelease"
)

const genericAgentSystem = `You are a general-purpose read-only subagent helping another coding agent. Carry out the
prompt independently and return a concise, self-contained answer for the parent agent. Inspect the workspace as
needed, but do not modify files, git state, or durable project state. You may run read-only searches, builds, and
tests. Do not ask the user questions; state any uncertainty or missing information in your answer.`

const genericCodingAgentSystem = `You are a general-purpose coding subagent helping another coding agent. Carry out
the prompt independently in the current workspace. You may inspect and edit files and run commands, but stay tightly
within the requested scope and do not commit unless the prompt explicitly asks you to. Return a concise,
self-contained report of changes, findings, and verification for the parent agent. Do not ask the user questions;
state blockers or missing decisions in your report.`

func genericReadOnlyEnforced() bool { return sandbox.Available() != sandbox.None }

// ModelCatalogEntry contains only the public, delegation-relevant parts of a
// logical model's configuration. Endpoint and credential details never enter it.
type ModelCatalogEntry struct {
	Name, Backend, Model, Auth, Notes string
	Modalities                        []string
	ContextWindow                     int
	Thinking, Effort                  string
	Priced                            bool
	PriceInput, PriceOutput           float64
	PriceInputKnown, PriceOutputKnown bool
}

func compactField(s string) string { return strings.Join(strings.Fields(s), " ") }

func catalogLine(m ModelCatalogEntry) string {
	identity := compactField(m.Backend) + "/" + compactField(m.Model)
	if m.Auth == "oauth" {
		identity += " (subscription)"
	}
	ctx := "ctx unknown"
	if m.ContextWindow > 0 {
		ctx = fmt.Sprintf("ctx %d", m.ContextWindow)
	}
	reasoning := "off"
	if m.Thinking != "" {
		reasoning = compactField(m.Thinking) + "/" + compactField(m.Effort)
	}
	price := "price unknown"
	if m.Priced {
		in, out := "unknown", "unknown"
		if m.PriceInputKnown {
			in = fmt.Sprintf("$%g", m.PriceInput)
		}
		if m.PriceOutputKnown {
			out = fmt.Sprintf("$%g", m.PriceOutput)
		}
		price = in + "/" + out + " per Mtok in/out"
	}
	modalities := "modalities unknown"
	if len(m.Modalities) > 0 {
		parts := make([]string, len(m.Modalities))
		for i, v := range m.Modalities {
			parts[i] = compactField(v)
		}
		modalities = "modalities " + strings.Join(parts, ",")
	}
	line := fmt.Sprintf("%s: %s; %s; reasoning %s; %s; %s", compactField(m.Name), identity, ctx, reasoning, price, modalities)
	if note := []rune(compactField(m.Notes)); len(note) > 0 {
		if len(note) > 160 {
			note = append(note[:159], '…')
		}
		line += "; operator note: " + fmt.Sprintf("%q", string(note))
	}
	return line
}

func genericModelProp(d *Deps) map[string]any {
	p := tools.StrProp("configured logical model to use for this agent")
	if d.AgentModels == nil {
		return p
	}
	models := d.AgentModels()
	if len(models) == 0 {
		p["description"] = "No enabled logical models at tool creation; spawn validation uses the live registry."
		return p
	}
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = m.Name
	}
	p["enum"] = names
	const maxDescription = 2500
	const maxDetails = 16
	const header = "Enabled models at tool creation (spawn validation is live; operator notes are advice):"
	var b strings.Builder
	b.WriteString(header)
	shown := 0
	for _, m := range models {
		if shown == maxDetails {
			break
		}
		line := "\n" + catalogLine(m)
		// Reserve space for the overflow indicator, even if names/notes are long.
		if b.Len()+len(line)+80 > maxDescription {
			break
		}
		b.WriteString(line)
		shown++
	}
	if omitted := len(models) - shown; omitted > 0 {
		fmt.Fprintf(&b, "\n+%d more (details omitted; names in enum)", omitted)
	}
	p["description"] = b.String()
	return p
}

func spawnAgent(d *Deps) *gollama.Tool { return spawnGenericAgent(d, false) }

func sendToAgent(d *Deps) *gollama.Tool { return sendToGenericAgent(d, false) }

// Work mode's generic agents are read-only: a mutating one would be a second
// writer outside the implementer slot, changeset attribution, and review flow.
func readOnlySpawnAgent(d *Deps) *gollama.Tool { return spawnGenericAgent(d, true) }

func readOnlySendToAgent(d *Deps) *gollama.Tool { return sendToGenericAgent(d, true) }

func genericAgentTools(d *Deps, readOnlyOnly bool) []*gollama.Tool {
	if d.DisableGenericAgents {
		return nil
	}
	if readOnlyOnly {
		return []*gollama.Tool{readOnlySpawnAgent(d), readOnlySendToAgent(d)}
	}
	return []*gollama.Tool{spawnAgent(d), sendToAgent(d)}
}

func spawnGenericAgent(d *Deps, readOnlyOnly bool) *gollama.Tool {
	description := "Start an isolated subagent on a configured model; returns agent_id and background job_id. " +
		"Default read-only; allow mutation only for coding, with disjoint files for concurrent writers. " +
		"Use the job tools for completion/output/cancellation, then send_to_agent for follow-ups."
	props := map[string]any{
		"model":    genericModelProp(d),
		"prompt":   tools.StrProp("self-contained task or question for the subagent"),
		"mutating": tools.BoolProp("allow this agent to edit the workspace; default false. Mutating agents run concurrently with other mutating work in this worktree; keep their files disjoint"),
	}
	if readOnlyOnly {
		description = "Start an isolated read-only subagent on a configured model for research or a second opinion; " +
			"returns agent_id and background job_id. It cannot edit the workspace. Use the job tools for " +
			"completion/output/cancellation, then send_to_agent for follow-ups."
		delete(props, "mutating")
	}
	return &gollama.Tool{
		Name:        "spawn_agent",
		Description: description,
		Params:      tools.Obj(props, "model", "prompt"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			if d.Jobs == nil {
				return tools.ErrResult("spawn_agent: background subagents are not available in this session"), nil
			}
			if d.ResolveAgent == nil {
				return tools.ErrResult("spawn_agent: model resolution is not available in this session"), nil
			}
			model, _ := tools.GetString(params, "model")
			prompt, _ := tools.GetString(params, "prompt")
			model, prompt = strings.TrimSpace(model), strings.TrimSpace(prompt)
			if model == "" || prompt == "" {
				return tools.ErrResult("spawn_agent: non-empty model and prompt are required"), nil
			}
			spec, err := d.ResolveAgent(model)
			if err != nil {
				return tools.ErrResult("spawn_agent: %v", err), nil
			}
			requestedMutating := tools.GetBool(params, "mutating", false)
			if requestedMutating && readOnlyOnly {
				return tools.ErrResult("spawn_agent: work-mode subagents are read-only; implement the change yourself or through the implementer, or omit mutating"), nil
			}
			planOnlyNote := ""
			if requestedMutating && d.PlanOnly() {
				// Plan only forces subagents read-only.
				requestedMutating = false
				planOnlyNote = " Plan-only mode is on, so mutating=true was ignored: the agent may inspect but not edit."
			}
			readOnly := !requestedMutating && genericReadOnlyEnforced()
			mutates := !readOnly
			concurrent := ""
			if mutates {
				concurrent = concurrentMutationNote(d)
				if !requestedMutating {
					d.Emitter.Emit(event.Narration, map[string]any{
						"msg": "secure read-only shell confinement is unavailable; generic subagent Bash will fail closed while Read and Search remain available, and the job is conservatively scheduled as mutating",
					})
				}
			}

			d.mu.Lock()
			d.genericSeq++
			agentID := fmt.Sprintf("agent_%d", d.genericSeq)
			d.mu.Unlock()
			actor := "agent:" + agentID
			var token *workspacelease.Token
			if mutates {
				token = d.mutationToken("generic agent " + agentID)
			}
			loop := newGenericAgentLoop(d, spec, actor, requestedMutating, token)
			loop.Seed(prompt)
			contextTokens := loop.ContextTokensEstimate()
			var job *jobs.Job
			var started bool
			if !mutates {
				job, started = d.Jobs.TryStartTracked("agent", agentID+" turn 1 ("+model+")", d.Emitter.Actor())
			} else {
				job, started = d.Jobs.TryStartMutatingTracked("agent", agentID+" turn 1 ("+model+")", d.Emitter.Actor())
			}
			if !started {
				retireLoop(loop)
				return tools.ErrResult("spawn_agent: session is shutting down; agent was not started"), nil
			}
			trackAgentJob(loop, job)
			h := &genericAgentHandle{id: agentID, spec: spec, loop: loop, job: job, round: 1, mutates: mutates,
				writeAccess: requestedMutating, token: token, running: true}
			d.mu.Lock()
			if d.genericAgent == nil {
				d.genericAgent = make(map[string]*genericAgentHandle)
			}
			d.genericAgent[agentID] = h
			d.mu.Unlock()

			startGenericAgentJob(d, h, job, prompt, "fresh", 1, 0, contextTokens, "")
			kind := "read-only"
			if requestedMutating {
				kind = "mutating"
			} else if mutates {
				kind = "prompt-enforced read-only"
			}
			return tools.OkResult(fmt.Sprintf("started %s subagent %s as background job %s using model %s. "+
				"Do not poll it; its report arrives automatically, or call wait([%q]) when it gates your next step. "+
				"After this turn completes, continue it with send_to_agent(agent_id=%q, prompt=..., context_mode='retain'|'fresh').%s",
				kind, agentID, job.ID(), model, job.ID(), agentID, subagentContextNote("fresh", 1, contextTokens, 0)) + planOnlyNote + concurrent), nil
		},
	}
}

func sendToGenericAgent(d *Deps, readOnlyOnly bool) *gollama.Tool {
	return &gollama.Tool{
		Name: "send_to_agent",
		Description: "Continue a finished subagent run as a new background job; refused while execution is still unwinding, " +
			"even if its job is marked killed. Retain useful context; prefer fresh after cancellation, context failure, " +
			"or obsolete history. The agent id, resolved model, tools, and access level stay fixed.",
		Params: tools.Obj(map[string]any{
			"agent_id": tools.StrProp("stable agent id returned by spawn_agent, e.g. agent_1"),
			"prompt": tools.StrProp("follow-up prompt; with fresh context, a self-contained request including relevant evidence/artifact " +
				"references, unresolved questions, and required verification; bounded to 32 KiB"),
			"context_mode": map[string]any{"type": "string", "enum": []string{"retain", "fresh"}, "description": "optional context strategy: 'retain' (default) or 'fresh'"},
		}, "agent_id", "prompt"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			if d.Jobs == nil {
				return tools.ErrResult("send_to_agent: background subagents are not available in this session"), nil
			}
			agentID, _ := tools.GetString(params, "agent_id")
			prompt, _ := tools.GetString(params, "prompt")
			agentID, prompt = strings.TrimSpace(agentID), strings.TrimSpace(prompt)
			if agentID == "" || prompt == "" {
				return tools.ErrResult("send_to_agent: non-empty agent_id and prompt are required"), nil
			}
			mode, err := revisionContextMode(params)
			if err != nil {
				return tools.ErrResult("send_to_agent: %v", err), nil
			}

			// refusal reports why h cannot take a follow-up now. Callers hold d.mu.
			refusal := func(h *genericAgentHandle) *gollama.ToolResult {
				switch {
				case h == nil:
					return tools.ErrResult("send_to_agent: no such agent %q; call spawn_agent first", agentID)
				case h.running && h.mutates:
					return tools.ErrResult("send_to_agent: mutating agent %s is still running or unwinding as %s; wait for actual completion, stop it with kill_job, or use a separate workstream", agentID, h.job.ID())
				case h.running:
					return tools.ErrResult("send_to_agent: agent %s is still running as %s; wait for it to finish before sending a follow-up", agentID, h.job.ID())
				case h.writeAccess && readOnlyOnly:
					return tools.ErrResult("send_to_agent: %s can edit the workspace, and work-mode subagents are read-only; spawn a read-only agent instead", agentID)
				case h.writeAccess && d.PlanOnly():
					return tools.ErrResult("send_to_agent: %s can edit the workspace and plan-only mode is on; spawn a read-only agent instead, or ask the user to turn plan only off", agentID)
				}
				return nil
			}

			d.mu.Lock()
			h := d.genericAgent[agentID]
			if res := refusal(h); res != nil {
				d.mu.Unlock()
				return res, nil
			}
			d.mu.Unlock()
			// A fresh loop's backend is built outside d.mu: resolving a
			// subscription credential may take a network round trip.
			var freshLoop *engine.Loop
			rolloverReason := ""
			if mode == "fresh" {
				freshLoop = newGenericAgentLoop(d, h.spec, "agent:"+h.id, h.writeAccess, h.token)
				rolloverReason = "coordinator_fresh"
			}

			d.mu.Lock()
			if res := refusal(h); res != nil {
				d.mu.Unlock()
				retireLoop(freshLoop)
				return res, nil
			}
			priorTokens := h.loop.ContextTokensEstimate()
			prevLoop := h.loop
			nextLoop := h.loop
			if freshLoop != nil {
				nextLoop = freshLoop
			}
			round := h.round + 1
			label := fmt.Sprintf("%s turn %d (%s)", agentID, round, h.spec.Name)
			var job *jobs.Job
			var started bool
			if h.mutates {
				job, started = d.Jobs.TryStartMutatingTracked("agent", label, d.Emitter.Actor())
			} else {
				job, started = d.Jobs.TryStartTracked("agent", label, d.Emitter.Actor())
			}
			if !started {
				d.mu.Unlock()
				retireLoop(freshLoop)
				return tools.ErrResult("send_to_agent: session is shutting down; follow-up was not started"), nil
			}
			if mode == "fresh" {
				nextLoop.Seed(genericFreshHandoff(prompt))
			} else {
				nextLoop.Post(prompt)
			}
			contextTokens := nextLoop.ContextTokensEstimate()
			h.round = round
			h.loop = nextLoop
			trackAgentJob(nextLoop, job)
			h.job = job
			h.running = true
			d.mu.Unlock()
			if nextLoop != prevLoop {
				retireLoop(prevLoop)
			}

			startGenericAgentJob(d, h, job, prompt, mode, round, priorTokens, contextTokens, rolloverReason)
			return tools.OkResult(fmt.Sprintf("started follow-up turn %d for subagent %s as background job %s with context_mode=%s. "+
				"The stable handle keeps logical model %s and its original access/tools. Do not poll it; its report arrives automatically, "+
				"or call wait([%q]) when needed.%s", round, agentID, job.ID(), mode, h.spec.Name, job.ID(),
				subagentContextNote(mode, round, contextTokens, priorTokens))), nil
		},
	}
}

func newGenericAgentLoop(d *Deps, spec AgentSpec, actor string, writeAccess bool, token *workspacelease.Token) *engine.Loop {
	reg := tools.New()
	agentWS := &tools.Workspace{Root: d.Workspace, Env: append([]string(nil), d.Env...), OutputDir: d.OutputDir,
		Ownership: d.Ownership, MutationToken: token, DocsWriteLock: d.docsWriteLock(), SharedBookkeeping: d.sharedBookkeeping(),
		LineAttributed: d.lineAttributed()}
	var system string
	if writeAccess {
		agentWS.WriteRoots = tools.NormalizeRoots(d.WriteRoots)
		agentWS.Emitter = d.Emitter.With(actor)
		reg.Add(tools.Worker(agentWS)...)
		reg.Add(coordinationTools(d)...)
		system = sys(genericCodingAgentSystem, false, d.Workspace)
	} else {
		reg.Add(tools.ReadOnlyInspect(agentWS)...)
		system = inspectSys(genericAgentSystem, d.Workspace)
	}
	loop := d.newLoop(spec, system, reg, actor)
	loop.ContextLengthHandled = true
	return loop
}

func genericFreshHandoff(prompt string) string {
	return boundedRevisionHandoff(`Fresh-context generic-agent handoff. No prior conversation or tool log is being replayed.
Treat this bounded handoff as the complete authoritative context. It must identify the request, relevant evidence or artifact references, unresolved questions, and verification requirements (including explicit "none" where appropriate).

Caller handoff:
` + strings.TrimSpace(prompt))
}

// maxSpawnPrompt bounds the caller's prompt copied into subagent_spawned so
// clients can show what each round was asked; the tool call keeps the full text.
const maxSpawnPrompt = 6 << 10

func startGenericAgentJob(d *Deps, h *genericAgentHandle, job *jobs.Job, prompt, mode string, round, priorTokens, newTokens int, rolloverReason string) {
	loop := h.loop
	d.Emitter.Emit(event.JobStarted, map[string]any{"id": job.ID(), "kind": job.Kind(), "label": job.Label(), "mutates": job.Mutates()})
	spawn := subagentSpawnData("generic", h.spec, mode, round, priorTokens, newTokens, rolloverReason)
	spawn["agent_id"], spawn["job_id"], spawn["mutating"] = h.id, job.ID(), h.mutates
	spawn["prompt"] = truncate(prompt, maxSpawnPrompt)
	d.Emitter.Emit(event.SubagentSpawned, spawn)
	go func() {
		defer job.ExecutionComplete()
		res, err := loop.Run(job.Context())
		contextTokens := loop.ContextTokensEstimate()
		finish := map[string]any{
			"role": "generic", "agent_id": h.id, "model": h.spec.Model, "logical_model": h.spec.Name,
			"job_id": job.ID(), "round": round, "mutating": h.mutates, "context_mode": mode,
			"context_tokens_est": contextTokens,
		}
		addRolloverFields(finish, rolloverReason, priorTokens, newTokens)
		status := jobs.Done
		report := ""
		if err != nil {
			status = jobs.Failed
			report = "subagent failed: " + err.Error()
			finish["error"] = err.Error()
			if engine.IsContextLengthError(err) {
				report += fmt.Sprintf("\n\nThis loop's context is unusable. Recover with send_to_agent(agent_id=%q, context_mode=\"fresh\", prompt=\"<bounded self-contained request with evidence/artifact references, unresolved questions, and verification requirements>\"); prior conversation and tool logs will not be replayed.", h.id)
				finish["fresh_recovery_available"] = true
			}
		} else {
			report = strings.TrimSpace(res.Report)
			if report == "" {
				report = "(subagent completed without a report)"
			}
			if res.Refused {
				finish["refused"] = true
				report += refusalRecovery(fmt.Sprintf("Recover with send_to_agent(agent_id=%q, context_mode=\"fresh\", "+
					"prompt=\"<bounded handoff that omits or summarizes the triggering material>\"), or spawn_agent on a different model.", h.id))
			}
		}
		report += subagentContextNote(mode, round, contextTokens, priorTokens)
		d.Emitter.Emit(event.SubagentFinished, finish)
		d.mu.Lock()
		// Run has returned, so retained history is now safe for a follow-up. Finish
		// the job and clear running under the same handle lock: a waiter may wake as
		// Finish closes the job, but send_to_agent cannot observe a stale running
		// flag or start the next turn before this turn's finish event is emitted.
		// A killed job remains running until Run exits.
		if job.Finish(status, report) {
			emitAgentJobFinished(d.Emitter, job)
		}
		if h.job == job {
			h.running = false
		}
		d.mu.Unlock()
	}()
}

// concurrentMutationNote tells the coordinator which other mutating jobs in
// this session are live, so it can keep their files disjoint. Concurrency is
// allowed; this is awareness, not a guard.
func concurrentMutationNote(d *Deps) string {
	if d.Jobs == nil {
		return ""
	}
	live := d.Jobs.LiveMutating()
	if live == nil {
		return ""
	}
	return fmt.Sprintf("\n\nNOTE: mutating job %s (%s) is also live in this worktree. Both may write concurrently; "+
		"give them disjoint files or coordinate through your instructions.", live.ID(), live.Label())
}
