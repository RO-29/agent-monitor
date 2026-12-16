'use strict';
const vscode = require('vscode');
const fs = require('fs');
const os = require('os');
const path = require('path');
const crypto = require('crypto');

const VERSION = require('./package.json').version;
let out, abort, stopped, connected = false, baseUrl = '', header = null;

function daemonUrl() {
  const u = process.env.AGENT_MONITOR_URL ||
    'http://127.0.0.1:' + (process.env.AGENT_MONITOR_PORT || 7777);
  const p = new URL(u);
  if (p.hostname !== '127.0.0.1' && p.hostname !== 'localhost') {
    throw new Error('refusing non-loopback daemon URL');
  }
  return u.replace(/\/+$/, '');
}

function readHeader() {
  const home = process.env.AGENT_MONITOR_HOME || path.join(os.homedir(), '.agent-monitor');
  try {
    const line = fs.readFileSync(path.join(home, 'local-token.hdr'), 'utf8').split('\n')[0].trim();
    const i = line.indexOf(':');
    header = i > 0 ? [line.slice(0, i).trim(), line.slice(i + 1).trim()] : null;
  } catch (_) { header = null; }
}

const clip = (s) => String(s == null ? '' : s).slice(0, 80);
const sleep = (ms, sig) => new Promise((res) => {
  const t = setTimeout(res, ms);
  sig.addEventListener('abort', () => { clearTimeout(t); res(); }, { once: true });
});

async function post(route, body, sig) {
  for (let attempt = 0; attempt < 2; attempt++) {
    if (!header) readHeader();
    const headers = { 'Content-Type': 'application/json' };
    if (header) headers[header[0]] = header[1];
    const ctl = new AbortController();
    const onAbort = () => ctl.abort();
    sig.addEventListener('abort', onAbort, { once: true });
    const timer = setTimeout(() => ctl.abort(), 40000);
    try {
      const res = await fetch(baseUrl + route, {
        method: 'POST', headers, body: JSON.stringify(body), signal: ctl.signal,
      });
      if (res.status === 401 && attempt === 0) { readHeader(); continue; }
      return res;
    } finally {
      clearTimeout(timer);
      sig.removeEventListener('abort', onAbort);
    }
  }
}

async function runFirstAvailable(candidates) {
  const all = new Set(await vscode.commands.getCommands(true));
  let lastErr = null;
  for (const [name, args] of candidates) {
    if (!all.has(name)) continue;
    try {
      return await vscode.commands.executeCommand(name, ...args);
    } catch (e) {
      lastErr = e;
    }
  }
  throw lastErr || new Error('no matching Cursor command available');
}

async function runIfAvailable(name, args) {
  const all = new Set(await vscode.commands.getCommands(true));
  if (!all.has(name)) {
    return { unsupported: true, status: 'unsupported', error: name + ' is not available in this Cursor build' };
  }
  return vscode.commands.executeCommand(name, ...args);
}

