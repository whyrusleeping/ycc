import type { ReactNode } from "react";
import { useTaskExists } from "../../api/queries";
import { normalizeTaskId } from "./model";
import { TaskLink } from "./parts";

function BareTaskReference({ project, id }: { project: string; id: string }) {
  return useTaskExists(project, id) ? <TaskLink project={project} id={id} inInspector /> : id;
}

// Explicit #mentions allow shorthand. Bare IDs need their full spelling and prose
// boundaries: leave paths, versions, dates and identifiers alone.
const mentions = /(?<![\w#&/])#(\d{1,6})(?!\w)|(?<![^\s([{'"“‘—–])(\d{4,})(?=$|[\s)\]}'"”’!?;…—–]|[.,:](?![\w/]))/g;

/** Render task references without changing the spelling the author used. */
export function taskReferences(text: string, project: string | undefined): ReactNode {
  if (project === undefined) return text;
  const parts: ReactNode[] = [];
  let end = 0;
  for (const match of text.matchAll(mentions)) {
    parts.push(text.slice(end, match.index), match[1]
      ? <TaskLink key={match.index} project={project} id={normalizeTaskId(match[1])} inInspector>{match[0]}</TaskLink>
      : <BareTaskReference key={match.index} project={project} id={match[2]} />);
    end = match.index + match[0].length;
  }
  return parts.length ? [...parts, text.slice(end)] : text;
}
