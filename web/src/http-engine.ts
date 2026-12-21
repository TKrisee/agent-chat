import type { FolderListing, SkillFile, Attachment, Engine, EngineEvent, LocalSkill, McpServer, McpSignIn, McpSignInStatus, Message, ProjectFile, SearchHit, SkillRefreshResult, SkillSourceResolution, SkillsView, Snapshot, UpdateStatus } from './contract';

const eventTypes = [
  'message.created', 'message.updated', 'project.updated', 'channel.updated',
  'part.updated', 'milestone.updated', 'member.updated', 'inbox.updated',
  'usage.updated', 'settings.updated', 'activity',
] as const;

async function responseData<T>(response: Response): Promise<T> {
  if (!response.ok) {
    const body = await response.json().catch(() => null) as { error?: string } | null;
    throw new Error(body?.error || `Agent Chat request failed (${response.status})`);
  }
  return await response.json() as T;
}

export function httpEngine(): Engine {
  let bootstrap: Promise<void> | undefined;
  async function establishSession(): Promise<void> {
    const fragment = new URLSearchParams(location.hash.slice(1));
    const token = fragment.get('t');
    if (!token) return;
    if (!/^[0-9a-f]{64}$/.test(token)) throw new Error('Open Agent Chat from its launch URL');

    const response = await fetch('/api/session', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { Authorization: `Bearer ${token}` },
    });
    if (!response.ok) {
      // A reload between the successful exchange and URL cleanup can leave
      // the old token in place when the session cookie has already arrived.
      const current = await fetch('/api/snapshot', { credentials: 'same-origin' });
      if (!current.ok) await responseData(response);
    }
    fragment.delete('t');
    const remainder = fragment.toString();
    history.replaceState(null, '', location.pathname + location.search + (remainder ? `#${remainder}` : ''));
  }

  async function session() {
    bootstrap ??= establishSession().catch(error => {
      bootstrap = undefined;
      throw error;
    });
    await bootstrap;
  }

  async function post<T>(endpoint: string, command: object): Promise<T> {
    await session();
    const response = await fetch(endpoint, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(command),
    });
    return responseData<T>(response);
  }

  async function get<T>(endpoint: string): Promise<T> {
    await session();
    return responseData<T>(await fetch(endpoint, { credentials: 'same-origin' }));
  }

  function uploadFile(endpoint: string, form: FormData, onProgress?: (fraction: number) => void): Promise<unknown> {
    // XMLHttpRequest because fetch has no upload progress. Same-origin cookie auth.
    return session().then(() => new Promise((resolve, reject) => {
      const request = new XMLHttpRequest();
      request.open('POST', endpoint);
      request.withCredentials = true;
      request.upload.onprogress = event => { if (event.lengthComputable) onProgress?.(event.loaded / event.total); };
      request.onload = () => {
        let body: { ok?: boolean; error?: string } | null = null;
        try { body = JSON.parse(request.responseText); } catch { /* handled below */ }
        if (request.status >= 200 && request.status < 300 && body) resolve(body);
        else reject(new Error(body?.error || `Upload failed (${request.status})`));
      };
      request.onerror = () => reject(new Error('Upload failed: the app is not reachable'));
      request.send(form);
    }));
  }

  return {
    async snapshot() {
      await session();
      return responseData<Snapshot>(await fetch('/api/snapshot', { credentials: 'same-origin' }));
    },
    subscribe(since, on) {
      const connection = new EventSource(`/api/events?since=${since}`);
      let latest = since;
      let resyncing = false;
      const resync = () => {
        if (resyncing) return;
        resyncing = true;
        connection.close();
        on(latest, { type: 'resync', data: {} });
      };
      connection.addEventListener('resync', resync);
      for (const type of eventTypes) {
        connection.addEventListener(type, raw => {
          const event = raw as MessageEvent<string>;
          if (type === 'activity') {
            try {
              const data = JSON.parse(event.data) as { channelId: string; text: string };
              if (typeof data.channelId !== 'string' || typeof data.text !== 'string') return resync();
              on(latest, { type, data });
            } catch {
              return resync();
            }
            return;
          }
          const sequence = Number(event.lastEventId);
          if (!Number.isSafeInteger(sequence) || sequence < 1) return resync();
          if (sequence <= latest) return;
          if (sequence !== latest + 1) return resync();
          let data: EngineEvent['data'];
          try {
            data = JSON.parse(event.data) as EngineEvent['data'];
          } catch {
            return resync();
          }
          latest = sequence;
          on(sequence, { type, data } as EngineEvent);
        });
      }
      return () => connection.close();
    },
    async send(command) {
      return (await post<{ message: Message }>('/api/send', command)).message;
    },
    async read(channelId, seq) {
      await post('/api/read', { channelId, seq });
    },
    async edit(messageId, text) {
      await post('/api/edit', { messageId, text });
    },
    async remove(messageId) {
      await post('/api/delete', { messageId });
    },
    async react(messageId, emoji, on) {
      await post('/api/react', { messageId, emoji, on });
    },
    async answer(messageId, text, optionId) {
      await post('/api/answer', { messageId, clientId: crypto.randomUUID(), text, optionId });
    },
    async control(projectId, action) {
      await post('/api/control', { projectId, clientId: crypto.randomUUID(), action });
    },
    async launch(projectId) {
      return post<{ url?: string; running: boolean }>('/api/launch', { projectId });
    },
    async stopLaunch(projectId) {
      await post('/api/launch/stop', { projectId });
    },
    async openInbox(id) {
      await post('/api/inbox', { id });
    },
    async search(q, projectId, before) {
      const query = new URLSearchParams({ q, limit: '50' });
      if (projectId) query.set('projectId', projectId);
      if (before) query.set('before', before);
      return get<{ hits: SearchHit[]; nextBefore?: string }>(`/api/search?${query}`);
    },
    async upload(channelId, file, onProgress) {
      const form = new FormData();
      form.append('channelId', channelId);
      form.append('file', file);
      const body = await uploadFile('/api/attachments', form, onProgress) as { attachment: Attachment };
      return body.attachment;
    },
    async updateSettings(patch) {
      await post('/api/settings', patch);
    },
    async updateStatus() {
      return get<UpdateStatus>('/api/update');
    },
    async checkForUpdate() {
      return post<UpdateStatus>('/api/update/check', {});
    },
    async skills() {
      return get<SkillsView>('/api/skills');
    },
    async setSkillState(id, state) {
      await post('/api/skills/state', { id, state });
    },
    async addSkillSource(source) {
      await post('/api/skills/sources', source);
    },
    async resolveSkillSource(source) {
      return post<SkillSourceResolution>('/api/skills/sources/resolve', source);
    },
    async mcpServers() {
      return (await get<{ servers: McpServer[] }>('/api/mcp/servers')).servers ?? [];
    },
    async saveMcpServers(config, id) {
      await post('/api/mcp/servers', id ? { id, ...config } : config);
    },
    async removeMcpServer(id) {
      await post('/api/mcp/servers/remove', { id });
    },
    async signInMcpServer(id) {
      return post<McpSignIn>('/api/mcp/servers/signin', { id });
    },
    async mcpSignInStatus(flowId) {
      await session();
      const response = await fetch(`/api/mcp/servers/signin/status?flowId=${encodeURIComponent(flowId)}`, { credentials: 'same-origin' });
      if (response.status === 404) return { status: 'expired', message: 'The sign-in request is no longer available. Click Sign in for a new one.' };
      return responseData<{ status: McpSignInStatus; message?: string }>(response);
    },
    async cancelMcpSignIn(flowId) {
      await post('/api/mcp/servers/signin/cancel', { flowId });
    },
    async setProjectMcp(projectId, mcpServers) {
      await post('/api/project', { projectId, mcpServers });
    },
    async setProjectWorkspace(projectId, patch) {
      await post('/api/project', { projectId, ...patch });
    },
    async addProjectFolder(projectId, path) {
      await post('/api/project/folders', { projectId, path });
    },
    async removeProjectFolder(projectId, folderId) {
      await post('/api/project/folders/remove', { projectId, folderId });
    },
    async scanLocalSkills() {
      return (await get<{ localImports: LocalSkill[] }>('/api/skills/local-imports')).localImports ?? [];
    },
    async importSkills(ids) {
      await post('/api/skills/import', { ids });
    },
    async refreshSkillSource(id) {
      return post<SkillRefreshResult>('/api/skills/refresh', { id });
    },
    async uploadSkill(file) {
      const form = new FormData();
      form.append('file', file);
      await uploadFile('/api/skills/upload', form);
    },
    async uploadSkillFolder(files) {
      const form = new FormData();
      for (const file of files) {
        const path = file.webkitRelativePath.split('/').slice(1).join('/');
        form.append(`entry:${path}`, file);
      }
      await uploadFile('/api/skills/upload', form);
    },
    async skillFiles(id) {
      return (await get<{ files: SkillFile[] }>(`/api/skills/files?id=${encodeURIComponent(id)}`)).files;
    },
    skillExportUrl(id) {
      return `/api/skills/export?id=${encodeURIComponent(id)}`;
    },
    async pin(messageId, on) {
      await post('/api/pin', { messageId, on });
    },
    async markUnread(messageId) {
      await post('/api/unread', { messageId });
    },
    async history(channelId, opts) {
      const query = new URLSearchParams({ channel: channelId, limit: String(opts.limit ?? 100) });
      if (opts.before) query.set('before', String(opts.before));
      if (opts.threadOf) query.set('threadOf', opts.threadOf);
      if (opts.pinned) query.set('pinned', '1');
      return (await get<{ messages: Message[] }>(`/api/messages?${query}`)).messages;
    },
    async files(projectId, before) {
      const query = new URLSearchParams({ projectId, limit: '100' });
      if (before) query.set('before', before);
      return get<{ attachments: ProjectFile[]; nextBefore?: string }>(`/api/attachments?${query}`);
    },
    async setProjectProfile(projectId, profile) {
      await post('/api/project', { projectId, profile });
    },
    async listFolders(path) {
      return get<FolderListing>(`/api/folders${path ? `?path=${encodeURIComponent(path)}` : ''}`);
    },
  };
}
