// Lightweight SVG diagram parser and animated renderer for Mermaid and structured diagram blocks.
import { useId, useMemo, useState } from "react";
import { copyWithToast } from "./CopyBtn";
import "../styles/diagram.css";

export type DiagramDirection = "vertical" | "horizontal";
export type DiagramNodeKind = "box" | "decision" | "terminal" | "person";

export interface DiagramNode {
  id: string;
  label: string;
  detail?: string;
  kind?: DiagramNodeKind;
  avatar?: string;
  series?: number;
  group?: string;
}

export interface DiagramEdge {
  from: string;
  to: string;
  label?: string;
  dashed?: boolean;
  thick?: boolean;
  bidirectional?: boolean;
}

export interface FlowDiagramSpec {
  type: "flow";
  subkind: string;
  title?: string;
  direction: DiagramDirection;
  reversed?: boolean;
  nodes: DiagramNode[];
  edges: DiagramEdge[];
}

export interface SequenceDiagramSpec {
  type: "sequence";
  subkind: string;
  title?: string;
  participants: { id: string; label: string; actor?: boolean }[];
  messages: { from: string; to: string; label: string; dashed?: boolean; block?: string }[];
}

export interface MatrixDiagramSpec {
  type: "matrix";
  subkind: string;
  title?: string;
  xAxis: [string, string];
  yAxis: [string, string];
  quadrants?: [string, string, string, string];
  points: { label: string; x: number; y: number }[];
}

export interface VennDiagramSpec {
  type: "venn";
  subkind: string;
  title?: string;
  sets: { label: string; count?: number | string; items?: string[] }[];
  overlap?: string | number;
}

export type DiagramSpec = FlowDiagramSpec | SequenceDiagramSpec | MatrixDiagramSpec | VennDiagramSpec;

export type MarkdownSegment =
  | { kind: "md"; text: string }
  | { kind: "diagram"; spec: DiagramSpec; raw: string; lang: string };

const DIAGRAM_LANGS = new Set(["mermaid", "mmd", "diagram", "cursor-diagram", "diagram-json"]);
const SERIES_COLORS = ["var(--accent)", "var(--ok)", "var(--need)", "var(--sub)", "var(--run)"];

function cleanText(raw: string): string {
  let s = raw.trim();
  if ((s.startsWith('"') && s.endsWith('"')) || (s.startsWith("'") && s.endsWith("'"))) s = s.slice(1, -1);
  return s.replace(/<br\s*\/?>/gi, "\n").replace(/\\n/g, "\n").trim();
}

function wrapLines(text: string, maxChars: number, maxLines: number): string[] {
  const out: string[] = [];
  for (const para of text.split("\n")) {
    const words = para.trim().split(/\s+/).filter(Boolean);
    if (!words.length) continue;
    let cur = words[0];
    for (let i = 1; i < words.length; i++) {
      if (cur.length + 1 + words[i].length <= maxChars) cur += " " + words[i];
      else {
        out.push(cur);
        cur = words[i];
      }
    }
    out.push(cur);
  }
  if (!out.length) return [""];
  if (out.length <= maxLines) return out;
  const trimmed = out.slice(0, maxLines);
  const last = trimmed[maxLines - 1];
  trimmed[maxLines - 1] = last.length > maxChars - 1 ? last.slice(0, maxChars - 1).trimEnd() + "…" : last + "…";
  return trimmed;
}

function parseNodeToken(token: string): { id: string; label?: string; kind?: DiagramNodeKind } | null {
  const s = token.trim();
  if (!s || s === "&") return null;
  const patterns: [RegExp, DiagramNodeKind][] = [
    [/^([A-Za-z0-9_.:-]+)\(\[([\s\S]+?)\]\)$/, "terminal"],
    [/^([A-Za-z0-9_.:-]+)\(\(([\s\S]+?)\)\)$/, "terminal"],
    [/^([A-Za-z0-9_.:-]+)\{\{([\s\S]+?)\}\}$/, "decision"],
    [/^([A-Za-z0-9_.:-]+)\[\(([\s\S]+?)\)\]$/, "box"],
    [/^([A-Za-z0-9_.:-]+)\[\/([\s\S]+?)\/\]$/, "box"],
    [/^([A-Za-z0-9_.:-]+)\[([\s\S]+?)\]$/, "box"],
    [/^([A-Za-z0-9_.:-]+)\(([\s\S]+?)\)$/, "terminal"],
    [/^([A-Za-z0-9_.:-]+)\{([\s\S]+?)\}$/, "decision"],
  ];
  for (const [re, kind] of patterns) {
    const m = re.exec(s);
    if (m) return { id: m[1], label: cleanText(m[2]), kind };
  }
  const plain = /^([A-Za-z0-9_.:-]+)$/.exec(s);
  if (plain) return { id: plain[1] };
  return null;
}

const MAX_DIAGRAM_NODES = 80;
const MAX_DIAGRAM_EDGES = 240;

function splitTopLevel(raw: string, sep: string): string[] {
  const parts: string[] = [];
  let cur = "";
  let depth = 0;
  let quote = "";
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i];
    if (quote) {
      cur += ch;
      if (ch === quote && raw[i - 1] !== "\\") quote = "";
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      cur += ch;
      continue;
    }
    if (ch === "[" || ch === "(" || ch === "{") depth++;
    else if (ch === "]" || ch === ")" || ch === "}") depth = Math.max(0, depth - 1);
    else if (ch === sep && depth === 0) {
      if (cur.trim()) parts.push(cur.trim());
      cur = "";
      continue;
    }
    cur += ch;
  }
  if (cur.trim()) parts.push(cur.trim());
  return parts;
}

interface EdgeOpMatch {
  index: number;
  length: number;
  label?: string;
  dashed: boolean;
  thick: boolean;
  bidirectional: boolean;
}

const EDGE_PATTERNS: { re: RegExp; dashed: boolean; thick: boolean; bidir: boolean; labelGroup: number }[] = [
  { re: /<-->\|([^|]+)\|/, dashed: false, thick: false, bidir: true, labelGroup: 1 },
  { re: /<-->/, dashed: false, thick: false, bidir: true, labelGroup: 0 },
  { re: /-\.->\|([^|]+)\|/, dashed: true, thick: false, bidir: false, labelGroup: 1 },
  { re: /-\.\s*([^.\n]+?)\s*\.->/, dashed: true, thick: false, bidir: false, labelGroup: 1 },
  { re: /-\.->|-\.-/, dashed: true, thick: false, bidir: false, labelGroup: 0 },
  { re: /==>\|([^|]+)\|/, dashed: false, thick: true, bidir: false, labelGroup: 1 },
  { re: /==\s*([^=\n]+?)\s*==>/, dashed: false, thick: true, bidir: false, labelGroup: 1 },
  { re: /==>|===/, dashed: false, thick: true, bidir: false, labelGroup: 0 },
  { re: /-->\|([^|]+)\|/, dashed: false, thick: false, bidir: false, labelGroup: 1 },
  { re: /--\s+([^\n->]+?)\s+-->/, dashed: false, thick: false, bidir: false, labelGroup: 1 },
  { re: /-->|---/, dashed: false, thick: false, bidir: false, labelGroup: 0 },
];

