// Inline approval card for the Workspace chat: commands, file edits, questions and plans. Decides through the existing approval API.
import { createContext, useContext, useEffect, useRef, useState, useSyncExternalStore } from "react";
import { Link } from "react-router-dom";
import "../../styles/workspace.css"; // the card carries its own styles wherever it shows
import "../../styles/wave5.css";
import { showToast } from "../../../app/toast";
import { ApiError, v3 } from "../../api/client";
import { dropNeedsYou, refreshNeedsYou } from "../../api/needsYou";
import { agentCls, agentLabel, mockHooks, useOrch, type OItem, type ORequest } from "../../api/orch";
import type { Approval, DecideBody, PermOption, Question } from "../../api/types";
import { approvalProviderLabel, extractPlanMeta, isWave5ApprovalId, resolveWave5Approval, type CursorDaemonAskAnswer } from "../../api/wave5";
import { AllowGroup, canAlways, DenyTarget, diffLines, DiffView, type Line } from "../../components/ApprovalCard";
import { sentToTerminal, TermShownNote } from "../../components/TermShown";
import { approvalKeyOk, useApproveKeys } from "../../keys";
import { shortCwd } from "../../../lib/format";
import { useDraftMap } from "../../../lib/draft";
import { VoiceInput } from "../../../lib/voice";
import { Markdown } from "../../components/Markdown";
import { applyDecision, loadApprovals, agentName } from "../../live";

export type AskKind = "command" | "fileChange" | "permissions" | "question" | "plan";
export interface AskInfo {
  approvalId: string;
  agent: string;
  kind: AskKind;
  verb: string;
  body: string;
  questions?: Question[];
  plan?: string;
  risk?: Approval["risk"];
  riskReason?: string;
  always: boolean;
  approval?: Approval;
  from?: { id: string; title: string };
  options?: PermOption[];
  /** False while the approval record is not loaded yet; allow stays off until it is. */
  loaded: boolean;
  item?: OItem;
}

const KIND_VERB: Record<string, string> = { command: "wants to run", fileChange: "wants to edit files", permissions: "wants to use a tool", question: "asks", plan: "has a plan ready" };
const str = (v: unknown) => (typeof v === "string" ? v : "");
// ACP agents offer their own permission options; older daemons may only put them in input.
function optionsOf(a: Approval | undefined): PermOption[] | undefined {
  const raw = a?.options?.length ? a.options : Array.isArray(a?.input?.options) ? (a!.input.options as PermOption[]) : undefined;
  const ok = raw?.filter((o) => o && typeof o.optionId === "string" && typeof o.name === "string" && typeof o.kind === "string");
  return ok?.length ? ok : undefined;
}
type How = "allow" | "always" | "deny";
const howOf = (o: PermOption): How => {
  const k = typeof o.kind === "string" ? o.kind : "";
  return k === "allow_always" ? "always" : k.startsWith("reject") ? "deny" : "allow";
};

function questionsOf(a: Approval | undefined, item: OItem | undefined): Question[] {
  if (a?.questions?.length) return a.questions;
  const raw = a?.input?.questions;
  if (Array.isArray(raw)) return raw as Question[];
  const text = a?.summary || item?.text || "";
  return text ? [{ question: text, options: [] }] : [];
}

export function askFromRequest(r: ORequest, approval: Approval | undefined, item: OItem | undefined, agent: string): AskInfo {
  const kind: AskKind = r.kind;
  const plan = kind === "plan" ? approval?.plan || str(approval?.input?.plan) || item?.text || approval?.summary || "" : undefined;
  const body =
    str(approval?.input?.command) ||
    item?.command ||
    (item?.files?.length ? item.files.map((f) => f.path).join("\n") : "") ||
    approval?.summary ||
    item?.text ||
    r.kind;
  return {
    approvalId: r.approvalId,
    agent,
    kind,
    verb: KIND_VERB[r.kind] || "asks",
    body,
    questions: kind === "question" ? questionsOf(approval, item) : undefined,
    plan,
    risk: kind === "question" || kind === "plan" ? undefined : approval?.risk,
    riskReason: approval?.riskReason,
    always: kind === "question" || kind === "plan" ? false : approval ? canAlways(approval) : false,
    approval,
    options: kind === "question" || kind === "plan" ? undefined : optionsOf(approval),
    loaded: !!approval,
    item,
  };
}
export function askFromApproval(a: Approval): AskInfo {
  const cmd = str(a.input?.command);
  const isFile = a.kind === "permission" && FILE_WRITE.has(a.toolName);
  const kind: AskKind = a.kind === "question" ? "question" : a.kind === "plan" ? "plan" : isFile ? "fileChange" : cmd || SHELL.has(a.toolName) ? "command" : "permissions";
  const fp = str(a.input?.file_path) || str(a.input?.notebook_path) || str(a.input?.path);
  return {
    approvalId: a.id,
    agent: a.agent,
    kind,
    verb: a.kind === "question" ? "asks" : a.kind === "plan" ? "has a plan ready" : isFile ? "wants to edit files" : cmd ? "wants to run" : `wants ${a.toolName}`,
    body: a.kind === "plan" ? a.plan || a.summary : cmd || fp || a.summary,
    questions: a.kind === "question" ? questionsOf(a, undefined) : undefined,
    plan: a.kind === "plan" ? a.plan || str(a.input?.plan) || a.summary : undefined,
    risk: a.kind === "permission" ? a.risk : undefined,
    riskReason: a.riskReason,
    always: a.kind === "permission" && canAlways(a),
    approval: a,
    options: a.kind === "permission" ? optionsOf(a) : undefined,
    loaded: true,
  };
}

/** Sends one decision. A plan approval passes the tool input back, as ApprovalCard does. */
// The Mac app's web views carry message handlers; the daemon records where a decision came from.
// Only the Mac app registers these handlers; a plain WebKit page can expose an empty messageHandlers.
const MH = (window as unknown as { webkit?: { messageHandlers?: Record<string, unknown> } }).webkit?.messageHandlers;
const SURFACE: DecideBody["surface"] = MH?.approvals || MH?.layout ? "mac" : "web";

