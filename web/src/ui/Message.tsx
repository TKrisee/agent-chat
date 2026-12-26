import { useEffect, useMemo, useRef, useState } from 'preact/hooks';
import { Icon } from './icons';
import { EmojiPicker } from './EmojiPicker';
import { FirstPicture } from './FirstPicture';
import type { Message as M, Card, ChannelKind, Engine, Project } from '../contract';
import { bytes, fmt, partLabel, partPill, time } from './format';
import { Markdown, isBlock } from './Markdown';
import { changedFiles, grantCard, startLines } from './cards';
import { withDay } from './when';

const avClass = (k: M['author']['kind']) => k === 'operator' ? 'op' : k === 'lead' ? 'lead' : k === 'intake' ? 'in' : k === 'worker' ? 'w' : 'sysav';
const avText = (m: M, me: string) => m.author.kind === 'operator' ? me : m.author.kind === 'intake' ? 'IN' : m.author.kind === 'worker' ? 'W' + m.author.name.replace(/\D/g, '') : m.author.kind === 'app' ? 'A' : m.author.name[0];

export const isGrant = (m: M) => grantCard(m.card);

export const presses: Record<string, string> = { stop: 'Stopping…', pause: 'Pausing…', resume: 'Resuming…', remove: 'Removing the project…' };
/** What a press on Stop, Pause, Resume or Remove is doing. The app's own line says how it went, so the press has no row. */
export const pressed = (m?: M) => m?.author.kind === 'operator' && m.action ? presses[m.action.kind] : undefined;

/** Whether the chat shows the message. What the operator pressed or chose on a card shows on that card only; what they typed is a message. */
export const hasRow = (m: M) => !pressed(m) && !m.action?.optionId;
export const isWritten = (m: M) => m.author.kind === 'operator' && hasRow(m);

function displayText(m: M) {
  // A question card's title already shows the question; don't repeat it above.
  return m.card?.type === 'question' && m.text.trim() === m.card.question.trim() ? '' : m.text;
}

