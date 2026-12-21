import { useEffect, useState } from 'preact/hooks';
import type { State } from '../store';
import type { CostProfile, Effort, ProfileName, Engine, LocalSkill, SkillFile, Project, Provider, ProviderStatus, Settings, SettingsPatch, SkillRow, SkillSource, SkillsView, Chatter } from '../contract';
import { time } from './format';
import { Markdown } from './Markdown';
import { Select } from './Select';
import { NumberField } from './NumberField';
import { FolderBrowser } from './FolderBrowser';
import { SourceAdd } from './SourceAdd';
import { usageWindowTiming, withDay, windowName } from './when';
import type { UpdateState } from './useUpdate';
import { SETTINGS_TABS, TAB_KEY, initialSettingsTab, type SettingsTab } from './settings-tabs';
import { sourceScope } from './sources';
import { McpSection, ProjectMcp } from './Mcp';
import { ProjectWorkspace } from './ProjectWorkspace';
import { ProjectFolders } from './ProjectFolders';

// Claude Code's own model aliases; used only when the CLI reports no model list.
const CLAUDE_ALIASES = [{ id: 'opus', label: 'Opus (latest)' }, { id: 'sonnet', label: 'Sonnet (latest)' }, { id: 'haiku', label: 'Haiku (latest)' }];
const name = (p: Provider) => p === 'codex' ? 'Codex' : 'Claude';

function modelsFor(provider: ProviderStatus | undefined, p: Provider) {
  const listed = provider?.models?.length ? provider.models.map(m => ({ id: m.id, label: m.label + (m.isDefault ? ' (default)' : '') })) : p === 'claude' ? CLAUDE_ALIASES : [];
  return [{ id: '', label: 'CLI default' }, ...listed];
}

export const PROFILES: { key: ProfileName; title: string; help: string }[] = [
  { key: 'budget', title: 'Budget', help: 'Cheaper models only, at most medium effort.' },
  { key: 'balanced', title: 'Balanced', help: 'The usual models, up to high effort.' },
  { key: 'all_in', title: 'All-in', help: 'Any model, including the most capable, up to extra-high effort.' },
];
const EFFORTS: Effort[] = ['low', 'medium', 'high', 'xhigh'];
const effortLabel = (e: Effort) => e === 'xhigh' ? 'Extra high' : e[0].toUpperCase() + e.slice(1);
/** Concrete models the providers offer, as `provider:model` with a readable label. */
function allModels(providers: ProviderStatus[]) {
  return (['codex', 'claude'] as Provider[]).flatMap(p => modelsFor(providers.find(x => x.provider === p), p)
    .filter(m => m.id).map(m => ({ key: `${p}:${m.id}`, label: `${name(p)} ${m.label}` })));
}
const modelLabel = (key: string, providers: ProviderStatus[]) => allModels(providers).find(m => m.key === key)?.label ?? key.replace(':', ' ');

