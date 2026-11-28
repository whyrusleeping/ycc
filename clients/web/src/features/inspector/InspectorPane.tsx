// Inspector pane contents for each InspectorItem kind.
import { useQuery } from "@tanstack/react-query";
import { useCallback, useEffect, useMemo, useState } from "react";
import { useParams } from "react-router";
import { formatReference, type FileReference } from "../files/fileReference";
import { client, errorMessage } from "../../api/client";
import { useTask } from "../../api/queries";
import { useSessionController, useSessionSnapshot } from "../session/useSession";
import { RowBody, rowTitle } from "../session/RowView";
import { InspectorResizer, InspectorStackScope, useInspector, type InspectorItem } from "./inspector";
import { PictureDetail } from "../attachments/SessionPicture";
import { DiffView } from "../code/CodeBlock";
import { FileLinksProvider, FileRef } from "../files/FileRef";
import { FileViewer } from "../files/FileViewer";
import { useSessionFileLinks } from "../files/links";
import { basename } from "../files/model";
import { useFileRead, type FileTarget } from "../files/preview";
import { CopyButton } from "../../ui/CopyButton";
import { reportPresentation } from "../session/report";
import { SessionSettingsPanel } from "../session/SessionSettings";
import { TaskDetailView } from "../backlog/TaskDetail";
import { normalizeTaskId } from "../backlog/model";
import { TaskLink } from "../backlog/parts";
import { MergePanel } from "../workstreams/MergePanel";
import { ActivityPanel } from "../activity/ActivityPanel";

export function InspectorPane() {
  const { item, open, close, back, canGoBack } = useInspector();
  // Activity is a live, polling view of one session: it follows the routed
  // session, and closes when the route leaves sessions.
  const { project: routeProject = "", sessionId: routeSession = "" } = useParams();
  const staleActivity = item?.kind === "activity" && item.sessionId !== routeSession;
  useEffect(() => {
    if (!staleActivity) return;
    if (routeSession) open({ kind: "activity", project: routeProject, sessionId: routeSession });
    else close();
  }, [staleActivity, routeProject, routeSession, open, close]);
  if (!item) return null;
  return (
    <aside className="inspector" aria-label="Inspector">
      <InspectorResizer />
      <div className="inspector-inner">
        <header className="inspector-head">
          {canGoBack && (
            <button type="button" className="btn ghost small" onClick={() => back()} aria-label="Back" title="Back" data-track="inspector.back">
              ←
            </button>
          )}
          <span className="inspector-title" title={item.kind === "file" ? item.path : undefined}>
            {inspectorTitle(item)}
          </span>
          <button type="button" className="btn ghost small" onClick={close} aria-label="Close inspector" data-track="inspector.close">
            ×
          </button>
        </header>
        <div className={`inspector-body${item.kind === "activity" ? " flush" : ""}`}>
          {item.kind === "activity" && !staleActivity && (
            <ActivityPanel key={`${item.project}\u0000${item.sessionId}`} project={item.project} sessionId={item.sessionId} />
          )}
          {item.kind === "row" && <RowInspector item={item} />}
          {item.kind === "workingChanges" && <WorkingChanges item={item} />}
          {item.kind === "commit" && <CommitDiff item={item} />}
          {item.kind === "picture" && (
            <PictureDetail
              key={item.attachmentId}
              session={item}
              picture={{ attachmentId: item.attachmentId, filename: item.filename, mediaType: item.mediaType }}
            />
          )}
          {item.kind === "task" && (
            <TaskDetailView key={`${item.project}\u0000${item.taskId}`} project={item.project} taskId={item.taskId} variant="inspector" />
          )}
          {item.kind === "file" && <FileInspector key={`${item.project}\u0000${item.sessionId}\u0000${item.path}`} item={item} />}
          {item.kind === "merge" && <MergePanel key={item.workstreamId} project={item.project} workstreamId={item.workstreamId} />}
          {item.kind === "sessionSettings" && (
            <SessionSettingsPanel key={`${item.project}\u0000${item.sessionId}`} project={item.project} sessionId={item.sessionId} />
          )}
        </div>
      </div>
    </aside>
  );
}

function inspectorTitle(item: InspectorItem): string {
  switch (item.kind) {
    case "row":
      return "Detail";
    case "workingChanges":
      return item.taskId ? `Working changes · task ${item.taskId}` : "Working changes";
    case "commit":
      return `Commit ${item.sha.slice(0, 12)}`;
    case "picture":
      return item.filename || "Picture";
    case "sessionSettings":
      return "Session settings";
    case "activity":
      return "Activity";
    case "task":
      return `Task ${item.taskId}`;
    case "merge":
      return `Merge · ${item.branch}`;
    case "file":
      return item.path ? `${basename(item.path)}${item.isDirectory ? "/" : ""}` : "Project root";
  }
}

