// Settings → Machines: which machines this Mac can see, and which devices and machines can see this Mac.
import { useCallback, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { fmtAgo } from "../../../lib/format";
import { machinesApi, mreq, type Grant, type PeerInfo } from "../../api/machines";
import { showToast } from "../../../app/toast";
import { ConfirmInline } from "../../components/Confirm";
import { copy } from "../../../lib/clipboard";
import "../../styles/settings.css";
import { SettingsTabs } from "./Tabs";
import { levelText, useFleet } from "../../api/fleet";

const LEVEL_HELP: Record<string, string> = {
  view: "sees sessions, threads and requests",
  control: "also answers requests and drives agents",
  admin: "also terminals, search and settings",
};

/** The name every machine and the thread list show for this Mac. */
function SelfName() {
  const fleet = useFleet();
  const cur = fleet.machines.find((m) => m.self)?.name || "";
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => setName(cur), [cur]);
  const save = async (n: string) => {
    setBusy(true);
    try {
      const r = await mreq<{ name: string }>("PUT", "/api/fleet/name", { name: n });
      setName(r.name);
      showToast("Machine name saved", r.name);
    } catch (e) {
      showToast("Name not saved", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="ibox">
      <h3>This machine</h3>
      <p className="sx-p">The name the thread list and other machines show for this Mac. Empty uses the computer name.</p>
      <div className="sx-row">
        <input className="inp" value={name} maxLength={40} onChange={(e) => setName(e.target.value)} placeholder="For example: Work Mac" aria-label="This machine's name" />
        <button className="btn" disabled={busy || name.trim() === cur} onClick={() => void save(name)}>
          Save
        </button>
      </div>
    </div>
  );
}

function Peers() {
  const [list, setList] = useState<PeerInfo[] | null>(null);
  const [url, setUrl] = useState("");
  const [code, setCode] = useState("");
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [open, setOpen] = useState(false);
  const load = useCallback(() => void machinesApi.peers().then(setList).catch((e: Error) => showToast("Machines", e.message, { kind: "alert" })), []);
  useEffect(load, [load]);
  const add = async () => {
    setBusy(true);
    try {
      await machinesApi.addPeer(url.trim(), code.trim(), name.trim());
      setUrl(""), setCode(""), setName(""), setOpen(false);
      load();
    } catch (e) {
      showToast("Not added", (e as Error).message, { kind: "alert" });
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="ibox">
      <h3>Machines this Mac can see</h3>
      <p className="sx-p">Other machines that gave this Mac access. Each one decides what this Mac may do there.</p>
      {list && list.length > 0 && (
        <ul className="sx-devs">
          {list.map((p) => (
            <li key={p.name} className="sx-dev">
              <div>
                <b>
                  <Link to={`/m/${encodeURIComponent(p.name)}`}>{p.name}</Link>
                </b>
                <div className="muted sm">
                  {p.url} · <span className="pill">{levelText(p.level)}</span> · <span className={p.status === "online" ? "ok-t" : "err-t"}>{p.status}</span>
                </div>
              </div>
              <button className="btn sm ghost" onClick={() => void machinesApi.removePeer(p.name).then(load)}>
                Remove
              </button>
            </li>
          ))}
        </ul>
      )}
      {list && list.length === 0 && <p className="sx-p muted">None yet.</p>}
      {!open ? (
        <button className="btn pri" style={{ marginTop: 10 }} onClick={() => setOpen(true)}>
          Add machine
        </button>
      ) : (
        <div className="sx-col" style={{ gap: 10, marginTop: 10 }}>
          <label className="sx-fl">
            <span>Address</span>
            <input className="inp" placeholder="http://100.64.0.9:7777" value={url} onChange={(e) => setUrl(e.target.value)} />
          </label>
          <label className="sx-fl">
            <span>Pairing code</span>
            <input className="inp mono" placeholder="Shown on that machine" value={code} onChange={(e) => setCode(e.target.value)} />
          </label>
          <label className="sx-fl">
            <span>Name (optional)</span>
            <input className="inp" placeholder="mac2" value={name} onChange={(e) => setName(e.target.value)} />
          </label>
          <div className="sx-row">
            <button className="btn pri" disabled={busy || !url.trim() || !code.trim()} onClick={() => void add()}>
              {busy ? "Adding…" : "Add"}
            </button>
            <button className="btn ghost" disabled={busy} onClick={() => setOpen(false)}>
              Cancel
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

function Grants() {
  const [list, setList] = useState<Grant[] | null>(null);
  const [name, setName] = useState("");
  const [level, setLevel] = useState("view");
  const [made, setMade] = useState<{ addr: string; code: string } | null>(null);
  const load = useCallback(() => void machinesApi.grants().then(setList).catch((e: Error) => showToast("Access", e.message, { kind: "alert" })), []);
  useEffect(load, [load]);
  const act = async (f: () => Promise<unknown>) => {
    try {
      await f();
    } catch (e) {
      showToast("Not changed", (e as Error).message, { kind: "alert" });
    }
    load();
  };
  const make = async () => {
    try {
      const r = await machinesApi.machineCode(name.trim(), level);
      const [addr, code] = r.pairUrl.split("/pair#");
      setMade({ addr, code });
      setName("");
      load();
    } catch (e) {
      showToast("No code", (e as Error).message, { kind: "alert" });
    }
  };
  const active = (list || []).filter((g) => !g.revokedAt);
  return (
    <div className="ibox">
      <h3>Who can see this Mac</h3>
      <p className="sx-p">Your devices and other machines with access here. A machine is never admin and works only from the address it paired from.</p>
      {active.length > 0 && (
        <ul className="sx-devs">
          {active.map((g) => (
            <li key={g.id} className="sx-dev">
              <div>
                <b>{g.name}</b> <span className="muted sm">{g.kind}</span>
                <div className="muted sm">
                  {g.lastUsedAt ? `last used ${fmtAgo(g.lastUsedAt)}` : "not used yet"}
                  {g.boundIp ? ` · from ${g.boundIp}` : ""} · {LEVEL_HELP[g.level] || ""}
                </div>
              </div>
              <div className="btns">
                <select className="inp" value={g.level} onChange={(e) => void act(() => machinesApi.setLevel(g.id, e.target.value))} aria-label={`Level of ${g.name}`}>
                  <option value="view">View only</option>
                  <option value="control">Full</option>
                  {g.kind !== "machine" && <option value="admin">Admin</option>}
                </select>
                <ConfirmInline prompt="Revoke?" label={`Revoke ${g.name}`} className="btn sm dng" onConfirm={() => void act(() => machinesApi.revoke(g.id))}>
                  Revoke
                </ConfirmInline>
              </div>
            </li>
          ))}
        </ul>
      )}
      <h3 style={{ marginTop: 14 }}>Let another machine see this Mac</h3>
      <div className="sx-col" style={{ gap: 10 }}>
        <label className="sx-fl">
          <span>Name of the other machine</span>
          <input className="inp" placeholder="rohit-mac" value={name} onChange={(e) => setName(e.target.value)} />
        </label>
        <label className="sx-fl">
          <span>Access level</span>
          <select className="inp" value={level} onChange={(e) => setLevel(e.target.value)}>
            <option value="view">View only: {LEVEL_HELP.view}</option>
            <option value="control">Full: {LEVEL_HELP.control}</option>
          </select>
        </label>
        <button className="btn pri" disabled={!name.trim()} onClick={() => void make()}>
          Create pairing code
        </button>
        {made && (
          <div className="sx-note">
            On the other machine: Settings → Machines → Add machine. Address <code>{made.addr}</code>, code{" "}
            <code onClick={() => void copy(made.code)} title="Copy">
              {made.code}
            </code>
            . The code works once.
          </div>
        )}
      </div>
    </div>
  );
}

export default function Machines() {
  return (
    <div className="view pad sx">
      <SettingsTabs />
      <div className="viewhead">
        <div>
          <h2>Machines</h2>
          <p>Each machine keeps its own sessions. A machine sees another one only when that machine allows it.</p>
        </div>
      </div>
      <div className="sx-col">
        <SelfName />
        <Peers />
        <Grants />
      </div>
    </div>
  );
}