export function ProfileSection({ st, save }: { st: Settings; save: (patch: SettingsPatch, what: string) => Promise<void> | void }) {
  if (!st.profiles) return null;
  const profiles = st.profiles;
  const active = st.profile ?? 'balanced';
  const models = allModels(st.providers);
  for (const k of PROFILES.flatMap(x => profiles[x.key].models)) if (!models.some(m => m.key === k)) models.push({ key: k, label: modelLabel(k, st.providers) });
  const patch = (k: ProfileName, change: Partial<Omit<CostProfile, 'cheapModel' | 'leadModel'>> & { cheapModel?: string | null; leadModel?: string | null }, what: string) => save({ profiles: { [k]: change } }, what);
  const toggle = (k: ProfileName, model: string) => {
    const has = profiles[k].models.includes(model);
    const next = has ? profiles[k].models.filter(x => x !== model) : [...profiles[k].models, model];
    if (next.length === 0) return;
    void patch(k, { models: next, ...(has && profiles[k].cheapModel === model ? { cheapModel: null } : {}) }, `${PROFILES.find(x => x.key === k)!.title} models`);
  };
  return <section class="sectionbox"><h2>Cost profile</h2>
    <p>The only model setting. Intake and the lead run on the profile's lead model. The lead picks a model and effort for every part from the allowed models, up to the most effort. Small edits and skill learning use the small-edit model at low effort.</p>
    <div class="seg" role="radiogroup" aria-label="Cost profile">{PROFILES.map(x =>
      <button type="button" role="radio" aria-checked={active === x.key} class={active === x.key ? 'on' : ''} onClick={() => active !== x.key && void save({ profile: x.key }, 'Cost profile')}>{x.title}</button>)}</div>
    <p class="muted seg-help">{PROFILES.find(x => x.key === active)!.help} A project can choose its own in its Settings.</p>
    <div class="profile-table-wrap"><table class="tbl profile-table">
      <thead><tr><th>Allowed models</th>{PROFILES.map(x => <th class={x.key === active ? 'on' : ''}>{x.title}</th>)}</tr></thead>
      <tbody>
        {models.map(m => <tr><td>{m.label}</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <input type="checkbox" aria-label={`${m.label} in ${x.title}`} checked={profiles[x.key].models.includes(m.key)} onChange={() => toggle(x.key, m.key)} /></td>)}</tr>)}
        <tr class="sep"><td>Most effort for parts</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} most effort`} value={profiles[x.key].maxEffort} options={EFFORTS.map(e => ({ value: e, label: effortLabel(e) }))}
            onChange={v => void patch(x.key, { maxEffort: v as Effort }, `${x.title} effort`)} /></td>)}</tr>
        <tr><td>Lead model</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} lead model`} value={profiles[x.key].leadModelAuto ? '' : profiles[x.key].leadModel ?? ''}
            options={[{ value: '', label: profiles[x.key].leadModel ? (profiles[x.key].leadModelAuto ? `Automatic (${modelLabel(profiles[x.key].leadModel!, st.providers)})` : 'Automatic') : 'No eligible model' },
              ...[...new Set([...profiles[x.key].models, ...(profiles[x.key].leadModel ? [profiles[x.key].leadModel!] : [])])].map(k => ({ value: k, label: modelLabel(k, st.providers) + (profiles[x.key].models.includes(k) ? '' : ' (not allowed)') }))]}
            onChange={v => void patch(x.key, { leadModel: v || null }, `${x.title} lead model`)} /></td>)}</tr>
        <tr><td>Lead planning and reviews</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} lead effort`} value={profiles[x.key].leadEffort} options={EFFORTS.map(e => ({ value: e, label: effortLabel(e) }))}
            onChange={v => void patch(x.key, { leadEffort: v as Effort }, `${x.title} lead effort`)} /></td>)}</tr>
        <tr><td>Small edits</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} small-edit model`} value={profiles[x.key].cheapModelAuto ? '' : profiles[x.key].cheapModel ?? ''}
            options={[{ value: '', label: profiles[x.key].cheapModelAuto && profiles[x.key].cheapModel ? `Automatic (${modelLabel(profiles[x.key].cheapModel!, st.providers)})` : 'Automatic' }, ...profiles[x.key].models.map(k => ({ value: k, label: modelLabel(k, st.providers) }))]}
            onChange={v => void patch(x.key, { cheapModel: v || null }, `${x.title} small edits`)} /></td>)}</tr>
      </tbody></table></div>
  </section>;
}

/** The project's own settings: its cost profile and which MCP servers its lead and workers get. */
export function ProjectSettings({ s, engine, project, onClose }: { s: State; engine: Engine; project: Project; onClose: () => void }) {
  const [state, setState] = useState('');
  return <div>
    <div class="pop-head"><b>Project settings</b><span class="muted">{project.name}</span><button type="button" class="x" aria-label="Close" onClick={onClose}>✕</button></div>
    <div class="model-rows">
      <label class="model-row"><span>Cost profile</span><span class="role-pick">
        <Select class="sel-model" label="Cost profile" value={project.profile ?? ''}
          options={[{ value: '', label: `Default (${PROFILES.find(x => x.key === (s.settings.profile ?? 'balanced'))!.title})` }, ...PROFILES.map(x => ({ value: x.key, label: x.title }))]}
          onChange={async raw => {
            const v = raw as ProfileName | '';
            try { await engine.setProjectProfile(project.id, v || null); setState('Saved. The next plan uses this profile.'); }
            catch (error) { setState(error instanceof Error ? error.message : 'Could not save'); }
          }} /></span></label></div>
    <p class="muted pop-note">{state || 'The profile sets the lead\'s model and the models and effort the lead may pick for each part.'}</p>
    <ProjectMcp key={project.id} engine={engine} project={project} />
    <ProjectFolders key={`folders-${project.id}`} engine={engine} project={project} />
    <ProjectWorkspace key={`ws-${project.id}`} engine={engine} project={project} />
  </div>;
}

function Switch({ on, set, label: text }: { on: boolean; set: (v: boolean) => void; label: string }) {
  return <button type="button" role="switch" aria-checked={on} aria-label={text} class={`sw${on ? '' : ' off'}`} onClick={() => set(!on)} />;
}

