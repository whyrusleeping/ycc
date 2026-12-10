// `/settings`: daemon-wide configuration, ordered for someone setting ycc up:
// models (subscription logins + the model registry: ListModels / UpsertModel /
// RemoveModel / TestModel / DiscoverModels), which model does what (default
// roles via SetRoleConfig, reasoning via SetThinking, and the work
// implementation strategy), code review tiers (ListReviewTiers /
// UpsertReviewTier / RemoveReviewTier / SetReviewDefault), the daemon-wide
// quick replies (GetQuickReplies / SetQuickReplies), this browser's
// notifications, the read-only spend caps, per-project experimental settings
// (SetProjectSettings, stored in each project's .ycc/config.toml), and daemon
// health. Model and tier
// selects require Apply; changes persist to the daemon's ycc.toml; the daemon's
// error is shown verbatim. Mirrors iOS GlobalSettingsView and ReviewTiersView.
import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, useLocation, useNavigate } from "react-router";
import { client, errorMessage, isUnauthorized } from "../../api/client";
import { authStore } from "../../api/auth";
import {
  invalidateSubscriptions,
  queryKeys,
  useBudget,
  useHealth,
  useModels,
  useProjects,
  useQuickReplies,
  useReviewTiers,
  useSubscriptionAccounts,
} from "../../api/queries";
import { paths } from "../../app/paths";
import { useIntent } from "../../app/intents";
import type { ModelInfo, SubscriptionAccount } from "../../gen/ycc/v1/ycc_pb";
import { ConfirmDialog } from "../../ui/ConfirmDialog";
import { MenuButton } from "../../ui/Menu";
import { toast } from "../../ui/toast";
import { track } from "../../app/analytics";
import { levelsNamed, parseThinking, roleModelChoices, type ThinkingLevel } from "../session/settings";
import { ThinkingSelect } from "../session/ThinkingSelect";
import { budgetRows } from "../usage/model";
import { openAnthropicLogin, openGoogleLogin, openOpenAILogin } from "./AnthropicLogin";
import { ModelEditorDialog, type EditorTarget } from "./ModelEditor";
import { TierEditorDialog } from "./TierEditor";
import { SECTION_ALIASES, SETTINGS_SECTIONS as SECTIONS } from "./sections";
import { NotificationControls } from "../notify/NotifyControls";
import { QuickRepliesForm } from "../quickReplies/QuickRepliesEditor";
import { HealthPanel } from "../health/HealthPanel";
import { draftFromConfig, modelStatus, pricingLine, rolesOf, sortedModels, upsertModelRequest } from "./models";
import { draftFromTier, isRemovable, newTierDraft, tierBadge, tierPurpose, tierReviewerModels, tierSummary, type TierDraft } from "./tiers";
import { accountName, draftLimits, limitsDirty, limitsProblem, parseLimit, parsePriority, poolStatus, type LimitsDraft } from "./subscriptions";

export const SETTINGS_INTENT = "settings";

/** Apply a settings change; failures show inline and are recorded as `op` errors. */
function useApply(op: string) {
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const run = useCallback(async (what: string, call: () => Promise<unknown>, after?: () => void | Promise<void>): Promise<boolean> => {
    setBusy(what);
    setError(null);
    try {
      await call();
      await after?.();
      return true;
    } catch (err) {
      if (isUnauthorized(err)) authStore.expire();
      else {
        track.error(op, err);
        setError(errorMessage(err, "The change was not applied."));
      }
      return false;
    } finally {
      setBusy(null);
    }
  }, [op]);
  return { busy, error, setError, run };
}