/** true when the daemon took the decision, else "elsewhere" (409, answered first) or the daemon's reason. */
export async function decideAskBody(
  ask: AskInfo,
  b: DecideBody,
  mock: boolean,
  silent = false,
  wave5Opts?: { cursorAnswers?: CursorDaemonAskAnswer[]; planUri?: string },
): Promise<true | string> {
  if (mock && mockHooks) {
    mockHooks.decide(ask.approvalId, b.behavior === "allow", b);
    return true;
  }
  const a = ask.approval;
  if (isWave5ApprovalId(ask.approvalId)) {
    try {
      const res = await resolveWave5Approval(ask.approvalId, b, wave5Opts);
      if (res === "elsewhere") {
        dropNeedsYou(ask.approvalId);
        void refreshNeedsYou();
        if (!silent) showToast("Already answered", "Another surface answered first.");
        return "elsewhere";
      }
      if (a) applyDecision({ ...a, state: b.behavior === "deny" ? "denied" : "allowed" });
      dropNeedsYou(ask.approvalId);
      void refreshNeedsYou();
      return true;
    } catch (e) {
      const elsewhere = e instanceof ApiError && e.status === 409;
      if (!silent) {
        if (elsewhere) showToast("Already answered", "Another surface answered first.");
        else showToast("Decision failed", (e as Error).message, { kind: "alert" });
      }
      void loadApprovals();
      void refreshNeedsYou();
      return elsewhere ? "elsewhere" : (e as Error).message;
    }
  }
  try {
    const r = await v3.decide(ask.approvalId, { surface: SURFACE, ...b });
    if (r && r.id) applyDecision(r);
    else if (a) applyDecision({ ...a, state: b.behavior === "deny" ? "denied" : "allowed" });
    return true;
  } catch (e) {
    const elsewhere = e instanceof ApiError && e.status === 409;
    if (!silent) {
      if (elsewhere) showToast("Already answered", "Another surface answered first.");
      else showToast("Decision failed", (e as Error).message, { kind: "alert" });
    }
    void loadApprovals();
    return elsewhere ? "elsewhere" : (e as Error).message;
  }
}

export function decideAsk(ask: AskInfo, how: How, mock: boolean, opt?: PermOption, extra?: Partial<DecideBody>, silent = false): Promise<true | string> {
  const o = opt || ask.options?.find((x) => howOf(x) === how && !String(x.kind).endsWith("_always")) || ask.options?.find((x) => howOf(x) === how);
  const b: DecideBody =
    how === "deny"
      ? { behavior: "deny" }
      : ask.kind === "plan"
        ? { behavior: "allow", updatedInput: ask.agent === "claude" ? ask.approval?.input : undefined }
        : { behavior: "allow", always: how === "always" || undefined };
  if (o) b.optionId = o.optionId;
  return decideAskBody(ask, { ...b, ...extra }, mock, silent);
}


// One keyboard dispatcher for every approval card on the page. a/d act on the focused card, else on
// the newest card in view, which carries a focus ring. Cards register themselves while mounted.
interface Slot {
  el: HTMLElement | null;
  act: (k: "a" | "A" | "d") => void;
}
const slots = new Map<string, Slot>();
let cur: string | null = null;
const curSubs = new Set<() => void>();
const setCur = (id: string | null) => {
  if (id === cur) return;
  cur = id;
  curSubs.forEach((f) => f());
};
function inView(el: HTMLElement) {
  const r = el.getBoundingClientRect();
  if (!r.height || r.bottom <= 0 || r.top >= window.innerHeight) return false;
  const box = el.closest(".wfeed")?.getBoundingClientRect();
  return !box || (r.bottom > box.top + 8 && r.top < box.bottom - 8);
}
function pickCur() {
  const act = document.activeElement;
  const list = [...slots.entries()].filter(([, s]) => s.el?.isConnected);
  const foc = list.find(([, s]) => act && s.el!.contains(act));
  if (foc) return setCur(foc[0]);
  const vis = list.filter(([, s]) => inView(s.el!)).sort(([, a], [, b]) => (a.el!.compareDocumentPosition(b.el!) & Node.DOCUMENT_POSITION_FOLLOWING ? -1 : 1));
  setCur(vis.length ? vis[vis.length - 1][0] : null);
}
let raf = 0;
const schedule = () => {
  if (!raf) raf = requestAnimationFrame(() => ((raf = 0), pickCur()));
};
function onKey(e: KeyboardEvent) {
  if (e.key !== "a" && e.key !== "A" && e.key !== "d") return;
  if ((document.activeElement as HTMLElement | null)?.closest(".apv")) return;
  if (!approvalKeyOk(e)) return;
  pickCur();
  const s = cur ? slots.get(cur) : undefined;
  if (!s) return;
  e.preventDefault();
  s.act(e.key);
}
function attach(on: boolean) {
  if (on) {
    window.addEventListener("keydown", onKey);
    document.addEventListener("scroll", schedule, true);
    document.addEventListener("focusin", schedule);
    document.addEventListener("focusout", schedule);
    window.addEventListener("resize", schedule);
  } else {
    window.removeEventListener("keydown", onKey);
    document.removeEventListener("scroll", schedule, true);
    document.removeEventListener("focusin", schedule);
    document.removeEventListener("focusout", schedule);
    window.removeEventListener("resize", schedule);
  }
}

/** False in the floating panel: no single-key approval there, and high risk needs a second click. */
export const AskKeysCtx = createContext(true);
/** A page that holds decisions (the Mac panel's 3 s Undo) passes its queue here; null sends at once. */
/** False hides the card's own header, for a page that draws its own (the Mac panel). */
export const AskHeadCtx = createContext(true);
export const DecideHookCtx = createContext<((label: string, fire: () => Promise<true | string>) => void) | null>(null);

function useAskSlot(id: string, act: (k: "a" | "A" | "d") => void) {
  const on = useContext(AskKeysCtx);
  const actRef = useRef(act);
  actRef.current = act;
  const slot = useRef<Slot>({ el: null, act: (k) => actRef.current(k) });
  useEffect(() => {
    if (!on) return;
    slots.set(id, slot.current);
    if (slots.size === 1) attach(true);
    schedule();
    return () => {
      slots.delete(id);
      if (!slots.size) attach(false);
      if (cur === id) setCur(null);
      schedule();
    };
  }, [id, on]);
  const ref = (el: HTMLDivElement | null) => {
    slot.current.el = el;
  };
  const isCur = useSyncExternalStore(
    (f) => (curSubs.add(f), () => curSubs.delete(f)),
    () => on && cur === id,
  );
  return { ref, isCur };
}

