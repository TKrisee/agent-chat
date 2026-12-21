// Mirror of contract/api.md. Update both when the API changes.
export type Provider = 'codex' | 'claude';
export type ProjectStatus = 'running' | 'paused' | 'waiting' | 'blocked' | 'done';
export interface User { id: string; name: string; initials: string }
export interface Project {
  id: string; name: string; initials: string; color: 1 | 2 | 3 | 4 | 5 | 6; folder: string;
  status: ProjectStatus; statusText: string; milestone: { index: number; total: number; title: string } | null;
  rev: number; ownerId: string;
  /** Cost profile override; absent or null follows Settings. */
  profile?: ProfileName | null;
  /** How to open the delivered app: open a file, or run a start command and open its local URL. */
  launch?: { kind: 'open' | 'run'; label?: string; running?: boolean; url?: string;
    /** The lead chose no merged-code check for this multi-part delivery; every part passed its own check. */
    mergedCheckSkipped?: boolean };
  /** Raw technical detail behind statusText (shown collapsed). */
  detail?: string;
  /** MCP servers switched on for this project, by server id. Missing flags are off. */
  mcpServers?: Record<string, McpSwitch>;
  /** Checks and worker commands run with the operator's real home folder (licences, CLI sign-ins). Off by default. */
  useHomeFolder?: boolean;
  /** This project's checks run outside the agents' sandbox, with normal access like the operator's terminal. Off by default; the operator's approval. */
  checksOutsideSandbox?: boolean;
  /** Ignored folders the lead brings into each worker copy: copied (private) or linked (shared, read-only). Set by the lead only. */
  warmFolders?: WarmFolder[];
  /** Every repository of the project when it has more than one; absent means just `folder`. */
  folders?: ProjectFolder[];
}
export interface WarmFolder { path: string; mode: 'copy' | 'link' }
/** One git repository of a multi-folder project. The first is the project's main folder. */
export interface ProjectFolder { id: string; name: string; path: string; targetRef?: string }
/** One folder's share of a milestone delivery: its local commit, or why it is held. */
export interface DeliveryFolder { name: string; path: string; state: 'delivered' | 'held'; commit?: string; reason?: string }
/** The operator's project workspace change; omitted fields are kept. */
export interface ProjectWorkspacePatch { useHomeFolder?: boolean; checksOutsideSandbox?: boolean }
export interface McpSwitch { lead: boolean; worker: boolean }
/** GET /api/mcp/servers. Secret values never leave the engine: only their key names. */
export interface McpSignIn { url?: string; flowId?: string; status?: 'pending'; userCode?: string; verificationUri?: string; expiresAt?: string; installUrl?: string }
export type McpSignInStatus = 'pending' | 'signed_in' | 'denied' | 'expired' | 'failed' | 'canceled';
export interface McpServer { id: string; name: string; transport: 'stdio' | 'http'; command?: string; args?: string[]; url?: string; envKeys?: string[]; headerKeys?: string[];
  /** How the app authenticates to it: nothing, fixed env/header secrets, or a browser sign-in started from Settings. */
  auth?: 'none' | 'static' | 'oauth'; signedIn?: boolean; locked?: boolean;
  /** Where the operator chooses which repos a pre-registered app (GitHub) may reach. */
  installUrl?: string }
