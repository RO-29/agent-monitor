export type Command = { commandId: string; generation: string };
type Attempt = Command & { route: string };
type Draft = {
  thread: string;
  text: string;
  attachments?: string[];
  generation?: string;
  receipts?: { id: string; state: string }[];
};

const attempts = new Map<string, Attempt>();
const sending = new Set<string>();

async function keyFor(draft: Draft) {
  const key = JSON.stringify([draft.thread, draft.text, draft.attachments || []]);
  if (!crypto.subtle) return key;
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key));
  return "am.delivery." + Array.from(new Uint8Array(digest), (v) => v.toString(16).padStart(2, "0")).join("");
}

function remember(key: string, value?: Attempt) {
  if (value) attempts.set(key, value);
  else attempts.delete(key);
  if (!crypto.subtle) return;
  try {
    if (value) sessionStorage.setItem(key, JSON.stringify(value));
    else sessionStorage.removeItem(key);
  } catch { /* Storage disabled. Keep the in-memory guard. */ }
}

function previous(key: string): Attempt | undefined {
  if (attempts.has(key) || !crypto.subtle) return attempts.get(key);
  try { return JSON.parse(sessionStorage.getItem(key) || "null") || undefined; }
  catch { return undefined; }
}

export async function deliver<T>(draft: Draft, route: string, send: (command: Command) => Promise<T>): Promise<T> {
  if (!draft.generation) throw new Error("Cannot verify the controller. Refresh the conversation before sending.");
  const key = await keyFor(draft);
  if (sending.has(key)) throw new Error("Delivery is already in progress.");
  let prior = previous(key);
  const state = prior && draft.receipts?.find((r) => r.id === prior?.commandId)?.state;
  if (state === "sent" || state === "queued") {
    remember(key);
    throw new Error("The previous message was already accepted. Send again only if you want to repeat it.");
  }
  if (state === "cancelled" || state === "failed") {
    remember(key);
    prior = undefined;
  }
  if (prior && (prior.generation !== draft.generation || prior.route !== route)) {
    throw new Error("The delivery route changed. Check the previous receipt before sending another message.");
  }
  const command = prior || {
    commandId: crypto.randomUUID?.() || Array.from(crypto.getRandomValues(new Uint8Array(16)), (v) => v.toString(16).padStart(2, "0")).join(""),
    generation: draft.generation,
    route,
  };
  sending.add(key);
  remember(key, command);
  try {
    const result = await send(command);
    remember(key);
    return result;
  } catch (e) {
    const status = (e as { status?: number })?.status || 0;
    if (!prior && status >= 400 && status < 500 && status !== 408) remember(key);
    throw e;
  } finally {
    sending.delete(key);
  }
}