export function SettingsView({ s, engine, onSkills, update }: { s: State; engine: Engine; onSkills: () => void; update: UpdateState }) {
  const st = s.settings;
  const [saved, setSaved] = useState('');
  const [problem, setProblem] = useState('');
  const [browsing, setBrowsing] = useState(false);
  const [tab, setTab] = useState<SettingsTab>(() => initialSettingsTab(location.hash, safeStorage()?.getItem(TAB_KEY) ?? null));
  const choose = (next: SettingsTab) => { setTab(next); safeStorage()?.setItem(TAB_KEY, next); };
  useEffect(() => {
    const openMcp = () => {
      if (location.hash !== '#settings') return;
      setTab('mcp');
      history.replaceState(null, '', '?c=settings');
    };
    openMcp();
    window.addEventListener('hashchange', openMcp);
    return () => window.removeEventListener('hashchange', openMcp);
  }, []);
  const save = async (patch: SettingsPatch, what: string) => {
    setProblem('');
    try {
      await engine.updateSettings(patch);
      setSaved(what);
      setTimeout(() => setSaved(''), 2500);
      return true;
    } catch (error) {
      setProblem(error instanceof Error ? error.message : 'Could not save');
      return false;
    }
  };
  const usage = (p: Provider) => {
    const u = s.usage.find(x => x.provider === p);
    const status = st.providers.find(x => x.provider === p);
    if (!u || u.windows.length === 0) {
      if (u?.fresh && u.atReserve) return { text: 'Account usage is blocked', pill: 'men', state: 'Blocked' };
      if (status?.installed === false) return { text: 'CLI not installed', pill: '', state: 'No meter' };
      if (status?.signInState === 'signed_out') return { text: 'Sign in to the CLI to use this provider', pill: '', state: 'No meter' };
      return { text: status?.installed ? 'CLI installed. No usage reading yet.' : 'No usage reading yet.', pill: '', state: 'No meter' };
    }
    const rows = u.windows.map(w => {
      const current = 'fresh' in w && typeof w.fresh === 'boolean' ? w.fresh : u.fresh;
      const seen = 'observedAt' in w && typeof w.observedAt === 'string' ? w.observedAt : u.observedAt;
      const label = windowName(w.name);
      return { current, text: `${label[0].toUpperCase()}${label.slice(1)}: ${Math.max(0, Math.min(100, 100 - w.usedPct))} % left${usageWindowTiming(current, w.resetsAt, seen)}.` };
    });
    const text = rows.map(w => w.text).join(' ');
    if (rows.some(w => !w.current)) return u.atReserve && rows.some(w => w.current) ? { text, pill: 'men', state: 'At reserve' } : { text, pill: '', state: 'Last seen' };
    return { text, pill: u.atReserve ? 'men' : 'ok', state: u.atReserve ? 'At reserve' : 'OK' };
  };
  const provider = (p: ProviderStatus) => {
    const signed = p.signInState ?? (p.signedIn ? 'signed_in' : 'signed_out');
    return <div class="setting"><div><b>{name(p.provider)} CLI</b>
      <p>{[p.installed ? `Installed, version ${p.version}.` : 'Not installed.', p.sandboxState && `Sandbox probe ${p.sandboxState}.`, p.note && `${p.note[0].toUpperCase()}${p.note.slice(1)}${/[.!?]$/.test(p.note) ? '' : '.'}`].filter(Boolean).join(' ')}</p></div>
      <span class={`pill ${!p.installed || signed === 'signed_out' ? 'bad' : signed === 'signed_in' ? 'ok' : ''}`}>{!p.installed ? 'Missing' : signed === 'signed_in' ? 'Signed in' : signed === 'signed_out' ? 'Signed out' : 'Unknown'}</span></div>;
  };
  const providerAlert = st.providers.some(p => !p.installed || (p.signInState ?? (p.signedIn ? 'signed_in' : 'signed_out')) === 'signed_out')
    || s.usage.some(u => u.atReserve);
  const alerts: Partial<Record<SettingsTab, boolean>> = { providers: providerAlert, app: st.storage.atFreeFloor, about: update.status?.state === 'available' };
  const u = update.status;
  const checked = u?.checkedAt ? ` Checked ${withDay(u.checkedAt)}.` : '';
  const [headline, detail] = !u || u.state === 'unchecked' ? ['Not checked yet', 'The first check runs a minute after the app starts.']
    : u.state === 'off' ? ['Update checks are off', 'Check now still asks GitHub once.']
    : u.state === 'checking' ? ['Checking…', 'Asking GitHub for the latest release.']
    : u.state === 'current' ? ['You’re up to date', `${u.current} is the latest release.${checked}`]
    : u.state === 'available' ? [`${u.latest} is available`, `You have ${u.current}.${u.publishedAt ? ` Released ${withDay(u.publishedAt)}.` : ''} Download it from the release page and replace the app.`]
    : u.state === 'development' ? ['Built from source', `${u.latest ? `The latest release is ${u.latest}.` : 'Release builds are offered updates.'}${checked}`]
    : ['Couldn’t check', `${u.problem ?? 'Something went wrong.'}${checked}`];
  const panels: Record<SettingsTab, preact.JSX.Element> = {
    general: <>
      <section class="sectionbox"><h2>Work</h2>
        <div class="setting"><div><h2>Worker limit</h2><p>Simultaneous workers across all projects.</p></div>
          <NumberField label="Worker limit" value={st.workerLimit} min={1} max={64} unit={n => n === 1 ? 'worker' : 'workers'}
            onChange={n => save({ workerLimit: n }, 'Worker limit')} /></div>
        <div class="setting"><div><h2>Agent chatter</h2><p>How much the lead and workers talk in project chats. Technical steps fold into one line per part.</p></div>
          <Select class="wide-select" label="Agent chatter" value={st.chatter ?? 'chatty'}
            options={[{ value: 'chatty', label: 'Chatty' }, { value: 'handoffs', label: 'Hand-offs only' }, { value: 'templated', label: 'Minimal (fixed wording)' }]}
            onChange={v => void save({ chatter: v as Chatter }, 'Agent chatter')} /></div>
        <div class="setting"><div><h2>Desktop notifications</h2><p>Questions, mentions and deliveries.</p></div>
          <Select class="wide-select" label="Desktop notifications" value={st.notifications}
            options={[{ value: 'mentions_deliveries', label: 'Mentions and deliveries' }, { value: 'off', label: 'Off' }]}
            onChange={v => void save({ notifications: v as Settings['notifications'] }, 'Notifications')} /></div>
      </section>
      <section class="sectionbox"><h2>New projects</h2>
        {browsing && <FolderBrowser engine={engine} start={st.projectsDir} onClose={() => setBrowsing(false)}
          onPick={path => { setBrowsing(false); if (path !== st.projectsDir) void save({ projectsDir: path }, 'Projects folder'); }} />}
        <div class="setting stack"><div><h2>Default projects folder</h2><p>Offered when the Shop asks where a new project goes. You can always pick another folder.</p></div>
          <form class="btnrow" key={st.projectsDir} onSubmit={e => {
            e.preventDefault();
            const value = new FormData(e.currentTarget).get('projectsDir')?.toString().trim();
            if (value && value !== st.projectsDir) void save({ projectsDir: value }, 'Projects folder');
          }}>
            <input name="projectsDir" class="field" defaultValue={st.projectsDir ?? '~/Agent Chat Projects'} aria-label="Default projects folder" required />
            <button type="button" class="bt" onClick={() => setBrowsing(true)}>Browse…</button>
            <button type="submit" class="bt" aria-label="Save default projects folder">Save</button>
          </form></div>
      </section>
    </>,
    models: <ProfileSection st={st} save={(patch, what) => void save(patch, what)} />,
    providers: <>
      <section class="sectionbox"><h2>Provider CLIs</h2>{st.providers.map(provider)}
        {st.providers.length === 0 && <p class="muted">No provider status yet.</p>}</section>
      <section class="sectionbox"><h2>Usage limits</h2><p>What happens when a provider runs out.</p>
        <div class="setting"><div><h2>Switch workers on limit</h2><p>When one provider is limited, new worker attempts use the other one. The lead always waits for its own reset.</p></div>
          <Switch on={st.switchWorkersOnLimit} label="Switch workers on limit" set={v => void save({ switchWorkersOnLimit: v }, 'Switch on limit')} /></div>
        <p class="muted" style="margin-top:10px">If a current usage window is at or below its reserve, the app does not start new workers or consultations on that provider. Running turns continue.</p>
        {(['codex', 'claude'] as Provider[]).map(p => { const u = usage(p); return <div class="setting"><div><h2>{name(p)}{u.pill && <span class={`pill ${u.pill}`} style="margin-left:8px">{u.state}</span>}</h2><p>{u.text}</p></div>
          <Select class="narrow-select" label={`${name(p)} reserve`} value={String(st.reservePct[p])}
            options={[0, 5, 10, 20, 30].map(n => ({ value: String(n), label: n ? `${n} % reserve` : 'No reserve' }))}
            onChange={v => void save({ reservePct: { [p]: Number(v) } }, `${name(p)} reserve`)} /></div>; })}
      </section>
    </>,
    mcp: <McpSection engine={engine} />,
    app: <>
      <section class="sectionbox"><h2>App</h2>
        {st.port !== undefined && <div class="setting stack"><div><h2>Address</h2>
          <p>{st.activePort ? `This run uses http://127.0.0.1:${st.activePort}.` : 'The current address is unavailable.'}
            {st.startPort && st.activePort && st.startPort !== st.activePort ? ` Port ${st.startPort} was unavailable at startup.` : ''}
            {st.startPort && st.port !== st.startPort ? ` Port ${st.port} applies after restart.` : ''}</p></div>
          <form class="btnrow" key={st.port} onSubmit={e => {
            e.preventDefault();
            const value = Number(new FormData(e.currentTarget).get('port'));
            if (Number.isInteger(value) && value >= 1024 && value <= 65535 && value !== st.port) void save({ port: value }, 'Port (applies after restart)');
          }}>
            <input name="port" class="field" type="number" min={1024} max={65535} defaultValue={String(st.port)} aria-label="Port" required />
            <button type="submit" class="bt" aria-label="Save port">Save</button>
          </form></div>}
        <div class="setting"><div><h2>Start on login</h2><p>Unattended work survives a reboot. macOS may ask once to approve.</p></div>
          <Switch on={st.startOnLogin} label="Start on login" set={v => void save({ startOnLogin: v }, 'Start on login')} /></div>
        <div class="setting"><div><h2>Keep the Mac awake while working</h2><p>Idle sleep is held off only while work is running or queued. Closing the lid still sleeps.</p></div>
          <Switch on={st.keepAwake} label="Keep the Mac awake" set={v => void save({ keepAwake: v }, 'Keep awake')} /></div>
      </section>
      <section class="sectionbox"><h2>Storage</h2>
        <div class="setting"><div><h2>App data</h2><p>Project context, uploads, skills, database</p></div><span class="pill">{st.storage.appDataGB.toFixed(1)} GB</span></div>
        <div class="setting"><div><h2>Download cache</h2><p>{st.storage.cacheGB.toFixed(1)} GB used. Above the cap, the least recently used downloads are removed.</p></div>
          <Select class="narrow-select" label="Download cache cap" value={String(st.cacheCapGB)}
            options={[5, 10, 20, 50].map(n => ({ value: String(n), label: `${n} GB cap` }))}
            onChange={v => void save({ cacheCapGB: Number(v) }, 'Cache cap')} /></div>
        <div class="setting"><div><h2>Free space floor <span class={`pill ${st.storage.atFreeFloor ? 'bad' : 'ok'}`} style="margin-left:8px">{st.storage.atFreeFloor ? 'Low' : 'OK'}</span></h2>
          <p>No new work starts below {st.storage.freeFloorGB ? `${st.storage.freeFloorGB.toFixed(0)} GB` : 'the floor'} free. {st.storage.freeGB.toFixed(0)} GB free now.</p></div>
          <Select class="narrow-select" label="Free space floor" value={st.freeFloorGB ? String(st.freeFloorGB) : ''}
            options={[{ value: '', label: 'Automatic' }, ...[10, 20, 50].map(n => ({ value: String(n), label: `${n} GB` }))]}
            onChange={v => void save({ freeFloorGB: v ? Number(v) : null }, 'Free space floor')} /></div>
      </section>
    </>,
    about: <><section class="sectionbox"><h2>Agent Chat</h2>
      <div class="setting"><div><h2>Version</h2><p>{st.appVersion?.startsWith('v') ? 'Release build' : 'Built from source'}</p></div>
        <span class="pill about-version">{st.appVersion ?? 'Unknown'}</span></div>
      {st.appCommit && <div class="setting"><div><h2>Commit</h2><p>The source this build came from.</p></div><code class="about-commit">{st.appCommit}</code></div>}
      {st.providers.filter(p => p.installed).map(p => <div class="setting"><div><h2>{name(p.provider)} CLI</h2><p>Used for {name(p.provider)} agents.</p></div><code class="about-commit">{p.version}</code></div>)}
    </section>
    <section class="sectionbox"><h2>Updates</h2>
      <div class="setting"><div><h2>{headline}</h2><p>{detail}</p></div>
        <div class="about-update">
          {u?.state === 'available' && u.url && <a class="bt pri" href={u.url} target="_blank" rel="noreferrer">Download {u.latest}</a>}
          <button type="button" class="bt" disabled={u?.state === 'checking'} onClick={() => void update.check()}>{u?.state === 'checking' ? 'Checking…' : 'Check now'}</button>
        </div></div>
      {u?.state === 'available' && u.notes && <div class="about-notes"><Markdown text={u.notes} /></div>}
      <div class="setting"><div><h2>Check for updates</h2><p>Looks for a newer release on GitHub twice a day. The app only tells you. It never downloads or installs anything by itself.</p></div>
        <Switch on={st.checkUpdates ?? true} label="Check for updates" set={v => { void save({ checkUpdates: v }, 'Update checks'); if (v) void update.check(); }} /></div>
    </section></>,
  };
  const current = SETTINGS_TABS.find(t => t.id === tab) ?? SETTINGS_TABS[0];
  const onKey = (e: KeyboardEvent) => {
    const i = SETTINGS_TABS.findIndex(t => t.id === tab);
    const next = e.key === 'ArrowDown' ? i + 1 : e.key === 'ArrowUp' ? i - 1 : e.key === 'Home' ? 0 : e.key === 'End' ? SETTINGS_TABS.length - 1 : -2;
    if (next === -2) return;
    e.preventDefault();
    const target = SETTINGS_TABS[(next + SETTINGS_TABS.length) % SETTINGS_TABS.length];
    choose(target.id);
    (e.currentTarget as HTMLElement).querySelector<HTMLElement>(`#set-tab-${target.id}`)?.focus();
  };
  return <main class="main">
    <div class="head"><span class="t">Settings</span><span class="sub">{current.label}</span></div>
    <div class="pane">
      <h1>Settings{saved && <span class="saved">✓ {saved} saved</span>}</h1>
      <p>Defaults for this Mac. Everything here can be changed at any time.</p>
      {problem && <p class="send-error" role="alert">{problem}</p>}
      <div class="set-layout">
        <nav class="set-nav" aria-label="Settings sections">
          <div role="tablist" aria-orientation="vertical" onKeyDown={onKey}>
            {SETTINGS_TABS.map(t => <button type="button" role="tab" id={`set-tab-${t.id}`} aria-selected={t.id === tab} aria-controls="set-panel"
              tabIndex={t.id === tab ? 0 : -1} class={t.id === tab ? 'on' : ''} onClick={() => choose(t.id)}>
              <span>{t.label}</span>{alerts[t.id] && <i class="set-dot" title="Needs attention" aria-label="needs attention" />}</button>)}
          </div>
          <div class="set-sep" />
          <button type="button" class="set-link" onClick={onSkills}>Skills</button>
        </nav>
        <div class="set-body" role="tabpanel" id="set-panel" aria-labelledby={`set-tab-${current.id}`}>
          {current.hint && <p class="set-hint">{current.hint}</p>}
          {panels[current.id]}
        </div>
      </div>
    </div>
  </main>;
}

