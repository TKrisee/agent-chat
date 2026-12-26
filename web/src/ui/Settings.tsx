import { ProjectRemove } from './ProjectRemove';
import { useEffect, useState } from 'preact/hooks';
import type { CostProfile, Effort, ProfileName, Engine, LocalSkill, SkillFile, Project, Provider, ProviderStatus, Settings, SettingsPatch, SkillRow, Chatter, Snapshot } from '../contract';
import { bytes } from './format';
import { Markdown } from './Markdown';
import { Select } from './Select';
import { NumberField } from './NumberField';
import { FolderBrowser } from './FolderBrowser';
import { usageWindowNotes, withDay, windowName } from './when';
import type { UpdateState } from './useUpdate';
import { SETTINGS_TABS, TAB_KEY, initialSettingsTab, type SettingsTab } from './settings-tabs';
import { McpSection, ProjectMcp } from './Mcp';
import { ProjectWorkspace } from './ProjectWorkspace';
import { ProjectFolders } from './ProjectFolders';
import { Switch } from './Switch';
import { PROVIDERS, byProviderName, effortLabel, providerName } from './providers';

const PROFILES: { key: ProfileName; title: string; help: string }[] = [
  { key: 'budget', title: 'Budget', help: 'Cheaper models only, at most medium effort.' },
  { key: 'balanced', title: 'Balanced', help: 'The usual models, up to high effort.' },
  { key: 'all_in', title: 'All-in', help: 'Any model, including the most capable, up to extra-high effort.' },
];
const EFFORTS: Effort[] = ['low', 'medium', 'high', 'xhigh'];
/** Concrete models the providers offer, as `provider:model` with a readable label. */
function allModels(providers: ProviderStatus[]) {
  return PROVIDERS.flatMap(p => (providers.find(x => x.provider === p)?.models ?? [])
    .map(m => ({ key: `${p}:${m.id}`, label: `${providerName(p)} ${m.label}${m.isDefault ? ' (default)' : ''}` })));
}
const modelLabel = (key: string, providers: ProviderStatus[]) => allModels(providers).find(m => m.key === key)?.label ?? key.replace(':', ' ');

