// Versioned bridge contract for Mac Desk WKWebView integration alongside legacy __am* globals.
import { getReaderMode, getThemeMode, setReaderMode, setThemeMode, type ReaderMode, type ThemeMode } from "../app/prefs";
import { wakeLive } from "../lib/ws";
import { approveKeysOn, setApproveKeys } from "./keys";
import { layoutNow, toggleBar, type Bar, type Layout } from "./layout";

export interface AmBridge {
  version: number;
  features: {
    theme: boolean;
    layout: boolean;
    approveKeys: boolean;
    wake: boolean;
    pause: boolean;
    reader: boolean;
    find: boolean;
  };
  getTheme: () => ThemeMode;
  setTheme: (m: ThemeMode, silent?: boolean) => void;
  getLayout: () => Layout;
  toggleLayout: (b: Bar) => Layout;
  approveKeys: (on?: boolean) => boolean;
  wake: () => void;
  pause: (on: boolean) => void;
  getReader: () => ReaderMode;
  setReader: (m: ReaderMode) => void;
  openFind: () => boolean;
}

declare global {
  interface Window {
    __amBridge?: AmBridge;
    __amPause?: (on: boolean) => void;
  }
}

export function registerDeskBridge(opts: { pause?: boolean; layout?: boolean } = {}): () => void {
  if (typeof window === "undefined") return () => {};
  const bridge: AmBridge = {
    version: 1,
    features: {
      theme: true,
      layout: opts.layout ?? true,
      approveKeys: true,
      wake: true,
      pause: opts.pause ?? false,
      reader: true,
      find: true,
    },
    getTheme: getThemeMode,
    setTheme: (m, silent) => setThemeMode(m === "dark" || m === "system" ? m : "light", !silent),
    getLayout: layoutNow,
    toggleLayout: (b) => {
      if (b === "left" || b === "right" || b === "top") toggleBar(b);
      return layoutNow();
    },
    approveKeys: (on) => {
      if (typeof on === "boolean") setApproveKeys(on);
      return approveKeysOn();
    },
    wake: wakeLive,
    pause: (on) => {
      if (typeof window.__amPause === "function") window.__amPause(!!on);
    },
    getReader: getReaderMode,
    setReader: (m) => {
      if (m === "calm" || m === "technical" || m === "focus") setReaderMode(m);
    },
    openFind: () => {
      const ev = new CustomEvent("am-open-find", { cancelable: true });
      return !window.dispatchEvent(ev);
    },
  };
  window.__amBridge = bridge;
  return () => {
    if (window.__amBridge === bridge) delete window.__amBridge;
  };
}