function safeStorage(): Storage | null {
  try { return typeof localStorage === 'undefined' ? null : localStorage; } catch { return null; }
}

// Deep link ?c=skills&skill=<name>: read once at load, before the app rewrites the URL.
const linkedSkill = new URLSearchParams(location.search).get('skill');

export interface SkillGroup { key: string; title: string; source?: SkillSource; rows: SkillRow[] }

/** Library rows grouped by where each skill came from. Git sources keep their group even while empty
 *  (pending or failed) when nothing is filtered, so their state and Refresh stay reachable. */
export function skillGroups(view: SkillsView, rows: SkillRow[], showEmpty: boolean): SkillGroup[] {
  const byKey = new Map<string, SkillGroup>();
  const sources = new Map(view.sources.map(s => [s.id, s]));
  if (showEmpty) for (const s of view.sources) byKey.set(`source:${s.id}`, { key: `source:${s.id}`, title: s.label || s.url, source: s, rows: [] });
  for (const k of rows) {
    const source = k.sourceId ? sources.get(k.sourceId) : undefined;
    const key = k.sourceId ? `source:${k.sourceId}` : `label:${k.sourceLabel}`;
    const g = byKey.get(key) ?? { key, title: source ? source.label || source.url : k.sourceLabel || 'Other', source, rows: [] };
    g.rows.push(k); byKey.set(key, g);
  }
  return [...byKey.values()].sort((a, b) => a.title.localeCompare(b.title));
}