function findNextEdgeOp(line: string, from: number): EdgeOpMatch | null {
  let depth = 0;
  let quote = "";
  for (let i = from; i < line.length; i++) {
    const ch = line[i];
    if (quote) {
      if (ch === quote && line[i - 1] !== "\\") quote = "";
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      continue;
    }
    if (ch === "[" || ch === "(" || ch === "{") {
      depth++;
      continue;
    }
    if (ch === "]" || ch === ")" || ch === "}") {
      depth = Math.max(0, depth - 1);
      continue;
    }
    if (depth > 0) continue;
    const sub = line.slice(i);
    for (const pat of EDGE_PATTERNS) {
      const m = pat.re.exec(sub);
      if (m && m.index === 0) {
        return {
          index: i,
          length: m[0].length,
          label: pat.labelGroup ? cleanText(m[pat.labelGroup]) : undefined,
          dashed: pat.dashed,
          thick: pat.thick,
          bidirectional: pat.bidir,
        };
      }
    }
  }
  return null;
}

function parseFlowchart(lines: string[], header: string): FlowDiagramSpec | null {
  const dirMatch = /^(?:flowchart|graph)\s+(TD|TB|LR|RL|BT)\b/i.exec(header);
  let dirCode = (dirMatch?.[1] || "TD").toUpperCase();
  let direction: DiagramDirection = dirCode === "LR" || dirCode === "RL" ? "horizontal" : "vertical";
  let reversed = dirCode === "RL" || dirCode === "BT";
  const nodes = new Map<string, DiagramNode>();
  const edges: DiagramEdge[] = [];
  const groups: string[] = [];
  let overflow = false;

  const ensureNode = (raw: string): string | null => {
    const parsed = parseNodeToken(raw);
    if (!parsed) return null;
    const cur = nodes.get(parsed.id);
    const group = groups[groups.length - 1];
    if (!cur) {
      if (nodes.size >= MAX_DIAGRAM_NODES) {
        overflow = true;
        return null;
      }
      nodes.set(parsed.id, {
        id: parsed.id,
        label: parsed.label || parsed.id,
        kind: parsed.kind || "box",
        group,
      });
    } else {
      if (parsed.label && cur.label === cur.id) cur.label = parsed.label;
      if (parsed.kind && cur.kind === "box") cur.kind = parsed.kind;
      if (!cur.group && group) cur.group = group;
    }
    return parsed.id;
  };

  for (const rawLine of lines) {
    const trimmed = rawLine.trim();
    if (!trimmed || trimmed.startsWith("%%")) continue;
    if (/^(?:classDef|class|style|linkStyle|click)\b/i.test(trimmed)) continue;
    const subDir = /^direction\s+(LR|RL|TD|TB|BT)\b/i.exec(trimmed);
    if (subDir) {
      if (groups.length === 0) {
        dirCode = subDir[1].toUpperCase();
        direction = dirCode === "LR" || dirCode === "RL" ? "horizontal" : "vertical";
        reversed = dirCode === "RL" || dirCode === "BT";
      }
      continue;
    }
    const subM = /^subgraph\s+(.+)$/i.exec(trimmed);
    if (subM) {
      const br = /\[([\s\S]+)\]$/.exec(subM[1].trim());
      groups.push(cleanText(br ? br[1] : subM[1]));
      continue;
    }
    if (/^end$/i.test(trimmed)) {
      groups.pop();
      continue;
    }
    for (const stmt of splitTopLevel(trimmed, ";")) {
      const s = stmt.trim();
      if (!s) continue;
      const firstOp = findNextEdgeOp(s, 0);
      if (!firstOp) {
        ensureNode(s);
        continue;
      }
      const segments: string[] = [s.slice(0, firstOp.index).trim()];
      const ops: EdgeOpMatch[] = [firstOp];
      let cursor = firstOp.index + firstOp.length;
      while (cursor < s.length) {
        const nextOp = findNextEdgeOp(s, cursor);
        if (!nextOp) {
          segments.push(s.slice(cursor).trim());
          break;
        }
        segments.push(s.slice(cursor, nextOp.index).trim());
        ops.push(nextOp);
        cursor = nextOp.index + nextOp.length;
      }
      if (segments.length < ops.length + 1) continue;
      for (let idx = 0; idx < ops.length; idx++) {
        const leftIds = splitTopLevel(segments[idx], "&").map(ensureNode).filter((x): x is string => !!x);
        const rightIds = splitTopLevel(segments[idx + 1], "&").map(ensureNode).filter((x): x is string => !!x);
        if (overflow) return null;
        const op = ops[idx];
        for (const a of leftIds) {
          for (const b of rightIds) {
            if (edges.length >= MAX_DIAGRAM_EDGES) return null;
            edges.push({
              from: a,
              to: b,
              label: op.label,
              dashed: op.dashed,
              thick: op.thick,
              bidirectional: op.bidirectional,
            });
          }
        }
      }
    }
  }
  if (overflow || nodes.size === 0) return null;
  return { type: "flow", subkind: "flowchart", direction, reversed, nodes: [...nodes.values()], edges };
}

function parseSequence(lines: string[]): SequenceDiagramSpec | null {
  const parts = new Map<string, { id: string; label: string; actor?: boolean }>();
  const messages: { from: string; to: string; label: string; dashed?: boolean; block?: string }[] = [];
  let activeBlock: string | undefined;

  const ensurePart = (id: string, label?: string, actor?: boolean): boolean => {
    const cur = parts.get(id);
    if (!cur) {
      if (parts.size >= MAX_DIAGRAM_NODES) return false;
      parts.set(id, { id, label: label || id, actor });
    } else {
      if (label) cur.label = label;
      if (actor) cur.actor = true;
    }
    return true;
  };

  for (const rawLine of lines) {
    const s = rawLine.trim();
    if (!s || s.startsWith("%%")) continue;
    const pm = /^(participant|actor)\s+([A-Za-z0-9_.:-]+)(?:\s+as\s+(.+))?$/i.exec(s);
    if (pm) {
      if (!ensurePart(pm[2], pm[3] ? cleanText(pm[3]) : pm[2], pm[1].toLowerCase() === "actor")) return null;
      continue;
    }
    const bm = /^(alt|else|opt|loop|par|critical)\s+(.+)$/i.exec(s);
    if (bm) {
      activeBlock = `${bm[1].toLowerCase()}: ${cleanText(bm[2])}`;
      continue;
    }
    if (/^end$/i.test(s)) {
      activeBlock = undefined;
      continue;
    }
    if (/^(?:activate|deactivate|autonumber)\b/i.test(s)) continue;
    const nm = /^Note\s+(?:over|right of|left of)\s+([^:]+):\s*(.+)$/i.exec(s);
    if (nm) {
      const ids = nm[1].split(",").map((x) => x.trim()).filter(Boolean);
      const from = ids[0];
      const to = ids[ids.length - 1] || from;
      if (from) {
        if (!ensurePart(from) || !ensurePart(to) || messages.length >= MAX_DIAGRAM_EDGES) return null;
        messages.push({ from, to, label: cleanText(nm[2]), dashed: true, block: activeBlock });
        activeBlock = undefined;
      }
      continue;
    }
    const mm = /^([A-Za-z0-9_.:-]+?)\s*(-->>|->>|--x|-x|-->|->)[+-]?\s*([A-Za-z0-9_.:-]+?)(?:\s*:\s*(.*))?$/.exec(s);
    if (mm) {
      if (!ensurePart(mm[1]) || !ensurePart(mm[3]) || messages.length >= MAX_DIAGRAM_EDGES) return null;
      messages.push({
        from: mm[1],
        to: mm[3],
        label: cleanText(mm[4] || ""),
        dashed: mm[2].startsWith("--"),
        block: activeBlock,
      });
      activeBlock = undefined;
    }
  }
  if (parts.size === 0 || messages.length === 0) return null;
  return { type: "sequence", subkind: "sequence", participants: [...parts.values()], messages };
}