// System rows: one text block (never split by the row's flex layout). A "Label: <markdown>" row such as
// the pinned project brief shows the label in bold and the rest as Markdown.
function SysText({ text, onChannel }: { text: string; onChannel: (s: string) => void }) {
  const labelled = /^([A-Z][\w ]{0,30}):[ \t]+([\s\S]*)$/.exec(text);
  const body = labelled ? labelled[2] : text;
  if (!isBlock(body) && !/^\s{0,3}#{1,6}\s/.test(body)) return <div class="sys-text">{fmt(text, onChannel)}</div>;
  return <div class="sys-text">{labelled && <b class="sys-label">{labelled[1]}</b>}<Markdown text={body} chat onChannel={onChannel} /></div>;
}

/** What the operator pressed on a card, until the app has done it and the card says so itself. */
const Received = ({ c, text }: { c: Extract<Card, { type: 'question' }>; text: string }) =>
  <div class="note grant-sent" role="status" style="margin-top:8px">{c.start ? 'Starting…' : `Saving: ${text}…`}</div>;

/** The buttons of a question. A press counts at once: the pressed one shows
 * that it is being saved and none takes another press, until the updated card
 * shows the answer. A failed save restores them.
 * A grant needs the operator's own press, so no button is preselected and
 * typed replies aren't offered. Each button's consequence stays visible
 * rather than in a hover title. */
function AnswerRow({ c, onAnswer, onChooseFolder, typed }: { c: Extract<Card, { type: 'question' }>; onAnswer: (optionId?: string) => void | Promise<unknown>; onChooseFolder?: () => void; typed?: boolean }) {
  const [sent, setSent] = useState<string>();
  const press = (id: string) => { setSent(id); Promise.resolve(onAnswer(id)).catch(() => setSent(undefined)); };
  const grant = grantCard(c);
  return <div class={`answer-row${grant ? ' grant' : ''}`}>
    {onChooseFolder && <button type="button" class="btn pri" disabled={Boolean(sent)} onClick={onChooseFolder}>Choose folder</button>}
    {c.options?.map(o => <button key={o.id} type="button" class={`btn${c.start ? ' pri' : ''}`} aria-busy={sent === o.id} disabled={Boolean(sent)} onClick={() => press(o.id)}>{sent === o.id && <i class="spin"></i>}{o.label}</button>)}
    {typed && <button type="button" class="btn" disabled={Boolean(sent)} onClick={() => onAnswer()}>{c.options?.length ? 'Tell me in your own words' : 'Answer'}</button>}
    {c.start && <span class="muted grant-hint">or just write what I got wrong</span>}
    {grant && c.options?.some(o => o.detail) && <ul class="grant-details">{c.options.filter(o => o.detail).map(o => <li key={o.id}><b>{o.label}:</b> {o.detail}</li>)}</ul>}
  </div>;
}

/** The card a project starts with. Nothing is built until the operator presses Start. */
function StartCardView({ c, start, project, onChannel, onAnswer, onChooseFolder, received }: {
  c: Extract<Card, { type: 'question' }>; start: NonNullable<Extract<Card, { type: 'question' }>['start']>; project?: Project; received?: string;
  onChannel: (s: string) => void; onAnswer: (optionId?: string) => void | Promise<unknown>; onChooseFolder?: () => void;
}) {
  const open = !c.answered;
  return <div class={`card start-card ${open ? 'men' : c.answerMessageId ? 'ok' : 'old'}`}><div class="ct">Here's what I understood</div>
    <p>{fmt(c.question, onChannel)}</p>
    {startLines(start).map(line => <p key={line.label}><b>{line.label}:</b> {fmt(line.text, onChannel)}</p>)}
    {open && project && <p><b>{project.createdFolder ? 'Where it goes' : 'Where it is'}:</b> <code>{project.folders.map(f => f.path).join(', ')}</code>
      {project.createdFolder && !received && onChooseFolder && <> <button type="button" class="btn" onClick={onChooseFolder}>Change</button></>}</p>}
    {open ? received ? <Received c={c} text={received} /> : <AnswerRow c={c} onAnswer={onAnswer} /> : <div class="note">{c.answerMessageId ? '✓ Started' : c.answered}</div>}
  </div>;
}

function CardView({ c, onChannel, onAnswer, onChooseFolder, onOpenPart, onLaunch, launch, received, project }: {
  received?: string; project?: Project;
  c: Card; onChannel: (s: string) => void; onAnswer: (optionId?: string) => void | Promise<unknown>; onChooseFolder?: () => void;
  onOpenPart?: (id: string) => (() => void) | undefined; onLaunch?: () => void; launch?: Project['launch'];
}) {
  switch (c.type) {
    case 'plan': return (
      <div class="card info"><div class="ct">The plan</div>
        <div class="steps">{c.parts.map(p => {
          const open = onOpenPart?.(p.id);
          return <div key={p.id} class="s"><span class={`pill ${partPill(p.status)}`}>{partLabel(p.status)}</span>
            {open ? <button class="part-link" type="button" aria-label={`Open thread: ${p.title}`} onClick={open}>{p.title}</button> : fmt(p.title, onChannel)}
          </div>;
        })}</div>
      </div>);
    case 'replan': return (
      <div class="card"><div class="ct">The plan changed</div>
        <div class="kv">{([['New or redone', c.added], ['Dropped', c.cancelled], ['Goes on', c.kept.length > 3 ? [`${c.kept.length} other parts`] : c.kept]] as const).map(([label, parts]) => parts.length > 0 && <><span class="k">{label}</span><span>{parts.join(', ')}</span></>)}</div>
      </div>);
    case 'question': {
      if (c.start) return <StartCardView c={c} start={c.start} project={project} onChannel={onChannel} onAnswer={onAnswer} onChooseFolder={onChooseFolder} received={received} />;
      const files = changedFiles(c);
      const explained = !grantCard(c) && c.options?.some(o => o.detail);
      return (
      <div class={`card ${c.blocking ? 'bad' : 'men'}`}>{isBlock(c.question) ? <Markdown text={c.question} chat onChannel={onChannel} /> : <div class="ct"><span>{fmt(c.question, onChannel)}</span></div>}
        {files.length > 0 ? <p>Files: {files.map((f, i) => <>{i > 0 && ', '}<code>{f.path}</code> {f.change}</>)}</p>
          : c.assumption && <p>{!c.blocking && 'Until you answer, I go on with this: '}{fmt(c.assumption, onChannel)}</p>}
        {!c.answered && c.setup && <ol>{c.setup.map(step => <li key={step.text} class={step.done ? 'done' : ''}>{fmt(step.text, onChannel)}{step.done && <b> ✓ Done</b>}</li>)}</ol>}
        {!c.answered && explained && <ul>{c.options?.map(o => <li key={o.id}><b>{o.label}:</b> {fmt(o.detail, onChannel)}</li>)}</ul>}
        {c.answered
          ? <div class="note" style="margin-top:8px">{c.answerMessageId && '✓ '}{fmt(c.answered, onChannel)}</div>
          : received ? <Received c={c} text={received} />
          : <AnswerRow c={c} onAnswer={onAnswer} onChooseFolder={c.folderPicker ? onChooseFolder : undefined} typed={!grantCard(c) && files.length === 0} />}
        {!c.answered && c.continuing && <p class="muted">{fmt(c.continuing, onChannel)}</p>}
      </div>);
    }
    case 'delivery': return (
      <div class="card ok"><div class="ct">{c.check?.ok && '✓ '}Milestone {c.milestone} delivered: {c.title}</div>
        {c.folders && c.folders.length > 0 && <ul class="delivery-folders">{c.folders.map(f => <li key={f.name}>
          <span class="pill ok">delivered</span> <b>{f.name}</b><code>{f.commit.slice(0, 7)}</code></li>)}</ul>}
        {c.tryIt.length > 0 && <div class="delivery-steps"><div class="lbl">What to try</div><ul>{c.tryIt.map(step => <li key={step}>{fmt(step, onChannel)}</li>)}</ul></div>}
        {onLaunch && <div class="answer-row"><button type="button" class="btn pri" onClick={onLaunch}><Icon name="play" size={14} /> Open the app</button>{launch?.command && <span class="runs">Runs: <code>{launch.command}</code></span>}{launch?.mergedCheckSkipped && <span class="skip-note" title="Each part passed its own check. No integration part checked the combined code.">merged check skipped</span>}</div>}
        <details class="card-details"><summary>Details</summary>
          <div class="kv">
            {!c.folders?.length && c.folder && <><span class="k">Folder</span><span><code>{c.folder}</code></span></>}
            {c.folders?.length ? c.folders.map(f => <><span class="k">{f.name}</span><span><code>{f.path}</code>, commit <code>{f.commit}</code></span></>)
              : <><span class="k">Commit</span><span><code>{c.commit}</code></span></>}
            {c.check && <><span class="k">Check</span><span><code>{c.check.cmd}</code></span>
              <span class="k">Result</span><span>{c.check.ok ? 'Passed' : 'Failed'}{c.check.exit !== null && c.check.exit !== undefined ? ` (exit ${c.check.exit})` : ''}</span></>}
          </div>
          {c.check?.outputTail && <div class="delivery-steps"><div class="lbl">Check output</div><pre>{c.check.outputTail}</pre></div>}
        </details>
      </div>);
    case 'check': return (
      <div class={`card ${c.ok ? 'ok' : 'bad'}`}>
        <div class="ct">{c.ok ? '✓' : '×'} Part check {c.ok ? 'passed' : 'failed'}</div>
        <div class="kv">
          <span class="k">Command</span><span><code>{c.cmd}</code></span>
          <span class="k">Exit</span><span>{c.exit ?? 'No exit status'}</span>
          {c.treeId && <><span class="k">Checked tree</span><span><code>{c.treeId}</code></span></>}
        </div>
        {c.outputTail && <pre class="check-output">{c.outputTail}</pre>}
      </div>);
  }
}

export interface MessageActions {
  /** The operator's own emojis, most used first. */
  favorites?: string[];
  onReply?: (m: M) => void;
  onReact?: (m: M, emoji: string, on: boolean) => void;
  onAnswer?: (m: M, optionId: string) => Promise<unknown>;
  /** What the operator already pressed or chose on a card, from their saved answer. */
  answerReceived?: (m: M) => string | undefined;
  onChooseFolder?: (m: M) => void;
  onEdit?: (m: M, text: string) => Promise<void>;
  onDelete?: (m: M) => void;
  onPin?: (m: M, on: boolean) => void;
  onMarkUnread?: (m: M) => void;
  onDirect?: (memberId: string) => void;
  onOpenAttachment?: (m: M, index: number) => void;
  onOpenFolder?: (m: M) => void;
  /** Opens the project's delivered app; Chat passes it to the latest delivery card only. */
  onLaunch?: () => void;
  /** What onLaunch opens or runs. */
  launch?: Project['launch'];
  /** The chat's project; its start card shows the folder. */
  project?: Project;
}

/** The actions every message list offers: answer, react, edit, delete, pin, mark unread and open attachments. Failures go to onError. */
export function messageActions(engine: Engine, markUnread: (m: M) => Promise<void>, openAttachment: (m: M, index: number) => void, onError: (error: unknown) => void): MessageActions {
  return {
    onAnswer: (m, optionId) => engine.answer(m.id, undefined, optionId).catch(error => { onError(error); throw error; }), // the card restores its buttons
    onReact: (m, emoji, on) => void engine.react(m.id, emoji, on).catch(onError),
    onEdit: (m, text) => engine.edit(m.id, text),
    onDelete: m => { if (confirm('Delete this message? Anything an agent already did with it stays done.')) void engine.remove(m.id).catch(onError); },
    onPin: (m, on) => void engine.pin(m.id, on).catch(onError),
    onMarkUnread: m => void markUnread(m).catch(onError),
    onOpenAttachment: openAttachment,
    onOpenFolder: m => void engine.openFolder(m.id).catch(onError),
  };
}

/** The emojis offered without the picker: the most used first, then common ones. */
const quick = (favorites: string[] = [], count: number) => [...new Set([...favorites, '👍', '🎉', '👀', '👎', '✅', '❌'])].slice(0, count);

function AttachmentList({ m, onOpen }: { m: M; onOpen?: (index: number) => void }) {
  if (!m.attachments.length) return null;
  const all = m.attachments.map((a, i) => ({ a, i }));
  // Several pictures and videos share one grid, where a press opens them. A single video plays in place.
  // Safari shows a video's first picture only when asked for a moment in it.
  const seen = all.filter(x => x.a.kind === 'image' || x.a.kind === 'video'), grid = seen.length > 1;
  const tiles = grid ? seen : seen.filter(x => x.a.kind === 'image');
  // Of a large collection the chat shows the first ones; the last tile leads to the rest in the viewer.
  const shown = tiles.length > 10 ? tiles.slice(0, 8) : tiles, more = tiles.length - shown.length;
  const played = all.filter(x => x.a.kind === 'audio' || (x.a.kind === 'video' && !grid));
  const others = all.filter(x => !tiles.includes(x) && !played.includes(x));
  const label = (kind: string) => kind === 'pdf' ? 'PDF' : kind === 'csv' ? 'CSV' : kind === 'archive' ? 'ZIP' : kind === 'code' ? '</>' : kind === 'text' ? 'TXT' : 'FILE';
  const cls = (kind: string) => kind === 'pdf' ? 'pdf' : kind === 'csv' ? 'csv' : kind === 'archive' ? 'zip' : 'code';
  return <>
    {tiles.length > 0 && <div class={grid ? 'att-grid' : ''}>
      {shown.map(({ a, i }, n) => {
        const rest = more > 0 && n === shown.length - 1; // it is blurred, so it counts as one of the rest
        return <button key={a.id} type="button" class={`att-img att-btn${rest ? ' att-more' : a.kind === 'video' ? ' att-video' : ''}`} title={rest ? 'Show the rest' : a.name} onClick={() => onOpen?.(i)}>
          {a.kind === 'video' ? <FirstPicture url={a.url} label={a.name} /> : <img src={a.url} alt={a.name} loading="lazy" />}
          {rest && <span>+{more + 1} more</span>}
        </button>;
      })}
    </div>}
    {played.map(({ a }) => <figure key={a.id} class="att-played">
      {a.kind === 'video' ? <video src={`${a.url}#t=0.001`} controls playsInline preload="metadata" aria-label={a.name} /> : <audio src={a.url} controls preload="metadata" aria-label={a.name} />}
      <figcaption>{a.name}, {bytes(a.size)} <a download={a.name} href={`${a.url}?download=1`}>Download</a></figcaption></figure>)}
    {others.map(({ a, i }) => <div key={a.id} class="att-file">
      <span class={`fi ${cls(a.kind)}`}>{label(a.kind)}</span>
      <div class="att-meta"><button type="button" class="fn link-btn" onClick={() => onOpen?.(i)}>{a.name}</button>
        <div class="fs">{bytes(a.size)}</div></div>
      <span class="fa"><a download={a.name} href={`${a.url}?download=1`} title="Download" aria-label={`Download ${a.name}`}>⤓</a></span>
    </div>)}
  </>;
}

function Menu({ m, mine, agentMemberId, actions, anchor, close, onOpenThread, onEdit, onPicker, react }: {
  m: M; mine: boolean; agentMemberId?: string; actions: MessageActions; anchor: DOMRect; close: () => void;
  onOpenThread?: () => void; onEdit?: () => void; onPicker?: () => void; react: (emoji: string) => void;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null);
  // Fixed position next to the ⋯ button, flipped to stay inside the window (the chat list clips absolute menus).
  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const h = el.offsetHeight, w = el.offsetWidth;
    const below = anchor.bottom + 6, above = anchor.top - 6 - h;
    const top = below + h <= window.innerHeight - 8 ? below : Math.max(8, above);
    setPos({ top, left: Math.max(8, Math.min(anchor.right - w, window.innerWidth - w - 8)) });
  }, [anchor]);
  useEffect(() => {
    const down = (e: MouseEvent) => { if (box.current && !box.current.contains(e.target as Node)) close(); };
    const key = (e: KeyboardEvent) => { if (e.key === 'Escape') close(); };
    const t = setTimeout(() => window.addEventListener('mousedown', down));
    window.addEventListener('keydown', key);
    window.addEventListener('resize', close);
    return () => { clearTimeout(t); window.removeEventListener('mousedown', down); window.removeEventListener('keydown', key); window.removeEventListener('resize', close); };
  }, []);
  const own = m.reactions.filter(r => !r.by);
  const item = (ico: string, label: string, run: (() => void) | undefined, danger?: boolean) => run &&
    <button type="button" role="menuitem" class={`mi${danger ? ' danger' : ''}`} onClick={() => { close(); run(); }}><Icon name={ico} />{label}</button>;
  const link = `${location.origin}${location.pathname}?c=${encodeURIComponent(m.channelId)}${m.threadOf ? `&part=${encodeURIComponent(m.threadOf)}` : ''}#m=${m.id}`;
  return <div ref={box} class="menu msg-menu" role="menu" style={pos ? `top:${pos.top}px;left:${pos.left}px` : 'visibility:hidden;top:0;left:0'}>
    {actions.onReact && <div class="menu-quick">{quick(actions.favorites, 6).map(e => <button type="button" class="ib" aria-label={`React ${e}`} onClick={() => { close(); react(e); }}>{e}</button>)}</div>}
    {item('smile', 'Add reaction', actions.onReact && onPicker)}
    <div class="sep"></div>
    {item('reply', 'Reply', actions.onReply && (() => actions.onReply!(m)))}
    {item('mail', `Message ${m.author.name} directly`, agentMemberId && actions.onDirect ? () => actions.onDirect!(agentMemberId) : undefined)}
    {item('thread', 'Open thread', onOpenThread)}
    <div class="sep"></div>
    {item('pin', m.pinned ? 'Unpin message' : 'Pin message', actions.onPin && (() => actions.onPin!(m, !m.pinned)))}
    {item('unread', 'Mark unread', actions.onMarkUnread && (() => actions.onMarkUnread!(m)))}
    {item('link', 'Copy message link', () => void navigator.clipboard?.writeText(link))}
    {item('copy', 'Copy text', m.text ? () => void navigator.clipboard?.writeText(m.text) : undefined)}
    {(mine || own.length > 0) && <div class="sep"></div>}
    {own.length > 0 && actions.onReact && item('smile', 'Remove my reactions', () => own.forEach(r => actions.onReact!(m, r.emoji, false)), true)}
    {mine && item('edit', 'Edit message', onEdit)}
    {mine && item('trash', 'Delete message', actions.onDelete && (() => actions.onDelete!(m)), true)}
  </div>;
}

