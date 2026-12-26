// What a question card asks of the operator.
import type { Card, ChangedFile, InboxItem, Message } from '../contract';

type StartCard = NonNullable<Extract<Card, { type: 'question' }>['start']>;

/** A card only the operator's own button press resolves: an access grant or
 *  the start of a project. A typed reply to one is a normal message. */
export const grantCard = (c?: Card) => c?.type === 'question' && Boolean(c.permission || c.start);

/** The Inbox's number: what is new, and every question until it is answered, also one that was read in the chat. */
export const waitsForYou = (inbox: InboxItem[]) => inbox.filter(i => !i.resolved && (i.unread || i.kind === 'question')).length;

/** The lines of a start card under what the lead understood. */
export function startLines({ existing, adding, first, assuming, installs }: StartCard): { label: string; text: string }[] {
  return [
    { label: "What's already there", text: existing ?? '' },
    { label: "What I'd add", text: adding ?? '' },
    { label: "You'll get first", text: first },
    { label: "I'm assuming", text: assuming },
    { label: 'The app installs', text: installs ? `${installs}. It goes in the app's own folder, so nothing else on your computer changes.` : '' },
  ].filter(line => line.text);
}

const changeWords: Record<ChangedFile['state'], string> = {
  modified: 'changed', added: 'new', untracked: 'new', deleted: 'deleted', unmerged: 'conflicted', pointer: 'submodule commit',
};

/** The operator's files an operator-changes card asks about, each with what happened to it in plain words. */
export function changedFiles(c: Extract<Card, { type: 'question' }>): { path: string; change: string }[] {
  return (c.changes ?? []).map(f => ({ path: f.path, change: changeWords[f.state] }));
}

/** What the operator pressed or chose, by card message: until the app has done it, also after a reload, the
 *  card shows "Saving" instead of offering its buttons again. A start card stays open when only its folder changed. */
export function receivedAnswers(list: Message[]): Map<string, string> {
  const received = new Map<string, string>();
  const starts = new Set(list.filter(x => x.card?.type === 'question' && x.card.start).map(x => x.id));
  for (const { action, text } of list) {
    if (action?.kind !== 'answer' || !action.sourceMessageId || !action.optionId) continue;
    if (action.optionId !== 'folder' || !starts.has(action.sourceMessageId)) received.set(action.sourceMessageId, text);
  }
  return received;
}

/** An agent's message to several others is saved once for each of them. The chat shows it once, with all their names. */
export function together(list: Message[]): { m: Message; copies: Message[] }[] {
  const rows: { m: Message; copies: Message[] }[] = [];
  for (const m of list) {
    const last = rows[rows.length - 1];
    if (last && m.targetMemberId && last.m.targetMemberId && m.author.kind !== 'operator' && m.author.id === last.m.author.id && m.text === last.m.text && m.detail === last.m.detail) {
      last.copies.push(m);
      last.m = { ...last.m, reactions: [...last.m.reactions, ...m.reactions] };
    }
    else rows.push({ m, copies: [] });
  }
  return rows;
}

/** The messages without "Waiting for …" where an agent has answered the operator, in words or with an
 *  emoji. It may still be at work on what they ask for. */
export function unanswered(messages: Message[]): Message[] {
  const answered = new Set(messages.filter(m => !m.targetMemberId && (m.author.kind === 'lead' || m.author.kind === 'worker')).map(m => m.replyTo?.messageId));
  return messages.map(m => m.waiting && (answered.has(m.id) || m.reactions.some(r => r.by)) ? { ...m, waiting: false } : m);
}

/** Whether a question was answered since the operator began a reply to it. One to a question that was answered already stays. */
export const answeredSince = (reply: Message, live: Message[]) => {
  const now = live.find(m => m.id === reply.id)?.card;
  return reply.card?.type === 'question' && !reply.card.answered && now?.type === 'question' && Boolean(now.answered);
};