function FileInspector({ item }: { item: Extract<InspectorItem, { kind: "file" }> }) {
  const inspector = useInspector();
  const [lines, setLines] = useState(item.lines);
  useEffect(() => setLines(item.lines), [item.lines]);
  const open = useCallback(
    (ref: FileReference) =>
      inspector.push({
        kind: "file",
        project: item.project,
        sessionId: item.sessionId,
        path: ref.path,
        isDirectory: ref.isDirectory,
        lines: ref.lines,
      }),
    [inspector, item.project, item.sessionId],
  );
  const target = { project: item.project, sessionId: item.sessionId, path: item.path };
  return (
    <div className="inspector-file">
      <div className="inspector-subtitle mono">
        {formatReference({ path: item.path, isDirectory: item.isDirectory, lines })}
        {item.sessionId && <span className="tag">worktree</span>}
        {!item.isDirectory && /^backlog\/[^/]+\.md$/.test(item.path) && <FileTaskLink target={target} />}
      </div>
      <FileViewer
        target={target}
        isDirectory={item.isDirectory}
        lines={lines}
        variant="inspector"
        onOpen={open}
        onLines={setLines}
      />
    </div>
  );
}

function FileTaskLink({ target }: { target: FileTarget }) {
  // A hand-written task file need not have a numeric prefix in its filename.
  const read = useFileRead(target);
  const file = read.isSuccess && !read.data.isBinary ? read.data : undefined;
  const id = useMemo(() => {
    if (!file) return "";
    const text = new TextDecoder().decode(file.data);
    const frontmatter = /^---\r?\n((?:[^\n]*\n)*?)---(?:\r?\n|$)/.exec(text)?.[1];
    const match = frontmatter?.match(/^id:[ \t]*(?:"([\w.-]+)"|'([\w.-]+)'|([\w.-]+))(?:[ \t]+#[^\r\n]*)?[ \t]*\r?$/m);
    return match ? normalizeTaskId(match[1] ?? match[2] ?? match[3]) : "";
  }, [file]);
  const task = useTask(target.project, id);
  // GetTask reads the project's backlog, while ReadFile can read a session's
  // worktree. Compare the backlog-relative location, not the checkout root.
  if (!id || !file || !task.isSuccess || task.data.id !== id ||
      !task.data.path.endsWith(`/${target.path}`)) return null;
  return (
    <InspectorStackScope>
      <TaskLink project={target.project} id={id} inInspector className="btn ghost small">
        Open task #{id}
      </TaskLink>
    </InspectorStackScope>
  );
}

function RowInspector({ item }: { item: Extract<InspectorItem, { kind: "row" }> }) {
  const controller = useSessionController(item.project, item.sessionId);
  const snap = useSessionSnapshot(controller);
  const index = snap.rows.findIndex((r) => r.id === item.rowId);
  const row = index >= 0 ? snap.rows[index] : undefined;
  const needsDetail = row?.detailAvailable ?? false;
  useEffect(() => {
    // Opening a row in the inspector is an explicit request for all of it.
    if (needsDetail) void controller.loadDetail(item.rowId);
  }, [controller, item.rowId, needsDetail]);
  const links = useSessionFileLinks(item.project, item.sessionId, "inspector");
  if (!row) return <p className="muted">This row is no longer loaded.</p>;
  return (
    <div className="inspector-row">
      <div className="inspector-subtitle">{rowTitle(row, reportPresentation(snap.rows, index))}</div>
      {snap.loadingDetail.has(row.id) && <p className="muted">Loading full detail…</p>}
      <FileLinksProvider value={links}>
        <RowBody row={row} full session={item} />
      </FileLinksProvider>
    </div>
  );
}

interface ReviewVerdict {
  rowId: string;
  verdict: string;
  heading: string;
  snapshot: string;
}

/** Loaded review rows of a session, newest first. */
function useSessionReviews(project: string, sessionId: string): ReviewVerdict[] {
  const controller = useSessionController(project, sessionId);
  const snap = useSessionSnapshot(controller);
  const out: ReviewVerdict[] = [];
  for (const r of snap.rows) {
    if (r.kind.type === "review") {
      out.push({ rowId: r.id, verdict: r.kind.verdict, heading: r.kind.text, snapshot: r.kind.reviewedSnapshot });
    }
  }
  return out.reverse();
}

function WorkingChanges({ item }: { item: Extract<InspectorItem, { kind: "workingChanges" }> }) {
  const q = useQuery({
    queryKey: ["workingChanges", item.project, item.sessionId, item.taskId ?? "", item.knownSnapshotId ?? ""],
    queryFn: ({ signal }) =>
      client.getWorkingChanges(
        {
          project: item.project,
          sessionId: item.sessionId,
          taskId: item.taskId ?? "",
          knownSnapshotId: item.knownSnapshotId ?? "",
        },
        { signal },
      ),
    refetchOnWindowFocus: false,
  });
  const reviews = useSessionReviews(item.project, item.sessionId);
  const links = useSessionFileLinks(item.project, item.sessionId, "inspector");
  if (q.isPending) return <p className="muted">Loading…</p>;
  if (q.isError) return <p className="error">{errorMessage(q.error)}</p>;
  const r = q.data;
  // Verdicts that covered a snapshot: the one this panel was opened from
  // first, then every other loaded review of the session.
  const linked = item.knownSnapshotId
    ? [
        ...reviews.filter((v) => v.snapshot === item.knownSnapshotId).slice(0, 1),
        ...reviews.filter((v) => v.snapshot !== item.knownSnapshotId),
      ]
    : reviews;
  const known = item.knownSnapshotId;
  return (
    <div className="diff-view">
      {known && (
        <div className={`review-link ${r.changedSinceKnown ? "changed" : "same"}`}>
          {item.verdict && <span className={`tag verdict-${item.verdict}`}>{item.verdict.toUpperCase()}</span>}{" "}
          <strong>{r.changedSinceKnown ? "Changed since review" : "Unchanged since review"}</strong>
          <div className="muted small">
            {item.reviewHeading ? `${item.reviewHeading}. ` : ""}
            {r.changedSinceKnown
              ? `The verdict covered snapshot ${known.slice(0, 12)}; the working tree has changed since.`
              : `The working tree still matches reviewed snapshot ${known.slice(0, 12)}.`}
          </div>
        </div>
      )}
      <div className="diff-meta">
        {r.scope && <span>{r.scope}</span>}
        {r.snapshotId && (
          <span>
            snapshot <span className="mono">{r.snapshotId.slice(0, 12)}</span>{" "}
            <CopyButton text={r.snapshotId} title="Copy snapshot id" what="snapshot_id" />
          </span>
        )}
        {r.baseCommit && (
          <span>
            base <span className="mono">{r.baseCommit.slice(0, 12)}</span>
          </span>
        )}
        <span>
          <span className="add">+{String(r.additions)}</span> <span className="del">−{String(r.deletions)}</span> in{" "}
          {r.pathsTotal} {r.pathsTotal === 1 ? "path" : "paths"}
        </span>
        {r.excludedDirtyPaths > 0 && <span>{r.excludedDirtyPaths} unrelated dirty paths excluded</span>}
        {r.truncated && <span className="tag warn">truncated</span>}
        <button type="button" className="btn ghost small" onClick={() => void q.refetch()} disabled={q.isFetching}>
          {q.isFetching ? "Refreshing…" : "Refresh"}
        </button>
      </div>
      {linked.length > 0 && (
        <div className="review-verdicts">
          <div className="label">Review verdicts in this session</div>
          <ul>
            {linked.map((v) => {
              const current = v.snapshot !== "" && v.snapshot === r.snapshotId;
              return (
                <li key={v.rowId}>
                  <span className={`tag verdict-${v.verdict}`}>{v.verdict.toUpperCase()}</span>{" "}
                  <span className="review-heading">{v.heading}</span>{" "}
                  {v.snapshot ? (
                    <span className={current ? "tag verdict-accept" : "tag"}>
                      {current ? "covers the current changes" : `snapshot ${v.snapshot.slice(0, 12)}`}
                    </span>
                  ) : (
                    <span className="tag">no snapshot</span>
                  )}
                </li>
              );
            })}
          </ul>
        </div>
      )}
      {r.paths.length > 0 && (
        <FileLinksProvider value={links}>
          <ul className="path-list">
            {r.paths.map((p) => (
              <li key={p}>
                <FileRef path={p} />
              </li>
            ))}
            {r.pathsTotal > r.paths.length && <li className="muted">… {r.pathsTotal - r.paths.length} more</li>}
          </ul>
        </FileLinksProvider>
      )}
      <DiffView diff={r.diff} truncated={Number(r.diffBytes) > new TextEncoder().encode(r.diff).length} />
    </div>
  );
}

function CommitDiff({ item }: { item: Extract<InspectorItem, { kind: "commit" }> }) {
  const q = useQuery({
    queryKey: ["commitDiff", item.project, item.sha],
    queryFn: ({ signal }) => client.getCommitDiff({ project: item.project, sha: item.sha }, { signal }),
    staleTime: Infinity,
  });
  return (
    <div className="diff-view">
      <div className="diff-meta">
        <span>
          commit <span className="mono">{item.sha}</span> <CopyButton text={item.sha} title="Copy commit sha" what="commit" />
        </span>
      </div>
      {q.isPending && <p className="muted">Loading…</p>}
      {q.isError && <p className="error">{errorMessage(q.error)}</p>}
      {q.isSuccess && <DiffView diff={q.data.diff} truncated={q.data.truncated} />}
    </div>
  );
}