export type ChannelKind = 'shop' | 'project' | 'thread' | 'dm';
export interface Channel {
  id: string; kind: ChannelKind; projectId?: string; partId?: string; title: string;
  unread: number; mentions: number; lastReadSeq: number;
}
export interface Author { kind: 'operator' | 'intake' | 'lead' | 'worker' | 'app'; id: string; name: string; provider?: Provider; model?: string }
export interface ReplyRef { messageId: string; authorName: string; authorInitials: string; authorKind: Author['kind']; excerpt: string; hasAttachment: boolean }
export interface Attachment {
  id: string; name: string; mime: string; size: number;
  kind: 'image' | 'pdf' | 'csv' | 'text' | 'archive' | 'code' | 'other'; url: string; thumbUrl?: string; pages?: number; rows?: number;
}
export interface Reaction { emoji: string; count: number; mine: boolean }
export interface CheckSummary {
  cmd: string; exit: number | null; ok: boolean; outputTail?: string; treeId?: string; mergeCommit?: string;
}
export type Card =
  | { type: 'intake'; project: string; projectId: string; folder: string; folders?: string[]; stack: string; assumed: string; milestones: string[] }
  | { type: 'plan'; rev: number; parts: { id: string; title: string; status: Part['status']; detail: string; folder?: string }[] }
  | { type: 'replan'; rev: number; kept: string[]; cancelled: string[]; added: string[] }
  | { type: 'question'; question: string; assumption: string; continuing: string; blocking: boolean; options?: { id: string; label: string; detail: string }[]; answered?: string }
  | { type: 'delivery'; milestone: number; title: string; commit: string; folder?: string; folders?: DeliveryFolder[]; howToRun: string[]; tryIt: string[]; pending?: string; check?: CheckSummary }
  | ({ type: 'check'; part: string; stage?: string } & CheckSummary)
  | ConsultCard
  | { type: 'attention'; kind: 'folder_missing' | 'stuck' | 'low_disk' | 'signin' | 'unstable' | 'lfs'; title: string; body: string; needsReply: boolean };
/** One agent-to-agent exchange: a worker consulting another part, or a lead-requested cross-model review. */
export interface ConsultCard {
  type: 'consult'; kind: 'consult' | 'review';
  /** Who asked: the part (and its worker) or the lead. */
  asker: { name: string; partId?: string; partTitle?: string; provider?: Provider; model?: string };
  /** What was asked about: the other part (consult) or the frozen diff of a part (review). */
  about?: { partId: string; partTitle: string };
  /** The fresh read-only session that answered. */
  answerer?: { provider: Provider; model: string };
  question: string; answer?: string;
  status: 'answered' | 'unavailable' | 'stale';
  /** Why there was no usable answer (busy, timed out, no other eligible model, input changed). */
  reason?: string;
  /** Review only: whether a concrete counterexample was found. */
  finding?: 'none_found' | 'counterexample';
  /** What the answerer read: a commit and whether uncommitted edits were included. */
  snapshot?: { revision: string; pendingEdits: boolean };
}
export type MessageKind = 'text' | 'app' | 'plan' | 'replan' | 'question' | 'delivery' | 'check' | 'attention' | 'consult';
export interface Message {
  id: string; clientId?: string; channelId: string; threadOf?: string; author: Author; requesterId?: string; at: string;
  kind: MessageKind; text: string; replyTo?: ReplyRef; ping: boolean; mentionsMe: boolean; attachments: Attachment[];
  card?: Card; steered?: { into: string; during: string }; edited?: { at: string; consumedBefore: boolean };
  deleted?: boolean; reactions: Reaction[]; threadSummary?: { partId: string; title: string; count: number; last: string };
  targetMemberId?: string; pinned?: boolean;
  /** A library skill the operator sent as `/skill` (applied by the target, or the lead when untagged). */
  skill?: string;
  routing?: { state: 'pending' | 'received' | 'handed_off'; recipientId?: string; note?: string };
  appIcon?: string; // for kind 'app': a one-character icon
  /** Raw technical detail behind a plain-language app message (shown collapsed). */
  detail?: string;
  /** Set on the echo of a control command such as /resume. */
  action?: { kind: string; sourceMessageId?: string; optionId?: string };
  seq?: number; projectChannelId?: string;
}
export interface Part {
  id: string; projectId: string; title: string; status: 'queued' | 'running' | 'fixing' | 'merged' | 'cancelled' | 'blocked';
  worker?: string; provider?: Provider; model?: string; effort?: Effort; try: number; maxTries: number; lastCmd?: string; note?: string;
  milestone?: number; checkCommand?: string; requirements?: string[]; skills?: string[]; worktree?: string;
  /** The project folder (member name) this part changes, in a multi-folder project. */
  folder?: string;
}
export interface Milestone { id: string; projectId: string; index: number; title: string; state: 'done' | 'current' | 'next' }
export interface Member { id: string; projectId: string; name: string; kind: 'lead' | 'worker'; provider: Provider; model: string; state: 'idle' | 'running' | 'warm' | 'offline'; doing?: string }
export interface InboxItem { id: string; projectId?: string; channelId: string; messageId: string; kind: 'question' | 'delivery' | 'mention' | 'attention'; title: string; preview: string; at: string; unread: boolean; resolved: boolean }
export interface ProviderUsage { provider: Provider; windows: { name: string; usedPct: number; resetsAt?: string }[]; reservePct: number; atReserve: boolean; fresh: boolean;
  /** When the windows were last read; with fresh=false they are the last known values. */
  observedAt?: string }
