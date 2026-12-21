import assert from 'node:assert/strict';
import { it } from 'node:test';
import { usageWindowRemaining, usageWindowTiming, usageWindowTip, withDay } from '../ui/when.ts';

it('shows the exact date of a reset', () => {
  const now = new Date(2026, 11, 20, 16, 45);
  assert.equal(withDay(new Date(2026, 11, 20, 23, 35).toISOString(), now), 'Sun 20 Dec, 23:35');
  assert.equal(withDay(new Date(2026, 11, 22, 8, 0).toISOString(), now), 'Tue 22 Dec, 08:00');
  assert.equal(withDay(new Date(2027, 0, 2, 8, 0).toISOString(), now), 'Sat 2 Jan 2027, 08:00');
});


it('shows exact future resets on last-seen windows and omits expired resets', () => {
  const now = new Date(2026, 11, 20, 16, 45);
  const observed = new Date(2026, 11, 20, 12, 0).toISOString();
  const future = new Date(2026, 11, 20, 23, 35).toISOString();
  assert.equal(usageWindowTiming(false, future, observed, now), '. Last seen Sun 20 Dec, 12:00. Resets Sun 20 Dec, 23:35');
  assert.equal(usageWindowTiming(false, observed, observed, now), '. Last seen Sun 20 Dec, 12:00');
});

it('puts the reset, staleness and reserve in the usage hover text', () => {
  const now = new Date(2026, 11, 20, 16, 45);
  const observed = new Date(2026, 11, 20, 12, 0).toISOString();
  const future = new Date(2026, 11, 26, 23, 35).toISOString();
  assert.equal(usageWindowTip(true, 5, future, observed, now), 'Resets Sat 26 Dec, 23:35\nNew worker runs and consultations pause at 5 % left');
  assert.equal(usageWindowTip(false, 0, future, observed, now), 'Resets Sat 26 Dec, 23:35\nLast seen Sun 20 Dec, 12:00');
  assert.equal(usageWindowTip(true, 0, observed, observed, now), '');
});

it('uses the exact provider reserve boundary and distinguishes values rounded to it', () => {
  for (const [usedPct, expected, warn] of [
    [56, '44', false], [94.6, '5.4', false], [94.999, '>5', false],
    [95, '5', true], [95.2, '4.8', true], [95.001, '<5', true], [100, '0', true],
  ]) {
    const { left, atReserve, label } = usageWindowRemaining(usedPct, 5);
    assert.equal(left, 100 - usedPct);
    assert.equal(atReserve, warn);
    assert.equal(label, expected);
  }
  assert.equal(usageWindowRemaining(99.9, 0).atReserve, false);
  assert.equal(usageWindowRemaining(100, 0).atReserve, true);
});
