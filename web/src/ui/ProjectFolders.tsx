import { useState } from 'preact/hooks';
import type { Engine, Project } from '../contract';
import { FolderBrowser } from './FolderBrowser';
import { tildeHome } from './format';

/** Project settings: the git repositories this project works across. Parts change one folder each and read the others. */
export function ProjectFolders({ engine, project }: { engine: Engine; project: Project }) {
  const [browsing, setBrowsing] = useState(false);
  const [note, setNote] = useState('');
  const [busy, setBusy] = useState(false);
  const run = async (work: () => Promise<void>, ok: string) => {
    setBusy(true);
    try { await work(); setNote(ok); }
    catch (error) { setNote(error instanceof Error ? error.message : 'Could not save'); }
    finally { setBusy(false); }
  };
  return <div class="project-folders">
    <b>Folders</b>
    <p class="muted">The Git repositories this project works in.</p>
    <ul>{project.folders.map((f, i) => <li key={f.id}><span><b>{f.name}</b> <code title={f.path}>{tildeHome(f.path)}</code></span>
      {i === 0 ? <span class="muted">main</span>
        : <button type="button" class="link-btn" disabled={busy} aria-label={`Remove ${f.name}`}
          onClick={() => void run(() => engine.removeProjectFolder(project.id, f.id), `Removed ${f.name}. Its commits stay in its repository.`)}>Remove</button>}</li>)}</ul>
    <button type="button" class="btn" disabled={busy} onClick={() => setBrowsing(true)}>+ Add folder</button>
    {browsing && <FolderBrowser engine={engine} start={project.folder.replace(/[\\/][^\\/]+$/, '')} onClose={() => setBrowsing(false)}
      onPick={path => { setBrowsing(false); void run(() => engine.addProjectFolder(project.id, path), 'Added. The next plan can use it.'); }} />}
    {note && <p class="muted pop-note" role="status">{note}</p>}
  </div>;
}
