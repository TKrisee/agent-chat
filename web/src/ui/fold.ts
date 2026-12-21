// Technical app rows of one part fold into that part's latest row.
import type { Channel, Message } from '../contract';

/** id -> null (hidden, folded into a later row) or the part's rows in order (shown at this row, folded). */
export function partFolds(msgs: Message[], channels: Pick<Channel, 'id' | 'kind' | 'partId'>[]): Map<string, Message[] | null> {
  const byPart = new Map<string, Message[]>();
  for (const m of msgs) {
    const partId = m.kind === 'app' && !m.card && m.projectChannelId ? channels.find(c => c.id === m.projectChannelId && c.kind === 'thread')?.partId : undefined;
    if (partId) byPart.set(partId, [...(byPart.get(partId) ?? []), m]);
  }
  const out = new Map<string, Message[] | null>();
  for (const rows of byPart.values()) {
    if (rows.length < 2) continue;
    rows.slice(0, -1).forEach(r => out.set(r.id, null));
    out.set(rows[rows.length - 1].id, rows);
  }
  return out;
}
