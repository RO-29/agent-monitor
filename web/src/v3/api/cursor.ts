import type { Command } from "./delivery";
// Cursor desktop chats: /api/cursor/chat/{sessionId}. Live through v3 events of kind "cursor" (key = sessionId).
import { useCallback, useEffect, useRef, useState } from "react";
import { everyVisible } from "../../lib/poll";
import { ApiError } from "./client";
import { req, type OThread } from "./orch";
import { onLiveEvent } from "../../lib/ws";

export type CursorDeliveryMode = "official-bridge" | "hook-hold" | "running-queue" | "desk-ax" | "classic-ext" | "idle";
export type CursorApprovalMode = "hook-gate" | "classic-ext" | "desk-ax" | "manual";

export interface CursorQueuedItem {
  id?: string;
  text: string;
  images?: number;
  queuedAtMs?: number;
}

export interface CursorChat {
  sessionId: string;
  listening: boolean;
  listeningSince: number;
  queued: string[];
  cursorQueued?: CursorQueuedItem[];
  bridge: boolean;
  officialBridge: boolean;
  extInstalled?: boolean;
  deskAx?: boolean;
  deskConnected?: boolean;
  deskAxTrusted?: boolean;
  cursorRunning?: boolean;
  fullAuto?: boolean;
  subagentRunning?: boolean;
  deliveryMode?: CursorDeliveryMode;
  approvalMode?: CursorApprovalMode;
  canContinueAcp?: boolean;
  canSend?: boolean;
  stopped?: boolean;
  stopStatus?: "error" | "aborted" | "";
  stopReason?: string;
  stopDetail?: string;
  stopReqId?: string;
  stoppedAt?: number;
  canResume?: boolean;
  isSubagent?: boolean;
  parentSessionId?: string;
  parentTitle?: string;
  archived?: boolean;
  draft?: boolean;
}
const enc = encodeURIComponent;
const base = (sid: string) => `/api/cursor/chat/${enc(sid)}`;

export type CursorNativeQueueAction = "steer" | "send_now" | "edit" | "remove" | "move_to_new_chat";

export const cursorApi = {
  get: (sid: string) => req<CursorChat>("GET", base(sid)),
  send: (sid: string, text: string, command: Command, deliveryMode?: "send" | "queue" | "steer") =>
    req<{ status: "sent" | "queued" }>("POST", `${base(sid)}/send`, { text, deliveryMode, commandId: command.commandId }, command.generation),
  stop: (sid: string) => req<{ ok: boolean }>("POST", `${base(sid)}/stop`, {}),
  stopSubagents: (sid: string) => req<{ ok: boolean }>("POST", `${base(sid)}/stop-subagents`, {}),
  resume: (sid: string, key?: string) =>
    req<{ ok: boolean; alreadyRunning?: boolean; alreadyResolved?: boolean }>("POST", `${base(sid)}/resume`, key ? { key } : {}),
  dismissStop: (sid: string) => req<{ ok: boolean }>("POST", `${base(sid)}/dismiss-stop`, {}),
  nativeQueue: (sid: string, body: { action: CursorNativeQueueAction; index: number; text?: string }) =>
    req<{ ok: boolean }>("POST", `${base(sid)}/native-queue`, body),
  continueAcp: (sid: string, text: string) => req<{ thread: OThread }>("POST", `${base(sid)}/continue-acp`, { text }),
  open: (sid: string, text = "") => req<{ plain?: boolean }>("POST", `${base(sid)}/open`, { text }),
  remove: (sid: string, index: number, text?: string) =>
    req<unknown>("POST", `${base(sid)}/remove`, text !== undefined ? { index, text } : { index }),
  clear: (sid: string) => req<unknown>("POST", `${base(sid)}/clear`, {}),
  release: (sid: string) => req<unknown>("POST", `${base(sid)}/release`, {}),
};

export function isCursorAlreadyResolved(e: unknown): boolean {
  return e instanceof ApiError && e.status === 409 && !!(e.body as { alreadyResolved?: boolean } | undefined)?.alreadyResolved;
}

export type CursorChatStatus = "loading" | "ok" | "error";

/** The chat's state, refreshed on a "cursor" event and every 15 s while on. */
export function useCursorChat(sid: string, on: boolean) {
  const [chat, setChat] = useState<CursorChat | null>(null);
  const [status, setStatus] = useState<CursorChatStatus>("loading");
  const genRef = useRef(0);
  const load = useCallback(() => {
    if (!on || !sid) return;
    const gen = genRef.current;
    cursorApi.get(sid).then(
      (c) => {
        if (gen !== genRef.current) return;
        setChat(c);
        setStatus("ok");
      },
      () => {
        if (gen !== genRef.current) return;
        setStatus((prev) => (prev === "ok" ? "ok" : "error"));
      },
    );
  }, [sid, on]);
  useEffect(() => {
    genRef.current += 1;
    setChat(null);
    setStatus("loading");
    if (!on || !sid) return;
    load();
    const rawId = sid.startsWith("cursor:") ? sid.slice("cursor:".length) : sid;
    let lastWake = 0;
    const wakeLoad = () => {
      const now = Date.now();
      if (now - lastWake < 300) return;
      lastWake = now;
      load();
    };
    const stopPoll = everyVisible(wakeLoad, 15_000);
    const off = onLiveEvent((raw) => {
      const e = raw as unknown as { kind: string; key?: string; payload?: CursorChat };
      if (e.kind === "snapshot") return load();
      if (e.kind === "wake") return wakeLoad();
      if (e.kind !== "cursor" || (e.key !== sid && e.key !== rawId)) return;
      if (e.payload && typeof e.payload.listening === "boolean") {
        genRef.current += 1;
        setChat(e.payload);
        setStatus("ok");
      } else load();
    });
    return () => {
      genRef.current += 1;
      stopPoll();
      off();
    };
  }, [sid, on, load]);
  return { chat, status, reload: load };
}
