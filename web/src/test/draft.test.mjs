import assert from 'node:assert/strict';
import { it } from 'node:test';
import { draftId } from '../ui/draft.ts';

it('sends the same draft again under its first client ID, and a changed draft under a new one', () => {
  const draft = { channelId: 'c1', text: 'hello', attachmentIds: [] };
  const first = draftId(undefined, draft);
  const retry = draftId(first, { ...draft });
  assert.equal(retry.id, first.id);
  assert.notEqual(draftId(retry, { ...draft, text: 'hello again' }).id, first.id);
  assert.notEqual(draftId(undefined, draft).id, first.id);
});