export function SettingsPage() {
  const location = useLocation();
  const navigate = useNavigate();
  const models = useModels("");
  const [editor, setEditor] = useState<EditorTarget | null>(null);
  useIntent(
    SETTINGS_INTENT,
    useCallback((what: string) => {
      if (what === "addModel") setEditor({ kind: "new" });
    }, []),
  );
  // A deep link (/settings#models) scrolls once the sections have rendered,
  // and again on every later navigation to a section (palette, links, the
  // contents bar) even when Settings is already open: each navigation has
  // its own location key.
  const loaded = !models.isPending;
  const raw = decodeURIComponent(location.hash.slice(1));
  const hash = SECTION_ALIASES[raw] ?? raw;
  const firstScroll = useRef(true);
  useEffect(() => {
    if (!loaded || !hash) return;
    const smooth = !firstScroll.current;
    firstScroll.current = false;
    document.getElementById(`settings-${hash}`)?.scrollIntoView({ block: "start", behavior: smooth ? "smooth" : "auto" });
  }, [loaded, hash, location.key]);

  return (
    <div className="page settings-page">
      <header className="page-head">
        <h1>Settings</h1>
        <nav className="settings-toc" aria-label="Settings sections">
          {SECTIONS.map((s) => (
            <a
              key={s.id}
              href={`#${s.id}`}
              className="btn ghost small"
              onClick={(e) => {
                e.preventDefault();
                track.action("settings.toc", "click", { section: s.id });
                // The hash effect scrolls (also when the hash is unchanged).
                navigate({ hash: s.id }, { replace: true });
              }}
            >
              {s.title}
            </a>
          ))}
        </nav>
      </header>
      <p className="muted small settings-intro">
        These apply to the whole daemon: every project and every new session. A running session keeps its own choices; change those from
        its Settings panel.
      </p>
      {models.isPending ? (
        <p className="muted">Loading models…</p>
      ) : models.isError || !models.data ? (
        <p className="error" role="alert">{errorMessage(models.error, "Couldn’t load models.")}</p>
      ) : (
        <>
          <ModelsSection data={models.data} onEdit={setEditor} />
          <RolesSection data={models.data} />
          <ReviewTiersSection models={models.data.models} />
        </>
      )}
      <QuickRepliesSection />
      <Section id="notifications" title="Notifications" intro="Desktop notifications in this browser when a session needs you.">
        <NotificationControls />
      </Section>
      <BudgetSection />
      <ExperimentalSection />
      <Section id="health" title="Status">
        <HealthPanel />
      </Section>
      <ModelEditorDialog
        target={editor}
        existingNames={(models.data?.models ?? []).map((m) => m.name)}
        models={models.data?.models ?? []}
        onClose={() => setEditor(null)}
      />
    </div>
  );
}

/** The daemon-wide quick replies (projects add extras from the Projects page). */
function QuickRepliesSection() {
  const replies = useQuickReplies("");
  return (
    <Section
      id="quickReplies"
      title="Quick replies"
      intro={
        <>
          One-click messages above the composer (a swipe-in menu on iOS) when a session is idle. These apply to every project; a project can
          add its own from the <Link to={paths.projects()}>Projects</Link> page.
        </>
      }
    >
      {replies.isPending ? (
        <p className="muted">Loading…</p>
      ) : replies.isError ? (
        <p className="error" role="alert">{errorMessage(replies.error, "Couldn’t load quick replies.")}</p>
      ) : (
        <QuickRepliesForm scope={{ global: true }} initial={replies.data.global} emptyText="No quick replies: sessions won’t offer any." />
      )}
    </Section>
  );
}

function Section({ id, title, intro, children, actions }: { id: string; title: string; intro?: ReactNode; children: ReactNode; actions?: ReactNode }) {
  return (
    <section className="settings-card" id={`settings-${id}`} aria-labelledby={`settings-${id}-h`}>
      <div className="settings-card-head">
        <div>
          <h2 id={`settings-${id}-h`}>{title}</h2>
          {intro && <p className="settings-card-intro">{intro}</p>}
        </div>
        {actions}
      </div>
      {children}
    </section>
  );
}

