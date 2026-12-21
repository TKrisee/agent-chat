import type { Snapshot, Message, Author, Part } from '../contract';

const t = (h: number, m: number) => { const d = new Date(); d.setHours(h, m, 0, 0); return d.toISOString(); };
export const ME: Author = { kind: 'operator', id: 'operator', name: 'You' };
export const LEAD = (p: string, provider: 'codex' | 'claude' = 'codex'): Author => ({ kind: 'lead', id: `${p}:lead`, name: 'Lead', provider, model: provider === 'codex' ? 'gpt-6.3-astra' : 'Claude Opus 5.5' });
export const WORKER = (p: string, n: number, provider: 'codex' | 'claude' = 'codex'): Author => ({ kind: 'worker', id: `${p}:w${n}`, name: `Worker ${n}`, provider, model: provider === 'codex' ? 'gpt-6.1-terra' : 'Claude Sonnet 5.5' });
export const APP: Author = { kind: 'app', id: 'app', name: 'App' };
export const INTAKE: Author = { kind: 'intake', id: 'intake', name: 'Intake', provider: 'codex', model: 'gpt-6.3-astra' };

let n = 0;
export const mid = () => `m${++n}`;
const msg = (m: Partial<Message> & Pick<Message, 'channelId' | 'author' | 'text'>): Message =>
  ({ id: mid(), at: new Date().toISOString(), kind: 'text', ping: false, mentionsMe: false, attachments: [], reactions: [], ...m });

