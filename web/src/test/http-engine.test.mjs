import assert from 'node:assert/strict';
import { it } from 'node:test';
import { httpEngine } from '../http-engine.ts';

it('connects again from the last change when the app has gone silent', t => {
  const opened = [];
  t.mock.timers.enable({ apis: ['setInterval', 'Date'] });
  globalThis.EventSource = class extends EventTarget {
    constructor(url) { super(); this.url = url; opened.push(this); }
    close() { this.closed = true; }
    say(type, id = '') { this.dispatchEvent(Object.assign(new Event(type), { data: '{}', lastEventId: id })); }
  };
  t.after(() => { delete globalThis.EventSource; });

  const seen = [];
  const stop = httpEngine().subscribe(7, seq => seen.push(seq));
  opened[0].say('message.created', '8');
  for (let i = 0; i < 8; i++) { t.mock.timers.tick(15_000); opened[0].say('keepalive'); }
  assert.equal(opened.length, 1); // a quiet project is no lost connection

  t.mock.timers.tick(45_000);
  assert.deepEqual(opened.map(c => [c.url, Boolean(c.closed)]), [['/api/events?since=7', true], ['/api/events?since=8', false]]);
  opened[1].say('message.updated', '9');
  assert.deepEqual(seen, [8, 9]);

  stop();
  t.mock.timers.tick(90_000);
  assert.equal(opened.length, 2);
  assert.equal(opened[1].closed, true);
});
