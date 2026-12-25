import { useState } from 'preact/hooks';
import type { Engine, Project } from '../contract';
import { removeEffects } from './remove-effects';

/** Project settings: remove the project from Slop Machine after one explicit confirmation. */
export function ProjectRemove({ engine, project, onRemoved }: { engine: Engine; project: Project; onRemoved: () => void }) {
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const remove = async () => {
    setBusy(true); setProblem('');
    try { await engine.removeProject(project.id); onRemoved(); }
    catch (error) { setProblem(error instanceof Error ? error.message : 'Could not remove the project'); setBusy(false); }
  };
  return <div class="project-remove">
    <div class="ws-row"><b>Remove project</b>
      {!confirming && <button type="button" class="btn bad" onClick={() => setConfirming(true)}>Remove project</button>}
      <p class="muted">Stops the work and undoes it in the project's folder. What is on GitHub stays.</p></div>
    {confirming && <div class="remove-confirm" role="group" aria-label={`Remove ${project.name}?`}>
      <p>Remove <b>{project.name}</b>? Work stops and the project chat is deleted.</p>
      {removeEffects(project).map(line => <p key={line}>{line}</p>)}
      <div class="answer-row">
        <button type="button" class="btn bad" disabled={busy} onClick={remove}>{busy ? 'Removing…' : `Remove ${project.name}`}</button>
        <button type="button" class="btn" disabled={busy} onClick={() => { setConfirming(false); setProblem(''); }}>Cancel</button>
      </div></div>}
    {problem && <p class="send-error" role="alert">{problem}</p>}
  </div>;
}
