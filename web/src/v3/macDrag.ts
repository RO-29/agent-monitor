import type React from "react";

type DragWindow = Window & {
  webkit?: { messageHandlers?: { amDrag?: { postMessage: (v: string) => void } } };
};

const INTERACTIVE = "button, a, input, select, textarea, [role='button'], [role='tab'], [role='menuitem']";

// Lets empty top-bar regions drag or zoom the frameless macOS Desk window.
export function onTitlebarMouseDown(e: React.MouseEvent) {
  if (e.button !== 0 || e.detail >= 2) return;
  const t = e.target as HTMLElement | null;
  if (t?.closest(INTERACTIVE)) return;
  e.stopPropagation();
  (window as DragWindow).webkit?.messageHandlers?.amDrag?.postMessage("drag");
}

export function onTitlebarDoubleClick(e: React.MouseEvent) {
  const t = e.target as HTMLElement | null;
  if (t?.closest(INTERACTIVE)) return;
  e.stopPropagation();
  (window as DragWindow).webkit?.messageHandlers?.amDrag?.postMessage("zoom");
}