export function SkillsView({ engine, onBack }: { engine: Engine; onBack: () => void }) {
  const [view, setView] = useState<SkillsView | null>(null);
  const [tab, setTab] = useState<'all' | SkillRow['state']>('all');
  const [filter, setFilter] = useState('');
  const [picked, setPicked] = useState<string[]>([]);
  const [problem, setProblem] = useState('');
  const [over, setOver] = useState(false);
  const [local, setLocal] = useState<LocalSkill[] | null>(null);
  const [scanning, setScanning] = useState(false);
  const [refreshNote, setRefreshNote] = useState<Record<string, string>>({});
  const [reading, setReading] = useState<string | null>(null);
  const [files, setFiles] = useState<SkillFile[] | string | null>(null);
  const [file, setFile] = useState('SKILL.md');
  const [shut, setShut] = useState<string[]>([]);
  const [why, setWhy] = useState<string | null>(null);
  const read = async (id: string) => {
    if (reading === id) { setReading(null); return; }
    setReading(id); setFiles(null); setFile('SKILL.md');
    try { setFiles(await engine.skillFiles(id)); }
    catch (e) { setFiles(e instanceof Error ? e.message : 'Could not load the skill'); }
  };
  const scan = async () => {
    setScanning(true); setProblem('');
    try { setLocal(await engine.scanLocalSkills()); setPicked([]); }
    catch (e) { setProblem(e instanceof Error ? e.message : 'Could not scan this Mac'); }
    finally { setScanning(false); }
  };
  const refresh = async (id: string) => {
    setRefreshNote(n => ({ ...n, [id]: 'Refreshing…' }));
    try {
      const r = await engine.refreshSkillSource(id);
      const text = r.note ?? (r.refreshed === false && r.nextRefreshAt ? `Refreshed at most once a day. Next refresh after ${time(r.nextRefreshAt)}.`
        : r.source?.refreshedAt ? `Refreshed ${time(r.source.refreshedAt)}` : r.nextRefreshAt ? `Next refresh after ${time(r.nextRefreshAt)}` : 'Refreshed');
      setRefreshNote(n => ({ ...n, [id]: text }));
      await load();
    } catch (e) { setRefreshNote(n => ({ ...n, [id]: e instanceof Error ? e.message : 'Refresh failed' })); }
  };
  const load = () => engine.skills().then(setView).catch(e => setProblem(e instanceof Error ? e.message : 'Could not load skills'));
  useEffect(() => { void load(); }, []);
  // A new or refreshed source imports in the background: reload until it settles.
  useEffect(() => {
    if (!view?.sources.some(x => x.state === 'pending')) return;
    const timer = setTimeout(() => void load(), 2000);
    return () => clearTimeout(timer);
  }, [view]);
  useEffect(() => { const k = linkedSkill && view?.skills.find(x => x.name === linkedSkill); if (k && reading === null) void read(k.id); }, [view]);
  const act = async (run: () => Promise<void>) => { setProblem(''); try { await run(); await load(); } catch (e) { setProblem(e instanceof Error ? e.message : 'That failed'); } };
  if (!view) return <main class="main"><div class="head"><span class="t">Settings</span><span class="sub">Skills</span></div><div class="pane"><p>{problem || 'Loading skills…'}</p></div></main>;
  const count = (st: SkillRow['state']) => view.skills.filter(x => x.state === st).length;
  const rows = [...view.skills].sort((a, b) => a.name.localeCompare(b.name)).filter(x => (tab === 'all' || x.state === tab) && (!filter || x.name.toLowerCase().includes(filter.toLowerCase())));
  const groups = skillGroups(view, rows, tab === 'all' && !filter);
  const row = (k: SkillRow) => <><tr class={reading === k.id ? 'reading' : ''}><td><button type="button" class="link-btn skill-name" aria-expanded={reading === k.id} onClick={() => void read(k.id)}>{reading === k.id ? '▾' : '▸'} <b>{k.name}</b></button>
        {k.sourceId && k.state === 'active' && <span class="adopted-note" title="Imported from this source and adopted into the library">adopted</span>}
        {k.keptFromOlderCommit && <span class="kept-note" title="The source's newest commit broke this skill, so its last good version stays.">kept from {k.sourceCommit?.slice(0, 7) ?? 'an older commit'}</span>}</td>
      <td><span class={`pill ${k.state === 'active' ? 'ok' : k.state === 'provisional' ? 'men' : ''}`} style="margin:0">{k.state}</span></td>
      <td>{k.uses}</td><td>{k.firstTryPassRate === undefined ? '—' : `${Math.round(k.firstTryPassRate * 100)} %`}</td>
      <td class="d">{k.observedFiles.length ? k.observedFiles.join(' + ') : '—'}</td>
      <td style="white-space:nowrap">
        {k.state === 'archived'
          ? <button type="button" class="bt" onClick={() => void act(() => engine.setSkillState(k.id, 'active'))}>Restore</button>
          : <button type="button" class="bt" onClick={() => void act(() => engine.setSkillState(k.id, 'archived'))}>Archive</button>}
        {' '}<a class="bt" href={engine.skillExportUrl(k.id)}>Export</a></td></tr>
    {reading === k.id && <tr class="skill-reader-row"><td colSpan={6}><SkillReader files={files} file={file} setFile={setFile} /></td></tr>}</>;
  return <main class="main">
    <div class="head"><span class="t">Settings</span><span class="sub">Skills</span><div class="tools"><button type="button" class="tb" onClick={onBack}>Back to Settings</button></div></div>
    <div class="pane">
      <h1>Skills</h1><p>What the Shop knows, where each skill came from, and how it does.</p>
      {problem && <p class="send-error" role="alert">{problem}</p>}
      <section class="sectionbox" style="max-width:1110px">
        <div class="hd"><h2 style="margin:0">Library</h2></div>
        <p style="margin-top:2px">{count('active')} active, {count('provisional')} provisional and {count('archived')} archived skills. Agents get one line per skill and open files only when needed.</p>
        <div class="tabs2">{(['all', 'active', 'provisional', 'archived'] as const).map(t => <button type="button" class={tab === t ? 'on' : ''} onClick={() => setTab(t)}>{t[0].toUpperCase() + t.slice(1)}</button>)}
          <input class="field" style="margin-left:auto;min-width:200px" placeholder="⌕ Filter skills" value={filter} onInput={e => setFilter((e.target as HTMLInputElement).value)} /></div>
        <table class="tbl"><thead><tr><th>Skill</th><th>State</th><th>Used</th><th>Passed first try</th><th>Read (observed, a hint)</th><th></th></tr></thead>
          {groups.map(g => { const open = !shut.includes(g.key); const src = g.source; return <tbody>
            <tr class="skill-group"><td colSpan={6}><div class="skill-group-hd">
              <button type="button" class="link-btn" aria-expanded={open} onClick={() => setShut(open ? [...shut, g.key] : shut.filter(x => x !== g.key))}>{open ? '▾' : '▸'} <b>{g.title}</b></button>
              {src && src.importedCount !== undefined
                ? (src.skipped?.length
                  ? <button type="button" class="link-btn skipped-count" aria-expanded={why === src.id} onClick={() => setWhy(why === src.id ? null : src.id)}>{src.importedCount} imported, {src.skipped.length} skipped</button>
                  : <span class="d">{src.importedCount} imported, 0 skipped</span>)
                : <span class="d">{g.rows.length} skill{g.rows.length === 1 ? '' : 's'}</span>}
              {src && src.importedCount !== undefined && <span class="d">{g.rows.length} adopted</span>}
              {src && <><span class={`pill ${src.state === 'ready' ? 'ok' : src.state === 'failed' ? 'bad' : 'men'}`} style="margin:0">{src.state === 'ready' ? 'pinned' : src.state}</span>
                <span class="d grow">{refreshNote[src.id] ?? [sourceScope(src), (src.fetchedCommit ?? src.commit)?.slice(0, 7), src.refreshedAt && `refreshed ${time(src.refreshedAt)}`, src.note].filter(Boolean).join(', ')}</span>

                <button type="button" class="bt" disabled={refreshNote[src.id] === 'Refreshing…'} onClick={() => void refresh(src.id)}>Refresh</button></>}
            </div></td></tr>
            {src && why === src.id && <tr class="skipped-row"><td colSpan={6}><ul class="skipped-list">{src.skipped!.map(x => <li><code>{x.folder}</code> {x.reason}</li>)}</ul></td></tr>}
            {open && g.rows.map(row)}
            {open && g.rows.length === 0 && <tr><td colSpan={6} class="d">No adopted skills from this source yet.</td></tr>}
          </tbody>; })}
          {groups.length === 0 && <tbody><tr><td colSpan={6} class="d">No skills here.</td></tr></tbody>}</table>
      </section>
      <div class="cols" style="margin-top:0">
        <div><section class="sectionbox"><div class="hd"><h2 style="margin:0">Skill sources</h2></div>
          <p>Git repositories the app clones, pins and indexes, refreshed at most once a day. Your skills follow the app to another machine through these sources.</p>
          <SourceAdd engine={engine} onAdded={load} />
          <p class="d" style="margin-top:8px">Each source appears as its own group in the library above, with its pinned version and Refresh.</p>
        </section></div>
        <div><section class="sectionbox"><div class="hd"><h2 style="margin:0">Import from this Mac</h2>
          <div class="btnrow">{local === null
            ? <button type="button" class="bt pri" disabled={scanning} onClick={() => void scan()}>{scanning ? 'Scanning…' : 'Scan this Mac'}</button>
            : <><button type="button" class="bt" disabled={scanning} onClick={() => void scan()}>Scan again</button>
                <button type="button" class="bt pri" disabled={!picked.length} onClick={() => void act(async () => { await engine.importSkills(picked); setPicked([]); setLocal(await engine.scanLocalSkills()); })}>Copy {picked.length || ''} skill{picked.length === 1 ? '' : 's'}</button></>}</div></div>
          <p>Looks only when you ask, and only at skill folders. It never reads sessions, settings or credentials. It copies once, and the originals stay.</p>
          {local !== null && <div class="imp" style="margin-top:8px">{local.map(l => <label class={l.imported ? 'done' : ''}>
            <input type="checkbox" disabled={l.imported} checked={l.imported || picked.includes(l.id)} onChange={e => setPicked((e.target as HTMLInputElement).checked ? [...picked, l.id] : picked.filter(x => x !== l.id))} />
            {l.name}<span class="muted">{l.sourceLabel}{l.imported ? ', imported' : ''}</span></label>)}
            {local.length === 0 && <p class="muted">No skill folders found on this Mac.</p>}</div>}
          <div class="upload-row">
            <label class={`drop${over ? ' over' : ''}`} onDragOver={e => { e.preventDefault(); setOver(true); }} onDragLeave={() => setOver(false)}
              onDrop={e => { e.preventDefault(); setOver(false); const f = e.dataTransfer?.files[0]; if (f) void act(() => engine.uploadSkill(f)); }}>
              Drop a skill .zip here, or click to choose
              <input type="file" accept=".zip" hidden onChange={e => { const f = (e.target as HTMLInputElement).files?.[0]; if (f) void act(() => engine.uploadSkill(f)); }} /></label>
            <label class="bt">Upload skill folder
              <input type="file" multiple hidden ref={input => input?.setAttribute('webkitdirectory', '')}
                onChange={e => { const files = Array.from((e.target as HTMLInputElement).files ?? []); if (files.length) void act(() => engine.uploadSkillFolder(files)); }} />
            </label>
          </div>
        </section></div>
      </div>
    </div>
  </main>;
}

function SkillReader({ files, file, setFile }: { files: SkillFile[] | string | null; file: string; setFile: (path: string) => void }) {
  if (files === null) return <p class="muted">Loading…</p>;
  if (typeof files === 'string') return <p class="send-error">{files}</p>;
  const current = files.find(f => f.path === file) ?? files[0];
  if (!current) return <p class="muted">This skill has no files.</p>;
  return <div class="skill-reader">
    {files.length > 1 && <div class="tabs2 reader-tabs">{files.map(f => <button type="button" class={f.path === current.path ? 'on' : ''} onClick={() => setFile(f.path)}>{f.path}</button>)}</div>}
    {current.binary ? <p class="muted">{current.path} is not text ({Math.round(current.size / 1000)} KB). Use Export to get it.</p>
      : /\.md$/i.test(current.path) ? <Markdown text={current.text ?? ''} /> : <pre class="md-code">{current.text}</pre>}
  </div>;
}
