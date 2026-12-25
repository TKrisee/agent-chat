import assert from 'node:assert/strict';
import { it } from 'node:test';
import { inOrder, newestSeq, olderPager, prependOlder } from '../ui/older.ts';

const page = (...seqs) => seqs.map(seq => ({ id: `m${seq}`, seq }));

it('sends one request when calls overlap a slow page, and every caller gets that page', async () => {
  const asked = [];
  let release;
  const load = olderPager(before => { asked.push(before); return new Promise(r => { release = () => r(page(101, 102, 103)); }); });
  const scroll = load(200);
  const focus = load(200), again = load(200);
  release();
  assert.deepEqual(await scroll, { page: page(101, 102, 103), joined: false });
  assert.deepEqual(await focus, { page: page(101, 102, 103), joined: true });
  assert.deepEqual(await again, { page: page(101, 102, 103), joined: true });
  assert.deepEqual(asked, [200]);
});

it('moves the cursor back past each page even when the caller still passes the old first message', async () => {
  const asked = [];
  const load = olderPager(async before => { asked.push(before); return page(before - 2, before - 1); });
  await load(200);
  await load(200);
  assert.deepEqual(asked, [200, 198]);
});

it('lets a failed request be retried, and a caller that joined it gets null', async () => {
  let fail = true;
  const load = olderPager(async () => { await Promise.resolve(); if (fail) throw new Error('offline'); return page(1); });
  const owner = load(5), joined = load(5);
  await assert.rejects(owner);
  assert.equal(await joined, null);
  fail = false;
  assert.deepEqual(await load(5), { page: page(1), joined: false });
});

it('never shows a message twice when the same page arrives again', () => {
  const loaded = prependOlder(page(1, 2), page(3));
  assert.deepEqual(prependOlder(page(1, 2), loaded).map(m => m.id), ['m1', 'm2', 'm3']);
  assert.deepEqual(prependOlder([...page(1), ...page(1)], []).map(m => m.id), ['m1']);
});

it('keeps a changed old message in its place, and leaves it out while its page is not loaded', () => {
  const live = [...page(201, 202), { id: 'm5', seq: 5, pinned: false }];
  assert.deepEqual(inOrder([], live), page(201, 202));
  assert.deepEqual(inOrder(page(4, 5, 6), live), [...page(4), live[2], ...page(6, 201, 202)]);
});

it('finds the newest message that fits, not an old one that changed', () => {
  const live = [...page(201, 202, 203), { id: 'm5', seq: 5 }];
  assert.equal(newestSeq(live, 201, m => m.id !== 'm203'), 202);
  assert.equal(newestSeq(live, 201, m => m.id === 'm5'), 0);
  assert.equal(newestSeq([], undefined, () => true), 0);
});
