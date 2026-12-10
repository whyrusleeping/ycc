// Package engine implements the core agent loop: run a model turn,
// dispatch any tool calls, feed results back, and repeat until the model yields
// with no tool calls or a control tool signals stop.
package engine

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/llmhttp"
	"github.com/whyrusleeping/ycc/internal/tools"
)

// Turner is the single capability the loop needs from a backend: run one
// (non-streaming) model turn. *gollama.Client satisfies it via its TurnCtx method,
// and it keeps the loop testable with a scripted fake.
type Turner interface {
	TurnCtx(context.Context, gollama.RequestOptions) (*gollama.ResponseMessageGenerate, error)
}

// StreamTurner is the optional capability of a backend client that can stream a
// turn's output incrementally. When a client
// implements it, the loop uses TurnStreamCtx instead of TurnCtx so live subscribers
// see the model's output as it is produced.
//
// CONTRACT: onDelta receives SNAPSHOTS — the full accumulated assistant text so
// far — NOT increments. Snapshot semantics are what make transient delivery safe
// to be lossy (bounded queues drop the oldest under backpressure) and mid-turn
// retries harmless: a client just replaces its live tail with the latest
// snapshot, and a retried attempt simply restarts from a short snapshot with no
// reset protocol. onDelta is assumed to be invoked serially (never concurrently
// with itself) for a single TurnStreamCtx call, and may be called zero times
// (e.g. a turn that produces only tool calls). The returned response is equivalent
// to what TurnCtx would have returned for the same options.
type StreamTurner interface {
	Turner
	TurnStreamCtx(ctx context.Context, opts gollama.RequestOptions, onDelta func(text string)) (*gollama.ResponseMessageGenerate, error)
}

// ReasoningTokenReporter is an optional backend capability exposing the hidden
// reasoning-token subset of output tokens for the most recently completed turn.
// It is read immediately after TurnCtx/TurnStreamCtx returns successfully.
//
// Reasoning tokens are observability metadata, not a sixth billable class: they
// are already included in completion/output tokens.
type ReasoningTokenReporter interface {
	ReasoningTokens() int
}

// Releaser is an optional backend capability: a client holding a shared
// resource (a subscription-account lease) gives it up when its owner discards
// it. Release is idempotent; the client remains usable.
type Releaser interface {
	Release()
}

// ReleaseClient releases client if it holds a releasable resource.
func ReleaseClient(client Turner) {
	if r, ok := client.(Releaser); ok {
		r.Release()
	}
}

// UserMessage is user-authored input ready to append to model history. Images
// contain base64 payloads in memory; the event log records metadata and optional
// references to separately retained transcript payloads rather than bytes.
type UserMessage struct {
	Text   string
	Images []Image
}

// Image is one validated native image content block.
type Image struct {
	Base64       string
	MediaType    string
	Filename     string
	AttachmentID string // optional durable transcript payload reference
}

// Steer lets a session pause and steer a running loop at safe checkpoints.
// Checkpoint is consulted between turns and after each tool
// result. When a pause is pending it blocks until resume (or ctx
// cancellation, returned as a normal stop) and returns any correction
// messages to append before the next turn. A nil Steer is a cheap no-op.
type Steer interface {
	Checkpoint(ctx context.Context) ([]string, error)
}

type toolBatchKey struct{}

// InToolBatch reports whether a Steer checkpoint runs after a tool result,
// inside the turn's tool-call batch. Messages it returns are posted only once
// the batch ends, so content that must be current when the next request is
// built (such as the time) belongs to the between-turn checkpoint instead.
func InToolBatch(ctx context.Context) bool {
	in, _ := ctx.Value(toolBatchKey{}).(bool)
	return in
}

// MessageSteer is the optional multimodal extension implemented by sessions.
// Keeping Steer text-only preserves compatibility with existing embedders.
type MessageSteer interface {
	CheckpointMessages(ctx context.Context) ([]UserMessage, error)
}

// ContextRoller is an optional Steer extension consulted only between complete
// turns. Its owner may durably replace the loop's selected history there; unlike
// Checkpoint, it is never called in the middle of a tool-call batch.
type ContextRoller interface {
	RolloverCheckpoint(ctx context.Context) error
}

// ActivityUpdate is a bounded progress signal for an owning background agent
// job. It intentionally contains only tool/lifecycle/accounting metadata.
type ActivityUpdate struct {
	CurrentTool  string
	TurnComplete bool
	Usage        event.Usage
}

// Loop drives one agent (coordinator or subagent) over a backend.
type Loop struct {
	Client Turner
	Model  string // resolved backend model id (e.g. "claude-sonnet-4-...")
	// ModelName is the logical model name (e.g. "claude", "gpt"),
	// recorded on model_turn events so per-turn usage is attributable per model
	// independent of the resolved id. Backend is the logical backend family
	// (e.g. "anthropic", "openai"). Both are display/accounting metadata only.
	ModelName     string
	Backend       string
	System        string
	Tools         *tools.Registry
	Emitter       *event.Emitter
	MaxTurns      int // 0 => default
	MaxTok        int // per-turn output cap; 0 => backend default
	ContextWindow int // known/configured input capacity; 0 => unknown

	// Activity receives safe progress metadata for background agent jobs. Nil for
	// ordinary foreground loops.
	Activity func(ActivityUpdate)

	// ContextLengthHandled tells Run that its owner handles context-length
	// failures at a higher-level safe boundary. Such failures are returned without
	// a terminal session_error; implementer/reviewer orchestration uses this to
	// replace the loop once and emit rollover lifecycle metadata.
	ContextLengthHandled bool

	// Anthropic extended/adaptive reasoning. Thinking == ""
	// disables reasoning; "adaptive" enables it. Effort tunes depth/spend
	// ("low".."max"); ThinkingDisplay ("summarized") opts into reasoning
	// summaries. Honored by the anthropic backend, ignored by others.
	Thinking        string
	Effort          string
	ThinkingDisplay string

	// Steer, when set, is consulted at safe checkpoints (top of each turn and
	// after each tool result) so a session can pause and steer the running loop.
	// Nil means a cheap no-op; the hot loop is unaffected.
	Steer Steer

	// Retry controls automatic retry of transient LLM API call failures.
	// The zero value means DefaultRetryPolicy(); set
	// MaxAttempts: 1 to disable retries explicitly.
	Retry RetryPolicy

	// PromptCacheKey stabilizes provider-side prompt-cache routing for this
	// loop. OpenAI routes a request to a cache shard by hashing the prompt's
	// initial prefix; a coordinator and its concurrent subagents share that
	// prefix (near-identical instructions), so without a per-loop key their
	// requests spill across shards and long contexts are re-billed uncached. The
	// key is sent as `prompt_cache_key` on the openai backend only (Codex
	// Responses and platform API); other backends ignore it. Owners should set
	// a stable identity such as "<session>/<actor>"; empty derives a random key
	// once per loop so every loop still routes consistently.
	PromptCacheKey string

	// Retry test seams: sleep reports false on cancellation; nil uses the real
	// timer, clock, or seeded random source.
	retrySleep func(ctx context.Context, d time.Duration) bool
	retryNow   func() time.Time
	retryRand  *rand.Rand
	retryLogf  func(string, ...any)

	mu      sync.Mutex // guards Client/Model swaps mid-loop (settings overlay)
	history []gollama.Message
	// lastInput anchors a next-request estimate to the provider's measured input
	// for the preceding request. It is invalidated on backend/model switches.
	lastInput inputMeasurement
	// thinkingWarned records that we have already emitted the one-time
	// session-log warning that the current backend cannot express the requested
	// thinking/effort setting. It resets on SetBackend and
	// SetThinking so a backend or level change may warn once more. Guarded by mu.
	thinkingWarned bool
	// promptCacheKey is the derived random fallback when PromptCacheKey is
	// empty; generated once so the loop's requests keep routing together.
	promptCacheKey string
}

