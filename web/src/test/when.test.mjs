import assert from 'node:assert/strict';
import { it } from 'node:test';
import { usageWindowNotes, withDay } from '../ui/when.ts';

it('shows the exact date of a reset', () => {
  const now = new Date(2026, 11, 20, 16, 45);
  assert.equal(withDay(new Date(2026, 11, 20, 23, 35).toISOString(), now), 'Sun 20 Dec, 23:35');
  assert.equal(withDay(new Date(2026, 11, 22, 8, 0).toISOString(), now), 'Tue 22 Dec, 08:00');
  assert.equal(withDay(new Date(2027, 0, 2, 8, 0).toISOString(), now), 'Sat 2 Jan 2027, 08:00');
});

it('says when a usage window resets, and when an old reading was made', () => {
  const now = new Date(2026, 11, 20, 16, 45);
  const observed = new Date(2026, 11, 20, 12, 0).toISOString();
  const future = new Date(2026, 11, 26, 23, 35).toISOString();
  assert.deepEqual(usageWindowNotes(true, future, observed, now), ['Resets Sat 26 Dec, 23:35']);
  assert.deepEqual(usageWindowNotes(false, future, observed, now), ['Resets Sat 26 Dec, 23:35', 'Last seen Sun 20 Dec, 12:00']);
  assert.deepEqual(usageWindowNotes(true, observed, observed, now), []);
});