/** Subscription logins: the daemon runs them and keeps the tokens. */
function Subscriptions() {
  const accounts = useSubscriptionAccounts("anthropic");
  const claude = accounts.data ?? [];
  return (
    <div className="settings-sub" id="settings-accounts">
      <h3 className="settings-subhead">Subscriptions</h3>
      <div className="settings-line">
        <div>
          <strong>Claude Pro or Max</strong>
          <div className="muted small">
            Used by Anthropic models set to sign in with a subscription. Higher-priority accounts are used first and equal priorities share
            sessions round-robin; at an account’s 7-day soft cap new sessions go elsewhere, and at its hard cap running ones move too.
          </div>
        </div>
        <button
          type="button"
          className="btn"
          data-track="settings.anthropicLogin"
          onClick={() => openAnthropicLogin(claude.length > 0 ? { addAccount: true } : {})}
        >
          {claude.length > 0 ? "Add account…" : "Connect Claude…"}
        </button>
      </div>
      {accounts.isError && <p className="error settings-error" role="alert">{errorMessage(accounts.error, "Couldn’t load Claude accounts.")}</p>}
      {claude.length > 0 && (
        <ul className="claude-accounts" aria-label="Claude accounts">
          {claude.map((a) => (
            <ClaudeAccountRow key={a.id} account={a} />
          ))}
        </ul>
      )}
      <div className="settings-line">
        <div>
          <strong>ChatGPT Plus or Pro</strong>
          <div className="muted small">Sign in, or reconnect an expired login. Used by OpenAI models set to sign in with a subscription.</div>
        </div>
        <button type="button" className="btn" data-track="settings.openaiLogin" onClick={() => openOpenAILogin()}>
          Connect ChatGPT…
        </button>
      </div>
      <div className="settings-line">
        <div>
          <strong>Google AI Pro or Ultra (unofficial)</strong>
          <div className="muted small">
            Used by Gemini models set to sign in with a subscription. This reuses the Antigravity CLI’s login, which Google’s terms forbid
            for third-party tools; Google has suspended accounts for it.
          </div>
        </div>
        <button type="button" className="btn" data-track="settings.googleLogin" onClick={() => openGoogleLogin()}>
          Connect Google…
        </button>
      </div>
      <p className="muted small">
        Usage windows and reset times are on the <Link to={paths.usage(null)}>Usage</Link> page.
      </p>
    </div>
  );
}

/** One Claude account: status, priority, 7-day caps, and its actions. */
function ClaudeAccountRow({ account: a }: { account: SubscriptionAccount }) {
  const qc = useQueryClient();
  const { busy, error, run } = useApply("settings.subscription");
  const [draft, setDraft] = useState<LimitsDraft>(() => draftLimits(a));
  const [removing, setRemoving] = useState(false);
  // A save or another client's change replaces the draft with what is stored.
  useEffect(() => setDraft(draftLimits(a)), [a.priority, a.softLimit, a.hardLimit]);
  const name = accountName(a);
  const status = poolStatus(a.poolStatus);
  const problem = limitsProblem(draft);
  const dirty = limitsDirty(draft, a);
  const update = (what: string, change: { disabled?: boolean; priority?: number; softLimit?: number; hardLimit?: number }) =>
    run(what, () => client.updateSubscriptionAccount({ provider: "anthropic", id: a.id, ...change }), () => invalidateSubscriptions(qc));
  const detail = [a.id !== name ? a.id : "", a.email].filter(Boolean).join(" · ");
  return (
    <li className="claude-account">
      <div className="claude-account-head">
        <div>
          <strong>{name}</strong>
          {detail && <span className="muted small"> {detail}</span>}
          <span className={`tag ${status.tone}`} title={a.statusMessage || undefined}>
            {status.label}
          </span>
          {a.activeLeases > 0 && (
            <span className="muted small">
              {a.activeLeases} {a.activeLeases === 1 ? "session" : "sessions"}
            </span>
          )}
        </div>
        <div className="claude-account-actions">
          <button
            type="button"
            className="btn ghost small"
            data-track="settings.subscription_toggle"
            disabled={busy !== null}
            onClick={() => void update(a.disabled ? "enable" : "disable", { disabled: !a.disabled })}
          >
            {a.disabled ? "Enable" : "Disable"}
          </button>
          <button
            type="button"
            className="btn ghost small"
            data-track="settings.subscription_reconnect"
            disabled={busy !== null}
            onClick={() => openAnthropicLogin({ accountId: a.id, label: a.label })}
          >
            Reconnect…
          </button>
          <button
            type="button"
            className="btn ghost small danger-text"
            data-track="settings.subscription_remove"
            disabled={busy !== null}
            onClick={() => setRemoving(true)}
          >
            Remove
          </button>
        </div>
      </div>
      <form
        className="claude-limits"
        onSubmit={(e) => {
          e.preventDefault();
          if (!dirty || problem) return;
          void update("limits", {
            priority: parsePriority(draft.priority) ?? 0,
            softLimit: parseLimit(draft.soft) ?? 0,
            hardLimit: parseLimit(draft.hard) ?? 0,
          });
        }}
      >
        <label className="field-label inline" title="Higher priority accounts are used first; equal priorities round-robin (default 0)">
          Priority
          <input
            type="number"
            className="field claude-limit"
            step={1}
            inputMode="numeric"
            placeholder="0"
            value={draft.priority}
            onChange={(e) => setDraft({ ...draft, priority: e.target.value })}
          />
        </label>
        <label className="field-label inline">
          7d soft %
          <input
            type="number"
            className="field claude-limit"
            min={0}
            max={100}
            step="any"
            inputMode="decimal"
            placeholder="off"
            value={draft.soft}
            onChange={(e) => setDraft({ ...draft, soft: e.target.value })}
          />
        </label>
        <label className="field-label inline">
          7d hard %
          <input
            type="number"
            className="field claude-limit"
            min={0}
            max={100}
            step="any"
            inputMode="decimal"
            placeholder="off"
            value={draft.hard}
            onChange={(e) => setDraft({ ...draft, hard: e.target.value })}
          />
        </label>
        <button type="submit" className="btn small" data-track="settings.subscription_limits" disabled={!dirty || !!problem || busy !== null}>
          Save
        </button>
      </form>
      {dirty && problem && <p className="warn small">{problem}</p>}
      {error && <p className="error settings-error" role="alert">{error}</p>}
      <ConfirmDialog
        open={removing}
        title={`Remove ${name}?`}
        body={`Sign the daemon out of the Claude account “${name}” and delete its settings? Sessions using it move to another account on their next turn.`}
        confirmLabel="Remove account"
        danger
        action="settings.remove_subscription"
        onCancel={() => setRemoving(false)}
        onConfirm={() => {
          setRemoving(false);
          void run("remove", () => client.removeSubscriptionAccount({ provider: "anthropic", id: a.id }), () => invalidateSubscriptions(qc));
        }}
      />
    </li>
  );
}