// promptCacheKeyFor returns the prompt-cache routing key to send for a request
// to backend, or "" when the backend has no such knob. Guarded by mu.
func (l *Loop) promptCacheKeyFor(backend string) string {
	if backend != "openai" {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.PromptCacheKey != "" {
		return l.PromptCacheKey
	}
	if l.promptCacheKey == "" {
		var b [12]byte
		if _, err := crand.Read(b[:]); err == nil {
			l.promptCacheKey = "ycc-" + hex.EncodeToString(b[:])
		} else {
			l.promptCacheKey = fmt.Sprintf("ycc-%d-%d", time.Now().UnixNano(), rand.Int63())
		}
	}
	return l.promptCacheKey
}

// steerCheckpoint consults the Steer hook (if any). It blocks while a pause is
// pending, appends any returned correction messages to the conversation before
// the next turn, and returns ctx cancellation as a normal stop. A nil Steer is
// a no-op.
func (l *Loop) steerCheckpoint(ctx context.Context) error {
	if l.Steer == nil {
		return nil
	}
	var msgs []UserMessage
	var err error
	if steer, ok := l.Steer.(MessageSteer); ok {
		msgs, err = steer.CheckpointMessages(ctx)
	} else {
		var texts []string
		texts, err = l.Steer.Checkpoint(ctx)
		for _, text := range texts {
			msgs = append(msgs, UserMessage{Text: text})
		}
	}
	if err != nil {
		return err
	}
	// A checkpoint may have durably recorded the messages it returns. Do not
	// append them to model history if that persistence failed (or cancelled the
	// session) while the checkpoint was running.
	if err := l.durableEmitError(ctx); err != nil {
		return err
	}
	for _, m := range msgs {
		l.PostMessage(m)
	}
	if roller, ok := l.Steer.(ContextRoller); ok {
		if err := roller.RolloverCheckpoint(ctx); err != nil {
			return err
		}
	}
	return nil
}

// SetBackend swaps the loop's backend client, model id, logical model identity,
// and per-model reasoning settings while preserving the conversation history, so
// a mid-session role-config change takes effect on the next turn.
// Safe to call concurrently with Run.
func (l *Loop) SetBackend(client Turner, model, modelName, backend string, think Thinking) {
	l.SetBackendWithContextWindow(client, model, modelName, backend, 0, think)
}

// SetBackendWithContextWindow is SetBackend plus the independently configured
// input capacity used for telemetry and context-pressure decisions. Zero means
// the selected model's capacity is unknown; it is never inferred from MaxTok.
func (l *Loop) SetBackendWithContextWindow(client Turner, model, modelName, backend string, contextWindow int, think Thinking) {
	l.mu.Lock()
	l.Client = client
	l.Model = model
	l.ModelName = modelName
	l.Backend = backend
	l.ContextWindow = contextWindow
	l.Thinking = think.Thinking
	l.Effort = think.Effort
	l.ThinkingDisplay = think.ThinkingDisplay
	l.lastInput = inputMeasurement{}
	l.thinkingWarned = false
	l.mu.Unlock()
}

// SetThinking swaps only the loop's reasoning settings (thinking/effort/display)
// while preserving the backend client, model id, and conversation history, so a
// mid-session thinking-level change takes effect on the next turn.
// Safe to call concurrently with Run.
func (l *Loop) SetThinking(think Thinking) {
	l.mu.Lock()
	l.Thinking = think.Thinking
	l.Effort = think.Effort
	l.ThinkingDisplay = think.ThinkingDisplay
	l.thinkingWarned = false
	l.mu.Unlock()
}

// thinkingWarning returns a one-time session-log warning when the current
// backend cannot (fully) express the requested thinking/effort setting, or ""
// when none is due. Unsupported settings are ignored rather than errors; one
// warning tells the operator that a per-role effort/thinking setting is degraded on a
// mixed-backend session. It emits at most once per Loop; the flag resets on
// SetBackend/SetThinking so a backend or level change may warn once more.
//
// Mapping: anthropic expresses thinking + effort fully; openai expresses effort
// via reasoning_effort and gemini via thinkingLevel; ollama is on/off only
// (effort levels are ignored); any other backend (e.g. bedrock) does not
// translate thinking/effort at all.
func (l *Loop) thinkingWarning() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.thinkingWarned || l.Thinking == "" {
		return ""
	}
	switch {
	case strings.EqualFold(l.Backend, "anthropic"), strings.EqualFold(l.Backend, "openai"), strings.EqualFold(l.Backend, "gemini"):
		// Fully expressible (Anthropic thinking + effort) or levels expressible
		// (OpenAI reasoning_effort, Gemini thinkingLevel). No warning.
		return ""
	case strings.EqualFold(l.Backend, "ollama"):
		// Ollama expresses thinking on/off but has no effort levels. Only the
		// effort setting is lost, so warn only when one was requested.
		if l.Effort == "" {
			return ""
		}
		l.thinkingWarned = true
		return fmt.Sprintf("thinking: backend ollama supports on/off only; effort %q is ignored (thinking stays enabled)", l.Effort)
	default:
		l.thinkingWarned = true
		return fmt.Sprintf("thinking: backend %s does not support thinking/effort; settings ignored", l.Backend)
	}
}

// Thinking carries per-model reasoning settings for SetBackend so a coordinator
// model swap also updates effort/thinking. It mirrors config.Thinking but lives
// here to avoid an engine→config import cycle.
type Thinking struct {
	Thinking        string
	Effort          string
	ThinkingDisplay string
}

// modelIdentity is the loop's current model labelling for usage attribution.
type modelIdentity struct {
	ID            string // resolved backend model id
	Name          string // logical model name
	Backend       string // logical backend family
	ContextWindow int    // input capacity; zero means unknown
}

type inputMeasurement struct {
	Model, Shape string
	RawEstimate  int
	Measured     int
}

// Identity returns the logical model name, backend family and resolved model
// id under the loop's lock, for callers that may race SetBackend.
func (l *Loop) Identity() (modelName, backend, model string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ModelName, l.Backend, l.Model
}

func (l *Loop) backend() (Turner, string, modelIdentity, Thinking) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := modelIdentity{ID: l.Model, Name: l.ModelName, Backend: l.Backend, ContextWindow: l.ContextWindow}
	return l.Client, l.Model, id, Thinking{Thinking: l.Thinking, Effort: l.Effort, ThinkingDisplay: l.ThinkingDisplay}
}

