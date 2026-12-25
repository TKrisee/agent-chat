import assert from 'node:assert/strict';
import { it } from 'node:test';
import { milestoneOf, partGroups, partsAtWork, partsDone } from '../ui/plan.ts';

const parts = ['merged', 'cancelled', 'running', 'merged', 'blocked', 'queued'].map((status, i) => ({ id: `p${i}`, status }));

it('sorts parts by state, what needs a look first, and leaves empty groups out', () => {
  assert.deepEqual(partGroups(parts).map(g => [g.label, g.parts.map(p => p.id)]),
    [['Stopped', ['p4']], ['In progress', ['p2']], ['Up next', ['p5']], ['Done', ['p0', 'p3']], ['Dropped', ['p1']]]);
  assert.deepEqual(partGroups(parts.slice(0, 1)).map(g => g.label), ['Done']);
});

it('shows nobody at work on a part whose worker stands still', () => {
  const running = [{ id: 'a', status: 'running' }, { id: 'b', status: 'running' }];
  const members = [{ id: 'worker:a', state: 'waiting' }, { id: 'worker:b', state: 'running' }, { id: 'lead:x', state: 'running' }];
  assert.deepEqual(partsAtWork({ parts: running, members }).map(p => p.id), ['b']);
});

it('counts a dropped part neither as done nor as open', () => {
  assert.deepEqual(partsDone(parts), { done: 2, all: 5, percent: 40 });
  assert.deepEqual(partsDone([]), { done: 0, all: 0, percent: 0 });
});

it('takes the current milestone and their number from the plan of that project', () => {
  const milestones = [{ projectId: 'a', index: 1 }, { projectId: 'b', index: 2, name: 'Mails' }, { projectId: 'b', index: 1 }];
  assert.deepEqual(milestoneOf({ milestones }, { id: 'b', milestone: { index: 2 } }), { ...milestones[1], total: 2 });
  assert.equal(milestoneOf({ milestones }, { id: 'b' }), undefined);
});
