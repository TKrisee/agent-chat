import { useUpdate } from './useUpdate';
import { useEffect, useRef, useState } from 'preact/hooks';
import type { Engine, Message as M } from '../contract';
import { reduce, type State } from '../store';
import { DEMO } from '../engine';
import { Sidebar } from './Sidebar';
import { Chat, InboxView, jumpTo } from './Chat';
import { ShopLive, ProjectPanel } from './Live';
import { PartInfo, PartThread } from './Thread';
import { SettingsView, SkillsView } from './Settings';
import { SearchOverlay, Viewer, type ViewerItem } from './Overlays';
import { slug } from './format';
import { plain } from './Markdown';

const PAGES = ['inbox', 'settings', 'skills'];

export function App({ engine }: { engine: Engine }) {
  const update = useUpdate(engine);
  const [s, setS] = useState<State | null>(null);
  const [problem, setProblem] = useState('');
  const [reload, setReload] = useState(0);
  // The MCP sign-in callback returns to /#settings.
  const [sel, setSel] = useState(() => location.hash === '#settings' ? 'settings' : new URLSearchParams(location.search).get('c') ?? 'shop');
  const [partID, setPartID] = useState<string | null>(() => new URLSearchParams(location.search).get("part"));
  const [focus, setFocus] = useState<{ id: string; n: number } | undefined>();
  const [searching, setSearching] = useState(false);
  const unreadHold = useRef<string>();
  const [viewer, setViewer] = useState<{ items: ViewerItem[]; index: number } | null>(null);

  useEffect(() => {
    let disposed = false;
    let disconnect = () => {};
    const connect = async () => {
      try {
        const snapshot = await engine.snapshot();
        if (disposed) return;
        setS({ ...snapshot, activity: snapshot.activity ?? {} });
        setProblem('');
        disconnect = engine.subscribe(snapshot.seq, (seq, event) => {
          if (disposed) return;
          if (event.type === 'resync') { disconnect(); void connect(); }
          else setS(current => current ? reduce(current, seq, event) : current);
        });
      } catch (error) {
        if (!disposed) setProblem(error instanceof Error ? error.message : 'Could not load Agent Chat');
      }
    };
    void connect();
    return () => { disposed = true; disconnect(); };
  }, [engine, reload]);

  useEffect(() => {
    const key = (e: KeyboardEvent) => { if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') { e.preventDefault(); setSearching(true); } };
    window.addEventListener('keydown', key);
    return () => window.removeEventListener('keydown', key);
  }, []);

  const selected = s?.channels.find(c => c.id === sel);
  const channelId = selected || PAGES.includes(sel) ? sel : 'shop';
  const channel = selected ?? s?.channels.find(c => c.id === channelId);
  const part = channel?.projectId && partID ? s?.parts.find(p => p.id === partID && p.projectId === channel.projectId) : undefined;
  const threadChannel = part ? s?.channels.find(c => c.kind === 'thread' && c.partId === part.id) : undefined;

  useEffect(() => {
    if (channel && channel.id !== unreadHold.current && (channel.unread || channel.mentions) && s) void engine.read(channel.id, s.seq).catch(() => undefined);
  }, [engine, channel?.id, channel?.unread, channel?.mentions, s?.seq]);
  useEffect(() => {
    if (threadChannel && threadChannel.id !== unreadHold.current && (threadChannel.unread || threadChannel.mentions) && s) void engine.read(threadChannel.id, s.seq).catch(() => undefined);
  }, [engine, threadChannel?.id, threadChannel?.unread, threadChannel?.mentions, s?.seq]);
  // Notifications for @you (09: deliveries, questions, problems), only while the tab is hidden.
  useEffect(() => {
    if (!s || s.settings.notifications === 'off' || !('Notification' in window)) return;
    if (Notification.permission === 'default') void Notification.requestPermission();
  }, [s?.settings.notifications]);
  const [notified] = useState(() => new Set<string>());
  useEffect(() => {
    if (!s || s.settings.notifications === 'off' || !('Notification' in window) || Notification.permission !== 'granted') return;
    for (const item of s.inbox) {
      if (!item.unread || item.resolved || notified.has(item.id)) continue;
      notified.add(item.id);
      if (document.hidden) new Notification(plain(item.title), { body: plain(item.preview), tag: item.id });
    }
  }, [s?.inbox]);

  const go = (id: string, messageId?: string, threadOf?: string) => {
    unreadHold.current = undefined;
    const destination = s?.channels.find(c => c.id === id);
    if (destination?.kind === 'thread') {
      const owner = s?.channels.find(c => c.projectId === destination.projectId && c.kind === 'project');
      if (!owner) return;
      setSel(owner.id); setPartID(destination.partId ?? null);
    } else {
      setSel(id); setPartID(threadOf ?? null);
    }
    history.replaceState(null, '', `?c=${encodeURIComponent(destination?.kind === 'thread' ? s!.channels.find(c => c.projectId === destination.projectId && c.kind === 'project')!.id : id)}`);
    if (messageId) setFocus({ id: messageId, n: Date.now() });
  };
  useEffect(() => {
    const openSettings = () => {
      if (location.hash !== '#settings') return;
      setSel('settings');
      setPartID(null);
    };
    window.addEventListener('hashchange', openSettings);
    return () => window.removeEventListener('hashchange', openSettings);
  }, []);
  useEffect(() => { // message links: ?c=channel#m=<id>
    const m = /#m=([\w-]+)/.exec(location.hash);
    if (s && m) { setFocus({ id: m[1], n: Date.now() }); history.replaceState(null, '', location.pathname + location.search); }
  }, [Boolean(s)]);

  if (problem || !s) {
    return <main class="boot-screen">
      <h1>Agent Chat</h1>
      <p role={problem ? 'alert' : 'status'}>{problem || 'Loading…'}</p>
      {problem && <button class="btn" type="button" onClick={() => { setProblem(''); setReload(v => v + 1); }}>Try again</button>}
    </main>;
  }

  const goSlug = (name: string) => {
    const project = s.projects.find(p => slug(p.name) === name);
    const destination = project && s.channels.find(c => c.projectId === project.id && c.kind === 'project');
    if (destination) go(destination.id);
  };
  const openAttachment = (m: M, index: number) => {
    const items: ViewerItem[] = m.attachments.map(a => ({ attachment: a, messageId: m.id, channelId: m.channelId, at: m.at, authorName: m.author.name }));
    setViewer({ items, index });
  };
  const markUnread = async (m: M) => {
    unreadHold.current = m.channelId;
    try { await engine.markUnread(m.id); }
    catch (error) { unreadHold.current = undefined; throw error; }
  };
  const threadActions = {
    onReact: (m: M, emoji: string, on: boolean) => void engine.react(m.id, emoji, on).catch(() => undefined),
    onEdit: (m: M, text: string) => engine.edit(m.id, text),
    onOpenAttachment: openAttachment,
    onMarkUnread: (m: M) => void markUnread(m).catch(() => undefined),
    onPin: (m: M, on: boolean) => void engine.pin(m.id, on).catch(() => undefined),
    onDelete: (m: M) => { if (confirm('Delete this message? Anything an agent already did with it stays done.')) void engine.remove(m.id).catch(() => undefined); },
  };
  const page = channelId === 'inbox' || channelId === 'settings' || channelId === 'skills';
  return (
    <div class={`app${page ? ' no-right' : ''}`}>
      <Sidebar s={s} sel={channelId} go={go} onSearch={() => setSearching(true)} updateReady={update.status?.state === 'available'} />
      {channelId === 'inbox' ? <InboxView s={s} engine={engine} go={go} />
        : channelId === 'settings' ? <SettingsView s={s} engine={engine} onSkills={() => go('skills')} update={update} />
        : channelId === 'skills' ? <SkillsView engine={engine} onBack={() => go('settings')} />
        : part ? <PartThread key={part.id} channel={threadChannel} part={part} s={s} engine={engine} focusMessage={focus?.id} onClose={() => setPartID(null)} actions={threadActions} />
        : <Chat key={channelId} s={s} engine={engine} channelId={channelId} onChannel={goSlug} onOpenChannel={go}
            onOpenPart={id => { setPartID(id); }} onOpenAttachment={openAttachment} onMarkUnread={markUnread} onSearch={() => setSearching(true)}
            demo={DEMO} focusMessage={focus && !part ? focus.id : undefined} />}
      {channelId === 'shop' && <ShopLive s={s} go={go} />}
      {!page && part
        ? <PartInfo part={part} />
        : !page && channel?.projectId && <ProjectPanel s={s} engine={engine} projectId={channel.projectId} onOpenPart={id => setPartID(id)}
            onOpenFile={(items, index) => setViewer({ items, index })} />}
      {searching && <SearchOverlay s={s} engine={engine} projectId={channel?.projectId} onClose={() => setSearching(false)} go={go} />}
      {viewer && <Viewer items={viewer.items} index={viewer.index} onClose={() => setViewer(null)}
        onJump={item => { go(item.channelId, item.messageId); requestAnimationFrame(() => jumpTo(item.messageId)); }} />}
      {DEMO && <div class="demo">Demo with mock data. No real agents run.</div>}
    </div>
  );
}