// capRetryEffortFor returns the effort for retrying a turn that spent its whole
// output cap without a tool call: medium from high or above, low from medium,
// and "" (no retry) when thinking is off, already low, or the backend has no
// effort levels.
func capRetryEffortFor(backend string, think Thinking) string {
	if think.Thinking == "" || strings.EqualFold(backend, "ollama") {
		return ""
	}
	switch strings.ToLower(think.Effort) {
	case "max", "xhigh", "high":
		return "medium"
	case "medium":
		return "low"
	}
	return ""
}

// defaultMaxTurns is the per-Run backstop applied when Loop.MaxTurns is unset
// (0). It is deliberately high (1000) so that normal multi-step work — the
// implementer's read → edit → build → test → fix cycles across several files —
// is not guillotined mid-task. It is NOT removed entirely: it remains as a
// runaway/cost guard so a model stuck in a degenerate infinite tool-call loop
// can't burn tokens forever.
//
// The cap is per Run, not cumulative: each Run starts its turn counter at 1
// (see Run below), so a send_to_implementer revise round that calls Run again on
// the same Loop gets a fresh budget rather than inheriting the previous round's
// turn count.
const defaultMaxTurns = 1000

// noContentYieldReport produces a concise, ALWAYS non-empty description of why a
// turn ended when the model emitted neither a tool call nor any visible content
// (and the turn was NOT truncated at the token cap). It branches on the provider
// stop reason so a refusal reads differently from an ordinary end-of-turn, and an
// unfamiliar reason is surfaced verbatim rather than hidden behind a blank
// message. The result is used both as the assistant turn's content (recorded on
// the model_turn event for lossless replay) and as the loop's Result.Report.
func noContentYieldReport(stopReason string) string {
	if isRefusalStop(stopReason) {
		return "(the model declined to respond and produced no content or tool call)"
	}
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "", "end_turn", "stop", "stop_sequence":
		return "(the model ended its turn without any content or tool call)"
	default:
		return fmt.Sprintf("(the model ended its turn without any content or tool call; stop reason: %s)", stopReason)
	}
}

// isRefusalStop reports whether a provider stop reason is a server-side safety
// refusal (Anthropic's streaming classifier returns stop_reason "refusal" on an
// HTTP 200). Refusals are STICKY by documented provider semantics: continuing
// the conversation without resetting context results in continued refusals, and
// retrying the same model usually refuses again — the recommended recovery is to
// modify the triggering context or retry on a different model. The loop
// therefore keeps a refused turn OUT of history (see Run) and surfaces
// Result.Refused so the session layer can gate further input.
func isRefusalStop(stopReason string) bool {
	return strings.EqualFold(strings.TrimSpace(stopReason), "refusal")
}

// Result is the outcome of a completed loop.
type Result struct {
	Report     string // final report (from a control tool) or last assistant text
	Turns      int
	NextMode   string // if set, a control tool requested a transition to this mode
	NextPrompt string // if set, the verbatim seed prompt for the next mode's loop
	Truncated  bool   // the final turn hit the token cap before producing an action
	// NoContent is set when the loop ended on a non-truncated turn that produced
	// neither a tool call nor any visible content (e.g. stop_reason "refusal", or
	// the whole budget consumed by a thinking block with no follow-up text). In
	// that case Report holds a synthesized, non-empty stop-reason description
	// rather than real model output, so callers can distinguish a genuine yield
	// with substance from a degenerate empty yield (e.g. the implementer no-op
	// guard).
	NoContent bool
	// Blocked is set when the run ended via a control tool declaring the agent
	// blocked on a decision that isn't its to make (report_blocked). Report holds
	// the reason. Callers treat this distinctly from a normal finish: resolve the
	// decision, escalate to the user, or mark the work blocked — not as done.
	Blocked bool
	// HandoffJobs explicitly requests that named running child watchers continue
	// under parent ownership instead of receiving default exit cleanup.
	HandoffJobs []jobs.RetainRequest
	// Refused is set when the run ended on a provider-side safety refusal
	// (stop_reason "refusal") with no tool call. The refused turn was kept OUT
	// of the loop's history (it is still recorded as a model_turn event for the
	// transcript), so the conversation still owes a response to its last
	// user/tool message and a later Run cleanly re-runs the same pending turn —
	// typically after the caller switches the backend to a different model,
	// since refusals are sticky (continuing or retrying the same model usually
	// refuses again). Callers should gate new user input until that retry.
	Refused bool
}

// Seed appends an initial user message (the task prompt) before Run.
func (l *Loop) Seed(prompt string) { l.Post(prompt) }

// sanitizeThinkingBlocks drops reasoning blocks that cannot be legally replayed
// to the backend. A non-redacted "thinking" block whose text is empty makes
// Anthropic reject the NEXT request with
// "messages.N.content.0.thinking.thinking: field required" — an empty-text but
// signed block can come back from a summarized-display reasoning turn (a very
// short thought whose summary is blank), and echoing it verbatim is invalid.
// Redacted blocks (which carry opaque Data instead of text) and normal blocks
// with text are kept. Filtering the blocks the moment we receive them keeps both
// the live history we replay AND the thinking_blocks recorded on the model_turn
// event (used by reopen/replay) valid, so no separate replay fix is needed for
// freshly written logs.
func sanitizeThinkingBlocks(blocks []gollama.ThinkingBlock) []gollama.ThinkingBlock {
	if len(blocks) == 0 {
		return blocks
	}
	kept := make([]gollama.ThinkingBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Redacted == "" && strings.TrimSpace(b.Thinking) == "" {
			continue // empty, unreplayable "thinking" block
		}
		kept = append(kept, b)
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

const codexItemsBlockMarker = "codex-response-items-v1:"

// messagesForBackend prevents Codex's marked opaque Responses state from being
// serialized as an Anthropic redacted_thinking block after a model switch. It
// copy-on-writes only affected messages, leaving loop history (and therefore a
// later switch back to Codex) untouched. Native Anthropic thinking blocks pass
// through unchanged. Keep this marker in sync with internal/codex/items.go; it
// is repeated here to avoid an engine<->codex test import cycle.
func messagesForBackend(history []gollama.Message, backend string) []gollama.Message {
	if backend == "openai" {
		return history
	}
	isCodexItemsBlock := func(block gollama.ThinkingBlock) bool {
		return strings.HasPrefix(block.Redacted, codexItemsBlockMarker)
	}
	var result []gollama.Message
	for i, msg := range history {
		remove := false
		for _, block := range msg.ThinkingBlocks {
			if isCodexItemsBlock(block) {
				remove = true
				break
			}
		}
		if !remove {
			continue
		}
		if result == nil {
			result = append([]gollama.Message(nil), history...)
		}
		blocks := make([]gollama.ThinkingBlock, 0, len(msg.ThinkingBlocks))
		for _, block := range msg.ThinkingBlocks {
			if !isCodexItemsBlock(block) {
				blocks = append(blocks, block)
			}
		}
		result[i].ThinkingBlocks = blocks
	}
	if result == nil {
		return history
	}
	return result
}

// toEventThinking maps gollama reasoning blocks to the serializable event shape
// so they round-trip through the JSONL log (and back, for reopen replay).
func toEventThinking(blocks []gollama.ThinkingBlock) []event.ThinkingBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]event.ThinkingBlock, len(blocks))
	for i, b := range blocks {
		out[i] = event.ThinkingBlock{Thinking: b.Thinking, Signature: b.Signature, Redacted: b.Redacted}
	}
	return out
}

