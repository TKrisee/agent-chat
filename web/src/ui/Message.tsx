import { useEffect, useRef, useState } from 'preact/hooks';
import { Icon } from './icons';
import { EmojiPicker } from './EmojiPicker';
import type { Message as M, Card, ChannelKind, Provider } from '../contract';
import { fmt, time } from './format';
import { Markdown, isBlock, plain } from './Markdown';

const avClass = (k: M['author']['kind']) => k === 'operator' ? 'op' : k === 'lead' ? 'lead' : k === 'intake' ? 'in' : k === 'worker' ? 'w' : 'sysav';
const avText = (m: M, me: string) => m.author.kind === 'operator' ? me : m.author.kind === 'intake' ? 'IN' : m.author.kind === 'worker' ? 'W' + m.author.name.replace(/\D/g, '') : m.author.kind === 'app' ? 'A' : m.author.name[0];

function displayText(m: M) {
  const card = m.card;
  if (card?.type !== 'delivery' || !card.check || !card.folder) return m.text;
  // Persisted delivery messages can include a mechanical prefix which the
  // structured card already shows. Keep the actual review summary.
  const prefix = `${card.title} delivered.\n\nFolder: ${card.folder}\nCommit: ${card.commit}\nCheck: ${card.check.cmd}\n\n`;
  if (m.text.startsWith(prefix)) return m.text.slice(prefix.length);
  // Older or reworded messages: drop the lines the card's Details already hold.
  return m.text.split('\n').filter(line => !/^\s*(Folder|Commit|Check):/.test(line) && line.trim() !== `${card.title} delivered.`).join('\n').trim();
}