type ModelsData = NonNullable<ReturnType<typeof useModels>["data"]>;

function ModelOptions({ models, assigned }: { models: readonly ModelInfo[]; assigned: readonly string[] }) {
  return (
    <>
      {roleModelChoices(sortedModels(models), assigned).map((m) => (
        <option key={m.name} value={m.name}>
          {m.name}
          {m.disabled ? " (disabled)" : ""} · {m.model || m.backend}
        </option>
      ))}
    </>
  );
}

type Role = "coordinator" | "implementer";

const ROLE_TEXT = {
  coordinator: { title: "Main agent", hint: "Talks with you, plans, and writes the code in every session." },
  implementer: { title: "Implementer", hint: "Writes the code instead when work sessions hand it off (below)." },
} as const;

const THINKING_FIELD = { coordinator: "coordinatorThinking", implementer: "implementerThinking" } as const;

function RolesSection({ data }: { data: ModelsData }) {
  const qc = useQueryClient();
  const { busy, error, run } = useApply("settings.roles");
  const [roleModels, setRoleModels] = useState<Partial<Record<Role, string>>>({});
  const enabled = data.models.filter((m) => !m.disabled);
  const refresh = async () => {
    await qc.invalidateQueries({ queryKey: queryKeys.models("") });
    await qc.invalidateQueries({ queryKey: queryKeys.reviewTiers });
  };
  const setRole = (field: Role, name: string) => {
    if (name === data[field]) return;
    track.action("settings.role", "click", { role: field });
    void run(field, () => client.setRoleConfig({ sessionId: "", [field]: name }), async () => {
      await refresh();
      setRoleModels((draft) => {
        const next = { ...draft };
        delete next[field];
        return next;
      });
    });
  };
  // While a chosen model is unapplied, or any assignment is saving and
  // refreshing, a row's reasoning would target a model other than the one shown.
  const hold = (field: Role): ReasoningHold =>
    roleModels[field] && roleModels[field] !== data[field] ? "pending" : busy ? "saving" : null;
  const modelPick = (field: Role) => {
    const draft = roleModels[field];
    const changed = !!draft && draft !== data[field];
    return (
      <div className="role-pick">
        <select
          aria-label={`Default ${field} model`}
          value={draft ?? data[field]}
          disabled={!!busy}
          onChange={(e) => setRoleModels((d) => ({ ...d, [field]: e.target.value }))}
        >
          <ModelOptions models={data.models} assigned={[data[field]]} />
        </select>
        {changed && (
          <button type="button" className="btn primary small" aria-label={`Apply ${field} model`} disabled={!!busy} onClick={() => setRole(field, draft)}>
            Apply
          </button>
        )}
      </div>
    );
  };
  return (
    <Section id="roles" title="Who does what" intro="Each job in a session can use a different model. New sessions use these choices; reviewers are configured in Code review below.">
      {error && <p className="error settings-error" role="alert">{error}</p>}
      {enabled.length === 0 ? (
        <p className="muted">Add or enable a model above first.</p>
      ) : (
        <div className="role-rows">
          <RoleRow role="coordinator">
            {modelPick("coordinator")}
            <ReasoningPick data={data} role="coordinator" hold={hold("coordinator")} />
          </RoleRow>
          <RoleRow role="implementer">
            {modelPick("implementer")}
            <ReasoningPick data={data} role="implementer" hold={hold("implementer")} />
          </RoleRow>
        </div>
      )}
      <WorkImplementation current={data.workImplementation || "direct"} />
      <p className="muted small">
        Thinking is how long a model thinks before it answers: higher is slower and uses more of your plan or budget. It is stored per model,
        so roles that share a model share its level; review tiers can override it per reviewer.
      </p>
    </Section>
  );
}