function parseStateDiagram(lines: string[]): FlowDiagramSpec | null {
  const nodes = new Map<string, DiagramNode>();
  const edges: DiagramEdge[] = [];
  let sawStart = false;
  let overflow = false;

  const mapId = (raw: string, isSource: boolean): string | null => {
    if (raw === "[*]") {
      const id = isSource && !sawStart ? "__start__" : "__end__";
      if (isSource && !sawStart) sawStart = true;
      if (!nodes.has(id)) {
        if (nodes.size >= MAX_DIAGRAM_NODES) {
          overflow = true;
          return null;
        }
        nodes.set(id, { id, label: id === "__start__" ? "Start" : "End", kind: "terminal" });
      }
      return id;
    }
    if (!nodes.has(raw)) {
      if (nodes.size >= MAX_DIAGRAM_NODES) {
        overflow = true;
        return null;
      }
      nodes.set(raw, { id: raw, label: raw, kind: "box" });
    }
    return raw;
  };

  for (const rawLine of lines) {
    const s = rawLine.trim();
    if (!s || s.startsWith("%%") || /^(?:direction|state\s+\{|hide|scale)\b/i.test(s)) continue;
    const sm = /^state\s+"([^"]+)"\s+as\s+([A-Za-z0-9_.:-]+)$/i.exec(s);
    if (sm) {
      if (!nodes.has(sm[2]) && nodes.size >= MAX_DIAGRAM_NODES) return null;
      nodes.set(sm[2], { id: sm[2], label: cleanText(sm[1]), kind: "box" });
      continue;
    }
    const em = /^(\[\*\]|[A-Za-z0-9_.:-]+)\s*-->\s*(\[\*\]|[A-Za-z0-9_.:-]+)(?:\s*:\s*(.+))?$/.exec(s);
    if (em) {
      const from = mapId(em[1], true);
      const to = mapId(em[2], false);
      if (overflow || !from || !to || edges.length >= MAX_DIAGRAM_EDGES) return null;
      edges.push({ from, to, label: em[3] ? cleanText(em[3]) : undefined });
      continue;
    }
    const desc = /^([A-Za-z0-9_.:-]+)\s*:\s*(.+)$/.exec(s);
    if (desc) {
      const id = mapId(desc[1], false);
      if (overflow || !id) return null;
      nodes.get(id)!.detail = cleanText(desc[2]);
    }
  }
  if (overflow || nodes.size === 0 || edges.length === 0) return null;
  return { type: "flow", subkind: "state", direction: "vertical", nodes: [...nodes.values()], edges };
}

function parseClassDiagram(lines: string[]): FlowDiagramSpec | null {
  const nodes = new Map<string, DiagramNode>();
  const edges: DiagramEdge[] = [];
  const ensure = (id: string): boolean => {
    if (!nodes.has(id)) {
      if (nodes.size >= MAX_DIAGRAM_NODES) return false;
      nodes.set(id, { id, label: id, kind: "box" });
    }
    return true;
  };
  for (const rawLine of lines) {
    const s = rawLine.trim();
    if (!s || s.startsWith("%%")) continue;
    const cm = /^class\s+([A-Za-z0-9_.:-]+)/.exec(s);
    if (cm) {
      if (!ensure(cm[1])) return null;
      continue;
    }
    const rm = /^([A-Za-z0-9_.:-]+)\s+(<\|--|--\|>|\*--|o--|-->|<--|\.\.>|\.\.\|>|--)\s+([A-Za-z0-9_.:-]+)(?:\s*:\s*(.+))?$/.exec(s);
    if (rm) {
      if (!ensure(rm[1]) || !ensure(rm[3]) || edges.length >= MAX_DIAGRAM_EDGES) return null;
      const rev = rm[2] === "<|--" || rm[2] === "<--";
      edges.push({
        from: rev ? rm[3] : rm[1],
        to: rev ? rm[1] : rm[3],
        label: rm[4] ? cleanText(rm[4]) : undefined,
        dashed: rm[2].includes("."),
      });
    }
  }
  if (nodes.size === 0 || edges.length === 0) return null;
  return { type: "flow", subkind: "class", direction: "vertical", nodes: [...nodes.values()], edges };
}

function parseMermaid(raw: string): DiagramSpec | null {
  const lines = raw
    .replace(/\r\n?/g, "\n")
    .split("\n")
    .filter((l) => !/^\s*%%\{[\s\S]*\}%%\s*$/.test(l));
  const firstIdx = lines.findIndex((l) => l.trim() && !l.trim().startsWith("%%"));
  if (firstIdx < 0) return null;
  const header = lines[firstIdx].trim();
  const rest = lines.slice(firstIdx + 1);
  const flowHead = /^((?:flowchart|graph)(?:\s+(?:TD|TB|LR|RL|BT))?)\b\s*;?\s*(.*)$/i.exec(header);
  if (flowHead) {
    const body = flowHead[2] ? [flowHead[2], ...rest] : rest;
    return parseFlowchart(body, flowHead[1]);
  }
  const seqHead = /^sequenceDiagram\b\s*;?\s*(.*)$/i.exec(header);
  if (seqHead) return parseSequence(seqHead[1] ? [seqHead[1], ...rest] : rest);
  const stateHead = /^stateDiagram(?:-v2)?\b\s*;?\s*(.*)$/i.exec(header);
  if (stateHead) return parseStateDiagram(stateHead[1] ? [stateHead[1], ...rest] : rest);
  const classHead = /^classDiagram\b\s*;?\s*(.*)$/i.exec(header);
  if (classHead) return parseClassDiagram(classHead[1] ? [classHead[1], ...rest] : rest);
  return null;
}

function parseAxisPair(v: unknown, fallback: [string, string]): [string, string] | null {
  if (Array.isArray(v) && v.length === 2) return [String(v[0]), String(v[1])];
  if (v && typeof v === "object" && typeof (v as Record<string, unknown>).label === "string") {
    const lbl = String((v as Record<string, unknown>).label).trim();
    return lbl ? ["", lbl] : fallback;
  }
  return null;
}

