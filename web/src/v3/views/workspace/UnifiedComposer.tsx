// Shared Hybrid Glass composer controls: ContextRing SVG gauge, compact DegradedBanner, and ComposerPills.
import { AgentIcon } from "../../components/AgentIcon";
import type { CapabilityContext, CapabilityDegraded } from "../../api/capabilities";

export interface PillOption {
  value: string;
  label: string;
}

export interface ControlPillSpec {
  supported: boolean;
  editable: boolean;
  current: string;
  options: PillOption[];
  cycleOnly?: boolean;
  title?: string;
}

function fmtTok(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 1_000) return `${Math.round(n / 1_000)}k`;
  return String(n);
}

export function ContextRing({ percent, used, window: win, source }: { percent?: number | null; used?: number; window?: number; source?: string }) {
  const raw = typeof percent === "number" && Number.isFinite(percent) ? percent : win && used ? (used / win) * 100 : null;
  if (raw == null || raw <= 0) return null;
  const pct = Math.max(0, Math.min(100, Math.round(raw)));
  const r = 6;
  const c = 2 * Math.PI * r;
  const dash = c - (pct / 100) * c;
  const cls = pct >= 90 ? "err" : pct >= 70 ? "warn" : "";
  const stroke = pct >= 90 ? "var(--err)" : pct >= 70 ? "var(--need)" : "var(--accent)";
  const tipParts = [`Context: ${pct}%`];
  if (used && win) tipParts.push(`${fmtTok(used)} / ${fmtTok(win)} tokens`);
  if (source) tipParts.push(source);
  return (
    <span className={`hg-ctx${cls ? ` ${cls}` : ""}`} title={tipParts.join(" · ")} aria-label={`Context usage ${pct} percent`}>
      <svg className="hg-ctx-svg" width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">
        <circle cx="8" cy="8" r={r} fill="none" stroke="var(--line-2)" strokeWidth="2" />
        <circle cx="8" cy="8" r={r} fill="none" stroke={stroke} strokeWidth="2" strokeDasharray={c} strokeDashoffset={dash} strokeLinecap="round" />
      </svg>
      <span>{pct}%</span>
    </span>
  );
}

export function DegradedBanner({
  degraded,
  onAction,
  busy,
  severity = "warn",
}: {
  degraded: CapabilityDegraded | null | undefined;
  onAction?: (action: string) => void;
  busy?: boolean;
  severity?: "warn" | "err";
}) {
  if (!degraded || !degraded.message) return null;
  const err = severity === "err" || degraded.code === "closed" || degraded.code === "error";
  return (
    <div className={`hg-degraded${err ? " err" : ""}`} role="status">
      <span className={`hg-degraded-dot${err ? " err" : ""}`} aria-hidden="true" />
      <span className="hg-degraded-msg">{degraded.message}</span>
      {degraded.actionLabel && onAction && (
        <button type="button" className="hg-degraded-act" disabled={busy} onClick={() => onAction(degraded.action)}>
          {busy ? "Working..." : degraded.actionLabel}
        </button>
      )}
    </div>
  );
}

type DeskWebkitWindow = Window & {
  webkit?: { messageHandlers?: { amAccessibility?: { postMessage: (v: unknown) => void } } };
};

// Invokes the native Accessibility prompt when running inside AgentMonitor.app.
export function requestMacAccessibility(): boolean {
  const handler = (window as DeskWebkitWindow).webkit?.messageHandlers?.amAccessibility;
  if (!handler) return false;
  handler.postMessage("prompt");
  return true;
}

function SelectPill({
  label,
  spec,
  disabled,
  onChange,
}: {
  label: string;
  spec?: ControlPillSpec;
  disabled?: boolean;
  onChange?: (v: string) => void;
}) {
  if (!spec || !spec.supported) return null;
  const opts = spec.options.some((o) => o.value === spec.current) || !spec.current
    ? spec.options
    : [{ value: spec.current, label: spec.current }, ...spec.options];
  if (spec.cycleOnly && spec.editable && onChange) {
    return (
      <span className="hg-pill" title={spec.title || `${label}: ${spec.current || "default"}`}>
        <span className="hg-pill-lbl">{label}</span>
        <button type="button" disabled={disabled} onClick={() => onChange(spec.current)}>
          <span className="hg-pill-val">{spec.current || "Default"}</span>
        </button>
      </span>
    );
  }
  if (spec.editable && opts.length > 0 && onChange) {
    return (
      <label className="hg-pill" title={spec.title || label}>
        <span className="hg-pill-lbl">{label}</span>
        <select aria-label={label} value={spec.current} disabled={disabled} onChange={(e) => onChange(e.target.value)}>
          {opts.map((o) => (
            <option key={o.value} value={o.value}>
              {o.label}
            </option>
          ))}
        </select>
      </label>
    );
  }
  if (!spec.current) return null;
  const currentLabel = opts.find((o) => o.value === spec.current)?.label || spec.current;
  return (
    <span className="hg-pill" title={spec.title || `${label}: ${currentLabel}`}>
      <span className="hg-pill-lbl">{label}</span>
      <span className="hg-pill-val">{currentLabel}</span>
    </span>
  );
}

export function ComposerPills({
  agent,
  agentLabel,
  model,
  mode,
  effort,
  context,
  disabled,
  onModel,
  onMode,
  onEffort,
}: {
  agent?: string;
  agentLabel?: string;
  model?: ControlPillSpec;
  mode?: ControlPillSpec;
  effort?: ControlPillSpec;
  context?: CapabilityContext | null;
  disabled?: boolean;
  onModel?: (v: string) => void;
  onMode?: (v: string) => void;
  onEffort?: (v: string) => void;
}) {
  return (
    <div className="hg-pills">
      {agentLabel && (
        <span className="hg-pill">
          {agent && <AgentIcon agent={agent} size={13} />}
          <span className="hg-pill-val">{agentLabel}</span>
        </span>
      )}
      <SelectPill label="Model" spec={model} disabled={disabled} onChange={onModel} />
      <SelectPill label="Mode" spec={mode} disabled={disabled} onChange={onMode} />
      <SelectPill label="Effort" spec={effort} disabled={disabled} onChange={onEffort} />
      {context && <ContextRing percent={context.percent} used={context.used} window={context.window} source={context.source} />}
    </div>
  );
}
