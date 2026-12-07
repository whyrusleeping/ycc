// Whether file listings include dotfiles and dot-directories (ListFiles
// include_hidden; `.git` never lists). One browser-wide setting shared by the
// Files page and the inspector, remembered in localStorage.
import { useSyncExternalStore } from "react";

const KEY = "ycc.files.showHidden";

function load(): boolean {
  try {
    return localStorage.getItem(KEY) === "1";
  } catch {
    return false;
  }
}

let current = load();
const listeners = new Set<() => void>();
const subscribe = (listener: () => void) => {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
};

export function setShowHidden(show: boolean) {
  if (current === show) return;
  current = show;
  try {
    if (show) localStorage.setItem(KEY, "1");
    else localStorage.removeItem(KEY);
  } catch {
    // ignore
  }
  for (const listener of listeners) listener();
}

export function useShowHidden(): boolean {
  return useSyncExternalStore(subscribe, () => current);
}