function parseStructuredDiagram(raw: string, strictJson = false): DiagramSpec | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null;
  const obj = parsed as Record<string, unknown>;
  const title = typeof obj.title === "string" ? obj.title : undefined;
  const typeTag = typeof obj.type === "string" ? obj.type.toLowerCase() : "";

  if (Array.isArray(obj.nodes) && obj.nodes.length > 0 && Array.isArray(obj.edges)) {
    if (obj.nodes.length > MAX_DIAGRAM_NODES || obj.edges.length > MAX_DIAGRAM_EDGES) return null;
    if (strictJson) {
      const validDir = typeof obj.direction === "string" && /^(TD|TB|LR|RL|BT|VERTICAL|HORIZONTAL)$/i.test(obj.direction);
      const explicitFlow = typeTag === "diagram" || typeTag === "flow" || typeTag === "flowchart" || obj.diagram === true || validDir;
      if (!explicitFlow || obj.edges.length === 0) return null;
    }
    const nodes: DiagramNode[] = [];
    const ids = new Set<string>();
    for (const item of obj.nodes) {
      if (!item || typeof item !== "object") return null;
      const n = item as Record<string, unknown>;
      if (typeof n.id !== "string" || typeof n.label !== "string") return null;
      const kind = n.kind === "decision" || n.kind === "terminal" || n.kind === "person" ? n.kind : "box";
      ids.add(n.id);
      nodes.push({
        id: n.id,
        label: n.label,
        detail: typeof n.detail === "string" ? n.detail : undefined,
        kind,
        avatar: typeof n.avatar === "string" ? n.avatar : undefined,
        series: typeof n.series === "number" ? n.series : undefined,
      });
    }
    const edges: DiagramEdge[] = [];
    for (const item of obj.edges) {
      if (!item || typeof item !== "object") return null;
      const e = item as Record<string, unknown>;
      if (typeof e.from !== "string" || typeof e.to !== "string") return null;
      if (strictJson && (!ids.has(e.from) || !ids.has(e.to))) return null;
      edges.push({
        from: e.from,
        to: e.to,
        label: typeof e.label === "string" ? e.label : typeof e.detail === "string" ? e.detail : undefined,
        dashed: Boolean(e.dashed),
        thick: Boolean(e.thick),
        bidirectional: Boolean(e.bidirectional),
      });
    }
    const dirStr = typeof obj.direction === "string" ? obj.direction.toUpperCase() : "TD";
    return {
      type: "flow",
      subkind: "flow",
      title,
      direction: dirStr === "HORIZONTAL" || dirStr === "LR" || dirStr === "RL" ? "horizontal" : "vertical",
      reversed: dirStr === "RL" || dirStr === "BT",
      nodes,
      edges,
    };
  }

  if (obj.axes && typeof obj.axes === "object" && Array.isArray(obj.points) && obj.points.length > 0) {
    const axes = obj.axes as Record<string, unknown>;
    const xAxis = parseAxisPair(axes.x, ["Low", "High"]);
    if (!xAxis) return null;
    const yAxis = parseAxisPair(axes.y, ["Low", "High"]) || ["Low", "High"];
    const hasQuads = Array.isArray(obj.quadrants) && obj.quadrants.length === 4;
    if (strictJson && !hasQuads && typeTag !== "matrix" && typeTag !== "quadrant" && typeTag !== "diagram") return null;
    const points: { label: string; x: number; y: number }[] = [];
    for (const item of obj.points) {
      if (!item || typeof item !== "object") return null;
      const p = item as Record<string, unknown>;
      if (typeof p.x !== "number" || !Number.isFinite(p.x) || typeof p.y !== "number" || !Number.isFinite(p.y)) return null;
      const label = typeof p.label === "string" ? p.label : typeof p.name === "string" ? p.name : "";
      if (!label) return null;
      points.push({ label, x: p.x, y: p.y });
    }
    if (!points.length) return null;
    const quadrants = hasQuads ? ((obj.quadrants as unknown[]).map(String) as [string, string, string, string]) : undefined;
    return { type: "matrix", subkind: "matrix", title, xAxis, yAxis, quadrants, points };
  }

  if (Array.isArray(obj.sets) && obj.sets.length >= 2 && obj.sets.length <= 3) {
    if (strictJson && obj.overlap === undefined && typeTag !== "venn" && typeTag !== "diagram") return null;
    const sets = obj.sets
      .filter((s): s is Record<string, unknown> => !!s && typeof s === "object" && typeof s.label === "string")
      .map((s) => ({
        label: String(s.label),
        count: typeof s.count === "number" || typeof s.count === "string" ? s.count : undefined,
        items: Array.isArray(s.items) ? s.items.map(String) : undefined,
      }));
    if (sets.length === obj.sets.length) {
      const overlap = typeof obj.overlap === "string" || typeof obj.overlap === "number" ? obj.overlap : undefined;
      return { type: "venn", subkind: "venn", title, sets, overlap };
    }
  }
  return null;
}

export function parseDiagram(lang: string, body: string): DiagramSpec | null {
  const l = lang.toLowerCase();
  if (l === "mermaid" || l === "mmd") return parseMermaid(body);
  if (l === "diagram" || l === "cursor-diagram" || l === "diagram-json") {
    return parseStructuredDiagram(body, false) || parseMermaid(body);
  }
  if (l === "json") return parseStructuredDiagram(body, true);
  return null;
}