// SetHistory replaces the loop's conversation history. Used by session reopen to
// install a history reconstructed from the event log before the first new turn.
// Safe to call concurrently with Run (guarded like backend()),
// though in practice it is set before Run begins.
func (l *Loop) SetHistory(h []gollama.Message) {
	l.mu.Lock()
	l.history = h
	// A provider measurement is tied to the request built from the old history;
	// using it as a subtractive baseline for replacement history can collapse the
	// next estimate to zero.
	l.lastInput = inputMeasurement{}
	l.mu.Unlock()
}

// History returns a copy of the loop's current conversation history.
func (l *Loop) History() []gollama.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]gollama.Message, len(l.history))
	copy(out, l.history)
	return out
}

// ContextTokensEstimate returns the visibly approximate input size of the next
// request for the currently selected backend. It includes schemas, tool payloads,
// replay state, and uncertain media estimates. When the provider measured the
// preceding request, that measurement anchors growth since that request.
func (l *Loop) ContextTokensEstimate() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.contextEstimateLocked("").Tokens
}

// ContextTokensEstimateWith returns the same next-request estimate after
// appending one text-only user message, without mutating the loop. Orchestration
// uses this shared accounting at continuation rollover boundaries.
func (l *Loop) ContextTokensEstimateWith(content string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.contextEstimateLocked(content).Tokens
}

// ContextTokensEstimateForHistory estimates the complete next request after a
// prospective history replacement without changing the live selected view. A
// replacement is discontinuous, so an old history's measured growth anchor does
// not apply.
func (l *Loop) ContextTokensEstimateForHistory(history []gollama.Message) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.completeContextEstimateForHistoryLocked(history, "").Tokens
}

// ContextTokensEstimatesForReplacement returns comparable complete estimates
// for the current and prospective histories under one selected request shape.
func (l *Loop) ContextTokensEstimatesForReplacement(history []gollama.Message) (current, replacement int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.completeContextEstimateForHistoryLocked(l.history, "").Tokens,
		l.completeContextEstimateForHistoryLocked(history, "").Tokens
}

func (l *Loop) contextEstimateLocked(extra string) contextEstimate {
	est := l.completeContextEstimateForHistoryLocked(l.history, extra)
	shape := requestShape(l.Client, l.Backend)
	if prior := l.lastInput; prior.Measured > 0 && prior.Model == l.Model && prior.Shape == shape {
		est.Tokens = max(0, prior.Measured+est.RawTokens-prior.RawEstimate)
	}
	return est
}

func (l *Loop) completeContextEstimateForHistoryLocked(history []gollama.Message, extra string) contextEstimate {
	messages := history
	if extra != "" {
		messages = append(append([]gollama.Message(nil), messages...), gollama.Message{Role: "user", Content: extra})
	}
	var defs []gollama.ToolParam
	if l.Tools != nil {
		defs = l.Tools.APIDefs()
	}
	shape := requestShape(l.Client, l.Backend)
	return estimateRequestContext(gollama.RequestOptions{
		Model: l.Model, System: l.System,
		Messages: messagesForBackend(messages, l.Backend), Tools: defs,
	}, shape)
}

func (l *Loop) contextEstimateForOptions(opts gollama.RequestOptions, client Turner, ident modelIdentity) contextEstimate {
	shape := requestShape(client, ident.Backend)
	est := estimateRequestContext(opts, shape)
	l.mu.Lock()
	prior := l.lastInput
	l.mu.Unlock()
	if prior.Measured > 0 && prior.Model == ident.ID && prior.Shape == shape {
		est.Tokens = max(0, prior.Measured+est.RawTokens-prior.RawEstimate)
	}
	return est
}

func (l *Loop) recordInputMeasurement(ident modelIdentity, client Turner, rawEstimate, measured int) {
	if measured <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// Do not attach an in-flight response to a model selected concurrently for the
	// next turn.
	shape := requestShape(client, ident.Backend)
	if l.Model == ident.ID && requestShape(l.Client, l.Backend) == shape {
		l.lastInput = inputMeasurement{Model: ident.ID, Shape: shape, RawEstimate: rawEstimate, Measured: measured}
	}
}

// Post appends a text-only user message to the conversation.
func (l *Loop) Post(content string) { l.PostMessage(UserMessage{Text: content}) }

// PostMessage appends user-authored text and native image blocks. MultiContent
// is understood by Anthropic and OpenAI-compatible gollama transports.
func (l *Loop) PostMessage(input UserMessage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(input.Images) == 0 {
		l.history = append(l.history, gollama.Message{Role: "user", Content: input.Text})
		return
	}
	blocks := make([]gollama.ContentBlock, 0, len(input.Images)+1)
	if input.Text != "" {
		blocks = append(blocks, gollama.ContentBlock{Type: "text", Text: input.Text})
	}
	for _, img := range input.Images {
		blocks = append(blocks, gollama.ContentBlock{
			Type: "image", ImageBase64: img.Base64, ImageMediaType: img.MediaType,
		})
	}
	l.history = append(l.history, gollama.Message{Role: "user", MultiContent: blocks})
}

// PendingResponse reports whether the conversation is currently waiting on an
// assistant turn — i.e. the last message is a user input or a tool result the
// model has not yet responded to.
//
// Used by session resume: a reopened session whose reconstructed history ends
// mid-turn (the model owes a response to a user message or to tool results) must
// let the model respond BEFORE accepting new user input. Posting a fresh user
// message in that state would place two non-assistant turns back to back —
// Anthropic renders tool results as user-role messages, so a tool result (or
// bare user message) immediately followed by a new user message is two
// consecutive user turns, which backends reject with a 400
// invalid_request_error ("messages: roles must alternate").
func (l *Loop) PendingResponse() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.history) == 0 {
		return false
	}
	switch l.history[len(l.history)-1].Role {
	case "user", "tool":
		return true
	}
	return false
}

// InterruptedToolResult is the synthetic result for a tool call whose Run was
// cancelled (e.g. its subagent job killed) before the result entered history.
const InterruptedToolResult = "(no result: the run was stopped while this tool call was in progress; it may have partly or fully run)"

