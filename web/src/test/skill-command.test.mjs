import assert from 'node:assert/strict';
import { it } from 'node:test';
import { parseSkillCommand } from '../ui/skillCommand.ts';

const skills = [{ name: 'bro' }, { name: 'tdd' }, { name: 'status' }];

it('turns /skill text into a skill command with the rest as text', () => {
  assert.deepEqual(parseSkillCommand('/bro', skills), { skill: 'bro', rest: '' });
  assert.deepEqual(parseSkillCommand('/tdd @Worker 2 fix the total\nplease', skills), { skill: 'tdd', rest: '@Worker 2 fix the total\nplease' });
  assert.deepEqual(parseSkillCommand('  /BRO what?  ', skills), { skill: 'bro', rest: 'what?' });
  assert.deepEqual(parseSkillCommand('/status', skills), { skill: 'status', rest: '' });
});

it('leaves app commands, unknown names and ordinary text alone', () => {
  assert.equal(parseSkillCommand('/model', skills), null);
  assert.equal(parseSkillCommand('/nope do it', skills), null);
  assert.equal(parseSkillCommand('please /bro', skills), null);
  assert.equal(parseSkillCommand('/bro/x', skills), null);
});

it('lists only operator skills in the / menu unless the engine says otherwise', async () => {
  const { isOperatorSkill } = await import('../ui/skillCommand.ts');
  assert.equal(isOperatorSkill({ name: 'bro' }), true);
  assert.equal(isOperatorSkill({ name: 'check-commands' }), false);
  assert.equal(isOperatorSkill({ name: 'check-commands', command: true }), true);
  assert.equal(isOperatorSkill({ name: 'bro', command: false }), false);
});