function RoleRow({ role, children }: { role: keyof typeof ROLE_TEXT; children: ReactNode }) {
  const text = ROLE_TEXT[role];
  return (
    <div className="role-row">
      <div className="role-label">
        <strong>{text.title}</strong> <span className="chip">{role}</span>
        <div className="muted small">{text.hint}</div>
      </div>
      <div className="role-controls">{children}</div>
    </div>
  );
}

/** Why a role's reasoning picker is held: its model is chosen but unapplied, or an assignment is saving. */
type ReasoningHold = "pending" | "saving" | null;

function ReasoningPick({ data, role, hold = null }: { data: ModelsData; role: keyof typeof THINKING_FIELD; hold?: ReasoningHold }) {
  const qc = useQueryClient();
  const { busy, error, run } = useApply("settings.thinking");
  // Optimistic: a picked level shows at once; a failure reverts it.
  const [pending, setPending] = useState<ThinkingLevel | null>(null);
  const current = parseThinking(data[THINKING_FIELD[role]]);
  const supported = levelsNamed(data[role], data.models);
  const choose = async (level: ThinkingLevel) => {
    if (busy || level === current) return;
    track.action("settings.thinking", "click", { role, level });
    setPending(level);
    await run(role, () => client.setThinking({ sessionId: "", role, level }), () => qc.invalidateQueries({ queryKey: queryKeys.models("") }));
    setPending(null);
  };
  return (
    <label className="reasoning-pick">
      <span className="muted small">{hold === "pending" ? "Thinking · apply the model first" : "Thinking"}</span>
      <ThinkingSelect
        label={`${ROLE_TEXT[role].title} thinking`}
        busy={!!busy}
        disabled={hold !== null}
        value={pending ?? current}
        levels={supported}
        onChange={(level) => void choose(level as ThinkingLevel)}
      />
      {error && (
        <span className="error small" role="alert">
          {error}
        </span>
      )}
    </label>
  );
}

const WORK_CHOICES = [
  { value: "direct", label: "The main agent writes it", detail: "Default. Reviews are still done by separate reviewer agents." },
  { value: "delegate", label: "Hand it to the implementer", detail: "The main agent plans and checks; the implementer model writes the changes." },
] as const;

function WorkImplementation({ current }: { current: string }) {
  const qc = useQueryClient();
  const { busy, error, run } = useApply("settings.work_implementation");
  // Optimistic: the picked option shows at once; a failure reverts it.
  const [pending, setPending] = useState<string | null>(null);
  const shown = pending ?? current;
  const choose = async (value: string) => {
    if (value === current) return;
    track.action("settings.work_implementation", "click", { value });
    setPending(value);
    await run("work", () => client.setWorkImplementation({ implementation: value }), async () => {
      await qc.invalidateQueries({ queryKey: queryKeys.models("") });
      toast(`New work sessions will ${value === "direct" ? "edit code directly" : "delegate to an implementer"}.`, "info");
    });
    setPending(null);
  };
  return (
    <div className="settings-sub" id="settings-work">
      <h3 className="settings-subhead">In backlog work sessions, who writes the code?</h3>
      {error && <p className="error settings-error" role="alert">{error}</p>}
      <fieldset className="loop-options plain" disabled={!!busy}>
        <legend className="sr-only">Work implementation</legend>
        {WORK_CHOICES.map((o) => (
          <label key={o.value} className="radio-row">
            <input type="radio" name="settings-work-implementation" checked={shown === o.value} onChange={() => void choose(o.value)} />
            <span>
              <strong>{o.label}</strong> <span className="muted small">{o.detail}</span>
            </span>
          </label>
        ))}
      </fieldset>
      <p className="muted small">Applies from the next work session, including work loops.</p>
    </div>
  );
}