export type Effort = 'low' | 'medium' | 'high' | 'xhigh';
/** One folder level for the in-app folder browser. Hidden folders are left out. */
export interface FolderListing { path: string; parent?: string; home: string; dirs: { name: string; path: string }[] }
export type ProfileName = 'budget' | 'balanced' | 'all_in';
/** What the lead may choose under a cost profile. Models are `provider:model`. */
export interface CostProfile { models: string[]; maxEffort: Effort; leadEffort: Effort; /** Worker model for small edits (always low effort). */ cheapModel?: string;
  /** The model intake and the lead run on. Absent only when the profile has no eligible model. */ leadModel?: string;
  /** True when leadModel / cheapModel were chosen by the app rather than saved by the operator. */
  leadModelAuto?: boolean; cheapModelAuto?: boolean }
/** chatty: hand-offs, short progress notes, lead acknowledgements; handoffs: assign + done/stuck only; templated: engine-written hand-off lines, no agent wording. */
export type Chatter = 'chatty' | 'handoffs' | 'templated';
export interface Settings {
  switchWorkersOnLimit: boolean; /** Per provider: stop starting new turns when a window has less than this % left. */ reservePct: Record<Provider, number>; workerLimit: number; notifications: 'mentions_deliveries' | 'off';
  startOnLogin: boolean; keepAwake: boolean; cacheCapGB: number;
  /** Look for newer releases on GitHub. The app only tells the operator; it never installs. Default on. */
  checkUpdates?: boolean;
  /** Default parent folder offered when the Shop asks where a new project goes. */
  projectsDir?: string;
  /** App-wide cost profile; projects may override it. */
  profile?: ProfileName;
  profiles?: Record<ProfileName, CostProfile>;
  /** Free-space floor in GB; null or absent = automatic (10 % of the disk, at least 20 GB). */
  freeFloorGB?: number | null;
  /** Preferred local port (default 47800); used from the next start. */
  port?: number;
  /** Preferred port attempted when this run started. */
  startPort?: number;
  /** The port this run actually uses. */
  activePort?: number;
  /** The running build: a release tag such as v1.1.0, or "development build". */
  appVersion?: string;
  /** The Git commit the running build came from, when known. */
  appCommit?: string;
  /** How much the lead and workers talk in project chats (default chatty). */
  chatter?: Chatter;
  providers: ProviderStatus[];
  storage: { appDataGB: number; cacheGB: number; freeGB: number; freeFloorGB?: number; atFreeFloor?: boolean };
}
export interface ProviderStatus {
  provider: Provider; installed: boolean; version: string; signedIn: boolean; note: string;
  signInState?: 'signed_in' | 'signed_out' | 'unknown'; sandboxState?: 'passed' | 'failed' | 'unknown';
  models?: { id: string; label: string; isDefault?: boolean }[];
}
export type EditableSettings = Pick<Settings, 'switchWorkersOnLimit' | 'reservePct' | 'workerLimit' | 'notifications' | 'startOnLogin' | 'keepAwake' | 'cacheCapGB' | 'projectsDir' | 'profile' | 'freeFloorGB' | 'port' | 'chatter' | 'checkUpdates'>;
/** In `profiles`, null resets cheapModel or leadModel to automatic; an omitted field is kept. */
export type SettingsPatch = Partial<Omit<EditableSettings, 'reservePct'>> & { reservePct?: Partial<Record<Provider, number>>; profiles?: Partial<Record<ProfileName, Partial<Omit<CostProfile, 'cheapModel' | 'leadModel'>> & { cheapModel?: string | null; leadModel?: string | null }>> };
export interface SearchHit {
  messageId: string; channelId: string; projectId?: string; threadOf?: string; kind: MessageKind | 'file' | 'commit';
  at: string; snippet: string; file?: string; commit?: string;
}
export interface SkillRow {
  id: string; name: string; sourceId?: string; sourceLabel: string; state: 'active' | 'provisional' | 'archived';
  uses: number; firstTryPassRate?: number; observedFiles: string[]; description?: string;
  /** Meant for the operator to send from the chat (`/name`); listed in the composer's / menu. */
  command?: boolean;
  /** The source commit this skill's files came from. */
  sourceCommit?: string;
  /** The source's newest commit broke this skill, so its last good version stays. */
  keptFromOlderCommit?: boolean;
}
export type SkillRefKind = 'head' | 'tag';
export interface SkillSource { id: string; url: string; label: string; commit?: string; refreshedAt?: string; state: 'ready' | 'pending' | 'failed'; note?: string;
  /** Branch or tag the source follows, and the folder inside the repo; absent = default branch, whole repo. */
  ref?: string; refKind?: SkillRefKind; folder?: string;
  fetchedCommit?: string; importedCount?: number;
  /** Skill folders left out of the last fetch, with why. */
  skipped?: { folder: string; reason: string }[] }
