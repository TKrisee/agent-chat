import { useEffect, useRef, useState } from 'preact/hooks';
import type { Engine, McpServer, McpSignIn, McpSwitch, Project } from '../contract';
import { withDay } from './when';
import { tildeHome } from './format';
import { mcpDraft, parseMcpConfig } from './sources';
import { Switch } from './Switch';

const EXAMPLE = `{
  "mcpServers": {
    "laravel-boost": { "command": "php", "args": ["artisan", "boost:mcp"] },
    "docs": { "url": "https://mcp.example.com", "headers": { "Authorization": "Bearer …" } }
  }
}`;

const quote = (a: string) => /\s/.test(a) ? `"${a}"` : a;
/** Full command line, for the tooltip. */
const target = (s: McpServer) => s.transport === 'http' ? s.url : [s.command ?? '', ...(s.args ?? [])].map(quote).join(' ');
/** Shown command line: the program's name, and home folders as ~. */
const shown = (s: McpServer) => s.transport === 'http' ? s.url
  : [(s.command ?? '').split(/[\\/]/).pop() ?? '', ...(s.args ?? []).map(tildeHome)].map(quote).join(' ');

/** Settings › MCP servers: one list for the whole app; projects switch servers on for their lead and workers. */
export function McpSection({ engine }: { engine: Engine }) {
  const [servers, setServers] = useState<McpServer[] | null>(null);
  const [text, setText] = useState('');
  const [editing, setEditing] = useState<string | null>(null);
  const [problem, setProblem] = useState('');
  // A GitHub device sign-in waiting for the operator to enter its code on github.com.
  const [device, setDevice] = useState<(McpSignIn & { serverId: string; flowId: string }) | null>(null);
  const [copied, setCopied] = useState(false);
  const starting = useRef(false);
  const load = () => engine.mcpServers().then(setServers).catch(e => setProblem(e instanceof Error ? e.message : 'Could not load MCP servers'));
  useEffect(() => {
    void load();
    // A browser sign-in finishes in another tab: refresh when the operator comes back.
    const back = () => { if (document.visibilityState === 'visible') void load(); };
    document.addEventListener('visibilitychange', back);
    window.addEventListener('focus', back);
    return () => { document.removeEventListener('visibilitychange', back); window.removeEventListener('focus', back); };
  }, []);
  const signIn = async (s: McpServer) => {
    if (starting.current || device) return;
    starting.current = true;
    setProblem('');
    // Open the tab first, inside the click, so the browser doesn't block it as a popup.
    let tab: Window | null = null;
    try {
      tab = window.open('', '_blank');
      if (tab) tab.opener = null;
      const started = await engine.signInMcpServer(s.id);
      const page = started.url ?? started.verificationUri;
      if (page && tab) tab.location.href = page; else tab?.close();
      if (started.flowId && started.userCode) { setCopied(false); setDevice({ ...started, serverId: s.id, flowId: started.flowId }); }
      await load();
    } catch (e) { tab?.close(); setProblem(e instanceof Error ? e.message : 'Could not start sign-in'); }
    finally { starting.current = false; }
  };
  // Ask how the device sign-in is going until it ends. The engine polls GitHub itself.
  useEffect(() => {
    if (!device) return;
    const timer = setInterval(() => void engine.mcpSignInStatus(device.flowId).then(({ status }) => {
      if (status === 'pending') return;
      setDevice(null);
      setProblem(status === 'denied' ? 'The sign-in was declined on GitHub.'
        : status === 'expired' ? 'The code expired before it was entered. Click Sign in for a new one.'
        : status === 'failed' ? 'The sign-in failed. Click Sign in to try again.' : '');
      void load();
    // A failed check says so and keeps the code on screen; the next check may still succeed.
    }).catch(e => setProblem(e instanceof Error ? e.message : 'Could not check the sign-in')), 3000);
    return () => clearInterval(timer);
  }, [device?.flowId]);
  const cancelDevice = () => {
    if (!device) return;
    void engine.cancelMcpSignIn(device.flowId).catch(() => undefined);
    setDevice(null);
  };
  const copyCode = async () => {
    if (!device?.userCode) return;
    try { await navigator.clipboard.writeText(device.userCode); setCopied(true); } catch { setCopied(false); }
  };
  const config = text.trim() ? parseMcpConfig(text) : null;
  const save = async () => {
    if (!config) return;
    setProblem('');
    try { await engine.saveMcpServers(config, editing ?? undefined); setText(''); setEditing(null); await load(); }
    catch (e) { setProblem(e instanceof Error ? e.message : 'Could not save'); }
  };
  const remove = async (s: McpServer) => {
    if (!confirm(`Remove ${s.name}? Projects that use it lose it at their next agent start.`)) return;
    try { await engine.removeMcpServer(s.id); await load(); } catch (e) { setProblem(e instanceof Error ? e.message : 'Could not remove'); }
  };
  return <section class="sectionbox mcp"><h2>MCP servers</h2>
    <p>Tools agents can use. Switch each one on in a project's Settings.</p>
    {servers === null ? <p class="d">{problem || 'Loading…'}</p> : <>
      {servers.length === 0 && <p class="d">No MCP servers yet.</p>}
      {servers.map(s => <div class="setting mcp-row">
        <div><h2><span class="mcp-name">{s.name}</span><span class="pill" style="margin-left:8px">{s.transport === 'http' ? 'web' : 'command'}</span>
          {s.locked ? <span class="pill men" style="margin-left:6px">locked</span>
            : s.auth === 'oauth' && <span class={`pill ${s.signedIn ? 'ok' : 'men'}`} style="margin-left:6px">{s.signedIn ? 'signed in' : 'not signed in'}</span>}</h2>
          <p><code class="mcp-target" title={target(s)}>{shown(s)}</code></p>
          {s.locked && <p class="d">Slop Machine can't read this server's secrets. Unlock your system's password store and restart Slop Machine, or enter them again.</p>}
          {Boolean(s.envKeys?.length || s.headerKeys?.length) && <p class="d">Secrets: {[...(s.envKeys ?? []), ...(s.headerKeys ?? [])].map(k => `${k} ••••`).join(', ')}</p>}
          {s.installUrl && s.signedIn && device?.serverId !== s.id && <p class="d">Choose which private repositories the app can access. <a href={s.installUrl} target="_blank" rel="noopener noreferrer">Choose repos</a></p>}
          {device?.serverId === s.id && <div class="mcp-device" role="status">
            <p>Enter this code on <a href={device.verificationUri} target="_blank" rel="noopener noreferrer">{device.verificationUri?.replace(/^https:\/\//, '')}</a>:</p>
            <p class="mcp-code-row"><code class="mcp-code">{device.userCode}</code>
              <button type="button" class="bt" onClick={() => void copyCode()}>{copied ? 'Copied' : 'Copy code'}</button>
              <button type="button" class="bt" onClick={cancelDevice}>Cancel</button></p>
            <p class="d">Waiting for you to approve it.{device.expiresAt && Number.isFinite(Date.parse(device.expiresAt)) && ` The code works until ${withDay(device.expiresAt)}.`}</p>
            {device.installUrl && <p class="d">Choose which private repositories the app can access. <a href={device.installUrl} target="_blank" rel="noopener noreferrer">Choose repos</a></p>}
          </div>}
          </div>
        <span class="btnrow">
          {s.transport === 'http' && (s.auth === 'oauth' || (s.auth !== 'static' && !s.headerKeys?.length)) &&
            <button type="button" disabled={device !== null} class={`bt${s.auth === 'oauth' && !s.signedIn ? ' pri' : ''}`} title={s.auth === 'oauth' ? 'Sign in in your browser' : 'Check whether this server offers a browser sign-in'}
              onClick={() => void signIn(s)}>{s.auth === 'oauth' ? (s.signedIn ? 'Sign in again' : 'Sign in') : 'Check sign-in'}</button>}
          <button type="button" class="bt" onClick={() => { setEditing(s.id); setText(mcpDraft(s)); }}>Edit</button>
          <button type="button" class="bt" disabled={device?.serverId === s.id} onClick={() => void remove(s)}>Remove</button></span></div>)}
      <div class="mcp-paste">
        <h2>{editing ? `Edit ${servers.find(s => s.id === editing)?.name ?? 'server'}` : 'Add servers'}</h2>
        <p class="d">{editing
          ? 'Secrets you leave out stay as they are; null removes one. A new command or address needs every secret again and switches the server off in every project.'
          : 'Paste the mcpServers text from the tool\'s own instructions. Secrets go only in env or headers. If it needs a sign-in, a button appears here.'}</p>
        <textarea class="field mcp-json" rows={editing ? Math.min(24, Math.max(12, text.split('\n').length + 2)) : 7} spellcheck={false} placeholder={EXAMPLE} value={text} onInput={e => setText((e.target as HTMLTextAreaElement).value)} />
        {text.trim() && !config && <p class="send-error">That isn't an {'{ "mcpServers": { … } }'} object with at least one server.</p>}
        <div class="btnrow">{editing && <button type="button" class="bt" onClick={() => { setEditing(null); setText(''); }}>Cancel</button>}
          <button type="button" class="bt pri" disabled={!config} onClick={() => void save()}>{editing ? 'Save' : 'Add'}</button></div>
      </div></>}
    {problem && servers !== null && <p class="send-error" role="alert">{problem}</p>}
  </section>;
}

/** Per-project switches: which MCP servers this project's lead and workers get. The project's map from the engine
 * is the truth (it changes when a server's target is edited); saves run one at a time from the latest map. */
export function ProjectMcp({ engine, project }: { engine: Engine; project: Project }) {
  const [servers, setServers] = useState<McpServer[] | null>(null);
  const [on, setOn] = useState<Record<string, McpSwitch>>(project.mcpServers ?? {});
  const [note, setNote] = useState('');
  const latest = useRef(on);
  const queue = useRef<Promise<void>>(Promise.resolve());
  useEffect(() => { void engine.mcpServers().then(setServers).catch(() => setServers([])); }, []);
  const incoming = JSON.stringify(project.mcpServers ?? {});
  useEffect(() => { latest.current = project.mcpServers ?? {}; setOn(latest.current); }, [project.id, incoming]);
  const flip = (id: string, role: keyof McpSwitch, value: boolean) => {
    const projectId = project.id;
    queue.current = queue.current.then(async () => {
      const before = latest.current;
      const current = before[id] ?? { lead: false, worker: false };
      const next = { ...before, [id]: { ...current, [role]: value } };
      if (!next[id].lead && !next[id].worker) delete next[id];
      latest.current = next; setOn(next);
      try { await engine.updateProject(projectId, { mcpServers: next }); setNote('Saved. Agents pick this up when they next start.'); }
      catch (e) { latest.current = before; setOn(before); setNote(e instanceof Error ? e.message : 'Could not save'); }
    });
  };
  if (servers === null) return null;
  return <div class="project-mcp">
    <div class="mcp-head"><b>MCP servers</b>{servers.length > 0 && <><span>Lead</span><span>Workers</span></>}</div>
    {servers.length === 0 && <p class="muted pop-note">None yet. Add them in Settings › MCP servers.</p>}
    {servers.map(s => <div class="mcp-switches"><span title={target(s)}>{s.name}</span>
      {(['lead', 'worker'] as const).map(role => { const value = Boolean(on[s.id]?.[role]);
        return <Switch on={value} label={`${s.name} for ${role === 'lead' ? 'the lead' : 'workers'}`} set={v => flip(s.id, role, v)} />; })}
    </div>)}
    {note && <p class="muted pop-note">{note}</p>}
  </div>;
}