function ReviewTiersSection({ models }: { models: readonly ModelInfo[] }) {
  const qc = useQueryClient();
  const tiers = useReviewTiers();
  const { busy, error, run } = useApply("settings.review_tiers");
  const [editing, setEditing] = useState<TierDraft | null>(null);
  const [removing, setRemoving] = useState<string | null>(null);
  const modelNames = useMemo(() => sortedModels(models.filter((m) => !m.disabled)).map((m) => m.name), [models]);
  const list = tiers.data?.tiers ?? [];
  const def = tiers.data?.defaultTier ?? "";
  const [defaultTier, setDefaultTier] = useState<string | null>(null);
  const refresh = () => qc.invalidateQueries({ queryKey: queryKeys.reviewTiers });
  const removingTier = list.find((t) => t.name === removing);
  return (
    <Section
      id="reviews"
      title="Code review"
      intro="Before committing, the main agent picks how much review a change needs: a quick look of its own for tiny changes, one reviewer for ordinary ones, several in parallel for risky ones. These levels are called tiers."
      actions={
        <button type="button" className="btn small" data-track="settings.add_tier" onClick={() => setEditing(newTierDraft(modelNames[0] ?? ""))}>
          + Add tier
        </button>
      }
    >
      {error && <p className="error settings-error" role="alert">{error}</p>}
      {tiers.isPending ? (
        <p className="muted">Loading…</p>
      ) : tiers.isError ? (
        <p className="error" role="alert">{errorMessage(tiers.error, "Couldn’t load review tiers.")}</p>
      ) : (
        <>
          <div className="role-pick tier-default">
            <span>When the agent doesn’t choose, use</span>
            <select
              aria-label="Default review tier"
              value={defaultTier ?? def}
              disabled={!!busy}
              onChange={(e) => setDefaultTier(e.target.value)}
            >
              {list.map((t) => (
                <option key={t.name} value={t.name}>
                  {t.name}
                </option>
              ))}
            </select>
            {defaultTier && defaultTier !== def && (
              <button
                type="button"
                className="btn primary small"
                aria-label="Apply default tier"
                disabled={!!busy}
                onClick={() => {
                  track.action("settings.default_tier", "click");
                  void run("default", () => client.setReviewDefault({ name: defaultTier }), async () => {
                    await refresh();
                    setDefaultTier(null);
                  });
                }}
              >
                Apply
              </button>
            )}
          </div>
          <ul className="tier-list">
            {list.map((t) => {
              const badge = tierBadge(t);
              return (
                <li key={t.name} className="tier-row">
                  <div className="tier-main">
                    <div className="tier-name-line">
                      <strong>{t.name}</strong>
                      <span className={`tag${badge.tone === "warn" ? " warn" : badge.tone === "accent" ? " live" : ""}`}>{badge.label}</span>
                      {t.name === def && <span className="tag">default</span>}
                    </div>
                    <div className="small tier-summary">{tierSummary(t)}</div>
                    {tierPurpose(t) && <div className="muted small clamp-2">{tierPurpose(t)}</div>}
                  </div>
                  <button type="button" className="btn small" data-track="settings.edit_tier" onClick={() => setEditing(draftFromTier(t))}>
                    Edit
                  </button>
                  {isRemovable(t, def) ? (
                    <button type="button" className="btn ghost small danger-text" data-track="settings.remove_tier" onClick={() => setRemoving(t.name)}>
                      {t.builtin ? "Revert" : "Remove"}
                    </button>
                  ) : (
                    <span className="tier-action-spacer" />
                  )}
                </li>
              );
            })}
          </ul>
          <p className="muted small">
            The built-in tiers (self-review, standard, comprehensive) always exist; editing one saves your version, and Revert restores it.
          </p>
        </>
      )}
      <TierEditorDialog draft={editing} modelNames={modelNames} models={models} tierNames={list.map((t) => t.name)} onClose={() => setEditing(null)} />
      <ConfirmDialog
        open={removing !== null}
        title={removingTier?.builtin ? `Revert ${removing}?` : `Remove ${removing}?`}
        body={
          removingTier?.builtin
            ? `Remove the custom configuration for “${removing}”? The tier reverts to its built-in behaviour.`
            : `Remove the “${removing}” review tier from the daemon?`
        }
        confirmLabel={removingTier?.builtin ? "Revert tier" : "Remove tier"}
        danger
        action="settings.remove_tier"
        onCancel={() => setRemoving(null)}
        onConfirm={() => {
          const name = removing;
          setRemoving(null);
          if (name) void run("remove", () => client.removeReviewTier({ name }), refresh);
        }}
      />
    </Section>
  );
}