export interface SkillSourceInput { url: string; ref?: string; refKind?: SkillRefKind; folder?: string }
/** POST /api/skills/sources/resolve: how a pasted link splits, before anything is imported. `refKinds` (instead of
 * refKind) means a branch and a tag share the ref name; resolve again with refKind set. */
export interface SkillSourceResolution extends SkillSourceInput { refKinds?: SkillRefKind[]; note?: string }
export interface LocalSkill { id: string; name: string; sourceLabel: string; imported: boolean }
export interface SkillsView { skills: SkillRow[]; sources: SkillSource[] }
/** One stored file of a library skill, for the inline reader. */
export interface SkillFile { path: string; size: number; text?: string; binary?: boolean }
/** POST /api/skills/refresh. Sources refresh at most daily; the engine says when, the UI only shows it. */
export interface SkillRefreshResult { source?: SkillSource; refreshed?: boolean; nextRefreshAt?: string; note?: string }
export type ControlAction = 'stop' | 'pause' | 'resume';
export type ProjectFile = Attachment & { messageId: string; channelId: string; at: string; authorName: string };
export const UPLOAD_MAX_BYTES = 50_000_000;
export const UPLOAD_MAX_FILES = 10;
export interface Snapshot {
  seq: number; me: User; projects: Project[]; channels: Channel[]; messages: Record<string, Message[]>;
  parts: Part[]; milestones: Milestone[]; members: Member[]; inbox: InboxItem[]; usage: ProviderUsage[]; settings: Settings;
  agentRuns?: boolean;
  agentProblem?: string;
  /** Current typing line per channel (same text as `activity` events). */
  activity?: Record<string, string>;
}
export type EngineEvent =
  | { type: 'message.created' | 'message.updated'; data: Message }
  | { type: 'project.updated'; data: Project }
  | { type: 'channel.updated'; data: Channel }
  | { type: 'part.updated'; data: Part }
  | { type: 'milestone.updated'; data: Milestone }
  | { type: 'member.updated'; data: Member }
  | { type: 'inbox.updated'; data: InboxItem }
  | { type: 'usage.updated'; data: ProviderUsage }
  | { type: 'settings.updated'; data: Settings }
  | { type: 'activity'; data: { channelId: string; text: string } }
  | { type: 'resync'; data: Record<string, never> };
export interface SendCommand { clientId: string; channelId: string; text: string; replyTo?: string; ping: boolean; attachmentIds: string[]; threadOf?: string; targetMemberId?: string;
  /** Library skill name when the message is a `/skill` command; `text` is what follows it. */
  skill?: string }