/** The text is read as Markdown once and drawn again only when the message changes, which keeps a long chat quick. */
function MessageText({ m, onChannel }: { m: M; onChannel: (s: string) => void }) {
  const latest = useRef(onChannel);
  latest.current = onChannel;
  return useMemo(() => messageText(m, slug => latest.current(slug)), [m]);
}

function messageText(m: M, onChannel: (s: string) => void) {
  const text = displayText(m);
  if (!text && !m.skill) return null;
  const block = isBlock(text);
  return <div class="tx">{m.skill && <span class="skill-chip" title="Skill command">/{m.skill}</span>}{m.skill && text && !block ? ' ' : ''}
    {block ? <Markdown text={text} chat onChannel={onChannel} /> : fmt(text, onChannel)}{m.edited && <span class="edited">(edited)</span>}</div>;
}

/** Files that were sent before, together, to pass on to others. */
function Collection({ m, actions }: { m: M; actions: MessageActions }) {
  return <>
    <AttachmentList m={m} onOpen={actions.onOpenAttachment && (i => actions.onOpenAttachment!(m, i))} />
    <p class="att-all"><a class="btn" download="" href={`/api/messages/${m.id}/collection`}>Download all as zip</a>
      <span class="muted">{m.attachments.length === 1 ? '1 file' : `${m.attachments.length} files`}, {bytes(m.attachments.reduce((sum, a) => sum + a.size, 0))}</span></p>
  </>;
}