// closeInterruptedToolCalls gives each unanswered tool call of the last
// assistant turn a synthetic result. A Run cancelled mid-batch returns with that
// turn's tool calls unanswered, and continuing the same loop (send_to_agent with
// context_mode=retain) would otherwise send them: Anthropic rejects that with a
// 400 ("tool_use ids were found without tool_result blocks"). The results go
// right after the batch's recorded ones, ahead of any message posted since.
func (l *Loop) closeInterruptedToolCalls() {
	l.mu.Lock()
	defer l.mu.Unlock()
	ai := len(l.history) - 1
	for ai >= 0 && l.history[ai].Role != "assistant" {
		ai--
	}
	if ai < 0 || len(l.history[ai].ToolCalls) == 0 {
		return
	}
	answered := map[string]bool{}
	at := ai + 1
	for i := ai + 1; i < len(l.history); i++ {
		if l.history[i].Role == "tool" {
			answered[l.history[i].ToolCallID] = true
			at = i + 1
		}
	}
	var missing []gollama.Message
	for _, call := range l.history[ai].ToolCalls {
		if !answered[call.ID] {
			missing = append(missing, gollama.Message{Role: "tool", ToolCallID: call.ID, Content: InterruptedToolResult})
		}
	}
	if len(missing) > 0 {
		l.history = slices.Insert(l.history, at, missing...)
	}
}

// appendToolResult appends a tool result message to the conversation, carrying
// any native media (images/PDFs) the tool returned so multimodal Reads round-
// trip to the model.
//
// Anthropic and Gemini accept image/document parts inside a tool result, so we
// attach them directly to the tool message. OpenAI-compatible APIs do not allow
// media in a tool-role message, so for those backends we attach images as a
// follow-up user message (the model still sees them, right after the result).
// Documents (PDFs) are dropped for those backends.
func (l *Loop) appendToolResult(callID string, res *gollama.ToolResult) {
	msg := gollama.Message{Role: "tool", ToolCallID: callID, Content: res.Content}
	if len(res.Images) == 0 && len(res.Documents) == 0 {
		l.history = append(l.history, msg)
		return
	}
	if strings.EqualFold(l.Backend, "anthropic") || strings.EqualFold(l.Backend, "gemini") {
		msg.Images = res.Images
		msg.Documents = res.Documents
		l.history = append(l.history, msg)
		return
	}
	// Non-Anthropic: keep the tool result text-only, then carry images in a
	// follow-up user message that OpenAI-compatible backends accept.
	l.history = append(l.history, msg)
	if len(res.Images) == 0 {
		return
	}
	blocks := []gollama.ContentBlock{{Type: "text", Text: "(attached file contents from the previous Read)"}}
	for _, img := range res.Images {
		blocks = append(blocks, gollama.ContentBlock{Type: "image", ImageBase64: img})
	}
	l.history = append(l.history, gollama.Message{Role: "user", MultiContent: blocks})
}

// turnDeltaInterval throttles streaming turn_delta broadcasts to at most one per
// this interval (plus an always-delivered first snapshot). Snapshots are lossy
// by design, so a coarse rate keeps the UI lively without flooding subscribers.
const turnDeltaInterval = 100 * time.Millisecond

// turnOnce executes one attempt and reports whether callbacks or provider SSE
// delivered generated output. Streaming clients are observed even without a live
// broadcaster so the retry cap remains effective; broadcasts, when available,
// are throttled snapshots followed by a clearing delta on success or failure.
// Non-streaming clients use TurnCtx. Final model_turn emission is the caller's job.
func (l *Loop) turnOnce(ctx context.Context, client Turner, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, bool, error) {
	ctx, progress := llmhttp.WithProgress(ctx)
	// Transports that parse their own stream (Gemini) report generated output
	// directly; the SSE byte heuristic does not recognize their frames.
	opts.OnGenerated = func() { llmhttp.MarkGenerated(ctx) }
	streamer, ok := client.(StreamTurner)
	if !ok {
		resp, err := client.TurnCtx(ctx, opts)
		return resp, progress.Generated(), err
	}
	// Every configured StreamTurner sends a real SSE request, so a provider that
	// never answers with headers fails fast instead of waiting out the total budget.
	ctx = llmhttp.ExpectStream(ctx)
	broadcast := l.Emitter != nil && l.Emitter.CanBroadcast()

	// onDelta is serial, but a trailing flush runs on a timer goroutine. Hold mu
	// through broadcasts so attempt cleanup can order done after every snapshot.
	var mu sync.Mutex
	var lastSent time.Time
	var lastText, pending string
	var timer *time.Timer
	var sentAny, closed, partial bool
	send := func(text string) { // caller holds mu
		lastSent = time.Now()
		sentAny = true
		data := map[string]any{"text": text}
		// Keep snapshot semantics as the compatibility/source-of-truth path, but
		// include an optional incremental hint for clients rendering long turns.
		// The byte offset lets a lossy subscriber verify it received the preceding
		// snapshot; on a gap or non-prefix replacement it simply uses text.
		if strings.HasPrefix(text, lastText) {
			data["append"] = text[len(lastText):]
			data["append_base_utf8"] = len(lastText)
		}
		lastText = text
		l.Emitter.Broadcast(event.TurnDelta, data)
	}
	onDelta := func(text string) {
		if text != "" {
			partial = true
		}
		if !broadcast {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		if timer != nil {
			pending = text
			return
		}
		if remaining := time.Until(lastSent.Add(turnDeltaInterval)); sentAny && remaining > 0 {
			pending = text
			timer = time.AfterFunc(remaining, func() {
				mu.Lock()
				defer mu.Unlock()
				timer = nil
				if !closed {
					send(pending)
				}
			})
			return
		}
		send(text)
	}
	// Clear the live tail on turn end (success OR error): a done delta tells
	// subscribers to drop their tail row even if the turn failed before any
	// model_turn is emitted. Sent unconditionally (once per ATTEMPT, so a failed
	// attempt clears its partial tail before the retry restarts snapshots).
	if broadcast {
		defer func() {
			mu.Lock()
			closed = true
			if timer != nil {
				timer.Stop()
			}
			mu.Unlock()
			l.Emitter.Broadcast(event.TurnDelta, map[string]any{"text": "", "done": true})
		}()
	}
	resp, err := streamer.TurnStreamCtx(ctx, opts, onDelta)
	return resp, partial || progress.Generated(), err
}

// runTurn executes one model turn, retrying transient API failures (as judged
// by ClassifyAPIError) with exponential backoff + jitter per l.Retry.
// Between attempts it broadcasts a transient "retry" event so live
// subscribers can show the wait, and sleeps ctx-aware so a stopped session
// cancels a pending backoff instead of sleeping it out. It returns the response,
// the number of attempts actually made, and the FINAL attempt's error (the
// original error — never a retry-count wrapper) once retries are exhausted, the
// failure is not retryable, or ctx is done.
func (l *Loop) runTurn(ctx context.Context, client Turner, opts gollama.RequestOptions) (*gollama.ResponseMessageGenerate, int, error) {
	policy := l.Retry
	if policy.MaxAttempts == 0 {
		policy = DefaultRetryPolicy()
	}
	if policy.MaxRetryAfter == 0 {
		policy.MaxRetryAfter = defaultMaxRetryAfter
	}
	if policy.MaxTotalWait == 0 {
		policy.MaxTotalWait = defaultMaxTotalWait
	}
	now := l.retryNow
	if now == nil {
		now = time.Now
	}
	sleep := l.retrySleep
	if sleep == nil {
		sleep = sleepCtx
	}
	logf := l.retryLogf
	if logf == nil {
		logf = log.Printf
	}
	if l.retryRand == nil {
		l.retryRand = rand.New(rand.NewSource(time.Now().UnixNano()))
	}

	var lastErr error
	var hadPartial bool
	var waited time.Duration
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		resp, partial, err := l.turnOnce(ctx, client, opts)
		hadPartial = hadPartial || partial
		if err == nil {
			return resp, attempt, nil
		}
		lastErr = err
		attemptNow := now()
		info := ClassifyAPIErrorAt(err, attemptNow)
		maxAttempts := policy.MaxAttempts
		if info.Kind == KindRateLimit && policy.RateLimitMaxAttempts > 0 && maxAttempts > policy.RateLimitMaxAttempts {
			maxAttempts = policy.RateLimitMaxAttempts
		}
		if hadPartial && policy.PartialMaxAttempts > 0 && maxAttempts > policy.PartialMaxAttempts {
			maxAttempts = policy.PartialMaxAttempts
		}
		if !info.Retryable || attempt >= maxAttempts || ctx.Err() != nil {
			return nil, attempt, err
		}
		delay := policy.backoff(attempt, l.retryRand)
		reason := "backoff"
		if info.HasRetryAfter {
			if info.RetryAfter > policy.MaxRetryAfter {
				return nil, attempt, err
			}
			reason = "retry_after"
			if info.RetryAfter > delay {
				delay = info.RetryAfter
			}
		}
		if delay > policy.MaxTotalWait-waited {
			return nil, attempt, err
		}
		logf("ycc: LLM API call failed (attempt %d/%d, partial=%t), retrying in %v: %s",
			attempt, maxAttempts, partial, delay, info.Message)
		if l.Emitter != nil {
			// Transient, non-persisted; the durable log records only terminal errors.
			data := map[string]any{
				"attempt": attempt, "max_attempts": maxAttempts,
				"delay_ms": delay.Milliseconds(), "kind": string(info.Kind),
				"status": info.Status, "partial": partial, "msg": info.Message,
				"next_attempt_at": attemptNow.Add(delay).UTC().Format(time.RFC3339Nano), "reason": reason,
			}
			if info.Code != "" {
				data["code"] = info.Code
			}
			if info.HasRetryAfter {
				data["retry_after_ms"] = info.RetryAfter.Milliseconds()
			}
			l.Emitter.Broadcast(event.Retry, data)
		}
		if !sleep(ctx, delay) {
			return nil, attempt, ctx.Err()
		}
		waited += delay
	}
	return nil, policy.MaxAttempts, lastErr
}