export function seed(): Snapshot {
  const rp = 'rp', ic = 'ic', ul = 'ul', ps = 'ps';
  const parts: Part[] = [
    { id: 'rp-week', projectId: rp, title: 'Week grid with drag-and-drop', status: 'fixing', worker: 'Worker 1', provider: 'claude', model: 'Claude Sonnet 5.5', try: 2, maxTries: 3, lastCmd: 'npm test -- week',
      requirements: ['r1: The week view shows seven day columns with breakfast, lunch and dinner slots.', 'r2: Dragging a recipe card onto a slot assigns it; dragging between slots moves it.', 'r3: On a 320-pixel-wide phone screen the grid scrolls by day without horizontal page scrolling.'],
      checkCommand: 'npm test -- week', skills: ['principle-test-behavior-not-implementation', 'principle-experience-first'] },
    { id: 'rp-store', projectId: rp, title: 'Plan storage in IndexedDB', status: 'running', worker: 'Worker 2', provider: 'codex', model: 'gpt-6.1-terra', try: 1, maxTries: 3, lastCmd: 'npx vitest run src/store/plan.test.ts' },
    { id: 'rp-picker', projectId: rp, title: 'Recipe picker sheet', status: 'merged', worker: 'Worker 3', provider: 'codex', model: 'gpt-6.1-terra', try: 1, maxTries: 3, note: 'a41c9e0' },
    { id: 'rp-wire', projectId: rp, title: 'Wire the week view to storage', status: 'queued', try: 0, maxTries: 3, note: 'Waits for Week grid + Plan storage' },
    { id: 'ic-mail', projectId: ic, folder: 'invoice-cli', title: 'Send invoices by email', status: 'running', worker: 'Worker 1', provider: 'codex', model: 'gpt-6.1-terra', try: 1, maxTries: 3, lastCmd: 'go test ./mail/...' },
  ];
  const rpc = 'project:rp';
  const planMsg = msg({ channelId: rpc, author: LEAD(rp), at: t(13, 58), kind: 'plan', text: 'Milestone 1 accepted. Plan for **M2: Week plan** (revision 2): three independent parts in parallel, then the integration part once they\'re merged.',
    card: { type: 'plan', rev: 2, parts: parts.filter(p => p.projectId === rp).map(p => ({ id: p.id, title: p.title, status: p.status === 'fixing' ? 'running' : p.status, detail: p.id === 'rp-wire' ? 'waits for the first two' : `check: npm test -- ${p.id.slice(3)}` })) } });
  const q = msg({ channelId: rpc, author: { kind: 'operator', id: 'operator', name: 'You' }, at: t(14, 15), text: '@Lead can the week start on Monday? and what does M2 look like on a phone' });
  const messages: Record<string, Message[]> = {
    shop: [
      msg({ channelId: 'shop', author: ME, at: t(9, 2), text: 'make me a cli that turns my toggl csv export into pdf invoices, hungarian vat rules, my company details are in ~/Documents/company.txt' }),
      msg({ channelId: 'shop', author: APP, at: t(9, 3), kind: 'app', appIcon: '⚙', text: 'Started **Invoice CLI** in #invoice-cli, ~/Projects/invoice-cli, 4 milestones', projectChannelId: 'project:ic' }),
      msg({ channelId: 'shop', author: ME, at: t(10, 41), text: 'I want a recipe planner web app the family can use on our phones. We pick recipes for the week, it makes the shopping list. Should work offline in the shop. Keep it simple, no accounts, just us.' }),
      msg({ channelId: 'shop', author: INTAKE, at: t(10, 42), kind: 'text', text: 'In my own words: a phone-first, installable web app (PWA) for one household. Plan a week of meals from saved recipes and get a combined shopping list that works without a connection.',
        card: { type: 'intake', project: 'Recipe planner', projectId: rp, folder: '~/Projects/recipe-planner (new)', stack: 'Vite + React + TypeScript, IndexedDB, service worker', assumed: 'No sync between phones in v1, metric units, English UI',
          milestones: ['Add and browse recipes, works offline, installable', 'Week plan: drag recipes onto days', 'Shopping list merged from the week, tick items off', 'Share and import a recipe by link or text'] } }),
      msg({ channelId: 'shop', author: APP, at: t(10, 42), kind: 'app', appIcon: '⚙', text: 'Started **Recipe planner** in #recipe-planner, git initialised, milestone 1 running' }),
    ],
    [rpc]: [
      planMsg,
      msg({ channelId: rpc, author: APP, at: t(14, 8), kind: 'app', appIcon: '📌', text: 'Brief: # My Shopping List\n\nBuild a simple shopping list that costs nothing to run locally and works on static hosting.\n\n**Static files** means the website consists of ordinary files that your browser can open and run. You can double-click `index.html` on your computer or upload the contents of the `site` folder to your hosting provider.\n\n## Everyday use\n\nOpen the list, type something like `Milk`, press Enter, and keep adding groceries.\n\n## Saving and privacy\n\n- Save changes automatically in the current browser.\n- No shopping data should leave the device.' }),
      msg({ channelId: rpc, author: APP, at: t(14, 9), kind: 'app', appIcon: '✓', text: '**Recipe picker sheet** check passed, merged, combined checks passed' }),
      msg({ channelId: rpc, author: APP, at: t(14, 12), kind: 'app', appIcon: '✕', text: '**Week grid** check failed (exit 1), back to Worker 1' }),
      msg({ channelId: rpc, author: WORKER(rp, 1, 'claude'), at: t(14, 13), text: 'Drop targets were keyed by weekday name, so Sunday collided when the week starts on Monday. Keying by ISO date now.', threadSummary: { partId: 'rp-week', title: 'Week grid with drag-and-drop', count: 12, last: 'running `npm test -- week`' } }),
      q,
      msg({ channelId: rpc, author: LEAD(rp), at: t(14, 15), ping: true, mentionsMe: true, replyTo: { messageId: q.id, authorName: 'You', authorInitials: 'KT', authorKind: 'operator', excerpt: q.text, hasAttachment: false },
        text: 'Yes. Monday is the default already; the fix Worker 1 is doing is exactly that edge. On a phone: a vertical list of 7 days, long-press a recipe to drag it onto a day. I\'ll attach a phone screenshot to the M2 delivery.', reactions: [{ emoji: '👍', count: 1, mine: true }] }),
    ],
    'project:ic': [
      msg({ channelId: 'project:ic', author: { kind: 'app', id: 'app', name: 'App' }, at: t(11, 30), kind: 'consult', text: 'Worker 1 asked about Totals in invoice-core.',
        card: { type: 'consult', kind: 'consult', asker: { name: 'Worker 1', partId: 'ic-mail', partTitle: 'Send invoices by email', provider: 'codex', model: 'gpt-6.1-terra' },
          about: { partId: 'ic-mail', partTitle: 'Totals and tax' }, answerer: { provider: 'claude', model: 'haiku' },
          question: 'Are invoice totals rounded per line or once per invoice? The email shows the total.', answer: 'Once per invoice: `Invoice.total()` sums unrounded lines and rounds at the end (`core/totals.ts:41`). Show `total()` as is.',
          status: 'answered', snapshot: { revision: '7a1c9e0b2', pendingEdits: false } } }),
      msg({ channelId: 'project:ic', author: { kind: 'app', id: 'app', name: 'App' }, at: t(11, 45), kind: 'consult', text: 'Cross-model review of Send invoices by email.',
        card: { type: 'consult', kind: 'review', asker: { name: 'Lead', provider: 'codex', model: 'gpt-6.3-astra' }, about: { partId: 'ic-mail', partTitle: 'Send invoices by email' },
          answerer: { provider: 'claude', model: 'sonnet' }, question: 'Can a failed send leave an invoice marked as sent?',
          answer: 'Yes. `markSent()` runs before `transport.send()` resolves (`cli/send.ts:58`); a rejected send keeps the flag. Move it after the await.', finding: 'counterexample',
          status: 'answered', snapshot: { revision: '3f0d2c1aa', pendingEdits: true } } }),
      msg({ channelId: 'project:ic', author: LEAD(ic), at: t(11, 2), kind: 'delivery', text: 'Totals are calculated in invoice-core and shown by the CLI.',
        card: { type: 'delivery', milestone: 2, title: 'Totals and tax', commit: '7a1c9e0', howToRun: ['make run'], tryIt: ['invoice new --demo, then invoice show 1'],
          folders: [{ name: 'invoice-core', path: '~/Projects/invoice-core', state: 'delivered', commit: '7a1c9e0' }, { name: 'invoice-cli', path: '~/Projects/invoice-cli', state: 'held', reason: 'uncommitted changes in the folder; delivers when it is clean' }] } }),
      msg({ channelId: 'project:ic', author: LEAD(ic), at: t(12, 40), kind: 'question', ping: true, mentionsMe: true, text: '@you',
        card: { type: 'question', question: 'Which sender address should invoices come from?', assumption: 'invoices@ your domain, with your name as display name.', continuing: 'Templates and the send queue keep going.', blocking: false } }),
    ],
    'project:ul': [
      msg({ channelId: 'project:ul', author: APP, at: t(13, 5), kind: 'attention', ping: true, mentionsMe: true, text: '',
        card: { type: 'attention', kind: 'lfs', title: 'Waiting on you: LFS assets missing', body: 'Assets/Scenes/Tutorial.unity is missing from the local LFS cache. Provide the asset locally so the scene check can run.', needsReply: false } }),
    ],
    'project:ps': [
      msg({ channelId: 'project:ps', author: APP, at: t(7, 10), kind: 'delivery', text: '',
        card: { type: 'delivery', milestone: 3, title: 'Project gallery', commit: '4be17d0', howToRun: ['npm install', 'npm run dev'], tryIt: ['Open /projects and click a card'] } }),
      msg({ channelId: 'project:ps', author: APP, at: t(8, 0), kind: 'delivery', text: '',
        card: { type: 'delivery', milestone: 4, title: 'Contact form and deploy notes', commit: '9c1e2a7', howToRun: ['npm install', 'npm run dev'], tryIt: ['Send yourself a message from /contact'] } }),
    ],
  };
  return {
    seq: 0,
    me: { id: 'operator', name: 'You', initials: 'KT' },
    projects: [
      { id: rp, name: 'Recipe planner', initials: 'RP', color: 4, folder: '~/Projects/recipe-planner', warmFolders: [{ path: 'node_modules', mode: 'copy' }, { path: 'fixtures/photos', mode: 'link' }], status: 'running', statusText: 'M2, 3 working', milestone: { index: 2, total: 4, title: 'Week plan' }, rev: 2, ownerId: 'operator' },
      { id: ic, name: 'Invoice CLI', initials: 'IC', color: 2, folder: '~/Projects/invoice-cli', folders: [{ id: 'icf0', name: 'invoice-cli', path: '~/Projects/invoice-cli' }, { id: 'icf1', name: 'invoice-core', path: '~/Projects/invoice-core' }], status: 'running', statusText: 'M3 running', milestone: { index: 3, total: 4, title: 'Email delivery' }, rev: 1, ownerId: 'operator' },
      { id: ul, name: 'Unity level tool', initials: 'UL', color: 3, folder: '~/Unity/level-tool', status: 'paused', statusText: 'Paused, assets missing', milestone: { index: 3, total: 5, title: 'Export' }, rev: 3, ownerId: 'operator' },
      { id: ps, name: 'Portfolio site', initials: 'PS', color: 1, folder: '~/Projects/portfolio', status: 'done', statusText: 'Done, 4 milestones', milestone: null, rev: 4, ownerId: 'operator', launch: { kind: 'run', label: 'Start app', mergedCheckSkipped: true } },
    ],
    channels: [
      { id: 'shop', kind: 'shop', title: 'Shop', unread: 0, mentions: 0, lastReadSeq: 0 },
      { id: rpc, kind: 'project', projectId: rp, title: 'Recipe planner', unread: 0, mentions: 0, lastReadSeq: 0 },
      { id: 'project:ic', kind: 'project', projectId: ic, title: 'Invoice CLI', unread: 1, mentions: 1, lastReadSeq: 0 },
      { id: 'project:ul', kind: 'project', projectId: ul, title: 'Unity level tool', unread: 3, mentions: 1, lastReadSeq: 0 },
      { id: 'project:ps', kind: 'project', projectId: ps, title: 'Portfolio site', unread: 0, mentions: 0, lastReadSeq: 0 },
    ],
    messages, parts,
    milestones: [
      ['M1', 'Recipes, offline, installable', 'done'], ['M2', 'Week plan', 'current'], ['M3', 'Shopping list', 'next'], ['M4', 'Share and import', 'next'],
    ].map(([, title, state], i) => ({ id: `rp-m${i + 1}`, projectId: rp, index: i + 1, title, state: state as 'done' })),
    members: [
      { id: 'rp:lead', projectId: rp, name: 'Lead', kind: 'lead', provider: 'codex', model: 'gpt-6.3-astra', state: 'idle', doing: 'last turn 14:15' },
      { id: 'rp:w1', projectId: rp, name: 'Worker 1', kind: 'worker', provider: 'claude', model: 'Claude Sonnet 5.5', state: 'running', doing: 'Week grid' },
      { id: 'rp:w2', projectId: rp, name: 'Worker 2', kind: 'worker', provider: 'codex', model: 'gpt-6.1-terra', state: 'running', doing: 'Plan storage' },
      { id: 'ic:lead', projectId: ic, name: 'Lead', kind: 'lead', provider: 'codex', model: 'gpt-6.3-astra', state: 'warm', doing: 'warm, 6 min' },
    ],
    inbox: [
      { id: 'i1', projectId: ic, channelId: 'project:ic', messageId: messages['project:ic'][0].id, kind: 'question', title: 'Invoice CLI: Lead asks', preview: 'Which sender address should invoices come from?', at: t(12, 40), unread: true, resolved: false },
      { id: 'i2', projectId: ul, channelId: 'project:ul', messageId: messages['project:ul'][0].id, kind: 'attention', title: 'Unity level tool: LFS assets missing', preview: 'Assets/Scenes/Tutorial.unity is missing from the local LFS cache.', at: t(13, 5), unread: true, resolved: false },
    ],
    usage: [
      { provider: 'codex', windows: [{ name: '5 h', usedPct: 62, resetsAt: t(17, 10) }, { name: 'week', usedPct: 48 }], reservePct: 5, atReserve: false, fresh: true },
      { provider: 'claude', windows: [{ name: '5 h', usedPct: 41, resetsAt: t(17, 40) }], reservePct: 5, atReserve: false, fresh: true },
    ],
    settings: {
      switchWorkersOnLimit: true, reservePct: { codex: 5, claude: 5 }, workerLimit: 4, notifications: 'mentions_deliveries', startOnLogin: true, keepAwake: true, cacheCapGB: 10, appVersion: 'v1.1.0', appCommit: '778ce84d1f2a',
      profile: 'balanced',
      profiles: {
        budget: { models: ['codex:gpt-6.1-terra', 'claude:haiku', 'claude:sonnet'], maxEffort: 'medium', leadEffort: 'medium', cheapModel: 'codex:gpt-6.1-terra', leadModel: 'codex:gpt-6.1-terra' },
        balanced: { models: ['codex:gpt-6.1-terra', 'codex:gpt-6.3-astra', 'claude:haiku', 'claude:sonnet'], maxEffort: 'high', leadEffort: 'high', cheapModel: 'codex:gpt-6.1-terra', leadModel: 'codex:gpt-6.3-astra' },
        all_in: { models: ['codex:gpt-6.1-terra', 'codex:gpt-6.2-sol', 'codex:gpt-6.3-astra', 'claude:haiku', 'claude:sonnet', 'claude:opus'], maxEffort: 'xhigh', leadEffort: 'high', cheapModel: 'codex:gpt-6.1-terra', leadModel: 'codex:gpt-6.3-astra' },
      },
      providers: [
        { provider: 'codex', installed: true, version: '0.177.1', signedIn: true, note: 'sandbox probe passed',
          models: [{ id: 'gpt-6.3-astra', label: 'gpt-6.3-astra', isDefault: true }, { id: 'gpt-6.2-sol', label: 'gpt-6.2-sol' }, { id: 'gpt-6.1-terra', label: 'gpt-6.1-terra' }] },
        { provider: 'claude', installed: true, version: '2.1.353', signedIn: true, note: '' },
      ],
      storage: { appDataGB: 1.8, cacheGB: 3.4, freeGB: 165 },
    },
  };
}
