import { useEffect, useRef, useState } from 'preact/hooks';
import type { Engine, Project, ProjectPush } from '../contract';
import { Select } from './Select';
import { Switch } from './Switch';

type Flag = 'useHomeFolder' | 'checksOutsideSandbox';

/** Project settings: the operator's two access approvals, and the folders the lead brings into each worker copy. */
export function ProjectWorkspace({ engine, project, pushDefault }: { engine: Engine; project: Project; pushDefault: boolean }) {
  const [flags, setFlags] = useState({ useHomeFolder: Boolean(project.useHomeFolder), checksOutsideSandbox: Boolean(project.checksOutsideSandbox) });
  const [note, setNote] = useState('');
  const queue = useRef(Promise.resolve());
  useEffect(() => setFlags({ useHomeFolder: Boolean(project.useHomeFolder), checksOutsideSandbox: Boolean(project.checksOutsideSandbox) }),
    [project.id, project.useHomeFolder, project.checksOutsideSandbox]);
  const saved: Record<Flag, [string, string]> = {
    useHomeFolder: ['Saved. Agents and checks now use your home folder.', 'Saved. Agents and checks use a private home folder again.'],
    checksOutsideSandbox: ['Saved. Agents and checks now run outside the sandbox.', 'Saved. Agents and checks run in the sandbox again.'],
  };
  const toggle = (flag: Flag) => {
    const v = !flags[flag];
    setFlags(f => ({ ...f, [flag]: v }));
    queue.current = queue.current.then(async () => {
      try { await engine.updateProject(project.id, { [flag]: v }); setNote(saved[flag][v ? 0 : 1]); }
      catch (error) { setFlags(f => ({ ...f, [flag]: !v })); setNote(error instanceof Error ? error.message : 'Could not save'); }
    });
  };
  const row = (flag: Flag, title: string, text: string) => <div class="ws-row"><b>{title}</b>
    <Switch on={flags[flag]} label={title} set={() => toggle(flag)} /><p class="muted">{text}</p></div>;
  const setPush = (v: ProjectPush) => {
    queue.current = queue.current.then(async () => {
      try {
        await engine.updateProject(project.id, { push: v });
        const allowed = v === 'inherit' ? pushDefault : v === 'allowed';
        setNote(allowed ? 'Saved. Finished work is uploaded.' : 'Saved. Finished work stays on this computer.');
      } catch (error) { setNote(error instanceof Error ? error.message : 'Could not save'); }
    });
  };
  const folders = project.warmFolders ?? [];
  return <div class="project-ws">
    <div class="ws-row"><b>Upload finished work</b>
      <Select class="push-select" label="Upload finished work" value={project.push} onChange={v => setPush(v as ProjectPush)}
        options={[{ value: 'inherit', label: `Default (${pushDefault ? 'allowed' : 'not allowed'})` }, { value: 'allowed', label: 'Allowed' }, { value: 'denied', label: 'Not allowed' }]} />
      <p class="muted">{project.pushAllowed ? 'Each finished task goes online if the project is hosted, for example on GitHub. There the app also merges it into the main branch. Your own commits that the work was built on go with it.' : 'Finished work stays on this computer. When you allow it, each finished task goes online, with your own commits that it was built on.'}</p></div>
    {row('useHomeFolder', 'Use my home folder', 'Lets tools find your licences and sign-ins. The project\'s code can read them too.')}
    {row('checksOutsideSandbox', 'Run outside the sandbox', 'Needed for apps such as Unity, which also needs your home folder for its licence. Agents can then read all your files, but still change only their copy of the project.')}
    <div class="ws-warm"><b>Worker copies start with</b>
      <p class="muted">{folders.length ? 'Folders the lead copies for each worker.' : 'Nothing yet. The lead adds folders here when they save time.'}</p>
      {folders.length > 0 && <ul class="warm-list">{folders.map(f => <li><code>{f.path}</code>
        <span class="pill ok" title="A private copy for each worker">copied</span></li>)}</ul>}
    </div>
    {note && <p class="muted pop-note" role="status">{note}</p>}
  </div>;
}