/** Splits top-level closed diagram fences out of Markdown at block boundaries, leaving tables and ordinary fences untouched. */
export function splitDiagramSegments(src: string): MarkdownSegment[] {
  const lines = src.replace(/\r\n?/g, "\n").split("\n");
  const out: MarkdownSegment[] = [];
  let mdBuf: string[] = [];
  const flushMd = () => {
    if (!mdBuf.length) return;
    out.push({ kind: "md", text: mdBuf.join("\n") });
    mdBuf = [];
  };

  let i = 0;
  while (i < lines.length) {
    const open = /^ {0,3}(`{3,}|~{3,})(.*)$/.exec(lines[i]);
    if (!open) {
      mdBuf.push(lines[i++]);
      continue;
    }
    const ch = open[1][0];
    const len = open[1].length;
    const rest = open[2];
    if (ch === "`" && rest.includes("`")) {
      mdBuf.push(lines[i++]);
      continue;
    }
    const lang = (rest.trim().split(/\s+/)[0] || "").toLowerCase();
    let j = i + 1;
    let closed = false;
    while (j < lines.length) {
      const t = lines[j].trim();
      const lead = lines[j].length - lines[j].trimStart().length;
      if (lead <= 3 && t.length >= len && t.split("").every((c) => c === ch)) {
        closed = true;
        break;
      }
      j++;
    }
    if (closed && (DIAGRAM_LANGS.has(lang) || lang === "json")) {
      const body = lines.slice(i + 1, j).join("\n");
      const spec = parseDiagram(lang, body);
      if (spec) {
        flushMd();
        out.push({ kind: "diagram", spec, raw: body, lang: lang || "diagram" });
        i = j + 1;
        continue;
      }
    }
    const end = closed ? j + 1 : lines.length;
    while (i < end) mdBuf.push(lines[i++]);
  }
  flushMd();
  return out;
}

interface PositionedNode {
  node: DiagramNode;
  rank: number;
  x: number;
  y: number;
  w: number;
  h: number;
  labelLines: string[];
  detailLines: string[];
}

function layoutFlow(spec: FlowDiagramSpec) {
  const ids = spec.nodes.map((n) => n.id);
  const byId = new Map(spec.nodes.map((n) => [n.id, n]));
  const adj = new Map<string, string[]>(ids.map((id) => [id, []]));
  const indeg = new Map<string, number>(ids.map((id) => [id, 0]));
  for (const e of spec.edges) {
    if (!byId.has(e.from) || !byId.has(e.to) || e.from === e.to) continue;
    adj.get(e.from)!.push(e.to);
  }

  // Break cycles via DFS back-edge detection before computing topological ranks.
  const state = new Map<string, number>();
  const dagEdges: [string, string][] = [];
  const visit = (u: string) => {
    state.set(u, 1);
    for (const v of adj.get(u) || []) {
      const st = state.get(v) || 0;
      if (st === 1) continue;
      dagEdges.push([u, v]);
      if (st === 0) visit(v);
    }
    state.set(u, 2);
  };
  for (const id of ids) if (!state.get(id)) visit(id);

  const dagAdj = new Map<string, string[]>(ids.map((id) => [id, []]));
  for (const [u, v] of dagEdges) {
    dagAdj.get(u)!.push(v);
    indeg.set(v, (indeg.get(v) || 0) + 1);
  }
  const rank = new Map<string, number>(ids.map((id) => [id, 0]));
  const q = ids.filter((id) => (indeg.get(id) || 0) === 0);
  const seen = new Set<string>();
  while (q.length) {
    const u = q.shift()!;
    seen.add(u);
    const ur = rank.get(u) || 0;
    for (const v of dagAdj.get(u) || []) {
      if ((rank.get(v) || 0) < ur + 1) rank.set(v, ur + 1);
      const nextIn = (indeg.get(v) || 1) - 1;
      indeg.set(v, nextIn);
      if (nextIn <= 0) q.push(v);
    }
  }
  for (const id of ids) if (!seen.has(id)) rank.set(id, 0);

  const maxRank = Math.max(0, ...rank.values());
  const layers: string[][] = Array.from({ length: maxRank + 1 }, () => []);
  for (const id of ids) layers[rank.get(id) || 0].push(id);
  if (spec.reversed) layers.reverse();

  // Two barycenter sweeps reduce edge crossings cleanly.
  const posInLayer = new Map<string, number>();
  const syncIdx = () => layers.forEach((lay) => lay.forEach((id, i) => posInLayer.set(id, i)));
  syncIdx();
  const revAdj = new Map<string, string[]>(ids.map((id) => [id, []]));
  for (const [u, v] of dagEdges) revAdj.get(v)!.push(u);
  for (let pass = 0; pass < 2; pass++) {
    for (let r = 1; r < layers.length; r++) {
      layers[r].sort((a, b) => {
        const pa = revAdj.get(a) || [];
        const pb = revAdj.get(b) || [];
        const av = pa.length ? pa.reduce((s, x) => s + (posInLayer.get(x) ?? 0), 0) / pa.length : posInLayer.get(a) ?? 0;
        const bv = pb.length ? pb.reduce((s, x) => s + (posInLayer.get(x) ?? 0), 0) / pb.length : posInLayer.get(b) ?? 0;
        return av - bv;
      });
      syncIdx();
    }
  }

  const horiz = spec.direction === "horizontal";
  const measured = new Map<string, { w: number; h: number; labelLines: string[]; detailLines: string[] }>();
  for (const n of spec.nodes) {
    const labelLines = wrapLines(n.label, n.kind === "decision" ? 16 : 22, 3);
    const detailLines = n.detail ? wrapLines(n.detail, 24, 2) : [];
    const maxLen = Math.max(...labelLines.map((l) => l.length), ...detailLines.map((l) => l.length * 0.88), 6);
    const extraW = n.kind === "person" ? 30 : 0;
    const baseW = Math.min(220, Math.max(88, Math.round(maxLen * 7.1 + 28 + extraW)));
    const w = n.kind === "decision" ? Math.max(106, baseW) : baseW;
    const lineCount = labelLines.length + detailLines.length;
    const h = n.kind === "decision" ? Math.max(58, 34 + lineCount * 15) : Math.max(38, 20 + labelLines.length * 16 + detailLines.length * 14 + (detailLines.length ? 4 : 0));
    measured.set(n.id, { w, h, labelLines, detailLines });
  }

  const rankGap = horiz ? 56 : 44;
  const crossGap = horiz ? 18 : 22;
  const pad = 20;
  const rankCross = layers.map((lay) => lay.reduce((s, id) => s + (horiz ? measured.get(id)!.h : measured.get(id)!.w), 0) + Math.max(0, lay.length - 1) * crossGap);
  const maxCross = Math.max(120, ...rankCross);
  const rankDepth = layers.map((lay) => Math.max(38, ...lay.map((id) => (horiz ? measured.get(id)!.w : measured.get(id)!.h))));

  const positioned = new Map<string, PositionedNode>();
  let major = pad;
  for (let r = 0; r < layers.length; r++) {
    let cross = pad + (maxCross - rankCross[r]) / 2;
    const depth = rankDepth[r];
    for (const id of layers[r]) {
      const m = measured.get(id)!;
      const x = horiz ? major + (depth - m.w) / 2 : cross;
      const y = horiz ? cross : major + (depth - m.h) / 2;
      positioned.set(id, { node: byId.get(id)!, rank: r, x, y, ...m });
      cross += (horiz ? m.h : m.w) + crossGap;
    }
    major += depth + rankGap;
  }

  const width = (horiz ? major - rankGap + pad : maxCross + pad * 2);
  const height = (horiz ? maxCross + pad * 2 : major - rankGap + pad);
  return { positioned, width: Math.max(220, width), height: Math.max(120, height), horiz };
}

function FlowSvg({ spec }: { spec: FlowDiagramSpec }) {
  const uid = useId().replace(/:/g, "");
  const layout = useMemo(() => layoutFlow(spec), [spec]);
  const { positioned, width, height, horiz } = layout;

  const subgraphs = useMemo(() => {
    const byGroup = new Map<string, PositionedNode[]>();
    for (const p of positioned.values()) {
      if (!p.node.group) continue;
      const arr = byGroup.get(p.node.group) || [];
      arr.push(p);
      byGroup.set(p.node.group, arr);
    }
    return [...byGroup.entries()].map(([name, items]) => {
      const minX = Math.min(...items.map((n) => n.x)) - 10;
      const minY = Math.min(...items.map((n) => n.y)) - 22;
      const maxX = Math.max(...items.map((n) => n.x + n.w)) + 10;
      const maxY = Math.max(...items.map((n) => n.y + n.h)) + 10;
      return { name, x: minX, y: minY, w: maxX - minX, h: maxY - minY };
    });
  }, [positioned]);

  const routed = useMemo(() => {
    const allNodes = [...positioned.values()];
    const rev = Boolean(spec.reversed);
    let minX = 0;
    let minY = 0;
    let maxX = width;
    let maxY = height;
    for (const g of subgraphs) {
      minX = Math.min(minX, g.x - 10);
      minY = Math.min(minY, g.y - 10);
      maxX = Math.max(maxX, g.x + g.w + 10);
      maxY = Math.max(maxY, g.y + g.h + 10);
    }

    const items = spec.edges
      .map((e, idx) => {
        const a = positioned.get(e.from);
        const b = positioned.get(e.to);
        if (!a || !b) return null;
        let sx = 0, sy = 0, c1x = 0, c1y = 0, c2x = 0, c2y = 0, ex = 0, ey = 0;
        if (a === b) {
          sx = a.x + a.w;
          sy = a.y + a.h * 0.35;
          ex = a.x + a.w;
          ey = a.y + a.h * 0.7;
          c1x = sx + 32;
          c1y = sy - 14;
          c2x = ex + 32;
          c2y = ey + 14;
        } else if (horiz) {
          const forward = rev ? b.x + b.w <= a.x + 4 : b.x >= a.x + a.w - 4;
          if (forward) {
            sx = rev ? a.x : a.x + a.w;
            sy = a.y + a.h / 2;
            ex = rev ? b.x + b.w : b.x;
            ey = b.y + b.h / 2;
            const dx = Math.max(24, Math.abs(ex - sx) * 0.48) * (rev ? -1 : 1);
            const loX = Math.min(sx, ex) + 2;
            const hiX = Math.max(sx, ex) - 2;
            const loY = Math.min(sy, ey) - 10;
            const hiY = Math.max(sy, ey) + 10;
            const blockers = allNodes.filter((m) => m !== a && m !== b && m.x + m.w > loX && m.x < hiX && m.y + m.h >= loY && m.y <= hiY);
            if (blockers.length > 0) {
              const topLane = Math.min(...blockers.map((m) => m.y)) - 24;
              const botLane = Math.max(...blockers.map((m) => m.y + m.h)) + 24;
              const midY = (sy + ey) / 2;
              const targetY = Math.abs(topLane - midY) <= Math.abs(botLane - midY) ? topLane : botLane;
              const laneY = midY + (targetY - midY) / 0.75;
              c1x = sx + dx;
              c1y = laneY;
              c2x = ex - dx;
              c2y = laneY;
            } else {
              c1x = sx + dx;
              c1y = sy;
              c2x = ex - dx;
              c2y = ey;
            }
          } else {
            sx = rev ? a.x + a.w : a.x;
            sy = a.y + a.h / 2;
            ex = rev ? b.x : b.x + b.w;
            ey = b.y + b.h / 2;
            const laneY = Math.min(a.y, b.y) - 34;
            const dir = rev ? 1 : -1;
            c1x = sx + dir * 32;
            c1y = laneY;
            c2x = ex - dir * 32;
            c2y = laneY;
          }
        } else {
          const forward = rev ? b.y + b.h <= a.y + 4 : b.y >= a.y + a.h - 4;
          if (forward) {
            sx = a.x + a.w / 2;
            sy = rev ? a.y : a.y + a.h;
            ex = b.x + b.w / 2;
            ey = rev ? b.y + b.h : b.y;
            const dy = Math.max(22, Math.abs(ey - sy) * 0.48) * (rev ? -1 : 1);
            const loY = Math.min(sy, ey) + 2;
            const hiY = Math.max(sy, ey) - 2;
            const loX = Math.min(sx, ex) - 10;
            const hiX = Math.max(sx, ex) + 10;
            const blockers = allNodes.filter((m) => m !== a && m !== b && m.y + m.h > loY && m.y < hiY && m.x + m.w >= loX && m.x <= hiX);
            if (blockers.length > 0) {
              const leftLane = Math.min(...blockers.map((m) => m.x)) - 24;
              const rightLane = Math.max(...blockers.map((m) => m.x + m.w)) + 24;
              const midX = (sx + ex) / 2;
              const targetX = Math.abs(rightLane - midX) <= Math.abs(midX - leftLane) ? rightLane : leftLane;
              const laneX = midX + (targetX - midX) / 0.75;
              c1x = laneX;
              c1y = sy + dy;
              c2x = laneX;
              c2y = ey - dy;
            } else {
              c1x = sx;
              c1y = sy + dy;
              c2x = ex;
              c2y = ey - dy;
            }
          } else {
            sx = a.x + a.w / 2;
            sy = rev ? a.y + a.h : a.y;
            ex = b.x + b.w / 2;
            ey = rev ? b.y : b.y + b.h;
            const laneX = Math.max(a.x + a.w, b.x + b.w) + 46;
            const dir = rev ? 1 : -1;
            c1x = laneX;
            c1y = sy + dir * 24;
            c2x = laneX;
            c2y = ey - dir * 24;
          }
        }
        const d = `M ${sx} ${sy} C ${c1x} ${c1y}, ${c2x} ${c2y}, ${ex} ${ey}`;
        const lx = (sx + 3 * c1x + 3 * c2x + ex) / 8;
        const ly = (sy + 3 * c1y + 3 * c2y + ey) / 8;
        const lbl = e.label ? wrapLines(e.label, 18, 1)[0] : "";
        const lw = lbl ? Math.max(28, Math.round(lbl.length * 6.4 + 14)) : 0;
        minX = Math.min(minX, sx - 12, c1x - 12, c2x - 12, ex - 12, lbl ? lx - lw / 2 - 8 : minX);
        minY = Math.min(minY, sy - 12, c1y - 12, c2y - 12, ey - 12, lbl ? ly - 16 : minY);
        maxX = Math.max(maxX, sx + 12, c1x + 12, c2x + 12, ex + 12, lbl ? lx + lw / 2 + 8 : maxX);
        maxY = Math.max(maxY, sy + 12, c1y + 12, c2y + 12, ey + 12, lbl ? ly + 16 : maxY);
        return { e, idx, d, lx, ly, lbl, lw };
      })
      .filter((x): x is NonNullable<typeof x> => !!x);

    return { items, minX, minY, w: Math.ceil(maxX - minX), h: Math.ceil(maxY - minY) };
  }, [positioned, spec.edges, spec.reversed, horiz, width, height, subgraphs]);

  return (
    <svg className="am-diag-svg" width={routed.w} height={routed.h} viewBox={`${routed.minX} ${routed.minY} ${routed.w} ${routed.h}`} role="img" aria-label={spec.title || "Flow diagram"}>
      <defs>
        <marker id={`${uid}-arr`} viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto-start-reverse">
          <path d="M 1.5 1.8 L 8.5 5 L 1.5 8.2" fill="none" stroke="var(--fg-2)" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
        </marker>
        <marker id={`${uid}-arr-acc`} viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto-start-reverse">
          <path d="M 1.5 1.8 L 8.5 5 L 1.5 8.2" fill="none" stroke="var(--accent)" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" />
        </marker>
      </defs>

      {subgraphs.map((g) => (
        <g key={g.name}>
          <rect className="am-diag-sub-bg" x={g.x} y={g.y} width={g.w} height={g.h} rx={10} />
          <text className="am-diag-sub-lbl" x={g.x + 10} y={g.y + 14}>
            {g.name}
          </text>
        </g>
      ))}

      {routed.items.map(({ e, idx, d, lx, ly, lbl, lw }) => {
        const delay = 100 + idx * 60;
        const maskId = `${uid}-m${idx}`;
        const marker = `url(#${e.thick ? `${uid}-arr-acc` : `${uid}-arr`})`;
        return (
          <g key={`${e.from}-${e.to}-${idx}`}>
            {e.dashed && (
              <mask id={maskId} maskUnits="userSpaceOnUse">
                <path className="am-diag-edge-mask" pathLength={1} d={d} style={{ animationDelay: `${delay}ms` }} />
              </mask>
            )}
            <path
              className={`am-diag-edge-path${e.dashed ? "" : " am-diag-edge-solid"}${e.thick ? " is-thick" : ""}`}
              pathLength={e.dashed ? undefined : 1}
              strokeDasharray={e.dashed ? "5 4" : undefined}
              mask={e.dashed ? `url(#${maskId})` : undefined}
              d={d}
              style={e.dashed ? undefined : { animationDelay: `${delay}ms` }}
            />
            <path
              className="am-diag-edge-head"
              d={d}
              fill="none"
              stroke="var(--fg-2)"
              strokeOpacity={0.001}
              strokeWidth={1}
              markerEnd={marker}
              markerStart={e.bidirectional ? marker : undefined}
              style={{ animationDelay: `${delay + 260}ms` }}
            />
            {lbl && (
              <g className="am-diag-elbl" style={{ animationDelay: `${delay + 180}ms` }}>
                <rect className="am-diag-elbl-bg" x={lx - lw / 2} y={ly - 10} width={lw} height={20} rx={6} />
                <text className="am-diag-elbl-tx" x={lx} y={ly + 4} textAnchor="middle">
                  {lbl}
                </text>
              </g>
            )}
          </g>
        );
      })}

      {[...positioned.values()].map((p) => {
        const n = p.node;
        const delay = p.rank * 75;
        const accent = typeof n.series === "number" ? SERIES_COLORS[Math.abs(n.series) % SERIES_COLORS.length] : null;
        const totalLines = p.labelLines.length + p.detailLines.length;
        const textStartY = p.y + p.h / 2 - ((totalLines - 1) * 15) / 2 + 4;
        const cx = n.kind === "person" ? p.x + 36 : p.x + p.w / 2;
        const anchor = n.kind === "person" ? "start" : "middle";
        const rx = n.kind === "terminal" ? Math.round(p.h / 2) : 9;
        return (
          <g key={n.id} className="am-diag-node" style={{ animationDelay: `${delay}ms` }}>
            {n.kind === "decision" ? (
              <polygon
                className="am-diag-box is-dec"
                points={`${p.x + p.w / 2},${p.y} ${p.x + p.w},${p.y + p.h / 2} ${p.x + p.w / 2},${p.y + p.h} ${p.x},${p.y + p.h / 2}`}
              />
            ) : (
              <rect className={`am-diag-box${n.kind === "terminal" ? " is-term" : ""}`} x={p.x} y={p.y} width={p.w} height={p.h} rx={rx} />
            )}
            {accent && n.kind !== "decision" && (
              <rect x={p.x + 1} y={p.y + 6} width={3} height={Math.max(12, p.h - 12)} rx={1.5} fill={accent} />
            )}
            {n.kind === "person" && (
              <g>
                <circle cx={p.x + 18} cy={p.y + p.h / 2} r={11} fill="var(--accent-soft)" stroke="var(--line-2)" strokeWidth={1} />
                <text x={p.x + 18} y={p.y + p.h / 2 + 3.5} textAnchor="middle" fontSize={10} fontWeight={600} fill="var(--accent)">
                  {(n.avatar || n.label.slice(0, 2)).toUpperCase()}
                </text>
              </g>
            )}
            {p.labelLines.map((line, li) => (
              <text key={li} className="am-diag-lbl" x={cx} y={textStartY + li * 16} textAnchor={anchor}>
                {line}
              </text>
            ))}
            {p.detailLines.map((line, di) => (
              <text key={di} className="am-diag-det" x={cx} y={textStartY + p.labelLines.length * 16 + di * 14 + 2} textAnchor={anchor}>
                {line}
              </text>
            ))}
          </g>
        );
      })}
    </svg>
  );
}

