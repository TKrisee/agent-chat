import { Icon } from './icons';
import { useEffect, useRef, useState } from 'preact/hooks';
import type { Channel, Engine, Member, Message as M, Part, ProviderStatus, Snapshot } from '../contract';
import { Composer } from './Composer';
import { Doing } from './Doing';
import { MessageView, hasRow, type MessageActions } from './Message';
import { unanswered } from './cards';
import { modelLine } from './providers';
import { olderPager, prependOlder } from './older';

/** A part's conversation, shown in the main chat area; its details sit in the side panel (PartInfo). */
export function PartThread({ channel, part, s, engine, onClose, actions, focusMessage }: {
  channel: Channel | undefined; part: Part; s: Snapshot; engine: Engine; onClose: () => void; actions: MessageActions; focusMessage?: string;
}) {
  const owner = s.channels.find(c => c.projectId === part.projectId && c.kind === 'project');
  // The part's own record, and what the project chat says to and from its worker.
  const workerId = `worker:${part.id}`;
  const [older, setOlder] = useState<M[]>([]);
  const [exhausted, setExhausted] = useState(false);
  const live = [...(channel ? s.messages[channel.id] ?? [] : []), ...(owner ? (s.messages[owner.id] ?? []).filter(m => m.author.id === workerId || m.targetMemberId === workerId) : [])];
  const messages = unanswered([...new Map([...older, ...live].map(m => [m.id, m])).values()]
    .sort((a, b) => (a.seq ?? 0) - (b.seq ?? 0) || a.at.localeCompare(b.at)));
  const [pager] = useState(() => olderPager(before => engine.history(owner!.id, { threadOf: part.id, before, limit: 100 })));
  const loadOlder = async () => {
    if (!owner || exhausted) return false;
    const got = await pager(messages.find(m => m.seq)?.seq).catch(() => null);
    if (!got || got.joined) return false;
    if (got.page.length < 100) setExhausted(true);
    setOlder(o => prependOlder(got.page, o));
    return got.page.length > 0;
  };
  const members = s.members.filter(m => m.projectId === part.projectId);
  const worker = members.find(m => m.id === workerId) ?? null;
  const [replyTo, setReplyTo] = useState<M | null>(null);
  const [target, setTarget] = useState<Member | null>(worker);
  const content = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!focusMessage) return;
    let active = true;
    void (async () => {
      for (let i = 0; active && i < 10; i++) {
        const target = document.getElementById(`msg-${focusMessage}`);
        if (target) { target.scrollIntoView({ block: 'center' }); return; }
        if (!(await loadOlder())) return;
        await new Promise(resolve => requestAnimationFrame(resolve));
      }
    })();
    return () => { active = false; };
  }, [focusMessage]);
  useEffect(() => {
    const list = content.current;
    if (list && !focusMessage && older.length === 0) list.scrollTop = list.scrollHeight;
  }, [part.id, messages.length]);

  return <main class="main part-thread" aria-label="Part thread">
    <div class="head">
      <button class="btn back-thread" type="button" onClick={onClose} title={`Back to the ${owner?.title ?? 'project'} chat`}><Icon name="back" size={14} />Back to {owner?.title ?? 'project'}</button>
      <span class="t thread-title">{part.title}</span>
      <span class="pill">{part.status}</span>
    </div>
    <div class="msgs" ref={content} onScroll={e => {
      const list = e.currentTarget;
      if (list.scrollTop > 24) return;
      const previous = list.scrollHeight;
      void loadOlder().then(added => {
        if (added) requestAnimationFrame(() => { list.scrollTop += list.scrollHeight - previous; });
      });
    }}>
      {messages.length === 0 && <p class="thread-empty">Worker reports and checks appear here.</p>}
      {messages.filter(hasRow).map(message => <MessageView key={message.id} m={message} me={s.me.initials}
        onChannel={() => undefined} onJump={id => document.getElementById(`msg-${id}`)?.scrollIntoView({ block: 'center' })}
        actions={{ ...actions, onReply: setReplyTo }} replying={replyTo?.id === message.id}
        recipientName={members.find(m => m.id === message.targetMemberId)?.name} />)}
    </div>
    <div class="typing typing-out" role="status">{channel && s.activity[channel.id] && <><i></i><i></i><i></i><Doing activity={s.activity[channel.id]} /></>}</div>
    {owner && <Composer engine={engine} channelId={owner.id} projectId={part.projectId} members={members.filter(m => m.kind === 'lead' || m === worker)}
      placeholder={`Message ${worker?.name ?? 'the Lead'}`} replyTo={replyTo} setReplyTo={setReplyTo} target={target ?? worker} setTarget={setTarget} focusKey={part.id} />}
  </main>;
}

/** The open part's details, in the side panel next to its thread. */
export function PartInfo({ part, providers }: { part: Part; providers: ProviderStatus[] }) {
  const agent = [part.worker, modelLine(part, providers)].filter(Boolean).join(', ');
  return <aside class="right part-info" aria-label="Part details">
    <div class="rh">Part <span class="pill">{part.status}</span></div>
    <div class="rb">
      {Boolean(part.requirements?.length) && <>
        <div class="lbl"><span>Requirements</span><span>{part.requirements!.length}</span></div>
        <ul class="reqs">{part.requirements!.map(r => {
          const [, id, text] = r.match(/^\s*(r\d+)\s*:\s*([\s\S]*)$/i) ?? [];
          return <li>{id ? <><b>{id}</b> {text}</> : r}</li>;
        })}</ul>
      </>}
      {part.checkCommand && <><div class="lbl"><span>Check</span></div><code class="info-code">{part.checkCommand}</code></>}
      {Boolean(part.skills?.length) && <><div class="lbl"><span>Skills</span></div><div class="info-chips">{part.skills!.map(k => <span class="pill">{k}</span>)}</div></>}
      {agent && <><div class="lbl"><span>Agent</span></div><p class="info-text">{agent}</p></>}
      {part.worktree && <><div class="lbl"><span>Attempt worktree</span></div><code class="info-code">{part.worktree}</code></>}
    </div>
  </aside>;
}
