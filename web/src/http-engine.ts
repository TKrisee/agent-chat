import type { FolderListing, SkillFile, Attachment, ControlAction, EngineEvent, LocalSkill, McpServer, McpSignIn, McpSignInStatus, Message, ProjectFile, ProjectPatch, SearchHit, SendCommand, SettingsPatch, SkillRow, Snapshot, UpdateStatus } from './contract';

const eventTypes = [
  'message.created', 'message.updated', 'project.updated', 'channel.updated',
  'part.updated', 'milestone.updated', 'member.updated', 'inbox.updated',
  'settings.updated', 'activity', 'usage',
] as const;

async function responseData<T>(response: Response): Promise<T> {
  if (!response.ok) {
    const body = await response.json().catch(() => null) as { error?: string } | null;
    throw new Error(body?.error || `Slop Machine request failed (${response.status})`);
  }
  return await response.json() as T;
}

/** After an update of the app an open page is the old one, which may not fit the app any more. It loads again, once
 * nothing the operator writes or looks at gets lost by it. */
async function renewPage() {
  const script = document.querySelector<HTMLScriptElement>('script[type="module"]')?.src;
  const page = await fetch('/').then(r => r.ok ? r.text() : '').catch(() => '');
  if (!script || !page || page.includes(new URL(script).pathname)) return;
  const busy = () => document.querySelector('.viewer,.upchip') || [...document.querySelectorAll<HTMLInputElement>('textarea,input')].some(x => x.type !== 'checkbox' && x.value);
  setInterval(() => { if (!busy()) location.reload(); }, 1000);
}