async function runOp(op) {
  const cmd = (name, ...args) => vscode.commands.executeCommand(name, ...args);
  const queueArgs = op.index != null ? [op.composerId, op.index] : [op.composerId];
  switch (op.op) {
    case 'accept': return cmd('composer.acceptPendingFromNotification', op.composerId);
    case 'reject': return cmd('composer.rejectPendingFromNotification', op.composerId);
    case 'approveShell': return runIfAvailable('composer.approvePendingShellToolDecision', [op.composerId]);
    case 'allowlist': return cmd('composer.approvePendingShellToolDecisionAllowlist', op.composerId);
    case 'skip': return cmd('composer.skipPendingShellToolDecision', op.composerId);
    case 'acceptPlan': return runIfAvailable('composer.acceptPlan', [op.composerId]);
    case 'acceptAll': return cmd('composer.accept_all', op.composerId);
    case 'rejectAll': return cmd('composer.reject_all', op.composerId);
    case 'acceptDiff': return runIfAvailable('composer.accept_diff', [op.composerId]);
    case 'acceptDiffFile':
      return runIfAvailable('composer.accept_diff_file', op.text ? [op.composerId, op.text] : [op.composerId]);
    case 'diffSummary': return runIfAvailable('composer.diff_summary', [op.composerId]);
    case 'stop':
      return runFirstAvailable([
        ['composer.cancelChat', [op.composerId]],
        ['composer.cancelComposerStep', [op.composerId]],
        ['composer.cancelTerminalToolCall', [op.composerId]],
      ]);
    case 'resume':
      if (op.composerId) await cmd('composer.openComposer', op.composerId);
      return runFirstAvailable([
        ['composer.resumeCurrentChat', []],
      ]);
    case 'send':
      return { unsupported: true, status: 'unsupported', error: 'direct chat send commands are unavailable; use desktopBridge' };
    case 'queueSteer': return cmd('composer.queue.steer', ...queueArgs);
    case 'queueInterrupt': return cmd('composer.queue.interrupt', ...queueArgs);
    case 'queueMoveToNewChat': return cmd('composer.queue.moveToNewChat', ...queueArgs);
    case 'open': return cmd('composer.openComposer', op.composerId);
    case 'clipboard': return vscode.env.clipboard.writeText(String(op.text == null ? '' : op.text));
    case 'createComposer':
      return runFirstAvailable([
        ['composer.createComposer', op.text ? [{ text: op.text }] : []],
        ['composer.newAgentChat', op.text ? [{ text: op.text }] : []],
      ]);
    case 'newChat':
      return runFirstAvailable([
        ['composer.newAgentChat', op.text ? [{ query: op.text }] : []],
        ['composer.createComposer', op.text ? [{ query: op.text }] : []],
        ['workbench.action.chat.open', [{ query: op.text }]],
      ]);
    case 'ping': return undefined;
    default: throw new Error('unknown op');
  }
}

async function handle(op, windowId, sig) {
  let ok = true, error = '', status = 'ok';
  try {
    const res = await runOp(op);
    if (res && res.unsupported) {
      ok = false;
      status = res.status || 'unsupported';
      error = res.error || 'unsupported command';
    }
  } catch (e) {
    ok = false;
    status = 'error';
    error = e && e.message ? e.message : String(e);
  }
  out.appendLine(`op ${clip(op.id)} ${clip(op.op)} ${ok ? 'ok' : status + ': ' + clip(error)}`);
  try {
    await post('/api/cursor/ext/result', { window: windowId, id: op.id, ok, status, error }, sig);
  } catch (e) {
    if (!sig.aborted) out.appendLine('result post error: ' + clip(e.message));
  }
}

async function loop(windowId, sig) {
  let backoff = 1000;
  while (!sig.aborted) {
    try {
      const folders = (vscode.workspace.workspaceFolders || []).map((f) => f.uri.fsPath);
      const res = await post('/api/cursor/ext/poll', {
        window: windowId, folders, version: VERSION, cursorVersion: vscode.version, wait: 25,
      }, sig);
      if (res.status !== 200) throw new Error('poll status ' + res.status);
      const data = await res.json();
      if (!connected) out.appendLine('connected to ' + baseUrl);
      connected = true; backoff = 1000;
      for (const op of (data && data.ops) || []) {
        if (sig.aborted) break;
        await handle(op, windowId, sig);
      }
    } catch (e) {
      if (sig.aborted) break;
      if (connected) out.appendLine('disconnected: ' + clip(e.message));
      connected = false;
      await sleep(backoff, sig);
      backoff = Math.min(backoff * 2, 30000);
    }
  }
}

function activate(context) {
  out = vscode.window.createOutputChannel('agent-monitor');
  context.subscriptions.push(out);
  context.subscriptions.push(vscode.commands.registerCommand('agentMonitor.bridgeStatus', () => {
    vscode.window.showInformationMessage(
      `agent-monitor bridge: ${connected ? 'connected' : 'not connected'} (${baseUrl || 'no daemon URL'})`);
  }));
  try { baseUrl = daemonUrl(); } catch (e) { out.appendLine(clip(e.message)); return; }
  const windowId = crypto.randomBytes(8).toString('hex');
  abort = new AbortController();
  stopped = loop(windowId, abort.signal);
  out.appendLine(`started window ${windowId} -> ${baseUrl}`);
}

async function deactivate() {
  if (abort) abort.abort();
  if (stopped) await stopped;
}

module.exports = { activate, deactivate };