function SequenceSvg({ spec }: { spec: SequenceDiagramSpec }) {
  const uid = useId().replace(/:/g, "");
  const colGap = 152;
  const padX = 24;
  const topY = 18;
  const boxH = 32;
  const rowGap = 44;
  const width = Math.max(280, padX * 2 + (spec.participants.length - 1) * colGap + 124);
  const startY = topY + boxH + 22;
  const height = startY + spec.messages.length * rowGap + 24;
  const xOf = new Map(spec.participants.map((p, idx) => [p.id, padX + 62 + idx * colGap]));

  return (
    <svg className="am-diag-svg" width={width} height={height} viewBox={`0 0 ${width} ${height}`} role="img" aria-label={spec.title || "Sequence diagram"}>
      <defs>
        <marker id={`${uid}-seq`} viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto-start-reverse">
          <path d="M 1.5 1.8 L 8.5 5 L 1.5 8.2" fill="none" stroke="var(--fg-2)" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
        </marker>
      </defs>

      {spec.participants.map((p, idx) => {
        const cx = xOf.get(p.id)!;
        const bw = Math.min(134, Math.max(76, Math.round(p.label.length * 7 + 22)));
        return (
          <g key={p.id} className="am-diag-node" style={{ animationDelay: `${idx * 55}ms` }}>
            <line className="am-diag-seq-line" x1={cx} y1={topY + boxH} x2={cx} y2={height - 16} />
            <rect className="am-diag-box" x={cx - bw / 2} y={topY} width={bw} height={boxH} rx={p.actor ? 16 : 8} />
            <text className="am-diag-lbl" x={cx} y={topY + 20} textAnchor="middle">
              {wrapLines(p.label, 18, 1)[0]}
            </text>
          </g>
        );
      })}

      {spec.messages.map((m, idx) => {
        const x1 = xOf.get(m.from) ?? padX + 62;
        const x2 = xOf.get(m.to) ?? x1;
        const y = startY + idx * rowGap + 12;
        const self = m.from === m.to;
        const d = self ? `M ${x1} ${y - 6} C ${x1 + 36} ${y - 6}, ${x1 + 36} ${y + 18}, ${x1} ${y + 18}` : `M ${x1} ${y} L ${x2} ${y}`;
        const delay = 120 + idx * 80;
        const maskId = `${uid}-sm${idx}`;
        const lbl = wrapLines(m.label || "", 26, 1)[0];
        const lx = self ? x1 + 40 : (x1 + x2) / 2;
        const lw = Math.max(30, Math.round(lbl.length * 6.3 + 12));
        return (
          <g key={idx}>
            {m.block && (
              <text className="am-diag-sub-lbl" x={Math.min(x1, x2) + 4} y={y - 18}>
                {m.block}
              </text>
            )}
            {m.dashed && (
              <mask id={maskId} maskUnits="userSpaceOnUse">
                <path className="am-diag-edge-mask" pathLength={1} d={d} style={{ animationDelay: `${delay}ms` }} />
              </mask>
            )}
            <path
              className={`am-diag-edge-path${m.dashed ? "" : " am-diag-edge-solid"}`}
              pathLength={m.dashed ? undefined : 1}
              strokeDasharray={m.dashed ? "5 4" : undefined}
              mask={m.dashed ? `url(#${maskId})` : undefined}
              d={d}
              style={m.dashed ? undefined : { animationDelay: `${delay}ms` }}
            />
            <path className="am-diag-edge-head" d={d} fill="none" stroke="var(--fg-2)" strokeOpacity={0.001} markerEnd={`url(#${uid}-seq)`} style={{ animationDelay: `${delay + 240}ms` }} />
            {lbl && (
              <g className="am-diag-elbl" style={{ animationDelay: `${delay + 150}ms` }}>
                <rect className="am-diag-elbl-bg" x={self ? lx : lx - lw / 2} y={y - 21} width={lw} height={17} rx={5} />
                <text className="am-diag-elbl-tx" x={self ? lx + lw / 2 : lx} y={y - 9} textAnchor="middle">
                  {lbl}
                </text>
              </g>
            )}
          </g>
        );
      })}
    </svg>
  );
}

