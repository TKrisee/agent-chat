import { useEffect, useRef, useState } from 'preact/hooks';
import type { State } from '../store';
import type { Engine, Member, Message as M } from '../contract';
import { partFolds } from './fold';
import { olderPager, prependOlder } from './older';
import { MessageView, type MessageActions } from './Message';
import { Composer } from './Composer';
import { FolderBrowser } from './FolderBrowser';
import { ProjectSettings } from './Settings';
import { time } from './format';
import { plain } from './Markdown';
import { Icon } from './icons';

export function jumpTo(id: string) {
  const el = document.getElementById(`msg-${id}`);
  if (!el) return false;
  for (let parent = el.parentElement; parent; parent = parent.parentElement) {
    if (parent instanceof HTMLDetailsElement) parent.open = true;
  }
  el.scrollIntoView({ block: 'center', behavior: 'smooth' });
  el.classList.remove('flash'); void el.offsetWidth; el.classList.add('flash');
  return true;
}

export function Chat({ s, engine, channelId, onChannel, onOpenChannel, onOpenPart, onOpenAttachment, onMarkUnread, onSearch, demo, focusMessage }: {
  s: State; engine: Engine; channelId: string;
  onChannel: (slug: string) => void; onOpenChannel: (id: string) => void; onOpenPart: (id: string) => void;
  onOpenAttachment: (m: M, index: number) => void; onMarkUnread: (m: M) => Promise<void>; onSearch: () => void; demo: boolean; focusMessage?: string;
}) {
  const ch = s.channels.find(c => c.id === channelId);
  const project = ch?.projectId ? s.projects.find(p => p.id === ch.projectId) : undefined;
  const members = project ? s.members.filter(m => m.projectId === project.id) : [];
  const live = (s.messages[channelId] ?? []).filter(m => !m.threadOf || m.threadSummary);
  const [older, setOlder] = useState<M[]>([]);
  const [noMore, setNoMore] = useState(false);
  const [folderQuestion, setFolderQuestion] = useState<M | null>(null);
  const [replyTo, setReplyTo] = useState<M | null>(null);
  const [target, setTarget] = useState<Member | null>(null);
  const [panel, setPanel] = useState<'' | 'pins' | 'model'>('');
  const [pins, setPins] = useState<M[]>([]);
  const [problem, setProblem] = useState('');
  const list = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  // The unread divider sits where the operator's read position was when the chat opened.
  const [divider] = useState(() => ch && ch.unread > 0 ? ch.lastReadSeq : null);
  const activity = s.activity[channelId];
  const msgs = [...older.filter(o => !live.some(l => l.id === o.id)), ...live];
  const folds = partFolds(msgs, s.channels);

  useEffect(() => { const el = list.current; if (el && stick.current) el.scrollTop = el.scrollHeight; }, [msgs.length, activity]);
  useEffect(() => {
    if (!focusMessage) return;
    void (async () => {
      for (let i = 0; i < 5 && !document.getElementById(`msg-${focusMessage}`); i++) {
        if (!(await loadOlder())) break;
        await new Promise(resolve => requestAnimationFrame(resolve)); // let the added page render before looking again
      }
      stick.current = false;
      requestAnimationFrame(() => jumpTo(focusMessage));
    })();
  }, [focusMessage]);

  const [pager] = useState(() => olderPager(before => engine.history(channelId, { before, limit: 100 })));
  const loadOlder = async () => {
    if (noMore) return false;
    // A call that joined a load already running (a scroll, then a jump) waits for that page and lets
    // its owner add it, so the jump goes on from there instead of stopping.
    const got = await pager(msgs.find(m => m.seq)?.seq).catch(() => null);
    if (!got) return false;
    if (got.page.length === 0) { if (!got.joined) setNoMore(true); return false; }
    if (!got.joined) setOlder(o => prependOlder(got.page.filter(p => !p.threadOf || p.threadSummary), o));
    return true;
  };
  const fail = (error: unknown) => setProblem(error instanceof Error ? error.message : 'That action failed');
  const launching = useRef(false);
  const launch = () => {
    if (!project || launching.current) return;
    launching.current = true;
    // The controller opens static files. For a run, reserve one browser tab
    // during the user gesture and navigate it when the local server is ready.
    const tab = project.launch?.kind === 'run' ? window.open('about:blank', '_blank') : null;
    if (tab) tab.opener = null;
    engine.launch(project.id).then(r => { if (tab) { if (r.url) tab.location.href = r.url; else tab.close(); } })
      .catch(error => { tab?.close(); fail(error); })
      .finally(() => { launching.current = false; });
  };
  const actions: MessageActions = {
    onReply: m => { setReplyTo(m); stick.current = true; },
    onReact: (m, emoji, on) => void engine.react(m.id, emoji, on).catch(fail),
    onAnswer: (m, optionId) => {
      const choosingFolder = optionId === 'other' && m.card?.type === 'question' &&
        m.card.question.startsWith('Where should I put ') && m.card.options?.some(o => o.id === 'default');
      if (choosingFolder) { setFolderQuestion(m); return; }
      if (!optionId) { setReplyTo(m); return; }
      void engine.answer(m.id, undefined, optionId).catch(fail);
    },
    onEdit: (m, text) => engine.edit(m.id, text),
    onDelete: m => { if (confirm('Delete this message? Anything an agent already did with it stays done.')) void engine.remove(m.id).catch(fail); },
    onPin: (m, on) => void engine.pin(m.id, on).catch(fail),
    onMarkUnread: m => void onMarkUnread(m).catch(fail),
    onDirect: id => setTarget(members.find(x => x.id === id) ?? null),
    onOpenAttachment,
    onLaunch: project?.launch ? launch : undefined,
    launchSkipped: project?.launch?.mergedCheckSkipped,
  };
  // Launch always runs the latest delivery, so only the newest delivery card offers it: a button on
  // an older milestone's card would suggest that milestone can be launched on its own.
  const latestDelivery = [...msgs].reverse().find(m => m.card?.type === 'delivery')?.id;
  const olderActions: MessageActions = { ...actions, onLaunch: undefined };
  const openPins = async () => {
    if (panel === 'pins') { setPanel(''); return; }
    setPanel('pins');
    setPins(await engine.history(channelId, { pinned: true, limit: 50 }).catch(() => msgs.filter(m => m.pinned)));
  };

  const isShop = channelId === 'shop';
  const memberFor = (m: M) => members.find(x => x.name === m.author.name && (x.kind === m.author.kind))?.id;
  const parts = project ? s.parts.filter(p => p.projectId === project.id) : [];
  return (
    <main class="main">
      {isShop
        ? <div class="head"><span class="t shop-title"><Icon name="sparkle" size={15} /> Shop</span><span class="sub">{demo || s.agentRuns ? 'Type what you want. The Shop sets it up and starts work.' : s.agentProblem ? `Agent work paused: ${s.agentProblem}` : 'Messages are saved locally. Agents aren’t connected.'}</span>
            <div class="tools"><button type="button" class="tb" onClick={openPins}><Icon name="pin" /> Pins</button><button type="button" class="tb" aria-label="Search" title="Search (⌘K)" onClick={onSearch}><Icon name="search" /></button></div></div>
        : <div class="head project-header"><span class="t" title={project?.name}>{project?.name}</span>{project?.milestone && <span class="pill acc" title={project.milestone.title}>M{project.milestone.index} {project.milestone.title}</span>}
            <div class="tools">
              {project?.launch && (project.launch.running
                ? <><a class="tb" href={project.launch.url} target="_blank" rel="noopener"><Icon name="open" /> {project.launch.url?.replace(/^https?:\/\//, '')}</a>
                    <button type="button" class="tb" title="Stop the running app" onClick={() => void engine.stopLaunch(project.id).catch(fail)}><Icon name="stop" /> Stop app</button></>
                : <button type="button" class="tb acc" title={(project.launch.kind === 'run' ? 'Start the app and open it' : 'Open the app') + (project.launch.mergedCheckSkipped ? '. Each part passed its own check. The lead chose no check for the merged code.' : '')} onClick={launch}><Icon name="play" /> {project.launch.label ?? 'Open app'}{project.launch.mergedCheckSkipped && <span class="skip-note"> (merged check skipped)</span>}</button>)}
              {project && (project.status === 'running' || project.status === 'waiting'
                ? <><button type="button" class="tb" title="Running turns finish. Nothing new starts." onClick={() => void engine.control(project.id, 'pause').catch(fail)}><Icon name="pause" /> Pause</button>
                    <button type="button" class="tb" title="Interrupt running turns now" onClick={() => void engine.control(project.id, 'stop').catch(fail)}><Icon name="stop" /> Stop</button></>
                : project.status !== 'done' && <button type="button" class="tb" onClick={() => void engine.control(project.id, 'resume').catch(fail)}><Icon name="play" /> Resume</button>)}
              <button type="button" class="tb" onClick={openPins}><Icon name="pin" /> Pins</button>
              <button type="button" class="tb" onClick={() => setPanel(panel === 'model' ? '' : 'model')}><Icon name="sliders" /> Settings</button>
              <button type="button" class="tb" aria-label="Search" title="Search (⌘K)" onClick={onSearch}><Icon name="search" /></button>
            </div></div>}
      {panel === 'pins' && <div class="popover pins-pop">
        <div class="lbl"><span>Pinned</span><button type="button" class="x" onClick={() => setPanel('')}>✕</button></div>
        {pins.length === 0 && <p class="muted">Nothing pinned yet. The app pins the brief, plan and assumptions. You can pin any message from its ⋯ menu.</p>}
        {pins.map(p => <button type="button" class="pin-row" onClick={() => { setPanel(''); jumpTo(p.id); }}><b>{p.author.name}</b> {p.text.slice(0, 140) || p.card?.type}<span class="tm">{time(p.at)}</span></button>)}
      </div>}
      {panel === 'model' && project && <div class="popover"><ProjectSettings s={s} engine={engine} project={project} onClose={() => setPanel('')} /></div>}
      <div class="msgs" ref={list} onScroll={e => { const el = e.currentTarget; stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80; if (el.scrollTop < 40) void loadOlder(); }}>
        <div class="spacer"></div>
        {!noMore && msgs.length >= 100 && <button type="button" class="btn load-older" onClick={() => void loadOlder()}>Load older messages</button>}
        {msgs.map((m, i) => {
          const fold = folds.get(m.id);
          if (fold === null) return null;
          const view = (m: M) => <MessageView key={m.id} m={m} me={s.me.initials} onChannel={onChannel} onOpenChannel={onOpenChannel}
            linkedKind={s.channels.find(item => item.id === m.projectChannelId)?.kind}
            onOpenPart={id => s.channels.some(item => item.kind === 'thread' && item.partId === id) || parts.some(p => p.id === id) ? () => onOpenPart(id) : undefined}
            onJump={id => { if (!jumpTo(id)) void loadOlder().then(() => jumpTo(id)); }}
            replying={replyTo?.id === m.id} actions={m.id === latestDelivery ? actions : olderActions}
            agentMemberId={m.author.kind === 'lead' || m.author.kind === 'worker' ? memberFor(m) : undefined}
            recipientName={m.targetMemberId ? members.find(x => x.id === m.targetMemberId)?.name : undefined} />;
          return <>
            {divider !== null && m.seq && m.seq > divider && !(msgs[i - 1]?.seq && msgs[i - 1].seq! > divider) && <div class="newdiv">New</div>}
            {fold ? <details key={`fold-${m.id}`} class="part-fold"><summary>{view(m)}<span class="fold-count">{fold.length} steps</span></summary>
              <div class="fold-body">{fold.slice(0, -1).map(view)}</div></details> : view(m)}
          </>;
        })}
      </div>
      {problem && <p class="send-error action-error" role="alert">{problem} <button type="button" class="x" onClick={() => setProblem('')}>✕</button></p>}
      <div class="typing typing-out" role="status">{activity ? <><i></i><i></i><i></i> {activity.replace(/`/g, '')}</> : null}</div>
      {folderQuestion && <FolderBrowser engine={engine} start={s.settings.projectsDir} newFolder
        onClose={() => setFolderQuestion(null)}
        onTypePath={() => { setReplyTo(folderQuestion); setFolderQuestion(null); }}
        onPick={path => {
          setFolderQuestion(null);
          void engine.answer(folderQuestion.id, path).catch(fail);
        }} />}
      <Composer engine={engine} channelId={channelId} projectId={project?.id} members={members}
        placeholder={isShop ? 'Tell the Shop what you want built…' : `Message ${project?.name ?? ''}`}
        replyTo={replyTo} setReplyTo={setReplyTo} target={target} setTarget={setTarget}
        onLocal={cmd => cmd === 'open' ? launch() : setPanel(cmd)} focusKey={channelId} />
    </main>
  );
}

export function InboxView({ s, engine, go }: { s: State; engine: Engine; go: (channelId: string, messageId?: string) => void }) {
  const open = s.inbox.filter(i => !i.resolved);
  const needs = open.filter(i => i.kind === 'question' || i.kind === 'attention');
  const rest = open.filter(i => i.kind === 'delivery' || i.kind === 'mention');
  const done = s.inbox.filter(i => i.resolved).slice(0, 20);
  const projectName = (id?: string) => s.projects.find(p => p.id === id)?.name ?? 'Shop';
  const row = (i: (typeof s.inbox)[number]) => (
    <button type="button" key={i.id} class={`card inbox-row ${i.kind === 'attention' || i.kind === 'question' ? 'men' : i.kind === 'delivery' ? 'ok' : ''}${i.unread ? ' unread' : ''}`}
      onClick={() => { void engine.openInbox(i.id).catch(() => undefined); go(i.channelId, i.messageId); }}>
      <div class="ct">{i.kind === 'question' ? '❓' : i.kind === 'attention' ? '⚠' : i.kind === 'delivery' ? '✓' : '@'} {i.title}
        {i.unread && <span class="pill men" style="margin-left:auto">new</span>}</div>
      <div class="inbox-meta">{projectName(i.projectId)}, {time(i.at)}</div>
      <div>{plain(i.preview)}</div>
    </button>);
  return (
    <main class="main">
      <div class="head"><span class="t">@ Inbox</span><span class="sub">Everything addressed to you, newest first</span></div>
      <div class="msgs inbox-list">
        {open.length === 0 && <div class="sys">Nothing needs you right now. Agents keep working on their stated assumptions.</div>}
        {needs.length > 0 && <div class="lbl"><span>Needs you</span><span>{needs.length}</span></div>}
        {needs.map(row)}
        {rest.length > 0 && <div class="lbl"><span>Mentions and deliveries</span><span>{rest.length}</span></div>}
        {rest.map(row)}
        {done.length > 0 && <div class="lbl"><span>Done</span></div>}
        {done.map(row)}
        <div class="spacer"></div>
      </div>
    </main>
  );
}
