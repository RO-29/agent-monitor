import type { Command } from "./delivery";
// Claude Code Desktop chats: /api/claude-desk/chat/{sessionId}.
import { useCallback, useEffect, useRef, useState } from "react";
import { everyVisible } from "../../lib/poll";
import { req } from "./orch";
import { onLiveEvent } from "../../lib/ws";

export interface ClaudeDeskChat {
  sessionId: string;
  bridgeReady: boolean;
  deskConnected: boolean;
  axTrusted: boolean;
  appRunning: boolean;
  running: boolean;
  canSend: boolean;
  deliveryMode: string;
  queued: string[];
  model: string;
  effort: string;
  mode: string;
}

const enc = encodeURIComponent;
const base = (sid: string) => `/api/claude-desk/chat/${enc(sid)}`;

export const claudeDeskApi = {
  get: (sid: string) => req<ClaudeDeskChat>("GET", base(sid)),
  send: (sid: string, text: string, command: Command) => req<{ status: "sent" | "queued" }>("POST", `${base(sid)}/send`, { text, commandId: command.commandId }, command.generation),
  stop: (sid: string) => req<{ ok: boolean }>("POST", `${base(sid)}/stop`, {}),
  open: (sid: string, text = "") => req<{ ok: boolean }>("POST", `${base(sid)}/open`, text ? { text } : {}),
  clear: (sid: string) => req<{ ok: boolean }>("POST", `${base(sid)}/clear`, {}),
};

export type ClaudeDeskStatus = "loading" | "ok" | "error";

/** Polls GET /api/claude-desk/chat/{id} every 15 s and reloads on live events. */
export function useClaudeDeskChat(sid: string, on: boolean) {
  const [chat, setChat] = useState<ClaudeDeskChat | null>(null);
  const [status, setStatus] = useState<ClaudeDeskStatus>("loading");
  const genRef = useRef(0);
  const load = useCallback(() => {
    if (!on || !sid) return;
    const gen = genRef.current;
    claudeDeskApi.get(sid).then(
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
    const rawId = sid.startsWith("claude:") ? sid.slice("claude:".length) : sid;
    let lastWake = 0;
    const wakeLoad = () => {
      const now = Date.now();
      if (now - lastWake < 300) return;
      lastWake = now;
      load();
    };
    const stopPoll = everyVisible(wakeLoad, 15_000);
    const off = onLiveEvent((raw) => {
      const e = raw as unknown as { kind: string; key?: string; payload?: ClaudeDeskChat };
      if (e.kind === "snapshot") return load();
      if (e.kind === "wake") return wakeLoad();
      if (e.kind !== "claude-desk" || (e.key !== sid && e.key !== rawId)) return;
      if (e.payload && typeof e.payload.bridgeReady === "boolean") {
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
