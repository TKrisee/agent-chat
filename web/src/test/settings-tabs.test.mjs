import assert from 'node:assert/strict';
import { it } from 'node:test';
import { SETTINGS_TABS, initialSettingsTab } from '../ui/settings-tabs.ts';

it('opens MCP servers when a sign-in returns to Settings', () => {
  assert.equal(initialSettingsTab('#settings', 'about'), 'mcp');
});

it('reopens the last section used, or General', () => {
  assert.equal(initialSettingsTab('', 'about'), 'about');
  assert.equal(initialSettingsTab('', 'gone'), 'general');
  assert.equal(initialSettingsTab('', null), 'general');
});

it('lists every section once', () => {
  const ids = SETTINGS_TABS.map(t => t.id);
  assert.deepEqual(ids, ['general', 'models', 'providers', 'mcp', 'app', 'about']);
});