export function httpEngine() {
  let connected = false;
  let bootstrap: Promise<void> | undefined;
  async function establishSession(): Promise<void> {
    const fragment = new URLSearchParams(location.hash.slice(1));
    const token = fragment.get('t');
    if (!token) return;
    await fetch('/api/session', {
      method: 'POST',
      headers: { Authorization: `Bearer ${token}` },
    });
    // A refused token is left to the snapshot request: with a session cookie it still loads.
    fragment.delete('t');
    const remainder = fragment.toString();
    history.replaceState(null, '', location.pathname + location.search + (remainder ? `#${remainder}` : ''));
  }

  async function session() {
    bootstrap ??= establishSession().catch(error => { bootstrap = undefined; throw error; });
    await bootstrap;
  }

  async function post<T>(endpoint: string, command: object): Promise<T> {
    await session();
    const response = await fetch(endpoint, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(command),
    });
    return responseData<T>(response);
  }

  async function get<T>(endpoint: string): Promise<T> {
    await session();
    return responseData<T>(await fetch(endpoint));
  }

  function uploadFile(endpoint: string, form: FormData, onProgress?: (fraction: number) => void): Promise<unknown> {
    // XMLHttpRequest because fetch has no upload progress. Same-origin cookie auth.
    return session().then(() => new Promise((resolve, reject) => {
      const request = new XMLHttpRequest();
      request.open('POST', endpoint);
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
      return get<Snapshot>('/api/snapshot');
    },
    subscribe(since: number, on: (seq: number, ev: EngineEvent) => void) {
      let connection: EventSource;
      let latest = since;
      let heard = 0;
      let resyncing = false;
      const resync = () => {
        if (resyncing) return;
        resyncing = true;
        connection.close();
        on(latest, { type: 'resync', data: {} });
      };
      const open = () => {
        heard = Date.now();
        connection = new EventSource(`/api/events?since=${latest}`);
        connection.addEventListener('keepalive', () => { heard = Date.now(); });
        connection.addEventListener('resync', resync);
        connection.addEventListener('open', () => { if (connected) void renewPage(); connected = true; });
        for (const type of eventTypes) connection.addEventListener(type, raw => take(type, raw as MessageEvent<string>));
      };
      const take = (type: typeof eventTypes[number], event: MessageEvent<string>) => {
        heard = Date.now();
        if (type === 'activity' || type === 'usage') { // unsequenced: never moves the cursor
          try { on(latest, { type, data: JSON.parse(event.data) } as EngineEvent); } catch { /* the next reading replaces it */ }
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
      };
      open();
      // A browser can lose the connection without saying so, and then the page stands still. The app sends
      // something every 15 seconds, so after a longer silence the page connects again.
      const watch = setInterval(() => {
        if (Date.now() - heard < 40_000) return;
        connection.close();
        open();
      }, 5000);
      return () => { clearInterval(watch); connection.close(); };
    },
    async send(command: SendCommand) {
      return (await post<{ message: Message }>('/api/send', command)).message;
    },
    async read(channelId: string, seq: number) {
      await post('/api/read', { channelId, seq });
    },
    async edit(messageId: string, text: string) {
      await post('/api/edit', { messageId, text });
    },
    async remove(messageId: string) {
      await post('/api/delete', { messageId });
    },
    async react(messageId: string, emoji: string, on: boolean) {
      await post('/api/react', { messageId, emoji, on });
    },
    async answer(messageId: string, text?: string, optionId?: string, clientId: string = crypto.randomUUID()) {
      await post('/api/answer', { messageId, clientId, text, optionId });
    },
    async control(projectId: string, action: ControlAction) {
      await post('/api/control', { projectId, clientId: crypto.randomUUID(), action });
    },
    /** Open the delivered app (file or local server); stopLaunch ends a running one. */
    async launch(projectId: string) {
      return post<{ url?: string; running: boolean }>('/api/launch', { projectId });
    },
    async stopLaunch(projectId: string) {
      await post('/api/launch/stop', { projectId });
    },
    /** Brings the finished tasks into the project's own folder. `files` are the operator's unsaved ones in the way, and
     * `programs` have the folder open: nothing happened then. With anyway the files named before are put aside for the update and back after it. */
    async updateFolder(projectId: string, anyway: boolean, files: string[]) {
      return post<{ files?: string[]; programs?: string[]; note?: string }>('/api/project/folder', { projectId, anyway, files });
    },
    async openFolder(messageId: string) {
      await post(`/api/messages/${messageId}/folder`, {});
    },
    async openInbox(id: string) {
      await post('/api/inbox', { id });
    },
    async search(q: string, projectId?: string, before?: string) {
      const query = new URLSearchParams({ q, limit: '50' });
      if (projectId) query.set('projectId', projectId);
      if (before) query.set('before', before);
      return get<{ hits: SearchHit[]; nextBefore?: string }>(`/api/search?${query}`);
    },
    async upload(channelId: string, file: File, onProgress?: (fraction: number) => void) {
      const form = new FormData();
      form.append('channelId', channelId);
      form.append('file', file);
      const body = await uploadFile('/api/attachments', form, onProgress) as { attachment: Attachment };
      return body.attachment;
    },
    async updateSettings(patch: SettingsPatch) {
      await post('/api/settings', patch);
    },
    /** The last release check, without contacting GitHub. */
    async updateStatus() {
      return get<UpdateStatus>('/api/update');
    },
    /** Ask GitHub for the latest release now. */
    async checkForUpdate() {
      return post<UpdateStatus>('/api/update/check', {});
    },
    async skills() {
      return (await get<{ skills: SkillRow[] }>('/api/skills')).skills;
    },
    async archiveSkill(name: string, archived: boolean) {
      await post('/api/skills/state', { name, archived });
    },
    async mcpServers() {
      return (await get<{ servers: McpServer[] }>('/api/mcp/servers')).servers ?? [];
    },
    /** Add servers from a standard `{ mcpServers: {...} }` object, or with `id`, replace that server (one entry).
     * On edit, secret keys left out keep their value, a string replaces it and null removes it. */
    async saveMcpServers(config: { mcpServers: Record<string, unknown> }, id?: string) {
      await post('/api/mcp/servers', id ? { id, ...config } : config);
    },
    async removeMcpServer(id: string) {
      await post('/api/mcp/servers/remove', { id });
    },
    async mcpSignInStatus(flowId: string): Promise<{ status: McpSignInStatus }> {
      await session();
      const response = await fetch(`/api/mcp/servers/signin/status?flowId=${encodeURIComponent(flowId)}`);
      // The engine forgets a flow once it ends or restarts: the code no longer works.
      if (response.status === 404) return { status: 'expired' };
      return responseData<{ status: McpSignInStatus }>(response);
    },
    async cancelMcpSignIn(flowId: string) {
      await post('/api/mcp/servers/signin/cancel', { flowId });
    },
    /** Starts the browser sign-in (or retries discovery) for a web server. Browser sign-in returns a url to open;
     * device sign-in (GitHub) returns a flow with a code the operator enters on the verification page. */
    async signInMcpServer(id: string) {
      return post<McpSignIn>('/api/mcp/servers/signin', { id });
    },
    /** Changes one rule. Without an id it is a new one, and without a text it goes. */
    async changeRule(projectId: string, id: string, text: string) {
      await post('/api/project/rule', { projectId, id, text });
    },
    async updateProject(projectId: string, patch: ProjectPatch) {
      await post('/api/project', { projectId, ...patch });
    },
    /** Stops the project and removes it from Slop Machine. An added folder's current state is kept on a local backup
     * branch, then the folder is put back to how it was when added. A folder Slop Machine created is deleted. */
    async removeProject(projectId: string) {
      await post('/api/project/remove', { projectId });
    },
    /** Adds an existing git repository to a project; refused while a milestone runs or when another project owns it. */
    async addProjectFolder(projectId: string, path: string) {
      await post('/api/project/folders', { projectId, path });
    },
    async removeProjectFolder(projectId: string, folderId: string) {
      await post('/api/project/folders/remove', { projectId, folderId });
    },
    async quit() {
      await post('/api/quit', {});
    },
    /** Explicit operator action: the engine scans this computer's skill folders only when asked. */
    async scanLocalSkills() {
      return (await get<{ localImports: LocalSkill[] }>('/api/skills/local-imports')).localImports;
    },
    async importSkills(names: string[]) {
      await post('/api/skills/import', { names });
    },
    /** Adds one skill from its files, each with its path: a zip, a folder or a SKILL.md. */
    async uploadSkill(files: [string, File][]) {
      const form = new FormData();
      for (const [path, file] of files) form.append(path, file);
      await uploadFile('/api/skills/upload', form);
    },
    async skillFiles(name: string) {
      return (await get<{ files: SkillFile[] }>(`/api/skills/files?name=${encodeURIComponent(name)}`)).files;
    },
    async pin(messageId: string, on: boolean) {
      await post('/api/pin', { messageId, on });
    },
    async markUnread(messageId: string) {
      await post('/api/unread', { messageId });
    },
    async history(channelId: string, opts: { before?: number; threadOf?: string; pinned?: boolean; limit?: number }) {
      const query = new URLSearchParams({ channel: channelId, limit: String(opts.limit ?? 100) });
      if (opts.before) query.set('before', String(opts.before));
      if (opts.threadOf) query.set('threadOf', opts.threadOf);
      if (opts.pinned) query.set('pinned', '1');
      return (await get<{ messages: Message[] }>(`/api/messages?${query}`)).messages;
    },
    /** The project's pictures or its other files, newest first. */
    async files(projectId: string, images: boolean, offset: number, limit: number) {
      const query = new URLSearchParams({ projectId, images: images ? '1' : '0', offset: String(offset), limit: String(limit) });
      return get<{ attachments: ProjectFile[]; total: number }>(`/api/attachments?${query}`);
    },
    /** Subfolders of a folder on this machine (default: the home folder), for the in-app folder browser. */
    async listFolders(path?: string) {
      return get<FolderListing>(`/api/folders${path ? `?path=${encodeURIComponent(path)}` : ''}`);
    },
  };
}