// sleepCtx waits for d or ctx cancellation, reporting false when ctx won.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// TurnError wraps a model-turn failure that Loop.Run has ALREADY recorded as a
// session_error event (with structured classification data). Callers that emit
// session_error for loop failures (e.g. Session.run) must check for it with
// errors.As and skip their own emission, or the log gets duplicate errors for
// one failure. Turn is 0 when the message already stands alone (e.g. the
// context-window-exceeded message).
type TurnError struct {
	Turn int
	Err  error
}

func (e *TurnError) Error() string {
	if e.Turn > 0 {
		return fmt.Sprintf("turn %d: %v", e.Turn, e.Err)
	}
	return e.Err.Error()
}

func (e *TurnError) Unwrap() error { return e.Err }

// durableEmitError is checked immediately after events whose successful
// persistence gates a model-history or workspace mutation. Recorder failure wins
// over the cancellation it triggers so callers receive the actionable cause.
func (l *Loop) durableEmitError(ctx context.Context) error {
	if err := l.Emitter.Err(); err != nil {
		return fmt.Errorf("event log persistence failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// Run executes the loop to completion. It returns when a control tool signals
// stop, the model produces a turn with no tool calls, or MaxTurns is reached.
func (l *Loop) Run(ctx context.Context) (*Result, error) {
	maxTurns := l.MaxTurns
	if maxTurns == 0 {
		maxTurns = defaultMaxTurns
	}

	l.closeInterruptedToolCalls()

	// capRetryEffort is the lowered effort for the one retry of a turn that spent
	// its whole output cap without a tool call; "" when no retry is pending.
	capRetryEffort := ""

	// turn resets to 1 on every Run, so MaxTurns is a per-Run budget rather
	// than a cumulative one across revise rounds (see defaultMaxTurns).
	for turn := 1; turn <= maxTurns; turn++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if l.Activity != nil {
			l.Activity(ActivityUpdate{})
		}

		// Safe checkpoint between turns: pause-to-steer if requested.
		if err := l.steerCheckpoint(ctx); err != nil {
			return nil, err
		}
		if err := l.durableEmitError(ctx); err != nil {
			return nil, err
		}

		client, modelID, ident, think := l.backend()
		// One-time session-log warning if this backend can't express the
		// requested thinking/effort setting (ignored, not an error).
		if msg := l.thinkingWarning(); msg != "" {
			l.Emitter.Emit(event.Narration, map[string]any{"msg": msg})
		}
		var defs []gollama.ToolParam
		if l.Tools != nil {
			defs = l.Tools.APIDefs()
		}
		opts := gollama.RequestOptions{
			Model:           modelID,
			System:          l.System,
			Messages:        messagesForBackend(l.history, ident.Backend),
			Tools:           defs,
			Thinking:        think.Thinking,
			Effort:          think.Effort,
			ThinkingDisplay: think.ThinkingDisplay,
		}
		if capRetryEffort != "" {
			opts.Effort = capRetryEffort
		}
		if l.MaxTok > 0 {
			opts.Options = &gollama.Options{MaxTokens: l.MaxTok}
		}
		cacheKey := l.promptCacheKeyFor(ident.Backend)
		if cacheKey != "" {
			opts.ExtraBody = map[string]any{"prompt_cache_key": cacheKey}
		}
		requestEstimate := l.contextEstimateForOptions(opts, client, ident)

		// This is the final continuation barrier before entering a backend API. The
		// turn receives ctx, so cancellation after this point tears down in-flight
		// token refresh and inference network I/O.
		if err := l.durableEmitError(ctx); err != nil {
			return nil, err
		}
		start := time.Now()
		resp, attempts, err := l.runTurn(ctx, client, opts)
		elapsedMS := time.Since(start).Milliseconds()
		if ctx.Err() == nil {
			observeTurn(ident.Name, err)
		}
		if err != nil {
			// A stopped/cancelled session is not an API failure: return the ctx
			// error without recording a session_error.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Classify the failure ONCE (apierror.go) and emit a single
			// session_error carrying the structured classification, so consumers
			// (TUI, projections) can render actionable state — auth vs rate limit
			// vs invalid request — without re-parsing provider bodies. The
			// returned TurnError marks the failure as already recorded; callers
			// (Session.run) must not emit a duplicate.
			now := time.Now
			if l.retryNow != nil {
				now = l.retryNow
			}
			classifiedAt := now()
			info := ClassifyAPIErrorAt(err, classifiedAt)
			data := map[string]any{
				"msg":         boundedErrorText(err.Error()),
				"kind":        string(info.Kind),
				"retryable":   info.Retryable,
				"attempts":    attempts,
				"duration_ms": elapsedMS,
				"turn":        turn,
			}
			if info.Status != 0 {
				data["status"] = info.Status
			}
			if info.Code != "" {
				data["code"] = info.Code
			}
			if info.HasRetryAfter {
				data["retry_after_ms"] = info.RetryAfter.Milliseconds()
				data["retry_at"] = classifiedAt.Add(info.RetryAfter).UTC().Format(time.RFC3339)
			}
			if info.Kind == KindContextLength {
				// Surface a clear message instead of the raw provider 400. A
				// subagent owner may defer terminal recording because it can replace
				// the isolated loop at a safe boundary; ordinary sessions retain the
				// existing terminal session_error behavior.
				msg := fmt.Sprintf("context window exceeded for model %s: the next request estimate (~%d input tokens) is too large to continue. Fresh context or a narrower task is required.", modelID, requestEstimate.Tokens)
				data["msg"] = msg
				if !l.ContextLengthHandled {
					l.Emitter.Emit(event.SessionError, data)
				}
				return nil, &TurnError{Err: errors.New(msg)}
			}
			l.Emitter.Emit(event.SessionError, data)
			return nil, &TurnError{Turn: turn, Err: err}
		}
		if len(resp.Choices) == 0 {
			return nil, errors.New("model returned no choices")
		}
		msg := resp.Choices[0].Message

		// Strip empty, unreplayable "thinking" blocks before this turn enters the
		// history we echo back and the event log we replay from (see
		// sanitizeThinkingBlocks). Anthropic 400s on a thinking block with no text.
		msg.ThinkingBlocks = sanitizeThinkingBlocks(msg.ThinkingBlocks)

		// Read optional backend-specific reasoning usage before emitting either
		// display or durable usage events. This count is a subset of output tokens,
		// not a separate cost class.
		reasoningTokens := 0
		if reporter, ok := client.(ReasoningTokenReporter); ok {
			reasoningTokens = reporter.ReasoningTokens()
			if reasoningTokens < 0 {
				reasoningTokens = 0
			}
		}

		// Surface the model's reasoning summary (if any) as its own event so the
		// TUI can show it distinctly, collapsed by default. The
		// ThinkingBlocks themselves round-trip via the appended assistant
		// message; this event is purely for display. ReasoningTokens makes clear
		// that the visible text is only a provider-authored summary.
		if strings.TrimSpace(msg.Thinking) != "" {
			l.Emitter.Emit(event.Thinking, map[string]any{
				"text":             msg.Thinking,
				"blocks":           len(msg.ThinkingBlocks),
				"reasoning_tokens": reasoningTokens,
			})
		}

		// Capture per-turn token usage. resp.Usage is zero-valued for
		// backends that don't report it, so usage records zeros without error.
		u := resp.Usage
		// Normalize the input count so token classes are DISJOINT across
		// backends: OpenAI reports cached tokens as a SUBSET of
		// prompt_tokens (prompt_tokens_details.cached_tokens), while Anthropic
		// reports cache reads/writes separately from input_tokens. Subtract the
		// OpenAI-style cached count from Input so Input is always the fresh
		// (uncached) prompt tokens and cost = Σ(class × rate) never
		// double-counts cache hits. Anthropic-style usage
		// (cache_read_input_tokens set) is already disjoint and left alone.
		inputTokens := u.PromptTokens
		if u.CacheReadInputTokens == 0 && u.PromptTokensDetails != nil {
			if c := u.PromptTokensDetails.CachedTokens; c > 0 && c <= inputTokens {
				inputTokens -= c
			}
		}
		truncated := resp.Truncated()
		// A non-truncated turn that produced no tool call AND no content is a
		// degenerate stop: most often the whole output budget went to an
		// extended-thinking block that the model didn't follow with any visible
		// text, or the provider returned an odd stop reason (refusal/other). We
		// MUST NOT surface this as a bare empty assistant message — that confuses
		// the model (and any caller reading Result.Report). Synthesize a concise,
		// non-empty description of WHY the turn ended BEFORE the model_turn event
		// is emitted, so the synthesized text is recorded on the event and reopen/
		// replay reconstructs the identical non-empty turn (no replay.go change).
		// Truncated turns remain in the log but cannot count as a completed yield.
		noContentYield := false
		if len(msg.ToolCalls) == 0 && !truncated && strings.TrimSpace(msg.Content) == "" {
			msg.Content = noContentYieldReport(resp.StopReason)
			noContentYield = true
		}
		// Keep the provider-measured input for this completed request separate
		// from both the approximate request shape and cumulative billing totals.
		measuredInput := measuredProviderInput(u)
		turnUsage := event.Usage{
			Input: inputTokens, Output: u.CompletionTokens,
			CacheRead: u.GetCachedTokens(), CacheWrite: u.CacheCreationInputTokens,
			Total: u.TotalTokens, ReasoningTokens: reasoningTokens,
		}
		turnData := map[string]any{
			"text":                    msg.Content,
			"tool_calls":              len(msg.ToolCalls),
			"model_name":              ident.Name,
			"backend":                 ident.Backend,
			"model_id":                ident.ID,
			"stop_reason":             resp.StopReason,
			"truncated":               truncated,
			"duration_ms":             elapsedMS,
			"context_tokens_est":      requestEstimate.Tokens,
			"context_estimate_approx": true,
			"context_media_uncertain": requestEstimate.MediaUncertain,
			"context_window":          ident.ContextWindow,
			// thinking_blocks carries the signed/redacted reasoning blocks on the
			// ALWAYS-emitted model_turn (not the optional Thinking display event,
			// which is skipped when display is "omitted" yet still produces signed
			// blocks needed to replay the turn on Anthropic). This lets reopen
			// reconstruct the conversation losslessly.
			"thinking_blocks": toEventThinking(msg.ThinkingBlocks),
			"usage":           turnUsage,
		}
		if measuredInput > 0 {
			turnData["input_tokens_measured"] = measuredInput
		}
		if cacheKey != "" {
			turnData["prompt_cache_key"] = cacheKey
		}
		l.Emitter.Emit(event.ModelTurn, turnData)
		if err := l.durableEmitError(ctx); err != nil {
			return nil, err
		}
		l.recordInputMeasurement(ident, client, requestEstimate.RawTokens, measuredInput)
		if l.Activity != nil {
			l.Activity(ActivityUpdate{TurnComplete: true, Usage: turnUsage})
		}

		if len(msg.ToolCalls) == 0 {
			// Leave the pending input unanswered: partial/unsigned output must not
			// enter history. The whole cap usually went to one thinking block, so
			// re-ask the same request once at lower effort before failing.
			if truncated {
				if capRetryEffort != "" {
					return &Result{Report: msg.Content, Turns: turn, Truncated: true},
						fmt.Errorf("turn %d truncated at the output token cap with no tool call, also when retried at effort %q; ask for smaller steps, lower the effort, or raise max_tokens, then retry", turn, capRetryEffort)
				}
				if lower := capRetryEffortFor(ident.Backend, think); lower != "" {
					capRetryEffort = lower
					l.Emitter.Emit(event.Narration, map[string]any{"msg": fmt.Sprintf("turn %d spent the whole output cap without a tool call; retrying once at effort %q", turn, lower)})
					if err := l.durableEmitError(ctx); err != nil {
						return nil, err
					}
					continue
				}
				return &Result{Report: msg.Content, Turns: turn, Truncated: true},
					fmt.Errorf("turn %d truncated at the output token cap with no tool call; raise max_tokens or reduce thinking, then retry", turn)
			}
			// A non-truncated no-tool-call turn is a genuine end-of-turn yield (or
			// an odd stop like refusal): treat its text as the result. msg.Content
			// is guaranteed non-empty here — the pre-emit guard above synthesized a
			// concise stop-reason description for the empty-content case — so the
			// report is never blank and history never holds an empty assistant turn.
			if isRefusalStop(resp.StopReason) {
				// Provider-side safety refusal: keep the refused turn OUT of
				// history (the model_turn event above still records it — with its
				// stop_reason — for the transcript; ReplayHistory skips it the
				// same way on reopen). The history then still owes a response to
				// its last user/tool message, so a later Run — after the caller
				// switches models, or an explicit retry — re-runs the pending
				// turn cleanly instead of continuing a conversation the provider
				// has marked as refused (which, per documented semantics, would
				// keep being refused).
				return &Result{Report: msg.Content, Turns: turn, NoContent: noContentYield, Refused: true}, nil
			}
			l.history = append(l.history, msg)
			return &Result{Report: msg.Content, Turns: turn, NoContent: noContentYield}, nil
		}
		// The model acted, so later turns return to the configured effort.
		capRetryEffort = ""
		// Keep tool arguments exactly as emitted; invalid calls get error results.
		// Truncated reasoning blocks cannot be replayed safely.
		if truncated {
			msg.ThinkingBlocks = nil
		}
		l.history = append(l.history, msg)

		// deferred collects checkpoint messages (steered corrections, finished-job
		// notifications, budget notices) that arrive at MID-BATCH checkpoints —
		// after one tool result but before the rest of the SAME assistant turn's
		// tool calls have been answered. Posting them immediately would wedge a
		// user message between two tool results, splitting the tool_result blocks
		// that Anthropic requires to sit immediately after their tool_use message
		// (400: "tool_use ids were found without tool_result blocks immediately
		// after"). Instead they are posted once the whole batch is answered.
		// ReplayHistory applies the same rule when reconstructing history from the
		// event log (the events are recorded at the checkpoint, mid-batch).
		var deferred []UserMessage
		flushDeferred := func() {
			for _, m := range deferred {
				l.PostMessage(m)
			}
			deferred = nil
		}

		for ci, call := range msg.ToolCalls {
			callData := map[string]any{
				"name": call.Function.Name,
				"args": call.Function.Arguments,
				"id":   call.ID,
			}
			// Gemini rejects replayed calls without their thought signature, so
			// ReplayHistory restores it on reopen. Other backends never send it.
			if call.ThoughtSignature != "" {
				callData["thought_signature"] = call.ThoughtSignature
			}
			l.Emitter.Emit(event.ToolCall, callData)
			if err := l.durableEmitError(ctx); err != nil {
				return nil, err
			}
			if l.Activity != nil {
				l.Activity(ActivityUpdate{CurrentTool: call.Function.Name})
			}
			toolStart := time.Now()
			res := l.Tools.Dispatch(ctx, call)
			toolMS := time.Since(toolStart).Milliseconds()
			if tools.RestartSuspendedResult(res) {
				// A graceful daemon restart suspended this call (a blocked wait or
				// ask_user exits without claiming anything). Record no tool_result and
				// leave history untouched: the trailing tool_call stays unresolved in
				// the durable log, exactly where recovery resumes it. A tool that
				// finished first records its result as usual, so every claim it made is
				// matched by that result; the next durable-emit check then stops.
				return nil, context.Cause(ctx)
			}
			res.Content = boundToolResult(res.Content, res.IsError)
			resultData := map[string]any{
				"name":        call.Function.Name,
				"result":      res.Content,
				"error":       res.IsError,
				"images":      len(res.Images),
				"docs":        len(res.Documents),
				"id":          call.ID,
				"duration_ms": toolMS,
			}
			if output := tools.OutputMetadataOf(res); output != nil {
				resultData["result_kind"] = "bounded_projection"
				resultData["capture"] = output
				resultData["projection_bytes"] = len(res.Content)
				resultData["projection_lines"] = strings.Count(res.Content, "\n") + 1
			}
			// A display tool may attach a structured view for rich UI rendering
			// (LSP-style trees); it serializes into the event data under "view".
			if v := tools.ViewOf(res); v != nil {
				resultData["view"] = v
			}
			l.Emitter.Emit(event.ToolResult, resultData)
			if err := l.durableEmitError(ctx); err != nil {
				return nil, err
			}
			if l.Activity != nil {
				l.Activity(ActivityUpdate{})
			}
			l.appendToolResult(call.ID, res)
			if ctrl := tools.ControlOf(res); ctrl != nil && ctrl.Stop {
				// The model may batch a control-stop tool (e.g. finish) alongside
				// other tool calls in the SAME turn. Those later calls are never
				// dispatched, so they have no tool_result. If the session later
				// continues on this history (e.g. a user prod after the coordinator
				// finishes), Anthropic rejects an assistant tool_use with no matching
				// tool_result ("messages: ... tool_use ids were found without
				// tool_result blocks"). Append synthetic results for the undispatched
				// remainder so the history stays valid to replay/continue.
				for _, rem := range msg.ToolCalls[ci+1:] {
					l.appendToolResult(rem.ID, &gollama.ToolResult{
						Content: "(skipped: the session ended before this tool ran)",
					})
				}
				// Any checkpoint messages deferred earlier in this batch were
				// already recorded as delivered (job_notified /
				// user_input_delivered events), so they must enter the live
				// history too — after the batch's results, where they are valid.
				flushDeferred()
				report := ctrl.Report
				if report == "" {
					report = msg.Content
				}
				return &Result{Report: report, Turns: turn, NextMode: ctrl.Mode, NextPrompt: ctrl.Prompt, Blocked: ctrl.Blocked, HandoffJobs: ctrl.HandoffJobs}, nil
			}

			// Safe checkpoint after a tool result: pause-to-steer if requested.
			// Any returned messages are deferred to the end of the
			// batch (see above) so they never split this turn's tool results.
			if l.Steer != nil {
				var msgs []UserMessage
				var err error
				batchCtx := context.WithValue(ctx, toolBatchKey{}, true)
				if steer, ok := l.Steer.(MessageSteer); ok {
					msgs, err = steer.CheckpointMessages(batchCtx)
				} else {
					var texts []string
					texts, err = l.Steer.Checkpoint(batchCtx)
					for _, text := range texts {
						msgs = append(msgs, UserMessage{Text: text})
					}
				}
				if err != nil {
					return nil, err
				}
				if err := l.durableEmitError(ctx); err != nil {
					return nil, err
				}
				deferred = append(deferred, msgs...)
			}
		}
		// Batch fully answered: deliver any checkpoint messages that arrived
		// mid-batch, before the next turn.
		flushDeferred()
	}

	return &Result{Report: "(stopped: reached max turns)", Turns: maxTurns}, fmt.Errorf("reached max turns (%d)", maxTurns)
}