function ModelsSection({ data, onEdit }: { data: ModelsData; onEdit: (t: EditorTarget) => void }) {
  const qc = useQueryClient();
  const health = useHealth();
  const tiers = useReviewTiers();
  const { busy, error, run } = useApply("settings.models");
  const [removing, setRemoving] = useState<string | null>(null);
  const reviewerModels = useMemo(() => tierReviewerModels(tiers.data?.tiers ?? []), [tiers.data]);
  const roles = { coordinator: data.coordinator, implementer: data.implementer, reviewers: reviewerModels };
  const toggleEnabled = async (m: ModelInfo) => {
    // Flip availability through the full record so nothing else changes.
    await run(
      m.name,
      async () => {
        const cfg = (await client.getModelConfig({ name: m.name })).model;
        if (!cfg) throw new Error(`Model ${m.name} not found`);
        await client.upsertModel(upsertModelRequest({ ...draftFromConfig(cfg), enabled: m.disabled }));
      },
      () => qc.invalidateQueries({ queryKey: queryKeys.modelsAll }),
    );
  };
  return (
    <Section
      id="models"
      title="Models"
      intro="The AI models ycc can use. Connect a subscription, or add a model that uses an API key, any OpenAI-compatible endpoint, or a local Ollama server."
    >
      <Subscriptions />
      <div className="settings-sub">
        <div className="settings-card-head">
          <h3 className="settings-subhead">Configured models</h3>
          <button type="button" className="btn primary small" data-track="settings.addModel" onClick={() => onEdit({ kind: "new" })}>
            + Add model
          </button>
        </div>
        {error && <p className="error settings-error" role="alert">{error}</p>}
        <table className="models-table">
          <thead>
            <tr>
              <th>Model</th>
              <th>Status</th>
              <th>Used for</th>
              <th>
                <span className="sr-only">Actions</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {sortedModels(data.models).map((m) => {
              const assigned = rolesOf(m.name, roles);
              const check = health.data?.find((c) => c.id === `model:${m.name}`);
              const status = m.disabled ? { label: "disabled", tone: "muted" as const } : modelStatus(check);
              const price = pricingLine(m);
              return (
                <tr key={m.name} className={m.disabled ? "disabled" : ""}>
                  <td>
                    <button type="button" className="link model-name" data-track="settings.edit_model" onClick={() => onEdit({ kind: "edit", name: m.name })}>
                      {m.name}
                    </button>
                    <div className="muted small">
                      {m.backend} · <span className="mono">{m.model}</span>
                      {price && <> · {price}</>}
                    </div>
                  </td>
                  <td>
                    <span className={`model-status tone-${status.tone}`} title={check?.detail || undefined}>
                      {status.label}
                    </span>
                  </td>
                  <td>
                    {assigned.map((r) => (
                      <span key={r} className="tag live">
                        {r === "coordinator" ? "main agent" : r}
                      </span>
                    ))}
                    {m.subagentDisabled && (
                      <span className="tag" title="Agents can’t start subagents on it unless a session selects it">
                        no subagents
                      </span>
                    )}
                  </td>
                  <td className="row-menu">
                    <MenuButton
                      label="⋯"
                      ariaLabel={`Actions for ${m.name}`}
                      items={[
                        { id: "settings.edit_model", label: "Edit…", onSelect: () => onEdit({ kind: "edit", name: m.name }) },
                        { id: "settings.duplicate_model", label: "Duplicate…", onSelect: () => onEdit({ kind: "duplicate", name: m.name }) },
                        {
                          id: m.disabled ? "settings.enable_model" : "settings.disable_model",
                          label: m.disabled ? "Enable" : "Disable",
                          disabled: !!busy,
                          title: !m.disabled && assigned.length > 0 ? "Roles keep it assigned; move them to another model too" : undefined,
                          onSelect: () => void toggleEnabled(m),
                        },
                        {
                          id: "settings.remove_model",
                          label: "Remove…",
                          danger: true,
                          disabled: !!busy,
                          title: assigned.length ? "Models assigned to a role or review tier can’t be removed" : undefined,
                          onSelect: () => setRemoving(m.name),
                        },
                      ]}
                    />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
        <p className="muted small">
          Click a model to change its provider, model id, sign-in, pricing, or notes. API keys are never entered here: they stay on the
          daemon’s machine (<code>ycc token set NAME</code>), and a model refers to one by name. Disable a model to keep it without letting it run.
        </p>
      </div>
      <ConfirmDialog
        open={removing !== null}
        title={`Remove ${removing}?`}
        body={`Remove “${removing}” from the daemon and its ycc.toml? Models assigned to a role or review tier can’t be removed; usage history keeps its name.`}
        confirmLabel="Remove model"
        danger
        action="settings.remove_model"
        onCancel={() => setRemoving(null)}
        onConfirm={() => {
          const name = removing;
          setRemoving(null);
          if (name)
            void run("remove", () => client.removeModel({ name, persist: true }), async () => {
              await qc.invalidateQueries({ queryKey: queryKeys.modelsAll });
              toast(`Removed ${name}.`, "info");
            });
        }}
      />
    </Section>
  );
}

/** Per-project experimental settings; each project keeps its own in its .ycc/config.toml. */
function ExperimentalSection() {
  const qc = useQueryClient();
  const projects = useProjects();
  const { busy, error, run } = useApply("settings.experimental");
  return (
    <Section
      id="experimental"
      title="Experimental"
      intro="Per project, unlike the rest of this page: turning a feature on for one project leaves the others unchanged."
    >
      {projects.isPending ? (
        <p className="muted">Loading…</p>
      ) : projects.isError ? (
        <p className="error" role="alert">{errorMessage(projects.error, "Couldn’t load projects.")}</p>
      ) : projects.data.length === 0 ? (
        <p className="muted">No projects yet.</p>
      ) : (
        projects.data.map((p) => (
          <div key={p.name} className="settings-line">
            <div>
              <strong>{p.name}</strong>
              <div className="muted small">{p.path}</div>
            </div>
            <label className="check" title="Applies to sessions started or reopened after you turn it on; turning it off takes effect at once">
              <input
                type="checkbox"
                checked={p.sessionCoordination}
                disabled={!!busy}
                onChange={(e) => {
                  const on = e.target.checked;
                  track.action("settings.session_coordination", "click", { on });
                  void run(p.name, () => client.setProjectSettings({ project: p.name, sessionCoordination: on }), () =>
                    qc.invalidateQueries({ queryKey: queryKeys.projects }),
                  );
                }}
              />
              Session coordination
            </label>
          </div>
        ))
      )}
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
      <p className="muted small">
        Session coordination lets agents list the project’s other sessions and the files each has changed but not committed, and tells two
        sessions when they edit the same file. Turning it on applies to sessions started or reopened afterwards; turning it off takes effect at
        once.
      </p>
    </Section>
  );
}

function BudgetSection() {
  const budget = useBudget();
  return (
    <Section id="budget" title="Spending limits" intro="Caps that stop a session or a work loop when it reaches a cost or token limit.">
      {budget.isPending ? (
        <p className="muted">Loading…</p>
      ) : budget.isError ? (
        <p className="error" role="alert">{errorMessage(budget.error)}</p>
      ) : (
        <dl className="cap-list">
          {budgetRows(budget.data).map((r) => (
            <div key={r.label} className="cap-row">
              <dt>{r.label}</dt>
              <dd className={r.unlimited ? "muted" : ""}>{r.value}</dd>
            </div>
          ))}
        </dl>
      )}
      <p className="muted small">
        Set these in the <code>[budget]</code> section of the daemon’s ycc.toml. Spending so far is on the <Link to={paths.usage(null)}>Usage</Link>{" "}
        page.
      </p>
    </Section>
  );
}
