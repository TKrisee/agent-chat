import { useEffect, useRef, useState } from 'preact/hooks';
import type { Channel, Engine, Member, Message as M, Part } from '../contract';
import { Composer } from './Composer';
import type { MessageActions } from './Message';
import type { State } from '../store';
import { MessageView } from './Message';

/** A part's conversation, shown in the main chat area; its details sit in the side panel (PartInfo). */
export function PartThread({ channel, part, s, engine, onClose, actions, focusMessage }: {
  channel: Channel | undefined; part: Part; s: State; engine: Engine; onClose: () => void; actions: MessageActions; focusMessage?: string;
}) {
  const owner = s.channels.find(c => c.projectId === part.projectId && c.kind === 'project');
  // Thread messages live in their own thread channel (step 3) or in the project channel with threadOf (step 4).
  const [older, setOlder] = useState<M[]>([]);
  const [exhausted, setExhausted] = useState(false);
  const loaded = useRef(false);
  const cursor = useRef<number>();
  const live = [...(channel ? s.messages[channel.id] ?? [] : []), ...(owner ? (s.messages[owner.id] ?? []).filter(m => m.threadOf === part.id) : [])];
  const messages = [...new Map([...older, ...live].map(m => [m.id, m])).values()]
    .sort((a, b) => (a.seq ?? 0) - (b.seq ?? 0) || a.at.localeCompare(b.at));
  const loadOlder = async () => {
    if (!owner || loaded.current || exhausted) return false;
    loaded.current = true;
    try {
      const page = await engine.history(owner.id, { threadOf: part.id, before: cursor.current ?? messages[0]?.seq, limit: 100 });
      if (page.length < 100) setExhausted(true);
      if (!page.length) return false;
      cursor.current = page[0].seq;
      setOlder(previous => [...page, ...previous]);
      return true;
    } catch { return false; }
    finally { loaded.current = false; }
  };
  const members = s.members.filter(m => m.projectId === part.projectId);
  const worker = members.find(m => m.kind === 'worker' && m.name === part.worker) ?? null;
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
      <button class="btn back-thread" type="button" onClick={onClose} title={`Back to the ${owner?.title ?? 'project'} chat`}>Back to {owner?.title ?? 'project'}</button>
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
      {messages.map(message => <MessageView key={message.id} m={message} me={s.me.initials}
        onChannel={() => undefined} onJump={id => document.getElementById(`msg-${id}`)?.scrollIntoView({ block: 'center' })}
        actions={{ ...actions, onReply: setReplyTo }} replying={replyTo?.id === message.id} />)}
    </div>
    <div class="typing typing-out" role="status">{channel && s.activity[channel.id] ? <><i></i><i></i><i></i>{s.activity[channel.id].replace(/`/g, '')}</> : null}</div>
    {owner && <Composer engine={engine} channelId={owner.id} projectId={part.projectId} threadOf={part.id} members={members}
      placeholder={`Message the ${part.title} thread`} replyTo={replyTo} setReplyTo={setReplyTo} target={target} setTarget={setTarget} focusKey={part.id} />}
  </main>;
}

/** The open part's details, in the side panel next to its thread. */
export function PartInfo({ part }: { part: Part }) {
  const agent = [part.worker, part.provider === 'codex' ? 'Codex' : part.provider === 'claude' ? 'Claude' : part.provider, part.model].filter(Boolean).join(', ');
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
