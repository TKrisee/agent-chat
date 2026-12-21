import type { State } from '../store';
import type { Project } from '../contract';
import { Icon } from './icons';
import { plain } from './Markdown';

const dot = (p: Project) => p.status === 'running' ? 'work' : p.status === 'done' ? 'done' : p.status === 'blocked' ? 'bad' : 'pause';

export function Sidebar({ s, sel, go, onSearch, updateReady }: { s: State; sel: string; go: (channelId: string) => void; onSearch: () => void; updateReady?: boolean }) {
  const inboxOpen = s.inbox.filter(i => !i.resolved).length;
  const inboxUnread = s.inbox.filter(i => i.unread && !i.resolved).length;
  const item = (id: string, ic: any, icCls: string, nm: string, st: any, unread: number, mentions: number) => (
    <div class={`item${sel === id ? ' sel' : ''}${unread && sel !== id ? ' unread' : ''}`} onClick={() => go(id)}>
      <div class={`ic ${icCls}`}>{ic}</div>
      <div class="meta"><div class="nm">{nm}</div><div class="st">{st}</div></div>
      {sel !== id && (mentions ? <span class="badge men">{mentions}</span> : unread ? <span class="badge">{unread}</span> : null)}
    </div>
  );
  return (
    <aside class="side">
      <div class="brand"><div class="logo">A</div>Agent Chat</div>
      <button type="button" class="search" onClick={onSearch}><Icon name="search" /> Search everything <kbd>⌘K</kbd></button>
      <div class="nav">
        {item('shop', <Icon name="sparkle" size={17} />, 'sy', 'Shop', 'New requests and follow-ups', 0, 0)}
        {item('inbox', <Icon name="at" size={17} />, 'sy', 'Inbox', inboxOpen ? `${inboxOpen} for you` : 'Nothing for you', inboxUnread, inboxUnread)}
        <div class="sec"><span>Projects</span><span>{s.projects.length}</span></div>
        {s.projects.map(p => {
          const ch = s.channels.find(c => c.projectId === p.id && c.kind === 'project');
          return ch && item(ch.id, p.initials, `c${p.color}`, p.name,
            <><span class={`dot ${dot(p)}`}></span> {plain(p.statusText)}</>, ch?.unread ?? 0, ch?.mentions ?? 0);
        })}
      </div>
      <div class="me"><div class="av op">{s.me.initials}</div><div><div style="color:var(--tx0);font-weight:600">{s.me.name}</div><div style="font-size:12px;color:var(--tx3)">Operator</div></div><button type="button" class="gear" title={updateReady ? 'Settings, update available' : 'Settings'} aria-label={updateReady ? 'Settings, update available' : 'Settings'} onClick={() => go('settings')}><Icon name="gear" size={18} />{updateReady && <i class="gear-dot" />}</button></div>
    </aside>
  );
}
