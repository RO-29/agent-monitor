// localStorage-backed preferences. Keys are the legacy ones so an existing
// browser keeps its settings across the rewrite.
import { useSyncExternalStore } from "react";

export const KEYS = {
  theme: "agent-monitor-theme",
  reader: "agent-monitor-reader",
  prevReader: "agent-monitor-prev-reader",
  proseFont: "agent-monitor-prose-font",
  notify: "agent-monitor-notify",
  sound: "agent-monitor-sound",
  collapsed: "agent-monitor-collapsed",
  noAutoRegister: "agent-monitor-no-auto-register",
} as const;

function read(key: string): string | null {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}
function write(key: string, v: string | null) {
  try {
    if (v === null) localStorage.removeItem(key);
    else localStorage.setItem(key, v);
  } catch {
    /* storage blocked */
  }
  bump();
}

const listeners = new Set<() => void>();
let version = 0;
function bump() {
  version++;
  listeners.forEach((l) => l());
}
function usePrefsVersion() {
  return useSyncExternalStore(
    (l) => {
      listeners.add(l);
      return () => listeners.delete(l);
    },
    () => version,
    () => version,
  );
}

export type Theme = "dark" | "light";
export type ThemeMode = Theme | "system";
export type ReaderMode = "calm" | "technical" | "focus";
export type ProseFont = "serif" | "sans";
function systemTheme(): Theme {
  try {
    return window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
  } catch {
    return "dark";
  }
}
type ShellWindow = Window & {
  webkit?: { messageHandlers?: { theme?: { postMessage: (v: unknown) => void } } };
};

function notifyShellTheme(m: ThemeMode) {
  (window as ShellWindow).webkit?.messageHandlers?.theme?.postMessage(m);
}

export function getThemeMode(): ThemeMode {
  const v = read(KEYS.theme);
  return v === "dark" || v === "system" ? v : "light";
}
export function getTheme(): Theme {
  const m = getThemeMode();
  return m === "system" ? systemTheme() : m;
}
export function setThemeMode(m: ThemeMode, notify = true) {
  write(KEYS.theme, m);
  document.documentElement.dataset.theme = getTheme();
  if (notify) notifyShellTheme(m);
}
export function setTheme(t: Theme) {
  setThemeMode(t);
}
export function useTheme(): [Theme, () => void] {
  usePrefsVersion();
  const t = getTheme();
  return [t, () => setTheme(t === "dark" ? "light" : "dark")];
}
export function useThemeMode(): [ThemeMode, (m: ThemeMode) => void] {
  usePrefsVersion();
  return [getThemeMode(), (m) => setThemeMode(m)];
}

export function getReaderMode(): ReaderMode {
  const v = read(KEYS.reader);
  return v === "technical" || v === "focus" ? v : "calm";
}
export function getPrevReaderMode(): "calm" | "technical" {
  return read(KEYS.prevReader) === "technical" ? "technical" : "calm";
}
export function setReaderMode(m: ReaderMode) {
  if (m === "focus") {
    const cur = getReaderMode();
    if (cur !== "focus") write(KEYS.prevReader, cur);
  } else {
    write(KEYS.prevReader, m);
  }
  write(KEYS.reader, m);
  document.documentElement.dataset.reader = m;
}
export function exitFocusReader() {
  setReaderMode(getPrevReaderMode());
}
export function useReaderMode(): ReaderMode {
  usePrefsVersion();
  return getReaderMode();
}

export function getProseFont(): ProseFont {
  return read(KEYS.proseFont) === "sans" ? "sans" : "serif";
}
export function setProseFont(f: ProseFont) {
  write(KEYS.proseFont, f);
  document.documentElement.dataset.proseFont = f;
}
export function useProseFont(): ProseFont {
  usePrefsVersion();
  return getProseFont();
}

if (typeof document !== "undefined") {
  document.documentElement.dataset.reader = getReaderMode();
  document.documentElement.dataset.proseFont = getProseFont();
}

window.addEventListener("storage", (e) => {
  if (e.key === KEYS.theme) {
    document.documentElement.dataset.theme = getTheme();
    bump();
  } else if (e.key === KEYS.reader) {
    document.documentElement.dataset.reader = getReaderMode();
    bump();
  } else if (e.key === KEYS.proseFont) {
    document.documentElement.dataset.proseFont = getProseFont();
    bump();
  }
});
// "system" follows the OS; the Mac app drives the choice through these hooks.
try {
  window.matchMedia("(prefers-color-scheme: light)").addEventListener("change", () => {
    if (getThemeMode() !== "system") return;
    document.documentElement.dataset.theme = getTheme();
    notifyShellTheme("system");
    bump();
  });
} catch {
  /* no matchMedia */
}
declare global {
  interface Window {
    __amSetTheme?: (m: ThemeMode, silent?: boolean) => void;
    __amTheme?: () => ThemeMode;
  }
}
window.__amSetTheme = (m, silent) => setThemeMode(m === "dark" || m === "system" ? m : "light", !silent);
window.__amTheme = getThemeMode;

export function useBoolPref(key: string, def: boolean): [boolean, (v: boolean) => void] {
  usePrefsVersion();
  const raw = read(key);
  const v = raw === null ? def : raw !== "0";
  return [v, (nv) => write(key, nv ? "1" : "0")];
}

export function getNoAutoRegister(): string[] {
  try {
    const v = JSON.parse(read(KEYS.noAutoRegister) || "[]");
    return Array.isArray(v) ? v : [];
  } catch {
    return [];
  }
}
export function setNoAutoRegister(id: string, on: boolean) {
  const cur = new Set(getNoAutoRegister());
  if (on) cur.add(id);
  else cur.delete(id);
  write(KEYS.noAutoRegister, JSON.stringify([...cur]));
}
