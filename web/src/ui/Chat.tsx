import { useEffect, useRef, useState } from 'preact/hooks';
import type { ControlAction, Engine, Member, Message as M, Snapshot } from '../contract';
import { olderPager, prependOlder } from './older';
import { MessageView, type MessageActions, hasRow, isGrant, messageActions, pressed, presses } from './Message';
import { receivedAnswers, together, unanswered } from './cards';
import { Composer } from './Composer';
import { Doing } from './Doing';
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

export function Chat({ s, engine, channelId, onChannel, onOpenChannel, onOpenPart, onOpenAttachment, onMarkUnread, onSearch, focusMessage }: {
  s: Snapshot; engine: Engine; channelId: string;
  onChannel: (slug: string) => void; onOpenChannel: (id: string) => void; onOpenPart: (id: string) => void;
  onOpenAttachment: (m: M, index: number) => void; onMarkUnread: (m: M) => Promise<void>; onSearch: () => void; focusMessage?: string;
}) {
  const ch = s.channels.find(c => c.id === channelId);
  const project = ch?.projectId ? s.projects.find(p => p.id === ch.projectId) : undefined;
  const members = project ? s.members.filter(m => m.projectId === project.id) : [];
  const live = s.messages[channelId] ?? [];
  const [older, setOlder] = useState<M[]>([]);
  const [noMore, setNoMore] = useState(false);
  // The in-app folder browser answers a card. A start card's puts the new project in another
  // new folder; the Shop's question about which folder to work in picks an existing one.
  const [folderQuestion, setFolderQuestion] = useState<M | null>(null);
  const newFolder = folderQuestion?.card?.type === 'question' && Boolean(folderQuestion.card.start);
  const [replyTo, setReplyTo] = useState<M | null>(null);
  const [target, setTarget] = useState<Member | null>(null);
  const [panel, setPanel] = useState<'' | 'pins' | 'model'>('');
  const panelRef = useRef<HTMLDivElement>(null);
  // An open panel closes on a press outside it, or on Escape. The toolbar
  // button that opens a panel toggles it itself, so presses there are left alone.
  useEffect(() => {
    if (!panel) return;
    const outside = (e: PointerEvent) => {
      const target = e.target as Element | null;
      if (!target || panelRef.current?.contains(target) || target.closest('[data-panel-toggle]')) return;
      setPanel('');
    };
    const escape = (e: KeyboardEvent) => { if (e.key === 'Escape' && !e.defaultPrevented) setPanel(''); };
    document.addEventListener('pointerdown', outside);
    document.addEventListener('keydown', escape);
    return () => { document.removeEventListener('pointerdown', outside); document.removeEventListener('keydown', escape); };
  }, [panel]);
  const [pins, setPins] = useState<M[]>([]);
  const [problem, setProblem] = useState('');
  const list = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  // The newest message when the operator scrolled up: a button leads back from there.
  const [left, setLeft] = useState<number | null>(null);
  // The unread divider sits where the operator's read position was when the chat opened.
  const [divider] = useState(() => ch && ch.unread > 0 ? ch.lastReadSeq : null);
  const msgs = unanswered([...older.filter(o => !live.some(l => l.id === o.id)), ...live]);
  // The press on Stop, Pause or Resume, or the slash command, that the app is still at.
  const press = msgs.filter(m => m.waiting && pressed(m)).pop();
  const said = pressed(press);
  const activity = said ? { text: said } : s.activity[channelId];
  // The Shop's newest folder-picker question, while unanswered, is the current one:
  // the composer offers it as the reply target, so a typed path answers it (see Composer).
  const folderAsk = channelId === 'shop' ? [...live].reverse().find(m => m.card?.type === 'question' && m.card.folderPicker) : undefined;
  const currentFolderQuestion = folderAsk?.card?.type === 'question' && !folderAsk.card.answered ? folderAsk : undefined;
  // Once the question it points at is answered, here or elsewhere, the reply
  // bar lets go so the next message is a normal one.
  const replyCard = replyTo && live.find(m => m.id === replyTo.id)?.card;
  useEffect(() => { if (replyCard?.type === 'question' && replyCard.answered) setReplyTo(null); }, [replyCard]);

  useEffect(() => { const el = list.current; if (el && stick.current) el.scrollTop = el.scrollHeight; }, [msgs.length, activity?.text]);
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
    if (!got.joined) setOlder(o => prependOlder(got.page, o));
    return true;
  };
  const fail = (error: unknown) => setProblem(error instanceof Error ? error.message : 'That action failed');
  // After a Pause the workers finish what they are at. Until then Stop and Resume both make sense.
  const finishing = project?.status === 'paused' && members.some(m => m.kind === 'worker' && m.state === 'running');
  const control = (action: ControlAction, icon: string, label: string, title: string) => {
    const at = press?.action?.kind ?? (finishing ? 'pause' : undefined);
    return <button type="button" class="tb" aria-label={at === action ? undefined : label} data-tip={`${label}\n${title}`} aria-busy={at === action} disabled={Boolean(at) && (at !== 'pause' || action === 'pause')}
      onClick={() => void engine.control(project!.id, action).catch(fail)}>
      {at === action ? <><i class="spin"></i> {presses[action]}</> : <Icon name={icon} />}</button>;
  };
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
  const received = receivedAnswers(msgs);
  const actions: MessageActions = {
    ...messageActions(engine, onMarkUnread, onOpenAttachment, fail),
    favorites: s.reactions,
    answerReceived: m => received.get(m.id),
    onReply: m => { setReplyTo(m); stick.current = true; },
    onAnswer: (m, optionId) => {
      if (!optionId) { setReplyTo(m); return; }
      const sent = engine.answer(m.id, undefined, optionId).catch(error => { fail(error); throw error; });
      // Only grant cards wait on the result, to restore their buttons; other questions ignore it.
      if (isGrant(m)) return sent;
      sent.catch(() => {});
    },
    onChooseFolder: m => setFolderQuestion(m),
    onDirect: id => setTarget(members.find(x => x.id === id) ?? null),
    onLaunch: project?.launch ? launch : undefined,
    launch: project?.launch,
    project,
  };
  // Launch always runs the latest delivery, so only the newest delivery card offers it.
  const latestDelivery = [...msgs].reverse().find(m => m.card?.type === 'delivery')?.id;
  const olderActions: MessageActions = { ...actions, onLaunch: undefined };
  const openPins = async () => {
    if (panel === 'pins') { setPanel(''); return; }
    setPanel('pins');
    setPins(await engine.history(channelId, { pinned: true, limit: 50 }).catch(() => msgs.filter(m => m.pinned)));
  };

  // Rows as shown: a button answer its card already records is left out (the New divider counts these).
  const shown = together(msgs.filter(hasRow));
  const arrived = left === null ? 0 : shown.filter(({ m }) => (m.seq ?? 0) > left && m.author.kind !== 'operator').length;
  const isShop = channelId === 'shop';
  const memberFor = (m: M) => members.find(x => x.name === m.author.name && (x.kind === m.author.kind))?.id;
  const parts = project ? s.parts.filter(p => p.projectId === project.id) : [];
  // Who can be written to: the Lead and this milestone's workers, finished ones too.
  const current = members.filter(m => m.kind === 'lead' || m.kind === 'worker' && m.state !== 'offline'
    || parts.some(p => m.id === `worker:${p.id}` && p.milestone === project?.milestone?.index && p.status !== 'cancelled'));
  return (
    <main class="main">
      {isShop
        ? <div class="head"><span class="t shop-title"><Icon name="sparkle" size={15} /> Shop</span><span class="sub">{s.agentRuns ? 'Type what you want. The Shop sets it up and starts work.' : s.agentProblem ? `Agent work paused: ${s.agentProblem}` : 'Messages are saved locally. Agents aren’t connected.'}</span>
            <div class="tools"><button type="button" class="tb" aria-label="Pins" data-tip="Pins" aria-expanded={panel === 'pins'} data-panel-toggle onClick={openPins}><Icon name="pin" /></button><button type="button" class="tb" aria-label="Search" data-tip="Search (⌘K)" onClick={onSearch}><Icon name="search" /></button></div></div>
        : <div class="head project-header"><span class="t" title={project?.name}>{project?.name}</span>{project?.milestone && <span class="pill acc" title={project.milestone.title}>M{project.milestone.index} {project.milestone.title}</span>}
            <div class="tools">
              {project?.launch && (project.launch.running
                ? <><a class="tb" href={project.launch.url} target="_blank" rel="noopener"><Icon name="open" /> {project.launch.url?.replace(/^https?:\/\//, '')}</a>
                    <button type="button" class="tb" title="Stop the running app" onClick={() => void engine.stopLaunch(project.id).catch(fail)}><Icon name="stop" /> Stop app</button></>
                : <button type="button" class="tb acc" title={(project.launch.command ? `Runs: ${project.launch.command}\nStarts the app and opens it` : 'Open the app') + (project.launch.mergedCheckSkipped ? '. Each part passed its own check. The lead chose no check for the merged code.' : '')} onClick={launch}><Icon name="play" /> <span>{project.launch.label}{project.launch.mergedCheckSkipped && <span class="skip-note"> (merged check skipped)</span>}{project.launch.command && <span class="runs">Runs: {project.launch.command}</span>}</span></button>)}
              {project && (project.status === 'running' || project.status === 'waiting' || finishing) && <>{control('pause', 'pause', 'Pause', 'Everyone finishes what they are at, which can take a while. Nothing new starts.')}
                    {control('stop', 'stop', 'Stop', 'Stops everyone at once. Their files stay, but a test that was running starts over later.')}</>}
              {project && (project.status === 'paused' || project.status === 'blocked') && control('resume', 'play', 'Resume', 'Goes on with the work')}
              <button type="button" class="tb" aria-label="Pins" data-tip="Pins" aria-expanded={panel === 'pins'} data-panel-toggle onClick={openPins}><Icon name="pin" /></button>
              <button type="button" class="tb" aria-label="Settings" data-tip="Settings" aria-expanded={panel === 'model'} data-panel-toggle onClick={() => setPanel(panel === 'model' ? '' : 'model')}><Icon name="sliders" /></button>
              <button type="button" class="tb" aria-label="Search" data-tip="Search (⌘K)" onClick={onSearch}><Icon name="search" /></button>
            </div></div>}
      {panel === 'pins' && <div class="popover pins-pop" ref={panelRef}>
        <div class="lbl"><span>Pinned</span><button type="button" class="x" onClick={() => setPanel('')}>✕</button></div>
        {pins.length === 0 && <p class="muted">Nothing pinned yet. The app pins the card you started with and the plan. You can pin any message from its ⋯ menu.</p>}
        {pins.map(p => <button type="button" class="pin-row" onClick={() => { setPanel(''); jumpTo(p.id); }}><b>{p.author.name}</b> {p.text.slice(0, 140) || p.card?.type}<span class="tm">{time(p.at)}</span></button>)}
      </div>}
      {panel === 'model' && project && <div class="popover" ref={panelRef}><ProjectSettings s={s} engine={engine} project={project} onClose={() => setPanel('')} /></div>}
      <div class="msgs" ref={list} onScroll={e => {
        const el = e.currentTarget;
        stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
        setLeft(was => stick.current ? null : was ?? [...msgs].reverse().find(m => m.seq)?.seq ?? 0);
        if (el.scrollTop < 40) void loadOlder();
      }}>
        <div class="spacer"></div>
        {!noMore && msgs.length >= 100 && <button type="button" class="btn load-older" onClick={() => void loadOlder()}>Load older messages</button>}
        {shown.map(({ m, copies }, i) => {
          return <>
            {divider !== null && m.seq && m.seq > divider && !(shown[i - 1]?.m.seq && shown[i - 1].m.seq! > divider) && <div class="newdiv">New</div>}
            {copies.map(copy => <span id={`msg-${copy.id}`} />)}
            <MessageView key={m.id} m={m} me={s.me.initials} onChannel={onChannel} onOpenChannel={onOpenChannel}
              linkedKind={s.channels.find(item => item.id === m.projectChannelId)?.kind}
            onOpenPart={id => s.channels.some(item => item.kind === 'thread' && item.partId === id) || parts.some(p => p.id === id) ? () => onOpenPart(id) : undefined}
            onJump={id => { if (!jumpTo(id)) void loadOlder().then(() => jumpTo(id)); }}
            replying={replyTo?.id === m.id} actions={m.id === latestDelivery ? actions : olderActions}
            agentMemberId={m.author.kind === 'lead' || m.author.kind === 'worker' ? memberFor(m) : undefined}
            recipientName={[m, ...copies].map(x => members.find(member => member.id === x.targetMemberId)?.name).filter(Boolean).join(', ') || undefined} />
          </>;
        })}
        {left !== null && <button type="button" class={`btn to-latest${arrived ? ' pri' : ''}`} onClick={() => { const el = list.current!; el.scrollTop = el.scrollHeight; }}>
          <Icon name="chevron" size={14} /> {arrived ? `${arrived} new message${arrived === 1 ? '' : 's'}` : 'Latest messages'}</button>}
      </div>
      {problem && <p class="send-error action-error" role="alert">{problem} <button type="button" class="x" onClick={() => setProblem('')}>✕</button></p>}
      <div class="typing typing-out" role="status">{activity && <><i></i><i></i><i></i><Doing activity={activity} /></>}</div>
      {folderQuestion && <FolderBrowser engine={engine} start={newFolder ? s.settings.projectsDir : undefined} newFolder={newFolder}
        onClose={() => setFolderQuestion(null)}
        onTypePath={newFolder ? undefined : () => { setReplyTo(folderQuestion); setFolderQuestion(null); }}
        onPick={path => {
          setFolderQuestion(null);
          if (replyTo?.id === folderQuestion.id) setReplyTo(null);
          void engine.answer(folderQuestion.id, path, 'folder').catch(fail);
        }} />}
      <Composer engine={engine} channelId={channelId} projectId={project?.id} members={current}
        placeholder={isShop ? 'Tell the Shop what you want built…' : `Message ${project?.name ?? ''}`}
        replyTo={replyTo} setReplyTo={setReplyTo} offerReplyTo={currentFolderQuestion} target={target} setTarget={setTarget}
        onLocal={cmd => cmd === 'open' ? launch() : setPanel(cmd)} focusKey={channelId} />
    </main>
  );
}

export function InboxView({ s, engine, go }: { s: Snapshot; engine: Engine; go: (channelId: string, messageId?: string) => void }) {
  const open = s.inbox.filter(i => !i.resolved);
  const needs = open.filter(i => i.kind === 'question');
  const rest = open.filter(i => i.kind === 'delivery' || i.kind === 'mention');
  const done = s.inbox.filter(i => i.resolved).slice(0, 20);
  const projectName = (id?: string) => s.projects.find(p => p.id === id)?.name ?? 'Shop';
  const row = (i: (typeof s.inbox)[number]) => (
    <button type="button" key={i.id} class={`card inbox-row ${i.kind === 'question' ? 'men' : i.kind === 'delivery' ? 'ok' : ''}${i.unread ? ' unread' : ''}`}
      onClick={() => { void engine.openInbox(i.id).catch(() => undefined); go(i.channelId, i.messageId); }}>
      <div class="ct">{i.kind === 'question' ? '❓' : i.kind === 'delivery' ? '✓' : '@'} {i.title}
        {i.unread && <span class="pill men" style="margin-left:auto">new</span>}</div>
      <div class="inbox-meta">{projectName(i.projectId)}, {time(i.at)}</div>
      <div>{plain(i.preview)}</div>
    </button>);
  return (
    <main class="main">
      <div class="head"><span class="t">@ Inbox</span><span class="sub">Everything addressed to you, newest first</span></div>
      <div class="msgs inbox-list">
        {open.length === 0 && <div class="sys">Nothing needs you right now. The agents carry on.</div>}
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
