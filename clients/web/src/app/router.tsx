// Route table (path helpers live in paths.ts).
import { createBrowserRouter } from "react-router";
import {
  BacklogRoutePage,
  CoordinationRoutePage,
  FilesRoutePage,
  HistoryRoutePage,
  HomePage,
  HostPerformanceRoutePage,
  MemoryRoutePage,
  NewSessionPage,
  NotFoundPage,
  PlansRoutePage,
  ProjectPage,
  ProjectsRoutePage,
  SessionPage,
  SettingsRoutePage,
  UsageRoutePage,
  WatchesRoutePage,
  WorkLoopRoutePage,
  WorkstreamsRoutePage,
  YourTasksRoutePage,
} from "./pages";
import { Shell } from "./Shell";

export function makeRouter() {
  return createBrowserRouter([
    {
      path: "/",
      element: <Shell />,
      children: [
        { index: true, element: <HomePage /> },
        { path: "new", element: <NewSessionPage /> },
        { path: "s/:sessionId", element: <SessionPage /> },
        { path: "host-performance", element: <HostPerformanceRoutePage /> },
        { path: "settings", element: <SettingsRoutePage /> },
        { path: "p/:project", element: <ProjectPage /> },
        { path: "p/:project/new", element: <NewSessionPage /> },
        { path: "p/:project/s/:sessionId", element: <SessionPage /> },
        { path: "backlog/:taskId?", element: <BacklogRoutePage /> },
        { path: "p/:project/backlog/:taskId?", element: <BacklogRoutePage /> },
        { path: "loop", element: <WorkLoopRoutePage /> },
        { path: "p/:project/loop", element: <WorkLoopRoutePage /> },
        { path: "workstreams", element: <WorkstreamsRoutePage /> },
        { path: "p/:project/workstreams", element: <WorkstreamsRoutePage /> },
        { path: "watches/:name?", element: <WatchesRoutePage /> },
        { path: "p/:project/watches/:name?", element: <WatchesRoutePage /> },
        { path: "files/*", element: <FilesRoutePage /> },
        { path: "p/:project/files/*", element: <FilesRoutePage /> },
        { path: "history", element: <HistoryRoutePage /> },
        { path: "p/:project/history", element: <HistoryRoutePage /> },
        { path: "memory", element: <MemoryRoutePage /> },
        { path: "p/:project/memory", element: <MemoryRoutePage /> },
        { path: "p/:project/plans/:name?", element: <PlansRoutePage /> },
        { path: "p/:project/live", element: <CoordinationRoutePage /> },
        { path: "projects", element: <ProjectsRoutePage /> },
        { path: "yours", element: <YourTasksRoutePage /> },
        { path: "usage", element: <UsageRoutePage /> },
        { path: "p/:project/usage", element: <UsageRoutePage /> },
        { path: "*", element: <NotFoundPage /> },
      ],
    },
  ]);
}
