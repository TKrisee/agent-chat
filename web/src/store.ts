import type { Snapshot, EngineEvent, Message } from './contract';

const upsert = <T extends { id: string }>(list: T[], x: T, front = false) => {
  const i = list.findIndex(y => y.id === x.id);
  if (i >= 0) { const c = list.slice(); c[i] = x; return c; }
  return front ? [x, ...list] : [...list, x];
};

export function reduce(s: Snapshot, seq: number, ev: EngineEvent): Snapshot {
  if (ev.type === 'activity') {
    const { channelId, ...now } = ev.data;
    const activity = channelId ? { ...s.activity } : {};
    if (channelId && now.text) activity[channelId] = now;
    else if (channelId) delete activity[channelId];
    return { ...s, activity };
  }
  // Fresh usage readings replace the whole list, including an empty one; they carry no sequence.
  if (ev.type === 'usage') return { ...s, usage: ev.data.usage };
  if (seq <= s.seq) return s; // duplicate
  const n: Snapshot = { ...s, seq };
  switch (ev.type) {
    case 'message.created': case 'message.updated': {
      const m: Message = ev.data;
      n.messages = { ...s.messages, [m.channelId]: upsert(s.messages[m.channelId] ?? [], m) };
      return n;
    }
    case 'project.updated': n.projects = upsert(s.projects, ev.data); return n;
    case 'channel.updated': n.channels = upsert(s.channels, ev.data); return n;
    case 'part.updated': n.parts = upsert(s.parts, ev.data); return n;
    case 'milestone.updated': n.milestones = upsert(s.milestones, ev.data); return n;
    case 'member.updated': n.members = upsert(s.members, ev.data); return n;
    case 'inbox.updated': n.inbox = upsert(s.inbox, ev.data, true); return n;
    case 'settings.updated': n.settings = ev.data; return n;
    default: return n;
  }
}