// System rows: one text block (never split by the row's flex layout). A "Label: <markdown>" row such as
// the pinned project brief shows the label in bold and the rest as Markdown.
function SysText({ text, onChannel }: { text: string; onChannel: (s: string) => void }) {
  const labelled = /^([A-Z][\w ]{0,30}):[ \t]+([\s\S]*)$/.exec(text);
  const body = labelled ? labelled[2] : text;
  if (!isBlock(body) && !/^\s{0,3}#{1,6}\s/.test(body)) return <div class="sys-text">{fmt(text, onChannel)}</div>;
  return <div class="sys-text">{labelled && <b class="sys-label">{labelled[1]}</b>}<Markdown text={body} chat onChannel={onChannel} /></div>;
}

function CardView({ c, onChannel, onAnswer, onOpenPart, onLaunch, launchSkipped }: {
  c: Card; onChannel: (s: string) => void; onAnswer: (optionId?: string) => void;
  onOpenPart?: (id: string) => (() => void) | undefined; onLaunch?: () => void; launchSkipped?: boolean;
}) {
  switch (c.type) {
    case 'intake': return (
      <div class="card"><div class="ct">New project: {c.project}</div>
        <div class="kv"><span class="k">{c.folders && c.folders.length > 1 ? 'Folders' : 'Folder'}</span><span>{(c.folders && c.folders.length > 1 ? c.folders : [c.folder]).map((f, i) => <>{i > 0 && ' '}<code>{f}</code></>)}</span><span class="k">Stack</span><span>{fmt(c.stack, onChannel)}</span><span class="k">Assumed</span><span>{fmt(c.assumed, onChannel)}</span></div>
        <div class="lbl" style="margin:12px 0 4px">MVP milestones</div>
        <div class="steps">{c.milestones.map((t, i) => <div class="s"><span class={`pill${i === 0 ? ' acc' : ''}`}>M{i + 1}</span> {fmt(t, onChannel)}</div>)}</div>
      </div>);
    case 'plan': return (
      <div class="card info"><div class="ct">Plan, revision {c.rev}</div>
        <div class="steps">{c.parts.map(p => {
          const open = onOpenPart?.(p.id);
          return <div key={p.id} class="s"><span class={`pill ${p.status === 'merged' ? 'ok' : p.status === 'queued' ? '' : p.status === 'cancelled' ? 'bad' : 'acc'}`}>{p.status}</span>
            {p.folder && <span class="part-folder">{p.folder}</span>}
            {open ? <button class="part-link" type="button" aria-label={`Open thread: ${p.title}`} onClick={open}>{p.title}</button> : fmt(p.title, onChannel)}
          </div>;
        })}</div>
      </div>);
    case 'replan': return (
      <div class="card"><div class="ct">Re-plan, revision {c.rev}</div>
        <div class="kv"><span class="k">kept</span><span>{c.kept.join(', ') || '—'}</span><span class="k">cancelled</span><span>{c.cancelled.join(', ') || '—'}</span><span class="k">added</span><span>{c.added.join(', ') || '—'}</span></div>
      </div>);
    case 'question': return (
      <div class={`card ${c.blocking ? 'bad' : 'men'}`}><div class="ct">{c.blocking ? 'Needs you: ' : 'Question: '}{fmt(c.question, onChannel)}</div>
        <div class="kv"><span class="k">Assumption</span><span>{fmt(c.assumption, onChannel)}</span><span class="k">Continuing</span><span>{fmt(c.continuing, onChannel)}</span></div>
        {c.answered
          ? <div class="note" style="margin-top:8px">✓ Answered: {fmt(c.answered, onChannel)}</div>
          : <div class="answer-row">
              {c.options?.map(o => <button key={o.id} type="button" class="btn" title={o.detail} onClick={() => onAnswer(o.id)}>{o.label}</button>)}
              <button type="button" class="btn pri" onClick={() => onAnswer()}>Answer in your own words</button>
            </div>}
      </div>);
    case 'delivery': return (
      <div class={`card ${c.folders?.some(f => f.state === 'held') ? 'men' : 'ok'}`}><div class="ct">{c.check?.ok && '✓ '}Milestone {c.milestone} {c.folders?.some(f => f.state === 'held') ? 'partly delivered' : 'delivered'}: {c.title}</div>
        {c.folders && c.folders.length > 0 && <ul class="delivery-folders">{c.folders.map(f => <li key={f.name} class={f.state}>
          <span class={`pill ${f.state === 'held' ? 'men' : 'ok'}`}>{f.state === 'held' ? 'held' : 'delivered'}</span>
          <b>{f.name}</b>{f.commit && f.state === 'delivered' && <code>{f.commit.slice(0, 7)}</code>}{f.reason && <span class="muted">{f.reason}</span>}</li>)}</ul>}
        {c.tryIt.length > 0 && <div class="delivery-steps"><div class="lbl">What to try</div><ul>{c.tryIt.map(step => <li key={step}>{fmt(step, onChannel)}</li>)}</ul></div>}
        {onLaunch && <div class="answer-row"><button type="button" class="btn pri" onClick={onLaunch}><Icon name="play" size={14} /> Open the app</button>{launchSkipped && <span class="skip-note" title="Each part passed its own check. The lead chose no check for the merged code.">merged check skipped</span>}</div>}
        <details class="card-details"><summary>Details</summary>
          <div class="kv">
            {!c.folders?.length && c.folder && <><span class="k">Folder</span><span><code>{c.folder}</code></span></>}
            {c.folders?.length ? c.folders.map(f => <><span class="k">{f.name}</span><span><code>{f.path}</code>{f.commit && <>, commit <code>{f.commit}</code></>}</span></>)
              : <><span class="k">Commit</span><span><code>{c.commit}</code></span></>}
            {c.check && <><span class="k">Check</span><span><code>{c.check.cmd}</code></span>
              <span class="k">Result</span><span>{c.check.ok ? 'Passed' : 'Failed'}{c.check.exit !== null && c.check.exit !== undefined ? ` (exit ${c.check.exit})` : ''}</span></>}
          </div>
          {c.howToRun.length > 0 && <div class="delivery-steps"><div class="lbl">How to run it</div><pre>{c.howToRun.join('\n')}</pre></div>}
          {c.check?.outputTail && <div class="delivery-steps"><div class="lbl">Check output</div><pre>{c.check.outputTail}</pre></div>}
        </details>
      </div>);
    case 'consult': {
      const who = (x: { provider?: Provider; model?: string }) => [x.provider === 'codex' ? 'Codex' : x.provider === 'claude' ? 'Claude' : '', x.model].filter(Boolean).join(' ');
      const open = c.about ? onOpenPart?.(c.about.partId) : undefined;
      const tone = c.status !== 'answered' ? '' : c.kind === 'review' && c.finding === 'counterexample' ? 'men' : 'info';
      return (
        <div class={`card consult ${tone}`}>
          <div class="ct">{c.kind === 'review' ? 'Cross-model review' : 'Consultation'}
            <span class="muted consult-who">. {c.asker.name}{c.asker.partTitle ? ` (${c.asker.partTitle})` : ''}{c.about ? <> asked about {open ? <button class="part-link" type="button" onClick={open}>{c.about.partTitle}</button> : c.about.partTitle}</> : ' asked'}</span></div>
          <div class="consult-q"><span class="lbl">Question</span><div>{fmt(c.question, onChannel)}</div></div>
          {c.status === 'answered' && c.answer !== undefined
            ? <div class="consult-a"><span class="lbl">{c.kind === 'review' ? (c.finding === 'counterexample' ? 'Found a problem' : 'No problem found') : 'Answer'}</span>{isBlock(c.answer) ? <Markdown text={c.answer} chat onChannel={onChannel} /> : <div>{fmt(c.answer, onChannel)}</div>}</div>
            : <div class="consult-a muted">{c.status === 'stale' ? 'Kept as history only. The work changed before the answer arrived.' : `No answer: ${c.reason ?? 'unavailable'}. Work continued without it.`}</div>}
          {(c.answerer || c.snapshot) && <div class="consult-foot muted">
            {c.answerer && <>Answered by a new reviewer, {who(c.answerer)}</>}
            {c.snapshot && <>{c.answerer ? ', from ' : 'From '}<code>{c.snapshot.revision.slice(0, 7)}</code>{c.snapshot.pendingEdits ? ' with uncommitted edits' : ' (committed work only)'}</>}
          </div>}
        </div>);
    }
    case 'attention': return (
      <div class="card men"><div class="ct">⚠ {fmt(c.title, onChannel)}</div>{isBlock(c.body) ? <Markdown text={c.body} chat onChannel={onChannel} /> : <div>{fmt(c.body, onChannel)}</div>}
        {c.needsReply && <div class="answer-row"><button type="button" class="btn pri" onClick={() => onAnswer()}>Reply</button></div>}
      </div>);
    case 'check': return (
      <div class={`card ${c.ok ? 'ok' : 'bad'}`}>
        <div class="ct">{c.ok ? '✓' : '×'} {c.stage === 'combined' ? 'Combined check' : 'Part check'} {c.ok ? 'passed' : 'failed'}</div>
        <div class="kv">
          <span class="k">Command</span><span><code>{c.cmd}</code></span>
          <span class="k">Exit</span><span>{c.exit ?? 'No exit status'}</span>
          {c.mergeCommit && <><span class="k">Merged commit</span><span><code>{c.mergeCommit}</code></span></>}
          {c.treeId && <><span class="k">Checked tree</span><span><code>{c.treeId}</code></span></>}
        </div>
        {c.outputTail && <pre class="check-output">{c.outputTail}</pre>}
      </div>);
  }
}

export interface MessageActions {
  onReply?: (m: M) => void;
  onReact?: (m: M, emoji: string, on: boolean) => void;
  onAnswer?: (m: M, optionId?: string) => void;
  onEdit?: (m: M, text: string) => Promise<void>;
  onDelete?: (m: M) => void;
  onPin?: (m: M, on: boolean) => void;
  onMarkUnread?: (m: M) => void;
  onDirect?: (memberId: string) => void;
  onOpenAttachment?: (m: M, index: number) => void;
  /** Opens the project's delivered app; shown on delivery cards when the project can be launched. */
  onLaunch?: () => void;
  /** The latest delivery's merged-code check was skipped by the lead's choice. */
  launchSkipped?: boolean;
}

const QUICK = ['👍', '🎉', '👀'];
const PICKER = ['👍', '👎', '🎉', '👀', '✅', '❌'];

function bytes(n: number) {
  return n >= 1e6 ? `${(n / 1e6).toFixed(1)} MB` : n >= 1e3 ? `${Math.round(n / 1e3)} KB` : `${n} B`;
}

export function AttachmentList({ m, onOpen }: { m: M; onOpen?: (index: number) => void }) {
  if (!m.attachments.length) return null;
  const images = m.attachments.map((a, i) => ({ a, i })).filter(x => x.a.kind === 'image');
  const others = m.attachments.map((a, i) => ({ a, i })).filter(x => x.a.kind !== 'image');
  const label = (kind: string) => kind === 'pdf' ? 'PDF' : kind === 'csv' ? 'CSV' : kind === 'archive' ? 'ZIP' : kind === 'code' ? '</>' : kind === 'text' ? 'TXT' : 'FILE';
  const cls = (kind: string) => kind === 'pdf' ? 'pdf' : kind === 'csv' ? 'csv' : kind === 'archive' ? 'zip' : 'code';
  return <>
    {images.length > 0 && <div class={images.length > 1 ? 'att-grid' : ''}>
      {images.map(({ a, i }) => <button key={a.id} type="button" class="att-img att-btn" title={a.name} onClick={() => onOpen?.(i)}>
        <img src={a.thumbUrl ?? a.url} alt={a.name} loading="lazy" />
      </button>)}
    </div>}
    {others.map(({ a, i }) => <div key={a.id} class="att-file">
      <span class={`fi ${cls(a.kind)}`}>{label(a.kind)}</span>
      <div class="att-meta"><button type="button" class="fn link-btn" onClick={() => onOpen?.(i)}>{a.name}</button>
        <div class="fs">{bytes(a.size)}{a.pages ? `, ${a.pages} pages` : ''}{a.rows ? `, ${a.rows} rows` : ''}</div></div>
      <span class="fa"><a href={`${a.url}?download=1`} title="Download" aria-label={`Download ${a.name}`}>⤓</a></span>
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
  const item = (ico: string, label: string, run: (() => void) | undefined, danger?: boolean) => run &&
    <button type="button" role="menuitem" class={`mi${danger ? ' danger' : ''}`} onClick={() => { close(); run(); }}><Icon name={ico} />{label}</button>;
  const link = `${location.origin}${location.pathname}?c=${encodeURIComponent(m.channelId)}${m.threadOf ? `&part=${encodeURIComponent(m.threadOf)}` : ''}#m=${m.id}`;
  const mineReactions = m.reactions.filter(r => r.mine);
  return <div ref={box} class="menu msg-menu" role="menu" style={pos ? `top:${pos.top}px;left:${pos.left}px` : 'visibility:hidden;top:0;left:0'}>
    {actions.onReact && <div class="menu-quick">{PICKER.slice(0, 6).map(e => <button type="button" class="ib" aria-label={`React ${e}`} onClick={() => { close(); react(e); }}>{e}</button>)}</div>}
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
    {(mine || mineReactions.length > 0) && <div class="sep"></div>}
    {mineReactions.length > 0 && actions.onReact && item('smile', 'Remove my reactions', () => mineReactions.forEach(r => actions.onReact!(m, r.emoji, false)), true)}
    {mine && item('edit', 'Edit message', onEdit)}
    {mine && item('trash', 'Delete message', actions.onDelete && (() => actions.onDelete!(m)), true)}
  </div>;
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
    <div class="sys" id={`msg-${m.id}`} data-message-kind={m.kind}><span class="si">{m.appIcon ?? '⚙'}</span>
      <div class="st"><SysText text={m.text} onChannel={onChannel} />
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
  const cls = ['m', m.replyTo ? 'rep' : '', m.mentionsMe ? 'hl' : '', replying ? 'replying' : '', m.pinned ? 'pinned' : ''].filter(Boolean).join(' ');
  const text = displayText(m);
  const openThread = m.threadSummary ? onOpenPart?.(m.threadSummary.partId) : m.threadOf ? onOpenPart?.(m.threadOf) : undefined;
  const react = (emoji: string) => actions.onReact?.(m, emoji, !m.reactions.find(r => r.emoji === emoji)?.mine);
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
            <b>{m.ping ? '@' : ''}{m.replyTo.authorName}</b><span class="rt">{m.replyTo.excerpt}</span>
            {m.replyTo.hasAttachment && <span class="rimg">🖼</span>}
          </div>)}
        <div class="mh"><span class="n">{m.author.name}</span>{m.author.kind !== 'operator' && m.author.kind !== 'app' && <span class="tag">agent</span>}
          {recipientName && <span class="pill to-chip">To {recipientName}</span>}
          {m.pinned && <span class="pin-mark" title="Pinned">📌</span>}
          <span class="tm">{time(m.at)}</span></div>
        {editing !== null
          ? <form class="edit-box" onSubmit={e => { e.preventDefault(); void saveEdit(); }}>
              <textarea value={editing} rows={Math.min(8, editing.split('\n').length + 1)} autoFocus
                onInput={e => setEditing((e.target as HTMLTextAreaElement).value)}
                onKeyDown={e => { if (e.key === 'Escape') setEditing(null); if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); void saveEdit(); } }} />
              <div class="edit-hint">Esc to cancel, Enter to save.{m.routing || m.steered ? ' An agent may already have acted on the original.' : ''}</div>
              {editError && <div class="send-error" role="alert">{editError}</div>}
            </form>
          : (text || m.skill) && (text && isBlock(text)
            ? <div class="tx">{m.skill && <span class="skill-chip" title="Skill command">/{m.skill}</span>}<Markdown text={text} chat onChannel={onChannel} />{m.edited && <span class="edited">(edited)</span>}</div>
            : <div class="tx">{m.skill && <span class="skill-chip" title="Skill command">/{m.skill}</span>}{m.skill && text ? ' ' : ''}{fmt(text, onChannel)}{m.edited && <span class="edited">(edited)</span>}</div>)}
        {m.edited?.consumedBefore && editing === null && <div class="note">The agent had already read the original. Your edit goes to its next turn. Anything already done stays done.</div>}
        <AttachmentList m={m} onOpen={actions.onOpenAttachment && (i => actions.onOpenAttachment!(m, i))} />
        {m.card && <CardView c={m.card} onChannel={onChannel} onAnswer={optionId => actions.onAnswer?.(m, optionId)} onOpenPart={onOpenPart} onLaunch={m.card.type === 'delivery' ? actions.onLaunch : undefined} launchSkipped={actions.launchSkipped} />}
        {m.detail && <details class="sys-detail"><summary>Details</summary><pre>{m.detail}</pre></details>}
        {m.steered && <div class="note" style="color:var(--acc)">↳ steered into {m.steered.into}'s running turn</div>}
        {!m.steered && m.routing && !m.action && <div class="note routing">{m.routing.state === 'pending' ? 'Pending. It goes to the agent\'s next turn.' : m.routing.state === 'received' ? 'Received.' : 'Handed to the lead.'}{m.routing.note ? ` ${m.routing.note}` : ''}</div>}
        {m.threadSummary && (() => {
          const label = <><b>{m.threadSummary.title}</b><span>{m.threadSummary.count} messages. Latest: {plain(m.threadSummary.last)}</span></>;
          return openThread ? <button type="button" class="threadlink" onClick={openThread}>🧵 {label}</button> : <div class="threadlink">🧵 {label}</div>;
        })()}
        {m.reactions.length > 0 && <div class="reacts">{m.reactions.map(r => <button type="button" class={`react${r.mine ? ' mine' : ''}`} onClick={() => react(r.emoji)}>{r.emoji} {r.count}</button>)}</div>}
      </div>
      {editing === null && <div class={`tools-h${menu || picker ? ' open' : ''}`}>
        {actions.onReact && <span class="quick">{QUICK.map(e => <button type="button" class="ib" aria-label={`React ${e}`} onClick={() => react(e)}>{e}</button>)}</span>}
        {actions.onReact && <button type="button" class="ib" title="Add reaction" aria-label="Add reaction" aria-haspopup="dialog" aria-expanded={Boolean(picker)}
          onMouseDown={e => picker && e.stopPropagation()}
          onClick={e => { const r = (e.currentTarget as HTMLElement).getBoundingClientRect(); setPicker(picker ? null : r); setMenu(null); }}><Icon name="smile" /></button>}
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
