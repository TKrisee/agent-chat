import assert from 'node:assert/strict';
import { it } from 'node:test';
import { initialSettingsTab } from '../ui/settings-tabs.ts';

it('opens MCP servers when a sign-in returns to Settings', () => {
  assert.equal(initialSettingsTab('#settings', 'about'), 'mcp');
});

it('reopens the last section used, or General', () => {
  assert.equal(initialSettingsTab('', 'about'), 'about');
  assert.equal(initialSettingsTab('', 'gone'), 'general');
  assert.equal(initialSettingsTab('', null), 'general');
});
