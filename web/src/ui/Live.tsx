import { useEffect, useRef, useState } from 'preact/hooks';
import { usageWindowNotes, windowName } from './when';
import type { Engine, Member, Part, Project, ProjectFile, Snapshot } from '../contract';
import { Doing } from './Doing';
import type { ViewerItem } from './Overlays';
import { RulesTab } from './Rules';
import { fmt, projectDot } from './format';
import { plain } from './Markdown';
import { milestoneOf, partGroups, partsAtWork, partsDone } from './plan';
import { byProviderName, modelLine, modelShort, providerName } from './providers';

function Slots({ s }: { s: Snapshot }) {
  const used = partsAtWork(s).length;
  const cap = s.settings.workerLimit;
  return <>
    <div class="lbl"><span>Worker slots (all projects)</span><span>{Math.min(used, cap)} / {cap}</span></div>
    <div class="slots">{Array.from({ length: cap }, (_, i) => <i class={i < used ? 'on' : ''}></i>)}</div>
  </>;
}

function positionUsageTip(row: HTMLElement) {
  const bounds = row.getBoundingClientRect();
  const edge = 8;
  const above = bounds.top > innerHeight - bounds.bottom;
  const width = Math.min(bounds.width, innerWidth - 2 * edge, 260);
  const x = Math.max(edge, Math.min(bounds.right - width, innerWidth - width - edge));
  row.style.setProperty('--tip-left', `${x}px`);
  row.style.setProperty('--tip-width', `${width}px`);
  row.style.setProperty('--tip-top', above ? 'auto' : `${Math.max(edge, bounds.bottom + 2)}px`);
  row.style.setProperty('--tip-bottom', above ? `${Math.max(edge, innerHeight - bounds.top + 2)}px` : 'auto');
}

function Usage({ s }: { s: Snapshot }) {
  if (!s.usage.some(usage => usage.windows.length)) return null;
  return <>
    <div class="lbl"><span>Usage</span></div>
    {[...s.usage].sort((a, b) => byProviderName(a.provider, b.provider)).flatMap(u => u.windows.map(w => {
      const left = Math.max(0, 100 - w.usedPct);
      const state = !u.fresh ? ' stale' : left <= u.reservePct ? ' low' : '';
      const notes = usageWindowNotes(u.fresh, w.resetsAt, u.observedAt);
      if (u.reservePct > 0) notes.push(`New worker runs pause at ${u.reservePct} % left`);
      const tip = notes.join('\n');
      const name = `${providerName(u.provider)} ${windowName(w.name)}`;
      const description = [`${name}, ${left} percent left`, ...notes].join('. ');
      return <div class={`urow${state}`} data-tip={tip || undefined} role="group" tabIndex={tip ? 0 : undefined} aria-label={description}
        onMouseEnter={tip ? e => positionUsageTip(e.currentTarget) : undefined}
        onFocus={tip ? e => { const row = e.currentTarget; requestAnimationFrame(() => positionUsageTip(row)); } : undefined}>
        <div class="urow-top">
          <span class="urow-name">{name}</span>
          <span class="urow-pct">{left} % left</span>
        </div>
        <div class="bar"><i style={`width:${left}%`}></i></div>
      </div>;
    }))}
  </>;
}

export function ShopLive({ s, go }: { s: Snapshot; go: (id: string) => void }) {
  return (
    <aside class="right"><div class="rh">Running now</div><div class="rb">
      <Slots s={s} />
      <div class="lbl"><span>Projects</span></div>
      {s.projects.length === 0 && <p class="pm">No projects are running.</p>}
      {s.projects.map(p => {
        const ps = s.parts.filter(x => x.projectId === p.id);
        const merged = ps.filter(x => x.status === 'merged').length;
        return <div class="part" style="cursor:pointer" onClick={() => go(`project:${p.id}`)}>
          <div class="pt"><span class={`dot ${projectDot(p.status)}`}></span>{p.name}<span class={`pill ${p.status === 'done' ? 'ok' : p.status === 'running' ? 'acc' : 'men'}`}>{p.status === 'done' ? 'done' : p.status === 'running' ? `M${p.milestone?.index ?? ''}` : p.status}</span></div>
          <div class="pm">{p.statusText}{ps.length ? `, ${merged} of ${ps.length} parts done` : ''}</div>
          {ps.length > 0 && <div class="bar"><i style={`width:${Math.round(merged / ps.length * 100)}%`}></i></div>}
        </div>;
      })}
      <Usage s={s} />
    </div></aside>
  );
}

