import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { mockEngine } from '../mock/engine.ts';
import { reduce } from '../store.ts';

async function boot() {
  const engine = mockEngine();
  let state = { ...(await engine.snapshot()), activity: {} };
  engine.subscribe(state.seq, (seq, event) => { state = reduce(state, seq, event); });
  return { engine, get: () => state };
}

function send(engine, clientId, channelId, text, ping = false) {
  return engine.send({ clientId, channelId, text, ping, attachmentIds: [] });
}

describe('demo engine and store', () => {
  it('creates a project chat with an intake card and plan after a Shop request', async context => {
    context.mock.timers.enable({ apis: ['setTimeout'] });
    const { engine, get } = await boot();
    const before = get().projects.length;
    await send(engine, 'c1', 'shop', 'I want a habit tracker for my team');
    context.mock.timers.tick(2000);
    const state = get();
    assert.equal(state.projects.length, before + 1);
    const project = state.projects.at(-1);
    const channel = `project:${project.id}`;
    assert.ok(state.channels.some(item => item.id === channel));
    assert.ok(state.messages.shop.some(message => message.card?.type === 'intake'));
    assert.ok(state.messages[channel].some(message => message.card?.type === 'plan'));
  });

  it('deduplicates sends by client ID', async context => {
    context.mock.timers.enable({ apis: ['setTimeout'] });
    const { engine, get } = await boot();
    const before = get().messages['project:rp'].length;
    await send(engine, 'same', 'project:rp', 'hello');
    await send(engine, 'same', 'project:rp', 'hello');
    const messages = get().messages['project:rp'];
    assert.equal(messages.filter(message => message.clientId === 'same').length, 1);
    assert.equal(messages.length, before + 1);
  });

  it('marks a message as steered and quotes it in the lead reply', async context => {
    context.mock.timers.enable({ apis: ['setTimeout'] });
    const { engine, get } = await boot();
    await send(engine, 'a', 'project:rp', 'first', true);
    const second = await send(engine, 'b', 'project:rp', 'skip the aisle grouping', true);
    assert.equal(second.steered?.into, 'Lead');
    context.mock.timers.tick(2500);
    const replies = get().messages['project:rp'].filter(message => message.author.kind === 'lead' && message.replyTo?.messageId === second.id);
    assert.equal(replies.length, 1);
    assert.equal(replies[0].mentionsMe, true);
  });

  it('handles exact /pause without a lead turn', async context => {
    context.mock.timers.enable({ apis: ['setTimeout'] });
    const { engine, get } = await boot();
    await send(engine, 'p', 'project:rp', '/pause');
    assert.equal(get().projects.find(project => project.id === 'rp')?.status, 'paused');
    assert.doesNotMatch(get().activity['project:rp'] ?? '', /Lead/);
  });

  it('clears unread and mention counts after reading a channel', async context => {
    context.mock.timers.enable({ apis: ['setTimeout'] });
    const { engine, get } = await boot();
    const invoice = () => get().channels.find(channel => channel.id === 'project:ic');
    assert.equal(invoice()?.mentions, 1);
    await engine.read('project:ic', get().seq);
    assert.deepEqual([invoice()?.unread, invoice()?.mentions], [0, 0]);
  });
});
