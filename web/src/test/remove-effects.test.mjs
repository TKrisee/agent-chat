import assert from 'node:assert/strict';
import { it } from 'node:test';
import { removeEffects } from '../ui/remove-effects.ts';

it('says Remove deletes a folder Slop Machine created', () => {
  assert.deepEqual(removeEffects({ folders: [{ id: 'main', name: 'new', path: '/work/new' }], createdFolder: true, backupBranch: 'slop-machine/before-remove-abcdefgh' }),
    ['Deletes the folder /work/new.']);
});

it('says Remove puts an added folder back and names the server\'s backup branch', () => {
  const folders = [{ id: 'main', name: 'game', path: '/work/game' }, { id: 'f1', name: 'art', path: '/work/art' }];
  assert.deepEqual(removeEffects({ folders, backupBranch: 'slop-machine/before-remove-abcdefgh' }), [
    'Puts /work/game back to the version from when you added it. Files you haven\'t committed stay. Everything you did there since is saved on the branch slop-machine/before-remove-abcdefgh.',
    'Puts /work/art back to the version from when you added it. Files you haven\'t committed stay. Everything you did there since is saved on the branch slop-machine/before-remove-abcdefgh.',
  ]);
});