/** The files, the card and the details that come with a message. */
function Enclosed({ m, actions, onChannel, onOpenPart }: { m: M; actions: MessageActions; onChannel: (s: string) => void; onOpenPart?: (partId: string) => (() => void) | undefined }) {
  return <>
    <AttachmentList m={m} onOpen={actions.onOpenAttachment && (i => actions.onOpenAttachment!(m, i))} />
    {m.collection && <Collection m={{ ...m, attachments: m.collection }} actions={actions} />}
    {m.card && <CardView c={m.card} onChannel={onChannel} onAnswer={optionId => optionId ? actions.onAnswer?.(m, optionId) : actions.onReply?.(m)} onChooseFolder={actions.onChooseFolder && (() => actions.onChooseFolder?.(m))} onOpenPart={onOpenPart} onLaunch={m.card.type === 'delivery' ? actions.onLaunch : undefined} launch={actions.launch} project={actions.project} received={actions.answerReceived?.(m)} />}
    {m.detail && <details class="sys-detail"><summary>Details</summary><pre>{m.detail}</pre></details>}
  </>;
}

/** A pinned message in the list of pins: the whole message, with its pictures, videos and card. */
export function PinnedMessage({ m, me, actions, onChannel, onOpenPart, onJump }: {
  m: M; me: string; actions: MessageActions; onChannel: (s: string) => void; onOpenPart: (partId: string) => (() => void) | undefined; onJump: () => Promise<void>;
}) {
  const [jumping, setJumping] = useState(false);
  return <article class="pin">
    <div class={`av ${avClass(m.author.kind)}`}>{avText(m, me)}</div>
    <div class="mb">
      <div class="mh"><span class="n">{m.author.name}</span><span class="tm">{withDay(m.at)}</span></div>
      <MessageText m={m} onChannel={onChannel} />
      <Enclosed m={m} actions={actions} onChannel={onChannel} onOpenPart={onOpenPart} />
    </div>
    <div class="pin-do"><button type="button" class="btn" aria-busy={jumping} disabled={jumping} onClick={() => { setJumping(true); void onJump(); }}>{jumping && <i class="spin"></i>} Jump</button>
      <button type="button" class="x" title="Unpin" aria-label="Unpin" onClick={() => actions.onPin?.(m, false)}>✕</button></div>
  </article>;
}

