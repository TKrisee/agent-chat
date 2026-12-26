import { useEffect, useRef, useState } from 'preact/hooks';
import { Select } from './Select';
import type { Attachment, Engine, SearchHit, Snapshot } from '../contract';
import { bytes, time } from './format';
import { Markdown } from './Markdown';

export function SearchOverlay({ s, engine, projectId, onClose, go }: {
  s: Snapshot; engine: Engine; projectId?: string; onClose: () => void; go: (channelId: string, messageId?: string, threadOf?: string) => void;
}) {
  const [q, setQ] = useState('');
  const [scope, setScope] = useState(projectId ?? '');
  const [hits, setHits] = useState<SearchHit[]>([]);
  const [next, setNext] = useState<string | undefined>();
  const [state, setState] = useState('');
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => { input.current?.focus(); }, []);
  useEffect(() => {
    if (q.trim().length < 2) { setHits([]); setState(''); return; }
    const timer = setTimeout(() => {
      setState('Searching…');
      engine.search(q.trim(), scope || undefined)
        .then(r => { setHits(r.hits); setNext(r.nextBefore); setState(r.hits.length ? '' : 'No matches'); })
        .catch(e => setState(e instanceof Error ? e.message : 'Search failed'));
    }, 200);
    return () => clearTimeout(timer);
  }, [q, scope]);
  const more = () => engine.search(q.trim(), scope || undefined, next).then(r => { setHits(h => [...h, ...r.hits]); setNext(r.nextBefore); });
  const where = (h: SearchHit) => s.projects.find(p => p.id === h.projectId)?.name ?? 'Shop';
  const mark = (text: string) => {
    const i = text.toLowerCase().indexOf(q.trim().toLowerCase());
    return i < 0 ? text : <>{text.slice(0, i)}<span class="match">{text.slice(i, i + q.trim().length)}</span>{text.slice(i + q.trim().length)}</>;
  };
  return <div class="search-overlay" onClick={onClose} onKeyDown={e => e.key === 'Escape' && onClose()}>
    <div class="search-box" onClick={e => e.stopPropagation()}>
      <div class="searchinput"><span>⌕</span><input ref={input} value={q} placeholder="Search messages, cards, files and commits" onInput={e => setQ((e.target as HTMLInputElement).value)} />
        <Select class="sel-scope" label="Search in" value={scope} options={[{ value: '', label: 'All projects' }, ...s.projects.map(p => ({ value: p.id, label: p.name }))]} onChange={setScope} /></div>
      {state && <p class="muted">{state}</p>}
      <div class="list">{hits.map(h => <button type="button" class="record" onClick={() => { onClose(); go(h.channelId, h.messageId, h.threadOf); }}>
        <div class="top"><strong>{where(h)}</strong><span>{h.kind}</span>{h.file && <code>{h.file}</code>}{h.commit && <code>{h.commit.slice(0, 7)}</code>}<span style="margin-left:auto">{time(h.at)}</span></div>
        <div>{mark(h.snippet)}</div></button>)}
        {next && <button type="button" class="bt" onClick={() => void more()}>More results</button>}</div>
    </div>
  </div>;
}

export interface ViewerItem { attachment: Attachment; messageId: string; channelId: string; at: string; authorName: string }

/** The list that the viewer's items are a page of: `first` is the place of the first one, and `at` hears which one is shown. */
export interface ViewerList {
  first: number; total: number; at: (place: number) => void;
  load: (offset: number, limit: number) => Promise<{ items: ViewerItem[]; total: number }>;
}

