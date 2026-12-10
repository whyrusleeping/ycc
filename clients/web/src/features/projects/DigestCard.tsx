// The project home's "Since you last looked" card (GetProjectDigest, spec
// §18.5). It fetches once per visit and, once the card is on screen in a
// visible tab, advances the shared seen mark to the digest's as_of, so the
// next visit (here or on iOS) starts after it; the card itself stays until
// dismissed or the page is left.
import { useEffect, useState } from "react";
import { Link } from "react-router";
import { authStore } from "../../api/auth";
import { client, isUnauthorized } from "../../api/client";
import { paths } from "../../app/paths";
import type { GetProjectDigestResponse } from "../../gen/ycc/v1/ycc_pb";
import { TaskPreviewLink } from "../backlog/parts";
import { relativeTime } from "../sessions/feed";
import { DIGEST_GROUP_LIMIT, digestSummary } from "./digest";

/** Resolves once the tab is visible (at once when it already is). */
function whenVisible(signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (document.visibilityState === "visible") return resolve();
    const onChange = () => {
      if (document.visibilityState !== "visible") return;
      document.removeEventListener("visibilitychange", onChange);
      resolve();
    };
    document.addEventListener("visibilitychange", onChange);
    signal.addEventListener("abort", () => document.removeEventListener("visibilitychange", onChange));
  });
}

export function DigestCard({ project }: { project: string }) {
  const [digest, setDigest] = useState<GetProjectDigestResponse | null>(null);
  useEffect(() => {
    const abort = new AbortController();
    setDigest(null);
    void (async () => {
      try {
        const d = await client.getProjectDigest({ project }, { signal: abort.signal });
        if (abort.signal.aborted) return;
        setDigest(d);
        if (!d.changed) return;
        await whenVisible(abort.signal);
        if (!abort.signal.aborted) await client.markProjectDigestSeen({ project, seenThrough: d.asOf });
      } catch (err) {
        // A convenience card: stay hidden on errors (an older daemon lacks the RPC).
        if (isUnauthorized(err)) authStore.expire();
      }
    })();
    return () => abort.abort();
  }, [project]);

  const summary = digestSummary(digest);
  if (!digest || !summary) return null;
  const since = relativeTime(digest.since);
  return (
    <section className="digest-card" aria-label="Since you last looked">
      <div className="digest-card-head">
        <strong>Since you last looked</strong>
        <span className="digest-card-headline">· {summary.headline}</span>
        {since && (
          <span className="muted small" title={`Changes after ${new Date(digest.since).toLocaleString()}`}>
            ({since})
          </span>
        )}
        <span className="spacer" />
        <button
          type="button"
          className="btn ghost small icon-btn"
          aria-label="Dismiss"
          title="Dismiss"
          data-track="project.digest_dismiss"
          onClick={() => setDigest(null)}
        >
          ×
        </button>
      </div>
      {summary.groups.map((g) => (
        <div key={g.key} className="digest-card-group">
          <span className="digest-card-label">
            {g.label} ({g.tasks.length})
          </span>
          <span className="digest-card-tasks">
            {g.tasks.slice(0, DIGEST_GROUP_LIMIT).map((t) => (
              <TaskPreviewLink key={t.id} project={project} id={t.id} title={`${t.id} · ${t.title}`}
                className="task-link" data-track="project.digest_task">
                {t.id} {t.title}
              </TaskPreviewLink>
            ))}
            {g.tasks.length > DIGEST_GROUP_LIMIT &&
              (g.key === "owner" ? (
                <Link to={paths.yours()} className="muted small" data-track="project.digest_more">
                  +{g.tasks.length - DIGEST_GROUP_LIMIT} more
                </Link>
              ) : (
                <Link to={paths.backlog(project)} className="muted small" data-track="project.digest_more">
                  +{g.tasks.length - DIGEST_GROUP_LIMIT} more
                </Link>
              ))}
          </span>
        </div>
      ))}
      {summary.loop && (
        <div className="digest-card-group">
          <Link to={paths.loop(project)} className="digest-card-loop" data-track="project.digest_loop">
            {summary.loop}
          </Link>
        </div>
      )}
    </section>
  );
}
