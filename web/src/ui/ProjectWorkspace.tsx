import { useEffect, useRef, useState } from 'preact/hooks';
import type { Engine, Project, ProjectWorkspacePatch } from '../contract';

type Flag = keyof ProjectWorkspacePatch;

/** Project settings: the operator's two access approvals, and the folders the lead brings into each worker copy. */
export function ProjectWorkspace({ engine, project }: { engine: Engine; project: Project }) {
  const [flags, setFlags] = useState({ useHomeFolder: Boolean(project.useHomeFolder), checksOutsideSandbox: Boolean(project.checksOutsideSandbox) });
  const [note, setNote] = useState('');
  const queue = useRef(Promise.resolve());
  useEffect(() => setFlags({ useHomeFolder: Boolean(project.useHomeFolder), checksOutsideSandbox: Boolean(project.checksOutsideSandbox) }),
    [project.id, project.useHomeFolder, project.checksOutsideSandbox]);
  const saved: Record<Flag, [string, string]> = {
    useHomeFolder: ['Saved. New checks use your home folder.', 'Saved. Checks use a private home folder again.'],
    checksOutsideSandbox: ['Saved. New checks run outside the sandbox.', 'Saved. Checks run in the sandbox again.'],
  };
  const toggle = (flag: Flag) => {
    const v = !flags[flag];
    setFlags(f => ({ ...f, [flag]: v }));
    queue.current = queue.current.then(async () => {
      try { await engine.setProjectWorkspace(project.id, { [flag]: v }); setNote(saved[flag][v ? 0 : 1]); }
      catch (error) { setFlags(f => ({ ...f, [flag]: !v })); setNote(error instanceof Error ? error.message : 'Could not save'); }
    });
  };
  const row = (flag: Flag, title: string, text: string) => <div class="ws-row"><div><b>{title}</b><p class="muted">{text}</p></div>
    <button type="button" role="switch" aria-checked={flags[flag]} aria-label={title} class={`sw${flags[flag] ? '' : ' off'}`} onClick={() => toggle(flag)} /></div>;
  const folders = project.warmFolders ?? [];
  return <div class="project-ws">
    {row('useHomeFolder', 'Use my home folder', 'Checks and worker commands run with your real home folder, so tools such as Unity can find their licences and sign-ins. This project\'s code can then read your other sign-ins too. The lead asks you in the chat when a check needs it.')}
    {row('checksOutsideSandbox', 'Run checks outside the sandbox', 'This project\'s checks run with normal access, as in your terminal. Use it for tools that write outside the project or need system services, such as Unity. The project\'s code can then change anything your account can. This switch is separate from the home folder switch.')}
    <div class="ws-warm"><b>Worker copies start with</b>
      <p class="muted">{folders.length ? 'Set up by the lead. Copied folders are private to each worker. Linked folders are shared and read-only.'
        : 'Nothing yet. The lead adds large or slow-to-build ignored folders here when it sees a need.'}</p>
      {folders.length > 0 && <ul class="warm-list">{folders.map(f => <li><code>{f.path}</code>
        <span class={`pill ${f.mode === 'link' ? 'men' : 'ok'}`} title={f.mode === 'link' ? 'Shared with your project folder, read-only' : 'A private copy for each worker'}>{f.mode === 'link' ? 'linked' : 'copied'}</span></li>)}</ul>}
    </div>
    {note && <p class="muted pop-note" role="status">{note}</p>}
  </div>;
}