function MatrixSvg({ spec }: { spec: MatrixDiagramSpec }) {
  const w = 420;
  const h = 290;
  const pad = 44;
  const iw = w - pad * 2;
  const ih = h - pad * 2;
  const usePct = spec.points.some((p) => p.x > 1 || p.y > 1);
  const norm = (v: number) => Math.max(0, Math.min(1, usePct ? v / 100 : v));
  return (
    <svg className="am-diag-svg" width={w} height={h} viewBox={`0 0 ${w} ${h}`} role="img" aria-label={spec.title || "Matrix diagram"}>
      <rect className="am-diag-box" x={pad} y={pad} width={iw} height={ih} rx={10} />
      <line className="am-diag-seq-line" x1={pad + iw / 2} y1={pad} x2={pad + iw / 2} y2={pad + ih} />
      <line className="am-diag-seq-line" x1={pad} y1={pad + ih / 2} x2={pad + iw} y2={pad + ih / 2} />
      <text className="am-diag-sub-lbl" x={pad} y={h - 22}>{spec.xAxis[0]}</text>
      <text className="am-diag-sub-lbl" x={w - pad} y={h - 22} textAnchor="end">{spec.xAxis[1]}</text>
      <text className="am-diag-sub-lbl" x={w / 2} y={24} textAnchor="middle">{spec.yAxis[1]}</text>
      <text className="am-diag-sub-lbl" x={w / 2} y={h - 7} textAnchor="middle">{spec.yAxis[0]}</text>
      {spec.quadrants && (
        <>
          <text className="am-diag-det" x={pad + 10} y={pad + 18}>{spec.quadrants[0]}</text>
          <text className="am-diag-det" x={w - pad - 10} y={pad + 18} textAnchor="end">{spec.quadrants[1]}</text>
          <text className="am-diag-det" x={pad + 10} y={pad + ih - 10}>{spec.quadrants[2]}</text>
          <text className="am-diag-det" x={w - pad - 10} y={pad + ih - 10} textAnchor="end">{spec.quadrants[3]}</text>
        </>
      )}
      {spec.points.map((pt, i) => {
        const px = pad + 18 + norm(pt.x) * (iw - 36);
        const py = pad + ih - 18 - norm(pt.y) * (ih - 36);
        return (
          <g key={i} className="am-diag-node" style={{ animationDelay: `${i * 70}ms` }}>
            <circle cx={px} cy={py} r={5.5} fill={SERIES_COLORS[i % SERIES_COLORS.length]} />
            <text className="am-diag-lbl" x={px} y={py - 10} textAnchor="middle">{pt.label}</text>
          </g>
        );
      })}
    </svg>
  );
}