/** Two-press confirmation guard for high-risk permissions and plans (4 s window). */
function useTwoStepConfirm(id: string) {
  const [armedKey, setArmedKey] = useState<string | null>(null);
  const armedRef = useRef<{ key: string; at: number } | null>(null);
  const timer = useRef<number>(0);
  const clear = () => {
    window.clearTimeout(timer.current);
    armedRef.current = null;
    setArmedKey(null);
  };
  useEffect(() => {
    clear();
    return clear;
  }, [id]);
  const check = (key: string): boolean => {
    const curArmed = armedRef.current;
    if (curArmed && curArmed.key === key && Date.now() - curArmed.at < 4000) {
      clear();
      return true;
    }
    window.clearTimeout(timer.current);
    armedRef.current = { key, at: Date.now() };
    setArmedKey(key);
    timer.current = window.setTimeout(clear, 4000);
    return false;
  };
  return { armedKey, check, clear };
}

/** Per card: one decision in flight. */
function useDecide() {
  const hook = useContext(DecideHookCtx);
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const busy = busyKey !== null;
  const flight = useRef(false);
  const run = async (fn: () => Promise<true | string>, label = "Sent", actKey = "run") => {
    if (hook) return hook(label, fn);
    if (flight.current) return;
    flight.current = true;
    setBusyKey(actKey);
    try {
      await fn();
    } finally {
      flight.current = false;
      setBusyKey(null);
    }
  };
  return { busy, busyKey, hasHook: !!hook, flight, run };
}

function Head({ ask }: { ask: AskInfo }) {
  const riskCls = ask.risk === "high" ? "p-err" : ask.risk === "low" ? "p-ok" : "p-need";
  const prov = approvalProviderLabel(ask.approval);
  return (
    <div className="hd">
      <span className="st need">● Needs you</span>
      {ask.from && (
        <Link className="wfrom trunc" to={`/w/${encodeURIComponent(ask.from.id)}`}>
          {ask.from.title}
        </Link>
      )}
      <span className={`wag ${agentCls(ask.agent)}`}>{agentLabel(ask.agent)}</span>
      {prov && <span className="w5-prov-tag">{prov}</span>}
      <span>{ask.verb}</span>
      {ask.risk && <span className={`pill ${riskCls}`}>{ask.risk} risk</span>}
    </div>
  );
}

function RiskLine({ ask }: { ask: AskInfo }) {
  if (!ask.risk || ask.risk === "low" || !ask.riskReason) return null;
  return (
    <div className={`wrisk ${ask.risk}`}>
      <b>Why {ask.risk} risk:</b> {ask.riskReason}
    </div>
  );
}

/** Full text with a visible cut marker and a Show all toggle; never cuts in silence. */
export function FullText({ text, label, lines = 8, chars: max = 600 }: { text: string; label: string; lines?: number; chars?: number }) {
  // A long single line wraps many times on a phone, so the character limit is smaller there.
  const chars = typeof window !== "undefined" && window.matchMedia("(max-width: 760px)").matches ? Math.min(max, 240) : max;
  const [all, setAll] = useState(label === "Command" || label === "Tool input");
  const ls = text.split("\n");
  const long = ls.length > lines || text.length > chars;
  let shown = text;
  if (long && !all) {
    shown = ls.slice(0, lines).join("\n");
    if (shown.length > chars) shown = shown.slice(0, chars);
  }
  const hidden = text.length - shown.length;
  return (
    <div className="wfull">
      <pre aria-label={label} className={all ? "all" : ""}>
        {shown}
        {long && !all && <span className="wcut">{`\n… ${hidden.toLocaleString()} more characters not shown`}</span>}
      </pre>
      {long && (
        <button className="btn sm ghost" onClick={() => setAll(!all)} aria-expanded={all}>
          {all ? "Show less" : `Show all (${ls.length.toLocaleString()} ${ls.length === 1 ? "line" : "lines"}, ${text.length.toLocaleString()} characters)`}
        </button>
      )}
    </div>
  );
}

function DiffLines({ lines }: { lines: Line[] }) {
  const [all, setAll] = useState(false);
  const MAX = 60;
  const long = lines.length > MAX;
  return (
    <div className="wfull">
      <DiffView lines={long && !all ? [...lines.slice(0, MAX), { k: "h", t: `… ${lines.length - MAX} more lines not shown` }] : lines} />
      {long && (
        <button className="btn sm ghost" onClick={() => setAll(!all)} aria-expanded={all}>
          {all ? "Show less" : `Show all ${lines.length.toLocaleString()} lines`}
        </button>
      )}
    </div>
  );
}

const SHELL = new Set(["Bash", "shell", "exec_command", "local_shell", "unified_exec", "shell_command", "container.exec", "exec"]);
const FILE_WRITE = new Set(["Write", "Edit", "MultiEdit", "NotebookEdit", "StrReplace", "Delete", "apply_patch", "ApplyPatch"]);
const cmdText = (v: unknown) => (typeof v === "string" ? v : Array.isArray(v) ? v.map(String).join(" ") : "");

/** The exact thing the user approves: the full command, the diff of an edit, or the full tool input. */
function AskBody({ ask }: { ask: AskInfo }) {
  const a = ask.approval;
  if (!a) {
    const files = ask.item?.files;
    return (
      <>
        {ask.item?.command ? <FullText text={ask.item.command} label="Command" /> : files?.length ? (
          <ul className="wfiles mono">
            {files.map((f) => (
              <li key={f.path}>
                {f.path} <span className="add">+{f.add}</span> <span className="del">−{f.del}</span>
              </li>
            ))}
          </ul>
        ) : (
          <FullText text={ask.body} label="Request" />
        )}
        <div className="wnote-s">Loading the full request from the daemon. Allow stays off until it loads.</div>
      </>
    );
  }
  const input = a.input || {};
  const cmd = cmdText(input.command) || cmdText(input.cmd);
  const diff = diffLines(a.toolName, input, Infinity);
  const json = Object.keys(input).length ? JSON.stringify(input, null, 2) : "";
  return (
    <>
      <div className="wtool">
        <span className="mono">{a.toolName}</span>
        {a.cwd && <span className="muted"> in {shortCwd(a.cwd)}</span>}
      </div>
      {a.notes?.map((n) => (
        <div key={n} className="wnote-s">
          {n}
        </div>
      ))}
      {cmd && (SHELL.has(a.toolName) || !diff) ? (
        <>
          <FullText text={cmd} label="Command" />
          {!SHELL.has(a.toolName) && json && <FullText text={json} label="Tool input" lines={10} />}
        </>
      ) : diff ? (
        <DiffLines lines={diff} />
      ) : json ? (
        <FullText text={json} label="Tool input" lines={24} />
      ) : (
        <FullText text={a.summary || ask.body} label="Request" />
      )}
    </>
  );
}

