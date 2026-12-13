// Cursor desktop chats: /api/cursor/chat/{sessionId}. Live through v3 events of kind "cursor" (key = sessionId).
import { useCallback, useEffect, useState } from "react";
import { req, type OThread } from "./orch";
import { onLiveEvent } from "../../lib/ws";

export type CursorDeliveryMode = "official-bridge" | "hook-hold" | "running-queue" | "desk-ax" | "idle";
export type CursorApprovalMode = "hook-gate" | "classic-ext" | "desk-ax" | "manual";

export interface CursorChat {
  sessionId: string;
  listening: boolean;
  listeningSince: number;
  queued: string[];
  bridge: boolean;
  officialBridge: boolean;
  extInstalled?: boolean;
  deskAx?: boolean;
  deskConnected?: boolean;
  deskAxTrusted?: boolean;
  cursorRunning?: boolean;
  fullAuto?: boolean;
  deliveryMode?: CursorDeliveryMode;
  approvalMode?: CursorApprovalMode;
  canContinueAcp?: boolean;
  canSend?: boolean;
}
const enc = encodeURIComponent;
const base = (sid: string) => `/api/cursor/chat/${enc(sid)}`;

export const cursorApi = {
  get: (sid: string) => req<CursorChat>("GET", base(sid)),
  send: (sid: string, text: string) => req<{ status: "sent" | "queued" }>("POST", `${base(sid)}/send`, { text }),
  continueAcp: (sid: string, text: string) => req<{ thread: OThread }>("POST", `${base(sid)}/continue-acp`, { text }),
  open: (sid: string, text: string) => req<{ plain?: boolean }>("POST", `${base(sid)}/open`, { text }),
  clear: (sid: string) => req<unknown>("POST", `${base(sid)}/clear`, {}),
  release: (sid: string) => req<unknown>("POST", `${base(sid)}/release`, {}),
};

/** The chat's state, refreshed on a "cursor" event and every 15 s while on. */
export function useCursorChat(sid: string, on: boolean) {
  const [chat, setChat] = useState<CursorChat | null>(null);
  const load = useCallback(() => {
    if (!on || !sid) return;
    cursorApi.get(sid).then(setChat, () => {});
  }, [sid, on]);
  useEffect(() => {
    setChat(null);
    if (!on || !sid) return;
    load();
    const t = window.setInterval(() => !document.hidden && load(), 15_000);
    const off = onLiveEvent((raw) => {
      const e = raw as unknown as { kind: string; key?: string; payload?: CursorChat };
      if (e.kind !== "cursor" || e.key !== sid) return;
      if (e.payload && typeof e.payload.listening === "boolean") setChat(e.payload);
      else load();
    });
    return () => (window.clearInterval(t), off());
  }, [sid, on, load]);
  return { chat, reload: load };
}
