import assert from 'node:assert/strict';
import { it } from 'node:test';
import { modelLine, modelShort } from '../ui/providers.ts';

it('names the model and effort an agent works with', () => {
  const providers = [{ provider: 'claude', models: [{ id: 'sonnet', label: 'Sonnet 5.6' }] }];
  assert.equal(modelLine({ provider: 'claude', model: 'sonnet', effort: 'high' }, providers), 'Claude Sonnet 5.6, high effort');
  assert.equal(modelLine({ provider: 'claude', model: 'older-model' }, providers), 'Claude older-model');
  assert.equal(modelLine({}, providers), '');
  assert.equal(modelShort({ provider: 'claude', model: 'sonnet', effort: 'high' }, providers), 'Sonnet 5.6, high');
  assert.equal(modelShort({}, providers), '');
});