function ProfileSection({ st, save }: { st: Settings; save: (patch: SettingsPatch, what: string) => Promise<void> | void }) {
  const profiles = st.profiles;
  const active = st.profile;
  const models = allModels(st.providers);
  for (const k of PROFILES.flatMap(x => profiles[x.key].models)) if (!models.some(m => m.key === k)) models.push({ key: k, label: modelLabel(k, st.providers) });
  const patch = (k: ProfileName, change: Partial<CostProfile>, what: string) => save({ profiles: { [k]: change } }, what);
  const toggle = (k: ProfileName, model: string) => {
    const has = profiles[k].models.includes(model);
    const next = has ? profiles[k].models.filter(x => x !== model) : [...profiles[k].models, model];
    if (next.length === 0) return;
    void patch(k, { models: next, ...(has && profiles[k].cheapModel === model ? { cheapModel: '' } : {}) }, `${PROFILES.find(x => x.key === k)!.title} models`);
  };
  return <section class="sectionbox"><h2>Cost profile</h2>
    <p>Decides which models the agents use. The lead picks one for each part and looks at how much usage is left.</p>
    <div class="seg" role="radiogroup" aria-label="Cost profile">{PROFILES.map(x =>
      <button type="button" role="radio" aria-checked={active === x.key} class={active === x.key ? 'on' : ''} onClick={() => active !== x.key && void save({ profile: x.key }, 'Cost profile')}>{x.title}</button>)}</div>
    <p class="muted seg-help">{PROFILES.find(x => x.key === active)!.help} A project can choose its own in its Settings.</p>
    <div class="table-wrap"><table class="tbl profile-table">
      <thead><tr><th>Allowed models</th>{PROFILES.map(x => <th class={x.key === active ? 'on' : ''}>{x.title}</th>)}</tr></thead>
      <tbody>
        {models.map(m => <tr><td>{m.label}</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <input type="checkbox" aria-label={`${m.label} in ${x.title}`} checked={profiles[x.key].models.includes(m.key)} onChange={() => toggle(x.key, m.key)} /></td>)}</tr>)}
        <tr class="sep"><td>Most effort for parts</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} most effort`} value={profiles[x.key].maxEffort} options={EFFORTS.map(e => ({ value: e, label: effortLabel(e) }))}
            onChange={v => void patch(x.key, { maxEffort: v as Effort }, `${x.title} effort`)} /></td>)}</tr>
        <tr><td>Lead model</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} lead model`} value={profiles[x.key].leadModelAuto ? '' : profiles[x.key].leadModel ?? ''}
            options={[{ value: '', label: profiles[x.key].leadModel ? 'Automatic (capable only)' : 'No capable model' },
              ...[...new Set([...profiles[x.key].models, ...(profiles[x.key].leadModel ? [profiles[x.key].leadModel!] : [])])].map(k => ({ value: k, label: modelLabel(k, st.providers) + (profiles[x.key].models.includes(k) ? '' : ' (not allowed)') }))]}
            onChange={v => void patch(x.key, { leadModel: v }, `${x.title} lead model`)} /></td>)}</tr>
        <tr><td>Lead planning and reviews</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} lead effort`} value={profiles[x.key].leadEffort} options={EFFORTS.slice(0, EFFORTS.indexOf(profiles[x.key].maxEffort) + 1).map(e => ({ value: e, label: effortLabel(e) }))}
            onChange={v => void patch(x.key, { leadEffort: v as Effort }, `${x.title} lead effort`)} /></td>)}</tr>
        <tr><td>Small edits</td>{PROFILES.map(x => <td class={x.key === active ? 'on' : ''}>
          <Select label={`${x.title} small-edit model`} value={profiles[x.key].cheapModelAuto ? '' : profiles[x.key].cheapModel ?? ''}
            options={[{ value: '', label: 'Automatic' }, ...profiles[x.key].models.map(k => ({ value: k, label: modelLabel(k, st.providers) }))]}
            onChange={v => void patch(x.key, { cheapModel: v }, `${x.title} small edits`)} /></td>)}</tr>
      </tbody></table></div>
  </section>;
}

/** The project's own settings: its cost profile and which MCP servers its lead and workers get. */
export function ProjectSettings({ s, engine, project, onClose, onRemoved }: { s: Snapshot; engine: Engine; project: Project; onClose: () => void; onRemoved?: () => void }) {
  const [state, setState] = useState('');
  return <div>
    <div class="pop-head"><b>Project settings</b><span class="muted">{project.name}</span><button type="button" class="x" aria-label="Close" onClick={onClose}>✕</button></div>
    <div class="model-rows">
      <label class="model-row"><span>Cost profile</span><span class="role-pick">
        <Select class="sel-model" label="Cost profile" value={project.profile ?? ''}
          options={[{ value: '', label: `Default (${PROFILES.find(x => x.key === s.settings.profile)!.title})` }, ...PROFILES.map(x => ({ value: x.key, label: x.title }))]}
          onChange={async raw => {
            const v = raw as ProfileName | '';
            try { await engine.updateProject(project.id, { profile: v || null }); setState('Saved. The next plan uses this profile.'); }
            catch (error) { setState(error instanceof Error ? error.message : 'Could not save'); }
          }} /></span></label></div>
    <p class="muted pop-note">{state || 'Decides which models the agents use.'}</p>
    <ProjectMcp key={project.id} engine={engine} project={project} />
    <ProjectFolders key={`folders-${project.id}`} engine={engine} project={project} />
    <ProjectWorkspace key={`ws-${project.id}`} engine={engine} project={project} pushDefault={s.settings.allowPush} />
    <ProjectRemove key={`remove-${project.id}`} engine={engine} project={project} onRemoved={onRemoved ?? onClose} />
  </div>;
}

export function SettingsView({ s, engine, update }: { s: Snapshot; engine: Engine; update: UpdateState }) {
  const st = s.settings;
  const [saved, setSaved] = useState('');
  const [problem, setProblem] = useState('');
  const [browsing, setBrowsing] = useState(false);
  const [quit, setQuit] = useState(false);
  const [tab, setTab] = useState<SettingsTab>(() => initialSettingsTab(location.hash, safeStorage()?.getItem(TAB_KEY) ?? null));
  const choose = (next: SettingsTab) => { setTab(next); safeStorage()?.setItem(TAB_KEY, next); };
  useEffect(() => { if (location.hash === '#settings') history.replaceState(null, '', '?c=settings'); }, []);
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
    const text = u.windows.map(w => {
      const label = windowName(w.name);
      return `${label[0].toUpperCase()}${label.slice(1)}: ${[`${Math.max(0, 100 - w.usedPct)} % left`, ...usageWindowNotes(u.fresh, w.resetsAt, u.observedAt)].join('. ')}.`;
    }).join(' ');
    if (!u.fresh) return { text, pill: '', state: 'Last seen' };
    return { text, pill: u.atReserve ? 'men' : 'ok', state: u.atReserve ? 'At reserve' : 'OK' };
  };
  const provider = (p: ProviderStatus) => {
    const signed = p.signInState;
    return <div class="setting"><div><b>{providerName(p.provider)} CLI</b>
      <p>{[p.installed ? `Installed, version ${p.version}.` : 'Not installed.', p.note && `${p.note[0].toUpperCase()}${p.note.slice(1)}${/[.!?]$/.test(p.note) ? '' : '.'}`].filter(Boolean).join(' ')}</p></div>
      <span class={`pill ${!p.installed || signed === 'signed_out' ? 'bad' : signed === 'signed_in' ? 'ok' : ''}`}>{!p.installed ? 'Missing' : signed === 'signed_in' ? 'Signed in' : signed === 'signed_out' ? 'Signed out' : 'Unknown'}</span></div>;
  };
  const providerAlert = st.providers.some(p => !p.installed || p.signInState === 'signed_out')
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
        <div class="setting"><div><h2>Worker limit</h2><p>How many workers can work at once, in all projects together. Changes at the next start.</p></div>
          <NumberField label="Worker limit" value={st.workerLimit} min={1} max={64} unit={n => n === 1 ? 'worker' : 'workers'}
            onChange={n => save({ workerLimit: n }, 'Worker limit')} /></div>
        <div class="setting"><div><h2>Agent chatter</h2><p>How much the agents write on their own. They always answer you.</p></div>
          <Select class="wide-select" label="Agent chatter" value={st.chatter}
            options={[{ value: 'chatty', label: 'Tell me what they do' }, { value: 'brief', label: 'Only what matters' }]}
            onChange={v => void save({ chatter: v as Chatter }, 'Agent chatter')} /></div>
        <div class="setting"><div><h2>Desktop notifications</h2><p>Questions, mentions and deliveries.</p></div>
          <Select class="wide-select" label="Desktop notifications" value={st.notifications}
            options={[{ value: 'mentions_deliveries', label: 'Mentions and deliveries' }, { value: 'off', label: 'Off' }]}
            onChange={v => void save({ notifications: v as Settings['notifications'] }, 'Notifications')} /></div>
        <div class="setting"><div><h2>Upload finished work</h2><p>Each finished task goes online if the project is hosted, for example on GitHub. There the app also merges it into the main branch. Your own commits that the work was built on go with it. Each project can choose differently.</p></div>
          <Switch on={st.allowPush} label="Upload finished work" set={v => void save({ allowPush: v }, 'Upload finished work')} /></div>
      </section>
      <section class="sectionbox"><h2>New projects</h2>
        {browsing && <FolderBrowser engine={engine} start={st.projectsDir} onClose={() => setBrowsing(false)}
          onPick={path => { setBrowsing(false); if (path !== st.projectsDir) void save({ projectsDir: path }, 'Projects folder'); }} />}
        <div class="setting stack"><div><h2>Default projects folder</h2><p>New projects go here, unless you pick another folder when one starts.</p></div>
          <form class="btnrow" key={st.projectsDir} onSubmit={e => {
            e.preventDefault();
            const value = new FormData(e.currentTarget).get('projectsDir')?.toString().trim();
            if (value && value !== st.projectsDir) void save({ projectsDir: value }, 'Projects folder');
          }}>
            <input name="projectsDir" class="field" defaultValue={st.projectsDir} aria-label="Default projects folder" required />
            <button type="button" class="bt" onClick={() => setBrowsing(true)}>Browse…</button>
            <button type="submit" class="bt" aria-label="Save default projects folder">Save</button>
          </form></div>
      </section>
    </>,
    models: <ProfileSection st={st} save={(patch, what) => void save(patch, what)} />,
    providers: <>
      <section class="sectionbox"><h2>Provider CLIs</h2>{[...st.providers].sort((a, b) => byProviderName(a.provider, b.provider)).map(provider)}
        {st.providers.length === 0 && <p class="muted">No provider status yet.</p>}</section>
      <section class="sectionbox"><h2>Usage limits</h2><p>What happens when a provider runs out.</p>
        <div class="setting"><div><h2>Switch workers on limit</h2><p>New work goes to the other provider.</p></div>
          <Switch on={st.switchWorkersOnLimit} label="Switch workers on limit" set={v => void save({ switchWorkersOnLimit: v }, 'Switch on limit')} /></div>
        <p class="muted" style="margin-top:10px">When a provider has only its reserve left, no new workers start on it. Running ones finish.</p>
        {PROVIDERS.map(p => { const u = usage(p); return <div class="setting"><div><h2>{providerName(p)}{u.pill && <span class={`pill ${u.pill}`} style="margin-left:8px">{u.state}</span>}</h2><p>{u.text}</p></div>
          <Select class="narrow-select" label={`${providerName(p)} reserve`} value={String(st.reservePct[p])}
            options={[0, 5, 10, 20, 30].map(n => ({ value: String(n), label: n ? `${n} % reserve` : 'No reserve' }))}
            onChange={v => void save({ reservePct: { [p]: Number(v) } }, `${providerName(p)} reserve`)} /></div>; })}
      </section>
    </>,
    mcp: <McpSection engine={engine} />,
    skills: <SkillsSection engine={engine} />,
    app: <>
      <section class="sectionbox"><h2>App</h2>
        <div class="setting stack"><div><h2>Address</h2>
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
          </form></div>
        <div class="setting"><div><h2>Start on login</h2><p>Work goes on after a restart. Your system may ask once.</p></div>
          <Switch on={st.startOnLogin} label="Start on login" set={v => void save({ startOnLogin: v }, 'Start on login')} /></div>
        <div class="setting"><div><h2>Keep the computer awake while working</h2><p>Only while agents work. Closing the lid still puts it to sleep.</p></div>
          <Switch on={st.keepAwake} label="Keep the computer awake" set={v => void save({ keepAwake: v }, 'Keep awake')} /></div>
        <div class="setting"><div><h2>Quit Slop Machine</h2><p>{quit ? 'Slop Machine has quit. You can close this page.' : 'Agents stop too. Their work goes on when you open the app again.'}</p></div>
          <button type="button" class="bt" disabled={quit} onClick={() => void engine.quit().then(() => setQuit(true), () => setProblem('Could not quit'))}>Quit</button></div>
      </section>
      <section class="sectionbox"><h2>Storage</h2>
        <div class="setting"><div><h2>App data</h2><p>Project context, uploads, skills, database</p></div><span class="pill">{st.storage.appDataGB.toFixed(1)} GB</span></div>
        <div class="setting"><div><h2>Free space floor <span class={`pill ${st.storage.atFreeFloor ? 'bad' : 'ok'}`} style="margin-left:8px">{st.storage.atFreeFloor ? 'Low' : 'OK'}</span></h2>
          <p>No new work starts below {st.storage.freeFloorGB ? `${st.storage.freeFloorGB.toFixed(0)} GB` : 'the floor'} free. {st.storage.freeGB.toFixed(0)} GB free now.</p></div>
          <Select class="narrow-select" label="Free space floor" value={st.freeFloorGB ? String(st.freeFloorGB) : ''}
            options={[{ value: '', label: 'Automatic' }, ...[10, 20, 50].map(n => ({ value: String(n), label: `${n} GB` }))]}
            onChange={v => void save({ freeFloorGB: v ? Number(v) : null }, 'Free space floor')} /></div>
      </section>
    </>,
    about: <><section class="sectionbox"><h2>Slop Machine</h2>
      <div class="setting"><div><h2>Version</h2><p>{st.appVersion?.startsWith('v') ? 'Release build' : 'Built from source'}</p></div>
        <span class="pill about-version">{st.appVersion ?? 'Unknown'}</span></div>
      {st.appCommit && <div class="setting"><div><h2>Commit</h2><p>The source this build came from.</p></div><code class="about-commit">{st.appCommit}</code></div>}
      {st.providers.filter(p => p.installed).map(p => <div class="setting"><div><h2>{providerName(p.provider)} CLI</h2><p>Used for {providerName(p.provider)} agents.</p></div><code class="about-commit">{p.version}</code></div>)}
    </section>
    <section class="sectionbox"><h2>Updates</h2>
      <div class="setting"><div><h2>{headline}</h2><p>{detail}</p></div>
        <div class="about-update">
          {u?.state === 'available' && u.url && <a class="bt pri" href={u.url} target="_blank" rel="noreferrer">Download {u.latest}</a>}
          <button type="button" class="bt" disabled={u?.state === 'checking'} onClick={() => void update.check()}>{u?.state === 'checking' ? 'Checking…' : 'Check now'}</button>
        </div></div>
      {u?.state === 'available' && u.notes && <div class="about-notes"><Markdown text={u.notes} /></div>}
      <div class="setting"><div><h2>Check for updates</h2><p>Twice a day. It only tells you and never installs anything itself.</p></div>
        <Switch on={st.checkUpdates} label="Check for updates" set={v => { void save({ checkUpdates: v }, 'Update checks'); if (v) void update.check(); }} /></div>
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
      <p>Defaults for this computer. Everything here can be changed at any time.</p>
      {problem && <p class="send-error" role="alert">{problem}</p>}
      <div class="set-layout">
        <nav class="set-nav" aria-label="Settings sections">
          <div role="tablist" aria-orientation="vertical" onKeyDown={onKey}>
            {SETTINGS_TABS.map(t => <button type="button" role="tab" id={`set-tab-${t.id}`} aria-selected={t.id === tab} aria-controls="set-panel"
              tabIndex={t.id === tab ? 0 : -1} class={t.id === tab ? 'on' : ''} onClick={() => choose(t.id)}>
              <span>{t.label}</span>{alerts[t.id] && <i class="set-dot" title="Needs attention" aria-label="needs attention" />}</button>)}
          </div>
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

/** The files of a dropped file or folder, each with its path. */
async function droppedFiles(entry: FileSystemEntry): Promise<[string, File][]> {
  if (entry.isFile) return [[entry.fullPath.slice(1), await new Promise<File>((done, failed) => (entry as FileSystemFileEntry).file(done, failed))]];
  const reader = (entry as FileSystemDirectoryEntry).createReader();
  const inside: FileSystemEntry[] = [];
  for (;;) { // a reader hands out a folder in batches
    const batch = await new Promise<FileSystemEntry[]>((done, failed) => reader.readEntries(done, failed));
    if (!batch.length) return (await Promise.all(inside.map(droppedFiles))).flat();
    inside.push(...batch);
  }
}

/** The skill library: what is in it, where each skill came from, and ways to add more. */
function SkillsSection({ engine }: { engine: Engine }) {
  const [skills, setSkills] = useState<SkillRow[] | null>(null);
  const [tab, setTab] = useState<'all' | 'active' | 'archived'>('all');
  const [filter, setFilter] = useState('');
  const [picked, setPicked] = useState<string[]>([]);
  const [problem, setProblem] = useState('');
  const [over, setOver] = useState(false);
  const [local, setLocal] = useState<LocalSkill[] | null>(null);
  const [scanning, setScanning] = useState(false);
  const [reading, setReading] = useState<string | null>(null);
  const [files, setFiles] = useState<SkillFile[] | string | null>(null);
  const [file, setFile] = useState('SKILL.md');
  const [shut, setShut] = useState<string[]>([]);
  const read = async (name: string) => {
    if (reading === name) { setReading(null); return; }
    setReading(name); setFiles(null); setFile('SKILL.md');
    try { setFiles(await engine.skillFiles(name)); }
    catch (e) { setFiles(e instanceof Error ? e.message : 'Could not load the skill'); }
  };
  const load = () => engine.skills().then(setSkills).catch(e => setProblem(e instanceof Error ? e.message : 'Could not load skills'));
  useEffect(() => { void load(); }, []);
  const act = async (run: () => Promise<void>) => { setProblem(''); try { await run(); await load(); } catch (e) { setProblem(e instanceof Error ? e.message : 'That failed'); } };
  const scan = async () => {
    setScanning(true);
    await act(async () => { setLocal(await engine.scanLocalSkills()); setPicked([]); });
    setScanning(false);
  };
  const upload = (files: Promise<[string, File][]>) => act(async () => { await engine.uploadSkill(await files); setReading(null); });
  const choose = (e: Event) => {
    const input = e.target as HTMLInputElement;
    if (input.files?.length) void upload(Promise.resolve(Array.from(input.files, f => [f.webkitRelativePath || f.name, f])));
    input.value = ''; // the same file can be chosen again
  };
  if (!skills) return <p>{problem || 'Loading skills…'}</p>;
  const archived = skills.filter(x => x.archived).length;
  const rows = skills.filter(x => (tab === 'all' || x.archived === (tab === 'archived')) && x.name.includes(filter.toLowerCase()));
  const groups = [...new Set(rows.map(x => x.sourceLabel))].sort();
  const row = (k: SkillRow) => <><tr class={reading === k.name ? 'reading' : ''}><td><button type="button" class="link-btn skill-name" aria-expanded={reading === k.name} onClick={() => void read(k.name)}>{reading === k.name ? '▾' : '▸'} <b>{k.name}</b></button></td>
      <td><span class={`pill ${k.archived ? '' : 'ok'}`} style="margin:0">{k.archived ? 'archived' : 'active'}</span></td>
      <td>{k.uses}</td>
      <td><button type="button" class="bt" onClick={() => void act(() => engine.archiveSkill(k.name, !k.archived))}>{k.archived ? 'Restore' : 'Archive'}</button></td></tr>
    {reading === k.name && <tr class="skill-reader-row"><td colSpan={4}><SkillReader files={files} file={file} setFile={setFile} /></td></tr>}</>;
  return <>
    {problem && <p class="send-error" role="alert">{problem}</p>}
    <section class="sectionbox">
      <div class="hd"><h2 style="margin:0">Library</h2></div>
      <p style="margin-top:2px">{skills.length - archived} active and {archived} archived skills. Agents use only active ones. Learned skills are archived after 30 days without use.</p>
      <div class="tabs2">{(['all', 'active', 'archived'] as const).map(t => <button type="button" class={tab === t ? 'on' : ''} onClick={() => setTab(t)}>{t[0].toUpperCase() + t.slice(1)}</button>)}
        <input class="field" style="min-width:200px;margin-left:auto" placeholder="⌕ Filter skills" value={filter} onInput={e => setFilter((e.target as HTMLInputElement).value)} /></div>
      <div class="table-wrap"><table class="tbl"><thead><tr><th>Skill</th><th>State</th><th>Used</th><th></th></tr></thead>
        {groups.map(label => { const open = !shut.includes(label); const inside = rows.filter(x => x.sourceLabel === label); return <tbody>
          <tr class="skill-group"><td colSpan={4}><div class="skill-group-hd">
            <button type="button" class="link-btn" aria-expanded={open} onClick={() => setShut(open ? [...shut, label] : shut.filter(x => x !== label))}>{open ? '▾' : '▸'} <b>{label}</b></button>
            <span class="d">{inside.length} skill{inside.length === 1 ? '' : 's'}</span>
          </div></td></tr>
          {open && inside.map(row)}
        </tbody>; })}
        {groups.length === 0 && <tbody><tr><td colSpan={4} class="d">No skills here.</td></tr></tbody>}</table></div>
    </section>
    <section class="sectionbox"><div class="hd"><h2 style="margin:0">Upload a skill</h2></div>
      <p>A .zip, a folder or a SKILL.md. A skill with the same name is replaced.</p>
      <div class="upload-row">
        <label class={`drop${over ? ' over' : ''}`} onDragOver={e => { e.preventDefault(); setOver(true); }} onDragLeave={() => setOver(false)}
          onDrop={e => { e.preventDefault(); setOver(false); const entry = e.dataTransfer?.items[0]?.webkitGetAsEntry(); if (entry) void upload(droppedFiles(entry)); }}>
          Drop it here, or click to choose a file
          <input type="file" accept=".zip,.skill,.md" hidden onChange={choose} /></label>
        <label class="bt">Choose a folder
          <input type="file" multiple hidden ref={input => input?.setAttribute('webkitdirectory', '')} onChange={choose} /></label>
      </div>
    </section>
    <section class="sectionbox"><div class="hd"><h2 style="margin:0">Skills on this computer</h2>
      <div class="btnrow">{local === null
        ? <button type="button" class="bt pri" disabled={scanning} onClick={() => void scan()}>{scanning ? 'Scanning…' : 'Scan this computer'}</button>
        : <><button type="button" class="bt" disabled={scanning} onClick={() => void scan()}>Scan again</button>
            <button type="button" class="bt pri" disabled={!picked.length} onClick={() => void act(async () => { await engine.importSkills(picked); setPicked([]); setLocal(await engine.scanLocalSkills()); })}>Copy {picked.length || ''} skill{picked.length === 1 ? '' : 's'}</button></>}</div></div>
      <p>Copies skills you already have in Claude Code or Codex. One with the same name is replaced.</p>
      {local !== null && <div class="imp" style="margin-top:8px">{local.map(l => <label class={l.imported ? 'done' : ''}>
        <input type="checkbox" checked={picked.includes(l.name)} onChange={e => setPicked((e.target as HTMLInputElement).checked ? [...picked, l.name] : picked.filter(x => x !== l.name))} />
        {l.name}<span class="muted">{l.sourceLabel}{l.imported ? ', in the library' : ''}</span></label>)}
        {local.length === 0 && <p class="muted">No skills found on this computer.</p>}</div>}
    </section>
  </>;
}

function SkillReader({ files, file, setFile }: { files: SkillFile[] | string | null; file: string; setFile: (path: string) => void }) {
  if (files === null) return <p class="muted">Loading…</p>;
  if (typeof files === 'string') return <p class="send-error">{files}</p>;
  const current = files.find(f => f.path === file) ?? files[0];
  if (!current) return <p class="muted">This skill has no files.</p>;
  return <div class="skill-reader">
    {files.length > 1 && <div class="tabs2 reader-tabs">{files.map(f => <button type="button" class={f.path === current.path ? 'on' : ''} onClick={() => setFile(f.path)}>{f.path}</button>)}</div>}
    {current.binary ? <p class="muted">{current.path} is not text ({bytes(current.size)}).</p>
      : /\.md$/i.test(current.path) ? <Markdown text={current.text ?? ''} /> : <pre class="md-code">{current.text}</pre>}
  </div>;
}
