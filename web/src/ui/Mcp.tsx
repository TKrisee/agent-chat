import { useEffect, useRef, useState } from 'preact/hooks';
import type { Engine, McpServer, McpSignIn, McpSwitch, Project } from '../contract';
import { withDay } from './when';
import { mcpDraft, parseMcpConfig } from './sources';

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
const home = (a: string) => a.replace(/^(\/Users\/[^/]+|\/home\/[^/]+|[A-Za-z]:\\Users\\[^\\]+)(?=[\\/]|$)/, '~');
const shown = (s: McpServer) => s.transport === 'http' ? s.url
  : [(s.command ?? '').split(/[\\/]/).pop() ?? '', ...(s.args ?? []).map(home)].map(quote).join(' ');

/** Settings › MCP servers: one list for the whole app; projects switch servers on for their lead and workers. */
export function McpSection({ engine }: { engine: Engine }) {
  const [servers, setServers] = useState<McpServer[] | null>(null);
  const [text, setText] = useState('');
  const [editing, setEditing] = useState<string | null>(null);
  const [problem, setProblem] = useState('');
  // A device sign-in waiting for the operator to enter its code on the provider's page.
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
  // Ask how the device sign-in is going until it ends. The engine keeps polling the provider itself.
  useEffect(() => {
    if (!device) return;
    let stop = false;
    let timer: ReturnType<typeof setTimeout>;
    const expiresAt = Date.parse(device.expiresAt ?? '');
    const expiredMessage = 'The code expired before it was entered. Click Sign in for a new one.';
    const deadline = Number.isFinite(expiresAt) ? setTimeout(() => {
      if (stop) return;
      stop = true;
      clearTimeout(timer);
      setDevice(null);
      setProblem(expiredMessage);
    }, Math.max(0, expiresAt - Date.now())) : undefined;
    const tick = async () => {
      try {
        const { status, message } = await engine.mcpSignInStatus(device.flowId);
        if (stop || status === 'pending') return;
        stop = true;
        setDevice(null);
        if (status === 'denied') setProblem('The sign-in was declined on the provider\'s page.');
        else if (status === 'expired') setProblem(message || expiredMessage);
        else if (status === 'failed') setProblem(message || 'The sign-in failed. Click Sign in to try again.');
        else setProblem('');
        await load();
      } catch (e) { if (!stop) setProblem(e instanceof Error ? e.message : 'Could not check the sign-in'); }
      finally { if (!stop) timer = setTimeout(() => void tick(), 3000); }
    };
    timer = setTimeout(() => void tick(), 3000);
    return () => { stop = true; clearTimeout(timer); clearTimeout(deadline); };
  }, [device?.flowId]);
  const cancelDevice = async () => {
    if (!device) return;
    const { flowId } = device;
    setDevice(null);
    setProblem('');
    try { await engine.cancelMcpSignIn(flowId); } catch { /* the flow ends on its own when the code expires */ }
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
    <p>Tools agents can call. A new server starts switched off in every project. Switch it on for a project's lead or workers in that project's Settings.</p>
    {servers === null ? <p class="d">{problem || 'Loading…'}</p> : <>
      {servers.length === 0 && <p class="d">No MCP servers yet.</p>}
      {servers.map(s => <div class="setting mcp-row">
        <div><h2><span class="mcp-name">{s.name}</span><span class="pill" style="margin-left:8px">{s.transport === 'http' ? 'web' : 'command'}</span>
          {s.locked ? <span class="pill men" style="margin-left:6px">locked</span>
            : s.auth === 'oauth' && <span class={`pill ${s.signedIn ? 'ok' : 'men'}`} style="margin-left:6px">{s.signedIn ? 'signed in' : 'not signed in'}</span>}</h2>
          <p><code class="mcp-target" title={target(s)}>{shown(s)}</code></p>
          {s.locked && <p class="d">Agent Chat can't read this server's secrets from your system's credential store, so agents can't use it. Unlock the credential store and restart Agent Chat. If a secret is missing, enter it again or sign in again.</p>}
          {Boolean(s.envKeys?.length || s.headerKeys?.length) && <p class="d">Secrets: {[...(s.envKeys ?? []), ...(s.headerKeys ?? [])].map(k => `${k} ••••`).join(', ')}</p>}
          {s.installUrl && s.signedIn && device?.serverId !== s.id && <p class="d">Choose which private repositories the app can access. <a href={s.installUrl} target="_blank" rel="noopener noreferrer">Choose repos</a></p>}
          {device?.serverId === s.id && <div class="mcp-device" role="status">
            <p>Enter this code on {device.verificationUri
              ? <a href={device.verificationUri} target="_blank" rel="noopener noreferrer">{device.verificationUri.replace(/^https:\/\//, '')}</a>
              : 'the page that opened'}:</p>
            <p class="mcp-code-row"><code class="mcp-code">{device.userCode}</code>
              <button type="button" class="bt" onClick={() => void copyCode()}>{copied ? 'Copied' : 'Copy code'}</button>
              <button type="button" class="bt" onClick={() => void cancelDevice()}>Cancel</button></p>
            <p class="d">Waiting for you to approve it.{device.expiresAt && Number.isFinite(Date.parse(device.expiresAt)) && ` The code works until ${withDay(device.expiresAt)}.`}</p>
            {device.installUrl && <p class="d">Choose which private repositories the app can access. <a href={device.installUrl} target="_blank" rel="noopener noreferrer">Choose repos</a></p>}
          </div>}</div>
        <span class="btnrow">
          {s.transport === 'http' && (s.auth === 'oauth' || (s.auth !== 'static' && !s.headerKeys?.length)) &&
            <button type="button" disabled={device !== null} class={`bt${s.auth === 'oauth' && !s.signedIn ? ' pri' : ''}`} title={s.auth === 'oauth' ? 'Sign in in your browser' : 'Check whether this server offers a browser sign-in'}
              onClick={() => void signIn(s)}>{s.auth === 'oauth' ? (s.signedIn ? 'Sign in again' : 'Sign in') : 'Check sign-in'}</button>}
          <button type="button" class="bt" onClick={() => { setEditing(s.id); setText(mcpDraft(s)); }}>Edit</button>
          <button type="button" class="bt" disabled={device?.serverId === s.id} onClick={() => void remove(s)}>Remove</button></span></div>)}
      <div class="mcp-paste">
        <h2>{editing ? `Edit ${servers.find(s => s.id === editing)?.name ?? 'server'}` : 'Add servers'}</h2>
        <p class="d">{editing
          ? 'Secrets you leave out keep their value. Give a value to replace one, or null to remove it. Changing the command, its arguments or the URL needs every secret again, and switches this server off in every project until you switch it on again.'
          : 'Paste the standard mcpServers JSON from the server\'s docs: a command, or a web address. Put secrets only in env or headers, never in args or the URL. Web servers that need a browser sign-in get a Sign in button here.'}</p>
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
      try { await engine.setProjectMcp(projectId, next); setNote('Saved. Agents pick this up when they next start.'); }
      catch (e) { latest.current = before; setOn(before); setNote(e instanceof Error ? e.message : 'Could not save'); }
    });
  };
  if (servers === null) return null;
  return <div class="project-mcp">
    <div class="mcp-head"><b>MCP servers</b>{servers.length > 0 && <><span>Lead</span><span>Workers</span></>}</div>
    {servers.length === 0 && <p class="muted pop-note">None yet. Add them in Settings › MCP servers.</p>}
    {servers.map(s => <div class="mcp-switches"><span title={target(s)}>{s.name}</span>
      {(['lead', 'worker'] as const).map(role => { const value = Boolean(on[s.id]?.[role]);
        return <button type="button" role="switch" aria-checked={value} aria-label={`${s.name} for ${role === 'lead' ? 'the lead' : 'workers'}`} class={`sw${value ? '' : ' off'}`} onClick={() => flip(s.id, role, !value)} />; })}
    </div>)}
    {note && <p class="muted pop-note">{note}</p>}
  </div>;
}
