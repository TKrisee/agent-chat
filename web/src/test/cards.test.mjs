import assert from 'node:assert/strict';
import { it } from 'node:test';
import { answeredSince, changedFiles, grantCard, receivedAnswers, startLines, together, unanswered, waitsForYou } from '../ui/cards.ts';

it('shows only what a start card says, and takes no typed text as its Start', () => {
  const start = { adding: 'A reminder the day before.', first: 'A booking page.', assuming: 'One barber.' };
  assert.deepEqual(startLines(start).map(line => line.label), ["What I'd add", "You'll get first", "I'm assuming"]);
  assert.equal(startLines({ ...start, existing: 'A page with your opening hours.' })[0].text, 'A page with your opening hours.');
  assert.match(startLines({ ...start, installs: 'Godot, a free game engine' }).at(-1).text, /^Godot, a free game engine\. It goes in the app's own folder/);
  assert.equal(grantCard({ type: 'question', question: 'You want bookings.', start }), true);
  assert.equal(grantCard({ type: 'question', question: 'Which colour?' }), false);
});

it('remembers what was pressed after a reload, so the card keeps saying Saving', () => {
  const list = [
    { id: 'grant', card: { type: 'question' } },
    { id: 'start', card: { type: 'question', start: {} } },
    { id: 'reply', text: 'Allow', action: { kind: 'answer', sourceMessageId: 'grant', optionId: 'allow' } },
    { id: 'typed', text: 'Blue', action: { kind: 'answer', sourceMessageId: 'other' } },
    { id: 'moved', text: '/Users/me/Shop', action: { kind: 'answer', sourceMessageId: 'start', optionId: 'folder' } },
  ];
  assert.deepEqual([...receivedAnswers(list)], [['grant', 'Allow']]);
});

it('lists the files an operator-changes card asks about in plain words', () => {
  const card = { type: 'question', question: 'Are these yours?', assumption: 'Files: a.txt, b.txt', continuing: '', blocking: true, changes: [
    { path: 'a.txt', state: 'modified' },
    { path: 'b.txt', state: 'untracked' },
  ] };
  assert.deepEqual(changedFiles(card), [{ path: 'a.txt', change: 'changed' }, { path: 'b.txt', change: 'new' }]);
});

it('shows an agent\'s message to several others once, with everyone it is for', () => {
  const told = (id, to, text = 'Start it without a window.', author = 'lead') => ({ id, author: { id: author, kind: 'lead' }, text, targetMemberId: to, reactions: [id] });
  const rows = together([told('a', 'w1'), told('b', 'w2'), told('c', 'w1', 'Other news.'), told('d'), told('e')]);
  assert.deepEqual(rows.map(row => [row.m.id, row.copies.map(copy => copy.id)]), [['a', ['b']], ['c', []], ['d', []], ['e', []]]);
  // A reaction to any of the copies shows on the one message.
  assert.deepEqual(rows[0].m.reactions, ['a', 'b']);
});

it('stops waiting for an answer once an agent has given one', () => {
  const said = (id, kind, replyTo, reactions = []) => ({ id, author: { kind }, replyTo: replyTo && { messageId: replyTo }, waiting: kind === 'operator', reactions });
  const seen = unanswered([said('a', 'operator'), said('b', 'operator'), said('c', 'operator', undefined, [{ emoji: '👍', by: 'Worker 1' }]),
    said('d', 'operator', 'b', [{ emoji: '🎉' }]), said('e', 'lead', 'a'), { ...said('f', 'worker', 'b'), targetMemberId: 'lead:1' }]);
  assert.deepEqual(seen.filter(m => m.waiting).map(m => m.id), ['b', 'd']);
});

it('counts a question in the Inbox until it is answered, not until it is read', () => {
  const item = (kind, unread, resolved = false) => ({ kind, unread, resolved });
  assert.equal(waitsForYou([item('question', false), item('question', true), item('delivery', true)]), 3);
  assert.equal(waitsForYou([item('question', false, true), item('delivery', false), item('mention', false)]), 0);
});

it('lets go of a reply once its question is answered, but not of one to an answered question', () => {
  const asked = { id: 'q', card: { type: 'question', question: 'Which colour?' } };
  const done = { id: 'q', card: { ...asked.card, answered: 'Blue' } };
  assert.equal(answeredSince(asked, [asked]), false);
  assert.equal(answeredSince(asked, [done]), true);
  assert.equal(answeredSince(done, [done]), false);
});