const panelTabs = { now: 'Now', plan: 'Plan', rules: 'Rules', files: 'Files' };

export function ProjectPanel({ s, engine, projectId, go, onOpenPart, onOpenFile }: {
  s: Snapshot; engine: Engine; projectId: string; go: (channelId: string, messageId?: string) => void;
  onOpenPart: (id: string) => void; onOpenFile: (items: ViewerItem[], index: number) => void;
}) {
  const [tab, setTab] = useState<keyof typeof panelTabs>('now');
  const project = s.projects.find(x => x.id === projectId)!;
  return <aside class="right" aria-label="Project">
    <div class="rh right-tabs">{(Object.keys(panelTabs) as (keyof typeof panelTabs)[]).map(id =>
      <button type="button" class={tab === id ? 'on' : ''} aria-pressed={tab === id} onClick={() => setTab(id)}>{panelTabs[id]}</button>)}</div>
    <div class="rb" key={`${projectId} ${tab}`}>
      {tab === 'now' ? <Now s={s} project={project} engine={engine} go={go} onOpenPart={onOpenPart} onPlan={() => setTab('plan')} />
        : tab === 'plan' ? <Plan s={s} project={project} onOpenPart={onOpenPart} />
        : tab === 'rules' ? <RulesTab engine={engine} projectId={projectId} rules={project.rules} />
        : <FilesTab engine={engine} projectId={projectId} onOpenFile={onOpenFile} seq={s.seq} />}
    </div></aside>;
}

/** A video's first picture. A project can have hundreds of videos, so it loads once it comes into view. */
function VideoThumb({ url }: { url: string }) {
  const at = useRef<HTMLSpanElement>(null);
  const [seen, setSeen] = useState(false);
  useEffect(() => {
    const look = new IntersectionObserver(entries => { if (entries.some(e => e.isIntersecting)) { setSeen(true); look.disconnect(); } }, { rootMargin: '200px' });
    look.observe(at.current!);
    return () => look.disconnect();
  }, []);
  return <span ref={at} class="file-thumb att-video">{seen && <video src={`${url}#t=0.001`} preload="metadata" muted playsInline aria-hidden="true" />}</span>;
}

function FilesTab({ engine, projectId, onOpenFile, seq }: {
  engine: Engine; projectId: string; onOpenFile: (items: ViewerItem[], index: number) => void; seq: number;
}) {
  const [files, setFiles] = useState<ProjectFile[] | null>(null);
  const [problem, setProblem] = useState('');
  useEffect(() => { engine.files(projectId).then(r => setFiles(r.attachments)).catch(e => setProblem(e instanceof Error ? e.message : 'Could not load files')); }, [projectId, Math.floor(seq / 20)]);
  const items: ViewerItem[] = (files ?? []).map(f => ({ attachment: f, messageId: f.messageId, channelId: f.channelId, at: f.at, authorName: f.authorName }));
  const images = items.filter(x => x.attachment.kind === 'image');
  const others = items.filter(x => x.attachment.kind !== 'image');
  return <>
    {problem && <p class="send-error">{problem}</p>}
    {files === null && !problem && <p class="muted">Loading…</p>}
    {files?.length === 0 && <p class="muted">No files yet. Paste, drop or use + in the chat. Agents attach their outputs here too.</p>}
    {images.length > 0 && <><div class="lbl"><span>Images</span><span>{images.length}</span></div>
      <div class="files-grid">{images.map(x => <button type="button" title={x.attachment.name} onClick={() => onOpenFile(items, items.indexOf(x))}><img src={x.attachment.url} alt={x.attachment.name} /></button>)}</div></>}
    {others.length > 0 && <><div class="lbl"><span>Files</span><span>{others.length}</span></div>
      {others.map(x => <button type="button" class="file-row" onClick={() => onOpenFile(items, items.indexOf(x))}>{x.attachment.kind === 'video' ? <VideoThumb url={x.attachment.url} /> : <b>{x.attachment.kind.toUpperCase()}</b>} <span class="file-name">{x.attachment.name}</span><span class="muted">{x.authorName}</span></button>)}</>}
  </>;
}

