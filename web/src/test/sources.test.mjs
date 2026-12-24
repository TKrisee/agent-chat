import assert from 'node:assert/strict';
import { it } from 'node:test';
import { mcpDraft, parseMcpConfig } from '../ui/sources.ts';

it('accepts the standard mcpServers object and nothing else', () => {
  assert.deepEqual(parseMcpConfig('{"mcpServers":{"boost":{"command":"php","args":["artisan","boost:mcp"]}}}'),
    { mcpServers: { boost: { command: 'php', args: ['artisan', 'boost:mcp'] } } });
  for (const text of ['', 'not json', '{}', '{"mcpServers":{}}', '{"mcpServers":[]}', '{"mcpServers":{"x":"cmd"}}', '{"boost":{"command":"php"}}'])
    assert.equal(parseMcpConfig(text), null, text);
});

it('edits a server without echoing secrets', () => {
  const draft = JSON.parse(mcpDraft({ id: 'a', name: 'docs', transport: 'http', url: 'https://x', headerKeys: ['Authorization'] }));
  assert.deepEqual(draft, { mcpServers: { docs: { url: 'https://x' } } });
  assert.deepEqual(JSON.parse(mcpDraft({ id: 'b', name: 'boost', transport: 'stdio', command: 'php', args: ['artisan'], envKeys: ['TOKEN'] })),
    { mcpServers: { boost: { command: 'php', args: ['artisan'] } } });
});