export function MessageView({ m, me, onChannel, onOpenChannel, linkedKind, onOpenPart, onJump, replying, actions = {}, agentMemberId, recipientName }: {
  m: M; me: string; onChannel: (s: string) => void; onOpenChannel?: (id: string) => void; linkedKind?: ChannelKind;
  onOpenPart?: (partId: string) => (() => void) | undefined; onJump: (id: string) => void;
  replying?: boolean; actions?: MessageActions; agentMemberId?: string; recipientName?: string;
}) {
  const [menu, setMenu] = useState<DOMRect | null>(null);
  const [picker, setPicker] = useState<DOMRect | null>(null);
  const [editing, setEditing] = useState<string | null>(null);
  const [editError, setEditError] = useState('');
  if (m.kind === 'app') return (
    <div class="sys" id={`msg-${m.id}`} data-message-kind={m.kind}><span class="si">⚙</span>
      <div class="st"><SysText text={m.text} onChannel={onChannel} />
        {m.folder && <p class="att-all"><button type="button" class="btn pri" onClick={() => actions.onOpenFolder?.(m)}>Open the folder</button></p>}
        {m.detail && <details class="sys-detail"><summary>Details</summary><pre>{m.detail}</pre></details>}</div>
      <span class="sys-act">{m.projectChannelId && onOpenChannel && (() => {
        const label = linkedKind === 'thread' ? 'Open part thread' : 'Open project';
        return <button class="tb" type="button" aria-label={label} title={label} onClick={() => onOpenChannel(m.projectChannelId!)}><Icon name={linkedKind === 'thread' ? 'thread' : 'open'} /></button>;
      })()}</span>
      <span class="tm">{time(m.at)}</span></div>
  );
  if (m.deleted) return (
    <div class="m deleted" id={`msg-${m.id}`}><div class={`av ${avClass(m.author.kind)}`}>{avText(m, me)}</div>
      <div class="mb"><div class="mh"><span class="n">{m.author.name}</span><span class="tm">{time(m.at)}</span></div>
        <div class="tx gone">Message deleted{m.edited?.consumedBefore ? ' (An agent had already read it. Anything already done stays done.)' : ''}</div></div></div>
  );
  const mine = m.author.kind === 'operator';
  const answersMe = !mine && !m.targetMemberId && m.replyTo?.authorKind === 'operator';
  const cls = ['m', m.replyTo ? 'rep' : '', m.mentionsMe || answersMe ? 'hl' : '', replying ? 'replying' : '', m.pinned ? 'pinned' : ''].filter(Boolean).join(' ');
  const openThread = m.threadOf ? onOpenPart?.(m.threadOf) : undefined;
  const react = (emoji: string) => actions.onReact?.(m, emoji, !m.reactions.some(r => r.emoji === emoji && !r.by));
  const addReaction = {
    title: 'Add reaction', 'aria-label': 'Add reaction', 'aria-haspopup': 'dialog' as const, 'aria-expanded': Boolean(picker),
    onMouseDown: (e: MouseEvent) => { if (picker) e.stopPropagation(); },
    onClick: (e: MouseEvent) => { const r = (e.currentTarget as HTMLElement).getBoundingClientRect(); setPicker(picker ? null : r); setMenu(null); },
  };
  const saveEdit = async () => {
    const next = editing?.trim();
    if (!next || next === m.text) { setEditing(null); return; }
    try { await actions.onEdit?.(m, next); setEditing(null); setEditError(''); }
    catch (error) { setEditError(error instanceof Error ? error.message : 'Could not save the edit'); }
  };
  return (
    <div class={cls} id={`msg-${m.id}`} data-message-kind={m.kind}>
      <div class={`av ${avClass(m.author.kind)}`}>{avText(m, me)}</div>
      <div class="mb">
        {m.replyTo && (
          <div class="rp" onClick={() => onJump(m.replyTo!.messageId)}>
            <span class={`av ${avClass(m.replyTo.authorKind)}`}>{m.replyTo.authorKind === 'operator' ? me : m.replyTo.authorName[0]}</span>
            <b>{m.ping ? '@' : ''}{m.replyTo.authorName}</b><span class="rt">{m.replyTo.excerpt.replace(/\*\*|`/g, '')}</span>
            {m.replyTo.hasAttachment && <span class="rimg">🖼</span>}
          </div>)}
        <div class="mh"><span class="n">{m.author.name}{recipientName && <> → {recipientName}</>}</span>{m.author.kind !== 'operator' && m.author.kind !== 'app' && <span class="tag">agent</span>}
          {m.pinned && <span class="pin-mark" title="Pinned">📌</span>}
          <span class="tm">{time(m.at)}</span></div>
        {editing !== null
          ? <form class="edit-box" onSubmit={e => { e.preventDefault(); void saveEdit(); }}>
              <textarea value={editing} rows={Math.min(8, editing.split('\n').length + 1)} autoFocus
                onInput={e => setEditing((e.target as HTMLTextAreaElement).value)}
                onKeyDown={e => { if (e.key === 'Escape') setEditing(null); if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); void saveEdit(); } }} />
              <div class="edit-hint">Esc to cancel, Enter to save.{m.waiting ? '' : ' An agent may already have acted on the original.'}</div>
              {editError && <div class="send-error" role="alert">{editError}</div>}
            </form>
          : <MessageText m={m} onChannel={onChannel} />}
        {m.edited?.consumedBefore && editing === null && <div class="note">The agent had already read the original. Your edit goes to its next turn. Anything already done stays done.</div>}
        <Enclosed m={m} actions={actions} onChannel={onChannel} onOpenPart={onOpenPart} />
        {m.waiting && <div class="note waiting">Waiting for {recipientName ?? 'the Lead'}</div>}
        {m.reactions.length > 0 && <div class="reacts">{[...new Set(m.reactions.map(r => r.emoji))].map(emoji => {
          const by = new Set(m.reactions.filter(r => r.emoji === emoji).map(r => r.by ?? 'You'));
          const who = `Reacted by ${new Intl.ListFormat('en').format([...by].map(name => name === 'You' ? 'you' : name))}`;
          return <button type="button" class={`react${by.has('You') ? ' mine' : ''}`} aria-label={`${emoji} ${who}`} onClick={() => react(emoji)}>
            {emoji}<b>{by.size}</b><span class="react-who"><i>{emoji}</i>{who}</span></button>;
        })}{actions.onReact && <button type="button" class="react add" {...addReaction}><Icon name="smile" /></button>}</div>}
      </div>
      {editing === null && <div class={`tools-h${menu || picker ? ' open' : ''}`}>
        {actions.onReact && <span class="quick">{quick(actions.favorites, 3).map(e => <button type="button" class="ib" aria-label={`React ${e}`} onClick={() => react(e)}>{e}</button>)}</span>}
        {actions.onReact && <button type="button" class="ib" {...addReaction}><Icon name="smile" /></button>}
        {actions.onReply && <button type="button" class="ib" title="Reply" aria-label="Reply" onClick={() => actions.onReply!(m)}><Icon name="reply" /></button>}
        {openThread && <button type="button" class="ib" title="Open thread" aria-label="Open thread" onClick={openThread}><Icon name="thread" /></button>}
        {mine && actions.onEdit && m.text && <button type="button" class="ib" title="Edit" aria-label="Edit" onClick={() => setEditing(m.text)}><Icon name="edit" /></button>}
        <button type="button" class="ib" title="More" aria-label="More" aria-haspopup="menu" aria-expanded={Boolean(menu)}
          onClick={e => { const r = (e.currentTarget as HTMLElement).getBoundingClientRect(); setMenu(menu ? null : r); setPicker(null); }}><Icon name="more" /></button>
        {menu && <Menu m={m} mine={mine} agentMemberId={agentMemberId} actions={actions} anchor={menu} close={() => setMenu(null)} onOpenThread={openThread}
          onEdit={actions.onEdit && m.text ? () => setEditing(m.text) : undefined} onPicker={() => setPicker(menu)} react={react} />}
        {picker && <EmojiPicker anchor={picker} onClose={() => setPicker(null)} onPick={e => { react(e); setPicker(null); }} />}
      </div>}
    </div>
  );
}