/** The rule that Always adds: offered daemon allowlist entries, or agent-monitor's alwaysPattern. */
function alwaysRule(a: Approval): string {
  const offered = a.input?.offeredAllowlistEntries;
  if (Array.isArray(offered) && offered.length > 0) {
    const entries = offered.filter((x): x is string => typeof x === "string" && x.length > 0);
    if (entries.length > 0) return `Cursor allowlist: ${entries.join(", ")}`;
  }
  let pat = "";
  if (SHELL.has(a.toolName)) {
    const keep: string[] = [];
    for (const t of a.summary.split(/\s+/).filter(Boolean)) {
      if (keep.length === 3 || t.startsWith("-") || /[/=$'"&|;]/.test(t)) break;
      keep.push(t);
    }
    pat = keep.length ? `${keep.join(" ")}*` : a.summary;
  } else if (FILE_WRITE.has(a.toolName) && a.summary.startsWith("/") && !a.summary.includes(" ")) {
    pat = `${a.summary.slice(0, a.summary.lastIndexOf("/")) || "/"}/*`;
  }
  return `allow ${agentName(a.agent)} ${a.toolName}${pat ? ` when the input matches "${pat}"` : " with any input"}, in ${shortCwd(a.cwd)} and below`;
}

function KeyHint({ k, show }: { k: string; show: boolean }) {
  const on = useContext(AskKeysCtx);
  return show && on ? <span className="kbd">{k}</span> : null;
}

function Card({ ask, label, isCur, slotRef, children }: { ask: AskInfo; label: string; isCur: boolean; slotRef: (el: HTMLDivElement | null) => void; children: React.ReactNode }) {
  const keysOn = useApproveKeys();
  const head = useContext(AskHeadCtx);
  return (
    <div ref={slotRef} className={`wask ${isCur && keysOn ? "cur" : ""}`} role="group" aria-label={`${label}: ${agentLabel(ask.agent)} ${ask.verb}`} tabIndex={0} data-ask={ask.approvalId}>
      {head && <Head ask={ask} />}
      <TermShownNote a={ask.approval} />
      {sentToTerminal(ask.approval) ? <pre className="wsent">{ask.body}</pre> : children}
    </div>
  );
}

function QuestionAsk({ ask }: { ask: AskInfo }) {
  const { mock } = useOrch();
  const keysOn = useApproveKeys();
  const qs = ask.questions || [];
  const qKey = (q: Question) => q.id || q.question;
  const [picked, setPicked] = useState<Record<string, string[]>>({});
  const [secretOther, setSecretOther] = useState<Record<string, string>>({});
  const [otherOf, setOtherOf, clearOther] = useDraftMap(`apv:${ask.approvalId}`);
  const seededFor = useRef("");
  useEffect(() => {
    if (seededFor.current === ask.approvalId) return;
    seededFor.current = ask.approvalId;
    qs.forEach((q, i) => {
      if (!q.isSecret && q.prefill && !otherOf(i)) setOtherOf(i, q.prefill);
    });
  }, [ask.approvalId, qs, otherOf, setOtherOf]);
  const other = Object.fromEntries(qs.map((q, i) => [qKey(q), q.isSecret ? secretOther[qKey(q)] || "" : otherOf(i)])) as Record<string, string>;
  const setOtherVal = (q: Question, i: number, v: string) => {
    if (q.isSecret) setSecretOther((prev) => ({ ...prev, [qKey(q)]: v }));
    else setOtherOf(i, v);
  };
  const d = useDecide();
  const single = qs.length === 1 && !qs[0].multiSelect && qs[0].options.length > 0;

  const optKey = (o: { id?: string; label: string }, idx: number) => (o.id ? `id:${o.id}` : `idx:${idx}:${o.label}`);

  // Answer keys prefer q.id when present, falling back to the question text.
  const submit = (over?: Record<string, string[]>, clearIdx?: number) => {
    const src = over || picked;
    const otherVal = (q: Question, i: number) => (i === clearIdx ? "" : (other[qKey(q)] || "").trim());
    const missing = qs.filter((q, i) => !(src[qKey(q)] || []).length && !otherVal(q, i)).length;
    if (missing) return showToast("Answer every question", `${missing} of ${qs.length} still need an answer.`);
    const out: Record<string, string> = {};
    const daemonAnswers: CursorDaemonAskAnswer[] = [];
    qs.forEach((q, i) => {
      const k = qKey(q);
      const ov = otherVal(q, i);
      const selKeys = q.multiSelect ? [...(src[k] || [])] : ov ? [] : [...(src[k] || [])];
      const matched = selKeys
        .map((sk) => q.options.find((o, optIdx) => optKey(o, optIdx) === sk))
        .filter((o): o is Question["options"][number] => Boolean(o));
      const p = matched.map((o) => o.label);
      if (ov) p.push(ov);
      if (p.length) out[k] = p.join(", ");
      const selIds = matched.map((o) => o.id || o.label);
      if (selIds.length || ov) {
        daemonAnswers.push({
          questionId: k,
          selectedOptionIds: selIds.length ? selIds : undefined,
          freeformText: ov || undefined,
        });
      }
    });
    if (!Object.keys(out).length) return;
    clearOther();
    setSecretOther({});
    const masked = qs.some((q) => q.isSecret);
    const fire = () => decideAskBody(ask, { behavior: "allow", answers: out }, mock, d.hasHook, { cursorAnswers: daemonAnswers });
    void d.run(fire, masked ? "Answered" : "Answered: " + Object.values(out).join(", "), "allow");
  };
  const decline = () => void d.run(() => decideAskBody(ask, { behavior: "deny", message: "The user declined to answer." }, mock, d.hasHook), "Declined", "deny");
  const { ref, isCur } = useAskSlot(ask.approvalId, (k) => {
    if (k === "a") showToast("Pick an answer", "Questions need an option or a typed answer.");
    else if (k === "d") decline();
  });
  const answered = qs.filter((q) => (picked[qKey(q)] || []).length || other[qKey(q)]?.trim()).length;

  return (
    <Card ask={ask} label="Question" isCur={isCur} slotRef={ref}>
      {qs.map((q, idx) => {
        const k = qKey(q);
        const showOther = q.isOther !== false || q.options.length === 0;
        return (
          <div key={k} className="wq" data-done={(picked[k] || []).length || other[k]?.trim() ? 1 : 0}>
            <div className="wq-t">
              {q.header && <span className="pill p-mute">{q.header}</span>}
              <span>{q.question}</span>
              {q.multiSelect && <span className="muted xs">pick any</span>}
            </div>
            {q.options.length > 0 && (
              <div className="wq-opts" role={q.multiSelect ? "group" : "radiogroup"}>
                {q.options.map((o, optIdx) => {
                  const ok = optKey(o, optIdx);
                  const on = (picked[k] || []).includes(ok);
                  return (
                    <button
                      key={ok}
                      className={`wq-o ${on ? "on" : ""}`}
                      role={q.multiSelect ? "checkbox" : "radio"}
                      aria-checked={on}
                      disabled={d.busy}
                      onClick={() => {
                        const cur = picked[k] || [];
                        const next = q.multiSelect ? (on ? cur.filter((x) => x !== ok) : [...cur, ok]) : [ok];
                        const all = { ...picked, [k]: next };
                        setPicked(all);
                        if (!q.multiSelect) setOtherVal(q, idx, "");
                        if (single) submit(all, idx);
                      }}
                    >
                      <span className={`wq-box ${q.multiSelect ? "sq" : ""}`} aria-hidden />
                      <span className="wq-l">
                        <b>{o.label}</b>
                        {o.description && <small>{o.description}</small>}
                        {o.preview && (
                          <div className="wq-prev">
                            <Markdown text={o.preview} />
                          </div>
                        )}
                      </span>
                    </button>
                  );
                })}
              </div>
            )}
            {showOther &&
              (q.isSecret ? (
                <input
                  type="password"
                  className="inp wq-other"
                  placeholder={q.placeholder || (q.options.length ? "Other: type a secret answer" : "Type a secret answer")}
                  value={other[k] || ""}
                  disabled={d.busy}
                  onChange={(e) => {
                    const v = e.target.value;
                    setOtherVal(q, idx, v);
                    if (!q.multiSelect && v.trim()) setPicked((prev) => ({ ...prev, [k]: [] }));
                  }}
                  onKeyDown={(e) => {
                    e.stopPropagation();
                    if (e.key === "Enter") submit();
                  }}
                />
              ) : q.header?.toLowerCase() === "editor" ? (
                <textarea
                  className="inp wq-other"
                  rows={4}
                  placeholder={q.placeholder || "Type your response (⌘↵ to send)"}
                  value={other[k] || ""}
                  disabled={d.busy}
                  onChange={(e) => {
                    const v = e.target.value;
                    setOtherOf(idx, v);
                    if (!q.multiSelect && v.trim()) setPicked((prev) => ({ ...prev, [k]: [] }));
                  }}
                  onKeyDown={(e) => {
                    e.stopPropagation();
                    if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && !e.nativeEvent.isComposing) {
                      e.preventDefault();
                      submit();
                    }
                  }}
                />
              ) : (
                <VoiceInput
                  className="inp wq-other"
                  placeholder={q.placeholder || (q.options.length ? "Other: type an answer" : "Type an answer")}
                  value={other[k] || ""}
                  disabled={d.busy}
                  onChange={(v) => {
                    setOtherOf(idx, v);
                    if (!q.multiSelect && v.trim()) setPicked((prev) => ({ ...prev, [k]: [] }));
                  }}
                  onKeyDown={(e) => {
                    e.stopPropagation();
                    if (e.key === "Enter") submit();
                  }}
                />
              ))}
          </div>
        );
      })}
      <div className="btns">
        {(!single || Object.values(other).some((v) => v.trim())) && (
          <button className="btn allow" data-k="a" disabled={d.busy || answered < qs.length} onClick={() => submit()}>
            {d.busyKey === "allow" ? "Sending…" : `Send answer${qs.length > 1 ? ` (${answered}/${qs.length})` : ""}`}
          </button>
        )}
        <button className="btn deny" data-k="d" disabled={d.busy} onClick={decline}>
          {d.busyKey === "deny" ? "Declining…" : <>Decline <KeyHint k="d" show={isCur && keysOn} /></>}
        </button>
      </div>
    </Card>
  );
}

const DEFAULT_PLAN_MODES: { id: string; label: string }[] = [
  { id: "manual", label: "Manual edits" },
  { id: "acceptEdits", label: "Auto-accept edits" },
  { id: "auto", label: "Auto mode" },
];

function PlanAsk({ ask }: { ask: AskInfo }) {
  const { mock } = useOrch();
  const keysOn = useApproveKeys();
  const d = useDecide();
  const [keep, setKeep] = useState(false);
  const [msg, setMsg] = useState("");
  const allowedPrompts = ask.approval?.allowedPrompts?.length
    ? ask.approval.allowedPrompts
    : Array.isArray(ask.approval?.input?.allowedPrompts)
      ? (ask.approval!.input.allowedPrompts as unknown[]).map((p) => (typeof p === "string" ? p : typeof (p as { prompt?: string })?.prompt === "string" ? (p as { prompt: string }).prompt : JSON.stringify(p)))
      : [];
  const rawPlanOpts = ask.approval?.planOptions?.length ? ask.approval.planOptions : undefined;
  const acpPlanOpts = ask.approval?.options?.filter((o) => !String(o.kind || "").startsWith("reject"));
  const modeChoices = acpPlanOpts?.length
    ? acpPlanOpts.map((o) => ({ id: o.optionId, label: o.name, isOptionId: true }))
    : rawPlanOpts
      ? rawPlanOpts.map((label) => ({ id: label, label, isOptionId: false }))
      : DEFAULT_PLAN_MODES.map((m) => ({ ...m, isOptionId: false }));
  const [pickedMode, setPickedMode] = useState(modeChoices[0]?.id || "manual");
  useEffect(() => {
    setPickedMode(modeChoices[0]?.id || "manual");
  }, [ask.approvalId]); // eslint-disable-line react-hooks/exhaustive-deps
  const planMeta = extractPlanMeta(ask.approval?.input);
  const confirm = useTwoStepConfirm(ask.approvalId);
  const approve = () => {
    if (!confirm.check("allow")) return;
    const sel = modeChoices.find((m) => m.id === pickedMode);
    const updatedInput =
      ask.agent === "claude"
        ? ask.approval?.input
        : planMeta.planUri
          ? { ...(ask.approval?.input || {}), planUri: planMeta.planUri }
          : undefined;
    const body: DecideBody = {
      behavior: "allow",
      updatedInput,
      ...(sel?.isOptionId ? { optionId: sel.id } : pickedMode ? { planMode: pickedMode } : {}),
    };
    const fire = () => decideAskBody(ask, body, mock, d.hasHook, { planUri: planMeta.planUri || undefined });
    void d.run(fire, "Plan approved", "allow");
  };
  const keepPlanning = (m?: string) => {
    confirm.clear();
    const reason = (m ?? msg).trim() || "Keep planning. Do not start yet.";
    const fire = () => decideAskBody(ask, { behavior: "deny", message: reason }, mock, d.hasHook);
    void d.run(fire, "Keep planning", "deny");
  };
  const { ref, isCur } = useAskSlot(ask.approvalId, (k) => {
    if (d.flight.current) return;
    if (k === "a") {
      if (!ask.loaded) return showToast("Still loading", "Wait for the plan to load, then approve it.");
      approve();
    } else if (k === "d") keepPlanning("");
  });
  return (
    <Card ask={ask} label="Plan approval" isCur={isCur} slotRef={ref}>
      <div className="btns">
        <button className="btn allow" data-k="a" disabled={d.busy || !ask.loaded} onKeyDown={(e) => { if (e.repeat && e.key === "Enter") e.preventDefault(); }} onClick={approve}>
          {d.busyKey === "allow" ? "Approving…" : <>{confirm.armedKey === "allow" ? "Confirm plan" : "Approve plan"} <KeyHint k="a" show={isCur && keysOn} /></>}
        </button>
        {keep ? (
          <button className="btn" data-k="d" disabled={d.busy} onClick={() => keepPlanning()}>
            {d.busyKey === "deny" ? "Sending…" : "Send and keep planning"}
          </button>
        ) : (
          <button className="btn" data-k="d" disabled={d.busy} onClick={() => setKeep(true)}>
            Keep planning <KeyHint k="d" show={isCur && keysOn} />
          </button>
        )}
      </div>
      {confirm.armedKey === "allow" && <div className="warmed">Press again to confirm plan approval</div>}
      {keep && (
        <textarea
          className="inp wkeep"
          rows={2}
          autoFocus
          value={msg}
          placeholder="What should change in the plan? (optional)"
          onChange={(e) => setMsg(e.target.value)}
          onKeyDown={(e) => {
            e.stopPropagation();
            if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) keepPlanning();
            if (e.key === "Escape") setKeep(false);
          }}
        />
      )}
      {modeChoices.length > 1 && (
        <div className="wa-pmodes" role="radiogroup" aria-label="Execution mode">
          {modeChoices.map((m) => (
            <button
              key={m.id}
              type="button"
              role="radio"
              aria-checked={pickedMode === m.id}
              className={`wa-pmode ${pickedMode === m.id ? "on" : ""}`}
              disabled={d.busy}
              onClick={() => setPickedMode(m.id)}
            >
              {m.label}
            </button>
          ))}
        </div>
      )}
      {(planMeta.isProject || planMeta.planUri) && (
        <div className="w5-plan-badges">
          {planMeta.isProject && <span className="w5-project-tag">Project plan</span>}
          {planMeta.planUri && <span className="w5-uri-tag mono" title={planMeta.planUri}>{planMeta.planUri}</span>}
        </div>
      )}
      <div className="wplan">
        <Markdown text={ask.plan || ask.body} collapseAt={40} />
      </div>
      {planMeta.phases.length > 0 && (
        <div className="w5-plan-meta">
          <div className="w5-phases">
            <div className="w5-phases-h">Phases ({planMeta.phases.length})</div>
            {planMeta.phases.map((ph, idx) => (
              <div key={`${ph.name}-${idx}`} className="w5-phase-card">
                <div className="w5-phase-name">{idx + 1}. {ph.name}</div>
                {ph.todos.length > 0 && (
                  <ul className="w5-phase-todos">
                    {ph.todos.map((td, j) => (
                      <li key={j}>
                        <span>{td.content}</span>
                        {td.status && <span className="w5-phase-status">({td.status})</span>}
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            ))}
          </div>
        </div>
      )}
      {allowedPrompts.length > 0 && (
        <div className="wa-prompts">
          <div className="wa-prompts-h">Pre-authorized prompts</div>
          <ul>
            {allowedPrompts.map((p, i) => (
              <li key={i} className="mono">{p}</li>
            ))}
          </ul>
        </div>
      )}
    </Card>
  );
}

function PermAsk({ ask }: { ask: AskInfo }) {
  const { mock } = useOrch();
  // Deny with a reason: the button, or a page key (Desk, Threads) that points DenyTarget at this card.
  const target = useContext(DenyTarget);
  const [denyOpen, setDenyOpen] = useState(false);
  const [why, setWhy] = useState("");
  const [editOpen, setEditOpen] = useState(false);
  const [editDraft, setEditDraft] = useState("");
  const [editErr, setEditErr] = useState("");
  useEffect(() => {
    if (target.id === ask.approvalId) setDenyOpen(true);
  }, [target.id, ask.approvalId]);
  useEffect(() => {
    setEditOpen(false);
    setEditDraft("");
    setEditErr("");
  }, [ask.approvalId]);
  const closeDeny = () => {
    setDenyOpen(false);
    setWhy("");
    if (target.id === ask.approvalId) target.clear();
  };
  const a = ask.approval;
  const isShellCmd = !!a && SHELL.has(a.toolName) && typeof a.input?.command === "string";
  const canEditInput = ask.agent === "claude" && ask.loaded && !!a && !ask.options && a.source !== "terminal-shown";
  const keysOn = useApproveKeys();
  const d = useDecide();
  const high = ask.risk === "high" || !ask.risk || editOpen;
  const confirm = useTwoStepConfirm(JSON.stringify([ask.approvalId, a?.input, ask.options, ask.risk]));
  const toggleEdit = () => {
    confirm.clear();
    if (editOpen) {
      setEditOpen(false);
      setEditErr("");
      return;
    }
    if (!a) return;
    setEditDraft(isShellCmd ? String(a.input.command || "") : JSON.stringify(a.input || {}, null, 2));
    setEditErr("");
    setEditOpen(true);
  };
  const buildEditedInput = (): Record<string, unknown> | null => {
    if (!editOpen || !a) return null;
    if (isShellCmd) return { ...(a.input || {}), command: editDraft };
    try {
      const parsed = JSON.parse(editDraft) as unknown;
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        setEditErr("Tool input must be a JSON object.");
        return null;
      }
      setEditErr("");
      return parsed as Record<string, unknown>;
    } catch (e) {
      setEditErr((e as Error).message);
      return null;
    }
  };
  const editSig = editOpen ? `\0edit:${editDraft}` : "";
  const go = (how: How, o?: PermOption, extra?: Partial<DecideBody>, actKey?: string) => {
    if (how !== "deny" && !ask.loaded) return;
    const key = actKey || (o ? `opt:${o.optionId}` : how);
    const confirmKey = `${key}${editSig}`;
    if (how !== "deny" && high && !confirm.check(confirmKey)) return;
    if (how === "deny") confirm.clear();
    let merged = extra;
    if (editOpen && how !== "deny") {
      const edited = buildEditedInput();
      if (!edited) return;
      merged = { ...extra, updatedInput: edited };
    }
    void d.run(() => decideAsk(ask, how, mock, o, merged, d.hasHook), o ? o.name : how === "deny" ? "Denied" : how === "always" ? "Always allowed" : "Allowed", key);
  };
  const denyWith = (stop: boolean) => {
    go("deny", undefined, { message: why.trim() || undefined, interrupt: stop || undefined }, stop ? "deny-stop" : "deny-why");
    closeDeny();
  };
  const firstAllow = ask.options?.find((o) => howOf(o) === "allow");
  const firstAlways = ask.options?.find((o) => howOf(o) === "always");
  const firstDeny = ask.options?.find((o) => howOf(o) === "deny");
  const { ref, isCur } = useAskSlot(ask.approvalId, (k) => {
    if (d.flight.current) return;
    if (k === "d") return ask.options ? (firstDeny ? go("deny", firstDeny) : undefined) : go("deny");
    if (!ask.loaded) return showToast("Still loading", "Wait for the full request to load, then allow it.");
    if (editOpen) return showToast("Editing input", "Use the Allow button to send your edited input.");
    if (k === "A") {
      if (ask.options) return firstAlways ? go("always", firstAlways) : undefined;
      if (ask.always) go("always", undefined, undefined, "always");
      return;
    }
    if (ask.options && !firstAllow) return;
    go("allow", ask.options ? firstAllow : undefined, undefined, ask.options ? `opt:${firstAllow!.optionId}` : "allow");
  });
  const hint = (k: string) => <KeyHint k={k} show={isCur && keysOn} />;
  // A Claude request that carries permission_suggestions can also write the CLI's own rule.
  const claudeRule = ask.always && ask.agent === "claude" && !!ask.approval?.suggestions?.length;
  const offersAlways = ask.options ? ask.options.some((o) => o.kind === "allow_always") && !!ask.approval?.alwaysOk : ask.always;
  const optEntries = ask.options ? ask.options.map((o, i) => ({ o, i })) : [];
  const splitOpts = optEntries.length > 2 && !!(firstAllow || firstDeny);
  const priOpts = splitOpts ? optEntries.filter(({ o }) => o === firstAllow || o === firstDeny) : optEntries;
  const secOpts = splitOpts ? optEntries.filter(({ o }) => o !== firstAllow && o !== firstDeny) : [];
  const renderOpt = ({ o, i }: { o: PermOption; i: number }) => {
    const how = howOf(o);
    const k = `opt:${o.optionId}`;
    const armed = confirm.armedKey === `${k}${editSig}`;
    return (
      <button key={o.optionId} className={`btn ${how === "allow" ? "allow" : how === "deny" ? "deny" : ""}`} data-k={o === firstAllow ? "a" : o === firstDeny ? "d" : undefined} data-n={i + 1} disabled={d.busy || (how !== "deny" && !ask.loaded)} onKeyDown={(e) => { if (e.repeat && e.key === "Enter") e.preventDefault(); }} onClick={() => go(how, o, undefined, k)}>
        {d.busyKey === k ? (how === "deny" ? "Denying…" : "Allowing…") : (
          <>
            {armed ? `Confirm ${o.name}` : o.name} {o === firstAllow && hint("a")}
            {o === firstDeny && hint("d")}
          </>
        )}
      </button>
    );
  };
  const allowWindow = !ask.options && !high && !!ask.approval?.sessionId && !isWave5ApprovalId(ask.approvalId);
  const hasSecondary = (!ask.options && (ask.always || allowWindow || claudeRule || canEditInput)) || !denyOpen || !!ask.approval?.passable;
  return (
    <Card ask={ask} label="Approval request" isCur={isCur} slotRef={ref}>
      {!ask.risk && <div className="wrisk">Risk unknown. Review the full request.</div>}
      <RiskLine ask={ask} />
      <AskBody ask={ask} />
      <div className="btns">
        {ask.options ? (
          priOpts.map(renderOpt)
        ) : (
          <>
            <button className="btn deny" data-k="d" disabled={d.busy} onClick={() => go("deny", undefined, undefined, "deny")}>
              {d.busyKey === "deny" ? "Denying…" : <>Deny {hint("d")}</>}
            </button>
            <button className="btn allow" data-k="a" disabled={d.busy || !ask.loaded} onKeyDown={(e) => { if (e.repeat && e.key === "Enter") e.preventDefault(); }} onClick={() => go("allow", undefined, undefined, "allow")}>
              {d.busyKey === "allow" ? "Allowing…" : <>{confirm.armedKey === `allow${editSig}` ? "Confirm allow" : editOpen ? "Allow edited" : "Allow once"} {hint("a")}</>}
            </button>
          </>
        )}
      </div>
      {confirm.armedKey && <div className="warmed">Press again to confirm this request</div>}
      {secOpts.length > 0 && <div className="btns-sec">{secOpts.map(renderOpt)}</div>}
      {hasSecondary && (
        <div className="btns-sec">
          {!ask.options && ask.always && (
            <button className="btn sm" disabled={d.busy} onClick={() => go("always", undefined, undefined, "always")}>
              {d.busyKey === "always" ? "Allowing…" : "Always"}
            </button>
          )}
          {allowWindow && (
            <button className="btn sm" disabled={d.busy || !ask.loaded} title="Also allow this session's low and medium risk requests for 10 minutes" onClick={() => go("allow", undefined, { forMinutes: 10 }, "10m")}>
              {d.busyKey === "10m" ? "Allowing…" : "Allow 10 min"}
            </button>
          )}
          {!ask.options && claudeRule && (
            <button className="btn sm cr" disabled={d.busy} onClick={() => go("always", undefined, { applySuggestions: true }, "claude-rule")}>
              {d.busyKey === "claude-rule" ? "Allowing…" : "Always (Claude rule)"}
            </button>
          )}
          {canEditInput && (
            <button className="btn sm ghost" disabled={d.busy} onClick={toggleEdit}>
              {editOpen ? "Cancel edit" : "Edit input"}
            </button>
          )}
          {!denyOpen && (
            <button className="btn sm ghost" disabled={d.busy} onClick={() => setDenyOpen(true)}>
              Deny with reason…
            </button>
          )}
          {ask.approval?.passable && (
            <button className="btn sm ghost" disabled={d.busy} title="The agent shows its own prompt in its terminal" onClick={() => void d.run(() => decideAskBody(ask, { behavior: "terminal" }, mock, d.hasHook), "Sent to the terminal", "terminal")}>
              {d.busyKey === "terminal" ? "Sending…" : "Answer in terminal"}
            </button>
          )}
        </div>
      )}
      {!ask.options && ask.approval && <AllowGroup a={ask.approval} />}
      {denyOpen && (
        <div className="wdeny">
          <textarea
            className="inp"
            rows={2}
            autoFocus
            value={why}
            placeholder="Tell the agent why (optional)"
            onChange={(e) => setWhy(e.target.value)}
            onKeyDown={(e) => {
              e.stopPropagation();
              if (e.key === "Escape") closeDeny();
              if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) denyWith(false);
            }}
          />
          <div className="btns">
            <button className="btn deny" disabled={d.busy} onClick={() => denyWith(false)}>
              {d.busyKey === "deny-why" ? "Denying…" : "Deny"}
            </button>
            {(ask.agent === "claude" || ask.agent === "codex") && (
              <button className="btn deny" disabled={d.busy} onClick={() => denyWith(true)}>
                {d.busyKey === "deny-stop" ? "Denying…" : "Deny and stop"}
              </button>
            )}
            <button className="btn ghost" onClick={closeDeny}>
              Cancel
            </button>
          </div>
        </div>
      )}
      {editOpen && (
        <div className="wa-edit">
          <div className="wa-edit-h">{isShellCmd ? "Edit command before allowing" : "Edit tool input JSON before allowing"}</div>
          <textarea
            className="inp mono"
            rows={isShellCmd ? 3 : 6}
            value={editDraft}
            onChange={(e) => {
              setEditDraft(e.target.value);
              confirm.clear();
            }}
            onKeyDown={(e) => e.stopPropagation()}
          />
          {editErr && <div className="wa-edit-e">{editErr}</div>}
        </div>
      )}
      {offersAlways && ask.approval && (
        <div className="wrule">
          <b>Always</b> adds this rule: {alwaysRule(ask.approval)}.
          {claudeRule && (
            <>
              {" "}
              <b>Always (Claude rule)</b> also writes Claude's own rule: <span className="mono">{suggestionText(ask.approval.suggestions!)}</span>.
            </>
          )}
        </div>
      )}
    </Card>
  );
}

export function WsApproval({ ask }: { ask: AskInfo }) {
  if (ask.kind === "question") return <QuestionAsk ask={ask} />;
  if (ask.kind === "plan") return <PlanAsk ask={ask} />;
  return <PermAsk ask={ask} />;
}

/** "Bash(rg:*)" from Claude's permission_suggestions. */
function suggestionText(sug: object[]): string {
  const out: string[] = [];
  for (const x of sug as { rules?: { toolName?: string; ruleContent?: string }[]; directories?: string[]; mode?: string }[]) {
    for (const r of x.rules || []) out.push(r.ruleContent ? `${r.toolName}(${r.ruleContent})` : r.toolName || "");
    for (const d of x.directories || []) out.push(`directory ${d}`);
    if (x.mode) out.push(`mode ${x.mode}`);
  }
  return out.filter(Boolean).join(", ") || "the CLI's suggestion";
}

/** Screen-reader announcement when a new approval appears in this view. */
export function AskAnnouncer({ asks }: { asks: AskInfo[] }) {
  const seen = useRef<Set<string> | null>(null);
  const [msg, setMsg] = useState("");
  useEffect(() => {
    const ids = new Set(asks.map((a) => a.approvalId));
    if (seen.current) {
      const fresh = asks.filter((a) => !seen.current!.has(a.approvalId));
      if (fresh.length) {
        const a = fresh[fresh.length - 1];
        setMsg(`${agentLabel(a.agent)} ${a.verb}${a.risk ? `, ${a.risk} risk` : ""}. ${asks.length} ${asks.length === 1 ? "request waits" : "requests wait"} for you.`);
      }
    }
    seen.current = ids;
  }, [asks]);
  return (
    <div className="sr-only" aria-live="polite" aria-atomic="true">
      {msg}
    </div>
  );
}