/** Finished tasks go online at once. The project's own folder gets them with the milestone, or when this is pressed. */
function FolderBehind({ engine, project: p }: { engine: Engine; project: Project }) {
  const [busy, setBusy] = useState(false);
  const [files, setFiles] = useState<string[]>([]);
  const [note, setNote] = useState('');
  const update = async (putAside: boolean) => {
    setBusy(true); setNote('');
    try {
      const came = await engine.updateFolder(p.id, putAside);
      setFiles(came.files ?? []); setNote(came.note ?? '');
    } catch (error) { setNote(error instanceof Error ? error.message : 'Could not update your folder'); }
    setBusy(false);
  };
  return <div class="now-folder">
    <p>{p.folderBehind === 1 ? '1 finished task isn’t' : `${p.folderBehind} finished tasks aren’t`} in your project folder yet. {p.folderBehind === 1 ? 'It arrives' : 'They arrive'} with the milestone.</p>
    {files.length > 0 && <><p>You changed these files yourself and didn’t save them in Git. They can be put aside for the update and put back after it.</p>
      <ul>{files.map(file => <li key={file}>{file}</li>)}</ul></>}
    <div class="answer-row"><button type="button" class="btn" aria-busy={busy} disabled={busy} onClick={() => void update(files.length > 0)}>
      {busy && <i class="spin"></i>}{files.length > 0 ? 'Put mine aside and update' : 'Update my folder'}</button>
      {files.length > 0 && <button type="button" class="btn" disabled={busy} onClick={() => setFiles([])}>Cancel</button>}</div>
    {note && <p role="status">{note}</p>}
  </div>;
}

/** What happens in the project at this moment, and what waits for the operator. */
function Now({ s, project: p, engine, go, onOpenPart, onPlan }: {
  s: Snapshot; project: Project; engine: Engine; go: (channelId: string, messageId?: string) => void; onOpenPart: (id: string) => void; onPlan: () => void;
}) {
  const atWork = partsAtWork(s);
  const working = atWork.filter(x => x.projectId === p.id);
  const { done, all, percent } = partsDone(s.parts.filter(x => x.projectId === p.id && x.milestone === p.milestone?.index));
  const milestone = milestoneOf(s, p);
  const asks = s.inbox.filter(i => i.projectId === p.id && i.kind === 'question' && !i.resolved);
  const members = s.members.filter(m => m.projectId === p.id);
  const others = members.filter(m => (m.kind === 'lead' || m.kind === 'tester') && m.state === 'running');
  const reviewer = members.find(m => m.kind === 'reviewer');
  const model = (on: Part | Member) => <small>{modelShort(on, s.settings.providers)}</small>;
  const activity = (partId?: string) => s.activity[s.channels.find(c => c.projectId === p.id && (partId ? c.partId === partId : c.kind === 'project'))?.id ?? ''];
  return <>
    <p class="pm"><span class={`dot ${projectDot(p.status)}`}></span> {p.statusText}</p>
    {p.detail && <details class="sys-detail"><summary>Details</summary><pre>{p.detail}</pre></details>}
    {milestone && <button type="button" class="now-plan" title={milestone.title} onClick={onPlan}>
      <span class="muted">Milestone {milestone.index} of {milestone.total}</span>
      <b>{milestone.name || milestone.title}</b>
      {all > 0 && <><div class="bar"><i style={`width:${percent}%`}></i></div><span class="muted">{done} of {all} parts done</span></>}
    </button>}
    {Boolean(p.folderBehind) && <FolderBehind engine={engine} project={p} />}
    {asks.length > 0 && <div class="lbl"><span>Needs you</span><span>{asks.length}</span></div>}
    {asks.map(i => <button type="button" key={i.id} class="card men now-ask" onClick={() => { void engine.openInbox(i.id).catch(() => undefined); go(i.channelId, i.messageId); }}>
      <b>{i.title}</b><span>{plain(i.preview)}</span></button>)}
    <div class="lbl"><span>At work</span><span title="In all projects">{Math.min(atWork.length, s.settings.workerLimit)} of {s.settings.workerLimit} workers</span></div>
    {others.length + working.length === 0 && <p class="pm">Nobody is at work right now.</p>}
    {others.map(m => {
      const doing = activity();
      return <div key={m.id} class="now-row" title={modelLine(m, s.settings.providers)}><div class={`av ${m.kind === 'lead' ? 'lead' : 'in'}`}>{m.name[0]}</div>
        <div><b>{m.name}</b><div class="now-doing">{doing?.text.startsWith(m.name) ? <Doing activity={{ ...doing, others: undefined }} beside={m.name} /> : <span class="doing-now">Working</span>}{model(m)}</div></div></div>;
    })}
    {working.map(x => {
      const doing = activity(x.id);
      const reviewed = reviewer && doing?.text.startsWith(reviewer.name);
      const on = reviewed ? reviewer : x;
      return <button type="button" key={x.id} class="now-row" title={`${x.title}\n${modelLine(on, s.settings.providers)}\nClick to open its thread`} onClick={() => onOpenPart(x.id)}>
        <div class={`av ${reviewed ? 'in' : 'w'}`}>{reviewed ? 'R' : `W${x.worker?.replace(/\D/g, '') ?? ''}`}</div>
        <div><b>{fmt(x.title)}</b><div class="now-doing">{doing ? <Doing activity={doing} beside={x.worker} /> : <span class="doing-now">Working</span>}{model(on)}</div></div></button>;
    })}
  </>;
}