export function Viewer({ items: opened, index, list, onClose, onJump }: {
  items: ViewerItem[]; index: number; list?: ViewerList; onClose: () => void; onJump: (item: ViewerItem) => void;
}) {
  const [view, setView] = useState({ items: opened, i: index, first: list?.first ?? 0, total: list?.total ?? opened.length });
  const { items, i, first, total } = view;
  const [failed, setFailed] = useState(false);
  const wish = useRef(0); // a step onto an item that is still being loaded
  const setI = (to: number) => { wish.current = 0; setView(v => ({ ...v, i: to })); };
  const go = (by: number) => {
    if (items[i + by]) return setI(i + by);
    wish.current = by; setFailed(false);
  };
  // The strip shows six on each side. When fewer are left on one, the list's next ones are loaded there.
  const older = i > items.length - 8 && first + items.length < total, newer = i < 7 && first > 0;
  useEffect(() => {
    if (!list || failed || !older && !newer) return;
    let current = true;
    const from = older ? first + items.length : Math.max(0, first - 24);
    list.load(from, older ? 24 : first - from).then(got => {
      if (!current) return;
      if (got.total !== total) return setView(v => ({ ...v, first: Math.max(0, first + got.total - total), total: got.total })); // new files came first: ask again
      const more = got.items.filter(x => !items.some(y => y.attachment.id === x.attachment.id));
      const all = older ? [...items, ...more] : [...more, ...items], by = wish.current;
      wish.current = 0;
      setView(v => ({ items: all, i: Math.max(0, Math.min(all.length - 1, v.i + by + (older ? 0 : more.length))), first: older ? first : from, total }));
    }).catch(() => { if (current) setFailed(true); }); // the next press asks again
    return () => { current = false; };
  }, [older, newer, first, items.length, total, failed]);
  useEffect(() => { list?.at(first + i); }, [first + i]);
  const [zoom, setZoom] = useState(false);
  const [text, setText] = useState<string | null>(null);
  const item = items[i];
  const a = item?.attachment;
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
      if (e.target instanceof HTMLMediaElement) return; // the arrows seek there
      if (e.key === 'ArrowRight') go(1);
      if (e.key === 'ArrowLeft') go(-1);
    };
    window.addEventListener('keydown', key);
    return () => window.removeEventListener('keydown', key);
  }, [items, i]);
  useEffect(() => {
    setText(null); setZoom(false);
    if (!a || (a.kind !== 'text' && a.kind !== 'csv' && a.kind !== 'code')) return;
    // A response for a file the viewer has moved away from is dropped, and its request cancelled.
    let current = true;
    const abort = new AbortController();
    fetch(a.url, { signal: abort.signal }).then(r => r.text())
      .then(t => { if (current) setText(t.slice(0, 200_000)); })
      .catch(() => { if (current) setText('Could not load the file.'); });
    return () => { current = false; abort.abort(); };
  }, [a?.id]);
  if (!a) return null;
  return <div class="viewer" role="dialog" aria-label={a.name}>
    <div class="vt"><div><div class="fn">{a.name}</div><div class="meta">{item.authorName}, {time(item.at)}, {bytes(a.size)}</div></div>
      <div class="acts">
        {a.kind === 'image' && <button type="button" onClick={() => setZoom(!zoom)}>{zoom ? 'Fit' : '100 %'}</button>}
        <a download={a.name} href={`${a.url}?download=1`}>Download</a>
        <button type="button" aria-label="Close" onClick={onClose}>✕</button></div></div>
    <div class="stage">
      {first + i > 0 && <button type="button" class="nav" style="left:20px" aria-label="Previous" onClick={() => go(-1)}>‹</button>}
      {a.kind === 'image' ? (zoom
        ? <div class="pan" tabIndex={0}><img src={a.url} alt={a.name} onLoad={e => {
          const pan = e.currentTarget.parentElement!;
          pan.scrollTo((pan.scrollWidth - pan.clientWidth) / 2, (pan.scrollHeight - pan.clientHeight) / 2);
        }} /></div>
        : <img src={a.url} alt={a.name} />)
        : a.kind === 'video' ? <video key={a.id} src={a.url} controls autoPlay playsInline aria-label={a.name} />
        : a.kind === 'audio' ? <audio key={a.id} src={a.url} controls autoPlay aria-label={a.name} />
        : a.kind === 'pdf' ? <iframe src={a.url} title={a.name} />
        : text !== null ? (/\.(md|markdown)$/i.test(a.name) ? <div class="md-doc"><Markdown text={text} /></div> : <pre>{text}</pre>)
        : <div class="card" style="max-width:420px"><div class="ct">{a.name}</div><p>No preview for this file type. Download it to open it in its own app.</p></div>}
      {first + i < total - 1 && <button type="button" class="nav" style="right:20px" aria-label="Next" onClick={() => go(1)}>›</button>}
    </div>
    <div class="cap">{first + i + 1} of {total}. <button type="button" class="link-btn" style="color:var(--acc)" onClick={() => { onJump(item); onClose(); }}>Jump to message</button></div>
    <div class="strip">{items.slice(Math.max(0, i - 6), i + 7).map(x => { const k = items.indexOf(x); return <button type="button" class={`th${k === i ? ' on' : ''}`} onClick={() => setI(k)}>
      {x.attachment.kind === 'image' ? <img src={x.attachment.url} alt="" /> : x.attachment.kind.toUpperCase()}</button>; })}</div>
  </div>;
}
