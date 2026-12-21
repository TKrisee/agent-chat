import { useState } from 'preact/hooks';
import type { Engine, SkillRefKind, SkillSourceResolution } from '../contract';

/** Add a git skill source: paste a repo or folder link, check how the app splits it, then add. */
export function SourceAdd({ engine, onAdded }: { engine: Engine; onAdded: () => Promise<unknown> }) {
  const [url, setUrl] = useState('');
  const [plan, setPlan] = useState<SkillSourceResolution | null>(null);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const run = async (work: () => Promise<void>) => {
    setBusy(true); setProblem('');
    try { await work(); } catch (e) { setProblem(e instanceof Error ? e.message : 'That failed'); } finally { setBusy(false); }
  };
  const check = (refKind?: SkillRefKind) => run(async () => setPlan(await engine.resolveSkillSource({ url: url.trim(), ...(refKind && plan ? { ref: plan.ref, folder: plan.folder, refKind } : {}) })));
  const add = () => run(async () => {
    if (!plan) return;
    await engine.addSkillSource({ url: plan.url, ref: plan.ref || undefined, refKind: plan.ref ? plan.refKind ?? 'head' : undefined, folder: plan.folder || undefined });
    setUrl(''); setPlan(null); await onAdded();
  });
  const edit = (patch: Partial<SkillSourceResolution>) => plan && setPlan({ ...plan, ...patch, refKinds: undefined });
  return <div class="source-add">
    <form class="src" onSubmit={e => { e.preventDefault(); if (url.trim()) void check(); }}>
      <input class="field" style="flex:1" placeholder="Repository or folder link, for example https://github.com/laravel/boost/tree/main/.ai/laravel/skill"
        value={url} onInput={e => { setUrl((e.target as HTMLInputElement).value); setPlan(null); }} />
      <button type="submit" class="bt" disabled={!url.trim() || busy}>{busy && !plan ? 'Checking…' : 'Check link'}</button>
    </form>
    {plan && <div class="source-plan">
      <label><span>Repository</span><input class="field" value={plan.url} onInput={e => edit({ url: (e.target as HTMLInputElement).value })} /></label>
      <label><span>Branch or tag</span><span class="source-ref">
        <select class="field" aria-label="Branch or tag" value={plan.refKind ?? 'head'} onChange={e => edit({ refKind: (e.target as HTMLSelectElement).value as SkillRefKind })}>
          <option value="head">Branch</option><option value="tag">Tag</option></select>
        <input class="field" placeholder="default branch" value={plan.ref ?? ''} onInput={e => edit({ ref: (e.target as HTMLInputElement).value })} /></span></label>
      <label><span>Folder</span><input class="field" placeholder="whole repository" value={plan.folder ?? ''} onInput={e => edit({ folder: (e.target as HTMLInputElement).value })} /></label>
      {plan.refKinds
        ? <div class="source-ambiguous" role="alert">Both a branch and a tag are called <b>{plan.ref}</b>. Which one should this source follow?
            <span class="btnrow"><button type="button" class="bt" disabled={busy} onClick={() => void check('head')}>The branch</button>
              <button type="button" class="bt" disabled={busy} onClick={() => void check('tag')}>The tag</button></span></div>
        : <p class="d">{plan.note ?? 'Only skills inside this folder are imported. A wrong branch or folder is reported, never replaced by the whole repository.'}</p>}
      <div class="btnrow"><button type="button" class="bt" onClick={() => setPlan(null)}>Cancel</button>
        <button type="button" class="bt pri" disabled={busy || Boolean(plan.refKinds) || !plan.url.trim()} onClick={() => void add()}>{busy ? 'Adding…' : '+ Add source'}</button></div>
    </div>}
    {problem && <p class="send-error" role="alert">{problem}</p>}
  </div>;
}