function VennSvg({ spec }: { spec: VennDiagramSpec }) {
  const w = 360;
  const h = 210;
  const two = spec.sets.length === 2;
  const coords = two
    ? [{ cx: 138, cy: 105 }, { cx: 222, cy: 105 }]
    : [{ cx: 146, cy: 88 }, { cx: 214, cy: 88 }, { cx: 180, cy: 132 }];
  return (
    <svg className="am-diag-svg" width={w} height={h} viewBox={`0 0 ${w} ${h}`} role="img" aria-label={spec.title || "Venn diagram"}>
      {spec.sets.slice(0, 3).map((s, i) => {
        const c = coords[i];
        const col = SERIES_COLORS[i % SERIES_COLORS.length];
        return (
          <g key={s.label} className="am-diag-node" style={{ animationDelay: `${i * 80}ms` }}>
            <circle cx={c.cx} cy={c.cy} r={62} fill={col} fillOpacity={0.12} stroke={col} strokeOpacity={0.6} strokeWidth={1.4} />
            <text className="am-diag-lbl" x={c.cx + (i === 0 ? -18 : i === 1 ? 18 : 0)} y={c.cy + (two ? 0 : i === 2 ? 22 : -18)} textAnchor="middle">
              {s.label}
            </text>
            {s.count !== undefined && (
              <text className="am-diag-det" x={c.cx + (i === 0 ? -18 : i === 1 ? 18 : 0)} y={c.cy + (two ? 15 : i === 2 ? 36 : -4)} textAnchor="middle">
                {String(s.count)}
              </text>
            )}
          </g>
        );
      })}
      {spec.overlap !== undefined && (
        <text className="am-diag-lbl" x={180} y={two ? 109 : 106} textAnchor="middle">
          {String(spec.overlap)}
        </text>
      )}
    </svg>
  );
}

export function DiagramBlock({ spec, raw, lang }: { spec: DiagramSpec; raw: string; lang: string }) {
  const [showSource, setShowSource] = useState(false);
  const [replay, setReplay] = useState(0);
  const [copied, setCopied] = useState(false);
  const label = spec.title || `${lang === "mmd" ? "mermaid" : lang} · ${spec.subkind}`;

  const onCopy = async () => {
    if (!(await copyWithToast(raw))) return;
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1400);
  };

  return (
    <div className="am-diag-card">
      <div className="am-diag-hd">
        <span className="am-diag-title">{label}</span>
        {!showSource && (
          <button type="button" className="am-diag-btn" onClick={() => setReplay((n) => n + 1)} title="Replay diagram animation">
            Replay
          </button>
        )}
        <button type="button" className={`am-diag-btn${showSource ? " is-on" : ""}`} onClick={() => setShowSource((v) => !v)}>
          {showSource ? "Diagram" : "Code"}
        </button>
        <button type="button" className={`am-diag-btn${copied ? " is-on" : ""}`} onClick={() => void onCopy()}>
          {copied ? "Copied" : "Copy"}
        </button>
      </div>
      {showSource ? (
        <pre className="am-diag-src">{raw}</pre>
      ) : (
        <div className="am-diag-stage" key={replay}>
          {spec.type === "flow" && <FlowSvg spec={spec} />}
          {spec.type === "sequence" && <SequenceSvg spec={spec} />}
          {spec.type === "matrix" && <MatrixSvg spec={spec} />}
          {spec.type === "venn" && <VennSvg spec={spec} />}
        </div>
      )}
    </div>
  );
}
