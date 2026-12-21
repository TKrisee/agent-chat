// In-browser stand-in for the Go engine: same Engine interface, seeded data, and a small simulation,
// so the UI can be tried before the engine exists. Not shipped as the real path.
import type { Engine, EngineEvent, McpServer, Message, Snapshot, SendCommand, Part, Project, Channel, InboxItem, Member, Settings, SettingsPatch, SkillsView, UpdateStatus } from '../contract';
import { seed, mid, LEAD, WORKER, APP, ME, INTAKE } from './seed.ts';

type Sub = (seq: number, ev: EngineEvent) => void;

export function mockEngine(): Engine {
  const s: Snapshot = seed();
  let seq = 0;
  const subs = new Set<Sub>();
  const emit = (ev: EngineEvent) => { seq++; s.seq = seq; for (const f of subs) f(seq, ev); };
  const later = (ms: number, f: () => void) => setTimeout(f, ms);
  const now = () => new Date().toISOString();
  let mockUpdate: UpdateStatus = { state: 'unchecked', current: 'v1.1.0' };

  const put = (m: Message, update = false) => {
    const list = (s.messages[m.channelId] ??= []);
    const i = list.findIndex(x => x.id === m.id);
    if (i >= 0) list[i] = m; else list.push(m);
    emit({ type: update ? 'message.updated' : 'message.created', data: m });
  };
  const post = (m: Omit<Message, 'id' | 'at' | 'reactions' | 'attachments' | 'ping' | 'mentionsMe' | 'kind'> & Partial<Message>) =>
    put({ id: mid(), at: now(), kind: 'text', ping: false, mentionsMe: false, attachments: [], reactions: [], ...m });
  const setPart = (p: Part) => { const i = s.parts.findIndex(x => x.id === p.id); if (i >= 0) s.parts[i] = p; else s.parts.push(p); emit({ type: 'part.updated', data: p }); };
  const setProject = (p: Project) => { const i = s.projects.findIndex(x => x.id === p.id); if (i >= 0) s.projects[i] = p; else s.projects.push(p); emit({ type: 'project.updated', data: p }); };
  const setChannel = (c: Channel) => { const i = s.channels.findIndex(x => x.id === c.id); if (i >= 0) s.channels[i] = c; else s.channels.push(c); emit({ type: 'channel.updated', data: c }); };
  const setMember = (m: Member) => { const i = s.members.findIndex(x => x.id === m.id); if (i >= 0) s.members[i] = m; else s.members.push(m); emit({ type: 'member.updated', data: m }); };
  const setInbox = (it: InboxItem) => { const i = s.inbox.findIndex(x => x.id === it.id); if (i >= 0) s.inbox[i] = it; else s.inbox.unshift(it); emit({ type: 'inbox.updated', data: it }); };
  const activity = (channelId: string, text: string) => emit({ type: 'activity', data: { channelId, text } });
  const bump = (channelId: string, mention: boolean) => {
    const c = s.channels.find(x => x.id === channelId); if (!c) return;
    setChannel({ ...c, unread: c.unread + 1, mentions: c.mentions + (mention ? 1 : 0) });
  };
  const leadOf = (projectId: string) => s.members.find(m => m.projectId === projectId && m.kind === 'lead');

  // --- a gentle background simulation on Recipe planner: the fixing part passes, storage merges, the wiring part starts
  const rp = 'project:rp';
  later(6000, () => { activity(rp, 'Worker 1 is running `npm test -- week`'); });
  later(11000, () => {
    activity(rp, '');
    post({ channelId: rp, author: APP, kind: 'app', appIcon: '✓', text: '**Week grid** check passed (try 2), merged, combined checks passed' });
    setPart({ ...s.parts.find(p => p.id === 'rp-week')!, status: 'merged', note: 'b72d01f' });
    bump(rp, false);
  });
  later(17000, () => {
    post({ channelId: rp, author: APP, kind: 'app', appIcon: '✓', text: '**Plan storage in IndexedDB** check passed, merged, combined checks passed' });
    setPart({ ...s.parts.find(p => p.id === 'rp-store')!, status: 'merged', note: 'c0e19a4' });
    setPart({ ...s.parts.find(p => p.id === 'rp-wire')!, status: 'running', worker: 'Worker 1', provider: 'codex', model: 'gpt-6.1-terra', try: 1, lastCmd: 'npm test -- week-view', note: undefined });
    post({ channelId: rp, author: APP, kind: 'app', appIcon: '▶', text: '**Wire the week view to storage** started, Worker 1, Codex' });
    activity(rp, 'Worker 1 is editing `src/week/WeekView.tsx`');
    const w1 = s.members.find(m => m.id === 'rp:w1')!, w2 = s.members.find(m => m.id === 'rp:w2')!;
    setMember({ ...w1, provider: 'codex', model: 'gpt-6.1-terra', doing: 'Wire week view' });
    setMember({ ...w2, state: 'idle', doing: 'done, merged' });
    setProject({ ...s.projects.find(p => p.id === 'rp')!, statusText: 'M2, 1 working' });
    bump(rp, false);
  });

  function newProject(text: string, req: Message) {
    const words = text.replace(/^(i want|build me|make me|create)\s+(a|an)?\s*/i, '').split(/[,.:;!?]/)[0].trim();
    const name = (words.split(' ').slice(0, 3).join(' ') || 'New project').replace(/^\w/, c => c.toUpperCase());
    const id = 'p' + Math.random().toString(36).slice(2, 7);
    const slug = name.toLowerCase().replace(/[^a-z0-9]+/g, '-');
    const ch = `project:${id}`;
    const initials = name.split(' ').map(w => w[0]).join('').slice(0, 2).toUpperCase();
    activity('shop', 'Intake is reading your request');
    later(1800, () => {
      activity('shop', '');
      setProject({ id, name, initials, color: (Math.floor(Math.random() * 6) + 1) as 1, folder: `~/Projects/${slug}`, status: 'running', statusText: 'M1, starting', milestone: { index: 1, total: 4, title: 'First runnable version' }, rev: 1, ownerId: 'operator' });
      setChannel({ id: ch, kind: 'project', projectId: id, title: name, unread: 1, mentions: 0, lastReadSeq: 0 });
      setMember({ id: `${id}:lead`, projectId: id, name: 'Lead', kind: 'lead', provider: 'codex', model: 'gpt-6.3-astra', state: 'warm', doing: 'planned M1' });
      ['Smallest runnable version', 'Core screen', 'Saving data', 'Polish and share'].forEach((title, i) =>
        s.milestones.push({ id: `${id}-m${i + 1}`, projectId: id, index: i + 1, title, state: i === 0 ? 'current' : 'next' }));
      post({ channelId: 'shop', author: INTAKE, text: `In my own words: ${text.replace(/^(i want|make me|build me)\s*/i, '').replace(/\.$/, '')}.`,
        card: { type: 'intake', project: name, projectId: id, folder: `~/Projects/${slug} (new)`, stack: 'Chosen by the lead from the brief', assumed: 'Mock engine: a real intake states its assumptions here',
          milestones: ['Smallest runnable version', 'Core screen', 'Saving data', 'Polish and share'] } });
      post({ channelId: 'shop', author: APP, kind: 'app', appIcon: '⚙', text: `Started **${name}** in #${slug}, git initialised, milestone 1 running` });
      void req;
      const parts: Part[] = [
        { id: `${id}-a`, projectId: id, title: 'Project skeleton + first screen', status: 'running', worker: 'Worker 1', provider: 'codex', model: 'gpt-6.1-terra', try: 1, maxTries: 3, lastCmd: 'npm test' },
        { id: `${id}-b`, projectId: id, title: 'Data model and storage', status: 'running', worker: 'Worker 2', provider: 'codex', model: 'gpt-6.1-terra', try: 1, maxTries: 3, lastCmd: 'npm test -- store' },
      ];
      parts.forEach(setPart);
      post({ channelId: ch, author: LEAD(id), kind: 'plan', text: `Plan for **M1: Smallest runnable version** (revision 1): two parts in parallel.`,
        card: { type: 'plan', rev: 1, parts: parts.map(p => ({ id: p.id, title: p.title, status: p.status, detail: `check: ${p.lastCmd}` })) } });
      later(7000, () => {
        post({ channelId: ch, author: APP, kind: 'app', appIcon: '✓', text: '**Data model and storage** check passed, merged, combined checks passed' });
        setPart({ ...parts[1], status: 'merged', note: '3f9a0c1' }); bump(ch, false);
      });
    });
  }

  function leadReply(projectId: string, cmd: SendCommand, m: Message) {
    const lead = leadOf(projectId);
    const ch = cmd.channelId;
    if (lead) setMember({ ...lead, state: 'running', doing: 'turn running' });
    activity(ch, 'Lead is typing');
    later(2200, () => {
      activity(ch, '');
      const corr = /\b(skip|instead|don't|dont|remove|change|rather|stop doing)\b/i.test(cmd.text);
      post({ channelId: ch, author: LEAD(projectId, lead?.provider), ping: true, mentionsMe: true,
        replyTo: { messageId: m.id, authorName: 'You', authorInitials: 'KT', authorKind: 'operator', excerpt: cmd.text, hasAttachment: false },
        text: corr ? 'Got it. I\'ve changed the plan: the affected part is cancelled, a new one is queued, and the rest keeps running.' : 'Good question. (Mock engine: a real Lead would answer from the brief, the plan and the code here.)',
        ...(corr ? { kind: 'replan', card: { type: 'replan', rev: 3, kept: ['Plan storage in IndexedDB'], cancelled: ['Week grid with drag-and-drop'], added: ['Week grid, Monday-first, ISO-date keys'] } } : {}) });
      if (lead) setMember({ ...lead, state: 'warm', doing: 'warm, 10 min' });
      bump(ch, true);
    });
  }

  const library: SkillsView = {
    skills: [{ id: 'demo-unslop', name: 'unslop', sourceLabel: 'pstack (MIT)', state: 'active', uses: 3, firstTryPassRate: 1, observedFiles: ['SKILL.md'], description: 'Cut AI tells from any writing.' },
      { id: 'demo-bro', name: 'bro', sourceLabel: 'pstack (MIT)', state: 'active', uses: 0, observedFiles: [], description: 'Restate the last message in plain human language, with no jargon.' },
      { id: 'demo-lbp', name: 'laravel-best-practices', sourceId: 'demo-src-boost', sourceLabel: 'github.com/laravel/boost', state: 'provisional', uses: 1, observedFiles: ['SKILL.md'], description: 'Laravel conventions.', sourceCommit: 'b68ee072e8c0842b9d324787b81ac833d3cc9400' },
      { id: 'demo-pennant', name: 'pennant-development', sourceId: 'demo-src-boost', sourceLabel: 'github.com/laravel/boost', state: 'provisional', uses: 0, observedFiles: [], description: 'Feature flags with Pennant.', sourceCommit: '4c1d9e0a7b3f2e8d6c5b4a3f2e1d0c9b8a7f6e5d', keptFromOlderCommit: true },
      { id: 'demo-notes', name: 'release-notes', sourceLabel: 'Upload', state: 'archived', uses: 2, observedFiles: [], description: 'Write release notes.' }],
    sources: [{ id: 'demo-src-boost', url: 'https://github.com/laravel/boost.git', label: 'github.com/laravel/boost', commit: 'b68ee072e8c0842b9d324787b81ac833d3cc9400', refreshedAt: new Date().toISOString(), state: 'ready',
        ref: 'main', refKind: 'head', folder: '.ai/laravel/skill', fetchedCommit: 'b68ee072e8c0842b9d324787b81ac833d3cc9400', importedCount: 2,
        skipped: [{ folder: '.ai/laravel/skill/tailwindcss-development', reason: 'Duplicate name tailwindcss-development (also in .ai/laravel/skill/tailwind/tailwindcss-development)' },
          { folder: '.ai/laravel/skill/tailwind/tailwindcss-development', reason: 'Duplicate name tailwindcss-development (also in .ai/laravel/skill/tailwindcss-development)' },
          { folder: '.ai/laravel/skill/fixtures/broken', reason: 'SKILL.md has no name' }] },
      { id: 'demo-src-team', url: 'ssh://git@github.com/you/skills.git', label: 'github.com/you/skills', state: 'failed', note: 'Could not fetch and validate the source.' }],
  };
  const mcp: McpServer[] = [{ id: 'demo-mcp-boost', name: 'laravel-boost', transport: 'stdio', command: 'php', args: ['artisan', 'boost:mcp'] },
    { id: 'demo-mcp-docs', name: 'docs', transport: 'http', url: 'https://mcp.example.com/docs', headerKeys: ['Authorization'], auth: 'static' },
    { id: 'demo-mcp-linear', name: 'linear', transport: 'http', url: 'https://mcp.linear.app/mcp', auth: 'oauth', signedIn: false },
    { id: 'demo-mcp-github', name: 'github', transport: 'http', url: 'https://api.githubcopilot.com/mcp/', auth: 'oauth', signedIn: false, installUrl: 'https://github.com/apps/agent-chat-orchestrator-mcp/installations/new' }];
  let device: { id: string; polls: number } | null = null;
  const engine: Engine = {
    async snapshot() { return structuredClone(s); },
    subscribe(_since, on) { subs.add(on); return () => subs.delete(on); },
    async send(cmd) {
      const existing = Object.values(s.messages).flat().find(m => m.clientId === cmd.clientId);
      if (existing) return existing;
      const target = cmd.replyTo ? Object.values(s.messages).flat().find(m => m.id === cmd.replyTo) : undefined;
      const ch = s.channels.find(c => c.id === cmd.channelId);
      const lead = ch?.projectId ? leadOf(ch.projectId) : undefined;
      const m: Message = { id: mid(), clientId: cmd.clientId, channelId: cmd.channelId, author: ME, requesterId: 'operator', at: now(), kind: 'text', text: cmd.text, skill: cmd.skill,
        ping: cmd.ping, mentionsMe: false, attachments: [], reactions: [],
        replyTo: target ? { messageId: target.id, authorName: target.author.name, authorInitials: target.author.kind === 'operator' ? 'KT' : target.author.name[0], authorKind: target.author.kind, excerpt: target.text || (target.card && 'question' in target.card ? target.card.question : ''), hasAttachment: target.attachments.length > 0 } : undefined,
        steered: lead?.state === 'running' ? { into: 'Lead', during: 'its running turn' } : undefined };
      put(m);
      const exact = cmd.text.trim().toLowerCase().replace(/^\//, '');
      if (ch?.projectId && ['stop', 'pause', 'resume'].includes(exact)) { await engine.control(ch.projectId, exact as 'stop'); return m; }
      if (cmd.channelId === 'shop') newProject(cmd.text, m);
      else if (ch?.projectId) leadReply(ch.projectId, cmd, m);
      return m;
    },
    async react(messageId, emoji, on) {
      for (const list of Object.values(s.messages)) {
        const m = list.find(x => x.id === messageId); if (!m) continue;
        const r = m.reactions.find(x => x.emoji === emoji);
        if (r) { r.count += on ? 1 : -1; r.mine = on; } else if (on) m.reactions.push({ emoji, count: 1, mine: true });
        m.reactions = m.reactions.filter(x => x.count > 0);
        put({ ...m }, true);
      }
    },
    async read(channelId) {
      const c = s.channels.find(x => x.id === channelId); if (c && (c.unread || c.mentions)) setChannel({ ...c, unread: 0, mentions: 0, lastReadSeq: seq });
      for (const it of s.inbox) if (it.channelId === channelId && it.unread) setInbox({ ...it, unread: false });
    },
    async answer(messageId, text, optionId) {
      for (const list of Object.values(s.messages)) {
        const m = list.find(x => x.id === messageId); if (!m || !m.card) continue;
        if (m.card.type === 'question') put({ ...m, card: { ...m.card, answered: text ?? optionId ?? '' } }, true);
        const it = s.inbox.find(x => x.messageId === messageId); if (it) setInbox({ ...it, resolved: true, unread: false });
      }
    },
    async launch() { throw new Error('Opening the app needs the real app'); },
    async stopLaunch() { throw new Error('Opening the app needs the real app'); },
    async control(projectId, action) {
      const p = s.projects.find(x => x.id === projectId); if (!p) return;
      const status = action === 'resume' ? 'running' : 'paused';
      setProject({ ...p, status, statusText: action === 'resume' ? (p.milestone ? `M${p.milestone.index} running` : 'Running') : action === 'stop' ? 'Stopped by you' : 'Paused by you' });
      post({ channelId: `project:${projectId}`, author: APP, kind: 'app', appIcon: action === 'resume' ? '▶' : '⏸', text: action === 'resume' ? 'Resumed' : action === 'stop' ? 'Stopped: running turns were interrupted cleanly' : 'Paused: running turns finish, nothing new starts' });
    },
    async updateSettings(patch: SettingsPatch) {
      s.settings = { ...s.settings, ...patch, reservePct: { ...s.settings.reservePct, ...patch.reservePct }, profiles: Object.fromEntries(Object.entries(s.settings.profiles!).map(([k, v]) => [k, { ...v, ...(patch.profiles as Record<string, object> | undefined)?.[k] }])) } as Settings;
      emit({ type: 'settings.updated', data: s.settings });
    },
    async updateStatus() {
      return { ...mockUpdate, current: s.settings.appVersion ?? 'v1.1.0' };
    },
    async checkForUpdate() {
      await new Promise(r => setTimeout(r, 400));
      mockUpdate = { state: 'available', current: 'v1.1.0', latest: 'v1.2.0', url: 'https://github.com/TKrisee/agent-chat/releases/tag/v1.2.0', publishedAt: now(), checkedAt: now(),
        notes: "### What's new in v1.2.0\n\n- **Settings sections.** Settings is split into sections, with About showing the running version.\n- **Update notice.** The app tells you when a newer release is out." };
      return { ...mockUpdate };
    },
    async edit(messageId, text) {
      const m = Object.values(s.messages).flat().find(x => x.id === messageId);
      if (m) put({ ...m, text, edited: { at: now(), consumedBefore: false } }, true);
    },
    async remove(messageId) {
      const m = Object.values(s.messages).flat().find(x => x.id === messageId);
      if (m) put({ ...m, text: '', deleted: true, attachments: [] }, true);
    },
    async openInbox(id) {
      const it = s.inbox.find(x => x.id === id);
      if (it) setInbox({ ...it, unread: false, resolved: it.kind === 'delivery' || it.kind === 'mention' ? true : it.resolved });
    },
    async search(q) {
      const needle = q.toLowerCase();
      const hits = Object.values(s.messages).flat().filter(m => m.text.toLowerCase().includes(needle)).slice(0, 50)
        .map(m => ({ messageId: m.id, channelId: m.channelId, projectId: s.channels.find(c => c.id === m.channelId)?.projectId, kind: m.kind, at: m.at, snippet: m.text.slice(0, 160) }));
      return { hits };
    },
    async upload() { throw new Error('Uploads need the real app (demo mode has no file storage)'); },
    async skills() { return structuredClone(library); },
    async scanLocalSkills() { throw new Error('Skills need the real app'); },
    async refreshSkillSource() { throw new Error('Skills need the real app'); },
    async setSkillState() { throw new Error('Skills need the real app'); },
    async resolveSkillSource(input) {
      const tree = input.url.trim().match(/^https:\/\/github\.com\/([^/]+\/[^/]+?)(?:\.git)?\/tree\/(.+)$/);
      if (!tree) return { url: input.url.trim(), ref: input.ref, refKind: input.refKind, folder: input.folder };
      const [ref, ...folder] = tree[2].split('/');
      // Demo: a release-style ref that exists as both a branch and a tag.
      if (ref === 'v2' && !input.refKind) return { url: `https://github.com/${tree[1]}.git`, ref, folder: folder.join('/'), refKinds: ['head', 'tag'] };
      return { url: `https://github.com/${tree[1]}.git`, ref, refKind: input.refKind ?? 'head', folder: folder.join('/') };
    },
    async addSkillSource(input) {
      const label = input.url.replace(/^(https:\/\/|ssh:\/\/git@)/, '').replace(/\.git$/, '');
      const source = { id: `demo-src-${library.sources.length}`, url: input.url, label, state: 'pending' as const, ref: input.ref, refKind: input.refKind, folder: input.folder };
      library.sources.push(source);
      // Demo: the import finishes in the background a moment later.
      setTimeout(() => Object.assign(source, { state: 'ready', importedCount: 0, skipped: [], fetchedCommit: '0000000000000000000000000000000000000000' }), 1500);
    },
    async mcpServers() { return structuredClone(mcp); },
    async saveMcpServers(config, id) {
      for (const [name, raw] of Object.entries(config.mcpServers)) {
        const spec = raw as { command?: string; args?: string[]; url?: string; env?: Record<string, unknown>; headers?: Record<string, unknown> };
        const old = mcp.find(x => x.id === id);
        const keys = (next: Record<string, unknown> | undefined, prior: string[] = []) => [...new Set([...prior, ...Object.keys(next ?? {})])].filter(k => next?.[k] !== null);
        const server: McpServer = { id: id ?? `demo-mcp-${mcp.length}-${name}`, name, transport: spec.url ? 'http' : 'stdio', command: spec.command, args: spec.args, url: spec.url,
          envKeys: keys(spec.env, old?.envKeys), headerKeys: keys(spec.headers, old?.headerKeys) };
        if (old) mcp.splice(mcp.indexOf(old), 1, server); else mcp.push(server);
        if (id) break;
      }
    },
    async signInMcpServer(id) {
      const x = mcp.find(m => m.id === id);
      if (x?.name === 'github') {
        device = { id, polls: 0 };
        return { flowId: 'demo-flow', status: 'pending', userCode: 'WDJB-MJHT', verificationUri: 'https://github.com/login/device', installUrl: 'https://github.com/apps/agent-chat-orchestrator-mcp/installations/new', expiresAt: new Date(Date.now() + 15 * 60_000).toISOString() };
      }
      if (x) { x.auth = 'oauth'; x.signedIn = true; }
      return {};
    },
    async mcpSignInStatus() {
      if (!device) return { status: 'canceled' };
      if (++device.polls < 3) return { status: 'pending' };
      const x = mcp.find(m => m.id === device!.id);
      if (x) { x.auth = 'oauth'; x.signedIn = true; }
      device = null;
      return { status: 'signed_in' };
    },
    async cancelMcpSignIn() { device = null; },
    async removeMcpServer(id) { const i = mcp.findIndex(x => x.id === id); if (i >= 0) mcp.splice(i, 1); },
    async setProjectMcp(projectId, mcpServers) {
      const p = s.projects.find(x => x.id === projectId);
      if (p) setProject({ ...p, mcpServers });
    },
    async addProjectFolder(projectId, path) {
      const p = s.projects.find(x => x.id === projectId);
      if (!p) return;
      if (p.status === 'running') throw new Error('Pause the project or wait for its milestone to finish before adding a folder.');
      const folders = p.folders ?? [{ id: 'f0', name: p.folder.split('/').pop()!, path: p.folder }];
      if (folders.some(f => f.path === path)) throw new Error('That folder is already in this project.');
      let name = path.split('/').filter(Boolean).pop() ?? 'folder';
      while (folders.some(f => f.name === name)) name += '-2';
      setProject({ ...p, folders: [...folders, { id: `f${folders.length}-${Date.now()}`, name, path }] });
    },
    async removeProjectFolder(projectId, folderId) {
      const p = s.projects.find(x => x.id === projectId);
      if (!p?.folders) return;
      if (p.status === 'running') throw new Error('Pause the project or wait for its milestone to finish before removing a folder.');
      if (p.folders[0]?.id === folderId) throw new Error('The main folder stays.');
      const folders = p.folders.filter(f => f.id !== folderId);
      setProject({ ...p, folders: folders.length > 1 ? folders : undefined });
    },
    async setProjectWorkspace(projectId, patch) {
      const p = s.projects.find(x => x.id === projectId);
      if (!p) return;
      setProject({ ...p, ...patch });
    },
    async importSkills() { throw new Error('Skills need the real app'); },
    async uploadSkill() { throw new Error('Skills need the real app'); },
    async uploadSkillFolder() {},
    skillExportUrl() { return '#'; },
    async skillFiles() {
      return [{ path: 'SKILL.md', size: 420, text: '---\nname: unslop\ndescription: Cut AI tells from any writing.\n---\n\n# Unslop\n\nEdit text to remove AI patterns. Keep the **meaning** and use `plain` words.\n\n3. No trailing "-ing" phrases.\n7. No AI vocabulary: delve, pivotal.\n\n- one item\n- another item\n\n```\nexample code\n```\n' }, { path: 'LICENSE', size: 30, text: 'MIT License (demo)' }];
    },
    async pin(messageId, on) {
      const m = Object.values(s.messages).flat().find(x => x.id === messageId);
      if (m) put({ ...m, pinned: on }, true);
    },
    async markUnread() { /* demo: no durable read cursor */ },
    async history(channelId, opts) {
      return (s.messages[channelId] ?? []).filter(m => (!opts.threadOf || m.threadOf === opts.threadOf) && (!opts.pinned || m.pinned));
    },
    async files() { return { attachments: [] }; },
    async setProjectProfile(projectId, profile) {
      const p = s.projects.find(x => x.id === projectId);
      if (p) setProject({ ...p, profile });
    },
    async listFolders(path) {
      const home = '/Users/you';
      const at = path || home;
      const kids: Record<string, string[]> = { '/Users/you': ['Agent Chat Projects', 'Documents', 'Projects', 'Work'], '/Users/you/Projects': ['invoice-cli', 'recipe-planner'], '/Users/you/Work': ['clients', 'sandbox'] };
      const parent = at === '/' ? undefined : at.slice(0, at.lastIndexOf('/')) || '/';
      return { path: at, parent, home, dirs: (kids[at] ?? []).map(name => ({ name, path: `${at === '/' ? '' : at}/${name}` })) };
    },
  };
  void WORKER;
  return engine;
}
