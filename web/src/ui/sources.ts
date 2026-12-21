import type { McpServer, SkillRefKind } from '../contract';

/** Parses the pasted standard MCP config; null when it isn't one. */
export function parseMcpConfig(text: string): { mcpServers: Record<string, unknown> } | null {
  try {
    const value = JSON.parse(text) as { mcpServers?: unknown };
    const servers = value?.mcpServers;
    if (!servers || typeof servers !== 'object' || Array.isArray(servers) || !Object.keys(servers).length) return null;
    return Object.values(servers).every(s => s && typeof s === 'object' && !Array.isArray(s)) ? { mcpServers: servers as Record<string, unknown> } : null;
  } catch { return null; }
}

/** The editable part of a server, without secret values (those are never sent back). */
export function mcpDraft(server: McpServer): string {
  const spec = server.transport === 'http' ? { url: server.url } : { command: server.command, ...(server.args?.length ? { args: server.args } : {}) };
  return JSON.stringify({ mcpServers: { [server.name]: spec } }, null, 2);
}


/** "branch main, folder .ai/laravel/skill", or nothing for a whole repo on its default branch. */
export function sourceScope(s: { ref?: string; refKind?: SkillRefKind; folder?: string }) {
  return [s.ref && (s.refKind === 'tag' ? `tag ${s.ref}` : `branch ${s.ref}`), s.folder && `folder ${s.folder}`].filter(Boolean).join(', ');
}