/** The milestones, each with its parts. The current one is open. */
function Plan({ s, project, onOpenPart }: { s: Snapshot; project: Project; onOpenPart: (id: string) => void }) {
  const milestones = s.milestones.filter(m => m.projectId === project.id && m.state !== 'dropped').sort((a, b) => a.index - b.index);
  if (!milestones.length) return <p class="pm">The milestones appear here once the project has started.</p>;
  return <>{milestones.map(m => {
    const parts = s.parts.filter(x => x.projectId === project.id && x.milestone === m.index);
    const { done, all, percent } = partsDone(parts);
    const groups = partGroups(parts);
    return <details key={m.id} class={`mile ${m.state}`} open={m.state === 'current'}>
      <summary><span class={`ck ${m.state === 'done' ? 'y' : m.state === 'current' ? 'c' : 'n'}`}>{m.state === 'done' ? '✓' : ''}</span>
        <b title={m.title}>{m.name || m.title}</b>{all > 0 && <span class="muted">{m.state === 'done' ? `${all} ${all === 1 ? 'part' : 'parts'}` : `${done} of ${all}`}</span>}</summary>
      {m.name && <p class="pm">{m.title}</p>}
      {m.state === 'current' && all > 0 && <div class="bar"><i style={`width:${percent}%`}></i></div>}
      {!parts.length && <p class="pm">The Lead plans its parts when it is about to start.</p>}
      {groups.map(group => <details key={group.status} class="mile-parts" open={groups.length === 1 || group.status === 'running' || group.status === 'blocked'}>
        <summary>{group.label} <span class="muted">{group.parts.length}</span></summary>
        {group.parts.map(x => <button type="button" key={x.id} class="mile-part" title={modelLine(x, s.settings.providers) || undefined} disabled={!s.channels.some(c => c.partId === x.id)} onClick={() => onOpenPart(x.id)}>
          <span>{fmt(x.title)}</span><span class="muted">{x.worker}</span>
          {(x.folder || (x.note && x.status !== 'merged')) && <small>{[x.folder && `In ${x.folder}`, x.status !== 'merged' && x.note && plain(x.note)].filter(Boolean).join('. ')}</small>}
        </button>)}
      </details>)}
    </details>;
  })}</>;
}
