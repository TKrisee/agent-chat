import { useEffect, useRef, useState } from 'preact/hooks';
import { usageWindowNotes, windowName } from './when';
import type { JSX } from 'preact';
import type { Engine, Part, ProjectFile, Snapshot } from '../contract';
import { Doing } from './Doing';
import type { ViewerItem } from './Overlays';
import { RulesTab } from './Rules';
import { fmt, partLabel, partPill, projectDot, tildeHome } from './format';
import { byProviderName, modelLine, providerName } from './providers';

const dotFor = (st: string) => st === 'merged' ? 'done' : st === 'queued' || st === 'cancelled' ? 'idle' : 'work';

function Slots({ s }: { s: Snapshot }) {
  const used = s.parts.filter(p => p.status === 'running').length;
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

export function ProjectPanel({ s, engine, projectId, onOpenPart, onOpenFile }: {
  s: Snapshot; engine: Engine; projectId: string; onOpenPart: (id: string) => void; onOpenFile: (items: ViewerItem[], index: number) => void;
}) {
  const [tab, setTab] = useState<'live' | 'rules' | 'files'>('live');
  const tabs = <span class="right-tabs">{([['live', 'Live'], ['rules', 'Rules'], ['files', 'Files']] as const).map(([id, label]) =>
    <button type="button" class={tab === id ? 'on' : ''} onClick={() => setTab(id)}>{label}</button>)}</span>;
  if (tab === 'rules') return <RulesTab key={projectId} engine={engine} projectId={projectId} rules={s.projects.find(x => x.id === projectId)!.rules} tabs={tabs} />;
  return tab === 'live' ? <ProjectLive s={s} projectId={projectId} onOpenPart={onOpenPart} tabs={tabs} />
    : <FilesTab engine={engine} projectId={projectId} tabs={tabs} onOpenFile={onOpenFile} seq={s.seq} />;
}

function FilesTab({ engine, projectId, tabs, onOpenFile, seq }: {
  engine: Engine; projectId: string; tabs: JSX.Element; onOpenFile: (items: ViewerItem[], index: number) => void; seq: number;
}) {
  const [files, setFiles] = useState<ProjectFile[] | null>(null);
  const [problem, setProblem] = useState('');
  useEffect(() => { engine.files(projectId).then(r => setFiles(r.attachments)).catch(e => setProblem(e instanceof Error ? e.message : 'Could not load files')); }, [projectId, Math.floor(seq / 20)]);
  const items: ViewerItem[] = (files ?? []).map(f => ({ attachment: f, messageId: f.messageId, channelId: f.channelId, at: f.at, authorName: f.authorName }));
  const images = items.filter(x => x.attachment.kind === 'image');
  const others = items.filter(x => x.attachment.kind !== 'image');
  return <aside class="right" aria-label="Project files"><div class="rh">Files {tabs}</div><div class="rb">
    {problem && <p class="send-error">{problem}</p>}
    {files === null && !problem && <p class="muted">Loading…</p>}
    {files?.length === 0 && <p class="muted">No files yet. Paste, drop or use + in the chat. Agents attach their outputs here too.</p>}
    {images.length > 0 && <><div class="lbl"><span>Images</span><span>{images.length}</span></div>
      <div class="files-grid">{images.map(x => <button type="button" title={x.attachment.name} onClick={() => onOpenFile(items, items.indexOf(x))}><img src={x.attachment.url} alt={x.attachment.name} /></button>)}</div></>}
    {others.length > 0 && <><div class="lbl"><span>Files</span><span>{others.length}</span></div>
      {others.map(x => <button type="button" class="file-row" onClick={() => onOpenFile(items, items.indexOf(x))}><b>{x.attachment.kind.toUpperCase()}</b> {x.attachment.name}<span class="muted" style="margin-left:auto">{x.authorName}</span></button>)}</>}
  </div></aside>;
}

function FolderLine({ path, label }: { path: string; label: string }) {
  const [copied, setCopied] = useState(false);
  return <div class="folder-line">
    <div class="lbl"><span>{label}</span></div>
    <button type="button" class="folder-path" title={`${path}\nClick to copy`} onClick={() => {
      void navigator.clipboard?.writeText(path).then(() => { setCopied(true); setTimeout(() => setCopied(false), 1200); });
    }}><code>{tildeHome(path)}</code><span class="muted">{copied ? 'Copied' : 'Copy'}</span></button>
  </div>;
}

/** What needs a look comes first, what is over last. */
const partOrder: Part['status'][] = ['blocked', 'running', 'queued', 'merged', 'cancelled'];

function ProjectLive({ s, projectId, onOpenPart, tabs }: { s: Snapshot; projectId: string; onOpenPart: (id: string) => void; tabs?: JSX.Element }) {
  const p = s.projects.find(x => x.id === projectId)!;
  const ms = s.milestones.filter(m => m.projectId === projectId && m.state !== 'dropped').sort((a, b) => a.index - b.index);
  const active = ms.find(m => m.state === 'current')?.index ?? p.milestone?.index;
  const parts = s.parts.filter(x => x.projectId === projectId && (!x.milestone || x.milestone === active))
    .sort((a, b) => partOrder.indexOf(a.status) - partOrder.indexOf(b.status));
  const members = s.members.filter(m => m.projectId === projectId && (m.kind === 'lead' || m.state !== 'offline'));
  const done = ms.filter(m => m.state === 'done').length;
  const count = (st: string) => parts.filter(x => x.status === st).length;
  const current = useRef<HTMLDivElement>(null);
  // The list of milestones opens at the current one, with the one before it.
  useEffect(() => { const row = current.current, list = row?.parentElement; if (row && list) list.scrollTop = row.offsetTop - list.offsetTop - 30; }, [projectId, active]);
  return (
    <aside class="right" aria-label="Project live status"><div class="rh">Live {p.rev > 0 && <span class="pill acc">rev {p.rev}</span>}{tabs}</div><div class="rb">
      <p class="pm"><span class={`dot ${projectDot(p.status)}`}></span> {p.statusText}</p>
      {p.detail && <details class="sys-detail"><summary>Details</summary><pre>{p.detail}</pre></details>}
      {p.folders.map((f, i) => <FolderLine key={f.id} path={f.path} label={p.folders.length === 1 ? 'Folder' : i === 0 ? `${f.name} (main folder)` : f.name} />)}
      {ms.length > 0 && <>
        <div class="lbl"><span>Milestones</span><span>{done} / {ms.length}</span></div>
        <div class="ms long">{ms.map(m => <div class="r" ref={m.state === 'current' ? current : undefined} style={m.state === 'next' ? 'color:var(--tx3)' : ''}><span class={`ck ${m.state === 'done' ? 'y' : m.state === 'current' ? 'c' : 'n'}`}>{m.state === 'done' ? '✓' : ''}</span>{m.state === 'current' ? <b style="color:var(--tx0)">M{m.index} {m.title}</b> : `M${m.index} ${m.title}`}</div>)}</div>
        <div class="bar"><i style={`width:${Math.min(100, Math.round((done + (active && done < ms.length && parts.length ? count('merged') / parts.length : 0)) / ms.length * 100))}%`}></i></div>
      </>}
      {parts.length > 0 && <>
        <div class="lbl"><span>Parts</span><span>{count('merged')} of {parts.length} done</span></div>
        <p class="pm">Finished parts are delivered together when the milestone is ready.</p>
        <div class="long most">{parts.map(x => {
          const thread = s.channels.find(channel => channel.kind === 'thread' && channel.partId === x.id);
          const agent = [x.folder && `in ${x.folder}`, x.worker, modelLine(x, s.settings.providers)].filter(Boolean).join(', ');
          return <div key={x.id} class="part" data-part-status={x.status}>
            <div class="pt"><span class={`dot ${dotFor(x.status)}`}></span>
              {thread ? <button class="part-link part-title" type="button" aria-label={`Open thread: ${x.title}`} onClick={() => onOpenPart(x.id)}>{x.title}</button> : <span class="part-title">{fmt(x.title)}</span>}
              <span class={`pill ${partPill(x.status)}`}>{partLabel(x.status)}</span>
            </div>
            {agent && <div class="pm">{agent}</div>}
            {thread && s.activity[thread.id] && <div class="pm part-now"><Doing activity={s.activity[thread.id]} beside={x.worker} /></div>}
            {x.note && <div class="pm part-note" title={x.note}>{fmt(x.note)}</div>}
          </div>;
        })}</div>
      </>}
      <Slots s={s} />
      <div class="lbl"><span>Members</span></div>
      <div class="long">{members.map(m => <div key={m.id} class="member"><div class={`av ${m.kind === 'lead' ? 'lead' : 'w'}`}>{m.name[0] + m.name.replace(/\D/g, '')}<span class="pres" style={`background:${m.state === 'running' ? 'var(--acc)' : 'var(--tx3)'}`}></span></div>
        <div><div class="nm2">{m.name}{m.kind === 'worker' && m.doing && <span class="doing">: {m.doing}</span>}</div>
          <div class="ms2"><span>{modelLine(m, s.settings.providers)}</span> <span class={m.state}>{m.state}</span></div></div></div>)}</div>
    </div></aside>
  );
}
