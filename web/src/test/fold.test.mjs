import assert from 'node:assert/strict';
import { it } from 'node:test';
import { partFolds } from '../ui/fold.ts';

const app = (id, ch, extra = {}) => ({ id, kind: 'app', projectChannelId: ch, text: id, ...extra });
const channels = [{ id: 't1', kind: 'thread', partId: 'p1' }, { id: 't2', kind: 'thread', partId: 'p2' }, { id: 'project:x', kind: 'project' }];

it('folds a part\'s technical rows into its latest row and leaves the rest alone', () => {
  const msgs = [app('a', 't1'), { id: 'talk', kind: 'agent', text: 'hi' }, app('b', 't2'), app('c', 't1'), app('d', 't1'), app('e', 'project:x'), app('card', 't1', { card: { type: 'delivery' } })];
  const f = partFolds(msgs, channels);
  assert.equal(f.get('a'), null);
  assert.equal(f.get('c'), null);
  assert.deepEqual(f.get('d').map(m => m.id), ['a', 'c', 'd']);
  for (const id of ['talk', 'b', 'e', 'card']) assert.equal(f.has(id), false, id);
});