/** The latest-release check shown under Settings → About. */
export interface UpdateStatus {
  /** off: checks switched off; development: built from source, so nothing is offered. */
  state: 'off' | 'unchecked' | 'checking' | 'current' | 'available' | 'development' | 'failed';
  current: string;
  latest?: string;
  /** The release page on GitHub, where the download lives. */
  url?: string;
  /** Release notes, Markdown. */
  notes?: string;
  publishedAt?: string;
  checkedAt?: string;
  problem?: string;
}
export interface Engine {
  snapshot(): Promise<Snapshot>;
  subscribe(since: number, on: (seq: number, ev: EngineEvent) => void): () => void;
  send(cmd: SendCommand): Promise<Message>;
  edit(messageId: string, text: string): Promise<void>;
  remove(messageId: string): Promise<void>;
  react(messageId: string, emoji: string, on: boolean): Promise<void>;
  read(channelId: string, seq: number): Promise<void>;
  answer(messageId: string, text?: string, optionId?: string): Promise<void>;
  control(projectId: string, action: ControlAction): Promise<void>;
  /** Open the delivered app (file or local server); stopLaunch ends a running one. */
  launch(projectId: string): Promise<{ url?: string; running: boolean }>;
  stopLaunch(projectId: string): Promise<void>;
  openInbox(id: string): Promise<void>;
  search(q: string, projectId?: string, before?: string): Promise<{ hits: SearchHit[]; nextBefore?: string }>;
  upload(channelId: string, file: File, onProgress?: (fraction: number) => void): Promise<Attachment>;
  updateSettings(patch: SettingsPatch): Promise<void>;
  /** The last release check, without contacting GitHub. */
  updateStatus(): Promise<UpdateStatus>;
  /** Ask GitHub for the latest release now. */
  checkForUpdate(): Promise<UpdateStatus>;
  skills(): Promise<SkillsView>;
  setSkillState(id: string, state: SkillRow['state']): Promise<void>;
  addSkillSource(source: SkillSourceInput): Promise<void>;
  resolveSkillSource(source: SkillSourceInput): Promise<SkillSourceResolution>;
  mcpServers(): Promise<McpServer[]>;
  /** Add servers from a standard `{ mcpServers: {...} }` object, or with `id`, replace that server (one entry).
   * On edit, secret keys left out keep their value, a string replaces it and null removes it. */
  saveMcpServers(config: { mcpServers: Record<string, unknown> }, id?: string): Promise<void>;
  removeMcpServer(id: string): Promise<void>;
  /** Starts the browser sign-in (or retries discovery) for a web server; open the returned URL. */
  /** Browser sign-in returns url. Device sign-in (GitHub) returns a flow with a code the operator enters on the verification page. */
  signInMcpServer(id: string): Promise<McpSignIn>;
  mcpSignInStatus(flowId: string): Promise<{ status: McpSignInStatus; message?: string }>;
  cancelMcpSignIn(flowId: string): Promise<void>;
  /** Replaces the project's MCP switches. */
  setProjectMcp(projectId: string, servers: Record<string, McpSwitch>): Promise<void>;
  setProjectWorkspace(projectId: string, patch: ProjectWorkspacePatch): Promise<void>;
  /** Adds an existing git repository to a project; refused while a milestone runs or when another project owns it. */
  addProjectFolder(projectId: string, path: string): Promise<void>;
  removeProjectFolder(projectId: string, folderId: string): Promise<void>;
  /** Explicit operator action: the engine scans this Mac's skill folders only when asked. */
  scanLocalSkills(): Promise<LocalSkill[]>;
  importSkills(ids: string[]): Promise<void>;
  refreshSkillSource(id: string): Promise<SkillRefreshResult>;
  uploadSkill(file: File): Promise<void>;
  uploadSkillFolder(files: File[]): Promise<void>;
  skillExportUrl(id: string): string;
  skillFiles(id: string): Promise<SkillFile[]>;
  pin(messageId: string, on: boolean): Promise<void>;
  markUnread(messageId: string): Promise<void>;
  history(channelId: string, opts: { before?: number; threadOf?: string; pinned?: boolean; limit?: number }): Promise<Message[]>;
  files(projectId: string, before?: string): Promise<{ attachments: ProjectFile[]; nextBefore?: string }>;
  setProjectProfile(projectId: string, profile: ProfileName | null): Promise<void>;
  /** Subfolders of a folder on this machine (default: the home folder), for the in-app folder browser. */
  listFolders(path?: string): Promise<FolderListing>;
}
